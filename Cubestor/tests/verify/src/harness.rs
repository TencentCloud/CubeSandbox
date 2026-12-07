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

//! Test harness: isolated sandboxes, safe high-range `/dev/nbdN` pool, `cubestord` lifecycle,
//! CLI helpers, and Frontend × Backend matrix definitions.

use std::env;
use std::fs;
use std::net::{TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::Mutex;
use std::thread;
use std::time::{Duration, Instant};

pub use crate::json_report::CaseOutcome;

static SANDBOX_SEQ: AtomicU32 = AtomicU32::new(1);

pub fn reserve_loopback_port() -> String {
    let listener = TcpListener::bind("127.0.0.1:0").expect("reserve loopback port");
    let addr = listener.local_addr().expect("local addr").to_string();
    drop(listener);
    addr
}

#[derive(Copy, Clone, Debug, PartialEq, Eq)]
pub enum FrontendKind {
    DirectSession,
    NbdSocket,
    NbdKernel,
}

impl FrontendKind {
    pub fn as_str(self) -> &'static str {
        match self {
            FrontendKind::DirectSession => "direct",
            FrontendKind::NbdSocket => "nbd-socket",
            FrontendKind::NbdKernel => "nbd-kernel",
        }
    }

    pub fn matches_filter(self, filter: Option<&str>) -> bool {
        let Some(f) = filter else { return true };
        f == "all" || self.as_str().contains(f)
    }
}

#[derive(Copy, Clone, Debug, PartialEq, Eq)]
pub enum BackendKind {
    Overlay { follow: bool },
    Local,
}

impl BackendKind {
    pub fn as_str(self) -> &'static str {
        match self {
            BackendKind::Overlay { follow: true } => "overlay-follow",
            BackendKind::Overlay { follow: false } => "overlay-no-follow",
            BackendKind::Local => "local",
        }
    }

    pub fn matches_filter(self, filter: Option<&str>) -> bool {
        let Some(f) = filter else { return true };
        match f {
            "all" => true,
            "overlay" => matches!(self, BackendKind::Overlay { .. }),
            "local" => matches!(self, BackendKind::Local),
            _ => self.as_str().contains(f),
        }
    }
}

#[derive(Clone, Debug)]
pub struct Binaries {
    pub cubestord: PathBuf,
    pub cubestorcli: PathBuf,
}

impl Binaries {
    pub fn discover() -> Result<Self, String> {
        let exe_dir = env::current_exe()
            .ok()
            .and_then(|p| p.parent().map(|d| d.to_path_buf()));

        let find_one = |env_key: &str, bin_name: &str| -> Result<PathBuf, String> {
            if let Ok(val) = env::var(env_key) {
                let p = PathBuf::from(val);
                if p.is_file() {
                    return Ok(p);
                }
            }
            if let Some(dir) = &exe_dir {
                let p = dir.join(bin_name);
                if p.is_file() {
                    return Ok(p);
                }
            }
            for rel in ["target/release", "target/debug"] {
                let p = PathBuf::from(rel).join(bin_name);
                if p.is_file() {
                    return fs::canonicalize(&p).map_err(|e| e.to_string());
                }
            }
            Err(format!(
                "cannot find binary '{bin_name}'; run `cargo build --release --offline` first"
            ))
        };

        Ok(Self {
            cubestord: find_one("CUBESTORD_BIN", "cubestord")?,
            cubestorcli: find_one("CUBESTORCLI_BIN", "cubestorcli")?,
        })
    }

    pub fn cli(&self, args: &[&str]) -> (i32, String, String) {
        self.cli_env(args, &[])
    }

    pub fn cli_env(&self, args: &[&str], envs: &[(&str, &str)]) -> (i32, String, String) {
        let mut cmd = Command::new(&self.cubestorcli);
        cmd.args(args);
        for &(k, v) in envs {
            cmd.env(k, v);
        }
        let out = cmd.output().expect("spawn cubestorcli");
        (
            out.status.code().unwrap_or(-1),
            String::from_utf8_lossy(&out.stdout).into_owned(),
            String::from_utf8_lossy(&out.stderr).into_owned(),
        )
    }

