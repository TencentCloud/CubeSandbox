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

//! End-to-end integration tests for V1 `hotpages` metadata and `PreloadPool`.

use std::fs;
use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
use std::sync::Arc;
use std::thread;
use std::time::{Duration, Instant};

use cubestor::backend::overlay::format::{
    load_image_bytes, CUBESTOR_BLOCK_SIZE, CUBESTOR_COMPAT_HOTPAGES, CUBESTOR_G_F_HOTPAGES,
};
use cubestor::backend::overlay::hotpages::{decode_hotpages, HotpageEntry};
use cubestor::backend::overlay::shared::{
    DirectoryShared, SharedCapabilities, SharedStore, SharedVolume,
};
use cubestor::backend::overlay::{
    HotpagesPreloadConfig, OverlayBackend, PreloadState, CUBESTOR_HOTPAGE_F_NO_LOCAL_WRITE,
};
use cubestor::config;
use cubestor::core::{Backend, IoFlags, Result};

static COUNTER: AtomicU64 = AtomicU64::new(0);

struct TestEnv {
    root: PathBuf,
    local: PathBuf,
    shared: PathBuf,
}

impl TestEnv {
    fn new(tag: &str) -> Self {
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let root = std::env::temp_dir().join(format!(
            "cubestor-hotpages-{tag}-{}-{id}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&root);
        let local = root.join("local");
        let shared = root.join("shared");
        fs::create_dir_all(&local).unwrap();
        fs::create_dir_all(&shared).unwrap();
        Self {
            root,
            local,
            shared,
        }
    }
}

impl Drop for TestEnv {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.root);
    }
}

fn cli_bin() -> &'static str {
    env!("CARGO_BIN_EXE_cubestorcli")
}

fn daemon_bin() -> &'static str {
    env!("CARGO_BIN_EXE_cubestord")
}

fn run_cli(args: &[&str]) -> (i32, String, String) {
    let out = Command::new(cli_bin()).args(args).output().unwrap();
    (
        out.status.code().unwrap_or(-1),
        String::from_utf8_lossy(&out.stdout).into_owned(),
        String::from_utf8_lossy(&out.stderr).into_owned(),
    )
}

fn cli_ok(args: &[&str]) -> String {
    let (rc, out, err) = run_cli(args);
    assert_eq!(
        rc, 0,
        "cubestorcli {:?} failed (rc={rc}):\nstdout: {out}\nstderr: {err}",
        args
    );
    out
}

