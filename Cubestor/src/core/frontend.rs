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
use std::sync::Arc;

/// Shareable pre-detach drain hook invoked by the daemon control socket
/// (`DRAIN_EXPORT <export> [cntlid]`). Returns the number of matching
/// controllers or connections transitioned to draining mode.
pub type DrainHook = Arc<dyn Fn(&str, Option<u16>) -> usize + Send + Sync>;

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

    /// Notify the frontend of the bound daemon control socket address (if any)
    /// so published device bindings can include it.
    fn set_control_endpoint(&self, _endpoint: &str) {}

    /// Return a shareable drain hook for the daemon control socket
    /// (`DRAIN_EXPORT`), if this frontend supports pre-detach draining of
    /// parked I/O.
    fn drain_hook(&self) -> Option<DrainHook> {
        None
    }

    /// Optional ownership check for `/run/cubestor/bindings` startup
    /// reconciliation. Returning `Some(false)` tells reconciliation that this
    /// daemon does not actively manage `dev` (e.g. a ublk device that failed
    /// `USER_RECOVERY` and remained `QUIESCED`), so its `pid` is not
    /// overwritten with ours.
    fn owns_binding(&self, _dev: &str) -> Option<bool> {
        None
    }
}
