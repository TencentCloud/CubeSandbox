// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package localcapture

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
)

// TimingDirEnv enables opt-in persistence of request-correlated local capture
// timings when set to an absolute directory path. Keeping persistence disabled
// by default avoids unbounded tmpfs writes on production nodes and matches
// CUBE_PAUSE_TIMING_DIR.
const TimingDirEnv = "CUBE_LOCAL_CAPTURE_TIMING_DIR"

type Timing struct {
	SchemaVersion  int     `json:"schema_version"`
	Operation      string  `json:"operation"`
	RequestID      string  `json:"request_id"`
	SandboxID      string  `json:"sandbox_id"`
	SnapshotID     string  `json:"snapshot_id"`
	Backend        string  `json:"backend"`
	LocalCaptureMS float64 `json:"local_capture_ms"`
	Success        bool    `json:"success"`
	Error          string  `json:"error,omitempty"`
	RecordedAt     string  `json:"recorded_at"`
}

type Recorder struct {
	mu      sync.Mutex
	dir     string
	timing  Timing
	start   time.Time
	done    bool
	written bool
}

func NewRecorder(operation, requestID, sandboxID, snapshotID, backend string, start time.Time) *Recorder {
	return NewRecorderInDir(os.Getenv(TimingDirEnv), operation, requestID, sandboxID, snapshotID, backend, start)
}

func NewRecorderInDir(dir, operation, requestID, sandboxID, snapshotID, backend string, start time.Time) *Recorder {
	if start.IsZero() {
		start = time.Now()
	}
	return &Recorder{
		dir:   strings.TrimSpace(dir),
		start: start,
		timing: Timing{
			SchemaVersion: 1,
			Operation:     strings.TrimSpace(operation),
			RequestID:     requestID,
			SandboxID:     sandboxID,
			SnapshotID:    strings.TrimSpace(snapshotID),
			Backend:       backend,
		},
	}
}

func (r *Recorder) Done() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.done
}

func (r *Recorder) Written() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.written
}

func (r *Recorder) Complete() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return nil
	}
	r.done = true
	if r.dir == "" {
		return nil
	}
	r.timing.LocalCaptureMS = elapsedMS(r.start)
	r.timing.Success = true
	r.timing.Error = ""
	return r.writeLocked()
}

func (r *Recorder) Fail(message string) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return nil
	}
	r.done = true
	if r.dir == "" {
		return nil
	}
	r.timing.LocalCaptureMS = elapsedMS(r.start)
	r.timing.Success = false
	r.timing.Error = strings.TrimSpace(message)
	return r.writeLocked()
}

func elapsedMS(start time.Time) float64 {
	d := time.Since(start)
	if d < 0 {
		return 0
	}
	return float64(d.Microseconds()) / 1000
}

func (r *Recorder) writeLocked() error {
	if r.timing.Operation != "snapshot" && r.timing.Operation != "pause" {
		return fmt.Errorf("unsupported local capture operation %q", r.timing.Operation)
	}
	if err := pathutil.ValidateSafeID(r.timing.SnapshotID); err != nil {
		return fmt.Errorf("invalid snapshot id: %w", err)
	}
	if slices.Contains(strings.Split(filepath.ToSlash(r.dir), "/"), "..") {
		return fmt.Errorf("timing dir %q must not contain traversal segments", r.dir)
	}
	dir := filepath.Clean(r.dir)
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("timing dir %q must be absolute", r.dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	r.timing.RecordedAt = time.Now().UTC().Format(time.RFC3339Nano)
	body, err := json.MarshalIndent(r.timing, "", "  ")
	if err != nil {
		return err
	}
	payload := append(body, '\n')
	names := []string{r.timing.Operation + "-" + r.timing.SnapshotID + ".json"}
	if r.timing.Operation == "pause" && strings.TrimSpace(r.timing.SandboxID) != "" {
		sum := sha256.Sum256([]byte(r.timing.SandboxID))
		names = append(names, "pause-sandbox-"+hex.EncodeToString(sum[:])+"-"+r.timing.SnapshotID+".json")
	}
	for _, name := range names {
		if err := writeFileAtomic(dir, name, payload); err != nil {
			return err
		}
	}
	r.written = true
	return nil
}

func writeFileAtomic(dir, name string, payload []byte) error {
	tmpFile, err := os.CreateTemp(dir, name+".tmp.*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmpFile.Chmod(0o644); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if _, err := tmpFile.Write(payload); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, name)); err != nil {
		return err
	}
	renamed = true
	return nil
}
