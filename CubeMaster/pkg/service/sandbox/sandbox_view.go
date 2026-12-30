// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// pauseView is what a pause binding contributes on top of a node observation.
// Identity fields never come from the binding.
type pauseView struct {
	// override is false when the node's own status is reported as-is.
	override bool
	status   int32
	// stale marks a READY binding left behind for a sandbox the node reports running.
	stale    bool
	pauseErr string
}

// decidePauseView is the only place that maps a pause binding plus a node
// observation onto the status Info and List report.
func decidePauseView(rec *pausesnap.Record, observed int32, hasObserved bool) pauseView {
	if rec == nil {
		return pauseView{}
	}
	var (
		running = int32(cubebox.ContainerState_CONTAINER_RUNNING)
		pausing = int32(cubebox.ContainerState_CONTAINER_PAUSING)
		paused  = int32(cubebox.ContainerState_CONTAINER_PAUSED)
		unknown = int32(cubebox.ContainerState_CONTAINER_UNKNOWN)
	)
	nodePausing := hasObserved && (observed == pausing || observed == paused)
	nodeRunning := hasObserved && observed == running

	switch strings.ToUpper(strings.TrimSpace(rec.Status)) {
	case pausesnap.StatusResuming:
		// There is no public RESUMING enum. A reported container is not a
		// committed instance until Master consumes the dispatch claim.
		return pauseView{override: true, status: unknown}
	case pausesnap.StatusCreating:
		if nodePausing {
			return pauseView{}
		}
		// CREATING plus RUNNING is the in-flight pause. A binding older than
		// the pause RPC budget was left behind (Master died between Begin and
		// Complete/MarkFailed). Keep the node view, same as a stale READY.
		if nodeRunning && creatingBindingAbandoned(rec) {
			return pauseView{stale: true}
		}
		return pauseView{override: true, status: pausing}
	case pausesnap.StatusReady:
		if nodeRunning {
			return pauseView{stale: true}
		}
		return pauseView{override: true, status: paused}
	case pausesnap.StatusFailed:
		if nodePausing {
			return pauseView{}
		}
		return pauseView{override: true, status: unknown, pauseErr: pauseFailureMessage(rec)}
	case pausesnap.StatusDeleteFailed:
		if nodeRunning {
			return pauseView{}
		}
		return pauseView{override: true, status: paused}
	default:
		return pauseView{}
	}
}

// creatingBindingAbandoned reports a CREATING binding left behind after the
// pause RPC budget. A fresh UpdatedAt is an in-flight pause. A zero UpdatedAt
// is not treated as abandoned.
func creatingBindingAbandoned(rec *pausesnap.Record) bool {
	if rec == nil || rec.UpdatedAt.IsZero() {
		return false
	}
	return time.Since(rec.UpdatedAt) > pauseCubeletRPCTimeout
}

func pauseFailureMessage(rec *pausesnap.Record) string {
	if rec != nil {
		if msg := strings.TrimSpace(rec.LastError); msg != "" {
			return msg
		}
	}
	return "pause failed; sandbox may be unrecoverable"
}

// isShimlessPauseStatus reports whether the binding, not a node scan, is the
// only remaining evidence of the sandbox.
func isShimlessPauseStatus(status string) bool {
	status = strings.TrimSpace(status)
	return strings.EqualFold(status, pausesnap.StatusReady) ||
		strings.EqualFold(status, pausesnap.StatusDeleteFailed)
}

// overlayPauseAnnotations adds the pause snapshot id, and the pause error
// when there is one, without touching identity annotations.
func overlayPauseAnnotations(ann map[string]string, rec *pausesnap.Record, pauseErr string) map[string]string {
	if rec == nil {
		return ann
	}
	if ann == nil {
		ann = map[string]string{}
	}
	if id := strings.TrimSpace(rec.SnapshotID); id != "" {
		ann[constants.CubeAnnotationPauseSnapshotID] = id
	}
	if pauseErr != "" {
		ann[constants.CubeAnnotationPauseError] = pauseErr
	}
	return ann
}

// setSandboxDataStatus sets the sandbox status and the primary container
// status. A view with no primary container gets one bare container so callers
// still see a status.
func setSandboxDataStatus(item *types.SandboxData, status int32) {
	if item == nil {
		return
	}
	item.Status = status
	for _, c := range item.Containers {
		if c != nil && c.ContainerID == item.SandboxID {
			c.Status = status
			return
		}
	}
	item.Containers = append(item.Containers, &types.ContainerInfo{
		ContainerID: item.SandboxID,
		Status:      status,
		Type:        "sandbox",
	})
}

// specIdentity is the part of a sandbox view that does not change after
// create, taken from the persisted create request.
type specIdentity struct {
	labels       map[string]string
	templateID   string
	annotations  map[string]string
	namespace    string
	primary      *types.Container
	volumeMounts []*types.VolumeMountInfo
}

func identityFromSpec(spec *types.CreateCubeSandboxReq) *specIdentity {
	if spec == nil {
		return nil
	}
	labels := stripUserCubeMasterLabels(spec.Labels)
	id := &specIdentity{
		labels:      labels,
		templateID:  templateIDFromLabels(labels),
		annotations: buildAnnotationsFromLabels(labels),
		namespace:   spec.Namespace,
	}
	if id.templateID == "" && spec.Annotations != nil {
		id.templateID = strings.TrimSpace(spec.Annotations[constants.CubeAnnotationAppSnapshotTemplateID])
		if id.templateID != "" {
			if id.annotations == nil {
				id.annotations = map[string]string{}
			}
			id.annotations[constants.CubeAnnotationAppSnapshotTemplateID] = id.templateID
		}
	}
	var mounts []*cubebox.VolumeMounts
	for _, c := range spec.Containers {
		if c == nil {
			continue
		}
		if id.primary == nil {
			id.primary = c
		}
		mounts = append(mounts, c.VolumeMounts...)
	}
	id.volumeMounts = volumeMountsToContainerInfo(mounts)
	return id
}

