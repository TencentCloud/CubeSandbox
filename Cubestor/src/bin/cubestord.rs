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

//! `cubestord` — Cubestor storage service.
//!
//! Configuration comes from `--config FILE`, then command-line options override
//! the same keys. Backend parameters may appear before `--backend`.

use std::env;
use std::fs;
use std::fs::OpenOptions;
use std::io::ErrorKind;
use std::os::fd::{AsRawFd, FromRawFd, IntoRawFd, OwnedFd, RawFd};
use std::os::unix::fs::OpenOptionsExt;
use std::os::unix::process::{CommandExt, ExitStatusExt};
use std::path::PathBuf;
use std::process::{self, Child, Command, ExitStatus};
use std::sync::atomic::{AtomicI32, Ordering};
use std::time::{Duration, Instant};

use cubestor::config::{self, AppConfig};
use cubestor::control::{self, control_path_beside, ListenAddr};
use cubestor::io_util::{fsync_fd, lock_file_ex, lock_file_try, pwrite_full};
use cubestor::observe;

static SIGNAL_PIPE_WRITE: AtomicI32 = AtomicI32::new(-1);

extern "C" fn on_term_signal(sig: libc::c_int) {
    let fd = SIGNAL_PIPE_WRITE.load(Ordering::Relaxed);
    if fd >= 0 {
        let b = sig as u8;
        // SAFETY: `write` is async-signal-safe and `fd` is the process-global non-blocking signal pipe.
        unsafe {
            libc::write(fd, &b as *const u8 as *const libc::c_void, 1);
        }
    }
}

fn install_signal_handlers() -> Result<OwnedFd, String> {
    // SAFETY: Ignoring SIGPIPE is async-signal-safe and standard for network daemons.
    unsafe {
        libc::signal(libc::SIGPIPE, libc::SIG_IGN);
    }
    let mut fds = [-1 as RawFd; 2];
    // SAFETY: `fds` is a valid 2-element array for `pipe2` to populate.
    if unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC | libc::O_NONBLOCK) } < 0 {
        return Err(format!("pipe2: {}", std::io::Error::last_os_error()));
    }
    // SAFETY: `pipe2` succeeded; `fds[0]` is exclusively owned by `read_fd` while `fds[1]` stays open for signal delivery.
    let read_fd = unsafe { OwnedFd::from_raw_fd(fds[0]) };
    SIGNAL_PIPE_WRITE.store(fds[1], Ordering::SeqCst);
    // SAFETY: `on_term_signal` only calls async-signal-safe `write` on `SIGNAL_PIPE_WRITE`.
    unsafe {
        let mut sa: libc::sigaction = std::mem::zeroed();
        sa.sa_sigaction = on_term_signal as *const () as usize;
        libc::sigemptyset(&mut sa.sa_mask);
        sa.sa_flags = libc::SA_RESTART;
        libc::sigaction(libc::SIGINT, &sa, std::ptr::null_mut());
        libc::sigaction(libc::SIGTERM, &sa, std::ptr::null_mut());
        libc::sigaction(libc::SIGHUP, &sa, std::ptr::null_mut());
        libc::sigaction(libc::SIGUSR1, &sa, std::ptr::null_mut());
    }
    Ok(read_fd)
}

struct StatsTimer(Option<(Duration, Instant)>);

impl StatsTimer {
    fn from_timeout_ms(timeout_ms: i32) -> Self {
        if timeout_ms > 0 {
            let interval = Duration::from_millis(timeout_ms as u64);
            Self(Some((interval, Instant::now() + interval)))
        } else {
            Self(None)
        }
    }

    fn refresh_if_due(&mut self, on_refresh: &mut impl FnMut()) {
        let Some((interval, next_refresh)) = self.0.as_mut() else {
            return;
        };
        if Instant::now() >= *next_refresh {
            on_refresh();
            *next_refresh = Instant::now() + *interval;
        }
    }

    fn poll_timeout_ms(&self, base_timeout_ms: i32) -> i32 {
        let Some((_, next_refresh)) = self.0 else {
            return base_timeout_ms;
        };
        let rem_ms = match next_refresh.checked_duration_since(Instant::now()) {
            Some(rem) if !rem.is_zero() => (rem.as_nanos().saturating_add(999_999) / 1_000_000)
                .clamp(1, i32::MAX as u128) as i32,
            _ => 0,
        };
        if base_timeout_ms < 0 {
            rem_ms
        } else {
            base_timeout_ms.min(rem_ms)
        }
    }
}

fn wait_for_signal(sig_read: &OwnedFd) {
    wait_for_signal_with_stats(
        sig_read,
        observe::stats_poll_timeout_ms(),
        observe::refresh_stats,
    );
}