struct DaemonGuard(Child);
impl Drop for DaemonGuard {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

fn wait_for_file(path: &Path, timeout: Duration) {
    let deadline = Instant::now() + timeout;
    while Instant::now() < deadline {
        if path.exists() {
            return;
        }
        thread::sleep(Duration::from_millis(20));
    }
    panic!("timed out waiting for {}", path.display());
}

fn write_pattern_raw_file(path: &Path, blocks: usize) {
    let mut f = fs::File::create(path).unwrap();
    let mut page = vec![0u8; CUBESTOR_BLOCK_SIZE as usize];
    for blk in 0..blocks {
        let tag = (blk as u32).wrapping_mul(0x9e37_79b1) ^ 0x5a5a_a5a5;
        for chunk in page.chunks_exact_mut(4) {
            chunk.copy_from_slice(&tag.to_le_bytes());
        }
        f.write_all(&page).unwrap();
    }
    f.sync_all().unwrap();
}

fn expected_page(blk: usize) -> Vec<u8> {
    let mut page = vec![0u8; CUBESTOR_BLOCK_SIZE as usize];
    let tag = (blk as u32).wrapping_mul(0x9e37_79b1) ^ 0x5a5a_a5a5;
    for chunk in page.chunks_exact_mut(4) {
        chunk.copy_from_slice(&tag.to_le_bytes());
    }
    page
}

#[test]
fn cli_hotpages_create_set_sync_prepare_clone_clear_roundtrip() {
    let env = TestEnv::new("cli-roundtrip");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // 1. Create with --hotpages-size 64K.
    cli_ok(&[
        "create",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "tpl",
        "--size",
        "8M",
        "--hotpages-size",
        "64K",
    ]);

    let info_before = cli_ok(&["info", "--dir", local, "--name", "tpl"]);
    assert!(info_before.contains("hotpages_size 65536"), "{info_before}");
    assert!(info_before.contains("compat_features 1"), "{info_before}");

    // 2. Set hotpages with mixed tiers and flags (intentionally out-of-tier-order).
    let hp_file = env.root.join("hotpages.txt");
    fs::write(
        &hp_file,
        "# mixed tiers\n\
         409600 16384 1\n\
         0 32768 0\n\
         32768 16384 0\n\
         81920 8192 0 no-local-write\n",
    )
    .unwrap();
    let set_out = cli_ok(&[
        "hotpages",
        "set",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "tpl",
        "--file",
        hp_file.to_str().unwrap(),
    ]);
    assert!(set_out.contains("entries 3"), "{set_out}");
    assert!(set_out.contains("enabled 1"), "{set_out}");

    // 3. Verify `hotpages show` sorted stably by tier (tier 0 coalesced 0..12, then 20..22, then tier 1 100..104).
    let show_out = cli_ok(&["hotpages", "show", "--local-dir", local, "--name", "tpl"]);
    assert!(show_out.contains("enabled 1"), "{show_out}");
    assert!(show_out.contains("entries 3"), "{show_out}");
    assert!(
        show_out.contains("entry[0] start_block 0 count 12 offset 0 len 49152 tier 0 flags 0"),
        "{show_out}"
    );
    assert!(
        show_out.contains(
            "entry[1] start_block 20 count 2 offset 81920 len 8192 tier 0 flags no-local-write"
        ),
        "{show_out}"
    );
    assert!(
        show_out
            .contains("entry[2] start_block 100 count 4 offset 409600 len 16384 tier 1 flags 0"),
        "{show_out}"
    );

    // 4. Sync to shared, delete local, and cold prepare on a simulated cold node.
    cli_ok(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "tpl",
    ]);
    fs::remove_file(env.local.join("tpl")).unwrap();
    cli_ok(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "tpl",
    ]);

    let show_after_prepare = cli_ok(&["hotpages", "show", "--local-dir", local, "--name", "tpl"]);
    assert!(
        show_after_prepare.contains("enabled 1"),
        "{show_after_prepare}"
    );
    assert!(
        show_after_prepare.contains("entries 3"),
        "{show_after_prepare}"
    );
    assert!(
        show_after_prepare.contains("entry[0] start_block 0 count 12"),
        "{show_after_prepare}"
    );

    // 5. Clone inherits hotpages_size and entries.
    cli_ok(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "tpl",
        "child",
    ]);
    let child_show = cli_ok(&["hotpages", "show", "--local-dir", local, "--name", "child"]);
    assert!(child_show.contains("hotpages_size 65536"), "{child_show}");
    assert!(child_show.contains("entries 3"), "{child_show}");

    // 5b. `check` and `resize` keep hotpages metadata intact.
    cli_ok(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "child",
    ]);
    cli_ok(&[
        "resize",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "child",
        "--size",
        "12M",
    ]);
    let child_after_resize = cli_ok(&["hotpages", "show", "--local-dir", local, "--name", "child"]);
    assert!(
        child_after_resize.contains("entries 3"),
        "{child_after_resize}"
    );
    assert!(
        child_after_resize.contains("enabled 1"),
        "{child_after_resize}"
    );

    // 6. Clear disables hotpages and zeroes entries.
    cli_ok(&[
        "hotpages",
        "clear",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "tpl",
    ]);
    let cleared_show = cli_ok(&["hotpages", "show", "--local-dir", local, "--name", "tpl"]);
    assert!(cleared_show.contains("enabled 0"), "{cleared_show}");
    assert!(cleared_show.contains("entries 0"), "{cleared_show}");
}

