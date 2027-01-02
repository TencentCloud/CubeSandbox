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

//! Shared store client for the filesystem gRPC forwarder.

use std::io;
use std::sync::Arc;
use std::time::Duration;

use cubestor_shared_fs_grpc::{
    BlockingClient, CAP_FALLBACK, CAP_RENAME_NOREPLACE, DEFAULT_RPC_TIMEOUT,
};

use crate::backend::overlay::shared::{
    SharedCapabilities, SharedStore, SharedVolume, ShutdownSignal,
};
use crate::core::{Error, Result};

pub fn connect_shared_grpc(endpoint: &str) -> Result<Arc<dyn SharedStore>> {
    connect_shared_grpc_with_options(endpoint, None, None)
}

/// Connect to a `shared-fs-grpc` server with an optional per-RPC timeout cap
/// and optional daemon [`ShutdownSignal`] hook that cancels in-flight RPCs.
pub fn connect_shared_grpc_with_options(
    endpoint: &str,
    rpc_timeout: Option<Duration>,
    shutdown: Option<&ShutdownSignal>,
) -> Result<Arc<dyn SharedStore>> {
    let effective_timeout = rpc_timeout
        .map(|limit| limit.min(DEFAULT_RPC_TIMEOUT))
        .unwrap_or(DEFAULT_RPC_TIMEOUT);
    let client = BlockingClient::connect_with_timeout(endpoint, effective_timeout)
        .map_err(|error| Error::from_io("connect shared grpc", error))?;
    if let Some(signal) = shutdown {
        let cancel = client.clone();
        signal.register_callback(move || cancel.trigger_shutdown());
    }
    let caps = client
        .capabilities()
        .map_err(|error| Error::from_io("shared grpc capabilities", error))?;
    Ok(Arc::new(GrpcStore { client, caps }))
}

struct GrpcStore {
    client: BlockingClient,
    caps: u32,
}

struct GrpcVolume {
    client: BlockingClient,
    id: u64,
}

impl SharedStore for GrpcStore {
    fn capabilities(&self) -> SharedCapabilities {
        SharedCapabilities {
            shared_fallback: self.caps & CAP_FALLBACK != 0,
        }
    }

    fn supports_rename_noreplace(&self) -> bool {
        self.caps & CAP_RENAME_NOREPLACE != 0
    }

    fn rename_volume_noreplace(&self, src: &str, dst: &str) -> Result<()> {
        if !self.supports_rename_noreplace() {
            return Err(Error::enotsup(
                "shared grpc server cannot atomically rename volumes",
            ));
        }
        self.client
            .rename_volume_noreplace(src, dst)
            .map_err(|error| Error::from_io(&format!("rename shared {src} to {dst}"), error))
    }

    fn open_volume(&self, name: &str, writable: bool) -> Result<Box<dyn SharedVolume>> {
        let id = self
            .client
            .open_volume(name, writable)
            .map_err(|error| Error::from_io(&format!("open shared {name}"), error))?;
        Ok(Box::new(GrpcVolume {
            client: self.client.clone(),
            id,
        }))
    }

    fn list_volumes(&self) -> Result<Vec<String>> {
        self.client
            .list_volumes()
            .map_err(|error| Error::from_io("list shared grpc", error))
    }

    fn create_volume(&self, name: &str, len: u64) -> Result<Box<dyn SharedVolume>> {
        let id = self
            .client
            .create_volume(name, len)
            .map_err(|error| Error::from_io(&format!("create shared {name}"), error))?;
        Ok(Box::new(GrpcVolume {
            client: self.client.clone(),
            id,
        }))
    }

    fn remove_volume(&self, name: &str) -> Result<bool> {
        self.client
            .remove_volume(name)
            .map_err(|error| Error::from_io(&format!("remove shared {name}"), error))
    }

    fn sync_namespace(&self) -> Result<()> {
        self.client
            .sync_namespace()
            .map_err(|error| Error::from_io("sync shared grpc namespace", error))
    }
}

impl SharedVolume for GrpcVolume {
    fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
        self.client.read_at(self.id, offset, buf)
    }

    fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
        self.client.write_at(self.id, offset, buf)
    }

    fn get_size(&self) -> io::Result<u64> {
        self.client.get_size(self.id)
    }

    fn sync_data(&self) -> io::Result<()> {
        self.client.sync_data(self.id)
    }

    fn set_size(&self, size_bytes: u64) -> io::Result<()> {
        self.client.set_size(self.id, size_bytes)
    }

    fn lock_exclusive(&self, nonblock: bool) -> io::Result<bool> {
        match self.client.lock_volume(self.id, nonblock) {
            Ok(()) => Ok(true),
            Err(error) if nonblock && error.raw_os_error() == Some(libc::EAGAIN) => Ok(false),
            Err(error) => Err(error),
        }
    }

    fn unlock(&self) -> io::Result<()> {
        self.client.unlock_volume(self.id)
    }

    fn zero_range(&self, offset: u64, len: u64) -> io::Result<()> {
        self.client.zero_range(self.id, offset, len)
    }
}

