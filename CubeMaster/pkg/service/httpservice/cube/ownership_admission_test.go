// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox"
)

func newDownNode(id, ip string) *node.Node {
	n := &node.Node{
		InsID: id,
		IP:    ip,
		NodeLabels: map[string]string{
			constants.NodeDispositionLabel: constants.NodeDispositionDown,
		},
	}
	n.SetSchedulingDisabled(true)
	return n
}

func callNodeDestroy(t *testing.T, nodeID string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/"+nodeID+"/sandboxes/destroy", nil)
	c.Params = gin.Params{{Key: "node_id", Value: nodeID}}
	handleNodeDestroySandboxes(c)
	return w
}

func callNodeEvacuate(t *testing.T, nodeID string, body any) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	if reader != nil {
		c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/"+nodeID+"/evacuate", reader)
		c.Request.Header.Set("Content-Type", "application/json")
	} else {
		c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/nodes/"+nodeID+"/evacuate", nil)
	}
	c.Params = gin.Params{{Key: "node_id", Value: nodeID}}
	handleNodeEvacuate(c)
	return w
}

func TestHandleNodeDestroySandboxesAdmission(t *testing.T) {
	newOwnershipStores(t)
	restoreCache := localcache.ResetNodeCacheForTest()
	t.Cleanup(restoreCache)

	origGetNode := getAuthoritativeNodeFn
	t.Cleanup(func() { getAuthoritativeNodeFn = origGetNode })

	tests := []struct {
		name       string
		cachedNode *node.Node
		authNode   *node.Node
		authOK     bool
		authErr    error
		wantStatus int
	}{
		{
			name:       "mark_down_allowed_when_localcache_is_stale_healthy",
			cachedNode: &node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: true},
			authNode:   newDownNode("node-a", "10.0.0.1"),
			authOK:     true,
			wantStatus: http.StatusOK,
		},
		{
			name:       "recover_rejected_when_localcache_is_stale_down",
			cachedNode: newDownNode("node-a", "10.0.0.1"),
			authNode:   &node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: true},
			authOK:     true,
			wantStatus: http.StatusConflict,
		},
		{
			name:       "cubeops_error_fails_closed_even_if_localcache_is_down",
			cachedNode: newDownNode("node-a", "10.0.0.1"),
			authErr:    errors.New("cubeops timeout"),
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name:       "cubeops_not_found_returns_404_even_if_localcache_is_down",
			cachedNode: newDownNode("node-a", "10.0.0.1"),
			authOK:     false,
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cachedNode != nil {
				localcache.SetNodeForTest(tc.cachedNode)
			}
			getAuthoritativeNodeFn = func(_ context.Context, nodeID string) (*node.Node, bool, error) {
				require.Equal(t, "node-a", nodeID)
				return tc.authNode, tc.authOK, tc.authErr
			}

			w := callNodeDestroy(t, "node-a")
			require.Equal(t, tc.wantStatus, w.Code, "body=%s", w.Body.String())
		})
	}
}

func TestHandleNodeEvacuateAdmission(t *testing.T) {
	restoreCache := localcache.ResetNodeCacheForTest()
	t.Cleanup(restoreCache)

	origGetNode := getAuthoritativeNodeFn
	origEvac := evacuateNodeFn
	t.Cleanup(func() {
		getAuthoritativeNodeFn = origGetNode
		evacuateNodeFn = origEvac
	})

	t.Run("mark_down_allowed_when_localcache_is_stale_healthy", func(t *testing.T) {
		localcache.SetNodeForTest(&node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: true})
		authSrc := newDownNode("node-a", "10.0.0.1")
		getAuthoritativeNodeFn = func(_ context.Context, nodeID string) (*node.Node, bool, error) {
			require.Equal(t, "node-a", nodeID)
			return authSrc, true, nil
		}
		var gotOpts sandbox.EvacuateOptions
		evacuateNodeFn = func(_ context.Context, opts sandbox.EvacuateOptions) (*sandbox.EvacuateResult, error) {
			gotOpts = opts
			return &sandbox.EvacuateResult{SourceNodeID: opts.SourceNodeID}, nil
		}

		w := callNodeEvacuate(t, "node-a", nodeEvacuateRequest{})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.Same(t, authSrc, gotOpts.SourceNode, "authoritative source node must be passed to EvacuateNode")
	})

	t.Run("recover_rejected_when_localcache_is_stale_down", func(t *testing.T) {
		localcache.SetNodeForTest(newDownNode("node-a", "10.0.0.1"))
		getAuthoritativeNodeFn = func(context.Context, string) (*node.Node, bool, error) {
			return &node.Node{InsID: "node-a", IP: "10.0.0.1", Healthy: true}, true, nil
		}
		evacCalled := false
		evacuateNodeFn = func(context.Context, sandbox.EvacuateOptions) (*sandbox.EvacuateResult, error) {
			evacCalled = true
			return &sandbox.EvacuateResult{}, nil
		}

		w := callNodeEvacuate(t, "node-a", nodeEvacuateRequest{})
		require.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())
		require.False(t, evacCalled)
	})

	t.Run("cubeops_error_fails_closed_even_if_localcache_is_down", func(t *testing.T) {
		localcache.SetNodeForTest(newDownNode("node-a", "10.0.0.1"))
		getAuthoritativeNodeFn = func(context.Context, string) (*node.Node, bool, error) {
			return nil, false, errors.New("cubeops unreachable")
		}
		evacCalled := false
		evacuateNodeFn = func(context.Context, sandbox.EvacuateOptions) (*sandbox.EvacuateResult, error) {
			evacCalled = true
			return &sandbox.EvacuateResult{}, nil
		}

		w := callNodeEvacuate(t, "node-a", nodeEvacuateRequest{})
		require.Equal(t, http.StatusServiceUnavailable, w.Code, "body=%s", w.Body.String())
		require.False(t, evacCalled)
	})

	t.Run("cubeops_not_found_rejected_even_if_localcache_is_down", func(t *testing.T) {
		localcache.SetNodeForTest(newDownNode("node-a", "10.0.0.1"))
		getAuthoritativeNodeFn = func(context.Context, string) (*node.Node, bool, error) {
			return nil, false, nil
		}
		evacCalled := false
		evacuateNodeFn = func(context.Context, sandbox.EvacuateOptions) (*sandbox.EvacuateResult, error) {
			evacCalled = true
			return &sandbox.EvacuateResult{}, nil
		}

		w := callNodeEvacuate(t, "node-a", nodeEvacuateRequest{})
		require.Equal(t, http.StatusConflict, w.Code, "body=%s", w.Body.String())
		require.False(t, evacCalled)
	})

	t.Run("dry_run_skips_authoritative_lookup", func(t *testing.T) {
		lookupCalled := false
		getAuthoritativeNodeFn = func(context.Context, string) (*node.Node, bool, error) {
			lookupCalled = true
			return nil, false, errors.New("should not be called")
		}
		var gotOpts sandbox.EvacuateOptions
		evacuateNodeFn = func(_ context.Context, opts sandbox.EvacuateOptions) (*sandbox.EvacuateResult, error) {
			gotOpts = opts
			return &sandbox.EvacuateResult{SourceNodeID: opts.SourceNodeID, DryRun: opts.DryRun}, nil
		}

		w := callNodeEvacuate(t, "node-a", nodeEvacuateRequest{DryRun: true})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.False(t, lookupCalled)
		require.True(t, gotOpts.DryRun)
		require.Nil(t, gotOpts.SourceNode)
	})
}
