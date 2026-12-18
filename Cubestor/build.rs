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

fn main() {
    let version = std::env::var("CUBE_VERSION").unwrap_or_else(|_| "0.0.0-dev".to_string());
    let commit = std::env::var("CUBE_COMMIT").unwrap_or_else(|_| "unknown".to_string());
    let build_time = std::env::var("CUBE_BUILD_TIME").unwrap_or_else(|_| "unknown".to_string());

    println!(
        "cargo:rustc-env=CUBE_VERSION_FULL={} ({}) built at {}",
        version, commit, build_time
    );
    println!("cargo:rerun-if-env-changed=CUBE_VERSION");
    println!("cargo:rerun-if-env-changed=CUBE_COMMIT");
    println!("cargo:rerun-if-env-changed=CUBE_BUILD_TIME");
}
