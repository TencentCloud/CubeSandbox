// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package build

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/telemetry"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/erofs"
	"github.com/tencentcloud/CubeSandbox/CubeTemplateCenter/pkg/tcconfig"
)

// CubeMaster's rootfs blob endpoints, behind the same shared token as the
// job status callback.
const (
	rootfsBlobLeasePath   = "/internal/template/rootfs-blobs/lease"
	rootfsBlobAbandonPath = "/internal/template/rootfs-blobs/abandon"
	// rootfsBlobBatch is the most blobs one lease or abandon request may
	// name.
	rootfsBlobBatch = 512
	// rootfsBlobAttempts bounds the retries of one request on transport
	// errors, 429 and 5xx.
	rootfsBlobAttempts = 5
)

// rootfsBlobClient leases the stored layer blobs a layered EROFS build
// reuses, and hands the objects a failed build stored to CubeMaster's blob
// GC. It implements erofs.LayerIndex.
type rootfsBlobClient struct {
	masterURL  string
	token      string
	leaseTTL   time.Duration
	httpClient *http.Client
}

func newRootfsBlobClient() *rootfsBlobClient {
	return &rootfsBlobClient{
		masterURL:  tcconfig.MasterEndpoint(),
		token:      tcconfig.CallbackToken(),
		leaseTTL:   tcconfig.EROFSBlobLease(),
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}
}

// Lease implements erofs.LayerIndex.
func (c *rootfsBlobClient) Lease(ctx context.Context, converterID string, diffIDs []string) ([]erofs.LayerLease, error) {
	if len(diffIDs) == 0 || len(diffIDs) > rootfsBlobBatch {
		return nil, fmt.Errorf("lease between 1 and %d layer blobs, got %d", rootfsBlobBatch, len(diffIDs))
	}
	req := types.RootfsBlobLeaseRequest{
		ConverterID:  converterID,
		DiffIDs:      diffIDs,
		LeaseSeconds: int64(c.leaseTTL / time.Second),
	}
	var resp types.RootfsBlobLeaseResponse
	if err := c.post(ctx, rootfsBlobLeasePath, req, &resp); err != nil {
		return nil, err
	}
	out := make([]erofs.LayerLease, len(resp.Blobs))
	for i, r := range resp.Blobs {
		l := erofs.LayerLease{DiffID: r.DiffID, Status: r.Status, Revived: r.Revived}
		if r.Status == erofs.LeaseAvailable {
			if r.Blob == nil {
				return nil, fmt.Errorf("lease layer blob %s: available without a blob record", r.DiffID)
			}
			l.Blob = *r.Blob
		}
		out[i] = l
	}
	return out, nil
}

// Abandon hands the objects a failed build stored for artifactID to the blob
// GC. Objects whose size is unknown (their upload never started) are
// skipped: CubeMaster only records objects with positive sizes.
func (c *rootfsBlobClient) Abandon(ctx context.Context, artifactID, converterID string, stored []erofs.StoredObject) (int, error) {
	blobs := make([]types.RootfsAbandonedBlob, 0, len(stored))
	for _, o := range stored {
		if o.Blob.Size <= 0 || o.Blob.CompressedSize <= 0 || o.Blob.ObjectKey == "" {
			continue
		}
		blobs = append(blobs, types.RootfsAbandonedBlob{Role: string(o.Role), Blob: o.Blob})
	}
	for start := 0; start < len(blobs); start += rootfsBlobBatch {
		req := types.RootfsBlobAbandonRequest{
			ArtifactID:  artifactID,
			ConverterID: converterID,
			Blobs:       blobs[start:min(start+rootfsBlobBatch, len(blobs))],
		}
		if err := c.post(ctx, rootfsBlobAbandonPath, req, nil); err != nil {
			return start, err
		}
	}
	return len(blobs), nil
}

// post sends one JSON request and decodes the answer into out (when not
// nil), retrying transport errors, 429 and 5xx with exponential backoff.
func (c *rootfsBlobClient) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("marshal %s request: %w", path, err)
	}
	url := c.masterURL + path
	backoff := reportBaseBackoff
	var lastErr error
	for attempt := 1; attempt <= rootfsBlobAttempts; attempt++ {
		retryable, err := c.postOnce(ctx, url, body, out)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retryable || attempt == rootfsBlobAttempts {
			break
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%s aborted: %w (last error: %v)", path, ctx.Err(), lastErr)
		case <-timer.C:
		}
		if backoff *= 2; backoff > reportMaxBackoff {
			backoff = reportMaxBackoff
		}
	}
	return fmt.Errorf("CubeMaster %s: %w", path, lastErr)
}

func (c *rootfsBlobClient) postOnce(ctx context.Context, url string, body []byte, out any) (retryable bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set(constants.TemplateCallbackTokenHeader, c.token)
	}
	telemetry.InjectHTTP(ctx, req.Header)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ctx.Err() == nil, fmt.Errorf("http post: %w", err)
		}
		return true, fmt.Errorf("http post: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		if out == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			return false, nil
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil {
			return false, fmt.Errorf("decode answer: %w", err)
		}
		return false, nil
	}
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	err = fmt.Errorf("returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	return resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500, err
}
