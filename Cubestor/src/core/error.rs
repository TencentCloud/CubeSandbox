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

/// Stable wire-level semantic error codes emitted by `cubestorcli --error-format=json`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ErrorCode {
    ConfigNotFound,
    ConfigInvalid,
    InvalidArgument,
    VolumeNotFound,
    SourceNotFound,
    VolumeAlreadyExists,
    VolumeBusy,
    VolumeMapped,
    VolumeAlreadySynced,
    VolumeCorrupt,
    VolumeWriteErrorSeen,
    MetadataMismatch,
    DeviceNotAttached,
    DaemonUnavailable,
    ReclaimBusy,
    NotFound,
    AlreadyExists,
    Busy,
    PermissionDenied,
    ReadOnly,
    NoSpace,
    Unsupported,
    Timeout,
    IoError,
}

impl ErrorCode {
    #[inline]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::ConfigNotFound => "CONFIG_NOT_FOUND",
            Self::ConfigInvalid => "CONFIG_INVALID",
            Self::InvalidArgument => "INVALID_ARGUMENT",
            Self::VolumeNotFound => "VOLUME_NOT_FOUND",
            Self::SourceNotFound => "SOURCE_NOT_FOUND",
            Self::VolumeAlreadyExists => "VOLUME_ALREADY_EXISTS",
            Self::VolumeBusy => "VOLUME_BUSY",
            Self::VolumeMapped => "VOLUME_MAPPED",
            Self::VolumeAlreadySynced => "VOLUME_ALREADY_SYNCED",
            Self::VolumeCorrupt => "VOLUME_CORRUPT",
            Self::VolumeWriteErrorSeen => "VOLUME_WRITE_ERROR_SEEN",
            Self::MetadataMismatch => "METADATA_MISMATCH",
            Self::DeviceNotAttached => "DEVICE_NOT_ATTACHED",
            Self::DaemonUnavailable => "DAEMON_UNAVAILABLE",
            Self::ReclaimBusy => "RECLAIM_BUSY",
            Self::NotFound => "NOT_FOUND",
            Self::AlreadyExists => "ALREADY_EXISTS",
            Self::Busy => "BUSY",
            Self::PermissionDenied => "PERMISSION_DENIED",
            Self::ReadOnly => "READ_ONLY",
            Self::NoSpace => "NO_SPACE",
            Self::Unsupported => "UNSUPPORTED",
            Self::Timeout => "TIMEOUT",
            Self::IoError => "IO_ERROR",
        }
    }
}

#[derive(Debug, Clone, Copy)]
struct ThrottleIoError(std::time::Duration);

impl fmt::Display for ThrottleIoError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "deferred retry in {} ms", self.0.as_millis())
    }
}

impl std::error::Error for ThrottleIoError {}

#[derive(Debug, Clone)]
pub struct Error {
    pub errno: i32,
    pub message: String,
    /// Optional structured error code for CLI/control-plane consumers.
    pub code: Option<ErrorCode>,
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
    pub fn with_code(mut self, code: ErrorCode) -> Self {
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

    /// Wrap a deferred-retry delay in an `io::Error` so `io::Result`-based
    /// backend helpers (such as `SharedVolume`) can request a non-blocking
    /// frontend retry without changing their trait signatures.
    pub(crate) fn throttle_io(wait: std::time::Duration) -> io::Error {
        io::Error::new(io::ErrorKind::WouldBlock, ThrottleIoError(wait))
    }

    #[inline]
    pub(crate) fn throttle_wait_from_io(err: &io::Error) -> Option<std::time::Duration> {
        if err.kind() != io::ErrorKind::WouldBlock {
            return None;
        }
        err.get_ref()
            .and_then(|inner| inner.downcast_ref::<ThrottleIoError>())
            .map(|t| t.0)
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

    /// A marker check rejected the volume, not an I/O failure of this operation.
    pub fn volume_write_error_seen(volume: &str) -> Self {
        Self::eio(format!(
            "{volume}: previous write failure recorded (WRITE_ERROR_SEEN)"
        ))
        .with_code(ErrorCode::VolumeWriteErrorSeen)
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
        if let Some(wait) = Self::throttle_wait_from_io(&err) {
            return Self::throttle(wait);
        }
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
        if let Some(wait) = Self::throttle_wait_from_io(&err) {
            return Self::throttle(wait);
        }
        let code = err.raw_os_error().unwrap_or(libc::EIO);
        Self::new(code, err.to_string())
    }
}

pub type Result<T> = std::result::Result<T, Error>;
