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

//! Synchronous client. Cubestor's shared store calls are blocking.

use std::io;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Duration;

use tokio::net::TcpListener;
use tonic::transport::Channel;

use crate::proto::shared_fs_client::SharedFsClient;
use crate::proto::shared_fs_server::SharedFsServer;
use crate::proto::{
    CreateVolumeRequest, Empty, GetSizeRequest, LockVolumeRequest, OpenVolumeRequest,
    ReadAtRequest, RemoveVolumeRequest, RenameVolumeNoReplaceRequest, SetSizeRequest,
    VolumeRequest, WriteAtRequest, ZeroRangeRequest,
};
use crate::service::{FsService, IMPORT_PREFIX};

const CHUNK: usize = 1024 * 1024;
/// Default per-RPC timeout so a hung server or blackholed TCP socket cannot
/// stall data-plane workers or reclaim indefinitely.
pub const DEFAULT_RPC_TIMEOUT: Duration = Duration::from_secs(10);
const CLOSE_RPC_TIMEOUT: Duration = Duration::from_secs(1);
const TCP_KEEPALIVE: Duration = Duration::from_secs(30);
const SERVER_HTTP2_KEEPALIVE_INTERVAL: Duration = Duration::from_secs(15);
const SERVER_HTTP2_KEEPALIVE_TIMEOUT: Duration = Duration::from_secs(10);

/// Lazily initializes the process-wide client Tokio runtime. Must only be
/// called after `fork()` / `daemonize()` so the parent stays single-threaded.
fn shared_runtime() -> io::Result<&'static tokio::runtime::Runtime> {
    static RUNTIME: OnceLock<tokio::runtime::Runtime> = OnceLock::new();
    static INIT_LOCK: Mutex<()> = Mutex::new(());

    if let Some(runtime) = RUNTIME.get() {
        return Ok(runtime);
    }
    let _guard = INIT_LOCK.lock().unwrap_or_else(|err| err.into_inner());
    if let Some(runtime) = RUNTIME.get() {
        return Ok(runtime);
    }
    let built = tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2)
        .thread_name("grpc-client-rt")
        .enable_all()
        .build()?;
    let _ = RUNTIME.set(built);
    Ok(RUNTIME.get().expect("shared runtime initialized"))
}

#[derive(Clone)]
pub struct BlockingClient {
    inner: Arc<ClientInner>,
    client: SharedFsClient<Channel>,
}

struct ClientInner {
    runtime: &'static tokio::runtime::Runtime,
    rpc_timeout: Duration,
    stopped: AtomicBool,
    /// Set once a shutdown-time `CloseVolume` RPC observes an unreachable or
    /// stalled peer, preventing N open volumes from serially waiting N * 1s.
    close_peer_unreachable: AtomicBool,
    shutdown: tokio::sync::Notify,
}

impl BlockingClient {
    pub fn connect(endpoint: &str) -> io::Result<Self> {
        Self::connect_with_timeout(endpoint, DEFAULT_RPC_TIMEOUT)
    }

    pub fn connect_with_timeout(endpoint: &str, rpc_timeout: Duration) -> io::Result<Self> {
        let runtime = shared_runtime()?;
        let url = endpoint_url(endpoint);
        let client = runtime.block_on(connect_channel(&url))?;
        Ok(Self {
            inner: Arc::new(ClientInner {
                runtime,
                rpc_timeout: rpc_timeout.max(Duration::from_millis(1)),
                stopped: AtomicBool::new(false),
                close_peer_unreachable: AtomicBool::new(false),
                shutdown: tokio::sync::Notify::new(),
            }),
            client,
        })
    }

    /// Cancel all in-flight and future blocking RPCs immediately.
    pub fn trigger_shutdown(&self) {
        self.inner.stopped.store(true, Ordering::Release);
        self.inner.shutdown.notify_waiters();
    }

    pub fn capabilities(&self) -> io::Result<u32> {
        let mut client = self.client.clone();
        let response = self.call(async move { client.capabilities(Empty {}).await })?;
        check(response.errno, &response.message)?;
        Ok(response.caps)
    }

    pub fn list_volumes(&self) -> io::Result<Vec<String>> {
        let mut client = self.client.clone();
        let mut response = self.call(async move { client.list_volumes(Empty {}).await })?;
        check(response.errno, &response.message)?;
        // Older servers may expose staging files left by a newer server.
        response
            .names
            .retain(|name| !name.starts_with(IMPORT_PREFIX));
        Ok(response.names)
    }

