// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package templatecenter

import "testing"

func TestConvergeComponentPin(t *testing.T) {
	pick := func(r ReplicaStatus) string { return r.KernelVersion }

	t.Run("agrees", func(t *testing.T) {
		value, converged, seen := convergeComponentPin([]ReplicaStatus{
			{Status: ReplicaStatusReady, KernelVersion: "sha256-aaaa"},
			{Status: ReplicaStatusReady, KernelVersion: "sha256-aaaa"},
		}, pick)
		if !seen || !converged || value != "sha256-aaaa" {
			t.Fatalf("got value=%q converged=%v seen=%v", value, converged, seen)
		}
	})

	t.Run("diverges", func(t *testing.T) {
		value, converged, seen := convergeComponentPin([]ReplicaStatus{
			{Status: ReplicaStatusReady, KernelVersion: "sha256-aaaa"},
			{Status: ReplicaStatusReady, KernelVersion: "sha256-bbbb"},
		}, pick)
		if !seen || converged || value != "sha256-aaaa" {
			t.Fatalf("got value=%q converged=%v seen=%v", value, converged, seen)
		}
	})

	t.Run("ignores non-ready replicas", func(t *testing.T) {
		value, converged, seen := convergeComponentPin([]ReplicaStatus{
			{Status: ReplicaStatusReady, KernelVersion: "sha256-aaaa"},
			{Status: ReplicaStatusFailed, KernelVersion: "sha256-bbbb"},
		}, pick)
		if !seen || !converged || value != "sha256-aaaa" {
			t.Fatalf("got value=%q converged=%v seen=%v", value, converged, seen)
		}
	})

	t.Run("missing version blocks convergence", func(t *testing.T) {
		value, converged, seen := convergeComponentPin([]ReplicaStatus{
			{Status: ReplicaStatusReady, KernelVersion: "sha256-aaaa"},
			{Status: ReplicaStatusReady, KernelVersion: ""},
		}, pick)
		if !seen || converged {
			t.Fatalf("got value=%q converged=%v seen=%v; a silent schedulable replica must not be pinned template-wide", value, converged, seen)
		}
	})

	t.Run("no ready replica", func(t *testing.T) {
		_, _, seen := convergeComponentPin([]ReplicaStatus{
			{Status: ReplicaStatusFailed, KernelVersion: "sha256-bbbb"},
		}, pick)
		if seen {
			t.Fatal("failed replicas must not produce a template-level pin")
		}
	})
}
