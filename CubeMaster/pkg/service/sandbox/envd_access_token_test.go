// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"regexp"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

var hexTokenRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

func envdTokenTestReq(allowPublic bool, annotations map[string]string) *types.CreateCubeSandboxReq {
	timeout := 120
	ann := map[string]string{}
	for k, v := range annotations {
		ann[k] = v
	}
	public := allowPublic
	return &types.CreateCubeSandboxReq{
		Request:      &types.Request{RequestID: "req-envd-token"},
		InstanceType: "cubebox",
		Timeout:      &timeout,
		Annotations:  ann,
		Containers: []*types.Container{{
			Name:      "ctr-1",
			Resources: &types.Resource{Cpu: "1", Mem: "1Gi"},
			Image:     &types.ImageSpec{Image: "busybox:latest"},
		}},
		CubeNetworkConfig: &types.CubeNetworkConfig{AllowPublicTraffic: &public},
	}
}

// TestEnvdAccessTokenAnnotationMatrix pins when the envd access token is
// stamped onto the Cubelet request: private sandboxes with an envd capability
// get a fresh token, everything else gets none, and evacuation replays reuse
// the prior route's token so callers holding it keep working after a rebuild.
func TestEnvdAccessTokenAnnotationMatrix(t *testing.T) {
	ensureSandboxTestConfig(t)

	envd := map[string]string{constants.CubeAnnotationComponentEnvdVersion: "0.5.11"}
	injected := map[string]string{constants.CubeAnnotationsInjectEnvd: constants.CubeAnnotationsInjectEnvdOptIn}

	cases := []struct {
		name     string
		public   bool
		ann      map[string]string
		prior    *proxytypes.SandboxProxyMap
		wantNone bool
		wantPrev string
	}{
		{name: "private envd version", public: false, ann: envd},
		{name: "private injected envd", public: false, ann: injected},
		{name: "public envd", public: true, ann: envd, wantNone: true},
		{name: "private no envd", public: false, wantNone: true},
		{
			name: "replay preserves prior token", public: false, ann: envd,
			prior:    &proxytypes.SandboxProxyMap{EnvdAccessToken: "prior-token"},
			wantPrev: "prior-token",
		},
		{
			name: "replay without prior token mints fresh", public: false, ann: envd,
			prior: &proxytypes.SandboxProxyMap{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := envdTokenTestReq(tc.public, tc.ann)
			ctx := context.Background()
			if tc.prior != nil {
				ctx = withEvacuationReplay(withEvacuationPriorRoute(ctx, "node-a", tc.prior, 0))
			}
			out, err := ConstructCubeletReq(ctx, req)
			if err != nil {
				t.Fatalf("ConstructCubeletReq: %v", err)
			}
			token := out.GetAnnotations()[constants.CubeAnnotationEnvdAccessToken]
			if tc.wantNone {
				if token != "" {
					t.Fatalf("token = %q, want none", token)
				}
				return
			}
			if tc.wantPrev != "" {
				if token != tc.wantPrev {
					t.Fatalf("token = %q, want preserved %q", token, tc.wantPrev)
				}
				return
			}
			if !hexTokenRE.MatchString(token) {
				t.Fatalf("token = %q, want 64-hex", token)
			}
		})
	}
}

// TestUserCannotPinEnvdTokenAnnotation keeps the platform token authoritative:
// a client-supplied create annotation must be dropped, not forwarded.
func TestUserCannotPinEnvdTokenAnnotation(t *testing.T) {
	ensureSandboxTestConfig(t)
	req := envdTokenTestReq(true, map[string]string{
		constants.CubeAnnotationEnvdAccessToken: "attacker-chosen",
	})
	out, err := ConstructCubeletReq(context.Background(), req)
	if err != nil {
		t.Fatalf("ConstructCubeletReq: %v", err)
	}
	if got := out.GetAnnotations()[constants.CubeAnnotationEnvdAccessToken]; got != "" {
		t.Fatalf("envd token annotation = %q, want dropped", got)
	}
}

