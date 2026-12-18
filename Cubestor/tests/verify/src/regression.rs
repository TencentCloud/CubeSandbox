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

//! Module 1: Automated Regression Test Suite (`regression`).
//!
//! Covers:
//! 1. `reg.config_cli`          — Config INI parsing, CLI overrides, error rejection, `--daemon`, `--listen --run`, legacy syntax
//! 2. `reg.backend_conformance` — Direct `Backend` + `Session` contract across all backends
//! 3. `reg.nbd_protocol`        — Handshake, structured/simple replies, `base:allocation`, pipelining, malformed fuzz
//! 4. `reg.overlay_lifecycle`   — `create` -> lazy local -> `flush` -> `sync` -> `clone` (`follow=true/false`) -> live `delete` fallback -> `diff`/`check`/`export`
//! 5. `reg.local_lifecycle`     — `local create/list/flush/delete` + live `local clone`
//! 6. `reg.data_correctness_matrix` — Byte-exact shadow oracle across write/RMW/write_zeroes/flush/sync/clone/prepare/delete DAG
//! 7. `reg.kernel_io_fs_mmap`   — Kernel `/dev/nbdN` × `{overlay, local}`: `attach`, `devices`, `DetachFence`, `libaio` 16MiB verify, `mkfs.xfs`/`ext4` mount + file IO + `MAP_SHARED` `mmap`

use std::fs;
use std::io::{Read, Write};
use std::net::TcpStream;
use std::os::fd::AsRawFd;
use std::path::Path;
use std::process::Command;
use std::sync::Arc;
use std::thread;
use std::time::Duration;

use cubestor::backend::local::{self, LocalBackend};
use cubestor::backend::overlay::format::{CUBESTOR_L_F_FOLLOW, EXTENT_HOLE, EXTENT_ZERO};
use cubestor::backend::overlay::OverlayBackend;
use cubestor::config;
use cubestor::core::{Backend, Extent, IoFlags};
use cubestor::frontend::nbd::protocol::*;

use crate::aio_verify::{
    verify_device_libaio, verify_device_readonly_libaio, verify_overlay_image_all,
};
use crate::harness::{
    parse_kv_lines, run_case, BackendKind, CaseOutcome, FrontendKind, TestContext,
};
use crate::nbd_client::NbdClient;

pub fn run_all(ctx: &TestContext) -> Vec<CaseOutcome> {
    let cf = ctx.case_filter.as_deref();
    let mut out = Vec::new();

    out.push(run_case("regression", "reg.config_cli", cf, || {
        case_config_and_cli(ctx)
    }));

    if FrontendKind::DirectSession.matches_filter(ctx.frontend_filter.as_deref()) {
        for bk in [
            BackendKind::Overlay { follow: true },
            BackendKind::Overlay { follow: false },
            BackendKind::Local,
        ] {
            if !bk.matches_filter(ctx.backend_filter.as_deref()) {
                continue;
            }
            let name = format!("reg.backend_conformance.{}", bk.as_str());
            out.push(run_case("regression", &name, cf, || {
                case_backend_conformance(ctx, bk)
            }));
        }
    }

    if FrontendKind::NbdSocket.matches_filter(ctx.frontend_filter.as_deref()) {
        out.push(run_case("regression", "reg.nbd_protocol", cf, || {
            case_nbd_protocol(ctx)
        }));
    }

    if (BackendKind::Overlay { follow: true }).matches_filter(ctx.backend_filter.as_deref()) {
        out.push(run_case("regression", "reg.overlay_lifecycle", cf, || {
            case_overlay_lifecycle(ctx)
        }));
        out.push(run_case(
            "regression",
            "reg.data_correctness_matrix",
            cf,
            || case_data_correctness_matrix(ctx),
        ));
        out.push(run_case("regression", "reg.local_block_remap", cf, || {
            case_local_block_remap(ctx)
        }));
    }

    if BackendKind::Local.matches_filter(ctx.backend_filter.as_deref()) {
        out.push(run_case("regression", "reg.local_lifecycle", cf, || {
            case_local_lifecycle(ctx)
        }));
    }

    out.extend(crate::coverage::run_all(ctx));

    if FrontendKind::NbdKernel.matches_filter(ctx.frontend_filter.as_deref()) {
        for bk in [
            BackendKind::Overlay { follow: true },
            BackendKind::Overlay { follow: false },
            BackendKind::Local,
        ] {
            if !bk.matches_filter(ctx.backend_filter.as_deref()) {
                continue;
            }
            let name = format!("reg.kernel_io_fs_mmap.{}", bk.as_str());
            out.push(run_case("regression", &name, cf, || {
                case_kernel_io_fs_mmap(ctx, bk)
            }));
        }
    }

    out
}

