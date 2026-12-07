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

//! Zero-dependency JSON parser, serializer, `fio` result extractor, and baseline comparator.

use std::collections::BTreeMap;
use std::fmt::Write as _;
use std::fs;
use std::path::Path;

#[derive(Clone, Debug, PartialEq)]
pub enum JsonValue {
    Null,
    Bool(bool),
    Number(f64),
    Str(String),
    Array(Vec<JsonValue>),
    Object(BTreeMap<String, JsonValue>),
}

impl JsonValue {
    pub fn as_obj(&self) -> Option<&BTreeMap<String, JsonValue>> {
        match self {
            JsonValue::Object(m) => Some(m),
            _ => None,
        }
    }

    pub fn as_arr(&self) -> Option<&[JsonValue]> {
        match self {
            JsonValue::Array(a) => Some(a),
            _ => None,
        }
    }

    pub fn as_f64(&self) -> Option<f64> {
        match self {
            JsonValue::Number(n) => Some(*n),
            _ => None,
        }
    }

    #[allow(dead_code)]
    pub fn as_str(&self) -> Option<&str> {
        match self {
            JsonValue::Str(s) => Some(s),
            _ => None,
        }
    }

    pub fn get(&self, key: &str) -> Option<&JsonValue> {
        self.as_obj()?.get(key)
    }

    pub fn to_pretty_string(&self) -> String {
        let mut out = String::new();
        self.write_fmt(&mut out, 0);
        out.push('\n');
        out
    }

    fn write_fmt(&self, out: &mut String, indent: usize) {
        let pad = "  ".repeat(indent);
        let inner_pad = "  ".repeat(indent + 1);
        match self {
            JsonValue::Null => out.push_str("null"),
            JsonValue::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
            JsonValue::Number(n) => {
                if n.is_finite() {
                    if (n.fract()).abs() < 1e-9 && n.abs() < 1e15 {
                        let _ = write!(out, "{:.0}", n);
                    } else {
                        let _ = write!(out, "{:.4}", n);
                    }
                } else {
                    out.push_str("null");
                }
            }
            JsonValue::Str(s) => write_escaped_str(out, s),
            JsonValue::Array(items) => {
                if items.is_empty() {
                    out.push_str("[]");
                    return;
                }
                out.push_str("[\n");
                for (i, item) in items.iter().enumerate() {
                    out.push_str(&inner_pad);
                    item.write_fmt(out, indent + 1);
                    if i + 1 < items.len() {
                        out.push(',');
                    }
                    out.push('\n');
                }
                out.push_str(&pad);
                out.push(']');
            }
            JsonValue::Object(map) => {
                if map.is_empty() {
                    out.push_str("{}");
                    return;
                }
                out.push_str("{\n");
                let len = map.len();
                for (i, (k, v)) in map.iter().enumerate() {
                    out.push_str(&inner_pad);
                    write_escaped_str(out, k);
                    out.push_str(": ");
                    v.write_fmt(out, indent + 1);
                    if i + 1 < len {
                        out.push(',');
                    }
                    out.push('\n');
                }
                out.push_str(&pad);
                out.push('}');
            }
        }
    }
}

fn write_escaped_str(out: &mut String, s: &str) {
    out.push('"');
    for ch in s.chars() {
        match ch {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            c if (c as u32) < 0x20 => {
                let _ = write!(out, "\\u{:04x}", c as u32);
            }
            c => out.push(c),
        }
    }
    out.push('"');
}

pub fn parse_json(input: &str) -> Result<JsonValue, String> {
    let mut p = Parser {
        bytes: input.as_bytes(),
        pos: 0,
    };
    p.skip_ws();
    let val = p.parse_value()?;
    p.skip_ws();
    Ok(val)
}

struct Parser<'a> {
    bytes: &'a [u8],
    pos: usize,
}

