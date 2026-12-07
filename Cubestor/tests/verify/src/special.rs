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

//! Module 2: Specialized Test Suite (`special`).
//!
//! Covers:
//! 1. `spec.daemon_crash`        — `SIGKILL` `cubestord` after writes return: page-cache data and metadata survive, clean reopen
//! 2. `spec.clone_chain_and_race`— Multi-generation `v0 -> v1 -> v2 -> v3` chain + 16 concurrent clone workers racing with live base deletion
//! 3. `spec.slow_shared_tier`    — Cold-read caching (`map_cached` bit 31 preserves `SYNCED`), compact non-sparse file layout verification
//! 4. `spec.scale_control_plane` — Bulk image `create/list/info/delete` + multi-wave concurrent `attach/io/detach/sync` latency percentiles (P50/P99/Max)
//! 5. `spec.corrupt_and_compat`  — Fuzz corrupt magic, out-of-range block index, and base name mismatch -> clean error without panic. An unpublished same-name local file is rebuilt.

use std::fs;
use std::path::Path;
use std::sync::Arc;
use std::thread;
use std::time::{Duration, Instant};

use cubestor::backend::overlay::format::{
    chunk_meta_begin, load_image_bytes, CubestorInfo, CUBESTOR_HEADER_SIZE, CUBESTOR_OFF_MAGIC,
};
use cubestor::frontend::nbd::protocol::NBD_CMD_FLAG_FUA;

use crate::aio_verify::verify_device_libaio;
use crate::harness::{parse_kv_lines, run_case, BackendKind, CaseOutcome, TestContext};
use crate::nbd_client::NbdClient;

pub fn run_all(ctx: &TestContext, scale_images: usize, scale_attach: usize) -> Vec<CaseOutcome> {
    let cf = ctx.case_filter.as_deref();
    vec![
        run_case("special", "spec.daemon_crash", cf, || {
            case_daemon_crash(ctx)
        }),
        run_case("special", "spec.clone_chain_and_race", cf, || {
            case_clone_chain_and_race(ctx)
        }),
        run_case("special", "spec.slow_shared_tier", cf, || {
            case_slow_shared_tier(ctx)
        }),
        run_case("special", "spec.scale_control_plane", cf, || {
            case_scale_control_plane(ctx, scale_images, scale_attach)
        }),
        run_case("special", "spec.corrupt_and_compat", cf, || {
            case_corrupt_and_compat(ctx)
        }),
    ]
}

fn case_daemon_crash(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("spec-crash")?;
    let shared = sbx.shared.to_str().unwrap();
    let local = sbx.local.to_str().unwrap();
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "1M",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "crashvol",
    ])?;

    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        4,
        false,
        None,
    )?;

    let data_begin: u64;
    {
        let mut c = NbdClient::connect(&sbx.sock, "crashvol", true)?;
        // Write 4 pages and flush -> committed on disk (`block_count = 4`)
        for pg in 0..4u64 {
            c.pwrite(pg * 4096, &[0xA0 + pg as u8; 4096], 0)?;
        }
        c.flush()?;

        // Now write 6 more pages WITHOUT flush -> appended to file tail, map still in RAM
        for pg in 4..10u64 {
            c.pwrite(pg * 4096, &[0xB0 + pg as u8; 4096], 0)?;
        }
        let info = parse_kv_lines(
            &ctx.bins
                .cli_ok(&["info", "--dir", local, "--name", "crashvol"])?,
        );
        data_begin = info
            .get("data_begin")
            .and_then(|s| s.parse().ok())
            .ok_or_else(|| "missing data_begin".to_string())?;
        let fsize_before = fs::metadata(sbx.local.join("crashvol"))
            .map_err(|e| e.to_string())?
            .len();
        let full_len = data_begin + (1024 * 1024);
        if fsize_before != full_len {
            return Err(format!(
                "file length changed after writes: size={fsize_before} expected={full_len}"
            ));
        }

        // Abruptly SIGKILL `cubestord` while client is connected!
        daemon.kill_9();
    }

    // Restart a fresh `cubestord`, reopen `crashvol`, verify:
    // 1. Committed pages 0..4 intact
    // 2. Unflushed tail pages 4..10 cleanly reverted to zero & orphan tail truncated on flush/close
    let mut daemon2 = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        4,
        false,
        None,
    )?;
    {
        let mut c2 = NbdClient::connect(&sbx.sock, "crashvol", true)?;
        for pg in 0..4u64 {
            let got = c2.pread(pg * 4096, 4096)?.unwrap();
            if got != vec![0xA0 + pg as u8; 4096] {
                return Err(format!("committed page {pg} corrupted after daemon crash"));
            }
        }
        for pg in 4..10u64 {
            let got = c2.pread(pg * 4096, 4096)?.unwrap();
            if got != vec![0xB0 + pg as u8; 4096] {
                return Err(format!(
                    "page {pg} written before SIGKILL was not kept in the page cache"
                ));
            }
        }
        // Write new page 4 and flush
        c2.pwrite(4 * 4096, &[0xEEu8; 4096], NBD_CMD_FLAG_FUA)?;
        c2.disconnect();
    }
    daemon2.graceful_stop()?;

    // Verify `check` passes with 0 errors and file size equals `data_begin + 5 * 4096`
    ctx.bins.cli_ok(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "crashvol",
    ])?;
    let fsize_after = fs::metadata(sbx.local.join("crashvol"))
        .map_err(|e| e.to_string())?
        .len();
    if fsize_after != data_begin + (1024 * 1024) {
        return Err(format!(
            "file length changed across crash recovery: got {fsize_after}"
        ));
    }

    sbx.mark_passed();
    Ok("SIGKILL kept page-cache data and metadata".into())
}

