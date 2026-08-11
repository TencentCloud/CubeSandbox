// Copyright © 2026 Tencent
//
// SPDX-License-Identifier: Apache-2.0
//
//! Cross-process cancellation flag for long-running snapshot operations.
//!
//! Snapshot writes may take seconds or minutes on large guests. A caller
//! that changes its mind should be able to abort the operation without
//! waiting for it to finish.
//!
//! A [`SharedFlag`] is a single-bit atomic flag living in a
//! `MAP_SHARED | MAP_ANONYMOUS` page created by [`SharedFlag::new`].
//! The type owns the mapping exclusively and is **not** [`Clone`];
//! callers that need to share it wrap it in an [`Arc`] and clone the
//! [`Arc`] instead. If the flag is created before `fork(2)`, every
//! child inherits the same physical page through the MAP_SHARED VMA
//! and sees the parent's stores through the CPU cache coherency
//! protocol -- so the same type covers both intra-process and
//! cross-process cancellation without a separate backend.
//!
//! Callers that do not need a cancellation source model that with
//! `Option<Arc<SharedFlag>>` (`None` == "nothing will ever cancel me")
//! to keep the "no source" case free of a mmap.
//!
//! [`Arc`]: std::sync::Arc

use anyhow::anyhow;
use std::io;
use std::ptr::NonNull;
use std::sync::atomic::{AtomicBool, Ordering};

use crate::MigratableError;

/// One page of `MAP_SHARED | MAP_ANONYMOUS` memory whose first byte
/// hosts an [`AtomicBool`] used as a cancellation flag.
///
/// The struct owns the mapping exclusively; it is `Send + Sync` but
/// intentionally not `Clone`. Multiple owners (e.g. the VMM and every
/// component that must poll cancellation) share the flag by holding
/// their own `Arc<SharedFlag>` and cloning the `Arc`.
///
/// When constructed before `fork(2)`, the mapping is inherited by the
/// child; stores from either side are observed on the other through
/// hardware cache coherency, making the same type usable for both
/// intra-process and cross-process cancellation.
pub struct SharedFlag {
    ptr: NonNull<AtomicBool>,
    len: usize,
}

impl SharedFlag {
    /// Allocate a fresh cancellation flag backed by a
    /// `MAP_SHARED | MAP_ANONYMOUS` page. Fails only if the kernel
    /// refuses the mapping, e.g. out of address space or hitting
    /// `vm.max_map_count`.
    ///
    /// Must be called **before** `fork(2)` if the child is expected to
    /// observe cancellation: a flag created after fork lives on a
    /// page the parent never mapped.
    pub fn new() -> io::Result<Self> {
        // SAFETY: sysconf(_SC_PAGESIZE) has no preconditions and returns
        // a non-negative page size on Linux.
        let page_size = unsafe { libc::sysconf(libc::_SC_PAGESIZE) };
        let len = if page_size > 0 {
            page_size as usize
        } else {
            4096
        };

        // SAFETY: mmap with a null hint, non-zero length, and a valid
        // prot/flags combination. MAP_ANONYMOUS ignores the fd, so -1 is
        // the conventional value.
        let addr = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                len,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_SHARED | libc::MAP_ANONYMOUS,
                -1,
                0,
            )
        };
        if addr == libc::MAP_FAILED {
            return Err(io::Error::last_os_error());
        }

        // The page starts zeroed by the kernel, which is exactly the
        // initial state we want for AtomicBool(false); no explicit
        // initialisation write needed. Page alignment is well above the
        // 1-byte alignment AtomicBool requires.
        let ptr = addr as *mut AtomicBool;
        // SAFETY: mmap succeeded with a non-null return, so ptr is
        // non-null.
        let ptr = unsafe { NonNull::new_unchecked(ptr) };
        Ok(SharedFlag { ptr, len })
    }

    #[inline]
    fn as_atomic(&self) -> &AtomicBool {
        // SAFETY:
        // 1. `ptr` came from a successful mmap and is page-aligned, which
        //    is stricter than AtomicBool's 1-byte alignment.
        // 2. The mmap stays valid until Drop; the returned reference
        //    cannot outlive `self` thanks to lifetime elision.
        // 3. AtomicBool permits mutation through shared references, so
        //    we never form a `&mut` and there is no aliasing conflict
        //    with any other reference the parent or child may hold.
        // 4. Cross-process visibility is guaranteed by the underlying
        //    MAP_SHARED page and the hardware cache-coherency protocol
        //    that the atomic instructions rely on.
        unsafe { self.ptr.as_ref() }
    }

    /// Poll the flag. Returns `true` once any owner (in any process)
    /// has called [`Self::cancel`].
    #[inline]
    pub fn is_cancelled(&self) -> bool {
        self.as_atomic().load(Ordering::Relaxed)
    }

    /// Raise the flag. Idempotent. All current and future
    /// [`Self::is_cancelled`] calls will return `true`.
    pub fn cancel(&self) {
        self.as_atomic().store(true, Ordering::Relaxed);
    }

    /// Clear the flag so future [`Self::is_cancelled`] calls return
    /// `false` again. Meant to be called at the start of a new snapshot
    /// so a stale cancel from a previous run does not immediately abort
    /// it. Must not be called concurrently with a snapshot in progress:
    /// the callers rely on the VMM control loop serialising snapshot
    /// requests to guarantee that.
    pub fn reset(&self) {
        self.as_atomic().store(false, Ordering::Relaxed);
    }

    /// Check the flag and turn a raised flag into a [`MigratableError`]
    /// suitable for propagating out of snapshot code paths.
    #[inline]
    pub fn check(&self) -> Result<(), MigratableError> {
        if self.is_cancelled() {
            Err(MigratableError::MigrateSend(anyhow!("Snapshot cancelled")))
        } else {
            Ok(())
        }
    }
}