fn wait_for_signal_with_stats(
    sig_read: &OwnedFd,
    stats_timeout_ms: i32,
    mut on_refresh: impl FnMut(),
) {
    let mut pfd = libc::pollfd {
        fd: sig_read.as_raw_fd(),
        events: libc::POLLIN,
        revents: 0,
    };
    let mut stats_timer = StatsTimer::from_timeout_ms(stats_timeout_ms);
    loop {
        stats_timer.refresh_if_due(&mut on_refresh);
        let timeout = stats_timer.poll_timeout_ms(-1);
        pfd.revents = 0;
        // SAFETY: `&mut pfd` points to 1 valid `pollfd` struct.
        let rc = unsafe { libc::poll(&mut pfd, 1, timeout) };
        if rc == 0 {
            continue;
        }
        if rc < 0 {
            let err = std::io::Error::last_os_error();
            if err.kind() == std::io::ErrorKind::Interrupted {
                continue;
            }
            break;
        }
        if (pfd.revents & libc::POLLIN) != 0 && drain_signals(sig_read) {
            break;
        }
    }
}

/// Read every pending signal byte. `true` means the process should stop.
fn drain_signals(sig_read: &OwnedFd) -> bool {
    drain_signals_raw(sig_read.as_raw_fd())
}

fn drain_signals_raw(sig_fd: RawFd) -> bool {
    let mut stop = false;
    let mut buf = [0u8; 32];
    loop {
        // SAFETY: `sig_fd` is open and `buf` is a valid mutable 32-byte buffer.
        let n = unsafe { libc::read(sig_fd, buf.as_mut_ptr().cast(), buf.len()) };
        if n < 0 {
            let err = std::io::Error::last_os_error();
            if err.kind() == ErrorKind::Interrupted {
                continue;
            }
            break;
        }
        if n == 0 {
            break;
        }
        for &b in &buf[..n as usize] {
            if b == libc::SIGUSR1 as u8 {
                observe::log_snapshot();
            } else {
                stop = true;
            }
        }
    }
    stop
}

/// Watches the signal pipe during frontend startup (e.g. `ublk` device
/// recovery calling `backend.open()`) so `SIGTERM`/`SIGINT` immediately
/// triggers `backend.begin_shutdown()` instead of hanging until startup ends.
struct StartupSignalGuard {
    wake_write: Option<OwnedFd>,
    thread: Option<std::thread::JoinHandle<()>>,
}

impl StartupSignalGuard {
    fn start(sig_read: &OwnedFd, backend: std::sync::Arc<dyn cubestor::core::Backend>) -> Self {
        let mut fds = [-1 as RawFd; 2];
        // SAFETY: `fds` is a valid 2-element array for `pipe2`.
        if unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC | libc::O_NONBLOCK) } < 0 {
            return Self {
                wake_write: None,
                thread: None,
            };
        }
        // SAFETY: `pipe2` succeeded; both fds are exclusively owned here.
        let wake_read = unsafe { OwnedFd::from_raw_fd(fds[0]) };
        let wake_write = unsafe { OwnedFd::from_raw_fd(fds[1]) };
        let sig_fd = sig_read.as_raw_fd();
        let handle = std::thread::Builder::new()
            .name("startup-sig".into())
            .spawn(move || {
                let mut pfds = [
                    libc::pollfd {
                        fd: sig_fd,
                        events: libc::POLLIN,
                        revents: 0,
                    },
                    libc::pollfd {
                        fd: wake_read.as_raw_fd(),
                        events: libc::POLLIN,
                        revents: 0,
                    },
                ];
                loop {
                    pfds[0].revents = 0;
                    pfds[1].revents = 0;
                    // SAFETY: `pfds` points to 2 valid `pollfd` entries.
                    let rc = unsafe { libc::poll(pfds.as_mut_ptr(), 2, -1) };
                    if rc < 0 {
                        if std::io::Error::last_os_error().kind() == ErrorKind::Interrupted {
                            continue;
                        }
                        break;
                    }
                    if pfds[1].revents != 0 {
                        break;
                    }
                    if (pfds[0].revents & libc::POLLIN) != 0 && drain_signals_raw(sig_fd) {
                        backend.begin_shutdown();
                        // Re-queue a stop byte so the main signal loop exits
                        // immediately if startup happens to finish concurrently.
                        let wfd = SIGNAL_PIPE_WRITE.load(Ordering::Acquire);
                        if wfd >= 0 {
                            let b = libc::SIGTERM as u8;
                            // SAFETY: `wfd` is the open non-blocking signal pipe write end.
                            unsafe {
                                libc::write(wfd, &b as *const u8 as *const libc::c_void, 1);
                            }
                        }
                        break;
                    }
                }
            })
            .ok();
        Self {
            wake_write: Some(wake_write),
            thread: handle,
        }
    }
}

impl Drop for StartupSignalGuard {
    fn drop(&mut self) {
        // Closing the write end delivers POLLHUP to `wake_read`.
        drop(self.wake_write.take());
        if let Some(handle) = self.thread.take() {
            let _ = handle.join();
        }
    }
}

