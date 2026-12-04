// Copyright (c) 2019 Ant Financial
//
// SPDX-License-Identifier: Apache-2.0
//

use anyhow::{anyhow, Context, Result};
use nix::mount::MsFlags;
use nix::sched::{setns, unshare, CloneFlags};
use nix::unistd::{getpid, gettid};
use std::ffi::CString;
use std::fmt;
use std::fs;
use std::fs::File;
use std::io;
use std::os::unix::ffi::OsStrExt;
use std::os::unix::io::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::path::{Path, PathBuf};
use tracing::instrument;

use crate::mount::{baremount, FLAGS};
use slog::Logger;

const PERSISTENT_NS_DIR: &str = "/var/run/sandbox-ns";
pub const NSTYPEIPC: &str = "ipc";
pub const NSTYPEUTS: &str = "uts";
pub const NSTYPEPID: &str = "pid";

/// Set the hostname inside an existing persistent UTS namespace.
///
/// After a memory restore, CreateSandbox skips setup_shared_namespaces, so the
/// UTS hostname frozen in the snapshot (often a tpl-* short prefix from
/// template build) would otherwise stick. Call this with the new sandbox short
/// ID so cubecli exec prompts match the instance the user targeted.
pub fn set_hostname_in_utsns(ns_path: &str, hostname: &str) -> Result<()> {
    if hostname.is_empty() {
        return Ok(());
    }
    if ns_path.is_empty() {
        return Err(anyhow!(
            "set_hostname_in_utsns: empty uts ns path for hostname={}",
            hostname
        ));
    }
    let ns_path = ns_path.to_string();
    let hostname = hostname.to_string();
    let handle = std::thread::spawn(move || -> Result<()> {
        let f = File::open(&ns_path).with_context(|| format!("open uts namespace {}", ns_path))?;
        setns(f.as_raw_fd(), CloneFlags::CLONE_NEWUTS)
            .with_context(|| format!("setns uts {}", ns_path))?;
        nix::unistd::sethostname(hostname.as_str())
            .with_context(|| format!("sethostname {}", hostname))?;
        Ok(())
    });
    match handle.join() {
        Ok(result) => result,
        Err(_) => Err(anyhow!("set_hostname_in_utsns thread panicked")),
    }
}

// libc only exports the MOVE_MOUNT_* flags for gnu targets; the agent is
// built against musl.
const MOVE_MOUNT_F_EMPTY_PATH: libc::c_uint = 0x0000_0004;
const MOVE_MOUNT_T_SYMLINKS: libc::c_uint = 0x0000_0010;
const EMPTY_PATH: &[u8] = b"\0";

