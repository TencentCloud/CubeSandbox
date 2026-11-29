// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	cubeconfig "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/config"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/ret"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/tinyvm/sandswapclient"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// fakeTinyvmNet records what the runtime does to the node's addresses.
type fakeTinyvmNet struct {
	mu      sync.Mutex
	ensured int
	addrs   map[string]int // ip -> times added live
}

func (f *fakeTinyvmNet) EnsureDevice() error { f.mu.Lock(); f.ensured++; f.mu.Unlock(); return nil }
func (f *fakeTinyvmNet) AddAddress(ip string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addrs == nil {
		f.addrs = map[string]int{}
	}
	f.addrs[ip]++
	return nil
}
func (f *fakeTinyvmNet) DelAddress(ip string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.addrs, ip)
	return nil
}
func (f *fakeTinyvmNet) has(ip string) bool { f.mu.Lock(); defer f.mu.Unlock(); return f.addrs[ip] > 0 }

// fakeGateway is the Sandswap human API: it mints agents and SandFS ids and
// records every call so a test can assert the exact control traffic.
type fakeGateway struct {
	mu       sync.Mutex
	sandfsN  int
	failAt   string   // "agent" or "sandfs": fail that creation
	agents   []string // created agent ids
	deleted  []string // "sandfs:<id>" / "agent:<id>" in call order
	sandfsIn []map[string]any
	srv      *httptest.Server
}

func newFakeGateway(t *testing.T) *fakeGateway {
	g := &fakeGateway{}
	mux := http.NewServeMux()
	mux.HandleFunc("/human/agent", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if g.failAt == "agent" {
			http.Error(w, `{"error":"no agents"}`, http.StatusInternalServerError)
			return
		}
		id := fmt.Sprintf("agent-%d", len(g.agents)+1)
		g.agents = append(g.agents, id)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"agent_id": id, "api_key": "key-" + id, "name": "n",
		})
	})
	mux.HandleFunc("/human/agent/", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if r.Method != http.MethodDelete {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		g.deleted = append(g.deleted, "agent:"+strings.TrimPrefix(r.URL.Path, "/human/agent/"))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/human/sandfs", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		g.sandfsIn = append(g.sandfsIn, body)
		if g.failAt == "sandfs" {
			http.Error(w, `{"error":"no space"}`, http.StatusInternalServerError)
			return
		}
		g.sandfsN++
		_ = json.NewEncoder(w).Encode(map[string]string{
			"sandfs_id": fmt.Sprintf("sandfs-%d", g.sandfsN), "pull_status": "cached",
		})
	})
	mux.HandleFunc("/human/sandfs/", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if r.Method != http.MethodDelete {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		g.deleted = append(g.deleted, "sandfs:"+strings.TrimPrefix(r.URL.Path, "/human/sandfs/"))
		w.WriteHeader(http.StatusNoContent)
	})
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

// newTinyvmTestRuntime wires a runtime over the fake gateway, fake node
// network and the test cubebox manager.
func newTinyvmTestRuntime(t *testing.T, g *fakeGateway, net *fakeTinyvmNet, mgr *fakeCubeboxAPI) (*tinyvmRuntime, *local) {
	t.Helper()
	cfg := TinyVMConfig{
		Enabled:     true,
		HumanURL:    g.srv.URL,
		SandboxCIDR: "198.18.0.0/29", // six usable addresses: exhaustion is testable
		Device:      "cube-tinyvm-test0",
	}
	pool, err := newTinyvmIPPool(cfg.SandboxCIDR)
	require.NoError(t, err)
	rt := &tinyvmRuntime{
		cfg:    cfg,
		client: sandswapclient.New(g.srv.URL, ""),
		pool:   pool,
		net:    net,
		now:    time.Now,
	}
	l := &local{
		cubeboxManger: mgr,
		config: &CubeConfig{
			DefaultRuntimeName: cubeboxstore.TinyVMRuntimeHandler,
			Runtimes: map[string]cubeconfig.Runtime{
				cubeboxstore.TinyVMRuntimeHandler: {Type: tinyvmRuntimeType},
			},
		},
	}
	rt.mgr = l
	return rt, l
}