    pub fn cli_ok(&self, args: &[&str]) -> Result<String, String> {
        let (rc, out, err) = self.cli(args);
        if rc != 0 {
            Err(format!(
                "cubestorcli {} failed (rc={rc}): stdout={out} stderr={err}",
                args.join(" ")
            ))
        } else {
            Ok(out)
        }
    }
}

#[derive(Clone, Debug)]
pub struct TestContext {
    pub bins: Binaries,
    pub work_root: PathBuf,
    pub nbd_min: u32,
    pub nbd_max: u32,
    pub keep_passed: bool,
    pub no_kernel: bool,
    pub frontend_filter: Option<String>,
    pub backend_filter: Option<String>,
    pub case_filter: Option<String>,
    pub threads: usize,
}

impl TestContext {
    pub fn is_root(&self) -> bool {
        unsafe { libc::geteuid() == 0 }
    }

    pub fn kernel_nbd_available(&self) -> bool {
        !self.no_kernel
            && self.is_root()
            && Path::new(&format!("/sys/block/nbd{}", self.nbd_min)).exists()
    }

    pub fn sandbox(&self, name: &str) -> Result<Sandbox, String> {
        Sandbox::new(
            &self.work_root,
            name,
            &self.bins,
            self.nbd_min,
            self.nbd_max,
            self.keep_passed,
        )
    }
}

/// Safe allocator for `/dev/nbdN` strictly bounded to `[min_idx..=max_idx]` (default `200..=800`).
pub struct NbdDevicePool {
    min_idx: u32,
    max_idx: u32,
    cubestorcli: PathBuf,
    leased: Mutex<Vec<String>>,
}

impl NbdDevicePool {
    pub fn new(min_idx: u32, max_idx: u32, cubestorcli: PathBuf) -> Self {
        assert!(
            min_idx >= 128,
            "refusing to allocate /dev/nbd below 128 to protect active host devices"
        );
        Self {
            min_idx,
            max_idx,
            cubestorcli,
            leased: Mutex::new(Vec::new()),
        }
    }

    pub fn allocate_many(&self, count: usize) -> Result<Vec<String>, String> {
        let mut guard = self.leased.lock().unwrap();
        let mut out = Vec::with_capacity(count);
        for idx in self.min_idx..=self.max_idx {
            if out.len() >= count {
                break;
            }
            let dev = format!("/dev/nbd{idx}");
            if guard.contains(&dev) {
                continue;
            }
            let sz_path = format!("/sys/block/nbd{idx}/size");
            let pid_path = format!("/sys/block/nbd{idx}/pid");
            let Ok(sz) = fs::read_to_string(&sz_path) else {
                break;
            };
            if sz.trim() == "0" && !Path::new(&pid_path).exists() && Path::new(&dev).exists() {
                guard.push(dev.clone());
                out.push(dev);
            }
        }
        if out.len() < count {
            return Err(format!(
                "only {} free /dev/nbd devices in {}..={}, needed {count}",
                out.len(),
                self.min_idx,
                self.max_idx
            ));
        }
        Ok(out)
    }

    pub fn allocate_one(&self) -> Result<String, String> {
        Ok(self.allocate_many(1)?.pop().unwrap())
    }

    pub fn detach(&self, dev: &str) -> Result<(), String> {
        let out = Command::new(&self.cubestorcli)
            .args(["detach", "--device", dev])
            .output()
            .map_err(|e| format!("spawn detach {dev}: {e}"))?;
        if !out.status.success() {
            let stderr = String::from_utf8_lossy(&out.stderr);
            // Already detached is acceptable during cleanup
            let idx = dev.trim_start_matches("/dev/nbd");
            let sz = fs::read_to_string(format!("/sys/block/nbd{idx}/size")).unwrap_or_default();
            if sz.trim() != "0" {
                return Err(format!("detach {dev} failed: {stderr}"));
            }
        }
        let mut guard = self.leased.lock().unwrap();
        guard.retain(|d| d != dev);
        Ok(())
    }

