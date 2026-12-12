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

//! Module 3: Self-Contained Performance Benchmark & Baseline Suite (`perf`).
//!
//! No external `nbdkit` dependency. Compares inside `Cubestor`:
//! 1. `perf.single_disk`   — Same-disk 3-way comparison: Raw Filesystem vs `local` backend vs `overlay` backend (`4k` randread/randwrite, `128k` seqread/seqwrite)
//! 2. `perf.overlay_paths` — Empty first-write allocation vs steady overwrite vs `follow` cold read vs `follow=false` cold read vs clone first COW write
//! 3. `perf.multidisk`     — `N` concurrent attached disks under one `cubestord`: aggregate IOPS/MiB/s, per-disk min..max fairness, daemon CPU% & RSS/disk
//! 4. `perf.control_plane` — Latency (mean & P99 ms) of `create`, `overlay clone`, `local clone`, `attach`, `devices`, `detach`, `sync`

use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::time::{Duration, Instant};

use crate::aio_verify::try_drop_caches;
use crate::harness::{run_case, BackendKind, CaseOutcome, TestContext};
use crate::json_report::{
    compare_perf_baseline, parse_fio_file, save_perf_report, FioSummary, PerfRecord,
};
use crate::monitor::ProcessWatchdog;

#[derive(Clone, Debug)]
pub struct PerfOptions {
    pub size_mib: u64,
    pub runtime_secs: u64,
    pub iodepth: usize,
    pub multidisk_count: usize,
    pub save_baseline: Option<PathBuf>,
    pub compare_baseline: Option<PathBuf>,
    pub max_regression_pct: f64,
    pub report_out: Option<PathBuf>,
}

impl Default for PerfOptions {
    fn default() -> Self {
        Self {
            size_mib: 256,
            runtime_secs: 5,
            iodepth: 8,
            multidisk_count: 16,
            save_baseline: None,
            compare_baseline: None,
            max_regression_pct: 10.0,
            report_out: None,
        }
    }
}

pub fn run_all(ctx: &TestContext, opts: &PerfOptions) -> (Vec<CaseOutcome>, bool) {
    let cf = ctx.case_filter.as_deref();
    let mut records: Vec<PerfRecord> = Vec::new();
    let mut outcomes = Vec::new();

    outcomes.push(run_case("perf", "perf.control_plane", cf, || {
        bench_control_plane(ctx, &mut records)
    }));

    outcomes.push(run_case("perf", "perf.single_disk", cf, || {
        bench_single_disk_three_way(ctx, opts, &mut records)
    }));

    if (BackendKind::Overlay { follow: true }).matches_filter(ctx.backend_filter.as_deref()) {
        outcomes.push(run_case("perf", "perf.overlay_paths", cf, || {
            bench_overlay_paths(ctx, opts, &mut records)
        }));
    }

    if (BackendKind::Overlay { follow: true }).matches_filter(ctx.backend_filter.as_deref()) {
        outcomes.push(run_case("perf", "perf.multidisk", cf, || {
            bench_multidisk(ctx, opts, &mut records)
        }));
    }

    let latest_path = opts
        .report_out
        .clone()
        .unwrap_or_else(|| ctx.work_root.join("perf-latest.json"));
    if !records.is_empty() {
        if let Err(e) = save_perf_report(&latest_path, &records) {
            eprintln!("  [warn] failed saving perf report: {e}");
        } else {
            println!("  [perf report saved]: {}", latest_path.display());
        }
    }

    if let Some(save_path) = &opts.save_baseline {
        if let Err(e) = save_perf_report(save_path, &records) {
            eprintln!(
                "  [error] failed saving baseline {}: {e}",
                save_path.display()
            );
            return (outcomes, false);
        }
        println!("  [baseline saved]: {}", save_path.display());
    }

    let mut baseline_ok = true;
    if let Some(cmp_path) = &opts.compare_baseline {
        match compare_perf_baseline(cmp_path, &records, opts.max_regression_pct) {
            Ok(diffs) => {
                println!(
                    "\n  === Baseline Comparison vs {} (threshold {:.1}%) ===",
                    cmp_path.display(),
                    opts.max_regression_pct
                );
                for d in &diffs {
                    let tag = if d.regressed { "REGRESSED" } else { "OK" };
                    println!(
                        "  [{tag:9}] {:<36} base={:>9.2} cur={:>9.2} {:<6} ({:+.1}%)",
                        d.metric_id, d.baseline, d.current, d.unit, d.change_pct
                    );
                    if d.regressed {
                        baseline_ok = false;
                    }
                }
            }
            Err(e) => {
                eprintln!("  [error] baseline compare failed: {e}");
                baseline_ok = false;
            }
        }
    }

    (outcomes, baseline_ok)
}

