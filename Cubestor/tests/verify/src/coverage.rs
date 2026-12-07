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

//! Extra control-plane and NBD coverage for commands and protocol paths that
//! already exist. Unimplemented frontends are not included.

use cubestor::frontend::nbd::protocol::*;
use std::io::{Read, Write};
use std::net::TcpStream;

use crate::harness::{run_case, BackendKind, CaseOutcome, FrontendKind, TestContext};
use crate::nbd_client::NbdClient;

pub fn run_all(ctx: &TestContext) -> Vec<CaseOutcome> {
    let cf = ctx.case_filter.as_deref();
    let overlay =
        (BackendKind::Overlay { follow: true }).matches_filter(ctx.backend_filter.as_deref());
    let local = BackendKind::Local.matches_filter(ctx.backend_filter.as_deref());
    let socket = FrontendKind::NbdSocket.matches_filter(ctx.frontend_filter.as_deref());
    let mut out = Vec::new();

    let mut add = |name: &str, f: fn(&TestContext) -> Result<String, String>| {
        out.push(run_case("regression", name, cf, || f(ctx)));
    };

    if overlay {
        add("ctl.overlay_create_missing", case_overlay_create_missing);
        add("ctl.overlay_create_bad_size", case_overlay_create_bad_size);
        add("ctl.overlay_create_bad_name", case_overlay_create_bad_name);
        add(
            "ctl.overlay_create_duplicate",
            case_overlay_create_duplicate,
        );
        add("ctl.overlay_info_missing", case_overlay_info_missing);
        add("ctl.overlay_delete_missing", case_overlay_delete_missing);
        add("ctl.overlay_clone_same_name", case_overlay_clone_same_name);
        add(
            "ctl.overlay_clone_missing_source",
            case_overlay_clone_missing_source,
        );
        add(
            "ctl.overlay_clone_existing_dest",
            case_overlay_clone_existing_dest,
        );
        add("ctl.overlay_same_directory", case_overlay_same_directory);
        add("ctl.overlay_diff_missing", case_overlay_diff_missing);
        add("ctl.overlay_check_missing", case_overlay_check_missing);
        add("ctl.overlay_sync_missing", case_overlay_sync_missing);
        add("ctl.overlay_grouped_create", case_overlay_grouped_create);
    }
    if local {
        add("ctl.local_create_missing", case_local_create_missing);
        add("ctl.local_create_duplicate", case_local_create_duplicate);
        add("ctl.local_bad_name", case_local_bad_name);
        add("ctl.local_list_missing", case_local_list_missing);
        add("ctl.local_delete_missing", case_local_delete_missing);
        add("ctl.local_clone_same_name", case_local_clone_same_name);
        add(
            "ctl.local_clone_flag_conflict",
            case_local_clone_flag_conflict,
        );
        add("ctl.local_unknown_command", case_local_unknown_command);
    }
    add("ctl.unknown_command", case_unknown_command);
    add("ctl.help", case_help);
    add("ctl.devices_extra_args", case_devices_extra_args);
    add("ctl.detach_missing", case_detach_missing);
    add(
        "ctl.flush_light_requires_device",
        case_flush_light_requires_device,
    );

    if overlay && socket {
        add("ctl.list_volume", case_list_volume);
        add("ctl.nbd_flush_unix", case_nbd_flush_unix);
        add("ctl.readonly_rejects_write", case_readonly_rejects_write);
        add("proto.opt_abort", case_opt_abort);
        add("proto.opt_info", case_opt_info);
        add("proto.opt_unknown", case_opt_unknown);
        add("proto.opt_list_bad_payload", case_opt_list_bad_payload);
        add("proto.opt_go_unknown_export", case_opt_go_unknown);
        add("proto.opt_go_short", case_opt_go_short);
        add("proto.structured_twice", case_structured_twice);
        add("proto.list_meta", case_list_meta);
        add(
            "proto.set_meta_without_structured",
            case_set_meta_without_structured,
        );
        add("proto.legacy_export_name", case_legacy_export_name);
        add("proto.cache_unsupported", case_cache_unsupported);
        add("proto.df_read", case_df_read);
        add("proto.req_one", case_req_one);
        add("proto.no_hole_zero", case_no_hole_zero);
        add("proto.fast_zero_unaligned", case_fast_zero_unaligned);
        add("proto.read_beyond_export", case_read_beyond);
        add("proto.write_beyond_export", case_write_beyond);
        add("proto.flush_nonzero", case_flush_nonzero);
        add("proto.unknown_command", case_unknown_nbd_command);
        add("proto.unknown_flag", case_unknown_flag);
        add(
            "proto.block_status_without_meta",
            case_block_status_without_meta,
        );
        add(
            "proto.multi_conn_and_block_size",
            case_multi_conn_and_block_size,
        );
        add("proto.fua_write_and_zeroes", case_fua_write_and_zeroes);
    }
    out
}

