// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//! Cold-boot guest kernel command line helpers for `cube.vm.kernel.cmdline.append`.

use arch::{arch_memory_regions, RegionType};

const DAMON_PREFIX: &str = "damon_reclaim.";
const START_KEY: &str = "damon_reclaim.monitor_region_start";
const END_KEY: &str = "damon_reclaim.monitor_region_end";

/// Non-zero start address used when guest RAM begins at 0 (skips page 0).
const FIRST_PAGE: u64 = 4096;

/// Returns the guest physical `[start, end)` range spanning all boot RAM regions
/// (including any MMIO hole between them), or `None` if no usable range exists.
pub(crate) fn damon_monitor_region(mem_bytes: u64) -> Option<(u64, u64)> {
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

/// Derives and appends `damon_reclaim.monitor_region_start/end` from `mem_bytes`
/// when `params` enables `damon_reclaim.*` without explicit bounds.
///
/// Leaves non-DAMON params and explicit pairs untouched; rejects single-sided
/// bounds and un-derivable layouts.
pub fn fill_damon_monitor_region(params: &[String], mem_bytes: u64) -> Result<Vec<String>, String> {
    let has_damon = params
        .iter()
        .any(|raw| raw.trim().starts_with(DAMON_PREFIX));
    if !has_damon {
        return Ok(params.to_vec());
    }

    // Match exact keys so prefix-similar params do not suppress derivation.
    let mut has_start = false;
    let mut has_end = false;
    for raw in params {
        let p = raw.trim();
        let key = p.split_once('=').map_or(p, |(k, _)| k);
        if key == START_KEY {
            has_start = true;
        } else if key == END_KEY {
            has_end = true;
        }
    }
    if has_start && has_end {
        return Ok(params.to_vec());
    }
    if has_start != has_end {
        return Err(format!(
            "{START_KEY} and {END_KEY} must be set together (got start={has_start}, end={has_end})"
        ));
    }

    let (derived_start, derived_end) = damon_monitor_region(mem_bytes).ok_or_else(|| {
        format!(
            "cannot derive a damon_reclaim monitor region for {mem_bytes} bytes of guest RAM; \
             set both damon_reclaim.monitor_region_start and damon_reclaim.monitor_region_end explicitly"
        )
    })?;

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
        // On x86_64, RAM <= 1 page leaves no usable range after FIRST_PAGE.
        assert_eq!(damon_monitor_region(4096), None);
    }

    #[test]
    fn fill_leaves_non_damon_params_untouched() {
        let input = params(&["page_reporting.page_reporting_order=6"]);
        assert_eq!(fill_damon_monitor_region(&input, 2 << 30), Ok(input));
    }

    #[test]
    fn fill_keeps_supplied_region_untouched() {
        let input = params(&[
            "damon_reclaim.enabled=Y",
            "damon_reclaim.monitor_region_start=1048576",
            "damon_reclaim.monitor_region_end=2097152",
        ]);
        assert_eq!(fill_damon_monitor_region(&input, 2 << 30), Ok(input));
    }

    #[test]
    fn fill_derives_despite_key_prefix() {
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
    fn fill_rejects_start_without_end() {
        let input = params(&[
            "damon_reclaim.enabled=Y",
            "damon_reclaim.monitor_region_start=1048576",
        ]);
        let err = fill_damon_monitor_region(&input, 2 << 30).unwrap_err();
        assert!(err.contains("must be set together"), "{err}");
    }

    #[test]
    fn fill_rejects_end_without_start() {
        let input = params(&[
            "damon_reclaim.enabled=Y",
            "damon_reclaim.monitor_region_end=2097152",
        ]);
        let err = fill_damon_monitor_region(&input, 2 << 30).unwrap_err();
        assert!(err.contains("must be set together"), "{err}");
    }

    #[test]
    fn fill_fails_closed_without_ram() {
        let input = params(&["damon_reclaim.enabled=Y"]);
        assert!(fill_damon_monitor_region(&input, 0).is_err());
    }
}
