// Copyright © 2026 Tencent
//
// SPDX-License-Identifier: Apache-2.0
//
//! VmFork: take a VM snapshot by `fork(2)`-ing a child process that dumps
//! guest RAM to disk while the parent VMM resumes vCPUs.
//!
//! The on-disk file is named `memory-ranges`, exactly the same as the
//! legacy synchronous snapshot path, so a snapshot directory produced by
//! either path is interchangeable on restore.
//!
//! The child can produce that file two ways, one per [`SnapshotType`]:
//! [`SnapshotType::Full`] writes every region into a fresh image, and
//! [`SnapshotType::Incremental`] overlays just the copy-on-write anonymous
//! pages onto an image that already exists.  Whether a snapshot forks and
//! which memory image it produces are independent choices; the anonymous
//! page classification itself lives in [`crate::pagemap_anon`] and is
//! shared with the inline path.  [`SnapshotType::SoftDirty`] is not
//! supported here: it has to re-arm soft-dirty tracking in the parent
//! after the scan, which the child cannot do.
//!
//! Constraints:
//! - Guest RAM must be backed by `MAP_PRIVATE` mappings so that `fork(2)`
//!   gives the child a copy-on-write, point-in-time view of guest memory.
//!   Shared / hugepage regions are rejected by
//!   `MemoryManager::prepare_fork_plan`.
//! - The caller must guarantee no memory hotplug happens during the
//!   snapshot; otherwise the parent's `state.json` and the child's
//!   `memory-ranges` could disagree.  A balloon resize is fine: it
//!   leaves the layout alone and only drops the parent's PTEs.
//! - The child process MUST NOT take any Rust-level lock (including the
//!   global stdio / log locks) or allocate.  Anything held by another
//!   thread at fork time stays locked forever in the child.  This module
//!   sticks to raw `libc` I/O in the child path, and any buffer the child
//!   needs is allocated by the parent before forking.

use std::ffi::CString;
use std::io;
use std::os::fd::RawFd;
use std::os::unix::ffi::OsStrExt;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use libc::{c_int, pid_t};
use vm_migration::{SharedFlag, SnapshotType};

use crate::pagemap_anon::{self, host_page_size, page_count, pagemap_scratch_len, AnonScanner};

/// Final memory image filename.  Matches the legacy synchronous path so
/// VmFork output is a drop-in replacement.
pub const FORK_MEMORY_FILENAME: &str = "memory-ranges";

/// Exit code the forked child uses when it aborts because
/// `plan.cancel` was raised (i.e. the operator called
/// `vm.cancel-snapshot`).  Deliberately distinct from every
/// [`crate::pagemap_anon::AnonScanError::exit_code`] value (30..=34) so the
/// parent's reaper can tell "user cancelled" apart from "pagemap I/O
/// failed" by inspecting only the exit status.
pub const CANCEL_EXIT_CODE: i32 = 40;

/// Exit code the forked child uses when its parent was already gone
/// before it could arm `PR_SET_PDEATHSIG`.  Nobody is left to read it;
/// it exists so the case is distinguishable under strace or in a core.
pub const ORPHANED_EXIT_CODE: i32 = 41;

/// Everything the child tells the parent about the dump, written to the
/// report pipe as one frame just before `_exit`.  The child cannot log:
/// it may not allocate or take the logger's lock, and its stderr is the
/// guest serial console under `--serial tty`.  So it accumulates facts
/// here and the parent's reaper is what turns them into a log line.
///
/// Sent as a `#[repr(C)]` byte copy rather than an encoded frame: parent
/// and child are the same binary in the same address space, so both
/// sides agree on the layout.  The frame stays under `PIPE_BUF` (checked
/// at compile time below), so the child's `write(2)` is atomic.
#[repr(C)]
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct ChildReport {
    /// libc errno of whatever failed; 0 on success or cancellation.
    pub errno: i32,
    /// Explicit so the struct has no implicit padding: the child sends
    /// it as raw bytes, and every byte written to the pipe should be
    /// initialized.  Always 0.
    pub _pad: u32,
    /// Bytes the child successfully `pwrite`d, reported whether it went
    /// on to exit 0, fail, or be cancelled.
    pub written: u64,
    /// File offset and length of the `pwrite` that failed; both 0 if
    /// none did.
    pub fail_offset: u64,
    pub fail_len: u64,
    /// How long the failing `pwrite` took before it returned the error.
    pub fail_ns: u64,
    /// Latency of every `pwrite(2)` that wrote at least one byte.
    pub writes: WriteStats,
    /// Wall time of each phase of the dump, in nanoseconds.  A phase the
    /// child never reached (or that does not apply to the snapshot
    /// type, e.g. `scan_ns` under a full dump) stays 0.
    pub open_ns: u64,
    pub truncate_ns: u64,
    /// Anonymous page scan (`/proc/self/pagemap`), incremental only.
    pub scan_ns: u64,
    pub fsync_ns: u64,
    /// From entering the dump to the report being sent.
    pub total_ns: u64,
}

// The report must fit in one atomic pipe write.
const _: () = assert!(std::mem::size_of::<ChildReport>() <= libc::PIPE_BUF);
// No implicit padding between `errno` and the u64 fields.
const _: () = assert!(std::mem::offset_of!(ChildReport, written) == 8);

/// Number of buckets in [`WriteStats::hist`].  Bucket 0 counts writes
/// under 2 us, bucket `i` (1 <= i < last) counts `[2^i, 2^(i+1))` us, and
/// the last bucket is open-ended (>= 2^27 us, about 134 s).
pub const WRITE_LAT_BUCKETS: usize = 28;

/// Per-`pwrite(2)` latency statistics accumulated by the child.  Plain
/// integers only: the child cannot allocate, so the distribution is kept
/// as a fixed log2 histogram rather than a list of samples.
#[repr(C)]
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct WriteStats {
    /// `pwrite` calls that wrote at least one byte.
    pub count: u64,
    /// Bytes written by those calls.
    pub bytes: u64,
    /// Sum of their latencies.
    pub total_ns: u64,
    pub min_ns: u64,
    pub max_ns: u64,
    /// File offset and byte count of the slowest call.
    pub max_offset: u64,
    pub max_len: u64,
    /// Calls that wrote fewer bytes than asked for.
    pub short: u64,
    /// Calls interrupted by a signal (`EINTR`) and retried.
    pub eintr: u64,
    pub hist: [u64; WRITE_LAT_BUCKETS],
}

impl WriteStats {
    fn record(&mut self, ns: u64, len: u64, offset: u64) {
        if self.count == 0 || ns < self.min_ns {
            self.min_ns = ns;
        }
        if self.count == 0 || ns > self.max_ns {
            self.max_ns = ns;
            self.max_offset = offset;
            self.max_len = len;
        }
        self.count += 1;
        self.bytes += len;
        self.total_ns += ns;
        self.hist[latency_bucket(ns)] += 1;
    }

