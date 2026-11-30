// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package statusclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Client{base: srv.URL, http: srv.Client()}
}

func TestCheckOwnershipBatch(t *testing.T) {
	var got OwnershipBatchRequest
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/internal/v1/sandbox-ownership/batch", r.URL.Path)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		_ = json.NewEncoder(w).Encode(OwnershipBatchResponse{Items: []OwnershipVerdict{
			{SandboxID: "sb-a", Verdict: VerdictOwned},
			{SandboxID: "sb-b", Verdict: VerdictRevoked, Reason: "moved"},
		}})
	})

	rsp, err := c.CheckOwnership(context.Background(), "node-a", []OwnershipItem{{SandboxID: "sb-a"}, {SandboxID: "sb-b", OwnerEpoch: 2}})
	require.NoError(t, err)
	require.Equal(t, "node-a", got.NodeID)
	require.Len(t, got.Items, 2)
	require.Equal(t, int64(2), got.Items[1].OwnerEpoch)
	require.Len(t, rsp.Items, 2)
	require.Equal(t, VerdictRevoked, rsp.Items[1].Verdict)
}

func TestCheckOwnershipUnsupportedOn404(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	_, err := c.CheckOwnership(context.Background(), "node-a", []OwnershipItem{{SandboxID: "sb"}})
	require.True(t, errors.Is(err, ErrOwnershipUnsupported))
}

func TestCheckOwnershipEmptyIsNoop(t *testing.T) {
	c := &Client{base: "http://127.0.0.1:1", http: http.DefaultClient}
	rsp, err := c.CheckOwnership(context.Background(), "node-a", nil)
	require.NoError(t, err)
	require.Empty(t, rsp.Items)
}

func TestAckOwnership(t *testing.T) {
	called := false
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		called = true
		require.Equal(t, "/internal/v1/sandbox-ownership/ack", r.URL.Path)
		var body struct {
			NodeID string          `json:"node_id"`
			Items  []ReclaimedItem `json:"items"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		require.Equal(t, "node-a", body.NodeID)
		require.Len(t, body.Items, 1)
		require.Equal(t, "sb", body.Items[0].SandboxID)
		w.WriteHeader(http.StatusOK)
	})
	require.NoError(t, c.AckOwnership(context.Background(), "node-a", []ReclaimedItem{{SandboxID: "sb", OwnerEpoch: 1}}))
	require.True(t, called)
}