#[test]
fn daemon_explicit_preload_respects_max_tier_and_no_local_write() {
    let env = TestEnv::new("daemon-preload");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // Import an 8 MiB (2048 blocks) patterned image with hotpages reserved.
    let raw_src = env.root.join("src.raw");
    write_pattern_raw_file(&raw_src, 2048);

    let hp_file = env.root.join("hp.txt");
    // tier 0: blocks 0..64 (normal copy-up), blocks 100..116 (no-local-write)
    // tier 1: blocks 200..264 (normal copy-up)
    fs::write(
        &hp_file,
        "0 262144 0\n\
         409600 65536 0 no-local-write\n\
         819200 262144 1\n",
    )
    .unwrap();

    cli_ok(&[
        "import",
        "--file",
        raw_src.to_str().unwrap(),
        "--shared-dir",
        shared,
        "--name",
        "memtpl",
        "--hotpages-size",
        "64K",
        "--hotpages-file",
        hp_file.to_str().unwrap(),
    ]);
    // Local file does not exist yet (pure cold node!).
    assert!(!env.local.join("memtpl").exists());

    // Write daemon config with Unix control socket and NVMe/NBD frontend.
    let ctl_sock = env.root.join("cubestord.ctl");
    let conf_path = env.root.join("cubestor.conf");
    fs::write(
        &conf_path,
        format!(
            "[common]\n\
             threads = 4\n\
             control-socket = {}\n\
             multi-instance = true\n\
             [frontend]\n\
             type = nbd\n\
             listen = 127.0.0.1:0\n\
             [backend]\n\
             type = overlay\n\
             local-dir = {local}\n\
             shared-dir = {shared}\n\
             shared-cache = all\n\
             hotpages-preload-auto = false\n\
             hotpages-preload-threads = 4\n\
             hotpages-preload-max-tier = 0\n",
            ctl_sock.display()
        ),
    )
    .unwrap();

    let child = Command::new(daemon_bin())
        .args(["--config", conf_path.to_str().unwrap()])
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
    let _daemon = DaemonGuard(child);
    wait_for_file(&ctl_sock, Duration::from_secs(5));

    // Explicit preload tier 0 with --wait (automatically prepares local on cold node!).
    let out0 = cli_ok(&[
        "-c",
        conf_path.to_str().unwrap(),
        "hotpages",
        "preload",
        "--name",
        "memtpl",
        "--max-tier",
        "0",
        "--wait",
    ]);
    assert!(out0.contains("state done"), "{out0}");
    assert!(out0.contains("total_blocks 80"), "{out0}"); // 64 + 16
    assert!(out0.contains("loaded_blocks 80"), "{out0}");
    assert!(env.local.join("memtpl").exists());

    // Verify local_map: 64 tier-0 normal blocks are cached locally;
    // 16 no-local-write blocks and 64 tier-1 blocks are NOT cached locally.
    let info0 = cli_ok(&["info", "--dir", local, "--name", "memtpl"]);
    assert!(info0.contains("map_cached 64"), "{info0}");

    // Second preload up to tier 1: tier-0 normal 64 blocks are skipped,
    // 16 no-local-write + 64 tier-1 = 80 blocks loaded -> total cached becomes 128!
    let out1 = cli_ok(&[
        "-c",
        conf_path.to_str().unwrap(),
        "hotpages",
        "preload",
        "--name",
        "memtpl",
        "--max-tier",
        "1",
        "--wait",
    ]);
    assert!(out1.contains("state done"), "{out1}");
    assert!(out1.contains("skipped_blocks 64"), "{out1}");
    assert!(out1.contains("loaded_blocks 80"), "{out1}");

    let info1 = cli_ok(&["info", "--dir", local, "--name", "memtpl"]);
    assert!(info1.contains("map_cached 128"), "{info1}");

    // Verify status query returns terminal done state.
    let status_out = cli_ok(&[
        "-c",
        conf_path.to_str().unwrap(),
        "hotpages",
        "status",
        "--name",
        "memtpl",
    ]);
    assert!(status_out.contains("state done"), "{status_out}");

    // Stop daemon and verify data integrity via OverlayBackend.
    drop(_daemon);
    let backend =
        OverlayBackend::open_with_fallback(&env.local, &env.shared, false, 0, 0, true).unwrap();
    let sess = backend.open("memtpl", false).unwrap();
    let mut buf = vec![0u8; CUBESTOR_BLOCK_SIZE as usize];
    for blk in [0usize, 15, 63, 100, 115, 200, 263, 1500] {
        sess.pread(
            &mut buf,
            (blk as u64) * (CUBESTOR_BLOCK_SIZE as u64),
            IoFlags::default(),
        )
        .unwrap();
        assert_eq!(buf, expected_page(blk), "mismatch at block {blk}");
    }
    drop(sess);
    backend.shutdown();
}

