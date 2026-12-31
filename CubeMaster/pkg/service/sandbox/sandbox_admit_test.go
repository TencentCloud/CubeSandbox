// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/ret"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/hostcompat"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func TestAdmitSelectedHost(t *testing.T) {
	mk := func(id string, disabled bool) *node.Node {
		n := &node.Node{InsID: id, IP: "10.0.0.1"}
		n.SetSchedulingDisabled(disabled)
		return n
	}
	cacheOf := func(nodes ...*node.Node) func(string) (*node.Node, bool) {
		m := make(map[string]*node.Node, len(nodes))
		for _, n := range nodes {
			m[n.ID()] = n
		}
		return func(id string) (*node.Node, bool) {
			n, ok := m[id]
			return n, ok
		}
	}

	t.Run("nil host", func(t *testing.T) {
		got, err := admitSelectedHost(nil, cacheOf())
		assert.Nil(t, got)
		assertAdmitFailed(t, err, "no selected host")
	})

	t.Run("cache miss", func(t *testing.T) {
		got, err := admitSelectedHost(mk("missing", false), cacheOf())
		assert.Nil(t, got)
		assertAdmitFailed(t, err, "missing from cache")
	})

	t.Run("cordoned", func(t *testing.T) {
		host := mk("n1", true)
		got, err := admitSelectedHost(mk("n1", false), cacheOf(host))
		assert.Nil(t, got)
		assertAdmitFailed(t, err, "scheduling-disabled")
	})

	t.Run("schedulable refreshes host", func(t *testing.T) {
		fresh := mk("n1", false)
		fresh.IP = "10.0.0.9"
		selected := mk("n1", false)
		selected.IP = "10.0.0.1"

		got, err := admitSelectedHost(selected, cacheOf(fresh))
		assert.NoError(t, err)
		assert.Same(t, fresh, got)
		assert.Equal(t, "10.0.0.9", got.HostIP())
	})
}

func TestRefreshAndAdmitHostUsesLocalcache(t *testing.T) {
	c := &createSandboxContext{}
	err := c.refreshAndAdmitHost()
	assertAdmitFailed(t, err, "no selected host")
}

func TestBindJFSTemplateVariant(t *testing.T) {
	for _, backend := range []string{"jfs", "cubestor"} {
		t.Run(backend, func(t *testing.T) {
			SetJFSTemplateVariantResolver(nil)
			t.Cleanup(func() { SetJFSTemplateVariantResolver(nil) })
			host := &node.Node{
				InsID: "n1",
				HostFacts: &node.HostFacts{
					CPUIDHash:         "sha256:cpu",
					HostKernelRelease: "5.15.0",
				},
			}
			c := &createSandboxContext{
				selectHost: host,
				cubeletReq: &cubeboxv1.RunCubeSandboxRequest{Annotations: map[string]string{
					constants.CubeAnnotationStorageBackend:           backend,
					constants.CubeAnnotationAppSnapshotTemplateID:    "tpl-a",
					constants.CubeAnnotationJFSTemplateVariantPolicy: hostcompat.VariantPolicyV1,
				}},
			}
			SetJFSTemplateVariantResolver(func(_ context.Context, logicalID string, target *node.Node) (string, error) {
				got, _, ok := hostcompat.TemplateVariantID(logicalID, "sha256:cpu", "5.15.0")
				if !ok || target != host {
					t.Fatalf("resolver received logical=%q target=%v", logicalID, target)
				}
				return got, nil
			})
			assert.NoError(t, c.bindJFSTemplateVariant())
			want, _, ok := hostcompat.TemplateVariantID("tpl-a", "sha256:cpu", "5.15.0")
			assert.True(t, ok)
			assert.Equal(t, want, c.cubeletReq.Annotations[constants.CubeAnnotationJFSTemplateVariantID])
			assert.Equal(t, want, c.cubeletReq.Labels[constants.CubeAnnotationJFSTemplateVariantID])
			assert.Equal(t, "tpl-a", c.cubeletReq.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])

			// A failed scheduling retry must not retain the previous package.
			SetJFSTemplateVariantResolver(nil)
			assert.Error(t, c.bindJFSTemplateVariant())
			assert.Empty(t, c.cubeletReq.Labels[constants.CubeAnnotationJFSTemplateVariantID])
			assert.Empty(t, c.cubeletReq.Annotations[constants.CubeAnnotationJFSTemplateVariantID])
		})
	}
}

