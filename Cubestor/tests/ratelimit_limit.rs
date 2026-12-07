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

//! Rate limits on the real read and write paths.

use std::fs;
use std::path::PathBuf;
use std::process::Command;
use std::time::{Duration, Instant};

use cubestor::backend::local::{self, LocalBackend};
use cubestor::backend::overlay::OverlayBackend;
use cubestor::config;
use cubestor::core::{Backend, IoFlags};
use cubestor::ratelimit::{DeferGuard, RwLimit};

fn scratch(tag: &str) -> PathBuf {
    let dir = PathBuf::from(format!(
        "/tmp/cubestor-ratelimit-{}-{}-{}",
        tag,
        std::process::id(),
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    let _ = fs::remove_dir_all(&dir);
    fs::create_dir_all(&dir).unwrap();
    dir
}

fn read_n(session: &dyn cubestor::core::Session, pages: u64) -> Duration {
    let mut buf = vec![0u8; 4096];
    let _ = session.pread(&mut buf, 0, IoFlags(0));
    let started = Instant::now();
    for i in 0..pages {
        session
            .pread(&mut buf, (i % 32) * 4096, IoFlags(0))
            .unwrap();
    }
    started.elapsed()
}

#[test]
fn unlimited_reads_stay_fast() {
    let dir = scratch("fast");
    local::create(&dir, "disk", 1024 * 1024, 0, 4096).unwrap();
    let backend = LocalBackend::open(&dir, false).unwrap();
    let session = backend.open("disk", false).unwrap();
    let elapsed = read_n(session.as_ref(), 200);
    assert!(elapsed < Duration::from_millis(500), "{elapsed:?}");
    let _ = fs::remove_dir_all(&dir);
}

#[test]
fn volume_read_iops_is_per_export() {
    let dir = scratch("vol");
    local::create(&dir, "a", 1024 * 1024, 0, 4096).unwrap();
    local::create(&dir, "b", 1024 * 1024, 0, 4096).unwrap();
    let backend = LocalBackend::open_with_limits(
        &dir,
        false,
        RwLimit::new(40, 0, 0, 0),
        RwLimit::unlimited(),
    )
    .unwrap();
    let a = backend.open("a", false).unwrap();
    let b = backend.open("b", false).unwrap();
    let limited = read_n(a.as_ref(), 80);
    assert!(limited >= Duration::from_millis(700), "{limited:?}");
    assert!(limited < Duration::from_secs(4), "{limited:?}");
    let other = read_n(b.as_ref(), 40);
    assert!(
        other < Duration::from_millis(400),
        "another volume must keep its own burst, took {other:?}"
    );
    let _ = fs::remove_dir_all(&dir);
}

#[test]
fn local_read_iops_is_shared_by_every_export() {
    let dir = scratch("local");
    local::create(&dir, "a", 1024 * 1024, 0, 4096).unwrap();
    local::create(&dir, "b", 1024 * 1024, 0, 4096).unwrap();
    let backend = LocalBackend::open_with_limits(
        &dir,
        false,
        RwLimit::unlimited(),
        RwLimit::new(40, 0, 0, 0),
    )
    .unwrap();
    let a = backend.open("a", false).unwrap();
    let b = backend.open("b", false).unwrap();
    let page = vec![0x11u8; 4096];
    // A full file reports holes without reading local. Land one block first.
    a.pwrite(&page, 0, IoFlags(0)).unwrap();
    b.pwrite(&page, 0, IoFlags(0)).unwrap();
    let mut buf = vec![0u8; 4096];
    for _ in 0..40 {
        a.pread(&mut buf, 0, IoFlags(0)).unwrap();
    }
    let started = Instant::now();
    for _ in 0..40 {
        b.pread(&mut buf, 0, IoFlags(0)).unwrap();
    }
    let elapsed = started.elapsed();
    assert!(elapsed >= Duration::from_millis(700), "{elapsed:?}");
    assert!(elapsed < Duration::from_secs(4), "{elapsed:?}");
    let _ = fs::remove_dir_all(&dir);
}

#[test]
fn config_file_limit_reaches_pread() {
    let dir = scratch("cfg");
    local::create(&dir, "disk", 1024 * 1024, 0, 4096).unwrap();
    let conf = dir.join("cubestord.conf");
    fs::write(
        &conf,
        format!(
            "[frontend]\ntype = nbd\nlisten = 127.0.0.1:10809\nvol-read-iops = 40\n\n[backend]\ntype = local\ndir = {}\n",
            dir.display()
        ),
    )
    .unwrap();
    let args = vec![
        "cubestord".to_string(),
        "--config".to_string(),
        conf.display().to_string(),
    ];
    let (cfg, _) = config::load(&args).unwrap();
    let backend = config::build_backend(&cfg.backend, &cfg.volume_ratelimit).unwrap();
    let session = backend.open("disk", false).unwrap();
    let elapsed = read_n(session.as_ref(), 80);
    assert!(elapsed >= Duration::from_millis(700), "{elapsed:?}");
    let _ = fs::remove_dir_all(&dir);
}

#[test]
fn shared_read_iops_counts_cold_overlay_reads() {
    let root = scratch("shared");
    let local = root.join("local");
    let shared = root.join("shared");
    fs::create_dir_all(&local).unwrap();
    fs::create_dir_all(&shared).unwrap();
    let cli = env!("CARGO_BIN_EXE_cubestorcli");
    let run = |args: &[&str]| {
        let out = Command::new(cli).args(args).output().unwrap();
        assert!(
            out.status.success(),
            "cli {args:?}\n{}",
            String::from_utf8_lossy(&out.stderr)
        );
    };
    run(&[
        "create",
        "--size",
        "1M",
        "--dir",
        shared.to_str().unwrap(),
        "--local-dir",
        local.to_str().unwrap(),
        "--name",
        "vol",
    ]);
    {
        let backend = OverlayBackend::open(&local, &shared, false).unwrap();
        let session = backend.open("vol", false).unwrap();
        let page = vec![0x5au8; 4096];
        for i in 0..80u64 {
            session.pwrite(&page, i * 4096, IoFlags(0)).unwrap();
        }
        session.flush().unwrap();
    }
    run(&[
        "sync",
        "--local-dir",
        local.to_str().unwrap(),
        "--shared-dir",
        shared.to_str().unwrap(),
        "--name",
        "vol",
    ]);
    fs::remove_file(local.join("vol")).unwrap();
    run(&[
        "prepare",
        "--local-dir",
        local.to_str().unwrap(),
        "--shared-dir",
        shared.to_str().unwrap(),
        "--name",
        "vol",
    ]);
    let backend = OverlayBackend::open_with_limits(
        &local,
        &shared,
        false,
        0,
        0,
        false,
        RwLimit::unlimited(),
        RwLimit::unlimited(),
        RwLimit::new(40, 0, 0, 0),
    )
    .unwrap();
    let session = backend.open("vol", false).unwrap();
    let elapsed = read_n(session.as_ref(), 80);
    assert!(
        elapsed >= Duration::from_millis(700),
        "cold shared reads were not limited: {elapsed:?}"
    );
    assert!(elapsed < Duration::from_secs(5), "{elapsed:?}");
    let _ = fs::remove_dir_all(&root);
}

#[test]
fn overlay_sync_bandwidth_is_per_second_and_cli_overrides_config() {
    let root = scratch("sync-bandwidth");
    let local = root.join("local");
    let shared = root.join("shared");
    fs::create_dir_all(&local).unwrap();
    fs::create_dir_all(&shared).unwrap();
    let cli = env!("CARGO_BIN_EXE_cubestorcli");
    let run = |args: &[&str]| {
        let out = Command::new(cli).args(args).output().unwrap();
        assert!(
            out.status.success(),
            "cli {args:?}\n{}",
            String::from_utf8_lossy(&out.stderr)
        );
    };
    run(&[
        "create",
        "--size",
        "1M",
        "--dir",
        shared.to_str().unwrap(),
        "--local-dir",
        local.to_str().unwrap(),
        "--name",
        "vol",
    ]);
    {
        let backend = OverlayBackend::open(&local, &shared, false).unwrap();
        let session = backend.open("vol", false).unwrap();
        let page = vec![0x3cu8; 4096];
        for i in 0..32u64 {
            session.pwrite(&page, i * 4096, IoFlags(0)).unwrap();
        }
        session.flush().unwrap();
    }
    let config = root.join("cubestor.conf");
    fs::write(
        &config,
        format!(
            "[frontend]\ntype = nbd\nlisten = 127.0.0.1:10809\n\n[backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n\n[cli]\nsync-bandwidth = 1G\n",
            local.display(),
            shared.display()
        ),
    )
    .unwrap();
    let started = Instant::now();
    run(&[
        "--config",
        config.to_str().unwrap(),
        "overlay",
        "sync",
        "--name",
        "vol",
        "--bandwidth",
        "64K",
    ]);
    let elapsed = started.elapsed();
    assert!(
        elapsed >= Duration::from_millis(700),
        "sync bandwidth was not applied per second: {elapsed:?}"
    );
    assert!(
        elapsed < Duration::from_secs(4),
        "sync bandwidth limiter took too long: {elapsed:?}"
    );
    let _ = fs::remove_dir_all(&root);
}

#[test]
fn overlay_sync_iops_counts_each_copy_and_cli_overrides_config() {
    let root = scratch("sync-iops");
    let local = root.join("local");
    let shared = root.join("shared");
    fs::create_dir_all(&local).unwrap();
    fs::create_dir_all(&shared).unwrap();
    let cli = env!("CARGO_BIN_EXE_cubestorcli");
    let run = |args: &[&str]| {
        let out = Command::new(cli).args(args).output().unwrap();
        assert!(
            out.status.success(),
            "cli {args:?}\n{}",
            String::from_utf8_lossy(&out.stderr)
        );
    };
    run(&[
        "create",
        "--size",
        "20M",
        "--dir",
        shared.to_str().unwrap(),
        "--local-dir",
        local.to_str().unwrap(),
        "--name",
        "vol",
    ]);
    {
        let backend = OverlayBackend::open(&local, &shared, false).unwrap();
        let session = backend.open("vol", false).unwrap();
        let chunk = vec![0x3cu8; 1024 * 1024];
        for i in 0..20u64 {
            session
                .pwrite(&chunk, i * chunk.len() as u64, IoFlags(0))
                .unwrap();
        }
        session.flush().unwrap();
    }
    let config = root.join("cubestor.conf");
    fs::write(
        &config,
        format!(
            "[frontend]\ntype = nbd\nlisten = 127.0.0.1:10809\n\n[backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n\n[cli]\nsync-iops = 1\n",
            local.display(),
            shared.display()
        ),
    )
    .unwrap();
    let started = Instant::now();
    run(&[
        "--config",
        config.to_str().unwrap(),
        "sync",
        "--name",
        "vol",
        "--iops",
        "2",
    ]);
    let elapsed = started.elapsed();
    assert!(
        elapsed >= Duration::from_millis(900),
        "sync iops was not applied: {elapsed:?}"
    );
    assert!(
        elapsed < Duration::from_millis(3500),
        "sync iops ignored the command line: {elapsed:?}"
    );
    let _ = fs::remove_dir_all(&root);
}

#[test]
fn multipage_write_under_storage_iops_does_not_livelock() {
    let dir = scratch("livelock");
    local::create(&dir, "disk", 2 * 1024 * 1024, 0, 4096).unwrap();
    let backend =
        LocalBackend::open_with_limits(&dir, false, RwLimit::unlimited(), RwLimit::new(0, 0, 2, 0))
            .unwrap();
    let session = backend.open("disk", false).unwrap();
    let _defer = DeferGuard::enter();
    // Aligned writes coalesce up to 64 pages (256 KiB) per local pwrite; 192 pages
    // spans 3 local pwrite batches (> iops=2) within one request.
    let buf = vec![0xabu8; 3 * 64 * 4096];
    let started = Instant::now();
    session.pwrite(&buf, 0, IoFlags(0)).unwrap();
    assert!(
        started.elapsed() < Duration::from_millis(500),
        "a started write slept inside the request: {:?}",
        started.elapsed()
    );
    let err = session.pwrite(&buf[..4096], 0, IoFlags(0)).unwrap_err();
    assert!(err.is_throttle(), "{err:?}");
    assert!(
        started.elapsed() < Duration::from_millis(500),
        "the following write slept instead of deferring: {:?}",
        started.elapsed()
    );
    drop(_defer);
    let mut got = vec![0u8; buf.len()];
    session.pread(&mut got, 0, IoFlags(0)).unwrap();
    assert_eq!(got, buf);
    let _ = fs::remove_dir_all(&dir);
}

#[test]
fn fua_does_not_fail_after_the_data_write() {
    let dir = scratch("fua");
    local::create(&dir, "disk", 1024 * 1024, 0, 4096).unwrap();
    let backend =
        LocalBackend::open_with_limits(&dir, false, RwLimit::new(0, 0, 1, 0), RwLimit::unlimited())
            .unwrap();
    let session = backend.open("disk", false).unwrap();
    let _defer = DeferGuard::enter();
    let page = vec![0x11u8; 4096];
    let started = Instant::now();
    session.pwrite(&page, 0, IoFlags(IoFlags::FUA)).unwrap();
    assert!(started.elapsed() < Duration::from_millis(500));
    let err = session.pwrite(&page, 4096, IoFlags(0)).unwrap_err();
    assert!(err.is_throttle(), "{err:?}");
    assert!(started.elapsed() < Duration::from_millis(500));
    drop(_defer);
    let mut got = vec![0u8; 4096];
    session.pread(&mut got, 0, IoFlags(0)).unwrap();
    assert_eq!(got, page);
    let _ = fs::remove_dir_all(&dir);
}
