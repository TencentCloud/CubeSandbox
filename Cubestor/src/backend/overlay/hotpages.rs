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

//! On-disk flat hotpage entry table (`HotpageEntry`) and range parsers.
//!
//! The V1 `hotpages` header region holds a flat array of 8-byte `HotpageEntry`
//! records with zero padding at the tail. Reading stops at the first entry
//! whose `block_count == 0` (so an all-zero region is a valid empty table).

use std::collections::BTreeSet;

use crate::core::{Error, Result};

/// Size of one on-disk `HotpageEntry` in bytes.
pub const CUBESTOR_HOTPAGE_ENTRY_SIZE: usize = 8;

/// Do not copy preloaded pages into the local overlay image; read from shared
/// only to warm the shared storage cache / host page cache.
pub const CUBESTOR_HOTPAGE_F_NO_LOCAL_WRITE: u8 = 0x01;

/// Known per-entry flags mask. Unknown bits are ignored for forward compat.
pub const CUBESTOR_KNOWN_HOTPAGE_FLAGS: u8 = CUBESTOR_HOTPAGE_F_NO_LOCAL_WRITE;

/// One contiguous range of hot logical blocks (8 bytes on disk).
///
/// Entries are stably sorted by `tier` ascending at write time while preserving
/// access order within each tier, allowing linear scan and O(1) `max_tier`
/// cutoff during preload.
#[derive(Copy, Clone, Debug, Default, PartialEq, Eq)]
pub struct HotpageEntry {
    /// 0-based logical block index (`u32` covers up to 16 TiB at 4 KiB blocks).
    pub start_block: u32,
    /// Number of contiguous blocks (`1..=65535`; `0` marks end of table).
    pub block_count: u16,
    /// Preload tier (`0` = highest priority / critical wake & handshake pages).
    pub tier: u8,
    /// Per-entry policy flags (`0` = default copy-up to local overlay).
    pub flags: u8,
}

impl HotpageEntry {
    #[inline]
    pub const fn new(start_block: u32, block_count: u16, tier: u8, flags: u8) -> Self {
        Self {
            start_block,
            block_count,
            tier,
            flags,
        }
    }

    #[inline]
    pub const fn no_local_write(self) -> bool {
        (self.flags & CUBESTOR_HOTPAGE_F_NO_LOCAL_WRITE) != 0
    }

    #[inline]
    pub const fn end_block(self) -> u64 {
        (self.start_block as u64) + (self.block_count as u64)
    }

    #[inline]
    pub fn encode(self, dst: &mut [u8]) {
        debug_assert!(dst.len() >= CUBESTOR_HOTPAGE_ENTRY_SIZE);
        dst[0..4].copy_from_slice(&self.start_block.to_ne_bytes());
        dst[4..6].copy_from_slice(&self.block_count.to_ne_bytes());
        dst[6] = self.tier;
        dst[7] = self.flags;
    }

    #[inline]
    pub fn decode(src: &[u8]) -> Self {
        debug_assert!(src.len() >= CUBESTOR_HOTPAGE_ENTRY_SIZE);
        let start_block = u32::from_ne_bytes([src[0], src[1], src[2], src[3]]);
        let block_count = u16::from_ne_bytes([src[4], src[5]]);
        let tier = src[6];
        let flags = src[7];
        Self {
            start_block,
            block_count,
            tier,
            flags,
        }
    }
}

/// Encode `entries` into a zero-padded byte buffer of length `region_bytes`.
pub fn encode_hotpages(entries: &[HotpageEntry], region_bytes: usize) -> Result<Vec<u8>> {
    let max_entries = region_bytes / CUBESTOR_HOTPAGE_ENTRY_SIZE;
    if entries.len() > max_entries {
        return Err(Error::einval(format!(
            "hotpages table has {} entries, exceeding reserved capacity of {} entries ({} bytes)",
            entries.len(),
            max_entries,
            region_bytes
        )));
    }
    let mut buf = vec![0u8; region_bytes];
    for (i, entry) in entries.iter().enumerate() {
        if entry.block_count == 0 {
            return Err(Error::einval("hotpage entry block_count must be > 0"));
        }
        let off = i * CUBESTOR_HOTPAGE_ENTRY_SIZE;
        entry.encode(&mut buf[off..off + CUBESTOR_HOTPAGE_ENTRY_SIZE]);
    }
    Ok(buf)
}