    /// Upper bound, in microseconds, of the bucket holding the `pct`-th
    /// percentile; `None` for the open-ended last bucket or no samples.
    pub fn percentile_upper_us(&self, pct: u64) -> Option<u64> {
        if self.count == 0 {
            return None;
        }
        let rank = (self.count * pct).div_ceil(100).max(1);
        let mut seen = 0;
        for (i, n) in self.hist.iter().enumerate() {
            seen += n;
            if seen >= rank {
                return bucket_upper_us(i);
            }
        }
        None
    }

    /// One-line human-readable summary for the reaper's log.
    pub fn summary(&self) -> String {
        if self.count == 0 {
            return format!(
                "no successful pwrite (short {}, eintr {})",
                self.short, self.eintr
            );
        }
        let pct = |p| match self.percentile_upper_us(p) {
            Some(us) => format!("<={us}us"),
            None => format!(">={}us", 1u64 << (WRITE_LAT_BUCKETS - 1)),
        };
        // Bytes per write-time: the device-side throughput, excluding
        // scan / fsync time.
        let mib_s = if self.total_ns > 0 {
            self.bytes as f64 / (1024.0 * 1024.0) / (self.total_ns as f64 / 1e9)
        } else {
            0.0
        };
        let hist: Vec<String> = self
            .hist
            .iter()
            .enumerate()
            .filter(|(_, n)| **n != 0)
            .map(|(i, n)| format!("{}:{n}", bucket_label(i)))
            .collect();
        format!(
            "pwrite {} calls / {} bytes in {} us ({:.1} MiB/s), avg {} us, min {} us, \
             max {} us ({} bytes at offset {}), p50 {}, p90 {}, p99 {}, short {}, eintr {}, \
             hist [{}]",
            self.count,
            self.bytes,
            self.total_ns / 1000,
            mib_s,
            self.total_ns / self.count / 1000,
            self.min_ns / 1000,
            self.max_ns / 1000,
            self.max_len,
            self.max_offset,
            pct(50),
            pct(90),
            pct(99),
            self.short,
            self.eintr,
            hist.join(" "),
        )
    }
}

impl ChildReport {
    /// Write latency plus per-phase timings, for the reaper's log.
    pub fn stats_summary(&self) -> String {
        format!(
            "{}; phases: open {} us, truncate {} us, scan {} us, fsync {} us, \
             child total {} us",
            self.writes.summary(),
            self.open_ns / 1000,
            self.truncate_ns / 1000,
            self.scan_ns / 1000,
            self.fsync_ns / 1000,
            self.total_ns / 1000,
        )
    }
}

fn latency_bucket(ns: u64) -> usize {
    let us = ns / 1000;
    if us < 2 {
        0
    } else {
        (us.ilog2() as usize).min(WRITE_LAT_BUCKETS - 1)
    }
}

fn bucket_upper_us(i: usize) -> Option<u64> {
    if i + 1 >= WRITE_LAT_BUCKETS {
        None
    } else {
        Some(1u64 << (i + 1))
    }
}

fn bucket_label(i: usize) -> String {
    match (i, bucket_upper_us(i)) {
        (0, _) => "<2us".to_string(),
        (_, Some(hi)) => format!("{}-{hi}us", 1u64 << i),
        (_, None) => format!(">={}us", 1u64 << i),
    }
}

/// `CLOCK_MONOTONIC` in nanoseconds.  Async-signal-safe (vDSO, or the
/// `clock_gettime` syscall the VMM seccomp filter already allows), so
/// the child may call it.
fn now_ns() -> u64 {
    let mut ts = libc::timespec {
        tv_sec: 0,
        tv_nsec: 0,
    };
    // SAFETY: clock_gettime with a valid clock id and timespec pointer.
    unsafe { libc::clock_gettime(libc::CLOCK_MONOTONIC, &mut ts) };
    ts.tv_sec as u64 * 1_000_000_000 + ts.tv_nsec as u64
}

/// What [`reap`] collected: `waitpid` status plus the child's report.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct ReapStatus {
    pub exit_code: i32,
    pub child: ChildReport,
}

/// One contiguous chunk of guest RAM to be dumped by the child.
///
/// `host_addr` is the address inside the *parent* VMM's virtual address
/// space.  Because `fork(2)` clones the address space, the same numeric
/// value points at the same (now COW-protected) bytes inside the child.
#[derive(Clone, Debug)]
pub struct ForkRegion {
    pub gpa: u64,
    pub host_addr: u64,
    pub length: u64,
    pub file_offset: u64,
}

/// Everything the child needs to perform the dump.  Must be fully owned
/// (no `Arc`, no references reachable through a `Mutex`) so the parent
/// can drop all locks before calling [`fork_and_dump`].
#[derive(Clone, Debug)]
pub struct VmForkPlan {
    pub regions: Vec<ForkRegion>,
    pub total_size: u64,
    pub snapshot_type: SnapshotType,
    /// Where the memory image goes, already resolved by
    /// `MemoryManager::prepare_fork_plan`: either `memory-ranges` inside
    /// the snapshot directory or wherever `--memory-vol-url` put it.  That
    /// choice is independent of `snapshot_type`.
    pub memory_image: PathBuf,
    /// Scratch for the child's anonymous page scan.  Allocated here, by
    /// the parent, because the child cannot call the allocator.  Empty
    /// under [`SnapshotType::Full`], which scans nothing.
    pagemap_scratch: Vec<u8>,
    page_flags: Vec<u8>,
    /// Cancel flag polled by the child between (and within) region
    /// writes.  Must be created via [`SharedFlag::new`] **before**
    /// `fork(2)` so parent and child observe the same MAP_SHARED page.
    cancel: Arc<SharedFlag>,
}

impl VmForkPlan {
    /// Assemble a plan and size whatever scratch the child will need.
    /// The `cancel` flag is polled by the child between (and within)
    /// region writes and must therefore be created before `fork(2)` --
    /// same `MAP_SHARED` page for parent and child.
    pub fn new(
        regions: Vec<ForkRegion>,
        snapshot_type: SnapshotType,
        memory_image: PathBuf,
        cancel: Arc<SharedFlag>,
    ) -> Self {
        let total_size = regions.iter().map(|r| r.length).sum();
        // The child scans one region at a time, so the widest region
        // bounds the scratch it needs.
        let widest = if snapshot_type == SnapshotType::Incremental {
            regions.iter().map(|r| r.length).max().unwrap_or(0)
        } else {
            0
        };

        VmForkPlan {
            regions,
            total_size,
            snapshot_type,
            memory_image,
            pagemap_scratch: vec![0u8; pagemap_scratch_len(widest)],
            page_flags: vec![0u8; page_count(widest)],
            cancel,
        }
    }
}

