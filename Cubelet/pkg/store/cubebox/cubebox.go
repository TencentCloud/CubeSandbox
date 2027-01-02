// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tencentcloud/CubeSandbox/Cubelet/api/services/cubehost/v1"
	cubeconfig "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/config"
	sandboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/internal/cube/store/sandbox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/apis/shimapi/shimtypes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/constants"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/virtiofs"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/controller/runtemplate/templatetypes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
	"google.golang.org/protobuf/proto"
)

const (
	CurrentCubeboxVersion = "v2"
	CubeboxVersionV1      = "v1"
	CubeboxVersionV2      = "v2"
)

type Metadata struct {
	ID string

	Name      string `json:"name"`
	SandboxID string `json:"sandbox_id"`

	Annotations map[string]string

	Labels map[string]string

	Config    *cubebox.ContainerConfig `json:"config"`
	Namespace string                   `json:"namespace,omitempty"`

	CreatedAt int64

	ResourceWithOverHead *ResourceWithOverHead
	InstanceType         string `json:"instance_type,omitempty"`

	DeletedTime *time.Time `json:"deleted_time,omitempty"`

	// OriginalRequest is the create request, kept only when a restart policy
	// needs it. Credentials are not part of the open-source request schema.
	OriginalRequest []byte `json:"original_request,omitempty"`

	RestartCount            int32  `json:"restart_count,omitempty"`
	LastRestartAt           int64  `json:"last_restart_at,omitempty"`
	LastSuccessfulRestartAt int64  `json:"last_successful_restart_at,omitempty"`
	LastFailedRestartAt     int64  `json:"last_failed_restart_at,omitempty"`
	LastExitCode            int32  `json:"last_exit_code,omitempty"`
	LastExitReason          string `json:"last_exit_reason,omitempty"`
	RestartState            string `json:"restart_state,omitempty"`
	NextRestartAt           int64  `json:"next_restart_at,omitempty"`
	// StatusSeq is the monotonic counter reported to CubeMaster.
	StatusSeq int64 `json:"status_seq,omitempty"`
	// DestroyFailCount counts restart destroys that did not finish.
	// It is not the user-visible restart count.
	DestroyFailCount int32 `json:"destroy_fail_count,omitempty"`

	// StableSince is when the current run started being up: set on create, on a
	// successful restart, and on resume. It is deliberately NOT written by a
	// failed restart attempt, so a crash loop cannot renew its own streak. Zero
	// means the anchor is unknown (a row written before this field existed);
	// Recover backfills it rather than guessing from LastRestartAt.
	StableSince int64 `json:"stable_since,omitempty"`

	MetaLock sync.Mutex `json:"-"`
}

// SetOriginalRequest stores a detached copy of the create request with
// image pull tokens removed. A restart reuses the local disk, so it does
// not need the token, and the bolt row should not keep it.
func (m *Metadata) SetOriginalRequest(req *cubebox.RunCubeSandboxRequest) error {
	if m == nil || req == nil {
		return nil
	}
	cloned := proto.Clone(req).(*cubebox.RunCubeSandboxRequest)
	stripRestartSecrets(cloned)
	b, err := proto.Marshal(cloned)
	if err != nil {
		return err
	}
	m.OriginalRequest = b
	return nil
}

func stripRestartSecrets(req *cubebox.RunCubeSandboxRequest) {
	if req == nil {
		return
	}
	dropToken(req.Annotations)
	for _, c := range req.GetContainers() {
		if c == nil {
			continue
		}
		dropToken(c.GetAnnotations())
		if c.GetImage() != nil {
			dropToken(c.GetImage().GetAnnotations())
		}
	}
}

func dropToken(ann map[string]string) {
	if ann == nil {
		return
	}
	delete(ann, constants.MasterAnnotationsImagetoken)
	delete(ann, "cube.image.token")
}

// ParseOriginalRequest unmarshals the stored create request. A missing
// request returns (nil, nil).
func (m *Metadata) ParseOriginalRequest() (*cubebox.RunCubeSandboxRequest, error) {
	if m == nil || len(m.OriginalRequest) == 0 {
		return nil, nil
	}
	req := &cubebox.RunCubeSandboxRequest{}
	if err := proto.Unmarshal(m.OriginalRequest, req); err != nil {
		return nil, err
	}
	return req, nil
}