fn fail_has(ctx: &TestContext, args: &[&str], needle: &str) -> Result<(), String> {
    let (rc, out, err) = ctx.bins.cli(args);
    if rc == 0 {
        return Err(format!("{} unexpectedly succeeded: {out}", args.join(" ")));
    }
    let joined = format!("{out}{err}");
    if !joined.contains(needle) {
        return Err(format!(
            "{} failed without '{needle}': rc={rc} out={out} err={err}",
            args.join(" ")
        ));
    }
    Ok(())
}

fn case_overlay_create_missing(ctx: &TestContext) -> Result<String, String> {
    fail_has(ctx, &["create"], "create needs --size")?;
    fail_has(ctx, &["create", "--size", "4096"], "create needs --size")?;
    fail_has(ctx, &["create", "--bogus"], "unknown option")?;
    Ok("missing arguments and unknown option rejected".into())
}

fn case_overlay_create_bad_size(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-bad-size")?;
    let dir = sbx.shared.to_str().unwrap();
    fail_has(
        ctx,
        &["create", "--size", "1000", "--dir", dir, "--name", "a"],
        "multiple of",
    )?;
    fail_has(
        ctx,
        &["create", "--size", "0", "--dir", dir, "--name", "a"],
        "multiple of",
    )?;
    fail_has(
        ctx,
        &["create", "--size", "nope", "--dir", dir, "--name", "a"],
        "multiple of",
    )?;
    sbx.mark_passed();
    Ok("unaligned, zero, and non-numeric sizes rejected".into())
}

fn case_overlay_create_bad_name(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-bad-name")?;
    let dir = sbx.shared.to_str().unwrap();
    for name in [".", "..", "a/b"] {
        fail_has(
            ctx,
            &["create", "--size", "4096", "--dir", dir, "--name", name],
            "invalid file name",
        )?;
    }
    sbx.mark_passed();
    Ok("'.', '..', and names containing a slash are rejected".into())
}

fn case_overlay_create_duplicate(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-dup")?;
    let dir = sbx.shared.to_str().unwrap();
    let local = sbx.local.to_str().unwrap();
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "8192",
        "--dir",
        dir,
        "--local-dir",
        local,
        "--name",
        "vol",
    ])?;
    fail_has(
        ctx,
        &[
            "create",
            "--size",
            "8192",
            "--dir",
            dir,
            "--local-dir",
            local,
            "--name",
            "vol",
        ],
        "already exists",
    )?;
    sbx.mark_passed();
    Ok("second create does not replace the image".into())
}

fn case_overlay_info_missing(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-info")?;
    fail_has(ctx, &["info"], "info needs --dir")?;
    fail_has(
        ctx,
        &["info", "--dir", sbx.shared.to_str().unwrap()],
        "info needs --dir",
    )?;
    fail_has(
        ctx,
        &[
            "info",
            "--dir",
            sbx.shared.to_str().unwrap(),
            "--name",
            "missing",
        ],
        "missing",
    )?;
    sbx.mark_passed();
    Ok("missing arguments and missing image rejected".into())
}

fn case_overlay_delete_missing(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-del")?;
    fail_has(ctx, &["delete"], "delete needs")?;
    fail_has(
        ctx,
        &[
            "delete",
            "--dir",
            sbx.shared.to_str().unwrap(),
            "--name",
            "missing",
        ],
        "missing",
    )?;
    sbx.mark_passed();
    Ok("delete of a missing image fails".into())
}

fn case_overlay_clone_same_name(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-clone-same")?;
    fail_has(
        ctx,
        &[
            "clone",
            "--local-dir",
            sbx.local.to_str().unwrap(),
            "--shared-dir",
            sbx.shared.to_str().unwrap(),
            "vol",
            "vol",
        ],
        "must be different",
    )?;
    sbx.mark_passed();
    Ok("clone source and destination cannot be the same name".into())
}

