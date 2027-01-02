// Copyright © 2026 Tencent Corporation
//
// SPDX-License-Identifier: Apache-2.0

//! Micro-benchmark for the pagemap bit-61 CoW scan.
//!
//! Kept separate from `pagemap_anon.rs` so the production implementation and
//! its ordinary unit tests are not obscured by benchmark-only scaffolding.
//!
//! Ignored by default: it allocates up to `CUBE_PAGEMAP_BENCH_MIB` MiB of
//! file-backed memory. Run with `--ignored --nocapture`. Optional env:
//! `CUBE_PAGEMAP_BENCH_MIB` (comma-separated sizes, default `64,256,1024`) and
//! `CUBE_PAGEMAP_BENCH_ITERS` (default `7`).

use super::*;
use std::hint::black_box;
use std::io::Write;
use std::os::unix::io::AsRawFd;
use std::time::{Instant, SystemTime, UNIX_EPOCH};

struct PrivateFileMapping {
    ptr: *mut libc::c_void,
    length: usize,
    /// Page indices the fixture CoW-wrote, i.e. the pages a snapshot must save.
    cow_pages: Vec<usize>,
}

/// One in every `COW_STRIDE` pages is written by the fixture.
const COW_STRIDE: usize = 10;

impl PrivateFileMapping {
    fn new(size_mib: u64, page_size: u64) -> Self {
        let length = size_mib * 1024 * 1024;
        let path = std::env::temp_dir().join(format!(
            "cube_pagemap_bench_{}_{}",
            std::process::id(),
            SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let mut file = std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create_new(true)
            .open(&path)
            .expect("create benchmark backing file");

        let pattern = vec![0x5a; 1024 * 1024];
        for _ in 0..size_mib {
            file.write_all(&pattern)
                .expect("populate benchmark backing file");
        }

        let ptr = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                length as usize,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_PRIVATE,
                file.as_raw_fd(),
                0,
            )
        };
        assert_ne!(ptr, libc::MAP_FAILED, "MAP_PRIVATE fixture failed");
        std::fs::remove_file(path).expect("unlink benchmark backing file");

        // Restore-like workload: read every file page, then CoW-write 10%.
        let base = ptr as *mut u8;
        let pages = length / page_size;
        for page in 0..pages {
            unsafe {
                black_box(std::ptr::read_volatile(
                    base.add((page * page_size) as usize),
                ));
            }
        }
        let cow_pages: Vec<usize> = (0..pages as usize).step_by(COW_STRIDE).collect();
        for &page in &cow_pages {
            unsafe {
                std::ptr::write_volatile(base.add(page * page_size as usize), 0xc2);
            }
        }

        Self {
            ptr,
            length: length as usize,
            cow_pages,
        }
    }
}

impl Drop for PrivateFileMapping {
    fn drop(&mut self) {
        unsafe {
            libc::munmap(self.ptr, self.length);
        }
    }
}

fn median_ns(mut samples: Vec<u128>) -> u128 {
    samples.sort_unstable();
    let mid = samples.len() / 2;
    if samples.len() % 2 == 0 {
        (samples[mid - 1] + samples[mid]) / 2
    } else {
        samples[mid]
    }
}

// Pagemap flags can change between samples. Check that every known
// CoW write is covered, without requiring identical conservative extras.
fn check_coverage(runs: &PageRuns, mapping: &PrivateFileMapping, page_size: u64) {
    let mut ranges = runs.ranges.iter().peekable();
    for &page in &mapping.cow_pages {
        let gpa = page as u64 * page_size;
        while ranges.peek().is_some_and(|r| r.gpa + r.length <= gpa) {
            ranges.next();
        }
        assert!(
            ranges.peek().is_some_and(|r| r.gpa <= gpa),
            "missing CoW page {page}"
        );
    }
}

fn env_values(name: &str, default: &str) -> Vec<u64> {
    std::env::var(name)
        .unwrap_or_else(|_| default.to_string())
        .split(',')
        .map(|value| value.trim().parse().expect("invalid benchmark setting"))
        .collect()
}

/// Measure the bit-61 CoW scan on a restore-like `MAP_PRIVATE` mapping.
#[test]
#[ignore = "allocates up to 1 GiB of file-backed memory; cargo test -- --ignored (CUBE_PAGEMAP_BENCH_MIB / CUBE_PAGEMAP_BENCH_ITERS)"]
fn benchmark_get_anon_pages() {
    let page_size = host_page_size();
    let iterations = env_values("CUBE_PAGEMAP_BENCH_ITERS", "7")[0] as usize;
    assert!(iterations > 0);
    println!("page_size={page_size}, iterations={iterations}");
    println!("MiB  mode  target_threads  median_ms  cow_pages  last_saved_pages");

    for size_mib in env_values("CUBE_PAGEMAP_BENCH_MIB", "64,256,1024") {
        let mapping = PrivateFileMapping::new(size_mib, page_size);
        let host = mapping.ptr as u64;
        let region = MemoryRange {
            gpa: 0,
            length: mapping.length as u64,
        };
        let modes = ["bitmap", "serial", "adaptive"];
        let mut samples = [Vec::new(), Vec::new(), Vec::new()];
        let mut saved = [0; 3];
        let mut threads = [1; 3];

        // Rotate the order after a warm-up. Include opening pagemap and
        // constructing ranges in all modes, and check results outside timing.
        for round in 0..=iterations {
            for i in 0..modes.len() {
                let mode = (i + round) % modes.len();
                let start = Instant::now();
                let runs = match mode {
                    0 => {
                        let (bitmap, swapped) = scan_pagemap_cow_anon(host, region.length).unwrap();
                        let (ranges, pages) = coalesce_pages_to_ranges(0, &bitmap, page_size);
                        PageRuns {
                            ranges,
                            pages,
                            swapped,
                        }
                    }
                    1 => PagemapScanner::new(PAGEMAP_STREAM_BATCH_PAGES)
                        .unwrap()
                        .scan_partitioned(host, &region, 1, pagemap_entry_is_cow_anon)
                        .unwrap(),
                    _ => {
                        let scanner = PagemapScanner::new(PAGEMAP_STREAM_BATCH_PAGES).unwrap();
                        threads[mode] = scanner.threads(region.length);
                        scanner
                            .scan_region(host, &region, pagemap_entry_is_cow_anon)
                            .unwrap()
                    }
                };
                let elapsed = start.elapsed().as_nanos();
                check_coverage(black_box(&runs), &mapping, page_size);
                saved[mode] = runs.pages;
                if round > 0 {
                    samples[mode].push(elapsed);
                }
            }
        }
        for (i, times) in samples.into_iter().enumerate() {
            println!(
                "{} {} {} {:.3} {} {}",
                size_mib,
                modes[i],
                threads[i],
                median_ns(times) as f64 / 1e6,
                mapping.cow_pages.len(),
                saved[i]
            );
        }
    }
}
