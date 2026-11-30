// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package statusclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/workflow"
)

const (
	ownershipBatchPath = "/internal/v1/sandbox-ownership/batch"
	ownershipAckPath   = "/internal/v1/sandbox-ownership/ack"
)

// Ownership verdicts returned by CubeMaster.
const (
	VerdictOwned   = "owned"
	VerdictUnknown = "unknown"
	VerdictRevoked = "revoked"
)

// OwnershipItem is one sandbox this node holds, with the generation it holds.
type OwnershipItem struct {
	SandboxID  string `json:"sandbox_id"`
	OwnerEpoch int64  `json:"owner_epoch"`
}

// OwnershipBatchRequest asks CubeMaster whether this node still owns each
// sandbox it found on disk at startup.
type OwnershipBatchRequest struct {
	NodeID string          `json:"node_id"`
	Items  []OwnershipItem `json:"items"`
}

// OwnershipVerdict is CubeMaster's answer for one sandbox.
type OwnershipVerdict struct {
	SandboxID  string `json:"sandbox_id"`
	Verdict    string `json:"verdict"`
	Reason     string `json:"reason,omitempty"`
	OwnerEpoch int64  `json:"owner_epoch"`
}

// OwnershipBatchResponse carries one verdict per requested sandbox.
type OwnershipBatchResponse struct {
	Items []OwnershipVerdict `json:"items"`
}

// ErrOwnershipUnsupported is returned when CubeMaster predates the ownership
// gate. The node then behaves exactly as before the feature existed.
var ErrOwnershipUnsupported = errors.New("sandbox ownership reconciliation is not supported")

// CheckOwnership asks CubeMaster for a verdict on every sandbox in items.
// A 404 / 501 means the Master has not been upgraded; the caller treats that
// as "all owned" so upgrade order never strands a node.
func (c *Client) CheckOwnership(ctx context.Context, nodeID string, items []OwnershipItem) (*OwnershipBatchResponse, error) {
	if c == nil {
		return nil, errors.New("nil status client")
	}
	if len(items) == 0 {
		return &OwnershipBatchResponse{}, nil
	}
	body, err := json.Marshal(OwnershipBatchRequest{NodeID: nodeID, Items: items})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+ownershipBatchPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	rsp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer rsp.Body.Close()
	if rsp.StatusCode == http.StatusNotFound || rsp.StatusCode == http.StatusNotImplemented {
		_, _ = io.Copy(io.Discard, rsp.Body)
		return nil, ErrOwnershipUnsupported
	}
	if rsp.StatusCode != http.StatusOK {
		slurp, _ := io.ReadAll(io.LimitReader(rsp.Body, 512))
		return nil, fmt.Errorf("sandbox ownership batch: http %d: %s", rsp.StatusCode, strings.TrimSpace(string(slurp)))
	}
	out := &OwnershipBatchResponse{}
	if err := json.NewDecoder(rsp.Body).Decode(out); err != nil {
		return nil, fmt.Errorf("sandbox ownership batch: decode: %w", err)
	}
	return out, nil
}

// ReclaimedVolumeEvents is what the ack carries back so CubeMaster can apply
// the node-level volume 1→0 transitions the silent destroy produced.
type ReclaimedVolumeEvent = workflow.VolumeRefEvent

// ReclaimedItem is one sandbox this node destroyed silently because CubeMaster
// said another node owns it.
type ReclaimedItem struct {
	SandboxID   string                 `json:"sandbox_id"`
	OwnerEpoch  int64                  `json:"owner_epoch"`
	Reason      string                 `json:"reason,omitempty"`
	VolumeEvent []ReclaimedVolumeEvent `json:"volume_events,omitempty"`
}

// AckOwnership reports silently reclaimed sandboxes back to CubeMaster. The
// call is idempotent per (node, sandbox, epoch); a failure only delays volume
// ref-count bookkeeping and pending-reclaim cleanup, never the reclaim itself.
func (c *Client) AckOwnership(ctx context.Context, nodeID string, items []ReclaimedItem) error {
	if c == nil {
		return errors.New("nil status client")
	}
	if len(items) == 0 {
		return nil
	}
	body, err := json.Marshal(struct {
		NodeID string          `json:"node_id"`
		Items  []ReclaimedItem `json:"items"`
	}{NodeID: nodeID, Items: items})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+ownershipAckPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	rsp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer rsp.Body.Close()
	if rsp.StatusCode == http.StatusNotFound || rsp.StatusCode == http.StatusNotImplemented {
		_, _ = io.Copy(io.Discard, rsp.Body)
		return ErrOwnershipUnsupported
	}
	if rsp.StatusCode != http.StatusOK {
		slurp, _ := io.ReadAll(io.LimitReader(rsp.Body, 512))
		return fmt.Errorf("sandbox ownership ack: http %d: %s", rsp.StatusCode, strings.TrimSpace(string(slurp)))
	}
	_, _ = io.Copy(io.Discard, rsp.Body)
	return nil
}
