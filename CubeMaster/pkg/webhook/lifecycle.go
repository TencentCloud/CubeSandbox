// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"math/big"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	maxMetadataEntries = 64
	maxMetadataBytes   = 16 * 1024
)

// LifecycleFields contains only bounded values, never a request or protobuf.
// CPU and Memory are present only for the single-container cubebox VM path.
type LifecycleFields struct {
	Metadata              map[string]string
	CPU, Memory           string
	PauseMode, ResumeMode string
	TooLarge              bool
	EndAtMS               int64
	KillReason            string
	Network               *NetworkFields
}

func validateFields(f LifecycleFields) error {
	if len(f.KillReason) > maxStringBytes || validateNetwork(f.Network) != nil || f.TooLarge || len(f.Metadata) > maxMetadataEntries || len(f.CPU) > 128 || len(f.Memory) > 128 || len(f.PauseMode) > 16 || len(f.ResumeMode) > 16 {
		return ErrCaptureTooLarge
	}
	total := 0
	for k, v := range f.Metadata {
		if len(k) > 256 || len(v) > 4096 {
			return ErrCaptureTooLarge
		}
		total += len(k) + len(v)
		if total > maxMetadataBytes {
			return ErrCaptureTooLarge
		}
	}
	return nil
}
func cloneFields(f LifecycleFields) LifecycleFields {
	if f.Metadata != nil {
		m := make(map[string]string, len(f.Metadata))
		for k, v := range f.Metadata {
			m[strings.Clone(k)] = strings.Clone(v)
		}
		f.Metadata = m
	}
	f.PauseMode = strings.Clone(f.PauseMode)
	f.ResumeMode = strings.Clone(f.ResumeMode)
	f.KillReason = strings.Clone(f.KillReason)
	f.Network = cloneNetwork(f.Network)
	f.CPU = strings.Clone(f.CPU)
	f.Memory = strings.Clone(f.Memory)
	return f
}

// IsUserMetadataKey reports whether a label is a sandbox's user metadata
// rather than one Cube sets itself (the caller, the host-mount request, and
// every cube.master.* key).
func IsUserMetadataKey(key string) bool {
	return key != "host-mount" && key != constants.Caller && !strings.HasPrefix(key, "cube.master.")
}

// UserMetadata must run before template merging. The request constructor's
// internal labels do not consume the user budget. Exact internal namespaces/keys
// are excluded; user keys such as api_token stay.
func UserMetadata(labels map[string]string) LifecycleFields {
	entries := len(labels)
	for _, key := range []string{constants.Caller, constants.CubeAnnotationsInsType, constants.CubeAnnotationAppSnapshotTemplateID} {
		if _, ok := labels[key]; ok {
			entries--
		}
	}
	// Bound traversal before filtering: at most 64 input user labels and the
	// three known constructor labels, even if other reserved keys are supplied.
	if entries > maxMetadataEntries {
		return LifecycleFields{TooLarge: true}
	}
	var metadata map[string]string
	if labels != nil {
		metadata = make(map[string]string, entries)
		for k, v := range labels {
			if !IsUserMetadataKey(k) {
				continue
			}
			metadata[k] = v
		}
	}
	f := LifecycleFields{Metadata: metadata}
	if validateFields(f) != nil {
		return LifecycleFields{TooLarge: true}
	}
	return cloneFields(f)
}

// PrepareLifecycle snapshots existing spec values before cleanup. No parsing or
// I/O occurs here. Old specs have unknown metadata, so labels are never guessed.
func PrepareLifecycle(req *types.CreateCubeSandboxReq) (string, LifecycleFields) {
	if req == nil {
		return "", LifecycleFields{}
	}
	template := req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID]
	f := LifecycleFields{}
	if req.InstanceType == "cubebox" && len(req.Containers) == 1 && req.Containers[0] != nil && req.Containers[0].Resources != nil {
		f.CPU = req.Containers[0].Resources.Cpu
		f.Memory = req.Containers[0].Resources.Mem
	}
	if len(template) > maxStringBytes || validateFields(f) != nil {
		return "", LifecycleFields{TooLarge: true}
	}
	return strings.Clone(template), cloneFields(f)
}