    pub fn open_volume(&self, name: &str, writable: bool) -> io::Result<u64> {
        let mut client = self.client.clone();
        let name = name.to_string();
        let response = self.call(async move {
            client
                .open_volume(OpenVolumeRequest { name, writable })
                .await
        })?;
        check(response.errno, &response.message)?;
        Ok(response.volume)
    }

    pub fn read_at(&self, volume: u64, mut offset: u64, buf: &mut [u8]) -> io::Result<()> {
        let mut rest = buf;
        while !rest.is_empty() {
            let n = rest.len().min(CHUNK);
            let mut client = self.client.clone();
            let response = self.call(async move {
                client
                    .read_at(ReadAtRequest {
                        volume,
                        offset,
                        length: n as u32,
                    })
                    .await
            })?;
            check(response.errno, &response.message)?;
            if response.data.len() != n {
                return Err(io::Error::new(
                    io::ErrorKind::UnexpectedEof,
                    format!("short read: got {} of {n}", response.data.len()),
                ));
            }
            rest[..n].copy_from_slice(&response.data);
            rest = &mut rest[n..];
            offset += n as u64;
        }
        Ok(())
    }

    pub fn write_at(&self, volume: u64, mut offset: u64, buf: &[u8]) -> io::Result<()> {
        let mut rest = buf;
        while !rest.is_empty() {
            let n = rest.len().min(CHUNK);
            let data = rest[..n].to_vec();
            let mut client = self.client.clone();
            let response = self.call(async move {
                client
                    .write_at(WriteAtRequest {
                        volume,
                        offset,
                        data,
                    })
                    .await
            })?;
            check(response.errno, &response.message)?;
            rest = &rest[n..];
            offset += n as u64;
        }
        Ok(())
    }

    pub fn get_size(&self, volume: u64) -> io::Result<u64> {
        let mut client = self.client.clone();
        let response =
            self.call(async move { client.get_size(GetSizeRequest { volume }).await })?;
        check(response.errno, &response.message)?;
        Ok(response.size_bytes)
    }

    pub fn sync_data(&self, volume: u64) -> io::Result<()> {
        let mut client = self.client.clone();
        let response =
            self.call(async move { client.sync_data(VolumeRequest { volume }).await })?;
        check(response.errno, &response.message)
    }

    pub fn create_volume(&self, name: &str, size_bytes: u64) -> io::Result<u64> {
        let mut client = self.client.clone();
        let name = name.to_string();
        let response = self.call(async move {
            client
                .create_volume(CreateVolumeRequest { name, size_bytes })
                .await
        })?;
        check(response.errno, &response.message)?;
        Ok(response.volume)
    }

    pub fn remove_volume(&self, name: &str) -> io::Result<bool> {
        let mut client = self.client.clone();
        let name = name.to_string();
        let response =
            self.call(async move { client.remove_volume(RemoveVolumeRequest { name }).await })?;
        check(response.errno, &response.message)?;
        Ok(response.removed)
    }

    /// Send once: a transport error does not establish whether the move committed.
    pub fn rename_volume_noreplace(&self, src: &str, dst: &str) -> io::Result<()> {
        let mut client = self.client.clone();
        let request = RenameVolumeNoReplaceRequest {
            src: src.to_string(),
            dst: dst.to_string(),
        };
        let response = self.call(async move { client.rename_volume_no_replace(request).await })?;
        check(response.errno, &response.message)
    }

    pub fn set_size(&self, volume: u64, size_bytes: u64) -> io::Result<()> {
        let mut client = self.client.clone();
        let response =
            self.call(async move { client.set_size(SetSizeRequest { volume, size_bytes }).await })?;
        check(response.errno, &response.message)
    }

    pub fn lock_volume(&self, volume: u64, nonblock: bool) -> io::Result<()> {
        let mut client = self.client.clone();
        // Blocking advisory locks may legitimately wait longer than `rpc_timeout`;
        // still allow immediate cancellation on client shutdown.
        let timeout = nonblock.then_some(self.inner.rpc_timeout);
        let response = self.call_timed(
            async move {
                client
                    .lock_volume(LockVolumeRequest { volume, nonblock })
                    .await
            },
            timeout,
        )?;
        check(response.errno, &response.message)
    }

