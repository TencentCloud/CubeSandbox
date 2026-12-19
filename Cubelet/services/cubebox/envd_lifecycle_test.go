// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/snapshotmode"
)

const testCAEnv = `{"SSL_CERT_FILE":"/bundle","NODE_EXTRA_CA_CERTS":"/bundle"}`

func envdTestServer(t *testing.T, handler http.HandlerFunc) *local {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	return &local{envdHTTPClient: server.Client(), envdInitPort: port}
}

func TestEnvdTemplateAndRestoreLifecycle(t *testing.T) {
	storage.SetSnapshotCatalogRootsFor("xfs", t.TempDir())
	t.Cleanup(func() { storage.SetSnapshotCatalogRootsFor("xfs") })
	var calls atomic.Int64
	var guestEnv map[string]string
	var guestMu sync.Mutex
	guestValue := func(key string) string { guestMu.Lock(); defer guestMu.Unlock(); return guestEnv[key] }
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			EnvVars map[string]string `json:"envVars"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode init body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		guestMu.Lock()
		guestEnv = body.EnvVars
		guestMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	sb := &cubeboxstore.CubeBox{IP: "127.0.0.1"}
	build := &pb.RunCubeSandboxRequest{Annotations: map[string]string{runtimeCAEnvKey: testCAEnv}}
	hash, err := l.initTemplateEnvd(context.Background(), build, sb)
	require.NoError(t, err)
	require.NotEmpty(t, hash)
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, "/bundle", guestValue("SSL_CERT_FILE"))
	entry := &storage.SnapshotCatalogEntry{SnapshotID: "tpl-envd-init", SnapshotPath: t.TempDir(), Kind: storage.CatalogKindTemplate, EnvdInitHash: hash}
	require.NoError(t, storage.WriteSnapshotCatalogFor("xfs", entry))
	// Catalog JSON transports the proof with the memory artifact to another node.
	raw, err := json.Marshal(entry)
	require.NoError(t, err)
	var transported storage.SnapshotCatalogEntry
	require.NoError(t, json.Unmarshal(raw, &transported))
	require.Equal(t, hash, transported.EnvdInitHash)
	for _, tc := range []struct {
		name                                  string
		restart, rootfs, fs, override, legacy bool
		wantCalls                             int64
	}{
		{name: "memory fast path"},
		{name: "restart", restart: true, wantCalls: 1},
		{name: "rootfs only", rootfs: true, wantCalls: 1},
		{name: "fs only", fs: true, wantCalls: 1},
		{name: "explicit empty override", override: true, wantCalls: 1},
		{name: "legacy catalog", legacy: true, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry.EnvdInitHash = hash
			if tc.legacy {
				entry.EnvdInitHash = ""
			}
			require.NoError(t, storage.WriteSnapshotCatalogFor("xfs", entry))
			req := &pb.RunCubeSandboxRequest{InstanceType: "cubebox", Annotations: map[string]string{
				constants.MasterAnnotationAppSnapshotTemplateID: entry.SnapshotID,
				constants.MasterAnnotationStorageBackend:        "xfs",
				constants.MasterAnnotationCreateTimeEnvVars:     testCAEnv,
				constants.MasterAnnotationComponentEnvdVersion:  "0.5.11",
			}}
			flow := &workflow.CreateContext{ReqInfo: req, IsRestart: tc.restart}
			if tc.rootfs {
				req.Annotations[constants.MasterAnnotationRestoreRootfsOnly] = "true"
			}
			if tc.fs {
				flow.SnapshotMode = snapshotmode.FsOnly
			}
			if tc.override {
				req.Annotations[constants.MasterAnnotationCreateTimeEnvVars] = `{"SSL_CERT_FILE":"","USER":"42"}`
			}
			before := calls.Load()
			require.NoError(t, l.initEnvdForCreate(context.Background(), flow, req, sb))
			require.Equal(t, tc.wantCalls, calls.Load()-before)
			if tc.override {
				require.Equal(t, "", guestValue("SSL_CERT_FILE"))
				require.Equal(t, "42", guestValue("USER"))
			}
		})
	}
}

func TestEnvdPauseExpansionKeepsMemoryAndColdRestartSemantics(t *testing.T) {
	storage.SetSnapshotCatalogRootsFor("xfs", t.TempDir())
	t.Cleanup(func() { storage.SetSnapshotCatalogRootsFor("xfs") })
	var calls atomic.Int64
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(http.StatusNoContent) })
	entry := &storage.SnapshotCatalogEntry{SnapshotID: "snap-envd-pause", SnapshotPath: t.TempDir(), Kind: storage.CatalogKindPauseSnapshot}
	require.NoError(t, storage.WriteSnapshotCatalogFor("xfs", entry))
	packed := &pb.RunCubeSandboxRequest{InstanceType: "cubebox", Containers: []*pb.ContainerConfig{{Name: "main"}}, Annotations: map[string]string{constants.MasterAnnotationCreateTimeEnvVars: testCAEnv}}
	require.NoError(t, writePauseSandboxSpec(entry.MetaDir, packed))
	for _, override := range []bool{false, true} {
		req := &pb.RunCubeSandboxRequest{Annotations: map[string]string{
			constants.MasterAnnotationPauseSnapshotID:  entry.SnapshotID,
			constants.MasterAnnotationDesiredSandboxID: "sb-envd",
			constants.MasterAnnotationStorageBackend:   "xfs",
		}}
		if override {
			req.Annotations[constants.MasterAnnotationCreateTimeEnvVars] = `{"USER":"42"}`
		}
		require.NoError(t, expandPauseSnapshotPackage(req))
		flow := &workflow.CreateContext{ReqInfo: req, PauseEnvdInitHash: takePauseEnvdInitHash(req)}
		require.NotContains(t, req.Annotations, pauseEnvdInitHashKey)
		sb := &cubeboxstore.CubeBox{IP: "127.0.0.1"}
		before := calls.Load()
		for i := 0; i < 100; i++ {
			require.NoError(t, l.initEnvdForCreate(context.Background(), flow, req, sb))
		}
		if override {
			require.EqualValues(t, 100, calls.Load()-before)
		} else {
			require.EqualValues(t, 0, calls.Load()-before)
		}
		require.NotEmpty(t, req.Annotations[constants.MasterAnnotationCreateTimeEnvVars], "cold restart still needs env")
		flow.IsRestart = true
		before = calls.Load()
		require.NoError(t, l.initEnvdForCreate(context.Background(), flow, req, sb))
		require.EqualValues(t, 1, calls.Load()-before)
	}
}

func TestEnvdInitFailureDoesNotCertifyTemplate(t *testing.T) {
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadRequest) })
	hash, err := l.initTemplateEnvd(context.Background(), &pb.RunCubeSandboxRequest{Annotations: map[string]string{runtimeCAEnvKey: testCAEnv, constants.MasterAnnotationInjectEnvd: "true"}}, &cubeboxstore.CubeBox{IP: "127.0.0.1"})
	require.Error(t, err)
	require.Empty(t, hash)
	flow := &workflow.CreateContext{Failover: false, IsRestart: true}
	err = l.initEnvdForCreate(context.Background(), flow, &pb.RunCubeSandboxRequest{Annotations: map[string]string{constants.MasterAnnotationCreateTimeEnvVars: testCAEnv}}, &cubeboxstore.CubeBox{IP: "127.0.0.1"})
	require.Error(t, err)
	require.True(t, flow.ForceSynchronousRollback, "failed init must require synchronous rollback")
}

func TestRuntimeEnvsDoNotGrowAcrossResumes(t *testing.T) {
	envs := []*pb.KeyValue{{Key: "USER", Value: "42"}, {Key: "HOSTNAME", Value: "old"}, {Key: "HOSTNAME", Value: "duplicate"}}
	for i := 0; i < 10000; i++ {
		envs = upsertRuntimeEnvs(envs, &pb.KeyValue{Key: "HOSTNAME", Value: "new"})
		envs = upsertRuntimeEnvs(envs, &pb.KeyValue{Key: constants.MakeContainerIDEnvKey("main"), Value: strconv.Itoa(i)})
		require.Len(t, envs, 3)
	}
	require.Equal(t, "42", envs[0].Value)
	require.Equal(t, "9999", envs[2].Value)
}

func TestEnvdInitRespectsCallerDeadline(t *testing.T) {
	var calls atomic.Int64
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := l.doCreateTimeEnvdInitWithRetry(ctx, "127.0.0.1", l.envdInitPort, true, []byte(`{}`))
	require.Error(t, err)
	require.Less(t, time.Since(start), time.Second)
	require.ErrorContains(t, err, "interrupted by caller")
	require.ErrorContains(t, err, "context deadline exceeded")
	require.EqualValues(t, 1, calls.Load())
}

func TestEnvdInitWaitsForBackgroundStartup(t *testing.T) {
	readyAt := time.Now().Add(700 * time.Millisecond)
	var calls atomic.Int64
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if time.Now().Before(readyAt) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	require.NoError(t, l.doCreateTimeEnvdInitWithRetry(context.Background(), "127.0.0.1", l.envdInitPort, true, []byte(`{}`)))
	require.Greater(t, calls.Load(), int64(3), "quick failures must not exhaust the whole readiness budget")
}

func TestEnvdInitBoundsUnresponsiveGuest(t *testing.T) {
	var calls atomic.Int64
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	})
	l.envdInitRetryPolicy = &envdRetryPolicy{total: 300 * time.Millisecond, attempt: 100 * time.Millisecond, delay: 10 * time.Millisecond}
	start := time.Now()
	err := l.doCreateTimeEnvdInitWithRetry(context.Background(), "127.0.0.1", l.envdInitPort, true, []byte(`{}`))
	require.Error(t, err)
	require.ErrorContains(t, err, "timed out after bounded retry")
	require.NotContains(t, err.Error(), "canceled")
	require.GreaterOrEqual(t, time.Since(start), l.envdInitRetryPolicy.total)
	require.Less(t, time.Since(start), l.envdInitRetryPolicy.total+time.Second)
	// A heavily scheduled CI runner may start fewer attempts before the budget.
	require.GreaterOrEqual(t, calls.Load(), int64(1))
	require.LessOrEqual(t, calls.Load(), int64(3))
}

func TestInjectedEnvdInitializesBeforeVersionCollection(t *testing.T) {
	var calls atomic.Int64
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(http.StatusNoContent) })
	req := &pb.RunCubeSandboxRequest{Annotations: map[string]string{runtimeCAEnvKey: testCAEnv, constants.MasterAnnotationInjectEnvd: "true"}}
	hash, err := l.initTemplateEnvd(context.Background(), req, &cubeboxstore.CubeBox{IP: "127.0.0.1"})
	require.NoError(t, err)
	require.Equal(t, envdEnvironmentHash(testCAEnv, ""), hash)
	require.EqualValues(t, 1, calls.Load())
	delete(req.Annotations, constants.MasterAnnotationInjectEnvd)
	hash, err = l.initTemplateEnvd(context.Background(), req, nil)
	require.Error(t, err, "missing sandbox cannot certify initialization")
	require.Empty(t, hash)
	require.EqualValues(t, 1, calls.Load())
}

func TestInjectedEnvdInitFailureWithoutVersionDoesNotCertifyTemplate(t *testing.T) {
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadRequest) })
	req := &pb.RunCubeSandboxRequest{Annotations: map[string]string{runtimeCAEnvKey: testCAEnv, constants.MasterAnnotationInjectEnvd: "true"}}
	hash, err := l.initTemplateEnvd(context.Background(), req, &cubeboxstore.CubeBox{IP: "127.0.0.1"})
	require.Error(t, err)
	require.Empty(t, hash)
}

func TestCustomTemplateUnavailableEnvdKeepsFallback(t *testing.T) {
	// The closed listener reproduces an installed binary with no daemon.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	server.Close()
	l := &local{envdInitPort: port, envdHTTPClient: server.Client()}
	req := &pb.RunCubeSandboxRequest{Annotations: map[string]string{runtimeCAEnvKey: testCAEnv}}
	hash, err := l.initTemplateEnvd(context.Background(), req, &cubeboxstore.CubeBox{IP: "127.0.0.1"})
	require.NoError(t, err)
	require.Empty(t, hash, "unavailable custom envd must not certify captured memory")
}

func TestCustomTemplateInitRejectionDoesNotCertifyMemory(t *testing.T) {
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadRequest) })
	req := &pb.RunCubeSandboxRequest{Annotations: map[string]string{runtimeCAEnvKey: testCAEnv}}
	hash, err := l.initTemplateEnvd(context.Background(), req, &cubeboxstore.CubeBox{IP: "127.0.0.1"})
	require.NoError(t, err)
	require.Empty(t, hash)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	hash, err = l.initTemplateEnvd(ctx, req, &cubeboxstore.CubeBox{IP: "127.0.0.1"})
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, hash)
}

func TestInjectedEnvdFailureHasCapabilityWithoutVersion(t *testing.T) {
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadRequest) })
	req := &pb.RunCubeSandboxRequest{Annotations: map[string]string{runtimeCAEnvKey: testCAEnv, constants.MasterAnnotationInjectEnvd: "true"}}
	_, err := l.initTemplateEnvd(context.Background(), req, &cubeboxstore.CubeBox{IP: "127.0.0.1"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), missingEnvdSupportAnnotationDetail)
	_, err = l.initTemplateEnvd(context.Background(), req, nil)
	require.Error(t, err, "missing sandbox cannot certify initialized memory")
}

func TestRuntimeSnapshotEnvdRestoreLifecycle(t *testing.T) {
	storage.SetSnapshotCatalogRootsFor("xfs", t.TempDir())
	t.Cleanup(func() { storage.SetSnapshotCatalogRootsFor("xfs") })
	var calls atomic.Int64
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(http.StatusNoContent) })
	sb := &cubeboxstore.CubeBox{IP: "127.0.0.1"}
	sb.Annotations = map[string]string{constants.MasterAnnotationCreateTimeEnvVars: testCAEnv}
	for _, tc := range []struct {
		name                              string
		memory, override, restart, legacy bool
		wantCalls                         int64
	}{
		{name: "full memory", memory: true},
		{name: "fs only", wantCalls: 1},
		{name: "override", memory: true, override: true, wantCalls: 1},
		{name: "restart", memory: true, restart: true, wantCalls: 1},
		{name: "legacy memory", memory: true, legacy: true, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hash := runtimeSnapshotEnvdInitHash(sb, tc.memory)
			if tc.memory {
				require.Equal(t, envdEnvironmentHash(testCAEnv, ""), hash)
			} else {
				require.Empty(t, hash)
			}
			if tc.legacy {
				hash = ""
			}
			entry := &storage.SnapshotCatalogEntry{SnapshotID: "snap-runtime-envd", SnapshotPath: t.TempDir(), Kind: storage.CatalogKindRuntimeSnapshot, EnvdInitHash: hash}
			require.NoError(t, storage.WriteSnapshotCatalogFor("xfs", entry))
			req := &pb.RunCubeSandboxRequest{InstanceType: "cubebox", Annotations: map[string]string{
				constants.MasterAnnotationAppSnapshotTemplateID: entry.SnapshotID,
				constants.MasterAnnotationStorageBackend:        "xfs",
				constants.MasterAnnotationCreateTimeEnvVars:     testCAEnv,
				constants.MasterAnnotationComponentEnvdVersion:  "0.5.11",
			}}
			if tc.override {
				req.Annotations[constants.MasterAnnotationCreateTimeEnvVars] = `{"SSL_CERT_FILE":""}`
			}
			flow := &workflow.CreateContext{ReqInfo: req, IsRestart: tc.restart}
			if !tc.memory {
				flow.SnapshotMode = snapshotmode.FsOnly
			}
			before := calls.Load()
			require.NoError(t, l.initEnvdForCreate(context.Background(), flow, req, sb))
			require.Equal(t, tc.wantCalls, calls.Load()-before)
		})
	}
	require.Empty(t, runtimeSnapshotEnvdInitHash(nil, true))
	require.Empty(t, runtimeSnapshotEnvdInitHash(&cubeboxstore.CubeBox{}, true))
}

func TestRuntimeEnvUpsertIgnoresNilOverrides(t *testing.T) {
	got := upsertRuntimeEnvs([]*pb.KeyValue{{Key: "USER", Value: "42"}}, nil, &pb.KeyValue{Key: "HOSTNAME", Value: "new"})
	require.Len(t, got, 2)
	require.Equal(t, "42", got[0].Value)
	require.Equal(t, "new", got[1].Value)
}

func TestTemplateEnvdVersionRequiresInitializationEvidence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		ca, injected bool
		hash, want   string
	}{
		{name: "stopped custom daemon", ca: true},
		{name: "initialized custom daemon", ca: true, hash: "proof", want: "0.5.7"},
		{name: "injected daemon", ca: true, injected: true, want: "0.5.7"},
		{name: "CA opt out preserves version", want: "0.5.7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &pb.RunCubeSandboxRequest{Annotations: map[string]string{}}
			if tc.ca {
				req.Annotations[runtimeCAEnvKey] = testCAEnv
			}
			if tc.injected {
				req.Annotations[constants.MasterAnnotationInjectEnvd] = "true"
			}
			require.Equal(t, tc.want, templateEnvdVersion(req, "0.5.7", tc.hash))
			require.Empty(t, templateEnvdVersion(req, "", tc.hash), "never invent a version")
		})
	}
}

func TestEnvdEnvironmentHashPreservesLegacyTokenlessFormat(t *testing.T) {
	env := map[string]string{"SSL_CERT_FILE": "/bundle", "NODE_EXTRA_CA_CERTS": "/bundle"}
	raw, err := json.Marshal(env)
	require.NoError(t, err)
	sum := sha256.Sum256(raw)
	legacy := hex.EncodeToString(sum[:])
	require.Equal(t, legacy, envdEnvironmentHash(testCAEnv, ""),
		"tokenless hash must keep the pre-token env-only format")
	require.Empty(t, envdEnvironmentHash("", ""))
	require.Empty(t, envdEnvironmentHash("{}", ""))
	tokenA := envdEnvironmentHash(testCAEnv, "token-a")
	tokenB := envdEnvironmentHash(testCAEnv, "token-b")
	require.NotEmpty(t, tokenA)
	require.NotEqual(t, legacy, tokenA, "token must change the init proof")
	require.NotEqual(t, tokenA, tokenB, "token rotation must change the init proof")
	require.NotEmpty(t, envdEnvironmentHash("", "token-a"))
	require.NotEqual(t, envdEnvironmentHash("", "token-a"), envdEnvironmentHash("", "token-b"))
}

type envdInitBody struct {
	EnvVars     map[string]string `json:"envVars"`
	AccessToken string            `json:"accessToken"`
}

func newCapturingEnvdInitServer(t *testing.T) (*local, func() []envdInitBody) {
	t.Helper()
	var mu sync.Mutex
	var bodies []envdInitBody
	l := envdTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body envdInitBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode init body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	read := func() []envdInitBody {
		mu.Lock()
		defer mu.Unlock()
		return append([]envdInitBody(nil), bodies...)
	}
	return l, read
}

func TestEnvdInitRequestCarriesAccessToken(t *testing.T) {
	l, readBodies := newCapturingEnvdInitServer(t)
	req := &pb.RunCubeSandboxRequest{InstanceType: "cubebox", Annotations: map[string]string{
		constants.MasterAnnotationCreateTimeEnvVars:    testCAEnv,
		constants.MasterAnnotationEnvdAccessToken:      "envd-token",
		constants.MasterAnnotationComponentEnvdVersion: "0.5.11",
	}}
	flow := &workflow.CreateContext{ReqInfo: req, IsRestart: true}
	require.NoError(t, l.initEnvdForCreate(context.Background(), flow, req, &cubeboxstore.CubeBox{IP: "127.0.0.1"}))
	got := readBodies()
	require.Len(t, got, 1)
	require.Equal(t, "envd-token", got[0].AccessToken)
	require.Equal(t, "/bundle", got[0].EnvVars["SSL_CERT_FILE"])
}

func TestInitTemplateEnvdCaptureCarriesAccessToken(t *testing.T) {
	l, readBodies := newCapturingEnvdInitServer(t)
	req := &pb.RunCubeSandboxRequest{Annotations: map[string]string{
		runtimeCAEnvKey:                           testCAEnv,
		constants.MasterAnnotationInjectEnvd:      "true",
		constants.MasterAnnotationEnvdAccessToken: "capture-token",
	}}
	hash, err := l.initTemplateEnvd(context.Background(), req, &cubeboxstore.CubeBox{IP: "127.0.0.1"})
	require.NoError(t, err)
	require.Equal(t, envdEnvironmentHash(testCAEnv, "capture-token"), hash)
	got := readBodies()
	require.Len(t, got, 1)
	require.Equal(t, "capture-token", got[0].AccessToken)
}

func TestEnvdTokenMismatchForcesReinitOnSnapshotRestore(t *testing.T) {
	storage.SetSnapshotCatalogRootsFor("xfs", t.TempDir())
	t.Cleanup(func() { storage.SetSnapshotCatalogRootsFor("xfs") })
	l, readBodies := newCapturingEnvdInitServer(t)
	sb := &cubeboxstore.CubeBox{IP: "127.0.0.1"}
	entry := &storage.SnapshotCatalogEntry{
		SnapshotID:   "snap-envd-token",
		SnapshotPath: t.TempDir(),
		Kind:         storage.CatalogKindRuntimeSnapshot,
	}
	for _, tc := range []struct {
		name         string
		storedToken  string
		restoreToken string
		wantCalls    int
	}{
		{name: "same token reuses frozen memory", storedToken: "old-token", restoreToken: "old-token", wantCalls: 0},
		{name: "rotated token forces init", storedToken: "old-token", restoreToken: "new-token", wantCalls: 1},
		{name: "legacy tokenless snapshot still matches", storedToken: "", restoreToken: "", wantCalls: 0},
		{name: "token added to legacy snapshot forces init", storedToken: "", restoreToken: "new-token", wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry.EnvdInitHash = envdEnvironmentHash(testCAEnv, tc.storedToken)
			require.NoError(t, storage.WriteSnapshotCatalogFor("xfs", entry))
			req := &pb.RunCubeSandboxRequest{InstanceType: "cubebox", Annotations: map[string]string{
				constants.MasterAnnotationAppSnapshotTemplateID: entry.SnapshotID,
				constants.MasterAnnotationStorageBackend:        "xfs",
				constants.MasterAnnotationCreateTimeEnvVars:     testCAEnv,
				constants.MasterAnnotationComponentEnvdVersion:  "0.5.11",
			}}
			if tc.restoreToken != "" {
				req.Annotations[constants.MasterAnnotationEnvdAccessToken] = tc.restoreToken
			}
			before := len(readBodies())
			flow := &workflow.CreateContext{ReqInfo: req}
			require.NoError(t, l.initEnvdForCreate(context.Background(), flow, req, sb))
			after := readBodies()
			require.Equal(t, tc.wantCalls, len(after)-before)
			if tc.wantCalls == 1 {
				require.Equal(t, tc.restoreToken, after[len(after)-1].AccessToken)
			}
		})
	}
}