fn has_fio() -> bool {
    Command::new("fio")
        .arg("--version")
        .output()
        .map(|o| o.status.success())
        .unwrap_or(false)
}

#[allow(clippy::too_many_arguments)]
fn run_fio_single(
    work_dir: &Path,
    job_name: &str,
    target_file: &Path,
    rw: &str,
    bs: &str,
    size_bytes: u64,
    iodepth: usize,
    runtime_secs: Option<u64>,
) -> Result<FioSummary, String> {
    let out_json = work_dir.join(format!("fio-{job_name}.json"));
    let size_arg = size_bytes.to_string();
    let depth_arg = iodepth.to_string();
    let mut cmd = Command::new("fio");
    cmd.args([
        &format!("--name={job_name}"),
        &format!("--filename={}", target_file.display()),
        "--ioengine=libaio",
        "--direct=1",
        "--disk_util=0",
        &format!("--rw={rw}"),
        &format!("--bs={bs}"),
        &format!("--size={size_arg}"),
        &format!("--iodepth={depth_arg}"),
        "--end_fsync=1",
        "--eta=never",
        "--group_reporting",
        "--output-format=json",
        &format!("--output={}", out_json.display()),
    ]);
    if let Some(rt) = runtime_secs {
        cmd.arg(format!("--runtime={rt}")).arg("--time_based");
    }
    let out = cmd.output().map_err(|e| format!("spawn fio: {e}"))?;
    if !out.status.success() {
        return Err(format!(
            "fio {job_name} failed: {}",
            String::from_utf8_lossy(&out.stderr)
        ));
    }
    let dir_key = if rw.contains("read") { "read" } else { "write" };
    parse_fio_file(&out_json, dir_key)
}

fn push_fio_record(records: &mut Vec<PerfRecord>, id: &str, s: &FioSummary) {
    records.push(PerfRecord {
        metric_id: id.to_string(),
        higher_is_better: true,
        primary_value: s.bw_mib_s,
        unit: "MiB/s".into(),
        iops: Some(s.iops),
        bw_mib_s: Some(s.bw_mib_s),
        mean_us: Some(s.mean_us),
        p50_us: Some(s.p50_us),
        p99_us: Some(s.p99_us),
        p999_us: Some(s.p999_us),
    });
}