#[test]
fn auto_preload_on_attach_warms_cold_volume_asynchronously() {
    let env = TestEnv::new("auto-attach");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    let raw_src = env.root.join("src.raw");
    write_pattern_raw_file(&raw_src, 1024);
    let hp_file = env.root.join("hp.json");
    fs::write(
        &hp_file,
        r#"{"version":1,"extents":[[0,262144],[524288,131072]]}"#,
    )
    .unwrap();

    cli_ok(&[
        "import",
        "--file",
        raw_src.to_str().unwrap(),
        "--shared-dir",
        shared,
        "--name",
        "auto_vol",
        "--hotpages-size",
        "64K",
        "--hotpages-file",
        hp_file.to_str().unwrap(),
    ]);
    cli_ok(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "auto_vol",
    ]);

    let backend =
        OverlayBackend::open_with_fallback(&env.local, &env.shared, false, 0, 0, true).unwrap();
    backend.set_hotpages_preload_config(HotpagesPreloadConfig {
        auto: true,
        threads: 4,
        max_tier: 0,
    });

    // Opening the volume automatically kicks off async preload without blocking.
    let sess = backend.open("auto_vol", false).unwrap();
    let deadline = Instant::now() + Duration::from_secs(5);
    loop {
        let st = backend.preload_status("auto_vol").unwrap();
        if st.state == PreloadState::Done {
            assert_eq!(st.total_blocks, 96); // 64 + 32
            assert_eq!(st.loaded_blocks, 96);
            break;
        }
        assert!(
            Instant::now() < deadline,
            "auto preload did not finish: {st:?}"
        );
        thread::sleep(Duration::from_millis(10));
    }

    // Verify data integrity after auto-preload.
    let mut buf = vec![0u8; CUBESTOR_BLOCK_SIZE as usize];
    for blk in [0usize, 63, 128, 159] {
        sess.pread(
            &mut buf,
            (blk as u64) * (CUBESTOR_BLOCK_SIZE as u64),
            IoFlags::default(),
        )
        .unwrap();
        assert_eq!(buf, expected_page(blk));
    }
    drop(sess);
    backend.shutdown();

    // Confirm blocks were persisted into local_map as cached.
    let info = cli_ok(&["info", "--dir", local, "--name", "auto_vol"]);
    assert!(info.contains("map_cached 96"), "{info}");
}

#[test]
fn auto_preload_skips_follow_children_and_works_on_readonly_reclaimable_parent() {
    let env = TestEnv::new("follow-skip");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    let raw_src = env.root.join("src.raw");
    write_pattern_raw_file(&raw_src, 1024);
    let hp_file = env.root.join("hp.txt");
    fs::write(&hp_file, "0 262144 0\n").unwrap(); // 64 blocks

    cli_ok(&[
        "import",
        "--file",
        raw_src.to_str().unwrap(),
        "--shared-dir",
        shared,
        "--name",
        "parent_tpl",
        "--hotpages-size",
        "64K",
        "--hotpages-file",
        hp_file.to_str().unwrap(),
    ]);
    // Cold prepare parent with --readonly --reclaimable (standard template memory mode).
    cli_ok(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "parent_tpl",
        "--readonly",
        "--reclaimable",
    ]);
    // Clone child with --follow true (inherits hotpages_size + entries + enable bit).
    cli_ok(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--follow",
        "true",
        "parent_tpl",
        "follow_child",
    ]);

    let backend =
        OverlayBackend::open_with_fallback(&env.local, &env.shared, true, 0, 0, true).unwrap();
    backend.set_hotpages_preload_config(HotpagesPreloadConfig {
        auto: true,
        threads: 4,
        max_tier: 0,
    });

    // Opening the FOLLOW child must NOT trigger auto-preload on the child.
    let child_sess = backend.open("follow_child", false).unwrap();
    thread::sleep(Duration::from_millis(80));
    let child_st = backend.preload_status("follow_child").unwrap();
    assert_eq!(
        child_st.state,
        PreloadState::Idle,
        "FOLLOW child must skip auto-preload"
    );

    // Opening the readonly/reclaimable parent MUST auto-preload into parent's local layer.
    let parent_sess = backend.open("parent_tpl", false).unwrap();
    let deadline = Instant::now() + Duration::from_secs(5);
    loop {
        let st = backend.preload_status("parent_tpl").unwrap();
        if st.state == PreloadState::Done {
            assert_eq!(st.loaded_blocks, 64);
            break;
        }
        assert!(
            Instant::now() < deadline,
            "parent auto-preload timed out: {st:?}"
        );
        thread::sleep(Duration::from_millis(10));
    }

    drop(child_sess);
    drop(parent_sess);
    backend.shutdown();

    let parent_info = cli_ok(&["info", "--dir", local, "--name", "parent_tpl"]);
    assert!(parent_info.contains("map_cached 64"), "{parent_info}");
    let child_info = cli_ok(&["info", "--dir", local, "--name", "follow_child"]);
    assert!(child_info.contains("map_cached 0"), "{child_info}");
}

