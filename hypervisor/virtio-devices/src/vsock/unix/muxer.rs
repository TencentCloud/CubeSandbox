// Copyright 2018 Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0
//

use std::collections::{HashMap, HashSet};
use std::fs::File;
use std::io;
use std::os::unix::io::{AsRawFd, FromRawFd, IntoRawFd, OwnedFd, RawFd};
use std::os::unix::net::{UnixListener, UnixStream};

use sendfd::RecvWithFd;
use serde::{Deserialize, Serialize};
use vm_migration::{MigratableError, Pausable, Snapshot, Snapshottable};

use super::super::csm::ConnState;
use super::super::defs::uapi;
use super::super::device::MUXER_EPOLL_EVENT;
use super::super::packet::VsockPacket;
use super::super::{
    Result as VsockResult, VsockBackend, VsockChannel, VsockEpollListener, VsockError,
};
use super::defs;
use super::muxer_killq::MuxerKillQ;
use super::muxer_rxq::MuxerRxQ;
use super::stream::PassFdLabel;
use super::MuxerConnection;
use super::{Error, Result};
use super::{PassFdStream, VsockBackendStream};
use crate::vsock::packet::VirtioVsockHdr;

enum LocalStreamCommand {
    Connect(u32),
    PassFds(Vec<PassFdRequest>),
}

struct PassFdRequest {
    label: PassFdLabel,
    port: u32,
    fd: RawFd,
}

impl Drop for PassFdRequest {
    fn drop(&mut self) {
        if self.fd >= 0 {
            unsafe {
                libc::close(self.fd);
            }
            self.fd = -1;
        }
    }
}

impl PassFdRequest {
    fn take_fd(&mut self) -> RawFd {
        let fd = self.fd;
        self.fd = -1;
        fd
    }
}

struct LocalPassFd {
    label: PassFdLabel,
    port: u32,
    local_port: u32,
    fd: RawFd,
}

impl Drop for LocalPassFd {
    fn drop(&mut self) {
        if self.fd >= 0 {
            unsafe {
                libc::close(self.fd);
            }
            self.fd = -1;
        }
    }
}

impl LocalPassFd {
    fn take_fd(&mut self) -> RawFd {
        let fd = self.fd;
        self.fd = -1;
        fd
    }
}

/// `VsockMuxer` is the device-facing component of the Unix domain sockets vsock backend. I.e.
/// by implementing the `VsockBackend` trait, it abstracts away the gory details of translating
/// between AF_VSOCK and AF_UNIX, and presents a clean interface to the rest of the vsock
/// device model.
///
/// The vsock muxer has two main roles:
/// 1. Vsock connection multiplexer:
///    It's the muxer's job to create, manage, and terminate `VsockConnection` objects. The
///    muxer also routes packets to their owning connections. It does so via a connection
///    `HashMap`, keyed by what is basically a (host_port, guest_port) tuple.
///    Vsock packet traffic needs to be inspected, in order to detect connection request
///    packets (leading to the creation of a new connection), and connection reset packets
///    (leading to the termination of an existing connection). All other packets, though, must
///    belong to an existing connection and, as such, the muxer simply forwards them.
/// 2. Event dispatcher
///    There are three event categories that the vsock backend is interested it:
///    1. A new host-initiated connection is ready to be accepted from the listening host Unix
///       socket;
///    2. Data is available for reading from a newly-accepted host-initiated connection (i.e.
///       the host is ready to issue a vsock connection request, informing us of the
///       destination port to which it wants to connect);
///    3. Some event was triggered for a connected Unix socket, that belongs to a
///       `VsockConnection`.
///    The muxer gets notified about all of these events, because, as a `VsockEpollListener`
///    implementor, it gets to register a nested epoll FD into the main VMM epolling loop. All
///    other pollable FDs are then registered under this nested epoll FD.
///    To route all these events to their handlers, the muxer uses another `HashMap` object,
///    mapping `RawFd`s to `EpollListener`s.
///

/// A unique identifier of a `MuxerConnection` object. Connections are stored in a hash map,
/// keyed by a `ConnMapKey` object.
///
#[derive(Clone, Copy, Debug, Eq, Hash, PartialEq)]
pub struct ConnMapKey {
    local_port: u32,
    peer_port: u32,
}

/// A muxer RX queue item.
///
#[derive(Clone, Copy, Debug)]
pub enum MuxerRx {
    /// The packet must be fetched from the connection identified by `ConnMapKey`.
    ConnRx(ConnMapKey),
    /// The muxer must produce an RST packet.
    RstPkt { local_port: u32, peer_port: u32 },
}

/// An epoll listener, registered under the muxer's nested epoll FD.
///
enum EpollListener {
    /// The listener is a `MuxerConnection`, identified by `key`, and interested in the events
    /// in `evset`. Since `MuxerConnection` implements `VsockEpollListener`, notifications will
    /// be forwarded to the listener via `VsockEpollListener::notify()`.
    Connection {
        key: ConnMapKey,
        evset: epoll::Events,
    },
    /// A listener interested in new host-initiated connections.
    HostSock,
    /// A listener interested in reading host "connect <port>" commands from a freshly
    /// connected host socket.
    LocalStream(UnixStream),
}

pub struct ConnectionInfo {
    /// timestamp accept host vsock app unix socket
    pub unix_accept_time: std::time::Instant,
    /// timestamp host vsock app send CONNECT
    pub send_connect_time: std::time::Instant,
}

/// The vsock connection multiplexer.
///
pub struct VsockMuxer {
    /// The Vsock Muxer ID
    id: String,
    /// Guest CID.
    cid: u64,
    /// A hash map used to store the active connections.
    conn_map: HashMap<ConnMapKey, MuxerConnection>,
    /// A hash map used to store epoll event listeners / handlers.
    listener_map: HashMap<RawFd, EpollListener>,
    /// The RX queue. Items in this queue are consumed by `VsockMuxer::recv_pkt()`, and
    /// produced
    /// - by `VsockMuxer::send_pkt()` (e.g. RST in response to a connection request packet);
    ///   and
    /// - in response to EPOLLIN events (e.g. data available to be read from an AF_UNIX
    ///   socket).
    rxq: MuxerRxQ,
    /// A queue used for terminating connections that are taking too long to shut down.
    killq: MuxerKillQ,
    /// The Unix socket, through which host-initiated connections are accepted.
    host_sock: UnixListener,
    /// The file system path of the host-side Unix socket. This is used to figure out the path
    /// to Unix sockets listening on specific ports. I.e. "<this path>_<port number>".
    host_sock_path: String,
    /// The nested epoll File, used to register epoll listeners.
    epoll_file: File,
    /// A hash set used to keep track of used host-side (local) ports, in order to assign local
    /// ports to host-initiated connections.
    local_port_set: HashSet<u32>,
    /// The last used host-side port.
    local_port_last: u32,
    /// epoll helper fd
    helper_fd: RawFd,
    epoll_nested: bool,
    /// cube dbg vsock conf
    cube_dbg_conf: Vec<CubeVsockDbgConf>,
    /// vsock host app connection info
    conn_info: HashMap<RawFd, ConnectionInfo>,
}

fn initial_local_port_last() -> u32 {
    (1u32 << 30) - 1
}

#[derive(Serialize, Deserialize)]
pub struct VsockMuxerState {
    local_port_set: HashSet<u32>,
    #[serde(default = "initial_local_port_last")]
    local_port_last: u32,
}

impl VsockChannel for VsockMuxer {
    /// Deliver a vsock packet to the guest vsock driver.
    ///
    /// Returns:
    /// - `Ok(())`: `pkt` has been successfully filled in; or
    /// - `Err(VsockError::NoData)`: there was no available data with which to fill in the
    ///   packet.
    ///
    fn recv_pkt(&mut self, pkt: &mut VsockPacket) -> VsockResult<()> {
        // We'll look for instructions on how to build the RX packet in the RX queue. If the
        // queue is empty, that doesn't necessarily mean we don't have any pending RX, since
        // the queue might be out-of-sync. If that's the case, we'll attempt to sync it first,
        // and then try to pop something out again.
        if self.rxq.is_empty() && !self.rxq.is_synced() {
            self.rxq = MuxerRxQ::from_conn_map(&self.conn_map);
        }

        while let Some(rx) = self.rxq.peek() {
            let res = match rx {
                // We need to build an RST packet, going from `local_port` to `peer_port`.
                MuxerRx::RstPkt {
                    local_port,
                    peer_port,
                } => {
                    pkt.set_op(uapi::VSOCK_OP_RST)
                        .set_src_cid(uapi::VSOCK_HOST_CID)
                        .set_dst_cid(self.cid)
                        .set_src_port(local_port)
                        .set_dst_port(peer_port)
                        .set_len(0)
                        .set_type(uapi::VSOCK_TYPE_STREAM)
                        .set_flags(0)
                        .set_buf_alloc(0)
                        .set_fwd_cnt(0);
                    self.rxq.pop().unwrap();
                    return Ok(());
                }

                // We'll defer building the packet to this connection, since it has something
                // to say.
                MuxerRx::ConnRx(key) => {
                    let mut conn_res = Err(VsockError::NoData);
                    let mut do_pop = true;
                    self.apply_conn_mutation(key, |conn| {
                        conn_res = conn.recv_pkt(pkt);
                        do_pop = !conn.has_pending_rx();
                    });
                    if do_pop {
                        self.rxq.pop().unwrap();
                    }
                    conn_res
                }
            };

            if res.is_ok() {
                // Inspect traffic, looking for RST packets, since that means we have to
                // terminate and remove this connection from the active connection pool.
                //
                if pkt.op() == uapi::VSOCK_OP_RST {
                    self.remove_connection(ConnMapKey {
                        local_port: pkt.src_port(),
                        peer_port: pkt.dst_port(),
                    });
                }

                debug!(
                    "vsock muxer: RX pkt: {:?}",
                    VirtioVsockHdr::from_slice(pkt.hdr())
                );
                return Ok(());
            }
        }

        Err(VsockError::NoData)
    }