const USAGE: &str = "Usage:\n\
         \x20 cubestord --config FILE [--frontend nvme|nbd|ublk] [--backend overlay|local] [overrides]\n\
         \x20 cubestord --frontend nvme --listen ADDR:PORT --backend overlay --local-dir DIR --shared-dir DIR\n\
         \x20 cubestord --frontend nvme --listen ADDR:PORT --backend local --dir DIR\n\
         \x20 cubestord --frontend nbd --listen ADDR:PORT --backend local --dir DIR\n\
         \x20 cubestord --frontend ublk --listen ADDR:PORT --backend local --dir DIR\n\n\
         Common: --threads N --conn-batch N --accept-queue N --metrics --perf --metrics-listen ADDR:PORT|off --multi-instance --debug --readonly --pidfile FILE --daemon --run CMD\n\
         \x20        --log-level error|warn|info|debug --log-file FILE --stats-file FILE\n\
         \x20        --control PATH|ADDR:PORT --verify-policy off|warn|error|abort|fence\n\
         Frontend nvme: --listen ADDR:PORT (default 127.0.0.1:4420) [--io-queues N] [--max-io-size SIZE]\n\
         Frontend nbd: --listen ADDR:PORT (default 127.0.0.1:10809) [--io-queues N] [--max-io-size SIZE]\n\
         Frontend ublk: --listen ADDR:PORT (default 127.0.0.1:10810) [--io-queues N] [--queue-depth N] [--max-io-size SIZE]\n\
         \x20        (--io-queues: default 4, 1..=128; sets ublk default nr_hw_queues and cubestorcli attach default via shared config, capped at runtime to min(online CPUs, threads))\n\
         Backend overlay: --local-dir DIR [--follow[=BOOL]] and one of:\n\
         \x20        --shared-dir DIR | --shared-plugin-so FILE [--shared-plugin-so-config CONFIG] | --shared-plugin-grpc ENDPOINT\n\
         \x20        [--shared-cache off|all]  (default all)\n\
         \x20        [--shared-cache-max-io SIZE]  (default 0 = unlimited)\n\
         \x20        [--shared-meta-cache SIZE]    (default 256M, 0 = disabled)\n\
         \x20        [--local-prealloc-window SIZE] (default 8M, 0 = disabled)\n\
         \x20        [--local-block-remap[=BOOL]]   (default true)\n\
         \x20        [--reclaim 0|1|2] [--reclaim-low MB] [--reclaim-high MB] [--reclaim-interval SEC] [--reclaim-orphan-grace SEC]\n\
         \x20        [--shared-io-timeout SEC]    (default 0 = wait until shared recovers)\n\
         Backend local: --dir DIR [--follow[=BOOL]] [--local-prealloc-window SIZE]\n\
         Local free space (overlay and local):\n\
         \x20        [--local-space-emergency-threshold MiB] (integer, 0 = disabled)\n\
         \x20        Default: 5% of filesystem capacity; with reclaim=2, min(5% of capacity, resolved reclaim-low / 4).\n\
         \x20        Explicit values must be below capacity and, with reclaim=2, below reclaim-low.\n\
         Local cache (overlay and local):\n\
         \x20        [--local-cache-policy writeback|writebehind|writearound] (default writeback)\n\
         \x20        writebehind requests asynchronous writeback, not durability on write.\n\
         \x20        [--local-cache-writebehind-threads-max N] (1 to 64, default 4)\n\
         \x20        [--local-cache-writebehind-threshold SIZE] (4K to 8M in multiples of 4K, default 4M)\n\
         \x20        [--local-cache-writebehind-max-age-ms MS] (1 to 3600000, default 1000)\n\
         \x20        [--local-cache-writebehind-max-dirty SIZE] (8M to 64G in multiples of 4K, default 256M)\n\
         Rate limit 0 = unlimited. Bandwidth accepts K/M/G (1024-based).\n\
         \x20        --vol-read-iops N --vol-read-bandwidth BYTES\n\
         \x20        --vol-write-iops N --vol-write-bandwidth BYTES\n\
         \x20        --local-read-iops N --local-read-bandwidth BYTES\n\
         \x20        --local-write-iops N --local-write-bandwidth BYTES\n\
         \x20        --shared-read-iops N --shared-read-bandwidth BYTES\n\
         \x20        --shared-write-iops N --shared-write-bandwidth BYTES";

fn print_usage() {
    eprintln!("{USAGE}");
}

const INSTANCE_DIR: &str = "/run/cubestor/instances";
const INSTANCE_LOCK: &str = "/run/cubestor/cubestord.lock";

struct InstanceGuard {
    _file: OwnedFd,
    path: PathBuf,
}

impl Drop for InstanceGuard {
    fn drop(&mut self) {
        let _ = fs::remove_file(&self.path);
    }
}

fn open_lock_file(path: &std::path::Path, create: bool) -> Result<OwnedFd, String> {
    let mut options = OpenOptions::new();
    options.read(true).write(true);
    if create {
        options.create(true).mode(0o644);
    }
    let file = options
        .open(path)
        .map_err(|err| format!("open {}: {err}", path.display()))?;
    // SAFETY: `file.into_raw_fd()` transfers unique ownership of the open descriptor.
    Ok(unsafe { OwnedFd::from_raw_fd(file.into_raw_fd()) })
}