// TestSetProxyToRedisCarriesEnvdToken keeps the proxy route, the Cubelet
// annotation and the API response on the same token value: envd enforces what
// the annotation installed, and CubeProxy gates on the route's presence flag.
func TestSetProxyToRedisCarriesEnvdToken(t *testing.T) {
	ensureSandboxTestConfig(t)
	req := envdTokenTestReq(false, map[string]string{
		constants.CubeAnnotationComponentEnvdVersion: "0.5.11",
	})
	cubeletReq, err := ConstructCubeletReq(context.Background(), req)
	if err != nil {
		t.Fatalf("ConstructCubeletReq: %v", err)
	}
	stamped := cubeletReq.GetAnnotations()[constants.CubeAnnotationEnvdAccessToken]
	if !hexTokenRE.MatchString(stamped) {
		t.Fatalf("stamped token = %q, want 64-hex", stamped)
	}

	originalWrite := setSandboxProxyMapFn
	t.Cleanup(func() { setSandboxProxyMapFn = originalWrite })
	var captured *proxytypes.SandboxProxyMap
	setSandboxProxyMapFn = func(_ context.Context, p *proxytypes.SandboxProxyMap) error {
		captured = p
		return nil
	}

	create := &createSandboxContext{
		ctx:        withCreateOriginRequest(context.Background(), req),
		selectHost: &node.Node{InsID: "node-a", IP: "10.0.0.1"},
		masterRsp:  &types.CreateCubeSandboxRes{SandboxID: "sb", HostID: "node-a", HostIP: "10.0.0.1", SandboxIP: "192.168.0.2", ExtInfo: map[string]string{}},
		cubeletReq: cubeletReq,
	}
	if err := create.setProxyToRedis(); err != nil {
		t.Fatalf("setProxyToRedis: %v", err)
	}
	if captured == nil {
		t.Fatal("proxy map was not written")
	}
	if captured.AllowPublicTraffic {
		t.Fatal("route must stay private")
	}
	if captured.TrafficAccessToken == "" {
		t.Fatal("route missing traffic token")
	}
	if captured.EnvdAccessToken != stamped {
		t.Fatalf("route envd token = %q, want annotation token %q", captured.EnvdAccessToken, stamped)
	}
	if create.masterRsp.EnvdAccessToken != stamped {
		t.Fatalf("masterRsp envd token = %q, want %q", create.masterRsp.EnvdAccessToken, stamped)
	}
}

// TestSetProxyToRedisPublicOmitsEnvdToken keeps public sandboxes outside the
// envd exemption: no route flag, no response token.
func TestSetProxyToRedisPublicOmitsEnvdToken(t *testing.T) {
	ensureSandboxTestConfig(t)
	req := envdTokenTestReq(true, map[string]string{
		constants.CubeAnnotationComponentEnvdVersion: "0.5.11",
	})
	cubeletReq, err := ConstructCubeletReq(context.Background(), req)
	if err != nil {
		t.Fatalf("ConstructCubeletReq: %v", err)
	}
	if got := cubeletReq.GetAnnotations()[constants.CubeAnnotationEnvdAccessToken]; got != "" {
		t.Fatalf("public sandbox must not carry envd token annotation, got %q", got)
	}

	originalWrite := setSandboxProxyMapFn
	t.Cleanup(func() { setSandboxProxyMapFn = originalWrite })
	var captured *proxytypes.SandboxProxyMap
	setSandboxProxyMapFn = func(_ context.Context, p *proxytypes.SandboxProxyMap) error {
		captured = p
		return nil
	}

	create := &createSandboxContext{
		ctx:        withCreateOriginRequest(context.Background(), req),
		selectHost: &node.Node{InsID: "node-a", IP: "10.0.0.1"},
		masterRsp:  &types.CreateCubeSandboxRes{SandboxID: "sb", HostID: "node-a", HostIP: "10.0.0.1", SandboxIP: "192.168.0.2", ExtInfo: map[string]string{}},
		cubeletReq: cubeletReq,
	}
	if err := create.setProxyToRedis(); err != nil {
		t.Fatalf("setProxyToRedis: %v", err)
	}
	if captured == nil {
		t.Fatal("proxy map was not written")
	}
	if !captured.AllowPublicTraffic {
		t.Fatal("route must be public")
	}
	if captured.EnvdAccessToken != "" || create.masterRsp.EnvdAccessToken != "" {
		t.Fatalf("public sandbox must not carry envd token: route=%q rsp=%q",
			captured.EnvdAccessToken, create.masterRsp.EnvdAccessToken)
	}
}