fn case_overlay_clone_missing_source(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-clone-miss")?;
    let (rc, _, err) = ctx.bins.cli(&[
        "clone",
        "--local-dir",
        sbx.local.to_str().unwrap(),
        "--shared-dir",
        sbx.shared.to_str().unwrap(),
        "missing",
        "dest",
    ]);
    if rc == 0 {
        return Err("clone of a missing source succeeded".into());
    }
    if !err.contains("missing") && !err.contains("No such") && !err.contains("open") {
        return Err(format!("unexpected clone error: {err}"));
    }
    sbx.mark_passed();
    Ok("missing clone source is rejected".into())
}

fn case_overlay_clone_existing_dest(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-clone-dest")?;
    let shared = sbx.shared.to_str().unwrap();
    let local = sbx.local.to_str().unwrap();
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "src",
    ])?;
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "dst",
    ])?;
    fail_has(
        ctx,
        &[
            "clone",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "src",
            "dst",
        ],
        "exist",
    )?;
    sbx.mark_passed();
    Ok("clone does not replace an existing destination".into())
}

fn case_overlay_same_directory(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-same-dir")?;
    let dir = sbx.shared.to_str().unwrap();
    let local = sbx.local.to_str().unwrap();
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "8192",
        "--dir",
        dir,
        "--local-dir",
        local,
        "--name",
        "src",
    ])?;
    fail_has(
        ctx,
        &[
            "clone",
            "--local-dir",
            dir,
            "--shared-dir",
            dir,
            "src",
            "dst",
        ],
        "same",
    )?;
    sbx.mark_passed();
    Ok("clone rejects one directory used as both local and shared".into())
}

fn case_overlay_diff_missing(ctx: &TestContext) -> Result<String, String> {
    fail_has(ctx, &["diff"], "diff needs")?;
    Ok("diff without directories is rejected".into())
}

fn case_overlay_check_missing(ctx: &TestContext) -> Result<String, String> {
    fail_has(ctx, &["check"], "check needs")?;
    Ok("check without directories is rejected".into())
}

fn case_overlay_sync_missing(ctx: &TestContext) -> Result<String, String> {
    fail_has(ctx, &["sync"], "sync needs")?;
    Ok("sync without directories is rejected".into())
}

fn case_overlay_grouped_create(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-grouped")?;
    ctx.bins.cli_ok(&[
        "overlay",
        "create",
        "--size",
        "4096",
        "--dir",
        sbx.shared.to_str().unwrap(),
        "--local-dir",
        sbx.local.to_str().unwrap(),
        "--name",
        "grouped",
    ])?;
    let info = ctx.bins.cli_ok(&[
        "overlay",
        "info",
        "--dir",
        sbx.shared.to_str().unwrap(),
        "--name",
        "grouped",
    ])?;
    if !info.contains("virtual_size 4096") {
        return Err(format!("grouped info mismatch: {info}"));
    }
    sbx.mark_passed();
    Ok("overlay create/info namespace works".into())
}

fn case_local_create_missing(ctx: &TestContext) -> Result<String, String> {
    fail_has(ctx, &["local", "create"], "local create needs")?;
    Ok("local create requires dir, name, and size".into())
}

fn case_local_create_duplicate(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-local-dup")?;
    let dir = sbx.files.to_str().unwrap();
    ctx.bins.cli_ok(&[
        "local", "create", "--dir", dir, "--name", "a.img", "--size", "4096",
    ])?;
    fail_has(
        ctx,
        &[
            "local", "create", "--dir", dir, "--name", "a.img", "--size", "4096",
        ],
        "exist",
    )?;
    sbx.mark_passed();
    Ok("local create does not replace an existing file".into())
}

fn case_local_bad_name(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-local-name")?;
    fail_has(
        ctx,
        &[
            "local",
            "create",
            "--dir",
            sbx.files.to_str().unwrap(),
            "--name",
            "a/b",
            "--size",
            "4096",
        ],
        "invalid",
    )?;
    sbx.mark_passed();
    Ok("local names with a slash are rejected".into())
}

fn case_local_list_missing(ctx: &TestContext) -> Result<String, String> {
    fail_has(ctx, &["local", "list", "volume"], "list needs")?;
    Ok("local list volume requires --dir".into())
}

fn case_local_delete_missing(ctx: &TestContext) -> Result<String, String> {
    fail_has(ctx, &["local", "delete"], "local delete needs")?;
    Ok("local delete requires --dir and --name".into())
}

