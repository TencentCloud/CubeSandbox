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

//! Loads one shared-fs-so plugin. The exported symbol is
//! `cubestor_shared_plugin_v1`. A process holds one plugin at a time.

use std::ffi::{CStr, CString};
use std::fs;
use std::io;
use std::os::raw::{c_char, c_int, c_void};
use std::path::Path;
use std::sync::{Arc, Mutex};

use crate::backend::overlay::format::{valid_export_name, valid_storage_name};
use crate::backend::overlay::shared::{SharedCapabilities, SharedStore, SharedVolume};
use crate::core::{Error, Result};

pub const SHARED_PLUGIN_ABI: u32 = 1;
pub const SHARED_CAP_FALLBACK: u32 = 1;
pub const SHARED_CAP_FAST_CLONE: u32 = 1 << 2;

#[repr(C)]
struct PluginV1 {
    abi_version: u32,
    init: Option<unsafe extern "C" fn(*const c_char, *mut c_char, usize) -> c_int>,
    shutdown: Option<unsafe extern "C" fn()>,
    capabilities: Option<unsafe extern "C" fn(*mut u32) -> c_int>,
    list_volumes: Option<unsafe extern "C" fn(ListCallback, *mut c_void) -> c_int>,
    open_volume: Option<
        unsafe extern "C" fn(*const c_char, c_int, *mut *mut c_void, *mut c_char, usize) -> c_int,
    >,
    read_at: Option<unsafe extern "C" fn(*mut c_void, u64, *mut u8, usize) -> c_int>,
    write_at: Option<unsafe extern "C" fn(*mut c_void, u64, *const u8, usize) -> c_int>,
    get_size: Option<unsafe extern "C" fn(*mut c_void, *mut u64) -> c_int>,
    sync_data: Option<unsafe extern "C" fn(*mut c_void) -> c_int>,
    close_volume: Option<unsafe extern "C" fn(*mut c_void)>,
}

type ListCallback = unsafe extern "C" fn(*const c_char, *mut c_void) -> c_int;
type ExportFn = unsafe extern "C" fn(*mut *const PluginV1) -> c_int;

#[repr(C)]
struct ControlV1 {
    abi_version: u32,
    create_volume: Option<
        unsafe extern "C" fn(*const c_char, u64, *mut *mut c_void, *mut c_char, usize) -> c_int,
    >,
    remove_volume:
        Option<unsafe extern "C" fn(*const c_char, *mut c_int, *mut c_char, usize) -> c_int>,
    set_size: Option<unsafe extern "C" fn(*mut c_void, u64) -> c_int>,
    lock_exclusive: Option<unsafe extern "C" fn(*mut c_void, c_int) -> c_int>,
    unlock: Option<unsafe extern "C" fn(*mut c_void) -> c_int>,
    zero_range: Option<unsafe extern "C" fn(*mut c_void, u64, u64) -> c_int>,
    sync_namespace: Option<unsafe extern "C" fn() -> c_int>,
}

type ControlExportFn = unsafe extern "C" fn(*mut *const ControlV1) -> c_int;

#[repr(C)]
struct CloneV1 {
    abi_version: u32,
    clone_volume:
        Option<unsafe extern "C" fn(*const c_char, *const c_char, *mut c_char, usize) -> c_int>,
}

type CloneExportFn = unsafe extern "C" fn(*mut *const CloneV1) -> c_int;

type RenameFn = unsafe extern "C" fn(*const c_char, *const c_char, *mut c_char, usize) -> c_int;

#[repr(C)]
struct RenameV1 {
    abi_version: u32,
    rename_volume_noreplace: Option<RenameFn>,
}

type RenameExportFn = unsafe extern "C" fn(*mut *const RenameV1) -> c_int;

#[repr(C)]
struct LinkV1 {
    abi_version: u32,
    link_volume:
        Option<unsafe extern "C" fn(*const c_char, *const c_char, *mut c_char, usize) -> c_int>,
    materialize_volume: Option<unsafe extern "C" fn(*const c_char, *mut c_char, usize) -> c_int>,
}

type LinkExportFn = unsafe extern "C" fn(*mut *const LinkV1) -> c_int;

static LOADED: Mutex<Option<String>> = Mutex::new(None);

struct PluginStore {
    lifetime: Arc<PluginLifetime>,
    caps: u32,
}

struct PluginLifetime {
    library: *mut c_void,
    vtable: *const PluginV1,
    control: *const ControlV1,
    clone: *const CloneV1,
    rename: Option<RenameFn>,
    link: *const LinkV1,
}

struct PluginVolume {
    lifetime: Arc<PluginLifetime>,
    raw: *mut c_void,
}

// SAFETY: The loaded C plugin vtable and opaque volume handles are required by
// the v1 plugin ABI to be thread-safe for concurrent volume calls, and
// `PluginLifetime` keeps the shared object mapped until all `PluginStore` and
// `PluginVolume` instances are dropped.
unsafe impl Send for PluginStore {}
unsafe impl Sync for PluginStore {}
unsafe impl Send for PluginLifetime {}
unsafe impl Sync for PluginLifetime {}
unsafe impl Send for PluginVolume {}
unsafe impl Sync for PluginVolume {}

/// Load `path` and call its `init` with `config`. A second load fails until
/// the first store is dropped.
pub fn load_shared_plugin(path: &Path, config: &str) -> Result<Arc<dyn SharedStore>> {
    let canonical = fs::canonicalize(path).map_err(|e| Error::from_io("open shared plugin", e))?;
    let key = canonical.to_string_lossy().into_owned();
    let mut loaded = LOADED.lock().unwrap_or_else(|err| err.into_inner());
    if loaded.is_some() {
        return Err(Error::ebusy("shared plugin is already loaded"));
    }
    let store = PluginStore::open(&canonical, config)?;
    *loaded = Some(key);
    Ok(Arc::new(store))
}

impl PluginStore {
    fn open(path: &Path, config: &str) -> Result<Self> {
        let c_path = CString::new(path.to_string_lossy().as_bytes())
            .map_err(|_| Error::einval("shared plugin path contains NUL"))?;
        // SAFETY: Clears any prior thread-local dlerror state before `dlopen`.
        unsafe { libc::dlerror() };
        // SAFETY: `c_path` is a valid NUL-terminated path string.
        let library = unsafe { libc::dlopen(c_path.as_ptr(), libc::RTLD_NOW | libc::RTLD_LOCAL) };
        if library.is_null() {
            return Err(Error::einval(dl_error("dlopen shared plugin")));
        }
        // SAFETY: `library` is a non-null handle returned by `dlopen` above and
        // stays mapped for the duration of `load_vtable` (or closed on error).
        let loaded = match unsafe { load_vtable(library, config) } {
            Ok(store) => store,
            Err(err) => {
                // SAFETY: `load_vtable` failed and released any plugin state;
                // no live references into `library` remain.
                unsafe { libc::dlclose(library) };
                return Err(err);
            }
        };
        Ok(loaded)
    }
}

