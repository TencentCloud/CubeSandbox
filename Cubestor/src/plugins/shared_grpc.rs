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

use cubestor_shared_fs_grpc::{BlockingClient, CAP_FALLBACK};

use crate::backend::overlay::shared::{SharedCapabilities, SharedStore, SharedVolume};
use crate::core::{Error, Result};

pub fn connect_shared_grpc(endpoint: &str) -> Result<Arc<dyn SharedStore>> {
    let client = BlockingClient::connect(endpoint)
        .map_err(|error| Error::from_io("connect shared grpc", error))?;
    let caps = client
        .capabilities()
        .map_err(|error| Error::from_io("shared grpc capabilities", error))?;
    Ok(Arc::new(GrpcStore {
        client,
        caps: SharedCapabilities {
            shared_fallback: caps & CAP_FALLBACK != 0,
        },
    }))
}

struct GrpcStore {
    client: BlockingClient,
    caps: SharedCapabilities,
}

struct GrpcVolume {
    client: BlockingClient,
    id: u64,
}

impl SharedStore for GrpcStore {
    fn capabilities(&self) -> SharedCapabilities {
        self.caps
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