fn case_config_and_cli(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("reg-config")?;
    let cfg_path = sbx.root.join("test.conf");
    fs::write(
        &cfg_path,
        format!(
            "# comment line\n[common]\nthreads = 4\nreadonly = false\npidfile = \"{}\"\n\n[frontend]\ntype = nbd\nlisten = \"{}\"\n\n[backend]\ntype = overlay\nlocal_dir = \"{}\"\nshared_dir = \"{}\"\n",
            sbx.pidfile.display(),
            sbx.sock,
            sbx.local.display(),
            sbx.shared.display(),
        ),
    )
    .map_err(|e| e.to_string())?;

    // CLI override precedence over config file
    let args = vec![
        "cubestord".to_string(),
        "--config".into(),
        cfg_path.display().to_string(),
        "--threads".into(),
        "12".into(),
        "--readonly".into(),
        "--follow=false".into(),
    ];
    let (app, _) = config::load(&args)?;
    if app.common.threads != Some(12) || !app.common.readonly {
        return Err(format!("CLI override failed: {:?}", app.common));
    }
    match app.backend {
        config::BackendConfig::Overlay { follow_enabled, .. } => {
            if follow_enabled {
                return Err("expected follow_enabled=false from --follow=false".into());
            }
        }
        _ => return Err("expected overlay backend".into()),
    }

    // Invalid config section/key must fail cleanly
    let bad_cfg = sbx.root.join("bad.conf");
    fs::write(&bad_cfg, "[backend]\ntype = local\nunknown_field = 123\n")
        .map_err(|e| e.to_string())?;
    if config::load(&[
        "cubestord".into(),
        "--config".into(),
        bad_cfg.display().to_string(),
    ])
    .is_ok()
    {
        return Err("expected unknown backend key to fail".into());
    }

    // Test `--listen --run CMD` lifecycle
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "8192",
        "--dir",
        sbx.shared.to_str().unwrap(),
        "--local-dir",
        sbx.local.to_str().unwrap(),
        "--name",
        "runvol",
    ])?;
    let run_out = sbx.root.join("run.out");
    let run_cmd = format!(
        "{} list volume --shared-dir {} --local-dir {} > {}",
        ctx.bins.cubestorcli.display(),
        sbx.shared.display(),
        sbx.local.display(),
        run_out.display()
    );
    let st = Command::new(&ctx.bins.cubestord)
        .args([
            "--frontend",
            "nbd",
            "--multi-instance",
            "--listen",
            "127.0.0.1:0",
            "--run",
            &run_cmd,
            "--backend",
            "overlay",
            "--local-dir",
            sbx.local.to_str().unwrap(),
            "--shared-dir",
            sbx.shared.to_str().unwrap(),
        ])
        .status()
        .map_err(|e| format!("spawn --run: {e}"))?;
    if !st.success() {
        return Err(format!("cubestord --listen --run exited with {st}"));
    }
    let listed = fs::read_to_string(&run_out).map_err(|e| e.to_string())?;
    if listed.trim() != "runvol size 8192" {
        return Err(format!("unexpected --run list output: '{listed}'"));
    }

    // Test `--daemon` + `--pidfile` mode and clean SIGTERM shutdown
    let daemon_listen = crate::harness::reserve_loopback_port();
    let daemon_pidf = sbx.root.join("daemon.pid");
    let st = Command::new(&ctx.bins.cubestord)
        .args([
            "--frontend",
            "nbd",
            "--multi-instance",
            "--daemon",
            "--pidfile",
            daemon_pidf.to_str().unwrap(),
            "--listen",
            daemon_listen.as_str(),
            "--backend",
            "overlay",
            "--local-dir",
            sbx.local.to_str().unwrap(),
            "--shared-dir",
            sbx.shared.to_str().unwrap(),
        ])
        .status()
        .map_err(|e| format!("spawn --daemon: {e}"))?;
    if !st.success() {
        return Err("cubestord --daemon parent failed".into());
    }
    for _ in 0..100 {
        if TcpStream::connect(daemon_listen.as_str()).is_ok() && daemon_pidf.exists() {
            break;
        }
        thread::sleep(Duration::from_millis(20));
    }
    let dpid: i32 = fs::read_to_string(&daemon_pidf)
        .map_err(|e| format!("read daemon pidfile: {e}"))?
        .trim()
        .parse()
        .map_err(|e: std::num::ParseIntError| e.to_string())?;
    let exports = NbdClient::list_exports(&daemon_listen)?;
    if exports != vec!["runvol".to_string()] {
        unsafe { libc::kill(dpid, libc::SIGTERM) };
        return Err(format!("unexpected daemon exports: {exports:?}"));
    }
    unsafe { libc::kill(dpid, libc::SIGTERM) };
    for _ in 0..50 {
        if unsafe { libc::kill(dpid, 0) } != 0 {
            break;
        }
        thread::sleep(Duration::from_millis(20));
    }

    sbx.mark_passed();
    Ok("INI + CLI override + --run + --daemon verified".into())
}

fn case_backend_conformance(ctx: &TestContext, bk: BackendKind) -> Result<String, String> {
    let mut sbx = ctx.sandbox(&format!("reg-conf-{}", bk.as_str()))?;
    let size = 64 * 1024u64;

    let (backend, export_name): (Arc<dyn Backend>, &str) = match bk {
        BackendKind::Overlay { follow } => {
            ctx.bins.cli_ok(&[
                "create",
                "--size",
                &size.to_string(),
                "--dir",
                sbx.shared.to_str().unwrap(),
                "--local-dir",
                sbx.local.to_str().unwrap(),
                "--name",
                "vol",
            ])?;
            (
                Arc::new(
                    OverlayBackend::open(&sbx.local, &sbx.shared, follow).map_err(|e| e.message)?,
                ),
                "vol",
            )
        }
        BackendKind::Local => {
            local::create(&sbx.files, "vol", size, 0, 4096).map_err(|e| e.message)?;
            (
                Arc::new(LocalBackend::open(&sbx.files, true).map_err(|e| e.message)?),
                "vol",
            )
        }
    };

    let s = backend.open(export_name, false).map_err(|e| e.message)?;
    let pat = vec![0x9Du8; 4096];
    s.pwrite(&pat, 0, IoFlags::default())
        .map_err(|e| e.message)?;
    s.pwrite(&[0x37u8; 900], 4096 + 250, IoFlags(IoFlags::FUA))
        .map_err(|e| e.message)?;
    let cross: Vec<u8> = (0..5000).map(|i| ((i * 13) & 0xff) as u8).collect();
    s.pwrite(&cross, 16384 + 1024, IoFlags::default())
        .map_err(|e| e.message)?;

    let mut rbuf = vec![0u8; 5000];
    s.pread(&mut rbuf, 16384 + 1024, IoFlags::default())
        .map_err(|e| e.message)?;
    if rbuf != cross {
        return Err("cross-page read mismatch".into());
    }

    s.write_zeroes(0, 4096, IoFlags::default())
        .map_err(|e| e.message)?;
    let mut page = [0u8; 4096];
    s.pread(&mut page, 0, IoFlags::default())
        .map_err(|e| e.message)?;
    if page.iter().any(|&b| b != 0) {
        return Err("zeroed page did not read as zero".into());
    }

    s.write_zeroes(4096, 4096, IoFlags(IoFlags::FAST_ZERO))
        .map_err(|e| e.message)?;
    s.pread(&mut page, 4096, IoFlags::default())
        .map_err(|e| e.message)?;
    if page.iter().any(|&b| b != 0) {
        return Err("FAST_ZERO page did not read as zero".into());
    }

    let mut exts: Vec<Extent> = Vec::new();
    s.extents(0, size as u32, IoFlags::default(), &mut exts)
        .map_err(|e| e.message)?;
    let total: u64 = exts.iter().map(|e| e.length as u64).sum();
    if total != size {
        return Err(format!("extents length sum {total} != {size}"));
    }

    s.flush().map_err(|e| e.message)?;
    drop(s);

    let s_ro = backend.open(export_name, true).map_err(|e| e.message)?;
    if s_ro.pwrite(&[1, 2, 3, 4], 0, IoFlags::default()).is_ok() {
        return Err("readonly session accepted pwrite".into());
    }
    s_ro.pread(&mut rbuf, 16384 + 1024, IoFlags::default())
        .map_err(|e| e.message)?;
    if rbuf != cross {
        return Err("persisted data lost after reopen".into());
    }
    drop(s_ro);
    backend.shutdown();

    sbx.mark_passed();
    Ok(format!("{} contract verified", bk.as_str()))
}