    pub fn unlock_volume(&self, volume: u64) -> io::Result<()> {
        let mut client = self.client.clone();
        let response =
            self.call(async move { client.unlock_volume(VolumeRequest { volume }).await })?;
        check(response.errno, &response.message)
    }

    pub fn zero_range(&self, volume: u64, offset: u64, length: u64) -> io::Result<()> {
        let mut client = self.client.clone();
        let response = self.call(async move {
            client
                .zero_range(ZeroRangeRequest {
                    volume,
                    offset,
                    length,
                })
                .await
        })?;
        check(response.errno, &response.message)
    }

    pub fn sync_namespace(&self) -> io::Result<()> {
        let mut client = self.client.clone();
        let response = self.call(async move { client.sync_namespace(Empty {}).await })?;
        check(response.errno, &response.message)
    }

    pub fn close_volume(&self, volume: u64) -> io::Result<()> {
        let shutting_down = self.inner.stopped.load(Ordering::Acquire);
        if shutting_down && self.inner.close_peer_unreachable.load(Ordering::Acquire) {
            return Ok(());
        }
        let mut client = self.client.clone();
        let timeout = self.inner.rpc_timeout.min(CLOSE_RPC_TIMEOUT);
        // Always attempt a bounded CloseVolume RPC even after `stopped` is set:
        // during graceful daemon shutdown `begin_shutdown()` triggers cancellation
        // before open `GrpcVolume` sessions drop, and skipping CloseVolume would
        // leak server-side open volume handles and advisory locks. If the peer is
        // already unreachable/stalled during shutdown, trip `close_peer_unreachable`
        // after the first failure so remaining volumes exit immediately instead
        // of waiting N * CLOSE_RPC_TIMEOUT sequentially.
        let response = self.inner.runtime.block_on(async move {
            tokio::select! {
                res = client.close_volume(VolumeRequest { volume }) => {
                    res.map(|r| r.into_inner()).map_err(status_io)
                }
                _ = tokio::time::sleep(timeout) => {
                    Err(io::Error::from_raw_os_error(libc::ETIMEDOUT))
                }
            }
        });
        let response = match response {
            Ok(resp) => resp,
            Err(err) => {
                if shutting_down
                    && matches!(
                        err.raw_os_error(),
                        Some(libc::ETIMEDOUT)
                            | Some(libc::ENOTCONN)
                            | Some(libc::ECONNREFUSED)
                            | Some(libc::ECONNRESET)
                            | Some(libc::EPIPE)
                    )
                {
                    self.inner
                        .close_peer_unreachable
                        .store(true, Ordering::Release);
                }
                return Err(err);
            }
        };
        check(response.errno, &response.message)
    }

    fn call<T, F>(&self, future: F) -> io::Result<T>
    where
        F: std::future::Future<Output = Result<tonic::Response<T>, tonic::Status>>,
    {
        self.call_timed(future, Some(self.inner.rpc_timeout))
    }

    fn call_timed<T, F>(&self, future: F, timeout: Option<Duration>) -> io::Result<T>
    where
        F: std::future::Future<Output = Result<tonic::Response<T>, tonic::Status>>,
    {
        if self.inner.stopped.load(Ordering::Acquire) {
            return Err(io::Error::from_raw_os_error(libc::ECANCELED));
        }
        let inner = Arc::clone(&self.inner);
        self.inner.runtime.block_on(async move {
            let notified = inner.shutdown.notified();
            tokio::pin!(notified);
            notified.as_mut().enable();
            if inner.stopped.load(Ordering::Acquire) {
                return Err(io::Error::from_raw_os_error(libc::ECANCELED));
            }
            match timeout {
                Some(dur) => {
                    tokio::select! {
                        biased;
                        _ = &mut notified => Err(io::Error::from_raw_os_error(libc::ECANCELED)),
                        res = future => res.map(|r| r.into_inner()).map_err(status_io),
                        _ = tokio::time::sleep(dur) => Err(io::Error::from_raw_os_error(libc::ETIMEDOUT)),
                    }
                }
                None => {
                    tokio::select! {
                        biased;
                        _ = &mut notified => Err(io::Error::from_raw_os_error(libc::ECANCELED)),
                        res = future => res.map(|r| r.into_inner()).map_err(status_io),
                    }
                }
            }
        })
    }
}