fn case_local_clone_same_name(ctx: &TestContext) -> Result<String, String> {
    let mut sbx = ctx.sandbox("ctl-local-clone")?;
    let dir = sbx.files.to_str().unwrap();
    ctx.bins.cli_ok(&[
        "local", "create", "--dir", dir, "--name", "a.img", "--size", "4096",
    ])?;
    let (rc, _, err) = ctx
        .bins
        .cli(&["local", "clone", "--dir", dir, "a.img", "a.img"]);
    if rc == 0 {
        return Err("local clone onto itself succeeded".into());
    }
    if err.is_empty() {
        return Err("local clone onto itself produced no error".into());
    }
    sbx.mark_passed();
    Ok("local clone rejects the same source and destination".into())
}

fn case_local_clone_flag_conflict(ctx: &TestContext) -> Result<String, String> {
    fail_has(
        ctx,
        &[
            "local", "clone", "--dir", "/tmp", "--src", "/tmp/a", "a", "b",
        ],
        "unknown option",
    )?;
    Ok("local clone rejects path-style options".into())
}

fn case_local_unknown_command(ctx: &TestContext) -> Result<String, String> {
    fail_has(ctx, &["local", "nope"], "unknown local command")?;
    Ok("unknown local command is rejected".into())
}

fn case_unknown_command(ctx: &TestContext) -> Result<String, String> {
    fail_has(ctx, &["frobnicate"], "unknown command")?;
    Ok("unknown top-level command is rejected".into())
}

fn case_help(ctx: &TestContext) -> Result<String, String> {
    let (rc, out, err) = ctx.bins.cli(&["--help"]);
    if rc != 0 {
        return Err(format!("--help returned {rc}: {err}"));
    }
    let text = format!("{out}{err}");
    for needle in [
        "cubestorcli --config FILE create",
        "cubestorcli --config FILE list",
        "cubestorcli --config FILE export",
    ] {
        if !text.contains(needle) {
            return Err(format!("help missing '{needle}'"));
        }
    }
    if text.contains("nbd list") || text.contains("nvme connect") {
        return Err(format!("help still advertises a removed command: {text}"));
    }
    Ok("help lists volume and device commands".into())
}

fn case_devices_extra_args(ctx: &TestContext) -> Result<String, String> {
    fail_has(
        ctx,
        &["devices", "--listen", "/tmp/none"],
        "takes no options",
    )?;
    Ok("devices rejects extra arguments".into())
}

fn case_detach_missing(ctx: &TestContext) -> Result<String, String> {
    fail_has(ctx, &["detach"], "detach needs")?;
    Ok("detach requires a selector".into())
}

fn case_flush_light_requires_device(ctx: &TestContext) -> Result<String, String> {
    fail_has(ctx, &["flush", "--light"], "--light requires --device")?;
    fail_has(
        ctx,
        &[
            "flush",
            "--frontend",
            "nbd",
            "--listen",
            "/tmp/none",
            "--light",
        ],
        "--light requires --device",
    )?;
    fail_has(
        ctx,
        &["flush", "--device", "/tmp/disk"],
        "device must be a block device under /dev",
    )?;
    fail_has(
        ctx,
        &["flush", "--device", "/dev/nvme0n1"],
        "flush /dev/nvme0n1",
    )?;
    fail_has(
        ctx,
        &["flush", "--device", "ublkb0", "--light"],
        "flush /dev/ublkb0",
    )?;
    Ok("--light flush requires a block device".into())
}

fn with_overlay(
    ctx: &TestContext,
    readonly: bool,
    body: impl FnOnce(&crate::harness::Sandbox) -> Result<String, String>,
) -> Result<String, String> {
    let mut sbx = ctx.sandbox(if readonly { "cov-ro" } else { "cov" })?;
    ctx.bins.cli_ok(&[
        "create",
        "--size",
        "65536",
        "--dir",
        sbx.shared.to_str().unwrap(),
        "--local-dir",
        sbx.local.to_str().unwrap(),
        "--name",
        "vol",
    ])?;
    let mut daemon = sbx.spawn_daemon_for_backend(
        &ctx.bins,
        BackendKind::Overlay { follow: true },
        2,
        readonly,
        None,
    )?;
    let result = body(&sbx);
    daemon.graceful_stop()?;
    if result.is_ok() {
        sbx.mark_passed();
    }
    result
}