// CopyOriginalRequest is safe to call without holding the cubebox write lock:
// it copies the bytes under RLock. Callers that already hold the write lock
// must use ParseOriginalRequest instead (RWMutex is not reentrant).
func (cb *CubeBox) CopyOriginalRequest() (*cubebox.RunCubeSandboxRequest, error) {
	if cb == nil {
		return nil, nil
	}
	cb.RLock()
	raw := append([]byte(nil), cb.OriginalRequest...)
	cb.RUnlock()
	if len(raw) == 0 {
		return nil, nil
	}
	req := &cubebox.RunCubeSandboxRequest{}
	if err := proto.Unmarshal(raw, req); err != nil {
		return nil, err
	}
	return req, nil
}

func (m *Metadata) AddAnnotations(annotations map[string]string) {
	m.MetaLock.Lock()
	defer m.MetaLock.Unlock()

	cloneAnnotations := maps.Clone(m.Annotations)
	if cloneAnnotations == nil {
		cloneAnnotations = make(map[string]string)
	}
	for k, v := range annotations {
		cloneAnnotations[k] = v
	}
	m.Annotations = cloneAnnotations
}

func (m *Metadata) AddLabels(labels map[string]string) {
	m.MetaLock.Lock()
	defer m.MetaLock.Unlock()

	cloneLabels := maps.Clone(m.Labels)
	if cloneLabels == nil {
		cloneLabels = make(map[string]string)
	}
	for k, v := range labels {
		cloneLabels[k] = v
	}
	m.Labels = cloneLabels
}

type ResourceWithOverHead struct {
	MemReq,
	HostCpuQ,
	HostMemQ,
	VmCpuQ,
	VmMemQ,
	PmemPageQ resource.Quantity

	// HostDataDiskMB and HostStorageDiskMB capture the per-sandbox disk
	// quota committed at create time. They are aggregated by node-resource
	// reporting to give the scheduler an allocation view. Both default to
	// zero when the create path has not yet recorded a value.
	HostDataDiskMB    int64
	HostStorageDiskMB int64
}

func (rq *ResourceWithOverHead) String() string {
	return fmt.Sprintf("MemReq: %v, HostCpuQ: %v, HostMemQ: %v, VmCpuQ: %v, VmMemQ: %v, PmemPageQ: %v, HostDataDiskMB: %d, HostStorageDiskMB: %d",
		rq.MemReq.String(), rq.HostCpuQ.String(), rq.HostMemQ.String(), rq.VmCpuQ.String(), rq.VmMemQ.String(), rq.PmemPageQ.String(),
		rq.HostDataDiskMB, rq.HostStorageDiskMB)
}