fn bench_control_plane(ctx: &TestContext, records: &mut Vec<PerfRecord>) -> Result<String, String> {
    let mut sbx = ctx.sandbox("perf-ctrl")?;
    let shared = sbx.shared.to_str().unwrap();
    let local = sbx.local.to_str().unwrap();
    let fdir = sbx.files.to_str().unwrap();
    let n = 20usize;

    // 1. Overlay create
    let mut create_lats = Vec::with_capacity(n);
    for i in 0..n {
        let t0 = Instant::now();
        ctx.bins.cli_ok(&[
            "create",
            "--size",
            "4M",
            "--dir",
            shared,
            "--local-dir",
            local,
            "--name",
            &format!("c-{i}"),
        ])?;
        create_lats.push(t0.elapsed().as_secs_f64() * 1000.0);
    }

    // 2. Local create + online clone
    ctx.bins.cli_ok(&[
        "local", "create", "--dir", fdir, "--name", "fbase", "--size", "4M",
    ])?;
    let mut fclone_lats = Vec::with_capacity(n);
    for i in 0..n {
        let t0 = Instant::now();
        ctx.bins
            .cli_ok(&["local", "clone", "--dir", fdir, "fbase", &format!("fc-{i}")])?;
        fclone_lats.push(t0.elapsed().as_secs_f64() * 1000.0);
    }

    let mean = |v: &[f64]| v.iter().sum::<f64>() / (v.len().max(1) as f64);
    let p99 = |v: &mut [f64]| {
        v.sort_by(|a, b| a.partial_cmp(b).unwrap());
        let idx = ((v.len() as f64) * 0.99).ceil() as usize;
        v[idx.saturating_sub(1).min(v.len() - 1)]
    };

    let create_mean = mean(&create_lats);
    let create_p99 = p99(&mut create_lats);
    let fclone_mean = mean(&fclone_lats);
    let fclone_p99 = p99(&mut fclone_lats);

    records.push(PerfRecord {
        metric_id: "ctrl.overlay_create_ms".into(),
        higher_is_better: false,
        primary_value: create_mean,
        unit: "ms".into(),
        iops: None,
        bw_mib_s: None,
        mean_us: Some(create_mean * 1000.0),
        p50_us: None,
        p99_us: Some(create_p99 * 1000.0),
        p999_us: None,
    });
    records.push(PerfRecord {
        metric_id: "ctrl.local_clone_ms".into(),
        higher_is_better: false,
        primary_value: fclone_mean,
        unit: "ms".into(),
        iops: None,
        bw_mib_s: None,
        mean_us: Some(fclone_mean * 1000.0),
        p50_us: None,
        p99_us: Some(fclone_p99 * 1000.0),
        p999_us: None,
    });

    if !ctx.kernel_nbd_available() {
        sbx.mark_passed();
        return Ok(format!(
            "create={create_mean:.2}ms, local-clone={fclone_mean:.2}ms (kernel attach skipped)"
        ));
    }

    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        ctx.threads,
        false,
        None,
    )?;
    let n_att = 10usize;
    let devs = sbx.nbd_pool.allocate_many(n_att)?;
    let mut att_lats = Vec::with_capacity(n_att);
    let mut det_lats = Vec::with_capacity(n_att);
    for (i, dev) in devs.iter().enumerate() {
        let t0 = Instant::now();
        ctx.bins.cli_ok(&[
            "attach",
            "--listen",
            sbx.sock.as_str(),
            "--device",
            dev,
            "--name",
            &format!("c-{i}"),
        ])?;
        att_lats.push(t0.elapsed().as_secs_f64() * 1000.0);
    }

    let t_dev = Instant::now();
    ctx.bins.cli_ok(&["devices"])?;
    let devices_ms = t_dev.elapsed().as_secs_f64() * 1000.0;

    for dev in &devs {
        let t0 = Instant::now();
        sbx.nbd_pool.detach(dev)?;
        det_lats.push(t0.elapsed().as_secs_f64() * 1000.0);
    }

    // Sync + overlay clone latency
    let t_sync = Instant::now();
    ctx.bins.cli_ok(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "c-0",
    ])?;
    let sync_ms = t_sync.elapsed().as_secs_f64() * 1000.0;

    let t_oclone = Instant::now();
    ctx.bins.cli_ok(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "c-0",
        "c-0-clone",
    ])?;
    let oclone_ms = t_oclone.elapsed().as_secs_f64() * 1000.0;

    daemon.graceful_stop()?;
    let att_mean = mean(&att_lats);
    let det_mean = mean(&det_lats);
    for (id, val) in [
        ("ctrl.attach_ms", att_mean),
        ("ctrl.devices_ms", devices_ms),
        ("ctrl.detach_ms", det_mean),
        ("ctrl.overlay_sync_ms", sync_ms),
        ("ctrl.overlay_clone_ms", oclone_ms),
    ] {
        records.push(PerfRecord {
            metric_id: id.into(),
            higher_is_better: false,
            primary_value: val,
            unit: "ms".into(),
            iops: None,
            bw_mib_s: None,
            mean_us: Some(val * 1000.0),
            p50_us: None,
            p99_us: None,
            p999_us: None,
        });
    }

    sbx.mark_passed();
    Ok(format!(
        "attach={att_mean:.1}ms devices={devices_ms:.1}ms detach={det_mean:.1}ms oclone={oclone_ms:.2}ms fclone={fclone_mean:.2}ms"
    ))
}