func TestBindJFSTemplateVariantLeavesLegacyTemplateLogical(t *testing.T) {
	SetJFSTemplateVariantResolver(nil)
	t.Cleanup(func() { SetJFSTemplateVariantResolver(nil) })
	c := &createSandboxContext{
		selectHost: &node.Node{InsID: "n1"},
		cubeletReq: &cubeboxv1.RunCubeSandboxRequest{
			Labels: map[string]string{constants.CubeAnnotationJFSTemplateVariantID: "stale"},
			Annotations: map[string]string{
				constants.CubeAnnotationStorageBackend:        "jfs",
				constants.CubeAnnotationAppSnapshotTemplateID: "tpl-old",
				constants.CubeAnnotationJFSTemplateVariantID:  "forged",
			}},
	}
	assert.NoError(t, c.bindJFSTemplateVariant())
	assert.Empty(t, c.cubeletReq.Annotations[constants.CubeAnnotationJFSTemplateVariantID])
	assert.Empty(t, c.cubeletReq.Labels[constants.CubeAnnotationJFSTemplateVariantID])
}

func TestBindJFSTemplateVariantFailsClosedWithoutResolver(t *testing.T) {
	SetJFSTemplateVariantResolver(nil)
	t.Cleanup(func() { SetJFSTemplateVariantResolver(nil) })
	c := &createSandboxContext{
		selectHost: &node.Node{
			InsID: "n1",
			HostFacts: &node.HostFacts{
				CPUIDHash:         "sha256:cpu",
				HostKernelRelease: "5.15.0",
			},
		},
		cubeletReq: &cubeboxv1.RunCubeSandboxRequest{Annotations: map[string]string{
			constants.CubeAnnotationStorageBackend:           "jfs",
			constants.CubeAnnotationAppSnapshotTemplateID:    "tpl-a",
			constants.CubeAnnotationJFSTemplateVariantPolicy: hostcompat.VariantPolicyV1,
		}},
	}
	err := c.bindJFSTemplateVariant()
	assertAdmitFailed(t, err, "resolver is not initialized")
}

func TestBindTemplateReplicaComponentVersionsPerNodeAndReschedule(t *testing.T) {
	SetTemplateReplicaComponentResolver(nil)
	t.Cleanup(func() { SetTemplateReplicaComponentResolver(nil) })

	SetTemplateReplicaComponentResolver(func(_ context.Context, templateID, nodeID, variantID string, allowAnyReady bool) (ReplicaComponentVersions, bool, error) {
		assert.Equal(t, "tpl-a", templateID)
		assert.Empty(t, variantID)
		assert.False(t, allowAnyReady)
		switch nodeID {
		case "node-bm":
			return ReplicaComponentVersions{GuestImage: "img-bm", Agent: "agent-bm", Kernel: "kern-bm", Shim: "shim-bm"}, true, nil
		case "node-bm-2":
			return ReplicaComponentVersions{Kernel: "kern-bm-2"}, true, nil
		default:
			return ReplicaComponentVersions{}, false, nil
		}
	})

	c := &createSandboxContext{
		selectHost: &node.Node{InsID: "node-bm"},
		cubeletReq: &cubeboxv1.RunCubeSandboxRequest{Annotations: map[string]string{
			constants.CubeAnnotationStorageBackend:           "xfs",
			constants.CubeAnnotationAppSnapshotTemplateID:    "tpl-a",
			constants.CubeAnnotationComponentCubeShimVersion: "operator-shim",
		}},
	}
	c.bindTemplateReplicaComponentVersions()
	assert.Equal(t, "kern-bm", c.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeKernelVersion])
	assert.Equal(t, "img-bm", c.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeImageVersion])
	assert.Equal(t, "agent-bm", c.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeAgentVersion])
	assert.Equal(t, "operator-shim", c.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeShimVersion])

	// Reschedule to a second node must clear prior node's versions and preserve operator pins.
	c.selectHost = &node.Node{InsID: "node-bm-2"}
	c.bindTemplateReplicaComponentVersions()
	assert.Equal(t, "kern-bm-2", c.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeKernelVersion])
	assert.Empty(t, c.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeImageVersion])
	assert.Empty(t, c.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeAgentVersion])
	assert.Equal(t, "operator-shim", c.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeShimVersion])
}

