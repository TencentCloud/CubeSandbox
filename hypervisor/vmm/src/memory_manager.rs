// Copyright © 2019 Intel Corporation
//
// SPDX-License-Identifier: Apache-2.0
//
#[cfg(all(target_arch = "x86_64", feature = "guest_debug"))]
use crate::coredump::{
    CoredumpMemoryRegion, CoredumpMemoryRegions, DumpState, GuestDebuggableError,
};
use crate::migration::{memory_blob_to_path, url_to_path};
use crate::pagemap_anon::{
    filter_memory_ranges_by_pagemap_anon, host_page_size, open_pagemap, pagemap_entry_is_resident,
    stream_pagemap_raw_batches, PAGEMAP_STREAM_BATCH_PAGES,
};
#[cfg(test)]
use crate::pagemap_anon::{scan_pagemap_residency, PageResidency};
use crate::soft_dirty::{
    clear_soft_dirty, filter_memory_ranges_by_anon_and_soft_dirty, probe_soft_dirty_support,
};
#[cfg(target_arch = "x86_64")]
use crate::vm_config::SgxEpcConfig;
use crate::vm_config::{HotplugMethod, MemoryConfig, MemoryZoneConfig};
use crate::MEMORY_MANAGER_SNAPSHOT_ID;
use crate::{GuestMemoryMmap, GuestRegionMmap};
use acpi_tables::{aml, aml::Aml};
use anyhow::anyhow;
#[cfg(target_arch = "x86_64")]
use arch::x86_64::{SgxEpcRegion, SgxEpcSection};
use arch::{layout, RegionType};
#[cfg(target_arch = "x86_64")]
use devices::ioapic;
#[cfg(target_arch = "aarch64")]
use hypervisor::HypervisorVmError;
#[cfg(target_arch = "x86_64")]
use libc::{MAP_NORESERVE, MAP_POPULATE, MAP_SHARED, PROT_READ, PROT_WRITE};
use serde::{Deserialize, Serialize};
#[cfg(feature = "guest_debug")]
use std::collections::BTreeMap;
use std::collections::HashMap;
use std::convert::TryInto;
use std::ffi;
use std::fs::{File, OpenOptions};
use std::io::{self, Seek, SeekFrom};
use std::ops::Deref;
use std::os::fd::AsFd;
use std::os::unix::io::{AsRawFd, FromRawFd, RawFd};
use std::path::{Path, PathBuf};
use std::result;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Barrier, Mutex};
use tracer::trace_scoped;
use virtio_devices::BlocksState;
#[cfg(target_arch = "x86_64")]
use vm_allocator::GsiApic;
use vm_allocator::{AddressAllocator, SystemAllocator};
use vm_device::BusDevice;
use vm_memory::bitmap::AtomicBitmap;
use vm_memory::guest_memory::FileOffset;
use vm_memory::{
    mmap::MmapRegionError, Address, Error as MmapError, GuestAddress, GuestAddressSpace,
    GuestMemory, GuestMemoryAtomic, GuestMemoryError, GuestMemoryRegion, GuestUsize, MmapRegion,
    ReadVolatile,
};
use vm_migration::{
    protocol::MemoryRange, protocol::MemoryRangeTable, Migratable, MigratableError, Pausable,
    Snapshot, SnapshotConfig, SnapshotDataSection, SnapshotType, Snapshottable, Transportable,
};

pub const MEMORY_MANAGER_ACPI_SIZE: usize = 0x18;

const DEFAULT_MEMORY_ZONE: &str = "mem0";

const SNAPSHOT_FILENAME: &str = "memory-ranges";

struct MemorySnapshotFile {
    path: PathBuf,
    external: bool,
}

impl MemorySnapshotFile {
    fn from_snapshot_url(
        snapshot_url: &str,
        memory_vol_url: Option<&str>,
    ) -> result::Result<Self, MigratableError> {
        if let Some(memory_vol_url) = memory_vol_url {
            Ok(Self {
                path: memory_blob_to_path(memory_vol_url)?,
                external: true,
            })
        } else {
            let mut path = url_to_path(snapshot_url)?;
            path.push(SNAPSHOT_FILENAME);
            Ok(Self {
                path,
                external: false,
            })
        }
    }

    fn open_read(&self) -> io::Result<File> {
        OpenOptions::new().read(true).open(&self.path)
    }

    fn path(&self) -> &Path {
        &self.path
    }

    fn is_external(&self) -> bool {
        self.external
    }

    fn open_read_write(&self) -> result::Result<File, MigratableError> {
        OpenOptions::new()
            .read(true)
            .write(true)
            .open(&self.path)
            .map_err(|e| MigratableError::MigrateSend(e.into()))
    }

    fn open_for_fresh_write(&self) -> result::Result<File, MigratableError> {
        if self.external {
            return self.open_read_write();
        }

        OpenOptions::new()
            .read(true)
            .write(true)
            .create_new(true)
            .truncate(true)
            .open(&self.path)
            .map_err(|e| MigratableError::MigrateSend(e.into()))
    }
}

#[cfg(test)]
mod memory_snapshot_file_tests {
    use super::{MemorySnapshotFile, SNAPSHOT_FILENAME};
    use std::fs;
    use std::path::PathBuf;
    use std::time::{SystemTime, UNIX_EPOCH};

    fn unique_temp_path(name: &str) -> PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        std::env::temp_dir().join(format!("ch-memory-snapshot-{}-{}", name, nanos))
    }

    #[test]
    fn default_snapshot_target_uses_memory_ranges_file() {
        let dir_path = unique_temp_path("dir");
        fs::create_dir_all(&dir_path).unwrap();
        let snapshot_url = format!("file://{}", dir_path.display());

        let target = MemorySnapshotFile::from_snapshot_url(&snapshot_url, None).unwrap();
        assert!(!target.external);
        assert_eq!(target.path, dir_path.join(SNAPSHOT_FILENAME));
        target.open_for_fresh_write().unwrap();
        assert!(target.path.exists());

        fs::remove_dir_all(dir_path).unwrap();
    }

    #[test]
    fn external_snapshot_target_keeps_existing_file_intact() {
        let file_path = unique_temp_path("external");
        fs::write(&file_path, b"existing-memory").unwrap();
        let original_len = fs::metadata(&file_path).unwrap().len();

        let target = MemorySnapshotFile::from_snapshot_url(
            "file:///unused",
            Some(file_path.to_str().unwrap()),
        )
        .unwrap();
        assert!(target.external);
        target.open_for_fresh_write().unwrap();

        assert_eq!(fs::metadata(&file_path).unwrap().len(), original_len);
        fs::remove_file(file_path).unwrap();
    }
}

#[cfg(target_arch = "x86_64")]
const X86_64_IRQ_BASE: u32 = 5;

#[cfg(target_arch = "x86_64")]
const SGX_PAGE_SIZE: u64 = 1 << 12;

const HOTPLUG_COUNT: usize = 8;

// Memory policy constants
const MPOL_BIND: u32 = 2;
const MPOL_MF_STRICT: u32 = 1;
const MPOL_MF_MOVE: u32 = 1 << 1;

// Reserve 1 MiB for platform MMIO devices (e.g. ACPI control devices)
const PLATFORM_DEVICE_AREA_SIZE: u64 = 1 << 20;

// KVM's dirty log and vm-memory's AtomicBitmap both size their bitmaps with one
// bit per host page (via sysconf(_SC_PAGESIZE)), so interpreting those bitmaps
// must use the same granularity: 4 KiB on x86_64, 64 KiB on some ARM64 hosts.
// This reuses `pagemap_anon::host_page_size()` (cached, probed once) so the
// whole crate shares a single source of truth for the host page size.

#[derive(Clone, Default, Serialize, Deserialize)]
struct HotPlugState {
    base: u64,
    length: u64,
    active: bool,
    inserting: bool,
    removing: bool,
}

pub struct VirtioMemZone {
    region: Arc<GuestRegionMmap>,
    virtio_device: Option<Arc<Mutex<virtio_devices::Mem>>>,
    hotplugged_size: u64,
    hugepages: bool,
    blocks_state: Arc<Mutex<BlocksState>>,
}

impl VirtioMemZone {
    pub fn region(&self) -> &Arc<GuestRegionMmap> {
        &self.region
    }
    pub fn set_virtio_device(&mut self, virtio_device: Arc<Mutex<virtio_devices::Mem>>) {
        self.virtio_device = Some(virtio_device);
    }
    pub fn hotplugged_size(&self) -> u64 {
        self.hotplugged_size
    }
    pub fn hugepages(&self) -> bool {
        self.hugepages
    }
    pub fn blocks_state(&self) -> &Arc<Mutex<BlocksState>> {
        &self.blocks_state
    }
    pub fn plugged_ranges(&self) -> MemoryRangeTable {
        self.blocks_state
            .lock()
            .unwrap()
            .memory_ranges(self.region.start_addr().raw_value(), true)
    }
}

#[derive(Default)]
pub struct MemoryZone {
    regions: Vec<Arc<GuestRegionMmap>>,
    virtio_mem_zone: Option<VirtioMemZone>,
}

impl MemoryZone {
    pub fn regions(&self) -> &Vec<Arc<GuestRegionMmap>> {
        &self.regions
    }
    pub fn virtio_mem_zone(&self) -> &Option<VirtioMemZone> {
        &self.virtio_mem_zone
    }
    pub fn virtio_mem_zone_mut(&mut self) -> Option<&mut VirtioMemZone> {
        self.virtio_mem_zone.as_mut()
    }
}

pub type MemoryZones = HashMap<String, MemoryZone>;

#[derive(Clone, Serialize, Deserialize)]
struct GuestRamMapping {
    slot: u32,
    gpa: u64,
    size: u64,
    zone_id: String,
    virtio_mem: bool,
    file_offset: u64,
}

#[derive(Clone, Serialize, Deserialize)]
struct ArchMemRegion {
    base: u64,
    size: usize,
    r_type: RegionType,
}

pub struct MemoryManager {
    boot_guest_memory: GuestMemoryMmap,
    guest_memory: GuestMemoryAtomic<GuestMemoryMmap>,
    // device_memory is a superset of guest_memory: it contains all RAM regions
    // plus device-backed regions (e.g. virtio-pmem, virtio-fs DAX window,
    // ivshmem). Use this view for any virtio backend that may need to
    // dereference a GPA pointing into device-mapped host memory; use
    // guest_memory for snapshot, migration, coredump and firmware-loading
    // paths.
    device_memory: GuestMemoryAtomic<GuestMemoryMmap>,
    next_memory_slot: u32,
    start_of_device_area: GuestAddress,
    end_of_device_area: GuestAddress,
    end_of_ram_area: GuestAddress,
    pub vm: Arc<dyn hypervisor::Vm>,
    hotplug_slots: Vec<HotPlugState>,
    selected_slot: usize,
    mergeable: bool,
    allocator: Arc<Mutex<SystemAllocator>>,
    hotplug_method: HotplugMethod,
    boot_ram: u64,
    current_ram: u64,
    next_hotplug_slot: usize,
    shared: bool,
    hugepages: bool,
    has_hugepages: bool,
    hugepage_size: Option<u64>,
    prefault: bool,
    thp: bool,
    thp_disabled: bool,
    #[cfg(target_arch = "x86_64")]
    sgx_epc_region: Option<SgxEpcRegion>,
    user_provided_zones: bool,
    snapshot_memory_ranges: MemoryRangeTable,
    /// Whether the soft-dirty tracker is currently armed (i.e. the previous
    /// snapshot cycle ended with a successful `clear_soft_dirty()`, so the
    /// pagemap bit-55 set this cycle reflects only writes that happened
    /// since then).
    soft_dirty_armed: AtomicBool,
    memory_zones: MemoryZones,
    log_dirty: bool, // Enable dirty logging for created RAM regions
    arch_mem_regions: Vec<ArchMemRegion>,
    ram_allocator: AddressAllocator,
    dynamic: bool,
    dirty_log: bool,
    manual_dirty_log: bool,
    manual_dirty_log_protect2: bool,
    dirty_log_state: Mutex<ManualDirtyLogState>,

    // Keep track of calls to create_userspace_mapping() for guest RAM.
    // This is useful for getting the dirty pages as we need to know the
    // slots that the mapping is created in.
    guest_ram_mappings: Vec<GuestRamMapping>,

    pub acpi_address: Option<GuestAddress>,
    #[cfg(target_arch = "aarch64")]
    uefi_flash: Option<GuestMemoryAtomic<GuestMemoryMmap>>,
}

#[derive(Debug)]
pub enum Error {
    /// Failed to create shared file.
    SharedFileCreate(io::Error),

    /// Failed to set shared file length.
    SharedFileSetLen(io::Error),

    /// Mmap backed guest memory error
    GuestMemory(MmapError),

    /// Failed to allocate a memory range.
    MemoryRangeAllocation,

    /// Error from region creation
    GuestMemoryRegion(MmapRegionError),

    /// No ACPI slot available
    NoSlotAvailable,

    /// Not enough space in the hotplug RAM region
    InsufficientHotplugRam,

    /// The requested hotplug memory addition is not a valid size
    InvalidSize,

    /// Failed to create the user memory region.
    CreateUserMemoryRegion(hypervisor::HypervisorVmError),

    /// Failed to remove the user memory region.
    RemoveUserMemoryRegion(hypervisor::HypervisorVmError),

    /// Failed to EventFd.
    EventFdFail(io::Error),

    /// Eventfd write error
    EventfdError(io::Error),

    /// Failed to virtio-mem resize
    VirtioMemResizeFail(virtio_devices::mem::Error),

    /// Cannot enable dirty log.
    Dirtylog(MigratableError),

    /// Cannot restore VM
    Restore(MigratableError),

    /// Cannot restore VM because source URL is missing
    RestoreMissingSourceUrl,

    /// Cannot create the system allocator
    CreateSystemAllocator,

    /// Invalid SGX EPC section size
    #[cfg(target_arch = "x86_64")]
    EpcSectionSizeInvalid,

    /// Failed allocating SGX EPC region
    #[cfg(target_arch = "x86_64")]
    SgxEpcRangeAllocation,

    /// Failed opening SGX virtual EPC device
    #[cfg(target_arch = "x86_64")]
    SgxVirtEpcOpen(io::Error),

    /// Failed setting the SGX virtual EPC section size
    #[cfg(target_arch = "x86_64")]
    SgxVirtEpcFileSetLen(io::Error),

    /// Failed opening SGX provisioning device
    #[cfg(target_arch = "x86_64")]
    SgxProvisionOpen(io::Error),

    /// Failed enabling SGX provisioning
    #[cfg(target_arch = "x86_64")]
    SgxEnableProvisioning(hypervisor::HypervisorVmError),

    /// Failed creating a new MmapRegion instance.
    #[cfg(target_arch = "x86_64")]
    NewMmapRegion(vm_memory::mmap::MmapRegionError),

    /// No memory zones found.
    MissingMemoryZones,

    /// Memory configuration is not valid.
    InvalidMemoryParameters,

    /// Forbidden operation. Impossible to resize guest memory if it is
    /// backed by user defined memory regions.
    InvalidResizeWithMemoryZones,

    /// It's invalid to try applying a NUMA policy to a memory zone that is
    /// memory mapped with MAP_SHARED.
    InvalidSharedMemoryZoneWithHostNuma,

    /// Failed applying NUMA memory policy.
    ApplyNumaPolicy(io::Error),

    /// Memory zone identifier is not unique.
    DuplicateZoneId,

    /// No virtio-mem resizing handler found.
    MissingVirtioMemHandler,

    /// Unknown memory zone.
    UnknownMemoryZone,

    /// Invalid size for resizing. Can be anything except 0.
    InvalidHotplugSize,

    /// Invalid hotplug method associated with memory zones resizing capability.
    InvalidHotplugMethodWithMemoryZones,

    /// Could not find specified memory zone identifier from hash map.
    MissingZoneIdentifier,

    /// Resizing the memory zone failed.
    ResizeZone,

    /// Guest address overflow
    GuestAddressOverFlow,

    /// Error opening snapshot file
    SnapshotOpen(io::Error),

    // Error copying snapshot into region
    SnapshotCopy(GuestMemoryError),

    // Error copying snapshot into region
    SnapshotDup(io::Error),

    /// Failed to allocate MMIO address
    AllocateMmioAddress,

    #[cfg(target_arch = "aarch64")]
    /// Failed to create UEFI flash
    CreateUefiFlash(HypervisorVmError),
}

const ENABLE_FLAG: usize = 0;
const INSERTING_FLAG: usize = 1;
const REMOVING_FLAG: usize = 2;
const EJECT_FLAG: usize = 3;

const BASE_OFFSET_LOW: u64 = 0;
const BASE_OFFSET_HIGH: u64 = 0x4;
const LENGTH_OFFSET_LOW: u64 = 0x8;
const LENGTH_OFFSET_HIGH: u64 = 0xC;
const STATUS_OFFSET: u64 = 0x14;
const SELECTION_OFFSET: u64 = 0;

// The MMIO address space size is subtracted with 64k. This is done for the
// following reasons:
//  - Reduce the addressable space size by at least 4k to workaround a Linux
//    bug when the VMM allocates devices at the end of the addressable space
//  - Windows requires the addressable space size to be 64k aligned
fn mmio_address_space_size(phys_bits: u8) -> u64 {
    (1 << phys_bits) - (1 << 16)
}

impl BusDevice for MemoryManager {
    fn read(&mut self, _base: u64, offset: u64, data: &mut [u8]) {
        if self.selected_slot < self.hotplug_slots.len() {
            let state = &self.hotplug_slots[self.selected_slot];
            match offset {
                BASE_OFFSET_LOW => {
                    data.copy_from_slice(&state.base.to_le_bytes()[..4]);
                }
                BASE_OFFSET_HIGH => {
                    data.copy_from_slice(&state.base.to_le_bytes()[4..]);
                }
                LENGTH_OFFSET_LOW => {
                    data.copy_from_slice(&state.length.to_le_bytes()[..4]);
                }
                LENGTH_OFFSET_HIGH => {
                    data.copy_from_slice(&state.length.to_le_bytes()[4..]);
                }
                STATUS_OFFSET => {
                    // The Linux kernel, quite reasonably, doesn't zero the memory it gives us.
                    data.fill(0);
                    if state.active {
                        data[0] |= 1 << ENABLE_FLAG;
                    }
                    if state.inserting {
                        data[0] |= 1 << INSERTING_FLAG;
                    }
                    if state.removing {
                        data[0] |= 1 << REMOVING_FLAG;
                    }
                }
                _ => {
                    warn!(
                        "Unexpected offset for accessing memory manager device: {:#}",
                        offset
                    );
                }
            }
        } else {
            warn!("Out of range memory slot: {}", self.selected_slot);
        }
    }

    fn write(&mut self, _base: u64, offset: u64, data: &[u8]) -> Option<Arc<Barrier>> {
        match offset {
            SELECTION_OFFSET => {
                self.selected_slot = usize::from(data[0]);
            }
            STATUS_OFFSET => {
                if self.selected_slot < self.hotplug_slots.len() {
                    let state = &mut self.hotplug_slots[self.selected_slot];
                    // The ACPI code writes back a 1 to acknowledge the insertion
                    if (data[0] & (1 << INSERTING_FLAG) == 1 << INSERTING_FLAG) && state.inserting {
                        state.inserting = false;
                    }
                    // Ditto for removal
                    if (data[0] & (1 << REMOVING_FLAG) == 1 << REMOVING_FLAG) && state.removing {
                        state.removing = false;
                    }
                    // Trigger removal of "DIMM"
                    if data[0] & (1 << EJECT_FLAG) == 1 << EJECT_FLAG {
                        warn!("Ejection of memory not currently supported");
                    }
                } else {
                    warn!("Out of range memory slot: {}", self.selected_slot);
                }
            }
            _ => {
                warn!(
                    "Unexpected offset for accessing memory manager device: {:#}",
                    offset
                );
            }
        };
        None
    }
}

impl MemoryManager {
    /// Creates all memory regions based on the available RAM ranges defined
    /// by `ram_regions`, and based on the description of the memory zones.
    /// In practice, this function can perform multiple memory mappings of the
    /// same backing file if there's a hole in the address space between two
    /// RAM ranges.
    /// One example might be ram_regions containing 2 regions (0-3G and 4G-6G)
    /// and zones containing two zones (size 1G and size 4G).
    /// This function will create 3 resulting memory regions:
    /// - First one mapping entirely the first memory zone on 0-1G range
    /// - Second one mapping partially the second memory zone on 1G-3G range
    /// - Third one mapping partially the second memory zone on 4G-6G range
    fn create_memory_regions_from_zones(
        ram_regions: &[(GuestAddress, usize)],
        zones: &[MemoryZoneConfig],
        prefault: Option<bool>,
        thp: bool,
    ) -> Result<(Vec<Arc<GuestRegionMmap>>, MemoryZones), Error> {
        let mut zones = zones.to_owned();
        let mut mem_regions = Vec::new();
        let mut zone = zones.remove(0);
        let mut zone_offset = 0;
        let mut memory_zones = HashMap::new();

        // Add zone id to the list of memory zones.
        memory_zones.insert(zone.id.clone(), MemoryZone::default());

        for ram_region in ram_regions.iter() {
            let mut ram_region_offset = 0;
            let mut exit = false;

            loop {
                let mut ram_region_consumed = false;
                let mut pull_next_zone = false;

                let ram_region_sub_size = ram_region.1 - ram_region_offset;
                let zone_sub_size = zone.size as usize - zone_offset;

                let file_offset = zone_offset as u64;
                let region_start = ram_region
                    .0
                    .checked_add(ram_region_offset as u64)
                    .ok_or(Error::GuestAddressOverFlow)?;
                let region_size = if zone_sub_size <= ram_region_sub_size {
                    if zone_sub_size == ram_region_sub_size {
                        ram_region_consumed = true;
                    }

                    ram_region_offset += zone_sub_size;
                    pull_next_zone = true;

                    zone_sub_size
                } else {
                    zone_offset += ram_region_sub_size;
                    ram_region_consumed = true;

                    ram_region_sub_size
                };

                let region = MemoryManager::create_ram_region(
                    &zone.file,
                    file_offset,
                    region_start,
                    region_size,
                    match prefault {
                        Some(pf) => pf,
                        None => zone.prefault,
                    },
                    zone.shared,
                    zone.hugepages,
                    zone.hugepage_size,
                    zone.host_numa_node,
                    None,
                    None,
                    0,
                    thp,
                )?;

                // Add region to the list of regions associated with the
                // current memory zone.
                if let Some(memory_zone) = memory_zones.get_mut(&zone.id) {
                    memory_zone.regions.push(region.clone());
                }

                mem_regions.push(region);

                if pull_next_zone {
                    // Get the next zone and reset the offset.
                    zone_offset = 0;
                    if zones.is_empty() {
                        exit = true;
                        break;
                    }
                    zone = zones.remove(0);

                    // Check if zone id already exist. In case it does, throw
                    // an error as we need unique identifiers. Otherwise, add
                    // the new zone id to the list of memory zones.
                    if memory_zones.contains_key(&zone.id) {
                        error!(
                            "Memory zone identifier '{}' found more than once. \
                            It must be unique",
                            zone.id,
                        );
                        return Err(Error::DuplicateZoneId);
                    }
                    memory_zones.insert(zone.id.clone(), MemoryZone::default());
                }

                if ram_region_consumed {
                    break;
                }
            }

            if exit {
                break;
            }
        }

        Ok((mem_regions, memory_zones))
    }

