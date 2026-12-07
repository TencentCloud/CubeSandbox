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

//! Daemon resource & kernel health watchdog (`VmRSS`, `fd` count, threads, CPU%, `dmesg`).

use std::fmt::Write as _;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

#[derive(Clone, Debug, Default)]
pub struct ProcSample {
    pub elapsed_s: f64,
    pub alive: bool,
    pub rss_kib: u64,
    pub fd_count: usize,
    pub threads: usize,
    pub cpu_ticks: u64,
}

#[derive(Clone, Debug, Default)]
pub struct WatchdogSummary {
    pub samples: usize,
    pub alive_all_time: bool,
    pub initial_rss_kib: u64,
    pub warmup_rss_kib: u64,
    pub peak_rss_kib: u64,
    pub final_rss_kib: u64,
    pub initial_fds: usize,
    pub warmup_fds: usize,
    pub peak_fds: usize,
    pub final_fds: usize,
    pub peak_threads: usize,
    pub avg_cpu_pct: f64,
    pub new_dmesg_errors: Vec<String>,
}

pub fn sample_process(pid: u32, elapsed_s: f64) -> ProcSample {
    let status_path = format!("/proc/{pid}/status");
    let Ok(status_text) = fs::read_to_string(&status_path) else {
        return ProcSample {
            elapsed_s,
            alive: false,
            ..Default::default()
        };
    };

    let mut rss_kib = 0u64;
    let mut threads = 0usize;
    for line in status_text.lines() {
        if let Some(rest) = line.strip_prefix("VmRSS:") {
            let num = rest
                .split_whitespace()
                .next()
                .and_then(|s| s.parse::<u64>().ok())
                .unwrap_or(0);
            rss_kib = num;
        } else if let Some(rest) = line.strip_prefix("Threads:") {
            threads = rest.trim().parse::<usize>().unwrap_or(0);
        }
    }

    let fd_count = fs::read_dir(format!("/proc/{pid}/fd"))
        .map(|it| it.count())
        .unwrap_or(0);

    let cpu_ticks = read_proc_cpu_ticks(pid).unwrap_or(0);

    ProcSample {
        elapsed_s,
        alive: true,
        rss_kib,
        fd_count,
        threads,
        cpu_ticks,
    }
}

fn read_proc_cpu_ticks(pid: u32) -> Option<u64> {
    let stat = fs::read_to_string(format!("/proc/{pid}/stat")).ok()?;
    let rparen = stat.rfind(')')?;
    let after = stat.get(rparen + 2..)?;
    let fields: Vec<&str> = after.split_whitespace().collect();
    // field 0 = state, 11 = utime (14th in proc), 12 = stime (15th in proc)
    let utime: u64 = fields.get(11)?.parse().ok()?;
    let stime: u64 = fields.get(12)?.parse().ok()?;
    Some(utime + stime)
}

pub fn clk_tck() -> f64 {
    let v = unsafe { libc::sysconf(libc::_SC_CLK_TCK) };
    if v > 0 {
        v as f64
    } else {
        100.0
    }
}

fn snapshot_dmesg_nbd_lines() -> Vec<String> {
    let Ok(out) = Command::new("dmesg").output() else {
        return Vec::new();
    };
    let text = String::from_utf8_lossy(&out.stdout);
    text.lines()
        .filter(|l| {
            let lower = l.to_ascii_lowercase();
            (lower.contains("nbd")
                && (lower.contains("error")
                    || lower.contains("hung")
                    || lower.contains("deadlock")))
                || lower.contains("bug:")
                || lower.contains("oops:")
        })
        .map(|s| s.to_string())
        .collect()
}

pub struct ProcessWatchdog {
    stop: Arc<AtomicBool>,
    samples: Arc<Mutex<Vec<ProcSample>>>,
    dmesg_before: Vec<String>,
    csv_path: Option<PathBuf>,
    handle: Option<JoinHandle<()>>,
}

