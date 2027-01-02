// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandboxspec

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	sandboxtypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"gorm.io/gorm"
)

func TestCanonicalizeRequestStripsPluginVolumeSources(t *testing.T) {
	req := &sandboxtypes.CreateCubeSandboxReq{
		Annotations: map[string]string{
			cubeboxv1.AnnotationPluginVolumeSources: `[{"name":"data","driver":"s3","private_data":"secret"}]`,
			"plugin-volume-mounts":                  `[{"name":"data","container_path":"/data"}]`,
		},
	}
	out, err := CanonicalizeRequest(req)
	require.NoError(t, err)
	_, present := out.Annotations[cubeboxv1.AnnotationPluginVolumeSources]
	assert.False(t, present, "plugin private state must never be persisted")
	assert.Equal(t, req.Annotations["plugin-volume-mounts"], out.Annotations["plugin-volume-mounts"])
	// Input request must not be mutated.
	assert.Contains(t, req.Annotations, cubeboxv1.AnnotationPluginVolumeSources)
}

// TestCanonicalizeRequestStripsTransientSnapshotAnnotations locks in the v4+
// contract: per-invocation runtime-snapshot binding annotations are scrubbed
// from the canonicalized request so they cannot bleed into later snapshots
// of the same sandbox or stored template requests. (v5 removed the physical
// memory_vol/memory_kind annotations entirely; only logical id +
// attached_at remain to be stripped.)
func TestCanonicalizeRequestStripsTransientSnapshotAnnotations(t *testing.T) {
	req := &sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		Annotations: map[string]string{
			constants.CubeAnnotationDesiredSandboxID:          "source-sandbox",
			constants.CubeAnnotationRuntimeSnapshotID:         "snap-1",
			constants.CubeAnnotationRuntimeSnapshotAttachedAt: "2026-05-01T00:00:00Z",
			constants.CubeAnnotationAppSnapshotTemplateID:     "tpl-keep",
			"unrelated-annotation":                            "preserve",
		},
		Labels:  map[string]string{"keep": "me"},
		Timeout: sandboxtypes.TimeoutPtr(30),
	}

	out, err := CanonicalizeRequest(req)
	require.NoError(t, err)
	assert.Equal(t, "source-sandbox", req.Annotations[constants.CubeAnnotationDesiredSandboxID],
		"canonicalization must not mutate the active create reservation")

	for _, k := range []string{
		constants.CubeAnnotationDesiredSandboxID,
		constants.CubeAnnotationRuntimeSnapshotID,
		constants.CubeAnnotationRuntimeSnapshotAttachedAt,
	} {
		_, present := out.Annotations[k]
		assert.Falsef(t, present, "annotation %q must be stripped after canonicalize", k)
	}

	assert.Equal(t, "tpl-keep", out.Annotations[constants.CubeAnnotationAppSnapshotTemplateID],
		"logical template id must be preserved (long-term provenance)")
	assert.Equal(t, "preserve", out.Annotations["unrelated-annotation"],
		"unrelated annotations must be preserved")
	assert.Equal(t, "me", out.Labels["keep"])
	assert.Equal(t, 30, *out.Timeout)
}

