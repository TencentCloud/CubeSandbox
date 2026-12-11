// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/restoreplace"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func resetRootfsArtifactFormatResolver(t *testing.T) {
	t.Helper()
	orig := rootfsArtifactFormatResolver
	t.Cleanup(func() { SetRootfsArtifactFormatResolver(orig) })
}

func TestPauseRootfsFormatNilRecord(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	SetRootfsArtifactFormatResolver(func(context.Context, string) (string, error) {
		t.Fatal("resolver must not be called for a nil record")
		return "", nil
	})
	if got, _ := pauseRootfsFormat(context.Background(), nil); got != "" {
		t.Fatalf("pauseRootfsFormat(nil) = %q, want \"\"", got)
	}
}

func TestPauseRootfsFormatNoResolverInstalled(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	SetRootfsArtifactFormatResolver(nil)
	rec := &pausesnap.Record{SandboxID: "sb-1", RootfsArtifactID: "rfs-1"}
	if got, _ := pauseRootfsFormat(context.Background(), rec); got != "" {
		t.Fatalf("pauseRootfsFormat with no resolver = %q, want \"\"", got)
	}
}

func TestPauseRootfsFormatNoArtifactPinned(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	SetRootfsArtifactFormatResolver(func(context.Context, string) (string, error) {
		t.Fatal("resolver must not be called when the binding pins no artifact")
		return "", nil
	})
	rec := &pausesnap.Record{SandboxID: "sb-1", RootfsArtifactID: ""}
	if got, _ := pauseRootfsFormat(context.Background(), rec); got != "" {
		t.Fatalf("pauseRootfsFormat with no pinned artifact = %q, want \"\"", got)
	}
}

func TestPauseRootfsFormatResolvesErofs(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	var gotArtifactID string
	SetRootfsArtifactFormatResolver(func(_ context.Context, artifactID string) (string, error) {
		gotArtifactID = artifactID
		return "erofs", nil
	})
	rec := &pausesnap.Record{SandboxID: "sb-1", RootfsArtifactID: "rfs-1"}
	if got, _ := pauseRootfsFormat(context.Background(), rec); got != "erofs" {
		t.Fatalf("pauseRootfsFormat = %q, want erofs", got)
	}
	if gotArtifactID != "rfs-1" {
		t.Fatalf("resolver called with artifact id %q, want rfs-1", gotArtifactID)
	}
}

func TestPauseRootfsFormatResolvesExt4(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	SetRootfsArtifactFormatResolver(func(context.Context, string) (string, error) {
		return "ext4", nil
	})
	rec := &pausesnap.Record{SandboxID: "sb-1", RootfsArtifactID: "rfs-1"}
	if got, _ := pauseRootfsFormat(context.Background(), rec); got != "" {
		t.Fatalf("pauseRootfsFormat(ext4) = %q, want \"\" (empty means ext4)", got)
	}
}

func TestPauseRootfsFormatResolverErrorIsReturned(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	lookupErr := errors.New("artifact lookup failed")
	SetRootfsArtifactFormatResolver(func(context.Context, string) (string, error) {
		return "", lookupErr
	})
	rec := &pausesnap.Record{SandboxID: "sb-1", RootfsArtifactID: "rfs-1"}
	got, err := pauseRootfsFormat(context.Background(), rec)
	if !errors.Is(err, lookupErr) || got != "" {
		t.Fatalf("pauseRootfsFormat on resolver error = %q, %v; want \"\" and the lookup error", got, err)
	}
}

func TestPauseRootfsFormatResolverUnknownValueTreatedAsExt4(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	SetRootfsArtifactFormatResolver(func(context.Context, string) (string, error) {
		return "some-future-format", nil
	})
	rec := &pausesnap.Record{SandboxID: "sb-1", RootfsArtifactID: "rfs-1"}
	if got, _ := pauseRootfsFormat(context.Background(), rec); got != "" {
		t.Fatalf("pauseRootfsFormat with unrecognized resolver value = %q, want \"\"", got)
	}
}

func TestPauseRootfsFormatCaseInsensitive(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	SetRootfsArtifactFormatResolver(func(context.Context, string) (string, error) {
		return " EROFS ", nil
	})
	rec := &pausesnap.Record{SandboxID: "sb-1", RootfsArtifactID: "rfs-1"}
	if got, _ := pauseRootfsFormat(context.Background(), rec); got != "erofs" {
		t.Fatalf("pauseRootfsFormat = %q, want erofs (case/space insensitive)", got)
	}
}