    /// Deliver a guest-generated packet to its destination in the vsock backend.
    ///
    /// This absorbs unexpected packets, handles RSTs (by dropping connections), and forwards
    /// all the rest to their owning `MuxerConnection`.
    ///
    /// Returns:
    /// always `Ok(())` - the packet has been consumed, and its virtio TX buffers can be
    /// returned to the guest vsock driver.
    ///
    fn send_pkt(&mut self, pkt: &VsockPacket) -> VsockResult<()> {
        let conn_key = ConnMapKey {
            local_port: pkt.dst_port(),
            peer_port: pkt.src_port(),
        };

        debug!(
            "vsock: muxer.send[rxq.len={}]: {:?}",
            self.rxq.len(),
            VirtioVsockHdr::from_slice(pkt.hdr())
        );

        // If this packet has an unsupported type (!=stream), we must send back an RST.
        //
        if pkt.type_() != uapi::VSOCK_TYPE_STREAM {
            self.enq_rst(pkt.dst_port(), pkt.src_port());
            return Ok(());
        }

        // We don't know how to handle packets addressed to other CIDs. We only handle the host
        // part of the guest - host communication here.
        if pkt.dst_cid() != uapi::VSOCK_HOST_CID {
            info!(
                "vsock: dropping guest packet for unknown CID: {:?}",
                VirtioVsockHdr::from_slice(pkt.hdr())
            );
            return Ok(());
        }

        if !self.conn_map.contains_key(&conn_key) {
            // This packet can't be routed to any active connection (based on its src and dst
            // ports).  The only orphan / unroutable packets we know how to handle are
            // connection requests.
            if pkt.op() == uapi::VSOCK_OP_REQUEST {
                // Oh, this is a connection request!
                self.handle_peer_request_pkt(pkt);
            } else {
                // Send back an RST, to let the drive know we weren't expecting this packet.
                self.enq_rst(pkt.dst_port(), pkt.src_port());
            }
            return Ok(());
        }

        // Right, we know where to send this packet, then (to `conn_key`).
        // However, if this is an RST, we have to forcefully terminate the connection, so
        // there's no point in forwarding it the packet.
        if pkt.op() == uapi::VSOCK_OP_RST {
            self.remove_connection(conn_key);
            return Ok(());
        }

        // Alright, everything looks in order - forward this packet to its owning connection.
        let mut res: VsockResult<()> = Ok(());
        self.apply_conn_mutation(conn_key, |conn| {
            res = conn.send_pkt(pkt);
        });

        res
    }

    /// Check if the muxer has any pending RX data, with which to fill a guest-provided RX
    /// buffer.
    ///
    fn has_pending_rx(&self) -> bool {
        !self.rxq.is_empty() || !self.rxq.is_synced()
    }
}

impl VsockEpollListener for VsockMuxer {
    /// Get the FD to be registered for polling upstream (in the main VMM epoll loop, in this
    /// case).
    ///
    /// This will be the muxer's nested epoll FD.
    ///
    fn get_polled_fd(&self) -> RawFd {
        self.epoll_file.as_raw_fd()
    }

    fn muxer_epoll_nested(&self) -> bool {
        self.epoll_nested
    }

    /// Get the epoll events to be polled upstream.
    ///
    /// Since the polled FD is a nested epoll FD, we're only interested in EPOLLIN events (i.e.
    /// some event occurred on one of the FDs registered under our epoll FD).
    ///
    fn get_polled_evset(&self) -> epoll::Events {
        epoll::Events::EPOLLIN
    }

    /// Notify the muxer about a pending event having occurred under its nested epoll FD.
    ///
    fn notify(&mut self, _: epoll::Events) {
        debug!("vsock: muxer received kick");

        let mut epoll_events = vec![epoll::Event::new(epoll::Events::empty(), 0); 32];
        'epoll: loop {
            match epoll::wait(self.epoll_file.as_raw_fd(), 0, epoll_events.as_mut_slice()) {
                Ok(ev_cnt) => {
                    for evt in epoll_events.iter().take(ev_cnt) {
                        self.handle_event(
                            evt.data as RawFd,
                            // It's ok to unwrap here, since the `evt.events` is filled
                            // in by `epoll::wait()`, and therefore contains only valid epoll
                            // flags.
                            epoll::Events::from_bits(evt.events).unwrap(),
                        );
                    }
                }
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
                    }
                    warn!("vsock: failed to consume muxer epoll event: {}", e);
                }
            }
            break 'epoll;
        }
    }
    fn set_epoll_helper_fd(&mut self, epfd: RawFd) {
        self.helper_fd = epfd;
    }

    fn add_host_sock(&mut self) {
        self.add_host_sock_to_listener();
    }

    fn dispatch_muxer_event(&mut self, fd: RawFd, event_set: epoll::Events) {
        self.handle_host_sock_event(fd, event_set);
    }
}

impl Pausable for VsockMuxer {}

impl Snapshottable for VsockMuxer {
    fn id(&self) -> String {
        self.id.clone()
    }
    fn snapshot(&mut self) -> std::result::Result<Snapshot, MigratableError> {
        Snapshot::new_from_state(&self.id, &self.state())
    }
}

impl VsockBackend for VsockMuxer {
    fn connections(&self) -> Vec<(u32, u32)> {
        self.conn_map
            .keys()
            .map(|k| (k.local_port, k.peer_port))
            .collect()
    }

    fn queue_rst_for_connections(&mut self, conns: Vec<(u32, u32)>) {
        for (local_port, peer_port) in conns {
            self.rxq.push(MuxerRx::RstPkt {
                local_port,
                peer_port,
            });
        }
    }
}

#[derive(Debug, Default, Deserialize, Serialize)]
pub struct CubeVsockDbgConf {
    #[serde(default)]
    pub file: String,
    #[serde(default)]
    pub port: u32,
}

pub fn cube_get_vsock_dbg_conf() -> Vec<CubeVsockDbgConf> {
    let file = "/etc/cube-hypervisor/vsock_conf.json";
    if let Ok(_) = std::fs::metadata(&file) {
        debug!("vsock dbg json_path {:?}", file);
        if let Ok(conf) = serde_json::from_str(&std::fs::read_to_string(file).unwrap()) {
            return conf;
        } else {
            Vec::new()
        }
    } else {
        debug!("vsock no dbg conf file");
        Vec::new()
    }
}

impl VsockMuxer {
    fn close_fds_safely(fds: &mut [RawFd], count: usize) {
        for fd in fds.iter_mut().take(count) {
            if *fd >= 0 {
                unsafe {
                    libc::close(*fd);
                }
                *fd = -1;
            }
        }
    }

    fn validate_passfd(recv_fd: RawFd) -> bool {
        if unsafe { libc::fcntl(recv_fd, libc::F_GETFD) } < 0 {
            info!("vsock: passfd invalid fd: {}", recv_fd);
            return false;
        }

        let mut stat: libc::stat = unsafe { std::mem::zeroed() };
        if unsafe { libc::fstat(recv_fd, &mut stat) } < 0 {
            info!(
                "vsock: passfd fstat failed: fd={}, error={:?}",
                recv_fd,
                io::Error::last_os_error()
            );
            return false;
        }

        match stat.st_mode & libc::S_IFMT {
            libc::S_IFIFO | libc::S_IFSOCK => true,
            file_type => {
                info!(
                    "vsock: passfd unsupported fd type: fd={}, file_type={:#o}",
                    recv_fd, file_type
                );
                false
            }
        }
    }

    fn set_passfd_nonblocking(recv_fd: RawFd) -> bool {
        let flags = unsafe { libc::fcntl(recv_fd, libc::F_GETFL) };
        if flags < 0 {
            info!(
                "vsock: passfd F_GETFL failed: fd={}, error={:?}",
                recv_fd,
                io::Error::last_os_error()
            );
            return false;
        }

        if unsafe { libc::fcntl(recv_fd, libc::F_SETFL, flags | libc::O_NONBLOCK) } < 0 {
            info!(
                "vsock: passfd F_SETFL O_NONBLOCK failed: fd={}, error={:?}",
                recv_fd,
                io::Error::last_os_error()
            );
            return false;
        }
        true
    }

    fn validate_local_peer(stream: &UnixStream) -> io::Result<()> {
        let mut cred: libc::ucred = unsafe { std::mem::zeroed() };
        let mut len = std::mem::size_of::<libc::ucred>() as libc::socklen_t;
        let ret = unsafe {
            libc::getsockopt(
                stream.as_raw_fd(),
                libc::SOL_SOCKET,
                libc::SO_PEERCRED,
                &mut cred as *mut _ as *mut libc::c_void,
                &mut len,
            )
        };
        if ret < 0 {
            return Err(io::Error::last_os_error());
        }

        let expected_uid = unsafe { libc::geteuid() };
        if cred.uid != expected_uid {
            return Err(io::Error::new(
                io::ErrorKind::PermissionDenied,
                format!(
                    "unexpected peer uid {}, expected {}",
                    cred.uid, expected_uid
                ),
            ));
        }

        Ok(())
    }

    fn add_local_connect_connection(&mut self, stream: UnixStream, peer_port: u32) {
        let local_port = self.allocate_local_port();
        info!(
            "vsock: local-init connection: local_port={}, peer_port={}",
            local_port, peer_port
        );
        let backend = VsockBackendStream::Unix(stream);
        if let Err(err) = self.add_connection(
            ConnMapKey {
                local_port,
                peer_port,
            },
            MuxerConnection::new_local_init(
                backend,
                uapi::VSOCK_HOST_CID,
                self.cid,
                local_port,
                peer_port,
            ),
        ) {
            info!("vsock: error adding local-init connection: {:?}", err);
            self.free_local_port(local_port);
        }
    }

    fn prepare_local_passfds(
        &mut self,
        requests: &mut [PassFdRequest],
    ) -> Option<Vec<LocalPassFd>> {
        // A passfd command is one batch: the shim waits for one response per
        // requested label. Do not establish valid siblings when any received
        // fd is unusable, otherwise those connections have no ports in the
        // eventual RPC and remain unclaimed in the guest.
        if requests.iter().any(|req| !Self::validate_passfd(req.fd)) {
            return None;
        }
        if requests
            .iter()
            .any(|req| !Self::set_passfd_nonblocking(req.fd))
        {
            return None;
        }

        let mut passfds = Vec::with_capacity(requests.len());
        for req in requests.iter_mut() {
            passfds.push(LocalPassFd {
                label: req.label.clone(),
                port: req.port,
                local_port: self.allocate_local_port(),
                fd: req.take_fd(),
            });
        }
        Some(passfds)
    }