fn reap_dead_instances() -> Result<(), String> {
    let Ok(entries) = fs::read_dir(INSTANCE_DIR) else {
        return Ok(());
    };
    for entry in entries.flatten() {
        let name = entry.file_name();
        let Some(text) = name.to_str() else {
            continue;
        };
        let Ok(pid) = text.parse::<u32>() else {
            continue;
        };
        let path = entry.path();
        let Ok(file) = open_lock_file(&path, false) else {
            continue;
        };
        match lock_file_try(file.as_raw_fd()) {
            Ok(true) => {
                if !cubestor::frontend::nbd::daemon_pid_alive(pid) {
                    let _ = fs::remove_file(&path);
                }
            }
            Ok(false) => {}
            Err(err) => return Err(format!("lock {}: {err}", path.display())),
        }
    }
    Ok(())
}

/// Default mode holds `cubestord.lock` across `fork()` for the daemon lifetime
/// and refuses to start while another default-mode `cubestord` holds it.
fn acquire_singleton_guard(multi_instance: bool) -> Result<Option<OwnedFd>, String> {
    fs::create_dir_all(INSTANCE_DIR).map_err(|err| format!("create {INSTANCE_DIR}: {err}"))?;
    reap_dead_instances()?;
    if multi_instance {
        return Ok(None);
    }
    let singleton = open_lock_file(std::path::Path::new(INSTANCE_LOCK), true)?;
    match lock_file_try(singleton.as_raw_fd()) {
        Ok(true) => Ok(Some(singleton)),
        Ok(false) => Err("cubestord is already running".to_string()),
        Err(err) => Err(format!("lock {INSTANCE_LOCK}: {err}")),
    }
}

/// Records `/run/cubestor/instances/<pid>` using the final daemon PID (after
/// any `--daemon` fork) and holds an exclusive flock for the process lifetime.
fn register_instance(endpoint: &str) -> Result<InstanceGuard, String> {
    fs::create_dir_all(INSTANCE_DIR).map_err(|err| format!("create {INSTANCE_DIR}: {err}"))?;
    let path = PathBuf::from(INSTANCE_DIR).join(process::id().to_string());
    let file = open_lock_file(&path, true)?;
    lock_file_ex(file.as_raw_fd()).map_err(|err| format!("lock {}: {err}", path.display()))?;
    // SAFETY: `file` is a valid open writable lockfile descriptor.
    if unsafe { libc::ftruncate(file.as_raw_fd(), 0) } < 0 {
        return Err(format!(
            "truncate {}: {}",
            path.display(),
            std::io::Error::last_os_error()
        ));
    }
    let body = format!("{endpoint}\n");
    pwrite_full(file.as_raw_fd(), body.as_bytes(), 0)
        .map_err(|err| format!("write {}: {err}", path.display()))?;
    Ok(InstanceGuard { _file: file, path })
}

fn daemon_endpoint(cfg: &AppConfig) -> Option<String> {
    match &cfg.frontend {
        config::FrontendConfig::Nbd(nbd) => Some(nbd.listen.to_string()),
        config::FrontendConfig::Nvme(nvme) => Some(nvme.listen.clone()),
        config::FrontendConfig::Ublk(ublk) => Some(ublk.listen.to_string()),
    }
}

fn lock_pidfile(path: &PathBuf) -> Result<OwnedFd, String> {
    let file = OpenOptions::new()
        .read(true)
        .write(true)
        .create(true)
        .truncate(false)
        .mode(0o644)
        .open(path)
        .map_err(|e| format!("open pidfile {}: {e}", path.display()))?;
    // SAFETY: `file.into_raw_fd()` transfers unique ownership of the open descriptor.
    let fd = unsafe { OwnedFd::from_raw_fd(file.into_raw_fd()) };
    match lock_file_try(fd.as_raw_fd()) {
        Ok(true) => {}
        Ok(false) => {
            return Err(format!("pidfile {} is already locked", path.display()));
        }
        Err(e) => return Err(format!("lock pidfile {}: {e}", path.display())),
    }
    // SAFETY: `fd` is a valid open writable pidfile descriptor.
    if unsafe { libc::ftruncate(fd.as_raw_fd(), 0) } < 0 {
        return Err(format!(
            "truncate pidfile {}: {}",
            path.display(),
            std::io::Error::last_os_error()
        ));
    }
    let contents = format!("{}\n", process::id());
    pwrite_full(fd.as_raw_fd(), contents.as_bytes(), 0)
        .map_err(|e| format!("write pidfile {}: {e}", path.display()))?;
    fsync_fd(fd.as_raw_fd()).map_err(|e| format!("sync pidfile {}: {e}", path.display()))?;
    Ok(fd)
}

/// Write end of the pipe that tells the original process whether startup finished.
struct DaemonPipe(OwnedFd);

impl DaemonPipe {
    fn ready(self) {
        let _ = write_all_fd(self.0.as_raw_fd(), &[0]);
    }

    fn fail(self, msg: &str) {
        let mut buf = Vec::with_capacity(1 + msg.len().min(4000));
        buf.push(1);
        buf.extend(msg.as_bytes().iter().take(4000));
        let _ = write_all_fd(self.0.as_raw_fd(), &buf);
    }
}

fn write_all_fd(fd: RawFd, mut buf: &[u8]) -> bool {
    while !buf.is_empty() {
        // SAFETY: `buf` is a valid byte slice; `fd` is an open pipe descriptor.
        let n = unsafe { libc::write(fd, buf.as_ptr().cast(), buf.len()) };
        if n < 0 {
            if std::io::Error::last_os_error().kind() == ErrorKind::Interrupted {
                continue;
            }
            return false;
        }
        if n == 0 {
            return false;
        }
        buf = &buf[n as usize..];
    }
    true
}

