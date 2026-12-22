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

// newNameIndexedTestDB opens an in-memory sqlite DB whose t_cube_sandbox_spec
// mirrors the production uniqueness contract from the 0002 migration: a
// unique index on sandbox_id plus the name_key unique index (sqlite has no
// stored generated columns via AutoMigrate, but the equivalent CASE
// expression index enforces the same live-rows-only uniqueness).
func newNameIndexedTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared"
	testDB, err := gorm.Open(sqlite.Open(name), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, testDB.AutoMigrate(&models.SandboxSpec{}))
	require.NoError(t, testDB.Exec(
		"CREATE UNIQUE INDEX IF NOT EXISTS idx_sandbox_spec_sandbox_id ON t_cube_sandbox_spec (sandbox_id)").Error)
	require.NoError(t, testDB.Exec(
		"CREATE UNIQUE INDEX IF NOT EXISTS uk_sandbox_spec_name_test ON t_cube_sandbox_spec "+
			"(CASE WHEN deleted_at IS NULL THEN name ELSE NULL END)").
		Error)
	t.Cleanup(func() {
		dbMu.Lock()
		db = nil
		dbMu.Unlock()
	})
	require.NoError(t, Init(testDB))
	return testDB
}

func TestPutPersistsNameAndGetByNameResolvesIt(t *testing.T) {
	testDB := newNameIndexedTestDB(t)
	ctx := context.Background()

	req := &sandboxtypes.CreateCubeSandboxReq{Request: &sandboxtypes.Request{}, Name: "code-interpreter"}
	require.NoError(t, Put(ctx, "sb-named", req, PutOptions{HostID: "node-a", HostIP: "10.0.0.1"}))

	owner, err := GetByName(ctx, "code-interpreter")
	require.NoError(t, err)
	assert.Equal(t, "sb-named", owner.SandboxID)

	var rec models.SandboxSpec
	require.NoError(t, testDB.Where("sandbox_id = ?", "sb-named").First(&rec).Error)
	require.NotNil(t, rec.Name)
	assert.Equal(t, "code-interpreter", *rec.Name)
}

func TestNameConflictRejectedByUniqueIndex(t *testing.T) {
	newNameIndexedTestDB(t)
	ctx := context.Background()

	require.NoError(t, Put(ctx, "sb-first", &sandboxtypes.CreateCubeSandboxReq{Request: &sandboxtypes.Request{}, Name: "dup"}, PutOptions{}))
	err := Put(ctx, "sb-second", &sandboxtypes.CreateCubeSandboxReq{Request: &sandboxtypes.Request{}, Name: "dup"}, PutOptions{})
	require.Error(t, err, "the name_key unique index must reject a second live holder")
	require.ErrorIs(t, err, ErrSandboxNameInUse, "duplicate-name Put errors must be classified for 409 handling")
}

func TestUnnamedSandboxesCoexistAndSoftDeleteReleasesName(t *testing.T) {
	testDB := newNameIndexedTestDB(t)
	ctx := context.Background()

	// Multiple NULL-name rows must coexist (NULLs are exempt from uniqueness).
	require.NoError(t, Put(ctx, "sb-anon-1", &sandboxtypes.CreateCubeSandboxReq{Request: &sandboxtypes.Request{}}, PutOptions{}))
	require.NoError(t, Put(ctx, "sb-anon-2", &sandboxtypes.CreateCubeSandboxReq{Request: &sandboxtypes.Request{}}, PutOptions{}))

	require.NoError(t, Put(ctx, "sb-holder", &sandboxtypes.CreateCubeSandboxReq{Request: &sandboxtypes.Request{}, Name: "recyclable"}, PutOptions{}))
	_, err := GetByName(ctx, "recyclable")
	require.NoError(t, err)

	// Destroy soft-deletes the spec row; the generated/partial name key sees
	// the tombstone and releases the name, so a recreate with the same name
	// succeeds without waiting for the (default-off) tombstone purge.
	require.NoError(t, Delete(ctx, "sb-holder"))
	_, err = GetByName(ctx, "recyclable")
	require.ErrorIs(t, err, ErrSandboxSpecNotFound)
	require.NoError(t, Put(ctx, "sb-recreated", &sandboxtypes.CreateCubeSandboxReq{Request: &sandboxtypes.Request{}, Name: "recyclable"}, PutOptions{}))

	owner, err := GetByName(ctx, "recyclable")
	require.NoError(t, err)
	assert.Equal(t, "sb-recreated", owner.SandboxID)
	_ = testDB
}
