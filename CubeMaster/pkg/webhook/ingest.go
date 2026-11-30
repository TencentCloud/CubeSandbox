// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package webhook

import (
	"errors"
	"sync"
)

var (
	nodeIngestorMu sync.RWMutex
	nodeIngestor   func(EventSnapshot) (bool, error)
)

// SetNodeEventIngestor wires the runtime entry point used by the HTTP ingest
// handler. Passing nil disables ingestion.
func SetNodeEventIngestor(fn func(EventSnapshot) (bool, error)) {
	nodeIngestorMu.Lock()
	nodeIngestor = fn
	nodeIngestorMu.Unlock()
}

// ErrNodeIngestDisabled means the webhook runtime is not wired.
var ErrNodeIngestDisabled = errors.New("webhook: node event ingestion is disabled")

// IngestNodeEvent forwards one validated node event to the runtime.
func IngestNodeEvent(s EventSnapshot) (bool, error) {
	nodeIngestorMu.RLock()
	fn := nodeIngestor
	nodeIngestorMu.RUnlock()
	if fn == nil {
		return false, ErrNodeIngestDisabled
	}
	return fn(s)
}