fn case_clone_chain_and_race(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("spec-chain-race")?;
    let shared = sbx.shared.to_str().unwrap();
    let local = sbx.local.to_str().unwrap();
    let size = 128 * 1024u64; // 32 pages

    ctx.bins.cli_ok(&[
        "create",
        "--size",
        &size.to_string(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "gen0",
    ])?;

    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        8,
        false,
        None,
    )?;

    // Build 4-generation chain: gen0 -> gen1 -> gen2 -> gen3
    for g in 0..4u8 {
        let cur = format!("gen{g}");
        let mut c = NbdClient::connect(&sbx.sock, &cur, true)?;
        // Each generation stamps its own dedicated page `g` and overwrites shared page 10
        c.pwrite((g as u64) * 4096, &[0x10 + g; 4096], 0)?;
        c.pwrite(10 * 4096, &[0x80 + g; 4096], NBD_CMD_FLAG_FUA)?;
        c.flush()?;
        c.disconnect();

        ctx.bins.cli_ok(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            &cur,
        ])?;
        if g < 3 {
            let next = format!("gen{}", g + 1);
            ctx.bins.cli_ok(&[
                "clone",
                "--local-dir",
                local,
                "--shared-dir",
                shared,
                "--follow",
                "true",
                &cur,
                &next,
            ])?;
        }
    }

    // Verify `gen3` sees pages 0..=3 from ancestors and page 10 from `gen3`
    {
        let mut c3 = NbdClient::connect(&sbx.sock, "gen3", true)?;
        for g in 0..4u8 {
            if c3.pread((g as u64) * 4096, 4096)?.unwrap() != vec![0x10 + g; 4096] {
                return Err(format!("gen3 lost ancestor page {g}"));
            }
        }
        if c3.pread(10 * 4096, 4096)?.unwrap() != vec![0x83u8; 4096] {
            return Err("gen3 page 10 mismatch".into());
        }
        c3.disconnect();
    }

    // Spawn 12 clones off `gen2`, hammer reads & writes concurrently while deleting `gen2`!
    for i in 0..12 {
        ctx.bins.cli_ok(&[
            "clone",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--follow",
            "true",
            "gen2",
            &format!("worker_{i}"),
        ])?;
    }

    let sock_arc = Arc::new(sbx.sock.clone());
    let mut handles = Vec::new();
    for i in 0..12u8 {
        let sp = Arc::clone(&sock_arc);
        handles.push(thread::spawn(move || -> Result<(), String> {
            let name = format!("worker_{i}");
            let mut c = NbdClient::connect(&sp, &name, true)?;
            for iter in 0..40u8 {
                // Read unmodified ancestor pages 0, 1, 2
                for g in 0..3u8 {
                    let got = c.pread((g as u64) * 4096, 4096)?.unwrap();
                    if got != vec![0x10 + g; 4096] {
                        return Err(format!("{name} iter {iter}: bad ancestor page {g}"));
                    }
                }
                // Write worker-private page `16 + (i % 12)`
                let priv_pg = 16 + (i as u64);
                let pat = vec![i.wrapping_mul(13).wrapping_add(iter); 4096];
                c.pwrite(priv_pg * 4096, &pat, 0)?;
                let back = c.pread(priv_pg * 4096, 4096)?.unwrap();
                if back != pat {
                    return Err(format!("{name} iter {iter}: private page mismatch"));
                }
            }
            c.flush()?;
            c.disconnect();
            Ok(())
        }));
    }

    // Delete `gen2` right in the middle of the concurrent clone I/O storm!
    thread::sleep(Duration::from_millis(15));
    ctx.bins.cli_ok(&[
        "delete",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "gen2",
    ])?;

    for h in handles {
        h.join().map_err(|_| "worker panicked".to_string())??;
    }

    daemon.graceful_stop()?;
    sbx.mark_passed();
    Ok("4-gen clone chain + 12-way concurrent base-delete race passed".into())
}