type CubeBox struct {
	Metadata
	Namespace string `json:"namespace,omitempty"`
	AppID     string `json:"app_id,omitempty"`

	IP           string
	PortMappings []*cubebox.PortMapping
	CGroupPath   string

	FirstContainerName string `json:"first_container_name,omitempty"`
	Containers         map[string]*Container
	ContainersMap      *ContainersMap

	ExitCh <-chan containerd.ExitStatus `json:"-"`

	NumaNode int32 `json:"numa_node"`
	Queues   int64 `json:"queues"`

	OciRuntime *cubeconfig.Runtime   `json:"oci_runtime,omitempty"`
	Endpoint   sandboxstore.Endpoint `json:"endpoint,omitempty"`

	PodConfig *PodConfig `json:"pod_config,omitempty"`

	VirtiofsMap map[string]*virtiofs.VirtiofsConfig `json:"virtiofs_config_map,omitempty"`

	Volumes     []*cubebox.Volume `json:"volumes,omitempty"`
	hotplugLock sync.RWMutex      `json:"-"`

	// Recreate-needed Create fields for Pause→Resume (packed into sandbox_spec.json).
	// Mirror Master sandboxspec's create-time CubeNetworkConfig / network_type /
	// exposed_ports / runtime_handler — CubeBox previously dropped them, so Resume
	// rebuilt the NIC with default egress policy.
	NetworkType       string                     `json:"network_type,omitempty"`
	RuntimeHandler    string                     `json:"runtime_handler,omitempty"`
	ExposedPorts      []int64                    `json:"exposed_ports,omitempty"`
	CubeNetworkConfig *cubebox.CubeNetworkConfig `json:"cube_network_config,omitempty"`

	HotPlugDevices map[string]*shimtypes.CubeShimDevice `json:"hot_plug_devices,omitempty"`

	HotPlugDisk map[string]*shimtypes.ChDiskDevice `json:"hot_plug_disk,omitempty"`

	Version string `json:"version,omitempty"`

	Status *StatusStorage `json:"status,omitempty"`

	RequestSource string `json:"source,omitempty"`
	UserDeleteMark

	LocalRunTemplate *templatetypes.LocalRunTemplate

	// ComponentVersions: inventory dir name → version string (no absolute paths).
	ComponentVersions map[string]string `json:"component_versions,omitempty"`

	// RootfsWritableLayer is the overlay upper directory ("disk/<container id>")
	// the rootfs was created with. A sandbox cold-booted from a filesystem-only
	// snapshot inherits the captured layer, and an in-place restart must mount
	// that same directory again: deriving a fresh name would expose an empty
	// layer and the guest would see the base image only. Empty for ordinary
	// creates, which keep the historical naming rule.
	RootfsWritableLayer string `json:"rootfs_writable_layer,omitempty"`

	ImageReferences map[string]ImageReference

	HostMetricsBaseline                    *HostMetricsBaseline `json:"host_metrics_baseline,omitempty"`
	HostMetricsBaselineMissingAtAssignment bool                 `json:"host_metrics_baseline_missing_at_assignment,omitempty"`
	hostMetricsBaselineLock                sync.RWMutex         `json:"-"`

	GuestMetricsEpoch     *GuestMetricsEpoch `json:"guest_metrics_epoch,omitempty"`
	guestMetricsEpochLock sync.RWMutex       `json:"-"`

	// MemoryLineage is the incremental-snapshot ancestry of this sandbox.
	// Non-nil, including an empty struct, means the bindings are authoritative
	// and create-request annotations must not be consulted.
	//
	// Nil means the row carries no lineage information: it was written before
	// this field existed, or by a create path that does not record one. Recovery
	// converges nil rows into an explicit empty lineage via
	// ReconcileRecoveredMemoryLineage, so "no base" is explicit for every row
	// recovery successfully adopts; a row it skips keeps its nil.
	MemoryLineage     *MemoryLineage `json:"memory_lineage,omitempty"`
	memoryLineageLock sync.RWMutex   `json:"-"`

	// PauseAttempt is set while a Pause is running and cleared when it ends.
	PauseAttempt     *PauseAttempt `json:"pause_attempt,omitempty"`
	pauseAttemptLock sync.RWMutex  `json:"-"`

	// IdleTimer holds runtime-only idle timeout state managed by services/cubebox.
	// Never persisted to BoltDB and never copied by DeepCopy.
	IdleTimer any `json:"-"`

	sync.RWMutex `json:"-"`
}

// LockHotplug protects binding publication against DeepCopy. Acquire the
// CubeBox lock first, and release both locks before Save or Sync.
func (cb *CubeBox) LockHotplug() {
	cb.hotplugLock.Lock()
}

func (cb *CubeBox) UnlockHotplug() {
	cb.hotplugLock.Unlock()
}

type UserDeleteMark struct {
	UserMarkDeletedTime *time.Time `json:"user_mark_deleted_time,omitempty"`
	DeleteRequestID     string     `json:"delete_request_id,omitempty"`
}

func (cb *CubeBox) MainStatus() *StatusStorage {
	return cb.mainContainerStatus()
}

// IsPaused reports whether the sandbox is pausing or paused.
func (cb *CubeBox) IsPaused() bool {
	if cb == nil {
		return false
	}
	st := cb.GetStatus()
	return st != nil && st.IsPaused()
}

func (cb *CubeBox) mainContainerStatus() *StatusStorage {
	if cb.FirstContainer() == nil {
		return nil
	}
	return cb.FirstContainer().Status
}

// Read-only state. No status counts as CREATED.
func (cb *CubeBox) CurrentState() cubebox.ContainerState {
	if cb == nil {
		return cubebox.ContainerState_CONTAINER_UNKNOWN
	}
	if st := cb.mainContainerStatus(); st != nil {
		return st.Get().State()
	}
	if cb.Status != nil {
		return cb.Status.Get().State()
	}
	return cubebox.ContainerState_CONTAINER_CREATED
}