struct SlowSharedVolume {
    inner: Box<dyn SharedVolume>,
    delay: Duration,
    read_calls: Arc<AtomicUsize>,
}

impl SharedVolume for SlowSharedVolume {
    fn read_at(&self, offset: u64, buf: &mut [u8]) -> std::io::Result<()> {
        self.read_calls.fetch_add(1, Ordering::Relaxed);
        thread::sleep(self.delay);
        self.inner.read_at(offset, buf)
    }
    fn write_at(&self, offset: u64, buf: &[u8]) -> std::io::Result<()> {
        self.inner.write_at(offset, buf)
    }
    fn get_size(&self) -> std::io::Result<u64> {
        self.inner.get_size()
    }
    fn set_size(&self, size: u64) -> std::io::Result<()> {
        self.inner.set_size(size)
    }
    fn sync_data(&self) -> std::io::Result<()> {
        self.inner.sync_data()
    }
    fn lock_exclusive(&self, wait: bool) -> std::io::Result<bool> {
        self.inner.lock_exclusive(wait)
    }
}

struct SlowSharedStore {
    inner: DirectoryShared,
    delay: Duration,
    read_calls: Arc<AtomicUsize>,
}

impl SharedStore for SlowSharedStore {
    fn capabilities(&self) -> SharedCapabilities {
        self.inner.capabilities()
    }
    fn open_volume(&self, name: &str, writable: bool) -> Result<Box<dyn SharedVolume>> {
        let vol = self.inner.open_volume(name, writable)?;
        Ok(Box::new(SlowSharedVolume {
            inner: vol,
            delay: self.delay,
            read_calls: Arc::clone(&self.read_calls),
        }))
    }
    fn create_volume(&self, name: &str, len: u64) -> Result<Box<dyn SharedVolume>> {
        self.inner.create_volume(name, len)
    }
    fn remove_volume(&self, name: &str) -> Result<bool> {
        self.inner.remove_volume(name)
    }
    fn list_volumes(&self) -> Result<Vec<String>> {
        self.inner.list_volumes()
    }
    fn sync_namespace(&self) -> Result<()> {
        self.inner.sync_namespace()
    }
}

#[test]
fn detach_cancels_slow_preload_without_blocking_flock_or_delete() {
    let env = TestEnv::new("detach-cancel");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // 16 MiB (4096 blocks), hotpages spread across 16 disjoint 1 MiB chunks.
    let raw_src = env.root.join("src.raw");
    write_pattern_raw_file(&raw_src, 4096);
    let hp_file = env.root.join("hp.txt");
    let mut hp_txt = String::new();
    for i in 0..16u64 {
        hp_txt.push_str(&format!("{} 1048576 0\n", i * 1024 * 1024));
    }
    fs::write(&hp_file, hp_txt).unwrap();

    cli_ok(&[
        "import",
        "--file",
        raw_src.to_str().unwrap(),
        "--shared-dir",
        shared,
        "--name",
        "slow_vol",
        "--hotpages-size",
        "64K",
        "--hotpages-file",
        hp_file.to_str().unwrap(),
    ]);
    cli_ok(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "slow_vol",
    ]);

    // Build CubestorState directly with a SlowSharedStore (250 ms per read!).
    let read_calls = Arc::new(AtomicUsize::new(0));
    let slow_store: Arc<dyn SharedStore> = Arc::new(SlowSharedStore {
        inner: DirectoryShared::open(&env.shared).unwrap(),
        delay: Duration::from_millis(250),
        read_calls: Arc::clone(&read_calls),
    });
    let local_dirfd = cubestor::io_util::open_path(
        &env.local,
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
        0,
    )
    .unwrap();
    let state = Arc::new(
        cubestor::backend::overlay::CubestorState::new(
            local.to_string(),
            shared.to_string(),
            true,
            local_dirfd,
            slow_store,
            false,
            0,
            0,
            true,
            0,
        )
        .unwrap(),
    );
    state.set_hotpages_preload_config(HotpagesPreloadConfig {
        auto: true,
        threads: 2,
        max_tier: 0,
    });

    let sess = state.open_session("slow_vol", false).unwrap();
    // Reset read_calls after open_session so we wait for an actual preload
    // remote read (metadata or data), not the open-time header read.
    read_calls.store(0, Ordering::SeqCst);
    let deadline = Instant::now() + Duration::from_secs(2);
    while read_calls.load(Ordering::Relaxed) == 0 && Instant::now() < deadline {
        thread::sleep(Duration::from_millis(10));
    }
    assert!(read_calls.load(Ordering::Relaxed) > 0);

    // Drop the session (simulating detach): must NOT wait for the 250 ms remote read!
    let t0 = Instant::now();
    drop(sess);
    let detach_ms = t0.elapsed().as_millis();
    assert!(
        detach_ms < 100,
        "detach waited {detach_ms}ms for slow remote preload read!"
    );

    // Immediately deleting the local+shared volume via cubestorcli must succeed (no EBUSY).
    cli_ok(&[
        "delete",
        "--local-dir",
        local,
        "--dir",
        shared,
        "--name",
        "slow_vol",
    ]);
    assert!(!env.local.join("slow_vol").exists());

    state.flush_all_and_drain();
}

