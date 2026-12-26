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

use cubestor_shared_fs_grpc::{BlockingClient, CAP_FALLBACK, CAP_FAST_CLONE, CAP_RENAME_NOREPLACE};

use crate::backend::overlay::shared::{SharedCapabilities, SharedStore, SharedVolume};
use crate::core::{Error, Result};

pub fn connect_shared_grpc(endpoint: &str) -> Result<Arc<dyn SharedStore>> {
    let client = BlockingClient::connect(endpoint)
        .map_err(|error| Error::from_io("connect shared grpc", error))?;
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
            fast_clone: self.caps & CAP_FAST_CLONE != 0,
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

    fn clone_volume(&self, src: &str, dst: &str) -> Result<()> {
        self.client
            .clone_volume(src, dst)
            .map_err(|error| Error::from_io(&format!("clone shared {src} -> {dst}"), error))
    }

    fn link_volume(&self, src: &str, dst: &str) -> Result<()> {
        self.client
            .link_volume(src, dst)
            .map_err(|error| Error::from_io(&format!("link shared {src} -> {dst}"), error))
    }

    fn materialize_volume(&self, name: &str) -> Result<()> {
        self.client
            .materialize_volume(name)
            .map_err(|error| Error::from_io(&format!("materialize shared {name}"), error))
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
}
