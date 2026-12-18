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

//! Cubestor storage service with pluggable frontends and backends.

#[cfg(not(target_os = "linux"))]
compile_error!("cubestor only supports Linux (x86_64 / aarch64)");

pub mod backend;
pub mod bindings;
pub mod check;
pub mod config;
pub mod control;
pub mod core;
pub mod frontend;
pub mod io_util;
pub mod observe;
pub mod perf;
pub mod plugins;
pub mod ratelimit;
pub mod stats;

pub use core::{Backend, Error, ErrorCode, Frontend, Result};
pub use frontend::nbd::{NbdConfig, NbdServer};
pub use frontend::ublk::{UblkConfig, UblkServer};
