// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
)

const (
	ExposedPortModeHostPort = "host_port"
)

type ExposedPortEndpoint struct {
	Address       string
	Mode          string
	HostIP        string
	ContainerPort int32
	HostPort      int32
}

func ResolveExposedPortEndpoint(proxyMap *proxytypes.SandboxProxyMap, containerPort int32) (*ExposedPortEndpoint, error) {
	if proxyMap == nil {
		return nil, fmt.Errorf("sandbox proxy metadata is missing")
	}
	if containerPort <= 0 {
		return nil, fmt.Errorf("container port %d is invalid", containerPort)
	}

	// Pause and displacement remove every dial field (every port mapping) at
	// once: the sandbox has no address right now, and the one it had may belong
	// to another sandbox. Errors name the container port so CubeAPI answers 404
	// rather than 500.
	if len(proxyMap.ContainerToHostPorts) == 0 {
		return nil, fmt.Errorf("container port %d has no endpoint: the sandbox is paused or its address was reassigned", containerPort)
	}

	if proxyMap.HostIP == "" {
		return nil, fmt.Errorf("host ip is empty for host-port endpoint resolution")
	}
	containerPortStr := strconv.Itoa(int(containerPort))
	hostPortStr, ok := proxyMap.ContainerToHostPorts[containerPortStr]
	if !ok || strings.TrimSpace(hostPortStr) == "" {
		return nil, fmt.Errorf("host port mapping for container port %s is missing", containerPortStr)
	}
	hostPort, err := strconv.Atoi(hostPortStr)
	if err != nil {
		return nil, fmt.Errorf("host port mapping for container port %s is invalid: %w", containerPortStr, err)
	}
	return &ExposedPortEndpoint{
		Address:       net.JoinHostPort(proxyMap.HostIP, hostPortStr),
		Mode:          ExposedPortModeHostPort,
		HostIP:        proxyMap.HostIP,
		ContainerPort: containerPort,
		HostPort:      int32(hostPort),
	}, nil
}
