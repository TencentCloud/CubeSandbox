// Copyright (C) 2026 Tencent. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//! TMPDIR=/path/on/test/disk cargo run --release --example bench_cache_policy -- writebehind hot
//! Append daemon options such as `--local-cache-writebehind-threads-max=1` to compare settings.
//! `--volume-policy=writebehind --volume-threshold=4M` sets local headers instead.
//! `--volume-policy=inherit --volume-threshold=0` uses both daemon defaults.
//! Measures the local backend directly. `hot` and `multi` include periodic
//! flushes in throughput but not in pwrite percentiles. `tail` and `tails`
//! sample dirty and writeback pages before flushing (Linux 6.5+ cachestat).

use cubestor::backend::local;
use cubestor::backend::overlay::{
    parse_size, LocalCacheOptions, LocalCachePolicy, WriteBehindConfig,
};
use cubestor::config;
use cubestor::core::IoFlags;
use cubestor::io_util::{read_header, AlignedBuf};
use std::fs::{self, File};
use std::os::fd::AsRawFd;
use std::os::unix::fs::DirBuilderExt;
use std::path::PathBuf;
use std::process::ExitCode;
use std::sync::Barrier;
use std::time::{Duration, Instant};

const MIB: usize = 1024 * 1024;
const USAGE: &str = "usage: bench_cache_policy POLICY hot|multi|seq|streams|tail|tails \
    [--volume-policy=inherit|MODE] [--volume-threshold=0|SIZE] [--local-cache-writebehind-KEY=VALUE]";

struct TempDir(PathBuf);

impl TempDir {
    fn create(path: PathBuf) -> std::io::Result<Self> {
        // Only take ownership after exclusive creation succeeds.
        fs::DirBuilder::new().mode(0o700).create(&path)?;
        Ok(Self(path))
    }
}

impl Drop for TempDir {
    fn drop(&mut self) {
        if let Err(e) = fs::remove_dir_all(&self.0) {
            eprintln!("remove {}: {e}", self.0.display());
        }
    }
}

fn dirty_pages(file: &File, off: u64) -> Option<u64> {
    // Linux x86_64 and aarch64. Not yet exported by our libc dependency.
    const SYS_CACHESTAT: libc::c_long = 451;
    let range = [off, (MIB / 2) as u64];
    let mut stats = [0u64; 5];
    // SAFETY: Linux cachestat reads two u64s and writes five u64s.
    let rc = unsafe {
        libc::syscall(
            SYS_CACHESTAT,
            file.as_raw_fd(),
            range.as_ptr(),
            stats.as_mut_ptr(),
            0,
        )
    };
    (rc == 0).then_some(stats[1] + stats[2])
}

fn parse_options(
    dir: &str,
    mode: &str,
    args: impl Iterator<Item = String>,
) -> Result<(config::AppConfig, LocalCacheOptions), String> {
    let mut cli = vec![
        "cubestord".into(),
        "--backend=local".into(),
        format!("--dir={dir}"),
        format!("--local-cache-policy={mode}"),
        "--follow=false".into(),
    ];
    let mut cache = LocalCacheOptions::default();
    for arg in args {
        if let Some(value) = arg.strip_prefix("--volume-policy=") {
            cache.policy = Some(if value == "inherit" {
                0
            } else {
                LocalCachePolicy::parse(value).map_err(|e| format!("--volume-policy: {e}"))? as u32
            });
        } else if let Some(value) = arg.strip_prefix("--volume-threshold=") {
            let bytes = parse_size(value).map_err(|e| format!("{arg}: {e}"))?;
            if bytes != 0 {
                WriteBehindConfig::validate_threshold(bytes).map_err(|e| format!("{arg}: {e}"))?;
            }
            cache.writebehind_threshold = Some(bytes as u32);
        } else if arg.starts_with("--local-cache-writebehind-") && arg.contains('=') {
            cli.push(arg);
        } else {
            return Err(format!("unexpected argument '{arg}'\n{USAGE}"));
        }
    }
    let (cfg, _) = config::load(&cli)?;
    Ok((cfg, cache))
}

