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

//! `cubestor-verify` — Unified automated test runner for `Cubestor`.
//!
//! Suites:
//! - `regression` : Fast end-to-end functional, Backend conformance, NBD protocol, FS & mmap regression
//! - `special`    : Crash recovery, follow race, slow-shared, scale, corruption
//! - `perf`       : Self-contained benchmarks (`fs` vs `local` vs `overlay`), multidisk, baseline diff
//! - `soak`       : Long-running stateful data verification + sandbox lifecycle chaos + health watchdog
//! - `all`        : Runs `regression` + `special` + `perf` + short `soak` burn-in
//! - `cleanup`    : Safely detaches high-range sandbox `/dev/nbdN` devices and cleans preserved sandboxes

mod aio_verify;
mod coverage;
mod harness;
mod json_report;
mod monitor;
mod nbd_client;
mod perf;
mod regression;
mod soak;
mod special;

use std::env;
use std::path::PathBuf;
use std::process::ExitCode;
use std::time::Duration;

use harness::{cleanup_sandboxes, Binaries, TestContext};
use json_report::{write_suite_summary_json, CaseOutcome};
use perf::PerfOptions;
use soak::SoakOptions;

fn print_help() {
    eprintln!(
        "cubestor-verify — Automated Test & Benchmark Suite for Cubestor\n\n\
         USAGE:\n\
         \x20 cubestor-verify <SUITE> [OPTIONS]\n\n\
         SUITES:\n\
         \x20 regression   Functional, Backend conformance, NBD protocol, kernel FS & mmap regression\n\
         \x20 special      Fault, race, scale, and corruption cases\n\
         \x20 perf         Self-contained benchmarks (raw FS vs local vs overlay, multidisk, control plane)\n\
         \x20 soak         Continuous page-stamped I/O verifier + sandbox chaos + RSS/fd/dmesg watchdog\n\
         \x20 all          Run regression + special + perf + short soak verification\n\
         \x20 cleanup      Safely detach test /dev/nbd devices in range and remove preserved sandboxes\n\n\
         COMMON OPTIONS:\n\
         \x20 --work-dir DIR          Sandbox & report root directory (default: /tmp/cubestor-verify-runs)\n\
         \x20 --frontend FILTER       Filter frontend: all | direct | nbd-socket | nbd-kernel\n\
         \x20 --backend FILTER        Filter backend: all | overlay | local\n\
         \x20 --case SUBSTR           Run only test cases whose name contains SUBSTR\n\
         \x20 --threads N             cubestord worker thread count (default: 8)\n\
         \x20 --nbd-min IDX           Minimum /dev/nbd index (>= 128, default: 200)\n\
         \x20 --nbd-max IDX           Maximum /dev/nbd index (default: 800)\n\
         \x20 --no-kernel             Skip tests requiring root or kernel /dev/nbd attach\n\
         \x20 --keep                  Keep sandbox directories even when tests pass\n\n\
         SPECIAL OPTIONS:\n\
         \x20 --scale-images N        Bulk image count in spec.scale_control_plane (default: 200)\n\
         \x20 --scale-attach N        Concurrent attached devices in spec.scale_control_plane (default: 32)\n\n\
         PERF OPTIONS:\n\
         \x20 --size-mib N            Single-disk benchmark size in MiB (default: 256)\n\
         \x20 --runtime SECS          Per-job fio runtime in seconds (default: 5)\n\
         \x20 --iodepth N             fio queue depth (default: 8)\n\
         \x20 --disks N               Multidisk benchmark device count (default: 16)\n\
         \x20 --save-baseline FILE    Save measured metrics as JSON baseline\n\
         \x20 --compare FILE          Compare measured metrics against saved JSON baseline\n\
         \x20 --max-regression PCT    Max allowed regression percentage before failing (default: 10.0)\n\n\
         SOAK OPTIONS:\n\
         \x20 --duration DUR          Soak duration, e.g. 15s, 10m, 4h, 24h (default: 15s)\n\
         \x20 --io-disks N            Dedicated continuous I/O verifier disks (default: 2)\n\
         \x20 --chaos-workers N       Concurrent clone/sync/delete chaos threads (default: 3)\n\
         \x20 --sample-interval DUR   Watchdog sampling period, e.g. 1s, 30s (default: 2s)"
    );
}

