// Copyright (C) 2026 Tencent. All rights reserved.
// Author: Chengguang Xu <charliecgxu@tencent.com>
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//! One `timerfd` per worker pool. A throttled connection is parked and woken
//! when its token wait expires, so the worker can serve other connections.

use std::cmp::Reverse;
use std::collections::BinaryHeap;
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::sync::Mutex;
use std::time::Duration;

use crate::io_util::lock_unpoison;

struct WheelState {
    heap: BinaryHeap<Reverse<(u64, u64)>>,
    armed: u64,
}

pub struct TimerWheel {
    fd: OwnedFd,
    state: Mutex<WheelState>,
}

impl TimerWheel {
    pub fn new() -> io::Result<Self> {
        // SAFETY: `timerfd_create` takes only integer clock/flag arguments.
        let raw = unsafe {
            libc::timerfd_create(
                libc::CLOCK_MONOTONIC,
                libc::TFD_CLOEXEC | libc::TFD_NONBLOCK,
            )
        };
        if raw < 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(Self {
            // SAFETY: `raw >= 0` is a freshly created timerfd owned exclusively here.
            fd: unsafe { OwnedFd::from_raw_fd(raw) },
            state: Mutex::new(WheelState {
                heap: BinaryHeap::new(),
                armed: 0,
            }),
        })
    }

    pub fn fd(&self) -> RawFd {
        self.fd.as_raw_fd()
    }

    pub fn schedule(&self, token: u64, wait: Duration) {
        let deadline = mono_ns().saturating_add(wait.as_nanos() as u64).max(1);
        let mut state = lock_unpoison(&self.state);
        state.heap.push(Reverse((deadline, token)));
        if state.armed == 0 || deadline < state.armed {
            arm(self.fd.as_raw_fd(), deadline);
            state.armed = deadline;
        }
    }

    /// Pop tokens whose deadline has arrived and arm the next one.
    pub fn expire(&self) -> Vec<u64> {
        let mut buf = [0u8; 8];
        // SAFETY: `self.fd` is a valid timerfd and `buf` is an 8-byte buffer.
        unsafe {
            libc::read(self.fd.as_raw_fd(), buf.as_mut_ptr().cast(), buf.len());
        }
        let now = mono_ns().saturating_add(1_000_000);
        let mut state = lock_unpoison(&self.state);
        let mut due = Vec::new();
        while let Some(Reverse((deadline, _))) = state.heap.peek().copied() {
            if deadline > now {
                break;
            }
            if let Some(Reverse((_, token))) = state.heap.pop() {
                due.push(token);
            }
        }
        state.armed = 0;
        if let Some(Reverse((deadline, _))) = state.heap.peek().copied() {
            arm(self.fd.as_raw_fd(), deadline);
            state.armed = deadline;
        }
        due
    }
}

fn mono_ns() -> u64 {
    let mut ts = libc::timespec {
        tv_sec: 0,
        tv_nsec: 0,
    };
    // SAFETY: `&mut ts` is a valid `libc::timespec` pointer.
    unsafe {
        libc::clock_gettime(libc::CLOCK_MONOTONIC, &mut ts);
    }
    (ts.tv_sec as u64).saturating_mul(1_000_000_000) + ts.tv_nsec as u64
}

fn arm(fd: RawFd, deadline_ns: u64) {
    let spec = libc::itimerspec {
        it_interval: libc::timespec {
            tv_sec: 0,
            tv_nsec: 0,
        },
        it_value: libc::timespec {
            tv_sec: (deadline_ns / 1_000_000_000) as libc::time_t,
            tv_nsec: (deadline_ns % 1_000_000_000) as libc::c_long,
        },
    };
    // SAFETY: `fd` is a valid timerfd and `&spec` points to a valid `itimerspec`.
    unsafe {
        libc::timerfd_settime(fd, libc::TFD_TIMER_ABSTIME, &spec, std::ptr::null_mut());
    }
}