/// Bind `src` (file or directory) over `dest` inside the mount namespace at
/// `mnt_ns_path`, read-only when `read_only` is set.
///
/// `src` lives in the agent mount namespace and is unreachable by path from
/// the target namespace, so open_tree clones a detached mount here first and
/// move_mount attaches it after setns. The new mount stacks on top of `dest`;
/// `dest` must already exist in the target namespace.
pub fn bind_mount_in_mntns(
    mnt_ns_path: &str,
    src: &Path,
    dest: &str,
    read_only: bool,
) -> Result<()> {
    let src_c = CString::new(src.as_os_str().as_bytes())?;
    let dest_c = CString::new(dest)?;
    let ns = File::open(mnt_ns_path).with_context(|| format!("open mnt ns {}", mnt_ns_path))?;

    // SAFETY: plain syscall; arguments are valid NUL-terminated strings.
    let fd = unsafe {
        libc::syscall(
            libc::SYS_open_tree,
            libc::AT_FDCWD,
            src_c.as_ptr(),
            libc::OPEN_TREE_CLONE | libc::O_CLOEXEC as libc::c_uint,
        )
    };
    if fd < 0 {
        return Err(io::Error::last_os_error()).with_context(|| format!("open_tree {:?}", src));
    }
    // SAFETY: fd was just returned by open_tree and is owned here.
    let tree = unsafe { OwnedFd::from_raw_fd(fd as RawFd) };

    if read_only {
        let attr = libc::mount_attr {
            attr_set: libc::MOUNT_ATTR_RDONLY,
            attr_clr: 0,
            propagation: 0,
            userns_fd: 0,
        };
        // SAFETY: attr outlives the call and its size is passed alongside.
        let ret = unsafe {
            libc::syscall(
                libc::SYS_mount_setattr,
                tree.as_raw_fd(),
                EMPTY_PATH.as_ptr() as *const libc::c_char,
                libc::AT_EMPTY_PATH,
                &attr as *const libc::mount_attr,
                std::mem::size_of::<libc::mount_attr>(),
            )
        };
        if ret < 0 {
            return Err(io::Error::last_os_error())
                .with_context(|| format!("mount_setattr ro {:?}", src));
        }
    }

    // setns(CLONE_NEWNS) needs a thread that does not share fs attributes,
    // so do it on a short-lived thread that exits right after.
    let dest_owned = dest.to_string();
    let handle = std::thread::spawn(move || -> Result<()> {
        unshare(CloneFlags::CLONE_FS).context("unshare CLONE_FS")?;
        setns(ns.as_raw_fd(), CloneFlags::CLONE_NEWNS).context("setns mnt")?;
        // SAFETY: plain syscall; tree is a valid detached mount fd.
        let ret = unsafe {
            libc::syscall(
                libc::SYS_move_mount,
                tree.as_raw_fd(),
                EMPTY_PATH.as_ptr() as *const libc::c_char,
                libc::AT_FDCWD,
                dest_c.as_ptr(),
                // Follow a symlinked dest like `mount --bind` does.
                MOVE_MOUNT_F_EMPTY_PATH | MOVE_MOUNT_T_SYMLINKS,
            )
        };
        if ret < 0 {
            return Err(io::Error::last_os_error())
                .with_context(|| format!("move_mount to {:?}", dest_c));
        }
        Ok(())
    });
    handle
        .join()
        .map_err(|_| anyhow!("bind_mount_in_mntns thread panicked"))?
        .with_context(|| format!("bind {:?} over {} in {}", src, dest_owned, mnt_ns_path))
}

#[instrument]
pub fn get_current_thread_ns_path(ns_type: &str) -> String {
    format!("/proc/{}/task/{}/ns/{}", getpid(), gettid(), ns_type)
}

#[derive(Debug)]
pub struct Namespace {
    logger: Logger,
    pub path: String,
    persistent_ns_dir: String,
    ns_type: NamespaceType,
    //only used for uts namespace
    pub hostname: Option<String>,
}

impl Namespace {
    #[instrument]
    pub fn new(logger: &Logger) -> Self {
        Namespace {
            logger: logger.clone(),
            path: String::from(""),
            persistent_ns_dir: String::from(PERSISTENT_NS_DIR),
            ns_type: NamespaceType::Ipc,
            hostname: None,
        }
    }

    #[instrument]
    pub fn get_ipc(mut self) -> Self {
        self.ns_type = NamespaceType::Ipc;
        self
    }

    #[instrument]
    pub fn get_uts(mut self, hostname: &str) -> Self {
        self.ns_type = NamespaceType::Uts;
        if !hostname.is_empty() {
            self.hostname = Some(String::from(hostname));
        }
        self
    }

    #[instrument]
    pub fn get_pid(mut self) -> Self {
        self.ns_type = NamespaceType::Pid;
        self
    }

    #[allow(dead_code)]
    pub fn set_root_dir(mut self, dir: &str) -> Self {
        self.persistent_ns_dir = dir.to_string();
        self
    }