/// `fork(2)` the current process and have the child synchronously dump
/// the guest RAM described by `plan` into `plan.memory_image`.  Returns
/// the child PID to the parent; the caller is responsible for waiting on
/// it via [`reap`].
///
/// Preconditions enforced by the caller, not here:
///   - The VM is paused, so no vCPU will mutate guest RAM concurrently.
///   - All `Mutex` / `RwLock` guards have been dropped on the calling
///     thread.
///   - `plan.regions` reference live, anonymous `MAP_PRIVATE` mappings.
pub fn fork_and_dump(mut plan: VmForkPlan) -> io::Result<(pid_t, RawFd)> {
    // Pre-build C strings on the parent side so the child only does
    // async-signal-safe work after fork.
    let image = path_to_cstring(&plan.memory_image)?;
    let target = if plan.snapshot_type == SnapshotType::Incremental {
        ChildTarget::AnonOverlay { image }
    } else {
        ChildTarget::Full { image }
    };

    // A tiny private channel for the child to hand its libc errno back
    // to the parent.  We use a pipe rather than stderr because stderr
    // is shared with the guest's serial console when `--serial tty`
    // is configured, and rather than the exit code because
    // `WEXITSTATUS` is only 8 bits and cannot carry (category, errno).
    // O_CLOEXEC keeps the fds out of any future exec.
    let mut fds = [0 as c_int; 2];
    // SAFETY: pipe2 with a valid two-int array and O_CLOEXEC.
    if unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC) } < 0 {
        return Err(io::Error::last_os_error());
    }
    let (report_rd, report_wr) = (fds[0], fds[1]);

    // Recorded before the fork so the child can tell whether it was
    // orphaned before it managed to arm PR_SET_PDEATHSIG.  The thread id
    // matters as much as the pid: PR_SET_PDEATHSIG follows the forking
    // thread, and when the VMM runs as a library that thread can exit
    // while the host process, and so our parent pid, lives on.
    // SAFETY: getpid(2) and gettid(2) have no preconditions.
    let parent_pid = unsafe { libc::getpid() };
    // SAFETY: as above.
    let parent_tid = unsafe { libc::syscall(libc::SYS_gettid) } as pid_t;

    // SAFETY: fork(2) is async-signal-safe.
    let pid = unsafe { libc::fork() };
    if pid < 0 {
        let err = io::Error::last_os_error();
        // SAFETY: fds were just produced by pipe2 above.
        unsafe {
            libc::close(report_rd);
            libc::close(report_wr);
        }
        return Err(err);
    }
    if pid > 0 {
        // Parent: drop the write end so read() sees EOF once the child exits.
        // SAFETY: report_wr is a valid fd owned by the parent side.
        unsafe { libc::close(report_wr) };
        return Ok((pid, report_rd));
    }

    // ---- child ----
    // SAFETY: report_rd is inherited from the parent and unused here.
    unsafe { libc::close(report_rd) };

    // Nobody but the parent's reaper thread waits for this dump.  If
    // the VMM goes away (sandbox torn down, crash), there is no one
    // left to report to, and finishing a multi-GB write would only
    // burn I/O on an image nobody will hear about.  Ask the kernel to
    // kill us with the parent.  PR_SET_PDEATHSIG fires on the exit of
    // the forking *thread*, which is the VMM control loop: it lives as
    // long as the VMM does, so that is the right trigger.  That thread
    // may already be gone before the prctl took effect, and the signal
    // is not sent after the fact.  If the whole process went, we have
    // been reparented and getppid() no longer matches; if only the
    // thread did (the VMM embedded as a library, the host process still
    // running), the pid still matches, so also probe the thread itself
    // with a null tgkill(2), which fails with ESRCH once it has exited.
    // SAFETY: prctl(PR_SET_PDEATHSIG), getppid(2), tgkill(2) with signal
    // 0 and _exit(2) are async-signal-safe and take no pointers.
    unsafe {
        if libc::prctl(libc::PR_SET_PDEATHSIG, libc::SIGKILL, 0, 0, 0) != 0
            || libc::getppid() != parent_pid
            || libc::syscall(libc::SYS_tgkill, parent_pid, parent_tid, 0) != 0
        {
            libc::_exit(ORPHANED_EXIT_CODE);
        }
    }

    // From here on, do NOT call anything that may take a Rust lock or
    // allocate through a poisoned allocator.  Stick to libc.
    let mut report = ChildReport::default();
    let child_start = now_ns();
    let dump_result = {
        // SAFETY: we are in the child of a successful fork(2) and hold no
        // Rust locks; child_dump only calls async-signal-safe libc.
        unsafe { child_dump(&mut plan, &target, report_wr, &mut report) }
    };
    report.total_ns = now_ns().saturating_sub(child_start);
    let code = match dump_result {
        Ok(()) => 0,
        Err(code) => code,
    };

    // Steps that do not record an errno of their own (a failed open,
    // say) leave it in the thread-local, and none of the `close(2)`s
    // on the way out here disturb it.  Only a failure reads it back:
    // a successful syscall need not clear errno, so on success or
    // cancellation it may hold a stale value (an ignored EBADF from
    // closing inherited fds, say) that `ChildReport` promises is 0.
    if code != 0 && code != CANCEL_EXIT_CODE && report.errno == 0 {
        // SAFETY: __errno_location returns a valid pointer to thread-local errno.
        report.errno = unsafe { *libc::__errno_location() };
    }
    // SAFETY: report_wr is a valid fd owned by the child, `report` is a
    // repr(C) POD with no padding that outlives the call, and write(2) is
    // async-signal-safe.
    let _ = unsafe {
        libc::write(
            report_wr,
            &report as *const ChildReport as *const libc::c_void,
            std::mem::size_of::<ChildReport>() as libc::size_t,
        )
    };
    // _exit avoids running atexit handlers / flushing parent's stdio,
    // and closes report_wr so the parent's read() sees EOF.
    // SAFETY: _exit is async-signal-safe and terminates the process immediately;
    // no Rust destructors need to run in the forked child.
    unsafe { libc::_exit(code) };
}