/// Handle to a background gRPC server spawned for tests. Call [`SpawnedServer::stop`]
/// (or drop it) to shut down the listener cleanly and release the bound port.
pub struct SpawnedServer {
    endpoint: String,
    addr: std::net::SocketAddr,
    stop: Option<tokio::sync::oneshot::Sender<()>>,
    handle: Option<std::thread::JoinHandle<()>>,
}

impl SpawnedServer {
    pub fn endpoint(&self) -> &str {
        &self.endpoint
    }

    pub fn addr(&self) -> std::net::SocketAddr {
        self.addr
    }

    pub fn stop(mut self) {
        if let Some(tx) = self.stop.take() {
            let _ = tx.send(());
        }
        if let Some(handle) = self.handle.take() {
            let _ = handle.join();
        }
    }
}

impl Drop for SpawnedServer {
    fn drop(&mut self) {
        if let Some(tx) = self.stop.take() {
            let _ = tx.send(());
        }
        if let Some(handle) = self.handle.take() {
            let _ = handle.join();
        }
    }
}

pub fn spawn_stoppable(
    dir: &std::path::Path,
    bind_addr: std::net::SocketAddr,
) -> io::Result<SpawnedServer> {
    let listener = std::net::TcpListener::bind(bind_addr)?;
    listener.set_nonblocking(true)?;
    let addr = listener.local_addr()?;
    let dir = dir.to_path_buf();
    let (stop_tx, stop_rx) = tokio::sync::oneshot::channel::<()>();
    let handle = std::thread::Builder::new()
        .name("shared-fs-grpc".into())
        .spawn(move || {
            let runtime = tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
                .expect("shared-fs grpc runtime");
            runtime.block_on(async move {
                let incoming = TcpListener::from_std(listener).expect("shared-fs grpc listener");
                let _ = serve_listener_with_shutdown(dir, incoming, async move {
                    let _ = stop_rx.await;
                })
                .await;
            });
        })?;
    Ok(SpawnedServer {
        endpoint: format!("http://{addr}"),
        addr,
        stop: Some(stop_tx),
        handle: Some(handle),
    })
}

pub fn spawn(dir: &std::path::Path) -> io::Result<String> {
    let listener = std::net::TcpListener::bind("127.0.0.1:0")?;
    listener.set_nonblocking(true)?;
    let addr = listener.local_addr()?;
    let dir = dir.to_path_buf();
    std::thread::Builder::new()
        .name("shared-fs-grpc".into())
        .spawn(move || {
            let runtime = tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
                .expect("shared-fs grpc runtime");
            runtime.block_on(async move {
                let incoming = TcpListener::from_std(listener).expect("shared-fs grpc listener");
                serve_listener(dir, incoming)
                    .await
                    .expect("shared-fs grpc server");
            });
        })?;
    Ok(format!("http://{addr}"))
}

pub async fn serve_listener(dir: std::path::PathBuf, incoming: TcpListener) -> io::Result<()> {
    serve_listener_with_shutdown(dir, incoming, std::future::pending()).await
}

pub async fn serve_listener_with_shutdown<F>(
    dir: std::path::PathBuf,
    incoming: TcpListener,
    shutdown: F,
) -> io::Result<()>
where
    F: std::future::Future<Output = ()>,
{
    let service = FsService::open(&dir)?;
    let incoming =
        tonic::transport::server::TcpIncoming::from_listener(incoming, true, Some(TCP_KEEPALIVE))
            .map_err(io::Error::other)?;
    tonic::transport::Server::builder()
        .http2_keepalive_interval(Some(SERVER_HTTP2_KEEPALIVE_INTERVAL))
        .http2_keepalive_timeout(Some(SERVER_HTTP2_KEEPALIVE_TIMEOUT))
        .add_service(
            SharedFsServer::new(service)
                .max_decoding_message_size(8 * 1024 * 1024)
                .max_encoding_message_size(8 * 1024 * 1024),
        )
        .serve_with_incoming_shutdown(incoming, shutdown)
        .await
        .map_err(io::Error::other)
}

fn endpoint_url(endpoint: &str) -> String {
    if endpoint.starts_with("http://") || endpoint.starts_with("https://") {
        endpoint.to_string()
    } else {
        format!("http://{endpoint}")
    }
}