    // setup creates persistent namespace without switching to it.
    // Note, pid namespaces cannot be persisted.
    #[instrument]
    pub async fn setup(mut self) -> Result<Self> {
        fs::create_dir_all(&self.persistent_ns_dir)?;

        let ns_path = PathBuf::from(&self.persistent_ns_dir);
        let ns_type = self.ns_type;
        if ns_type == NamespaceType::Pid {
            return Err(anyhow!("Cannot persist namespace of PID type"));
        }
        let logger = self.logger.clone();

        let new_ns_path = ns_path.join(&ns_type.get());

        File::create(new_ns_path.as_path())?;

        self.path = new_ns_path.clone().into_os_string().into_string().unwrap();
        let hostname = self.hostname.clone();

        let new_thread = std::thread::spawn(move || {
            if let Err(err) = || -> Result<()> {
                let origin_ns_path = get_current_thread_ns_path(ns_type.get());

                let source = Path::new(&origin_ns_path);
                let destination = new_ns_path.as_path();

                File::open(&source)?;

                // Create a new netns on the current thread.
                let cf = ns_type.get_flags();

                unshare(cf)?;

                if ns_type == NamespaceType::Uts && hostname.is_some() {
                    nix::unistd::sethostname(hostname.unwrap())?;
                }
                // Bind mount the new namespace from the current thread onto the mount point to persist it.

                let mut flags = MsFlags::empty();

                if let Some(x) = FLAGS.get("rbind") {
                    let (clear, f) = *x;
                    if clear {
                        flags &= !f;
                    } else {
                        flags |= f;
                    }
                };

                baremount(source, destination, "none", flags, "", &logger).map_err(|e| {
                    anyhow!(
                        "Failed to mount {:?} to {:?} with err:{:?}",
                        source,
                        destination,
                        e
                    )
                })?;

                Ok(())
            }() {
                return Err(err);
            }

            Ok(())
        });

        new_thread
            .join()
            .map_err(|e| anyhow!("Failed to join thread {:?}!", e))??;

        Ok(self)
    }
}

/// Represents the Namespace type.
#[derive(Clone, Copy, PartialEq)]
enum NamespaceType {
    Ipc,
    Uts,
    Pid,
}

impl NamespaceType {
    /// Get the string representation of the namespace type.
    pub fn get(&self) -> &str {
        match *self {
            Self::Ipc => "ipc",
            Self::Uts => "uts",
            Self::Pid => "pid",
        }
    }

    /// Get the associate flags with the namespace type.
    pub fn get_flags(&self) -> CloneFlags {
        match *self {
            Self::Ipc => CloneFlags::CLONE_NEWIPC,
            Self::Uts => CloneFlags::CLONE_NEWUTS,
            Self::Pid => CloneFlags::CLONE_NEWPID,
        }
    }
}

impl fmt::Debug for NamespaceType {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}", self.get())
    }
}

#[cfg(test)]
mod tests {
    use super::{
        bind_mount_in_mntns, get_current_thread_ns_path, set_hostname_in_utsns, Namespace,
        NamespaceType,
    };
    use crate::{mount::remove_mounts, skip_if_no_cap, skip_if_not_root};
    use capctl::caps::Cap;
    use nix::mount::{mount, MsFlags};
    use nix::sched::{unshare, CloneFlags};
    use std::fs;
    use std::sync::mpsc;
    use std::thread;
    use tempfile::Builder;

