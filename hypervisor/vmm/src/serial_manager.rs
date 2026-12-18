// Copyright © 2021 Intel Corporation
//
// SPDX-License-Identifier: Apache-2.0
//

use crate::device_manager::PtyPair;
use crate::vm_config::ConsoleOutputMode;
#[cfg(target_arch = "aarch64")]
use devices::legacy::Pl011;
#[cfg(target_arch = "x86_64")]
use devices::legacy::Serial;
use libc::EFD_NONBLOCK;
use serial_buffer::SerialBuffer;
use std::fs::{File, OpenOptions};
use std::io::Read;
use std::os::unix::fs::OpenOptionsExt;
use std::os::unix::io::{AsRawFd, FromRawFd, RawFd};
use std::panic::AssertUnwindSafe;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::{io, result, thread};
use thiserror::Error;
use vmm_sys_util::eventfd::EventFd;

#[derive(Debug, Error)]
pub enum Error {
    /// Cannot clone File.
    #[error("Error cloning File: {0}")]
    FileClone(#[source] io::Error),

    /// Cannot create epoll context.
    #[error("Error creating epoll context: {0}")]
    EpollCreate(#[source] io::Error),

    /// Cannot add the shutdown event to the epoll context.
    #[error("Error adding shutdown event to epoll context: {0}")]
    EpollAddKillEvent(#[source] io::Error),

    /// Cannot add the input file to the epoll context.
    #[error("Error adding input file to epoll context: {0}")]
    EpollAddInput(#[source] io::Error),

    /// Cannot wait for events from the epoll context.
    #[error("Error waiting for epoll events: {0}")]
    EpollWait(#[source] io::Error),

    /// Cannot handle the VM input stream.
    #[error("Error handling VM input: {0:?}")]
    ReadInput(#[source] io::Error),

    /// Cannot queue input to the serial device.
    #[error("Error queuing input to the serial device: {0}")]
    QueueInput(#[source] vmm_sys_util::errno::Error),

    /// Cannot flush output on the serial buffer.
    #[error("Error flushing serial device's output buffer: {0}")]
    FlushOutput(#[source] io::Error),

    /// Cannot open the terminal input file descriptor.
    #[error("Error opening input file descriptor: {0}")]
    OpenInput(#[source] io::Error),

    /// Cannot create EventFd.
    #[error("Error creating EventFd: {0}")]
    EventFd(#[source] io::Error),

    /// Cannot spawn SerialManager thread.
    #[error("Error spawning SerialManager thread: {0}")]
    SpawnSerialManager(#[source] io::Error),
}
pub type Result<T> = result::Result<T, Error>;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
#[repr(u64)]
pub enum EpollDispatch {
    File = 0,
    Kill = 1,
    Unknown,
}

impl From<u64> for EpollDispatch {
    fn from(v: u64) -> Self {
        use EpollDispatch::*;
        match v {
            0 => File,
            1 => Kill,
            _ => Unknown,
        }
    }
}

fn tty_input_hung_up(mode: &ConsoleOutputMode, events: u32) -> bool {
    *mode == ConsoleOutputMode::Tty && events & (libc::EPOLLHUP | libc::EPOLLERR) as u32 != 0
}

fn add_input_to_epoll(epoll_fd: i32, input_fd: i32, mode: &ConsoleOutputMode) -> Result<bool> {
    if let Err(e) = epoll::ctl(
        epoll_fd,
        epoll::ControlOptions::EPOLL_CTL_ADD,
        input_fd,
        epoll::Event::new(epoll::Events::EPOLLIN, EpollDispatch::File as u64),
    ) {
        // Some TTY-like descriptors report isatty(3) success but cannot be
        // monitored by epoll. Serial output remains usable without an input
        // manager, so do not fail VM creation for this optional input path.
        if *mode == ConsoleOutputMode::Tty && e.raw_os_error() == Some(libc::EPERM) {
            warn!("TTY input does not support epoll; disabling serial input: {e}");
            return Ok(false);
        }
        return Err(Error::EpollAddInput(e));
    }

    Ok(true)
}

/// Reopen a host TTY input descriptor with an independent non-blocking open
/// file description (`O_NONBLOCK | O_NOCTTY | O_CLOEXEC`) so enabling
/// non-blocking reads cannot affect descriptors sharing the same open file
/// description (such as `stdout`).
///
/// Non-TTY, closed, or non-reopenable terminal descriptors return `Ok(None)`
/// so optional input never aborts VM startup, while unexpected OS errors
/// (such as `EMFILE`/`ENFILE`) remain fatal.
pub(crate) fn open_tty_input_fd(fd: RawFd) -> io::Result<Option<File>> {
    // Fast path for non-TTY/closed descriptors (pipes, sockets, /dev/null,
    // closed fd 0) to avoid unnecessary dup/procfs syscalls on startup.
    // SAFETY: FFI call to isatty; invalid descriptors safely return 0 (EBADF).
    if unsafe { libc::isatty(fd) } != 1 {
        return Ok(None);
    }

    // Duplicate into a private CLOEXEC descriptor first so concurrent
    // close/reuse of `fd` cannot race with opening `/proc/self/fd/<n>`.
    // SAFETY: FFI call to fcntl(F_DUPFD_CLOEXEC); invalid fds return -1 (EBADF).
    let dup_fd = unsafe { libc::fcntl(fd, libc::F_DUPFD_CLOEXEC, 0) };
    if dup_fd == -1 {
        let err = io::Error::last_os_error();
        if err.raw_os_error() == Some(libc::EBADF) {
            return Ok(None);
        }
        return Err(err);
    }
    // SAFETY: `dup_fd` was just allocated by fcntl(F_DUPFD_CLOEXEC) and is
    // owned exclusively here.
    let dup_file = unsafe { File::from_raw_fd(dup_fd) };

    // Validate the privately owned descriptor before touching procfs so a
    // concurrent fd reuse cannot open an unrelated non-TTY file.
    // SAFETY: FFI call with a valid owned descriptor.
    if unsafe { libc::isatty(dup_file.as_raw_fd()) } != 1 {
        return Ok(None);
    }

    // Reopen via our private descriptor with O_NONBLOCK | O_NOCTTY (Rust's
    // OpenOptions sets O_CLOEXEC on Linux) so O_NONBLOCK does not alter the
    // open file description shared with stdout and opening cannot acquire a
    // controlling terminal.
    let file = match OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NONBLOCK | libc::O_NOCTTY)
        .open(format!("/proc/self/fd/{}", dup_file.as_raw_fd()))
    {
        Ok(file) => file,
        Err(e)
            if matches!(
                e.raw_os_error(),
                Some(
                    libc::EACCES
                        | libc::EBADF
                        | libc::EIO
                        | libc::ENODEV
                        | libc::ENOENT
                        | libc::ENXIO
                        | libc::EPERM
                )
            ) =>
        {
            warn!("Cannot reopen TTY input descriptor; disabling optional input: {e}");
            return Ok(None);
        }
        Err(e) => return Err(e),
    };

    // Re-validate the reopened descriptor in case the underlying terminal was
    // revoked or replaced concurrently.
    // SAFETY: FFI call with a valid owned descriptor.
    if unsafe { libc::isatty(file.as_raw_fd()) } != 1 {
        return Ok(None);
    }

    Ok(Some(file))
}

pub struct SerialManager {
    #[cfg(target_arch = "x86_64")]
    serial: Arc<Mutex<Serial>>,
    #[cfg(target_arch = "aarch64")]
    serial: Arc<Mutex<Pl011>>,
    epoll_file: Option<File>,
    in_file: Option<File>,
    kill_evt: EventFd,
    handle: Option<thread::JoinHandle<()>>,
    pty_write_out: Option<Arc<AtomicBool>>,
    mode: ConsoleOutputMode,
}

impl SerialManager {
    pub fn new(
        #[cfg(target_arch = "x86_64")] serial: Arc<Mutex<Serial>>,
        #[cfg(target_arch = "aarch64")] serial: Arc<Mutex<Pl011>>,
        pty_pair: Option<Arc<Mutex<PtyPair>>>,
        mode: ConsoleOutputMode,
    ) -> Result<Option<Self>> {
        let in_file = match mode {
            ConsoleOutputMode::Pty => {
                if let Some(pty_pair) = pty_pair {
                    pty_pair
                        .lock()
                        .unwrap()
                        .main
                        .try_clone()
                        .map_err(Error::FileClone)?
                } else {
                    return Ok(None);
                }
            }
            ConsoleOutputMode::Tty => {
                match open_tty_input_fd(libc::STDIN_FILENO).map_err(Error::OpenInput)? {
                    Some(file) => file,
                    None => return Ok(None),
                }
            }
            _ => return Ok(None),
        };

        Self::from_input_file(serial, in_file, mode)
    }

    fn from_input_file(
        #[cfg(target_arch = "x86_64")] serial: Arc<Mutex<Serial>>,
        #[cfg(target_arch = "aarch64")] serial: Arc<Mutex<Pl011>>,
        in_file: File,
        mode: ConsoleOutputMode,
    ) -> Result<Option<Self>> {
        let epoll_fd = epoll::create(true).map_err(Error::EpollCreate)?;
        // Own the descriptor immediately so every following error path closes it.
        // SAFETY: `epoll_fd` was just created by `epoll::create` and is owned
        // exclusively here.
        let epoll_file = unsafe { File::from_raw_fd(epoll_fd) };
        let kill_evt = EventFd::new(EFD_NONBLOCK).map_err(Error::EventFd)?;

        epoll::ctl(
            epoll_file.as_raw_fd(),
            epoll::ControlOptions::EPOLL_CTL_ADD,
            kill_evt.as_raw_fd(),
            epoll::Event::new(epoll::Events::EPOLLIN, EpollDispatch::Kill as u64),
        )
        .map_err(Error::EpollAddKillEvent)?;

        if !add_input_to_epoll(epoll_file.as_raw_fd(), in_file.as_raw_fd(), &mode)? {
            return Ok(None);
        }

        let mut pty_write_out = None;
        if mode == ConsoleOutputMode::Pty {
            let write_out = Arc::new(AtomicBool::new(false));
            pty_write_out = Some(write_out.clone());
            let writer = in_file.try_clone().map_err(Error::FileClone)?;
            let buffer = SerialBuffer::new(Box::new(writer), write_out);
            serial.as_ref().lock().unwrap().set_out(Box::new(buffer));
        }

        Ok(Some(SerialManager {
            serial,
            epoll_file: Some(epoll_file),
            in_file: Some(in_file),
            kill_evt,
            handle: None,
            pty_write_out,
            mode,
        }))
    }

    // This function should be called when the other end of the PTY is
    // connected. It verifies if this is the first time it's been invoked
    // after the connection happened, and if that's the case it flushes
    // all output from the serial to the PTY. Otherwise, it's a no-op.
    fn trigger_pty_flush(
        #[cfg(target_arch = "x86_64")] serial: &Arc<Mutex<Serial>>,
        #[cfg(target_arch = "aarch64")] serial: &Arc<Mutex<Pl011>>,
        pty_write_out: Option<&Arc<AtomicBool>>,
    ) -> Result<()> {
        if let Some(pty_write_out) = &pty_write_out {
            if pty_write_out.load(Ordering::Acquire) {
                return Ok(());
            }

            pty_write_out.store(true, Ordering::Release);

            serial
                .lock()
                .unwrap()
                .flush_output()
                .map_err(Error::FlushOutput)?;
        }

        Ok(())
    }

    pub fn start_thread(&mut self, exit_evt: EventFd) -> Result<()> {
        // Don't allow this to be run if the handle exists
        if self.handle.is_some() {
            warn!("Tried to start multiple SerialManager threads, ignoring");
            return Ok(());
        }

        // Move `epoll_file` and `in_file` into the worker so both descriptors
        // are released immediately if the worker stops early on TTY hangup.
        let Some((epoll_file, mut in_file)) = self.epoll_file.take().zip(self.in_file.take())
        else {
            warn!("SerialManager descriptors already consumed, ignoring");
            return Ok(());
        };
        let serial = self.serial.clone();
        let pty_write_out = self.pty_write_out.clone();
        let mode = self.mode.clone();

        // In case of PTY, we want to be able to detect a connection on the
        // other end of the PTY. This is done by detecting there's no event
        // triggered on the epoll, which is the reason why we want the
        // epoll_wait() function to return after the timeout expired.
        // In case of TTY, we don't expect to detect such behavior, which is
        // why we can afford to block until an actual event is triggered.
        let timeout = if mode == ConsoleOutputMode::Pty {
            500
        } else {
            -1
        };

        let thread = thread::Builder::new()
            .name("serial-manager".to_string())
            .spawn(move || {
                match std::panic::catch_unwind(AssertUnwindSafe(move || {
                    let epoll_fd = epoll_file.as_raw_fd();
                    // 3 for File, Kill, and Unknown
                    const EPOLL_EVENTS_LEN: usize = 3;

                    let mut events =
                        [epoll::Event::new(epoll::Events::empty(), 0); EPOLL_EVENTS_LEN];

                    loop {
                        let num_events = match epoll::wait(epoll_fd, timeout, &mut events[..]) {
                            Ok(res) => res,
                            Err(e) => {
                                if e.kind() == io::ErrorKind::Interrupted {
                                    // It's well defined from the epoll_wait() syscall
                                    // documentation that the epoll loop can be interrupted
                                    // before any of the requested events occurred or the
                                    // timeout expired. In both those cases, epoll_wait()
                                    // returns an error of type EINTR, but this should not
                                    // be considered as a regular error. Instead it is more
                                    // appropriate to retry, by calling into epoll_wait().
                                    continue;
                                } else {
                                    return Err(Error::EpollWait(e));
                                }
                            }
                        };

                        if num_events == 0 {
                            // This very specific case happens when the serial is connected
                            // to a PTY. We know EPOLLHUP is always present when there's nothing
                            // connected at the other end of the PTY. That's why getting no event
                            // means we can flush the output of the serial through the PTY.
                            Self::trigger_pty_flush(&serial, pty_write_out.as_ref())?;
                            continue;
                        }

                        for event in events.iter().take(num_events) {
                            let dispatch_event: EpollDispatch = event.data.into();
                            match dispatch_event {
                                EpollDispatch::Unknown => {
                                    let event = event.data;
                                    warn!("Unknown serial manager loop event: {}", event);
                                }
                                EpollDispatch::File => {
                                    let mut stop_tty_worker =
                                        tty_input_hung_up(&mode, event.events);

                                    if event.events & libc::EPOLLIN as u32 != 0 {
                                        let mut input = [0u8; 64];
                                        loop {
                                            match in_file.read(&mut input) {
                                                Ok(0) => {
                                                    if mode == ConsoleOutputMode::Tty {
                                                        stop_tty_worker = true;
                                                    }
                                                    break;
                                                }
                                                Ok(count) => {
                                                    // Replace "\n" with "\r" to deal with Windows SAC (#1170)
                                                    if count == 1 && input[0] == 0x0a {
                                                        input[0] = 0x0d;
                                                    }

                                                    serial
                                                        .as_ref()
                                                        .lock()
                                                        .unwrap()
                                                        .queue_input_bytes(&input[..count])
                                                        .map_err(Error::QueueInput)?;

                                                    // Drain remaining buffered bytes on a hanging-up
                                                    // non-blocking host TTY before stopping the worker.
                                                    if !(stop_tty_worker
                                                        && mode == ConsoleOutputMode::Tty)
                                                    {
                                                        break;
                                                    }
                                                }
                                                Err(e)
                                                    if matches!(
                                                        e.kind(),
                                                        io::ErrorKind::WouldBlock
                                                            | io::ErrorKind::Interrupted
                                                    ) =>
                                                {
                                                    break;
                                                }
                                                Err(e) if stop_tty_worker => {
                                                    info!(
                                                        "Stopping serial TTY input worker after hangup read error: {e}"
                                                    );
                                                    break;
                                                }
                                                Err(e) => return Err(Error::ReadInput(e)),
                                            }
                                        }
                                    }
                                    // A host TTY cannot reconnect. Stop this optional
                                    // input worker instead of repeatedly waking on a
                                    // level-triggered HUP/ERR/EOF; serial output is independent.
                                    if stop_tty_worker {
                                        info!(
                                            "Host TTY input hung up or reached EOF; stopping serial input worker"
                                        );
                                        return Ok(());
                                    }
                                    if event.events & libc::EPOLLHUP as u32 != 0 {
                                        if let Some(pty_write_out) = &pty_write_out {
                                            pty_write_out.store(false, Ordering::Release);
                                        }
                                        // It's really important to sleep here as this will prevent
                                        // the current thread from consuming 100% of the CPU cycles
                                        // when waiting for someone to connect to the PTY.
                                        std::thread::sleep(std::time::Duration::from_millis(500));
                                    } else {
                                        // If the EPOLLHUP flag is not up on the associated event, we
                                        // can assume the other end of the PTY is connected and therefore
                                        // we can flush the output of the serial to it.
                                        Self::trigger_pty_flush(&serial, pty_write_out.as_ref())?;
                                    }
                                }
                                EpollDispatch::Kill => {
                                    info!("KILL event received, stopping epoll loop");
                                    return Ok(());
                                }
                            }
                        }
                    }
                })) {
                    Ok(Ok(())) => {}
                    Ok(Err(e)) => {
                        error!("serial-manager loop exited with error: {e}");
                    }
                    Err(_) => {
                        error!("serial-manager thread panicked");
                        exit_evt.write(1).ok();
                    }
                }
            })
            .map_err(Error::SpawnSerialManager)?;
        self.handle = Some(thread);
        Ok(())
    }
}

impl Drop for SerialManager {
    fn drop(&mut self) {
        self.kill_evt.write(1).ok();
        if let Some(handle) = self.handle.take() {
            handle.join().ok();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::{add_input_to_epoll, open_tty_input_fd, tty_input_hung_up, Error, SerialManager};
    use crate::device_manager::create_pty;
    use crate::vm_config::ConsoleOutputMode;
    #[cfg(target_arch = "aarch64")]
    use devices::legacy::Pl011;
    #[cfg(target_arch = "x86_64")]
    use devices::legacy::Serial;
    use libc::EFD_NONBLOCK;
    use std::fs::File;
    use std::io::{self, Write};
    use std::os::fd::{AsRawFd, FromRawFd};
    use std::os::unix::net::UnixStream;
    use std::sync::atomic::Ordering;
    use std::sync::{Arc, Mutex};
    use std::time::{Duration, Instant};
    use vm_device::interrupt::{InterruptIndex, InterruptSourceConfig, InterruptSourceGroup};
    use vm_device::BusDevice;
    use vmm_sys_util::eventfd::EventFd;

    struct NoopInterrupt;

    impl InterruptSourceGroup for NoopInterrupt {
        fn trigger(&self, _index: InterruptIndex) -> io::Result<()> {
            Ok(())
        }

        fn update(
            &self,
            _index: InterruptIndex,
            _config: InterruptSourceConfig,
            _masked: bool,
        ) -> io::Result<()> {
            Ok(())
        }

        fn notifier(&self, _index: InterruptIndex) -> Option<EventFd> {
            None
        }
    }

    #[cfg(target_arch = "x86_64")]
    fn test_serial() -> Arc<Mutex<Serial>> {
        Arc::new(Mutex::new(Serial::new_sink(
            "test-serial".to_string(),
            Arc::new(NoopInterrupt),
        )))
    }

    #[cfg(target_arch = "aarch64")]
    fn test_serial() -> Arc<Mutex<Pl011>> {
        Arc::new(Mutex::new(Pl011::new(
            "test-serial".to_string(),
            Arc::new(NoopInterrupt),
            None,
            Instant::now(),
        )))
    }

    #[cfg(target_arch = "x86_64")]
    fn serial_has_queued_data(serial: &Arc<Mutex<Serial>>) -> bool {
        let mut lsr = [0u8; 1];
        serial.lock().unwrap().read(0, 5, &mut lsr);
        lsr[0] & 0x1 != 0
    }

    #[cfg(target_arch = "aarch64")]
    fn serial_has_queued_data(serial: &Arc<Mutex<Pl011>>) -> bool {
        let mut fr = [0u8; 4];
        serial.lock().unwrap().read(0, 0x18, &mut fr);
        u32::from_le_bytes(fr) & 0x10 == 0
    }

    #[cfg(target_arch = "x86_64")]
    fn read_serial_bytes(serial: &Arc<Mutex<Serial>>) -> Vec<u8> {
        let mut out = Vec::new();
        while serial_has_queued_data(serial) {
            let mut b = [0u8; 1];
            serial.lock().unwrap().read(0, 0, &mut b);
            out.push(b[0]);
        }
        out
    }

    #[cfg(target_arch = "aarch64")]
    fn read_serial_bytes(serial: &Arc<Mutex<Pl011>>) -> Vec<u8> {
        let mut out = Vec::new();
        while serial_has_queued_data(serial) {
            let mut dr = [0u8; 4];
            serial.lock().unwrap().read(0, 0, &mut dr);
            out.push(u32::from_le_bytes(dr) as u8);
        }
        out
    }

    fn nonblocking_pipe() -> (File, File) {
        let mut fds = [-1; 2];
        // SAFETY: `fds` points to a valid 2-element array for `pipe2`.
        let ret = unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC | libc::O_NONBLOCK) };
        assert_eq!(ret, 0);
        // SAFETY: `pipe2` succeeded and returned two newly allocated descriptors
        // owned exclusively here.
        unsafe { (File::from_raw_fd(fds[0]), File::from_raw_fd(fds[1])) }
    }

    #[test]
    fn tty_input_that_cannot_be_polled_is_optional() {
        let epoll_fd = epoll::create(true).unwrap();
        // SAFETY: `epoll_fd` was just created by `epoll::create` and is owned here.
        let epoll_file = unsafe { File::from_raw_fd(epoll_fd) };
        let regular_file = File::open("/dev/null").unwrap();

        assert!(!add_input_to_epoll(
            epoll_file.as_raw_fd(),
            regular_file.as_raw_fd(),
            &ConsoleOutputMode::Tty,
        )
        .unwrap());
    }

    #[test]
    fn pollable_tty_input_is_registered() {
        let epoll_fd = epoll::create(true).unwrap();
        // SAFETY: `epoll_fd` was just created by `epoll::create` and is owned here.
        let epoll_file = unsafe { File::from_raw_fd(epoll_fd) };
        let (read_end, _write_end) = nonblocking_pipe();

        assert!(add_input_to_epoll(
            epoll_file.as_raw_fd(),
            read_end.as_raw_fd(),
            &ConsoleOutputMode::Tty,
        )
        .unwrap());
    }

    #[test]
    fn tty_non_eperm_epoll_error_remains_fatal() {
        let epoll_fd = epoll::create(true).unwrap();
        // SAFETY: `epoll_fd` was just created by `epoll::create` and is owned here.
        let epoll_file = unsafe { File::from_raw_fd(epoll_fd) };

        let error =
            add_input_to_epoll(epoll_file.as_raw_fd(), -1, &ConsoleOutputMode::Tty).unwrap_err();
        assert!(matches!(
            error,
            Error::EpollAddInput(ref e) if e.raw_os_error() == Some(libc::EBADF)
        ));
    }

    #[test]
    fn pty_input_epoll_failure_remains_fatal() {
        let epoll_fd = epoll::create(true).unwrap();
        // SAFETY: `epoll_fd` was just created by `epoll::create` and is owned here.
        let epoll_file = unsafe { File::from_raw_fd(epoll_fd) };
        let regular_file = File::open("/dev/null").unwrap();

        let error = add_input_to_epoll(
            epoll_file.as_raw_fd(),
            regular_file.as_raw_fd(),
            &ConsoleOutputMode::Pty,
        )
        .unwrap_err();
        assert!(matches!(
            error,
            Error::EpollAddInput(ref e) if e.raw_os_error() == Some(libc::EPERM)
        ));
    }

    #[test]
    fn open_tty_input_skips_non_tty_and_closed_fds() {
        let dev_null = File::open("/dev/null").unwrap();
        let (pipe_read, _pipe_write) = nonblocking_pipe();
        let (socket, _peer) = UnixStream::pair().unwrap();

        assert!(open_tty_input_fd(-1).unwrap().is_none());
        assert!(open_tty_input_fd(dev_null.as_raw_fd()).unwrap().is_none());
        assert!(open_tty_input_fd(pipe_read.as_raw_fd()).unwrap().is_none());
        assert!(open_tty_input_fd(socket.as_raw_fd()).unwrap().is_none());
    }

    #[test]
    fn open_tty_input_reopens_pty_nonblocking_without_mutating_original() {
        let (_main, sub, _path) = create_pty().unwrap();
        // SAFETY: FFI call with a valid owned descriptor.
        let original_flags = unsafe { libc::fcntl(sub.as_raw_fd(), libc::F_GETFL) };
        assert!(original_flags >= 0);
        assert_eq!(original_flags & libc::O_NONBLOCK, 0);

        let reopened = open_tty_input_fd(sub.as_raw_fd())
            .unwrap()
            .expect("PTY subordinate should reopen as TTY input");

        // SAFETY: FFI calls with valid owned descriptors.
        let reopened_flags = unsafe { libc::fcntl(reopened.as_raw_fd(), libc::F_GETFL) };
        // SAFETY: FFI call with a valid owned descriptor.
        let reopened_fd_flags = unsafe { libc::fcntl(reopened.as_raw_fd(), libc::F_GETFD) };
        // SAFETY: FFI call with a valid owned descriptor.
        let original_flags_after = unsafe { libc::fcntl(sub.as_raw_fd(), libc::F_GETFL) };

        assert_ne!(reopened_flags & libc::O_NONBLOCK, 0);
        assert_ne!(reopened_fd_flags & libc::FD_CLOEXEC, 0);
        assert_eq!(original_flags_after & libc::O_NONBLOCK, 0);
    }

    #[test]
    fn tty_hangup_or_error_stops_input_worker() {
        assert!(tty_input_hung_up(
            &ConsoleOutputMode::Tty,
            libc::EPOLLHUP as u32
        ));
        assert!(tty_input_hung_up(
            &ConsoleOutputMode::Tty,
            libc::EPOLLERR as u32
        ));
        assert!(!tty_input_hung_up(
            &ConsoleOutputMode::Tty,
            libc::EPOLLIN as u32
        ));
        assert!(!tty_input_hung_up(
            &ConsoleOutputMode::Pty,
            libc::EPOLLHUP as u32
        ));
    }

    #[test]
    fn tty_hangup_drains_input_and_stops_worker() {
        let serial = test_serial();
        let (read_end, mut write_end) = nonblocking_pipe();
        write_end.write_all(b"hello").unwrap();
        drop(write_end);

        let mut manager =
            SerialManager::from_input_file(serial.clone(), read_end, ConsoleOutputMode::Tty)
                .unwrap()
                .unwrap();
        let exit_evt = EventFd::new(EFD_NONBLOCK).unwrap();
        manager.start_thread(exit_evt.try_clone().unwrap()).unwrap();

        // Worker must exit on its own after draining buffered bytes + HUP,
        // without needing kill_evt.
        let handle = manager.handle.take().unwrap();
        handle.join().unwrap();

        assert_eq!(
            exit_evt.read().unwrap_err().kind(),
            io::ErrorKind::WouldBlock
        );
        assert_eq!(read_serial_bytes(&serial), b"hello");
    }

    #[test]
    fn tty_hangup_without_data_stops_worker_without_queuing_empty_input() {
        let serial = test_serial();
        let (read_end, write_end) = nonblocking_pipe();
        drop(write_end);

        let mut manager =
            SerialManager::from_input_file(serial.clone(), read_end, ConsoleOutputMode::Tty)
                .unwrap()
                .unwrap();
        let exit_evt = EventFd::new(EFD_NONBLOCK).unwrap();
        manager.start_thread(exit_evt.try_clone().unwrap()).unwrap();

        let handle = manager.handle.take().unwrap();
        handle.join().unwrap();

        assert_eq!(
            exit_evt.read().unwrap_err().kind(),
            io::ErrorKind::WouldBlock
        );
        assert!(!serial_has_queued_data(&serial));
    }

    #[test]
    fn pty_hangup_keeps_worker_alive_and_clears_write_out() {
        let serial = test_serial();
        let (read_end, write_end) = nonblocking_pipe();
        drop(write_end);

        let mut manager = SerialManager::from_input_file(serial, read_end, ConsoleOutputMode::Pty)
            .unwrap()
            .unwrap();
        let pty_write_out = manager.pty_write_out.clone().unwrap();
        pty_write_out.store(true, Ordering::Release);

        let exit_evt = EventFd::new(EFD_NONBLOCK).unwrap();
        manager.start_thread(exit_evt.try_clone().unwrap()).unwrap();

        let deadline = Instant::now() + Duration::from_secs(2);
        while pty_write_out.load(Ordering::Acquire) && Instant::now() < deadline {
            std::thread::sleep(Duration::from_millis(10));
        }
        assert!(
            !pty_write_out.load(Ordering::Acquire),
            "PTY hangup should clear pty_write_out"
        );
        assert!(
            !manager.handle.as_ref().unwrap().is_finished(),
            "PTY worker must remain alive for reconnection"
        );

        // Drop signals kill_evt and joins the worker cleanly.
        drop(manager);
        assert_eq!(
            exit_evt.read().unwrap_err().kind(),
            io::ErrorKind::WouldBlock
        );
    }
}