    pub fn detach_all(&self) {
        let devs: Vec<String> = {
            let mut g = self.leased.lock().unwrap();
            std::mem::take(&mut *g)
        };
        for dev in devs {
            let _ = Command::new(&self.cubestorcli)
                .args(["detach", "--device", &dev])
                .stdout(Stdio::null())
                .stderr(Stdio::null())
                .status();
        }
    }
}

impl Drop for NbdDevicePool {
    fn drop(&mut self) {
        self.detach_all();
    }
}

pub struct Sandbox {
    pub root: PathBuf,
    pub local: PathBuf,
    pub shared: PathBuf,
    pub files: PathBuf,
    pub sock: String,
    pub pidfile: PathBuf,
    pub log_path: PathBuf,
    pub nbd_pool: NbdDevicePool,
    keep_passed: bool,
    failed: bool,
}

impl Sandbox {
    pub fn new(
        work_root: &Path,
        name: &str,
        bins: &Binaries,
        nbd_min: u32,
        nbd_max: u32,
        keep_passed: bool,
    ) -> Result<Self, String> {
        fs::create_dir_all(work_root).map_err(|e| format!("mkdir {}: {e}", work_root.display()))?;
        let seq = SANDBOX_SEQ.fetch_add(1, Ordering::Relaxed);
        let safe_name: String = name
            .chars()
            .map(|c| {
                if c.is_ascii_alphanumeric() || c == '-' || c == '_' {
                    c
                } else {
                    '_'
                }
            })
            .collect();
        let root = work_root.join(format!("sbx-{}-{seq}-{safe_name}", std::process::id()));
        let _ = fs::remove_dir_all(&root);
        let local = root.join("local");
        let shared = root.join("shared");
        let files = root.join("files");
        for d in [&root, &local, &shared, &files] {
            fs::create_dir_all(d).map_err(|e| format!("mkdir {}: {e}", d.display()))?;
        }
        // Marker so `cubestor-verify cleanup` only removes directories it created.
        let _ = fs::write(
            root.join(".cubestor-verify-sandbox"),
            format!("pid={}\n", std::process::id()),
        );

        Ok(Self {
            sock: reserve_loopback_port(),
            pidfile: root.join("cubestord.pid"),
            log_path: root.join("cubestord.log"),
            root,
            local,
            shared,
            files,
            nbd_pool: NbdDevicePool::new(nbd_min, nbd_max, bins.cubestorcli.clone()),
            keep_passed,
            failed: true, // stays true until `mark_passed()` is called!
        })
    }

    pub fn mark_passed(&mut self) {
        self.failed = false;
    }

    pub fn spawn_daemon_for_backend(
        &self,
        bins: &Binaries,
        backend: BackendKind,
        threads: usize,
        readonly: bool,
        _single_file_name: Option<&str>,
    ) -> Result<DaemonHandle, String> {
        let cfg_path = self.root.join("cubestord.conf");
        let backend_body = match backend {
            BackendKind::Overlay { follow } => format!(
                "type = overlay\nlocal-dir = {}\nshared-dir = {}\nfollow = {}\n",
                self.local.display(),
                self.shared.display(),
                if follow { "true" } else { "false" }
            ),
            BackendKind::Local => format!("type = local\ndir = {}\n", self.files.display()),
        };
        let conf = format!(
            "[common]\nthreads = {threads}\nreadonly = {}\npidfile = {}\n\n[frontend]\ntype = nbd\nlisten = {}\n\n[backend]\n{backend_body}",
            if readonly { "true" } else { "false" },
            self.pidfile.display(),
            self.sock,
        );
        fs::write(&cfg_path, conf).map_err(|e| format!("write conf: {e}"))?;
        self.spawn_daemon_args(bins, &["--config", cfg_path.to_str().unwrap()])
    }

    pub fn spawn_daemon_args(
        &self,
        bins: &Binaries,
        args: &[&str],
    ) -> Result<DaemonHandle, String> {
        self.spawn_daemon_on_sock(bins, &self.sock, args)
    }

