// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//! Guest kernel command line parameters carried in the
//! `cube.vm.kernel.cmdline.append` annotation.
//!
//! DAMON's built-in default monitors a single memory block, which misses the
//! RAM above the PCI hole. When the template carries `damon_reclaim.*`
//! parameters without an explicit monitor region, the region is derived from the
//! guest physical memory map the VMM itself builds (`hypervisor/arch`), so a
//! layout change in the VMM can never silently produce a wrong region.
//!
//! These parameters are only consumed on the cold-boot path
//! ([`super::sb::SandBox::prepare_resource`]); a sandbox created from a template
//! restores the command line from the memory snapshot instead.

use arch::{arch_memory_regions, RegionType};

const DAMON_PREFIX: &str = "damon_reclaim.";
const START_KEY: &str = "damon_reclaim.monitor_region_start";
const END_KEY: &str = "damon_reclaim.monitor_region_end";

/// x86_64 low RAM starts at address 0, and DAMON treats
/// `monitor_region_start=0` as "unset", so the derived range starts at the
/// first page. aarch64 RAM starts at 1 GiB, so its first region address is
/// used as-is.
const FIRST_PAGE: u64 = 4096;

/// Returns the guest physical range `[start, end)` DAMON should monitor, or
/// `None` when the layout has no usable region (zero RAM, or on x86_64 a guest
/// with at most one page, whose only RAM starts at address 0).
///
/// The range spans every RAM region, including any MMIO hole between them.
/// DAMON skips non-RAM PFNs, so the hole only dilutes sampling; a hole-free
/// region would need multiple DAMON contexts, which the kernel parameter
/// interface does not expose.
pub fn damon_monitor_region(mem_bytes: u64) -> Option<(u64, u64)> {
    if mem_bytes == 0 {
        return None;
    }
    let rams: Vec<_> = arch_memory_regions(mem_bytes)
        .into_iter()
        .filter(|(_, _, region_type)| *region_type == RegionType::Ram)
        .collect();
    let (first_addr, _, _) = rams.first()?;
    let (last_addr, last_len, _) = rams.last()?;

    let start = if first_addr.0 == 0 {
        FIRST_PAGE
    } else {
        first_addr.0
    };
    let end = last_addr.0 + *last_len as u64;
    (start < end).then_some((start, end))
}