fn case_nbd_protocol(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("reg-nbd-proto")?;
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "65536",
        "--dir",
        sbx.shared.to_str().unwrap(),
        "--local-dir",
        sbx.local.to_str().unwrap(),
        "--name",
        "pvol",
    ])?;
    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        8,
        false,
        None,
    )?;

    // Export listing
    let list = NbdClient::list_exports(&sbx.sock)?;
    if list != vec!["pvol".to_string()] {
        return Err(format!("unexpected export list: {list:?}"));
    }

    // Missing export must be rejected in NBD_OPT_GO
    if NbdClient::connect(&sbx.sock, "nonexistent", false).is_ok() {
        return Err("expected nonexistent export to fail NBD_OPT_GO".into());
    }

    // Structured reply + block_status (`base:allocation`)
    {
        let mut c = NbdClient::connect(&sbx.sock, "pvol", true)?;
        if c.size != 65536 || c.meta_context_id.is_none() {
            return Err(format!(
                "bad negotiated export size={} meta={:?}",
                c.size, c.meta_context_id
            ));
        }
        let exts = c
            .block_status(0, 65536, 0)?
            .map_err(|e| format!("block_status err {e}"))?;
        let sum: u32 = exts.iter().map(|(l, _)| *l).sum();
        if sum != 65536
            || exts
                .iter()
                .any(|(_, f)| (*f & (EXTENT_HOLE | EXTENT_ZERO)) == 0)
        {
            return Err(format!(
                "fresh volume should report hole/zero extents, got {exts:?}"
            ));
        }

        // Write page 1 & page 2, zero page 2, verify block_status reflects data vs zero
        let err = c.pwrite(4096, &[0xABu8; 4096], NBD_CMD_FLAG_FUA)?;
        if err != 0 {
            return Err(format!("pwrite failed: {err}"));
        }
        c.pwrite(8192, &[0xCDu8; 4096], 0)?;
        if c.write_zeroes(8192, 4096, 0)? != 0 {
            return Err("write-zeroes page 2 failed".into());
        }
        if c.pread(8192, 4096)?.unwrap().iter().any(|&b| b != 0) {
            return Err("zeroed page 2 not zero".into());
        }
        let exts2 = c
            .block_status(0, 16384, 0)?
            .map_err(|e| format!("block_status err {e}"))?;
        if exts2.len() < 2 || exts2[1] != (8192, 0) {
            return Err(format!(
                "expected pages 1-2 allocated (8192, 0), got {exts2:?}"
            ));
        }

        // Unaligned FAST_ZERO on overlay must return ENOTSUP without corrupting data
        let fz_err = c.write_zeroes(4096 + 100, 500, NBD_CMD_FLAG_FAST_ZERO)?;
        if fz_err != NBD_ENOTSUP {
            return Err(format!(
                "expected NBD_ENOTSUP on sub-page FAST_ZERO, got {fz_err}"
            ));
        }
        let p1 = c.pread(4096, 4096)?.map_err(|e| format!("pread {e}"))?;
        if p1 != vec![0xABu8; 4096] {
            return Err("failed FAST_ZERO modified page 1".into());
        }
        c.disconnect();
    }

    // Malformed clients + pipelined burst + immediate DISC drain
    for kind in 0..4 {
        if let Ok(mut s) = TcpStream::connect(sbx.sock.as_str()) {
            let mut init = [0u8; 18];
            let _ = s.read_exact(&mut init);
            match kind {
                0 => {}
                1 => {
                    let _ = s.write_all(&0xbaad_f00du32.to_be_bytes());
                }
                2 => {
                    let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
                    let _ = s.write_all(&cflags.to_be_bytes());
                    let _ = s.write_all(&[0xeeu8; 16]);
                }
                _ => {
                    if let Ok(mut c) = NbdClient::connect(&sbx.sock, "pvol", false) {
                        let _ = c.sock.write_all(&[0x77u8; 28]);
                    }
                }
            }
        }
    }

    {
        let mut c = NbdClient::connect(&sbx.sock, "pvol", false)?;
        let mut burst = Vec::new();
        let nreqs = 24u64;
        for i in 0..nreqs {
            let mut req = [0u8; 28];
            req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
            req[6..8].copy_from_slice(&NBD_CMD_READ.to_be_bytes());
            req[8..16].copy_from_slice(&(500 + i).to_be_bytes());
            req[16..24].copy_from_slice(&4096u64.to_be_bytes());
            req[24..28].copy_from_slice(&4096u32.to_be_bytes());
            burst.extend_from_slice(&req);
        }
        let mut disc = [0u8; 28];
        disc[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        disc[6..8].copy_from_slice(&NBD_CMD_DISC.to_be_bytes());
        burst.extend_from_slice(&disc);
        c.sock.write_all(&burst).map_err(|e| e.to_string())?;
        for _ in 0..nreqs {
            let mut hdr = [0u8; 16];
            c.sock.read_exact(&mut hdr).map_err(|e| e.to_string())?;
            if u32::from_be_bytes(hdr[0..4].try_into().unwrap()) != NBD_SIMPLE_REPLY_MAGIC {
                return Err("bad reply magic in pipeline drain".into());
            }
            let mut body = [0u8; 4096];
            c.sock.read_exact(&mut body).map_err(|e| e.to_string())?;
            if body[0] != 0xAB {
                return Err("corrupted payload in pipeline drain".into());
            }
        }
    }

    daemon.graceful_stop()?;
    sbx.mark_passed();
    Ok(
        "structured/simple replies, extents, FAST_ZERO, malformed isolation & pipeline drain"
            .into(),
    )
}