func (cb *CubeBox) GetStatus() *StatusStorage {
	if cb.mainContainerStatus() != nil {
		cb.Status = cb.mainContainerStatus()
	} else {
		if cb.FirstContainer() == nil {
			log.G(context.Background()).Warnf("cubebox %s has no main container", cb.ID)
		} else {
			cb.FirstContainer().Status = StoreStatus(Status{CreatedAt: cb.CreatedAt})
			cb.Status = cb.FirstContainer().Status
		}
	}
	if cb.Status == nil {
		cb.Status = StoreStatus(Status{CreatedAt: cb.CreatedAt})
	}
	return cb.Status
}

func (cb *CubeBox) Transmition() {
	if cb.Containers == nil {
		return
	}

	if cb.ContainersMap == nil {
		cb.ContainersMap = &ContainersMap{}
	}
	for _, ctr := range cb.Containers {
		cb.ContainersMap.AddContainer(ctr)
	}
}

func (cb *CubeBox) AddContainer(ctr *Container) {

	if cb.ContainersMap == nil {
		cb.ContainersMap = &ContainersMap{}
	}
	if ctr == nil {
		return
	}
	if ctr.IsPod {
		cb.FirstContainerName = ctr.ID
	}
	cb.ContainersMap.AddContainer(ctr)
}

func (cb *CubeBox) DeleteContainer(id string) {

	if cb.Containers != nil {
		delete(cb.Containers, id)
	}

	if cb.ContainersMap == nil {
		return
	}
	// Hard-delete from the map: every caller Syncs/Updates the store right
	// after and no code path looks the container up again to read its
	// MarkDeleted marker, so there is nothing to soft-delete for.
	cb.ContainersMap.DeleteContainer(id)
}

func (cb *CubeBox) All() map[string]*Container {
	containerMap := make(map[string]*Container)
	for _, ctr := range cb.AllContainers() {
		if ctr.IsPod {
			continue
		}
		containerMap[ctr.ID] = ctr
	}
	return containerMap
}

func (cb *CubeBox) FirstContainer() *Container {
	id := cb.FirstContainerName
	if id == "" {
		id = cb.ID
	}
	ci, err := cb.ContainersMap.Get(id)
	if err != nil && log.IsDebug() {
		log.G(context.Background()).WithField("stack", string(debug.Stack())).Errorf("get first container fail for cubebox %s with %d subcontainers: %v", cb.ID,
			len(cb.ContainersMap.All()), err)
		return nil
	}
	if ci.ID == "" {
		ci.Metadata = cb.Metadata
	}
	return ci
}

func (cb *CubeBox) AllContainers() map[string]*Container {
	if cb.ContainersMap == nil {
		cb.ContainersMap = &ContainersMap{}
	}
	return cb.ContainersMap.All()
}

// RecoverySharedImageVolumes returns the deduplicated Cubestor shared ext4
// image volume names referenced by this sandbox's containers.
func (cb *CubeBox) RecoverySharedImageVolumes() []string {
	if cb == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var volumes []string
	addFromConfig := func(cfg *cubebox.ContainerConfig) {
		if cfg == nil || cfg.GetImage() == nil {
			return
		}
		if cfg.GetImage().GetStorageMedia() != images.ImageStorageMediaType_ext4.String() {
			return
		}
		vol := strings.TrimSpace(cfg.GetImage().GetAnnotations()[constants.MasterAnnotationRootfsImageVolume])
		if vol == "" {
			return
		}
		if _, ok := seen[vol]; ok {
			return
		}
		seen[vol] = struct{}{}
		volumes = append(volumes, vol)
	}
	for _, ctr := range cb.AllContainers() {
		if ctr != nil {
			addFromConfig(ctr.Config)
		}
	}
	addFromConfig(cb.Config)
	slices.Sort(volumes)
	return volumes
}

func (cb *CubeBox) Get(id string) (*Container, error) {
	if cb.ContainersMap == nil {
		cb.ContainersMap = &ContainersMap{}
	}
	return cb.ContainersMap.Get(id)
}

func (cb *CubeBox) GetVersion() string {
	if cb.Version != "" {
		return cb.Version
	}
	if cb.FirstContainerName != "" {
		return CubeboxVersionV2
	}
	return CubeboxVersionV1
}

