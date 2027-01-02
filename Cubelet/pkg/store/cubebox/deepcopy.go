// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"maps"

	"google.golang.org/protobuf/proto"

	"github.com/tencentcloud/CubeSandbox/Cubelet/api/services/cubehost/v1"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/apis/shimapi/shimtypes"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/container/virtiofs"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

func (cb *CubeBox) DeepCopy() *CubeBox {
	return cb.deepCopy(true)
}

func (cb *CubeBox) deepCopy(includeOriginalRequest bool) *CubeBox {
	if cb == nil {
		return nil
	}
	cb.hotplugLock.RLock()
	defer cb.hotplugLock.RUnlock()

	copied := &CubeBox{
		Namespace:                              cb.Namespace,
		AppID:                                  cb.AppID,
		IP:                                     cb.IP,
		CGroupPath:                             cb.CGroupPath,
		FirstContainerName:                     cb.FirstContainerName,
		NumaNode:                               cb.NumaNode,
		Queues:                                 cb.Queues,
		Endpoint:                               cb.Endpoint,
		Version:                                cb.Version,
		RequestSource:                          cb.RequestSource,
		UserDeleteMark:                         cb.UserDeleteMark.DeepCopy(),
		HostMetricsBaselineMissingAtAssignment: cb.HostMetricsBaselineMissingAtAssignment,
		// Store.Sync serialises this copy: a field left out never reaches
		// the database.
		RootfsWritableLayer: cb.RootfsWritableLayer,
	}
	cb.Metadata.copyInto(&copied.Metadata, includeOriginalRequest)

	if cb.PortMappings != nil {
		copied.PortMappings = make([]*cubebox.PortMapping, len(cb.PortMappings))
		for i, pm := range cb.PortMappings {
			if pm != nil {
				copied.PortMappings[i] = proto.Clone(pm).(*cubebox.PortMapping)
			}
		}
	}

	copied.NetworkType = cb.NetworkType
	copied.RuntimeHandler = cb.RuntimeHandler
	if cb.ExposedPorts != nil {
		copied.ExposedPorts = append([]int64(nil), cb.ExposedPorts...)
	}
	if cb.CubeNetworkConfig != nil {
		copied.CubeNetworkConfig = proto.Clone(cb.CubeNetworkConfig).(*cubebox.CubeNetworkConfig)
	}
	if cb.Volumes != nil {
		copied.Volumes = make([]*cubebox.Volume, len(cb.Volumes))
		for i, v := range cb.Volumes {
			if v != nil {
				copied.Volumes[i] = proto.Clone(v).(*cubebox.Volume)
			}
		}
	}

	if cb.Containers != nil {
		copied.Containers = make(map[string]*Container, len(cb.Containers))
		for k, v := range cb.Containers {
			copied.Containers[k] = v.DeepCopy()
		}
	}

	if cb.ContainersMap != nil {
		copied.ContainersMap = cb.ContainersMap.DeepCopy()
	}

	if cb.OciRuntime != nil {
		runtimeCopy := *cb.OciRuntime
		copied.OciRuntime = &runtimeCopy
	}

	if cb.PodConfig != nil {
		podConfigCopy := *cb.PodConfig
		copied.PodConfig = &podConfigCopy
	}

	if cb.VirtiofsMap != nil {
		copied.VirtiofsMap = make(map[string]*virtiofs.VirtiofsConfig, len(cb.VirtiofsMap))
		for k, v := range cb.VirtiofsMap {
			if v != nil {
				vCopy := *v
				copied.VirtiofsMap[k] = &vCopy
			}
		}
	}

	if cb.HotPlugDevices != nil {
		copied.HotPlugDevices = make(map[string]*shimtypes.CubeShimDevice, len(cb.HotPlugDevices))
		for k, v := range cb.HotPlugDevices {
			if v != nil {
				vCopy := *v
				copied.HotPlugDevices[k] = &vCopy
			}
		}
	}

	if cb.HotPlugDisk != nil {
		copied.HotPlugDisk = make(map[string]*shimtypes.ChDiskDevice, len(cb.HotPlugDisk))
		for k, v := range cb.HotPlugDisk {
			if v != nil {
				vCopy := *v
				copied.HotPlugDisk[k] = &vCopy
			}
		}
	}

	if cb.Status != nil {
		copied.Status = cb.Status.DeepCopy()
	}

	copied.LocalRunTemplate = cb.LocalRunTemplate.Clone()

	if cb.ComponentVersions != nil {
		copied.ComponentVersions = make(map[string]string, len(cb.ComponentVersions))
		for k, v := range cb.ComponentVersions {
			copied.ComponentVersions[k] = v
		}
	}

	if cb.ImageReferences != nil {
		copied.ImageReferences = make(map[string]ImageReference, len(cb.ImageReferences))
		for k, v := range cb.ImageReferences {
			copied.ImageReferences[k] = v.DeepCopy()
		}
	}

	copied.HostMetricsBaseline = cb.HostMetricsBaselineCopy()
	copied.GuestMetricsEpoch = cb.GuestMetricsEpochCopy()
	copied.MemoryLineage = cb.MemoryLineageCopy()
	copied.PauseAttempt = cb.PauseAttemptCopy()

	return copied
}

