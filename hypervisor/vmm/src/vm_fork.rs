// Copyright © 2026 Tencent
//
// SPDX-License-Identifier: Apache-2.0
//
//! VmFork: take a VM snapshot by `fork(2)`-ing a child process that dumps
//! the entire guest RAM to disk while the parent VMM resumes vCPUs.
//!
//! The on-disk file is named `memory-ranges`, exactly the same as the
//! legacy synchronous snapshot path, so a snapshot directory produced by
//! either path is interchangeable on restore.
//!
//! Constraints:
//! - Guest RAM must be backed by anonymous `MAP_PRIVATE` mappings so that
//!   `fork(2)` gives the child a copy-on-write, point-in-time view of
//!   guest memory.  Shared / hugepage / file-backed regions are rejected
//!   by `MemoryManager::prepare_fork_plan`.
//! - The caller must guarantee no memory hotplug / balloon resize happens
//!   during the snapshot; otherwise the parent's `state.json` and the
//!   child's `memory-ranges` could disagree.
//! - The child process MUST NOT take any Rust-level lock (including the
//!   global stdio / log locks).  Anything held by another thread at fork
//!   time stays locked forever in the child.  This module sticks to raw
//!   `libc` I/O in the child path.

use std::ffi::CString;
use std::io;
use std::os::fd::RawFd;
use std::os::unix::ffi::OsStrExt;
use std::path::{Path, PathBuf};

use libc::{c_int, pid_t};

/// Final memory image filename.  Matches the legacy synchronous path so
/// VmFork output is a drop-in replacement.
pub const FORK_MEMORY_FILENAME: &str = "memory-ranges";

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
    pub dst_dir: PathBuf,
}

impl VmForkPlan {
    pub fn memory_path(&self) -> PathBuf {
        self.dst_dir.join(FORK_MEMORY_FILENAME)
    }
}

/// `fork(2)` the current process and have the child synchronously dump
/// the guest RAM described by `plan` into `plan.memory_path()`.  Returns
/// the child PID to the parent; the caller is responsible for waiting on
/// it via [`reap`].
///
/// Preconditions enforced by the caller, not here:
///   - The VM is paused, so no vCPU will mutate guest RAM concurrently.
///   - All `Mutex` / `RwLock` guards have been dropped on the calling
///     thread.
///   - `plan.regions` reference live, anonymous `MAP_PRIVATE` mappings.
pub fn fork_and_dump(plan: VmForkPlan) -> io::Result<pid_t> {
    // Pre-build C strings on the parent side so the child only does
    // async-signal-safe work after fork.
    let mem_tmp_c = path_to_cstring(&plan.dst_dir.join(format!("{FORK_MEMORY_FILENAME}.tmp")))?;
    let mem_final_c = path_to_cstring(&plan.memory_path())?;

    // SAFETY: fork(2) is async-signal-safe.
    let pid = unsafe { libc::fork() };
    if pid < 0 {
        return Err(io::Error::last_os_error());
    }
    if pid > 0 {
        // Parent.
        return Ok(pid);
    }

    // ---- child ----
    // From here on, do NOT call anything that may take a Rust lock or
    // allocate through a poisoned allocator.  Stick to libc.
    // SAFETY: we are in the child of a successful fork(2) and hold no
    // Rust locks; child_dump only calls async-signal-safe libc.
    let code = match unsafe { child_dump(&plan, &mem_tmp_c, &mem_final_c) } {
        Ok(()) => 0,
        Err(code) => code,
    };
    // _exit avoids running atexit handlers / flushing parent's stdio.
    // SAFETY: _exit is async-signal-safe and terminates the process immediately;
    // no Rust destructors need to run in the forked child.
    unsafe { libc::_exit(code) };
}

/// Wait on a previously forked child.  Returns the child's exit code, or
/// 128 + signum if it died from a signal.
pub fn reap(pid: pid_t) -> io::Result<i32> {
    let mut status: c_int = 0;
    // SAFETY: waitpid with a valid status pointer.
    let ret = unsafe { libc::waitpid(pid, &mut status, 0) };
    if ret < 0 {
        return Err(io::Error::last_os_error());
    }
    if libc::WIFEXITED(status) {
        Ok(libc::WEXITSTATUS(status))
    } else if libc::WIFSIGNALED(status) {
        Ok(128 + libc::WTERMSIG(status))
    } else {
        Ok(-1)
    }
}

