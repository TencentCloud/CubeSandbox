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

    /// Immediately wake any already-parked entries matching `tokens`, leaving
    /// unparked tokens untouched so no duplicate wakeup is ever introduced.
    pub fn wake_now(&self, tokens: &[u64]) -> usize {
        if tokens.is_empty() {
            return 0;
        }
        let mut state = lock_unpoison(&self.state);
        let mut woken = 0usize;
        let mut rebuilt = BinaryHeap::with_capacity(state.heap.len());
        while let Some(Reverse((deadline, token))) = state.heap.pop() {
            if tokens.contains(&token) {
                rebuilt.push(Reverse((1, token)));
                woken += 1;
            } else {
                rebuilt.push(Reverse((deadline, token)));
            }
        }
        state.heap = rebuilt;
        if woken > 0 {
            arm(self.fd.as_raw_fd(), 1);
            state.armed = 1;
        }
        woken
    }

    /// Pop tokens whose deadline has arrived and arm the next one.
    pub fn expire(&self) -> Vec<u64> {
        let mut state = lock_unpoison(&self.state);
        let mut buf = [0u8; 8];
        loop {
            // SAFETY: `self.fd` is a valid timerfd and `buf` is an 8-byte buffer.
            let rc = unsafe { libc::read(self.fd.as_raw_fd(), buf.as_mut_ptr().cast(), buf.len()) };
            if rc < 0 && io::Error::last_os_error().kind() == io::ErrorKind::Interrupted {
                continue;
            }
            break;
        }
        let now = mono_ns().saturating_add(1_000_000);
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

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashSet;
    use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
    use std::sync::Arc;
    use std::thread;
    use std::time::Instant;

    #[test]
    fn concurrent_schedule_and_expire_never_loses_timers() {
        let wheel = Arc::new(TimerWheel::new().unwrap());
        // SAFETY: `epoll_create1` takes only integer flags.
        let epfd = unsafe { libc::epoll_create1(libc::EPOLL_CLOEXEC) };
        assert!(epfd >= 0);

        let mut ev = libc::epoll_event {
            events: libc::EPOLLIN as u32,
            u64: 1,
        };
        // SAFETY: `epfd` and `wheel.fd()` are valid open fds.
        assert_eq!(
            unsafe { libc::epoll_ctl(epfd, libc::EPOLL_CTL_ADD, wheel.fd(), &mut ev) },
            0
        );

        let (producers, per_producer) = (4usize, 250usize);
        let total = producers * per_producer;
        let received = Arc::new(Mutex::new(HashSet::with_capacity(total)));
        let received_count = Arc::new(AtomicUsize::new(0));
        let done = Arc::new(AtomicBool::new(false));

        let consumers: Vec<_> = (0..4)
            .map(|_| {
                let (wheel, received, received_count, done) = (
                    Arc::clone(&wheel),
                    Arc::clone(&received),
                    Arc::clone(&received_count),
                    Arc::clone(&done),
                );
                thread::spawn(move || {
                    let mut event = libc::epoll_event { events: 0, u64: 0 };
                    while !done.load(Ordering::Acquire) {
                        // SAFETY: `epfd` is open and `&mut event` holds 1 event.
                        if unsafe { libc::epoll_wait(epfd, &mut event, 1, 20) } <= 0 {
                            continue;
                        }
                        let due = wheel.expire();
                        if !due.is_empty() {
                            let mut guard = lock_unpoison(&received);
                            for token in due {
                                assert!(guard.insert(token), "duplicate token {token}");
                            }
                            received_count.store(guard.len(), Ordering::Release);
                        }
                    }
                })
            })
            .collect();

        let producer_handles: Vec<_> = (0..producers)
            .map(|p| {
                let wheel = Arc::clone(&wheel);
                thread::spawn(move || {
                    for i in 0..per_producer {
                        let token = (p * per_producer + i) as u64;
                        let delay_us = ((i * 37 + p * 13) % 5_000) as u64 + 100;
                        wheel.schedule(token, Duration::from_micros(delay_us));
                        if i % 16 == 0 {
                            thread::yield_now();
                        }
                    }
                })
            })
            .collect();

        for h in producer_handles {
            h.join().unwrap();
        }

        let deadline = Instant::now() + Duration::from_secs(5);
        while received_count.load(Ordering::Acquire) < total && Instant::now() < deadline {
            thread::sleep(Duration::from_millis(5));
        }

        done.store(true, Ordering::Release);
        for h in consumers {
            h.join().unwrap();
        }
        // SAFETY: `epfd` is closed once after all consumer threads exit.
        unsafe { libc::close(epfd) };

        let got = lock_unpoison(&received).len();
        assert_eq!(got, total, "expected all {total} scheduled timers to fire");
    }

    #[test]
    fn wake_now_only_wakes_matching_parked_tokens_without_duplicates() {
        let wheel = TimerWheel::new().unwrap();
        wheel.schedule(10, Duration::from_secs(60));
        wheel.schedule(20, Duration::from_secs(60));

        // Unparked token 99 is ignored; parked token 10 is woken immediately.
        assert_eq!(wheel.wake_now(&[10, 99]), 1);
        let due = wheel.expire();
        assert_eq!(due, vec![10]);

        // Token 20 remains parked until explicitly woken.
        assert!(wheel.expire().is_empty());
        assert_eq!(wheel.wake_now(&[20]), 1);
        assert_eq!(wheel.expire(), vec![20]);
    }
}
