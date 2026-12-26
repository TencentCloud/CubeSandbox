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

//! Release-mode benchmark comparing cold-start latency and hot-volume I/O
//! isolation with and without Cubestor `hotpages` preloading.
//!
//! Run with:
//!   cargo run --release --example bench_hotpages

use std::fs;
use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::Arc;
use std::thread;
use std::time::{Duration, Instant};

use cubestor::backend::overlay::format::CUBESTOR_BLOCK_SIZE;
use cubestor::backend::overlay::shared::{
    DirectoryShared, SharedCapabilities, SharedStore, SharedVolume,
};
use cubestor::backend::overlay::{CubestorState, HotpagesPreloadConfig, PreloadState};
use cubestor::core::Result;

struct LatencySharedVolume {
    inner: Box<dyn SharedVolume>,
    rtt: Duration,
    read_ops: Arc<AtomicUsize>,
    read_bytes: Arc<AtomicUsize>,
}

impl SharedVolume for LatencySharedVolume {
    fn read_at(&self, offset: u64, buf: &mut [u8]) -> std::io::Result<()> {
        self.read_ops.fetch_add(1, Ordering::Relaxed);
        self.read_bytes.fetch_add(buf.len(), Ordering::Relaxed);
        if !self.rtt.is_zero() {
            thread::sleep(self.rtt);
        }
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

struct LatencySharedStore {
    inner: DirectoryShared,
    rtt: Duration,
    read_ops: Arc<AtomicUsize>,
    read_bytes: Arc<AtomicUsize>,
}

impl SharedStore for LatencySharedStore {
    fn capabilities(&self) -> SharedCapabilities {
        self.inner.capabilities()
    }
    fn open_volume(&self, name: &str, writable: bool) -> Result<Box<dyn SharedVolume>> {
        let vol = self.inner.open_volume(name, writable)?;
        Ok(Box::new(LatencySharedVolume {
            inner: vol,
            rtt: self.rtt,
            read_ops: Arc::clone(&self.read_ops),
            read_bytes: Arc::clone(&self.read_bytes),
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

fn cli_path() -> PathBuf {
    let exe = std::env::current_exe().unwrap();
    exe.parent().unwrap().parent().unwrap().join("cubestorcli")
}

fn run_cli(args: &[&str]) {
    let out = Command::new(cli_path()).args(args).output().unwrap();
    assert!(
        out.status.success(),
        "cubestorcli {:?} failed: {}",
        args,
        String::from_utf8_lossy(&out.stderr)
    );
}

fn percentile(sorted: &[u64], pct: f64) -> u64 {
    if sorted.is_empty() {
        return 0;
    }
    let idx = ((sorted.len() as f64 * pct).ceil() as usize)
        .saturating_sub(1)
        .min(sorted.len() - 1);
    sorted[idx]
}

fn build_workload_ranges(
    num_ranges: usize,
    blocks_per_range: usize,
    stride_blocks: usize,
) -> Vec<(usize, usize)> {
    let mut out = Vec::with_capacity(num_ranges);
    for i in 0..num_ranges {
        out.push((i * stride_blocks, blocks_per_range));
    }
    out
}

fn setup_template_volume(root: &Path, name: &str, total_blocks: usize, ranges: &[(usize, usize)]) {
    let shared = root.join("shared");
    fs::create_dir_all(&shared).unwrap();
    let raw_src = root.join(format!("{name}.raw"));
    {
        let mut f = fs::File::create(&raw_src).unwrap();
        let page = vec![0x5Au8; CUBESTOR_BLOCK_SIZE as usize];
        for _ in 0..total_blocks {
            f.write_all(&page).unwrap();
        }
        f.sync_all().unwrap();
    }
    let hp_file = root.join(format!("{name}.hp"));
    {
        let mut f = fs::File::create(&hp_file).unwrap();
        for &(sb, cnt) in ranges {
            writeln!(
                f,
                "{} {} 0",
                (sb as u64) * (CUBESTOR_BLOCK_SIZE as u64),
                (cnt as u64) * (CUBESTOR_BLOCK_SIZE as u64)
            )
            .unwrap();
        }
    }
    run_cli(&[
        "import",
        "--file",
        raw_src.to_str().unwrap(),
        "--shared-dir",
        shared.to_str().unwrap(),
        "--name",
        name,
        "--hotpages-size",
        "64K",
        "--hotpages-file",
        hp_file.to_str().unwrap(),
    ]);
    let _ = fs::remove_file(&raw_src);
}

#[allow(clippy::too_many_arguments)]
fn run_cold_restore_case(
    root: &Path,
    vol_name: &str,
    ranges: &[(usize, usize)],
    rtt_ms: u64,
    mode: &str,
    preload_threads: usize,
    restore_headstart_ms: u64,
    guest_concurrency: usize,
) {
    let local = root.join(format!("local-{mode}-{rtt_ms}ms-{guest_concurrency}q"));
    let _ = fs::remove_dir_all(&local);
    fs::create_dir_all(&local).unwrap();
    let shared = root.join("shared");

    run_cli(&[
        "prepare",
        "--local-dir",
        local.to_str().unwrap(),
        "--shared-dir",
        shared.to_str().unwrap(),
        "--name",
        vol_name,
    ]);

    let read_ops = Arc::new(AtomicUsize::new(0));
    let read_bytes = Arc::new(AtomicUsize::new(0));
    let slow_store: Arc<dyn SharedStore> = Arc::new(LatencySharedStore {
        inner: DirectoryShared::open(&shared).unwrap(),
        rtt: Duration::from_millis(rtt_ms),
        read_ops: Arc::clone(&read_ops),
        read_bytes: Arc::clone(&read_bytes),
    });
    let local_dirfd = cubestor::io_util::open_path(
        &local,
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
        0,
    )
    .unwrap();
    let state = Arc::new(
        CubestorState::new(
            local.to_string_lossy().into_owned(),
            shared.to_string_lossy().into_owned(),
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

    let mut explicit_preload_ms = 0u128;
    match mode {
        "baseline" => {
            state.set_hotpages_preload_config(HotpagesPreloadConfig {
                auto: false,
                threads: preload_threads,
                max_tier: 0,
            });
        }
        "attach-auto" => {
            state.set_hotpages_preload_config(HotpagesPreloadConfig {
                auto: true,
                threads: preload_threads,
                max_tier: 0,
            });
        }
        "explicit-preload" => {
            state.set_hotpages_preload_config(HotpagesPreloadConfig {
                auto: false,
                threads: preload_threads,
                max_tier: 0,
            });
            let t0 = Instant::now();
            let st = state.preload_volume(vol_name, Some(0), true).unwrap();
            assert_eq!(st.state, PreloadState::Done);
            explicit_preload_ms = t0.elapsed().as_millis();
        }
        _ => unreachable!(),
    }

    let ops_before_guest = read_ops.load(Ordering::Relaxed);
    let sess = Arc::new(state.open_session(vol_name, false).unwrap());
    if mode == "attach-auto" && restore_headstart_ms > 0 {
        thread::sleep(Duration::from_millis(restore_headstart_ms));
    }

    let t_guest = Instant::now();
    let next = Arc::new(AtomicUsize::new(0));
    let ranges = Arc::new(ranges.to_vec());
    let mut handles = Vec::new();
    for _ in 0..guest_concurrency {
        let s = Arc::clone(&sess);
        let r = Arc::clone(&ranges);
        let n = Arc::clone(&next);
        handles.push(thread::spawn(move || {
            let mut lats = Vec::new();
            let mut buf = Vec::new();
            loop {
                let idx = n.fetch_add(1, Ordering::Relaxed);
                if idx >= r.len() {
                    break;
                }
                let (sb, cnt) = r[idx];
                let bytes = cnt * (CUBESTOR_BLOCK_SIZE as usize);
                if buf.len() < bytes {
                    buf.resize(bytes, 0);
                }
                let off = (sb as u64) * (CUBESTOR_BLOCK_SIZE as u64);
                let ts = Instant::now();
                s.pread(&mut buf[..bytes], off).unwrap();
                lats.push(ts.elapsed().as_micros() as u64);
            }
            lats
        }));
    }
    let mut all_lats = Vec::new();
    for h in handles {
        all_lats.extend(h.join().unwrap());
    }
    let guest_ms = t_guest.elapsed().as_millis();
    let guest_shared_ops = read_ops.load(Ordering::Relaxed) - ops_before_guest;
    all_lats.sort_unstable();
    let p50_us = percentile(&all_lats, 0.50);
    let p99_us = percentile(&all_lats, 0.99);
    let mean_us = if all_lats.is_empty() {
        0
    } else {
        all_lats.iter().sum::<u64>() / all_lats.len() as u64
    };

    println!(
        "| {:<16} | {:>4} ms | {:>2}q | {:>8} ms | {:>9} ms | {:>9.2} ms | {:>9.2} ms | {:>9.2} ms | {:>6} |",
        mode,
        rtt_ms,
        guest_concurrency,
        explicit_preload_ms,
        guest_ms,
        mean_us as f64 / 1000.0,
        p50_us as f64 / 1000.0,
        p99_us as f64 / 1000.0,
        guest_shared_ops,
    );

    drop(sess);
    state.flush_all_and_drain();
    let _ = fs::remove_dir_all(&local);
}

fn run_hot_io_isolation_bench(root: &Path) {
    let local = root.join("local-iso");
    let shared = root.join("shared");
    let _ = fs::remove_dir_all(&local);
    fs::create_dir_all(&local).unwrap();

    // Hot volume: 32 MiB fully local-mapped volume.
    let hot_raw = root.join("hot.raw");
    {
        let mut f = fs::File::create(&hot_raw).unwrap();
        let page = vec![0x33u8; CUBESTOR_BLOCK_SIZE as usize];
        for _ in 0..8192 {
            f.write_all(&page).unwrap();
        }
        f.sync_all().unwrap();
    }
    run_cli(&[
        "import",
        "--file",
        hot_raw.to_str().unwrap(),
        "--local-dir",
        local.to_str().unwrap(),
        "--shared-dir",
        shared.to_str().unwrap(),
        "--name",
        "hot_vol",
    ]);
    let _ = fs::remove_file(&hot_raw);

    // Cold volume: prepared copy of cold_tpl with 0% local blocks.
    run_cli(&[
        "prepare",
        "--local-dir",
        local.to_str().unwrap(),
        "--shared-dir",
        shared.to_str().unwrap(),
        "--name",
        "cold_tpl",
    ]);

    let read_ops = Arc::new(AtomicUsize::new(0));
    let read_bytes = Arc::new(AtomicUsize::new(0));
    let slow_store: Arc<dyn SharedStore> = Arc::new(LatencySharedStore {
        inner: DirectoryShared::open(&shared).unwrap(),
        rtt: Duration::from_millis(5),
        read_ops,
        read_bytes,
    });
    let local_dirfd = cubestor::io_util::open_path(
        &local,
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
        0,
    )
    .unwrap();
    let state = Arc::new(
        CubestorState::new(
            local.to_string_lossy().into_owned(),
            shared.to_string_lossy().into_owned(),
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
        threads: 4,
        max_tier: 0,
    });

    let hot_sess = Arc::new(state.open_session("hot_vol", false).unwrap());
    let measure_hot_4k_reads = |label: &str, dur: Duration| {
        let stop = Arc::new(AtomicBool::new(false));
        let mut handles = Vec::new();
        for tid in 0..4usize {
            let s = Arc::clone(&hot_sess);
            let st = Arc::clone(&stop);
            handles.push(thread::spawn(move || {
                let mut lats = Vec::with_capacity(200_000);
                let mut buf = vec![0u8; 4096];
                let mut rng = (tid as u64 + 1).wrapping_mul(0x9e37_79b9_7f4a_7c15);
                while !st.load(Ordering::Relaxed) {
                    rng ^= rng << 13;
                    rng ^= rng >> 7;
                    rng ^= rng << 17;
                    let blk = rng % 8192;
                    let ts = Instant::now();
                    s.pread(&mut buf, blk * 4096).unwrap();
                    lats.push(ts.elapsed().as_nanos() as u64);
                }
                lats
            }));
        }
        let t0 = Instant::now();
        thread::sleep(dur);
        stop.store(true, Ordering::Relaxed);
        let mut all = Vec::new();
        for h in handles {
            all.extend(h.join().unwrap());
        }
        let secs = t0.elapsed().as_secs_f64();
        let iops = all.len() as f64 / secs;
        all.sort_unstable();
        let p50_us = percentile(&all, 0.50) as f64 / 1000.0;
        let p99_us = percentile(&all, 0.99) as f64 / 1000.0;
        println!(
            "| {:<36} | {:>11.0} IOPS | {:>7.2} us | {:>7.2} us |",
            label, iops, p50_us, p99_us
        );
    };

    println!("\n=== Hot-Volume Local 4K Random Read Isolation (4 threads, 1.5s each) ===");
    println!(
        "| Scenario                             |      Throughput |     p50    |     p99    |"
    );
    println!(
        "|--------------------------------------|-----------------|------------|------------|"
    );
    measure_hot_4k_reads("Idle (no preload)", Duration::from_millis(1500));

    // Trigger active background preload on cold_tpl while measuring hot_vol!
    let _ = state.preload_volume("cold_tpl", Some(0), false).unwrap();
    measure_hot_4k_reads(
        "During active cold_tpl preload (4T)",
        Duration::from_millis(1500),
    );

    drop(hot_sess);
    state.flush_all_and_drain();
    let _ = fs::remove_dir_all(&local);
}

fn main() {
    let root = std::env::temp_dir().join(format!("cubestor-hotpages-bench-{}", std::process::id()));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();

    // 64 MiB volume (16,384 4 KiB blocks), 200 scattered hot ranges (16 blocks = 64 KiB each -> 12.5 MiB total hot set)
    let total_blocks = 16_384;
    let ranges = build_workload_ranges(200, 16, 64);
    setup_template_volume(&root, "cold_tpl", total_blocks, &ranges);

    println!("=== Cold-Start Restore Benchmark (64 MiB vol, 200 scattered 64 KiB hot ranges = 12.5 MiB) ===");
    println!("| Mode             |  RTT    | Con | Preload ms | Guest Read ms |   Mean ms |    p50 ms |    p99 ms | ShOps  |");
    println!("|------------------|---------|-----|------------|---------------|-----------|-----------|-----------|--------|");

    for &rtt_ms in &[15u64, 40u64] {
        for &guest_q in &[1usize, 4usize] {
            run_cold_restore_case(
                &root, "cold_tpl", &ranges, rtt_ms, "baseline", 8, 0, guest_q,
            );
            run_cold_restore_case(
                &root,
                "cold_tpl",
                &ranges,
                rtt_ms,
                "attach-auto",
                8,
                600,
                guest_q,
            );
            run_cold_restore_case(
                &root,
                "cold_tpl",
                &ranges,
                rtt_ms,
                "explicit-preload",
                8,
                0,
                guest_q,
            );
        }
    }

    run_hot_io_isolation_bench(&root);

    let _ = fs::remove_dir_all(&root);
}