fn case_list_volume(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        ctx.bins.cli_ok(&[
            "create",
            "--size",
            "4096",
            "--dir",
            sbx.shared.to_str().unwrap(),
            "--local-dir",
            sbx.local.to_str().unwrap(),
            "--name",
            "second",
        ])?;
        let args = [
            "--shared-dir",
            sbx.shared.to_str().unwrap(),
            "--local-dir",
            sbx.local.to_str().unwrap(),
        ];
        let out = ctx
            .bins
            .cli_ok(&[&["list", "volume"], args.as_slice()].concat())?;
        if !out.contains("vol size 65536") || !out.contains("second size 4096") {
            return Err(format!("list volume mismatch: {out}"));
        }
        fail_has(ctx, &["list"], "list needs a subcommand")?;
        let listed = ctx.bins.cli(&["list", "-h"]);
        if listed.0 != 0 || !listed.1.contains("volume") && !listed.2.contains("volume") {
            return Err(format!("list -h failed: {}{}", listed.1, listed.2));
        }
        fail_has(ctx, &["list", "exports"], "unknown list command")?;
        Ok("list volume shows both volumes".into())
    })
}

fn case_nbd_flush_unix(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", false)?;
        if c.pwrite(0, &[0x11u8; 4096], 0)? != 0 {
            return Err("seed write failed".into());
        }
        c.disconnect();
        ctx.bins.cli_ok(&[
            "flush",
            "--frontend",
            "nbd",
            "--listen",
            sbx.sock.as_str(),
            "--name",
            "vol",
        ])?;
        let info = ctx.bins.cli_ok(&[
            "info",
            "--dir",
            sbx.local.to_str().unwrap(),
            "--name",
            "vol",
        ])?;
        if !info.contains("map_data 1") {
            return Err(format!("flush --unix did not publish the map: {info}"));
        }
        Ok("flush --unix writes the overlay map".into())
    })
}

fn case_readonly_rejects_write(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, true, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", false)?;
        if (c.eflags & NBD_FLAG_READ_ONLY) == 0 {
            return Err("readonly server did not advertise READ_ONLY".into());
        }
        if c.pwrite(0, &[1, 2, 3, 4], 0)? != NBD_EPERM {
            return Err("readonly write was not EPERM".into());
        }
        if c.write_zeroes(0, 4096, 0)? != NBD_EPERM {
            return Err("readonly write-zeroes was not EPERM".into());
        }
        Ok("readonly export rejects write and write-zeroes".into())
    })
}

fn option_phase(addr: &str) -> Result<TcpStream, String> {
    let mut sock = TcpStream::connect(addr).map_err(|e| e.to_string())?;
    sock.set_read_timeout(Some(std::time::Duration::from_secs(5)))
        .ok();
    sock.set_write_timeout(Some(std::time::Duration::from_secs(5)))
        .ok();
    let mut init = [0u8; 18];
    sock.read_exact(&mut init).map_err(|e| e.to_string())?;
    if u64::from_be_bytes(init[0..8].try_into().unwrap()) != NBD_MAGIC {
        return Err("bad magic".into());
    }
    let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
    sock.write_all(&cflags.to_be_bytes())
        .map_err(|e| e.to_string())?;
    Ok(sock)
}

fn one_opt(sock: &mut TcpStream, opt: u32, data: &[u8]) -> Result<(u32, Vec<u8>), String> {
    NbdClient::send_opt(sock, opt, data)?;
    NbdClient::recv_opt(sock)
}

fn case_opt_abort(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut sock = option_phase(&sbx.sock)?;
        let (rep, _) = one_opt(&mut sock, NBD_OPT_ABORT, &[])?;
        if rep != NBD_REP_ACK {
            return Err(format!("ABORT reply {rep:#x}"));
        }
        Ok("NBD_OPT_ABORT is acknowledged".into())
    })
}