fn bench_single_disk_three_way(
    ctx: &TestContext,
    opts: &PerfOptions,
    records: &mut Vec<PerfRecord>,
) -> Result<String, String> {
    if !ctx.kernel_nbd_available() || !has_fio() {
        return Ok("SKIP: requires root + /dev/nbd + fio".into());
    }
    let mut sbx = ctx.sandbox("perf-single")?;
    let size_bytes = opts.size_mib * 1024 * 1024;
    let specs = [
        ("randread", "randread", "4k"),
        ("randwrite", "randwrite", "4k"),
        ("seqread", "read", "128k"),
        ("seqwrite", "write", "128k"),
    ];

    println!();
    // 1) Raw filesystem baseline on the exact same disk
    let raw_file = sbx.root.join("plain.raw");
    run_fio_single(
        &sbx.root,
        "fs-prefill",
        &raw_file,
        "write",
        "128k",
        size_bytes,
        opts.iodepth,
        None,
    )?;
    for (label, rw, bs) in specs {
        let s = run_fio_single(
            &sbx.root,
            &format!("fs-{label}"),
            &raw_file,
            rw,
            bs,
            size_bytes,
            opts.iodepth,
            Some(opts.runtime_secs),
        )?;
        println!(
            "    [fs     ] {:<10} {:>8.0} IOPS  {:>7.1} MiB/s  mean={:>6.1}us p99={:>6.1}us",
            label, s.iops, s.bw_mib_s, s.mean_us, s.p99_us
        );
        push_fio_record(records, &format!("single.fs.{label}"), &s);
    }
    let _ = fs::remove_file(&raw_file);

    // 2) `Cubestor` `local` backend
    if BackendKind::Local.matches_filter(ctx.backend_filter.as_deref()) {
        ctx.bins.cli_ok(&[
            "local",
            "create",
            "--dir",
            sbx.files.to_str().unwrap(),
            "--name",
            "bench.img",
            "--size",
            &size_bytes.to_string(),
        ])?;
        let mut daemon =
            sbx.spawn_daemon_for_backend(&ctx.bins, BackendKind::Local, ctx.threads, false, None)?;
        let dev = sbx.nbd_pool.allocate_one()?;
        ctx.bins.cli_ok(&[
            "attach",
            "--listen",
            sbx.sock.as_str(),
            "--device",
            &dev,
            "--name",
            "bench.img",
        ])?;
        run_fio_single(
            &sbx.root,
            "local-prefill",
            Path::new(&dev),
            "write",
            "128k",
            size_bytes,
            opts.iodepth,
            None,
        )?;
        for (label, rw, bs) in specs {
            let s = run_fio_single(
                &sbx.root,
                &format!("local-{label}"),
                Path::new(&dev),
                rw,
                bs,
                size_bytes,
                opts.iodepth,
                Some(opts.runtime_secs),
            )?;
            println!(
                "    [local  ] {:<10} {:>8.0} IOPS  {:>7.1} MiB/s  mean={:>6.1}us p99={:>6.1}us",
                label, s.iops, s.bw_mib_s, s.mean_us, s.p99_us
            );
            push_fio_record(records, &format!("single.local.{label}"), &s);
        }
        sbx.nbd_pool.detach(&dev)?;
        daemon.graceful_stop()?;
        let _ = fs::remove_file(sbx.files.join("bench.img"));
    }

    // 3) `Cubestor` `overlay` backend
    if (BackendKind::Overlay { follow: true }).matches_filter(ctx.backend_filter.as_deref()) {
        ctx.bins.cli_ok(&[
            "create",
            "--size",
            &size_bytes.to_string(),
            "--dir",
            sbx.shared.to_str().unwrap(),
            "--local-dir",
            sbx.local.to_str().unwrap(),
            "--name",
            "ovl.img",
        ])?;
        let mut daemon = sbx.spawn_daemon_for_backend(
            &ctx.bins,
            BackendKind::Overlay { follow: true },
            ctx.threads,
            false,
            None,
        )?;
        let dev = sbx.nbd_pool.allocate_one()?;
        ctx.bins.cli_ok(&[
            "attach",
            "--listen",
            sbx.sock.as_str(),
            "--device",
            &dev,
            "--name",
            "ovl.img",
        ])?;
        run_fio_single(
            &sbx.root,
            "ovl-prefill",
            Path::new(&dev),
            "write",
            "128k",
            size_bytes,
            opts.iodepth,
            None,
        )?;
        for (label, rw, bs) in specs {
            let s = run_fio_single(
                &sbx.root,
                &format!("ovl-{label}"),
                Path::new(&dev),
                rw,
                bs,
                size_bytes,
                opts.iodepth,
                Some(opts.runtime_secs),
            )?;
            println!(
                "    [overlay] {:<10} {:>8.0} IOPS  {:>7.1} MiB/s  mean={:>6.1}us p99={:>6.1}us",
                label, s.iops, s.bw_mib_s, s.mean_us, s.p99_us
            );
            push_fio_record(records, &format!("single.overlay.{label}"), &s);
        }
        sbx.nbd_pool.detach(&dev)?;
        daemon.graceful_stop()?;
    }

    sbx.mark_passed();
    Ok(format!(
        "{}MiB depth={} runtime={}s",
        opts.size_mib, opts.iodepth, opts.runtime_secs
    ))
}