func (m *Metadata) DeepCopy() Metadata {
	var copied Metadata
	m.copyInto(&copied, true)
	return copied
}

func (m *Metadata) copyInto(copied *Metadata, includeOriginalRequest bool) {
	m.MetaLock.Lock()
	defer m.MetaLock.Unlock()

	copied.ID = m.ID
	copied.Name = m.Name
	copied.SandboxID = m.SandboxID
	copied.Namespace = m.Namespace
	copied.CreatedAt = m.CreatedAt
	copied.InstanceType = m.InstanceType
	copied.RestartCount = m.RestartCount
	copied.LastRestartAt = m.LastRestartAt
	copied.LastSuccessfulRestartAt = m.LastSuccessfulRestartAt
	copied.LastFailedRestartAt = m.LastFailedRestartAt
	copied.LastExitCode = m.LastExitCode
	copied.LastExitReason = m.LastExitReason
	copied.RestartState = m.RestartState
	copied.NextRestartAt = m.NextRestartAt
	copied.StatusSeq = m.StatusSeq
	copied.DestroyFailCount = m.DestroyFailCount
	copied.StableSince = m.StableSince

	if includeOriginalRequest {
		copied.OriginalRequest = append([]byte(nil), m.OriginalRequest...)
	}

	if m.Annotations != nil {
		copied.Annotations = make(map[string]string, len(m.Annotations))
		maps.Copy(copied.Annotations, m.Annotations)
	}

	if m.Labels != nil {
		copied.Labels = make(map[string]string, len(m.Labels))
		maps.Copy(copied.Labels, m.Labels)
	}

	if m.Config != nil {
		copied.Config = proto.Clone(m.Config).(*cubebox.ContainerConfig)
	}

	if m.ResourceWithOverHead != nil {
		copied.ResourceWithOverHead = m.ResourceWithOverHead.DeepCopy()
	}

	if m.DeletedTime != nil {
		timeCopy := *m.DeletedTime
		copied.DeletedTime = &timeCopy
	}
}

func (r *ResourceWithOverHead) DeepCopy() *ResourceWithOverHead {
	if r == nil {
		return nil
	}
	return &ResourceWithOverHead{
		MemReq:            r.MemReq.DeepCopy(),
		HostCpuQ:          r.HostCpuQ.DeepCopy(),
		HostMemQ:          r.HostMemQ.DeepCopy(),
		VmCpuQ:            r.VmCpuQ.DeepCopy(),
		VmMemQ:            r.VmMemQ.DeepCopy(),
		PmemPageQ:         r.PmemPageQ.DeepCopy(),
		HostDataDiskMB:    r.HostDataDiskMB,
		HostStorageDiskMB: r.HostStorageDiskMB,
	}
}

func (u UserDeleteMark) DeepCopy() UserDeleteMark {
	copied := UserDeleteMark{
		DeleteRequestID: u.DeleteRequestID,
	}
	if u.UserMarkDeletedTime != nil {
		timeCopy := *u.UserMarkDeletedTime
		copied.UserMarkDeletedTime = &timeCopy
	}
	return copied
}

func (c *Container) DeepCopy() *Container {
	if c == nil {
		return nil
	}

	copied := &Container{
		IP:              c.IP,
		IsDebugStdout:   c.IsDebugStdout,
		IsPod:           c.IsPod,
		RequestIndex:    c.RequestIndex,
		RequestIndexSet: c.RequestIndexSet,
		Snapshotter:     c.Snapshotter,
		SnapshotKey:     c.SnapshotKey,
	}
	c.Metadata.copyInto(&copied.Metadata, true)

	if c.Status != nil {
		copied.Status = c.Status.DeepCopy()
	}

	if c.CubeRootfsInfo != nil {
		rootfsCopy := *c.CubeRootfsInfo
		copied.CubeRootfsInfo = &rootfsCopy
	}

	if c.HostImage != nil {
		copied.HostImage = proto.Clone(c.HostImage).(*cubehost.HostImage)
	}

	return copied
}

func (cm *ContainersMap) DeepCopy() *ContainersMap {
	if cm == nil {
		return nil
	}

	cm.RLock()
	defer cm.RUnlock()

	copied := &ContainersMap{}
	if cm.ContainerMap != nil {
		copied.ContainerMap = make(map[string]*Container, len(cm.ContainerMap))
		for k, v := range cm.ContainerMap {
			copied.ContainerMap[k] = v.DeepCopy()
		}
	}

	return copied
}

func (ir ImageReference) DeepCopy() ImageReference {
	copied := ImageReference{
		ID:     ir.ID,
		Medium: ir.Medium,
	}

	if ir.References != nil {
		copied.References = make([]string, len(ir.References))
		copy(copied.References, ir.References)
	}

	return copied
}

func (s *StatusStorage) DeepCopy() *StatusStorage {
	if s == nil {
		return nil
	}
	s.RLock()
	defer s.RUnlock()
	return &StatusStorage{
		Status: s.Status,
	}
}