/// Fills `damon_reclaim.monitor_region_start` / `monitor_region_end` into the
/// parameter list. `mem_bytes` is the guest RAM the VMM is about to map, so the
/// derived range matches the physical memory map for every instance type.
///
/// When the list carries no `damon_reclaim.*` entry it is returned untouched.
/// When the caller supplies either monitor region bound, the list is returned
/// untouched: the pair was already validated at ingress, where CubeMaster and
/// Cubelet enforce the allowlist, the positive-pair rule and `start < end`
/// through the shared `pkgs/kernelcmdline` parser, so the shim never becomes a
/// second parser that could drift from it.
/// Only when neither bound is present is the region derived; when it cannot be
/// derived (zero RAM or less than one page) an error is returned, so the guest
/// never silently falls back to DAMON's incomplete default region.
pub fn fill_damon_monitor_region(params: &[String], mem_bytes: u64) -> Result<Vec<String>, String> {
    let has_damon = params
        .iter()
        .any(|raw| raw.trim().starts_with(DAMON_PREFIX));
    if !has_damon {
        return Ok(params.to_vec());
    }

    // A monitor region is already supplied: keep the ingress-validated pair.
    // Compare the exact key (text before '=') so a parameter whose key merely
    // prefixes a bound, such as `damon_reclaim.monitor_region_ending`, is not
    // mistaken for the bound and does not suppress the derivation.
    let has_region = params.iter().any(|raw| {
        let p = raw.trim();
        let key = p.split_once('=').map_or(p, |(k, _)| k);
        key == START_KEY || key == END_KEY
    });
    if has_region {
        return Ok(params.to_vec());
    }

    // Neither bound was set: derive both.
    let (derived_start, derived_end) = damon_monitor_region(mem_bytes).ok_or_else(|| {
        format!(
            "cannot derive a damon_reclaim monitor region for {mem_bytes} bytes of guest RAM; \
             set both damon_reclaim.monitor_region_start and damon_reclaim.monitor_region_end explicitly"
        )
    })?;

    // Config::from_spec already trims and drops empty entries, so the list is
    // copied verbatim, matching the two early-return branches above.
    let mut kept = params.to_vec();
    kept.push(format!("{START_KEY}={derived_start}"));
    kept.push(format!("{END_KEY}={derived_end}"));
    Ok(kept)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn params(items: &[&str]) -> Vec<String> {
        items.iter().map(|s| s.to_string()).collect()
    }

    #[cfg(target_arch = "x86_64")]
    #[test]
    fn monitor_region_amd64_below_hole() {
        assert_eq!(damon_monitor_region(2 << 30), Some((4096, 2 << 30)));
        assert_eq!(damon_monitor_region(3 << 30), Some((4096, 3 << 30)));
    }

    #[cfg(target_arch = "x86_64")]
    #[test]
    fn monitor_region_amd64_above_hole() {
        // 4 GiB of RAM skips the 3-4 GiB device hole, so the top is 5 GiB.
        assert_eq!(damon_monitor_region(4 << 30), Some((4096, 5 << 30)));
        assert_eq!(
            damon_monitor_region((3 << 30) + 1),
            Some((4096, (4 << 30) + 1))
        );
    }

    #[cfg(target_arch = "aarch64")]
    #[test]
    fn monitor_region_aarch64() {
        assert_eq!(
            damon_monitor_region(2 << 30),
            Some((0x4000_0000, 0xC000_0000))
        );
        // 4 GiB spills past the 64 MiB hole at 3.9375 GiB.
        assert_eq!(
            damon_monitor_region(4 << 30),
            Some((0x4000_0000, 0x1_4400_0000))
        );
    }

    #[test]
    fn monitor_region_rejects_zero_ram() {
        assert_eq!(damon_monitor_region(0), None);
    }

    #[cfg(target_arch = "x86_64")]
    #[test]
    fn monitor_region_rejects_tiny_ram() {
        // x86_64 places RAM at 0, so a one-page (or smaller) guest has no
        // usable range (None). aarch64 starts RAM at 1 GiB, so 4 KiB is valid.
        assert_eq!(damon_monitor_region(4096), None);
    }

    #[test]
    fn fill_leaves_non_damon_params_untouched() {
        let input = params(&["page_reporting.page_reporting_order=6"]);
        assert_eq!(fill_damon_monitor_region(&input, 2 << 30), Ok(input));
    }

    #[test]
    fn fill_keeps_supplied_region_untouched() {
        // The supplied region is the ingress-validated pair; the shim never
        // re-parses or rejects it (CubeMaster/Cubelet own that parser).
        let input = params(&[
            "damon_reclaim.enabled=Y",
            "damon_reclaim.monitor_region_start=1048576",
            "damon_reclaim.monitor_region_end=2097152",
        ]);
        assert_eq!(fill_damon_monitor_region(&input, 2 << 30), Ok(input));
    }

    #[test]
    fn fill_derives_despite_key_prefix() {
        // A parameter whose key merely prefixes a bound (e.g.
        // `...monitor_region_ending`) is not a monitor region and must not
        // suppress the derivation.
        let input = params(&[
            "damon_reclaim.enabled=Y",
            "damon_reclaim.monitor_region_ending=1",
        ]);
        let (start, end) = damon_monitor_region(2 << 30).unwrap();
        let out = fill_damon_monitor_region(&input, 2 << 30).unwrap();
        assert_eq!(
            out,
            params(&[
                "damon_reclaim.enabled=Y",
                "damon_reclaim.monitor_region_ending=1",
                &format!("damon_reclaim.monitor_region_start={start}"),
                &format!("damon_reclaim.monitor_region_end={end}"),
            ])
        );
    }

    #[test]
    fn fill_derives_when_absent() {
        let input = params(&[
            "damon_reclaim.enabled=Y",
            "page_reporting.page_reporting_order=6",
        ]);
        let (start, end) = damon_monitor_region(2 << 30).unwrap();
        let out = fill_damon_monitor_region(&input, 2 << 30).unwrap();
        assert_eq!(
            out,
            params(&[
                "damon_reclaim.enabled=Y",
                "page_reporting.page_reporting_order=6",
                &format!("damon_reclaim.monitor_region_start={start}"),
                &format!("damon_reclaim.monitor_region_end={end}"),
            ])
        );
    }

    #[test]
    fn fill_fails_closed_without_ram() {
        let input = params(&["damon_reclaim.enabled=Y"]);
        assert!(fill_damon_monitor_region(&input, 0).is_err());
    }
}