    #[tokio::test]
    async fn test_setup_persistent_ns() {
        skip_if_not_root!();
        // Creating and bind-mounting persistent namespaces needs CAP_SYS_ADMIN.
        skip_if_no_cap!(Cap::SYS_ADMIN);
        // Create dummy logger and temp folder.
        let logger = slog::Logger::root(slog::Discard, o!());
        let tmpdir = Builder::new().prefix("ipc").tempdir().unwrap();

        let ns_ipc = Namespace::new(&logger)
            .get_ipc()
            .set_root_dir(tmpdir.path().to_str().unwrap())
            .setup()
            .await;

        assert!(ns_ipc.is_ok());
        assert!(remove_mounts(&[ns_ipc.unwrap().path]).is_ok());

        let logger = slog::Logger::root(slog::Discard, o!());
        let tmpdir = Builder::new().prefix("uts").tempdir().unwrap();

        let ns_uts = Namespace::new(&logger)
            .get_uts("test_hostname")
            .set_root_dir(tmpdir.path().to_str().unwrap())
            .setup()
            .await;

        assert!(ns_uts.is_ok());
        assert!(remove_mounts(&[ns_uts.unwrap().path]).is_ok());

        // Check it cannot persist pid namespaces.
        let logger = slog::Logger::root(slog::Discard, o!());
        let tmpdir = Builder::new().prefix("pid").tempdir().unwrap();

        let ns_pid = Namespace::new(&logger)
            .get_pid()
            .set_root_dir(tmpdir.path().to_str().unwrap())
            .setup()
            .await;

        assert!(ns_pid.is_err());
    }

    #[test]
    fn test_namespace_type() {
        let ipc = NamespaceType::Ipc;
        assert_eq!("ipc", ipc.get());
        assert_eq!(CloneFlags::CLONE_NEWIPC, ipc.get_flags());

        let uts = NamespaceType::Uts;
        assert_eq!("uts", uts.get());
        assert_eq!(CloneFlags::CLONE_NEWUTS, uts.get_flags());

        let pid = NamespaceType::Pid;
        assert_eq!("pid", pid.get());
        assert_eq!(CloneFlags::CLONE_NEWPID, pid.get_flags());
    }

    #[test]
    fn test_new() {
        // Create dummy logger and temp folder.
        let logger = slog::Logger::root(slog::Discard, o!());

        let ns_ipc = Namespace::new(&logger);
        assert_eq!(NamespaceType::Ipc, ns_ipc.ns_type);
    }

    #[test]
    fn test_get_ipc() {
        // Create dummy logger and temp folder.
        let logger = slog::Logger::root(slog::Discard, o!());

        let ns_ipc = Namespace::new(&logger).get_ipc();
        assert_eq!(NamespaceType::Ipc, ns_ipc.ns_type);
    }

    #[test]
    fn set_hostname_in_utsns_empty_path_errors() {
        // Empty shared UTS path with a hostname must fail (restore prompt path).
        assert!(set_hostname_in_utsns("", "host").is_err());
        // Empty hostname remains a no-op.
        assert!(set_hostname_in_utsns("/nonexistent", "").is_ok());
    }

    #[test]
    fn test_get_uts_with_hostname() {
        let hostname = String::from("a.test.com");
        // Create dummy logger and temp folder.
        let logger = slog::Logger::root(slog::Discard, o!());

        let ns_uts = Namespace::new(&logger).get_uts(hostname.as_str());
        assert_eq!(NamespaceType::Uts, ns_uts.ns_type);
        assert!(ns_uts.hostname.is_some());
    }

    #[test]
    fn test_get_uts() {
        let hostname = String::from("");
        // Create dummy logger and temp folder.
        let logger = slog::Logger::root(slog::Discard, o!());

        let ns_uts = Namespace::new(&logger).get_uts(hostname.as_str());
        assert_eq!(NamespaceType::Uts, ns_uts.ns_type);
        assert!(ns_uts.hostname.is_none());
    }

    #[test]
    fn test_get_pid() {
        // Create dummy logger and temp folder.
        let logger = slog::Logger::root(slog::Discard, o!());

        let ns_pid = Namespace::new(&logger).get_pid();
        assert_eq!(NamespaceType::Pid, ns_pid.ns_type);
    }