fn case_overlay_lifecycle(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("reg-overlay-life")?;
    let shared = sbx.shared.to_str().unwrap();
    let local = sbx.local.to_str().unwrap();

    // Non-4K size and duplicate create must fail
    if ctx
        .bins
        .cli(&["create", "--size", "1000", "--dir", shared, "--name", "bad"])
        .0
        == 0
    {
        return Err("create accepted unaligned size".into());
    }
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "32768",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "base",
    ])?;
    if ctx
        .bins
        .cli(&[
            "create",
            "--size",
            "32768",
            "--dir",
            shared,
            "--local-dir",
            local,
            "--name",
            "base",
        ])
        .0
        == 0
    {
        return Err("create overwrote existing volume".into());
    }

    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        8,
        false,
        None,
    )?;

    // Lazy local creation + pre-flush vs post-flush disk map state
    let mut c = NbdClient::connect(&sbx.sock, "base", true)?;
    if (c.eflags & NBD_FLAG_READ_ONLY) != 0 {
        return Err("new overlay unexpectedly advertised READ_ONLY before sync".into());
    }
    c.pwrite(0, &[0x41u8; 4096], 0)?;
    c.pwrite(4096, &[0x55u8; 4096], 0)?;

    // Chunk capacity is fixed at create. The map is already in the local file
    // page cache when pwrite returns, so info sees the written pages before flush.
    let pre_info = parse_kv_lines(
        &ctx.bins
            .cli_ok(&["info", "--dir", local, "--name", "base"])?,
    );
    if pre_info.get("block_count") != pre_info.get("nentries") || !pre_info.contains_key("nentries")
    {
        return Err(format!(
            "expected block_count to stay the chunk capacity before flush, got {pre_info:?}"
        ));
    }
    if pre_info.get("map_data").map(|s| s.as_str()) != Some("2") {
        return Err(format!(
            "expected map_data=2 before flush, got {pre_info:?}"
        ));
    }
    c.flush()?;
    let post_info = parse_kv_lines(
        &ctx.bins
            .cli_ok(&["info", "--dir", local, "--name", "base"])?,
    );
    if post_info.get("block_count") != pre_info.get("block_count") {
        return Err(format!(
            "expected block_count to stay {:?} after flush, got {post_info:?}",
            pre_info.get("block_count")
        ));
    }
    if post_info.get("map_data").map(|s| s.as_str()) != Some("2") {
        return Err(format!(
            "expected map_data=2 after flush, got {post_info:?}"
        ));
    }

    // Diff before sync must return non-zero (`differ base`)
    let (diff_rc, diff_out, _) = ctx.bins.cli(&[
        "diff",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    if diff_rc == 0 || !diff_out.contains("differ base") {
        return Err(format!(
            "expected diff mismatch before sync, got rc={diff_rc} out={diff_out}"
        ));
    }

    // Sync while `c` is open after `flush`
    ctx.bins.cli_ok(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ])?;
    drop(c);

    let shared_info = parse_kv_lines(
        &ctx.bins
            .cli_ok(&["info", "--dir", shared, "--name", "base"])?,
    );
    let shared_flags = shared_info.get("flags").cloned().unwrap_or_default();
    if !shared_flags.contains("full") {
        return Err(format!(
            "expected full shared after sync, got flags='{shared_flags}'"
        ));
    }
    let same_out = ctx.bins.cli_ok(&[
        "diff",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ])?;
    if !same_out.contains("same base") {
        return Err(format!("expected same base after sync, got {same_out}"));
    }
    let (idem_rc, idem_out, idem_err) = ctx.bins.cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    if idem_rc == 0 || !format!("{idem_out}{idem_err}").contains("already synced") {
        return Err(format!(
            "expected a second sync to fail because local is synced: rc={idem_rc} out={idem_out} err={idem_err}"
        ));
    }

    {
        let mut cro = NbdClient::connect(&sbx.sock, "base", true)?;
        if (cro.eflags & NBD_FLAG_READ_ONLY) == 0 {
            return Err("reopened synced export did not advertise READ_ONLY".into());
        }
        if cro.pwrite(8192, &[1, 2, 3, 4], 0)? != NBD_EPERM {
            return Err("reopened synced export did not reject a write".into());
        }
        cro.disconnect();
    }

    // Clone with --follow true marks the destination as allowed to follow `base`;
    // also verify restarting daemon with `--follow=false` serves reads cleanly!
    ctx.bins.cli_ok(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--follow",
        "true",
        "base",
        "child_br",
    ])?;

    let raw_br = fs::read(sbx.local.join("child_br")).map_err(|e| e.to_string())?;
    let h_br =
        cubestor::backend::overlay::format::load_image_bytes(&raw_br).map_err(|e| e.message)?;
    if (h_br.local_flags & CUBESTOR_L_F_FOLLOW) == 0 {
        return Err("clone with --follow true did not set CUBESTOR_L_F_FOLLOW".into());
    }

    // Read unmodified page from `child_br`, overwrite page 0, delete `base` live, read page 1 fallback
    {
        let mut cc = NbdClient::connect(&sbx.sock, "child_br", true)?;
        if cc.pread(0, 4096)?.unwrap() != vec![0x41u8; 4096] {
            return Err("child_br page 0 mismatch".into());
        }
        cc.pwrite(0, &[0x99u8; 4096], NBD_CMD_FLAG_FUA)?;
        ctx.bins.cli_ok(&[
            "delete",
            "--dir",
            shared,
            "--local-dir",
            local,
            "--name",
            "base",
        ])?;
        if cc.pread(4096, 4096)?.unwrap() != vec![0x55u8; 4096] {
            return Err("child_br fallback read after base delete failed".into());
        }
        cc.disconnect();
    }

    // Toggle `--follow=false` across daemon restart and verify reads still match
    daemon.graceful_stop()?;
    let daemon_no_follow = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: false },
        4,
        false,
        None,
    )?;
    {
        let mut cc = NbdClient::connect(&sbx.sock, "child_br", true)?;
        if cc.pread(0, 4096)?.unwrap() != vec![0x99u8; 4096]
            || cc.pread(4096, 4096)?.unwrap() != vec![0x55u8; 4096]
        {
            return Err("--follow=false daemon read mismatch".into());
        }
        cc.disconnect();
    }
    let mut daemon = daemon_no_follow;

    // `check` and `export`
    ctx.bins.cli_ok(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "child_br",
    ])?;
    let exported = sbx.root.join("child_br.raw");
    ctx.bins.cli_ok(&[
        "export",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "child_br",
        exported.to_str().unwrap(),
    ])?;
    let dbytes = fs::read(&exported).map_err(|e| e.to_string())?;
    if dbytes[0..4096] != [0x99u8; 4096] || dbytes[4096..8192] != [0x55u8; 4096] {
        return Err("exported raw content mismatch".into());
    }

    daemon.graceful_stop()?;
    sbx.mark_passed();
    Ok("create/flush/sync/clone(follow on/off)/live-delete/diff/check/export".into())
}

