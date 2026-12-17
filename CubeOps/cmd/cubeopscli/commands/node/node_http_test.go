// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"encoding/json"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/urfave/cli"
)

// stubServer starts an httptest.Server returning the given status + body.
func stubServer(t *testing.T, status int, body interface{}) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status >= 400 {
			http.Error(w, body.(string), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		data, _ := json.Marshal(body)
		_, _ = w.Write(data)
	}))
}

// setupStubServer starts a test server. Returns the server, host, and port
// for the --address/--port flags; actions initialize the package globals from
// the CLI context themselves.
func setupStubServer(t *testing.T, status int, body interface{}) (*httptest.Server, string, string) {
	t.Helper()
	srv := stubServer(t, status, body)
	host, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	return srv, host, p
}

// newCommandContext builds a cli.Context with global + command flags set.
func newCommandContext(t *testing.T, name string, cmdFlags []cli.Flag, address, portVal string, args []string) *cli.Context {
	t.Helper()
	set := flag.NewFlagSet(name, flag.ContinueOnError)
	for _, f := range append(globalFlags(), cmdFlags...) {
		f.Apply(set)
	}
	if err := set.Parse(args); err != nil {
		t.Fatalf("parse args: %v", err)
	}
	_ = set.Set("address", address)
	_ = set.Set("port", portVal)
	app := cli.NewApp()
	app.Flags = globalFlags()
	return cli.NewContext(app, set, nil)
}

var listFlags = []cli.Flag{
	cli.BoolFlag{Name: "json"},
	cli.StringFlag{Name: "hostid"},
	cli.BoolFlag{Name: "score-only"},
	cli.StringFlag{Name: "machine-type"},
	cli.BoolFlag{Name: "unassigned-machine-type"},
}

// capturedRequest records the method, path, query and JSON body of the last
// request, plus how many requests the server received.
type capturedRequest struct {
	method string
	hits   int
	path   string
	query  url.Values
	body   map[string]any
}

// setupCaptureServer starts a stub server that records request details and
// returns body. It does not touch the package globals; callers must build a
// CLI context so the action initializes them.
func setupCaptureServer(t *testing.T, body interface{}) (*httptest.Server, *capturedRequest, string, string) {
	t.Helper()
	cap := &capturedRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap.hits++
		cap.method = r.Method
		cap.path = r.URL.Path
		cap.query = r.URL.Query()
		if r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &cap.body)
		}
		w.Header().Set("Content-Type", "application/json")
		data, _ := json.Marshal(body)
		_, _ = w.Write(data)
	}))
	host, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	return srv, cap, host, p
}

var isolateFlags = []cli.Flag{cli.BoolFlag{Name: "json"}}

func TestListAction_JSON(t *testing.T) {
	srv, h, p := setupStubServer(t, 200, sampleSchedulerNodes())
	defer srv.Close()
	ctx := newCommandContext(t, "list", listFlags, h, p, []string{"--json"})
	assert.NoError(t, listAction(ctx))
}

func TestListAction_TableOutput(t *testing.T) {
	srv, h, p := setupStubServer(t, 200, sampleSchedulerNodes())
	defer srv.Close()
	ctx := newCommandContext(t, "list", listFlags, h, p, nil)
	out := captureStdout(t, func() { assert.NoError(t, listAction(ctx)) })
	assert.Contains(t, out, "node-1")
	assert.Contains(t, out, "node-2")
}

func TestListAction_HostID(t *testing.T) {
	srv, h, p := setupStubServer(t, 200, sampleSchedulerNodes()[0])
	defer srv.Close()
	ctx := newCommandContext(t, "list", listFlags, h, p, []string{"--hostid", "node-1"})
	assert.NoError(t, listAction(ctx))
}

func TestListAction_HTTPError(t *testing.T) {
	srv, h, p := setupStubServer(t, 500, "internal error")
	defer srv.Close()
	ctx := newCommandContext(t, "list", listFlags, h, p, nil)
	err := listAction(ctx)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "500")
}

func TestListAction_ScoreOnlySendsMachineType(t *testing.T) {
	body := []*model.SchedulerNode{{InsID: "node-1", Score: 0.5}}
	srv, cap, h, p := setupCaptureServer(t, body)
	defer srv.Close()
	ctx := newCommandContext(t, "list", listFlags, h, p,
		[]string{"--score-only", "--machine-type", "intel-k66", "--json"})

	var err error
	out := captureStdout(t, func() { err = listAction(ctx) })
	assert.NoError(t, err)
	assert.Equal(t, "true", cap.query.Get("score_only"))
	assert.Equal(t, "intel-k66", cap.query.Get("machineType"))
	// The score view has no NodeLabels: it must not be filtered again locally.
	assert.Contains(t, out, "node-1")
}