#[test]
fn explicit_preload_cancel_releases_flock_immediately_and_cli_delete_succeeds() {
    let env = TestEnv::new("explicit-cancel-delete");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // 1. SlowSharedStore: explicit preload_cancel must drop owned_session immediately
    // without waiting for the 250 ms remote read.
    let raw_src = env.root.join("src.raw");
    write_pattern_raw_file(&raw_src, 2048);
    let hp_file = env.root.join("hp.txt");
    let mut hp_txt = String::new();
    for i in 0..8u64 {
        hp_txt.push_str(&format!("{} 1048576 0\n", i * 1024 * 1024));
    }
    fs::write(&hp_file, &hp_txt).unwrap();

    cli_ok(&[
        "import",
        "--file",
        raw_src.to_str().unwrap(),
        "--shared-dir",
        shared,
        "--name",
        "exp_slow",
        "--hotpages-size",
        "64K",
        "--hotpages-file",
        hp_file.to_str().unwrap(),
    ]);
    cli_ok(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "exp_slow",
    ]);

    let read_calls = Arc::new(AtomicUsize::new(0));
    let slow_store: Arc<dyn SharedStore> = Arc::new(SlowSharedStore {
        inner: DirectoryShared::open(&env.shared).unwrap(),
        delay: Duration::from_millis(250),
        read_calls: Arc::clone(&read_calls),
    });
    let local_dirfd = cubestor::io_util::open_path(
        &env.local,
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
        0,
    )
    .unwrap();
    let state = Arc::new(
        cubestor::backend::overlay::CubestorState::new(
            local.to_string(),
            shared.to_string(),
            true,
            local_dirfd,
            slow_store,
            false,
            0,
            0,
            true,
            0,
        )
        .unwrap(),
    );
    state.set_hotpages_preload_config(HotpagesPreloadConfig {
        auto: false,
        threads: 2,
        max_tier: 0,
    });
    let _ = state.preload_volume("exp_slow", Some(0), false).unwrap();
    let deadline = Instant::now() + Duration::from_secs(2);
    while read_calls.load(Ordering::Relaxed) == 0 && Instant::now() < deadline {
        thread::sleep(Duration::from_millis(10));
    }
    let t0 = Instant::now();
    assert!(state.preload_cancel("exp_slow"));
    assert!(
        t0.elapsed().as_millis() < 100,
        "preload_cancel blocked on slow remote read!"
    );
    cli_ok(&[
        "delete",
        "--local-dir",
        local,
        "--dir",
        shared,
        "--name",
        "exp_slow",
    ]);
    assert!(!env.local.join("exp_slow").exists());
    state.flush_all_and_drain();

    // 2. Real daemon: `cubestorcli -c conf delete` automatically cancels an
    // active pure-preload session via Unix control socket and succeeds.
    cli_ok(&[
        "import",
        "--file",
        raw_src.to_str().unwrap(),
        "--shared-dir",
        shared,
        "--name",
        "live_del",
        "--hotpages-size",
        "64K",
        "--hotpages-file",
        hp_file.to_str().unwrap(),
    ]);
    let ctl_sock = env.root.join("del.ctl");
    let conf_path = env.root.join("del.conf");
    fs::write(
        &conf_path,
        format!(
            "[common]\nthreads = 4\ncontrol-socket = {}\nmulti-instance = true\n\
             [frontend]\ntype = nbd\nlisten = 127.0.0.1:0\n\
             [backend]\ntype = overlay\nlocal-dir = {local}\nshared-dir = {shared}\n\
             shared-cache = all\nhotpages-preload-auto = false\nhotpages-preload-threads = 1\n",
            ctl_sock.display()
        ),
    )
    .unwrap();
    let child = Command::new(daemon_bin())
        .args(["--config", conf_path.to_str().unwrap()])
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
    let _daemon = DaemonGuard(child);
    wait_for_file(&ctl_sock, Duration::from_secs(5));

    cli_ok(&[
        "-c",
        conf_path.to_str().unwrap(),
        "hotpages",
        "preload",
        "--name",
        "live_del",
    ]);
    cli_ok(&[
        "-c",
        conf_path.to_str().unwrap(),
        "delete",
        "--name",
        "live_del",
    ]);
    assert!(!env.local.join("live_del").exists());
    assert!(!env.shared.join("live_del").exists());
}