/// Wait on a previously forked child.  Returns the `waitpid` status
/// plus the [`ChildReport`] the child wrote before exiting.
///
/// A short read or EOF means "no report" and yields an all-zero
/// [`ChildReport`] -- the frame is atomic under `PIPE_BUF`, so a partial
/// one only happens if the child was killed mid-write, in which case
/// half a frame is worth less than nothing.
///
/// `report_rd` must be the fd returned by [`fork_and_dump`] for `pid`;
/// this function takes ownership of it and closes it before returning.
pub fn reap(pid: pid_t, report_rd: RawFd) -> io::Result<ReapStatus> {
    let want = std::mem::size_of::<ChildReport>();
    let mut child = ChildReport::default();
    let mut filled = 0usize;
    while filled < want {
        // SAFETY: reading into the tail of a live ChildReport of exactly
        // `want` bytes.  Every field is an integer, so any byte pattern
        // the child sent is a valid value.
        let n = unsafe {
            libc::read(
                report_rd,
                (&mut child as *mut ChildReport as *mut u8).add(filled) as *mut libc::c_void,
                (want - filled) as libc::size_t,
            )
        };
        if n > 0 {
            filled += n as usize;
            continue;
        }
        if n == 0 {
            break;
        }
        // SAFETY: __errno_location always returns a valid pointer.
        let err = unsafe { *libc::__errno_location() };
        if err == libc::EINTR {
            continue;
        }
        break;
    }
    // SAFETY: report_rd was produced by pipe2 in fork_and_dump.
    unsafe { libc::close(report_rd) };

    if filled != want {
        child = ChildReport::default();
    }

    // Retried on EINTR: a signal handler installed without SA_RESTART
    // would otherwise make us give up on a child that is about to exit,
    // leaving it a zombie and the snapshot reported as failed.
    let mut status: c_int = 0;
    loop {
        // SAFETY: waitpid with a valid status pointer.
        let ret = unsafe { libc::waitpid(pid, &mut status, 0) };
        if ret >= 0 {
            break;
        }
        let err = io::Error::last_os_error();
        if err.raw_os_error() != Some(libc::EINTR) {
            return Err(err);
        }
    }
    let exit_code = if libc::WIFEXITED(status) {
        libc::WEXITSTATUS(status)
    } else if libc::WIFSIGNALED(status) {
        128 + libc::WTERMSIG(status)
    } else {
        -1
    };
    Ok(ReapStatus { exit_code, child })
}

/// Kill a dump child nobody is going to report on, then reap it.
///
/// For error paths that run on the VMM control loop after the child
/// was forked, where the snapshot request is failing anyway: a plain
/// [`reap`] there would block the control loop, and every API request
/// behind it, until the whole guest memory had been written.
/// `SIGKILL` takes effect once the child's current syscall returns,
/// so the wait is bounded by one `pwrite(2)` chunk.
///
/// Takes ownership of `report_rd` like [`reap`].
pub fn abort(pid: pid_t, report_rd: RawFd) -> io::Result<ReapStatus> {
    // SAFETY: `pid` is our own child and has not been waited for, so
    // it is still ours (at worst a zombie) and cannot have been reused.
    unsafe { libc::kill(pid, libc::SIGKILL) };
    reap(pid, report_rd)
}

// --- internals ---------------------------------------------------------

fn path_to_cstring(p: &Path) -> io::Result<CString> {
    // Raw bytes: a lossy UTF-8 conversion would turn a non-UTF-8 path
    // into a different one.
    CString::new(p.as_os_str().as_bytes())
        .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e))
}

/// Destination paths, converted to C strings by the parent so the child
/// never has to allocate.
enum ChildTarget {
    /// Write the whole image, in place.
    Full {
        image: CString,
    },
    AnonOverlay {
        image: CString,
    },
}

/// All work the child does after `fork`.  On failure returns the exit
/// code the caller should pass to `_exit`; the parent surfaces it via
/// [`reap`].
///
/// SAFETY: must run only in the child of [`fork_and_dump`].
unsafe fn child_dump(
    plan: &mut VmForkPlan,
    target: &ChildTarget,
    report_wr: c_int,
    report: &mut ChildReport,
) -> Result<(), i32> {
    // Close inherited fds (except std{in,out,err} and the failure-report
    // pipe end we still need) to avoid leaking server sockets, KVM
    // ioeventfds, virtio queue eventfds, etc.
    close_inherited_fds(report_wr);

    match target {
        ChildTarget::Full { image } => {
            child_dump_full(plan, image, report)?;
        }
        ChildTarget::AnonOverlay { image } => child_dump_anon_overlay(plan, image, report)?,
    }

    Ok(())
}

/// Write every region into the image, in place.
///
/// SAFETY: must run only in the child of [`fork_and_dump`].
unsafe fn child_dump_full(
    plan: &VmForkPlan,
    image: &CString,
    report: &mut ChildReport,
) -> Result<(), i32> {
    // O_CLOEXEC, and O_TRUNC so a longer image already at this path
    // cannot contribute stale tail bytes.
    let t = now_ns();
    let fd = libc::open(
        image.as_ptr(),
        libc::O_WRONLY | libc::O_CREAT | libc::O_TRUNC | libc::O_CLOEXEC,
        0o600,
    );
    report.open_ns = now_ns().saturating_sub(t);
    if fd < 0 {
        return Err(11);
    }

    // Size the file up front so the pwrite()s below cannot leave it short
    // of `total_size` when a trailing region is never written.  A block
    // device already has its size and rejects ftruncate, so skip it
    // there; fstat rather than trusting the caller, since this is the one
    // place that can tell cheaply.
    let mut st: libc::stat = std::mem::zeroed();
    if libc::fstat(fd, &mut st) < 0 {
        libc::close(fd);
        return Err(12);
    }
    let t = now_ns();
    if st.st_mode & libc::S_IFMT != libc::S_IFBLK
        && libc::ftruncate(fd, plan.total_size as libc::off_t) < 0
    {
        libc::close(fd);
        return Err(12);
    }
    report.truncate_ns = now_ns().saturating_sub(t);

    for r in &plan.regions {
        // Poll the shared cancel flag between region writes. The child
        // cannot use any Rust-level synchronisation primitive, so it
        // only touches the AtomicBool that lives on a MAP_SHARED page
        // set up by the parent before fork(2).
        if plan.cancel.is_cancelled() {
            libc::close(fd);
            return Err(CANCEL_EXIT_CODE);
        }
        if let Err(code) = pwrite_all(
            fd,
            r.host_addr,
            r.length,
            r.file_offset,
            &plan.cancel,
            report,
        ) {
            libc::close(fd);
            return Err(code);
        }
    }

    // fsync(2) on a large memory image can block for seconds; check the
    // cancel flag one last time before entering it, since the syscall
    // itself is uninterruptible from user space.  This closes the
    // pwrite-loop-exit -> fsync window.
    if plan.cancel.is_cancelled() {
        libc::close(fd);
        return Err(CANCEL_EXIT_CODE);
    }
    let t = now_ns();
    let rc = libc::fsync(fd);
    report.fsync_ns = now_ns().saturating_sub(t);
    if rc < 0 {
        libc::close(fd);
        return Err(15);
    }
    libc::close(fd);

    Ok(())
}

