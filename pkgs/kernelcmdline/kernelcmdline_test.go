// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package kernelcmdline

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	t.Run("allowlisted params pass", func(t *testing.T) {
		in := `["page_reporting.page_reporting_order=6","damon_reclaim.enabled=Y","damon_reclaim.monitor_region_start=4096","damon_reclaim.monitor_region_end=5368709120"]`
		out, err := Validate(in)
		if err != nil {
			t.Fatalf("Validate: %v", err)
		}
		assertJSONEq(t, in, out)
	})

	t.Run("normalizes whitespace and drops blanks", func(t *testing.T) {
		out, err := Validate(`[" damon_reclaim.enabled=Y ", " "]`)
		if err != nil {
			t.Fatalf("Validate: %v", err)
		}
		assertJSONEq(t, `["damon_reclaim.enabled=Y"]`, out)
	})

	t.Run("reject single-sided monitor region", func(t *testing.T) {
		_, err := Validate(`["damon_reclaim.monitor_region_start=4096"]`)
		if err == nil || !strings.Contains(err.Error(), "must both be set") {
			t.Fatalf("want paired-bound error, got %v", err)
		}
	})

	t.Run("reject inverted monitor region", func(t *testing.T) {
		_, err := Validate(
			`["damon_reclaim.monitor_region_start=8192","damon_reclaim.monitor_region_end=4096"]`)
		if err == nil || !strings.Contains(err.Error(), "start < end") {
			t.Fatalf("want inverted-bound error, got %v", err)
		}
	})

	t.Run("reject unparseable monitor region", func(t *testing.T) {
		_, err := Validate(
			`["damon_reclaim.monitor_region_start=abc","damon_reclaim.monitor_region_end=4096"]`)
		if err == nil || !strings.Contains(err.Error(), "must be a non-negative") {
			t.Fatalf("want parse error, got %v", err)
		}
	})

	t.Run("reject non-decimal non-hex bounds", func(t *testing.T) {
		for _, bound := range []string{"0b101", "0o17", "0x1_000", "010", "09", "00"} {
			raw := `["damon_reclaim.monitor_region_start=` + bound +
				`","damon_reclaim.monitor_region_end=5368709120"]`
			if _, err := Validate(raw); err == nil {
				t.Errorf("bound %q: expected rejection, got nil", bound)
			}
		}
	})

	t.Run("reject lone zero bound", func(t *testing.T) {
		for _, raw := range []string{
			`["damon_reclaim.monitor_region_start=0"]`,
			`["damon_reclaim.monitor_region_end=0"]`,
			`["damon_reclaim.monitor_region_start=0x0"]`,
		} {
			if _, err := Validate(raw); err == nil || !strings.Contains(err.Error(), "must both be set") {
				t.Fatalf("%s: want paired-bound error, got %v", raw, err)
			}
		}
	})

	t.Run("reject paired zero bound", func(t *testing.T) {
		_, err := Validate(
			`["damon_reclaim.monitor_region_start=0","damon_reclaim.monitor_region_end=5368709120"]`)
		if err == nil || !strings.Contains(err.Error(), "must both be positive") {
			t.Fatalf("want positive-bound error, got %v", err)
		}
	})

	t.Run("reject bare monitor region key", func(t *testing.T) {
		for _, raw := range []string{
			`["damon_reclaim.monitor_region_start"]`,
			`["damon_reclaim.monitor_region_end"]`,
		} {
			if _, err := Validate(raw); err == nil || !strings.Contains(err.Error(), "requires a value") {
				t.Fatalf("%s: want requires-a-value error, got %v", raw, err)
			}
		}
	})

	t.Run("accept hex bound", func(t *testing.T) {
		out, err := Validate(
			`["damon_reclaim.monitor_region_start=0x1000","damon_reclaim.monitor_region_end=0x1_4000_0000"]`)
		// 0x1_4000_0000 is underscore-separated and must be rejected.
		if err == nil {
			t.Fatalf("expected rejection of underscore-separated hex, got %q", out)
		}
		out, err = Validate(
			`["damon_reclaim.monitor_region_start=0x1000","damon_reclaim.monitor_region_end=0x140000000"]`)
		if err != nil {
			t.Fatalf("Validate: %v", err)
		}
		assertJSONEq(t,
			`["damon_reclaim.monitor_region_start=0x1000","damon_reclaim.monitor_region_end=0x140000000"]`,
			out)
	})

	t.Run("reject non-allowlisted module", func(t *testing.T) {
		if _, err := Validate(`["init=/bin/sh"]`); err == nil {
			t.Fatal("expected rejection")
		}
	})

	t.Run("reject embedded whitespace injection", func(t *testing.T) {
		_, err := Validate(`["damon_reclaim.enabled=Y init=/bin/sh"]`)
		if err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Fatalf("want not-allowed error, got %v", err)
		}
	})

	t.Run("reject control characters", func(t *testing.T) {
		if _, err := Validate("[\"damon_reclaim.enabled=Y\\ninit=/bin/sh\"]"); err == nil {
			t.Fatal("expected rejection")
		}
	})

	t.Run("reject shell metacharacters", func(t *testing.T) {
		_, err := Validate(`["damon_reclaim.enabled=Y|init=/bin/sh"]`)
		if err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Fatalf("want not-allowed error, got %v", err)
		}
	})

	t.Run("reject oversized payload", func(t *testing.T) {
		entries := make([]string, 0, 100)
		for i := 0; i < 100; i++ {
			entries = append(entries, "damon_reclaim.p"+strconv.Itoa(i)+"=1")
		}
		payload, err := json.Marshal(entries)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		_, err = Validate(string(payload))
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("want size error, got %v", err)
		}
	})

	t.Run("empty input", func(t *testing.T) {
		out, err := Validate("")
		if err != nil || out != "" {
			t.Fatalf("Validate(\"\"): got %q, %v", out, err)
		}
	})

	t.Run("duplicate keys preserved and last bound wins", func(t *testing.T) {
		// The last duplicate start wins, matching the guest kernel.
		in := `["damon_reclaim.monitor_region_start=0","damon_reclaim.monitor_region_start=4096","damon_reclaim.monitor_region_end=5368709120"]`
		out, err := Validate(in)
		if err != nil {
			t.Fatalf("Validate: %v", err)
		}
		assertJSONEq(t, in, out)
	})
}

