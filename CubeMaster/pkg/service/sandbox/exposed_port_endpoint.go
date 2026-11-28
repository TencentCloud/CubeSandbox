// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
)

const (
	ExposedPortModeTapIP    = "tap_ip"
	ExposedPortModeHostPort = "host_port"

	// ExposedPortUnavailablePaused: the sandbox is paused; Resume assigns a
	// new endpoint.
	ExposedPortUnavailablePaused = "paused"
	// ExposedPortUnavailable: the sandbox route has no dial address for the
	// caller (e.g. its addresses were reassigned after a node restart).
	ExposedPortUnavailable = "unavailable"
)

// ErrExposedPortUnavailable reports that the route carries no address the
// caller could dial; the port itself may well be exposed.
var ErrExposedPortUnavailable = errors.New("exposed port endpoint is unavailable")

type ExposedPortEndpoint struct {
	Address       string
	Mode          string
	HostIP        string
	SandboxIP     string
	ContainerPort int32
	HostPort      int32
}

func ResolveExposedPortEndpoint(callerHostIP string, proxyMap *proxytypes.SandboxProxyMap, containerPort int32) (*ExposedPortEndpoint, error) {
	if proxyMap == nil {
		return nil, fmt.Errorf("sandbox proxy metadata is missing")
	}
	if containerPort <= 0 {
		return nil, fmt.Errorf("container port %d is invalid", containerPort)
	}
	sandboxIP := strings.TrimSpace(proxyMap.SandboxIP)
	if sandboxIP == "" && len(proxyMap.ContainerToHostPorts) == 0 {
		// Every dial field is gone: the route was released by a pause or
		// displaced by another sandbox that now owns its addresses.
		return nil, ErrExposedPortUnavailable
	}

	containerPortStr := strconv.Itoa(int(containerPort))
	if callerHostIP != "" && callerHostIP == proxyMap.HostIP {
		if sandboxIP == "" {
			return nil, fmt.Errorf("%w: sandbox ip is empty for local endpoint resolution", ErrExposedPortUnavailable)
		}
		return &ExposedPortEndpoint{
			Address:       net.JoinHostPort(sandboxIP, containerPortStr),
			Mode:          ExposedPortModeTapIP,
			HostIP:        proxyMap.HostIP,
			SandboxIP:     sandboxIP,
			ContainerPort: containerPort,
		}, nil
	}

	if proxyMap.HostIP == "" {
		return nil, fmt.Errorf("%w: host ip is empty for host-port endpoint resolution", ErrExposedPortUnavailable)
	}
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
		SandboxIP:     proxyMap.SandboxIP,
		ContainerPort: containerPort,
		HostPort:      int32(hostPort),
	}, nil
}