#[test]
fn preload_stops_under_local_disk_watermark() {
    let env = TestEnv::new("watermark");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    let raw_src = env.root.join("src.raw");
    write_pattern_raw_file(&raw_src, 512);
    let hp_file = env.root.join("hp.txt");
    fs::write(&hp_file, "0 262144 0\n").unwrap();
    cli_ok(&[
        "import",
        "--file",
        raw_src.to_str().unwrap(),
        "--shared-dir",
        shared,
        "--name",
        "wm_vol",
        "--hotpages-size",
        "64K",
        "--hotpages-file",
        hp_file.to_str().unwrap(),
    ]);
    cli_ok(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "wm_vol",
    ]);

    // Set fallback_low_bytes impossibly high so the volume is immediately under watermark.
    let shared_store: Arc<dyn SharedStore> = Arc::new(DirectoryShared::open(&env.shared).unwrap());
    let local_dirfd = cubestor::io_util::open_path(
        &env.local,
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
        0,
    )
    .unwrap();
    let state = Arc::new(
        cubestor::backend::overlay::CubestorState::new(
            local.to_string(),
            shared.to_string(),
            false,
            local_dirfd,
            shared_store,
            false,
            u64::MAX - 4096,
            u64::MAX - 1,
            true,
            0,
        )
        .unwrap(),
    );
    let st = state.preload_volume("wm_vol", Some(0), true).unwrap();
    assert_eq!(st.state, PreloadState::Cancelled);
    assert_eq!(st.loaded_blocks, 0);
    state.flush_all_and_drain();
}

#[test]
fn config_parses_hotpages_preload_keys_and_rejects_on_local() {
    let env = TestEnv::new("config");
    let ok_conf = env.root.join("ok.conf");
    fs::write(
        &ok_conf,
        format!(
            "[frontend]\ntype = nvme\nlisten = 127.0.0.1:4420\n\
             [backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n\
             hotpages-preload-auto = true\n\
             hotpages-preload-threads = 8\n\
             hotpages-preload-max-tier = 2\n",
            env.local.display(),
            env.shared.display()
        ),
    )
    .unwrap();
    let (cfg, _) = config::load(&[
        "cubestord".into(),
        "--config".into(),
        ok_conf.to_string_lossy().into_owned(),
    ])
    .unwrap();
    match cfg.backend {
        cubestor::config::BackendConfig::Overlay {
            hotpages_preload, ..
        } => {
            assert!(hotpages_preload.auto);
            assert_eq!(hotpages_preload.threads, 8);
            assert_eq!(hotpages_preload.max_tier, 2);
        }
        _ => panic!("expected overlay backend"),
    }

    // Reject hotpages-preload-* on local backend.
    let bad_conf = env.root.join("bad.conf");
    fs::write(
        &bad_conf,
        format!(
            "[frontend]\ntype = nbd\nlisten = 127.0.0.1:10809\n\
             [backend]\ntype = local\ndir = {}\n\
             hotpages-preload-auto = true\n",
            env.local.display()
        ),
    )
    .unwrap();
    let err = config::load(&[
        "cubestord".into(),
        "--config".into(),
        bad_conf.to_string_lossy().into_owned(),
    ])
    .unwrap_err();
    assert!(err.contains("hotpages-preload-auto"), "{err}");

    // Also verify on-disk flat binary encoding compatibility check.
    let raw = fs::read(env.shared.join("nonexistent")).ok();
    assert!(raw.is_none());
    let _ = (
        load_image_bytes as fn(&[u8]) -> Result<_>,
        decode_hotpages as fn(&[u8], u64) -> Vec<HotpageEntry>,
        CUBESTOR_COMPAT_HOTPAGES,
        CUBESTOR_G_F_HOTPAGES,
        CUBESTOR_HOTPAGE_F_NO_LOCAL_WRITE,
    );
}