fn case_opt_info(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut sock = option_phase(&sbx.sock)?;
        let name = b"vol";
        let mut body = Vec::new();
        body.extend_from_slice(&(name.len() as u32).to_be_bytes());
        body.extend_from_slice(name);
        body.extend_from_slice(&2u16.to_be_bytes());
        body.extend_from_slice(&NBD_INFO_NAME.to_be_bytes());
        body.extend_from_slice(&NBD_INFO_BLOCK_SIZE.to_be_bytes());
        let mut saw_export = false;
        let mut saw_name = false;
        let mut saw_block = false;
        NbdClient::send_opt(&mut sock, NBD_OPT_INFO, &body)?;
        loop {
            let (rep, payload) = NbdClient::recv_opt(&mut sock)?;
            if rep == NBD_REP_ACK {
                break;
            }
            if rep != NBD_REP_INFO || payload.len() < 2 {
                return Err(format!(
                    "unexpected INFO reply {rep:#x} len={}",
                    payload.len()
                ));
            }
            let kind = u16::from_be_bytes([payload[0], payload[1]]);
            match kind {
                NBD_INFO_EXPORT => {
                    let size = u64::from_be_bytes(payload[2..10].try_into().unwrap());
                    if size != 65536 {
                        return Err(format!("INFO export size {size}"));
                    }
                    saw_export = true;
                }
                NBD_INFO_NAME => {
                    if &payload[2..] != b"vol" {
                        return Err("INFO name mismatch".into());
                    }
                    saw_name = true;
                }
                NBD_INFO_BLOCK_SIZE => {
                    let min = u32::from_be_bytes(payload[2..6].try_into().unwrap());
                    let pref = u32::from_be_bytes(payload[6..10].try_into().unwrap());
                    if min != 512 || pref != 4096 {
                        return Err(format!("block size min={min} pref={pref}"));
                    }
                    saw_block = true;
                }
                _ => {}
            }
        }
        if !saw_export || !saw_name || !saw_block {
            return Err(format!(
                "missing info fields export={saw_export} name={saw_name} block={saw_block}"
            ));
        }
        // A later GO on the same socket still works.
        let mut go = Vec::new();
        go.extend_from_slice(&(name.len() as u32).to_be_bytes());
        go.extend_from_slice(name);
        go.extend_from_slice(&0u16.to_be_bytes());
        NbdClient::send_opt(&mut sock, NBD_OPT_GO, &go)?;
        loop {
            let (rep, _) = NbdClient::recv_opt(&mut sock)?;
            if rep == NBD_REP_ACK {
                break;
            }
            if (rep & 0x8000_0000) != 0 {
                return Err(format!("GO after INFO failed {rep:#x}"));
            }
        }
        Ok("NBD_OPT_INFO returns export, name, and block size, then GO still works".into())
    })
}

fn case_opt_unknown(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut sock = option_phase(&sbx.sock)?;
        let (rep, _) = one_opt(&mut sock, 99, &[])?;
        if rep != NBD_REP_ERR_UNSUP {
            return Err(format!("unknown option reply {rep:#x}"));
        }
        Ok("unknown option returns NBD_REP_ERR_UNSUP".into())
    })
}

fn case_opt_list_bad_payload(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut sock = option_phase(&sbx.sock)?;
        let (rep, _) = one_opt(&mut sock, NBD_OPT_LIST, b"x")?;
        if rep != NBD_REP_ERR_INVALID {
            return Err(format!("LIST payload reply {rep:#x}"));
        }
        Ok("NBD_OPT_LIST with a payload is invalid".into())
    })
}

fn case_opt_go_unknown(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut sock = option_phase(&sbx.sock)?;
        let name = b"missing";
        let mut body = Vec::new();
        body.extend_from_slice(&(name.len() as u32).to_be_bytes());
        body.extend_from_slice(name);
        body.extend_from_slice(&0u16.to_be_bytes());
        let (rep, _) = one_opt(&mut sock, NBD_OPT_GO, &body)?;
        if rep != NBD_REP_ERR_UNKNOWN {
            return Err(format!("missing export reply {rep:#x}"));
        }
        Ok("NBD_OPT_GO of an unknown export returns NBD_REP_ERR_UNKNOWN".into())
    })
}

fn case_opt_go_short(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut sock = option_phase(&sbx.sock)?;
        let (rep, _) = one_opt(&mut sock, NBD_OPT_GO, &[0, 0, 0])?;
        if rep != NBD_REP_ERR_INVALID {
            return Err(format!("short GO reply {rep:#x}"));
        }
        Ok("a short NBD_OPT_GO is invalid".into())
    })
}

fn case_structured_twice(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut sock = option_phase(&sbx.sock)?;
        let (rep, _) = one_opt(&mut sock, NBD_OPT_STRUCTURED_REPLY, &[])?;
        if rep != NBD_REP_ACK {
            return Err(format!("first structured reply {rep:#x}"));
        }
        let (rep, _) = one_opt(&mut sock, NBD_OPT_STRUCTURED_REPLY, &[])?;
        if rep != NBD_REP_ERR_INVALID {
            return Err(format!("second structured reply {rep:#x}"));
        }
        Ok("structured replies can be negotiated once".into())
    })
}

