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

//! gRPC forwarder for a directory of shared volume files.

#[cfg(not(target_os = "linux"))]
compile_error!("cubestor-shared-fs-grpc only supports Linux");

pub mod client;
#[path = "../../fd_reopen.rs"]
mod fd_reopen;
pub mod proto {
    tonic::include_proto!("sharedfs");
}
mod service;

pub use client::{spawn, spawn_with_options, BlockingClient};
pub use service::{CAP_FALLBACK, CAP_FAST_CLONE, CAP_RENAME_NOREPLACE};