// checkAndGetReqResource must set ReqRes.RootfsFormat from the request's
// erofs annotation (top-level or container image), so every downstream
// consumer -- scheduling, resume placement -- sees the requested format.
func TestCheckAndGetReqResourceSetsRootfsFormat(t *testing.T) {
	erofsReq := &types.CreateCubeSandboxReq{
		Request:     &types.Request{},
		Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "erofs"},
		Containers:  []*types.Container{{Resources: &types.Resource{Cpu: "1", Mem: "1Gi"}}},
	}
	res, err := RequestResources(erofsReq)
	if err != nil {
		t.Fatalf("RequestResources: %v", err)
	}
	if res.RootfsFormat != "erofs" {
		t.Fatalf("RootfsFormat = %q, want erofs", res.RootfsFormat)
	}

	ext4Req := &types.CreateCubeSandboxReq{
		Request:    &types.Request{},
		Containers: []*types.Container{{Resources: &types.Resource{Cpu: "1", Mem: "1Gi"}}},
	}
	res, err = RequestResources(ext4Req)
	if err != nil {
		t.Fatalf("RequestResources: %v", err)
	}
	if res.RootfsFormat != "" {
		t.Fatalf("RootfsFormat = %q, want empty for a request with no format annotation", res.RootfsFormat)
	}
}

// resumePlacementInput must mark the resume's format as unknown when the
// artifact lookup fails and the create spec names no format itself, so the
// caller holds the resume on its origin rather than risk placing it on a
// peer that cannot prepare the right rootfs.
func TestResumePlacementInputMarksFormatUnknownOnLookupFailure(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	SetRootfsArtifactFormatResolver(func(context.Context, string) (string, error) {
		return "", errors.New("artifact lookup failed")
	})
	rec := &pausesnap.Record{SandboxID: "sb-1", RootfsArtifactID: "rfs-1"}

	// createReq is nil, so pauseResumePlacementInput leaves ReqRes nil and
	// RequiredRootfsFormat() reads as empty regardless of config state.
	in := resumePlacementInput(context.Background(), rec, "cubebox", nil, nil)
	if !in.RootfsFormatUnknown {
		t.Fatal("expected RootfsFormatUnknown=true when the lookup fails and no format is otherwise known")
	}
	if in.RootfsFormat != "" {
		t.Fatalf("RootfsFormat = %q, want empty on a failed lookup", in.RootfsFormat)
	}
}

// When the lookup succeeds, the resolved format is used and the resume is
// never marked unknown.
func TestResumePlacementInputNotUnknownOnSuccess(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	SetRootfsArtifactFormatResolver(func(context.Context, string) (string, error) {
		return "erofs", nil
	})
	rec := &pausesnap.Record{SandboxID: "sb-1", RootfsArtifactID: "rfs-1"}

	in := resumePlacementInput(context.Background(), rec, "cubebox", nil, nil)
	if in.RootfsFormatUnknown {
		t.Fatal("expected RootfsFormatUnknown=false when the lookup succeeds")
	}
	if in.RootfsFormat != "erofs" {
		t.Fatalf("RootfsFormat = %q, want erofs", in.RootfsFormat)
	}
}

// When the lookup fails but the create spec itself names erofs explicitly,
// the format is already known from the spec: resumePlacementInput must not
// mark it unknown, since a cross-node target can still be required to
// support the spec's own declared format.
func TestResumePlacementInputNotUnknownWhenCreateSpecNamesFormat(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	SetRootfsArtifactFormatResolver(func(context.Context, string) (string, error) {
		return "", errors.New("artifact lookup failed")
	})
	rec := &pausesnap.Record{SandboxID: "sb-1", RootfsArtifactID: "rfs-1"}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(config.GetConfig, func() *config.Config { return &config.Config{} })

	createReq := &types.CreateCubeSandboxReq{
		Request:     &types.Request{},
		Annotations: map[string]string{constants.CubeAnnotationRootfsFormat: "erofs"},
		Containers:  []*types.Container{{Resources: &types.Resource{Cpu: "1", Mem: "1Gi"}}},
	}
	in := resumePlacementInput(context.Background(), rec, "cubebox", createReq, nil)
	if in.RootfsFormatUnknown {
		t.Fatal("expected RootfsFormatUnknown=false when the create spec itself names a format")
	}
}