func tinyvmCreateContext(sandboxID, template string) *workflow.CreateContext {
	req := &cubebox.RunCubeSandboxRequest{
		InstanceType: "cubebox",
		Containers:   []*cubebox.ContainerConfig{{Name: "main", Id: sandboxID}},
		Annotations: map[string]string{
			constants.MasterAnnotationAppSnapshotTemplateID: "tpl-tinyvm",
			AnnotationTinyVMSandswapTemplate:                template,
		},
		Labels:         map[string]string{"team": "a"},
		RuntimeHandler: cubeboxstore.TinyVMRuntimeHandler,
	}
	return &workflow.CreateContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: sandboxID},
		ReqInfo:          req,
	}
}

func TestTinyvmIPPoolAllocatesUniqueAddressesAndReusesReleasedOnes(t *testing.T) {
	pool, err := newTinyvmIPPool("198.18.0.0/29")
	require.NoError(t, err)

	seen := map[string]bool{}
	var got []string
	for i := 0; i < 6; i++ {
		ip, err := pool.Allocate()
		require.NoError(t, err, "allocation %d", i)
		require.False(t, seen[ip], "address %s handed out twice", ip)
		seen[ip] = true
		got = append(got, ip)
	}
	assert.Equal(t, "198.18.0.1", got[0])
	assert.Equal(t, "198.18.0.6", got[5])

	_, err = pool.Allocate()
	require.Error(t, err, "a /29 has six usable addresses")

	pool.Release(got[2])
	again, err := pool.Allocate()
	require.NoError(t, err)
	assert.Equal(t, got[2], again, "a released address is reused")
}

func TestTinyvmIPPoolMarkAndBounds(t *testing.T) {
	pool, err := newTinyvmIPPool("198.18.0.0/24")
	require.NoError(t, err)
	assert.True(t, pool.Mark("198.18.0.7"))
	assert.False(t, pool.Mark("198.18.0.0"), "the network address is not a host")
	assert.False(t, pool.Mark("198.18.0.255"), "the broadcast address is not a host")
	assert.False(t, pool.Mark("10.0.0.1"), "outside the range")
	assert.False(t, pool.Mark("not-an-ip"))

	for _, bad := range []string{"", "198.18.0.1", "198.18.0.0/33", "fd00::/64", "198.18.0.0/31"} {
		_, err := newTinyvmIPPool(bad)
		assert.Error(t, err, "cidr %q", bad)
	}
}

func TestTinyvmCreateRecordsARunningSandboxAndItsBinding(t *testing.T) {
	g := newFakeGateway(t)
	net := &fakeTinyvmNet{}
	mgr := &fakeCubeboxAPI{}
	rt, _ := newTinyvmTestRuntime(t, g, net, mgr)

	opts := tinyvmCreateContext("sb-one", "p0:v1")
	err := rt.Create(context.Background(), opts)
	require.NoError(t, err)

	sb := mgr.cb
	require.NotNil(t, sb, "the sandbox must be persisted")
	assert.True(t, sb.IsTinyVM())
	assert.Equal(t, cubeboxstore.TinyVMRuntimeHandler, sb.RuntimeHandler)
	assert.Equal(t, tinyvmRuntimeType, sb.OciRuntime.Type)
	assert.Equal(t, "198.18.0.1", sb.IP)
	assert.Equal(t, "a", sb.Labels["team"], "request labels are kept")

	// The stored status is what List reports: running, with nothing behind it.
	assert.Equal(t, cubebox.ContainerState_CONTAINER_RUNNING, sb.MainStatus().Get().State())

	b := sb.TinyVM
	require.NotNil(t, b)
	assert.Equal(t, "sandfs-1", b.SandfsID)
	assert.Equal(t, "agent-1", b.AgentID)
	assert.Equal(t, "key-agent-1", b.APIKey)
	assert.Equal(t, "p0:v1", b.SandswapTemplate)
	assert.Equal(t, "tpl-tinyvm", b.TemplateID)

	// The address is on the node and reported where CubeMaster reads it.
	assert.True(t, net.has("198.18.0.1"))
	require.NotNil(t, opts.NetworkInfo, "CubeMaster takes the sandbox address from the network provider")
	assert.Equal(t, "198.18.0.1", opts.NetworkInfo.SandboxIP())
	assert.Empty(t, opts.NetworkInfo.AllocatedPorts(), "no port mapping: one shared host port would collide in route ownership")

	// The gateway saw exactly the control plane this runtime owns.
	require.Len(t, g.sandfsIn, 1)
	assert.Equal(t, "agent-1", g.sandfsIn[0]["agent_id"])
	assert.Equal(t, "p0:v1", g.sandfsIn[0]["template"])
	assert.Equal(t, "overlay", g.sandfsIn[0]["mode"])
}