    // Restore both GuestMemory regions along with MemoryZone zones.
    fn restore_memory_regions_and_zones(
        guest_ram_mappings: &[GuestRamMapping],
        saved_regions: &MemoryRangeTable,
        zones_config: &[MemoryZoneConfig],
        prefault: Option<bool>,
        mut existing_memory_files: HashMap<u32, File>,
        saved_file: Option<File>,
        thp: bool,
    ) -> Result<(Vec<Arc<GuestRegionMmap>>, MemoryZones), Error> {
        let mut memory_regions = Vec::new();
        let mut memory_zones = HashMap::new();

        for zone_config in zones_config {
            memory_zones.insert(zone_config.id.clone(), MemoryZone::default());
        }

        for guest_ram_mapping in guest_ram_mappings {
            for zone_config in zones_config {
                if guest_ram_mapping.zone_id == zone_config.id {
                    let mut file = None;
                    let mut offset = 0;
                    if let Some(ref f) = saved_file {
                        for range in saved_regions.regions() {
                            if guest_ram_mapping.gpa == range.gpa
                                && guest_ram_mapping.size == range.length
                            {
                                file = Some(f.try_clone().map_err(Error::SnapshotDup)?);
                                break;
                            }
                            offset += range.length;
                        }
                    }
                    let region = MemoryManager::create_ram_region(
                        &zone_config.file,
                        guest_ram_mapping.file_offset,
                        GuestAddress(guest_ram_mapping.gpa),
                        guest_ram_mapping.size as usize,
                        match prefault {
                            Some(pf) => pf,
                            None => zone_config.prefault,
                        },
                        zone_config.shared,
                        zone_config.hugepages,
                        zone_config.hugepage_size,
                        zone_config.host_numa_node,
                        existing_memory_files.remove(&guest_ram_mapping.slot),
                        file,
                        offset,
                        thp,
                    )?;
                    memory_regions.push(Arc::clone(&region));
                    if let Some(memory_zone) = memory_zones.get_mut(&guest_ram_mapping.zone_id) {
                        if guest_ram_mapping.virtio_mem {
                            let hotplugged_size = zone_config.hotplugged_size.unwrap_or(0);
                            let region_size = region.len();
                            memory_zone.virtio_mem_zone = Some(VirtioMemZone {
                                region,
                                virtio_device: None,
                                hotplugged_size,
                                hugepages: zone_config.hugepages,
                                blocks_state: Arc::new(Mutex::new(BlocksState::new(region_size))),
                            });
                        } else {
                            memory_zone.regions.push(region);
                        }
                    }
                }
            }
        }

        memory_regions.sort_by_key(|x| x.start_addr());

        Ok((memory_regions, memory_zones))
    }

    fn fill_saved_regions(
        &mut self,
        file_path: PathBuf,
        saved_regions: MemoryRangeTable,
    ) -> Result<(), Error> {
        if saved_regions.is_empty() {
            return Ok(());
        }

        // Open (read only) the snapshot file.
        let mut memory_file = OpenOptions::new()
            .read(true)
            .open(file_path)
            .map_err(Error::SnapshotOpen)?;

        let guest_memory = self.guest_memory.memory();
        for range in saved_regions.regions() {
            let mut offset: u64 = 0;
            // Here we are manually handling the retry in case we can't write
            // the whole region at once because we can't use the implementation
            // from vm-memory::GuestMemory of read_exact_from() as it is not
            // following the correct behavior. For more info about this issue
            // see: https://github.com/rust-vmm/vm-memory/issues/174
            loop {
                let bytes_read = guest_memory
                    .read_volatile_from(
                        GuestAddress(range.gpa + offset),
                        &mut memory_file,
                        (range.length - offset) as usize,
                    )
                    .map_err(Error::SnapshotCopy)?;
                offset += bytes_read as u64;

                if offset == range.length {
                    break;
                }
            }
        }

        Ok(())
    }

    fn validate_memory_config(
        config: &MemoryConfig,
        user_provided_zones: bool,
    ) -> Result<(u64, Vec<MemoryZoneConfig>, bool), Error> {
        let mut allow_mem_hotplug = false;

        if !user_provided_zones {
            if config.zones.is_some() {
                error!(
                    "User defined memory regions can't be provided if the \
                    memory size is not 0"
                );
                return Err(Error::InvalidMemoryParameters);
            }

            if config.hotplug_size.is_some() {
                allow_mem_hotplug = true;
            }

            if let Some(hotplugged_size) = config.hotplugged_size {
                if let Some(hotplug_size) = config.hotplug_size {
                    if hotplugged_size > hotplug_size {
                        error!(
                            "'hotplugged_size' {} can't be bigger than \
                            'hotplug_size' {}",
                            hotplugged_size, hotplug_size,
                        );
                        return Err(Error::InvalidMemoryParameters);
                    }
                } else {
                    error!(
                        "Invalid to define 'hotplugged_size' when there is\
                        no 'hotplug_size'"
                    );
                    return Err(Error::InvalidMemoryParameters);
                }
                if config.hotplug_method == HotplugMethod::Acpi {
                    error!(
                        "Invalid to define 'hotplugged_size' with hotplug \
                        method 'acpi'"
                    );
                    return Err(Error::InvalidMemoryParameters);
                }
            }

            // Create a single zone from the global memory config. This lets
            // us reuse the codepath for user defined memory zones.
            let zones = vec![MemoryZoneConfig {
                id: String::from(DEFAULT_MEMORY_ZONE),
                size: config.size,
                file: None,
                shared: config.shared,
                hugepages: config.hugepages,
                hugepage_size: config.hugepage_size,
                host_numa_node: None,
                hotplug_size: config.hotplug_size,
                hotplugged_size: config.hotplugged_size,
                prefault: config.prefault,
            }];

            Ok((config.size, zones, allow_mem_hotplug))
        } else {
            if config.zones.is_none() {
                error!(
                    "User defined memory regions must be provided if the \
                    memory size is 0"
                );
                return Err(Error::MissingMemoryZones);
            }

            // Safe to unwrap as we checked right above there were some
            // regions.
            let zones = config.zones.clone().unwrap();
            if zones.is_empty() {
                return Err(Error::MissingMemoryZones);
            }

            let mut total_ram_size: u64 = 0;
            for zone in zones.iter() {
                total_ram_size += zone.size;

                if zone.shared && zone.file.is_some() && zone.host_numa_node.is_some() {
                    error!(
                        "Invalid to set host NUMA policy for a memory zone \
                        backed by a regular file and mapped as 'shared'"
                    );
                    return Err(Error::InvalidSharedMemoryZoneWithHostNuma);
                }

                if zone.hotplug_size.is_some() && config.hotplug_method == HotplugMethod::Acpi {
                    error!("Invalid to set ACPI hotplug method for memory zones");
                    return Err(Error::InvalidHotplugMethodWithMemoryZones);
                }

                if let Some(hotplugged_size) = zone.hotplugged_size {
                    if let Some(hotplug_size) = zone.hotplug_size {
                        if hotplugged_size > hotplug_size {
                            error!(
                                "'hotplugged_size' {} can't be bigger than \
                                'hotplug_size' {}",
                                hotplugged_size, hotplug_size,
                            );
                            return Err(Error::InvalidMemoryParameters);
                        }
                    } else {
                        error!(
                            "Invalid to define 'hotplugged_size' when there is\
                            no 'hotplug_size' for a memory zone"
                        );
                        return Err(Error::InvalidMemoryParameters);
                    }
                    if config.hotplug_method == HotplugMethod::Acpi {
                        error!(
                            "Invalid to define 'hotplugged_size' with hotplug \
                            method 'acpi'"
                        );
                        return Err(Error::InvalidMemoryParameters);
                    }
                }
            }

            Ok((total_ram_size, zones, allow_mem_hotplug))
        }
    }

    fn allocate_address_space(&mut self) -> Result<(), Error> {
        let mut list = Vec::new();

        for (zone_id, memory_zone) in self.memory_zones.iter() {
            let mut regions: Vec<(Arc<vm_memory::GuestRegionMmap<AtomicBitmap>>, bool)> =
                memory_zone
                    .regions()
                    .iter()
                    .map(|r| (r.clone(), false))
                    .collect();

            if let Some(virtio_mem_zone) = memory_zone.virtio_mem_zone() {
                regions.push((virtio_mem_zone.region().clone(), true));
            }

            list.push((zone_id.clone(), regions));
        }

        for (zone_id, regions) in list {
            for (region, virtio_mem) in regions {
                let slot = self.create_userspace_mapping(
                    region.start_addr().raw_value(),
                    region.len(),
                    region.as_ptr() as u64,
                    self.mergeable,
                    false,
                    self.log_dirty,
                )?;

                let file_offset = if let Some(file_offset) = region.file_offset() {
                    file_offset.start()
                } else {
                    0
                };

                self.guest_ram_mappings.push(GuestRamMapping {
                    gpa: region.start_addr().raw_value(),
                    size: region.len(),
                    slot,
                    zone_id: zone_id.clone(),
                    virtio_mem,
                    file_offset,
                });
                self.ram_allocator
                    .allocate(Some(region.start_addr()), region.len(), None)
                    .ok_or(Error::MemoryRangeAllocation)?;
            }
        }

        // Allocate SubRegion and Reserved address ranges.
        for region in self.arch_mem_regions.iter() {
            if region.r_type == RegionType::Ram {
                // Ignore the RAM type since ranges have already been allocated
                // based on the GuestMemory regions.
                continue;
            }
            self.ram_allocator
                .allocate(
                    Some(GuestAddress(region.base)),
                    region.size as GuestUsize,
                    None,
                )
                .ok_or(Error::MemoryRangeAllocation)?;
        }

        Ok(())
    }