fn case_local_lifecycle(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("reg-local-life")?;
    let dir = sbx.files.to_str().unwrap();

    ctx.bins.cli_ok(&[
        "local", "create", "--dir", dir, "--name", "f1.img", "--size", "1M",
    ])?;
    let mut daemon = sbx.spawn_daemon_for_backend(&ctx.bins, BackendKind::Local, 4, false, None)?;

    let mut c = NbdClient::connect(&sbx.sock, "f1.img", true)?;
    c.pwrite(0, &[0x73u8; 4096], NBD_CMD_FLAG_FUA)?;
    c.pwrite(8192, &[0x29u8; 4096], NBD_CMD_FLAG_FUA)?;

    ctx.bins
        .cli_ok(&["local", "sync", "--dir", dir, "--name", "f1.img"])?;
    if c.pwrite(12288, &[0x11u8; 4096], 0)? != 0 {
        return Err("local sync unexpectedly blocked the live export".into());
    }
    let info = ctx
        .bins
        .cli_ok(&["info", "--dir", dir, "--name", "f1.img"])?;
    if !info.contains("full") {
        return Err(format!("local sync lost the full header: {info}"));
    }

    // Online clone in same dir (`--dir SRC DST`) while `f1.img` holds exclusive flock!
    ctx.bins
        .cli_ok(&["local", "clone", "--dir", dir, "f1.img", "f1-clone.img"])?;

    // Verify cloned export is immediately accessible through the live daemon
    {
        let mut c2 = NbdClient::connect(&sbx.sock, "f1-clone.img", true)?;
        if c2.pread(0, 4096)?.unwrap() != vec![0x73u8; 4096]
            || c2.pread(8192, 4096)?.unwrap() != vec![0x29u8; 4096]
        {
            return Err("online local clone data mismatch".into());
        }
        // Modifying clone does not alter source (even with XFS reflink FICLONE)
        c2.pwrite(0, &[0xEEu8; 4096], NBD_CMD_FLAG_FUA)?;
        c2.disconnect();
    }
    if c.pread(0, 4096)?.unwrap() != vec![0x73u8; 4096] {
        return Err("writing to cloned file corrupted source file".into());
    }
    c.disconnect();

    daemon.graceful_stop()?;

    let list_out = ctx
        .bins
        .cli_ok(&["local", "list", "volume", "--dir", dir])?;
    if !list_out.contains("f1.img size 1048576") || !list_out.contains("f1-clone.img size 1048576")
    {
        return Err(format!("unexpected local list output: {list_out}"));
    }
    ctx.bins
        .cli_ok(&["local", "delete", "--dir", dir, "--name", "f1-clone.img"])?;
    if sbx.files.join("f1-clone.img").exists() {
        return Err("local delete did not unlink f1-clone.img".into());
    }

    sbx.mark_passed();
    Ok("local create/sync/clone/list/delete".into())
}

fn case_kernel_io_fs_mmap(ctx: &TestContext, bk: BackendKind) -> Result<String, String> {
    if !ctx.kernel_nbd_available() {
        return Ok("SKIP: kernel /dev/nbd unavailable or --no-kernel".into());
    }
    let mut sbx = ctx.sandbox(&format!("reg-kern-{}", bk.as_str()))?;
    let size = 32 * 1024 * 1024u64; // 32 MiB (big enough for mkfs.xfs / mkfs.ext4 + libaio)
    let export = match bk {
        BackendKind::Overlay { .. } => {
            ctx.bins.cli_ok(&[
                "create",
                "--size",
                &size.to_string(),
                "--dir",
                sbx.shared.to_str().unwrap(),
                "--local-dir",
                sbx.local.to_str().unwrap(),
                "--name",
                "kvol",
            ])?;
            "kvol"
        }
        BackendKind::Local => {
            ctx.bins.cli_ok(&[
                "local",
                "create",
                "--dir",
                sbx.files.to_str().unwrap(),
                "--name",
                "kvol",
                "--size",
                &size.to_string(),
            ])?;
            "kvol"
        }
    };

    let mut daemon =
        sbx.spawn_daemon_for_backend(&ctx.bins, bk, ctx.threads, false, Some("single.img"))?;
    let dev = sbx.nbd_pool.allocate_one()?;

    ctx.bins.cli_ok(&[
        "attach",
        "--listen",
        sbx.sock.as_str(),
        "--device",
        &dev,
        "--name",
        export,
    ])?;

    // 1. Verify `cubestorcli devices` identifies `--config` daemon & plugin accurately
    let devs_out = ctx.bins.cli_ok(&["devices"])?;
    let want_plugin = match bk {
        BackendKind::Overlay { .. } => "cubestor",
        BackendKind::Local => "local",
    };
    let dev_short = dev.trim_start_matches("/dev/");
    let want_line = format!("{dev_short} size {size} plugin {want_plugin} name {export}");
    if !devs_out.lines().any(|l| l.trim() == want_line) {
        return Err(format!(
            "devices output missing '{want_line}', got:\n{devs_out}"
        ));
    }

    // 2. Native Linux `libaio` (`O_DIRECT`, depth=8) two-pass + drop_caches verify on 8 MiB
    //    (use full `size` on overlay so we can also directly inspect all on-disk overlay blocks!)
    let aio_bytes = if matches!(bk, BackendKind::Overlay { .. }) {
        size
    } else {
        16 * 1024 * 1024
    };
    verify_device_libaio(Path::new(&dev), aio_bytes, true, 8, true)?;
    verify_device_readonly_libaio(Path::new(&dev), aio_bytes, true, 2, 8)?;
    if matches!(bk, BackendKind::Overlay { .. }) {
        ctx.bins.cli_ok(&["flush", "--device", &dev])?;
        verify_overlay_image_all(&sbx.local.join("kvol"), Some(2))?;
        verify_overlay_image_all(&sbx.shared.join("kvol"), None)?;
    }

    // 3. Raw block device `MAP_SHARED` `mmap` + `msync`
    {
        let f = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&dev)
            .map_err(|e| e.to_string())?;
        let ptr = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                8192,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_SHARED,
                f.as_raw_fd(),
                0,
            )
        };
        if ptr == libc::MAP_FAILED {
            return Err("mmap block device failed".into());
        }
        unsafe {
            std::ptr::write_bytes(ptr as *mut u8, 0x6B, 8192);
            if libc::msync(ptr, 8192, libc::MS_SYNC) != 0 {
                libc::munmap(ptr, 8192);
                return Err("msync block device failed".into());
            }
            libc::munmap(ptr, 8192);
        }
    }

    // 4. `mkfs.ext4` + mount + filesystem file IO + file-backed `MAP_SHARED` `mmap`
    if Path::new("/usr/sbin/mkfs.ext4").exists() || Path::new("/sbin/mkfs.ext4").exists() {
        let mnt = sbx.root.join("mnt");
        fs::create_dir_all(&mnt).map_err(|e| e.to_string())?;
        let mkfs = Command::new("mkfs.ext4")
            .args(["-F", "-q", &dev])
            .output()
            .map_err(|e| format!("mkfs.ext4: {e}"))?;
        if !mkfs.status.success() {
            return Err(format!(
                "mkfs.ext4 failed: {}",
                String::from_utf8_lossy(&mkfs.stderr)
            ));
        }
        let m_st = Command::new("mount")
            .args([&dev, mnt.to_str().unwrap()])
            .status()
            .map_err(|e| format!("mount: {e}"))?;
        if !m_st.success() {
            return Err(format!("mount {dev} failed"));
        }

        let test_file = mnt.join("payload.bin");
        let fs_res = (|| -> Result<(), String> {
            let expected: Vec<u8> = (0..131072).map(|i| ((i * 31 + 11) & 0xff) as u8).collect();
            fs::write(&test_file, &expected).map_err(|e| e.to_string())?;
            let f = fs::OpenOptions::new()
                .read(true)
                .write(true)
                .open(&test_file)
                .map_err(|e| e.to_string())?;
            let ptr = unsafe {
                libc::mmap(
                    std::ptr::null_mut(),
                    4096,
                    libc::PROT_READ | libc::PROT_WRITE,
                    libc::MAP_SHARED,
                    f.as_raw_fd(),
                    0,
                )
            };
            if ptr == libc::MAP_FAILED {
                return Err("mmap file on mounted ext4 failed".into());
            }
            unsafe {
                let slice = std::slice::from_raw_parts_mut(ptr as *mut u8, 4096);
                if slice != &expected[..4096] {
                    libc::munmap(ptr, 4096);
                    return Err("mmap read mismatch on mounted ext4".into());
                }
                slice[0..16].fill(0xF5);
                libc::msync(ptr, 4096, libc::MS_SYNC);
                libc::munmap(ptr, 4096);
            }
            Ok(())
        })();

        let _ = Command::new("umount").arg(&mnt).status();
        fs_res?;
    }

    ctx.bins.cli_ok(&["flush", "--device", &dev])?;
    sbx.nbd_pool.detach(&dev)?;

    daemon.graceful_stop()?;
    sbx.mark_passed();
    Ok(format!(
        "{} attach/libaio/ext4/mmap/detach-fence verified",
        bk.as_str()
    ))
}