/// Decode flat `HotpageEntry` records from `raw`, stopping at the first entry
/// with `block_count == 0`. Entries exceeding `virtual_blocks` are clamped or
/// skipped fail-open so corrupt hints never block volume open.
pub fn decode_hotpages(raw: &[u8], virtual_blocks: u64) -> Vec<HotpageEntry> {
    let mut out = Vec::new();
    for chunk in raw.chunks_exact(CUBESTOR_HOTPAGE_ENTRY_SIZE) {
        let entry = HotpageEntry::decode(chunk);
        if entry.block_count == 0 {
            break;
        }
        let start = u64::from(entry.start_block);
        if start >= virtual_blocks {
            continue;
        }
        let max_len = (virtual_blocks - start).min(u64::from(u16::MAX)) as u16;
        let count = entry.block_count.min(max_len);
        if count > 0 {
            out.push(HotpageEntry {
                start_block: entry.start_block,
                block_count: count,
                tier: entry.tier,
                flags: entry.flags,
            });
        }
    }
    out
}

/// Summary of normalizing a user-provided hotpages list.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct NormalizedHotpages {
    pub entries: Vec<HotpageEntry>,
    pub total_blocks: u64,
    pub dropped_oob: usize,
    pub truncated: usize,
}

/// Normalize input ranges:
/// 1. Filter zero-length / out-of-bounds spans (and spans above `u32::MAX`).
/// 2. Split contiguous spans exceeding `u16::MAX` blocks.
/// 3. Coalesce immediately adjacent/overlapping spans that share `(tier, flags)`
///    while preserving access order within each tier.
/// 4. Stably sort by `tier` ascending so runtime preload scans `0..N` linearly.
/// 5. Truncate to `max_entries` if the table exceeds reserved `hotpages_size`.
pub fn normalize_hotpages(
    raw_spans: &[(u64, u64, u8, u8)],
    virtual_blocks: u64,
    max_entries: usize,
) -> NormalizedHotpages {
    let mut dropped_oob = 0usize;
    let mut coalesced: Vec<(u64, u64, u8, u8)> = Vec::new();
    let max_u32_end = u64::from(u32::MAX) + 1;
    let cap_blocks = virtual_blocks.min(max_u32_end);

    for &(start, count, tier, flags) in raw_spans {
        if count == 0 || start >= cap_blocks {
            dropped_oob += 1;
            continue;
        }
        let clamped_end = start.saturating_add(count).min(cap_blocks);
        let clamped_count = clamped_end - start;
        if clamped_count < count {
            dropped_oob += 1;
        }
        if clamped_count == 0 {
            continue;
        }
        if let Some(last) = coalesced.last_mut() {
            if last.2 == tier && last.3 == flags {
                let last_end = last.0 + last.1;
                if start >= last.0 && start <= last_end {
                    let new_end = last_end.max(clamped_end);
                    last.1 = new_end - last.0;
                    continue;
                }
            }
        }
        coalesced.push((start, clamped_count, tier, flags));
    }

    // Stably sort by tier ascending so tier 0 comes first and relative access
    // order within each tier is preserved.
    coalesced.sort_by_key(|&(_, _, tier, _)| tier);

    // Split spans > u16::MAX into u16-sized HotpageEntry records and coalesce
    // adjacent entries produced after tier grouping.
    let mut entries: Vec<HotpageEntry> = Vec::with_capacity(coalesced.len());
    for (mut pos, mut rem, tier, flags) in coalesced {
        while rem > 0 {
            if let Some(last) = entries.last_mut() {
                if last.tier == tier && last.flags == flags {
                    let last_end = last.end_block();
                    if pos >= u64::from(last.start_block) && pos <= last_end {
                        let span_end = pos + rem;
                        if span_end <= last_end {
                            break;
                        }
                        let extra = span_end - last_end;
                        let room = u64::from(u16::MAX - last.block_count);
                        if room > 0 {
                            let add = extra.min(room) as u16;
                            last.block_count += add;
                            pos = last_end + u64::from(add);
                            rem = span_end - pos;
                            continue;
                        }
                    }
                }
            }
            let take = rem.min(u64::from(u16::MAX)) as u16;
            entries.push(HotpageEntry {
                start_block: pos as u32,
                block_count: take,
                tier,
                flags,
            });
            pos += u64::from(take);
            rem -= u64::from(take);
        }
    }

    let mut truncated = 0usize;
    if entries.len() > max_entries {
        truncated = entries.len() - max_entries;
        entries.truncate(max_entries);
    }

    let total_blocks = count_distinct_blocks(&entries);
    NormalizedHotpages {
        entries,
        total_blocks,
        dropped_oob,
        truncated,
    }
}