// sandboxDataFromSpec renders a sandbox the node did not report. CreateAt is
// left zero here; the caller fills it from the durable spec, the only place
// the creation time survives a pause.
func sandboxDataFromSpec(sandboxID string, spec *types.CreateCubeSandboxReq) *types.SandboxData {
	one := &types.SandboxData{SandboxID: sandboxID}
	id := identityFromSpec(spec)
	if id == nil {
		return one
	}
	one.Labels = id.labels
	one.TemplateID = id.templateID
	one.Annotations = id.annotations
	one.NameSpace = id.namespace
	one.VolumeMounts = id.volumeMounts
	one.DiskSizeMB = RootfsDiskSizeMB(spec)
	primary := &types.ContainerInfo{ContainerID: sandboxID, Type: "sandbox"}
	if c := id.primary; c != nil {
		primary.Name = c.Name
		if c.Image != nil {
			primary.Image = c.Image.Image
		}
		if c.Resources != nil {
			primary.Cpu = c.Resources.Cpu
			primary.Mem = c.Resources.Mem
			primary.CpuMilli = parseCPUMilli(c.Resources.Cpu)
			primary.MemoryMiB = parseMemoryMiB(c.Resources.Mem)
		}
	}
	one.Containers = []*types.ContainerInfo{primary}
	return one
}

// A resume dispatch is also a durable inventory entry, but unlike a ready
// snapshot it cannot supply a current execution node or a paused state.
func requiresBindingListRow(status string) bool {
	return isShimlessPauseStatus(status) || status == pausesnap.StatusResuming
}

// pauseBindingRow renders a binding the node did not report. CreateAt stays
// zero here; callers that can reach the durable spec fill it afterwards.
func pauseBindingRow(rec *pausesnap.Record) *types.SandboxBriefData {
	if rec == nil {
		return nil
	}
	item := &types.SandboxBriefData{
		SandboxID:       rec.SandboxID,
		Status:          int32(cubebox.ContainerState_CONTAINER_PAUSED),
		HostID:          rec.NodeID,
		HostIP:          rec.NodeIP,
		Backend:         strings.TrimSpace(rec.Backend),
		PauseSnapshotID: rec.SnapshotID,
		RemoteStatus:    pausesnap.DerivedRemoteStatus(rec),
		PauseStatus:     strings.TrimSpace(rec.Status),
	}
	if rec.Status == pausesnap.StatusResuming {
		item.Status = int32(cubebox.ContainerState_CONTAINER_UNKNOWN)
		item.HostID, item.HostIP = "", ""
	}
	if !rec.UpdatedAt.IsZero() {
		item.PauseAt = rec.UpdatedAt.UnixNano()
	}
	return item
}

// echoNetworkConfig copies cfg for a response item. Rules never leave
// CubeMaster: EgressRuleInject carries plaintext secrets that would land in
// response logs and the internal hop to CubeAPI/CubeOps.
func echoNetworkConfig(cfg *types.CubeNetworkConfig) *types.CubeNetworkConfig {
	if cfg == nil {
		return nil
	}
	// Shallow copy plus slice clones: the echo must not alias the persisted
	// spec's slices, and there is no point deep-copying rules we discard.
	out := *cfg
	out.AllowOut = append([]string(nil), cfg.AllowOut...)
	out.DenyOut = append([]string(nil), cfg.DenyOut...)
	if len(cfg.Rules) > 0 {
		present := true
		out.RulesPresent = &present
	}
	out.Rules = nil
	out.Credentials = nil
	return &out
}

func briefFromPauseBinding(rec *pausesnap.Record, spec *types.CreateCubeSandboxReq) *types.SandboxBriefData {
	item := pauseBindingRow(rec)
	if item == nil {
		return nil
	}
	id := identityFromSpec(spec)
	if id == nil {
		return item
	}
	item.Labels = id.labels
	item.TemplateID = id.templateID
	item.Annotations = id.annotations
	item.NameSpace = id.namespace
	item.VolumeMounts = id.volumeMounts
	item.DiskSizeMB = RootfsDiskSizeMB(spec)
	if c := id.primary; c != nil && c.Resources != nil {
		item.CpuCount = parseCPUCount(c.Resources.Cpu)
		item.MemoryMB = parseMemoryMB(c.Resources.Mem)
		item.CPUMilli = parseCPUMilli(c.Resources.Cpu)
		item.MemoryMiB = parseMemoryMiB(c.Resources.Mem)
	}
	if strings.TrimSpace(item.Backend) == "" && spec != nil {
		item.Backend = strings.TrimSpace(spec.Backend)
	}
	return item
}

var pauseBindingStaleTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "cube_pause_binding_stale_total",
	Help: "READY pause bindings observed for sandboxes the node reports running, by read path.",
}, []string{"path"})

func recordStalePauseBinding(ctx context.Context, path, sandboxID string, rec *pausesnap.Record) {
	if rec == nil {
		return
	}
	pauseBindingStaleTotal.WithLabelValues(path).Inc()
	log.G(ctx).Debugf("stale pause binding: sandbox=%s snapshot=%s node=%s status=%s reported running",
		sandboxID, rec.SnapshotID, rec.NodeIP, rec.Status)
}

var pauseViewWithoutSpecTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "cube_pause_view_without_spec_total",
	Help: "Pause views rendered without a persisted sandbox spec, by read path.",
}, []string{"path"})

func recordPauseViewWithoutSpec(path string) {
	pauseViewWithoutSpecTotal.WithLabelValues(path).Inc()
}