// resumePlacement hands the pinned artifact's format to the placement
// decision, and an unreadable format holds the resume on its origin.
func TestResumePlacementPassesPinnedRootfsFormat(t *testing.T) {
	rec := &pausesnap.Record{
		SandboxID: "sb-1", RootfsArtifactID: "rfs-1", NodeID: "node-a", NodeIP: "10.0.0.1",
		Backend: constants.SnapshotBackendCubestor, RemoteStatus: constants.RemoteStatusReady,
	}
	for _, tc := range []struct {
		name        string
		format      string
		lookupErr   error
		wantFormat  string
		wantUnknown bool
	}{
		{name: "erofs artifact", format: "erofs", wantFormat: "erofs"},
		{name: "ext4 artifact", format: "ext4", wantFormat: ""},
		{name: "lookup failure", lookupErr: errors.New("db down"), wantFormat: "", wantUnknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetRootfsArtifactFormatResolver(t)
			SetRootfsArtifactFormatResolver(func(context.Context, string) (string, error) {
				return tc.format, tc.lookupErr
			})
			orig := decidePauseResumePlacementFn
			t.Cleanup(func() { decidePauseResumePlacementFn = orig })
			var got restoreplace.Input
			decidePauseResumePlacementFn = func(_ context.Context, in restoreplace.Input) (*restoreplace.Placement, error) {
				got = in
				return &restoreplace.Placement{NodeID: "node-a", NodeIP: "10.0.0.1"}, nil
			}

			if _, err := resumePlacement(context.Background(), resumePlacementInput(context.Background(), rec, "cubebox", nil, nil)); err != nil {
				t.Fatalf("resumePlacement: %v", err)
			}
			if got.RootfsFormat != tc.wantFormat || got.RootfsFormatUnknown != tc.wantUnknown {
				t.Fatalf("placement input format = %q unknown = %v, want %q and %v",
					got.RootfsFormat, got.RootfsFormatUnknown, tc.wantFormat, tc.wantUnknown)
			}
		})
	}
}

// A resume held on an origin that cannot take it surfaces the placement
// error, which the resume path answers with MasterUnavailable.
func TestResumePlacementSurfacesRootfsFormatUnknown(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	SetRootfsArtifactFormatResolver(func(context.Context, string) (string, error) {
		return "", errors.New("db down")
	})
	orig := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = orig })
	decidePauseResumePlacementFn = func(_ context.Context, in restoreplace.Input) (*restoreplace.Placement, error) {
		if !in.RootfsFormatUnknown {
			t.Fatal("expected the format to be marked unknown")
		}
		return nil, fmt.Errorf("%w: origin busy", restoreplace.ErrRootfsFormatUnknown)
	}
	rec := &pausesnap.Record{
		SandboxID: "sb-1", RootfsArtifactID: "rfs-1", NodeID: "node-a", NodeIP: "10.0.0.1",
		Backend: constants.SnapshotBackendCubestor, RemoteStatus: constants.RemoteStatusReady,
	}
	_, err := resumePlacement(context.Background(), resumePlacementInput(context.Background(), rec, "cubebox", nil, nil))
	if !errors.Is(err, restoreplace.ErrRootfsFormatUnknown) {
		t.Fatalf("resumePlacement error = %v, want ErrRootfsFormatUnknown", err)
	}
}

// A resume that may leave its origin hands placement both the caller's
// distribution_scope and the rootfs format of the artifact its pause pinned,
// so a cross-node target must be in scope and able to run that format.
func TestResumePlacementCarriesScopeAndRootfsFormat(t *testing.T) {
	resetRootfsArtifactFormatResolver(t)
	SetRootfsArtifactFormatResolver(func(context.Context, string) (string, error) {
		return "erofs", nil
	})
	orig := decidePauseResumePlacementFn
	t.Cleanup(func() { decidePauseResumePlacementFn = orig })
	var got restoreplace.Input
	decidePauseResumePlacementFn = func(_ context.Context, in restoreplace.Input) (*restoreplace.Placement, error) {
		got = in
		return &restoreplace.Placement{NodeID: "node-b", NodeIP: "10.0.0.2", CrossNode: true}, nil
	}
	rec := &pausesnap.Record{
		SandboxID: "sb-1", SnapshotID: "snap-1", RootfsArtifactID: "rfs-1",
		Backend: "cubestor", RemoteStatus: "ready", NodeID: "node-a", NodeIP: "10.0.0.1",
	}

	placement, err := resumePlacement(context.Background(),
		resumePlacementInput(context.Background(), rec, "cubebox", nil, []string{"node-b"}))
	if err != nil {
		t.Fatalf("resumePlacement: %v", err)
	}
	if placement.NodeID != "node-b" {
		t.Fatalf("placement = %+v, want node-b", placement)
	}
	if got.RootfsFormat != "erofs" || got.RootfsFormatUnknown {
		t.Fatalf("placement input format = %q (unknown=%v), want erofs", got.RootfsFormat, got.RootfsFormatUnknown)
	}
	if len(got.RequestedScope) != 1 || got.RequestedScope[0] != "node-b" {
		t.Fatalf("placement input scope = %v, want [node-b]", got.RequestedScope)
	}
}