func TestListAction_ScoreOnlyUnassignedSendsMachineType(t *testing.T) {
	body := []*model.SchedulerNode{{InsID: "node-2", Score: 0.25}}
	srv, cap, h, p := setupCaptureServer(t, body)
	defer srv.Close()
	ctx := newCommandContext(t, "list", listFlags, h, p,
		[]string{"--score-only", "--unassigned-machine-type", "--json"})

	var err error
	out := captureStdout(t, func() { err = listAction(ctx) })
	assert.NoError(t, err)
	assert.Equal(t, model.MachineTypeUnassigned, cap.query.Get("machineType"))
	assert.Contains(t, out, "node-2")
}

func TestListAction_HostIDWithMachineTypeUsesIDsListAndKeepsScore(t *testing.T) {
	body := []*model.SchedulerNode{{InsID: "node-1", Score: 0.42}}
	srv, cap, h, p := setupCaptureServer(t, body)
	defer srv.Close()
	ctx := newCommandContext(t, "list", listFlags, h, p,
		[]string{"--hostid", "node-1", "--score-only", "--machine-type", "intel-k66", "--json"})

	var err error
	out := captureStdout(t, func() { err = listAction(ctx) })
	assert.NoError(t, err)
	assert.Equal(t, "/internal/v1/nodes", cap.path)
	assert.Equal(t, "node-1", cap.query.Get("ids"))
	assert.Equal(t, "intel-k66", cap.query.Get("machineType"))
	assert.Equal(t, "true", cap.query.Get("score_only"))

	var got []*model.SchedulerNode
	assert.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Len(t, got, 1)
	assert.Equal(t, 0.42, got[0].Score)
}

func TestListAction_HostIDWithoutFilterStillUsesGetNode(t *testing.T) {
	body := &model.SchedulerNode{InsID: "node-1", Score: 0.42}
	srv, cap, h, p := setupCaptureServer(t, body)
	defer srv.Close()
	ctx := newCommandContext(t, "list", listFlags, h, p, []string{"--hostid", "node-1", "--score-only"})

	var err error
	captureStdout(t, func() { err = listAction(ctx) })
	assert.NoError(t, err)
	assert.Equal(t, "/internal/v1/nodes/node-1", cap.path)
	assert.Equal(t, "true", cap.query.Get("score_only"))
}

func TestListAction_MachineTypeFlagsConflictBeforeRequest(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	host, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	serverList = []string{host}
	port = p
	ctx := newCommandContext(t, "list", listFlags, host, p,
		[]string{"--machine-type", "intel-k66", "--unassigned-machine-type"})

	err := listAction(ctx)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "use only one of")
	assert.Zero(t, hits)
}

func TestIsolate_Success(t *testing.T) {
	snap := &model.NodeSnapshot{NodeID: "node-1", SchedulingDisabled: true}
	srv, h, p := setupStubServer(t, 200, snap)
	defer srv.Close()
	ctx := newCommandContext(t, "isolate", isolateFlags, h, p, []string{"node-1"})
	out := captureStdout(t, func() { assert.NoError(t, doIsolation(ctx, http.MethodPut)) })
	assert.Contains(t, out, "node-1")
	assert.Contains(t, out, "isolated")
	assert.Contains(t, out, "scheduling_disabled=true")
}

func TestUnisolate_Success(t *testing.T) {
	snap := &model.NodeSnapshot{NodeID: "node-1", SchedulingDisabled: false}
	srv, h, p := setupStubServer(t, 200, snap)
	defer srv.Close()
	ctx := newCommandContext(t, "unisolate", isolateFlags, h, p, []string{"node-1"})
	out := captureStdout(t, func() { assert.NoError(t, doIsolation(ctx, http.MethodDelete)) })
	assert.Contains(t, out, "node-1")
	assert.Contains(t, out, "unisolated")
	assert.Contains(t, out, "scheduling_disabled=false")
}