fn pattern_bytes(vol: u8, gen_id: u32, off: usize, len: usize) -> Vec<u8> {
    (0..len)
        .map(|i| {
            let mut x = ((off + i) as u64)
                .wrapping_mul(0x9E37_79B9_7F4A_7C15)
                .wrapping_add((vol as u64) << 40)
                .wrapping_add((gen_id as u64).wrapping_mul(0xBF58_476D_1CE4_E5B9));
            x ^= x >> 30;
            x = x.wrapping_mul(0x94D0_49BB_1331_11EB);
            ((x ^ (x >> 31)) & 0xff) as u8
        })
        .collect()
}

fn check_oracle_socket(
    ctx: &TestContext,
    sock: &str,
    local: &Path,
    shared: &Path,
    name: &str,
    expected: &[u8],
) -> Result<(), String> {
    let mut cli = NbdClient::connect(sock, name, true)?;
    let got = cli
        .pread(0, expected.len() as u32)?
        .map_err(|e| format!("{name}: pread failed with nbd err {e}"))?;
    cli.disconnect();
    if got != expected {
        for (idx, (&g, &e)) in got.iter().zip(expected.iter()).enumerate() {
            if g != e {
                return Err(format!(
                    "{name}: byte mismatch at offset {idx} (page {}): got {g:#04x}, expected {e:#04x}",
                    idx / 4096
                ));
            }
        }
    }
    let exp_path = local.parent().unwrap().join(format!("exp-{name}.raw"));
    ctx.bins.cli_ok(&[
        "export",
        "--local-dir",
        local.to_str().unwrap(),
        "--shared-dir",
        shared.to_str().unwrap(),
        name,
        exp_path.to_str().unwrap(),
    ])?;
    let exported = fs::read(&exp_path).map_err(|e| e.to_string())?;
    let _ = fs::remove_file(&exp_path);
    if exported != expected {
        return Err(format!("{name}: `cubestorcli export` diverged from oracle"));
    }
    ctx.bins.cli_ok(&[
        "check",
        "--local-dir",
        local.to_str().unwrap(),
        "--shared-dir",
        shared.to_str().unwrap(),
        "--name",
        name,
    ])?;
    Ok(())
}

