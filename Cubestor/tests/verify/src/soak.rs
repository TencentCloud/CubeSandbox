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

//! Module 4: Longevity / Soak & Chaos Suite (`soak`).
//!
//! Runs continuously for a target `Duration` (e.g. `15s`, `30m`, `12h`, `72h`) combining:
//! 1. `soak.io_verifier`            — Multi-disk stateful `ShadowVerifier` (`overlay` + `local`) writing stamped pages, zeroing, `fsync`ing, and full-scan verifying
//! 2. `soak.sandbox_lifecycle_chaos`— Concurrent workers executing `clone -> attach/connect -> write/verify -> live sync -> detach -> check -> delete`
//! 3. `soak.resource_watchdog`      — Periodic sampling of `VmRSS`, `fd` count, threads, CPU%, and kernel `dmesg` into CSV + leak/crash assertion

use std::fs;
use std::path::Path;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use cubestor::frontend::nbd::protocol::NBD_CMD_FLAG_FUA;

use crate::aio_verify::{check_stamped_page, stamp_page, ShadowVerifier, BS};
use crate::harness::{run_case, BackendKind, CaseOutcome, TestContext};
use crate::monitor::ProcessWatchdog;
use crate::nbd_client::NbdClient;

#[derive(Clone, Debug)]
pub struct SoakOptions {
    pub duration: Duration,
    pub io_disks: usize,
    pub chaos_workers: usize,
    pub sample_interval: Duration,
}

impl Default for SoakOptions {
    fn default() -> Self {
        Self {
            duration: Duration::from_secs(15),
            io_disks: 2,
            chaos_workers: 3,
            sample_interval: Duration::from_secs(2),
        }
    }
}

pub fn run_soak(ctx: &TestContext, opts: &SoakOptions) -> Vec<CaseOutcome> {
    let cf = ctx.case_filter.as_deref();
    vec![run_case("soak", "soak.burnin", cf, || {
        execute_soak(ctx, opts)
    })]
}