/// Count distinct logical blocks covered by `entries` (accurate even when
/// entries overlap across tiers).
pub fn count_distinct_blocks(entries: &[HotpageEntry]) -> u64 {
    if entries.is_empty() {
        return 0;
    }
    let mut spans: Vec<(u64, u64)> = entries
        .iter()
        .filter(|e| e.block_count > 0)
        .map(|e| (u64::from(e.start_block), e.end_block()))
        .collect();
    if spans.is_empty() {
        return 0;
    }
    spans.sort_unstable();
    let mut total = 0u64;
    let mut cur_s = spans[0].0;
    let mut cur_e = spans[0].1;
    for (s, e) in spans.into_iter().skip(1) {
        if s <= cur_e {
            cur_e = cur_e.max(e);
        } else {
            total += cur_e - cur_s;
            cur_s = s;
            cur_e = e;
        }
    }
    total += cur_e - cur_s;
    total
}

/// Format entry flags for human-readable display.
pub fn format_hotpage_flags(flags: u8) -> String {
    let mut parts = Vec::new();
    if (flags & CUBESTOR_HOTPAGE_F_NO_LOCAL_WRITE) != 0 {
        parts.push("no-local-write".to_string());
    }
    let unknown = flags & !CUBESTOR_KNOWN_HOTPAGE_FLAGS;
    if unknown != 0 {
        parts.push(format!("0x{unknown:x}"));
    }
    if parts.is_empty() {
        "0".to_string()
    } else {
        parts.join(",")
    }
}

/// Parse an entry flags token (`0`, `no-local-write`, comma-separated names, or hex `0x...`).
pub fn parse_hotpage_flags(raw: &str) -> Result<u8> {
    let s = raw.trim();
    if s.is_empty() || s == "0" || s.eq_ignore_ascii_case("none") {
        return Ok(0);
    }
    let mut mask = 0u8;
    for tok in s.split(',') {
        let tok = tok.trim();
        if tok.is_empty() || tok == "0" {
            continue;
        }
        if tok.eq_ignore_ascii_case("no-local-write") || tok.eq_ignore_ascii_case("no_local_write")
        {
            mask |= CUBESTOR_HOTPAGE_F_NO_LOCAL_WRITE;
        } else if let Some(hex) = tok.strip_prefix("0x").or_else(|| tok.strip_prefix("0X")) {
            let v = u8::from_str_radix(hex, 16)
                .map_err(|_| Error::einval(format!("invalid hotpage flags '{raw}'")))?;
            mask |= v;
        } else if let Ok(v) = tok.parse::<u8>() {
            mask |= v;
        } else {
            return Err(Error::einval(format!("unknown hotpage flag '{tok}'")));
        }
    }
    Ok(mask)
}