/// # Safety
/// `library` must be a valid non-null handle returned by `libc::dlopen` that
/// remains loaded for the lifetime of the returned `PluginStore`.
unsafe fn load_vtable(library: *mut c_void, config: &str) -> Result<PluginStore> {
    let symbol = CString::new("cubestor_shared_plugin_v1").unwrap();
    libc::dlerror();
    let export = libc::dlsym(library, symbol.as_ptr());
    if export.is_null() || !dl_error_clear() {
        return Err(Error::einval(dl_error("shared plugin symbol")));
    }
    let export: ExportFn = std::mem::transmute(export);
    let mut vtable: *const PluginV1 = std::ptr::null();
    let rc = export(&mut vtable);
    if rc != 0 || vtable.is_null() {
        return Err(Error::new(
            if rc == 0 { libc::EINVAL } else { rc },
            "shared plugin did not return a vtable",
        ));
    }
    if (*vtable).abi_version != SHARED_PLUGIN_ABI {
        return Err(Error::einval(format!(
            "shared plugin abi {} is not supported",
            (*vtable).abi_version
        )));
    }
    for missing in [
        (*vtable).init.is_none(),
        (*vtable).shutdown.is_none(),
        (*vtable).capabilities.is_none(),
        (*vtable).list_volumes.is_none(),
        (*vtable).open_volume.is_none(),
        (*vtable).read_at.is_none(),
        (*vtable).write_at.is_none(),
        (*vtable).get_size.is_none(),
        (*vtable).sync_data.is_none(),
        (*vtable).close_volume.is_none(),
    ] {
        if missing {
            return Err(Error::einval("shared plugin vtable is incomplete"));
        }
    }
    let c_config = CString::new(config.as_bytes())
        .map_err(|_| Error::einval("shared plugin config contains NUL"))?;
    let mut err = [0u8; 256];
    let rc = (*vtable).init.unwrap()(
        c_config.as_ptr(),
        err.as_mut_ptr() as *mut c_char,
        err.len(),
    );
    if rc != 0 {
        (*vtable).shutdown.unwrap()();
        return Err(Error::new(rc, plugin_message(&err, "shared plugin init")));
    }
    let mut caps = 0u32;
    let rc = (*vtable).capabilities.unwrap()(&mut caps);
    if rc != 0 {
        (*vtable).shutdown.unwrap()();
        return Err(Error::new(rc, "shared plugin capabilities"));
    }
    let control = match load_control(library) {
        Ok(control) => control,
        Err(err) => {
            (*vtable).shutdown.unwrap()();
            return Err(err);
        }
    };
    let clone = match load_clone(library) {
        Ok(clone) => clone,
        Err(err) => {
            (*vtable).shutdown.unwrap()();
            return Err(err);
        }
    };
    let rename = match load_rename(library) {
        Ok(rename) => rename,
        Err(err) => {
            (*vtable).shutdown.unwrap()();
            return Err(err);
        }
    };
    let link = match load_link(library) {
        Ok(link) => link,
        Err(err) => {
            (*vtable).shutdown.unwrap()();
            return Err(err);
        }
    };
    Ok(PluginStore {
        lifetime: Arc::new(PluginLifetime {
            library,
            vtable,
            control,
            clone,
            rename,
            link,
        }),
        caps,
    })
}

/// # Safety
/// `library` must be a valid non-null handle returned by `libc::dlopen`.
unsafe fn load_control(library: *mut c_void) -> Result<*const ControlV1> {
    let symbol = CString::new("cubestor_shared_plugin_control_v1").unwrap();
    libc::dlerror();
    let export = libc::dlsym(library, symbol.as_ptr());
    if export.is_null() || !dl_error_clear() {
        return Ok(std::ptr::null());
    }
    let export: ControlExportFn = std::mem::transmute(export);
    let mut vtable: *const ControlV1 = std::ptr::null();
    let rc = export(&mut vtable);
    if rc != 0 || vtable.is_null() {
        return Err(Error::new(
            if rc == 0 { libc::EINVAL } else { rc },
            "shared plugin did not return a control vtable",
        ));
    }
    if (*vtable).abi_version != 1 {
        return Err(Error::einval(format!(
            "shared plugin control abi {} is not supported",
            (*vtable).abi_version
        )));
    }
    for missing in [
        (*vtable).create_volume.is_none(),
        (*vtable).remove_volume.is_none(),
        (*vtable).set_size.is_none(),
        (*vtable).lock_exclusive.is_none(),
        (*vtable).unlock.is_none(),
        (*vtable).zero_range.is_none(),
        (*vtable).sync_namespace.is_none(),
    ] {
        if missing {
            return Err(Error::einval("shared plugin control vtable is incomplete"));
        }
    }
    Ok(vtable)
}

/// # Safety
/// `library` must be a valid non-null handle returned by `libc::dlopen`.
unsafe fn load_clone(library: *mut c_void) -> Result<*const CloneV1> {
    let symbol = CString::new("cubestor_shared_plugin_clone_v1").unwrap();
    libc::dlerror();
    let export = libc::dlsym(library, symbol.as_ptr());
    if export.is_null() || !dl_error_clear() {
        return Ok(std::ptr::null());
    }
    let export: CloneExportFn = std::mem::transmute(export);
    let mut vtable: *const CloneV1 = std::ptr::null();
    let rc = export(&mut vtable);
    if rc != 0 || vtable.is_null() {
        return Err(Error::new(
            if rc == 0 { libc::EINVAL } else { rc },
            "shared plugin did not return a clone vtable",
        ));
    }
    if (*vtable).abi_version != 1 {
        return Err(Error::einval(format!(
            "shared plugin clone abi {} is not supported",
            (*vtable).abi_version
        )));
    }
    if (*vtable).clone_volume.is_none() {
        return Err(Error::einval("shared plugin clone vtable is incomplete"));
    }
    Ok(vtable)
}

/// # Safety
/// `library` must be a live `dlopen` handle and remain loaded while the function is used.
unsafe fn load_rename(library: *mut c_void) -> Result<Option<RenameFn>> {
    libc::dlerror();
    let export = libc::dlsym(library, c"cubestor_shared_plugin_rename_v1".as_ptr());
    if !dl_error_clear() || export.is_null() {
        return Ok(None);
    }
    let export: RenameExportFn = std::mem::transmute(export);
    let mut vtable: *const RenameV1 = std::ptr::null();
    let rc = export(&mut vtable);
    if rc != 0 || vtable.is_null() {
        return Err(Error::new(
            if rc == 0 { libc::EINVAL } else { rc },
            "shared plugin did not return a rename vtable",
        ));
    }
    if (*vtable).abi_version != 1 {
        return Err(Error::einval(format!(
            "shared plugin rename abi {} is not supported",
            (*vtable).abi_version
        )));
    }
    let rename = (*vtable)
        .rename_volume_noreplace
        .ok_or_else(|| Error::einval("shared plugin rename vtable is incomplete"))?;
    Ok(Some(rename))
}

/// # Safety
/// `library` must be a valid non-null handle returned by `libc::dlopen`.
unsafe fn load_link(library: *mut c_void) -> Result<*const LinkV1> {
    let symbol = CString::new("cubestor_shared_plugin_link_v1").unwrap();
    libc::dlerror();
    let export = libc::dlsym(library, symbol.as_ptr());
    if export.is_null() || !dl_error_clear() {
        return Ok(std::ptr::null());
    }
    let export: LinkExportFn = std::mem::transmute(export);
    let mut vtable: *const LinkV1 = std::ptr::null();
    let rc = export(&mut vtable);
    if rc != 0 || vtable.is_null() {
        return Err(Error::new(
            if rc == 0 { libc::EINVAL } else { rc },
            "shared plugin did not return a link vtable",
        ));
    }
    if (*vtable).abi_version != 1 {
        return Err(Error::einval(format!(
            "shared plugin link abi {} is not supported",
            (*vtable).abi_version
        )));
    }
    if (*vtable).link_volume.is_none() || (*vtable).materialize_volume.is_none() {
        return Err(Error::einval("shared plugin link vtable is incomplete"));
    }
    Ok(vtable)
}

fn dl_error_clear() -> bool {
    // SAFETY: `dlerror` returns a thread-local C string pointer or NULL.
    unsafe { libc::dlerror().is_null() }
}

fn dl_error(context: &str) -> String {
    // SAFETY: `dlerror` returns a thread-local NUL-terminated error string or NULL.
    let message = unsafe { libc::dlerror() };
    if message.is_null() {
        return context.to_string();
    }
    // SAFETY: `message` is non-null and valid until the next dl* call on this thread.
    let text = unsafe { CStr::from_ptr(message) }.to_string_lossy();
    format!("{context}: {text}")
}

fn plugin_message(buf: &[u8], context: &str) -> String {
    let end = buf.iter().position(|byte| *byte == 0).unwrap_or(buf.len());
    let text = String::from_utf8_lossy(&buf[..end]);
    if text.is_empty() {
        context.to_string()
    } else {
        format!("{context}: {text}")
    }
}