    #[test]
    fn test_set_root_dir() {
        // Create dummy logger and temp folder.
        let logger = slog::Logger::root(slog::Discard, o!());
        let tmpdir = Builder::new().prefix("pid").tempdir().unwrap();

        let ns_root = Namespace::new(&logger).set_root_dir(tmpdir.path().to_str().unwrap());
        assert_eq!(NamespaceType::Ipc, ns_root.ns_type);
        assert_eq!(ns_root.persistent_ns_dir, tmpdir.path().to_str().unwrap());
    }

    #[test]
    fn test_bind_mount_in_mntns() {
        skip_if_not_root!();
        // unshare(CLONE_NEWNS), mount and setns need CAP_SYS_ADMIN.
        skip_if_no_cap!(Cap::SYS_ADMIN);

        let dir = Builder::new().prefix("bindns").tempdir().unwrap();
        let src = dir.path().join("src");
        let target = dir.path().join("target");
        fs::create_dir_all(&src).unwrap();
        fs::create_dir_all(&target).unwrap();
        fs::write(src.join("hello"), "hotplug").unwrap();

        // A thread in its own mount ns stands in for a running container.
        let (ready_tx, ready_rx) = mpsc::channel();
        let (done_tx, done_rx) = mpsc::channel::<()>();
        let target_c = target.clone();
        let container = thread::spawn(move || {
            unshare(CloneFlags::CLONE_FS | CloneFlags::CLONE_NEWNS).unwrap();
            mount(
                None::<&str>,
                "/",
                None::<&str>,
                MsFlags::MS_REC | MsFlags::MS_PRIVATE,
                None::<&str>,
            )
            .unwrap();
            ready_tx.send(get_current_thread_ns_path("mnt")).unwrap();
            done_rx.recv().unwrap();
            let content = fs::read_to_string(target_c.join("hello")).unwrap();
            let writable = fs::write(target_c.join("x"), "x").is_ok();
            (content, writable)
        });

        let ns_path = ready_rx.recv().unwrap();
        bind_mount_in_mntns(&ns_path, &src, target.to_str().unwrap(), true).unwrap();
        done_tx.send(()).unwrap();

        let (content, writable) = container.join().unwrap();
        assert_eq!(content, "hotplug");
        assert!(!writable, "read-only bind must not be writable");
        // The agent mount ns is untouched.
        assert!(!target.join("hello").exists());

        assert!(bind_mount_in_mntns("/nonexistent/ns", &src, "/data", false).is_err());
    }

    #[test]
    fn test_namespace_type_get() {
        #[derive(Debug)]
        struct TestData<'a> {
            ns_type: NamespaceType,
            str: &'a str,
        }

        let tests = &[
            TestData {
                ns_type: NamespaceType::Ipc,
                str: "ipc",
            },
            TestData {
                ns_type: NamespaceType::Uts,
                str: "uts",
            },
            TestData {
                ns_type: NamespaceType::Pid,
                str: "pid",
            },
        ];

        // Run the tests
        for (i, d) in tests.iter().enumerate() {
            // Create a string containing details of the test
            let msg = format!("test[{}]: {:?}", i, d);
            assert_eq!(d.str, d.ns_type.get(), "{}", msg)
        }
    }

    #[test]
    fn test_namespace_type_get_flags() {
        #[derive(Debug)]
        struct TestData {
            ns_type: NamespaceType,
            ns_flag: CloneFlags,
        }

        let tests = &[
            TestData {
                ns_type: NamespaceType::Ipc,
                ns_flag: CloneFlags::CLONE_NEWIPC,
            },
            TestData {
                ns_type: NamespaceType::Uts,
                ns_flag: CloneFlags::CLONE_NEWUTS,
            },
            TestData {
                ns_type: NamespaceType::Pid,
                ns_flag: CloneFlags::CLONE_NEWPID,
            },
        ];

        // Run the tests
        for (i, d) in tests.iter().enumerate() {
            // Create a string containing details of the test
            let msg = format!("test[{}]: {:?}", i, d);
            assert_eq!(d.ns_flag, d.ns_type.get_flags(), "{}", msg)
        }
    }
}