fn bench_overlay_paths(
    ctx: &TestContext,
    opts: &PerfOptions,
    records: &mut Vec<PerfRecord>,
) -> Result<String, String> {
    if !ctx.kernel_nbd_available() || !has_fio() {
        return Ok("SKIP: requires root + /dev/nbd + fio".into());
    }
    let mut sbx = ctx.sandbox("perf-ovl-paths")?;
    let shared = sbx.shared.to_str().unwrap();
    let local = sbx.local.to_str().unwrap();
    let size_bytes = opts.size_mib.clamp(64, 256) * 1024 * 1024;

    ctx.bins.cli_ok(&[
        "create",
        "--size",
        &size_bytes.to_string(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "mother",
    ])?;

    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        ctx.threads,
        false,
        None,
    )?;
    let dev = sbx.nbd_pool.allocate_one()?;
    ctx.bins.cli_ok(&[
        "attach",
        "--listen",
        sbx.sock.as_str(),
        "--device",
        &dev,
        "--name",
        "mother",
    ])?;

    // 1. Empty volume first-write allocation (4K randwrite full pass)
    let empty_alloc = run_fio_single(
        &sbx.root,
        "empty-alloc",
        Path::new(&dev),
        "randwrite",
        "4k",
        size_bytes,
        opts.iodepth,
        None,
    )?;
    push_fio_record(records, "overlay.empty_alloc_4k_write", &empty_alloc);

    // 2. Steady-state overwrite on already-allocated blocks
    let steady_ow = run_fio_single(
        &sbx.root,
        "steady-ow",
        Path::new(&dev),
        "randwrite",
        "4k",
        size_bytes,
        opts.iodepth,
        Some(opts.runtime_secs),
    )?;
    push_fio_record(records, "overlay.steady_overwrite_4k", &steady_ow);

    sbx.nbd_pool.detach(&dev)?;
    ctx.bins.cli_ok(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "mother",
    ])?;

    // 3. Clone with `follow`: drop caches, measure cold random read + first COW random write
    ctx.bins.cli_ok(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--follow",
        "true",
        "mother",
        "clone_follow",
    ])?;
    ctx.bins.cli_ok(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "mother",
        "clone_no_follow",
    ])?;

    let _ = try_drop_caches();
    ctx.bins.cli_ok(&[
        "attach",
        "--listen",
        sbx.sock.as_str(),
        "--device",
        &dev,
        "--name",
        "clone_follow",
    ])?;
    let follow_cold_read = run_fio_single(
        &sbx.root,
        "clone-follow-coldread",
        Path::new(&dev),
        "randread",
        "4k",
        size_bytes,
        opts.iodepth,
        None,
    )?;
    let follow_cow_write = run_fio_single(
        &sbx.root,
        "clone-follow-cowwrite",
        Path::new(&dev),
        "randwrite",
        "4k",
        size_bytes,
        opts.iodepth,
        None,
    )?;
    sbx.nbd_pool.detach(&dev)?;
    push_fio_record(records, "overlay.clone_follow_cold_read", &follow_cold_read);
    push_fio_record(records, "overlay.clone_cow_first_write", &follow_cow_write);
    daemon.graceful_stop()?;

    // 4. Restart daemon with `--follow=false`: drop caches, measure cold random read without follow
    let mut daemon_no_follow = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: false },
        ctx.threads,
        false,
        None,
    )?;
    let _ = try_drop_caches();
    ctx.bins.cli_ok(&[
        "attach",
        "--listen",
        sbx.sock.as_str(),
        "--device",
        &dev,
        "--name",
        "clone_no_follow",
    ])?;
    let no_follow_cold_read = run_fio_single(
        &sbx.root,
        "clone-no-follow-coldread",
        Path::new(&dev),
        "randread",
        "4k",
        size_bytes,
        opts.iodepth,
        None,
    )?;
    sbx.nbd_pool.detach(&dev)?;
    push_fio_record(
        records,
        "overlay.clone_no_follow_cold_read",
        &no_follow_cold_read,
    );

    daemon_no_follow.graceful_stop()?;
    sbx.mark_passed();
    Ok(format!(
        "alloc={:.1}MiB/s steady={:.1}MiB/s follow-read={:.1}MiB/s no-follow-read={:.1}MiB/s cow-write={:.1}MiB/s",
        empty_alloc.bw_mib_s,
        steady_ow.bw_mib_s,
        follow_cold_read.bw_mib_s,
        no_follow_cold_read.bw_mib_s,
        follow_cow_write.bw_mib_s
    ))
}