func quantityInteger(raw string, memory bool) *int64 {
	q, err := resource.ParseQuantity(raw)
	if err != nil || q.Sign() <= 0 || q.Cmp(resource.MustParse("9223372036854775807")) >= 0 {
		return nil
	}
	r, ok := new(big.Rat).SetString(q.AsDec().String())
	if !ok {
		return nil
	}
	if memory {
		// Cubelet getMbSize uses Quantity.Value (ceil bytes), then integer MiB.
		n := new(big.Int).Quo(r.Num(), r.Denom())
		if new(big.Int).Rem(r.Num(), r.Denom()).Sign() != 0 {
			n.Add(n, big.NewInt(1))
		}
		if !n.IsInt64() {
			return nil
		}
		n.Quo(n, big.NewInt(1024*1024))
		if n.Sign() <= 0 {
			return nil
		}
		v := n.Int64()
		return &v
	}
	if !r.IsInt() || !r.Num().IsInt64() {
		return nil
	}
	v := r.Num().Int64()
	return &v
}
func mapLifecycle(c *CapturedEvent) *ProtocolEventData {
	f := cloneFields(c.input.Fields)
	p := &ProtocolEventData{SandboxMetadata: f.Metadata, PauseMode: f.PauseMode, ResumeMode: f.ResumeMode}
	if c.input.Type == TypeUpdated {
		if f.EndAtMS > 0 {
			v := time.UnixMilli(f.EndAtMS).UTC().Format(time.RFC3339)
			p.SetTimeout = &v
		}
		p.NetworkEgress = mapNetwork(f.Network)
	}
	p.KillReason = f.KillReason
	if c.input.Type == TypePaused || c.input.Type == TypeKilled {
		cpu, memory := quantityInteger(f.CPU, false), quantityInteger(f.Memory, true)
		if f.CPU != "" && cpu == nil {
			deliveryCounts.WithLabelValues("mapping", "cpu_unavailable").Inc()
		}
		if f.Memory != "" && memory == nil {
			deliveryCounts.WithLabelValues("mapping", "memory_unavailable").Inc()
		}
		if cpu != nil || memory != nil {
			p.Execution = &ExecutionData{VCPUCount: cpu, MemoryMB: memory}
		}
	}
	return p
}

type publisherSlot struct{ publisher Publisher }

// PublisherHolder permits installation after background core initialization.
type PublisherHolder struct{ slot atomic.Pointer[publisherSlot] }

func (h *PublisherHolder) Set(p Publisher) {
	if p == nil {
		p = NopPublisher{}
	}
	h.slot.Store(&publisherSlot{p})
}
func (h *PublisherHolder) Publish(kind, sandbox, template string, f LifecycleFields) {
	h.PublishContext(context.Background(), kind, sandbox, template, f)
}

func (h *PublisherHolder) Enabled() bool {
	s := h.slot.Load()
	if s == nil {
		return false
	}
	_, off := s.publisher.(NopPublisher)
	return !off
}
func (h *PublisherHolder) PublishContext(ctx context.Context, kind, sandbox, template string, f LifecycleFields) {
	s := h.slot.Load()
	if s == nil {
		return
	}
	if _, off := s.publisher.(NopPublisher); off {
		return
	}
	ev, err := Capture(CaptureInput{ID: uuid.New(), Type: kind, Origin: OriginFromContext(ctx), SandboxID: sandbox, TemplateID: template, OccurredAt: time.Now(), Fields: f})
	if err == nil {
		s.publisher.TryPublish(ev)
	}
}

type originKey struct{}

func WithOrigin(ctx context.Context, o Origin) context.Context {
	return context.WithValue(ctx, originKey{}, o)
}
func OriginFromContext(ctx context.Context) Origin {
	if ctx != nil {
		if o, ok := ctx.Value(originKey{}).(Origin); ok {
			return o
		}
	}
	return OriginLifecycle
}

type killReasonKey struct{}

// KillReasonNodeLost marks a kill caused by the sandbox's node being written
// off. It is the only new kill reason this feature adds.
const KillReasonNodeLost = "node_lost"

// WithKillReason keeps notification provenance in the existing operation context.
// It never changes the business request, node annotations or retry state.
func WithKillReason(ctx context.Context, reason string) context.Context {
	return context.WithValue(ctx, killReasonKey{}, reason)
}

func KillReasonFromContext(ctx context.Context) string {
	if ctx != nil {
		if reason, ok := ctx.Value(killReasonKey{}).(string); ok {
			return reason
		}
	}
	return ""
}