/// Combinational byte-exact oracle check across write/RMW/write_zeroes/flush/sync/clone/
/// prepare/delete DAG, including cold-node `prepare` zero->flush->rewrite verification.
fn case_data_correctness_matrix(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("reg-data-matrix")?;
    let local = sbx.local.clone();
    let shared = sbx.shared.clone();
    let ls = local.to_str().unwrap();
    let ss = shared.to_str().unwrap();
    let bs = 4096usize;
    let npages = 16usize;
    let vsize = npages * bs;

    ctx.bins.cli_ok(&[
        "create",
        "--size",
        &vsize.to_string(),
        "--dir",
        ss,
        "--local-dir",
        ls,
        "--name",
        "live_root",
    ])?;
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        &vsize.to_string(),
        "--dir",
        ss,
        "--local-dir",
        ls,
        "--name",
        "root",
    ])?;

    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        8,
        false,
        None,
    )?;

    // 1a. Live `NBD_CMD_FLUSH` (ordered metadata write plus local fdatasync) + `sync` while client remains connected
    let mut m_live = vec![0u8; vsize];
    {
        let mut c = NbdClient::connect(&sbx.sock, "live_root", true)?;
        let p = pattern_bytes(9, 1, 0, bs * 4);
        c.pwrite(0, &p, 0)?;
        m_live[0..bs * 4].copy_from_slice(&p);
        let p2 = pattern_bytes(9, 2, bs * 3 + 333, bs * 2);
        c.pwrite((bs * 3 + 333) as u64, &p2, 0)?;
        m_live[bs * 3 + 333..bs * 5 + 333].copy_from_slice(&p2);
        c.flush()?;
        ctx.bins.cli_ok(&[
            "sync",
            "--local-dir",
            ls,
            "--shared-dir",
            ss,
            "--name",
            "live_root",
        ])?;
        c.disconnect();
    }
    thread::sleep(Duration::from_millis(30));
    check_oracle_socket(ctx, &sbx.sock, &local, &shared, "live_root", &m_live)?;

    // 1b. `root`: aligned write + cross-page RMW + write_zeroes + disconnect + sync + mark-shared
    let mut m_root = vec![0u8; vsize];
    {
        let mut c = NbdClient::connect(&sbx.sock, "root", true)?;
        let p = pattern_bytes(1, 1, 0, bs * 6);
        c.pwrite(0, &p, 0)?;
        m_root[0..bs * 6].copy_from_slice(&p);

        let p2 = pattern_bytes(1, 2, bs * 5 + 777, bs * 2);
        c.pwrite((bs * 5 + 777) as u64, &p2, 0)?;
        m_root[bs * 5 + 777..bs * 7 + 777].copy_from_slice(&p2);

        // Zero page 2, write_zeroes cross-page, write tail pages, disconnect + sync + mark-shared
        c.write_zeroes((bs * 2) as u64, bs as u32, 0)?;
        m_root[bs * 2..bs * 3].fill(0);
        c.write_zeroes((bs * 4 + 512) as u64, 3000, NBD_CMD_FLAG_NO_HOLE)?;
        m_root[bs * 4 + 512..bs * 4 + 3512].fill(0);

        let p3 = pattern_bytes(1, 3, bs * 12, bs * 3);
        c.pwrite((bs * 12) as u64, &p3, NBD_CMD_FLAG_FUA)?;
        m_root[bs * 12..bs * 15].copy_from_slice(&p3);
        c.disconnect();
    }
    thread::sleep(Duration::from_millis(30));
    ctx.bins.cli_ok(&[
        "sync",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--name",
        "root",
    ])?;
    // The cache flag belongs on the local image. Shared is the baseline and
    // `check` rejects the flag there.
    ctx.bins
        .cli_ok(&["mark-shared", "--dir", ls, "--name", "root"])?;
    check_oracle_socket(ctx, &sbx.sock, &local, &shared, "root", &m_root)?;

    // 2. Clone `c_follow` (`--follow true`, DELTA) and `c_copy` (`--follow false`, DELTA)
    ctx.bins.cli_ok(&[
        "clone",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--follow",
        "true",
        "root",
        "c_follow",
    ])?;
    ctx.bins.cli_ok(&[
        "clone",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--follow",
        "false",
        "root",
        "c_copy",
    ])?;

    let mut m_cf = m_root.clone();
    {
        let mut c = NbdClient::connect(&sbx.sock, "c_follow", true)?;
        // RMW across inherited base page 0 & 1, zero inherited page 12, overwrite zeroed root page 2
        let p = pattern_bytes(2, 10, bs - 400, 900);
        c.pwrite((bs - 400) as u64, &p, 0)?;
        m_cf[bs - 400..bs + 500].copy_from_slice(&p);

        c.write_zeroes((bs * 12) as u64, bs as u32, 0)?;
        m_cf[bs * 12..bs * 13].fill(0);

        let p2 = pattern_bytes(2, 11, bs * 2, bs);
        c.pwrite((bs * 2) as u64, &p2, NBD_CMD_FLAG_FUA)?;
        m_cf[bs * 2..bs * 3].copy_from_slice(&p2);
        c.disconnect();
    }
    thread::sleep(Duration::from_millis(30));

    // `c_follow` is still UNSYNCED, so `c_grand` is not DELTA. Its sync publishes
    // the whole local image, including `c_follow`'s unpublished pages.
    let mut m_cg = m_cf.clone();
    ctx.bins.cli_ok(&[
        "clone",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--follow",
        "true",
        "c_follow",
        "c_grand",
    ])?;
    {
        let mut c = NbdClient::connect(&sbx.sock, "c_grand", true)?;
        let p = pattern_bytes(3, 20, bs * 13 + 200, bs + 600);
        c.pwrite((bs * 13 + 200) as u64, &p, NBD_CMD_FLAG_FUA)?;
        m_cg[bs * 13 + 200..bs * 14 + 800].copy_from_slice(&p);
        c.disconnect();
    }
    thread::sleep(Duration::from_millis(30));

    // Mutate `c_copy`, delete `root` (testing `--follow` fallback to `shared/c_follow` + `--follow false`)
    let mut m_cc = m_root.clone();
    {
        let mut c = NbdClient::connect(&sbx.sock, "c_copy", true)?;
        let p = pattern_bytes(4, 30, bs * 8, bs * 2);
        c.pwrite((bs * 8) as u64, &p, NBD_CMD_FLAG_FUA)?;
        m_cc[bs * 8..bs * 10].copy_from_slice(&p);
        c.disconnect();
    }
    thread::sleep(Duration::from_millis(30));

    ctx.bins
        .cli_ok(&["delete", "--dir", ss, "--local-dir", ls, "--name", "root"])?;

    daemon.graceful_stop()?;
    daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: false },
        8,
        false,
        None,
    )?;

    for (n, m) in [("c_follow", &m_cf), ("c_grand", &m_cg), ("c_copy", &m_cc)] {
        check_oracle_socket(ctx, &sbx.sock, &local, &shared, n, m)?;
        ctx.bins
            .cli_ok(&["sync", "--local-dir", ls, "--shared-dir", ss, "--name", n])?;
        check_oracle_socket(ctx, &sbx.sock, &local, &shared, n, m)?;
    }

    // 3. Cold-node `clone` (shared-only) + `prepare` -> zero shared pages -> rewrite zeroed pages
    let mut m_cold = m_cg.clone();
    fs::remove_file(local.join("c_grand")).map_err(|e| e.to_string())?;
    ctx.bins.cli_ok(&[
        "clone",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "c_grand",
        "cold_prep",
    ])?;
    ctx.bins.cli_ok(&[
        "prepare",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--name",
        "cold_prep",
    ])?;
    {
        let mut c = NbdClient::connect(&sbx.sock, "cold_prep", true)?;
        // Zero shared-backed pages 0 & 1 and force FUA persistence.
        c.write_zeroes(0, (bs * 2) as u32, NBD_CMD_FLAG_FUA)?;
        m_cold[0..bs * 2].fill(0);
        // Trigger FUA flush via page 10 write before page 15 allocates
        let pa = pattern_bytes(5, 40, bs * 10, bs);
        c.pwrite((bs * 10) as u64, &pa, NBD_CMD_FLAG_FUA)?;
        m_cold[bs * 10..bs * 11].copy_from_slice(&pa);
        let pb = pattern_bytes(5, 41, bs * 15, bs);
        c.pwrite((bs * 15) as u64, &pb, 0)?;
        m_cold[bs * 15..bs * 16].copy_from_slice(&pb);
        // Rewrite pages 0 (aligned) & 1 (sub-page RMW) — must NOT alias pages 10 & 15!
        let pc = pattern_bytes(5, 42, 0, bs);
        c.pwrite(0, &pc, 0)?;
        m_cold[0..bs].copy_from_slice(&pc);
        let pd = pattern_bytes(5, 43, bs + 256, 1024);
        c.pwrite((bs + 256) as u64, &pd, NBD_CMD_FLAG_FUA)?;
        m_cold[bs + 256..bs + 1280].copy_from_slice(&pd);
        c.disconnect();
    }
    thread::sleep(Duration::from_millis(30));
    ctx.bins.cli_ok(&[
        "sync",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--name",
        "cold_prep",
    ])?;
    check_oracle_socket(ctx, &sbx.sock, &local, &shared, "cold_prep", &m_cold)?;

    daemon.graceful_stop()?;
    sbx.mark_passed();
    Ok("write/RMW/WZ/flush/sync/clone/prepare/delete byte-exact DAG verified".into())
}