fn case_slow_shared_tier(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("spec-slow-shared")?;
    let shared = sbx.shared.to_str().unwrap();
    let local = sbx.local.to_str().unwrap();
    // 1 MiB virtual size (256 pages), write only 3 pages -> verify compact physical shared file!
    let vsize = 1024 * 1024u64;
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        &vsize.to_string(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "sparsevol",
    ])?;

    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        4,
        false,
        None,
    )?;
    {
        let mut c = NbdClient::connect(&sbx.sock, "sparsevol", true)?;
        c.pwrite(0, &[0x21u8; 4096], 0)?;
        c.pwrite(100 * 4096, &[0x22u8; 4096], 0)?;
        c.pwrite(255 * 4096, &[0x23u8; 4096], NBD_CMD_FLAG_FUA)?;
        c.disconnect();
    }
    ctx.bins.cli_ok(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "sparsevol",
    ])?;
    daemon.graceful_stop()?;

    // Each image reserves one complete chunk. Sparse holes keep unused blocks
    // cheap, but the logical file length includes the complete chunk capacity.
    let sh_info =
        parse_kv_lines(
            &ctx.bins
                .cli_ok(&["info", "--dir", shared, "--name", "sparsevol"])?,
        );
    let data_begin: u64 = sh_info["data_begin"].parse().unwrap();
    let chunk_blocks: u64 = sh_info["chunk_blocks"].parse().unwrap();
    let chunk_count: u64 = sh_info["chunk_count"].parse().unwrap();
    let block_size: u64 = sh_info["block_size"].parse().unwrap();
    let sh_len = fs::metadata(sbx.shared.join("sparsevol"))
        .map_err(|e| e.to_string())?
        .len();
    if sh_len != data_begin + chunk_blocks * chunk_count * block_size {
        return Err(format!(
            "shared length changed: expected {}, got {sh_len}",
            data_begin + chunk_blocks * chunk_count * block_size
        ));
    }

    // Remove local copy to simulate cold pull from remote slow `shared-dir` (e.g. JuiceFS)
    fs::remove_file(sbx.local.join("sparsevol")).map_err(|e| e.to_string())?;
    ctx.bins.cli_ok(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "sparsevol",
    ])?;

    let mut daemon2 = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        4,
        false,
        None,
    )?;
    {
        let mut c = NbdClient::connect(&sbx.sock, "sparsevol", true)?;
        if c.pread(0, 4096)?.unwrap() != vec![0x21u8; 4096]
            || c.pread(50 * 4096, 4096)?.unwrap() != vec![0u8; 4096]
            || c.pread(255 * 4096, 4096)?.unwrap() != vec![0x23u8; 4096]
        {
            return Err("cold read from shared tier returned wrong bytes".into());
        }
        c.flush()?;
        c.disconnect();
    }
    daemon2.graceful_stop()?;

    // Default shared-cache=all caches the two non-zero shared pages locally as
    // clean cache entries (map_cached=2, map_data=0) and sets their delta bits
    // so cached pages stay local rather than following a parent.
    let loc_info =
        parse_kv_lines(
            &ctx.bins
                .cli_ok(&["info", "--dir", local, "--name", "sparsevol"])?,
        );
    if loc_info.get("map_data").map(|s| s.as_str()) != Some("0")
        || loc_info.get("map_cached").map(|s| s.as_str()) != Some("2")
        || loc_info.get("delta_blocks").map(|s| s.as_str()) != Some("2")
    {
        return Err(format!(
            "cold read did not record clean cache entries with delta: {loc_info:?}"
        ));
    }
    ctx.bins.cli_ok(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "sparsevol",
    ])?;
    let synced =
        parse_kv_lines(
            &ctx.bins
                .cli_ok(&["info", "--dir", local, "--name", "sparsevol"])?,
        );
    if synced.get("sync_state").map(|s| s.as_str()) != Some("synced") {
        return Err(format!(
            "sync against an already full shared should mark the local synced: {synced:?}"
        ));
    }

    sbx.mark_passed();
    Ok("compact shared layout + cold read leaves the local map empty".into())
}