    fn add_local_passfd_connections(&mut self, stream: &UnixStream, mut passfds: Vec<LocalPassFd>) {
        for passfd in passfds.iter_mut() {
            info!(
                "vsock: local-init passfd connection: label={}, local_port={}, peer_port={}",
                passfd.label, passfd.local_port, passfd.port
            );
            let control = match stream.try_clone() {
                Ok(control) => control,
                Err(err) => {
                    info!("vsock: error cloning passfd control stream: {:?}", err);
                    self.free_local_port(passfd.local_port);
                    continue;
                }
            };
            let file = unsafe { std::fs::File::from_raw_fd(passfd.take_fd()) };
            let backend =
                VsockBackendStream::PassFd(PassFdStream::new(file, control, passfd.label.clone()));
            if let Err(err) = self.add_connection(
                ConnMapKey {
                    local_port: passfd.local_port,
                    peer_port: passfd.port,
                },
                MuxerConnection::new_local_init(
                    backend,
                    uapi::VSOCK_HOST_CID,
                    self.cid,
                    passfd.local_port,
                    passfd.port,
                ),
            ) {
                info!(
                    "vsock: error adding local-init passfd connection: {:?}",
                    err
                );
                self.free_local_port(passfd.local_port);
            }
        }
    }

    /// Muxer constructor.
    ///
    pub fn new(
        id: String,
        cid: u64,
        host_sock_path: String,
        epoll_nested: bool,
        state: Option<VsockMuxerState>,
    ) -> Result<Self> {
        // Restore both the set of active ports and the allocation cursor. Persisting the cursor
        // prevents a restored muxer from immediately reusing a recently freed pre-snapshot port.
        let (local_port_set, local_port_last) = if let Some(state) = state {
            (state.local_port_set, state.local_port_last)
        } else {
            (
                HashSet::with_capacity(defs::MAX_CONNECTIONS),
                initial_local_port_last(),
            )
        };

        // Create the nested epoll FD. This FD will be added to the VMM `EpollContext`, at
        // device activation time.
        let epoll_fd = epoll::create(true).map_err(Error::EpollFdCreate)?;
        // Use 'File' to enforce closing on 'epoll_fd'
        let epoll_file = unsafe { File::from_raw_fd(epoll_fd) };

        // Open/bind/listen on the host Unix socket, so we can accept host-initiated
        // connections.
        let host_sock = UnixListener::bind(&host_sock_path)
            .and_then(|sock| sock.set_nonblocking(true).map(|_| sock))
            .map_err(Error::UnixBind)?;
        let cube_dbg_conf = cube_get_vsock_dbg_conf();
        debug!("vsock: cube dbg conf {:?}", cube_dbg_conf);

        let mut muxer = Self {
            id,
            cid,
            host_sock,
            host_sock_path,
            epoll_file,
            rxq: MuxerRxQ::new(),
            conn_map: HashMap::with_capacity(defs::MAX_CONNECTIONS),
            listener_map: HashMap::with_capacity(defs::MAX_CONNECTIONS + 1),
            killq: MuxerKillQ::new(),
            local_port_last,
            local_port_set,
            helper_fd: epoll_fd,
            epoll_nested,
            cube_dbg_conf,
            conn_info: HashMap::with_capacity(defs::MAX_CONNECTIONS),
        };

        if epoll_nested {
            muxer.add_listener(muxer.host_sock.as_raw_fd(), EpollListener::HostSock)?;
        }
        Ok(muxer)
    }

    fn add_host_sock_to_listener(&mut self) {
        let _ = self.add_listener(self.host_sock.as_raw_fd(), EpollListener::HostSock);
    }

    fn is_cube_vsock_dbg_port(&self, port: u32) -> Option<String> {
        for conf in self.cube_dbg_conf.iter() {
            if port == conf.port {
                return Some(conf.file.clone());
            }
        }
        None
    }

    fn dispatch_event(
        &mut self,
        fd: RawFd,
        event_set: epoll::Events,
        record_conn_info: bool,
        log_label: &str,
    ) {
        debug!(
            "vsock: muxer processing {} event: fd={}, event_set={:?}",
            log_label, fd, event_set
        );

        match self.listener_map.get_mut(&fd) {
            // This event needs to be forwarded to a `MuxerConnection` that is listening for
            // it.
            //
            Some(EpollListener::Connection { key, evset: _ }) => {
                let key_copy = *key;
                // The handling of this event will most probably mutate the state of the
                // receiving connection. We'll need to check for new pending RX, event set
                // mutation, and all that, so we're wrapping the event delivery inside those
                // checks.
                self.apply_conn_mutation(key_copy, |conn| {
                    conn.notify(event_set);
                });
            }

            // A new host-initiated connection is ready to be accepted.
            //
            Some(EpollListener::HostSock) => {
                if self.conn_map.len() == defs::MAX_CONNECTIONS {
                    // If we're already maxed-out on connections, we'll just accept and
                    // immediately discard this potentially new one.
                    warn!("vsock: connection limit reached; refusing new host connection");
                    self.host_sock.accept().map(|_| 0).unwrap_or(0);
                    return;
                }

                let tm = std::time::Instant::now();
                let conn_info = ConnectionInfo {
                    unix_accept_time: tm,
                    send_connect_time: tm,
                };

                self.host_sock
                    .accept()
                    .map_err(Error::UnixAccept)
                    .and_then(|(stream, _)| {
                        Self::validate_local_peer(&stream).map_err(Error::UnixAccept)?;
                        Ok(stream)
                    })
                    .and_then(|stream| {
                        stream
                            .set_nonblocking(true)
                            .map(|_| stream)
                            .map_err(Error::UnixAccept)
                    })
                    .and_then(|stream| {
                        // Before forwarding this connection to a listening AF_VSOCK socket on
                        // the guest side, we need to know the destination port. We'll read
                        // that port from a "connect" command received on this socket, so the
                        // next step is to ask to be notified the moment we can read from it.
                        if record_conn_info {
                            self.conn_info.insert(stream.as_raw_fd(), conn_info);
                            debug!("vsock unix accept {:?}", tm);
                        }
                        self.add_listener(stream.as_raw_fd(), EpollListener::LocalStream(stream))
                    })
                    .unwrap_or_else(|err| {
                        warn!("vsock: unable to accept local connection: {:?}", err);
                    });
            }

            // Data is ready to be read from a host-initiated connection. That would be the
            // "connect" command that we're expecting.
            Some(EpollListener::LocalStream(_)) => {
                if let Some(EpollListener::LocalStream(mut stream)) = self.remove_listener(fd) {
                    match Self::read_local_stream_port(self, &mut stream) {
                        Ok(LocalStreamCommand::Connect(peer_port)) => {
                            self.add_local_connect_connection(stream, peer_port);
                        }
                        Ok(LocalStreamCommand::PassFds(mut requests)) => {
                            if let Some(passfds) = self.prepare_local_passfds(&mut requests) {
                                self.add_local_passfd_connections(&stream, passfds);
                            } else {
                                info!("vsock: rejecting invalid passfd batch");
                            }
                        }
                        Err(err) => {
                            info!("vsock: error adding local-init connection: {:?}", err);
                        }
                    }
                }
            }

            _ => {
                info!(
                    "vsock: unexpected event: fd={:?}, event_set={:?}",
                    fd, event_set
                );
            }
        }
    }

    /// Handle host sock event.
    fn handle_host_sock_event(&mut self, fd: RawFd, event_set: epoll::Events) {
        self.dispatch_event(fd, event_set, true, "host sock");
    }

    /// Handle/dispatch an epoll event to its listener.
    ///
    fn handle_event(&mut self, fd: RawFd, event_set: epoll::Events) {
        self.dispatch_event(fd, event_set, false, "nested");
    }

    /// Parse a host "connect" or "passfd" command, and extract the destination vsock port.
    ///
    fn read_local_stream_port(&mut self, stream: &mut UnixStream) -> Result<LocalStreamCommand> {
        let mut buf = [0u8; 96];
        let mut fds = [-1; 3];

        // Locate the command terminator without consuming the stream. CONNECT
        // clients may write their first payload in the same send, so the real
        // read must stop exactly at the newline and leave that payload queued.
        let peek_len = unsafe {
            libc::recv(
                stream.as_raw_fd(),
                buf.as_mut_ptr() as *mut libc::c_void,
                buf.len(),
                libc::MSG_PEEK,
            )
        };
        if peek_len == 0 {
            return Err(Error::InvalidPortRequest);
        }
        if peek_len < 0 {
            return Err(Error::UnixRead(io::Error::last_os_error()));
        }
        let peek_len = peek_len as usize;
        let cmd_len = buf[..peek_len]
            .iter()
            .position(|byte| *byte == b'\n')
            .map(|pos| pos + 1)
            .ok_or(Error::InvalidPortRequest)?;

        // Consume the complete command with recvmsg so PASSFD receives the
        // SCM_RIGHTS control message attached to the stream data.
        let (data_len, fd_len) = stream
            .recv_with_fd(&mut buf[..cmd_len], &mut fds)
            .map_err(Error::UnixRead)?;

        if data_len != cmd_len {
            Self::close_fds_safely(&mut fds, fd_len);
            return Err(Error::InvalidPortRequest);
        }
        // recvmsg transferred ownership of every SCM_RIGHTS descriptor to us.
        // Guard them before parsing so all malformed-command paths close them.
        let mut received_fds = fds
            .iter_mut()
            .take(fd_len)
            .map(|fd| {
                let owned = unsafe { OwnedFd::from_raw_fd(*fd) };
                *fd = -1;
                Some(owned)
            })
            .collect::<Vec<_>>();

        let mut word_iter = std::str::from_utf8(&buf[..data_len])
            .map_err(Error::ConvertFromUtf8)?
            .split_whitespace();

        let cmd = word_iter.next().ok_or(Error::InvalidPortRequest)?;
        let port_str = word_iter.next().ok_or(Error::InvalidPortRequest)?;
        let port = port_str.parse::<u32>().map_err(Error::ParseInteger)?;

        if cmd.to_lowercase() == "connect" {
            if let Some(conn_info) = self.conn_info.get_mut(&stream.as_raw_fd()) {
                conn_info.send_connect_time = std::time::Instant::now();
            }
            Ok(LocalStreamCommand::Connect(port))
        } else if cmd.to_lowercase() == "passfd" {
            let labels = word_iter.collect::<Vec<_>>();
            // Keep the original single-stream command compatible. Batched
            // passfd requests must label every fd so responses can be matched.
            let labels = if labels.is_empty() && fd_len == 1 {
                vec!["stream"]
            } else {
                labels
            };
            if fd_len != labels.len() || labels.len() > fds.len() {
                return Err(Error::InvalidPortRequest);
            }
            let mut requests = Vec::with_capacity(labels.len());
            for (idx, label) in labels.into_iter().enumerate() {
                requests.push(PassFdRequest {
                    label: PassFdLabel::from(label),
                    port,
                    fd: received_fds[idx].take().unwrap().into_raw_fd(),
                });
            }
            Ok(LocalStreamCommand::PassFds(requests))
        } else {
            Err(Error::InvalidPortRequest)
        }
    }