fn case_list_meta(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut sock = option_phase(&sbx.sock)?;
        let name = b"vol";
        let query = b"base:allocation";
        let mut body = Vec::new();
        body.extend_from_slice(&(name.len() as u32).to_be_bytes());
        body.extend_from_slice(name);
        body.extend_from_slice(&1u32.to_be_bytes());
        body.extend_from_slice(&(query.len() as u32).to_be_bytes());
        body.extend_from_slice(query);
        NbdClient::send_opt(&mut sock, NBD_OPT_LIST_META_CONTEXT, &body)?;
        let mut saw = false;
        loop {
            let (rep, payload) = NbdClient::recv_opt(&mut sock)?;
            if rep == NBD_REP_ACK {
                break;
            }
            if rep == NBD_REP_META_CONTEXT && payload.ends_with(query) {
                saw = true;
            } else if (rep & 0x8000_0000) != 0 {
                return Err(format!("LIST_META failed {rep:#x}"));
            }
        }
        if !saw {
            return Err("base:allocation was not listed".into());
        }
        Ok("NBD_OPT_LIST_META_CONTEXT advertises base:allocation".into())
    })
}

fn case_set_meta_without_structured(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut sock = option_phase(&sbx.sock)?;
        let name = b"vol";
        let mut body = Vec::new();
        body.extend_from_slice(&(name.len() as u32).to_be_bytes());
        body.extend_from_slice(name);
        body.extend_from_slice(&0u32.to_be_bytes());
        let (rep, _) = one_opt(&mut sock, NBD_OPT_SET_META_CONTEXT, &body)?;
        if rep != NBD_REP_ERR_INVALID {
            return Err(format!("SET_META without structured reply {rep:#x}"));
        }
        Ok("meta context requires structured replies".into())
    })
}

fn case_legacy_export_name(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut sock = option_phase(&sbx.sock)?;
        NbdClient::send_opt(&mut sock, NBD_OPT_EXPORT_NAME, b"vol")?;
        let mut hdr = [0u8; 10];
        sock.read_exact(&mut hdr)
            .map_err(|e| format!("export-name reply: {e}"))?;
        let size = u64::from_be_bytes(hdr[0..8].try_into().unwrap());
        if size != 65536 {
            return Err(format!("legacy export size {size}"));
        }
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_READ.to_be_bytes());
        req[8..16].copy_from_slice(&7u64.to_be_bytes());
        req[24..28].copy_from_slice(&4096u32.to_be_bytes());
        sock.write_all(&req).map_err(|e| e.to_string())?;
        let mut rep = [0u8; 16];
        sock.read_exact(&mut rep).map_err(|e| e.to_string())?;
        if u32::from_be_bytes(rep[4..8].try_into().unwrap()) != 0 {
            return Err("legacy export read failed".into());
        }
        let mut page = [0u8; 4096];
        sock.read_exact(&mut page).map_err(|e| e.to_string())?;
        Ok("NBD_OPT_EXPORT_NAME still serves a read".into())
    })
}

fn simple_status(
    client: &mut NbdClient,
    cmd: u16,
    offset: u64,
    count: u32,
    flags: u16,
) -> Result<u32, String> {
    client.cmd_nodata(cmd, offset, count, flags)
}

fn case_cache_unsupported(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", false)?;
        if simple_status(&mut c, NBD_CMD_CACHE, 0, 4096, 0)? != NBD_ENOTSUP {
            return Err("CACHE did not return EINVAL".into());
        }
        Ok("NBD_CMD_CACHE is rejected".into())
    })
}

fn case_df_read(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", true)?;
        if (c.eflags & NBD_FLAG_SEND_DF) == 0 {
            return Err("structured connection did not advertise DF".into());
        }
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[4..6].copy_from_slice(&NBD_CMD_FLAG_DF.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_READ.to_be_bytes());
        req[8..16].copy_from_slice(&9u64.to_be_bytes());
        req[24..28].copy_from_slice(&4096u32.to_be_bytes());
        c.sock.write_all(&req).map_err(|e| e.to_string())?;
        let mut sh = [0u8; 20];
        c.sock.read_exact(&mut sh).map_err(|e| e.to_string())?;
        let magic = u32::from_be_bytes(sh[0..4].try_into().unwrap());
        if magic != NBD_STRUCTURED_REPLY_MAGIC {
            return Err(format!("DF read magic {magic:#x}"));
        }
        let rflags = u16::from_be_bytes([sh[4], sh[5]]);
        let len = u32::from_be_bytes(sh[16..20].try_into().unwrap()) as usize;
        let mut body = vec![0u8; len];
        if len > 0 {
            c.sock.read_exact(&mut body).map_err(|e| e.to_string())?;
        }
        if (rflags & NBD_REPLY_FLAG_DONE) == 0 {
            return Err("DF read was split".into());
        }
        Ok("DF read returns one structured chunk".into())
    })
}