impl<'a> Parser<'a> {
    fn skip_ws(&mut self) {
        while self.pos < self.bytes.len() {
            match self.bytes[self.pos] {
                b' ' | b'\t' | b'\r' | b'\n' => self.pos += 1,
                _ => break,
            }
        }
    }

    fn peek(&self) -> Option<u8> {
        self.bytes.get(self.pos).copied()
    }

    fn parse_value(&mut self) -> Result<JsonValue, String> {
        self.skip_ws();
        match self.peek() {
            Some(b'{') => self.parse_object(),
            Some(b'[') => self.parse_array(),
            Some(b'"') => self.parse_string().map(JsonValue::Str),
            Some(b't') => self.expect_lit(b"true", JsonValue::Bool(true)),
            Some(b'f') => self.expect_lit(b"false", JsonValue::Bool(false)),
            Some(b'n') => self.expect_lit(b"null", JsonValue::Null),
            Some(c) if c == b'-' || c.is_ascii_digit() => self.parse_number(),
            other => Err(format!(
                "unexpected byte {:?} at offset {}",
                other, self.pos
            )),
        }
    }

    fn expect_lit(&mut self, lit: &[u8], val: JsonValue) -> Result<JsonValue, String> {
        if self.bytes.get(self.pos..self.pos + lit.len()) == Some(lit) {
            self.pos += lit.len();
            Ok(val)
        } else {
            Err(format!("invalid literal at offset {}", self.pos))
        }
    }

    fn parse_string(&mut self) -> Result<String, String> {
        if self.peek() != Some(b'"') {
            return Err(format!("expected '\"' at offset {}", self.pos));
        }
        self.pos += 1;
        let mut out = String::new();
        while self.pos < self.bytes.len() {
            let b = self.bytes[self.pos];
            self.pos += 1;
            match b {
                b'"' => return Ok(out),
                b'\\' => {
                    if self.pos >= self.bytes.len() {
                        return Err("unterminated escape".into());
                    }
                    let esc = self.bytes[self.pos];
                    self.pos += 1;
                    match esc {
                        b'"' => out.push('"'),
                        b'\\' => out.push('\\'),
                        b'/' => out.push('/'),
                        b'b' => out.push('\u{0008}'),
                        b'f' => out.push('\u{000c}'),
                        b'n' => out.push('\n'),
                        b'r' => out.push('\r'),
                        b't' => out.push('\t'),
                        b'u' => {
                            if self.pos + 4 > self.bytes.len() {
                                return Err("short \\u escape".into());
                            }
                            let hex = std::str::from_utf8(&self.bytes[self.pos..self.pos + 4])
                                .map_err(|e| e.to_string())?;
                            let code = u32::from_str_radix(hex, 16).map_err(|e| e.to_string())?;
                            self.pos += 4;
                            if let Some(ch) = char::from_u32(code) {
                                out.push(ch);
                            }
                        }
                        other => out.push(other as char),
                    }
                }
                _ => {
                    // Preserve UTF-8 multi-byte sequences properly
                    self.pos -= 1;
                    let rest = std::str::from_utf8(&self.bytes[self.pos..])
                        .map_err(|e| format!("utf8 error at {}: {e}", self.pos))?;
                    let ch = rest.chars().next().unwrap();
                    out.push(ch);
                    self.pos += ch.len_utf8();
                }
            }
        }
        Err("unterminated string".into())
    }

    fn parse_number(&mut self) -> Result<JsonValue, String> {
        let start = self.pos;
        while self.pos < self.bytes.len() {
            match self.bytes[self.pos] {
                b'0'..=b'9' | b'-' | b'+' | b'.' | b'e' | b'E' => self.pos += 1,
                _ => break,
            }
        }
        let s = std::str::from_utf8(&self.bytes[start..self.pos]).map_err(|e| e.to_string())?;
        let n: f64 = s
            .parse()
            .map_err(|e| format!("bad number '{s}' at {start}: {e}"))?;
        Ok(JsonValue::Number(n))
    }