func TestTinyvmCreateWithoutTemplateAnnotationIsRefused(t *testing.T) {
	g := newFakeGateway(t)
	mgr := &fakeCubeboxAPI{}
	rt, _ := newTinyvmTestRuntime(t, g, &fakeTinyvmNet{}, mgr)

	opts := tinyvmCreateContext("sb-notpl", "p0:v1")
	delete(opts.ReqInfo.Annotations, AnnotationTinyVMSandswapTemplate)
	err := rt.Create(context.Background(), opts)

	status, ok := ret.FromError(err)
	require.True(t, ok, "a refused create returns a ret error, got %v", err)
	assert.Equal(t, errorcode.ErrorCode_InvalidParamFormat, status.Code())
	assert.Nil(t, mgr.cb)
	assert.Empty(t, g.agents, "nothing is created on the gateway")
}

func TestTinyvmCreateRollsBackWhenSandfsCreationFails(t *testing.T) {
	g := newFakeGateway(t)
	g.failAt = "sandfs"
	net := &fakeTinyvmNet{}
	mgr := &fakeCubeboxAPI{}
	rt, _ := newTinyvmTestRuntime(t, g, net, mgr)

	err := rt.Create(context.Background(), tinyvmCreateContext("sb-fail", "p0:v1"))
	require.Error(t, err)

	assert.Nil(t, mgr.cb, "a failed create persists nothing")
	assert.Empty(t, net.addrs, "the address is taken back off the node")
	assert.Equal(t, []string{"agent:agent-1"}, g.deleted, "the agent created before the failure is removed")
	assert.Len(t, g.agents, 1, "the agent was created and then rolled back")

	// The released address is reusable: the rollback returned it to the pool.
	ip, err := rt.pool.Allocate()
	require.NoError(t, err)
	assert.Equal(t, "198.18.0.1", ip)
}

func TestTinyvmCreateFailsWhenAddressesAreExhausted(t *testing.T) {
	g := newFakeGateway(t)
	mgr := &fakeCubeboxAPI{}
	rt, _ := newTinyvmTestRuntime(t, g, &fakeTinyvmNet{}, mgr)
	for i := 0; i < 6; i++ {
		require.NoError(t, rt.Create(context.Background(), tinyvmCreateContext(fmt.Sprintf("sb-%d", i), "p0:v1")))
	}
	err := rt.Create(context.Background(), tinyvmCreateContext("sb-7", "p0:v1"))
	require.Error(t, err)
	status, ok := ret.FromError(err)
	require.True(t, ok)
	assert.Equal(t, errorcode.ErrorCode_NoSpaceLeftOnDevice, status.Code())
	assert.Len(t, g.deleted, 2, "the seventh sandbox's agent and SandFS are rolled back")
}

func TestTinyvmDestroyRemovesSandfsAgentAndAddressAndIsIdempotent(t *testing.T) {
	g := newFakeGateway(t)
	net := &fakeTinyvmNet{}
	mgr := &fakeCubeboxAPI{}
	rt, _ := newTinyvmTestRuntime(t, g, net, mgr)
	require.NoError(t, rt.Create(context.Background(), tinyvmCreateContext("sb-del", "p0:v1")))
	createdIP := mgr.cb.IP

	// Destroy marks the row as user-deleted first, as the service does.
	now := time.Now()
	mgr.cb.UserMarkDeletedTime = &now
	err := rt.Destroy(context.Background(), &workflow.DestroyContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: "sb-del"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"sandfs:sandfs-1", "agent:agent-1"}, g.deleted)
	assert.False(t, net.has(createdIP), "the address leaves the node")

	// A repeated destroy (the record is gone) is a no-op, not an error.
	mgr.cb = nil
	err = rt.Destroy(context.Background(), &workflow.DestroyContext{
		BaseWorkflowInfo: workflow.BaseWorkflowInfo{SandboxID: "sb-del"},
	})
	require.NoError(t, err)
	assert.Len(t, g.deleted, 2, "a repeated destroy calls the gateway nothing further")
}