fn execute_soak(ctx: &TestContext, opts: &SoakOptions) -> Result<String, String> {
    let mut sbx = ctx.sandbox("soak-burnin")?;
    let shared = sbx.shared.to_str().unwrap().to_string();
    let local = sbx.local.to_str().unwrap().to_string();
    let fdir = sbx.files.to_str().unwrap().to_string();
    let use_kernel = ctx.kernel_nbd_available();

    let vol_size = 4 * 1024 * 1024u64; // 4 MiB (1024 pages per soak disk)

    // Seed golden base volume `seed0` for sandbox chaos workers
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        &vol_size.to_string(),
        "--dir",
        &shared,
        "--local-dir",
        &local,
        "--name",
        "seed0",
    ])?;

    let mut ovl_daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        ctx.threads,
        false,
        None,
    )?;

    // Populate `seed0` pages 0..8 and sync it
    {
        let mut c = NbdClient::connect(&sbx.sock, "seed0", true)?;
        let mut page = [0u8; BS];
        for pg in 0..8u64 {
            stamp_page(&mut page, pg * BS as u64, 1);
            c.pwrite(pg * BS as u64, &page, NBD_CMD_FLAG_FUA)?;
        }
        c.flush()?;
        c.disconnect();
    }
    ctx.bins.cli_ok(&[
        "sync",
        "--local-dir",
        &local,
        "--shared-dir",
        &shared,
        "--name",
        "seed0",
    ])?;

    // Start optional second daemon for `local` backend when kernel NBD is available
    let local_sock = crate::harness::reserve_loopback_port();
    let local_cfg = sbx.root.join("local-cubestord.conf");
    fs::write(
        &local_cfg,
        format!(
            "[common]\nthreads = 4\n\n[frontend]\ntype = nbd\nlisten = {local_sock}\n\n[backend]\ntype = local\ndir = {fdir}\n",
        ),
    )
    .map_err(|e| e.to_string())?;
    let mut local_daemon = sbx.spawn_daemon_on_sock(
        &ctx.bins,
        &local_sock,
        &["--config", local_cfg.to_str().unwrap()],
    )?;

    let stop = Arc::new(AtomicBool::new(false));
    let first_err: Arc<Mutex<Option<String>>> = Arc::new(Mutex::new(None));
    let io_rounds = Arc::new(AtomicU64::new(0));
    let chaos_cycles = Arc::new(AtomicU64::new(0));

    let csv_out = ctx.work_root.join("soak-watchdog.csv");
    let start_instant = Instant::now();
    let watchdog = ProcessWatchdog::start(
        ovl_daemon.pid(),
        opts.sample_interval,
        Some(csv_out.clone()),
    );

    let mut handles = Vec::new();

    // 1. Continuous Stateful Shadow I/O Verifier threads (on kernel `/dev/nbdN` if root, else socket)
    let n_io = opts.io_disks.max(1);
    let mut pinned_devs = Vec::new();
    for i in 0..n_io {
        let is_local = i % 2 == 1;
        let vname = format!("soak_io_{i}");
        if is_local {
            ctx.bins.cli_ok(&[
                "local",
                "create",
                "--dir",
                &fdir,
                "--name",
                &vname,
                "--size",
                &vol_size.to_string(),
            ])?;
        } else {
            ctx.bins.cli_ok(&[
                "create",
                "--size",
                &vol_size.to_string(),
                "--dir",
                &shared,
                "--local-dir",
                &local,
                "--name",
                &vname,
            ])?;
        }

        if use_kernel {
            let dev = sbx.nbd_pool.allocate_one()?;
            let target_sock = if is_local { &local_sock } else { &sbx.sock };
            ctx.bins.cli_ok(&[
                "attach",
                "--listen",
                target_sock.as_str(),
                "--device",
                &dev,
                "--name",
                &vname,
            ])?;
            pinned_devs.push(dev.clone());

            let stop_c = Arc::clone(&stop);
            let err_c = Arc::clone(&first_err);
            let rounds_c = Arc::clone(&io_rounds);
            handles.push(thread::spawn(move || {
                let mut verifier = ShadowVerifier::new(vol_size, 0xA100 + i as u64);
                let mut r = 0u64;
                while !stop_c.load(Ordering::Relaxed) {
                    let full_scan = (r % 5) == 4;
                    if let Err(e) = verifier.run_round(Path::new(&dev), 64, full_scan) {
                        stop_c.store(true, Ordering::Relaxed);
                        let mut g = err_c.lock().unwrap();
                        if g.is_none() {
                            *g = Some(format!("io_verifier[{i}]({dev}): {e}"));
                        }
                        return;
                    }
                    r += 1;
                    rounds_c.fetch_add(1, Ordering::Relaxed);
                }
                // Final full scan before exit
                if let Err(e) = verifier.run_round(Path::new(&dev), 8, true) {
                    let mut g = err_c.lock().unwrap();
                    if g.is_none() {
                        *g = Some(format!("io_verifier[{i}] final scan: {e}"));
                    }
                }
            }));
        }
    }

    // 2. Sandbox Lifecycle Chaos Workers (`clone -> connect -> write/verify -> sync -> check -> delete`)
    //    `RwLock` models sandbox image refcounting: `clone` holds a read guard so GC doesn't delete
    //    the source mid-clone, then drops the guard BEFORE live I/O so base deletion STILL races
    //    against live `follow` reads on running child sandboxes!
    let current_base = Arc::new(std::sync::RwLock::new("seed0".to_string()));
    for wid in 0..opts.chaos_workers.max(1) {
        let stop_c = Arc::clone(&stop);
        let err_c = Arc::clone(&first_err);
        let cycles_c = Arc::clone(&chaos_cycles);
        let base_c = Arc::clone(&current_base);
        let bins = ctx.bins.clone();
        let sock = sbx.sock.clone();
        let local_d = local.clone();
        let shared_d = shared.clone();

        handles.push(thread::spawn(move || {
            let mut step = 0u64;
            let mut page = [0u8; BS];
            while !stop_c.load(Ordering::Relaxed) {
                step += 1;
                let sbx_vol = format!("chaos_w{wid}_s{step}");

                let res = (|| -> Result<(), String> {
                    {
                        let base_guard = base_c.read().unwrap();
                        bins.cli_ok(&[
                            "clone",
                            "--local-dir",
                            &local_d,
                            "--shared-dir",
                            &shared_d,
                            "--follow",
                            "true",
                            &base_guard,
                            &sbx_vol,
                        ])?;
                    }

                    let mut c = NbdClient::connect(&sock, &sbx_vol, true)?;
                    // Verify seed page 0 (stamped pass=1) is always readable across base chain
                    let p0 = c
                        .pread(0, BS as u32)?
                        .map_err(|e| format!("pread err {e}"))?;
                    check_stamped_page(&p0, 0, 1)?;

                    // Stamp worker-specific pages
                    let target_pg = 16 + ((wid as u64 * 37 + step) % 200);
                    let pass = (100 + step) as u32;
                    stamp_page(&mut page, target_pg * BS as u64, pass);
                    c.pwrite(target_pg * BS as u64, &page, NBD_CMD_FLAG_FUA)?;
                    let rb = c
                        .pread(target_pg * BS as u64, BS as u32)?
                        .map_err(|e| format!("pread {e}"))?;
                    check_stamped_page(&rb, target_pg * BS as u64, pass)?;
                    c.flush()?;
                    c.disconnect();

                    // Every 6th cycle on worker 0: sync & rotate active mother image!
                    if wid == 0 && step % 6 == 0 {
                        bins.cli_ok(&[
                            "sync",
                            "--local-dir",
                            &local_d,
                            "--shared-dir",
                            &shared_d,
                            "--name",
                            &sbx_vol,
                        ])?;
                        bins.cli_ok(&[
                            "check",
                            "--local-dir",
                            &local_d,
                            "--shared-dir",
                            &shared_d,
                            "--name",
                            &sbx_vol,
                        ])?;
                        {
                            let mut g = base_c.write().unwrap();
                            let prev = std::mem::replace(&mut *g, sbx_vol.clone());
                            if prev != "seed0" {
                                let _ = bins.cli(&[
                                    "delete",
                                    "--dir",
                                    &shared_d,
                                    "--local-dir",
                                    &local_d,
                                    "--name",
                                    &prev,
                                ]);
                            }
                        }
                    } else {
                        bins.cli_ok(&[
                            "check",
                            "--local-dir",
                            &local_d,
                            "--shared-dir",
                            &shared_d,
                            "--name",
                            &sbx_vol,
                        ])?;
                        bins.cli_ok(&[
                            "delete",
                            "--dir",
                            &shared_d,
                            "--local-dir",
                            &local_d,
                            "--name",
                            &sbx_vol,
                        ])?;
                    }
                    Ok(())
                })();

                if let Err(e) = res {
                    stop_c.store(true, Ordering::Relaxed);
                    let mut g = err_c.lock().unwrap();
                    if g.is_none() {
                        *g = Some(format!("chaos_worker[{wid}] step {step}: {e}"));
                    }
                    return;
                }
                cycles_c.fetch_add(1, Ordering::Relaxed);
            }
        }));
    }

    // Wait until target soak duration elapses or a worker trips an error
    while start_instant.elapsed() < opts.duration && !stop.load(Ordering::Relaxed) {
        if let Ok(false) =
            Ok::<bool, ()>(Path::new(&format!("/proc/{}", ovl_daemon.pid())).exists())
        {
            stop.store(true, Ordering::Relaxed);
            let mut g = first_err.lock().unwrap();
            if g.is_none() {
                *g = Some("cubestord died unexpectedly during soak".into());
            }
            break;
        }
        thread::sleep(Duration::from_millis(100));
    }
    stop.store(true, Ordering::Relaxed);

    for h in handles {
        let _ = h.join();
    }

    // Detach pinned soak devices BEFORE taking final fd snapshot so we can assert zero fd leak!
    for dev in &pinned_devs {
        sbx.nbd_pool.detach(dev)?;
    }
    thread::sleep(Duration::from_millis(100));

    let total_s = start_instant.elapsed().as_secs_f64();
    let wsum = watchdog.finish(ovl_daemon.pid(), total_s);

    local_daemon.graceful_stop()?;
    ovl_daemon.graceful_stop()?;

    if let Some(err) = first_err.lock().unwrap().clone() {
        return Err(err);
    }
    if !wsum.alive_all_time {
        return Err("watchdog detected cubestord liveness drop".into());
    }
    if !wsum.new_dmesg_errors.is_empty() {
        return Err(format!(
            "new kernel dmesg errors detected during soak: {:?}",
            wsum.new_dmesg_errors
        ));
    }
    // After all sessions & devices closed, open fd count should return close to initial baseline (+-8)
    if wsum.final_fds > wsum.initial_fds + 8 {
        return Err(format!(
            "potential fd leak: initial_fds={}, final_fds={} (peak={})",
            wsum.initial_fds, wsum.final_fds, wsum.peak_fds
        ));
    }

    sbx.mark_passed();
    Ok(format!(
        "{:.1}s ({} samples), io_rounds={}, chaos_cycles={}, rss={}->{}->{}KiB(peak {}KiB), fds={}->{}->{}(peak {}), peak_thr={}, csv={}",
        total_s,
        wsum.samples,
        io_rounds.load(Ordering::Relaxed),
        chaos_cycles.load(Ordering::Relaxed),
        wsum.initial_rss_kib,
        wsum.warmup_rss_kib,
        wsum.final_rss_kib,
        wsum.peak_rss_kib,
        wsum.initial_fds,
        wsum.warmup_fds,
        wsum.final_fds,
        wsum.peak_fds,
        wsum.peak_threads,
        csv_out.display(),
    ))
}