    /// Add a new connection to the active connection pool.
    ///
    fn add_connection(&mut self, key: ConnMapKey, conn: MuxerConnection) -> Result<()> {
        // We might need to make room for this new connection, so let's sweep the kill queue
        // first.  It's fine to do this here because:
        // - unless the kill queue is out of sync, this is a pretty inexpensive operation; and
        // - we are under no pressure to respect any accurate timing for connection
        //   termination.
        self.sweep_killq();

        if self.conn_map.len() >= defs::MAX_CONNECTIONS {
            info!(
                "vsock: muxer connection limit reached ({})",
                defs::MAX_CONNECTIONS
            );
            return Err(Error::TooManyConnections);
        }

        self.add_listener(
            conn.get_polled_fd(),
            EpollListener::Connection {
                key,
                evset: conn.get_polled_evset(),
            },
        )
        .map(|_| {
            if conn.has_pending_rx() {
                // We can safely ignore any error in adding a connection RX indication. Worst
                // case scenario, the RX queue will get desynchronized, but we'll handle that
                // the next time we need to yield an RX packet.
                self.rxq.push(MuxerRx::ConnRx(key));
            }
            self.conn_map.insert(key, conn);
        })
    }

    /// Remove a connection from the active connection poll.
    ///
    fn remove_connection(&mut self, key: ConnMapKey) {
        let tm1 = std::time::Instant::now();
        let mut fd = -1;
        if let Some(conn) = self.conn_map.remove(&key) {
            fd = conn.get_polled_fd();
            self.remove_listener(conn.get_polled_fd());
        }
        self.free_local_port(key.local_port);

        if let Some(conn_info) = self.conn_info.remove(&fd) {
            let unix_accept_time = conn_info.unix_accept_time;
            let send_connect_time = conn_info.send_connect_time;
            let tm2 = std::time::Instant::now();
            let unix_accept_cost = send_connect_time
                .duration_since(unix_accept_time)
                .as_micros();
            let rst_cost = tm1.duration_since(send_connect_time).as_micros();
            let free_cost = tm2.duration_since(tm1).as_micros();
            if (unix_accept_cost + rst_cost + free_cost) > 20_000 {
                info!(
                    "vsock remove connection unix accept cost {} us, rst {} us, free_cost {} us",
                    unix_accept_cost, rst_cost, free_cost
                );
            }
        }
    }

    /// Schedule a connection for immediate termination.
    /// I.e. as soon as we can also let our peer know we're dropping the connection, by sending
    /// it an RST packet.
    ///
    fn kill_connection(&mut self, key: ConnMapKey) {
        let mut had_rx = false;
        self.conn_map.entry(key).and_modify(|conn| {
            had_rx = conn.has_pending_rx();
            conn.kill();
        });
        // This connection will now have an RST packet to yield, so we need to add it to the RX
        // queue.  However, there's no point in doing that if it was already in the queue.
        if !had_rx {
            // We can safely ignore any error in adding a connection RX indication. Worst case
            // scenario, the RX queue will get desynchronized, but we'll handle that the next
            // time we need to yield an RX packet.
            self.rxq.push(MuxerRx::ConnRx(key));
        }
    }

    /// Register a new epoll listener under the muxer's nested epoll FD.
    ///
    fn add_listener(&mut self, fd: RawFd, listener: EpollListener) -> Result<()> {
        let evset = match listener {
            EpollListener::Connection { evset, .. } => evset,
            EpollListener::LocalStream(_) => epoll::Events::EPOLLIN,
            EpollListener::HostSock => epoll::Events::EPOLLIN,
        };

        let mut epfd = self.epoll_file.as_raw_fd();
        let mut event_data = fd as u64;
        if !self.epoll_nested {
            epfd = self.helper_fd;
            event_data = ((fd as u64) << 32) | (MUXER_EPOLL_EVENT as u64);
        }

        debug!(
            "vsock epoll_nested {} epoll add fd {} data {}",
            self.epoll_nested, fd, event_data
        );
        epoll::ctl(
            // self.epoll_file.as_raw_fd(),
            epfd,
            epoll::ControlOptions::EPOLL_CTL_ADD,
            fd,
            // epoll::Event::new(evset, fd as u64),
            epoll::Event::new(evset, event_data),
        )
        .map(|_| {
            debug!("vsock epoll added");
            self.listener_map.insert(fd, listener);
        })
        .map_err(Error::EpollAdd)?;

        Ok(())
    }

    /// Remove (and return) a previously registered epoll listener.
    ///
    fn remove_listener(&mut self, fd: RawFd) -> Option<EpollListener> {
        let maybe_listener = self.listener_map.remove(&fd);

        let mut epfd = self.epoll_file.as_raw_fd();
        if !self.epoll_nested {
            epfd = self.helper_fd;
        }

        if maybe_listener.is_some() {
            epoll::ctl(
                epfd,
                epoll::ControlOptions::EPOLL_CTL_DEL,
                fd,
                epoll::Event::new(epoll::Events::empty(), 0),
            )
            .unwrap_or_else(|err| {
                warn!(
                    "vosck muxer: error removing epoll listener for fd {:?}: {:?}",
                    fd, err
                );
            });
        }

        maybe_listener
    }

    /// Allocate a host-side port to be assigned to a new host-initiated connection.
    ///
    ///
    fn allocate_local_port(&mut self) -> u32 {
        // TODO: this doesn't seem very space-efficient.
        // Maybe rewrite this to limit port range and use a bitmap?
        //

        loop {
            self.local_port_last = (self.local_port_last + 1) & !(1 << 31) | (1 << 30);
            if self.local_port_set.insert(self.local_port_last) {
                break;
            }
        }
        self.local_port_last
    }

    /// Mark a previously used host-side port as free.
    ///
    fn free_local_port(&mut self, port: u32) {
        self.local_port_set.remove(&port);
    }