// --- internals ---------------------------------------------------------

fn path_to_cstring(p: &Path) -> io::Result<CString> {
    // Raw bytes: a lossy UTF-8 conversion would turn a non-UTF-8 path
    // into a different one.
    CString::new(p.as_os_str().as_bytes())
        .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e))
}

/// All work the child does after `fork`.  On failure returns the exit
/// code the caller should pass to `_exit`; the parent surfaces it via
/// [`reap`].
///
/// SAFETY: must run only in the child of [`fork_and_dump`].
unsafe fn child_dump(plan: &VmForkPlan, mem_tmp: &CString, mem_final: &CString) -> Result<(), i32> {
    // 1. Close inherited fds (except std{in,out,err}) to avoid leaking
    //    server sockets, KVM ioeventfds, virtio queue eventfds, etc.
    close_inherited_fds();

    // 2. Open the memory tmp file with O_CLOEXEC; truncate to total
    //    size so subsequent pwrite()s land at the right offsets.
    let fd = libc::open(
        mem_tmp.as_ptr(),
        libc::O_WRONLY | libc::O_CREAT | libc::O_TRUNC | libc::O_CLOEXEC,
        0o600,
    );
    if fd < 0 {
        return Err(11);
    }
    if libc::ftruncate(fd, plan.total_size as libc::off_t) < 0 {
        libc::close(fd);
        return Err(12);
    }

    // 3. Walk regions and pwrite each one.
    for r in &plan.regions {
        let mut written: u64 = 0;
        while written < r.length {
            let buf = (r.host_addr + written) as *const libc::c_void;
            let want = (r.length - written) as libc::size_t;
            let off = (r.file_offset + written) as libc::off_t;
            let n = libc::pwrite(fd, buf, want, off);
            if n < 0 {
                let err = *libc::__errno_location();
                if err == libc::EINTR {
                    continue;
                }
                libc::close(fd);
                return Err(13);
            }
            if n == 0 {
                libc::close(fd);
                return Err(14);
            }
            written += n as u64;
        }
    }

    // 4. fsync + close + atomic rename to the final memory file.
    if libc::fsync(fd) < 0 {
        libc::close(fd);
        return Err(15);
    }
    libc::close(fd);
    // renameat with AT_FDCWD: the legacy SYS_rename is not always
    // permitted by the VMM seccomp filter, but SYS_renameat /
    // SYS_renameat2 are.
    if libc::renameat(
        libc::AT_FDCWD,
        mem_tmp.as_ptr(),
        libc::AT_FDCWD,
        mem_final.as_ptr(),
    ) < 0
    {
        return Err(16);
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
unsafe fn close_inherited_fds() {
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
        libc::close(fd);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs;

    /// Cover the happy path: fork a child, have it dump a single fake
    /// region (an in-process buffer; after fork the child sees the same
    /// address), parent reaps and verifies file content.
    #[test]
    fn fork_dump_single_region() {
        let dir = tempdir();
        let payload: Vec<u8> = (0..4096u32).map(|i| (i & 0xff) as u8).collect();
        let plan = VmForkPlan {
            regions: vec![ForkRegion {
                gpa: 0,
                host_addr: payload.as_ptr() as u64,
                length: payload.len() as u64,
                file_offset: 0,
            }],
            total_size: payload.len() as u64,
            dst_dir: dir.clone(),
        };

        let pid = fork_and_dump(plan.clone()).expect("fork");
        let code = reap(pid).expect("reap");
        assert_eq!(code, 0, "child exit code");

        let got = fs::read(plan.memory_path()).expect("read dumped memory");
        assert_eq!(got, payload);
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

        let plan = VmForkPlan {
            regions: vec![ForkRegion {
                gpa: 0,
                host_addr: addr as u64,
                length: payload.len() as u64,
                file_offset: 0,
            }],
            total_size: payload.len() as u64,
            dst_dir: dir.clone(),
        };

        let pid = fork_and_dump(plan.clone()).expect("fork");
        let code = reap(pid).expect("reap");
        assert_eq!(code, 0, "child exit code");

        let got = fs::read(plan.memory_path()).expect("read dumped memory");
        assert_eq!(got, payload);

        // SAFETY: addr came from a successful mmap of payload.len().
        unsafe {
            libc::munmap(addr, payload.len());
        }
        let _ = fs::remove_dir_all(&dir);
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