func (cb *CubeBox) IsAllContainerNotRunning() bool {
	var runOrCreatingContainerCount int
	for _, c := range cb.All() {
		if c.Status != nil && (c.Status.Get().State() == cubebox.ContainerState_CONTAINER_RUNNING ||
			c.Status.Get().State() == cubebox.ContainerState_CONTAINER_CREATED ||
			c.Status.Get().State() == cubebox.ContainerState_CONTAINER_PAUSED ||
			c.Status.Get().State() == cubebox.ContainerState_CONTAINER_PAUSING) {
			runOrCreatingContainerCount++
		}
	}
	return runOrCreatingContainerCount == 0
}

func (cb *CubeBox) AddImageReference(reference ImageReference) {
	if cb.ImageReferences == nil {
		cb.ImageReferences = make(map[string]ImageReference)
	}
	cloneImageReferences := maps.Clone(cb.ImageReferences)
	cloneImageReferences[reference.ID] = reference
	cb.ImageReferences = cloneImageReferences
}

type Container struct {
	Metadata `json:",inline"`

	IP string `json:"ip,omitempty"`

	Container containerd.Container `json:"-"`

	Status *StatusStorage `json:"status,omitempty"`

	ExitCh <-chan containerd.ExitStatus `json:"-"`

	IsDebugStdout bool `json:"is_debug_stdout,omitempty"`
	IsPod         bool `json:"is_pod,omitempty"`

	// RequestIndex is this container's position in the create request.
	// Index 0 is the sandbox container. RequestIndexSet is stored separately
	// so a missing field on an old row is not read as index 0.
	RequestIndex    int                      `json:"request_index,omitempty"`
	RequestIndexSet bool                     `json:"request_index_set,omitempty"`
	CubeRootfsInfo  *virtiofs.CubeRootfsInfo `json:"cube_rootfs_info,omitempty"`

	Snapshotter string              `json:"snapshotter,omitempty"`
	SnapshotKey string              `json:"snapshot_key,omitempty"`
	HostImage   *cubehost.HostImage `json:"image,omitempty"`
}

func (ctr *Container) MarkDeleted() {
	if ctr.DeletedTime == nil {
		now := time.Now()
		ctr.DeletedTime = &now
	}
}

func (ctr *Container) GetContainerImageIDs() []string {
	var imageIDs []string
	if ctr.Labels != nil {
		if id, ok := ctr.Labels[constants.LabelContainerImageCosType]; ok {
			imageIDs = append(imageIDs, id)
		}
	} else {
		if ctr.Config != nil && ctr.Config.Image != nil {
			imageIDs = append(imageIDs, ctr.Config.Image.Image)
		}
	}

	return imageIDs
}

func SandboxToContainer(sb *CubeBox) *Container {
	return sb.FirstContainer()
}

type ContainersMap struct {
	sync.RWMutex `json:"-"`
	ContainerMap map[string]*Container
}

func (cm *ContainersMap) AddContainer(ctr *Container) {
	cm.Lock()
	defer cm.Unlock()
	if cm.ContainerMap == nil {
		cm.ContainerMap = make(map[string]*Container)
	}
	cm.ContainerMap[ctr.ID] = ctr
}

func (cm *ContainersMap) DeleteContainer(id string) {
	cm.Lock()
	defer cm.Unlock()
	if cm.ContainerMap == nil {
		return
	}
	delete(cm.ContainerMap, id)

}

func (cm *ContainersMap) All() map[string]*Container {
	cm.RLock()
	defer cm.RUnlock()
	m := make(map[string]*Container)
	if cm.ContainerMap == nil {
		return m
	}
	for k, ctr := range cm.ContainerMap {
		m[k] = ctr
	}
	return m
}

func (cm *ContainersMap) Get(id string) (*Container, error) {
	cm.RLock()
	defer cm.RUnlock()
	if cm.ContainerMap == nil {
		return &Container{Status: StoreStatus(Status{})}, fmt.Errorf("container map is nil")
	}
	if ctr, ok := cm.ContainerMap[id]; ok {
		return ctr, nil
	}
	return &Container{Status: StoreStatus(Status{})}, fmt.Errorf("container with id %s not found", id)
}

type ImageReference struct {
	ID         string
	References []string
	Medium     images.ImageStorageMediaType
}
