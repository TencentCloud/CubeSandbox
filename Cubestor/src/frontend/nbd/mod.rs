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

use std::fs;

mod pool;
pub mod protocol;
mod server;

pub const BIND_DIR: &str = "/run/cubestor/nbd";

fn proc_stat_is_live(stat: &str) -> bool {
    let Some(after_comm) = stat.rfind(')').map(|pos| &stat[pos + 1..]) else {
        return false;
    };
    let Some(&state) = after_comm.trim_start().as_bytes().first() else {
        return false;
    };
    !matches!(state, b'Z' | b'X' | b'x')
}

pub fn pid_is_live(pid: u32) -> bool {
    if pid == 0 {
        return false;
    }
    fs::read_to_string(format!("/proc/{pid}/stat"))
        .ok()
        .is_some_and(|stat| proc_stat_is_live(&stat))
}

pub fn daemon_pid_alive(pid: u32) -> bool {
    if pid == 0 {
        return false;
    }
    let comm_ok = fs::read_to_string(format!("/proc/{pid}/comm"))
        .ok()
        .is_some_and(|comm| comm.trim() == "cubestord");
    comm_ok && pid_is_live(pid)
}

struct BindingIdentity {
    socket: String,
    pid: u32,
}

/// Remove binding records whose kernel device is gone and whose daemon is gone.
///
/// `owner` is this daemon's socket or listen address. A zero-sized device is
/// removed when its recorded pid is not a live `cubestord`, or when it belongs
/// to `owner`. A live pid from another daemon is kept. A missing sysfs entry
/// is kept.
pub fn cleanup_stale_bindings(owner: Option<&str>) {
    let Ok(entries) = fs::read_dir(BIND_DIR) else {
        return;
    };
    for entry in entries.flatten() {
        let path = entry.path();
        let Some(name) = entry.file_name().to_str().map(str::to_owned) else {
            continue;
        };
        let Some(index) = name.strip_prefix("nbd") else {
            continue;
        };
        if index.is_empty() || !index.chars().all(|c| c.is_ascii_digit()) {
            continue;
        }
        let size_path = format!("/sys/block/{name}/size");
        let is_stale = fs::read_to_string(&size_path)
            .ok()
            .and_then(|size| size.trim().parse::<u64>().ok())
            .is_some_and(|size| size == 0);
        if !is_stale {
            continue;
        }
        let Ok(text) = fs::read_to_string(&path) else {
            continue;
        };
        let Some(id) = binding_identity(&text) else {
            if owner.is_none() {
                let _ = fs::remove_file(path);
            }
            continue;
        };
        let ours = owner.is_some_and(|owner| id.socket == owner);
        if daemon_pid_alive(id.pid) && !ours {
            continue;
        }
        let _ = fs::remove_file(path);
    }
}

fn binding_identity(text: &str) -> Option<BindingIdentity> {
    let fields = split_binding_fields(text.trim_end_matches(['\n', '\r']))?;
    let (socket, pid) = match (fields.first().map(String::as_str), fields.len()) {
        (Some("1"), 5) => (fields[1].clone(), 0),
        (Some("2"), 6) => (fields[1].clone(), fields[5].parse().ok()?),
        _ => return None,
    };
    Some(BindingIdentity { socket, pid })
}

fn split_binding_fields(text: &str) -> Option<Vec<String>> {
    let mut fields = Vec::new();
    let mut current = String::new();
    let mut chars = text.chars();
    while let Some(ch) = chars.next() {
        if ch == '\\' {
            current.push(chars.next()?);
        } else if ch == '|' {
            fields.push(std::mem::take(&mut current));
        } else {
            current.push(ch);
        }
    }
    fields.push(current);
    Some(fields)
}

pub use pool::DEFAULT_CONN_BATCH;
pub use server::{NbdConfig, NbdServer};

#[cfg(test)]
mod tests {
    use super::{binding_identity, pid_is_live, proc_stat_is_live};

    #[test]
    fn binding_identity_keeps_version_1_and_records_pid() {
        let old = binding_identity("1|/run/a\\|b.sock|vol|cubestor|/data/local\n").unwrap();
        assert_eq!(old.socket, "/run/a|b.sock");
        assert_eq!(old.pid, 0);
        let current = binding_identity("2|/run/a.sock|vol|cubestor|/data/local|42\n").unwrap();
        assert_eq!(current.socket, "/run/a.sock");
        assert_eq!(current.pid, 42);
        assert!(binding_identity("2|sock|vol|plugin|dir\n").is_none());
    }

    #[test]
    fn proc_stat_rejects_zombie_and_dead_states() {
        assert!(proc_stat_is_live("123 (cubestord) S 1 123 123 0 -1"));
        assert!(proc_stat_is_live("123 (cube (1)) R 1 123 123 0 -1"));
        assert!(!proc_stat_is_live("123 (cubestord) Z 1 123 123 0 -1"));
        assert!(!proc_stat_is_live("123 (cubestord) X 1 123 123 0 -1"));
        assert!(!proc_stat_is_live("123 (cubestord) x 1 123 123 0 -1"));
        assert!(!proc_stat_is_live("malformed"));
        assert!(pid_is_live(std::process::id()));
        assert!(!pid_is_live(0));
    }
}