func TestTinyvmRecoverRestoresExistingAddresses(t *testing.T) {
	g := newFakeGateway(t)
	net := &fakeTinyvmNet{}
	mgr := &fakeCubeboxAPI{}
	rt, _ := newTinyvmTestRuntime(t, g, net, mgr)

	existing := &cubeboxstore.CubeBox{
		Metadata:       cubeboxstore.Metadata{ID: "sb-old"},
		RuntimeHandler: cubeboxstore.TinyVMRuntimeHandler,
		IP:             "198.18.0.4",
		TinyVM:         &cubeboxstore.TinyVMBinding{SandfsID: "sandfs-9", AgentID: "agent-9"},
	}
	rt.recover(context.Background(), []*cubeboxstore.CubeBox{existing})

	assert.True(t, net.has("198.18.0.4"), "the existing address is put back on the node")
	ip, err := rt.pool.Allocate()
	require.NoError(t, err)
	assert.NotEqual(t, "198.18.0.4", ip, "a live sandbox's address is not handed out again")
}

func TestTinyvmDisabledRuntimeRefusesToCreate(t *testing.T) {
	rt, err := newTinyvmRuntime(&local{}, TinyVMConfig{})
	require.NoError(t, err)
	assert.False(t, rt.enabled())
	err = rt.Create(context.Background(), tinyvmCreateContext("sb-off", "p0:v1"))
	require.Error(t, err)
}

func TestTinyvmServeBinding(t *testing.T) {
	g := newFakeGateway(t)
	mgr := &fakeCubeboxAPI{}
	rt, _ := newTinyvmTestRuntime(t, g, &fakeTinyvmNet{}, mgr)
	require.NoError(t, rt.Create(context.Background(), tinyvmCreateContext("sb-bind", "p0:v1")))

	rec := httptest.NewRecorder()
	rt.ServeBinding(rec, httptest.NewRequest(http.MethodGet, "/tinyvm/binding/sb-bind", nil), "sb-bind")
	require.Equal(t, http.StatusOK, rec.Code)
	var out map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Equal(t, "sandfs-1", out["sandfs_id"])
	assert.Equal(t, "agent-1", out["agent_id"])
	assert.Equal(t, "key-agent-1", out["api_key"], "the facade gets the key, from this local socket only")
	assert.Equal(t, "49983", out["facade_port"])

	rec = httptest.NewRecorder()
	rt.ServeBinding(rec, httptest.NewRequest(http.MethodGet, "/tinyvm/binding/nope", nil), "nope")
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec = httptest.NewRecorder()
	rt.ServeBinding(rec, httptest.NewRequest(http.MethodPost, "/tinyvm/binding/sb-bind", nil), "sb-bind")
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestIsTinyVMRequestSelectsByRuntimeHandler(t *testing.T) {
	assert.True(t, isTinyVMRequest(&cubebox.RunCubeSandboxRequest{RuntimeHandler: "tinyvm"}))
	assert.True(t, isTinyVMRequest(&cubebox.RunCubeSandboxRequest{RuntimeHandler: " tinyvm "}))
	assert.False(t, isTinyVMRequest(&cubebox.RunCubeSandboxRequest{RuntimeHandler: "runc"}))
	assert.False(t, isTinyVMRequest(&cubebox.RunCubeSandboxRequest{}))
	assert.False(t, isTinyVMRequest(nil))
}

// The sandbox a tinyvm Create leaves behind must look like a running
// sandbox to the existing List conversion, without any task behind it.
func TestTinyvmSandboxListsAsRunning(t *testing.T) {
	g := newFakeGateway(t)
	mgr := &fakeCubeboxAPI{}
	rt, _ := newTinyvmTestRuntime(t, g, &fakeTinyvmNet{}, mgr)
	require.NoError(t, rt.Create(context.Background(), tinyvmCreateContext("sb-list", "p0:v1")))
	out := toGRPCCubeBox(mgr.cb, &cubebox.ListCubeSandboxOption{})
	require.NotNil(t, out)
	assert.Equal(t, "sb-list", out.GetId())
	require.Len(t, out.Containers, 1)
	assert.Equal(t, cubebox.ContainerState_CONTAINER_RUNNING, out.Containers[0].State)
	assert.Empty(t, out.PausedAt, "a tinyvm sandbox is never paused")
}