impl Drop for GrpcVolume {
    fn drop(&mut self) {
        let _ = self.client.close_volume(self.id);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::backend::overlay::format::{
        volume_image_len, CubestorInfo, CUBESTOR_G_F_FULL, CUBESTOR_HEADER_SIZE,
    };
    use crate::backend::overlay::shared::{RecoveringSharedStore, SharedRetryPolicy};
    use std::thread;
    use std::time::Instant;

    #[test]
    fn fallback_only_server_does_not_enable_import_rename() {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("cubestor-grpc-legacy-{stamp}"));
        std::fs::create_dir(&dir).unwrap();
        let endpoint = cubestor_shared_fs_grpc::spawn(&dir).unwrap();
        let store = GrpcStore {
            client: BlockingClient::connect(&endpoint).unwrap(),
            caps: CAP_FALLBACK,
        };
        assert!(store.capabilities().shared_fallback);
        assert!(!store.supports_rename_noreplace());
        let err = store
            .rename_volume_noreplace(".import.pending", "vol")
            .unwrap_err();
        assert_eq!(err.errno, libc::ENOTSUP);
        assert!(connect_shared_grpc(&endpoint)
            .unwrap()
            .supports_rename_noreplace());
        std::fs::remove_dir(dir).unwrap();
    }

    #[test]
    fn recovering_grpc_survives_server_restart_and_bumps_mount_gen() {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("cubestor-grpc-restart-{stamp}"));
        std::fs::create_dir_all(&dir).unwrap();
        let mut info = CubestorInfo::new_empty(4096, "vol", "").unwrap();
        info.global_flags |= CUBESTOR_G_F_FULL;
        let required = volume_image_len(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            info.chunk_count,
        );
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        let path = dir.join("vol");
        let f = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .write(true)
            .open(&path)
            .unwrap();
        f.set_len(required).unwrap();
        std::io::Write::write_all(&mut &f, &raw).unwrap();
        drop(f);

        let server1 =
            cubestor_shared_fs_grpc::client::spawn_stoppable(&dir, "127.0.0.1:0".parse().unwrap())
                .unwrap();
        let addr = server1.addr();
        let endpoint = server1.endpoint().to_string();

        let shutdown = Arc::new(ShutdownSignal::new());
        let raw_store = connect_shared_grpc_with_options(
            &endpoint,
            Some(Duration::from_secs(2)),
            Some(&shutdown),
        )
        .unwrap();
        let recovering = RecoveringSharedStore::new(
            raw_store,
            SharedRetryPolicy::daemon(Some(Duration::from_secs(5)), Arc::clone(&shutdown)),
        );
        let vol = Arc::new(recovering.open_volume("vol", false).unwrap());
        let on_disk =
            crate::backend::overlay::shared::read_volume_header(vol.as_ref().as_ref()).unwrap();
        vol.pin_header_identity(&on_disk, required);
        assert_eq!(vol.mount_generation(), 1);

        // Stop the gRPC server completely (clearing all server-side volume handles).
        server1.stop();

        // Start a concurrent read while server is down, then restart server on the same port.
        let vol_reader = Arc::clone(&vol);
        let reader = thread::spawn(move || {
            let mut magic = [0u8; 8];
            vol_reader
                .read_at(
                    crate::backend::overlay::format::CUBESTOR_OFF_MAGIC as u64,
                    &mut magic,
                )
                .map(|()| magic)
        });

        thread::sleep(Duration::from_millis(80));
        let server2 = cubestor_shared_fs_grpc::client::spawn_stoppable(&dir, addr).unwrap();

        let magic = reader.join().unwrap().unwrap();
        assert_eq!(&magic, crate::backend::overlay::format::CUBESTOR_MAGIC);
        assert_eq!(vol.mount_generation(), 2);

        shutdown.trigger();
        server2.stop();
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn grpc_shutdown_signal_cancels_in_flight_blocking_lock_immediately() {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("cubestor-grpc-cancel-{stamp}"));
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(dir.join("vol"), vec![0u8; 4096]).unwrap();
        let endpoint = cubestor_shared_fs_grpc::spawn(&dir).unwrap();

        let holder_store = connect_shared_grpc(&endpoint).unwrap();
        let holder = holder_store.open_volume("vol", true).unwrap();
        assert!(holder.lock_exclusive(true).unwrap());

        let shutdown = Arc::new(ShutdownSignal::new());
        let waiter_store = connect_shared_grpc_with_options(
            &endpoint,
            Some(Duration::from_secs(10)),
            Some(&shutdown),
        )
        .unwrap();
        let waiter_vol = waiter_store.open_volume("vol", true).unwrap();
        let waiter = thread::spawn(move || waiter_vol.lock_exclusive(false));

        thread::sleep(Duration::from_millis(80));
        let started = Instant::now();
        shutdown.trigger();
        let err = waiter.join().unwrap().unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::ECANCELED));
        assert!(
            started.elapsed() < Duration::from_millis(200),
            "cancel took {:?}",
            started.elapsed()
        );

        let _ = holder.unlock();
        drop(holder);
        let _ = std::fs::remove_dir_all(&dir);
    }
}