impl std::fmt::Debug for SharedFlag {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("SharedFlag")
            .field("cancelled", &self.is_cancelled())
            .finish()
    }
}

// SAFETY: SharedFlag exposes its inner AtomicBool only through shared
// references, and AtomicBool is itself Send + Sync. Passing the wrapper
// across threads (or across a fork) does not create aliasing hazards.
unsafe impl Send for SharedFlag {}
// SAFETY: same rationale as Send; concurrent shared-reference access is
// what AtomicBool is designed for.
unsafe impl Sync for SharedFlag {}

impl Drop for SharedFlag {
    fn drop(&mut self) {
        // SAFETY: `ptr`/`len` came verbatim from the successful mmap in
        // `SharedFlag::new`; the struct owns the mapping exclusively
        // (no Clone impl hands out other pointers to it), so this is
        // the only munmap call for this page.
        unsafe {
            libc::munmap(self.ptr.as_ptr() as *mut libc::c_void, self.len);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Arc;

    #[test]
    fn flag_starts_clear_and_toggles() {
        let f = SharedFlag::new().expect("mmap cancel flag");
        assert!(!f.is_cancelled());
        assert!(f.check().is_ok());
        f.cancel();
        assert!(f.is_cancelled());
        assert!(f.check().is_err());
    }

    #[test]
    fn arc_owners_share_state() {
        let a = Arc::new(SharedFlag::new().expect("mmap cancel flag"));
        let b = Arc::clone(&a);
        assert!(!b.is_cancelled());
        a.cancel();
        assert!(b.is_cancelled());
    }

    /// The point of the shared-page backing: parent and child,
    /// communicating through the same MAP_SHARED page, see each other's
    /// stores. This is what makes fork-based snapshots cancellable.
    #[test]
    fn flag_crosses_fork() {
        let flag = Arc::new(SharedFlag::new().expect("mmap cancel flag"));
        let child_flag = Arc::clone(&flag);
        // SAFETY: fork(2) is async-signal-safe; the child does nothing
        // that could deadlock on a Rust lock.
        let pid = unsafe { libc::fork() };
        assert!(pid >= 0, "fork failed");
        if pid == 0 {
            // Child: wait for the parent to raise the flag, then exit 0.
            // If the parent's store is not observed we hit the timeout
            // and exit 1, which the parent turns into a failed assert.
            let mut spins = 0u64;
            let code = loop {
                if child_flag.is_cancelled() {
                    break 0;
                }
                spins += 1;
                if spins > 100_000_000 {
                    break 1;
                }
                std::hint::spin_loop();
            };
            // SAFETY: _exit is async-signal-safe.
            unsafe { libc::_exit(code) };
        }

        // Parent: give the child a moment to start polling, raise the
        // flag, wait for it to exit.
        std::thread::sleep(std::time::Duration::from_millis(50));
        flag.cancel();

        let mut status: libc::c_int = 0;
        // SAFETY: waitpid with a valid status pointer.
        let ret = unsafe { libc::waitpid(pid, &mut status, 0) };
        assert!(ret > 0, "waitpid failed");
        assert!(libc::WIFEXITED(status), "child did not exit normally");
        assert_eq!(
            libc::WEXITSTATUS(status),
            0,
            "child never observed cancel across fork"
        );
    }
}