    fn parse_array(&mut self) -> Result<JsonValue, String> {
        self.pos += 1; // '['
        let mut items = Vec::new();
        loop {
            self.skip_ws();
            if self.peek() == Some(b']') {
                self.pos += 1;
                return Ok(JsonValue::Array(items));
            }
            items.push(self.parse_value()?);
            self.skip_ws();
            match self.peek() {
                Some(b',') => self.pos += 1,
                Some(b']') => {
                    self.pos += 1;
                    return Ok(JsonValue::Array(items));
                }
                other => {
                    return Err(format!(
                        "expected ',' or ']' at {}, got {:?}",
                        self.pos, other
                    ))
                }
            }
        }
    }

    fn parse_object(&mut self) -> Result<JsonValue, String> {
        self.pos += 1; // '{'
        let mut map = BTreeMap::new();
        loop {
            self.skip_ws();
            if self.peek() == Some(b'}') {
                self.pos += 1;
                return Ok(JsonValue::Object(map));
            }
            let key = self.parse_string()?;
            self.skip_ws();
            if self.peek() != Some(b':') {
                return Err(format!("expected ':' after key '{key}' at {}", self.pos));
            }
            self.pos += 1;
            let val = self.parse_value()?;
            map.insert(key, val);
            self.skip_ws();
            match self.peek() {
                Some(b',') => self.pos += 1,
                Some(b'}') => {
                    self.pos += 1;
                    return Ok(JsonValue::Object(map));
                }
                other => {
                    return Err(format!(
                        "expected ',' or '}}' at {}, got {:?}",
                        self.pos, other
                    ))
                }
            }
        }
    }
}

#[derive(Clone, Debug)]
pub struct FioSummary {
    pub iops: f64,
    pub bw_mib_s: f64,
    pub mean_us: f64,
    pub p50_us: f64,
    pub p99_us: f64,
    pub p999_us: f64,
    pub jobs_total: usize,
    pub jobs_active: usize,
    pub min_job_iops: f64,
    pub max_job_iops: f64,
}

pub fn parse_fio_file(path: &Path, dir_key: &str) -> Result<FioSummary, String> {
    let raw = fs::read_to_string(path).map_err(|e| format!("read {}: {e}", path.display()))?;
    // fio sometimes prints warnings before the opening '{'
    let json_slice = match raw.find('{') {
        Some(idx) => &raw[idx..],
        None => return Err(format!("no JSON object found in {}", path.display())),
    };
    let root = parse_json(json_slice)?;
    let jobs = root
        .get("jobs")
        .and_then(|v| v.as_arr())
        .ok_or_else(|| format!("missing 'jobs' array in {}", path.display()))?;
    if jobs.is_empty() {
        return Err(format!("empty 'jobs' array in {}", path.display()));
    }

    let mut total_iops = 0.0;
    let mut total_bw_bytes = 0.0;
    let mut weighted_mean_us = 0.0;
    let mut max_p50_us = 0.0f64;
    let mut max_p99_us = 0.0f64;
    let mut max_p999_us = 0.0f64;
    let mut per_job_iops = Vec::with_capacity(jobs.len());

    for job in jobs {
        let Some(side) = job.get(dir_key) else {
            continue;
        };
        let iops = side.get("iops").and_then(|v| v.as_f64()).unwrap_or(0.0);
        let bw_bytes = side
            .get("bw_bytes")
            .and_then(|v| v.as_f64())
            .unwrap_or_else(|| side.get("bw").and_then(|v| v.as_f64()).unwrap_or(0.0) * 1024.0);

        let (mean_us, p50_us, p99_us, p999_us) = if let Some(clat_ns) = side.get("clat_ns") {
            extract_lat(clat_ns, 1e-3)
        } else if let Some(clat_us) = side.get("clat") {
            extract_lat(clat_us, 1.0)
        } else {
            (0.0, 0.0, 0.0, 0.0)
        };

        total_iops += iops;
        total_bw_bytes += bw_bytes;
        weighted_mean_us += mean_us * iops;
        max_p50_us = max_p50_us.max(p50_us);
        max_p99_us = max_p99_us.max(p99_us);
        max_p999_us = max_p999_us.max(p999_us);
        per_job_iops.push(iops);
    }

    let mean_us = if total_iops > 0.0 {
        weighted_mean_us / total_iops
    } else {
        0.0
    };
    let jobs_active = per_job_iops.iter().filter(|&&v| v >= 1.0).count();
    let min_job_iops = per_job_iops.iter().copied().fold(f64::INFINITY, f64::min);
    let max_job_iops = per_job_iops.iter().copied().fold(0.0f64, f64::max);

    Ok(FioSummary {
        iops: total_iops,
        bw_mib_s: total_bw_bytes / 1_048_576.0,
        mean_us,
        p50_us: max_p50_us,
        p99_us: max_p99_us,
        p999_us: max_p999_us,
        jobs_total: per_job_iops.len(),
        jobs_active,
        min_job_iops: if min_job_iops.is_finite() {
            min_job_iops
        } else {
            0.0
        },
        max_job_iops,
    })
}