    pub fn spawn_daemon_on_sock(
        &self,
        bins: &Binaries,
        wait_addr: &str,
        args: &[&str],
    ) -> Result<DaemonHandle, String> {
        let log = fs::OpenOptions::new()
            .create(true)
            .append(true)
            .open(&self.log_path)
            .map_err(|e| format!("open log: {e}"))?;
        let log_err = log.try_clone().map_err(|e| e.to_string())?;

        let mut child = Command::new(&bins.cubestord)
            .arg("--multi-instance")
            .args(args)
            .stdin(Stdio::null())
            .stdout(Stdio::from(log))
            .stderr(Stdio::from(log_err))
            .spawn()
            .map_err(|e| format!("spawn cubestord: {e}"))?;

        let start = Instant::now();
        while TcpStream::connect(wait_addr).is_err() {
            if let Ok(Some(st)) = child.try_wait() {
                let log_txt = fs::read_to_string(&self.log_path).unwrap_or_default();
                return Err(format!("cubestord exited early ({st}): {log_txt}"));
            }
            if start.elapsed() > Duration::from_secs(10) {
                let _ = child.kill();
                let _ = child.wait();
                return Err(format!(
                    "cubestord did not listen on {wait_addr} within 10s"
                ));
            }
            thread::sleep(Duration::from_millis(15));
        }

        Ok(DaemonHandle { child: Some(child) })
    }
}

impl Drop for Sandbox {
    fn drop(&mut self) {
        self.nbd_pool.detach_all();
        if self.failed {
            eprintln!(
                "  [sandbox preserved for inspection]: {}",
                self.root.display()
            );
        } else if !self.keep_passed {
            let _ = fs::remove_dir_all(&self.root);
        }
    }
}

pub struct DaemonHandle {
    child: Option<Child>,
}

impl DaemonHandle {
    pub fn pid(&self) -> u32 {
        self.child.as_ref().map(|c| c.id()).unwrap_or(0)
    }

    pub fn graceful_stop(&mut self) -> Result<(), String> {
        let Some(mut child) = self.child.take() else {
            return Ok(());
        };
        unsafe {
            libc::kill(child.id() as i32, libc::SIGTERM);
        }
        let status = child.wait().map_err(|e| format!("wait cubestord: {e}"))?;
        if !status.success() {
            return Err(format!("cubestord exited non-zero on SIGTERM: {status}"));
        }
        Ok(())
    }

    pub fn kill_9(&mut self) {
        if let Some(mut child) = self.child.take() {
            let _ = child.kill();
            let _ = child.wait();
        }
    }
}

impl Drop for DaemonHandle {
    fn drop(&mut self) {
        if let Some(mut child) = self.child.take() {
            unsafe {
                libc::kill(child.id() as i32, libc::SIGTERM);
            }
            for _ in 0..50 {
                if let Ok(Some(_)) = child.try_wait() {
                    return;
                }
                thread::sleep(Duration::from_millis(20));
            }
            let _ = child.kill();
            let _ = child.wait();
        }
    }
}

pub fn run_case<F>(suite: &str, name: &str, case_filter: Option<&str>, f: F) -> CaseOutcome
where
    F: FnOnce() -> Result<String, String>,
{
    if let Some(filter) = case_filter {
        if filter != "all" && !name.contains(filter) {
            return CaseOutcome {
                suite: suite.into(),
                name: name.into(),
                passed: true,
                skipped: true,
                duration_ms: 0.0,
                detail: "filtered".into(),
            };
        }
    }
    print!("  RUN  [{suite}] {name} ... ");
    let _ = std::io::Write::flush(&mut std::io::stdout());
    let t0 = Instant::now();
    match f() {
        Ok(detail) if detail.starts_with("SKIP:") => {
            let ms = t0.elapsed().as_secs_f64() * 1000.0;
            println!(
                "SKIP ({:.1} ms) {}",
                ms,
                detail.trim_start_matches("SKIP:").trim()
            );
            CaseOutcome {
                suite: suite.into(),
                name: name.into(),
                passed: true,
                skipped: true,
                duration_ms: ms,
                detail,
            }
        }
        Ok(detail) => {
            let ms = t0.elapsed().as_secs_f64() * 1000.0;
            if detail.is_empty() {
                println!("PASS ({:.1} ms)", ms);
            } else {
                println!("PASS ({:.1} ms) — {detail}", ms);
            }
            CaseOutcome {
                suite: suite.into(),
                name: name.into(),
                passed: true,
                skipped: false,
                duration_ms: ms,
                detail,
            }
        }
        Err(err) => {
            let ms = t0.elapsed().as_secs_f64() * 1000.0;
            println!("FAIL ({:.1} ms)\n       reason: {err}", ms);
            CaseOutcome {
                suite: suite.into(),
                name: name.into(),
                passed: false,
                skipped: false,
                duration_ms: ms,
                detail: err,
            }
        }
    }
}