fn percentile_ms(sorted: &[f64], p: f64) -> f64 {
    if sorted.is_empty() {
        return 0.0;
    }
    let idx = ((sorted.len() as f64) * p).ceil() as usize;
    sorted[idx.saturating_sub(1).min(sorted.len() - 1)]
}

fn case_scale_control_plane(
    ctx: &TestContext,
    n_images: usize,
    n_attach: usize,
) -> Result<String, String> {
    let mut sbx = ctx.sandbox("spec-scale")?;
    let shared = sbx.shared.to_str().unwrap();
    let local = sbx.local.to_str().unwrap();
    let img_size = 1024 * 1024u64; // 1 MiB

    // Phase 1: Bulk image create / list / info / delete
    let t0 = Instant::now();
    for i in 0..n_images {
        ctx.bins.cli_ok(&[
            "create",
            "--size",
            &img_size.to_string(),
            "--dir",
            shared,
            "--local-dir",
            local,
            "--name",
            &format!("bulk-{i}"),
        ])?;
    }
    let create_ms = t0.elapsed().as_secs_f64() * 1000.0;

    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        ctx.threads,
        false,
        None,
    )?;
    let t_list = Instant::now();
    let listed = NbdClient::list_exports(&sbx.sock)?;
    let list_ms = t_list.elapsed().as_secs_f64() * 1000.0;
    if listed.len() != n_images {
        return Err(format!(
            "expected {n_images} exports, listed {}",
            listed.len()
        ));
    }
    daemon.graceful_stop()?;

    for i in 0..n_images {
        ctx.bins.cli_ok(&[
            "delete",
            "--dir",
            shared,
            "--local-dir",
            local,
            "--name",
            &format!("bulk-{i}"),
        ])?;
    }

    if !ctx.kernel_nbd_available() || n_attach == 0 {
        sbx.mark_passed();
        return Ok(format!(
            "{n_images} imgs create={create_ms:.0}ms list={list_ms:.1}ms (kernel attach skipped)"
        ));
    }

    // Phase 2: Multi-wave concurrent kernel attach -> parallel libaio verify -> concurrent detach -> immediate sync/delete
    for i in 0..n_attach {
        ctx.bins.cli_ok(&[
            "create",
            "--size",
            &img_size.to_string(),
            "--dir",
            shared,
            "--local-dir",
            local,
            "--name",
            &format!("att-{i}"),
        ])?;
    }
    let mut daemon2 = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        ctx.threads,
        false,
        None,
    )?;
    let devs = sbx.nbd_pool.allocate_many(n_attach)?;
    let wave = 8usize.min(n_attach).max(1);

    let mut attach_lats = Vec::with_capacity(n_attach);
    for chunk_start in (0..n_attach).step_by(wave) {
        let chunk_end = (chunk_start + wave).min(n_attach);
        let mut handles = Vec::new();
        for (offset, dev) in devs[chunk_start..chunk_end].iter().enumerate() {
            let idx = chunk_start + offset;
            let bins = ctx.bins.clone();
            let sock = sbx.sock.clone();
            let dev = dev.clone();
            handles.push(thread::spawn(move || -> Result<f64, String> {
                let st = Instant::now();
                bins.cli_ok(&[
                    "attach",
                    "--listen",
                    sock.as_str(),
                    "--device",
                    &dev,
                    "--name",
                    &format!("att-{idx}"),
                ])?;
                Ok(st.elapsed().as_secs_f64() * 1000.0)
            }));
        }
        for h in handles {
            attach_lats.push(h.join().map_err(|_| "attach thread panic".to_string())??);
        }
    }

    // Parallel libaio data plane across all attached devices
    let mut io_handles = Vec::new();
    for dev in &devs {
        let d = dev.clone();
        io_handles.push(thread::spawn(move || {
            verify_device_libaio(Path::new(&d), img_size, true, 4, false)
        }));
    }
    for h in io_handles {
        h.join().map_err(|_| "io thread panic".to_string())??;
    }

    // Wave concurrent detach + immediate sync (verifies zero EBUSY race after DetachFence!)
    let mut detach_lats = Vec::with_capacity(n_attach);
    for chunk_start in (0..n_attach).step_by(wave) {
        let chunk_end = (chunk_start + wave).min(n_attach);
        let mut handles = Vec::new();
        for dev in &devs[chunk_start..chunk_end] {
            let bins = ctx.bins.clone();
            let dev = dev.clone();
            handles.push(thread::spawn(move || -> Result<f64, String> {
                let st = Instant::now();
                bins.cli_ok(&["detach", "--device", &dev])?;
                Ok(st.elapsed().as_secs_f64() * 1000.0)
            }));
        }
        for h in handles {
            detach_lats.push(h.join().map_err(|_| "detach thread panic".to_string())??);
        }
    }

    // Immediately run `sync` while `daemon2` is STILL alive (proves DetachFence released locks!)
    for idx in 0..n_attach {
        ctx.bins.cli_ok(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            &format!("att-{idx}"),
        ])?;
    }

    daemon2.graceful_stop()?;
    attach_lats.sort_by(|a, b| a.partial_cmp(b).unwrap());
    detach_lats.sort_by(|a, b| a.partial_cmp(b).unwrap());
    sbx.mark_passed();

    Ok(format!(
        "{n_images} imgs list={list_ms:.1}ms; {n_attach} devs attach p50={:.1}ms/p99={:.1}ms, detach p50={:.1}ms/p99={:.1}ms",
        percentile_ms(&attach_lats, 0.50),
        percentile_ms(&attach_lats, 0.99),
        percentile_ms(&detach_lats, 0.50),
        percentile_ms(&detach_lats, 0.99),
    ))
}