fn rename_component(name: &str) -> Result<CString> {
    // Unlike exports, either storage name may be an internal import stage.
    if !valid_storage_name(name) {
        return Err(Error::einval("invalid shared volume name"));
    }
    CString::new(name).map_err(|_| Error::einval("invalid shared volume name"))
}

/// # Safety
/// `name` must be a valid NUL-terminated C string when non-null, and
/// `user_data` must be a valid `*mut Vec<String>` passed by `PluginStore::list_volumes`.
unsafe extern "C" fn collect_volume_name(name: *const c_char, user_data: *mut c_void) -> c_int {
    if name.is_null() || user_data.is_null() {
        return libc::EINVAL;
    }
    let Ok(name) = CStr::from_ptr(name).to_str() else {
        return 0;
    };
    if !valid_export_name(name) {
        return 0;
    }
    let names = &mut *(user_data as *mut Vec<String>);
    names.push(name.to_string());
    0
}

impl Drop for PluginLifetime {
    fn drop(&mut self) {
        // SAFETY: `PluginLifetime` is held by `Arc` in `PluginStore` and every
        // `PluginVolume`, so `drop` runs only after all volumes have closed.
        unsafe {
            if let Some(shutdown) = (*self.vtable).shutdown {
                shutdown();
            }
            libc::dlclose(self.library);
        }
        let mut loaded = LOADED.lock().unwrap_or_else(|err| err.into_inner());
        *loaded = None;
    }
}

impl SharedStore for PluginStore {
    fn capabilities(&self) -> SharedCapabilities {
        SharedCapabilities {
            shared_fallback: self.caps & SHARED_CAP_FALLBACK != 0,
            fast_clone: (self.caps & SHARED_CAP_FAST_CLONE != 0) && !self.lifetime.link.is_null(),
        }
    }

    fn open_volume(&self, name: &str, writable: bool) -> Result<Box<dyn SharedVolume>> {
        let c_name = CString::new(name.as_bytes())
            .map_err(|_| Error::einval(format!("invalid shared volume name {name}")))?;
        let mut raw: *mut c_void = std::ptr::null_mut();
        let mut err = [0u8; 256];
        // SAFETY: `vtable` was validated at load time and stays alive via
        // `self.lifetime`; `c_name`, `raw`, and `err` are valid for the call.
        let rc = unsafe {
            (*self.lifetime.vtable).open_volume.unwrap()(
                c_name.as_ptr(),
                if writable { 1 } else { 0 },
                &mut raw,
                err.as_mut_ptr() as *mut c_char,
                err.len(),
            )
        };
        if rc != 0 || raw.is_null() {
            return Err(Error::new(
                if rc == 0 { libc::EIO } else { rc },
                plugin_message(&err, &format!("open shared {name}")),
            ));
        }
        Ok(Box::new(PluginVolume {
            lifetime: Arc::clone(&self.lifetime),
            raw,
        }))
    }

    fn create_volume(&self, name: &str, len: u64) -> Result<Box<dyn SharedVolume>> {
        let create = control_fn(self.lifetime.control, |control| control.create_volume)
            .ok_or_else(|| Error::enotsup("shared plugin cannot create volumes"))?;
        let c_name = CString::new(name.as_bytes())
            .map_err(|_| Error::einval(format!("invalid shared volume name {name}")))?;
        let mut raw: *mut c_void = std::ptr::null_mut();
        let mut err = [0u8; 256];
        // SAFETY: `create` came from the validated control vtable backed by
        // `self.lifetime`; pointer arguments remain valid for the call.
        let rc = unsafe {
            create(
                c_name.as_ptr(),
                len,
                &mut raw,
                err.as_mut_ptr() as *mut c_char,
                err.len(),
            )
        };
        if rc != 0 || raw.is_null() {
            return Err(Error::new(
                if rc == 0 { libc::EIO } else { rc },
                plugin_message(&err, &format!("create shared {name}")),
            ));
        }
        Ok(Box::new(PluginVolume {
            lifetime: Arc::clone(&self.lifetime),
            raw,
        }))
    }

    fn remove_volume(&self, name: &str) -> Result<bool> {
        let remove = control_fn(self.lifetime.control, |control| control.remove_volume)
            .ok_or_else(|| Error::enotsup("shared plugin cannot remove volumes"))?;
        let c_name = CString::new(name.as_bytes())
            .map_err(|_| Error::einval(format!("invalid shared volume name {name}")))?;
        let mut removed = 0;
        let mut err = [0u8; 256];
        // SAFETY: `remove` came from the validated control vtable backed by
        // `self.lifetime`; `c_name`, `removed`, and `err` are valid for the call.
        let rc = unsafe {
            remove(
                c_name.as_ptr(),
                &mut removed,
                err.as_mut_ptr() as *mut c_char,
                err.len(),
            )
        };
        if rc != 0 {
            return Err(Error::new(
                rc,
                plugin_message(&err, &format!("remove shared {name}")),
            ));
        }
        Ok(removed != 0)
    }

    fn clone_volume(&self, src: &str, dst: &str) -> Result<()> {
        if self.lifetime.clone.is_null() {
            return Err(Error::enotsup("shared plugin cannot clone volumes"));
        }
        // SAFETY: `clone` was validated at load time and stays alive via `self.lifetime`.
        let clone_fn = unsafe { (*self.lifetime.clone).clone_volume }
            .ok_or_else(|| Error::enotsup("shared plugin cannot clone volumes"))?;
        let c_src = CString::new(src.as_bytes())
            .map_err(|_| Error::einval(format!("invalid shared volume name {src}")))?;
        let c_dst = CString::new(dst.as_bytes())
            .map_err(|_| Error::einval(format!("invalid shared volume name {dst}")))?;
        let mut err = [0u8; 256];
        // SAFETY: `clone_fn` came from the validated clone vtable backed by
        // `self.lifetime`; pointer arguments remain valid for the call.
        let rc = unsafe {
            clone_fn(
                c_src.as_ptr(),
                c_dst.as_ptr(),
                err.as_mut_ptr() as *mut c_char,
                err.len(),
            )
        };
        if rc != 0 {
            return Err(Error::new(
                rc,
                plugin_message(&err, &format!("clone shared {src} -> {dst}")),
            ));
        }
        Ok(())
    }

    fn supports_rename_noreplace(&self) -> bool {
        self.lifetime.rename.is_some()
    }

    fn rename_volume_noreplace(&self, src: &str, dst: &str) -> Result<()> {
        let rename = self
            .lifetime
            .rename
            .ok_or_else(|| Error::enotsup("shared plugin cannot atomically rename volumes"))?;
        let c_src = rename_component(src)?;
        let c_dst = rename_component(dst)?;
        let mut err = [0u8; 256];
        // SAFETY: `self.lifetime` keeps the validated function mapped; both
        // names and the writable error buffer are valid until the call returns.
        let rc = unsafe {
            rename(
                c_src.as_ptr(),
                c_dst.as_ptr(),
                err.as_mut_ptr() as *mut c_char,
                err.len(),
            )
        };
        if rc != 0 {
            return Err(Error::new(
                rc,
                plugin_message(&err, &format!("rename shared {src} -> {dst}")),
            ));
        }
        Ok(())
    }

    fn link_volume(&self, src: &str, dst: &str) -> Result<()> {
        if self.lifetime.link.is_null() {
            return Err(Error::enotsup("shared plugin cannot hard-link volumes"));
        }
        // SAFETY: `link` was validated at load time and stays alive via `self.lifetime`.
        let link_fn = unsafe { (*self.lifetime.link).link_volume }
            .ok_or_else(|| Error::enotsup("shared plugin cannot hard-link volumes"))?;
        let c_src = CString::new(src.as_bytes())
            .map_err(|_| Error::einval(format!("invalid shared volume name {src}")))?;
        let c_dst = CString::new(dst.as_bytes())
            .map_err(|_| Error::einval(format!("invalid shared volume name {dst}")))?;
        let mut err = [0u8; 256];
        // SAFETY: `link_fn` came from the validated link vtable backed by
        // `self.lifetime`; pointer arguments remain valid for the call.
        let rc = unsafe {
            link_fn(
                c_src.as_ptr(),
                c_dst.as_ptr(),
                err.as_mut_ptr() as *mut c_char,
                err.len(),
            )
        };
        if rc != 0 {
            return Err(Error::new(
                rc,
                plugin_message(&err, &format!("link shared {src} -> {dst}")),
            ));
        }
        Ok(())
    }

