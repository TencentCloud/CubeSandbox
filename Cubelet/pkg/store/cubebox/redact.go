// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"

// RedactForLog returns a shallow log-safe copy of cb with OriginalRequest
// omitted and plugin volume private state stripped from Metadata.Annotations.
// The original CubeBox is never mutated.
func (cb *CubeBox) RedactForLog() *CubeBox {
	if cb == nil {
		return nil
	}
	out := &CubeBox{
		Namespace:                              cb.Namespace,
		AppID:                                  cb.AppID,
		IP:                                     cb.IP,
		PortMappings:                           cb.PortMappings,
		CGroupPath:                             cb.CGroupPath,
		FirstContainerName:                     cb.FirstContainerName,
		Containers:                             cb.Containers,
		ContainersMap:                          cb.ContainersMap,
		NumaNode:                               cb.NumaNode,
		Queues:                                 cb.Queues,
		OciRuntime:                             cb.OciRuntime,
		Endpoint:                               cb.Endpoint,
		PodConfig:                              cb.PodConfig,
		VirtiofsMap:                            cb.VirtiofsMap,
		Volumes:                                cb.Volumes,
		NetworkType:                            cb.NetworkType,
		RuntimeHandler:                         cb.RuntimeHandler,
		ExposedPorts:                           cb.ExposedPorts,
		CubeNetworkConfig:                      cb.CubeNetworkConfig,
		HotPlugDevices:                         cb.HotPlugDevices,
		HotPlugDisk:                            cb.HotPlugDisk,
		Version:                                cb.Version,
		Status:                                 cb.Status,
		RequestSource:                          cb.RequestSource,
		UserDeleteMark:                         cb.UserDeleteMark,
		LocalRunTemplate:                       cb.LocalRunTemplate,
		ComponentVersions:                      cb.ComponentVersions,
		RootfsWritableLayer:                    cb.RootfsWritableLayer,
		ImageReferences:                        cb.ImageReferences,
		HostMetricsBaseline:                    cb.HostMetricsBaseline,
		HostMetricsBaselineMissingAtAssignment: cb.HostMetricsBaselineMissingAtAssignment,
		GuestMetricsEpoch:                      cb.GuestMetricsEpoch,
		MemoryLineage:                          cb.MemoryLineage,
	}
	cb.Metadata.copyInto(&out.Metadata, false)
	cubebox.RedactPluginVolumeAnnotations(out.Metadata.Annotations)
	return out
}