fn bench_multidisk(
    ctx: &TestContext,
    opts: &PerfOptions,
    records: &mut Vec<PerfRecord>,
) -> Result<String, String> {
    if !ctx.kernel_nbd_available() || !has_fio() {
        return Ok("SKIP: requires root + /dev/nbd + fio".into());
    }
    let n = opts.multidisk_count.max(2);
    let mut sbx = ctx.sandbox("perf-multidisk")?;
    let per_disk_bytes = 4 * 1024 * 1024u64; // 4 MiB per disk

    for i in 0..n {
        ctx.bins.cli_ok(&[
            "create",
            "--size",
            &per_disk_bytes.to_string(),
            "--dir",
            sbx.shared.to_str().unwrap(),
            "--local-dir",
            sbx.local.to_str().unwrap(),
            "--name",
            &format!("md-{i}"),
        ])?;
    }

    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        ctx.threads,
        false,
        None,
    )?;
    let devs = sbx.nbd_pool.allocate_many(n)?;
    for (i, dev) in devs.iter().enumerate() {
        ctx.bins.cli_ok(&[
            "attach",
            "--listen",
            sbx.sock.as_str(),
            "--device",
            dev,
            "--name",
            &format!("md-{i}"),
        ])?;
    }

    let run_multi =
        |label: &str, rw: &str, bs: &str, runtime: Option<u64>| -> Result<FioSummary, String> {
            let out_json = sbx.root.join(format!("multi-{label}.json"));
            let mut cmd = Command::new("fio");
            cmd.args([
                "--ioengine=libaio",
                "--direct=1",
                "--thread",
                "--disk_util=0",
                "--eta=never",
                &format!("--rw={rw}"),
                &format!("--bs={bs}"),
                &format!("--size={per_disk_bytes}"),
                &format!("--iodepth={}", opts.iodepth),
                "--output-format=json",
                &format!("--output={}", out_json.display()),
            ]);
            if let Some(rt) = runtime {
                cmd.arg(format!("--runtime={rt}")).arg("--time_based");
            }
            for (i, dev) in devs.iter().enumerate() {
                cmd.arg(format!("--name=d{i}"))
                    .arg(format!("--filename={dev}"));
            }
            let out = cmd.output().map_err(|e| format!("spawn multi fio: {e}"))?;
            if !out.status.success() {
                return Err(format!(
                    "multi fio {label} failed: {}",
                    String::from_utf8_lossy(&out.stderr)
                ));
            }
            parse_fio_file(
                &out_json,
                if rw.contains("read") { "read" } else { "write" },
            )
        };

    run_multi("prefill", "write", "128k", None)?;

    let t0 = Instant::now();
    let watchdog = ProcessWatchdog::start(daemon.pid(), Duration::from_millis(250), None);
    let m_read = run_multi("randread", "randread", "4k", Some(opts.runtime_secs))?;
    let m_write = run_multi("randwrite", "randwrite", "4k", Some(opts.runtime_secs))?;
    let wsum = watchdog.finish(daemon.pid(), t0.elapsed().as_secs_f64());

    push_fio_record(records, "multidisk.randread_agg", &m_read);
    push_fio_record(records, "multidisk.randwrite_agg", &m_write);
    let rss_per_disk_kib = (wsum.peak_rss_kib as f64) / (n as f64);
    records.push(PerfRecord {
        metric_id: "multidisk.peak_rss_per_disk_kib".into(),
        higher_is_better: false,
        primary_value: rss_per_disk_kib,
        unit: "KiB".into(),
        iops: None,
        bw_mib_s: None,
        mean_us: None,
        p50_us: None,
        p99_us: None,
        p999_us: None,
    });

    sbx.nbd_pool.detach_all();
    daemon.graceful_stop()?;
    sbx.mark_passed();

    Ok(format!(
        "{n} disks: r={:.0} IOPS ({:.1}MiB/s, active {}/{}, spread {:.0}..{:.0}), w={:.0} IOPS ({:.1}MiB/s), cpu={:.1}%, peak_rss={}KiB",
        m_read.iops,
        m_read.bw_mib_s,
        m_read.jobs_active,
        m_read.jobs_total,
        m_read.min_job_iops,
        m_read.max_job_iops,
        m_write.iops,
        m_write.bw_mib_s,
        wsum.avg_cpu_pct,
        wsum.peak_rss_kib,
    ))
}