    fn materialize_volume(&self, name: &str) -> Result<()> {
        if self.lifetime.link.is_null() {
            return Err(Error::enotsup("shared plugin cannot materialize volumes"));
        }
        // SAFETY: `link` was validated at load time and stays alive via `self.lifetime`.
        let mat_fn = unsafe { (*self.lifetime.link).materialize_volume }
            .ok_or_else(|| Error::enotsup("shared plugin cannot materialize volumes"))?;
        let c_name = CString::new(name.as_bytes())
            .map_err(|_| Error::einval(format!("invalid shared volume name {name}")))?;
        let mut err = [0u8; 256];
        // SAFETY: `mat_fn` came from the validated link vtable backed by
        // `self.lifetime`; pointer arguments remain valid for the call.
        let rc = unsafe { mat_fn(c_name.as_ptr(), err.as_mut_ptr() as *mut c_char, err.len()) };
        if rc != 0 {
            return Err(Error::new(
                rc,
                plugin_message(&err, &format!("materialize shared {name}")),
            ));
        }
        Ok(())
    }

    fn sync_namespace(&self) -> Result<()> {
        let sync = control_fn(self.lifetime.control, |control| control.sync_namespace)
            .ok_or_else(|| Error::enotsup("shared plugin cannot sync its namespace"))?;
        // SAFETY: `sync` came from the validated control vtable backed by `self.lifetime`.
        let rc = unsafe { sync() };
        if rc != 0 {
            return Err(Error::new(rc, "sync shared plugin namespace"));
        }
        Ok(())
    }

    fn list_volumes(&self) -> Result<Vec<String>> {
        let mut names = Vec::new();
        // SAFETY: `vtable` is kept alive by `self.lifetime`, and `names` is
        // exclusively borrowed for the synchronous callback invocation.
        let rc = unsafe {
            (*self.lifetime.vtable).list_volumes.unwrap()(
                collect_volume_name,
                &mut names as *mut Vec<String> as *mut c_void,
            )
        };
        if rc != 0 {
            return Err(Error::new(rc, "list shared plugin volumes"));
        }
        names.sort();
        names.dedup();
        Ok(names)
    }
}

impl SharedVolume for PluginVolume {
    fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
        // SAFETY: `self.raw` is a live handle owned by `self` and `buf` is
        // writable for `buf.len()` bytes during the call.
        let rc = unsafe {
            (*self.lifetime.vtable).read_at.unwrap()(self.raw, offset, buf.as_mut_ptr(), buf.len())
        };
        plugin_rc(rc)
    }

    fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
        // SAFETY: `self.raw` is a live handle owned by `self` and `buf` is
        // readable for `buf.len()` bytes during the call.
        let rc = unsafe {
            (*self.lifetime.vtable).write_at.unwrap()(self.raw, offset, buf.as_ptr(), buf.len())
        };
        plugin_rc(rc)
    }

    fn get_size(&self) -> io::Result<u64> {
        let mut out = 0u64;
        // SAFETY: `self.raw` is a live handle and `out` is a valid writable pointer.
        let rc = unsafe { (*self.lifetime.vtable).get_size.unwrap()(self.raw, &mut out) };
        plugin_rc(rc)?;
        Ok(out)
    }

    fn sync_data(&self) -> io::Result<()> {
        // SAFETY: `self.raw` is a live handle owned by `self`.
        let rc = unsafe { (*self.lifetime.vtable).sync_data.unwrap()(self.raw) };
        plugin_rc(rc)
    }

    fn set_size(&self, size_bytes: u64) -> io::Result<()> {
        let set_size = control_fn(self.lifetime.control, |control| control.set_size)
            .ok_or_else(|| io::Error::from_raw_os_error(libc::ENOTSUP))?;
        // SAFETY: `self.raw` is a live handle and `set_size` is backed by `self.lifetime`.
        plugin_rc(unsafe { set_size(self.raw, size_bytes) })
    }

    fn lock_exclusive(&self, nonblock: bool) -> io::Result<bool> {
        let lock = control_fn(self.lifetime.control, |control| control.lock_exclusive)
            .ok_or_else(|| io::Error::from_raw_os_error(libc::ENOTSUP))?;
        // SAFETY: `self.raw` is a live handle and `lock` is backed by `self.lifetime`.
        let rc = unsafe { lock(self.raw, if nonblock { 1 } else { 0 }) };
        if rc == 0 {
            return Ok(true);
        }
        if nonblock && rc == libc::EAGAIN {
            return Ok(false);
        }
        Err(io::Error::from_raw_os_error(rc))
    }

    fn unlock(&self) -> io::Result<()> {
        let unlock = control_fn(self.lifetime.control, |control| control.unlock)
            .ok_or_else(|| io::Error::from_raw_os_error(libc::ENOTSUP))?;
        // SAFETY: `self.raw` is a live handle and `unlock` is backed by `self.lifetime`.
        plugin_rc(unsafe { unlock(self.raw) })
    }

    fn zero_range(&self, offset: u64, len: u64) -> io::Result<()> {
        let zero = control_fn(self.lifetime.control, |control| control.zero_range)
            .ok_or_else(|| io::Error::from_raw_os_error(libc::ENOTSUP))?;
        // SAFETY: `self.raw` is a live handle and `zero` is backed by `self.lifetime`.
        plugin_rc(unsafe { zero(self.raw, offset, len) })
    }
}

fn control_fn<T>(
    control: *const ControlV1,
    pick: impl FnOnce(&ControlV1) -> Option<T>,
) -> Option<T> {
    if control.is_null() {
        None
    } else {
        // SAFETY: Non-null `control` was validated in `load_control` and stays
        // valid for the lifetime of the loaded shared object.
        pick(unsafe { &*control })
    }
}

impl Drop for PluginVolume {
    fn drop(&mut self) {
        // SAFETY: `self.raw` was created by `open_volume`/`create_volume` and
        // is closed once here while `self.lifetime` keeps the plugin mapped.
        unsafe {
            if let Some(close_volume) = (*self.lifetime.vtable).close_volume {
                close_volume(self.raw);
            }
        }
    }
}