fn read_fd(fd: RawFd, buf: &mut [u8]) -> std::io::Result<usize> {
    loop {
        // SAFETY: `buf` is a valid mutable byte slice; `fd` is an open pipe descriptor.
        let n = unsafe { libc::read(fd, buf.as_mut_ptr().cast(), buf.len()) };
        if n < 0 {
            let err = std::io::Error::last_os_error();
            if err.kind() == ErrorKind::Interrupted {
                continue;
            }
            return Err(err);
        }
        return Ok(n as usize);
    }
}

/// Parent blocks until the child has bound its listener. The child keeps `Ok`.
fn daemonize() -> Result<DaemonPipe, String> {
    let mut fds = [-1 as RawFd; 2];
    // SAFETY: `fds` is a valid 2-element array for `pipe2` to populate.
    if unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC) } < 0 {
        return Err(format!("pipe2: {}", std::io::Error::last_os_error()));
    }
    // SAFETY: `pipe2` succeeded, returning two newly opened fds owned exclusively here.
    let read_fd = unsafe { OwnedFd::from_raw_fd(fds[0]) };
    let write_fd = unsafe { OwnedFd::from_raw_fd(fds[1]) };
    // SAFETY: `daemonize` runs during startup while `cubestord` is single-threaded
    // before spawning any worker or background threads.
    let pid = unsafe { libc::fork() };
    if pid < 0 {
        return Err(format!("fork: {}", std::io::Error::last_os_error()));
    }
    if pid > 0 {
        drop(write_fd);
        return match read_daemon_status(read_fd.as_raw_fd()) {
            Ok(()) => process::exit(0),
            Err(err) => Err(err),
        };
    }
    drop(read_fd);
    // SAFETY: Ignoring SIGPIPE in the newly forked daemon child.
    unsafe {
        libc::signal(libc::SIGPIPE, libc::SIG_IGN);
    }
    // SAFETY: `setsid` takes no arguments and detaches the child into a new session.
    if unsafe { libc::setsid() } < 0 {
        let err = format!("setsid: {}", std::io::Error::last_os_error());
        DaemonPipe(write_fd).fail(&err);
        process::exit(1);
    }
    redirect_stdio();
    observe::enable_syslog();
    Ok(DaemonPipe(write_fd))
}

fn read_daemon_status(fd: RawFd) -> Result<(), String> {
    let mut buf = [0u8; 4096];
    let n = read_fd(fd, &mut buf).map_err(|err| format!("read daemon status: {err}"))?;
    if n == 0 {
        return Err("daemon exited during startup".into());
    }
    if buf[0] == 0 {
        return Ok(());
    }
    let mut msg = String::from_utf8_lossy(&buf[1..n]).into_owned();
    loop {
        match read_fd(fd, &mut buf) {
            Ok(0) => break,
            Ok(n) => msg.push_str(&String::from_utf8_lossy(&buf[..n])),
            Err(err) => return Err(format!("read daemon status: {err}")),
        }
    }
    if msg.is_empty() {
        Err("daemon exited during startup".into())
    } else {
        Err(msg)
    }
}

fn redirect_stdio() {
    // SAFETY: `c"/dev/null"` is a valid NUL-terminated static path string.
    let devnull = unsafe { libc::open(c"/dev/null".as_ptr(), libc::O_RDWR) };
    if devnull >= 0 {
        // SAFETY: `devnull >= 0` is open; redirecting stdin/stdout/stderr and closing extra fd.
        unsafe {
            libc::dup2(devnull, libc::STDIN_FILENO);
            libc::dup2(devnull, libc::STDOUT_FILENO);
            libc::dup2(devnull, libc::STDERR_FILENO);
            if devnull > 2 {
                libc::close(devnull);
            }
        }
    }
}

fn fail_startup(notify: &mut Option<DaemonPipe>, msg: String) -> Result<i32, String> {
    if let Some(pipe) = notify.take() {
        pipe.fail(&msg);
    }
    Err(msg)
}