    /// Connect to the Unix socket at `path` without blocking; a full accept backlog
    /// fails with `EAGAIN`.
    fn connect_nonblocking(path: &str) -> io::Result<UnixStream> {
        // SAFETY: constant arguments; the return value is checked.
        let fd = unsafe {
            libc::socket(
                libc::AF_UNIX,
                libc::SOCK_STREAM | libc::SOCK_NONBLOCK | libc::SOCK_CLOEXEC,
                0,
            )
        };
        if fd < 0 {
            return Err(io::Error::last_os_error());
        }
        // SAFETY: `fd` is valid and not owned by anything else.
        let stream = unsafe { UnixStream::from_raw_fd(fd) };

        let mut addr = libc::sockaddr_un {
            sun_family: libc::sa_family_t::try_from(libc::AF_UNIX).unwrap(),
            sun_path: [0; 108],
        };
        let path = path.as_bytes();
        if path.contains(&0) {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "path must not contain null bytes",
            ));
        }
        // Reserve one byte for the trailing NUL.
        if path.len() >= addr.sun_path.len() {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "path must be shorter than sun_path",
            ));
        }
        for (dst, src) in addr.sun_path.iter_mut().zip(path) {
            *dst = libc::c_char::from_ne_bytes([*src]);
        }
        let addr_len = std::mem::offset_of!(libc::sockaddr_un, sun_path) + path.len() + 1;
        let addr_len = libc::socklen_t::try_from(addr_len).unwrap();

        // SAFETY: valid fd, initialized `sockaddr_un` and its length; the return value is checked.
        let ret = unsafe {
            libc::connect(
                stream.as_raw_fd(),
                (&addr as *const libc::sockaddr_un).cast::<libc::sockaddr>(),
                addr_len,
            )
        };
        if ret < 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(stream)
    }

    /// Handle a new connection request coming from our peer (the guest vsock driver).
    ///
    /// This will attempt to connect to a host-side Unix socket, expected to be listening at
    /// the file system path corresponding to the destination port. If successful, a new
    /// connection object will be created and added to the connection pool. On failure, a new
    /// RST packet will be scheduled for delivery to the guest.
    ///
    fn handle_peer_request_pkt(&mut self, pkt: &VsockPacket) {
        let mut port_path = format!("{}_{}", self.host_sock_path, pkt.dst_port());

        if let Some(path) = self.is_cube_vsock_dbg_port(pkt.dst_port()) {
            port_path = path;
        }

        debug!("vsock: port_path {}", port_path);

        Self::connect_nonblocking(&port_path)
            .map_err(Error::UnixConnect)
            .and_then(|stream| {
                self.add_connection(
                    ConnMapKey {
                        local_port: pkt.dst_port(),
                        peer_port: pkt.src_port(),
                    },
                    MuxerConnection::new_peer_init(
                        VsockBackendStream::Unix(stream),
                        uapi::VSOCK_HOST_CID,
                        self.cid,
                        pkt.dst_port(),
                        pkt.src_port(),
                        pkt.buf_alloc(),
                    ),
                )
            })
            .unwrap_or_else(|_| self.enq_rst(pkt.dst_port(), pkt.src_port()));
    }

    /// Perform an action that might mutate a connection's state.
    ///
    /// This is used as shorthand for repetitive tasks that need to be performed after a
    /// connection object mutates. E.g.
    /// - update the connection's epoll listener;
    /// - schedule the connection to be queried for RX data;
    /// - kill the connection if an unrecoverable error occurs.
    ///
    fn apply_conn_mutation<F>(&mut self, key: ConnMapKey, mut_fn: F)
    where
        F: FnOnce(&mut MuxerConnection),
    {
        if let Some(conn) = self.conn_map.get_mut(&key) {
            let had_rx = conn.has_pending_rx();
            let was_expiring = conn.will_expire();
            let prev_state = conn.state();

            mut_fn(conn);

            // If this is a host-initiated connection that has just become established, we'll have
            // to send an ack message to the host end.
            if prev_state == ConnState::LocalInit && conn.state() == ConnState::Established {
                let fd = conn.get_polled_fd();
                if let Some(conn_info) = self.conn_info.get_mut(&fd) {
                    let unix_accept_time = conn_info.unix_accept_time;
                    let send_connect_time = conn_info.send_connect_time;
                    let unix_accept_cost = send_connect_time
                        .duration_since(unix_accept_time)
                        .as_micros();
                    let conn_cost = std::time::Instant::now()
                        .duration_since(send_connect_time)
                        .as_micros();
                    info!("vsock unix accept cost {} us, established {} us, timestamp: {:?}-{:?}-{:?}",
                          unix_accept_cost, conn_cost, unix_accept_time, send_connect_time, std::time::Instant::now());
                }

                match conn.stream_mut().send_connect_ack(key.local_port) {
                    Ok(()) => (),
                    Err(err) => {
                        conn.kill();
                        warn!("vsock: unable to ack host connection: {:?}", err);
                    }
                };
            }

            // If the connection wasn't previously scheduled for RX, add it to our RX queue.
            if !had_rx && conn.has_pending_rx() {
                self.rxq.push(MuxerRx::ConnRx(key));
            }

            // If the connection wasn't previously scheduled for termination, add it to the
            // kill queue.
            if !was_expiring && conn.will_expire() {
                // It's safe to unwrap here, since `conn.will_expire()` already guaranteed that
                // an `conn.expiry` is available.
                self.killq.push(key, conn.expiry().unwrap());
            }

            let fd = conn.get_polled_fd();
            let new_evset = conn.get_polled_evset();
            if new_evset.is_empty() {
                // If the connection no longer needs epoll notifications, remove its listener
                // from our list.
                self.remove_listener(fd);
                return;
            }
            if let Some(EpollListener::Connection { evset, .. }) = self.listener_map.get_mut(&fd) {
                if *evset != new_evset {
                    // If the set of events that the connection is interested in has changed,
                    // we need to update its epoll listener.
                    debug!(
                        "vsock: updating listener for (lp={}, pp={}): old={:?}, new={:?}",
                        key.local_port, key.peer_port, *evset, new_evset
                    );

                    *evset = new_evset;

                    let mut epfd = self.epoll_file.as_raw_fd();
                    let mut event_data = fd as u64;
                    if !self.epoll_nested {
                        epfd = self.helper_fd;
                        event_data = ((fd as u64) << 32) | (MUXER_EPOLL_EVENT as u64);
                    }
                    // Update epoll listener to handle possible errors
                    if let Err(e) = epoll::ctl(
                        epfd,
                        epoll::ControlOptions::EPOLL_CTL_MOD,
                        fd,
                        epoll::Event::new(*evset, event_data),
                    ) {
                        if e.kind() == std::io::ErrorKind::NotFound {
                            debug!(
                                "vsock: removing invalid fd connection (lp={}, pp={})",
                                key.local_port, key.peer_port
                            );
                            self.conn_map.remove(&key);
                            self.listener_map.remove(&fd);
                        } else if e.kind() == std::io::ErrorKind::Interrupted
                            || e.kind() == std::io::ErrorKind::WouldBlock
                        {
                            warn!(
                            "vsock: recoverable error updating epoll listener for (lp={}, pp={}): {:?}",
                            key.local_port, key.peer_port, e);
                        } else {
                            warn!(
                                "vsock: fatal error updating epoll listener for (lp={}, pp={}): {:?}",
                                key.local_port, key.peer_port, e);
                            self.kill_connection(key);
                        }
                    }
                }
            } else {
                // The connection had previously asked to be removed from the listener map (by
                // returning an empty event set via `get_polled_fd()`), but now wants back in.
                self.add_listener(
                    fd,
                    EpollListener::Connection {
                        key,
                        evset: new_evset,
                    },
                )
                .unwrap_or_else(|err| {
                    self.kill_connection(key);
                    error!(
                        "vsock: error updating epoll listener for (lp={}, pp={}): {:?}",
                        key.local_port, key.peer_port, err
                    );
                });
            }
        }
    }

    /// Check if any connections have timed out, and if so, schedule them for immediate
    /// termination.
    ///
    fn sweep_killq(&mut self) {
        while let Some(key) = self.killq.pop() {
            // Connections don't get removed from the kill queue when their kill timer is
            // disarmed, since that would be a costly operation. This means we must check if
            // the connection has indeed expired, prior to killing it.
            let mut kill = false;
            self.conn_map
                .entry(key)
                .and_modify(|conn| kill = conn.has_expired());
            if kill {
                self.kill_connection(key);
            }
        }

        if self.killq.is_empty() && !self.killq.is_synced() {
            self.killq = MuxerKillQ::from_conn_map(&self.conn_map);
            // If we've just re-created the kill queue, we can sweep it again; maybe there's
            // more to kill.
            self.sweep_killq();
        }
    }

    /// Enqueue an RST packet into `self.rxq`.
    ///
    /// Enqueue errors aren't propagated up the call chain, since there is nothing we can do to
    /// handle them. We do, however, log a warning, since not being able to enqueue an RST
    /// packet means we have to drop it, which is not normal operation.
    ///
    fn enq_rst(&mut self, local_port: u32, peer_port: u32) {
        debug!("vsock: send VSOCK_OP_RST to guest");
        let pushed = self.rxq.push(MuxerRx::RstPkt {
            local_port,
            peer_port,
        });
        if !pushed {
            warn!(
                "vsock: muxer.rxq full; dropping RST packet for lp={}, pp={}",
                local_port, peer_port
            );
        }
    }

    fn state(&self) -> VsockMuxerState {
        VsockMuxerState {
            local_port_set: self.local_port_set.clone(),
            local_port_last: self.local_port_last,
        }
    }
}

#[cfg(test)]
mod tests {
    use std::io::{Read, Write};
    use std::ops::Drop;
    use std::os::unix::io::{AsRawFd, FromRawFd};
    use std::os::unix::net::{UnixListener, UnixStream};
    use std::path::{Path, PathBuf};

    use sendfd::SendWithFd;
    use virtio_queue::QueueOwnedT;

    use super::super::super::csm::defs as csm_defs;
    use super::super::super::tests::TestContext as VsockTestContext;
    use super::*;

    const PEER_CID: u64 = 3;
    const PEER_BUF_ALLOC: u32 = 64 * 1024;

    struct MuxerTestContext {
        _vsock_test_ctx: VsockTestContext,
        pkt: VsockPacket,
        muxer: VsockMuxer,
    }

    impl Drop for MuxerTestContext {
        fn drop(&mut self) {
            std::fs::remove_file(self.muxer.host_sock_path.as_str()).unwrap();
        }
    }

    impl MuxerTestContext {
        fn new(name: &str) -> Self {
            let vsock_test_ctx = VsockTestContext::new();
            let mut handler_ctx = vsock_test_ctx.create_epoll_handler_context();
            let pkt = VsockPacket::from_rx_virtq_head(
                &mut handler_ctx.handler.queues[0]
                    .iter(&vsock_test_ctx.mem)
                    .unwrap()
                    .next()
                    .unwrap(),
                None,
            )
            .unwrap();
            let uds_path = format!("test_vsock_{}.sock", name);
            let id = format!("test_vsock_{name}");
            let muxer = VsockMuxer::new(id, PEER_CID, uds_path, true, None).unwrap();

            Self {
                _vsock_test_ctx: vsock_test_ctx,
                pkt,
                muxer,
            }
        }

        fn init_pkt(&mut self, local_port: u32, peer_port: u32, op: u16) -> &mut VsockPacket {
            for b in self.pkt.hdr_mut() {
                *b = 0;
            }
            self.pkt
                .set_type(uapi::VSOCK_TYPE_STREAM)
                .set_src_cid(PEER_CID)
                .set_dst_cid(uapi::VSOCK_HOST_CID)
                .set_src_port(peer_port)
                .set_dst_port(local_port)
                .set_op(op)
                .set_buf_alloc(PEER_BUF_ALLOC)
        }

        fn init_data_pkt(
            &mut self,
            local_port: u32,
            peer_port: u32,
            data: &[u8],
        ) -> &mut VsockPacket {
            assert!(data.len() <= self.pkt.buf().unwrap().len());
            self.init_pkt(local_port, peer_port, uapi::VSOCK_OP_RW)
                .set_len(data.len() as u32);
            self.pkt.buf_mut().unwrap()[..data.len()].copy_from_slice(data);
            &mut self.pkt
        }

        fn send(&mut self) {
            self.muxer.send_pkt(&self.pkt).unwrap();
        }

        fn recv(&mut self) {
            self.muxer.recv_pkt(&mut self.pkt).unwrap();
        }

        fn notify_muxer(&mut self) {
            self.muxer.notify(epoll::Events::EPOLLIN);
        }

        fn count_epoll_listeners(&self) -> (usize, usize) {
            let mut local_lsn_count = 0usize;
            let mut conn_lsn_count = 0usize;
            for key in self.muxer.listener_map.values() {
                match key {
                    EpollListener::LocalStream(_) => local_lsn_count += 1,
                    EpollListener::Connection { .. } => conn_lsn_count += 1,
                    _ => (),
                };
            }
            (local_lsn_count, conn_lsn_count)
        }

        fn create_local_listener(&self, port: u32) -> LocalListener {
            LocalListener::new(format!("{}_{}", self.muxer.host_sock_path, port))
        }

        fn local_connect(&mut self, peer_port: u32) -> (UnixStream, u32) {
            let (init_local_lsn_count, init_conn_lsn_count) = self.count_epoll_listeners();

            let mut stream = UnixStream::connect(self.muxer.host_sock_path.clone()).unwrap();
            stream.set_nonblocking(true).unwrap();
            // The muxer would now get notified of a new connection having arrived at its Unix
            // socket, so it can accept it.
            self.notify_muxer();

            // Just after having accepted a new local connection, the muxer should've added a new
            // `LocalStream` listener to its `listener_map`.
            let (local_lsn_count, _) = self.count_epoll_listeners();
            assert_eq!(local_lsn_count, init_local_lsn_count + 1);

            let buf = format!("CONNECT {}\n", peer_port);
            stream.write_all(buf.as_bytes()).unwrap();
            // The muxer would now get notified that data is available for reading from the locally
            // initiated connection.
            self.notify_muxer();

            // Successfully reading and parsing the connection request should have removed the
            // LocalStream epoll listener and added a Connection epoll listener.
            let (local_lsn_count, conn_lsn_count) = self.count_epoll_listeners();
            assert_eq!(local_lsn_count, init_local_lsn_count);
            assert_eq!(conn_lsn_count, init_conn_lsn_count + 1);

            // A LocalInit connection should've been added to the muxer connection map.  A new
            // local port should also have been allocated for the new LocalInit connection.
            let local_port = self.muxer.local_port_last;
            let key = ConnMapKey {
                local_port,
                peer_port,
            };
            assert!(self.muxer.conn_map.contains_key(&key));
            assert!(self.muxer.local_port_set.contains(&local_port));

            // A connection request for the peer should now be available from the muxer.
            assert!(self.muxer.has_pending_rx());
            self.recv();
            assert_eq!(self.pkt.op(), uapi::VSOCK_OP_REQUEST);
            assert_eq!(self.pkt.dst_port(), peer_port);
            assert_eq!(self.pkt.src_port(), local_port);

            self.init_pkt(local_port, peer_port, uapi::VSOCK_OP_RESPONSE);
            self.send();

            let mut buf = vec![0u8; 32];
            let len = stream.read(&mut buf[..]).unwrap();
            assert_eq!(&buf[..len], format!("OK {}\n", local_port).as_bytes());

            (stream, local_port)
        }
    }