/// Overlay only the guest's copy-on-write anonymous pages onto an image
/// that already exists.
///
/// The scan happens here, in the child, rather than in the parent before
/// the fork: by this point the parent has already resumed its vCPUs, so
/// walking `/proc/self/pagemap` costs no guest downtime.  Our address
/// space is a frozen copy of the parent's at fork time, which is exactly
/// the point-in-time view the snapshot needs.  Pages the parent copies on
/// write after we forked do not move us -- we keep seeing, and dumping,
/// the originals.
///
/// SAFETY: must run only in the child of [`fork_and_dump`].
unsafe fn child_dump_anon_overlay(
    plan: &mut VmForkPlan,
    image: &CString,
    report: &mut ChildReport,
) -> Result<(), i32> {
    // No O_CREAT and no O_TRUNC: the image must already hold a full
    // memory dump, since every page we skip is a page we are asserting
    // the image already has right.  The parent checks this too before
    // forking; doing it first here keeps the more likely failure ahead
    // of the privilege check below.
    let t = now_ns();
    let fd = libc::open(image.as_ptr(), libc::O_WRONLY | libc::O_CLOEXEC);
    report.open_ns = now_ns().saturating_sub(t);
    if fd < 0 {
        return Err(21);
    }

    // Memory hot-plugged (ACPI) since the base image was taken makes the
    // layout longer than the image.  Pages of the new range the guest
    // never touched have no PTE, so the scan skips them, and the image
    // would stay short of `total_size`: restore then fails mapping past
    // EOF.  Extend a short regular file; the new tail reads as zeroes,
    // which is exactly what an untouched anonymous page holds.  Never
    // shrink, and leave a block device alone, as in child_dump_full.
    let mut st: libc::stat = std::mem::zeroed();
    if libc::fstat(fd, &mut st) < 0 {
        libc::close(fd);
        return Err(23);
    }
    let t = now_ns();
    if st.st_mode & libc::S_IFMT != libc::S_IFBLK
        && (st.st_size as u64) < plan.total_size
        && libc::ftruncate(fd, plan.total_size as libc::off_t) < 0
    {
        libc::close(fd);
        return Err(23);
    }
    report.truncate_ns = now_ns().saturating_sub(t);

    let scanner = match AnonScanner::new() {
        Ok(scanner) => scanner,
        Err(e) => {
            libc::close(fd);
            return Err(e.exit_code());
        }
    };

    // Borrow individual fields; we cannot destructure plan because we
    // still need to reference plan.cancel below and destructuring would
    // partially move the plan.
    let cancel: &SharedFlag = &plan.cancel;
    let regions: &[ForkRegion] = &plan.regions;
    let pagemap_scratch: &mut [u8] = &mut plan.pagemap_scratch;
    let page_flags: &mut [u8] = &mut plan.page_flags;

    // Probed (and cached) by the parent when it sized the scratch, so
    // this is a plain load here.
    let page_size = host_page_size();

    for r in regions.iter() {
        if cancel.is_cancelled() {
            libc::close(fd);
            return Err(CANCEL_EXIT_CODE);
        }
        let pages = page_count(r.length);

        let t = now_ns();
        let scanned = scanner.scan(r.host_addr, r.length, pagemap_scratch, page_flags);
        report.scan_ns += now_ns().saturating_sub(t);
        if let Err(e) = scanned {
            libc::close(fd);
            return Err(e.exit_code());
        }

        let written = pagemap_anon::try_for_each_run(&page_flags[..pages], |start, count| {
            let offset = start as u64 * page_size;
            // The final page of a region may run past its end.
            let length = (count as u64 * page_size).min(r.length - offset);
            pwrite_all(
                fd,
                r.host_addr + offset,
                length,
                r.file_offset + offset,
                cancel,
                report,
            )
        });

        if let Err(code) = written {
            libc::close(fd);
            return Err(code);
        }
    }

    // fsync(2) on a large memory image can block for seconds; check the
    // cancel flag one last time before entering it, since the syscall
    // itself is uninterruptible from user space.  This closes the
    // pwrite-loop-exit -> fsync window.
    if cancel.is_cancelled() {
        libc::close(fd);
        return Err(CANCEL_EXIT_CODE);
    }
    let t = now_ns();
    let rc = libc::fsync(fd);
    report.fsync_ns = now_ns().saturating_sub(t);
    if rc < 0 {
        libc::close(fd);
        return Err(22);
    }
    libc::close(fd);

    Ok(())
}

/// Upper bound on the byte count handed to a single `pwrite(2)` from
/// [`pwrite_all`].  On a local filesystem `pwrite` will normally satisfy
/// the whole request in one syscall, so this cap is what actually forces
/// [`pwrite_all`] to loop -- and therefore what bounds how long the
/// child can stay deaf to a `vm.cancel-snapshot` request.  128 MiB is
/// small enough that the cancel latency stays sub-second on typical
/// disks, and large enough that per-syscall overhead is negligible
/// compared to the bulk write.
const PWRITE_CHUNK: u64 = 128 * 1024 * 1024;

/// Write `[addr, addr + len)` to `fd` at `offset`, retrying partial
/// writes.  Returns the exit code the child should use on failure.
///
/// Splits the range into chunks of at most [`PWRITE_CHUNK`] bytes and
/// polls `cancel` between them, so a giant region cannot leave the
/// child unresponsive to a `vm.cancel-snapshot` request even when the
/// kernel would happily satisfy the whole write in a single `pwrite(2)`.
///
/// SAFETY: must run only in the child of [`fork_and_dump`]; `addr` must
/// name `len` readable bytes and `fd` must be open for writing.
unsafe fn pwrite_all(
    fd: c_int,
    addr: u64,
    len: u64,
    offset: u64,
    cancel: &SharedFlag,
    report: &mut ChildReport,
) -> Result<(), i32> {
    let mut written: u64 = 0;
    while written < len {
        // Snapshot cancels are user-driven and rare; a relaxed atomic
        // load per pwrite chunk is a few nanoseconds of overhead.
        if cancel.is_cancelled() {
            return Err(CANCEL_EXIT_CODE);
        }
        let buf = (addr + written) as *const libc::c_void;
        // Cap the per-syscall size so `pwrite` cannot swallow the entire
        // remaining range in one go; otherwise the loop degenerates to a
        // single iteration and the cancel poll above only fires once per
        // region.
        let want = (len - written).min(PWRITE_CHUNK) as libc::size_t;
        let off = (offset + written) as libc::off_t;
        let t = now_ns();
        let n = libc::pwrite(fd, buf, want, off);
        let ns = now_ns().saturating_sub(t);
        if n < 0 {
            let err = *libc::__errno_location();
            if err == libc::EINTR {
                report.writes.eintr += 1;
                continue;
            }
            // Record the failing range before unwinding: by the time
            // the parent reads the report, `off` is the only way to
            // tell which part of the image is short.
            report.errno = err;
            report.fail_offset = offset + written;
            report.fail_len = want as u64;
            report.fail_ns = ns;
            return Err(13);
        }
        if n == 0 {
            report.fail_offset = offset + written;
            report.fail_len = want as u64;
            report.fail_ns = ns;
            return Err(14);
        }
        if (n as u64) < want as u64 {
            report.writes.short += 1;
        }
        report.writes.record(ns, n as u64, offset + written);
        written += n as u64;
        report.written += n as u64;
    }
    Ok(())
}