// TestCanonicalizeRequestHandlesNilAnnotations confirms nil maps are forced
// to empty maps for stable JSON encoding even when there is nothing to strip.
func TestCanonicalizeRequestHandlesNilAnnotations(t *testing.T) {
	out, err := CanonicalizeRequest(&sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox"})
	require.NoError(t, err)
	require.NotNil(t, out.Annotations)
	require.NotNil(t, out.Labels)
	assert.Empty(t, out.Annotations)
	assert.Empty(t, out.Labels)
}

func TestCanonicalizeRequestPreservesMaskRequestHost(t *testing.T) {
	mask := "localhost:${PORT}"
	out, err := CanonicalizeRequest(&sandboxtypes.CreateCubeSandboxReq{
		InstanceType: "cubebox",
		CubeNetworkConfig: &sandboxtypes.CubeNetworkConfig{
			MaskRequestHost: &mask,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, out.CubeNetworkConfig)
	require.NotNil(t, out.CubeNetworkConfig.MaskRequestHost)
	assert.Equal(t, mask, *out.CubeNetworkConfig.MaskRequestHost)
	assert.NotSame(t, &mask, out.CubeNetworkConfig.MaskRequestHost)
}

func TestGetAnnotationsReadsOnlyPersistedAnnotations(t *testing.T) {
	originalDB := getDB()
	t.Cleanup(func() {
		dbMu.Lock()
		db = originalDB
		dbMu.Unlock()
	})

	testDB, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "sandbox-spec.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, testDB.AutoMigrate(&models.SandboxSpec{}))
	require.NoError(t, Init(testDB))

	const networkQos = `{"Qos":{"BandWidth":{"Size":1250000,"RefillTime":100}},"Version":1}`
	require.NoError(t, testDB.Create(&models.SandboxSpec{
		SandboxID: "sb-qos",
		RequestJSON: `{"annotations":{"cube.master.net":` +
			`"{\"Qos\":{\"BandWidth\":{\"Size\":1250000,\"RefillTime\":100}},\"Version\":1}",` +
			`"unrelated":"keep"},"containers":"not-decoded-by-annotation-reader"}`,
	}).Error)

	annotations, err := GetAnnotations(context.Background(), "sb-qos")
	require.NoError(t, err)
	assert.Equal(t, networkQos, annotations[constants.CubeAnnotationsNetWork])
	assert.Equal(t, "keep", annotations["unrelated"])

	annotations["unrelated"] = "changed"
	again, err := GetAnnotations(context.Background(), "sb-qos")
	require.NoError(t, err)
	assert.Equal(t, "keep", again["unrelated"])
}

// TestDeleteTargetsPrimaryKey ensures soft-deleting a spec row updates by
// primary key rather than WHERE sandbox_id = ? AND deleted_at IS NULL, which
// otherwise triggers MySQL index_merge deadlocks with idx_sandbox_spec_deleted_at.
func TestDeleteTargetsPrimaryKey(t *testing.T) {
	setupSpecStore(t)
	ctx := context.Background()
	require.NoError(t, Put(ctx, "sb-del", &sandboxtypes.CreateCubeSandboxReq{InstanceType: "cubebox"}, PutOptions{HostID: "node-a"}))

	testDB := getDB()
	var deleteSQLs []string
	const cbName = "test:capture_spec_soft_delete"
	require.NoError(t, testDB.Callback().Delete().After("gorm:delete").Register(cbName, func(tx *gorm.DB) {
		deleteSQLs = append(deleteSQLs, tx.Statement.SQL.String())
	}))
	t.Cleanup(func() {
		_ = testDB.Callback().Delete().Remove(cbName)
	})

	require.NoError(t, Delete(ctx, "sb-del"))
	// Deleting again or deleting a missing sandbox is an idempotent no-op.
	require.NoError(t, Delete(ctx, "sb-del"))
	require.NoError(t, Delete(ctx, "sb-missing"))

	require.Len(t, deleteSQLs, 1, "expected exactly one soft-delete UPDATE")
	lower := strings.ToLower(deleteSQLs[0])
	whereIdx := strings.Index(lower, " where ")
	require.Greater(t, whereIdx, 0, "expected WHERE clause in %q", deleteSQLs[0])
	where := lower[whereIdx:]
	require.Contains(t, where, "id = ?", "soft-delete UPDATE must filter by primary key: %s", deleteSQLs[0])
	require.NotContains(t, where, "sandbox_id", "soft-delete UPDATE must not combine sandbox_id with deleted_at IS NULL: %s", deleteSQLs[0])

	place, err := GetPlacement(ctx, "sb-del")
	require.NoError(t, err)
	require.False(t, place.Found)
}