func TestValidateGuestPCP(t *testing.T) {
	for _, raw := range []string{
		`["sysctl.vm.percpu_pagelist_high_fraction=0"]`,
		`["sysctl.vm.percpu_pagelist_high_fraction=8","sysctl.vm.percpu_pagelist_auto_tune=0"]`,
		`["sysctl.vm.percpu_pagelist_high_fraction=2147483647"]`,
		`["sysctl.vm.percpu_pagelist_high_max=0"]`,
		`["sysctl.vm.percpu_pagelist_auto_tune=1","sysctl.vm.percpu_pagelist_high_max=2147483647"]`,
		`["sysctl.vm.percpu_pagelist_high_fraction=128","sysctl.vm.percpu_pagelist_auto_tune=1","sysctl.vm.percpu_pagelist_high_max=256"]`,
	} {
		if got, err := Validate(raw); err != nil || got != raw {
			t.Errorf("Validate(%s) = %q, %v", raw, got, err)
		}
	}

	for _, params := range [][]string{
		{pcpFraction}, {pcpFraction + "="}, {pcpFraction + "=1"}, {pcpFraction + "=7"},
		{pcpFraction + "=2147483648"}, {pcpMax + "=2147483648"}, {pcpAuto + "=2"},
		{pcpMax + "=-1"}, {pcpAuto + "=+1"}, {pcpAuto + "=01"}, {pcpMax + "=00"},
		{pcpFraction + "=0x8"}, {pcpMax + "=1_0"}, {pcpMax + "=1.0"},
		{" " + pcpAuto + "=1"}, {pcpAuto + "=1 "}, {pcpMax + "=1 init=/bin/sh"},
		{"sysctl.vm/percpu_pagelist_high_max=1"}, {"sysctl/vm/percpu_pagelist_high_max=1"},
		{"sysctl.vm.percpu_pagelist_high=1"}, {"sysctl.vm.swappiness=1"},
		{pcpAuto + "=1", pcpAuto + "=1"}, {pcpMax + "=0", pcpMax + "=1"},
		{pcpFraction + "=8", pcpFraction + "=0"},
		{pcpAuto + "=0", pcpMax + "=0"}, {pcpMax + "=1", pcpAuto + "=0"},
	} {
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := Validate(string(raw)); err == nil || got != "" {
			t.Errorf("Validate(%s) = %q, %v, want rejection", raw, got, err)
		}
	}
}

