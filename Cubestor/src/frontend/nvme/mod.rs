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

//! NVMe/TCP frontend. One Cubestor export is one subsystem and namespace 1.

mod controller;
mod exec;
mod pool;
mod server;
pub mod wire;

pub use controller::{export_from_nqn, nqn_for_export};
pub use server::{NvmeConfig, NvmeServer};

#[cfg(test)]
mod tests;