fn extract_lat(clat: &JsonValue, scale_to_us: f64) -> (f64, f64, f64, f64) {
    let mean = clat.get("mean").and_then(|v| v.as_f64()).unwrap_or(0.0) * scale_to_us;
    let (mut p50, mut p99, mut p999) = (0.0, 0.0, 0.0);
    if let Some(pobj) = clat.get("percentile").and_then(|v| v.as_obj()) {
        for (k, v) in pobj {
            let Some(val) = v.as_f64() else { continue };
            if k.starts_with("50.") {
                p50 = val * scale_to_us;
            } else if k.starts_with("99.0") {
                p99 = val * scale_to_us;
            } else if k.starts_with("99.9") {
                p999 = val * scale_to_us;
            }
        }
    }
    (mean, p50, p99, p999)
}

#[derive(Clone, Debug)]
pub struct CaseOutcome {
    pub suite: String,
    pub name: String,
    pub passed: bool,
    pub skipped: bool,
    pub duration_ms: f64,
    pub detail: String,
}

#[derive(Clone, Debug)]
pub struct PerfRecord {
    pub metric_id: String,
    /// Higher is better when true (e.g. MiB/s, IOPS); lower is better when false (e.g. latency ms).
    pub higher_is_better: bool,
    pub primary_value: f64,
    pub unit: String,
    pub iops: Option<f64>,
    pub bw_mib_s: Option<f64>,
    pub mean_us: Option<f64>,
    pub p50_us: Option<f64>,
    pub p99_us: Option<f64>,
    pub p999_us: Option<f64>,
}

impl PerfRecord {
    pub fn to_json(&self) -> JsonValue {
        let mut m = BTreeMap::new();
        m.insert("metric_id".into(), JsonValue::Str(self.metric_id.clone()));
        m.insert(
            "higher_is_better".into(),
            JsonValue::Bool(self.higher_is_better),
        );
        m.insert("value".into(), JsonValue::Number(self.primary_value));
        m.insert("unit".into(), JsonValue::Str(self.unit.clone()));
        if let Some(v) = self.iops {
            m.insert("iops".into(), JsonValue::Number(v));
        }
        if let Some(v) = self.bw_mib_s {
            m.insert("bw_mib_s".into(), JsonValue::Number(v));
        }
        if let Some(v) = self.mean_us {
            m.insert("mean_us".into(), JsonValue::Number(v));
        }
        if let Some(v) = self.p50_us {
            m.insert("p50_us".into(), JsonValue::Number(v));
        }
        if let Some(v) = self.p99_us {
            m.insert("p99_us".into(), JsonValue::Number(v));
        }
        if let Some(v) = self.p999_us {
            m.insert("p999_us".into(), JsonValue::Number(v));
        }
        JsonValue::Object(m)
    }
}