fn parse_duration(s: &str) -> Result<Duration, String> {
    let s = s.trim();
    if s.is_empty() {
        return Err("empty duration".into());
    }
    let (num_str, mult) = if let Some(v) = s.strip_suffix("ms") {
        (v, 0.001)
    } else if let Some(v) = s.strip_suffix('s') {
        (v, 1.0)
    } else if let Some(v) = s.strip_suffix('m') {
        (v, 60.0)
    } else if let Some(v) = s.strip_suffix('h') {
        (v, 3600.0)
    } else if let Some(v) = s.strip_suffix('d') {
        (v, 86400.0)
    } else {
        (s, 1.0)
    };
    let val: f64 = num_str
        .parse()
        .map_err(|_| format!("invalid duration '{s}'"))?;
    if val <= 0.0 {
        return Err(format!("duration must be positive: '{s}'"));
    }
    Ok(Duration::from_secs_f64(val * mult))
}

fn need_arg<'a>(args: &'a [String], i: &mut usize, flag: &str) -> Result<&'a str, String> {
    *i += 1;
    args.get(*i)
        .map(|s| s.as_str())
        .ok_or_else(|| format!("{flag} requires a value"))
}

fn main() -> ExitCode {
    let args: Vec<String> = env::args().collect();
    if args.len() < 2 || matches!(args[1].as_str(), "-h" | "--help" | "help") {
        print_help();
        return if args.len() < 2 {
            ExitCode::from(1)
        } else {
            ExitCode::SUCCESS
        };
    }

    let suite = args[1].as_str();
    let mut work_root = PathBuf::from(
        env::var("CUBESTOR_VERIFY_WORKDIR").unwrap_or_else(|_| "/tmp/cubestor-verify-runs".into()),
    );
    let mut nbd_min: u32 = env::var("CUBESTOR_VERIFY_NBD_MIN")
        .ok()
        .and_then(|s| s.parse().ok())
        .unwrap_or(200);
    let mut nbd_max: u32 = 800;
    let mut keep_passed = false;
    let mut no_kernel = false;
    let mut frontend_filter: Option<String> = None;
    let mut backend_filter: Option<String> = None;
    let mut case_filter: Option<String> = None;
    let mut threads: usize = 8;

    let mut scale_images: usize = 200;
    let mut scale_attach: usize = 32;
    let mut perf_opts = PerfOptions::default();
    let mut soak_opts = SoakOptions::default();

    let mut i = 2usize;
    while i < args.len() {
        let a = args[i].as_str();
        let res: Result<(), String> = (|| {
            match a {
                "-h" | "--help" => {
                    print_help();
                    std::process::exit(0);
                }
                "--work-dir" => work_root = PathBuf::from(need_arg(&args, &mut i, a)?),
                "--frontend" => frontend_filter = Some(need_arg(&args, &mut i, a)?.to_string()),
                "--backend" => backend_filter = Some(need_arg(&args, &mut i, a)?.to_string()),
                "--case" => case_filter = Some(need_arg(&args, &mut i, a)?.to_string()),
                "--threads" => {
                    threads = need_arg(&args, &mut i, a)?
                        .parse()
                        .map_err(|_| "bad --threads")?
                }
                "--nbd-min" => {
                    nbd_min = need_arg(&args, &mut i, a)?
                        .parse()
                        .map_err(|_| "bad --nbd-min")?
                }
                "--nbd-max" => {
                    nbd_max = need_arg(&args, &mut i, a)?
                        .parse()
                        .map_err(|_| "bad --nbd-max")?
                }
                "--no-kernel" => no_kernel = true,
                "--keep" => keep_passed = true,
                "--scale-images" => {
                    scale_images = need_arg(&args, &mut i, a)?
                        .parse()
                        .map_err(|_| "bad --scale-images")?
                }
                "--scale-attach" => {
                    scale_attach = need_arg(&args, &mut i, a)?
                        .parse()
                        .map_err(|_| "bad --scale-attach")?
                }
                "--size-mib" => {
                    perf_opts.size_mib = need_arg(&args, &mut i, a)?
                        .parse()
                        .map_err(|_| "bad --size-mib")?
                }
                "--runtime" => {
                    perf_opts.runtime_secs = need_arg(&args, &mut i, a)?
                        .parse()
                        .map_err(|_| "bad --runtime")?
                }
                "--iodepth" => {
                    perf_opts.iodepth = need_arg(&args, &mut i, a)?
                        .parse()
                        .map_err(|_| "bad --iodepth")?
                }
                "--disks" => {
                    perf_opts.multidisk_count = need_arg(&args, &mut i, a)?
                        .parse()
                        .map_err(|_| "bad --disks")?
                }
                "--save-baseline" => {
                    perf_opts.save_baseline = Some(PathBuf::from(need_arg(&args, &mut i, a)?))
                }
                "--compare" => {
                    perf_opts.compare_baseline = Some(PathBuf::from(need_arg(&args, &mut i, a)?))
                }
                "--max-regression" => {
                    perf_opts.max_regression_pct = need_arg(&args, &mut i, a)?
                        .parse()
                        .map_err(|_| "bad --max-regression")?
                }
                "--duration" => soak_opts.duration = parse_duration(need_arg(&args, &mut i, a)?)?,
                "--io-disks" => {
                    soak_opts.io_disks = need_arg(&args, &mut i, a)?
                        .parse()
                        .map_err(|_| "bad --io-disks")?
                }
                "--chaos-workers" => {
                    soak_opts.chaos_workers = need_arg(&args, &mut i, a)?
                        .parse()
                        .map_err(|_| "bad --chaos-workers")?
                }
                "--sample-interval" => {
                    soak_opts.sample_interval = parse_duration(need_arg(&args, &mut i, a)?)?
                }
                other => return Err(format!("unknown option '{other}'")),
            }
            Ok(())
        })();
        if let Err(e) = res {
            eprintln!("error: {e}");
            return ExitCode::from(2);
        }
        i += 1;
    }

    if nbd_min < 128 || nbd_max < nbd_min {
        eprintln!("error: --nbd-min must be >= 128 and <= --nbd-max (got {nbd_min}..={nbd_max})");
        return ExitCode::from(2);
    }

    let bins = match Binaries::discover() {
        Ok(b) => b,
        Err(e) => {
            eprintln!("error: {e}");
            return ExitCode::from(2);
        }
    };

    if suite == "cleanup" {
        match cleanup_sandboxes(&bins, &work_root, nbd_min, nbd_max) {
            Ok(msg) => {
                println!("cleanup complete: {msg}");
                return ExitCode::SUCCESS;
            }
            Err(e) => {
                eprintln!("cleanup failed: {e}");
                return ExitCode::from(1);
            }
        }
    }

    let ctx = TestContext {
        bins,
        work_root: work_root.clone(),
        nbd_min,
        nbd_max,
        keep_passed,
        no_kernel,
        frontend_filter,
        backend_filter,
        case_filter,
        threads,
    };

    println!(
        "=== Cubestor Test Suite: '{suite}' (work_dir={}, nbd={}..={}, kernel={}) ===",
        ctx.work_root.display(),
        ctx.nbd_min,
        ctx.nbd_max,
        ctx.kernel_nbd_available()
    );

    let mut outcomes: Vec<CaseOutcome> = Vec::new();
    let mut perf_baseline_ok = true;

    match suite {
        "regression" => outcomes.extend(regression::run_all(&ctx)),
        "special" => outcomes.extend(special::run_all(&ctx, scale_images, scale_attach)),
        "perf" => {
            let (o, ok) = perf::run_all(&ctx, &perf_opts);
            outcomes.extend(o);
            perf_baseline_ok = ok;
        }
        "soak" => outcomes.extend(soak::run_soak(&ctx, &soak_opts)),
        "all" => {
            outcomes.extend(regression::run_all(&ctx));
            outcomes.extend(special::run_all(&ctx, scale_images, scale_attach));
            let (o, ok) = perf::run_all(&ctx, &perf_opts);
            outcomes.extend(o);
            perf_baseline_ok = ok;
            outcomes.extend(soak::run_soak(&ctx, &soak_opts));
        }
        other => {
            eprintln!("error: unknown suite '{other}'");
            print_help();
            return ExitCode::from(2);
        }
    }

    let summary_path = work_root.join(format!("summary-{suite}.json"));
    let _ = write_suite_summary_json(&summary_path, &outcomes);

    let passed = outcomes.iter().filter(|o| o.passed && !o.skipped).count();
    let failed = outcomes.iter().filter(|o| !o.passed && !o.skipped).count();
    let skipped = outcomes.iter().filter(|o| o.skipped).count();
    let total_s: f64 = outcomes.iter().map(|o| o.duration_ms).sum::<f64>() / 1000.0;

    println!(
        "\n=== Summary [{suite}]: {passed} passed, {failed} failed, {skipped} skipped ({total_s:.2}s) | report: {} ===",
        summary_path.display()
    );

    if failed > 0 || !perf_baseline_ok {
        ExitCode::from(1)
    } else {
        ExitCode::SUCCESS
    }
}