func TestUnion(t *testing.T) {
	t.Run("empty existing keeps new", func(t *testing.T) {
		got, err := Union("", `["damon_reclaim.enabled=Y"]`)
		if err != nil {
			t.Fatalf("Union: %v", err)
		}
		assertJSONEq(t, `["damon_reclaim.enabled=Y"]`, got)
	})

	t.Run("union of video and damon", func(t *testing.T) {
		video := `["video=vfb:enable,720x1280M-32@60","vfb.videomemorysize=4423680"]`
		damon := `["damon_reclaim.enabled=Y","damon_reclaim.monitor_region_start=4096"]`
		got, err := Union(video, damon)
		if err != nil {
			t.Fatalf("Union: %v", err)
		}
		var params []string
		if err := json.Unmarshal([]byte(got), &params); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		want := []string{
			"video=vfb:enable,720x1280M-32@60",
			"vfb.videomemorysize=4423680",
			"damon_reclaim.enabled=Y",
			"damon_reclaim.monitor_region_start=4096",
		}
		if len(params) != len(want) {
			t.Fatalf("got %v, want %v", params, want)
		}
		seen := map[string]bool{}
		for _, p := range params {
			seen[p] = true
		}
		for _, w := range want {
			if !seen[w] {
				t.Errorf("missing %q in %v", w, params)
			}
		}
	})

	t.Run("duplicate key keeps later value", func(t *testing.T) {
		got, err := Union(`["damon_reclaim.enabled=Y"]`, `["damon_reclaim.enabled=N"]`)
		if err != nil {
			t.Fatalf("Union: %v", err)
		}
		assertJSONEq(t, `["damon_reclaim.enabled=N"]`, got)
	})

	t.Run("duplicate key inside first array keeps last value", func(t *testing.T) {
		got, err := Union(`["damon_reclaim.enabled=Y","damon_reclaim.enabled=N"]`, "")
		if err != nil {
			t.Fatalf("Union: %v", err)
		}
		assertJSONEq(t, `["damon_reclaim.enabled=N"]`, got)
	})

	t.Run("blank entries dropped", func(t *testing.T) {
		got, err := Union(`[" "]`, `["damon_reclaim.enabled=Y"]`)
		if err != nil {
			t.Fatalf("Union: %v", err)
		}
		assertJSONEq(t, `["damon_reclaim.enabled=Y"]`, got)
	})

	t.Run("malformed input is an error", func(t *testing.T) {
		if _, err := Union(`not-json`, `["damon_reclaim.enabled=Y"]`); err == nil {
			t.Fatal("expected error")
		}
	})
}

func assertJSONEq(t *testing.T, want, got string) {
	t.Helper()
	var wantAny, gotAny any
	if err := json.Unmarshal([]byte(want), &wantAny); err != nil {
		t.Fatalf("bad want JSON %q: %v", want, err)
	}
	if err := json.Unmarshal([]byte(got), &gotAny); err != nil {
		t.Fatalf("bad got JSON %q: %v", got, err)
	}
	wb, _ := json.Marshal(wantAny)
	gb, _ := json.Marshal(gotAny)
	if string(wb) != string(gb) {
		t.Fatalf("JSON mismatch:\n want %s\n  got %s", wb, gb)
	}
}