pub fn save_perf_report(path: &Path, records: &[PerfRecord]) -> Result<(), String> {
    if let Some(parent) = path.parent() {
        let _ = fs::create_dir_all(parent);
    }
    let mut metrics = BTreeMap::new();
    for r in records {
        metrics.insert(r.metric_id.clone(), r.to_json());
    }
    let mut root = BTreeMap::new();
    root.insert("schema".into(), JsonValue::Str("cubestor-perf-v1".into()));
    root.insert("metrics".into(), JsonValue::Object(metrics));
    let text = JsonValue::Object(root).to_pretty_string();
    fs::write(path, text).map_err(|e| format!("write {}: {e}", path.display()))
}

#[derive(Clone, Debug)]
pub struct BaselineDiff {
    pub metric_id: String,
    pub baseline: f64,
    pub current: f64,
    pub unit: String,
    pub change_pct: f64,
    pub regressed: bool,
}

pub fn compare_perf_baseline(
    baseline_path: &Path,
    current: &[PerfRecord],
    max_regression_pct: f64,
) -> Result<Vec<BaselineDiff>, String> {
    let raw = fs::read_to_string(baseline_path)
        .map_err(|e| format!("read baseline {}: {e}", baseline_path.display()))?;
    let root = parse_json(&raw)?;
    let base_metrics = root
        .get("metrics")
        .and_then(|v| v.as_obj())
        .ok_or_else(|| "baseline JSON missing 'metrics' object".to_string())?;

    let mut diffs = Vec::new();
    for cur in current {
        let Some(bobj) = base_metrics.get(&cur.metric_id) else {
            continue;
        };
        let Some(bval) = bobj.get("value").and_then(|v| v.as_f64()) else {
            continue;
        };
        if bval.abs() < 1e-9 {
            continue;
        }
        let change_pct = ((cur.current_val() - bval) / bval) * 100.0;
        let regressed = if cur.higher_is_better {
            change_pct < -max_regression_pct
        } else {
            change_pct > max_regression_pct
        };
        diffs.push(BaselineDiff {
            metric_id: cur.metric_id.clone(),
            baseline: bval,
            current: cur.primary_value,
            unit: cur.unit.clone(),
            change_pct,
            regressed,
        });
    }
    Ok(diffs)
}

impl PerfRecord {
    fn current_val(&self) -> f64 {
        self.primary_value
    }
}

pub fn write_suite_summary_json(path: &Path, outcomes: &[CaseOutcome]) -> Result<(), String> {
    if let Some(parent) = path.parent() {
        let _ = fs::create_dir_all(parent);
    }
    let passed = outcomes.iter().filter(|o| o.passed && !o.skipped).count();
    let failed = outcomes.iter().filter(|o| !o.passed && !o.skipped).count();
    let skipped = outcomes.iter().filter(|o| o.skipped).count();

    let mut arr = Vec::with_capacity(outcomes.len());
    for o in outcomes {
        let mut m = BTreeMap::new();
        m.insert("suite".into(), JsonValue::Str(o.suite.clone()));
        m.insert("name".into(), JsonValue::Str(o.name.clone()));
        m.insert(
            "status".into(),
            JsonValue::Str(
                if o.skipped {
                    "SKIP"
                } else if o.passed {
                    "PASS"
                } else {
                    "FAIL"
                }
                .into(),
            ),
        );
        m.insert("duration_ms".into(), JsonValue::Number(o.duration_ms));
        m.insert("detail".into(), JsonValue::Str(o.detail.clone()));
        arr.push(JsonValue::Object(m));
    }

    let mut root = BTreeMap::new();
    root.insert("passed".into(), JsonValue::Number(passed as f64));
    root.insert("failed".into(), JsonValue::Number(failed as f64));
    root.insert("skipped".into(), JsonValue::Number(skipped as f64));
    root.insert("cases".into(), JsonValue::Array(arr));
    fs::write(path, JsonValue::Object(root).to_pretty_string())
        .map_err(|e| format!("write {}: {e}", path.display()))
}