fn run() -> Result<i32, String> {
    let args: Vec<String> = env::args().collect();
    if args.len() <= 1 || args.iter().any(|a| a == "-h" || a == "--help") {
        print_usage();
        return Ok(if args.len() <= 1 { 1 } else { 0 });
    }
    if args.iter().any(|a| a == "-V" || a == "--version") {
        println!("cubestord {}", env!("CUBE_VERSION_FULL"));
        return Ok(0);
    }

    let (cfg, runtime) = config::load(&args)?;
    let _singleton_lock = acquire_singleton_guard(cfg.common.multi_instance)?;
    if matches!(cfg.frontend, config::FrontendConfig::Nbd(_)) {
        cubestor::frontend::nbd::cleanup_stale_bindings(daemon_endpoint(&cfg).as_deref());
    } else if matches!(cfg.frontend, config::FrontendConfig::Ublk(_)) {
        cubestor::frontend::ublk::cleanup_stale_bindings(
            std::path::Path::new(cubestor::frontend::ublk::BIND_DIR),
            daemon_endpoint(&cfg).as_deref(),
        );
    }
    if let Some(path) = &cfg.common.log_file {
        observe::open_log_file(path)?;
    }
    if cfg.common.collect_metrics(runtime.debug) {
        observe::set_metrics_enabled(true);
    }
    if cfg.common.perf {
        cubestor::perf::set_enabled(true);
    }
    let mut notify = if runtime.daemonize && runtime.run_cmd.is_none() {
        Some(daemonize()?)
    } else {
        None
    };
    // SAFETY: Ignoring SIGPIPE is async-signal-safe and standard for network daemons.
    unsafe {
        libc::signal(libc::SIGPIPE, libc::SIG_IGN);
    }
    let AppConfig {
        common,
        frontend,
        volume_ratelimit,
        backend,
        ..
    } = cfg;
    let pidfile_lock = if let Some(ref pf) = common.pidfile {
        match lock_pidfile(pf) {
            Ok(fd) => Some(fd),
            Err(err) => return fail_startup(&mut notify, err),
        }
    } else {
        None
    };
    observe::info(format_args!(
        "cubestord starting threads {:?} conn-batch {} accept-queue {} metrics {} perf {} debug {} readonly {}",
        common.threads,
        common.conn_batch,
        common.accept_queue,
        common.collect_metrics(runtime.debug),
        common.perf,
        runtime.debug,
        common.readonly
    ));
    let backend = match config::build_backend_with_verify(
        &backend,
        &volume_ratelimit,
        common.verify_policy,
    ) {
        Ok(backend) => backend,
        Err(err) => return fail_startup(&mut notify, err.message),
    };
    let sig_read = match install_signal_handlers() {
        Ok(fd) => fd,
        Err(err) => return fail_startup(&mut notify, err),
    };
    let server = {
        let _startup_sig = StartupSignalGuard::start(&sig_read, std::sync::Arc::clone(&backend));
        match config::start_frontend(&frontend, &common, std::sync::Arc::clone(&backend)) {
            Ok(server) => server,
            Err(err) => return fail_startup(&mut notify, err.message),
        }
    };
    let control_addr = match common.control_socket.clone().or_else(|| {
        server
            .listen_path()
            .map(|path| ListenAddr::Unix(control_path_beside(&path)))
            .or_else(|| {
                server
                    .bound_endpoint()
                    .and_then(|ep| control::default_control_for_endpoint(&ep))
            })
    }) {
        Some(addr) => addr,
        None => {
            server.shutdown();
            return fail_startup(
                &mut notify,
                "failed to resolve daemon control socket".to_string(),
            );
        }
    };
    if common.control_socket.is_none() {
        if let ListenAddr::Unix(ref path) = control_addr {
            if let Some(parent) = path.parent() {
                if let Err(err) = control::ensure_default_control_dir(parent) {
                    server.shutdown();
                    return fail_startup(&mut notify, err);
                }
            }
        }
    }
    let control = match control::ControlServer::start_with_accept_queue(
        control_addr,
        Some(std::sync::Arc::clone(&backend)),
        common.accept_queue,
    ) {
        Ok(control) => control,
        Err(err) => {
            server.shutdown();
            return fail_startup(&mut notify, err);
        }
    };
    let control_bound = control.bound().to_string_lossy();
    server.set_control_endpoint(&control_bound);
    let metrics_server = if common.collect_metrics(runtime.debug) {
        if let Some(addr) = common.metrics_listen {
            if common.multi_instance && !common.metrics_listen_explicit {
                observe::info(format_args!(
                    "metrics HTTP listen skipped in multi-instance mode (set metrics-listen explicitly to enable)"
                ));
                None
            } else {
                match observe::MetricsServer::start(addr) {
                    Ok(srv) => {
                        observe::info(format_args!(
                            "metrics HTTP listening on {}",
                            srv.local_addr()
                        ));
                        Some(srv)
                    }
                    Err(err) if !common.metrics_listen_explicit => {
                        observe::warn(format_args!("metrics HTTP listen {addr} skipped: {err}"));
                        None
                    }
                    Err(err) => {
                        drop(control);
                        server.shutdown();
                        return fail_startup(
                            &mut notify,
                            format!("metrics HTTP listen {addr}: {err}"),
                        );
                    }
                }
            }
        } else {
            None
        }
    } else {
        None
    };
    let endpoint = server.bound_endpoint().unwrap_or_default();
    let _instance_guard = match register_instance(&endpoint) {
        Ok(guard) => guard,
        Err(err) => {
            drop(control);
            server.shutdown();
            return fail_startup(&mut notify, err);
        }
    };
    cubestor::bindings::reconcile_for_instance_with_owner(
        std::path::Path::new(cubestor::bindings::BINDINGS_DIR),
        &endpoint,
        &control_bound,
        process::id(),
        |dev| server.owns_binding(dev),
    );
    if let Some(pipe) = notify.take() {
        pipe.ready();
    }

    let exit_code = if let Some(ref cmd) = runtime.run_cmd {
        run_command(cmd, &server.run_env(), &sig_read)?
    } else {
        wait_for_signal(&sig_read);
        0
    };

    observe::info(format_args!("cubestord stopping"));
    backend.begin_shutdown();
    observe::log_snapshot();
    drop(metrics_server);
    drop(control);
    server.shutdown();
    if let Some(ref pf) = common.pidfile {
        let _ = fs::remove_file(pf);
    }
    drop(pidfile_lock);
    Ok(exit_code)
}