async fn connect_channel(url: &str) -> io::Result<SharedFsClient<Channel>> {
    let endpoint = Channel::from_shared(url.to_string())
        .map_err(|error| io::Error::new(io::ErrorKind::InvalidInput, error))?
        .tcp_nodelay(true)
        .connect_timeout(Duration::from_secs(2))
        .tcp_keepalive(Some(TCP_KEEPALIVE))
        .http2_keep_alive_interval(Duration::from_secs(5))
        .keep_alive_timeout(Duration::from_secs(5))
        .keep_alive_while_idle(true);
    let start = std::time::Instant::now();
    loop {
        match endpoint.connect().await {
            Ok(channel) => {
                return Ok(SharedFsClient::new(channel)
                    .max_decoding_message_size(8 * 1024 * 1024)
                    .max_encoding_message_size(8 * 1024 * 1024))
            }
            Err(error) if start.elapsed() < Duration::from_secs(2) => {
                tokio::time::sleep(Duration::from_millis(20)).await;
                let _ = error;
            }
            Err(error) => return Err(transport_io(error)),
        }
    }
}

fn check(code: i32, message: &str) -> io::Result<()> {
    if code == 0 {
        Ok(())
    } else {
        let _ = message;
        Err(io::Error::from_raw_os_error(code))
    }
}

fn transport_io(_error: tonic::transport::Error) -> io::Error {
    io::Error::from_raw_os_error(libc::ENOTCONN)
}