fn plugin_rc(rc: c_int) -> io::Result<()> {
    if rc == 0 {
        Ok(())
    } else {
        Err(io::Error::from_raw_os_error(rc))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::backend::overlay::format::{CubestorInfo, CUBESTOR_HEADER_SIZE};
    use std::sync::Mutex as TestMutex;
    use std::time::{SystemTime, UNIX_EPOCH};

    static TEST_LOCK: TestMutex<()> = TestMutex::new(());

    fn plugin_library() -> std::path::PathBuf {
        build_plugin_library(false)
    }

    fn build_plugin_library(legacy: bool) -> std::path::PathBuf {
        use std::io::Write;

        let target = std::env::var_os("CARGO_TARGET_DIR")
            .map(std::path::PathBuf::from)
            .unwrap_or_else(|| std::path::PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("target"));
        let profile = std::env::var("PROFILE").unwrap_or_else(|_| "debug".to_string());
        let deps = target.join(profile).join("deps").canonicalize().unwrap();
        let libc_rlib = fs::read_dir(&deps)
            .unwrap_or_else(|error| panic!("read {}: {error}", deps.display()))
            .filter_map(|entry| entry.ok())
            .map(|entry| entry.path())
            .filter(|path| {
                let name = path
                    .file_name()
                    .and_then(|name| name.to_str())
                    .unwrap_or("");
                name.starts_with("liblibc-") && name.ends_with(".rlib")
            })
            .max_by_key(|path| {
                fs::metadata(path)
                    .and_then(|m| m.modified())
                    .unwrap_or(std::time::UNIX_EPOCH)
            })
            .unwrap_or_else(|| panic!("libc rlib not found in {}", deps.display()));
        let output = deps.join(if legacy {
            "libcubestor_shared_fs_so_legacy.so"
        } else {
            "libcubestor_shared_fs_so.so"
        });
        let source = std::path::PathBuf::from(env!("CARGO_MANIFEST_DIR"))
            .join("plugins/shared-fs-so/src/lib.rs");
        let mut rustc = std::process::Command::new("rustc");
        rustc
            .arg("--edition=2021")
            .arg("--crate-name=cubestor_shared_fs_so")
            .arg("--crate-type=cdylib")
            .arg("-C")
            .arg("opt-level=0")
            .arg("--extern")
            .arg(format!("libc={}", libc_rlib.display()))
            .arg("-o")
            .arg(&output);
        let status = if legacy {
            // Build a real SO without the optional symbol or stage filtering,
            // leaving the reference plugin's production build unchanged.
            let code = fs::read_to_string(&source)
                .unwrap()
                .replace("cubestor_shared_plugin_rename_v1", "unused_rename_v1")
                .replace(".import.", ".unused.");
            let mut child = rustc
                .current_dir(source.parent().unwrap())
                .arg("-")
                .stdin(std::process::Stdio::piped())
                .spawn()
                .unwrap();
            child
                .stdin
                .take()
                .unwrap()
                .write_all(code.as_bytes())
                .unwrap();
            child.wait().unwrap()
        } else {
            rustc
                .arg(&source)
                .status()
                .expect("run rustc for the shared storage plugin")
        };
        assert!(status.success(), "shared storage plugin failed to build");
        output
    }

    #[test]
    fn rename_noreplace_publishes_stages_and_preserves_existing_targets() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|err| err.into_inner());
        let library = plugin_library();
        let dir = make_fixture("rename");
        let store = load_shared_plugin(&library, &dir.to_string_lossy()).unwrap();
        assert!(store.supports_rename_noreplace());
        let stage = ".import.stage";
        let volume = store.create_volume(stage, 4).unwrap();
        volume.write_at(0, b"data").unwrap();
        drop(volume);
        assert!(!store.list_volumes().unwrap().iter().any(|n| n == stage));
        for invalid in ["", ".", "..", "a/b", "a\0b", &"x".repeat(256)] {
            for (src, dst) in [(invalid, "published"), (stage, invalid)] {
                let err = store.rename_volume_noreplace(src, dst).unwrap_err();
                assert_eq!(err.errno, libc::EINVAL);
            }
        }
        let before = fs::read(dir.join("vol")).unwrap();
        let err = store.rename_volume_noreplace(stage, "vol").unwrap_err();
        assert_eq!(err.errno, libc::EEXIST);
        assert_eq!(fs::read(dir.join("vol")).unwrap(), before);
        assert_eq!(fs::read(dir.join(stage)).unwrap(), b"data");
        store.rename_volume_noreplace(stage, "published").unwrap();
        assert!(!dir.join(stage).exists());
        assert_eq!(fs::read(dir.join("published")).unwrap(), b"data");
        store.rename_volume_noreplace("published", stage).unwrap();
        assert!(store.remove_volume(stage).unwrap());
        drop(store);
        fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn legacy_plugin_without_rename_still_loads_and_hides_stages() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|err| err.into_inner());
        let library = build_plugin_library(true);
        let dir = make_fixture("legacy");
        let store = load_shared_plugin(&library, &dir.to_string_lossy()).unwrap();
        assert!(!store.supports_rename_noreplace());
        let stage = ".import.stage";
        drop(store.create_volume(stage, 4).unwrap());
        let names = store.list_volumes().unwrap();
        assert!(names.iter().any(|n| n == "vol"));
        assert!(!names.iter().any(|n| n == stage));
        let err = store
            .rename_volume_noreplace(stage, "published")
            .unwrap_err();
        assert_eq!(err.errno, libc::ENOTSUP);
        assert!(!dir.join("published").exists());
        assert!(store.remove_volume(stage).unwrap());
        drop(store);
        fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn plugin_opens_reads_lists_and_rejects_a_second_load() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|err| err.into_inner());
        let library = plugin_library();
        let stamp = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("cubestor-plugin-{stamp}"));
        fs::create_dir_all(&dir).unwrap();
        let bogus = dir.join("not-a-plugin");
        fs::write(&bogus, b"not a shared plugin").unwrap();
        let missing = load_shared_plugin(&bogus, &dir.to_string_lossy());
        assert!(missing.is_err(), "a non-plugin file must fail to load");

        let mut info = CubestorInfo::new_empty(4 * 1024 * 1024, "vol", "").unwrap();
        info.last_sync_time = 10;
        let mut header = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut header);
        fs::write(dir.join("vol"), header).unwrap();

        let store = load_shared_plugin(&library, &dir.to_string_lossy()).unwrap();
        match load_shared_plugin(&library, &dir.to_string_lossy()) {
            Err(error) => assert_eq!(error.errno, libc::EBUSY),
            Ok(_) => panic!("second shared plugin load succeeded"),
        }

        let volume = store.open_volume("vol", true).unwrap();
        let mut got = [0u8; CUBESTOR_HEADER_SIZE];
        volume.read_at(0, &mut got).unwrap();
        let loaded = CubestorInfo::load(&got).unwrap();
        assert_eq!(loaded.last_sync_time, 10);
        assert_eq!(
            store.list_volumes().unwrap(),
            vec!["not-a-plugin".to_string(), "vol".to_string()]
        );
        assert_eq!(
            store.list_volumes().unwrap(),
            vec!["not-a-plugin".to_string(), "vol".to_string()]
        );

        let again = store.open_volume("vol", false).unwrap();
        again.read_at(0, &mut got).unwrap();
        assert_eq!(CubestorInfo::load(&got).unwrap().last_sync_time, 10);
        drop(again);
        drop(store);

        assert!(volume.get_size().unwrap() >= CUBESTOR_HEADER_SIZE as u64);
        drop(volume);

        let reloaded = load_shared_plugin(&library, &dir.to_string_lossy()).unwrap();
        drop(reloaded);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn builtin_so_and_grpc_share_the_file_contract() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|err| err.into_inner());
        let library = plugin_library();
        let mut problems = Vec::new();
        let mut backslash = Vec::new();
        for (label, open_store) in [
            ("builtin", StoreKind::Builtin),
            ("so", StoreKind::So),
            ("grpc", StoreKind::Grpc),
        ] {
            let fixture = make_fixture(label);
            let store: std::sync::Arc<dyn SharedStore> = match open_store {
                StoreKind::Builtin => std::sync::Arc::new(
                    crate::backend::overlay::shared::DirectoryShared::open(&fixture).unwrap(),
                ),
                StoreKind::So => load_shared_plugin(&library, &fixture.to_string_lossy()).unwrap(),
                StoreKind::Grpc => {
                    let endpoint = cubestor_shared_fs_grpc::spawn(&fixture).unwrap();
                    crate::plugins::shared_grpc::connect_shared_grpc(&endpoint).unwrap()
                }
            };
            let (found, slash) = probe_store(label, store.as_ref());
            problems.extend(found);
            backslash.push(slash);
            drop(store);
            let _ = fs::remove_dir_all(&fixture);
        }
        let same_backslash = backslash.windows(2).all(|pair| pair[0] == pair[1]);
        if !same_backslash {
            problems.push(format!(
                "backslash volume name is not handled the same way: {}",
                backslash.join(", ")
            ));
        }
        assert!(
            problems.is_empty(),
            "shared store contract failures:\n{}",
            problems.join("\n")
        );
    }

    #[test]
    fn control_plane_create_remove_and_resize() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|err| err.into_inner());
        let library = plugin_library();
        for (label, kind) in [
            ("builtin", StoreKind::Builtin),
            ("so", StoreKind::So),
            ("grpc", StoreKind::Grpc),
        ] {
            let stamp = SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap_or_default()
                .as_nanos();
            let dir = std::env::temp_dir().join(format!("cubestor-control-{label}-{stamp}"));
            fs::create_dir_all(&dir).unwrap();
            let store: std::sync::Arc<dyn SharedStore> = match kind {
                StoreKind::Builtin => std::sync::Arc::new(
                    crate::backend::overlay::shared::DirectoryShared::open(&dir).unwrap(),
                ),
                StoreKind::So => load_shared_plugin(&library, &dir.to_string_lossy()).unwrap(),
                StoreKind::Grpc => {
                    let endpoint = cubestor_shared_fs_grpc::spawn(&dir).unwrap();
                    crate::plugins::shared_grpc::connect_shared_grpc(&endpoint).unwrap()
                }
            };
            assert!(!store.remove_volume("newvol").unwrap());
            let volume = store.create_volume("newvol", 8192).unwrap();
            assert_eq!(volume.get_size().unwrap(), 8192);
            volume.write_at(4096, b"abcd").unwrap();
            assert!(volume.lock_exclusive(true).unwrap());
            volume.unlock().unwrap();
            volume.zero_range(4096, 4).unwrap();
            let mut got = [1u8; 4];
            volume.read_at(4096, &mut got).unwrap();
            assert_eq!(&got, &[0, 0, 0, 0]);
            volume.sync_data().unwrap();
            drop(volume);
            match store.create_volume("newvol", 4096) {
                Ok(_) => panic!("{label}: second create succeeded"),
                Err(error) => assert_eq!(error.errno, libc::EEXIST, "{label}: {}", error.message),
            }
            assert!(store.remove_volume("newvol").unwrap());
            assert!(!store.remove_volume("newvol").unwrap());
            store.sync_namespace().unwrap();
            assert!(!dir.join("newvol").exists());
            drop(store);
            let _ = fs::remove_dir_all(&dir);
        }
    }

    enum StoreKind {
        Builtin,
        So,
        Grpc,
    }

    fn make_fixture(label: &str) -> std::path::PathBuf {
        let stamp = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("cubestor-contract-{label}-{stamp}"));
        fs::create_dir_all(&dir).unwrap();
        let mut info = CubestorInfo::new_empty(4 * 1024 * 1024, "vol", "").unwrap();
        info.last_sync_time = 10;
        let mut header = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut header);
        fs::write(dir.join("vol"), header).unwrap();
        fs::write(dir.join("other"), header).unwrap();
        fs::create_dir(dir.join("subdir")).unwrap();
        std::os::unix::fs::symlink("vol", dir.join("linkvol")).unwrap();
        fs::write(dir.join("a\\b"), header).unwrap();
        dir
    }

    fn probe_store(label: &str, store: &dyn SharedStore) -> (Vec<String>, String) {
        let mut problems = Vec::new();
        let fail = |problems: &mut Vec<String>, message: String| {
            problems.push(format!("{label}: {message}"))
        };

        let caps = store.capabilities();
        if !caps.shared_fallback {
            fail(&mut problems, format!("capabilities fallback = {caps:?}"));
        }

        match store.list_volumes() {
            Ok(mut names) => {
                names.sort();
                let expected = ["a\\b", "linkvol", "other", "subdir", "vol"];
                if names != expected {
                    fail(
                        &mut problems,
                        format!("list_volumes {names:?}, expected {expected:?}"),
                    );
                }
            }
            Err(error) => fail(&mut problems, format!("list_volumes: {error}")),
        }

        match store.open_volume("missing", false) {
            Ok(_) => fail(&mut problems, "missing volume opened".into()),
            Err(error) if error.errno != libc::ENOENT => fail(
                &mut problems,
                format!("missing errno {}, want ENOENT", error.errno),
            ),
            Err(_) => {}
        }

        match store.open_volume("subdir", false) {
            Ok(_) => fail(&mut problems, "directory volume opened".into()),
            Err(error) if error.errno != libc::EINVAL => fail(
                &mut problems,
                format!("directory errno {}, want EINVAL", error.errno),
            ),
            Err(_) => {}
        }

        match store.open_volume("no/slash", false) {
            Ok(_) => fail(&mut problems, "slash name opened".into()),
            Err(error) if error.errno != libc::EINVAL => fail(
                &mut problems,
                format!("slash errno {}, want EINVAL", error.errno),
            ),
            Err(_) => {}
        }

        let long_name = "n".repeat(256);
        match store.open_volume(&long_name, false) {
            Ok(_) => fail(&mut problems, "overlong name opened".into()),
            Err(error) if error.errno != libc::EINVAL && error.errno != libc::ENAMETOOLONG => fail(
                &mut problems,
                format!("overlong errno {}, want EINVAL", error.errno),
            ),
            Err(_) => {}
        }

        let readonly = match store.open_volume("vol", false) {
            Ok(volume) => volume,
            Err(error) => {
                fail(&mut problems, format!("readonly open: {error}"));
                return (problems, "unopened".into());
            }
        };
        let mut got = [0u8; 8];
        if let Err(error) = readonly.read_at(72, &mut got) {
            fail(&mut problems, format!("header read: {error}"));
        } else if u64::from_ne_bytes(got) != 10 {
            fail(
                &mut problems,
                format!("last_sync_time {}", u64::from_ne_bytes(got)),
            );
        }
        if readonly.write_at(0, &[1, 2, 3, 4]).is_ok() {
            fail(&mut problems, "readonly write succeeded".into());
        }
        match readonly.get_size() {
            Ok(len) if len != CUBESTOR_HEADER_SIZE as u64 => {
                fail(&mut problems, format!("size {len}"))
            }
            Err(error) => fail(&mut problems, format!("size: {error}")),
            Ok(_) => {}
        }
        let mut past = [0u8; 8];
        match readonly.read_at(CUBESTOR_HEADER_SIZE as u64 - 4, &mut past) {
            Err(error) if error.raw_os_error() == Some(libc::EIO) => {}
            other => fail(&mut problems, format!("short read result {other:?}")),
        }
        drop(readonly);

        match store.open_volume("linkvol", false) {
            Ok(_) => fail(&mut problems, "symlink volume opened".into()),
            Err(error) if error.errno != libc::ELOOP => fail(
                &mut problems,
                format!("symlink errno {}, want ELOOP", error.errno),
            ),
            Err(_) => {}
        }

        let writable = match store.open_volume("vol", true) {
            Ok(volume) => volume,
            Err(error) => {
                fail(&mut problems, format!("writable open: {error}"));
                return (problems, "unopened".into());
            }
        };
        if let Err(error) = writable.write_at(CUBESTOR_HEADER_SIZE as u64, b"data") {
            fail(&mut problems, format!("write: {error}"));
        }
        let mut data = [0u8; 4];
        if let Err(error) = writable.read_at(CUBESTOR_HEADER_SIZE as u64, &mut data) {
            fail(&mut problems, format!("read back: {error}"));
        } else if &data != b"data" {
            fail(&mut problems, format!("read back {data:?}"));
        }
        if let Err(error) = writable.sync_data() {
            fail(&mut problems, format!("sync: {error}"));
        }
        drop(writable);

        let backslash = match store.open_volume("a\\b", true) {
            Ok(_) => "opened".to_string(),
            Err(error) => format!("errno {}", error.errno),
        };
        (problems, backslash)
    }

    #[test]
    fn clone_link_materialize_and_races_across_all_backends() {
        use std::os::unix::fs::MetadataExt;
        use std::sync::atomic::{AtomicBool, Ordering};
        use std::sync::Barrier;

        let _guard = TEST_LOCK.lock().unwrap_or_else(|err| err.into_inner());
        let library = plugin_library();
        for (label, kind) in [
            ("builtin", StoreKind::Builtin),
            ("so", StoreKind::So),
            ("grpc", StoreKind::Grpc),
        ] {
            let stamp = SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap_or_default()
                .as_nanos();
            let dir = std::env::temp_dir().join(format!("cubestor-link-{label}-{stamp}"));
            fs::create_dir_all(&dir).unwrap();
            let store: std::sync::Arc<dyn SharedStore> = match kind {
                StoreKind::Builtin => std::sync::Arc::new(
                    crate::backend::overlay::shared::DirectoryShared::open(&dir).unwrap(),
                ),
                StoreKind::So => load_shared_plugin(&library, &dir.to_string_lossy()).unwrap(),
                StoreKind::Grpc => {
                    let endpoint = cubestor_shared_fs_grpc::spawn(&dir).unwrap();
                    crate::plugins::shared_grpc::connect_shared_grpc(&endpoint).unwrap()
                }
            };

            // Seed a parent baseline file.
            assert!(
                store.capabilities().fast_clone,
                "{label}: store must advertise CAP_FAST_CLONE"
            );
            let payload = vec![0x5Au8; 256 * 1024];
            fs::write(dir.join("parent"), &payload).unwrap();

            // 1. clone_volume creates an independent copy on all 3 backends.
            store.clone_volume("parent", "cloned").unwrap();
            assert_eq!(fs::metadata(dir.join("cloned")).unwrap().nlink(), 1);
            assert_ne!(
                fs::metadata(dir.join("parent")).unwrap().ino(),
                fs::metadata(dir.join("cloned")).unwrap().ino(),
                "{label}: clone_volume must allocate a distinct inode"
            );
            assert_eq!(fs::read(dir.join("cloned")).unwrap(), payload);
            assert_eq!(
                store.clone_volume("parent", "cloned").unwrap_err().errno,
                libc::EEXIST
            );
            assert_eq!(
                store.clone_volume("missing", "x").unwrap_err().errno,
                libc::ENOENT
            );
            assert!(store.remove_volume("cloned").unwrap());

            // 2. link_volume creates an O(1) hard link and enforces EMLINK on writable opens.
            store.link_volume("parent", "child").unwrap();
            let parent_meta = fs::metadata(dir.join("parent")).unwrap();
            let child_meta = fs::metadata(dir.join("child")).unwrap();
            assert_eq!(
                parent_meta.ino(),
                child_meta.ino(),
                "{label}: hard link inode"
            );
            assert_eq!(parent_meta.nlink(), 2, "{label}: nlink == 2");
            assert_eq!(
                store.link_volume("parent", "child").unwrap_err().errno,
                libc::EEXIST
            );
            assert_eq!(
                store.link_volume("missing", "y").unwrap_err().errno,
                libc::ENOENT
            );

            // Writable open on either link must be rejected with EMLINK.
            assert_eq!(
                store.open_volume("child", true).err().unwrap().errno,
                libc::EMLINK,
                "{label}: child writable open must return EMLINK"
            );
            assert_eq!(
                store.open_volume("parent", true).err().unwrap().errno,
                libc::EMLINK,
                "{label}: parent writable open must return EMLINK"
            );

            // Read-only open + flock succeeds on hard-linked volume.
            let ro = store.open_volume("child", false).unwrap();
            assert!(ro.lock_exclusive(true).unwrap());
            ro.unlock().unwrap();
            let mut buf = vec![0u8; 4096];
            ro.read_at(0, &mut buf).unwrap();
            assert_eq!(buf, vec![0x5Au8; 4096]);
            drop(ro);

            // Temp files are hidden from list_volumes on all 3 backends.
            fs::write(dir.join(".cubestor.materialize.child.99.1"), b"tmp").unwrap();
            let listed = store.list_volumes().unwrap();
            assert!(
                !listed
                    .iter()
                    .any(|n| n.starts_with(".cubestor.materialize.")),
                "{label}: temp file leaked into list_volumes: {listed:?}"
            );
            let _ = fs::remove_file(dir.join(".cubestor.materialize.child.99.1"));

            // 3. materialize_volume breaks link cleanly, isolates writes, and is idempotent.
            store.materialize_volume("child").unwrap();
            let child_after = fs::metadata(dir.join("child")).unwrap();
            assert_eq!(child_after.nlink(), 1, "{label}: child nlink == 1");
            assert_eq!(
                fs::metadata(dir.join("parent")).unwrap().nlink(),
                1,
                "{label}: parent nlink == 1"
            );
            assert_ne!(child_after.ino(), parent_meta.ino(), "{label}: new inode");
            assert_eq!(fs::read(dir.join("child")).unwrap(), payload);

            // Mutate child and confirm parent is untouched.
            let rw = store.open_volume("child", true).unwrap();
            rw.write_at(0, b"CHILD-MUTATED!").unwrap();
            rw.sync_data().unwrap();
            drop(rw);
            assert_eq!(&fs::read(dir.join("parent")).unwrap()[..14], &[0x5Au8; 14]);
            assert_eq!(
                &fs::read(dir.join("child")).unwrap()[..14],
                b"CHILD-MUTATED!"
            );

            // Second materialize_volume is an O(1) idempotent no-op preserving writes and inode.
            store.materialize_volume("child").unwrap();
            assert_eq!(
                fs::metadata(dir.join("child")).unwrap().ino(),
                child_after.ino(),
                "{label}: idempotent materialize must not replace inode"
            );
            assert_eq!(
                &fs::read(dir.join("child")).unwrap()[..14],
                b"CHILD-MUTATED!"
            );
            assert_eq!(
                store.materialize_volume("no-such-vol").unwrap_err().errno,
                libc::ENOENT
            );

            // 4. Parent unlinked before materialize -> child already nlink == 1 -> no-op.
            store.link_volume("parent", "orphan_src").unwrap();
            store.link_volume("orphan_src", "orphan_dst").unwrap();
            assert!(store.remove_volume("orphan_src").unwrap());
            assert!(store.remove_volume("parent").unwrap());
            let orphan_ino = fs::metadata(dir.join("orphan_dst")).unwrap().ino();
            assert_eq!(fs::metadata(dir.join("orphan_dst")).unwrap().nlink(), 1);
            store.materialize_volume("orphan_dst").unwrap();
            assert_eq!(
                fs::metadata(dir.join("orphan_dst")).unwrap().ino(),
                orphan_ino,
                "{label}: already-sole-link materialize must keep inode"
            );
            let rw = store.open_volume("orphan_dst", true).unwrap();
            drop(rw);

            // Restore parent for race tests.
            fs::write(dir.join("parent"), vec![0x33u8; 2 * 1024 * 1024]).unwrap();

            // 5. Race test: concurrent materialize_volume + immediate winner write.
            // A slower concurrent materializer must NEVER overwrite the winner's write.
            for round in 0..4 {
                let cname = format!("race_mat_{round}");
                store.link_volume("parent", &cname).unwrap();
                let threads = 6usize;
                let barrier = std::sync::Arc::new(Barrier::new(threads));
                let wrote = std::sync::Arc::new(AtomicBool::new(false));
                let marker = format!("WIN-ROUND-{round:04}").into_bytes();
                std::thread::scope(|s| {
                    for _ in 0..threads {
                        let store = std::sync::Arc::clone(&store);
                        let barrier = std::sync::Arc::clone(&barrier);
                        let wrote = std::sync::Arc::clone(&wrote);
                        let cname = cname.clone();
                        let marker = marker.clone();
                        s.spawn(move || {
                            barrier.wait();
                            store.materialize_volume(&cname).unwrap();
                            if !wrote.swap(true, Ordering::AcqRel) {
                                let vol = store.open_volume(&cname, true).unwrap();
                                vol.write_at(0, &marker).unwrap();
                                vol.sync_data().unwrap();
                            }
                        });
                    }
                });
                assert!(wrote.load(Ordering::Acquire));
                assert_eq!(fs::metadata(dir.join(&cname)).unwrap().nlink(), 1);
                let got = fs::read(dir.join(&cname)).unwrap();
                assert_eq!(
                    &got[..marker.len()],
                    marker.as_slice(),
                    "{label}: slower materializer clobbered winner write in round {round}"
                );
                assert_eq!(
                    &fs::read(dir.join("parent")).unwrap()[..marker.len()],
                    vec![0x33u8; marker.len()].as_slice(),
                    "{label}: parent corrupted in round {round}"
                );
                assert!(store.remove_volume(&cname).unwrap());
            }

            // 6. Race test: delete vs materialize must never resurrect a deleted volume
            // and must leave no stray staging files behind.
            for round in 0..4 {
                let cname = format!("race_del_{round}");
                store.link_volume("parent", &cname).unwrap();
                let barrier = std::sync::Arc::new(Barrier::new(2));
                let (mres, dres) = std::thread::scope(|s| {
                    let st1 = std::sync::Arc::clone(&store);
                    let b1 = std::sync::Arc::clone(&barrier);
                    let n1 = cname.clone();
                    let h1 = s.spawn(move || {
                        b1.wait();
                        st1.materialize_volume(&n1)
                    });
                    let st2 = std::sync::Arc::clone(&store);
                    let b2 = std::sync::Arc::clone(&barrier);
                    let n2 = cname.clone();
                    let h2 = s.spawn(move || {
                        b2.wait();
                        st2.remove_volume(&n2)
                    });
                    (h1.join().unwrap(), h2.join().unwrap())
                });
                assert!(dres.unwrap(), "{label}: remove_volume returned false");
                match mres {
                    Ok(()) => {
                        // Either materialize finished before delete (volume now gone),
                        // or materialize saw ENOENT after delete. Either way, if delete
                        // ran after materialize, volume is gone!
                        assert!(
                            !dir.join(&cname).exists(),
                            "{label}: deleted volume resurrected in round {round}"
                        );
                    }
                    Err(err) => {
                        assert_eq!(err.errno, libc::ENOENT, "{label}: unexpected err {err}");
                        assert!(
                            !dir.join(&cname).exists(),
                            "{label}: deleted volume resurrected after ENOENT in round {round}"
                        );
                    }
                }
            }

            // Verify zero leftover `.cubestor.materialize.*` files.
            for entry in fs::read_dir(&dir).unwrap() {
                let name = entry.unwrap().file_name().to_string_lossy().into_owned();
                assert!(
                    !name.starts_with(".cubestor.materialize."),
                    "{label}: leaked temp file {name}"
                );
            }

            drop(store);
            let _ = fs::remove_dir_all(&dir);
        }
    }

    #[test]
    fn old_so_plugin_without_link_v1_degrades_with_enotsup() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|err| err.into_inner());
        let stamp = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("cubestor-old-so-{stamp}"));
        fs::create_dir_all(&dir).unwrap();
        let src = dir.join("old_plugin.rs");
        let so_path = dir.join("libold_plugin.so");
        fs::write(
            &src,
            r#"
use std::ffi::{c_char, c_int, c_void};

#[repr(C)]
pub struct V1 {
    abi_version: u32,
    init: Option<unsafe extern "C" fn(*const c_char, *mut c_char, usize) -> c_int>,
    deinit: Option<unsafe extern "C" fn()>,
    capabilities: Option<unsafe extern "C" fn() -> u32>,
    list_volumes: Option<unsafe extern "C" fn(*mut *mut *mut c_char, *mut usize, *mut c_char, usize) -> c_int>,
    free_list: Option<unsafe extern "C" fn(*mut *mut c_char, usize)>,
    open_volume: Option<unsafe extern "C" fn(*const c_char, c_int, *mut *mut c_void, *mut c_char, usize) -> c_int>,
    close_volume: Option<unsafe extern "C" fn(*mut c_void)>,
    read_at: Option<unsafe extern "C" fn(*mut c_void, u64, *mut u8, usize, *mut c_char, usize) -> c_int>,
    write_at: Option<unsafe extern "C" fn(*mut c_void, u64, *const u8, usize, *mut c_char, usize) -> c_int>,
    get_size: Option<unsafe extern "C" fn(*mut c_void, *mut u64, *mut c_char, usize) -> c_int>,
    sync_data: Option<unsafe extern "C" fn(*mut c_void, *mut c_char, usize) -> c_int>,
}

unsafe extern "C" fn init(_: *const c_char, _: *mut c_char, _: usize) -> c_int { 0 }
unsafe extern "C" fn deinit() {}
unsafe extern "C" fn caps() -> u32 { 0 }
unsafe extern "C" fn list(_: *mut *mut *mut c_char, count: *mut usize, _: *mut c_char, _: usize) -> c_int { *count = 0; 0 }
unsafe extern "C" fn free_list(_: *mut *mut c_char, _: usize) {}
unsafe extern "C" fn open_vol(_: *const c_char, _: c_int, _: *mut *mut c_void, _: *mut c_char, _: usize) -> c_int { 2 }
unsafe extern "C" fn close_vol(_: *mut c_void) {}
unsafe extern "C" fn read_at(_: *mut c_void, _: u64, _: *mut u8, _: usize, _: *mut c_char, _: usize) -> c_int { 5 }
unsafe extern "C" fn write_at(_: *mut c_void, _: u64, _: *const u8, _: usize, _: *mut c_char, _: usize) -> c_int { 5 }
unsafe extern "C" fn get_size(_: *mut c_void, _: *mut u64, _: *mut c_char, _: usize) -> c_int { 5 }
unsafe extern "C" fn sync_data(_: *mut c_void, _: *mut c_char, _: usize) -> c_int { 0 }

static TABLE: V1 = V1 {
    abi_version: 1,
    init: Some(init),
    deinit: Some(deinit),
    capabilities: Some(caps),
    list_volumes: Some(list),
    free_list: Some(free_list),
    open_volume: Some(open_vol),
    close_volume: Some(close_vol),
    read_at: Some(read_at),
    write_at: Some(write_at),
    get_size: Some(get_size),
    sync_data: Some(sync_data),
};

#[no_mangle]
pub unsafe extern "C" fn cubestor_shared_plugin_v1(out: *mut *const V1) -> c_int {
    if out.is_null() {
        return 22;
    }
    *out = &TABLE;
    0
}
"#,
        )
        .unwrap();
        let status = std::process::Command::new("rustc")
            .arg("--edition=2021")
            .arg("--crate-type=cdylib")
            .arg(&src)
            .arg("-o")
            .arg(&so_path)
            .status()
            .expect("compile old .so plugin");
        assert!(status.success());

        let store = load_shared_plugin(&so_path, &dir.to_string_lossy()).unwrap();
        assert!(
            !store.capabilities().fast_clone,
            "plugin without link_v1 must not advertise fast_clone"
        );
        assert_eq!(
            store.clone_volume("a", "b").unwrap_err().errno,
            libc::ENOTSUP
        );
        assert_eq!(
            store.link_volume("a", "b").unwrap_err().errno,
            libc::ENOTSUP
        );
        assert_eq!(
            store.materialize_volume("a").unwrap_err().errno,
            libc::ENOTSUP
        );
        drop(store);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn so_plugin_init_sweeps_stale_materialize_temps_only() {
        use std::os::unix::ffi::OsStrExt;

        let _guard = TEST_LOCK.lock().unwrap_or_else(|err| err.into_inner());
        let library = plugin_library();
        let stamp = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("cubestor-so-stale-tmp-{stamp}"));
        fs::create_dir_all(&dir).unwrap();
        let old_tmp = dir.join(".cubestor.materialize.old.1.1");
        let fresh_tmp = dir.join(".cubestor.materialize.fresh.1.2");
        let vol = dir.join("vol");
        fs::write(&old_tmp, b"old").unwrap();
        fs::write(&fresh_tmp, b"fresh").unwrap();
        fs::write(&vol, b"vol").unwrap();

        let c_old = CString::new(old_tmp.as_os_str().as_bytes()).unwrap();
        let past = libc::timespec {
            tv_sec: (SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap()
                .as_secs()
                .saturating_sub(7200)) as libc::time_t,
            tv_nsec: 0,
        };
        let times = [past, past];
        // SAFETY: `c_old` is NUL-terminated and `times` is a valid 2-element array.
        assert_eq!(
            unsafe { libc::utimensat(libc::AT_FDCWD, c_old.as_ptr(), times.as_ptr(), 0) },
            0
        );

        let store = load_shared_plugin(&library, &dir.to_string_lossy()).unwrap();
        assert!(!old_tmp.exists());
        assert!(fresh_tmp.exists());
        assert!(vol.exists());
        drop(store);
        let _ = fs::remove_dir_all(&dir);
    }
}