    #[cfg(target_arch = "aarch64")]
    fn add_uefi_flash(&mut self) -> Result<(), Error> {
        // On AArch64, the UEFI binary requires a flash device at address 0.
        // 4 MiB memory is mapped to simulate the flash.
        let uefi_mem_slot = self.allocate_memory_slot();
        let uefi_region = GuestRegionMmap::new(
            MmapRegion::new(arch::layout::UEFI_SIZE as usize).unwrap(),
            arch::layout::UEFI_START,
        )
        .unwrap();
        let uefi_mem_region = self.vm.make_user_memory_region(
            uefi_mem_slot,
            uefi_region.start_addr().raw_value(),
            uefi_region.len() as u64,
            uefi_region.as_ptr() as u64,
            false,
            false,
        );
        self.vm
            .create_user_memory_region(uefi_mem_region)
            .map_err(Error::CreateUefiFlash)?;

        let uefi_flash =
            GuestMemoryAtomic::new(GuestMemoryMmap::from_regions(vec![uefi_region]).unwrap());

        self.uefi_flash = Some(uefi_flash);

        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    pub fn new(
        vm: Arc<dyn hypervisor::Vm>,
        config: &MemoryConfig,
        prefault: Option<bool>,
        phys_bits: u8,
        #[cfg(feature = "tdx")] tdx_enabled: bool,
        restore_data: Option<&MemoryManagerSnapshotData>,
        existing_memory_files: Option<HashMap<u32, File>>,
        snap_file: Option<File>,
        #[cfg(target_arch = "x86_64")] sgx_epc_config: Option<Vec<SgxEpcConfig>>,
    ) -> Result<Arc<Mutex<MemoryManager>>, Error> {
        trace_scoped!("MemoryManager::new");

        let user_provided_zones = config.size == 0;

        let mmio_address_space_size = mmio_address_space_size(phys_bits);
        debug_assert_eq!(
            (((mmio_address_space_size) >> 16) << 16),
            mmio_address_space_size
        );
        let start_of_platform_device_area =
            GuestAddress(mmio_address_space_size - PLATFORM_DEVICE_AREA_SIZE);
        let end_of_device_area = start_of_platform_device_area.unchecked_sub(1);

        let (ram_size, zones, allow_mem_hotplug) =
            Self::validate_memory_config(config, user_provided_zones)?;
        let has_hugepages = config.hugepages || zones.iter().any(|z| z.hugepages);
        let thp_disabled = !config.thp && !has_hugepages && disable_process_thp();

        let (
            start_of_device_area,
            boot_ram,
            current_ram,
            arch_mem_regions,
            memory_zones,
            guest_memory,
            boot_guest_memory,
            hotplug_slots,
            next_memory_slot,
            selected_slot,
            next_hotplug_slot,
        ) = if let Some(data) = restore_data {
            let (regions, memory_zones) = Self::restore_memory_regions_and_zones(
                &data.guest_ram_mappings,
                &data.memory_ranges,
                &zones,
                prefault,
                existing_memory_files.unwrap_or_default(),
                snap_file,
                config.thp,
            )?;
            let guest_memory =
                GuestMemoryMmap::from_arc_regions(regions).map_err(Error::GuestMemory)?;
            let boot_guest_memory = guest_memory.clone();
            (
                GuestAddress(data.start_of_device_area),
                data.boot_ram,
                data.current_ram,
                data.arch_mem_regions.clone(),
                memory_zones,
                guest_memory,
                boot_guest_memory,
                data.hotplug_slots.clone(),
                data.next_memory_slot,
                data.selected_slot,
                data.next_hotplug_slot,
            )
        } else {
            // Init guest memory
            let arch_mem_regions = arch::arch_memory_regions(ram_size);

            let ram_regions: Vec<(GuestAddress, usize)> = arch_mem_regions
                .iter()
                .filter(|r| r.2 == RegionType::Ram)
                .map(|r| (r.0, r.1))
                .collect();

            let arch_mem_regions: Vec<ArchMemRegion> = arch_mem_regions
                .iter()
                .map(|(a, b, c)| ArchMemRegion {
                    base: a.0,
                    size: *b,
                    r_type: *c,
                })
                .collect();

            let (mem_regions, mut memory_zones) =
                Self::create_memory_regions_from_zones(&ram_regions, &zones, prefault, config.thp)?;

            let mut guest_memory =
                GuestMemoryMmap::from_arc_regions(mem_regions).map_err(Error::GuestMemory)?;

            let boot_guest_memory = guest_memory.clone();

            let mut start_of_device_area =
                MemoryManager::start_addr(guest_memory.last_addr(), allow_mem_hotplug)?;

            // Update list of memory zones for resize.
            for zone in zones.iter() {
                if let Some(memory_zone) = memory_zones.get_mut(&zone.id) {
                    if let Some(hotplug_size) = zone.hotplug_size {
                        if hotplug_size == 0 {
                            error!("'hotplug_size' can't be 0");
                            return Err(Error::InvalidHotplugSize);
                        }

                        if !user_provided_zones && config.hotplug_method == HotplugMethod::Acpi {
                            start_of_device_area = start_of_device_area
                                .checked_add(hotplug_size)
                                .ok_or(Error::GuestAddressOverFlow)?;
                        } else {
                            // Alignment must be "natural" i.e. same as size of block
                            let start_addr = GuestAddress(
                                (start_of_device_area.0 + virtio_devices::VIRTIO_MEM_ALIGN_SIZE
                                    - 1)
                                    / virtio_devices::VIRTIO_MEM_ALIGN_SIZE
                                    * virtio_devices::VIRTIO_MEM_ALIGN_SIZE,
                            );

                            // When `prefault` is set by vm_restore, memory manager
                            // will create ram region with `prefault` option in
                            // restore config rather than same option in zone
                            let region = MemoryManager::create_ram_region(
                                &None,
                                0,
                                start_addr,
                                hotplug_size as usize,
                                match prefault {
                                    Some(pf) => pf,
                                    None => zone.prefault,
                                },
                                zone.shared,
                                zone.hugepages,
                                zone.hugepage_size,
                                zone.host_numa_node,
                                None,
                                None,
                                0,
                                config.thp,
                            )?;

                            guest_memory = guest_memory
                                .insert_region(Arc::clone(&region))
                                .map_err(Error::GuestMemory)?;

                            let hotplugged_size = zone.hotplugged_size.unwrap_or(0);
                            let region_size = region.len();
                            memory_zone.virtio_mem_zone = Some(VirtioMemZone {
                                region,
                                virtio_device: None,
                                hotplugged_size,
                                hugepages: zone.hugepages,
                                blocks_state: Arc::new(Mutex::new(BlocksState::new(region_size))),
                            });

                            start_of_device_area = start_addr
                                .checked_add(hotplug_size)
                                .ok_or(Error::GuestAddressOverFlow)?;
                        }
                    }
                } else {
                    return Err(Error::MissingZoneIdentifier);
                }
            }

            let mut hotplug_slots = Vec::with_capacity(HOTPLUG_COUNT);
            hotplug_slots.resize_with(HOTPLUG_COUNT, HotPlugState::default);

            (
                start_of_device_area,
                ram_size,
                ram_size,
                arch_mem_regions,
                memory_zones,
                guest_memory,
                boot_guest_memory,
                hotplug_slots,
                0,
                0,
                0,
            )
        };

        let guest_memory = GuestMemoryAtomic::new(guest_memory);
        // device_memory starts as an independent container holding the same
        // RAM regions as guest_memory. Region Arcs are shared (no extra mmap),
        // but the two containers evolve independently afterwards: RAM changes
        // are double-written via add_region(), while device-backed regions
        // (PMEM/SHM/...) are inserted into device_memory only via
        // add_device_region().
        let device_memory = GuestMemoryAtomic::new(guest_memory.memory().deref().clone());

        // Both MMIO and PIO address spaces start at address 0.
        let allocator = Arc::new(Mutex::new(
            SystemAllocator::new(
                #[cfg(target_arch = "x86_64")]
                {
                    GuestAddress(0)
                },
                #[cfg(target_arch = "x86_64")]
                {
                    1 << 16
                },
                start_of_platform_device_area,
                PLATFORM_DEVICE_AREA_SIZE,
                layout::MEM_32BIT_DEVICES_START,
                layout::MEM_32BIT_DEVICES_SIZE,
                #[cfg(target_arch = "x86_64")]
                vec![GsiApic::new(
                    X86_64_IRQ_BASE,
                    ioapic::NUM_IOAPIC_PINS as u32 - X86_64_IRQ_BASE,
                )],
            )
            .ok_or(Error::CreateSystemAllocator)?,
        ));

        #[cfg(not(feature = "tdx"))]
        let dynamic = true;
        #[cfg(feature = "tdx")]
        let dynamic = !tdx_enabled;

        let acpi_address = if dynamic
            && config.hotplug_method == HotplugMethod::Acpi
            && (config.hotplug_size.unwrap_or_default() > 0)
        {
            Some(
                allocator
                    .lock()
                    .unwrap()
                    .allocate_platform_mmio_addresses(None, MEMORY_MANAGER_ACPI_SIZE as u64, None)
                    .ok_or(Error::AllocateMmioAddress)?,
            )
        } else {
            None
        };

        // If running on SGX the start of device area and RAM area may diverge but
        // at this point they are next to each other.
        let end_of_ram_area = start_of_device_area.unchecked_sub(1);
        let ram_allocator = AddressAllocator::new(GuestAddress(0), start_of_device_area.0).unwrap();

        let mut memory_manager = MemoryManager {
            boot_guest_memory,
            guest_memory,
            device_memory,
            next_memory_slot,
            start_of_device_area,
            end_of_device_area,
            end_of_ram_area,
            vm,
            hotplug_slots,
            selected_slot,
            mergeable: config.mergeable,
            allocator,
            hotplug_method: config.hotplug_method,
            boot_ram,
            current_ram,
            next_hotplug_slot,
            shared: config.shared,
            hugepages: config.hugepages,
            has_hugepages,
            hugepage_size: config.hugepage_size,
            prefault: config.prefault,
            #[cfg(target_arch = "x86_64")]
            sgx_epc_region: None,
            user_provided_zones,
            snapshot_memory_ranges: MemoryRangeTable::default(),
            soft_dirty_armed: AtomicBool::new(false),
            memory_zones,
            guest_ram_mappings: Vec::new(),
            acpi_address,
            log_dirty: dynamic, // Cannot log dirty pages on a TD
            arch_mem_regions,
            ram_allocator,
            dynamic,
            dirty_log: config.dirty_log,
            manual_dirty_log: false,
            manual_dirty_log_protect2: false,
            dirty_log_state: Mutex::new(ManualDirtyLogState::default()),
            #[cfg(target_arch = "aarch64")]
            uefi_flash: None,
            thp: config.thp,
            thp_disabled,
        };

        memory_manager.allocate_address_space()?;

        #[cfg(target_arch = "aarch64")]
        memory_manager.add_uefi_flash()?;

        #[cfg(target_arch = "x86_64")]
        if let Some(sgx_epc_config) = sgx_epc_config {
            memory_manager.setup_sgx(sgx_epc_config)?;
        }

        memory_manager.init_dirty_log().map_err(Error::Dirtylog)?;

        Ok(Arc::new(Mutex::new(memory_manager)))
    }

    pub fn new_from_snapshot(
        snapshot: &Snapshot,
        vm: Arc<dyn hypervisor::Vm>,
        config: &MemoryConfig,
        source_url: Option<&str>,
        prefault: bool,
        phys_bits: u8,
        memory_vol_url: Option<&str>,
    ) -> Result<Arc<Mutex<MemoryManager>>, Error> {
        if let Some(source_url) = source_url {
            let memory_file_target =
                MemorySnapshotFile::from_snapshot_url(source_url, memory_vol_url)
                    .map_err(Error::Restore)?;

            let fast_restore = Self::support_fast_restore_check(config);
            let memory_file = if fast_restore {
                info!("restore non-shared map, speed up restore by share map memory file");
                Some(
                    memory_file_target
                        .open_read()
                        .map_err(Error::SnapshotOpen)?,
                )
            } else {
                None
            };

            let mem_snapshot: MemoryManagerSnapshotData = snapshot
                .to_state(MEMORY_MANAGER_SNAPSHOT_ID)
                .map_err(Error::Restore)?;

            let mm = MemoryManager::new(
                vm,
                config,
                Some(prefault),
                phys_bits,
                #[cfg(feature = "tdx")]
                false,
                Some(&mem_snapshot),
                None,
                memory_file,
                #[cfg(target_arch = "x86_64")]
                None,
            )?;

            if !fast_restore {
                info!("restore shared map, fall back to slow restore");
                mm.lock()
                    .unwrap()
                    .fill_saved_regions(memory_file_target.path, mem_snapshot.memory_ranges)?;
            }

            Ok(mm)
        } else {
            Err(Error::RestoreMissingSourceUrl)
        }
    }

    fn support_fast_restore_check(config: &MemoryConfig) -> bool {
        !config.exist_shared() && !config.has_hotplug_virtio_mem()
    }

    fn memfd_create(name: &ffi::CStr, flags: u32) -> Result<RawFd, io::Error> {
        let res = unsafe { libc::syscall(libc::SYS_memfd_create, name.as_ptr(), flags) };

        if res < 0 {
            Err(io::Error::last_os_error())
        } else {
            Ok(res as RawFd)
        }
    }

    fn mbind(
        addr: *mut u8,
        len: u64,
        mode: u32,
        nodemask: Vec<u64>,
        maxnode: u64,
        flags: u32,
    ) -> Result<(), io::Error> {
        let res = unsafe {
            libc::syscall(
                libc::SYS_mbind,
                addr as *mut libc::c_void,
                len,
                mode,
                nodemask.as_ptr(),
                maxnode,
                flags,
            )
        };

        if res < 0 {
            Err(io::Error::last_os_error())
        } else {
            Ok(())
        }
    }

    fn create_anonymous_file(
        size: usize,
        hugepages: bool,
        hugepage_size: Option<u64>,
    ) -> Result<FileOffset, Error> {
        let fd = Self::memfd_create(
            &ffi::CString::new("ch_ram").unwrap(),
            libc::MFD_CLOEXEC
                | if hugepages {
                    libc::MFD_HUGETLB
                        | if let Some(hugepage_size) = hugepage_size {
                            /*
                             * From the Linux kernel:
                             * Several system calls take a flag to request "hugetlb" huge pages.
                             * Without further specification, these system calls will use the
                             * system's default huge page size.  If a system supports multiple
                             * huge page sizes, the desired huge page size can be specified in
                             * bits [26:31] of the flag arguments.  The value in these 6 bits
                             * will encode the log2 of the huge page size.
                             */

                            hugepage_size.trailing_zeros() << 26
                        } else {
                            // Use the system default huge page size
                            0
                        }
                } else {
                    0
                },
        )
        .map_err(Error::SharedFileCreate)?;

        let f = unsafe { File::from_raw_fd(fd) };
        f.set_len(size as u64).map_err(Error::SharedFileSetLen)?;

        Ok(FileOffset::new(f, 0))
    }

    fn open_backing_file(
        backing_file: &PathBuf,
        file_offset: u64,
        size: usize,
    ) -> Result<FileOffset, Error> {
        if backing_file.is_dir() {
            // Override file offset as it does not apply in this case.
            info!(
                "Ignoring file offset since the backing file is a \
                        temporary file created from the specified directory."
            );
            let fs_str = format!("{}{}", backing_file.display(), "/tmpfile_XXXXXX");
            let fs = ffi::CString::new(fs_str).unwrap();
            let mut path = fs.as_bytes_with_nul().to_owned();
            let path_ptr = path.as_mut_ptr() as *mut _;
            let fd = unsafe { libc::mkstemp(path_ptr) };
            unsafe { libc::unlink(path_ptr) };
            let f = unsafe { File::from_raw_fd(fd) };
            f.set_len(size as u64).map_err(Error::SharedFileSetLen)?;

            Ok(FileOffset::new(f, 0))
        } else {
            let f = OpenOptions::new()
                .read(true)
                .write(true)
                .open(backing_file)
                .map_err(Error::SharedFileCreate)?;

            Ok(FileOffset::new(f, file_offset))
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub fn create_ram_region(
        backing_file: &Option<PathBuf>,
        file_offset: u64,
        start_addr: GuestAddress,
        size: usize,
        prefault: bool,
        shared: bool,
        hugepages: bool,
        hugepage_size: Option<u64>,
        host_numa_node: Option<u32>,
        existing_memory_file: Option<File>,
        snap_file: Option<File>,
        snap_offset: u64,
        thp: bool,
    ) -> Result<Arc<GuestRegionMmap>, Error> {
        let mut mmap_flags = libc::MAP_NORESERVE;

        // The duplication of mmap_flags ORing here is unfortunate but it also makes
        // the complexity of the handling clear.
        let fo = if let Some(f) = snap_file {
            mmap_flags |= libc::MAP_PRIVATE;
            Some(FileOffset::new(f, snap_offset))
        } else if let Some(f) = existing_memory_file {
            // It must be MAP_SHARED as we wouldn't already have an FD
            mmap_flags |= libc::MAP_SHARED;
            Some(FileOffset::new(f, file_offset))
        } else if let Some(backing_file) = backing_file {
            if shared {
                mmap_flags |= libc::MAP_SHARED;
            } else {
                mmap_flags |= libc::MAP_PRIVATE;
            }
            Some(Self::open_backing_file(backing_file, file_offset, size)?)
        } else if shared || hugepages {
            // For hugepages we must also MAP_SHARED otherwise we will trigger #4805
            // because the MAP_PRIVATE will trigger CoW against the backing file with
            // the VFIO pinning
            mmap_flags |= libc::MAP_SHARED;
            Some(Self::create_anonymous_file(size, hugepages, hugepage_size)?)
        } else {
            mmap_flags |= libc::MAP_PRIVATE | libc::MAP_ANONYMOUS;
            None
        };

        if prefault {
            mmap_flags |= libc::MAP_POPULATE;
        }

        let region = GuestRegionMmap::new(
            MmapRegion::build(fo, size, libc::PROT_READ | libc::PROT_WRITE, mmap_flags)
                .map_err(Error::GuestMemoryRegion)?,
            start_addr,
        )
        .map_err(Error::GuestMemory)?;

        if region.file_offset().is_none() && thp {
            info!(
                "Anonymous mapping at 0x{:x} (size = 0x{:x})",
                region.as_ptr() as u64,
                size
            );
            let ret = unsafe { libc::madvise(region.as_ptr() as _, size, libc::MADV_HUGEPAGE) };
            if ret != 0 {
                let e = io::Error::last_os_error();
                warn!("Failed to mark pages as THP eligible: {}", e);
            }
        }

        // Apply NUMA policy if needed.
        if let Some(node) = host_numa_node {
            let addr = region.deref().as_ptr();
            let len = region.deref().size() as u64;
            let mode = MPOL_BIND;
            let mut nodemask: Vec<u64> = Vec::new();
            let flags = MPOL_MF_STRICT | MPOL_MF_MOVE;

            // Linux is kind of buggy in the way it interprets maxnode as it
            // will cut off the last node. That's why we have to add 1 to what
            // we would consider as the proper maxnode value.
            let maxnode = node as u64 + 1 + 1;

            // Allocate the right size for the vector.
            nodemask.resize((node as usize / 64) + 1, 0);

            // Fill the global bitmask through the nodemask vector.
            let idx = (node / 64) as usize;
            let shift = node % 64;
            nodemask[idx] |= 1u64 << shift;

            // Policies are enforced by using MPOL_MF_MOVE flag as it will
            // force the kernel to move all pages that might have been already
            // allocated to the proper set of NUMA nodes. MPOL_MF_STRICT is
            // used to throw an error if MPOL_MF_MOVE didn't succeed.
            // MPOL_BIND is the selected mode as it specifies a strict policy
            // that restricts memory allocation to the nodes specified in the
            // nodemask.
            Self::mbind(addr, len, mode, nodemask, maxnode, flags)
                .map_err(Error::ApplyNumaPolicy)?;
        }

        Ok(Arc::new(region))
    }

    // Update the GuestMemoryMmap with the new range
    //
    // RAM changes must be double-written: first into device_memory so any
    // virtio backend activation immediately sees the new region, then into
    // guest_memory (the RAM-only view used by snapshot/coredump/migration).
    // The two containers are independent (see constructor); region Arcs are
    // shared, so this only clones a small Vec and bumps refcounts.
    fn add_region(&mut self, region: Arc<GuestRegionMmap>) -> Result<(), Error> {
        // 1) Update device_memory first.
        let new_device_memory = self
            .device_memory
            .memory()
            .insert_region(Arc::clone(&region))
            .map_err(Error::GuestMemory)?;
        self.device_memory
            .lock()
            .unwrap()
            .replace(new_device_memory);

        // 2) Update guest_memory (RAM view).
        let new_guest_memory = self
            .guest_memory
            .memory()
            .insert_region(region)
            .map_err(Error::GuestMemory)?;
        self.guest_memory.lock().unwrap().replace(new_guest_memory);

        Ok(())
    }

    /// Insert a device-backed region (e.g. virtio-pmem, virtio-fs DAX
    /// window, ivshmem) into the device_memory view ONLY. The region will
    /// NOT be visible through guest_memory(), so it does not affect
    /// snapshot, migration, coredump, or firmware-loading paths.
    pub fn add_device_region(&mut self, region: Arc<GuestRegionMmap>) -> Result<(), Error> {
        let new_device_memory = self
            .device_memory
            .memory()
            .insert_region(region)
            .map_err(Error::GuestMemory)?;
        self.device_memory
            .lock()
            .unwrap()
            .replace(new_device_memory);
        Ok(())
    }

    /// Remove a previously inserted device-backed region from device_memory.
    /// `start_addr`/`size` must match the region exactly (vm-memory requires
    /// an exact-size match, otherwise it returns `InvalidGuestRegion`).
    /// Use this in the unmap path of dynamically-mapped device segments
    /// (e.g. ivshmem unmap_region) so device_memory does not retain a dead
    /// reference to a region whose KVM slot has just been removed.
    pub fn remove_device_region(
        &mut self,
        start_addr: GuestAddress,
        size: GuestUsize,
    ) -> Result<(), Error> {
        let (new_device_memory, _removed) = self
            .device_memory
            .memory()
            .remove_region(start_addr, size)
            .map_err(Error::GuestMemory)?;
        self.device_memory
            .lock()
            .unwrap()
            .replace(new_device_memory);
        Ok(())
    }

    //
    // Calculate the start address of an area next to RAM.
    //
    // If memory hotplug is allowed, the start address needs to be aligned
    // (rounded-up) to 128MiB boundary.
    // If memory hotplug is not allowed, there is no alignment required.
    // And it must also start at the 64bit start.
    fn start_addr(mem_end: GuestAddress, allow_mem_hotplug: bool) -> Result<GuestAddress, Error> {
        let mut start_addr = if allow_mem_hotplug {
            GuestAddress(mem_end.0 | ((128 << 20) - 1))
        } else {
            mem_end
        };

        start_addr = start_addr
            .checked_add(1)
            .ok_or(Error::GuestAddressOverFlow)?;

        if mem_end < arch::layout::MEM_32BIT_RESERVED_START {
            return Ok(arch::layout::RAM_64BIT_START);
        }

        Ok(start_addr)
    }

    pub fn add_ram_region(
        &mut self,
        start_addr: GuestAddress,
        size: usize,
    ) -> Result<Arc<GuestRegionMmap>, Error> {
        // Allocate memory for the region
        let region = MemoryManager::create_ram_region(
            &None,
            0,
            start_addr,
            size,
            self.prefault,
            self.shared,
            self.hugepages,
            self.hugepage_size,
            None,
            None,
            None,
            0,
            self.thp,
        )?;

        // Map it into the guest
        let slot = self.create_userspace_mapping(
            region.start_addr().0,
            region.len(),
            region.as_ptr() as u64,
            self.mergeable,
            false,
            self.log_dirty,
        )?;
        self.guest_ram_mappings.push(GuestRamMapping {
            gpa: region.start_addr().raw_value(),
            size: region.len(),
            slot,
            zone_id: DEFAULT_MEMORY_ZONE.to_string(),
            virtio_mem: false,
            file_offset: 0,
        });

        self.add_region(Arc::clone(&region))?;

        Ok(region)
    }

    fn hotplug_ram_region(&mut self, size: usize) -> Result<Arc<GuestRegionMmap>, Error> {
        info!("Hotplugging new RAM: {}", size);

        // Check that there is a free slot
        if self.next_hotplug_slot >= HOTPLUG_COUNT {
            return Err(Error::NoSlotAvailable);
        }

        // "Inserted" DIMM must have a size that is a multiple of 128MiB
        if size % (128 << 20) != 0 {
            return Err(Error::InvalidSize);
        }

        let start_addr = MemoryManager::start_addr(self.guest_memory.memory().last_addr(), true)?;

        if start_addr
            .checked_add((size - 1).try_into().unwrap())
            .unwrap()
            > self.end_of_ram_area
        {
            return Err(Error::InsufficientHotplugRam);
        }

        let region = self.add_ram_region(start_addr, size)?;

        // Add region to the list of regions associated with the default
        // memory zone.
        if let Some(memory_zone) = self.memory_zones.get_mut(DEFAULT_MEMORY_ZONE) {
            memory_zone.regions.push(Arc::clone(&region));
        }

        // Tell the allocator
        self.ram_allocator
            .allocate(Some(start_addr), size as GuestUsize, None)
            .ok_or(Error::MemoryRangeAllocation)?;

        // Update the slot so that it can be queried via the I/O port
        let slot = &mut self.hotplug_slots[self.next_hotplug_slot];
        slot.active = true;
        slot.inserting = true;
        slot.base = region.start_addr().0;
        slot.length = region.len();

        self.next_hotplug_slot += 1;

        Ok(region)
    }

    pub fn guest_memory(&self) -> GuestMemoryAtomic<GuestMemoryMmap> {
        self.guest_memory.clone()
    }

    /// Return the device-memory view: RAM + device-backed regions.
    /// Use this for any virtio/DMA backend that may need to access GPAs
    /// pointing into device-mapped host memory (e.g. PMEM).
    pub fn device_memory(&self) -> GuestMemoryAtomic<GuestMemoryMmap> {
        self.device_memory.clone()
    }

    pub fn boot_guest_memory(&self) -> GuestMemoryMmap {
        self.boot_guest_memory.clone()
    }

    pub fn allocator(&self) -> Arc<Mutex<SystemAllocator>> {
        self.allocator.clone()
    }

    pub fn start_of_device_area(&self) -> GuestAddress {
        self.start_of_device_area
    }

    pub fn end_of_device_area(&self) -> GuestAddress {
        self.end_of_device_area
    }

    pub fn allocate_memory_slot(&mut self) -> u32 {
        let slot_id = self.next_memory_slot;
        self.next_memory_slot += 1;
        slot_id
    }

    pub fn create_userspace_mapping(
        &mut self,
        guest_phys_addr: u64,
        memory_size: u64,
        userspace_addr: u64,
        mergeable: bool,
        readonly: bool,
        log_dirty: bool,
    ) -> Result<u32, Error> {
        let slot = self.allocate_memory_slot();
        let mem_region = self.vm.make_user_memory_region(
            slot,
            guest_phys_addr,
            memory_size,
            userspace_addr,
            readonly,
            log_dirty,
        );

        info!(
            "Creating userspace mapping: {:x} -> {:x} {:x}, slot {}",
            guest_phys_addr, userspace_addr, memory_size, slot
        );

        self.vm
            .create_user_memory_region(mem_region)
            .map_err(Error::CreateUserMemoryRegion)?;

        // Mark the pages as mergeable if explicitly asked for.
        if mergeable {
            // Safe because the address and size are valid since the
            // mmap succeeded.
            let ret = unsafe {
                libc::madvise(
                    userspace_addr as *mut libc::c_void,
                    memory_size as libc::size_t,
                    libc::MADV_MERGEABLE,
                )
            };
            if ret != 0 {
                let err = io::Error::last_os_error();
                // Safe to unwrap because the error is constructed with
                // last_os_error(), which ensures the output will be Some().
                let errno = err.raw_os_error().unwrap();
                if errno == libc::EINVAL {
                    warn!("kernel not configured with CONFIG_KSM");
                } else {
                    warn!("madvise error: {}", err);
                }
                warn!("failed to mark pages as mergeable");
            }
        }

        info!(
            "Created userspace mapping: {:x} -> {:x} {:x}",
            guest_phys_addr, userspace_addr, memory_size
        );

        Ok(slot)
    }

    pub fn remove_userspace_mapping(
        &mut self,
        guest_phys_addr: u64,
        memory_size: u64,
        userspace_addr: u64,
        mergeable: bool,
        slot: u32,
    ) -> Result<(), Error> {
        let mem_region = self.vm.make_user_memory_region(
            slot,
            guest_phys_addr,
            memory_size,
            userspace_addr,
            false, /* readonly -- don't care */
            false, /* log dirty */
        );

        self.vm
            .remove_user_memory_region(mem_region)
            .map_err(Error::RemoveUserMemoryRegion)?;

        // Mark the pages as unmergeable if there were previously marked as
        // mergeable.
        if mergeable {
            // Safe because the address and size are valid as the region was
            // previously advised.
            let ret = unsafe {
                libc::madvise(
                    userspace_addr as *mut libc::c_void,
                    memory_size as libc::size_t,
                    libc::MADV_UNMERGEABLE,
                )
            };
            if ret != 0 {
                let err = io::Error::last_os_error();
                // Safe to unwrap because the error is constructed with
                // last_os_error(), which ensures the output will be Some().
                let errno = err.raw_os_error().unwrap();
                if errno == libc::EINVAL {
                    warn!("kernel not configured with CONFIG_KSM");
                } else {
                    warn!("madvise error: {}", err);
                }
                warn!("failed to mark pages as unmergeable");
            }
        }

        info!(
            "Removed userspace mapping: {:x} -> {:x} {:x}",
            guest_phys_addr, userspace_addr, memory_size
        );

        Ok(())
    }

    pub fn virtio_mem_resize(&mut self, id: &str, size: u64) -> Result<(), Error> {
        if let Some(memory_zone) = self.memory_zones.get_mut(id) {
            if let Some(virtio_mem_zone) = &mut memory_zone.virtio_mem_zone {
                if let Some(virtio_mem_device) = virtio_mem_zone.virtio_device.as_ref() {
                    virtio_mem_device
                        .lock()
                        .unwrap()
                        .resize(size)
                        .map_err(Error::VirtioMemResizeFail)?;
                }

                // Keep the hotplugged_size up to date.
                virtio_mem_zone.hotplugged_size = size;
            } else {
                error!("Failed resizing virtio-mem region: No virtio-mem handler");
                return Err(Error::MissingVirtioMemHandler);
            }

            return Ok(());
        }

        error!("Failed resizing virtio-mem region: Unknown memory zone");
        Err(Error::UnknownMemoryZone)
    }

    /// In case this function resulted in adding a new memory region to the
    /// guest memory, the new region is returned to the caller. The virtio-mem
    /// use case never adds a new region as the whole hotpluggable memory has
    /// already been allocated at boot time.
    pub fn resize(&mut self, desired_ram: u64) -> Result<Option<Arc<GuestRegionMmap>>, Error> {
        if self.user_provided_zones {
            error!(
                "Not allowed to resize guest memory when backed with user \
                defined memory zones."
            );
            return Err(Error::InvalidResizeWithMemoryZones);
        }

        let mut region: Option<Arc<GuestRegionMmap>> = None;
        match self.hotplug_method {
            HotplugMethod::VirtioMem => {
                if desired_ram >= self.boot_ram {
                    if !self.dynamic {
                        return Ok(region);
                    }

                    self.virtio_mem_resize(DEFAULT_MEMORY_ZONE, desired_ram - self.boot_ram)?;
                    self.current_ram = desired_ram;
                }
            }
            HotplugMethod::Acpi => {
                if desired_ram > self.current_ram {
                    if !self.dynamic {
                        return Ok(region);
                    }

                    region =
                        Some(self.hotplug_ram_region((desired_ram - self.current_ram) as usize)?);
                    self.current_ram = desired_ram;
                }
            }
        }
        Ok(region)
    }

    pub fn resize_zone(&mut self, id: &str, virtio_mem_size: u64) -> Result<(), Error> {
        if !self.user_provided_zones {
            error!(
                "Not allowed to resize guest memory zone when no zone is \
                defined."
            );
            return Err(Error::ResizeZone);
        }

        self.virtio_mem_resize(id, virtio_mem_size)
    }

    #[cfg(target_arch = "x86_64")]
    pub fn setup_sgx(&mut self, sgx_epc_config: Vec<SgxEpcConfig>) -> Result<(), Error> {
        let file = OpenOptions::new()
            .read(true)
            .open("/dev/sgx_provision")
            .map_err(Error::SgxProvisionOpen)?;
        self.vm
            .enable_sgx_attribute(file)
            .map_err(Error::SgxEnableProvisioning)?;

        // Go over each EPC section and verify its size is a 4k multiple. At
        // the same time, calculate the total size needed for the contiguous
        // EPC region.
        let mut epc_region_size = 0;
        for epc_section in sgx_epc_config.iter() {
            if epc_section.size == 0 {
                return Err(Error::EpcSectionSizeInvalid);
            }
            if epc_section.size & (SGX_PAGE_SIZE - 1) != 0 {
                return Err(Error::EpcSectionSizeInvalid);
            }

            epc_region_size += epc_section.size;
        }

        // Place the SGX EPC region on a 4k boundary between the RAM and the device area
        let epc_region_start = GuestAddress(
            ((self.start_of_device_area.0 + SGX_PAGE_SIZE - 1) / SGX_PAGE_SIZE) * SGX_PAGE_SIZE,
        );

        self.start_of_device_area = epc_region_start
            .checked_add(epc_region_size)
            .ok_or(Error::GuestAddressOverFlow)?;

        let mut sgx_epc_region = SgxEpcRegion::new(epc_region_start, epc_region_size as GuestUsize);
        info!(
            "SGX EPC region: 0x{:x} (0x{:x})",
            epc_region_start.0, epc_region_size
        );

        // Each section can be memory mapped into the allocated region.
        let mut epc_section_start = epc_region_start.raw_value();
        for epc_section in sgx_epc_config.iter() {
            let file = OpenOptions::new()
                .read(true)
                .write(true)
                .open("/dev/sgx_vepc")
                .map_err(Error::SgxVirtEpcOpen)?;

            let prot = PROT_READ | PROT_WRITE;
            let mut flags = MAP_NORESERVE | MAP_SHARED;
            if epc_section.prefault {
                flags |= MAP_POPULATE;
            }

            // We can't use the vm-memory crate to perform the memory mapping
            // here as it would try to ensure the size of the backing file is
            // matching the size of the expected mapping. The /dev/sgx_vepc
            // device does not work that way, it provides a file descriptor
            // which is not matching the mapping size, as it's a just a way to
            // let KVM know that an EPC section is being created for the guest.
            let host_addr = unsafe {
                libc::mmap(
                    std::ptr::null_mut(),
                    epc_section.size as usize,
                    prot,
                    flags,
                    file.as_raw_fd(),
                    0,
                )
            } as u64;

            info!(
                "Adding SGX EPC section: 0x{:x} (0x{:x})",
                epc_section_start, epc_section.size
            );

            let _mem_slot = self.create_userspace_mapping(
                epc_section_start,
                epc_section.size,
                host_addr,
                false,
                false,
                false,
            )?;

            sgx_epc_region.insert(
                epc_section.id.clone(),
                SgxEpcSection::new(
                    GuestAddress(epc_section_start),
                    epc_section.size as GuestUsize,
                ),
            );

            epc_section_start += epc_section.size;
        }

        self.sgx_epc_region = Some(sgx_epc_region);

        Ok(())
    }

    #[cfg(target_arch = "x86_64")]
    pub fn sgx_epc_region(&self) -> &Option<SgxEpcRegion> {
        &self.sgx_epc_region
    }

    pub fn is_hardlink(f: &File) -> bool {
        let mut stat = std::mem::MaybeUninit::<libc::stat>::uninit();
        let ret = unsafe { libc::fstat(f.as_raw_fd(), stat.as_mut_ptr()) };
        if ret != 0 {
            error!("Couldn't fstat the backing file");
            return false;
        }

        unsafe { (*stat.as_ptr()).st_nlink as usize > 0 }
    }

    pub fn memory_zones(&self) -> &MemoryZones {
        &self.memory_zones
    }

    pub fn memory_zones_mut(&mut self) -> &mut MemoryZones {
        &mut self.memory_zones
    }

    pub fn memory_range_table(
        &self,
        snapshot: bool,
    ) -> std::result::Result<MemoryRangeTable, MigratableError> {
        let mut table = MemoryRangeTable::default();

        for memory_zone in self.memory_zones.values() {
            if let Some(virtio_mem_zone) = memory_zone.virtio_mem_zone() {
                table.extend(virtio_mem_zone.plugged_ranges());
            }

            for region in memory_zone.regions() {
                if snapshot {
                    if let Some(file_offset) = region.file_offset() {
                        if (region.flags() & libc::MAP_SHARED == libc::MAP_SHARED)
                            && Self::is_hardlink(file_offset.file())
                        {
                            // In this very specific case, we know the memory
                            // region is backed by a file on the host filesystem
                            // that can be accessed by the user, and additionally
                            // the mapping is shared, which means that modifications
                            // to the content are written to the actual file.
                            // When meeting these conditions, we can skip the
                            // copy of the memory content for this specific region,
                            // as we can assume the user will have it saved through
                            // the backing file already.
                            continue;
                        }
                    }
                }

                table.push(MemoryRange {
                    gpa: region.start_addr().raw_value(),
                    length: region.len(),
                });
            }
        }

        Ok(table)
    }

    pub fn snapshot_data(&self) -> MemoryManagerSnapshotData {
        MemoryManagerSnapshotData {
            memory_ranges: self.snapshot_memory_ranges.clone(),
            guest_ram_mappings: self.guest_ram_mappings.clone(),
            start_of_device_area: self.start_of_device_area.0,
            boot_ram: self.boot_ram,
            current_ram: self.current_ram,
            arch_mem_regions: self.arch_mem_regions.clone(),
            hotplug_slots: self.hotplug_slots.clone(),
            next_memory_slot: self.next_memory_slot,
            selected_slot: self.selected_slot,
            next_hotplug_slot: self.next_hotplug_slot,
        }
    }

    pub fn memory_slot_fds(&self) -> HashMap<u32, RawFd> {
        let mut memory_slot_fds = HashMap::new();
        for guest_ram_mapping in &self.guest_ram_mappings {
            let slot = guest_ram_mapping.slot;
            let guest_memory = self.guest_memory.memory();
            let file = guest_memory
                .find_region(GuestAddress(guest_ram_mapping.gpa))
                .unwrap()
                .file_offset()
                .unwrap()
                .file();
            memory_slot_fds.insert(slot, file.as_raw_fd());
        }
        memory_slot_fds
    }

    pub fn acpi_address(&self) -> Option<GuestAddress> {
        self.acpi_address
    }

    pub fn num_guest_ram_mappings(&self) -> u32 {
        self.guest_ram_mappings.len() as u32
    }

    #[cfg(target_arch = "aarch64")]
    pub fn uefi_flash(&self) -> GuestMemoryAtomic<GuestMemoryMmap> {
        self.uefi_flash.as_ref().unwrap().clone()
    }

    #[cfg(feature = "guest_debug")]
    pub fn coredump_memory_regions(&self, mem_offset: u64) -> CoredumpMemoryRegions {
        let mut mapping_sorted_by_gpa = self.guest_ram_mappings.clone();
        mapping_sorted_by_gpa.sort_by_key(|m| m.gpa);

        let mut mem_offset_in_elf = mem_offset;
        let mut ram_maps = BTreeMap::new();
        for mapping in mapping_sorted_by_gpa.iter() {
            ram_maps.insert(
                mapping.gpa,
                CoredumpMemoryRegion {
                    mem_offset_in_elf,
                    mem_size: mapping.size,
                },
            );
            mem_offset_in_elf += mapping.size;
        }

        CoredumpMemoryRegions { ram_maps }
    }

    #[cfg(feature = "guest_debug")]
    pub fn coredump_iterate_save_mem(
        &mut self,
        dump_state: &DumpState,
    ) -> std::result::Result<(), GuestDebuggableError> {
        let snapshot_memory_ranges = self
            .memory_range_table(false)
            .map_err(|e| GuestDebuggableError::Coredump(e.into()))?;

        if snapshot_memory_ranges.is_empty() {
            return Ok(());
        }

        let coredump_file = dump_state.file.as_ref().unwrap();

        let guest_memory = self.guest_memory.memory();
        let mut total_bytes: u64 = 0;

        for range in snapshot_memory_ranges.regions() {
            let mut offset: u64 = 0;
            loop {
                let bytes_written = guest_memory
                    .write_volatile_to(
                        GuestAddress(range.gpa + offset),
                        &mut coredump_file.as_fd(),
                        (range.length - offset) as usize,
                    )
                    .map_err(|e| GuestDebuggableError::Coredump(e.into()))?;
                offset += bytes_written as u64;
                total_bytes += bytes_written as u64;

                if offset == range.length {
                    break;
                }
            }
        }

        debug!("coredump total bytes {}", total_bytes);
        Ok(())
    }

    pub fn receive_memory_regions<F>(
        &mut self,
        ranges: &MemoryRangeTable,
        fd: &mut F,
    ) -> std::result::Result<(), MigratableError>
    where
        F: ReadVolatile,
    {
        let guest_memory = self.guest_memory();
        let mem = guest_memory.memory();

        for range in ranges.regions() {
            let mut offset: u64 = 0;
            // Here we are manually handling the retry in case we can't the
            // whole region at once because we can't use the implementation
            // from vm-memory::GuestMemory of read_exact_from() as it is not
            // following the correct behavior. For more info about this issue
            // see: https://github.com/rust-vmm/vm-memory/issues/174
            loop {
                let bytes_read = mem
                    .read_volatile_from(
                        GuestAddress(range.gpa + offset),
                        fd,
                        (range.length - offset) as usize,
                    )
                    .map_err(|e| {
                        MigratableError::MigrateReceive(anyhow!(
                            "Error receiving memory from socket: {}",
                            e
                        ))
                    })?;
                offset += bytes_read as u64;

                if offset == range.length {
                    break;
                }
            }
        }

        Ok(())
    }

    pub fn init_dirty_log(&mut self) -> result::Result<(), MigratableError> {
        if self.dirty_log {
            return self.start_kvm_dirty_log();
        }
        Ok(())
    }

    fn start_kvm_dirty_log(&self) -> result::Result<(), MigratableError> {
        self.vm.start_dirty_log().map_err(|e| {
            MigratableError::MigrateSend(anyhow!("Error starting VM dirty log {}", e))
        })?;
        for r in self.guest_memory.memory().iter() {
            r.bitmap().reset();
        }
        Ok(())
    }

    fn clear_all_kvm_dirty_logs(&self) -> result::Result<(), MigratableError> {
        for r in &self.guest_ram_mappings {
            let bm = self.vm.get_dirty_log(r.slot, r.gpa, r.size).map_err(|e| {
                MigratableError::MigrateSend(anyhow!("Error getting VM dirty log {}", e))
            })?;
            self.vm.clear_dirty_log(r.slot, r.size, &bm).map_err(|e| {
                MigratableError::MigrateSend(anyhow!("Error clearing VM dirty log {}", e))
            })?;
        }
        Ok(())
    }

    /// Enables KVM manual dirty-log tracking when THP is disabled and safe.
    pub fn try_enable_manual_dirty_log(&mut self) {
        self.try_enable_manual_dirty_log_with(self.thp_disabled || host_thp_is_never());
    }

    fn try_enable_manual_dirty_log_with(&mut self, no_thp: bool) {
        let has_virtio_mem = self
            .memory_zones
            .values()
            .any(|z| z.virtio_mem_zone().is_some());
        if self.dirty_log
            || !self.log_dirty
            || self.has_hugepages
            || self.shared
            || has_virtio_mem
            || !no_thp
        {
            return;
        }
        if !self.manual_dirty_log_protect2 {
            match self.vm.enable_manual_dirty_log_protect2() {
                Ok(true) => self.manual_dirty_log_protect2 = true,
                Ok(false) => return,
                Err(e) => {
                    warn!(
                        "Failed to enable KVM_CAP_MANUAL_DIRTY_LOG_PROTECT2 ({e}); \
                         falling back to pagemap"
                    );
                    return;
                }
            }
        }
        match self.start_kvm_dirty_log() {
            Ok(()) => {
                self.manual_dirty_log = true;
                info!("Enabled KVM manual dirty-log tracking");
            }
            Err(e) => {
                warn!("Failed to start KVM manual dirty-log ({e}); rolling back to pagemap");
                let _ = self.vm.stop_dirty_log();
            }
        }
    }

    /// Disables KVM manual dirty-log tracking (e.g. before hotplugging external DMA).
    pub fn disable_manual_dirty_log(&mut self) {
        if !self.manual_dirty_log {
            return;
        }
        self.manual_dirty_log = false;
        self.dirty_log_state.lock().unwrap().clear();
        let _ = self.vm.stop_dirty_log();
        info!("Disabled KVM manual dirty-log tracking; falling back to pagemap");
    }

    pub fn save_range_to_file(
        &self,
        mut memory_file: &File,
        range: &MemoryRange,
        file_offset: u64,
    ) -> result::Result<(), MigratableError> {
        let guest_memory = self.guest_memory.memory();
        let mut offset: u64 = 0;

        if file_offset != 0 {
            memory_file
                .seek(SeekFrom::Start(file_offset))
                .map_err(|e| MigratableError::MigrateSend(e.into()))?;
        }
        // Here we are manually handling the retry in case we can't read
        // the whole region at once because we can't use the implementation
        // from vm-memory::GuestMemory of write_all_to() as it is not
        // following the correct behavior. For more info about this issue
        // see: https://github.com/rust-vmm/vm-memory/issues/174
        loop {
            let bytes_written = guest_memory
                .write_volatile_to(
                    GuestAddress(range.gpa + offset),
                    &mut memory_file.as_fd(),
                    (range.length - offset) as usize,
                )
                .map_err(|e| MigratableError::MigrateSend(e.into()))?;
            offset += bytes_written as u64;

            if offset == range.length {
                break;
            }
        }

        Ok(())
    }

    /// Save a pagemap_anon incremental snapshot.
    ///
    /// This method creates a full snapshot by merging the base snapshot with
    /// pagemap_anon-filtered anonymous pages (CoW pages) from current VM memory.
    /// Only pages that Guest actually wrote to (triggering Copy-on-Write from
    /// the MAP_PRIVATE mmap) are saved from guest memory; non-anonymous pages
    /// When a base snapshot exists at the destination, the file is opened in
    /// read-write mode and only the anonymous (CoW) pages are overwritten;
    /// non-anonymous regions keep their original content from the base.
    ///
    /// When no base snapshot exists (cold start), a new file is created and
    /// only anonymous pages are written; non-anonymous regions are left as
    /// holes (zeros) in the pre-allocated file.
    ///
    /// The resulting snapshot file is in the same format as a regular full
    /// snapshot and can be restored without any special handling.
    fn send_pagemap_anon_memory(
        &self,
        destination_url: &str,
        memory_vol_url: &Option<String>,
    ) -> result::Result<(), MigratableError> {
        if self.snapshot_memory_ranges.is_empty() {
            return Ok(());
        }

        let guest_memory = self.guest_memory.memory();

        // Classify CoW anonymous pages from pagemap bit 61 (`PM_FILE`): a page
        // is saved when it is swapped, or present without `PM_FILE`.
        let (filtered_ranges, stats) =
            filter_memory_ranges_by_pagemap_anon(&guest_memory, &self.snapshot_memory_ranges)
                .map_err(|e| {
                    MigratableError::MigrateSend(anyhow!(
                        "Failed to filter memory with pagemap_anon: {}",
                        e
                    ))
                })?;

        info!(
            "PagemapAnon snapshot: total={} bytes ({} pages), anon={} bytes ({} pages), savings={:.1}%",
            stats.total_bytes,
            stats.total_pages,
            stats.saved_bytes,
            stats.anon_pages,
            stats.savings_percentage()
        );

        let memory_file_target =
            MemorySnapshotFile::from_snapshot_url(destination_url, memory_vol_url.as_deref())?;
        self.write_incremental_ranges(&memory_file_target, filtered_ranges.regions())?;

        info!(
            "PagemapAnon snapshot saved: {} anon bytes written to {:?}",
            stats.saved_bytes,
            memory_file_target.path()
        );
        Ok(())
    }

    /// Save a soft-dirty incremental snapshot.
    ///
    /// This method writes a delta snapshot containing only the pages that
    /// must change in the destination snapshot file. We compute that set as
    /// the **intersection** of:
    ///   * pagemap_anon (Copy-on-Written pages — only these can ever differ
    ///     from the base snapshot file the guest was restored from), and
    ///   * `/proc/self/pagemap` bit 55 (pages written since the previous
    ///     `clear_soft_dirty()`).
    ///
    /// To remain compatible with the rest of the VMM (snapshot consumers
    /// expect a self-contained, full-size memory image at the destination),
    /// the resulting file is **not** a raw delta. We prepare a base image
    /// at the destination and then overwrite only the filtered pages on
    /// top.
    ///
    /// Lazy probe / arm:
    /// Soft-dirty tracking is **not** probed nor armed at boot or restore
    /// time anymore — `clear_refs(4)` walks every PTE under mmap_lock and
    /// is the dominant pause-time cost on multi-GiB guests. Instead, the
    /// very first call to this method:
    ///   1. Tries `probe_soft_dirty_support()` (which itself performs the
    ///      initial `clear_soft_dirty()` and arms tracking on success).
    ///   2. Writes a snapshot using the pagemap_anon set (every CoW page),
    ///      because there is no prior soft-dirty window to take an
    ///      intersection against.
    ///   3. Sets `soft_dirty_armed = true` only on probe success.
    ///
    /// Subsequent calls (with `soft_dirty_armed == true`) take the
    /// anon ∩ soft-dirty intersection, write only the changed CoW pages,
    /// and re-arm via `clear_soft_dirty()` for the next cycle.
    ///
    /// Degradation: if `probe_soft_dirty_support()` returns false (kernel
    /// without `CONFIG_MEM_SOFT_DIRTY=y`), or any `clear_soft_dirty()`
    /// call fails at runtime, this method silently falls back to the
    /// pagemap_anon path and leaves `soft_dirty_armed` at false so the
    /// next cycle retries. The fallback is logged but not surfaced as
    /// an error to the caller.
    fn send_soft_dirty_memory(
        &self,
        destination_url: &str,
        memory_vol_url: &Option<String>,
    ) -> result::Result<(), MigratableError> {
        if self.snapshot_memory_ranges.is_empty() {
            return Ok(());
        }

        // First-time path (or any time we are not currently armed): we
        // cannot trust the soft-dirty bitmap because there is no prior
        // `clear_soft_dirty()` to anchor the window, so write the full
        // anon-page set. Then try to arm tracking for the next cycle.
        if !self.soft_dirty_armed.load(Ordering::Acquire) {
            info!(
                "Soft-dirty: tracker not yet armed, writing full anon-page snapshot \
                 and attempting to arm soft-dirty for the next cycle"
            );

            // Write a full anon-page (pagemap_anon) snapshot. This already
            // matches what `send_pagemap_anon_memory` does and it produces
            // a self-contained snapshot file.
            self.send_pagemap_anon_memory(destination_url, memory_vol_url)?;

            // Probe + arm. `probe_soft_dirty_support()` writes "4" to
            // /proc/self/clear_refs, which both detects kernel support
            // (returns false on EINVAL when CONFIG_MEM_SOFT_DIRTY=n) and,
            // on success, clears every PTE's bit 55 — which is exactly
            // the "arm" operation for the next snapshot window.
            if probe_soft_dirty_support() {
                self.soft_dirty_armed.store(true, Ordering::Release);
                info!("Soft-dirty: tracker armed for next snapshot cycle");
            } else {
                debug!(
                    "Soft-dirty: kernel does not support CONFIG_MEM_SOFT_DIRTY, \
                     subsequent snapshots will keep using the anon-page path"
                );
            }

            return Ok(());
        }

        // Steady-state path: the tracker has been armed by a previous
        // call, so pagemap bit 55 reflects only writes that happened in
        // this window. Filter pages by anon ∩ soft-dirty to get the
        // minimal set that has actually changed since the last snapshot.
        let memory_file_target =
            MemorySnapshotFile::from_snapshot_url(destination_url, memory_vol_url.as_deref())?;

        let guest_memory = self.guest_memory.memory();
        let (filtered_ranges, stats) = filter_memory_ranges_by_anon_and_soft_dirty(
            &guest_memory,
            &self.snapshot_memory_ranges,
        )
        .map_err(|e| {
            MigratableError::MigrateSend(anyhow!(
                "Failed to filter memory with anon ∩ soft-dirty: {}",
                e
            ))
        })?;

        info!(
            "Soft-dirty snapshot (anon ∩ soft-dirty): total={} bytes ({} pages), \
             dirty={} bytes ({} pages), savings={:.1}%",
            stats.total_bytes,
            stats.total_pages,
            stats.saved_bytes,
            stats.dirty_pages,
            stats.savings_percentage()
        );

        self.write_incremental_ranges(&memory_file_target, filtered_ranges.regions())?;
        info!(
            "Soft-dirty snapshot saved: {} dirty bytes written to {:?}",
            stats.saved_bytes,
            memory_file_target.path()
        );

        // Re-arm tracking for the next cycle.
        if let Err(e) = clear_soft_dirty() {
            warn!(
                "Soft-dirty: clear_soft_dirty() failed after writing delta ({}), \
                 disarming; the next snapshot will fall back to the full \
                 anon-page path and try to re-arm",
                e
            );
            self.soft_dirty_armed.store(false, Ordering::Release);
        }

        Ok(())
    }

    fn write_ranges_to_file(
        &self,
        memory_file: &File,
        ranges: &[MemoryRange],
    ) -> result::Result<(), MigratableError> {
        let mut gpa_to_file_offset =
            Vec::with_capacity(self.snapshot_memory_ranges.regions().len());
        let mut offset = 0_u64;
        for r in self.snapshot_memory_ranges.regions() {
            gpa_to_file_offset.push((r.gpa, r.length, offset));
            offset += r.length;
        }
        let align = snapshot_write_align(memory_file);
        for (range, file_off) in snapshot_file_writes(ranges, &gpa_to_file_offset, align)? {
            self.save_range_to_file(memory_file, &range, file_off)?;
        }
        Ok(())
    }

    fn write_incremental_ranges(
        &self,
        target: &MemorySnapshotFile,
        ranges: &[MemoryRange],
    ) -> result::Result<(), MigratableError> {
        let memory_file = open_incremental_target(target)?;
        self.write_ranges_to_file(&memory_file, ranges)
    }

    fn harvest_region_dirty_bitmap(
        &self,
        guest_memory: &GuestMemoryMmap,
        state: &mut ManualDirtyLogState,
        range: &MemoryRange,
    ) -> result::Result<(u32, Vec<u64>, Vec<u64>, Vec<u64>), MigratableError> {
        let region = guest_memory
            .find_region(GuestAddress(range.gpa))
            .ok_or_else(|| {
                MigratableError::MigrateSend(anyhow!(
                    "Guest memory region not found at 0x{:x}",
                    range.gpa
                ))
            })?;
        let slot = self
            .guest_ram_mappings
            .iter()
            .find(|m| m.gpa == range.gpa && m.size == range.length)
            .ok_or_else(|| {
                MigratableError::MigrateSend(anyhow!(
                    "Guest RAM mapping not found at 0x{:x}",
                    range.gpa
                ))
            })?
            .slot;
        let vm_bitmap = self
            .vm
            .get_dirty_log(slot, range.gpa, range.length)
            .map_err(|e| MigratableError::MigrateSend(anyhow!("Get dirty log failed: {e}")))?;
        let vmm_bitmap = merge_dirty_bitmap(
            &mut state.pending_vmm,
            range.gpa,
            &region.bitmap().get_and_reset(),
        );

        let fresh: Vec<u64> = vm_bitmap
            .iter()
            .zip(&vmm_bitmap)
            .map(|(a, b)| a | b)
            .collect();
        let union = merge_dirty_bitmap(&mut state.accumulated, range.gpa, &fresh);
        Ok((slot, vm_bitmap, fresh, union))
    }

    fn clear_manual_dirty_logs(
        &self,
        to_clear: Vec<(u32, u64, Vec<u64>)>,
    ) -> result::Result<(), MigratableError> {
        for (slot, len, vm_bitmap) in to_clear {
            self.vm
                .clear_dirty_log(slot, len, &vm_bitmap)
                .map_err(|e| {
                    MigratableError::MigrateSend(anyhow!("Clear dirty log failed: {e}"))
                })?;
        }
        Ok(())
    }

    /// Overlay dirty pages tracked by KVM `MANUAL_DIRTY_LOG_PROTECT2`.
    /// `SoftDirty` writes only pages dirtied since the previous cycle and re-arms KVM;
    /// `Incremental` (Pause) writes the accumulated union since restore and skips re-arming.
    fn send_manual_dirty_log_memory(
        &self,
        target: &MemorySnapshotFile,
        snapshot_type: SnapshotType,
    ) -> result::Result<(), MigratableError> {
        let memory_file = open_incremental_target(target)?;
        let is_commit = snapshot_type == SnapshotType::SoftDirty;
        let guest_memory = self.guest_memory.memory();
        let mut state = self.dirty_log_state.lock().unwrap();
        let mut dirty_ranges = MemoryRangeTable::default();
        let mut to_clear = Vec::new();

        for range in self.snapshot_memory_ranges.regions() {
            let (slot, vm_bitmap, fresh, union) =
                self.harvest_region_dirty_bitmap(&guest_memory, &mut state, range)?;
            let bitmap = if is_commit { fresh } else { union };
            dirty_ranges.extend(MemoryRangeTable::from_bitmap(
                bitmap,
                range.gpa,
                host_page_size(),
            ));
            if is_commit {
                to_clear.push((slot, range.length, vm_bitmap));
            }
        }
        drop(state);

        if !is_commit && std::env::var_os("CUBE_VERIFY_DIRTY_LOG").is_some() {
            verify_pagemap_anon_subset(&guest_memory, &self.snapshot_memory_ranges, &dirty_ranges)?;
        }

        self.write_ranges_to_file(&memory_file, dirty_ranges.regions())?;
        if is_commit {
            self.clear_manual_dirty_logs(to_clear)?;
            self.dirty_log_state.lock().unwrap().pending_vmm.clear();
        }
        Ok(())
    }

    /// Fold current dirty bits into `dirty_log_state.accumulated` and re-arm KVM after a
    /// `SparseFull` capture so the next `SoftDirty` commit starts from a clean window
    /// while `Incremental` retains the full union since restore.
    fn rearm_manual_dirty_log(&self) -> result::Result<(), MigratableError> {
        let guest_memory = self.guest_memory.memory();
        let mut state = self.dirty_log_state.lock().unwrap();
        let mut to_clear = Vec::new();

        for range in self.snapshot_memory_ranges.regions() {
            let (slot, vm_bitmap, _, _) =
                self.harvest_region_dirty_bitmap(&guest_memory, &mut state, range)?;
            to_clear.push((slot, range.length, vm_bitmap));
        }
        drop(state);

        self.clear_manual_dirty_logs(to_clear)?;
        self.dirty_log_state.lock().unwrap().pending_vmm.clear();
        Ok(())
    }

    /// Calculate the file offset for a given GPA within the snapshot file.
    ///
    /// The snapshot file stores memory regions sequentially. This method finds
    /// which region contains the given GPA and computes the corresponding
    /// file offset.
    fn calculate_file_offset_for_gpa(
        gpa: u64,
        length: u64,
        gpa_to_file_offset: &[(u64, u64, u64)],
    ) -> result::Result<u64, MigratableError> {
        for &(region_gpa, region_length, file_offset) in gpa_to_file_offset {
            if gpa >= region_gpa && gpa + length <= region_gpa + region_length {
                return Ok(file_offset + (gpa - region_gpa));
            }
        }
        Err(MigratableError::MigrateSend(anyhow!(
            "Could not find file offset for GPA 0x{:x} (length {})",
            gpa,
            length
        )))
    }
}

const FUSE_SNAPSHOT_WRITE_ALIGN: u64 = 1 << 20;
const FUSE_SUPER_MAGIC: i64 = 0x6573_5546;

fn disable_process_thp() -> bool {
    // SAFETY: PR_SET_THP_DISABLE disables THP for all subsequent mappings in this process.
    let ret = unsafe { libc::prctl(libc::PR_SET_THP_DISABLE, 1, 0, 0, 0) };
    if ret != 0 {
        warn!(
            "Failed to disable THP via prctl: {}",
            io::Error::last_os_error()
        );
    }
    ret == 0
}

fn is_thp_never(content: &str) -> bool {
    content.contains("[never]")
}

fn host_thp_is_never() -> bool {
    std::fs::read_to_string("/sys/kernel/mm/transparent_hugepage/enabled")
        .is_ok_and(|s| is_thp_never(&s))
}

fn open_incremental_target(target: &MemorySnapshotFile) -> result::Result<File, MigratableError> {
    if !target.path().exists() {
        return Err(MigratableError::MigrateSend(anyhow!(
            "Base snapshot file not found at {:?}",
            target.path()
        )));
    }
    target.open_read_write()
}

#[derive(Default)]
struct ManualDirtyLogState {
    accumulated: HashMap<u64, Vec<u64>>,
    pending_vmm: HashMap<u64, Vec<u64>>,
}

impl ManualDirtyLogState {
    fn clear(&mut self) {
        self.accumulated.clear();
        self.pending_vmm.clear();
    }
}

fn find_uncovered_ranges(expected: &[MemoryRange], actual: &[MemoryRange]) -> Vec<(u64, u64)> {
    let mut uncovered = Vec::new();
    let mut j = 0;
    for e in expected {
        let mut cur = e.gpa;
        let end = e.gpa + e.length;
        while j < actual.len() && actual[j].gpa + actual[j].length <= cur {
            j += 1;
        }
        while cur < end && j < actual.len() && actual[j].gpa < end {
            if actual[j].gpa > cur {
                uncovered.push((cur, actual[j].gpa - cur));
            }
            cur = end.min(actual[j].gpa + actual[j].length);
            if actual[j].gpa + actual[j].length <= end {
                j += 1;
            }
        }
        if cur < end {
            uncovered.push((cur, end - cur));
        }
    }
    uncovered
}

fn verify_pagemap_anon_subset(
    guest_memory: &GuestMemoryMmap,
    snapshot_ranges: &MemoryRangeTable,
    dirty_ranges: &MemoryRangeTable,
) -> result::Result<(), MigratableError> {
    let (anon, _) = filter_memory_ranges_by_pagemap_anon(guest_memory, snapshot_ranges)
        .map_err(|e| MigratableError::MigrateSend(anyhow!("pagemap cross-check failed: {e}")))?;
    let mut expected = anon.regions().to_vec();
    let mut actual = dirty_ranges.regions().to_vec();
    expected.sort_by_key(|r| r.gpa);
    actual.sort_by_key(|r| r.gpa);
    let missing = find_uncovered_ranges(&expected, &actual);
    if !missing.is_empty() {
        let bytes: u64 = missing.iter().map(|(_, len)| len).sum();
        let (gpa, len) = missing[0];
        return Err(MigratableError::MigrateSend(anyhow!(
            "Dirty-log cross-check failed: {bytes} bytes in {} pagemap_anon ranges missing from \
             manual dirty-log (first=0x{gpa:x}+0x{len:x})",
            missing.len()
        )));
    }
    info!(
        "Dirty-log cross-check passed: pagemap_anon ({} ranges) subset of manual dirty-log ({} ranges)",
        expected.len(),
        actual.len()
    );
    Ok(())
}

fn merge_dirty_bitmap(
    accumulated: &mut HashMap<u64, Vec<u64>>,
    gpa: u64,
    fresh: &[u64],
) -> Vec<u64> {
    let entry = accumulated
        .entry(gpa)
        .or_insert_with(|| vec![0; fresh.len()]);
    if entry.len() < fresh.len() {
        entry.resize(fresh.len(), 0);
    }
    for (acc, &bits) in entry.iter_mut().zip(fresh.iter()) {
        *acc |= bits;
    }
    entry.clone()
}

/// Window size used to coalesce incremental snapshot writes, 0 for page
/// granular writes. FUSE targets (JuiceFS) get 1 MiB windows, because
/// JuiceFS stores every discontiguous write as its own slice and later
/// compacts whole chunks, so thousands of 4 KiB writes cost far more than
/// a few large ones.
fn snapshot_write_align(memory_file: &File) -> u64 {
    // SAFETY: fstatfs only writes into the zeroed struct we pass it.
    let mut stat: libc::statfs = unsafe { std::mem::zeroed() };
    let ret = unsafe { libc::fstatfs(memory_file.as_raw_fd(), &mut stat) };
    if ret == 0 && stat.f_type as i64 == FUSE_SUPER_MAGIC {
        FUSE_SNAPSHOT_WRITE_ALIGN
    } else {
        0
    }
}

/// The writes that overlay `ranges` onto the snapshot file, as (guest
/// range, file offset) pairs. With a non-zero `align`, each range is
/// widened to `align`-sized windows aligned in the file and clipped to its
/// region, and touching windows are merged. The extra pages are read from
/// guest memory, which still holds the base file's content for every page
/// the guest has not written.
fn snapshot_file_writes(
    ranges: &[MemoryRange],
    gpa_to_file_offset: &[(u64, u64, u64)],
    align: u64,
) -> result::Result<Vec<(MemoryRange, u64)>, MigratableError> {
    let mut writes: Vec<(MemoryRange, u64)> = Vec::with_capacity(ranges.len());
    let mut last_region = usize::MAX;
    for range in ranges {
        if align == 0 {
            let file_off = MemoryManager::calculate_file_offset_for_gpa(
                range.gpa,
                range.length,
                gpa_to_file_offset,
            )?;
            writes.push((range.clone(), file_off));
            continue;
        }

        let (region, &(region_gpa, region_length, region_off)) = gpa_to_file_offset
            .iter()
            .enumerate()
            .find(|(_, &(gpa, length, _))| {
                range.gpa >= gpa && range.gpa + range.length <= gpa + length
            })
            .ok_or_else(|| {
                MigratableError::MigrateSend(anyhow!(
                    "Could not find file offset for GPA 0x{:x} (length {})",
                    range.gpa,
                    range.length
                ))
            })?;
        let file_off = region_off + (range.gpa - region_gpa);
        let start = (file_off / align * align).max(region_off);
        let end = (file_off + range.length)
            .div_ceil(align)
            .saturating_mul(align)
            .min(region_off + region_length);

        if region == last_region {
            if let Some((last, last_off)) = writes.last_mut() {
                let last_end = *last_off + last.length;
                if last_end >= start {
                    last.length = end.max(last_end) - *last_off;
                    continue;
                }
            }
        }
        last_region = region;
        writes.push((
            MemoryRange {
                gpa: region_gpa + (start - region_off),
                length: end - start,
            },
            start,
        ));
    }

    if align != 0 {
        info!(
            "Snapshot writes coalesced to {} byte windows: {} ranges -> {} writes, {} bytes",
            align,
            ranges.len(),
            writes.len(),
            writes.iter().map(|(r, _)| r.length).sum::<u64>()
        );
    }
    Ok(writes)
}

#[cfg(test)]
mod snapshot_file_writes_tests {
    use super::{snapshot_file_writes, MemoryRange};

    const PAGE: u64 = 4096;
    const MIB: u64 = 1 << 20;

    fn range(gpa: u64, length: u64) -> MemoryRange {
        MemoryRange { gpa, length }
    }

    fn summary(writes: &[(MemoryRange, u64)]) -> Vec<(u64, u64, u64)> {
        writes
            .iter()
            .map(|(r, off)| (r.gpa, r.length, *off))
            .collect()
    }

    #[test]
    fn zero_align_keeps_ranges() {
        let layout = [(0, 8 * MIB, 0), (16 * MIB, 8 * MIB, 8 * MIB)];
        let ranges = [range(PAGE, PAGE), range(17 * MIB, 2 * PAGE)];
        let writes = snapshot_file_writes(&ranges, &layout, 0).unwrap();
        assert_eq!(
            summary(&writes),
            vec![(PAGE, PAGE, PAGE), (17 * MIB, 2 * PAGE, 9 * MIB)]
        );
    }

    #[test]
    fn ranges_in_one_window_merge() {
        let layout = [(0, 16 * MIB, 0)];
        let ranges = [
            range(PAGE, PAGE),
            range(MIB, PAGE),
            range(4 * MIB - PAGE, PAGE),
        ];
        let writes = snapshot_file_writes(&ranges, &layout, 4 * MIB).unwrap();
        assert_eq!(summary(&writes), vec![(0, 4 * MIB, 0)]);
    }

    #[test]
    fn adjacent_windows_merge_and_gaps_split() {
        let layout = [(0, 32 * MIB, 0)];
        let ranges = [
            range(4 * MIB - PAGE, 2 * PAGE),
            range(9 * MIB, PAGE),
            range(20 * MIB, PAGE),
        ];
        let writes = snapshot_file_writes(&ranges, &layout, 4 * MIB).unwrap();
        assert_eq!(
            summary(&writes),
            vec![(0, 12 * MIB, 0), (20 * MIB, 4 * MIB, 20 * MIB)]
        );
    }

    #[test]
    fn windows_clip_to_regions_and_do_not_cross_them() {
        // Region 1 starts at file offset 6 MiB, which is not window aligned.
        let layout = [(0, 6 * MIB, 0), (16 * MIB, 6 * MIB, 6 * MIB)];
        let ranges = [range(5 * MIB, PAGE), range(16 * MIB, PAGE)];
        let writes = snapshot_file_writes(&ranges, &layout, 4 * MIB).unwrap();
        assert_eq!(
            summary(&writes),
            vec![(4 * MIB, 2 * MIB, 4 * MIB), (16 * MIB, 2 * MIB, 6 * MIB)]
        );
    }

    #[test]
    fn unknown_gpa_is_an_error() {
        let layout = [(0, 4 * MIB, 0)];
        assert!(snapshot_file_writes(&[range(8 * MIB, PAGE)], &layout, 4 * MIB).is_err());
    }
}

struct MemoryNotify {
    slot_id: usize,
}

impl Aml for MemoryNotify {
    fn append_aml_bytes(&self, bytes: &mut Vec<u8>) {
        let object = aml::Path::new(&format!("M{:03}", self.slot_id));
        aml::If::new(
            &aml::Equal::new(&aml::Arg(0), &self.slot_id),
            vec![&aml::Notify::new(&object, &aml::Arg(1))],
        )
        .append_aml_bytes(bytes)
    }
}

struct MemorySlot {
    slot_id: usize,
}

impl Aml for MemorySlot {
    fn append_aml_bytes(&self, bytes: &mut Vec<u8>) {
        aml::Device::new(
            format!("M{:03}", self.slot_id).as_str().into(),
            vec![
                &aml::Name::new("_HID".into(), &aml::EisaName::new("PNP0C80")),
                &aml::Name::new("_UID".into(), &self.slot_id),
                /*
                _STA return value:
                Bit [0] – Set if the device is present.
                Bit [1] – Set if the device is enabled and decoding its resources.
                Bit [2] – Set if the device should be shown in the UI.
                Bit [3] – Set if the device is functioning properly (cleared if device failed its diagnostics).
                Bit [4] – Set if the battery is present.
                Bits [31:5] – Reserved (must be cleared).
                */
                &aml::Method::new(
                    "_STA".into(),
                    0,
                    false,
                    // Call into MSTA method which will interrogate device
                    vec![&aml::Return::new(&aml::MethodCall::new(
                        "MSTA".into(),
                        vec![&self.slot_id],
                    ))],
                ),
                // Get details of memory
                &aml::Method::new(
                    "_CRS".into(),
                    0,
                    false,
                    // Call into MCRS which provides actual memory details
                    vec![&aml::Return::new(&aml::MethodCall::new(
                        "MCRS".into(),
                        vec![&self.slot_id],
                    ))],
                ),
            ],
        )
        .append_aml_bytes(bytes)
    }
}

struct MemorySlots {
    slots: usize,
}

impl Aml for MemorySlots {
    fn append_aml_bytes(&self, bytes: &mut Vec<u8>) {
        for slot_id in 0..self.slots {
            MemorySlot { slot_id }.append_aml_bytes(bytes);
        }
    }
}

struct MemoryMethods {
    slots: usize,
}

impl Aml for MemoryMethods {
    fn append_aml_bytes(&self, bytes: &mut Vec<u8>) {
        // Add "MTFY" notification method
        let mut memory_notifies = Vec::new();
        for slot_id in 0..self.slots {
            memory_notifies.push(MemoryNotify { slot_id });
        }

        let mut memory_notifies_refs: Vec<&dyn aml::Aml> = Vec::new();
        for memory_notifier in memory_notifies.iter() {
            memory_notifies_refs.push(memory_notifier);
        }

        aml::Method::new("MTFY".into(), 2, true, memory_notifies_refs).append_aml_bytes(bytes);

        // MSCN method
        aml::Method::new(
            "MSCN".into(),
            0,
            true,
            vec![
                // Take lock defined above
                &aml::Acquire::new("MLCK".into(), 0xffff),
                &aml::Store::new(&aml::Local(0), &aml::ZERO),
                &aml::While::new(
                    &aml::LessThan::new(&aml::Local(0), &self.slots),
                    vec![
                        // Write slot number (in first argument) to I/O port via field
                        &aml::Store::new(&aml::Path::new("\\_SB_.MHPC.MSEL"), &aml::Local(0)),
                        // Check if MINS bit is set (inserting)
                        &aml::If::new(
                            &aml::Equal::new(&aml::Path::new("\\_SB_.MHPC.MINS"), &aml::ONE),
                            // Notify device if it is
                            vec![
                                &aml::MethodCall::new(
                                    "MTFY".into(),
                                    vec![&aml::Local(0), &aml::ONE],
                                ),
                                // Reset MINS bit
                                &aml::Store::new(&aml::Path::new("\\_SB_.MHPC.MINS"), &aml::ONE),
                            ],
                        ),
                        // Check if MRMV bit is set
                        &aml::If::new(
                            &aml::Equal::new(&aml::Path::new("\\_SB_.MHPC.MRMV"), &aml::ONE),
                            // Notify device if it is (with the eject constant 0x3)
                            vec![
                                &aml::MethodCall::new("MTFY".into(), vec![&aml::Local(0), &3u8]),
                                // Reset MRMV bit
                                &aml::Store::new(&aml::Path::new("\\_SB_.MHPC.MRMV"), &aml::ONE),
                            ],
                        ),
                        &aml::Add::new(&aml::Local(0), &aml::Local(0), &aml::ONE),
                    ],
                ),
                // Release lock
                &aml::Release::new("MLCK".into()),
            ],
        )
        .append_aml_bytes(bytes);

        // Memory status method
        aml::Method::new(
            "MSTA".into(),
            1,
            true,
            vec![
                // Take lock defined above
                &aml::Acquire::new("MLCK".into(), 0xffff),
                // Write slot number (in first argument) to I/O port via field
                &aml::Store::new(&aml::Path::new("\\_SB_.MHPC.MSEL"), &aml::Arg(0)),
                &aml::Store::new(&aml::Local(0), &aml::ZERO),
                // Check if MEN_ bit is set, if so make the local variable 0xf (see _STA for details of meaning)
                &aml::If::new(
                    &aml::Equal::new(&aml::Path::new("\\_SB_.MHPC.MEN_"), &aml::ONE),
                    vec![&aml::Store::new(&aml::Local(0), &0xfu8)],
                ),
                // Release lock
                &aml::Release::new("MLCK".into()),
                // Return 0 or 0xf
                &aml::Return::new(&aml::Local(0)),
            ],
        )
        .append_aml_bytes(bytes);

        // Memory range method
        aml::Method::new(
            "MCRS".into(),
            1,
            true,
            vec![
                // Take lock defined above
                &aml::Acquire::new("MLCK".into(), 0xffff),
                // Write slot number (in first argument) to I/O port via field
                &aml::Store::new(&aml::Path::new("\\_SB_.MHPC.MSEL"), &aml::Arg(0)),
                &aml::Name::new(
                    "MR64".into(),
                    &aml::ResourceTemplate::new(vec![&aml::AddressSpace::new_memory(
                        aml::AddressSpaceCachable::Cacheable,
                        true,
                        0x0000_0000_0000_0000u64,
                        0xFFFF_FFFF_FFFF_FFFEu64,
                    )]),
                ),
                &aml::CreateField::<u64>::new(&aml::Path::new("MR64"), &14usize, "MINL".into()),
                &aml::CreateField::<u32>::new(&aml::Path::new("MR64"), &18usize, "MINH".into()),
                &aml::CreateField::<u64>::new(&aml::Path::new("MR64"), &22usize, "MAXL".into()),
                &aml::CreateField::<u32>::new(&aml::Path::new("MR64"), &26usize, "MAXH".into()),
                &aml::CreateField::<u64>::new(&aml::Path::new("MR64"), &38usize, "LENL".into()),
                &aml::CreateField::<u32>::new(&aml::Path::new("MR64"), &42usize, "LENH".into()),
                &aml::Store::new(&aml::Path::new("MINL"), &aml::Path::new("\\_SB_.MHPC.MHBL")),
                &aml::Store::new(&aml::Path::new("MINH"), &aml::Path::new("\\_SB_.MHPC.MHBH")),
                &aml::Store::new(&aml::Path::new("LENL"), &aml::Path::new("\\_SB_.MHPC.MHLL")),
                &aml::Store::new(&aml::Path::new("LENH"), &aml::Path::new("\\_SB_.MHPC.MHLH")),
                &aml::Add::new(
                    &aml::Path::new("MAXL"),
                    &aml::Path::new("MINL"),
                    &aml::Path::new("LENL"),
                ),
                &aml::Add::new(
                    &aml::Path::new("MAXH"),
                    &aml::Path::new("MINH"),
                    &aml::Path::new("LENH"),
                ),
                &aml::If::new(
                    &aml::LessThan::new(&aml::Path::new("MAXL"), &aml::Path::new("MINL")),
                    vec![&aml::Add::new(
                        &aml::Path::new("MAXH"),
                        &aml::ONE,
                        &aml::Path::new("MAXH"),
                    )],
                ),
                &aml::Subtract::new(&aml::Path::new("MAXL"), &aml::Path::new("MAXL"), &aml::ONE),
                // Release lock
                &aml::Release::new("MLCK".into()),
                &aml::Return::new(&aml::Path::new("MR64")),
            ],
        )
        .append_aml_bytes(bytes)
    }
}

impl Aml for MemoryManager {
    fn append_aml_bytes(&self, bytes: &mut Vec<u8>) {
        if let Some(acpi_address) = self.acpi_address {
            // Memory Hotplug Controller
            aml::Device::new(
                "_SB_.MHPC".into(),
                vec![
                    &aml::Name::new("_HID".into(), &aml::EisaName::new("PNP0A06")),
                    &aml::Name::new("_UID".into(), &"Memory Hotplug Controller"),
                    // Mutex to protect concurrent access as we write to choose slot and then read back status
                    &aml::Mutex::new("MLCK".into(), 0),
                    &aml::Name::new(
                        "_CRS".into(),
                        &aml::ResourceTemplate::new(vec![&aml::AddressSpace::new_memory(
                            aml::AddressSpaceCachable::NotCacheable,
                            true,
                            acpi_address.0,
                            acpi_address.0 + MEMORY_MANAGER_ACPI_SIZE as u64 - 1,
                        )]),
                    ),
                    // OpRegion and Fields map MMIO range into individual field values
                    &aml::OpRegion::new(
                        "MHPR".into(),
                        aml::OpRegionSpace::SystemMemory,
                        acpi_address.0 as usize,
                        MEMORY_MANAGER_ACPI_SIZE,
                    ),
                    &aml::Field::new(
                        "MHPR".into(),
                        aml::FieldAccessType::DWord,
                        aml::FieldUpdateRule::Preserve,
                        vec![
                            aml::FieldEntry::Named(*b"MHBL", 32), // Base (low 4 bytes)
                            aml::FieldEntry::Named(*b"MHBH", 32), // Base (high 4 bytes)
                            aml::FieldEntry::Named(*b"MHLL", 32), // Length (low 4 bytes)
                            aml::FieldEntry::Named(*b"MHLH", 32), // Length (high 4 bytes)
                        ],
                    ),
                    &aml::Field::new(
                        "MHPR".into(),
                        aml::FieldAccessType::DWord,
                        aml::FieldUpdateRule::Preserve,
                        vec![
                            aml::FieldEntry::Reserved(128),
                            aml::FieldEntry::Named(*b"MHPX", 32), // PXM
                        ],
                    ),
                    &aml::Field::new(
                        "MHPR".into(),
                        aml::FieldAccessType::Byte,
                        aml::FieldUpdateRule::WriteAsZeroes,
                        vec![
                            aml::FieldEntry::Reserved(160),
                            aml::FieldEntry::Named(*b"MEN_", 1), // Enabled
                            aml::FieldEntry::Named(*b"MINS", 1), // Inserting
                            aml::FieldEntry::Named(*b"MRMV", 1), // Removing
                            aml::FieldEntry::Named(*b"MEJ0", 1), // Ejecting
                        ],
                    ),
                    &aml::Field::new(
                        "MHPR".into(),
                        aml::FieldAccessType::DWord,
                        aml::FieldUpdateRule::Preserve,
                        vec![
                            aml::FieldEntry::Named(*b"MSEL", 32), // Selector
                            aml::FieldEntry::Named(*b"MOEV", 32), // Event
                            aml::FieldEntry::Named(*b"MOSC", 32), // OSC
                        ],
                    ),
                    &MemoryMethods {
                        slots: self.hotplug_slots.len(),
                    },
                    &MemorySlots {
                        slots: self.hotplug_slots.len(),
                    },
                ],
            )
            .append_aml_bytes(bytes);
        } else {
            aml::Device::new(
                "_SB_.MHPC".into(),
                vec![
                    &aml::Name::new("_HID".into(), &aml::EisaName::new("PNP0A06")),
                    &aml::Name::new("_UID".into(), &"Memory Hotplug Controller"),
                    // Empty MSCN for GED
                    &aml::Method::new("MSCN".into(), 0, true, vec![]),
                ],
            )
            .append_aml_bytes(bytes);
        }

        #[cfg(target_arch = "x86_64")]
        {
            if let Some(sgx_epc_region) = &self.sgx_epc_region {
                let min = sgx_epc_region.start().raw_value();
                let max = min + sgx_epc_region.size() - 1;
                // SGX EPC region
                aml::Device::new(
                    "_SB_.EPC_".into(),
                    vec![
                        &aml::Name::new("_HID".into(), &aml::EisaName::new("INT0E0C")),
                        // QWORD describing the EPC region start and size
                        &aml::Name::new(
                            "_CRS".into(),
                            &aml::ResourceTemplate::new(vec![&aml::AddressSpace::new_memory(
                                aml::AddressSpaceCachable::NotCacheable,
                                true,
                                min,
                                max,
                            )]),
                        ),
                        &aml::Method::new("_STA".into(), 0, false, vec![&aml::Return::new(&0xfu8)]),
                    ],
                )
                .append_aml_bytes(bytes);
            }
        }
    }
}

impl Pausable for MemoryManager {}

#[derive(Clone, Serialize, Deserialize)]
pub struct MemoryManagerSnapshotData {
    memory_ranges: MemoryRangeTable,
    guest_ram_mappings: Vec<GuestRamMapping>,
    start_of_device_area: u64,
    boot_ram: u64,
    current_ram: u64,
    arch_mem_regions: Vec<ArchMemRegion>,
    hotplug_slots: Vec<HotPlugState>,
    next_memory_slot: u32,
    selected_slot: usize,
    next_hotplug_slot: usize,
}

impl Snapshottable for MemoryManager {
    fn id(&self) -> String {
        MEMORY_MANAGER_SNAPSHOT_ID.to_string()
    }

    fn snapshot(&mut self) -> result::Result<Snapshot, MigratableError> {
        let mut memory_manager_snapshot = Snapshot::new(MEMORY_MANAGER_SNAPSHOT_ID);

        let memory_ranges = self.memory_range_table(true)?;

        // Store locally this list of ranges as it will be used through the
        // Transportable::send() implementation. The point is to avoid the
        // duplication of code regarding the creation of the path for each
        // region. The 'snapshot' step creates the list of memory regions,
        // including information about the need to copy a memory region or
        // not. This saves the 'send' step having to go through the same
        // process, and instead it can directly proceed with storing the
        // memory range content for the ranges requiring it.
        self.snapshot_memory_ranges = memory_ranges;

        memory_manager_snapshot.add_data_section(SnapshotDataSection::new_from_state(
            MEMORY_MANAGER_SNAPSHOT_ID,
            &self.snapshot_data(),
        )?);

        Ok(memory_manager_snapshot)
    }
}

impl Transportable for MemoryManager {
    fn send(
        &self,
        _snapshot: &Snapshot,
        config: &SnapshotConfig,
    ) -> result::Result<(), MigratableError> {
        if self.snapshot_memory_ranges.is_empty() {
            return Ok(());
        }

        let destination_url = &config.destination_url;
        let memory_file_target = MemorySnapshotFile::from_snapshot_url(
            destination_url,
            config.memory_vol_url.as_deref(),
        )?;

        if self.dirty_log {
            let guest_memory = self.guest_memory.memory();
            let memory_file = memory_file_target.open_for_fresh_write()?;
            info!("Saving dirty guest memory to snapshot image file.");
            let total_size = guest_memory.iter().map(|region| region.len()).sum::<u64>();
            if !memory_file_target.is_external() {
                memory_file
                    .set_len(total_size)
                    .map_err(|e| MigratableError::MigrateSend(e.into()))?;
            }

            let mut offset = 0_u64;
            for range in self.snapshot_memory_ranges.regions() {
                let vmm_dirty_bitmap = match self
                    .guest_memory
                    .memory()
                    .find_region(GuestAddress(range.gpa))
                {
                    Some(region) => {
                        assert!(region.start_addr().raw_value() == range.gpa);
                        assert!(region.len() == range.length);
                        region.bitmap().get_and_reset()
                    }
                    None => {
                        return Err(MigratableError::MigrateSend(anyhow!(
                            "Error finding 'guest memory region' with address {:x}",
                            range.gpa
                        )))
                    }
                };

                let slot = match self
                    .guest_ram_mappings
                    .iter()
                    .find(|map| map.gpa == range.gpa && map.size == range.length)
                {
                    Some(map) => map.slot,
                    None => {
                        return Err(MigratableError::MigrateSend(anyhow!(
                            "Error finding 'guest ram mapping' with address {:x}",
                            range.gpa
                        )))
                    }
                };

                let vm_dirty_bitmap = self
                    .vm
                    .get_dirty_log(slot, range.gpa, range.length)
                    .map_err(|e| {
                        MigratableError::MigrateSend(anyhow!("Error getting VM dirty log {}", e))
                    })?;

                let dirty_bitmap: Vec<u64> = vm_dirty_bitmap
                    .iter()
                    .zip(vmm_dirty_bitmap.iter())
                    .map(|(x, y)| x | y)
                    .collect();

                let sub_table =
                    MemoryRangeTable::from_bitmap(dirty_bitmap, range.gpa, host_page_size());

                if !sub_table.regions().is_empty() {
                    for r in sub_table.regions() {
                        self.save_range_to_file(&memory_file, r, r.gpa - range.gpa + offset)?;
                    }
                }

                // Move to next range.
                offset += range.length;
            }
            return Ok(());
        }

        match config.snapshot_type {
            st @ (SnapshotType::Incremental | SnapshotType::SoftDirty) if self.manual_dirty_log => {
                self.send_manual_dirty_log_memory(&memory_file_target, st)?;
            }
            SnapshotType::Incremental => {
                self.send_pagemap_anon_memory(destination_url, &config.memory_vol_url)?;
            }
            SnapshotType::SoftDirty => {
                self.send_soft_dirty_memory(destination_url, &config.memory_vol_url)?;
            }
            SnapshotType::SparseFull => {
                self.send_sparse_full_memory(&memory_file_target)?;
                if self.manual_dirty_log {
                    self.rearm_manual_dirty_log()?;
                }
            }
            SnapshotType::Full => {
                let memory_file = memory_file_target.open_for_fresh_write()?;

                info!("Saving full guest memory to snapshot image file.");
                let mut file_offset = 0u64;
                for range in self.snapshot_memory_ranges.regions() {
                    self.save_range_to_file(&memory_file, range, file_offset)?;
                    file_offset += range.length;
                }
            }
        }
        Ok(())
    }
}

impl Migratable for MemoryManager {
    // Live migration is mutually exclusive with snapshot manual dirty-log:
    // hand ownership to migration so future snapshots fall back to pagemap.
    fn start_dirty_log(&mut self) -> std::result::Result<(), MigratableError> {
        if std::mem::take(&mut self.manual_dirty_log) {
            self.dirty_log_state.lock().unwrap().clear();
            self.clear_all_kvm_dirty_logs()?;
            for r in self.guest_memory.memory().iter() {
                r.bitmap().reset();
            }
            return Ok(());
        }
        self.start_kvm_dirty_log()
    }

    fn stop_dirty_log(&mut self) -> std::result::Result<(), MigratableError> {
        // Also covers migration failures before start_dirty_log() where VMM stops dirty logging.
        self.manual_dirty_log = false;
        self.dirty_log_state.lock().unwrap().clear();
        self.vm
            .stop_dirty_log()
            .map_err(|e| MigratableError::MigrateSend(anyhow!("Error stopping VM dirty log {}", e)))
    }

    // Generate a table for the pages that are dirty. The dirty pages are collapsed
    // together in the table if they are contiguous.
    fn dirty_log(&mut self) -> std::result::Result<MemoryRangeTable, MigratableError> {
        let mut table = MemoryRangeTable::default();
        for r in &self.guest_ram_mappings {
            let vm_dirty_bitmap = self.vm.get_dirty_log(r.slot, r.gpa, r.size).map_err(|e| {
                MigratableError::MigrateSend(anyhow!("Error getting VM dirty log {}", e))
            })?;
            if self.manual_dirty_log_protect2 {
                self.vm
                    .clear_dirty_log(r.slot, r.size, &vm_dirty_bitmap)
                    .map_err(|e| {
                        MigratableError::MigrateSend(anyhow!("Error clearing VM dirty log {}", e))
                    })?;
            }
            let vmm_dirty_bitmap = match self.guest_memory.memory().find_region(GuestAddress(r.gpa))
            {
                Some(region) => {
                    assert!(region.start_addr().raw_value() == r.gpa);
                    assert!(region.len() == r.size);
                    region.bitmap().get_and_reset()
                }
                None => {
                    return Err(MigratableError::MigrateSend(anyhow!(
                        "Error finding 'guest memory region' with address {:x}",
                        r.gpa
                    )))
                }
            };

            let dirty_bitmap: Vec<u64> = vm_dirty_bitmap
                .iter()
                .zip(vmm_dirty_bitmap.iter())
                .map(|(x, y)| x | y)
                .collect();

            let sub_table = MemoryRangeTable::from_bitmap(dirty_bitmap, r.gpa, host_page_size());

            if sub_table.regions().is_empty() {
                info!("Dirty Memory Range Table is empty");
            } else {
                info!("Dirty Memory Range Table:");
                for range in sub_table.regions() {
                    info!("GPA: {:x} size: {} (KiB)", range.gpa, range.length / 1024);
                }
            }

            table.extend(sub_table);
        }
        Ok(table)
    }
}

/// Minimum chunk granularity for zero-hole skipping in `SparseFull` snapshots.
/// Matches an integer multiple of Linux 4 KiB / 64 KiB host page sizes.
const SPARSE_FULL_ZERO_CHUNK_MIN: u64 = 64 * 1024;

#[derive(Debug, Default, Clone)]
struct SparseFullStats {
    total_bytes: u64,
    saved_bytes: u64,
    chunks_total: u64,
    chunks_saved: u64,
    skipped_non_present_chunks: u64,
    skipped_zero_chunks: u64,
    fallback_full_scan_regions: u64,
}

impl SparseFullStats {
    fn savings_percentage(&self, written_bytes: u64) -> f64 {
        if self.total_bytes == 0 {
            return 0.0;
        }
        let saved = self.total_bytes.saturating_sub(written_bytes);
        (saved as f64 / self.total_bytes as f64) * 100.0
    }
}

struct FdOffsetGuard {
    fd: RawFd,
    saved_pos: libc::off_t,
}

impl Drop for FdOffsetGuard {
    fn drop(&mut self) {
        if self.saved_pos >= 0 {
            // Best-effort restore of the shared file description cursor.
            unsafe {
                libc::lseek(self.fd, self.saved_pos, libc::SEEK_SET);
            }
        }
    }
}

fn is_all_zero(buf: &[u8]) -> bool {
    let mut chunks64 = buf.chunks_exact(64);
    for c in &mut chunks64 {
        let a = u128::from_ne_bytes(c[0..16].try_into().unwrap());
        let b = u128::from_ne_bytes(c[16..32].try_into().unwrap());
        let d = u128::from_ne_bytes(c[32..48].try_into().unwrap());
        let e = u128::from_ne_bytes(c[48..64].try_into().unwrap());
        if (a | b | d | e) != 0 {
            return false;
        }
    }
    let mut chunks16 = chunks64.remainder().chunks_exact(16);
    for c in &mut chunks16 {
        if u128::from_ne_bytes(c.try_into().unwrap()) != 0 {
            return false;
        }
    }
    chunks16.remainder().iter().all(|&b| b == 0)
}

fn mark_nonzero_chunks_in_span(
    span_bytes: &[u8],
    chunk_size: u64,
    keep: &mut [bool],
    stats: &mut SparseFullStats,
) {
    let chunk_size = chunk_size as usize;
    let span_len = span_bytes.len();
    for (chunk_idx, slot) in keep.iter_mut().enumerate() {
        let chunk_off = chunk_idx * chunk_size;
        let chunk_end = (chunk_off + chunk_size).min(span_len);
        if !is_all_zero(&span_bytes[chunk_off..chunk_end]) {
            *slot = true;
        } else {
            stats.skipped_zero_chunks += 1;
        }
    }
}

#[allow(clippy::too_many_arguments)]
fn mark_candidate_chunks_in_span(
    pagemap_file: &mut File,
    raw_pagemap_buf: &mut Vec<u8>,
    host_addr: u64,
    span_gpa: u64,
    span_bytes: &[u8],
    page_size: u64,
    chunk_size: u64,
    seek_mask: Option<&[bool]>,
    keep: &mut [bool],
    stats: &mut SparseFullStats,
) -> result::Result<(), MigratableError> {
    let span_len = span_bytes.len() as u64;
    let page_size_usize = page_size as usize;
    let chunk_size_usize = chunk_size as usize;
    let pages_per_chunk = (chunk_size / page_size) as usize;
    let batch_pages = (PAGEMAP_STREAM_BATCH_PAGES / pages_per_chunk).max(1) * pages_per_chunk;

    stream_pagemap_raw_batches(
        pagemap_file,
        host_addr,
        span_len,
        batch_pages,
        raw_pagemap_buf,
        |first_page, raw| {
            let batch_entries = raw.len() / 8;
            let first_chunk = first_page / pages_per_chunk;
            let batch_chunks = batch_entries.div_ceil(pages_per_chunk);

            for rel_chunk in 0..batch_chunks {
                let chunk_idx = first_chunk + rel_chunk;
                if chunk_idx >= keep.len() {
                    break;
                }
                let chunk_off = chunk_idx * chunk_size_usize;
                let chunk_end = (chunk_off + chunk_size_usize).min(span_bytes.len());
                let file_has_data = seek_mask.is_some_and(|m| m[chunk_idx]);

                if file_has_data {
                    // Backing regular file has a data extent in this chunk, so
                    // even non-present pages may hold non-zero baseline data.
                    if !is_all_zero(&span_bytes[chunk_off..chunk_end]) {
                        keep[chunk_idx] = true;
                    } else {
                        stats.skipped_zero_chunks += 1;
                    }
                    continue;
                }

                // Pure anonymous memory or a backing file hole: non-present
                // pages are guaranteed zero, so inspect only resident pages
                // without faulting untouched siblings.
                let entry_start = rel_chunk * pages_per_chunk;
                let entry_end = (entry_start + pages_per_chunk).min(batch_entries);
                let mut any_resident = false;
                let mut chunk_nonzero = false;

                for (rel_page, entry_bytes) in raw[entry_start * 8..entry_end * 8]
                    .chunks_exact(8)
                    .enumerate()
                {
                    let entry = u64::from_ne_bytes(entry_bytes.try_into().unwrap());
                    if !pagemap_entry_is_resident(entry) {
                        continue;
                    }
                    any_resident = true;
                    let page_off = chunk_off + rel_page * page_size_usize;
                    let page_end = (page_off + page_size_usize).min(chunk_end);
                    if !is_all_zero(&span_bytes[page_off..page_end]) {
                        chunk_nonzero = true;
                        break;
                    }
                }

                if !any_resident {
                    stats.skipped_non_present_chunks += 1;
                } else if chunk_nonzero {
                    keep[chunk_idx] = true;
                } else {
                    stats.skipped_zero_chunks += 1;
                }
            }
        },
    )
    .map_err(|e| {
        MigratableError::MigrateSend(anyhow!(
            "Failed to scan pagemap residency at GPA 0x{:x} ({} bytes): {}",
            span_gpa,
            span_len,
            e
        ))
    })
}

/// Probe data extents of a regular backing file in `[file_start, file_start + span_len)`
/// using `lseek(SEEK_DATA / SEEK_HOLE)`. Returns `Ok(None)` when the fd is not a
/// regular file (e.g. `S_ISBLK` for block devices) or `SEEK_DATA`/`SEEK_HOLE` is
/// unsupported so callers safely fall back to scanning all chunks.
fn file_seek_data_ranges(
    file: &File,
    file_start: u64,
    span_len: u64,
    page_size: u64,
    chunk_size: u64,
    num_chunks: usize,
) -> result::Result<Option<Vec<bool>>, MigratableError> {
    if span_len == 0 {
        return Ok(Some(Vec::new()));
    }

    let fd = file.as_raw_fd();
    let mut stat_buf: libc::stat = unsafe { std::mem::zeroed() };
    if unsafe { libc::fstat(fd, &mut stat_buf) } < 0 {
        return Err(MigratableError::MigrateSend(anyhow!(
            "fstat failed on backing file fd {}: {}",
            fd,
            io::Error::last_os_error()
        )));
    }
    if (stat_buf.st_mode & libc::S_IFMT) != libc::S_IFREG {
        return Ok(None);
    }

    let file_size = u64::try_from(stat_buf.st_size).unwrap_or(0);
    if file_start >= file_size {
        return Ok(Some(vec![false; num_chunks]));
    }
    let probe_end = file_start.saturating_add(span_len).min(file_size);

    let saved_pos = unsafe { libc::lseek(fd, 0, libc::SEEK_CUR) };
    let _offset_guard = FdOffsetGuard { fd, saved_pos };

    let mut mask = vec![false; num_chunks];
    let mut pos = file_start;
    while pos < probe_end {
        let off_arg = libc::off_t::try_from(pos).map_err(|_| {
            MigratableError::MigrateSend(anyhow!("File offset {} overflows off_t", pos))
        })?;
        let data_off = unsafe { libc::lseek(fd, off_arg, libc::SEEK_DATA) };
        if data_off < 0 {
            let err = io::Error::last_os_error();
            if err.raw_os_error() == Some(libc::ENXIO) {
                break;
            }
            return Ok(None);
        }
        let data_start = (data_off as u64).max(pos);
        if data_start >= probe_end {
            break;
        }

        let hole_arg = libc::off_t::try_from(data_start).map_err(|_| {
            MigratableError::MigrateSend(anyhow!("File offset {} overflows off_t", data_start))
        })?;
        let hole_off = unsafe { libc::lseek(fd, hole_arg, libc::SEEK_HOLE) };
        let data_end = if hole_off < 0 {
            let err = io::Error::last_os_error();
            if err.raw_os_error() == Some(libc::ENXIO) {
                probe_end
            } else {
                return Ok(None);
            }
        } else if (hole_off as u64) <= data_start {
            // Broken SEEK_HOLE contract; fall back rather than risk stalling.
            return Ok(None);
        } else {
            (hole_off as u64).min(probe_end)
        };

        if data_end > data_start {
            let rel_start = ((data_start - file_start) / page_size) * page_size;
            let rel_end = ((data_end - file_start).div_ceil(page_size) * page_size).min(span_len);
            let c_start = (rel_start / chunk_size) as usize;
            let c_end = rel_end.div_ceil(chunk_size) as usize;
            for slot in &mut mask[c_start..c_end.min(num_chunks)] {
                *slot = true;
            }
        }
        pos = data_end;
    }

    Ok(Some(mask))
}

fn coalesce_chunks_to_ranges(
    base_gpa: u64,
    span_len: u64,
    chunk_size: u64,
    keep: &[bool],
) -> (Vec<MemoryRange>, u64) {
    let mut ranges = Vec::new();
    let mut saved_bytes = 0u64;
    let mut run_start: Option<u64> = None;
    let mut run_len = 0u64;

    for (chunk_idx, &kept) in keep.iter().enumerate() {
        let off = (chunk_idx as u64) * chunk_size;
        let len = (span_len - off).min(chunk_size);
        if kept {
            saved_bytes += len;
            if run_start.is_none() {
                run_start = Some(base_gpa + off);
                run_len = len;
            } else {
                run_len += len;
            }
        } else if let Some(gpa) = run_start.take() {
            ranges.push(MemoryRange {
                gpa,
                length: run_len,
            });
            run_len = 0;
        }
    }

    if let Some(gpa) = run_start {
        ranges.push(MemoryRange {
            gpa,
            length: run_len,
        });
    }

    (ranges, saved_bytes)
}

fn filter_memory_ranges_for_sparse_full(
    snapshot_ranges: &MemoryRangeTable,
    guest_memory: &GuestMemoryMmap,
) -> result::Result<(Vec<MemoryRange>, SparseFullStats), MigratableError> {
    let page_size = host_page_size();
    let chunk_size = SPARSE_FULL_ZERO_CHUNK_MIN.max(page_size);
    debug_assert_eq!(chunk_size % page_size, 0);

    let mut pagemap_file: Option<File> = None;
    let mut raw_pagemap_buf: Vec<u8> = Vec::new();
    let mut stats = SparseFullStats::default();
    let mut result_ranges = Vec::new();

    for range in snapshot_ranges.regions() {
        let mut cursor_gpa = range.gpa;
        let range_end = range.gpa.saturating_add(range.length);
        while cursor_gpa < range_end {
            let region = guest_memory
                .find_region(GuestAddress(cursor_gpa))
                .ok_or_else(|| {
                    MigratableError::MigrateSend(anyhow!(
                        "Guest memory region missing for GPA 0x{:x}",
                        cursor_gpa
                    ))
                })?;
            let region_start = region.start_addr().raw_value();
            let region_len = region.len() as u64;
            let region_end = region_start + region_len;
            let span_end = range_end.min(region_end);
            let span_len = span_end - cursor_gpa;
            let offset_in_region = cursor_gpa - region_start;
            let span_end_in_region = offset_in_region.checked_add(span_len).ok_or_else(|| {
                MigratableError::MigrateSend(anyhow!(
                    "Guest memory span overflow at GPA 0x{:x} ({} bytes)",
                    cursor_gpa,
                    span_len
                ))
            })?;
            if span_end_in_region > region_len {
                return Err(MigratableError::MigrateSend(anyhow!(
                    "Guest memory span at GPA 0x{:x} ({} bytes) exceeds region length {}",
                    cursor_gpa,
                    span_len,
                    region_len
                )));
            }
            let host_ptr = region.as_ptr();
            let host_addr = (host_ptr as u64) + offset_in_region;
            // SAFETY: `guest_memory` keeps `region`'s mmap alive for the duration of
            // this function, `offset_in_region + span_len <= region.len()` is checked
            // above, snapshot capture runs with vCPUs paused, and `vm-memory` never
            // creates `&mut` Rust references to guest RAM.
            let span_bytes: &[u8] = unsafe {
                std::slice::from_raw_parts(
                    host_ptr.add(offset_in_region as usize),
                    span_len as usize,
                )
            };
            let num_chunks = span_len.div_ceil(chunk_size) as usize;

            stats.total_bytes += span_len;
            stats.chunks_total += num_chunks as u64;

            let mut keep = vec![false; num_chunks];
            let is_shared = (region.flags() & libc::MAP_SHARED) != 0;
            if is_shared {
                stats.fallback_full_scan_regions += 1;
                mark_nonzero_chunks_in_span(span_bytes, chunk_size, &mut keep, &mut stats);
            } else if let Some(fo) = region.file_offset() {
                let file_start = fo.start().checked_add(offset_in_region).ok_or_else(|| {
                    MigratableError::MigrateSend(anyhow!(
                        "Backing file offset overflow at GPA 0x{:x} (start={}, offset={})",
                        cursor_gpa,
                        fo.start(),
                        offset_in_region
                    ))
                })?;
                match file_seek_data_ranges(
                    fo.file(),
                    file_start,
                    span_len,
                    page_size,
                    chunk_size,
                    num_chunks,
                )? {
                    Some(seek_mask) => {
                        let pm = match pagemap_file.as_mut() {
                            Some(f) => f,
                            None => {
                                let f = open_pagemap().map_err(|e| {
                                    MigratableError::MigrateSend(anyhow!(
                                        "Failed to open /proc/self/pagemap: {}",
                                        e
                                    ))
                                })?;
                                pagemap_file.insert(f)
                            }
                        };
                        mark_candidate_chunks_in_span(
                            pm,
                            &mut raw_pagemap_buf,
                            host_addr,
                            cursor_gpa,
                            span_bytes,
                            page_size,
                            chunk_size,
                            Some(&seek_mask),
                            &mut keep,
                            &mut stats,
                        )?;
                    }
                    None => {
                        stats.fallback_full_scan_regions += 1;
                        mark_nonzero_chunks_in_span(span_bytes, chunk_size, &mut keep, &mut stats);
                    }
                }
            } else {
                let pm = match pagemap_file.as_mut() {
                    Some(f) => f,
                    None => {
                        let f = open_pagemap().map_err(|e| {
                            MigratableError::MigrateSend(anyhow!(
                                "Failed to open /proc/self/pagemap: {}",
                                e
                            ))
                        })?;
                        pagemap_file.insert(f)
                    }
                };
                mark_candidate_chunks_in_span(
                    pm,
                    &mut raw_pagemap_buf,
                    host_addr,
                    cursor_gpa,
                    span_bytes,
                    page_size,
                    chunk_size,
                    None,
                    &mut keep,
                    &mut stats,
                )?;
            }

            let (mut span_ranges, span_saved_bytes) =
                coalesce_chunks_to_ranges(cursor_gpa, span_len, chunk_size, &keep);
            stats.chunks_saved += keep.iter().filter(|&&k| k).count() as u64;
            stats.saved_bytes += span_saved_bytes;
            result_ranges.append(&mut span_ranges);
            cursor_gpa = span_end;
        }
    }

    Ok((result_ranges, stats))
}

fn ensure_sparse_full_file_size(
    memory_file: &File,
    is_external: bool,
    total_size: u64,
) -> result::Result<(), MigratableError> {
    if !is_external {
        return memory_file.set_len(total_size).map_err(|e| {
            MigratableError::MigrateSend(anyhow!(
                "Failed to set sparse-full snapshot file length to {}: {}",
                total_size,
                e
            ))
        });
    }

    // For external targets (`--memory-vol`), extend regular files whose
    // current size is shorter than `total_size` so trailing skipped zero
    // chunks cannot cause SIGBUS on restore, while never shrinking larger
    // files and never calling ftruncate on block devices (`S_ISBLK`).
    let fd = memory_file.as_raw_fd();
    let mut stat_buf: libc::stat = unsafe { std::mem::zeroed() };
    if unsafe { libc::fstat(fd, &mut stat_buf) } != 0 {
        return Err(MigratableError::MigrateSend(anyhow!(
            "fstat failed on external sparse-full target fd {}: {}",
            fd,
            io::Error::last_os_error()
        )));
    }
    if (stat_buf.st_mode & libc::S_IFMT) == libc::S_IFREG {
        let current_size = u64::try_from(stat_buf.st_size).unwrap_or(0);
        if current_size < total_size {
            memory_file.set_len(total_size).map_err(|e| {
                MigratableError::MigrateSend(anyhow!(
                    "Failed to extend external sparse-full snapshot file from {} to {}: {}",
                    current_size,
                    total_size,
                    e
                ))
            })?;
        }
    }
    Ok(())
}

impl MemoryManager {
    fn send_sparse_full_memory(
        &self,
        memory_file_target: &MemorySnapshotFile,
    ) -> result::Result<(), MigratableError> {
        let memory_file = memory_file_target.open_for_fresh_write()?;
        let guest_memory = self.guest_memory.memory();

        let scan_started = std::time::Instant::now();
        let (ranges, stats) =
            filter_memory_ranges_for_sparse_full(&self.snapshot_memory_ranges, &guest_memory)?;
        let scan_ms = scan_started.elapsed().as_secs_f64() * 1000.0;

        let mut gpa_to_file_offset =
            Vec::with_capacity(self.snapshot_memory_ranges.regions().len());
        let mut total_size = 0u64;
        for r in self.snapshot_memory_ranges.regions() {
            gpa_to_file_offset.push((r.gpa, r.length, total_size));
            total_size += r.length;
        }

        ensure_sparse_full_file_size(&memory_file, memory_file_target.is_external(), total_size)?;

        let align = snapshot_write_align(&memory_file);
        let writes = snapshot_file_writes(&ranges, &gpa_to_file_offset, align)?;

        let write_started = std::time::Instant::now();
        let mut written_bytes = 0u64;
        for (range, file_offset) in &writes {
            self.save_range_to_file(&memory_file, range, *file_offset)?;
            written_bytes += range.length;
        }
        let write_ms = write_started.elapsed().as_secs_f64() * 1000.0;

        info!(
            "SparseFull snapshot complete: total={} MiB, non_zero={} MiB, written={} MiB ({} writes, align={} KiB, scan_ms={:.1}, write_ms={:.1}, chunks={}/{}, skipped_non_present_chunks={}, skipped_zero_chunks={}, fallback_regions={}, saved={:.1}%)",
            total_size / (1024 * 1024),
            stats.saved_bytes / (1024 * 1024),
            written_bytes / (1024 * 1024),
            writes.len(),
            align / 1024,
            scan_ms,
            write_ms,
            stats.chunks_saved,
            stats.chunks_total,
            stats.skipped_non_present_chunks,
            stats.skipped_zero_chunks,
            stats.fallback_full_scan_regions,
            stats.savings_percentage(written_bytes),
        );

        Ok(())
    }
}

#[cfg(test)]
mod sparse_full_tests {
    use super::*;
    use std::io::Read;
    use std::os::unix::fs::FileExt;
    use vm_memory::Bytes;

    fn make_table(guest_memory: &GuestMemoryMmap) -> (MemoryRangeTable, Vec<(u64, u64, u64)>, u64) {
        let mut table = MemoryRangeTable::default();
        let mut gpa_to_file_offset = Vec::new();
        let mut total_size = 0u64;
        for region in guest_memory.iter() {
            let gpa = region.start_addr().raw_value();
            let length = region.len() as u64;
            table.push(MemoryRange { gpa, length });
            gpa_to_file_offset.push((gpa, length, total_size));
            total_size += length;
        }
        (table, gpa_to_file_offset, total_size)
    }

    fn write_sparse_ranges_to_temp_file(
        guest_memory: &GuestMemoryMmap,
        writes: &[(MemoryRange, u64)],
        total_size: u64,
    ) -> (PathBuf, Vec<u8>) {
        let path = std::env::temp_dir().join(format!(
            "cube_sparse_full_test_{}_{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .create_new(true)
            .open(&path)
            .unwrap();
        file.set_len(total_size).unwrap();
        for (range, file_off) in writes {
            let mut buf = vec![0u8; range.length as usize];
            guest_memory
                .read_slice(&mut buf, GuestAddress(range.gpa))
                .unwrap();
            file.write_all_at(&buf, *file_off).unwrap();
        }
        file.sync_all().unwrap();
        let mut actual = Vec::with_capacity(total_size as usize);
        File::open(&path).unwrap().read_to_end(&mut actual).unwrap();
        (path, actual)
    }

    fn read_full_memory(guest_memory: &GuestMemoryMmap, table: &MemoryRangeTable) -> Vec<u8> {
        let mut out = Vec::new();
        for r in table.regions() {
            let mut buf = vec![0u8; r.length as usize];
            guest_memory
                .read_slice(&mut buf, GuestAddress(r.gpa))
                .unwrap();
            out.extend_from_slice(&buf);
        }
        out
    }

    #[test]
    fn sparse_full_pure_anon_preserves_nonzero_and_skips_holes_and_zero_pages() {
        const MB: usize = 1024 * 1024;
        let mem = GuestMemoryMmap::from_ranges(&[(GuestAddress(0), 4 * MB)]).unwrap();
        // Write non-zero data at 64 KiB and zeroed-but-touched chunk at 1 MiB.
        mem.write_slice(&[0x5A; 4096], GuestAddress(64 * 1024))
            .unwrap();
        mem.write_slice(&[0u8; 4096], GuestAddress(MB as u64))
            .unwrap();

        let (table, gpa_map, total_size) = make_table(&mem);
        let (ranges, stats) = filter_memory_ranges_for_sparse_full(&table, &mem).unwrap();
        assert_eq!(ranges.len(), 1);
        assert_eq!(ranges[0].gpa, 64 * 1024);
        assert!(stats.skipped_non_present_chunks > 0);
        assert!(stats.skipped_zero_chunks >= 1);

        let writes = snapshot_file_writes(&ranges, &gpa_map, 0).unwrap();
        let (path, sparse_bytes) = write_sparse_ranges_to_temp_file(&mem, &writes, total_size);
        let expected = read_full_memory(&mem, &table);
        let _ = std::fs::remove_file(&path);
        assert_eq!(sparse_bytes, expected);
    }

    #[test]
    fn sparse_full_file_backed_map_private_keeps_non_present_baseline_data() {
        const MB: usize = 1024 * 1024;
        let backing_path = std::env::temp_dir().join(format!(
            "cube_sparse_full_base_{}_{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        {
            let f = OpenOptions::new()
                .read(true)
                .write(true)
                .create_new(true)
                .open(&backing_path)
                .unwrap();
            f.set_len((2 * MB) as u64).unwrap();
            f.write_all_at(&[0xAA; 4096], 0).unwrap();
            f.write_all_at(&[0xBB; 4096], MB as u64).unwrap();
            f.sync_all().unwrap();
        }
        let backing_ro = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&backing_path)
            .unwrap();
        let mmap_region = MmapRegion::build(
            Some(FileOffset::new(backing_ro, 0)),
            2 * MB,
            libc::PROT_READ | libc::PROT_WRITE,
            libc::MAP_PRIVATE | libc::MAP_NORESERVE,
        )
        .unwrap();
        let host_addr = mmap_region.as_ptr() as u64;
        // Write CoW private byte inside an untouched sparse hole at 512 KiB.
        unsafe {
            std::ptr::write_volatile((host_addr as *mut u8).add(512 * 1024), 0xCC);
        }

        // Verify baseline offsets at 0 and 1 MiB remain NonPresent before filtering.
        let residency = scan_pagemap_residency(host_addr, (2 * MB) as u64).unwrap();
        let page_size = host_page_size() as usize;
        assert_eq!(residency[0], PageResidency::NonPresent);
        assert_eq!(residency[MB / page_size], PageResidency::NonPresent);
        assert_eq!(residency[(512 * 1024) / page_size], PageResidency::Present);

        let region = GuestRegionMmap::new(mmap_region, GuestAddress(0)).unwrap();
        let mem = GuestMemoryMmap::from_regions(vec![region]).unwrap();
        let (table, gpa_map, total_size) = make_table(&mem);

        let (ranges, stats) = filter_memory_ranges_for_sparse_full(&table, &mem).unwrap();
        assert_eq!(stats.fallback_full_scan_regions, 0);
        assert!(ranges.iter().any(|r| r.gpa == 0));
        assert!(ranges.iter().any(|r| r.gpa == 512 * 1024));
        assert!(ranges.iter().any(|r| r.gpa == MB as u64));

        let writes = snapshot_file_writes(&ranges, &gpa_map, 0).unwrap();
        let (out_path, sparse_bytes) = write_sparse_ranges_to_temp_file(&mem, &writes, total_size);
        let expected = read_full_memory(&mem, &table);
        let _ = std::fs::remove_file(&out_path);
        let _ = std::fs::remove_file(&backing_path);
        assert_eq!(sparse_bytes, expected);
    }

    #[test]
    fn sparse_full_zero_chunk_fallback_matches_full_memory() {
        const MB: usize = 1024 * 1024;
        let mem = GuestMemoryMmap::from_ranges(&[(GuestAddress(0), MB)]).unwrap();
        mem.write_slice(&[0x11, 0x22], GuestAddress(0)).unwrap();
        mem.write_slice(&[0x33, 0x44], GuestAddress(5 * 64 * 1024 + 123))
            .unwrap();

        let chunk_size = SPARSE_FULL_ZERO_CHUNK_MIN.max(host_page_size());
        let num_chunks = (MB as u64).div_ceil(chunk_size) as usize;
        let mut keep = vec![false; num_chunks];
        let mut stats = SparseFullStats::default();
        let region = mem.find_region(GuestAddress(0)).unwrap();
        let span_bytes = unsafe { std::slice::from_raw_parts(region.as_ptr(), MB) };
        mark_nonzero_chunks_in_span(span_bytes, chunk_size, &mut keep, &mut stats);

        assert!(keep[0]);
        assert!(!keep[1]);
        assert!(keep[5]);
        let (ranges, _) = coalesce_chunks_to_ranges(0, MB as u64, chunk_size, &keep);
        assert_eq!(ranges.len(), 2);

        let (table, gpa_map, total_size) = make_table(&mem);
        let writes = snapshot_file_writes(&ranges, &gpa_map, 0).unwrap();
        let (out_path, sparse_bytes) = write_sparse_ranges_to_temp_file(&mem, &writes, total_size);
        let expected = read_full_memory(&mem, &table);
        let _ = std::fs::remove_file(&out_path);
        assert_eq!(sparse_bytes, expected);
    }

    #[test]
    fn sparse_full_multi_region_above_3gib_hole_and_fuse_align_coalesce() {
        const MB: usize = 1024 * 1024;
        const HIGH_GPA: u64 = 0x1_0000_0000;
        let mem = GuestMemoryMmap::from_ranges(&[
            (GuestAddress(0), 2 * MB),
            (GuestAddress(HIGH_GPA), 2 * MB),
        ])
        .unwrap();
        mem.write_slice(&[0x11; 16], GuestAddress(64 * 1024))
            .unwrap();
        mem.write_slice(&[0x22; 16], GuestAddress(HIGH_GPA + 128 * 1024))
            .unwrap();
        mem.write_slice(&[0x33; 16], GuestAddress(HIGH_GPA + 512 * 1024))
            .unwrap();

        let (table, gpa_map, total_size) = make_table(&mem);
        assert_eq!(total_size, (4 * MB) as u64);

        let (ranges, _) = filter_memory_ranges_for_sparse_full(&table, &mem).unwrap();
        let unaligned_writes = snapshot_file_writes(&ranges, &gpa_map, 0).unwrap();
        assert_eq!(unaligned_writes.len(), 3);

        let fused_writes =
            snapshot_file_writes(&ranges, &gpa_map, FUSE_SNAPSHOT_WRITE_ALIGN).unwrap();
        // Both high-region chunks fall inside the same 1 MiB FUSE align window.
        assert_eq!(fused_writes.len(), 2);

        let (out_path, sparse_bytes) =
            write_sparse_ranges_to_temp_file(&mem, &fused_writes, total_size);
        let expected = read_full_memory(&mem, &table);
        let _ = std::fs::remove_file(&out_path);
        assert_eq!(sparse_bytes, expected);
    }

    #[test]
    fn sparse_full_seek_data_non_regular_fd_falls_back_to_none() {
        use std::os::unix::net::UnixStream;
        let (a, _b) = UnixStream::pair().unwrap();
        let file = unsafe { File::from_raw_fd(libc::dup(a.as_raw_fd())) };
        let res = file_seek_data_ranges(&file, 0, 128 * 1024, 4096, 64 * 1024, 2).unwrap();
        assert!(res.is_none(), "non-S_IFREG fd must fall back to Ok(None)");
    }

    #[test]
    fn sparse_full_skips_zero_resident_page_without_faulting_non_present_siblings() {
        let page_size = host_page_size() as usize;
        let chunk_size = SPARSE_FULL_ZERO_CHUNK_MIN.max(page_size as u64) as usize;
        let pages_per_chunk = chunk_size / page_size;
        if pages_per_chunk < 2 {
            return;
        }

        let mem = GuestMemoryMmap::from_ranges(&[(GuestAddress(0), 2 * chunk_size)]).unwrap();
        // Touch only the first page of chunk 0 with all-zero bytes; sibling pages
        // in chunk 0 remain NonPresent.
        mem.write_slice(&vec![0u8; page_size], GuestAddress(0))
            .unwrap();
        // Touch only the last page of chunk 1 with non-zero bytes.
        let last_page_gpa = (chunk_size + (pages_per_chunk - 1) * page_size) as u64;
        mem.write_slice(&[0x77; 16], GuestAddress(last_page_gpa))
            .unwrap();

        let (table, _, _) = make_table(&mem);
        let (ranges, stats) = filter_memory_ranges_for_sparse_full(&table, &mem).unwrap();
        assert_eq!(ranges.len(), 1);
        assert_eq!(ranges[0].gpa, chunk_size as u64);
        assert_eq!(stats.skipped_zero_chunks, 1);

        // Verify sibling pages in both chunk 0 and chunk 1 were never faulted in.
        let region = mem.find_region(GuestAddress(0)).unwrap();
        let residency = scan_pagemap_residency(region.as_ptr() as u64, (2 * chunk_size) as u64)
            .expect("scan_pagemap_residency should succeed");
        assert_eq!(residency[0], PageResidency::Present);
        for &r in &residency[1..pages_per_chunk] {
            assert_eq!(
                r,
                PageResidency::NonPresent,
                "zero-page scan must not fault untouched sibling pages in chunk 0"
            );
        }
        for &r in &residency[pages_per_chunk..2 * pages_per_chunk - 1] {
            assert_eq!(
                r,
                PageResidency::NonPresent,
                "non-zero page scan must not fault untouched sibling pages in chunk 1"
            );
        }
        assert_eq!(residency[2 * pages_per_chunk - 1], PageResidency::Present);
    }

    #[test]
    fn sparse_full_ensure_file_size_extends_short_external_reg_without_shrinking() {
        use std::os::unix::net::UnixStream;

        let make_tmp = |tag: &str| {
            let path = std::env::temp_dir().join(format!(
                "cube_sparse_full_size_{}_{}_{}",
                tag,
                std::process::id(),
                std::time::SystemTime::now()
                    .duration_since(std::time::UNIX_EPOCH)
                    .unwrap()
                    .as_nanos()
            ));
            let file = OpenOptions::new()
                .read(true)
                .write(true)
                .create_new(true)
                .open(&path)
                .unwrap();
            (path, file)
        };

        let target_size = 512 * 1024u64;

        // 1. Empty external regular file must be extended to target_size.
        let (short_path, short_file) = make_tmp("short");
        ensure_sparse_full_file_size(&short_file, true, target_size).unwrap();
        assert_eq!(short_file.metadata().unwrap().len(), target_size);
        let _ = std::fs::remove_file(&short_path);

        // 2. Larger external regular file must NOT be shrunk.
        let (large_path, large_file) = make_tmp("large");
        large_file.set_len(2 * target_size).unwrap();
        ensure_sparse_full_file_size(&large_file, true, target_size).unwrap();
        assert_eq!(large_file.metadata().unwrap().len(), 2 * target_size);
        let _ = std::fs::remove_file(&large_path);

        // 3. Internal snapshot file sets exact target_size.
        let (int_path, int_file) = make_tmp("internal");
        ensure_sparse_full_file_size(&int_file, false, target_size).unwrap();
        assert_eq!(int_file.metadata().unwrap().len(), target_size);
        let _ = std::fs::remove_file(&int_path);

        // 4. Non-regular fd (e.g. socket/block device) must succeed without ftruncate.
        let (a, _b) = UnixStream::pair().unwrap();
        let sock_file = unsafe { File::from_raw_fd(libc::dup(a.as_raw_fd())) };
        ensure_sparse_full_file_size(&sock_file, true, target_size).unwrap();
    }

    #[test]
    fn sparse_full_file_backed_multi_region_nonzero_file_start_above_3gib_hole() {
        const MB: usize = 1024 * 1024;
        const HIGH_GPA: u64 = 0x1_0000_0000;
        let backing_path = std::env::temp_dir().join(format!(
            "cube_sparse_full_multireg_base_{}_{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        {
            let f = OpenOptions::new()
                .read(true)
                .write(true)
                .create_new(true)
                .open(&backing_path)
                .unwrap();
            f.set_len((4 * MB) as u64).unwrap();
            // Region 1 data at file offset 64 KiB; Region 2 data at file offset 2 MiB + 128 KiB.
            f.write_all_at(&[0x1A; 4096], 64 * 1024).unwrap();
            f.write_all_at(&[0x2B; 4096], (2 * MB + 128 * 1024) as u64)
                .unwrap();
            f.sync_all().unwrap();
        }

        let f_low = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&backing_path)
            .unwrap();
        let f_high = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&backing_path)
            .unwrap();
        let mmap_low = MmapRegion::build(
            Some(FileOffset::new(f_low, 0)),
            2 * MB,
            libc::PROT_READ | libc::PROT_WRITE,
            libc::MAP_PRIVATE | libc::MAP_NORESERVE,
        )
        .unwrap();
        let mmap_high = MmapRegion::build(
            Some(FileOffset::new(f_high, (2 * MB) as u64)),
            2 * MB,
            libc::PROT_READ | libc::PROT_WRITE,
            libc::MAP_PRIVATE | libc::MAP_NORESERVE,
        )
        .unwrap();
        let high_host_addr = mmap_high.as_ptr() as u64;
        // Touch a CoW private byte in Region 2's hole at +1 MiB, leaving +128 KiB NonPresent.
        unsafe {
            std::ptr::write_volatile((high_host_addr as *mut u8).add(MB), 0x3C);
        }

        let page_size = host_page_size() as usize;
        let high_residency = scan_pagemap_residency(high_host_addr, (2 * MB) as u64).unwrap();
        assert_eq!(
            high_residency[(128 * 1024) / page_size],
            PageResidency::NonPresent
        );
        assert_eq!(high_residency[MB / page_size], PageResidency::Present);

        let reg_low = GuestRegionMmap::new(mmap_low, GuestAddress(0)).unwrap();
        let reg_high = GuestRegionMmap::new(mmap_high, GuestAddress(HIGH_GPA)).unwrap();
        let mem = GuestMemoryMmap::from_regions(vec![reg_low, reg_high]).unwrap();
        let (table, gpa_map, total_size) = make_table(&mem);

        let (ranges, stats) = filter_memory_ranges_for_sparse_full(&table, &mem).unwrap();
        assert_eq!(stats.fallback_full_scan_regions, 0);
        assert_eq!(stats.chunks_saved, 3);
        assert!(stats.chunks_total > stats.chunks_saved);
        assert!(ranges.iter().any(|r| r.gpa == 64 * 1024));
        assert!(ranges.iter().any(|r| r.gpa == HIGH_GPA + 128 * 1024));
        assert!(ranges.iter().any(|r| r.gpa == HIGH_GPA + MB as u64));

        let writes = snapshot_file_writes(&ranges, &gpa_map, 0).unwrap();
        let (out_path, sparse_bytes) = write_sparse_ranges_to_temp_file(&mem, &writes, total_size);
        let expected = read_full_memory(&mem, &table);
        let _ = std::fs::remove_file(&out_path);
        let _ = std::fs::remove_file(&backing_path);
        assert_eq!(sparse_bytes, expected);
    }

    #[test]
    fn sparse_full_file_backed_map_private_skips_cow_zeroed_baseline_page() {
        const MB: usize = 1024 * 1024;
        let backing_path = std::env::temp_dir().join(format!(
            "cube_sparse_full_cow_zero_{}_{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        {
            let f = OpenOptions::new()
                .read(true)
                .write(true)
                .create_new(true)
                .open(&backing_path)
                .unwrap();
            f.set_len((2 * MB) as u64).unwrap();
            f.write_all_at(&[0xAA; 4096], 0).unwrap();
            f.write_all_at(&[0xBB; 4096], MB as u64).unwrap();
            f.sync_all().unwrap();
        }
        let backing = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&backing_path)
            .unwrap();
        let mmap_region = MmapRegion::build(
            Some(FileOffset::new(backing, 0)),
            2 * MB,
            libc::PROT_READ | libc::PROT_WRITE,
            libc::MAP_PRIVATE | libc::MAP_NORESERVE,
        )
        .unwrap();
        // Guest overwrites the non-zero baseline page at offset 0 with zeros via CoW.
        unsafe {
            std::ptr::write_bytes(mmap_region.as_ptr(), 0, 4096);
        }

        let region = GuestRegionMmap::new(mmap_region, GuestAddress(0)).unwrap();
        let mem = GuestMemoryMmap::from_regions(vec![region]).unwrap();
        let (table, gpa_map, total_size) = make_table(&mem);

        let (ranges, stats) = filter_memory_ranges_for_sparse_full(&table, &mem).unwrap();
        assert_eq!(stats.fallback_full_scan_regions, 0);
        assert_eq!(stats.chunks_saved, 1);
        assert!(stats.skipped_zero_chunks >= 1);
        assert!(!ranges.iter().any(|r| r.gpa == 0));
        assert!(ranges.iter().any(|r| r.gpa == MB as u64));

        let writes = snapshot_file_writes(&ranges, &gpa_map, 0).unwrap();
        let (out_path, sparse_bytes) = write_sparse_ranges_to_temp_file(&mem, &writes, total_size);
        let expected = read_full_memory(&mem, &table);
        let _ = std::fs::remove_file(&out_path);
        let _ = std::fs::remove_file(&backing_path);
        assert_eq!(sparse_bytes, expected);
    }

    #[test]
    fn sparse_full_map_shared_uses_fallback_full_scan_and_matches_full_memory() {
        const MB: usize = 1024 * 1024;
        let backing_path = std::env::temp_dir().join(format!(
            "cube_sparse_full_shared_{}_{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        {
            let f = OpenOptions::new()
                .read(true)
                .write(true)
                .create_new(true)
                .open(&backing_path)
                .unwrap();
            f.set_len((2 * MB) as u64).unwrap();
            f.write_all_at(&[0x42; 16], 64 * 1024).unwrap();
            f.write_all_at(&[0x84; 16], MB as u64).unwrap();
            f.sync_all().unwrap();
        }
        let backing = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&backing_path)
            .unwrap();
        let mmap_region = MmapRegion::build(
            Some(FileOffset::new(backing, 0)),
            2 * MB,
            libc::PROT_READ | libc::PROT_WRITE,
            libc::MAP_SHARED,
        )
        .unwrap();

        let region = GuestRegionMmap::new(mmap_region, GuestAddress(0)).unwrap();
        let mem = GuestMemoryMmap::from_regions(vec![region]).unwrap();
        let (table, gpa_map, total_size) = make_table(&mem);

        let (ranges, stats) = filter_memory_ranges_for_sparse_full(&table, &mem).unwrap();
        assert_eq!(stats.fallback_full_scan_regions, 1);
        assert_eq!(stats.chunks_saved, 2);
        assert_eq!(
            stats.skipped_zero_chunks,
            stats.chunks_total - stats.chunks_saved
        );
        assert_eq!(ranges.len(), 2);

        let writes = snapshot_file_writes(&ranges, &gpa_map, 0).unwrap();
        let (out_path, sparse_bytes) = write_sparse_ranges_to_temp_file(&mem, &writes, total_size);
        let expected = read_full_memory(&mem, &table);
        let _ = std::fs::remove_file(&out_path);
        let _ = std::fs::remove_file(&backing_path);
        assert_eq!(sparse_bytes, expected);
    }
}

#[cfg(test)]
mod manual_dirty_log_tests {
    use super::{
        find_uncovered_ranges, is_thp_never, merge_dirty_bitmap, HashMap, ManualDirtyLogState,
        MemoryConfig, MemoryManager, MemorySnapshotFile,
    };
    use crate::pagemap_anon::host_page_size;
    use anyhow::anyhow;
    use hypervisor::{
        DataMatch, HypervisorVmError, InterruptSourceConfig, IoEventAddress, IrqRoutingEntry,
        UserMemoryRegion, Vcpu, Vm, VmOps,
    };
    use std::any::Any;
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
    use std::sync::{Arc, Mutex};
    use vm_memory::bitmap::Bitmap;
    use vm_memory::{Bytes, GuestAddress, GuestAddressSpace, GuestMemory};
    use vm_migration::protocol::{MemoryRange, MemoryRangeTable};
    use vm_migration::{Migratable, SnapshotType};
    use vmm_sys_util::eventfd::EventFd;

    type VmResult<T> = std::result::Result<T, HypervisorVmError>;

    struct MockVm {
        cap_result: Result<bool, &'static str>,
        fail_start: bool,
        dirty_log_active: AtomicBool,
        start_calls: AtomicUsize,
        stop_calls: AtomicUsize,
        clear_calls: AtomicUsize,
        dirty_bits: Mutex<HashMap<u32, Vec<u64>>>,
    }

    impl MockVm {
        fn new(cap_supported: bool) -> Arc<Self> {
            Arc::new(Self {
                cap_result: Ok(cap_supported),
                fail_start: false,
                dirty_log_active: AtomicBool::new(false),
                start_calls: AtomicUsize::new(0),
                stop_calls: AtomicUsize::new(0),
                clear_calls: AtomicUsize::new(0),
                dirty_bits: Mutex::new(HashMap::new()),
            })
        }

        fn new_failing(cap_result: Result<bool, &'static str>, fail_start: bool) -> Arc<Self> {
            Arc::new(Self {
                cap_result,
                fail_start,
                dirty_log_active: AtomicBool::new(false),
                start_calls: AtomicUsize::new(0),
                stop_calls: AtomicUsize::new(0),
                clear_calls: AtomicUsize::new(0),
                dirty_bits: Mutex::new(HashMap::new()),
            })
        }

        fn set_dirty(&self, slot: u32, words: Vec<u64>) {
            self.dirty_bits.lock().unwrap().insert(slot, words);
        }
    }

    impl Vm for MockVm {
        #[cfg(target_arch = "x86_64")]
        fn set_identity_map_address(&self, _: u64) -> VmResult<()> {
            Ok(())
        }
        #[cfg(target_arch = "x86_64")]
        fn set_tss_address(&self, _: usize) -> VmResult<()> {
            Ok(())
        }
        fn create_irq_chip(&self) -> VmResult<()> {
            Ok(())
        }
        fn register_irqfd(&self, _: &EventFd, _: u32) -> VmResult<()> {
            Ok(())
        }
        fn unregister_irqfd(&self, _: &EventFd, _: u32) -> VmResult<()> {
            Ok(())
        }
        fn create_vcpu(&self, _: u8, _: Option<Arc<dyn VmOps>>) -> VmResult<Arc<dyn Vcpu>> {
            unimplemented!()
        }
        #[cfg(target_arch = "aarch64")]
        fn create_vgic(
            &self,
            _: hypervisor::arch::aarch64::gic::VgicConfig,
        ) -> VmResult<Arc<Mutex<dyn hypervisor::arch::aarch64::gic::Vgic>>> {
            unimplemented!()
        }
        fn register_ioevent(
            &self,
            _: &EventFd,
            _: &IoEventAddress,
            _: Option<DataMatch>,
        ) -> VmResult<()> {
            Ok(())
        }
        fn unregister_ioevent(&self, _: &EventFd, _: &IoEventAddress) -> VmResult<()> {
            Ok(())
        }
        fn make_routing_entry(&self, _: u32, _: &InterruptSourceConfig) -> IrqRoutingEntry {
            unimplemented!()
        }
        fn set_gsi_routing(&self, _: &[IrqRoutingEntry]) -> VmResult<()> {
            Ok(())
        }
        fn make_user_memory_region(
            &self,
            slot: u32,
            guest_phys_addr: u64,
            memory_size: u64,
            userspace_addr: u64,
            _: bool,
            _: bool,
        ) -> UserMemoryRegion {
            UserMemoryRegion {
                slot,
                guest_phys_addr,
                memory_size,
                userspace_addr,
                flags: 0,
            }
        }
        fn create_user_memory_region(&self, _: UserMemoryRegion) -> VmResult<()> {
            Ok(())
        }
        fn remove_user_memory_region(&self, _: UserMemoryRegion) -> VmResult<()> {
            Ok(())
        }
        #[cfg(target_arch = "aarch64")]
        fn get_preferred_target(&self, _: &mut hypervisor::aarch64::VcpuInit) -> VmResult<()> {
            Ok(())
        }
        #[cfg(target_arch = "x86_64")]
        fn enable_split_irq(&self) -> VmResult<()> {
            Ok(())
        }
        #[cfg(target_arch = "x86_64")]
        fn enable_sgx_attribute(&self, _: std::fs::File) -> VmResult<()> {
            Ok(())
        }
        #[cfg(target_arch = "x86_64")]
        fn get_clock(&self) -> VmResult<hypervisor::ClockData> {
            unimplemented!()
        }
        #[cfg(target_arch = "x86_64")]
        fn set_clock(&self, _: &hypervisor::ClockData) -> VmResult<()> {
            Ok(())
        }
        fn create_passthrough_device(&self) -> VmResult<vfio_ioctls::VfioDeviceFd> {
            unimplemented!()
        }
        fn start_dirty_log(&self) -> VmResult<()> {
            self.start_calls.fetch_add(1, Ordering::SeqCst);
            if self.fail_start {
                return Err(HypervisorVmError::StartDirtyLog(anyhow!(
                    "injected failure"
                )));
            }
            self.dirty_log_active.store(true, Ordering::SeqCst);
            Ok(())
        }
        fn stop_dirty_log(&self) -> VmResult<()> {
            self.dirty_log_active.store(false, Ordering::SeqCst);
            self.stop_calls.fetch_add(1, Ordering::SeqCst);
            Ok(())
        }
        fn get_dirty_log(&self, slot: u32, _: u64, memory_size: u64) -> VmResult<Vec<u64>> {
            let pages = (memory_size / host_page_size()) as usize;
            let words = pages.div_ceil(64);
            let mut res = vec![0u64; words];
            if let Some(src) = self.dirty_bits.lock().unwrap().get(&slot) {
                for (d, s) in res.iter_mut().zip(src.iter()) {
                    *d = *s;
                }
            }
            Ok(res)
        }
        fn enable_manual_dirty_log_protect2(&self) -> VmResult<bool> {
            self.cap_result
                .map_err(|msg| HypervisorVmError::EnableManualDirtyLogProtect2(anyhow!("{msg}")))
        }
        fn clear_dirty_log(&self, slot: u32, _: u64, bitmap: &[u64]) -> VmResult<()> {
            self.clear_calls.fetch_add(1, Ordering::SeqCst);
            if let Some(bits) = self.dirty_bits.lock().unwrap().get_mut(&slot) {
                for (cur, clr) in bits.iter_mut().zip(bitmap.iter()) {
                    *cur &= !*clr;
                }
            }
            Ok(())
        }
        fn as_any(&self) -> &dyn Any {
            self
        }
    }

    fn new_test_mm(vm: Arc<MockVm>, shared: bool) -> Arc<Mutex<MemoryManager>> {
        let cfg = MemoryConfig {
            size: 2 * 1024 * 1024,
            shared,
            ..Default::default()
        };
        MemoryManager::new(
            vm,
            &cfg,
            Some(false),
            40,
            #[cfg(feature = "tdx")]
            false,
            None,
            None,
            None,
            #[cfg(target_arch = "x86_64")]
            None,
        )
        .unwrap()
    }

    #[test]
    fn test_is_thp_never() {
        assert!(is_thp_never("always madvise [never]\n"));
        assert!(!is_thp_never("[always] madvise never\n"));
        assert!(!is_thp_never("always [madvise] never\n"));
        assert!(!is_thp_never(""));
    }

    #[test]
    fn test_find_uncovered_ranges() {
        let r = |gpa, length| MemoryRange { gpa, length };
        assert!(find_uncovered_ranges(&[r(0x1000, 0x2000)], &[r(0x0, 0x4000)]).is_empty());
        assert!(find_uncovered_ranges(
            &[r(0x1000, 0x1000), r(0x2000, 0x1000)],
            &[r(0x1000, 0x3000)],
        )
        .is_empty());
        assert_eq!(
            find_uncovered_ranges(&[r(0x1000, 0x4000)], &[r(0x2000, 0x1000)]),
            vec![(0x1000, 0x1000), (0x3000, 0x2000)]
        );
    }

    #[test]
    fn test_thp_disabled_by_default() {
        let mm = new_test_mm(MockVm::new(true), false);
        assert!(!mm.lock().unwrap().thp);
        assert!(mm.lock().unwrap().thp_disabled);
        assert_eq!(
            unsafe { libc::prctl(libc::PR_GET_THP_DISABLE, 0, 0, 0, 0) },
            1
        );

        let cfg = MemoryConfig {
            size: 2 * 1024 * 1024,
            thp: true,
            ..Default::default()
        };
        let mm_thp = MemoryManager::new(
            MockVm::new(true),
            &cfg,
            Some(false),
            40,
            #[cfg(feature = "tdx")]
            false,
            None,
            None,
            None,
            #[cfg(target_arch = "x86_64")]
            None,
        )
        .unwrap();
        assert!(!mm_thp.lock().unwrap().thp_disabled);
    }

    #[test]
    fn test_merge_dirty_bitmap_accumulates_across_rounds() {
        let mut acc = HashMap::new();
        assert_eq!(
            merge_dirty_bitmap(&mut acc, 0, &[0b0011, 0]),
            vec![0b0011, 0]
        );
        assert_eq!(
            merge_dirty_bitmap(&mut acc, 0, &[0b0100, 0b1000]),
            vec![0b0111, 0b1000]
        );
        // Hotplugged DIMM at a new GPA starts its own accumulated bitmap.
        assert_eq!(
            merge_dirty_bitmap(&mut acc, 0x1_0000_0000, &[0b1010]),
            vec![0b1010]
        );
        assert_eq!(
            merge_dirty_bitmap(&mut acc, 0, &[0, 0]),
            vec![0b0111, 0b1000]
        );
    }

    #[test]
    fn test_manual_dirty_log_enable_gates_and_disable() {
        // Shared memory, non-never THP, or unsupported cap must not enable.
        for (cap, shared, thp_never) in [
            (true, true, true),
            (true, false, false),
            (false, false, true),
        ] {
            let vm = MockVm::new(cap);
            let mm = new_test_mm(vm, shared);
            mm.lock()
                .unwrap()
                .try_enable_manual_dirty_log_with(thp_never);
            assert!(!mm.lock().unwrap().manual_dirty_log);
        }

        // Per-zone hugepages (even when top-level hugepages == false) must block manual dirty-log.
        let vm = MockVm::new(true);
        let mm = new_test_mm(vm, false);
        {
            let mut g = mm.lock().unwrap();
            g.has_hugepages = true;
            g.try_enable_manual_dirty_log_with(true);
            assert!(!g.manual_dirty_log);
        }

        // Eligible VM enables cleanly, harvests VMM | KVM dirty bits, and disables on demand.
        let vm = MockVm::new(true);
        let mm = new_test_mm(vm.clone(), false);
        let mut guard = mm.lock().unwrap();
        guard.try_enable_manual_dirty_log_with(true);
        assert!(guard.manual_dirty_log);
        assert!(vm.dirty_log_active.load(Ordering::SeqCst));

        let mapping = guard.guest_ram_mappings[0].clone();
        let page_size = host_page_size() as usize;
        vm.set_dirty(mapping.slot, vec![0b0010]);
        guard
            .guest_memory
            .memory()
            .find_region(GuestAddress(mapping.gpa))
            .unwrap()
            .bitmap()
            .mark_dirty(page_size * 2, page_size);

        let range = MemoryRange {
            gpa: mapping.gpa,
            length: mapping.size,
        };
        let mut state = ManualDirtyLogState::default();
        let (_, _, fresh, union) = guard
            .harvest_region_dirty_bitmap(&guard.guest_memory.memory(), &mut state, &range)
            .unwrap();
        assert_eq!(fresh[0] & 0b0110, 0b0110);
        assert_eq!(union[0] & 0b0110, 0b0110);

        guard
            .dirty_log_state
            .lock()
            .unwrap()
            .accumulated
            .insert(0, vec![1]);
        guard.disable_manual_dirty_log();
        assert!(!guard.manual_dirty_log);
        assert!(!vm.dirty_log_active.load(Ordering::SeqCst));
        let state = guard.dirty_log_state.lock().unwrap();
        assert!(state.accumulated.is_empty());
        assert!(state.pending_vmm.is_empty());
        drop(state);
        assert_eq!(vm.stop_calls.load(Ordering::SeqCst), 1);
    }

    #[test]
    fn test_live_migration_takes_over_and_converges_under_manual_protect2() {
        let vm = MockVm::new(true);
        let mm = new_test_mm(vm.clone(), false);
        let mut guard = mm.lock().unwrap();
        guard.try_enable_manual_dirty_log_with(true);
        assert!(guard.manual_dirty_log);
        assert!(guard.manual_dirty_log_protect2);

        let slot = guard.guest_ram_mappings[0].slot;
        vm.set_dirty(slot, vec![0b0011]);
        guard
            .dirty_log_state
            .lock()
            .unwrap()
            .accumulated
            .insert(0, vec![0b0011]);

        // Migration takes ownership: clears snapshot state and re-arms KVM dirty bits.
        guard.start_dirty_log().unwrap();
        assert!(!guard.manual_dirty_log);
        assert!(guard.manual_dirty_log_protect2);
        assert!(guard.dirty_log_state.lock().unwrap().accumulated.is_empty());
        assert_eq!(vm.clear_calls.load(Ordering::SeqCst), 1);
        assert!(guard.dirty_log().unwrap().is_empty());

        // Subsequent migration round clears reported dirty bits so iteration converges.
        vm.set_dirty(slot, vec![0b0100]);
        let round1 = guard.dirty_log().unwrap();
        assert_eq!(round1.regions().len(), 1);
        assert_eq!(round1.regions()[0].length, host_page_size());
        assert!(guard.dirty_log().unwrap().is_empty());

        // Stopping migration keeps manual_dirty_log off; a second migration still converges.
        guard.stop_dirty_log().unwrap();
        assert!(!vm.dirty_log_active.load(Ordering::SeqCst));
        assert!(!guard.manual_dirty_log);

        guard.start_dirty_log().unwrap();
        assert!(vm.dirty_log_active.load(Ordering::SeqCst));
        vm.set_dirty(slot, vec![0b1000]);
        assert_eq!(guard.dirty_log().unwrap().regions().len(), 1);
        assert!(guard.dirty_log().unwrap().is_empty());
    }

    #[test]
    fn test_stop_dirty_log_before_start_disarms_manual_snapshot_mode() {
        let vm = MockVm::new(true);
        let mm = new_test_mm(vm.clone(), false);
        let mut guard = mm.lock().unwrap();
        guard.try_enable_manual_dirty_log_with(true);
        guard
            .dirty_log_state
            .lock()
            .unwrap()
            .accumulated
            .insert(0, vec![0b11]);

        // Simulates migration failing during connect/handshake before start_dirty_log().
        guard.stop_dirty_log().unwrap();
        assert!(!guard.manual_dirty_log);
        assert!(guard.manual_dirty_log_protect2);
        assert!(guard.dirty_log_state.lock().unwrap().accumulated.is_empty());
        assert!(!vm.dirty_log_active.load(Ordering::SeqCst));
    }

    #[test]
    fn test_enable_manual_dirty_log_error_and_rollback() {
        // Capability ioctl error leaves both flags off without starting dirty-log.
        let vm = MockVm::new_failing(Err("EPERM"), false);
        let mm = new_test_mm(vm.clone(), false);
        mm.lock().unwrap().try_enable_manual_dirty_log_with(true);
        assert!(!mm.lock().unwrap().manual_dirty_log);
        assert!(!mm.lock().unwrap().manual_dirty_log_protect2);
        assert_eq!(vm.start_calls.load(Ordering::SeqCst), 0);

        // start_dirty_log() error rolls back via stop_dirty_log() and keeps manual_dirty_log off.
        let vm = MockVm::new_failing(Ok(true), true);
        let mm = new_test_mm(vm.clone(), false);
        mm.lock().unwrap().try_enable_manual_dirty_log_with(true);
        assert!(!mm.lock().unwrap().manual_dirty_log);
        assert!(mm.lock().unwrap().manual_dirty_log_protect2);
        assert_eq!(vm.start_calls.load(Ordering::SeqCst), 1);
        assert_eq!(vm.stop_calls.load(Ordering::SeqCst), 1);
    }

    #[test]
    fn test_soft_dirty_write_error_preserves_vmm_dirty_bits() {
        let vm = MockVm::new(true);
        let mm = new_test_mm(vm.clone(), false);
        let mut guard = mm.lock().unwrap();
        guard.try_enable_manual_dirty_log_with(true);

        let mapping = guard.guest_ram_mappings[0].clone();
        guard.snapshot_memory_ranges = MemoryRangeTable::default();
        guard.snapshot_memory_ranges.push(MemoryRange {
            gpa: mapping.gpa,
            length: mapping.size,
        });

        let page_size = host_page_size() as usize;
        let words = (mapping.size as usize / page_size).div_ceil(64);
        let mut kvm_bits = vec![0u64; words];
        kvm_bits[0] = 0b0010; // page 1 dirty in KVM
        vm.set_dirty(mapping.slot, kvm_bits);

        let guest_mem = guard.guest_memory.memory();
        guest_mem
            .write_slice(
                &vec![0xAA; page_size],
                GuestAddress(mapping.gpa + page_size as u64),
            )
            .unwrap();
        guest_mem
            .write_slice(
                &vec![0xBB; page_size],
                GuestAddress(mapping.gpa + (page_size * 2) as u64),
            )
            .unwrap();
        let region = guest_mem.find_region(GuestAddress(mapping.gpa)).unwrap();
        region.bitmap().reset();
        region.bitmap().mark_dirty(page_size * 2, page_size); // page 2 dirty only in VMM

        // Force write_ranges_to_file() to fail via /dev/full (opens R/W, returns ENOSPC on write).
        let failing_target = MemorySnapshotFile {
            path: PathBuf::from("/dev/full"),
            external: true,
        };
        assert!(guard
            .send_manual_dirty_log_memory(&failing_target, SnapshotType::SoftDirty)
            .is_err());
        assert_eq!(vm.clear_calls.load(Ordering::SeqCst), 0);
        assert!(!guard.dirty_log_state.lock().unwrap().pending_vmm.is_empty());

        // Retry onto a valid file: both KVM page 1 and VMM page 2 must be written and cleared.
        let out_path =
            std::env::temp_dir().join(format!("test-soft-dirty-retry-{}.bin", std::process::id()));
        let out_file = std::fs::File::create(&out_path).unwrap();
        out_file.set_len(mapping.size).unwrap();
        drop(out_file);

        let ok_target = MemorySnapshotFile {
            path: out_path.clone(),
            external: true,
        };
        guard
            .send_manual_dirty_log_memory(&ok_target, SnapshotType::SoftDirty)
            .unwrap();
        assert_eq!(vm.clear_calls.load(Ordering::SeqCst), 1);
        assert!(guard.dirty_log_state.lock().unwrap().pending_vmm.is_empty());

        let saved = std::fs::read(&out_path).unwrap();
        assert_eq!(&saved[page_size..page_size * 2], &vec![0xAA; page_size][..]);
        assert_eq!(
            &saved[page_size * 2..page_size * 3],
            &vec![0xBB; page_size][..]
        );

        // Incremental (Pause) must keep VMM dirty bits pending for any later SoftDirty.
        guest_mem
            .write_slice(
                &vec![0xCC; page_size],
                GuestAddress(mapping.gpa + (page_size * 3) as u64),
            )
            .unwrap();
        region.bitmap().mark_dirty(page_size * 3, page_size);
        guard
            .send_manual_dirty_log_memory(&ok_target, SnapshotType::Incremental)
            .unwrap();
        assert!(!guard.dirty_log_state.lock().unwrap().pending_vmm.is_empty());

        let out_file = std::fs::File::create(&out_path).unwrap();
        out_file.set_len(mapping.size).unwrap();
        drop(out_file);
        guard
            .send_manual_dirty_log_memory(&ok_target, SnapshotType::SoftDirty)
            .unwrap();
        assert!(guard.dirty_log_state.lock().unwrap().pending_vmm.is_empty());
        let saved = std::fs::read(&out_path).unwrap();
        assert_eq!(
            &saved[page_size * 3..page_size * 4],
            &vec![0xCC; page_size][..]
        );

        let _ = std::fs::remove_file(&out_path);
    }
}
