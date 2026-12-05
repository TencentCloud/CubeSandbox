// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package kernelcmdline holds the shared allowlist and JSON-merge policy for
// the cube.vm.kernel.cmdline.append annotation.
package kernelcmdline

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// MaxBytes caps the user-supplied params only; internally generated video params
// are appended later and must still fit the guest cmdline buffer.
const MaxBytes = 1024

const (
	startPrefix = "damon_reclaim.monitor_region_start="
	endPrefix   = "damon_reclaim.monitor_region_end="
)

// AllowedPattern matches one complete allowlisted entry. Anchoring the whole
// entry (not just the prefix) rejects embedded whitespace that could inject tokens.
var AllowedPattern = regexp.MustCompile(
	`^(page_reporting|damon_reclaim)\.[A-Za-z0-9_.]+(=[A-Za-z0-9_,.:/-]*)?$`)

// Validate checks user-supplied guest kernel cmdline entries against the
// allowlist, size cap, and monitor_region pair rules, and returns normalized
// JSON ("" when empty). Duplicate keys keep the last value; Union deduplicates.
func Validate(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if len(raw) > MaxBytes {
		return "", fmt.Errorf("kernel cmdline append is %d bytes, exceeds the %d-byte limit",
			len(raw), MaxBytes)
	}
	var params []string
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		return "", fmt.Errorf("kernel cmdline append must be a JSON array of strings: %w", err)
	}
	out := make([]string, 0, len(params))
	var (
		startVal, endVal uint64
		hasStart, hasEnd bool
	)
	for _, p := range params {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !AllowedPattern.MatchString(p) {
			return "", fmt.Errorf("kernel cmdline param %q is not allowed", p)
		}
		// Validate the monitor region pair up front so a bad bound is reported as
		// a user-parameter error, not an internal failure during sandbox creation.
		switch {
		case p == strings.TrimSuffix(startPrefix, "="), p == strings.TrimSuffix(endPrefix, "="):
			return "", fmt.Errorf("%s requires a value", p)
		case strings.HasPrefix(p, startPrefix):
			v, err := parseMonitorRegionBound(p, startPrefix)
			if err != nil {
				return "", err
			}
			startVal, hasStart = v, true
		case strings.HasPrefix(p, endPrefix):
			v, err := parseMonitorRegionBound(p, endPrefix)
			if err != nil {
				return "", err
			}
			endVal, hasEnd = v, true
		}
		out = append(out, p)
	}

	if hasStart != hasEnd {
		return "", fmt.Errorf(
			"damon_reclaim.monitor_region_start and damon_reclaim.monitor_region_end "+
				"must both be set (got start=%t, end=%t)", hasStart, hasEnd)
	}
	if hasStart && (startVal == 0 || endVal == 0 || startVal >= endVal) {
		return "", fmt.Errorf(
			"damon_reclaim.monitor_region_start and damon_reclaim.monitor_region_end "+
				"must both be positive integers with start < end (got %d and %d)",
			startVal, endVal)
	}

	if len(out) == 0 {
		return "", nil
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Parses a decimal or 0x bound; leading-zero/octal/binary/underscore forms are
// rejected to match the guest kernel's kstrtoul(..., 0) semantics.
func parseMonitorRegionBound(param, prefix string) (uint64, error) {
	value := strings.TrimPrefix(param, prefix)
	var (
		v   uint64
		err error
	)
	switch {
	case strings.HasPrefix(value, "0x"), strings.HasPrefix(value, "0X"):
		v, err = strconv.ParseUint(value[2:], 16, 64)
	case len(value) > 1 && value[0] == '0':
		return 0, fmt.Errorf("%s must not use a leading-zero decimal (the guest kernel parses it as octal); use decimal or 0x", param)
	default:
		v, err = strconv.ParseUint(value, 10, 64)
	}
	if err != nil {
		return 0, fmt.Errorf("%s must be a non-negative decimal or 0x-prefixed integer", param)
	}
	return v, nil
}

// Union merges two JSON arrays by key before '=' (last value wins); malformed
// input is an error.
func Union(a, b string) (string, error) {
	var paramsA, paramsB []string
	if err := unmarshalParams(a, &paramsA); err != nil {
		return "", err
	}
	if err := unmarshalParams(b, &paramsB); err != nil {
		return "", err
	}

	paramKey := func(p string) string {
		if idx := strings.IndexByte(p, '='); idx >= 0 {
			return p[:idx]
		}
		return p
	}

	merged := make([]string, 0, len(paramsA)+len(paramsB))
	index := make(map[string]int, len(paramsA)+len(paramsB))
	for _, params := range [][]string{paramsA, paramsB} {
		for _, p := range params {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			k := paramKey(p)
			if i, ok := index[k]; ok {
				merged[i] = p
				continue
			}
			index[k] = len(merged)
			merged = append(merged, p)
		}
	}

	out, err := json.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("marshal kernel cmdline append: %w", err)
	}
	return string(out), nil
}

func unmarshalParams(raw string, out *[]string) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		return fmt.Errorf("kernel cmdline append must be a JSON array of strings: %w", err)
	}
	return nil
}