/// Parse `info --dir DIR --name NAME` output into a key->value map.
pub fn parse_kv_lines(text: &str) -> std::collections::BTreeMap<String, String> {
    let mut map = std::collections::BTreeMap::new();
    for line in text.lines() {
        let line = line.trim();
        if let Some((k, v)) = line.split_once(' ') {
            map.insert(k.trim().to_string(), v.trim().to_string());
        } else if !line.is_empty() {
            map.insert(line.to_string(), String::new());
        }
    }
    map
}

/// Safe cleanup command: detaches high-range devices owned by dead/sandbox cubestord and removes
/// preserved `sbx-*` directories under `target_dir`.
pub fn cleanup_sandboxes(
    bins: &Binaries,
    target_dir: &Path,
    nbd_min: u32,
    nbd_max: u32,
) -> Result<String, String> {
    assert!(nbd_min >= 128, "cleanup refuses nbd_min < 128");
    let mut detached = 0usize;
    for idx in nbd_min..=nbd_max {
        let sz_path = format!("/sys/block/nbd{idx}/size");
        let Ok(sz) = fs::read_to_string(&sz_path) else {
            break;
        };
        if sz.trim() == "0" {
            continue;
        }
        // Only detach a device whose attach record points into `target_dir`.
        let mut owned_by_target = false;
        let record = format!("/run/cubestor/nbd/nbd{idx}");
        if let Ok(text) = fs::read_to_string(&record) {
            if text.contains(target_dir.to_string_lossy().as_ref()) {
                owned_by_target = true;
            }
        }
        if owned_by_target {
            let dev = format!("/dev/nbd{idx}");
            let _ = bins.cli(&["detach", "--device", &dev]);
            detached += 1;
        }
    }

    let mut killed = 0usize;
    let mut removed = 0usize;
    if target_dir.is_dir() {
        if target_dir.join(".cubestor-verify-sandbox").is_file() {
            stop_sandbox_pidfile(&target_dir.join("cubestord.pid"), &mut killed);
            let _ = fs::remove_dir_all(target_dir);
            removed += 1;
        } else if let Ok(rd) = fs::read_dir(target_dir) {
            for ent in rd.flatten() {
                let p = ent.path();
                if p.join(".cubestor-verify-sandbox").is_file() {
                    stop_sandbox_pidfile(&p.join("cubestord.pid"), &mut killed);
                    if fs::remove_dir_all(&p).is_ok() {
                        removed += 1;
                    }
                }
            }
        }
    }
    Ok(format!(
        "detached {detached} devices, stopped {killed} sandbox daemons, removed {removed} sandbox dirs"
    ))
}

fn stop_sandbox_pidfile(pidfile: &Path, killed: &mut usize) {
    if let Ok(s) = fs::read_to_string(pidfile) {
        if let Ok(pid) = s.trim().parse::<i32>() {
            if pid > 1 {
                if let Ok(cmdline) = fs::read(format!("/proc/{pid}/cmdline")) {
                    if String::from_utf8_lossy(&cmdline).contains("cubestord") {
                        unsafe {
                            libc::kill(pid, libc::SIGTERM);
                        }
                        *killed += 1;
                    }
                }
            }
        }
    }
}
