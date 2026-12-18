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

use std::fmt;
use std::io;

#[derive(Debug, Clone)]
pub struct Error {
    pub errno: i32,
    pub message: String,
    /// Optional structured error code for CLI/control-plane consumers.
    pub code: Option<&'static str>,
    /// Non-zero when the caller should retry after this many nanoseconds.
    /// The request has not been applied, and no reply should be sent yet.
    pub throttle_ns: u64,
}

impl Error {
    #[inline]
    pub fn new(errno: i32, message: impl Into<String>) -> Self {
        Self {
            errno: if errno > 0 { errno } else { libc::EIO },
            message: message.into(),
            code: None,
            throttle_ns: 0,
        }
    }

    #[inline]
    pub fn with_code(mut self, code: &'static str) -> Self {
        self.code = Some(code);
        self
    }

    pub fn throttle(wait: std::time::Duration) -> Self {
        Self {
            errno: libc::EAGAIN,
            message: "rate limit".into(),
            code: None,
            throttle_ns: wait.as_nanos().max(1) as u64,
        }
    }

    #[inline]
    pub fn is_throttle(&self) -> bool {
        self.throttle_ns != 0
    }

    #[inline]
    pub fn throttle_wait(&self) -> Option<std::time::Duration> {
        if self.throttle_ns == 0 {
            None
        } else {
            Some(std::time::Duration::from_nanos(self.throttle_ns))
        }
    }

    #[inline]
    pub fn einval(msg: impl Into<String>) -> Self {
        Self::new(libc::EINVAL, msg)
    }

    #[inline]
    pub fn eio(msg: impl Into<String>) -> Self {
        Self::new(libc::EIO, msg)
    }

    #[inline]
    pub fn erofs(msg: impl Into<String>) -> Self {
        Self::new(libc::EROFS, msg)
    }

    #[inline]
    pub fn enotsup(msg: impl Into<String>) -> Self {
        Self::new(libc::ENOTSUP, msg)
    }

    #[inline]
    pub fn ebusy(msg: impl Into<String>) -> Self {
        Self::new(libc::EBUSY, msg)
    }

    #[inline]
    pub fn eexist(msg: impl Into<String>) -> Self {
        Self::new(libc::EEXIST, msg)
    }

    #[inline]
    pub fn from_io(ctx: &str, err: io::Error) -> Self {
        let code = err.raw_os_error().unwrap_or(libc::EIO);
        Self::new(code, format!("{ctx}: {err}"))
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}", self.message)
    }
}

impl std::error::Error for Error {}

impl From<io::Error> for Error {
    fn from(err: io::Error) -> Self {
        let code = err.raw_os_error().unwrap_or(libc::EIO);
        Self::new(code, err.to_string())
    }
}

pub type Result<T> = std::result::Result<T, Error>;