    #[test]
    fn test_state_restores_local_port_cursor() {
        let mut ctx = MuxerTestContext::new("state_local_port_cursor");
        let allocated = ctx.muxer.allocate_local_port();
        ctx.muxer.free_local_port(allocated);
        let state = ctx.muxer.state();
        assert_eq!(state.local_port_last, allocated);

        let restored_path = "test_vsock_state_local_port_cursor_restored.sock";
        let mut restored = VsockMuxer::new(
            "test_vsock_state_local_port_cursor_restored".to_owned(),
            PEER_CID,
            restored_path.to_owned(),
            true,
            Some(state),
        )
        .unwrap();
        assert_eq!(restored.local_port_last, allocated);
        assert_eq!(restored.allocate_local_port(), allocated + 1);
        drop(restored);
        std::fs::remove_file(restored_path).unwrap();
    }

    #[test]
    fn test_legacy_state_defaults_local_port_cursor() {
        let state: VsockMuxerState = serde_json::from_str(r#"{"local_port_set":[]}"#).unwrap();
        assert_eq!(state.local_port_last, initial_local_port_last());
    }

    struct LocalListener {
        path: PathBuf,
        sock: UnixListener,
    }
    impl LocalListener {
        fn new<P: AsRef<Path> + Clone>(path: P) -> Self {
            let path_buf = path.as_ref().to_path_buf();
            let sock = UnixListener::bind(path).unwrap();
            sock.set_nonblocking(true).unwrap();
            Self {
                path: path_buf,
                sock,
            }
        }
        fn accept(&mut self) -> UnixStream {
            let (stream, _) = self.sock.accept().unwrap();
            stream.set_nonblocking(true).unwrap();
            stream
        }
    }
    impl Drop for LocalListener {
        fn drop(&mut self) {
            std::fs::remove_file(&self.path).unwrap();
        }
    }

    #[test]
    fn test_muxer_epoll_listener() {
        let ctx = MuxerTestContext::new("muxer_epoll_listener");
        assert_eq!(ctx.muxer.get_polled_fd(), ctx.muxer.epoll_file.as_raw_fd());
        assert_eq!(ctx.muxer.get_polled_evset(), epoll::Events::EPOLLIN);
    }

    fn temp_file() -> std::fs::File {
        let mut path = std::env::temp_dir();
        path.push(format!(
            "muxer-passfd-test-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));

        let file = std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create_new(true)
            .open(&path)
            .unwrap();
        std::fs::remove_file(path).unwrap();
        file
    }

    fn fd_identity(fd: RawFd) -> Option<(libc::dev_t, libc::ino_t)> {
        let mut stat: libc::stat = unsafe { std::mem::zeroed() };
        if unsafe { libc::fstat(fd, &mut stat) } == 0 {
            Some((stat.st_dev, stat.st_ino))
        } else {
            None
        }
    }

    #[test]
    fn test_passfd_validation_accepts_supported_fd_types() {
        let file = temp_file();
        // Regular files cannot be registered with epoll (EPERM), so they are
        // intentionally not supported by the passfd backend.
        assert!(!VsockMuxer::validate_passfd(file.as_raw_fd()));

        let (socket, _peer) = UnixStream::pair().unwrap();
        assert!(VsockMuxer::validate_passfd(socket.as_raw_fd()));

        let mut pipe_fds = [0; 2];
        assert_eq!(unsafe { libc::pipe(pipe_fds.as_mut_ptr()) }, 0);
        let pipe_read = unsafe { std::fs::File::from_raw_fd(pipe_fds[0]) };
        let _pipe_write = unsafe { std::fs::File::from_raw_fd(pipe_fds[1]) };
        assert!(VsockMuxer::validate_passfd(pipe_read.as_raw_fd()));
    }

    #[test]
    fn test_passfd_validation_rejects_unsupported_fd_types() {
        let dir = std::fs::File::open(std::env::temp_dir()).unwrap();

        assert!(!VsockMuxer::validate_passfd(dir.as_raw_fd()));
        assert!(!VsockMuxer::validate_passfd(-1));
    }

    #[test]
    fn test_prepare_local_passfds_rejects_mixed_batch_atomically() {
        let mut ctx = MuxerTestContext::new("passfd_mixed_batch");
        let (valid, _peer) = UnixStream::pair().unwrap();
        let invalid = temp_file();
        let valid_fd = unsafe { libc::dup(valid.as_raw_fd()) };
        let invalid_fd = unsafe { libc::dup(invalid.as_raw_fd()) };
        assert!(valid_fd >= 0);
        assert!(invalid_fd >= 0);
        let valid_identity = fd_identity(valid_fd).unwrap();
        let invalid_identity = fd_identity(invalid_fd).unwrap();

        let initial_port = ctx.muxer.local_port_last;
        let initial_ports = ctx.muxer.local_port_set.len();
        let initial_connections = ctx.muxer.conn_map.len();
        {
            let mut requests = vec![
                PassFdRequest {
                    label: PassFdLabel::Stdin,
                    port: 1027,
                    fd: valid_fd,
                },
                PassFdRequest {
                    label: PassFdLabel::Stdout,
                    port: 1027,
                    fd: invalid_fd,
                },
            ];

            assert!(ctx.muxer.prepare_local_passfds(&mut requests).is_none());
            assert_eq!(ctx.muxer.local_port_last, initial_port);
            assert_eq!(ctx.muxer.local_port_set.len(), initial_ports);
            assert_eq!(ctx.muxer.conn_map.len(), initial_connections);
        }

        // The fd numbers can be reused immediately by another parallel test.
        // Verify that they no longer refer to the received file descriptions.
        assert_ne!(fd_identity(valid_fd), Some(valid_identity));
        assert_ne!(fd_identity(invalid_fd), Some(invalid_identity));
    }

    #[test]
    fn test_set_passfd_nonblocking_sets_flag() {
        let (stream, _peer) = UnixStream::pair().unwrap();
        let fd = stream.as_raw_fd();

        assert!(VsockMuxer::set_passfd_nonblocking(fd));

        let flags = unsafe { libc::fcntl(fd, libc::F_GETFL) };
        assert!(flags >= 0);
        assert_ne!(flags & libc::O_NONBLOCK, 0);
        assert!(!VsockMuxer::set_passfd_nonblocking(-1));
    }

    #[test]
    fn test_passfd_hup_disarms_listener_until_data_and_credit_drain() {
        let mut ctx = MuxerTestContext::new("passfd_hup_backpressure");
        let mut fds = [-1; 2];
        assert_eq!(
            unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_NONBLOCK) },
            0
        );
        let reader = unsafe { std::fs::File::from_raw_fd(fds[0]) };
        let mut writer = unsafe { std::fs::File::from_raw_fd(fds[1]) };
        let fd = reader.as_raw_fd();
        let (control, _peer) = UnixStream::pair().unwrap();
        let key = ConnMapKey {
            local_port: 1026,
            peer_port: 1025,
        };
        let conn = MuxerConnection::new_peer_init(
            VsockBackendStream::PassFd(PassFdStream::new(reader, control, PassFdLabel::Stdin)),
            uapi::VSOCK_HOST_CID,
            PEER_CID,
            key.local_port,
            key.peer_port,
            3,
        );
        ctx.muxer.add_connection(key, conn).unwrap();
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RESPONSE);
        writer.write_all(b"abcdef").unwrap();
        drop(writer);
        ctx.notify_muxer();
        assert!(!ctx.muxer.listener_map.contains_key(&fd));
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RW);
        assert_eq!(&ctx.pkt.buf().unwrap()[..ctx.pkt.len() as usize], b"abc");
        // Credit exhausted: even a permanent HUP must not keep epoll readable.
        assert!(!ctx.muxer.listener_map.contains_key(&fd));
        let mut events = [epoll::Event::new(epoll::Events::empty(), 0)];
        assert_eq!(
            epoll::wait(ctx.muxer.epoll_file.as_raw_fd(), 0, &mut events).unwrap(),
            0
        );
        ctx.init_pkt(key.local_port, key.peer_port, uapi::VSOCK_OP_CREDIT_UPDATE)
            .set_fwd_cnt(3);
        ctx.send();
        assert!(ctx.muxer.listener_map.contains_key(&fd));
        ctx.notify_muxer();
        assert!(!ctx.muxer.listener_map.contains_key(&fd));
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RW);
        assert_eq!(&ctx.pkt.buf().unwrap()[..ctx.pkt.len() as usize], b"def");
        assert!(ctx.muxer.listener_map.contains_key(&fd));
        ctx.notify_muxer();
        assert!(!ctx.muxer.listener_map.contains_key(&fd));
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_SHUTDOWN);
        assert!(!ctx.muxer.listener_map.contains_key(&fd));
    }

    #[test]
    fn test_bad_peer_pkt() {
        const LOCAL_PORT: u32 = 1026;
        const PEER_PORT: u32 = 1025;
        const SOCK_DGRAM: u16 = 2;

        let mut ctx = MuxerTestContext::new("bad_peer_pkt");
        ctx.init_pkt(LOCAL_PORT, PEER_PORT, uapi::VSOCK_OP_REQUEST)
            .set_type(SOCK_DGRAM);
        ctx.send();

        // The guest sent a SOCK_DGRAM packet. Per the vsock spec, we need to reply with an RST
        // packet, since vsock only supports stream sockets.
        assert!(ctx.muxer.has_pending_rx());
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RST);
        assert_eq!(ctx.pkt.src_cid(), uapi::VSOCK_HOST_CID);
        assert_eq!(ctx.pkt.dst_cid(), PEER_CID);
        assert_eq!(ctx.pkt.src_port(), LOCAL_PORT);
        assert_eq!(ctx.pkt.dst_port(), PEER_PORT);

        // Any orphan (i.e. without a connection), non-RST packet, should be replied to with an
        // RST.
        let bad_ops = [
            uapi::VSOCK_OP_RESPONSE,
            uapi::VSOCK_OP_CREDIT_REQUEST,
            uapi::VSOCK_OP_CREDIT_UPDATE,
            uapi::VSOCK_OP_SHUTDOWN,
            uapi::VSOCK_OP_RW,
        ];
        for op in bad_ops.iter() {
            ctx.init_pkt(LOCAL_PORT, PEER_PORT, *op);
            ctx.send();
            assert!(ctx.muxer.has_pending_rx());
            ctx.recv();
            assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RST);
            assert_eq!(ctx.pkt.src_port(), LOCAL_PORT);
            assert_eq!(ctx.pkt.dst_port(), PEER_PORT);
        }

        // Any packet addressed to anything other than VSOCK_VHOST_CID should get dropped.
        assert!(!ctx.muxer.has_pending_rx());
        ctx.init_pkt(LOCAL_PORT, PEER_PORT, uapi::VSOCK_OP_REQUEST)
            .set_dst_cid(uapi::VSOCK_HOST_CID + 1);
        ctx.send();
        assert!(!ctx.muxer.has_pending_rx());
    }

    #[test]
    fn test_peer_connection_null_path() {
        let listener = LocalListener::new(
            std::env::temp_dir().join(format!("peer_connection_null_path_{}", std::process::id())),
        );
        let path = format!("{}\0suffix", listener.path.display());

        assert_eq!(
            VsockMuxer::connect_nonblocking(&path).unwrap_err().kind(),
            io::ErrorKind::InvalidInput
        );
    }

    #[test]
    fn test_peer_connection_long_path() {
        let path = "x".repeat(108);
        assert_eq!(
            VsockMuxer::connect_nonblocking(&path).unwrap_err().kind(),
            io::ErrorKind::InvalidInput
        );
    }

    #[test]
    fn test_peer_connection_backlog_full() {
        const LOCAL_PORT: u32 = 1026;
        const PEER_PORT: u32 = 1025;

        let mut ctx = MuxerTestContext::new("peer_connection_backlog_full");
        let mut listener = ctx.create_local_listener(LOCAL_PORT);
        // Shrink the backlog so filling it stays within the test fd limit.
        // SAFETY: valid, listening fd; the return value is checked.
        assert_eq!(unsafe { libc::listen(listener.sock.as_raw_fd(), 0) }, 0);

        let mut pending = Vec::new();
        loop {
            match VsockMuxer::connect_nonblocking(listener.path.to_str().unwrap()) {
                Ok(stream) => pending.push(stream),
                Err(err) => {
                    assert_eq!(err.kind(), io::ErrorKind::WouldBlock);
                    break;
                }
            }
        }

        ctx.init_pkt(LOCAL_PORT, PEER_PORT, uapi::VSOCK_OP_REQUEST);
        ctx.send();
        assert!(ctx.muxer.conn_map.is_empty());
        assert!(ctx.muxer.has_pending_rx());
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RST);
        assert_eq!(ctx.pkt.src_port(), LOCAL_PORT);
        assert_eq!(ctx.pkt.dst_port(), PEER_PORT);

        for _ in pending {
            drop(listener.accept());
        }

        ctx.init_pkt(LOCAL_PORT, PEER_PORT, uapi::VSOCK_OP_REQUEST);
        ctx.send();
        assert_eq!(ctx.muxer.conn_map.len(), 1);
        let _stream = listener.accept();
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RESPONSE);
        assert_eq!(ctx.pkt.src_port(), LOCAL_PORT);
        assert_eq!(ctx.pkt.dst_port(), PEER_PORT);
    }

    #[test]
    fn test_peer_connection() {
        const LOCAL_PORT: u32 = 1026;
        const PEER_PORT: u32 = 1025;

        let mut ctx = MuxerTestContext::new("peer_connection");

        // Test peer connection refused.
        ctx.init_pkt(LOCAL_PORT, PEER_PORT, uapi::VSOCK_OP_REQUEST);
        ctx.send();
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RST);
        assert_eq!(ctx.pkt.len(), 0);
        assert_eq!(ctx.pkt.src_cid(), uapi::VSOCK_HOST_CID);
        assert_eq!(ctx.pkt.dst_cid(), PEER_CID);
        assert_eq!(ctx.pkt.src_port(), LOCAL_PORT);
        assert_eq!(ctx.pkt.dst_port(), PEER_PORT);

        // Test peer connection accepted.
        let mut listener = ctx.create_local_listener(LOCAL_PORT);
        ctx.init_pkt(LOCAL_PORT, PEER_PORT, uapi::VSOCK_OP_REQUEST);
        ctx.send();
        assert_eq!(ctx.muxer.conn_map.len(), 1);
        let mut stream = listener.accept();
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RESPONSE);
        assert_eq!(ctx.pkt.len(), 0);
        assert_eq!(ctx.pkt.src_cid(), uapi::VSOCK_HOST_CID);
        assert_eq!(ctx.pkt.dst_cid(), PEER_CID);
        assert_eq!(ctx.pkt.src_port(), LOCAL_PORT);
        assert_eq!(ctx.pkt.dst_port(), PEER_PORT);
        let key = ConnMapKey {
            local_port: LOCAL_PORT,
            peer_port: PEER_PORT,
        };
        assert!(ctx.muxer.conn_map.contains_key(&key));

        // Test guest -> host data flow.
        let data = [1, 2, 3, 4];
        ctx.init_data_pkt(LOCAL_PORT, PEER_PORT, &data);
        ctx.send();
        let mut buf = vec![0; data.len()];
        stream.read_exact(buf.as_mut_slice()).unwrap();
        assert_eq!(buf.as_slice(), data);

        // Test host -> guest data flow.
        let data = [5u8, 6, 7, 8];
        stream.write_all(&data).unwrap();

        // When data is available on the local stream, an EPOLLIN event would normally be delivered
        // to the muxer's nested epoll FD. For testing only, we can fake that event notification
        // here.
        ctx.notify_muxer();
        // After being notified, the muxer should've figured out that RX data was available for one
        // of its connections, so it should now be reporting that it can fill in an RX packet.
        assert!(ctx.muxer.has_pending_rx());
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RW);
        assert_eq!(ctx.pkt.buf().unwrap()[..data.len()], data);
        assert_eq!(ctx.pkt.src_port(), LOCAL_PORT);
        assert_eq!(ctx.pkt.dst_port(), PEER_PORT);

        assert!(!ctx.muxer.has_pending_rx());
    }

    #[test]
    fn test_local_connection() {
        let mut ctx = MuxerTestContext::new("local_connection");
        let peer_port = 1025;
        let (mut stream, local_port) = ctx.local_connect(peer_port);

        // Test guest -> host data flow.
        let data = [1, 2, 3, 4];
        ctx.init_data_pkt(local_port, peer_port, &data);
        ctx.send();

        let mut buf = vec![0u8; data.len()];
        stream.read_exact(buf.as_mut_slice()).unwrap();
        assert_eq!(buf.as_slice(), &data);

        // Test host -> guest data flow.
        let data = [5, 6, 7, 8];
        stream.write_all(&data).unwrap();
        ctx.notify_muxer();

        assert!(ctx.muxer.has_pending_rx());
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RW);
        assert_eq!(ctx.pkt.src_port(), local_port);
        assert_eq!(ctx.pkt.dst_port(), peer_port);
        assert_eq!(ctx.pkt.buf().unwrap()[..data.len()], data);
    }

    #[test]
    fn test_local_close() {
        let peer_port = 1025;
        let mut ctx = MuxerTestContext::new("local_close");
        let local_port;
        {
            let (_stream, local_port_) = ctx.local_connect(peer_port);
            local_port = local_port_;
        }
        // Local var `_stream` was now dropped, thus closing the local stream. After the muxer gets
        // notified via EPOLLIN, it should attempt to gracefully shutdown the connection, issuing a
        // VSOCK_OP_SHUTDOWN with both no-more-send and no-more-recv indications set.
        ctx.notify_muxer();
        assert!(ctx.muxer.has_pending_rx());
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_SHUTDOWN);
        assert_ne!(ctx.pkt.flags() & uapi::VSOCK_FLAGS_SHUTDOWN_SEND, 0);
        assert_ne!(ctx.pkt.flags() & uapi::VSOCK_FLAGS_SHUTDOWN_RCV, 0);
        assert_eq!(ctx.pkt.src_port(), local_port);
        assert_eq!(ctx.pkt.dst_port(), peer_port);

        // The connection should get removed (and its local port freed), after the peer replies
        // with an RST.
        ctx.init_pkt(local_port, peer_port, uapi::VSOCK_OP_RST);
        ctx.send();
        let key = ConnMapKey {
            local_port,
            peer_port,
        };
        assert!(!ctx.muxer.conn_map.contains_key(&key));
        assert!(!ctx.muxer.local_port_set.contains(&local_port));
    }

    #[test]
    fn test_peer_close() {
        let peer_port = 1025;
        let local_port = 1026;
        let mut ctx = MuxerTestContext::new("peer_close");

        let mut sock = ctx.create_local_listener(local_port);
        ctx.init_pkt(local_port, peer_port, uapi::VSOCK_OP_REQUEST);
        ctx.send();
        let mut stream = sock.accept();

        assert!(ctx.muxer.has_pending_rx());
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RESPONSE);
        assert_eq!(ctx.pkt.src_port(), local_port);
        assert_eq!(ctx.pkt.dst_port(), peer_port);
        let key = ConnMapKey {
            local_port,
            peer_port,
        };
        assert!(ctx.muxer.conn_map.contains_key(&key));

        // Emulate a full shutdown from the peer (no-more-send + no-more-recv).
        ctx.init_pkt(local_port, peer_port, uapi::VSOCK_OP_SHUTDOWN)
            .set_flag(uapi::VSOCK_FLAGS_SHUTDOWN_SEND)
            .set_flag(uapi::VSOCK_FLAGS_SHUTDOWN_RCV);
        ctx.send();

        // Now, the muxer should remove the connection from its map, and reply with an RST.
        assert!(ctx.muxer.has_pending_rx());
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RST);
        assert_eq!(ctx.pkt.src_port(), local_port);
        assert_eq!(ctx.pkt.dst_port(), peer_port);
        let key = ConnMapKey {
            local_port,
            peer_port,
        };
        assert!(!ctx.muxer.conn_map.contains_key(&key));

        // The muxer should also drop / close the local Unix socket for this connection.
        let mut buf = vec![0u8; 16];
        assert_eq!(stream.read(buf.as_mut_slice()).unwrap(), 0);
    }

    #[test]
    fn test_muxer_rxq() {
        let mut ctx = MuxerTestContext::new("muxer_rxq");
        let local_port = 1026;
        let peer_port_first = 1025;
        let mut listener = ctx.create_local_listener(local_port);
        let mut streams: Vec<UnixStream> = Vec::new();

        for peer_port in peer_port_first..peer_port_first + defs::MUXER_RXQ_SIZE {
            ctx.init_pkt(local_port, peer_port as u32, uapi::VSOCK_OP_REQUEST);
            ctx.send();
            streams.push(listener.accept());
        }

        // The muxer RX queue should now be full (with connection responses), but still
        // synchronized.
        assert!(ctx.muxer.rxq.is_synced());

        // One more queued reply should desync the RX queue.
        ctx.init_pkt(
            local_port,
            (peer_port_first + defs::MUXER_RXQ_SIZE) as u32,
            uapi::VSOCK_OP_REQUEST,
        );
        ctx.send();
        assert!(!ctx.muxer.rxq.is_synced());

        // With an out-of-sync queue, an RST should evict any non-RST packet from the queue, and
        // take its place. We'll check that by making sure that the last packet popped from the
        // queue is an RST.
        ctx.init_pkt(
            local_port + 1,
            peer_port_first as u32,
            uapi::VSOCK_OP_REQUEST,
        );
        ctx.send();

        for peer_port in peer_port_first..peer_port_first + defs::MUXER_RXQ_SIZE - 1 {
            ctx.recv();
            assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RESPONSE);
            // The response order should hold. The evicted response should have been the last
            // enqueued.
            assert_eq!(ctx.pkt.dst_port(), peer_port as u32);
        }
        // There should be one more packet in the queue: the RST.
        assert_eq!(ctx.muxer.rxq.len(), 1);
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RST);

        // The queue should now be empty, but out-of-sync, so the muxer should report it has some
        // pending RX.
        assert!(ctx.muxer.rxq.is_empty());
        assert!(!ctx.muxer.rxq.is_synced());
        assert!(ctx.muxer.has_pending_rx());

        // The next recv should sync the queue back up. It should also yield one of the two
        // responses that are still left:
        // - the one that desynchronized the queue; and
        // - the one that got evicted by the RST.
        ctx.recv();
        assert!(ctx.muxer.rxq.is_synced());
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RESPONSE);

        assert!(ctx.muxer.has_pending_rx());
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RESPONSE);
    }

    #[test]
    fn test_muxer_killq() {
        let mut ctx = MuxerTestContext::new("muxer_killq");
        let local_port = 1026;
        let peer_port_first = 1025;
        let peer_port_last = peer_port_first + defs::MUXER_KILLQ_SIZE;
        let mut listener = ctx.create_local_listener(local_port);

        for peer_port in peer_port_first..=peer_port_last {
            ctx.init_pkt(local_port, peer_port as u32, uapi::VSOCK_OP_REQUEST);
            ctx.send();
            ctx.notify_muxer();
            ctx.recv();
            assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RESPONSE);
            assert_eq!(ctx.pkt.src_port(), local_port);
            assert_eq!(ctx.pkt.dst_port(), peer_port as u32);
            {
                let _stream = listener.accept();
            }
            ctx.notify_muxer();
            ctx.recv();
            assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_SHUTDOWN);
            assert_eq!(ctx.pkt.src_port(), local_port);
            assert_eq!(ctx.pkt.dst_port(), peer_port as u32);
            // The kill queue should be synchronized, up until the `defs::MUXER_KILLQ_SIZE`th
            // connection we schedule for termination.
            assert_eq!(
                ctx.muxer.killq.is_synced(),
                peer_port < peer_port_first + defs::MUXER_KILLQ_SIZE
            );
        }

        assert!(!ctx.muxer.killq.is_synced());
        assert!(!ctx.muxer.has_pending_rx());

        // Wait for the kill timers to expire.
        std::thread::sleep(std::time::Duration::from_millis(
            csm_defs::CONN_SHUTDOWN_TIMEOUT_MS,
        ));

        // Trigger a kill queue sweep, by requesting a new connection.
        ctx.init_pkt(
            local_port,
            peer_port_last as u32 + 1,
            uapi::VSOCK_OP_REQUEST,
        );
        ctx.send();

        // After sweeping the kill queue, it should now be synced (assuming the RX queue is larger
        // than the kill queue, since an RST packet will be queued for each killed connection).
        assert!(ctx.muxer.killq.is_synced());
        assert!(ctx.muxer.has_pending_rx());
        // There should be `defs::MUXER_KILLQ_SIZE` RSTs in the RX queue, from terminating the
        // dying connections in the recent killq sweep.
        for _p in peer_port_first..peer_port_last {
            ctx.recv();
            assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RST);
            assert_eq!(ctx.pkt.src_port(), local_port);
        }

        // There should be one more packet in the RX queue: the connection response our request
        // that triggered the kill queue sweep.
        ctx.recv();
        assert_eq!(ctx.pkt.op(), uapi::VSOCK_OP_RESPONSE);
        assert_eq!(ctx.pkt.dst_port(), peer_port_last as u32 + 1);

        assert!(!ctx.muxer.has_pending_rx());
    }

    #[test]
    fn test_regression_handshake() {
        // Address one of the issues found while fixing the following issue:
        // https://github.com/firecracker-microvm/firecracker/issues/1751
        // This test checks that the handshake message is not accounted for
        let mut ctx = MuxerTestContext::new("regression_handshake");
        let peer_port = 1025;

        // Create a local connection.
        let (_, local_port) = ctx.local_connect(peer_port);

        // Get the connection from the connection map.
        let key = ConnMapKey {
            local_port,
            peer_port,
        };
        let conn = ctx.muxer.conn_map.get_mut(&key).unwrap();

        // Check that fwd_cnt is 0 - "OK ..." was not accounted for.
        assert_eq!(conn.fwd_cnt().0, 0);
    }

    #[test]
    fn test_regression_rxq_pop() {
        // Address one of the issues found while fixing the following issue:
        // https://github.com/firecracker-microvm/firecracker/issues/1751
        // This test checks that a connection is not popped out of the muxer
        // rxq when multiple flags are set
        let mut ctx = MuxerTestContext::new("regression_rxq_pop");
        let peer_port = 1025;
        let (mut stream, local_port) = ctx.local_connect(peer_port);

        // Send some data.
        let data = [5u8, 6, 7, 8];
        stream.write_all(&data).unwrap();
        ctx.notify_muxer();

        // Get the connection from the connection map.
        let key = ConnMapKey {
            local_port,
            peer_port,
        };
        let conn = ctx.muxer.conn_map.get_mut(&key).unwrap();

        // Forcefully insert another flag.
        conn.insert_credit_update();

        // Call recv twice in order to check that the connection is still
        // in the rxq.
        assert!(ctx.muxer.has_pending_rx());
        ctx.recv();
        assert!(ctx.muxer.has_pending_rx());
        ctx.recv();

        // Since initially the connection had two flags set, now there should
        // not be any pending RX in the muxer.
        assert!(!ctx.muxer.has_pending_rx());
    }

    #[test]
    fn test_read_local_stream_port_connect_and_passfd() {
        let mut ctx = MuxerTestContext::new("read_local_stream_port");

        // Test "connect"
        let (mut s1, mut s2) = std::os::unix::net::UnixStream::pair().unwrap();
        s1.write_all(b"connect 5678\n").unwrap();

        let res = ctx.muxer.read_local_stream_port(&mut s2);
        match res {
            Ok(LocalStreamCommand::Connect(port)) => {
                assert_eq!(port, 5678);
            }
            _ => panic!("Expected Connect result, got {:?}", res.err()),
        }

        // Test batched "passfd"
        let (s3, mut s4) = std::os::unix::net::UnixStream::pair().unwrap();
        let req = b"passfd 1234 stdin stdout\n";
        let fds = [s3.as_raw_fd(), s3.as_raw_fd()];
        s3.send_with_fd(req, &fds).unwrap();

        let res = ctx.muxer.read_local_stream_port(&mut s4);
        match res {
            Ok(LocalStreamCommand::PassFds(requests)) => {
                assert_eq!(requests.len(), 2);
                assert_eq!(requests[0].label, PassFdLabel::Stdin);
                assert_eq!(requests[0].port, 1234);
                assert!(requests[0].fd > 0);
                assert_eq!(requests[1].label, PassFdLabel::Stdout);
                assert_eq!(requests[1].port, 1234);
                assert!(requests[1].fd > 0);
            }
            _ => panic!("Expected PassFds result, got {:?}", res.err()),
        }

        // Legacy single-stream passfd commands did not carry a label.
        let (s5, mut s6) = std::os::unix::net::UnixStream::pair().unwrap();
        s5.send_with_fd(b"passfd 1234\n", &[s5.as_raw_fd()])
            .unwrap();

        let res = ctx.muxer.read_local_stream_port(&mut s6);
        match res {
            Ok(LocalStreamCommand::PassFds(requests)) => {
                assert_eq!(requests.len(), 1);
                assert_eq!(requests[0].label, PassFdLabel::Stream);
                assert_eq!(requests[0].port, 1234);
                assert!(requests[0].fd > 0);
            }
            _ => panic!("Expected legacy PassFds result, got {:?}", res.err()),
        }
    }

    #[test]
    fn test_read_local_stream_port_closes_fds_on_parse_error() {
        let mut ctx = MuxerTestContext::new("passfd_parse_error");
        let (control, mut receiver) = UnixStream::pair().unwrap();
        let (passed, mut observer) = UnixStream::pair().unwrap();
        control
            .send_with_fd(b"passfd invalid stdout\n", &[passed.as_raw_fd()])
            .unwrap();

        assert!(ctx.muxer.read_local_stream_port(&mut receiver).is_err());
        drop(passed);

        let mut byte = [0; 1];
        assert_eq!(observer.read(&mut byte).unwrap(), 0);
    }
}