func TestIsolate_NoArgs(t *testing.T) {
	ctx := newCommandContext(t, "isolate", isolateFlags, "127.0.0.1", "3010", nil)
	err := doIsolation(ctx, http.MethodPut)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "node id is required")
}

func TestIsolate_HTTPError(t *testing.T) {
	srv, h, p := setupStubServer(t, 500, "internal error")
	defer srv.Close()
	ctx := newCommandContext(t, "isolate", isolateFlags, h, p, []string{"node-1"})
	err := doIsolation(ctx, http.MethodPut)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "node-1")
	assert.Contains(t, err.Error(), "500")
}

func TestIsolate_MultiNode(t *testing.T) {
	snap := &model.NodeSnapshot{NodeID: "node-1", SchedulingDisabled: true}
	srv, h, p := setupStubServer(t, 200, snap)
	defer srv.Close()
	ctx := newCommandContext(t, "isolate", isolateFlags, h, p, []string{"node-1", "node-2"})
	assert.NoError(t, doIsolation(ctx, http.MethodPut))
}

func TestDoHttpReq_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer srv.Close()
	ctx := newCommandContext(t, "test", nil, "127.0.0.1", "3010", []string{"--timeout", "50ms"})
	err := doHttpReq(ctx, srv.URL+"/x", http.MethodGet, "req-1", nil, nil)
	assert.Error(t, err)
}

func TestDoHttpReq_EmptyBody(t *testing.T) {
	srv, h, p := setupStubServer(t, 200, map[string]string{"ok": "1"})
	defer srv.Close()
	ctx := newCommandContext(t, "test", nil, h, p, nil)
	var rsp map[string]string
	err := doHttpReq(ctx, srv.URL+"/x", http.MethodGet, "req-1", nil, &rsp)
	assert.NoError(t, err)
	assert.Equal(t, "1", rsp["ok"])
}

func TestDeleteAction_MultiNodeErrorOnce(t *testing.T) {
	srv, h, p := setupStubServer(t, 500, "internal error")
	defer srv.Close()
	ctx := newCommandContext(t, "delete", []cli.Flag{cli.BoolFlag{Name: "force"}}, h, p, []string{"node-1", "node-2"})

	var err error
	stderr := captureStderr(t, func() { err = deleteAction(ctx) })
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "delete failed: node-1")
	assert.Contains(t, err.Error(), "delete failed: node-2")
	assert.Empty(t, stderr)
}

// TestMarkDownSendsNoOverrides verifies mark-down posts to the down endpoint
// with no body: the absent label is the only precondition.
func TestMarkDownSendsNoOverrides(t *testing.T) {
	srv, cap, h, p := setupCaptureServer(t, map[string]any{"node_id": "node-1", "state": "down"})
	defer srv.Close()
	flags := []cli.Flag{cli.BoolFlag{Name: "json"}}
	ctx := newCommandContext(t, "mark-down", flags, h, p, []string{"node-1"})

	var err error
	captureStdout(t, func() { err = dispositionMarkDownAction(ctx) })
	assert.NoError(t, err)
	assert.Equal(t, "/internal/v1/nodes/node-1/down", cap.path)
	assert.Nil(t, cap.body)
}

// TestDispositionActionsInitializeHTTPFromContext is the regression test for
// the port-loss bug: each action must read --port from the CLI context before
// building its URL. The globals are reset to simulate a fresh process.
func TestDispositionActionsInitializeHTTPFromContext(t *testing.T) {
	jsonFlag := cli.BoolFlag{Name: "json"}
	sandboxFlag := cli.StringSliceFlag{Name: "sandbox"}

	cases := []struct {
		name   string
		flags  []cli.Flag
		args   []string
		path   string
		action func(*cli.Context) error
	}{
		{"recover", []cli.Flag{jsonFlag}, []string{"node-1"}, "/internal/v1/nodes/node-1/recovery", dispositionRecoverAction},
		{"mark-down", []cli.Flag{jsonFlag}, []string{"node-1"}, "/internal/v1/nodes/node-1/down", dispositionMarkDownAction},
		{"destroy-sandboxes", []cli.Flag{sandboxFlag, jsonFlag}, []string{"node-1"}, "/internal/v1/nodes/node-1/sandboxes/destroy", dispositionDestroyAction},
		{"evacuate", []cli.Flag{cli.BoolFlag{Name: "confirm-host-down"}, cli.BoolFlag{Name: "dry-run"}, sandboxFlag, jsonFlag}, []string{"--dry-run", "node-1"}, "/internal/v1/nodes/node-1/evacuations", dispositionEvacuateAction},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, cap, h, p := setupCaptureServer(t, map[string]any{"node_id": "node-1"})
			defer srv.Close()

			// Simulate a fresh process: package globals must not leak in.
			serverList = nil
			port = ""

			ctx := newCommandContext(t, tc.name, tc.flags, h, p, tc.args)
			var err error
			captureStdout(t, func() { err = tc.action(ctx) })

			assert.NoError(t, err)
			assert.Equal(t, 1, cap.hits)
			assert.Equal(t, http.MethodPost, cap.method)
			assert.Equal(t, tc.path, cap.path)
			assert.Equal(t, p, port)
		})
	}
}