fn status_io(status: tonic::Status) -> io::Error {
    let errno = match status.code() {
        tonic::Code::Unavailable => libc::ENOTCONN,
        tonic::Code::DeadlineExceeded => libc::ETIMEDOUT,
        tonic::Code::Cancelled => libc::ECANCELED,
        tonic::Code::Unimplemented => libc::ENOTSUP,
        tonic::Code::InvalidArgument | tonic::Code::OutOfRange => libc::EINVAL,
        tonic::Code::NotFound => libc::ENOENT,
        tonic::Code::AlreadyExists => libc::EEXIST,
        tonic::Code::PermissionDenied | tonic::Code::Unauthenticated => libc::EACCES,
        tonic::Code::ResourceExhausted | tonic::Code::Aborted => libc::EAGAIN,
        tonic::Code::Unknown | tonic::Code::Internal => {
            let msg = status.message();
            if msg.contains("transport error")
                || msg.contains("connection")
                || msg.contains("h2 protocol error")
                || msg.contains("broken pipe")
                || msg.contains("channel closed")
            {
                libc::ENOTCONN
            } else {
                libc::EIO
            }
        }
        _ => libc::EIO,
    };
    io::Error::from_raw_os_error(errno)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn publishes_hidden_import_without_overwriting_an_existing_volume() {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("cubestor-grpc-import-{stamp}"));
        std::fs::create_dir(&dir).unwrap();
        std::fs::write(dir.join("existing"), b"original").unwrap();
        let client = BlockingClient::connect(&spawn(&dir).unwrap()).unwrap();
        let caps = client.capabilities().unwrap();
        assert_ne!(caps & crate::CAP_RENAME_NOREPLACE, 0);

        let stage = ".import.pending";
        let id = client.create_volume(stage, 3).unwrap();
        client.write_at(id, 0, b"new").unwrap();
        client.close_volume(id).unwrap();
        assert_eq!(client.list_volumes().unwrap(), ["existing"]);
        let err = client
            .rename_volume_noreplace(stage, "existing")
            .unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EEXIST));
        assert_eq!(std::fs::read(dir.join("existing")).unwrap(), b"original");
        assert_eq!(std::fs::read(dir.join(stage)).unwrap(), b"new");

        client.rename_volume_noreplace(stage, "published").unwrap();
        assert!(!dir.join(stage).exists());
        assert_eq!(std::fs::read(dir.join("published")).unwrap(), b"new");
        assert_eq!(client.list_volumes().unwrap(), ["existing", "published"]);
        let id = client.create_volume(stage, 0).unwrap();
        client.close_volume(id).unwrap();
        assert!(client.remove_volume(stage).unwrap());
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn forwards_read_write_sync_and_namespace_operations() {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("cubestor-grpc-{stamp}"));
        std::fs::create_dir_all(&dir).unwrap();
        let mut header = vec![0u8; 4096];
        header[72..80].copy_from_slice(&10u64.to_ne_bytes());
        std::fs::write(dir.join("vol"), &header).unwrap();

        let endpoint = spawn(&dir).unwrap();
        let client = BlockingClient::connect(&endpoint).unwrap();
        let caps = client.capabilities().unwrap();
        assert_eq!(caps & crate::CAP_FALLBACK, crate::CAP_FALLBACK);
        assert_eq!(client.list_volumes().unwrap(), vec!["vol".to_string()]);

        let id = client.open_volume("vol", true).unwrap();
        let mut got = [0u8; 8];
        client.read_at(id, 72, &mut got).unwrap();
        assert_eq!(u64::from_ne_bytes(got), 10);
        assert!(client.get_size(id).unwrap() >= 4096);
        client.sync_data(id).unwrap();
        client.write_at(id, 4096, b"data").unwrap();
        let mut data = [0u8; 4];
        client.read_at(id, 4096, &mut data).unwrap();
        assert_eq!(&data, b"data");
        client.close_volume(id).unwrap();
        let created = client.create_volume("fresh", 8192).unwrap();
        assert_eq!(client.get_size(created).unwrap(), 8192);
        client.lock_volume(created, true).unwrap();
        client.unlock_volume(created).unwrap();
        client.write_at(created, 0, b"hole").unwrap();
        client.zero_range(created, 0, 4).unwrap();
        client.sync_namespace().unwrap();
        client.close_volume(created).unwrap();
        assert!(client.remove_volume("fresh").unwrap());
        assert!(!client.remove_volume("fresh").unwrap());
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn blocking_lock_does_not_deadlock_unlock_and_security_guards_hold() {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("cubestor-grpc-lock-{stamp}"));
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(dir.join("vol"), vec![0u8; 4096]).unwrap();
        let outside = std::env::temp_dir().join(format!("cubestor-grpc-outside-{stamp}"));
        std::fs::write(&outside, vec![1u8; 4096]).unwrap();
        std::os::unix::fs::symlink(&outside, dir.join("escape")).unwrap();

        let endpoint = spawn(&dir).unwrap();
        let client_a = BlockingClient::connect(&endpoint).unwrap();
        let client_b = BlockingClient::connect(&endpoint).unwrap();

        // Symlink escape must be refused (O_NOFOLLOW -> ELOOP).
        let err = client_a.open_volume("escape", false).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::ELOOP));

        // Oversized read_at must return EINVAL without allocating.
        let id_a = client_a.open_volume("vol", true).unwrap();
        let mut raw_client = client_a.client.clone();
        let resp = client_a
            .call(async move {
                raw_client
                    .read_at(ReadAtRequest {
                        volume: id_a,
                        offset: 0,
                        length: u32::MAX,
                    })
                    .await
            })
            .unwrap();
        assert_eq!(resp.errno, libc::EINVAL);

        // Blocking flock on B must not block A's unlock_volume.
        let id_b = client_b.open_volume("vol", true).unwrap();
        client_a.lock_volume(id_a, false).unwrap();

        let locked_b = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let locked_b_flag = std::sync::Arc::clone(&locked_b);
        let client_b_thread = client_b.clone();
        let waiter = std::thread::spawn(move || {
            client_b_thread.lock_volume(id_b, false).unwrap();
            locked_b_flag.store(true, std::sync::atomic::Ordering::Release);
            client_b_thread.unlock_volume(id_b).unwrap();
        });

        std::thread::sleep(Duration::from_millis(80));
        assert!(!locked_b.load(std::sync::atomic::Ordering::Acquire));

        // Unlock from A must succeed immediately while B is blocked in flock.
        client_a.unlock_volume(id_a).unwrap();
        waiter.join().unwrap();
        assert!(locked_b.load(std::sync::atomic::Ordering::Acquire));

        client_a.close_volume(id_a).unwrap();
        client_b.close_volume(id_b).unwrap();
        let _ = std::fs::remove_file(&outside);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn status_io_classifies_grpc_codes_to_posix_errnos() {
        assert_eq!(
            status_io(tonic::Status::unavailable("down")).raw_os_error(),
            Some(libc::ENOTCONN)
        );
        assert_eq!(
            status_io(tonic::Status::deadline_exceeded("slow")).raw_os_error(),
            Some(libc::ETIMEDOUT)
        );
        assert_eq!(
            status_io(tonic::Status::cancelled("stop")).raw_os_error(),
            Some(libc::ECANCELED)
        );
        assert_eq!(
            status_io(tonic::Status::unimplemented("old")).raw_os_error(),
            Some(libc::ENOTSUP)
        );
        assert_eq!(
            status_io(tonic::Status::unknown("transport error: broken pipe")).raw_os_error(),
            Some(libc::ENOTCONN)
        );
    }

    #[test]
    fn rpc_timeout_returns_etimedout_against_stalled_peer() {
        // Bind a TCP listener that accepts connections and never responds.
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let _sink = std::thread::spawn(move || {
            let mut held = Vec::new();
            while let Ok((stream, _)) = listener.accept() {
                held.push(stream);
                std::thread::sleep(Duration::from_secs(5));
            }
        });

        let client = BlockingClient::connect_with_timeout(
            &format!("http://{addr}"),
            Duration::from_millis(120),
        )
        .unwrap();
        let started = std::time::Instant::now();
        let err = client.capabilities().unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::ETIMEDOUT));
        assert!(
            started.elapsed() < Duration::from_secs(1),
            "timeout took {:?}",
            started.elapsed()
        );
    }

    #[test]
    fn close_volume_releases_server_handle_and_lock_after_shutdown() {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("cubestor-grpc-close-shutdown-{stamp}"));
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(dir.join("vol"), b"payload").unwrap();

        let endpoint = spawn(&dir).unwrap();
        let client_a = BlockingClient::connect(&endpoint).unwrap();
        let client_b = BlockingClient::connect(&endpoint).unwrap();

        let id_a = client_a.open_volume("vol", true).unwrap();
        client_a.lock_volume(id_a, true).unwrap();

        let id_b = client_b.open_volume("vol", true).unwrap();
        let busy = client_b.lock_volume(id_b, true).unwrap_err();
        assert_eq!(busy.raw_os_error(), Some(libc::EAGAIN));

        // Simulate graceful daemon shutdown: client_a stops normal RPCs first,
        // then drops its open GrpcVolume handle and calls close_volume.
        client_a.trigger_shutdown();
        let canceled = client_a.get_size(id_a).unwrap_err();
        assert_eq!(canceled.raw_os_error(), Some(libc::ECANCELED));

        client_a.close_volume(id_a).unwrap();

        // Server-side FD and advisory lock must be released now.
        client_b.lock_volume(id_b, true).unwrap();
        client_b.unlock_volume(id_b).unwrap();
        client_b.close_volume(id_b).unwrap();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn close_volume_after_shutdown_short_circuits_stalled_peer() {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let _sink = std::thread::spawn(move || {
            let mut held = Vec::new();
            while let Ok((stream, _)) = listener.accept() {
                held.push(stream);
                std::thread::sleep(Duration::from_secs(5));
            }
        });

        let client = BlockingClient::connect_with_timeout(
            &format!("http://{addr}"),
            Duration::from_millis(120),
        )
        .unwrap();
        client.trigger_shutdown();

        let started = std::time::Instant::now();
        // First close times out once (<= 120ms); remaining 9 must short-circuit
        // immediately rather than waiting 10 * 120ms serially.
        let first = client.close_volume(1).unwrap_err();
        assert_eq!(first.raw_os_error(), Some(libc::ETIMEDOUT));
        for id in 2..=10 {
            client.close_volume(id).unwrap();
        }
        assert!(
            started.elapsed() < Duration::from_millis(400),
            "shutdown close fan-out took {:?}",
            started.elapsed()
        );
    }

    fn unique_temp_dir(prefix: &str) -> std::path::PathBuf {
        static COUNTER: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);
        let seq = COUNTER.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir =
            std::env::temp_dir().join(format!("{prefix}-{}-{stamp}-{seq}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn repeated_connect_reuses_shared_tokio_runtime() {
        let dir = unique_temp_dir("cubestor-grpc-shared-rt");
        let server = spawn_stoppable(&dir, "127.0.0.1:0".parse().unwrap()).unwrap();
        let clients: Vec<_> = (0..10)
            .map(|_| BlockingClient::connect(server.endpoint()).unwrap())
            .collect();
        for client in &clients {
            assert!(std::ptr::eq(client.inner.runtime, clients[0].inner.runtime));
            assert_ne!(client.capabilities().unwrap(), 0);
        }

        drop(clients);
        server.stop();
        let _ = std::fs::remove_dir_all(&dir);
    }
}