fn run_command(
    cmd: &str,
    env_vars: &[(&'static str, String)],
    sig_read: &OwnedFd,
) -> Result<i32, String> {
    run_command_with_stats(
        cmd,
        env_vars,
        sig_read,
        observe::stats_poll_timeout_ms(),
        observe::refresh_stats,
    )
}

fn run_command_with_stats(
    cmd: &str,
    env_vars: &[(&'static str, String)],
    sig_read: &OwnedFd,
    stats_timeout_ms: i32,
    mut on_refresh: impl FnMut(),
) -> Result<i32, String> {
    let mut command = Command::new("/bin/sh");
    command.arg("-c").arg(cmd);
    // Own process group so a stop signal can reach the command and its children
    // without the daemon sharing that group.
    command.process_group(0);
    for (key, value) in env_vars {
        command.env(key, value);
    }
    // SAFETY: `pre_exec` closure only invokes async-signal-safe `libc::signal` to reset handlers.
    unsafe {
        command.pre_exec(|| {
            libc::signal(libc::SIGINT, libc::SIG_DFL);
            libc::signal(libc::SIGTERM, libc::SIG_DFL);
            libc::signal(libc::SIGHUP, libc::SIG_DFL);
            libc::signal(libc::SIGUSR1, libc::SIG_DFL);
            Ok(())
        });
    }
    let mut child = command
        .spawn()
        .map_err(|e| format!("failed to run '{cmd}': {e}"))?;
    let pidfd = open_pidfd(child.id());
    // Without pidfd support, periodically check whether the child has exited.
    let (nfds, base_timeout) = if pidfd.is_some() { (2, -1) } else { (1, 200) };
    let mut stats_timer = StatsTimer::from_timeout_ms(stats_timeout_ms);
    loop {
        stats_timer.refresh_if_due(&mut on_refresh);
        let timeout = stats_timer.poll_timeout_ms(base_timeout);
        let mut pfds = [
            libc::pollfd {
                fd: sig_read.as_raw_fd(),
                events: libc::POLLIN,
                revents: 0,
            },
            libc::pollfd {
                fd: pidfd.as_ref().map(|fd| fd.as_raw_fd()).unwrap_or(-1),
                events: libc::POLLIN,
                revents: 0,
            },
        ];
        // SAFETY: `pfds` contains `nfds` (1 or 2) valid `pollfd` entries.
        let rc = unsafe { libc::poll(pfds.as_mut_ptr(), nfds, timeout) };
        if rc == 0 {
            if let Some(code) = reap_if_exited(&mut child)? {
                return Ok(code);
            }
            continue;
        }
        if rc < 0 {
            if std::io::Error::last_os_error().kind() == ErrorKind::Interrupted {
                continue;
            }
            return Err(format!("poll: {}", std::io::Error::last_os_error()));
        }
        if (pfds[0].revents & libc::POLLIN) != 0 && drain_signals(sig_read) {
            return Ok(stop_child(&mut child));
        }
        if pidfd.is_some() && (pfds[1].revents & (libc::POLLIN | libc::POLLHUP)) != 0 {
            let status = child.wait().map_err(|e| format!("wait: {e}"))?;
            return Ok(exit_code(status));
        }
    }
}

fn open_pidfd(pid: u32) -> Option<OwnedFd> {
    // libc 0.2.155 does not export pidfd_open. The number is the same on the
    // 64-bit Linux ABIs this daemon is built for.
    let nr: libc::c_long = if cfg!(any(
        target_arch = "x86_64",
        target_arch = "aarch64",
        target_arch = "riscv64"
    )) {
        434
    } else {
        return None;
    };
    // SAFETY: `nr` is Linux `SYS_pidfd_open` (434) taking `(pid_t, flags)`.
    let fd = unsafe { libc::syscall(nr, pid as libc::pid_t, 0) };
    if fd < 0 {
        None
    } else {
        // SAFETY: `fd >= 0` is a freshly opened pidfd owned exclusively here.
        Some(unsafe { OwnedFd::from_raw_fd(fd as libc::c_int) })
    }
}

fn exit_code(status: ExitStatus) -> i32 {
    if let Some(code) = status.code() {
        return code;
    }
    if let Some(sig) = status.signal() {
        return 128 + sig;
    }
    1
}

fn reap_if_exited(child: &mut Child) -> Result<Option<i32>, String> {
    match child.try_wait() {
        Ok(Some(status)) => Ok(Some(exit_code(status))),
        Ok(None) => Ok(None),
        Err(err) => Err(format!("wait: {err}")),
    }
}

fn signal_child_group(pid: i32, sig: i32) {
    // SAFETY: Signaling the child's dedicated process group (`-pid`), falling back to `pid`.
    if unsafe { libc::kill(-pid, sig) } != 0 {
        // SAFETY: Sending signal `sig` to child process `pid`.
        unsafe {
            libc::kill(pid, sig);
        }
    }
}

/// Stop a `--run` command. Exit 0 matches the daemon's signal shutdown.
fn stop_child(child: &mut Child) -> i32 {
    if reap_if_exited(child).ok().flatten().is_some() {
        return 0;
    }
    let pid = child.id() as i32;
    signal_child_group(pid, libc::SIGTERM);
    let deadline = Instant::now() + Duration::from_secs(5);
    loop {
        if child.try_wait().ok().flatten().is_some() {
            return 0;
        }
        if Instant::now() >= deadline {
            signal_child_group(pid, libc::SIGKILL);
            let _ = child.wait();
            return 0;
        }
        std::thread::sleep(Duration::from_millis(50));
    }
}

fn main() {
    match run() {
        Ok(code) => process::exit(code),
        Err(msg) => {
            eprintln!("cubestord: {msg}");
            process::exit(1);
        }
    }
}

#[test]
fn help_describes_local_space_emergency_threshold() {
    assert!(USAGE.contains("--local-space-emergency-threshold MiB] (integer, 0 = disabled)"));
    assert!(USAGE.contains("5% of filesystem capacity"));
    assert!(USAGE.contains("reclaim=2, min(5% of capacity, resolved reclaim-low / 4)"));
}

#[cfg(test)]
mod stats_refresh_tests {
    use super::*;
    use std::sync::mpsc;

    fn make_signal_pipe() -> (OwnedFd, OwnedFd) {
        let mut fds = [-1 as RawFd; 2];
        // SAFETY: `fds` is a valid 2-element array for `pipe2`.
        assert_eq!(
            unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC | libc::O_NONBLOCK) },
            0
        );
        // SAFETY: `pipe2` succeeded; both fds are exclusively owned here.
        unsafe { (OwnedFd::from_raw_fd(fds[0]), OwnedFd::from_raw_fd(fds[1])) }
    }

    fn send_signal_byte(write_fd: &OwnedFd, sig: libc::c_int) {
        let b = sig as u8;
        assert!(write_all_fd(write_fd.as_raw_fd(), &[b]));
    }

    #[test]
    fn stats_timer_disabled_preserves_base_timeout() {
        let mut timer = StatsTimer::from_timeout_ms(-1);
        assert_eq!(timer.poll_timeout_ms(-1), -1);
        assert_eq!(timer.poll_timeout_ms(200), 200);
        let mut refreshes = 0usize;
        timer.refresh_if_due(&mut || refreshes += 1);
        assert_eq!(refreshes, 0);
    }

    #[test]
    fn wait_for_signal_refreshes_stats_periodically_and_stops_on_signal() {
        let (sig_read, sig_write) = make_signal_pipe();
        let (tx, rx) = mpsc::channel();
        let handle = std::thread::spawn(move || {
            wait_for_signal_with_stats(&sig_read, 40, || {
                let _ = tx.send(());
            });
        });

        rx.recv_timeout(Duration::from_secs(2))
            .expect("first periodic refresh in wait_for_signal");
        // SIGUSR1 should not stop the loop or starve subsequent periodic refreshes.
        send_signal_byte(&sig_write, libc::SIGUSR1);
        rx.recv_timeout(Duration::from_secs(2))
            .expect("second periodic refresh after SIGUSR1");

        send_signal_byte(&sig_write, libc::SIGTERM);
        let (done_tx, done_rx) = mpsc::channel();
        std::thread::spawn(move || {
            handle.join().unwrap();
            let _ = done_tx.send(());
        });
        done_rx
            .recv_timeout(Duration::from_secs(2))
            .expect("wait_for_signal should exit promptly on SIGTERM");
    }

    #[test]
    fn run_command_refreshes_stats_periodically_while_child_runs() {
        let (sig_read, sig_write) = make_signal_pipe();
        let (tx, rx) = mpsc::channel();
        let handle = std::thread::spawn(move || {
            run_command_with_stats("sleep 5", &[], &sig_read, 40, || {
                let _ = tx.send(());
            })
        });

        rx.recv_timeout(Duration::from_secs(2))
            .expect("first periodic refresh in run_command");
        rx.recv_timeout(Duration::from_secs(2))
            .expect("second periodic refresh in run_command");

        send_signal_byte(&sig_write, libc::SIGTERM);
        let (done_tx, done_rx) = mpsc::channel();
        std::thread::spawn(move || {
            let res = handle.join().unwrap();
            let _ = done_tx.send(res);
        });
        let res = done_rx
            .recv_timeout(Duration::from_secs(2))
            .expect("run_command should exit promptly on SIGTERM");
        assert_eq!(res, Ok(0));

        // Disabled stats timer still returns child exit status without refreshing.
        let (sig_read2, _sig_write2) = make_signal_pipe();
        let mut refreshes = 0usize;
        let code = run_command_with_stats("exit 7", &[], &sig_read2, -1, || {
            refreshes += 1;
        })
        .unwrap();
        assert_eq!(code, 7);
        assert_eq!(refreshes, 0);
    }
}