var deleteFlags = []cli.Flag{
	cli.BoolFlag{Name: "force"},
	cli.BoolFlag{Name: "dry-run"},
	cli.BoolFlag{Name: "json"},
}

func TestDeleteDryRun_TableSuccess(t *testing.T) {
	body := map[string]any{
		"node_id": "node-1", "isolated": true, "can_delete": true,
		"live_sandboxes": 0, "sandbox_specs": 0, "pause_snapshots": 0,
		"snapshot_runtime_refs": 0, "uploading_snapshots": 0, "jfs_staging_blocks": 0,
	}
	srv, cap, h, p := setupCaptureServer(t, body)
	defer srv.Close()
	ctx := newCommandContext(t, "delete", deleteFlags, h, p, []string{"--dry-run", "node-1"})

	var err error
	out := captureStdout(t, func() { err = deleteAction(ctx) })
	assert.NoError(t, err)
	assert.Equal(t, http.MethodGet, cap.method)
	assert.Equal(t, "/internal/v1/nodes/node-1/delete-check", cap.path)
	assert.Contains(t, out, "CAN_DELETE")
	assert.Contains(t, out, "UPLOADING_SNAPSHOTS")
	assert.Contains(t, out, "JFS_STAGING_BLOCKS")
	assert.Contains(t, out, "node-1")
}

func TestDeleteDryRun_BlockedReturnsError(t *testing.T) {
	body := map[string]any{
		"node_id": "node-1", "isolated": true, "can_delete": false,
		"live_sandboxes": 1, "sandbox_specs": 2, "pause_snapshots": 3,
		"snapshot_runtime_refs": 4, "uploading_snapshots": 5, "jfs_staging_blocks": 6,
	}
	srv, cap, h, p := setupCaptureServer(t, body)
	defer srv.Close()
	ctx := newCommandContext(t, "delete", deleteFlags, h, p, []string{"--dry-run", "node-1"})

	var err error
	out := captureStdout(t, func() { err = deleteAction(ctx) })
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be deleted")
	assert.Contains(t, err.Error(), "uploading_snapshots=5")
	assert.Contains(t, err.Error(), "jfs_staging_blocks=6")
	assert.Equal(t, http.MethodGet, cap.method)
	assert.Equal(t, "/internal/v1/nodes/node-1/delete-check", cap.path)
	assert.Contains(t, out, "node-1")
}

func TestDeleteDryRun_AllQueriesFailNoTable(t *testing.T) {
	srv, h, p := setupStubServer(t, 500, "internal error")
	defer srv.Close()
	ctx := newCommandContext(t, "delete", deleteFlags, h, p, []string{"--dry-run", "node-1"})

	var err error
	out := captureStdout(t, func() { err = deleteAction(ctx) })
	assert.Error(t, err)
	assert.Empty(t, out)
}

func TestDeleteDryRun_JSON(t *testing.T) {
	body := map[string]any{
		"node_id": "node-1", "isolated": true, "can_delete": true,
		"uploading_snapshots": 0, "jfs_staging_blocks": 0,
	}
	srv, _, h, p := setupCaptureServer(t, body)
	defer srv.Close()
	ctx := newCommandContext(t, "delete", deleteFlags, h, p, []string{"--dry-run", "--json", "node-1"})

	var err error
	out := captureStdout(t, func() { err = deleteAction(ctx) })
	assert.NoError(t, err)
	var views []map[string]any
	assert.NoError(t, json.Unmarshal([]byte(out), &views))
	if assert.Len(t, views, 1) {
		assert.Equal(t, "node-1", views[0]["node_id"])
		assert.Equal(t, true, views[0]["can_delete"])
	}
}