fn parse_size_or_u64(raw: &str) -> Result<u64> {
    let s = raw.trim();
    if s.is_empty() {
        return Err(Error::einval("empty numeric value"));
    }
    if let Some(hex) = s.strip_prefix("0x").or_else(|| s.strip_prefix("0X")) {
        return u64::from_str_radix(hex, 16)
            .map_err(|_| Error::einval(format!("invalid hex number '{raw}'")));
    }
    let bytes = s.as_bytes();
    let last = *bytes.last().unwrap();
    let (num_str, mult): (&str, u64) = match last {
        b'K' | b'k' => (&s[..s.len() - 1], 1024),
        b'M' | b'm' => (&s[..s.len() - 1], 1024 * 1024),
        b'G' | b'g' => (&s[..s.len() - 1], 1024 * 1024 * 1024),
        b'T' | b't' => (&s[..s.len() - 1], 1024 * 1024 * 1024 * 1024),
        _ => (s, 1),
    };
    let n: u64 = num_str
        .parse()
        .map_err(|_| Error::einval(format!("invalid size '{raw}'")))?;
    n.checked_mul(mult)
        .ok_or_else(|| Error::einval(format!("size overflow '{raw}'")))
}

/// Parse hotpage spans from plain text or JSON into `(start_block, block_count, tier, flags)`.
///
/// Supported formats:
/// - Plain text (one range per line, `#` comments and blank lines skipped):
///   `start len [tier] [flags]`
///   When `unit_blocks == false` (default), `start` and `len` are byte offsets/lengths
///   (optional K/M/G/T suffix) expanded outward to cover aligned `block_size` blocks.
///   When `unit_blocks == true`, `start` and `len` are block indices/counts.
/// - JSON (auto-detected when first non-whitespace byte is `{` or `[`):
///   - `{"extents": [[offset_bytes, len_bytes], ...]}` (compatible with VMM hot-pages.json)
///   - `[[offset_bytes, len_bytes], ...]`
pub fn parse_hotpages_input(
    text: &str,
    block_size: u32,
    unit_blocks: bool,
) -> Result<Vec<(u64, u64, u8, u8)>> {
    let blk = u64::from(block_size);
    if blk == 0 {
        return Err(Error::einval("block_size must be > 0"));
    }
    let trimmed = text.trim();
    if trimmed.is_empty() {
        return Ok(Vec::new());
    }
    if trimmed.starts_with('{') || trimmed.starts_with('[') {
        return parse_hotpages_json(trimmed, blk, unit_blocks);
    }
    let mut out = Vec::new();
    for (lineno, line) in text.lines().enumerate() {
        let line = line.split('#').next().unwrap_or("").trim();
        if line.is_empty() {
            continue;
        }
        let tokens: Vec<&str> = line.split_whitespace().collect();
        if tokens.len() < 2 || tokens.len() > 4 {
            return Err(Error::einval(format!(
                "hotpages line {}: expected 'start len [tier] [flags]', got '{}'",
                lineno + 1,
                line
            )));
        }
        let start_raw = parse_size_or_u64(tokens[0])?;
        let len_raw = parse_size_or_u64(tokens[1])?;
        if len_raw == 0 {
            continue;
        }
        let tier: u8 = if tokens.len() >= 3 {
            tokens[2].parse().map_err(|_| {
                Error::einval(format!(
                    "hotpages line {}: invalid tier '{}'",
                    lineno + 1,
                    tokens[2]
                ))
            })?
        } else {
            0
        };
        let flags: u8 = if tokens.len() >= 4 {
            parse_hotpage_flags(tokens[3])?
        } else {
            0
        };
        let (sb, cnt) = if unit_blocks {
            (start_raw, len_raw)
        } else {
            let end_byte = start_raw.checked_add(len_raw).ok_or_else(|| {
                Error::einval(format!("hotpages line {}: range overflow", lineno + 1))
            })?;
            let sb = start_raw / blk;
            let eb = end_byte.div_ceil(blk);
            (sb, eb.saturating_sub(sb))
        };
        if cnt > 0 {
            out.push((sb, cnt, tier, flags));
        }
    }
    Ok(out)
}