func TestBindTemplateReplicaComponentVersionsSharedRemoteAndSnapshot(t *testing.T) {
	SetJFSTemplateVariantResolver(nil)
	SetTemplateReplicaComponentResolver(nil)
	t.Cleanup(func() {
		SetJFSTemplateVariantResolver(nil)
		SetTemplateReplicaComponentResolver(nil)
	})

	wantVariant, _, ok := hostcompat.TemplateVariantID("tpl-shared", "sha256:bm", "6.6.1")
	assert.True(t, ok)
	SetJFSTemplateVariantResolver(func(_ context.Context, id string, target *node.Node) (string, error) {
		return wantVariant, nil
	})
	var gotVariant string
	var gotAllowAny bool
	SetTemplateReplicaComponentResolver(func(_ context.Context, _, _, variantID string, allowAnyReady bool) (ReplicaComponentVersions, bool, error) {
		gotVariant, gotAllowAny = variantID, allowAnyReady
		return ReplicaComponentVersions{Kernel: "kern-shared-bm", Shim: "shim-shared"}, true, nil
	})

	for _, backend := range []string{constants.SnapshotBackendJFS, constants.SnapshotBackendCubestor} {
		// The selected node has a newer kernel. Both the request and the
		// component lookup must use the 6.6.1 builder's physical ID.
		c := &createSandboxContext{
			selectHost: &node.Node{
				InsID:     "node-bm",
				HostFacts: &node.HostFacts{CPUIDHash: "sha256:bm", HostKernelRelease: "6.6.2"},
			},
			cubeletReq: &cubeboxv1.RunCubeSandboxRequest{Annotations: map[string]string{
				constants.CubeAnnotationStorageBackend:           backend,
				constants.CubeAnnotationAppSnapshotTemplateID:    "tpl-shared",
				constants.CubeAnnotationJFSTemplateVariantPolicy: hostcompat.VariantPolicyV1,
			}},
		}
		assert.NoError(t, c.bindJFSTemplateVariant())
		assert.Equal(t, wantVariant, c.cubeletReq.Annotations[constants.CubeAnnotationJFSTemplateVariantID])
		assert.Equal(t, "hf1", c.cubeletReq.Annotations[constants.CubeAnnotationJFSTemplateVariantPolicy])
		c.bindTemplateReplicaComponentVersions()
		assert.Equal(t, wantVariant, gotVariant, backend)
		assert.False(t, gotAllowAny, backend)
		assert.Equal(t, "kern-shared-bm", c.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeKernelVersion], backend)
		assert.Equal(t, "shim-shared", c.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeShimVersion], backend)

		// Variantless shared-remote template allows falling back to the shared builder replica.
		legacy := &createSandboxContext{
			selectHost: &node.Node{InsID: "node-bm"},
			cubeletReq: &cubeboxv1.RunCubeSandboxRequest{Annotations: map[string]string{
				constants.CubeAnnotationStorageBackend:        backend,
				constants.CubeAnnotationAppSnapshotTemplateID: "tpl-legacy",
			}},
		}
		legacy.bindTemplateReplicaComponentVersions()
		assert.Empty(t, gotVariant, backend)
		assert.True(t, gotAllowAny, backend)
	}

	// Snapshot creates keep their pre-bound annotations untouched.
	snap := &createSandboxContext{
		selectHost: &node.Node{InsID: "node-bm"},
		cubeletReq: &cubeboxv1.RunCubeSandboxRequest{Annotations: map[string]string{
			constants.CubeAnnotationStorageBackend:           "xfs",
			constants.CubeAnnotationAppSnapshotTemplateID:    "snap-1",
			constants.CubeAnnotationRuntimeSnapshotID:        "snap-1",
			constants.CubeAnnotationComponentCubeShimVersion: "snap-shim",
		}},
	}
	snap.bindTemplateReplicaComponentVersions()
	assert.Equal(t, "snap-shim", snap.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeShimVersion])
	assert.Empty(t, snap.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeKernelVersion])

	// Rootfs-only template cold boot omits the source replica's kernel pin.
	rootfsOnly := &createSandboxContext{
		selectHost: &node.Node{InsID: "node-pvm"},
		cubeletReq: &cubeboxv1.RunCubeSandboxRequest{Annotations: map[string]string{
			constants.CubeAnnotationStorageBackend:        constants.SnapshotBackendJFS,
			constants.CubeAnnotationAppSnapshotTemplateID: "tpl-legacy",
			constants.CubeAnnotationRestoreRootfsOnly:     "true",
		}},
	}
	rootfsOnly.bindTemplateReplicaComponentVersions()
	assert.Equal(t, "shim-shared", rootfsOnly.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeShimVersion])
	assert.Empty(t, rootfsOnly.cubeletReq.Annotations[constants.CubeAnnotationComponentCubeKernelVersion])
}

func assertAdmitFailed(t *testing.T, err error, msgSubstr string) {
	t.Helper()
	assert.Error(t, err)
	status, ok := ret.FromError(err)
	assert.True(t, ok)
	assert.Equal(t, errorcode.ErrorCode_SelectNodesFailed, status.Code())
	assert.True(t, strings.Contains(status.Message(), msgSubstr), "msg=%q want substr %q", status.Message(), msgSubstr)
}