/// Close every fd we can find, except 0/1/2.  Best-effort: leaked fds
/// don't break correctness, but closing them avoids "ghost connections"
/// if the parent later crashes while we're still dumping.
///
/// Lists `/proc/self/fd` with raw `getdents64(2)` into a stack buffer
/// rather than `opendir(3)`/`readdir(3)`: `opendir` allocates its
/// buffer with `malloc`, which the child must not call.
unsafe fn close_inherited_fds(except_fd: c_int) {
    // Try /proc/self/fd first; fall back to a brute-force range.
    let path = b"/proc/self/fd\0";
    let dirfd = libc::open(
        path.as_ptr() as *const libc::c_char,
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
    );
    if dirfd >= 0 {
        // Aligned for the `dirent64` records the kernel packs into it.
        #[repr(C, align(8))]
        struct DirentBuf([u8; 4096]);
        let mut buf = DirentBuf([0; 4096]);
        let reclen_at = std::mem::offset_of!(libc::dirent64, d_reclen);
        let name_at = std::mem::offset_of!(libc::dirent64, d_name);
        loop {
            let n = libc::syscall(libc::SYS_getdents64, dirfd, buf.0.as_mut_ptr(), buf.0.len());
            // 0 is the end of the directory; an error ends the listing
            // just as readdir(3) returning NULL would.
            if n <= 0 {
                break;
            }
            let mut pos = 0usize;
            while pos < n as usize {
                let ent = buf.0.as_ptr().add(pos);
                let reclen = std::ptr::read_unaligned(ent.add(reclen_at) as *const u16) as usize;
                if reclen == 0 {
                    break;
                }
                pos += reclen;
                let name_ptr = ent.add(name_at);
                // Manually parse the directory entry name as an fd number.
                let mut fd: i64 = 0;
                let mut i = 0;
                let mut ok = true;
                loop {
                    let c = *name_ptr.add(i);
                    if c == 0 {
                        break;
                    }
                    if !c.is_ascii_digit() {
                        ok = false;
                        break;
                    }
                    fd = fd * 10 + (c - b'0') as i64;
                    i += 1;
                }
                if !ok || i == 0 {
                    continue;
                }
                if fd <= 2 {
                    continue;
                }
                if fd as c_int == except_fd {
                    continue;
                }
                // Don't close the dirfd we're iterating on.
                if fd as RawFd == dirfd {
                    continue;
                }
                libc::close(fd as RawFd);
            }
        }
        libc::close(dirfd);
        return;
    }

    // Fallback: rlimit-based scan.  Slow but always works.
    let mut rl: libc::rlimit = std::mem::zeroed();
    let max = if libc::getrlimit(libc::RLIMIT_NOFILE, &mut rl) == 0 {
        rl.rlim_cur as RawFd
    } else {
        4096
    };
    for fd in 3..max {
        if fd == except_fd {
            continue;
        }
        libc::close(fd);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs;
    use std::os::unix::ffi::OsStrExt;
    use std::os::unix::fs::MetadataExt;

    /// Fresh, never-fired cancel flag for tests that do not exercise
    /// cancellation. Kept as a helper so every `VmForkPlan::new` call in
    /// the tests reads cleanly.
    fn test_cancel() -> Arc<SharedFlag> {
        Arc::new(SharedFlag::new().expect("mmap cancel flag"))
    }

    /// Cover the happy path: fork a child, have it dump a single fake
    /// region (an in-process buffer; after fork the child sees the same
    /// address), parent reaps and verifies file content.
    #[test]
    fn fork_dump_single_region() {
        let dir = tempdir();
        let payload: Vec<u8> = (0..4096u32).map(|i| (i & 0xff) as u8).collect();
        let plan = VmForkPlan::new(
            vec![ForkRegion {
                gpa: 0,
                host_addr: payload.as_ptr() as u64,
                length: payload.len() as u64,
                file_offset: 0,
            }],
            SnapshotType::Full,
            dir.join(FORK_MEMORY_FILENAME),
            test_cancel(),
        );

        let (pid, report_rd) = fork_and_dump(plan.clone()).expect("fork");
        let status = reap(pid, report_rd).expect("reap");
        assert_eq!(status.exit_code, 0, "child exit code");
        assert_eq!(status.child.errno, 0, "child errno");
        assert_eq!(status.child.written, payload.len() as u64);
        let w = &status.child.writes;
        assert_eq!(w.count, 1, "one region under PWRITE_CHUNK is one pwrite");
        assert_eq!(w.bytes, payload.len() as u64);
        assert_eq!(w.hist.iter().sum::<u64>(), w.count);
        assert!(w.min_ns <= w.max_ns && w.max_ns <= w.total_ns);
        assert_eq!(w.max_len, payload.len() as u64);
        assert!(status.child.total_ns >= w.total_ns + status.child.fsync_ns);

        let got = fs::read(&plan.memory_image).expect("read dumped memory");
        assert_eq!(got, payload);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn write_stats_histogram_and_percentiles() {
        assert_eq!(latency_bucket(0), 0);
        assert_eq!(latency_bucket(1_999), 0);
        assert_eq!(latency_bucket(2_000), 1);
        assert_eq!(latency_bucket(3_999), 1);
        assert_eq!(latency_bucket(4_000), 2);
        assert_eq!(latency_bucket(u64::MAX), WRITE_LAT_BUCKETS - 1);

        let mut s = WriteStats::default();
        assert_eq!(s.percentile_upper_us(50), None);
        // 98 fast writes (~1 us), one at 10 ms, one at 3 s.
        for i in 0..98 {
            s.record(1_000, 4096, i * 4096);
        }
        s.record(10_000_000, 1 << 20, 0x1000_0000);
        s.record(3_000_000_000, 128 << 20, 0x2000_0000);
        assert_eq!(s.count, 100);
        assert_eq!(s.min_ns, 1_000);
        assert_eq!(s.max_ns, 3_000_000_000);
        assert_eq!(s.max_offset, 0x2000_0000);
        assert_eq!(s.max_len, 128 << 20);
        assert_eq!(s.percentile_upper_us(50), Some(2));
        assert_eq!(s.percentile_upper_us(99), Some(16384));
        assert_eq!(s.percentile_upper_us(100), Some(1 << 22));
        let line = s.summary();
        assert!(line.contains("pwrite 100 calls"), "{line}");
        assert!(line.contains("<2us:98"), "{line}");
    }

    /// Where the image goes is independent of what goes into it: a full
    /// dump must honour an image path outside the snapshot directory.
    /// Such a path was chosen by the caller, so it is written in place --
    /// no staging file, and the inode they provisioned survives.
    #[test]
    fn full_dump_honours_an_image_outside_the_snapshot_dir() {
        let dir = tempdir();
        let image = dir.join("volume.img");
        fs::write(&image, b"provisioned").expect("provision image");
        let inode_before = fs::metadata(&image).unwrap().ino();

        let payload: Vec<u8> = (0..4096u32).map(|i| (i & 0xff) as u8).collect();
        let plan = VmForkPlan::new(
            vec![ForkRegion {
                gpa: 0,
                host_addr: payload.as_ptr() as u64,
                length: payload.len() as u64,
                file_offset: 0,
            }],
            SnapshotType::Full,
            image.clone(),
            test_cancel(),
        );

        let (pid, report_rd) = fork_and_dump(plan).expect("fork");
        let status = reap(pid, report_rd).expect("reap");
        assert_eq!(status.exit_code, 0, "child exit code");
        assert_eq!(status.child.errno, 0, "child errno");

        assert_eq!(fs::read(&image).expect("read image"), payload);
        assert_eq!(
            fs::metadata(&image).unwrap().ino(),
            inode_before,
            "writing in place must keep the caller's inode"
        );
        assert!(
            !dir.join(FORK_MEMORY_FILENAME).exists(),
            "nothing should be written to the default location"
        );

        let _ = fs::remove_dir_all(&dir);
    }

    /// Re-snapshot path: the "guest RAM" is a `MAP_PRIVATE` mmap
    /// over a file (the previous snapshot, à la `fast_restore`).
    /// After fork the child must observe and dump the file's bytes
    /// through that mapping, even though the parent never touches
    /// the file directly. Verifies that file-backed `MAP_PRIVATE`
    /// regions are safe to feed to `fork_and_dump`.
    #[test]
    fn fork_dump_file_backed_private_region() {
        use std::io::Write;
        use std::os::fd::AsRawFd;
        use std::os::unix::fs::OpenOptionsExt;

        let dir = tempdir();
        let payload: Vec<u8> = (0..4096u32).map(|i| ((i * 7) & 0xff) as u8).collect();

        // Stage a "previous snapshot" file and MAP_PRIVATE-mmap it
        // into our address space.
        let backing_path = dir.join("previous-memory-ranges");
        {
            let mut f = std::fs::OpenOptions::new()
                .read(true)
                .write(true)
                .create_new(true)
                .mode(0o600)
                .open(&backing_path)
                .unwrap();
            f.write_all(&payload).unwrap();
            f.sync_all().unwrap();
        }
        let f = std::fs::OpenOptions::new()
            .read(true)
            .open(&backing_path)
            .unwrap();
        // SAFETY: PROT_READ + MAP_PRIVATE on a fresh file fd is fine.
        let addr = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                payload.len(),
                libc::PROT_READ,
                libc::MAP_PRIVATE,
                f.as_raw_fd(),
                0,
            )
        };
        assert_ne!(addr, libc::MAP_FAILED, "mmap failed");

        let plan = VmForkPlan::new(
            vec![ForkRegion {
                gpa: 0,
                host_addr: addr as u64,
                length: payload.len() as u64,
                file_offset: 0,
            }],
            SnapshotType::Full,
            dir.join(FORK_MEMORY_FILENAME),
            test_cancel(),
        );

        let (pid, report_rd) = fork_and_dump(plan.clone()).expect("fork");
        let status = reap(pid, report_rd).expect("reap");
        assert_eq!(status.exit_code, 0, "child exit code");
        assert_eq!(status.child.errno, 0, "child errno");

        let got = fs::read(&plan.memory_image).expect("read dumped memory");
        assert_eq!(got, payload);

        // SAFETY: addr came from a successful mmap of payload.len().
        unsafe {
            libc::munmap(addr, payload.len());
        }
        let _ = fs::remove_dir_all(&dir);
    }

    /// Incremental path: guest RAM is `MAP_PRIVATE` over a base image (as
    /// after `fast_restore`), some pages get written, and the child
    /// overlays only those onto the base.  Verifies both halves of the
    /// contract: written pages reach the image, and untouched pages keep
    /// the base's bytes rather than being rewritten or zeroed.
    #[test]
    fn fork_anon_overlay_writes_only_modified_pages() {
        use std::io::Write;
        use std::os::fd::AsRawFd;

        let page = host_page_size() as usize;
        let pages = 8usize;
        let len = page * pages;

        let dir = tempdir();
        let image_path = dir.join(FORK_MEMORY_FILENAME);

        // A base image where page N is filled with byte N.
        let mut base = Vec::with_capacity(len);
        for p in 0..pages {
            base.extend(std::iter::repeat(p as u8).take(page));
        }
        {
            let mut f = fs::File::create(&image_path).unwrap();
            f.write_all(&base).unwrap();
            f.sync_all().unwrap();
        }

        // Map it private, the way fast_restore maps guest RAM.
        let f = fs::OpenOptions::new().read(true).open(&image_path).unwrap();
        // SAFETY: a private read/write mapping over a file of len bytes.
        let addr = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                len,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_PRIVATE,
                f.as_raw_fd(),
                0,
            )
        };
        assert_ne!(addr, libc::MAP_FAILED, "mmap failed");

        // "Guest" writes pages 2 and 5; everything else stays clean.
        let dirty = [2usize, 5];
        for p in dirty {
            // SAFETY: p is within the mapping, which is PROT_WRITE.
            unsafe {
                libc::memset(
                    (addr as *mut u8).add(p * page) as *mut libc::c_void,
                    0xee,
                    page,
                )
            };
        }

        let plan = VmForkPlan::new(
            vec![ForkRegion {
                gpa: 0,
                host_addr: addr as u64,
                length: len as u64,
                file_offset: 0,
            }],
            SnapshotType::Incremental,
            image_path.clone(),
            test_cancel(),
        );

        let (pid, report_rd) = fork_and_dump(plan).expect("fork");
        let status = reap(pid, report_rd).expect("reap");

        // SAFETY: addr came from the mmap above with this length.
        unsafe { libc::munmap(addr, len) };

        assert_eq!(status.exit_code, 0, "child exit code");
        assert_eq!(status.child.errno, 0, "child errno");
        assert_eq!(
            status.child.written,
            (dirty.len() * page) as u64,
            "only the dirty pages should be written"
        );
        assert_eq!(status.child.writes.count, dirty.len() as u64);
        assert_eq!(status.child.writes.bytes, status.child.written);

        let got = fs::read(&image_path).expect("read overlaid image");
        assert_eq!(got.len(), len, "overlay must not resize the image");
        for p in 0..pages {
            let expected = if dirty.contains(&p) { 0xee } else { p as u8 };
            assert!(
                got[p * page..(p + 1) * page].iter().all(|b| *b == expected),
                "page {p} should be filled with {expected:#x}"
            );
        }

        let _ = fs::remove_dir_all(&dir);
    }

    /// An overlay must refuse to invent an image: skipping a page means
    /// asserting the image already has it right, which is meaningless if
    /// the image does not exist.
    #[test]
    fn fork_anon_overlay_fails_without_an_existing_image() {
        let dir = tempdir();
        let payload = vec![0u8; host_page_size() as usize];
        let plan = VmForkPlan::new(
            vec![ForkRegion {
                gpa: 0,
                host_addr: payload.as_ptr() as u64,
                length: payload.len() as u64,
                file_offset: 0,
            }],
            SnapshotType::Incremental,
            dir.join("does-not-exist"),
            test_cancel(),
        );

        let (pid, report_rd) = fork_and_dump(plan).expect("fork");
        let status = reap(pid, report_rd).expect("reap");
        assert_eq!(status.exit_code, 21, "child should fail to open");
        // A libc open() failure must have reported its errno through
        // the pipe; ENOENT is the expected value, but any non-zero
        // errno proves the channel is wired end-to-end.
        assert_ne!(status.child.errno, 0, "open failure should report errno");
        assert_eq!(status.child.written, 0, "open failure writes nothing");

        let _ = fs::remove_dir_all(&dir);
    }

    /// `Full` scans nothing, so it must not carry scan scratch; an
    /// overlay must size its scratch off the widest region, since the
    /// child scans one region at a time and cannot grow a buffer.
    #[test]
    fn scratch_is_sized_for_the_widest_region() {
        let regions = vec![
            ForkRegion {
                gpa: 0,
                host_addr: 0,
                length: host_page_size() * 2,
                file_offset: 0,
            },
            ForkRegion {
                gpa: host_page_size() * 2,
                host_addr: 0,
                length: host_page_size() * 9,
                file_offset: host_page_size() * 2,
            },
        ];

        let full = VmForkPlan::new(
            regions.clone(),
            SnapshotType::Full,
            PathBuf::from("/tmp/memory-ranges"),
            test_cancel(),
        );
        assert_eq!(full.total_size, host_page_size() * 11);
        assert!(full.pagemap_scratch.is_empty());
        assert!(full.page_flags.is_empty());

        let overlay = VmForkPlan::new(
            regions,
            SnapshotType::Incremental,
            PathBuf::from("/tmp/memory-ranges"),
            test_cancel(),
        );
        assert_eq!(overlay.total_size, host_page_size() * 11);
        assert_eq!(overlay.page_flags.len(), 9);
        assert_eq!(overlay.pagemap_scratch.len(), 9 * 8);
    }

    #[test]
    fn abort_does_not_wait_for_a_stuck_child() {
        let dir = tempdir();
        // A FIFO nobody opens for reading: the child's open(O_WRONLY)
        // of the image blocks forever, so a plain reap() would too.
        let image = dir.join(FORK_MEMORY_FILENAME);
        let c_image = CString::new(image.as_os_str().as_bytes()).unwrap();
        // SAFETY: valid NUL-terminated path.
        assert_eq!(unsafe { libc::mkfifo(c_image.as_ptr(), 0o600) }, 0);

        let payload = vec![0u8; 4096];
        let plan = VmForkPlan::new(
            vec![ForkRegion {
                gpa: 0,
                host_addr: payload.as_ptr() as u64,
                length: payload.len() as u64,
                file_offset: 0,
            }],
            SnapshotType::Full,
            image,
            test_cancel(),
        );

        let (pid, report_rd) = fork_and_dump(plan).expect("fork");
        let start = std::time::Instant::now();
        let status = abort(pid, report_rd).expect("abort");
        assert_eq!(status.exit_code, 128 + libc::SIGKILL);
        assert_eq!(
            status.child,
            ChildReport::default(),
            "killed before reporting"
        );
        assert!(start.elapsed() < std::time::Duration::from_secs(5));
        // Reaped: the pid is no longer our child.
        // SAFETY: waitpid with a null status pointer is allowed.
        let again = unsafe { libc::waitpid(pid, std::ptr::null_mut(), libc::WNOHANG) };
        assert_eq!(again, -1);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn child_closes_inherited_fds() {
        let dir = tempdir();
        // Park the child in open(2) on a reader-less FIFO, which it
        // only reaches after close_inherited_fds().
        let image = dir.join(FORK_MEMORY_FILENAME);
        let c_image = CString::new(image.as_os_str().as_bytes()).unwrap();
        // SAFETY: valid NUL-terminated path.
        assert_eq!(unsafe { libc::mkfifo(c_image.as_ptr(), 0o600) }, 0);

        // A pipe the child inherits.  Once the parent drops its write
        // end, the read end only sees EOF if the child closed its copy.
        let mut fds = [0 as c_int; 2];
        // SAFETY: valid two-int array.
        assert_eq!(unsafe { libc::pipe(fds.as_mut_ptr()) }, 0);
        let (rd, wr) = (fds[0], fds[1]);

        let payload = vec![0u8; 4096];
        let plan = VmForkPlan::new(
            vec![ForkRegion {
                gpa: 0,
                host_addr: payload.as_ptr() as u64,
                length: payload.len() as u64,
                file_offset: 0,
            }],
            SnapshotType::Full,
            image,
            test_cancel(),
        );
        let (pid, report_rd) = fork_and_dump(plan).expect("fork");
        // SAFETY: wr is ours.
        unsafe { libc::close(wr) };

        let mut pfd = libc::pollfd {
            fd: rd,
            events: libc::POLLIN,
            revents: 0,
        };
        // SAFETY: one valid pollfd.
        let ready = unsafe { libc::poll(&mut pfd, 1, 5000) };
        let mut byte = 0u8;
        // Only read once poll says so: with the write end still open in
        // the child, a read would block forever.
        let n = if ready == 1 {
            // SAFETY: reading one byte into a live u8.
            unsafe { libc::read(rd, &mut byte as *mut u8 as *mut libc::c_void, 1) }
        } else {
            -1
        };
        let status = abort(pid, report_rd).expect("abort");
        // SAFETY: rd is ours.
        unsafe { libc::close(rd) };
        let _ = fs::remove_dir_all(&dir);

        assert_eq!(ready, 1, "child still holds the inherited write end");
        assert_eq!(n, 0, "expected EOF on the inherited pipe");
        assert_eq!(
            status.exit_code,
            128 + libc::SIGKILL,
            "child was still parked"
        );
    }

    fn tempdir() -> PathBuf {
        let mut p = std::env::temp_dir();
        p.push(format!(
            "vmfork-test-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        fs::create_dir_all(&p).unwrap();
        p
    }
}