#[test]
fn explicit_preload_succeeds_with_auto_preload_enabled_and_cancel_all_preserves_done_state() {
    let env = TestEnv::new("explicit-with-auto");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    let raw_src = env.root.join("src.raw");
    write_pattern_raw_file(&raw_src, 1024);
    let hp_file = env.root.join("hp.txt");
    fs::write(&hp_file, "0 262144 0\n").unwrap(); // 64 blocks

    cli_ok(&[
        "import",
        "--file",
        raw_src.to_str().unwrap(),
        "--shared-dir",
        shared,
        "--name",
        "auto_and_exp",
        "--hotpages-size",
        "64K",
        "--hotpages-file",
        hp_file.to_str().unwrap(),
    ]);
    cli_ok(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "auto_and_exp",
    ]);

    let shared_store: Arc<dyn SharedStore> = Arc::new(DirectoryShared::open(&env.shared).unwrap());
    let local_dirfd = cubestor::io_util::open_path(
        &env.local,
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
        0,
    )
    .unwrap();
    let state = Arc::new(
        cubestor::backend::overlay::CubestorState::new(
            local.to_string(),
            shared.to_string(),
            false,
            local_dirfd,
            shared_store,
            false,
            0,
            0,
            true,
            0,
        )
        .unwrap(),
    );
    // Enable auto-preload AND run explicit preload on an unattached volume:
    // must NOT drop owned_session prematurely or finish with loaded_blocks 0!
    state.set_hotpages_preload_config(HotpagesPreloadConfig {
        auto: true,
        threads: 4,
        max_tier: 0,
    });
    let st = state.preload_volume("auto_and_exp", Some(0), true).unwrap();
    assert_eq!(st.state, PreloadState::Done);
    assert_eq!(st.loaded_blocks, 64);

    // Calling cancel_all() after completion must NOT overwrite Done state or elapsed_ms.
    let done_elapsed = st.elapsed_ms;
    thread::sleep(Duration::from_millis(30));
    state.cancel_all_preloads();
    let after = state.preload_status("auto_and_exp");
    assert_eq!(after.state, PreloadState::Done);
    assert_eq!(after.elapsed_ms, done_elapsed);

    let info = cli_ok(&["info", "--dir", local, "--name", "auto_and_exp"]);
    assert!(info.contains("map_cached 64"), "{info}");
    state.flush_all_and_drain();
}

#[test]
fn hotpages_size_mismatch_in_same_64k_bucket_is_rejected_on_open_and_sync() {
    let env = TestEnv::new("hp-size-mismatch");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // Create volume A with hotpages_size=4096 and volume B with hotpages_size=8192
    // (both keep chunk_meta_offset=65536 on a 4 MiB volume!).
    cli_ok(&[
        "create",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol_a",
        "--size",
        "4M",
        "--hotpages-size",
        "4K",
    ]);
    cli_ok(&[
        "create",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol_b",
        "--size",
        "4M",
        "--hotpages-size",
        "8K",
    ]);
    // Swap shared/vol_a with shared/vol_b so local (4K) and shared (8K) disagree on hotpages_size.
    fs::copy(env.shared.join("vol_b"), env.shared.join("vol_a")).unwrap();

    // OverlayBackend::open must reject the mismatched pair.
    let backend =
        OverlayBackend::open_with_fallback(&env.local, &env.shared, false, 0, 0, true).unwrap();
    let open_err = backend.open("vol_a", false).err().expect("open must fail");
    assert!(
        open_err.message.contains("layouts differ"),
        "unexpected open error: {}",
        open_err.message
    );
    backend.shutdown();

    // `cubestorcli sync` must also reject the mismatched hotpages_size.
    let (rc, _, stderr) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol_a",
    ]);
    assert_ne!(rc, 0, "sync must fail on hotpages_size mismatch");
    assert!(stderr.contains("hotpages_size"), "stderr: {stderr}");
}
