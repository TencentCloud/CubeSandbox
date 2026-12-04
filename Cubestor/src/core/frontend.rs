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

use std::path::PathBuf;

/// A running frontend. The daemon owns one instance and shuts it down on exit.
pub trait Frontend: Send {
    fn shutdown(self: Box<Self>);

    /// Variables exported to a `--run` command.
    fn run_env(&self) -> Vec<(&'static str, String)>;

    /// Address actually bound, including a port chosen by the kernel.
    fn bound_endpoint(&self) -> Option<String> {
        None
    }

    /// Path the frontend is listening on, when it has one.
    fn listen_path(&self) -> Option<PathBuf> {
        None
    }
}