/// Minimal dependency-free JSON parser for `{"extents": [[off, len], ...]}` or
/// `[[off, len], ...]`. Supports optional 3rd (`tier`) and 4th (`flags`)
/// integer elements per tuple.
fn parse_hotpages_json(text: &str, blk: u64, unit_blocks: bool) -> Result<Vec<(u64, u64, u8, u8)>> {
    let bytes = text.as_bytes();
    // Locate the outer array: either root `[` or `"extents"` key's `[`.
    let arr_start = if bytes[0] == b'[' {
        0
    } else {
        let key_pos = text
            .find("\"extents\"")
            .ok_or_else(|| Error::einval("hotpages JSON must contain an \"extents\" array"))?;
        let rest = &text[key_pos + "\"extents\"".len()..];
        let colon = rest
            .find(':')
            .ok_or_else(|| Error::einval("malformed hotpages JSON after \"extents\""))?;
        let after_colon = &rest[colon + 1..];
        let open = after_colon
            .find('[')
            .ok_or_else(|| Error::einval("hotpages \"extents\" value must be a JSON array"))?;
        key_pos + "\"extents\"".len() + colon + 1 + open
    };

    let mut i = arr_start + 1;
    let mut out = Vec::new();
    while i < bytes.len() {
        while i < bytes.len() && (bytes[i].is_ascii_whitespace() || bytes[i] == b',') {
            i += 1;
        }
        if i >= bytes.len() {
            return Err(Error::einval("unterminated hotpages JSON array"));
        }
        if bytes[i] == b']' {
            break;
        }
        if bytes[i] != b'[' {
            return Err(Error::einval(
                "hotpages JSON extents must be arrays of [start, len] (optionally [start, len, tier, flags])",
            ));
        }
        let close = text[i + 1..]
            .find(']')
            .ok_or_else(|| Error::einval("unterminated extent tuple in hotpages JSON"))?;
        let inner = &text[i + 1..i + 1 + close];
        let parts: Vec<&str> = inner
            .split(',')
            .map(|p| p.trim())
            .filter(|p| !p.is_empty())
            .collect();
        if parts.len() < 2 || parts.len() > 4 {
            return Err(Error::einval(format!(
                "invalid hotpages JSON extent '[{inner}]': expected 2..=4 numbers"
            )));
        }
        let start_raw: u64 = parts[0]
            .parse()
            .map_err(|_| Error::einval(format!("invalid start '{}' in JSON", parts[0])))?;
        let len_raw: u64 = parts[1]
            .parse()
            .map_err(|_| Error::einval(format!("invalid len '{}' in JSON", parts[1])))?;
        let tier: u8 = if parts.len() >= 3 {
            parts[2]
                .parse()
                .map_err(|_| Error::einval(format!("invalid tier '{}' in JSON", parts[2])))?
        } else {
            0
        };
        let flags: u8 = if parts.len() >= 4 {
            parts[3]
                .parse()
                .map_err(|_| Error::einval(format!("invalid flags '{}' in JSON", parts[3])))?
        } else {
            0
        };
        if len_raw > 0 {
            let (sb, cnt) = if unit_blocks {
                (start_raw, len_raw)
            } else {
                let end_byte = start_raw
                    .checked_add(len_raw)
                    .ok_or_else(|| Error::einval("hotpages JSON extent overflow"))?;
                let sb = start_raw / blk;
                let eb = end_byte.div_ceil(blk);
                (sb, eb.saturating_sub(sb))
            };
            if cnt > 0 {
                out.push((sb, cnt, tier, flags));
            }
        }
        i = i + 1 + close + 1;
    }
    Ok(out)
}