fn case_req_one(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", true)?;
        let extents = c
            .block_status(0, 65536, NBD_CMD_FLAG_REQ_ONE)?
            .map_err(|e| format!("REQ_ONE status {e}"))?;
        if extents.len() != 1 || extents[0].0 == 0 || extents[0].0 > 65536 {
            return Err(format!("REQ_ONE extents {extents:?}"));
        }
        Ok(format!(
            "REQ_ONE returns one extent of {} bytes",
            extents[0].0
        ))
    })
}

fn case_no_hole_zero(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", false)?;
        if c.pwrite(0, &[0xABu8; 4096], 0)? != 0 {
            return Err("seed write failed".into());
        }
        if c.write_zeroes(0, 4096, NBD_CMD_FLAG_NO_HOLE)? != 0 {
            return Err("NO_HOLE write-zeroes failed".into());
        }
        let page = c.pread(0, 4096)?.map_err(|e| format!("read {e}"))?;
        if page.iter().any(|b| *b != 0) {
            return Err("NO_HOLE page was not zero".into());
        }
        Ok("NO_HOLE write-zeroes clears a written page".into())
    })
}

fn case_fast_zero_unaligned(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", false)?;
        if c.write_zeroes(100, 500, NBD_CMD_FLAG_FAST_ZERO)? != NBD_ENOTSUP {
            return Err("unaligned FAST_ZERO was not ENOTSUP".into());
        }
        Ok("unaligned FAST_ZERO returns ENOTSUP".into())
    })
}

fn case_read_beyond(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", false)?;
        if c.pread(65536 - 100, 4096)?.is_ok() {
            return Err("read past the export succeeded".into());
        }
        Ok("a read past the export is rejected".into())
    })
}

fn case_write_beyond(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", false)?;
        if c.pwrite(65536 - 100, &[0u8; 4096], 0)? != NBD_ENOSPC {
            return Err("write past the export was not ENOSPC".into());
        }
        Ok("a write past the export returns ENOSPC".into())
    })
}

fn case_flush_nonzero(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", false)?;
        if simple_status(&mut c, NBD_CMD_FLUSH, 4096, 0, 0)? != NBD_EINVAL {
            return Err("flush with a nonzero offset was not EINVAL".into());
        }
        Ok("flush offset and length must both be zero".into())
    })
}

fn case_unknown_nbd_command(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", false)?;
        if simple_status(&mut c, 99, 0, 0, 0)? != NBD_EINVAL {
            return Err("unknown command was not EINVAL".into());
        }
        Ok("an unknown NBD command returns EINVAL".into())
    })
}

fn case_unknown_flag(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", false)?;
        if simple_status(&mut c, NBD_CMD_FLUSH, 0, 0, 1 << 15)? != NBD_EINVAL {
            return Err("unknown flag was not EINVAL".into());
        }
        Ok("an unknown command flag returns EINVAL".into())
    })
}

fn case_block_status_without_meta(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", false)?;
        if simple_status(&mut c, NBD_CMD_BLOCK_STATUS, 0, 4096, 0)? != NBD_EINVAL {
            return Err("block status without meta context was not EINVAL".into());
        }
        Ok("block status without a negotiated context is rejected".into())
    })
}

fn case_multi_conn_and_block_size(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let c = NbdClient::connect(&sbx.sock, "vol", true)?;
        if (c.eflags & NBD_FLAG_CAN_MULTI_CONN) == 0 {
            return Err("multi-conn was not advertised".into());
        }
        if (c.eflags & NBD_FLAG_SEND_FLUSH) == 0 || (c.eflags & NBD_FLAG_SEND_WRITE_ZEROES) == 0 {
            return Err(format!("missing flush/write-zeroes flags {:#x}", c.eflags));
        }
        Ok("export advertises multi-conn, flush, and write-zeroes".into())
    })
}

fn case_fua_write_and_zeroes(ctx: &TestContext) -> Result<String, String> {
    with_overlay(ctx, false, |sbx| {
        let mut c = NbdClient::connect(&sbx.sock, "vol", false)?;
        if c.pwrite(0, &[0x5Au8; 4096], NBD_CMD_FLAG_FUA)? != 0 {
            return Err("FUA write failed".into());
        }
        if c.write_zeroes(0, 4096, NBD_CMD_FLAG_FUA)? != 0 {
            return Err("FUA write-zeroes failed".into());
        }
        let page = c.pread(0, 4096)?.map_err(|e| format!("read {e}"))?;
        if page.iter().any(|b| *b != 0) {
            return Err("FUA write-zeroes did not clear the page".into());
        }
        Ok("FUA write and FUA write-zeroes both complete".into())
    })
}