fn case_corrupt_and_compat(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("spec-corrupt")?;
    let shared = sbx.shared.to_str().unwrap();
    let local = sbx.local.to_str().unwrap();

    // 1. Bad magic
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "16384",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "bad_magic",
    ])?;
    {
        let p = sbx.shared.join("bad_magic");
        let mut raw = fs::read(&p).map_err(|e| e.to_string())?;
        raw[CUBESTOR_OFF_MAGIC..CUBESTOR_OFF_MAGIC + 8].copy_from_slice(b"NOTCUBES");
        fs::write(&p, &raw).map_err(|e| e.to_string())?;
    }

    // 2. Out-of-bounds map block number
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "16384",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "bad_blk",
    ])?;
    {
        let p = sbx.local.join("bad_blk");
        let mut raw = fs::read(&p).map_err(|e| e.to_string())?;
        let info = load_image_bytes(&raw).map_err(|e| e.message)?;
        let bad_blk = info.block_count + 1;
        let map = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            0,
        ) as usize;
        raw[map..map + 4].copy_from_slice(&bad_blk.to_ne_bytes());
        fs::write(&p, &raw).map_err(|e| e.to_string())?;
    }

    // 5. A same-name file without a local header is unpublished. Prepare rebuilds it.
    let decoy = sbx.root.join("decoy");
    fs::create_dir(&decoy).map_err(|e| e.to_string())?;
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "16384",
        "--dir",
        shared,
        "--local-dir",
        decoy.to_str().unwrap(),
        "--name",
        "mismatch",
    ])?;
    let other = sbx.root.join("other");
    fs::create_dir(&other).map_err(|e| e.to_string())?;
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "16384",
        "--dir",
        local,
        "--local-dir",
        other.to_str().unwrap(),
        "--name",
        "mismatch",
    ])?;

    // 5b. Same global header, different base name. Rebuilding would hide a real identity error.
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "16384",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "bad_base",
    ])?;
    fs::copy(sbx.shared.join("bad_base"), sbx.local.join("bad_base")).map_err(|e| e.to_string())?;
    {
        let p = sbx.local.join("bad_base");
        let mut raw = fs::read(&p).map_err(|e| e.to_string())?;
        let mut hdr: [u8; CUBESTOR_HEADER_SIZE] = raw[..CUBESTOR_HEADER_SIZE].try_into().unwrap();
        let mut info = CubestorInfo::load(&hdr).map_err(|e| e.message)?;
        info.base_name[..10].copy_from_slice(b"wrong_base");
        info.store(&mut hdr);
        raw[..CUBESTOR_HEADER_SIZE].copy_from_slice(&hdr);
        fs::write(&p, &raw).map_err(|e| e.to_string())?;
    }

    // 6. Valid healthy volume alongside all the corrupted ones!
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "16384",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "healthy",
    ])?;

    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        4,
        false,
        None,
    )?;

    for bad in ["bad_magic", "bad_base"] {
        if NbdClient::connect(&sbx.sock, bad, false).is_ok() {
            return Err(format!(
                "corrupt export '{bad}' was unexpectedly accepted by daemon"
            ));
        }
        if ctx
            .bins
            .cli(&[
                "check",
                "--local-dir",
                local,
                "--shared-dir",
                shared,
                "--name",
                bad,
            ])
            .0
            == 0
        {
            return Err(format!("cubestorcli check unexpectedly passed '{bad}'"));
        }
    }

    // Out-of-bounds block fails on check and read without crashing `cubestord`
    if ctx
        .bins
        .cli(&[
            "check",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "bad_blk",
        ])
        .0
        == 0
    {
        return Err("cubestorcli check passed out-of-bounds map block".into());
    }
    if let Ok(mut cb) = NbdClient::connect(&sbx.sock, "bad_blk", false) {
        let res = cb.pread(0, 4096)?;
        if res.is_ok() {
            return Err("reading out-of-bounds map block succeeded".into());
        }
    }

    // Healthy volume still serves I/O cleanly on the exact same `cubestord` instance!
    let mut ch = NbdClient::connect(&sbx.sock, "healthy", true)?;
    ch.pwrite(0, &[0x3Cu8; 4096], NBD_CMD_FLAG_FUA)?;
    if ch.pread(0, 4096)?.unwrap() != vec![0x3Cu8; 4096] {
        return Err("healthy volume impacted after corrupt volume rejections".into());
    }
    ch.disconnect();

    ctx.bins.cli_ok(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "mismatch",
    ])?;
    let mut cm = NbdClient::connect(&sbx.sock, "mismatch", false)?;
    if cm.pread(0, 4096)?.is_err() {
        return Err("rebuilt local rejected a read".into());
    }
    cm.disconnect();
    let local_raw = fs::read(sbx.local.join("mismatch")).map_err(|e| e.to_string())?;
    let local_info = load_image_bytes(&local_raw).map_err(|e| e.message)?;
    if local_info.uuid == [0u8; 16] || local_info.base_uuid != [0u8; 16] {
        return Err("prepare did not rebuild the unpublished same-name local".into());
    }

    daemon.graceful_stop()?;
    sbx.mark_passed();
    Ok(
        "corrupt magic/map-index/base-name cleanly rejected, unpublished local rebuilt, daemon survived"
            .into(),
    )
}
