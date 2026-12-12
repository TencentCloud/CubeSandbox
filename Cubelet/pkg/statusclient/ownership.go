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

	"github.com/tencentcloud/CubeSandbox/pkgs/internalauth"
)

const ownershipBatchPath = "/internal/v1/sandbox-ownership/batch"

// Ownership verdicts returned by CubeMaster.
const (
	VerdictOwned   = "owned"
	VerdictUnknown = "unknown"
	VerdictRevoked = "revoked"
)

// OwnershipBatchRequest asks CubeMaster whether this node still owns each
// sandbox it found on disk at startup.
type OwnershipBatchRequest struct {
	NodeID     string   `json:"node_id"`
	SandboxIDs []string `json:"sandbox_ids"`
}

// OwnershipVerdict is CubeMaster's answer for one sandbox.
type OwnershipVerdict struct {
	SandboxID string `json:"sandbox_id"`
	Verdict   string `json:"verdict"`
	Reason    string `json:"reason,omitempty"`
}

// OwnershipBatchResponse carries one verdict per requested sandbox.
type OwnershipBatchResponse struct {
	Items []OwnershipVerdict `json:"items"`
}

// ErrOwnershipUnsupported is returned when CubeMaster predates the ownership
// gate. The node then behaves exactly as before the feature existed.
var ErrOwnershipUnsupported = errors.New("sandbox ownership reconciliation is not supported")

// CheckOwnership asks CubeMaster for a verdict on every sandbox ID. A 404/501
// means the Master predates the gate and the caller treats all as owned.
func (c *Client) CheckOwnership(ctx context.Context, nodeID string, sandboxIDs []string) (*OwnershipBatchResponse, error) {
	if c == nil {
		return nil, errors.New("nil status client")
	}
	if len(sandboxIDs) == 0 {
		return &OwnershipBatchResponse{}, nil
	}
	body, err := json.Marshal(OwnershipBatchRequest{NodeID: nodeID, SandboxIDs: sandboxIDs})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+ownershipBatchPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	internalauth.SetBearer(req, internalauth.TokenFromEnv(internalauth.EnvNodeToken))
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