// TestResumeProxyMapKeepsEnvdToken drives the real resume route rebuild on
// both access sources: the pre-pause route lookup and the explicit wake access
// map. Each branch must keep the envd token so the exemption survives
// pause/resume while envd's frozen memory holds the same token.
func TestResumeProxyMapKeepsEnvdToken(t *testing.T) {
	ensureSandboxTestConfig(t)
	origGet := getSandboxProxyMapFn
	origRewrite := rewriteSandboxProxyMapFn
	t.Cleanup(func() {
		getSandboxProxyMapFn = origGet
		rewriteSandboxProxyMapFn = origRewrite
		localcache.DeleteSandboxCache("sb-resume-envd")
	})

	rsp := &cubebox.RunCubeSandboxResponse{SandboxIP: "192.168.0.9"}
	for _, tc := range []struct {
		name       string
		prev       *proxytypes.SandboxProxyMap
		wakeAccess map[string]string
		wantEnvd   string
	}{
		{
			name: "previous route branch",
			prev: &proxytypes.SandboxProxyMap{
				HostID: "node-a", HostIP: "10.0.0.1", SandboxID: "sb-resume-envd",
				SandboxIP: "192.168.0.8", SandboxPort: "8080",
				CreatedAt: "123", AllowPublicTraffic: false,
				TrafficAccessToken: "traffic", EnvdAccessToken: "envd-tok",
				MaskRequestHost: "host-${PORT}",
			},
			wantEnvd: "envd-tok",
		},
		{
			name: "wake access branch",
			wakeAccess: map[string]string{
				"AllowPublicTraffic": "false",
				"TrafficAccessToken": "wake-traffic",
				"EnvdAccessToken":    "wake-envd-tok",
				"MaskRequestHost":    "",
			},
			wantEnvd: "wake-envd-tok",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getSandboxProxyMapFn = func(context.Context, string) (*proxytypes.SandboxProxyMap, bool) {
				if tc.prev == nil {
					return nil, false
				}
				return tc.prev, true
			}
			var stored *proxytypes.SandboxProxyMap
			rewriteSandboxProxyMapFn = func(_ context.Context, proxy *proxytypes.SandboxProxyMap) error {
				stored = proxy
				return nil
			}
			ctx := context.Background()
			if tc.wakeAccess != nil {
				ctx = context.WithValue(ctx, wakeAccessKey{}, tc.wakeAccess)
			}
			if err := refreshProxyMapAfterResume(ctx, "sb-resume-envd", "node-a", "10.0.0.1", rsp); err != nil {
				t.Fatalf("refreshProxyMapAfterResume: %v", err)
			}
			if stored == nil {
				t.Fatal("proxy map was not rewritten")
			}
			if stored.AllowPublicTraffic {
				t.Fatal("route must stay private")
			}
			if stored.EnvdAccessToken != tc.wantEnvd {
				t.Fatalf("envd token = %q, want %q", stored.EnvdAccessToken, tc.wantEnvd)
			}
			if stored.TrafficAccessToken == "" {
				t.Fatal("traffic token must be preserved alongside envd token")
			}
			if stored.SandboxIP != "192.168.0.9" {
				t.Fatalf("SandboxIP = %q, want 192.168.0.9", stored.SandboxIP)
			}
		})
	}
}