/// Collect the distinct tiers present in `entries` in ascending order.
pub fn distinct_tiers(entries: &[HotpageEntry]) -> Vec<u8> {
    let set: BTreeSet<u8> = entries.iter().map(|e| e.tier).collect();
    set.into_iter().collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn encode_decode_roundtrip_and_zero_termination() {
        let entries = vec![
            HotpageEntry::new(0, 16, 0, 0),
            HotpageEntry::new(100, 32, 0, CUBESTOR_HOTPAGE_F_NO_LOCAL_WRITE),
            HotpageEntry::new(500, 8, 1, 0),
        ];
        let raw = encode_hotpages(&entries, 4096).unwrap();
        assert_eq!(raw.len(), 4096);
        // Tail after 3 entries must be zero-filled.
        assert!(raw[24..].iter().all(|&b| b == 0));
        let decoded = decode_hotpages(&raw, 10_000);
        assert_eq!(decoded, entries);

        // All-zero region decodes to empty table.
        let empty = decode_hotpages(&vec![0u8; 4096], 10_000);
        assert!(empty.is_empty());
    }

    #[test]
    fn normalize_preserves_access_order_within_tier_and_sorts_by_tier() {
        let spans = vec![
            (500, 10, 1, 0), // tier 1
            (100, 5, 0, 0),  // tier 0 (first)
            (105, 5, 0, 0),  // adjacent to 100..105 -> coalesces to 100..110
            (20, 4, 0, 0),   // tier 0 (second, lower offset but accessed after 100)
            (508, 10, 1, 0), // overlaps 500..510 -> coalesces to 500..518
        ];
        let norm = normalize_hotpages(&spans, 10_000, 1024);
        assert_eq!(norm.dropped_oob, 0);
        assert_eq!(norm.truncated, 0);
        assert_eq!(
            norm.entries,
            vec![
                HotpageEntry::new(100, 10, 0, 0),
                HotpageEntry::new(20, 4, 0, 0),
                HotpageEntry::new(500, 18, 1, 0),
            ]
        );
        assert_eq!(norm.total_blocks, 32);
    }

    #[test]
    fn normalize_splits_large_spans_and_clamps_oob() {
        let spans = vec![
            (0, 70_000, 0, 0),   // exceeds u16::MAX (65535) -> splits into 65535 + 4465
            (99_990, 100, 0, 0), // clamped to 10 blocks at virtual_blocks=100_000
            (200_000, 10, 0, 0), // completely OOB -> dropped
        ];
        let norm = normalize_hotpages(&spans, 100_000, 1024);
        assert_eq!(norm.dropped_oob, 2);
        assert_eq!(
            norm.entries,
            vec![
                HotpageEntry::new(0, u16::MAX, 0, 0),
                HotpageEntry::new(u16::MAX as u32, 4_465, 0, 0),
                HotpageEntry::new(99_990, 10, 0, 0),
            ]
        );
        assert_eq!(norm.total_blocks, 70_010);
    }

    #[test]
    fn parse_text_and_json_formats() {
        let txt = "\
            # critical handshake pages\n\
            0 16K 0\n\
            1M 8K 1 no-local-write\n\
        ";
        let spans = parse_hotpages_input(txt, 4096, false).unwrap();
        assert_eq!(
            spans,
            vec![(0, 4, 0, 0), (256, 2, 1, CUBESTOR_HOTPAGE_F_NO_LOCAL_WRITE),]
        );

        let json = r#"{"version":1,"extents":[[0,8192],[65536,16384,1,1]]}"#;
        let jspans = parse_hotpages_input(json, 4096, false).unwrap();
        assert_eq!(
            jspans,
            vec![(0, 2, 0, 0), (16, 4, 1, CUBESTOR_HOTPAGE_F_NO_LOCAL_WRITE),]
        );
    }
}