impl ProcessWatchdog {
    pub fn start(pid: u32, interval: Duration, csv_path: Option<PathBuf>) -> Self {
        let stop = Arc::new(AtomicBool::new(false));
        let samples = Arc::new(Mutex::new(Vec::new()));
        let dmesg_before = snapshot_dmesg_nbd_lines();

        let first = sample_process(pid, 0.0);
        samples.lock().unwrap().push(first);

        let stop_bg = Arc::clone(&stop);
        let samples_bg = Arc::clone(&samples);
        let start = Instant::now();

        let handle = thread::Builder::new()
            .name("cubestor-watchdog".into())
            .spawn(move || {
                while !stop_bg.load(Ordering::Relaxed) {
                    let step = Duration::from_millis(50);
                    let mut slept = Duration::ZERO;
                    while slept < interval && !stop_bg.load(Ordering::Relaxed) {
                        thread::sleep(step.min(interval - slept));
                        slept += step;
                    }
                    if stop_bg.load(Ordering::Relaxed) {
                        break;
                    }
                    let s = sample_process(pid, start.elapsed().as_secs_f64());
                    samples_bg.lock().unwrap().push(s);
                }
            })
            .expect("spawn watchdog");

        Self {
            stop,
            samples,
            dmesg_before,
            csv_path,
            handle: Some(handle),
        }
    }

    pub fn finish(mut self, pid: u32, total_elapsed_s: f64) -> WatchdogSummary {
        self.stop.store(true, Ordering::Relaxed);
        if let Some(h) = self.handle.take() {
            let _ = h.join();
        }
        let mut vec = self.samples.lock().unwrap().clone();
        vec.push(sample_process(pid, total_elapsed_s));

        if let Some(csv) = &self.csv_path {
            let _ = write_samples_csv(csv, &vec);
        }

        let alive_all_time = vec.iter().all(|s| s.alive);
        let first = vec.first().cloned().unwrap_or_default();
        let last = vec.last().cloned().unwrap_or_default();
        let warmup_idx = if vec.len() >= 4 { vec.len() / 4 } else { 0 };
        let warmup = vec
            .get(warmup_idx)
            .cloned()
            .unwrap_or_else(|| first.clone());

        let peak_rss_kib = vec.iter().map(|s| s.rss_kib).max().unwrap_or(0);
        let peak_fds = vec.iter().map(|s| s.fd_count).max().unwrap_or(0);
        let peak_threads = vec.iter().map(|s| s.threads).max().unwrap_or(0);

        let dt = last.elapsed_s - first.elapsed_s;
        let avg_cpu_pct = if dt > 0.05 && last.cpu_ticks >= first.cpu_ticks {
            let cpu_sec = (last.cpu_ticks - first.cpu_ticks) as f64 / clk_tck();
            (cpu_sec / dt) * 100.0
        } else {
            0.0
        };

        let dmesg_after = snapshot_dmesg_nbd_lines();
        let new_dmesg_errors: Vec<String> = dmesg_after
            .into_iter()
            .filter(|line| !self.dmesg_before.contains(line))
            .collect();

        WatchdogSummary {
            samples: vec.len(),
            alive_all_time,
            initial_rss_kib: first.rss_kib,
            warmup_rss_kib: warmup.rss_kib,
            peak_rss_kib,
            final_rss_kib: last.rss_kib,
            initial_fds: first.fd_count,
            warmup_fds: warmup.fd_count,
            peak_fds,
            final_fds: last.fd_count,
            peak_threads,
            avg_cpu_pct,
            new_dmesg_errors,
        }
    }
}

fn write_samples_csv(path: &Path, samples: &[ProcSample]) -> Result<(), String> {
    if let Some(parent) = path.parent() {
        let _ = fs::create_dir_all(parent);
    }
    let mut out = String::from("elapsed_s,alive,rss_kib,fd_count,threads,cpu_ticks\n");
    for s in samples {
        let _ = writeln!(
            out,
            "{:.3},{},{},{},{},{}",
            s.elapsed_s,
            if s.alive { 1 } else { 0 },
            s.rss_kib,
            s.fd_count,
            s.threads,
            s.cpu_ticks
        );
    }
    fs::write(path, out).map_err(|e| format!("write {}: {e}", path.display()))
}