fn case_local_block_remap(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("reg-local-block-remap")?;
    let local = sbx.local.clone();
    let shared = sbx.shared.clone();
    let ls = local.to_str().unwrap();
    let ss = shared.to_str().unwrap();
    let bs = 4096usize;
    let pages = 128usize;
    let vol_size = pages * bs;

    // 1. Create baseline volume, populate 90% in scrambled order, sync to shared.
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        &vol_size.to_string(),
        "--dir",
        ss,
        "--local-dir",
        ls,
        "--name",
        "rmp",
    ])?;

    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        4,
        false,
        None,
    )?;

    let mut oracle = vec![0u8; vol_size];
    {
        let mut c = NbdClient::connect(&sbx.sock, "rmp", true)?;
        for step in 0..115usize {
            let p = (step * 47 + 5) % pages;
            let buf = pattern_bytes(1, step as u32, p * bs, bs);
            c.pwrite((p * bs) as u64, &buf, 0)?;
            oracle[p * bs..(p + 1) * bs].copy_from_slice(&buf);
        }
        c.flush()?;
        c.disconnect();
    }
    thread::sleep(Duration::from_millis(30));
    ctx.bins.cli_ok(&[
        "sync",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--name",
        "rmp",
    ])?;

    // 2. Remove local and re-prepare with --local-block-remap=true.
    fs::remove_file(local.join("rmp")).map_err(|e| format!("remove local rmp: {e}"))?;
    ctx.bins.cli_ok(&[
        "prepare",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--local-block-remap=true",
        "--name",
        "rmp",
    ])?;
    let info = parse_kv_lines(&ctx.bins.cli_ok(&["info", "--dir", ls, "--name", "rmp"])?);
    if info.get("local_incompat_features").map(String::as_str) != Some("block-remap") {
        return Err(format!(
            "expected local_incompat_features=block-remap, got {info:?}"
        ));
    }

    // 3. Random reads (shared-cache copy-up), random overwrites, new writes, RMW, WRITE_ZEROES.
    {
        let mut c = NbdClient::connect(&sbx.sock, "rmp", true)?;
        for p in [0usize, 17, 63, 100] {
            let got = c
                .pread((p * bs) as u64, bs as u32)?
                .map_err(|errno| format!("pread page {p} errno {errno}"))?;
            if got.as_slice() != &oracle[p * bs..(p + 1) * bs] {
                return Err(format!("initial read mismatch page {p}"));
            }
        }
        for (i, p) in [17usize, 3, 29, 71, 118, 120, 125].into_iter().enumerate() {
            let buf = pattern_bytes(2, i as u32, p * bs, bs);
            c.pwrite((p * bs) as u64, &buf, 0)?;
            oracle[p * bs..(p + 1) * bs].copy_from_slice(&buf);
        }
        // Unaligned RMW
        let rmw = pattern_bytes(3, 9, 5 * bs + 512, 2048);
        c.pwrite((5 * bs + 512) as u64, &rmw, 0)?;
        oracle[5 * bs + 512..5 * bs + 2560].copy_from_slice(&rmw);
        // WRITE_ZEROES on unmapped shared page + mapped local page
        c.write_zeroes((63 * bs) as u64, bs as u32, 0)?;
        oracle[63 * bs..64 * bs].fill(0);
        c.write_zeroes((17 * bs) as u64, bs as u32, NBD_CMD_FLAG_FUA)?;
        oracle[17 * bs..18 * bs].fill(0);
        c.flush()?;
        c.disconnect();
    }
    thread::sleep(Duration::from_millis(30));

    // 4. Sync, verify check & diff clean, clone with follow, cold-prepare and verify byte-exact oracle.
    ctx.bins.cli_ok(&[
        "sync",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--name",
        "rmp",
    ])?;
    ctx.bins.cli_ok(&[
        "check",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--name",
        "rmp",
    ])?;
    ctx.bins.cli_ok(&[
        "diff",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--name",
        "rmp",
    ])?;

    ctx.bins.cli_ok(&[
        "clone",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--follow",
        "true",
        "--src",
        "rmp",
        "--dst",
        "rmp_child",
    ])?;
    let cinfo = parse_kv_lines(
        &ctx.bins
            .cli_ok(&["info", "--dir", ls, "--name", "rmp_child"])?,
    );
    if cinfo.get("local_incompat_features").map(String::as_str) != Some("block-remap") {
        return Err(format!("clone must inherit block-remap, got {cinfo:?}"));
    }

    fs::remove_file(local.join("rmp")).map_err(|e| format!("remove local rmp: {e}"))?;
    ctx.bins.cli_ok(&[
        "prepare",
        "--local-dir",
        ls,
        "--shared-dir",
        ss,
        "--local-block-remap=true",
        "--name",
        "rmp",
    ])?;
    check_oracle_socket(ctx, &sbx.sock, &local, &shared, "rmp", &oracle)?;

    daemon.graceful_stop()?;
    sbx.mark_passed();
    Ok("local-block-remap prepare/overwrite/cache/RMW/WZ/sync/clone/check verified".into())
}