fn main() -> ExitCode {
    match run() {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            eprintln!("bench_cache_policy: {e}");
            ExitCode::FAILURE
        }
    }
}

fn run() -> Result<(), Box<dyn std::error::Error>> {
    let args = std::env::args_os()
        .skip(1)
        .map(|arg| {
            arg.into_string()
                .map_err(|arg| format!("invalid UTF-8 argument {arg:?}"))
        })
        .collect::<Result<Vec<_>, _>>()?;
    let mut args = args.into_iter();
    let mode = args.next().ok_or(USAGE)?;
    let case = args.next().ok_or(USAGE)?;
    let (volumes, size, ops, every) = match case.as_str() {
        "hot" => (1, 4096, 16384, 2048),
        "multi" => (4, 4096, 4096, 2048),
        "streams" => (4, 65536, 1024, 1024),
        "seq" => (1, 65536, 4096, 256),
        "tail" => (1, 65536, 8, 0),
        "tails" => (64, 65536, 8, 0),
        _ => return Err(format!("unknown workload '{case}'\n{USAGE}").into()),
    };
    let dir = std::env::temp_dir().join(format!("cubestor-bench-{}", std::process::id()));
    let (cfg, cache) = parse_options(
        dir.to_str().ok_or("TMPDIR is not valid UTF-8")?,
        &mode,
        args,
    )?;
    let policy = cache
        .policy
        .and_then(LocalCachePolicy::from_code)
        .map_or("inherit", LocalCachePolicy::as_str);
    let mode = format!(
        "daemon={mode} volume={policy} threshold={}",
        cache.writebehind_threshold.unwrap_or(0)
    );
    let temp =
        TempDir::create(dir.clone()).map_err(|e| format!("create {}: {e}", dir.display()))?;
    let backend = config::build_backend(&cfg.backend, &cfg.volume_ratelimit)?;
    let mut sessions = Vec::new();
    for id in 0..volumes {
        let name = format!("vol{id}");
        local::create_with_cache(&temp.0, &name, (512 * MIB) as u64, 0, 4096, false, cache)?;
        let s = backend.open(&name, false)?;
        if size == 4096 {
            let buf = AlignedBuf::new(65536);
            for off in (0..16 * MIB).step_by(buf.len()) {
                s.pwrite(&buf, off as u64, IoFlags::default())?;
            }
            s.flush()?;
        }
        sessions.push(s);
    }
    let start = Barrier::new(volumes);
    let mut latencies = Vec::new();
    let mut times = Vec::new();
    let mut flush_ms = 0.0;
    std::thread::scope(|scope| -> cubestor::core::Result<()> {
        let mut workers = Vec::new();
        for (id, s) in sessions.iter().enumerate() {
            let start = &start;
            workers.push(scope.spawn(move || -> cubestor::core::Result<_> {
                let mut rng = 0xfedc_ba98_7654_3210u64 ^ id as u64;
                let mut buf = AlignedBuf::new(size);
                buf.fill(0x77);
                let mut samples = Vec::with_capacity(ops);
                let mut flush_time = Duration::ZERO;
                start.wait();
                let t = Instant::now();
                for i in 0..ops {
                    rng ^= rng << 13;
                    rng ^= rng >> 7;
                    rng ^= rng << 17;
                    let off = if size == 4096 {
                        (rng % 4096) * 4096
                    } else {
                        (i * size) as u64
                    };
                    let w = Instant::now();
                    s.pwrite(&buf, off, IoFlags::default())?;
                    samples.push(w.elapsed().as_nanos() as u64);
                    if every != 0 && (i + 1) % every == 0 {
                        let f = Instant::now();
                        s.flush()?;
                        flush_time += f.elapsed();
                    }
                }
                Ok((t.elapsed(), samples, flush_time))
            }));
        }
        for worker in workers {
            let (elapsed, samples, flush) = worker.join().expect("benchmark worker panicked")?;
            times.push(elapsed.as_secs_f64());
            latencies.extend(samples);
            flush_ms += flush.as_secs_f64() * 1000.0;
        }
        Ok(())
    })?;
    if every == 0 {
        let end = Instant::now();
        let mut files = Vec::with_capacity(volumes);
        for id in 0..volumes {
            let f = File::open(temp.0.join(format!("vol{id}")))?;
            let off = read_header(f.as_raw_fd())?.data_begin;
            files.push((f, off));
        }
        for ms in [0, 250, 1000] {
            std::thread::sleep(Duration::from_millis(ms).saturating_sub(end.elapsed()));
            let counts: Option<Vec<_>> =
                files.iter().map(|(f, off)| dirty_pages(f, *off)).collect();
            let Some(counts) = counts else {
                eprintln!("cachestat unavailable");
                break;
            };
            println!(
                "{mode} {case} at {ms}ms: {} dirty+writeback pages, {} of {volumes} files clean",
                counts.iter().sum::<u64>(),
                counts.iter().filter(|&&n| n == 0).count()
            );
        }
        for s in &sessions {
            s.flush()?;
        }
    } else {
        latencies.sort_unstable();
        let n = latencies.len();
        let iops = n as f64 / times.iter().copied().fold(0.0, f64::max);
        println!("{mode} {case} iops={iops:.0} MiB/s={:.1} p99_us={:.2} p999_us={:.2} avg_flush_ms={:.2} volume_s={times:.3?}",
            iops * size as f64 / MIB as f64, latencies[n*99/100] as f64 / 1000.0,
            latencies[n*999/1000] as f64 / 1000.0, flush_ms / (n/every) as f64);
    }
    drop(sessions);
    backend.shutdown();
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn options(args: &[&str]) -> Result<LocalCacheOptions, String> {
        parse_options("/tmp", "writeback", args.iter().copied().map(String::from))
            .map(|(_, cache)| cache)
    }

    #[test]
    fn volume_options_preserve_explicit_inheritance() {
        assert_eq!(options(&[]).unwrap(), LocalCacheOptions::default());
        let cache = options(&["--volume-policy=inherit", "--volume-threshold=0"]).unwrap();
        assert_eq!(cache.policy, Some(0));
        assert_eq!(cache.writebehind_threshold, Some(0));
        let cache = options(&["--volume-policy=writebehind", "--volume-threshold=4K"]).unwrap();
        assert_eq!(cache.policy, Some(LocalCachePolicy::WriteBehind as u32));
        assert_eq!(cache.writebehind_threshold, Some(4096));
    }

    #[test]
    fn invalid_options_identify_the_flag() {
        for (arg, flag) in [
            ("--volume-policy=invalid", "--volume-policy"),
            ("--volume-threshold=bad", "--volume-threshold"),
            ("--volume-threshold=4097", "--volume-threshold"),
            ("--volume-threshold=9M", "--volume-threshold"),
            (
                "--local-cache-writebehind-threshold=0",
                "local-cache-writebehind-threshold",
            ),
            ("--unknown", "--unknown"),
        ] {
            let err = options(&[arg]).unwrap_err();
            assert!(err.contains(flag), "{err}");
        }
    }

    #[test]
    fn temp_dir_respects_existing_contents_and_cleans_up_on_unwind() {
        let path = std::env::temp_dir().join(format!("cubestor-bench-test-{}", std::process::id()));
        let temp = TempDir::create(path.clone()).unwrap();
        let file = path.join("vol0");
        fs::write(&file, b"keep").unwrap();
        assert!(TempDir::create(path.clone()).is_err());
        assert_eq!(fs::read(file).unwrap(), b"keep");
        let result = std::panic::catch_unwind(move || {
            let _temp = temp;
            panic!("simulated benchmark failure");
        });
        assert!(result.is_err());
        assert!(!path.exists());
    }
}
