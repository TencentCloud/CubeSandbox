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

//! Top-level volume commands follow the backend selected by `--config`.

use std::fs;
use std::os::fd::AsRawFd;
use std::path::PathBuf;
use std::process::Command;

use cubestor::backend::overlay::format::{
    alloc_set, set_global_flag, CUBESTOR_G_F_FULL, CUBESTOR_HEADER_SIZE,
};
use cubestor::io_util::{
    load_alloc_bitmap, load_map, open_path, pwrite_full, read_header, store_map,
};

fn scratch(tag: &str) -> PathBuf {
    let dir = PathBuf::from(format!(
        "/tmp/cubestor-cli-{}-{}-{}",
        tag,
        std::process::id(),
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    let _ = fs::remove_dir_all(&dir);
    fs::create_dir_all(&dir).unwrap();
    dir
}

fn cli(args: &[&str]) -> std::process::Output {
    Command::new(env!("CARGO_BIN_EXE_cubestorcli"))
        .env_remove("CUBESTORCLI_ERROR_FORMAT")
        .args(args)
        .output()
        .unwrap()
}

fn expect_ok(args: &[&str]) {
    let out = cli(args);
    assert!(
        out.status.success(),
        "cli {args:?}\nstdout:\n{}\nstderr:\n{}",
        String::from_utf8_lossy(&out.stdout),
        String::from_utf8_lossy(&out.stderr)
    );
}

fn expect_errno(args: &[&str], errno: i32) -> String {
    let out = cli(args);
    let stderr = String::from_utf8_lossy(&out.stderr).into_owned();
    assert_eq!(out.status.code(), Some(errno), "{args:?}: {stderr}");
    assert!(stderr.contains("cubestorcli:"), "{args:?}: {stderr}");
    stderr
}

fn expect_errno_contains(args: &[&str], errno: i32, needle: &str) {
    let stderr = expect_errno(args, errno);
    assert!(
        stderr.contains(needle),
        "{args:?}: expected {needle:?} in stderr:\n{stderr}"
    );
}

#[test]
fn cli_exits_with_errno_for_local_and_overlay_failures() {
    let root = scratch("errno");
    let local = root.join("local");
    let shared = root.join("shared");
    fs::create_dir(&local).unwrap();
    fs::create_dir(&shared).unwrap();
    let local_dir = local.to_str().unwrap();
    let shared_dir = shared.to_str().unwrap();

    expect_errno_contains(&["unknown-command"], libc::EINVAL, "unknown command");
    expect_errno_contains(
        &["--config", local_dir, "info", "--name", "disk"],
        libc::EISDIR,
        "read",
    );
    let bad_utf8_conf = root.join("bad-utf8.conf");
    fs::write(&bad_utf8_conf, [0xff, 0xfe, 0x00]).unwrap();
    expect_errno_contains(
        &[
            "--config",
            bad_utf8_conf.to_str().unwrap(),
            "info",
            "--name",
            "disk",
        ],
        libc::EINVAL,
        "UTF-8",
    );
    expect_errno_contains(
        &["local", "delete", "--dir", local_dir, "--name", "absent"],
        libc::ENOENT,
        "absent",
    );
    let create_local = [
        "local", "create", "--size", "1M", "--dir", local_dir, "--name", "disk",
    ];
    expect_ok(&create_local);
    expect_errno_contains(&create_local, libc::EEXIST, "already exists");
    let disk = fs::File::open(local.join("disk")).unwrap();
    cubestor::io_util::lock_file_ex(disk.as_raw_fd()).unwrap();
    expect_errno_contains(
        &["local", "delete", "--dir", local_dir, "--name", "disk"],
        libc::EBUSY,
        "in use",
    );

    let overlay_create = |name: &'static str| {
        [
            "create",
            "--size",
            "1M",
            "--dir",
            shared_dir,
            "--local-dir",
            local_dir,
            "--name",
            name,
        ]
    };
    // If local creation fails after creating the shared file, the cleanup
    // must not replace the original error with the result of unlink/fsync.
    expect_errno_contains(&overlay_create("disk"), libc::EBUSY, "in use");
    assert!(!shared.join("disk").exists());
    let create_vol = overlay_create("vol");
    expect_ok(&create_vol);
    expect_errno_contains(&create_vol, libc::EEXIST, "already exists");
    let vol = fs::File::open(local.join("vol")).unwrap();
    cubestor::io_util::lock_file_ex(vol.as_raw_fd()).unwrap();
    let delete = [
        "delete",
        "--dir",
        shared_dir,
        "--local-dir",
        local_dir,
        "--name",
        "vol",
    ];
    expect_errno_contains(&delete, libc::EBUSY, "in use");
    drop(vol);
    expect_ok(&delete);
    expect_errno_contains(&delete, libc::ENOENT, "do not exist");
    expect_errno_contains(
        &["--quiet", "info", "--dir", shared_dir, "--name", "vol"],
        libc::ENOENT,
        "not found",
    );

    // Corrupt images and metadata mismatches exit with EIO rather than EINVAL.
    let corrupt = local.join("corrupt");
    fs::write(&corrupt, vec![0u8; 8192]).unwrap();
    expect_errno_contains(
        &["info", "--dir", local_dir, "--name", "corrupt"],
        libc::EIO,
        "byte order",
    );
    expect_ok(&[
        "local", "create", "--size", "1M", "--dir", local_dir, "--name", "mismatch",
    ]);
    expect_ok(&[
        "local", "create", "--size", "2M", "--dir", shared_dir, "--name", "mismatch",
    ]);
    expect_errno_contains(
        &[
            "sync",
            "--shared-dir",
            shared_dir,
            "--local-dir",
            local_dir,
            "--name",
            "mismatch",
        ],
        libc::EIO,
        "virtual_size",
    );
    let overlay_conf = root.join("overlay.conf");
    fs::write(
        &overlay_conf,
        format!("[backend]\ntype = overlay\nlocal-dir = {local_dir}\nshared-dir = {shared_dir}\n"),
    )
    .unwrap();
    let export_out = root.join("mismatch.raw");
    expect_errno_contains(
        &[
            "--config",
            overlay_conf.to_str().unwrap(),
            "export",
            "--name",
            "mismatch",
            "--format",
            "raw",
            export_out.to_str().unwrap(),
        ],
        libc::EIO,
        "metadata differs",
    );

    // Reclaim preserves underlying OS errnos such as ENOENT on missing shared-dir.
    let absent_shared = root.join("absent-shared");
    expect_errno_contains(
        &[
            "reclaim",
            "--local-dir",
            local_dir,
            "--shared-dir",
            absent_shared.to_str().unwrap(),
            "--level",
            "0",
        ],
        libc::ENOENT,
        "stat",
    );

    fs::remove_dir_all(root).unwrap();
}

#[test]
fn diff_distinguishes_different_content_from_open_failure() {
    let root = scratch("errno-diff");
    let a = root.join("a");
    let b = root.join("b");
    fs::write(&a, [0; 4096]).unwrap();
    let args = ["diff", a.to_str().unwrap(), b.to_str().unwrap()];
    expect_errno(&args, libc::ENOENT);
    expect_errno(
        &["diff", args[1], a.join("child").to_str().unwrap()],
        libc::ENOTDIR,
    );
    expect_errno(&["diff", args[1]], libc::EINVAL);
    fs::write(&b, [1; 4096]).unwrap();
    assert_eq!(cli(&args).status.code(), Some(1));
    expect_ok(&["diff", a.to_str().unwrap(), a.to_str().unwrap()]);
    fs::remove_dir_all(root).unwrap();
}

#[test]
fn check_error_paths_return_errno_without_report() {
    let root = scratch("errno-check");
    let dir = root.join("files");
    fs::create_dir_all(&dir).unwrap();
    let dir_s = dir.to_str().unwrap();
    let missing = root.join("missing.img");

    let missing_out = cli(&["check", "--file", missing.to_str().unwrap()]);
    assert_eq!(missing_out.status.code(), Some(libc::ENOENT));
    assert!(
        missing_out.stdout.is_empty(),
        "missing target should not emit a check report: {}",
        String::from_utf8_lossy(&missing_out.stdout)
    );
    assert!(
        !missing_out.stderr.is_empty(),
        "missing target should print a diagnostic to stderr"
    );

    let invalid_out = cli(&["check"]);
    assert_eq!(invalid_out.status.code(), Some(libc::EINVAL));
    assert!(invalid_out.stdout.is_empty());
    assert!(!invalid_out.stderr.is_empty());

    expect_ok(&[
        "local", "create", "--size", "1M", "--dir", dir_s, "--name", "disk",
    ]);
    let disk = dir.join("disk");
    let lock_fd = fs::File::open(&disk).unwrap();
    cubestor::io_util::lock_file_ex(lock_fd.as_raw_fd()).unwrap();
    let busy_out = cli(&["check", "--fix", "--file", disk.to_str().unwrap()]);
    assert_eq!(busy_out.status.code(), Some(libc::EBUSY));
    assert!(busy_out.stdout.is_empty());
    assert!(!busy_out.stderr.is_empty());
    drop(lock_fd);

    fs::remove_dir_all(root).unwrap();
}

fn expect_json_error(
    args: &[&str],
    errno: i32,
    code: &str,
    errno_name: &str,
    command: Option<&str>,
    message_needle: &str,
) {
    let out = cli(args);
    let stderr = String::from_utf8_lossy(&out.stderr);
    assert_eq!(out.status.code(), Some(errno), "{args:?}: {stderr}");
    let lines: Vec<&str> = stderr.lines().collect();
    assert_eq!(
        lines.len(),
        1,
        "{args:?}: expected single-line JSON stderr, got:\n{stderr}"
    );
    let line = lines[0];
    assert!(line.starts_with('{') && line.ends_with('}'), "{line}");
    assert!(line.contains("\"version\":1"), "{line}");
    assert!(line.contains(&format!("\"code\":\"{code}\"")), "{line}");
    assert!(line.contains(&format!("\"errno\":{errno}")), "{line}");
    assert!(
        line.contains(&format!("\"errno_name\":\"{errno_name}\"")),
        "{line}"
    );
    if let Some(cmd) = command {
        assert!(line.contains(&format!("\"command\":\"{cmd}\"")), "{line}");
    }
    assert!(
        line.contains(message_needle),
        "{args:?}: expected {message_needle:?} in JSON stderr:\n{line}"
    );
}

#[test]
fn error_format_json_disambiguates_enoent_and_control_plane_errors() {
    let root = scratch("error-json");
    let local = root.join("local");
    let shared = root.join("shared");
    fs::create_dir(&local).unwrap();
    fs::create_dir(&shared).unwrap();
    let local_dir = local.to_str().unwrap();
    let shared_dir = shared.to_str().unwrap();

    // Distinct ENOENT (2) cases produce distinct semantic codes.
    let missing_conf = root.join("missing.conf");
    expect_json_error(
        &[
            "--error-format=json",
            "--config",
            missing_conf.to_str().unwrap(),
            "info",
            "--name",
            "vol",
        ],
        libc::ENOENT,
        "CONFIG_NOT_FOUND",
        "ENOENT",
        Some("info"),
        "missing.conf",
    );
    expect_json_error(
        &[
            "--error-format=json",
            "info",
            "--dir",
            local_dir,
            "--name",
            "absent",
        ],
        libc::ENOENT,
        "VOLUME_NOT_FOUND",
        "ENOENT",
        Some("info"),
        "absent: not found",
    );
    let missing_src = root.join("missing.raw");
    expect_json_error(
        &[
            "--error-format=json",
            "local",
            "import",
            "--dir",
            local_dir,
            "--name",
            "vol",
            "--file",
            missing_src.to_str().unwrap(),
        ],
        libc::ENOENT,
        "SOURCE_NOT_FOUND",
        "ENOENT",
        Some("import"),
        "missing.raw",
    );
    expect_json_error(
        &[
            "--error-format=json",
            "detach",
            "--name",
            "cubestor-no-such-export-json-test",
        ],
        libc::ENOENT,
        "DEVICE_NOT_ATTACHED",
        "ENOENT",
        Some("detach"),
        "no attached device for export 'cubestor-no-such-export-json-test'",
    );
    // Default text mode keeps the exact message Cubelet currently matches.
    let text_detach = cli(&["detach", "--name", "cubestor-no-such-export-json-test"]);
    assert_eq!(text_detach.status.code(), Some(libc::ENOENT));
    assert_eq!(
        String::from_utf8_lossy(&text_detach.stderr).trim(),
        "cubestorcli: no attached device for export 'cubestor-no-such-export-json-test'"
    );

    let missing_shared = root.join("missing-shared");
    expect_json_error(
        &[
            "--error-format=json",
            "reclaim",
            "--local-dir",
            local_dir,
            "--shared-dir",
            missing_shared.to_str().unwrap(),
            "--level",
            "0",
        ],
        libc::ENOENT,
        "NOT_FOUND",
        "ENOENT",
        Some("reclaim"),
        "missing-shared",
    );

    // Config errors, argument errors, volume states, corruption, and metadata mismatches.
    let bad_utf8_conf = root.join("bad-utf8.conf");
    fs::write(&bad_utf8_conf, [0xff, 0xfe, 0x00]).unwrap();
    expect_json_error(
        &[
            "--error-format",
            "json",
            "--config",
            bad_utf8_conf.to_str().unwrap(),
            "info",
            "--name",
            "vol",
        ],
        libc::EINVAL,
        "CONFIG_INVALID",
        "EINVAL",
        Some("info"),
        "UTF-8",
    );
    expect_json_error(
        &[
            "--error-format=json",
            "--config",
            local_dir,
            "info",
            "--name",
            "vol",
        ],
        libc::EISDIR,
        "CONFIG_INVALID",
        "EISDIR",
        Some("info"),
        "read",
    );
    expect_json_error(
        &["--debug", "--error-format=json", "unknown-command"],
        libc::EINVAL,
        "INVALID_ARGUMENT",
        "EINVAL",
        Some("unknown-command"),
        "unknown command",
    );

    expect_ok(&[
        "local", "create", "--size", "1M", "--dir", local_dir, "--name", "disk",
    ]);
    expect_json_error(
        &[
            "--error-format=json",
            "local",
            "create",
            "--size",
            "1M",
            "--dir",
            local_dir,
            "--name",
            "disk",
        ],
        libc::EEXIST,
        "VOLUME_ALREADY_EXISTS",
        "EEXIST",
        Some("create"),
        "already exists",
    );
    let lock_fd = fs::File::open(local.join("disk")).unwrap();
    cubestor::io_util::lock_file_ex(lock_fd.as_raw_fd()).unwrap();
    expect_json_error(
        &[
            "--error-format=json",
            "local",
            "delete",
            "--dir",
            local_dir,
            "--name",
            "disk",
        ],
        libc::EBUSY,
        "VOLUME_BUSY",
        "EBUSY",
        Some("delete"),
        "is in use",
    );
    drop(lock_fd);

    let corrupt = local.join("corrupt");
    fs::write(&corrupt, vec![0u8; 8192]).unwrap();
    expect_json_error(
        &[
            "--error-format=json",
            "info",
            "--dir",
            local_dir,
            "--name",
            "corrupt",
        ],
        libc::EIO,
        "VOLUME_CORRUPT",
        "EIO",
        Some("info"),
        "byte order",
    );

    expect_ok(&[
        "local", "create", "--size", "1M", "--dir", local_dir, "--name", "mismatch",
    ]);
    expect_ok(&[
        "local", "create", "--size", "2M", "--dir", shared_dir, "--name", "mismatch",
    ]);
    expect_json_error(
        &[
            "--error-format=json",
            "sync",
            "--shared-dir",
            shared_dir,
            "--local-dir",
            local_dir,
            "--name",
            "mismatch",
        ],
        libc::EIO,
        "METADATA_MISMATCH",
        "EIO",
        Some("sync"),
        "virtual_size",
    );

    // Environment variable CUBESTORCLI_ERROR_FORMAT=json works and CLI flag overrides it.
    let env_json = Command::new(env!("CARGO_BIN_EXE_cubestorcli"))
        .env("CUBESTORCLI_ERROR_FORMAT", "json")
        .args(["info", "--dir", local_dir, "--name", "absent"])
        .output()
        .unwrap();
    assert_eq!(env_json.status.code(), Some(libc::ENOENT));
    let env_stderr = String::from_utf8_lossy(&env_json.stderr);
    assert!(
        env_stderr.contains("\"code\":\"VOLUME_NOT_FOUND\""),
        "{env_stderr}"
    );

    let env_invalid = Command::new(env!("CARGO_BIN_EXE_cubestorcli"))
        .env("CUBESTORCLI_ERROR_FORMAT", "xml")
        .args(["info", "--dir", local_dir, "--name", "absent"])
        .output()
        .unwrap();
    assert_eq!(env_invalid.status.code(), Some(libc::EINVAL));
    let env_invalid_stderr = String::from_utf8_lossy(&env_invalid.stderr);
    assert!(
        env_invalid_stderr.contains("CUBESTORCLI_ERROR_FORMAT"),
        "{env_invalid_stderr}"
    );

    // Usage / missing-subcommand paths also emit single-line JSON in json mode.
    expect_json_error(
        &["--error-format=json"],
        libc::EINVAL,
        "INVALID_ARGUMENT",
        "EINVAL",
        None,
        "command required",
    );
    expect_json_error(
        &["--error-format=json", "local"],
        libc::EINVAL,
        "INVALID_ARGUMENT",
        "EINVAL",
        Some("local"),
        "local requires a subcommand",
    );
    expect_json_error(
        &["--error-format=json", "overlay"],
        libc::EINVAL,
        "INVALID_ARGUMENT",
        "EINVAL",
        Some("overlay"),
        "overlay requires a subcommand",
    );

    // Clone distinguishes a missing source volume from a missing directory.
    let absent_dir = root.join("absent-dir");
    expect_json_error(
        &[
            "--error-format=json",
            "local",
            "clone",
            "--dir",
            absent_dir.to_str().unwrap(),
            "src",
            "dst",
        ],
        libc::ENOENT,
        "NOT_FOUND",
        "ENOENT",
        Some("clone"),
        "open dir",
    );
    expect_json_error(
        &[
            "--error-format=json",
            "local",
            "clone",
            "--dir",
            local_dir,
            "missing-src",
            "dst",
        ],
        libc::ENOENT,
        "SOURCE_NOT_FOUND",
        "ENOENT",
        Some("clone"),
        "open missing-src",
    );
    expect_json_error(
        &[
            "--error-format=json",
            "clone",
            "--shared-dir",
            absent_dir.to_str().unwrap(),
            "--local-dir",
            local_dir,
            "src",
            "dst",
        ],
        libc::ENOENT,
        "NOT_FOUND",
        "ENOENT",
        Some("clone"),
        "absent-dir",
    );
    expect_json_error(
        &[
            "--error-format=json",
            "clone",
            "--shared-dir",
            shared_dir,
            "--local-dir",
            local_dir,
            "missing-src",
            "dst",
        ],
        libc::ENOENT,
        "SOURCE_NOT_FOUND",
        "ENOENT",
        Some("clone"),
        "missing-src",
    );

    let env_override = Command::new(env!("CARGO_BIN_EXE_cubestorcli"))
        .env("CUBESTORCLI_ERROR_FORMAT", "json")
        .args([
            "--error-format=text",
            "info",
            "--dir",
            local_dir,
            "--name",
            "absent",
        ])
        .output()
        .unwrap();
    assert_eq!(env_override.status.code(), Some(libc::ENOENT));
    let override_stderr = String::from_utf8_lossy(&env_override.stderr);
    assert!(
        override_stderr.starts_with("cubestorcli: ")
            && override_stderr.contains("absent: not found"),
        "{override_stderr}"
    );

    // Invalid CLI --error-format overrides invalid CUBESTORCLI_ERROR_FORMAT,
    // and --help / --version ignore invalid CUBESTORCLI_ERROR_FORMAT.
    let cli_overrides_env = Command::new(env!("CARGO_BIN_EXE_cubestorcli"))
        .env("CUBESTORCLI_ERROR_FORMAT", "xml")
        .args([
            "--error-format=bad",
            "info",
            "--dir",
            local_dir,
            "--name",
            "absent",
        ])
        .output()
        .unwrap();
    assert_eq!(cli_overrides_env.status.code(), Some(libc::EINVAL));
    let cli_override_stderr = String::from_utf8_lossy(&cli_overrides_env.stderr);
    assert!(
        cli_override_stderr.contains("--error-format must be text or json, not 'bad'"),
        "{cli_override_stderr}"
    );
    for flag in ["--help", "--version"] {
        let ok = Command::new(env!("CARGO_BIN_EXE_cubestorcli"))
            .env("CUBESTORCLI_ERROR_FORMAT", "xml")
            .arg(flag)
            .output()
            .unwrap();
        assert!(
            ok.status.success(),
            "{flag} failed with invalid CUBESTORCLI_ERROR_FORMAT: {}",
            String::from_utf8_lossy(&ok.stderr)
        );
    }

    // Export destination collision reports ALREADY_EXISTS, not VOLUME_ALREADY_EXISTS.
    let existing_dest = root.join("existing.raw");
    fs::write(&existing_dest, b"keep").unwrap();
    expect_json_error(
        &[
            "--error-format=json",
            "local",
            "export",
            "--dir",
            local_dir,
            "--name",
            "disk",
            "--format",
            "raw",
            existing_dest.to_str().unwrap(),
        ],
        libc::EEXIST,
        "ALREADY_EXISTS",
        "EEXIST",
        Some("export"),
        "already exists",
    );

    // Missing storage/destination directories report NOT_FOUND, not VOLUME_NOT_FOUND.
    let missing_dir = root.join("missing-dir");
    expect_json_error(
        &[
            "--error-format=json",
            "delete",
            "--dir",
            missing_dir.to_str().unwrap(),
            "--local-dir",
            local_dir,
            "--name",
            "absent",
        ],
        libc::ENOENT,
        "NOT_FOUND",
        "ENOENT",
        Some("delete"),
        "do not exist",
    );
    expect_json_error(
        &[
            "--error-format=json",
            "info",
            "--dir",
            missing_dir.to_str().unwrap(),
            "--name",
            "absent",
        ],
        libc::ENOENT,
        "NOT_FOUND",
        "ENOENT",
        Some("info"),
        "not found",
    );
    let missing_export_dest = missing_dir.join("out.raw");
    expect_json_error(
        &[
            "--error-format=json",
            "local",
            "export",
            "--dir",
            local_dir,
            "--name",
            "disk",
            "--format",
            "raw",
            missing_export_dest.to_str().unwrap(),
        ],
        libc::ENOENT,
        "NOT_FOUND",
        "ENOENT",
        Some("export"),
        "out.raw",
    );

    // Pre-scan skips values of value-taking options (--config / -c / --frontend).
    let cfg_takes_val = cli(&["--config", "--error-format=json", "info", "--name", "disk"]);
    assert_eq!(cfg_takes_val.status.code(), Some(libc::ENOENT));
    let cfg_val_stderr = String::from_utf8_lossy(&cfg_takes_val.stderr);
    assert!(
        cfg_val_stderr.starts_with("cubestorcli: "),
        "value after --config must not enable JSON mode: {cfg_val_stderr}"
    );

    // Non-error diff exit 1 does not emit JSON on stderr.
    let diff_a = root.join("diff-a.raw");
    let diff_b = root.join("diff-b.raw");
    fs::write(&diff_a, [0u8; 4096]).unwrap();
    fs::write(&diff_b, [1u8; 4096]).unwrap();
    let diff_out = cli(&[
        "--error-format=json",
        "diff",
        diff_a.to_str().unwrap(),
        diff_b.to_str().unwrap(),
    ]);
    assert_eq!(diff_out.status.code(), Some(1));
    assert!(
        diff_out.stderr.is_empty(),
        "diff exit 1 should not write JSON error to stderr: {}",
        String::from_utf8_lossy(&diff_out.stderr)
    );

    fs::remove_dir_all(root).unwrap();
}

#[test]
fn error_codes_are_not_hijacked_by_directory_or_volume_names() {
    let root = scratch("error-code-paths");
    let local = root.join("local");
    let tricky_mapped = root.join("is mapped");
    let tricky_layout = root.join("chunk layout");
    fs::create_dir(&local).unwrap();
    fs::create_dir(&tricky_mapped).unwrap();
    fs::create_dir(&tricky_layout).unwrap();
    let local_s = local.to_str().unwrap();
    let mapped_s = tricky_mapped.to_str().unwrap();
    let layout_s = tricky_layout.to_str().unwrap();

    // Holding flock on a volume inside a directory named "is mapped" must still
    // classify as VOLUME_BUSY, not VOLUME_MAPPED.
    expect_ok(&[
        "create",
        "--size",
        "1M",
        "--dir",
        mapped_s,
        "--local-dir",
        local_s,
        "--name",
        "vol",
    ]);
    let shared_lock = fs::File::open(tricky_mapped.join("vol")).unwrap();
    cubestor::io_util::lock_file_ex(shared_lock.as_raw_fd()).unwrap();
    expect_json_error(
        &[
            "--error-format=json",
            "sync",
            "--local-dir",
            local_s,
            "--shared-dir",
            mapped_s,
            "--name",
            "vol",
        ],
        libc::EBUSY,
        "VOLUME_BUSY",
        "EBUSY",
        Some("sync"),
        "is in use",
    );
    drop(shared_lock);

    // An unreadable/0-byte file inside a directory named "chunk layout" triggers
    // a header read EIO and must classify as IO_ERROR, not VOLUME_CORRUPT.
    fs::write(tricky_layout.join("empty"), []).unwrap();
    expect_json_error(
        &[
            "--error-format=json",
            "info",
            "--dir",
            layout_s,
            "--name",
            "empty",
        ],
        libc::EIO,
        "IO_ERROR",
        "EIO",
        Some("info"),
        "read header",
    );

    // A full-header malformed image inside the same directory still reports VOLUME_CORRUPT.
    fs::write(tricky_layout.join("bad"), vec![0u8; 8192]).unwrap();
    expect_json_error(
        &[
            "--error-format=json",
            "info",
            "--dir",
            layout_s,
            "--name",
            "bad",
        ],
        libc::EIO,
        "VOLUME_CORRUPT",
        "EIO",
        Some("info"),
        "byte order",
    );

    fs::remove_dir_all(root).unwrap();
}

#[test]
fn sync_verifies_shared_full_state_before_reporting_already_synced() {
    let root = scratch("sync-already-synced");
    let local = root.join("local");
    let shared = root.join("shared");
    fs::create_dir(&local).unwrap();
    fs::create_dir(&shared).unwrap();
    let local_s = local.to_str().unwrap();
    let shared_s = shared.to_str().unwrap();

    expect_ok(&[
        "create",
        "--size",
        "1M",
        "--dir",
        shared_s,
        "--local-dir",
        local_s,
        "--name",
        "vol",
    ]);
    expect_ok(&[
        "sync",
        "--local-dir",
        local_s,
        "--shared-dir",
        shared_s,
        "--name",
        "vol",
    ]);

    // Normal repeated sync with a FULL shared layer reports VOLUME_ALREADY_SYNCED.
    expect_json_error(
        &[
            "--error-format=json",
            "sync",
            "--local-dir",
            local_s,
            "--shared-dir",
            shared_s,
            "--name",
            "vol",
        ],
        libc::EALREADY,
        "VOLUME_ALREADY_SYNCED",
        "EALREADY",
        Some("sync"),
        "is already synced",
    );

    // If the shared image is replaced with a non-FULL image of the same layout,
    // sync must report METADATA_MISMATCH rather than VOLUME_ALREADY_SYNCED.
    let shared_path = shared.join("vol");
    let mut shared_bytes = fs::read(&shared_path).unwrap();
    set_global_flag(
        &mut shared_bytes[..CUBESTOR_HEADER_SIZE],
        CUBESTOR_G_F_FULL,
        false,
    );
    fs::write(&shared_path, &shared_bytes).unwrap();
    expect_json_error(
        &[
            "--error-format=json",
            "sync",
            "--local-dir",
            local_s,
            "--shared-dir",
            shared_s,
            "--name",
            "vol",
        ],
        libc::EIO,
        "METADATA_MISMATCH",
        "EIO",
        Some("sync"),
        "is not full",
    );

    // If the shared image is replaced with a local image (has a local header),
    // sync must also report METADATA_MISMATCH rather than VOLUME_ALREADY_SYNCED.
    fs::remove_file(&shared_path).unwrap();
    expect_ok(&[
        "local", "create", "--size", "1M", "--dir", shared_s, "--name", "vol",
    ]);
    expect_json_error(
        &[
            "--error-format=json",
            "sync",
            "--local-dir",
            local_s,
            "--shared-dir",
            shared_s,
            "--name",
            "vol",
        ],
        libc::EIO,
        "METADATA_MISMATCH",
        "EIO",
        Some("sync"),
        "has a local header",
    );

    fs::remove_dir_all(root).unwrap();
}

#[test]
fn top_level_commands_follow_the_configured_backend() {
    let root = scratch("both");
    let files = root.join("files");
    let local = root.join("local");
    let shared = root.join("shared");
    fs::create_dir_all(&files).unwrap();
    fs::create_dir_all(&local).unwrap();
    fs::create_dir_all(&shared).unwrap();

    let file_conf = root.join("file.conf");
    fs::write(
        &file_conf,
        format!("[backend]\ntype = local\ndir = {}\n", files.display()),
    )
    .unwrap();
    let file_conf = file_conf.to_str().unwrap();
    expect_ok(&[
        "--config", file_conf, "create", "--size", "1M", "--name", "vol",
    ]);
    assert!(files.join("vol").is_file());
    expect_ok(&["--config", file_conf, "clone", "vol", "copy"]);
    assert!(files.join("copy").is_file());
    let synced = cli(&["--config", file_conf, "sync", "--name", "vol"]);
    assert!(
        synced.status.success(),
        "{}",
        String::from_utf8_lossy(&synced.stderr)
    );
    assert!(String::from_utf8_lossy(&synced.stdout).contains("synced vol"));
    expect_ok(&["--config", file_conf, "prepare", "--name", "vol"]);
    let info = cli(&["--config", file_conf, "info", "--name", "vol"]);
    assert!(
        info.status.success(),
        "{}",
        String::from_utf8_lossy(&info.stderr)
    );
    let info_out = String::from_utf8_lossy(&info.stdout);
    assert!(info_out.contains("local_header present"), "{info_out}");
    assert!(info_out.contains("journal_size "), "{info_out}");
    assert!(info_out.contains("global_flags full"), "{info_out}");
    assert!(!info_out.contains("layer "), "{info_out}");
    expect_ok(&["--config", file_conf, "mark-shared", "--name", "vol"]);
    expect_ok(&["--config", file_conf, "delete", "--name", "vol"]);
    expect_ok(&["--config", file_conf, "delete", "--name", "copy"]);
    assert!(!files.join("vol").exists());

    let rejected = cli(&["--config", file_conf, "diff", "--name", "vol"]);
    assert!(!rejected.status.success());
    assert!(String::from_utf8_lossy(&rejected.stderr).contains("local"));
    let prefixed = cli(&[
        "--config", file_conf, "overlay", "create", "--size", "1M", "--name", "vol",
    ]);
    assert!(!prefixed.status.success());

    let overlay_conf = root.join("overlay.conf");
    fs::write(
        &overlay_conf,
        format!(
            "[backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n",
            local.display(),
            shared.display()
        ),
    )
    .unwrap();
    let overlay_conf = overlay_conf.to_str().unwrap();
    expect_ok(&[
        "--config",
        overlay_conf,
        "create",
        "--size",
        "1M",
        "--name",
        "vol",
    ]);
    assert!(local.join("vol").is_file());
    assert!(shared.join("vol").is_file());
    let overlay_info = cli(&["--config", overlay_conf, "info", "--name", "vol"]);
    assert!(
        overlay_info.status.success(),
        "{}",
        String::from_utf8_lossy(&overlay_info.stderr)
    );
    let overlay_out = String::from_utf8_lossy(&overlay_info.stdout);
    let local_at = overlay_out.find("layer local").expect("local layer");
    let shared_at = overlay_out.find("layer shared").expect("shared layer");
    assert!(local_at < shared_at);
    let local_section = &overlay_out[local_at..shared_at];
    let shared_section = &overlay_out[shared_at..];
    assert!(local_section.contains("state present"), "{local_section}");
    assert!(
        local_section.contains("local_header present"),
        "{local_section}"
    );
    assert!(shared_section.contains("state present"), "{shared_section}");
    assert!(
        shared_section.contains("local_header absent"),
        "{shared_section}"
    );
    assert!(overlay_out.contains("compat_features "));
    assert!(overlay_out.contains("incompat_features "));
    assert!(overlay_out.contains("alloc_bitmap_begin "));
    assert!(overlay_out.contains("nentries "));
    fs::remove_file(local.join("vol")).unwrap();
    let missing_local = cli(&["--config", overlay_conf, "info", "--name", "vol"]);
    assert!(missing_local.status.success());
    let missing_out = String::from_utf8_lossy(&missing_local.stdout);
    assert!(
        missing_out.contains("layer local\nstate absent\n"),
        "{missing_out}"
    );
    assert!(
        missing_out.contains("layer shared\nstate present\n"),
        "{missing_out}"
    );
    expect_ok(&["--config", overlay_conf, "delete", "--name", "vol"]);
    assert!(!local.join("vol").exists());
    assert!(!shared.join("vol").exists());

    let _ = fs::remove_dir_all(&root);
}

#[test]
fn diff_compares_files_and_one_overlay_layer() {
    let root = scratch("diff");
    let raw = root.join("disk.raw");
    let changed = root.join("changed.raw");
    let mut bytes = vec![0u8; 8192];
    bytes[100] = 0x11;
    bytes[5000] = 0x22;
    bytes[5001] = 0x23;
    fs::write(&raw, &bytes).unwrap();
    bytes[100] = 0x12;
    bytes[5000] = 0;
    bytes[5001] = 0;
    fs::write(&changed, &bytes).unwrap();
    let raw = raw.to_str().unwrap();
    let changed = changed.to_str().unwrap();

    let mismatch = cli(&["diff", raw, changed]);
    assert!(!mismatch.status.success());
    let mismatch_out = String::from_utf8_lossy(&mismatch.stdout);
    assert!(
        mismatch_out.contains("offset 100 length 1"),
        "{mismatch_out}"
    );
    assert!(
        mismatch_out.contains("offset 5000 length 2"),
        "{mismatch_out}"
    );
    expect_ok(&["diff", raw, raw]);

    let files = root.join("files");
    fs::create_dir_all(&files).unwrap();
    let file_conf = root.join("file.conf");
    fs::write(
        &file_conf,
        format!("[backend]\ntype = local\ndir = {}\n", files.display()),
    )
    .unwrap();
    let file_conf = file_conf.to_str().unwrap();
    expect_ok(&[
        "--config", file_conf, "import", "--file", raw, "--name", "vol",
    ]);
    expect_ok(&["--config", file_conf, "diff", "vol", raw]);
    expect_ok(&["--config", file_conf, "check", "--name", "vol"]);
    let volume_raw = cli(&["--config", file_conf, "diff", "vol", changed]);
    assert!(!volume_raw.status.success());
    let volume_out = String::from_utf8_lossy(&volume_raw.stdout);
    assert!(volume_out.contains("offset 100 length 1"), "{volume_out}");

    let local = root.join("local");
    let shared = root.join("shared");
    fs::create_dir_all(&local).unwrap();
    fs::create_dir_all(&shared).unwrap();
    let overlay_conf = root.join("overlay.conf");
    fs::write(
        &overlay_conf,
        format!(
            "[backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n",
            local.display(),
            shared.display()
        ),
    )
    .unwrap();
    let overlay_conf = overlay_conf.to_str().unwrap();
    expect_ok(&[
        "--config",
        overlay_conf,
        "create",
        "--size",
        "8192",
        "--name",
        "vol",
    ]);
    expect_ok(&["--config", overlay_conf, "diff", "--layer", "vol"]);
    expect_ok(&["--config", overlay_conf, "diff", "--name", "vol"]);
    expect_ok(&["--config", overlay_conf, "check", "--name", "vol"]);
    let ambiguous = cli(&["--config", overlay_conf, "diff", "vol", raw]);
    assert!(!ambiguous.status.success());
    assert!(
        String::from_utf8_lossy(&ambiguous.stderr).contains("more than one"),
        "{}",
        String::from_utf8_lossy(&ambiguous.stderr)
    );

    let _ = fs::remove_dir_all(&root);
}

#[test]
fn check_reports_damage_and_fix_repairs_it() {
    let root = scratch("check");
    let local = root.join("local");
    let shared = root.join("shared");
    let files = root.join("files");
    fs::create_dir_all(&local).unwrap();
    fs::create_dir_all(&shared).unwrap();
    fs::create_dir_all(&files).unwrap();
    let local_s = local.to_str().unwrap();
    let shared_s = shared.to_str().unwrap();
    let files_s = files.to_str().unwrap();

    expect_ok(&[
        "create",
        "--size",
        "16384",
        "--dir",
        shared_s,
        "--local-dir",
        local_s,
        "--name",
        "vol",
    ]);
    let healthy = cli(&[
        "check",
        "--local-dir",
        local_s,
        "--shared-dir",
        shared_s,
        "--name",
        "vol",
    ]);
    let healthy_out = String::from_utf8_lossy(&healthy.stdout);
    assert!(
        healthy.status.success(),
        "{healthy_out}{}",
        String::from_utf8_lossy(&healthy.stderr)
    );
    assert!(
        healthy_out.contains("summary status clean"),
        "{healthy_out}"
    );

    expect_ok(&[
        "local", "create", "--size", "16384", "--dir", files_s, "--name", "disk",
    ]);
    let disk = files.join("disk");
    let fd = open_path(&disk, libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap();
    let info = read_header(fd.as_raw_fd()).unwrap();
    let mut map = load_map(fd.as_raw_fd(), info.nentries, info.block_size).unwrap();
    map[0] = 1;
    map[1] = 1;
    store_map(fd.as_raw_fd(), &map, info.block_size).unwrap();
    let mut alloc =
        load_alloc_bitmap(fd.as_raw_fd(), info.alloc_bitmap_begin, info.nentries).unwrap();
    alloc_set(&mut alloc, 1);
    pwrite_full(fd.as_raw_fd(), &alloc, info.alloc_bitmap_begin).unwrap();
    drop(fd);
    let damaged = fs::read(&disk).unwrap();

    let disk_s = disk.to_str().unwrap();
    let report = cli(&["check", "--file", disk_s]);
    assert_eq!(
        report.status.code(),
        Some(1),
        "{}",
        String::from_utf8_lossy(&report.stderr)
    );
    let report_out = String::from_utf8_lossy(&report.stdout);
    assert!(
        report_out.contains("duplicate block 1 -> block 2"),
        "{report_out}"
    );
    assert!(report_out.contains("summary status dirty"), "{report_out}");
    assert_eq!(fs::read(&disk).unwrap(), damaged);

    let fixed = cli(&["check", "--fix", "--file", disk_s]);
    let fixed_out = String::from_utf8_lossy(&fixed.stdout);
    assert!(
        fixed.status.success(),
        "{fixed_out}{}",
        String::from_utf8_lossy(&fixed.stderr)
    );
    assert!(fixed_out.contains("summary status fixed"), "{fixed_out}");
    assert_ne!(fs::read(&disk).unwrap(), damaged);

    let again = cli(&["check", "--file", disk_s]);
    let again_out = String::from_utf8_lossy(&again.stdout);
    assert!(again.status.success(), "{again_out}");
    assert!(again_out.contains("summary status clean"), "{again_out}");
    let _ = fs::remove_dir_all(&root);
}

#[test]
fn list_prints_volume_names_from_the_configured_directories() {
    let root = scratch("list");
    let files = root.join("files");
    let local = root.join("local");
    let shared = root.join("shared");
    fs::create_dir_all(&files).unwrap();
    fs::create_dir_all(&local).unwrap();
    fs::create_dir_all(&shared).unwrap();
    let file_conf = root.join("file.conf");
    fs::write(
        &file_conf,
        format!("[backend]\ntype = local\ndir = {}\n", files.display()),
    )
    .unwrap();
    let file_conf = file_conf.to_str().unwrap();
    expect_ok(&[
        "--config", file_conf, "create", "--size", "4096", "--name", "disk",
    ]);
    let listed = cli(&["--config", file_conf, "list", "volume"]);
    assert!(
        listed.status.success(),
        "{}",
        String::from_utf8_lossy(&listed.stderr)
    );
    let listed_out = String::from_utf8_lossy(&listed.stdout);
    assert!(listed_out.contains("disk size 4096"), "{listed_out}");

    let overlay_conf = root.join("overlay.conf");
    fs::write(
        &overlay_conf,
        format!(
            "[backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n",
            local.display(),
            shared.display()
        ),
    )
    .unwrap();
    let overlay_conf = overlay_conf.to_str().unwrap();
    expect_ok(&[
        "--config",
        overlay_conf,
        "create",
        "--size",
        "8192",
        "--name",
        "vol",
    ]);
    expect_ok(&[
        "create",
        "--size",
        "4096",
        "--dir",
        shared.to_str().unwrap(),
        "--local-dir",
        local.to_str().unwrap(),
        "--name",
        "other",
    ]);
    let both = cli(&["--config", overlay_conf, "list", "volume"]);
    assert!(
        both.status.success(),
        "{}",
        String::from_utf8_lossy(&both.stderr)
    );
    let both_out = String::from_utf8_lossy(&both.stdout);
    assert_eq!(both_out.matches("vol ").count(), 1, "{both_out}");
    assert!(both_out.contains("vol size 8192"), "{both_out}");
    assert!(both_out.contains("other size 4096"), "{both_out}");
    let _ = fs::remove_dir_all(&root);
}

#[test]
fn overlay_dir_and_shared_dir_aliases_work_across_create_import_clone() {
    let root = scratch("dir-alias");
    let local = root.join("local");
    let shared = root.join("shared");
    fs::create_dir_all(&local).unwrap();
    fs::create_dir_all(&shared).unwrap();
    let local_s = local.to_str().unwrap();
    let shared_s = shared.to_str().unwrap();

    // `create` accepts `--shared-dir` as an alias for `--dir`.
    expect_ok(&[
        "create",
        "--size",
        "1M",
        "--shared-dir",
        shared_s,
        "--local-dir",
        local_s,
        "--name",
        "base",
    ]);
    assert!(shared.join("base").is_file());
    assert!(local.join("base").is_file());

    // `clone` accepts `--dir` as an alias for `--shared-dir`.
    expect_ok(&[
        "clone",
        "--dir",
        shared_s,
        "--local-dir",
        local_s,
        "base",
        "child",
    ]);
    assert!(shared.join("child").is_file());
    assert!(local.join("child").is_file());

    // `import` accepts `--shared-dir` as an alias for `--dir`.
    let raw = root.join("src.raw");
    fs::write(&raw, vec![0x5au8; 4096]).unwrap();
    expect_ok(&[
        "import",
        "--shared-dir",
        shared_s,
        "--local-dir",
        local_s,
        "--name",
        "imported",
        "--file",
        raw.to_str().unwrap(),
    ]);
    assert!(shared.join("imported").is_file());
    assert!(local.join("imported").is_file());

    let _ = fs::remove_dir_all(&root);
}

#[test]
fn local_clone_rejects_mapped_and_busy_source_volumes() {
    use std::io::{Read, Write};
    use std::net::TcpListener;
    use std::thread;

    let root = scratch("local-clone-mapped-busy");
    let local = root.join("local");
    fs::create_dir_all(&local).unwrap();
    let local_s = local.to_str().unwrap();

    expect_ok(&[
        "local", "create", "--dir", local_s, "--name", "src", "--size", "1M",
    ]);

    // 1. Mapped source volume: mock ublk control RPC responds mapped=1, so
    // `local clone` must fail early with VOLUME_MAPPED (matching `local resize`).
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    let server = thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        let mut req = String::new();
        let _ = stream.read_to_string(&mut req);
        assert!(req.starts_with("LOOKUP src"), "unexpected rpc: {req:?}");
        stream.write_all(b"ok\nmapped 1\ndev_id 0\nend\n").unwrap();
    });

    let out = Command::new(env!("CARGO_BIN_EXE_cubestorcli"))
        .env("ublk_addr", "127.0.0.1")
        .env("ublk_port", port.to_string())
        .args([
            "--error-format=json",
            "local",
            "clone",
            "--dir",
            local_s,
            "src",
            "dst-mapped",
        ])
        .output()
        .unwrap();
    server.join().unwrap();

    assert_eq!(out.status.code(), Some(libc::EBUSY));
    let stderr = String::from_utf8_lossy(&out.stderr);
    assert!(
        stderr.contains("\"code\":\"VOLUME_MAPPED\""),
        "expected VOLUME_MAPPED JSON error, got: {stderr}"
    );
    assert!(
        stderr.contains("is mapped to a device"),
        "expected mapped message, got: {stderr}"
    );
    assert!(
        !local.join("dst-mapped").exists(),
        "dst-mapped must not be created"
    );

    // 2. Unmapped but exclusively locked source volume: must fail with VOLUME_BUSY.
    let locked = fs::File::open(local.join("src")).unwrap();
    cubestor::io_util::lock_file_ex(locked.as_raw_fd()).unwrap();
    expect_json_error(
        &[
            "--error-format=json",
            "local",
            "clone",
            "--dir",
            local_s,
            "src",
            "dst-busy",
        ],
        libc::EBUSY,
        "VOLUME_BUSY",
        "EBUSY",
        Some("clone"),
        "is in use",
    );
    assert!(
        !local.join("dst-busy").exists(),
        "dst-busy must not be created"
    );
    drop(locked);

    // 3. Unlocked, unmapped source volume clones cleanly.
    expect_ok(&["local", "clone", "--dir", local_s, "src", "dst-ok"]);
    assert!(local.join("dst-ok").is_file());

    let _ = fs::remove_dir_all(&root);
}
