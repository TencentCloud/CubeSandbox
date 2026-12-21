// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	proxytypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubeproxy"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/pausesnap"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxlock"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/sandboxspec"
)

// restartedProxyPurgeTimeout covers InvalidateBackendCache's 3 attempts (3s
// each) plus 2 x 500ms backoff without blocking the 5s status-report batch.
const restartedProxyPurgeTimeout = 12 * time.Second

var numericPortRE = regexp.MustCompile(`^[0-9]+$`)

var (
	getPauseBindingForRouteRefreshFn = pausesnap.GetBySandbox
	readPublishedRouteFn             = localcache.ReadPublishedRoute
	publishedNodeIPFn                = localcache.PublishedNodeIP
	resolveNodeIPFn                  = localcache.ResolveNodeIP
	withSandboxRouteLockFn           = sandboxlock.WithLock
	enableExposedPortFn              = func() bool {
		cfg := config.GetConfig()
		return cfg != nil && cfg.CubeletConf != nil && cfg.CubeletConf.EnableExposedPort
	}
	invalidateRestartedProxyCacheFn = func(ctx context.Context, sandboxID, nodeIP string, evictions []localcache.RouteEviction) {
		evCopy := append([]localcache.RouteEviction(nil), evictions...)
		go func() {
			bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartedProxyPurgeTimeout)
			defer cancel()
			purgeEvictedRoutes(bgCtx, evCopy)
			if sandboxID != "" {
				if err := cubeproxy.InvalidateBackendCache(bgCtx, sandboxID, nodeIP); err != nil {
					log.G(bgCtx).Warnf("restart: invalidate CubeProxy cache sandbox=%s node=%s: %v", sandboxID, nodeIP, err)
				}
			}
		}()
	}
)

// RefreshRestartedProxyRoute rewrites a running sandbox's Redis proxy route
// after a Cubelet local restart (such as a node reboot or crash restart)
// allocated a new SandboxIP, host ports, or node endpoint. Unchanged routes
// short-circuit without taking a lock; actual rewrites serialize against
// pause/resume/delete under sandboxlock and re-verify state before writing.
func RefreshRestartedProxyRoute(ctx context.Context, sandboxID, hostID, sandboxIP string, ports map[string]string) error {
	sandboxID = strings.TrimSpace(sandboxID)
	hostID = strings.TrimSpace(hostID)
	sandboxIP = strings.TrimSpace(sandboxIP)
	if sandboxID == "" || sandboxIP == "" {
		return nil
	}

	// Fast lock-free check so unchanged routes (Create/Resume/stabilize)
	// incur zero lock overhead.
	proxy, err := planRestartedProxyRoute(ctx, sandboxID, hostID, sandboxIP, ports)
	if err != nil || proxy == nil {
		return err
	}

	return withSandboxRouteLockFn(ctx, sandboxID, sandboxlock.Options{
		Value:    "restart-route",
		TTL:      sandboxlock.DefaultTTL,
		FailFast: true,
	}, func(held context.Context) error {
		lockedProxy, err := planRestartedProxyRoute(held, sandboxID, hostID, sandboxIP, ports)
		if err != nil || lockedProxy == nil {
			return err
		}
		evictions, err := claimSandboxProxyMapFn(held, lockedProxy)
		localcache.PublishSandboxRouteInvalidate(held, sandboxID)
		if err != nil {
			if len(evictions) > 0 {
				invalidateRestartedProxyCacheFn(held, "", "", evictions)
			}
			return err
		}
		localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
			SandboxID: sandboxID,
			HostID:    lockedProxy.HostID,
			HostIP:    lockedProxy.HostIP,
		})
		invalidateRestartedProxyCacheFn(held, sandboxID, lockedProxy.HostIP, evictions)
		log.G(held).Infof("restart: refreshed proxy map sandbox=%s hostID=%s hostIP=%s sandboxIP=%s ports=%v",
			sandboxID, lockedProxy.HostID, lockedProxy.HostIP, lockedProxy.SandboxIP, lockedProxy.ContainerToHostPorts)
		return nil
	})
}

// planRestartedProxyRoute validates pause state, route ownership, and diffs
// the desired endpoint against the raw Redis Hash. Returns (nil, nil) when no
// rewrite should happen.
func planRestartedProxyRoute(ctx context.Context, sandboxID, hostID, sandboxIP string, ports map[string]string) (*proxytypes.SandboxProxyMap, error) {
	// Active pause/resume owns the route; never restore dial fields onto a
	// paused or resuming sandbox.
	rec, err := getPauseBindingForRouteRefreshFn(ctx, sandboxID)
	if err != nil && !errors.Is(err, pausesnap.ErrNotFound) && !errors.Is(err, pausesnap.ErrNotReady) {
		return nil, fmt.Errorf("check pause binding for %s: %w", sandboxID, err)
	}
	pauseFailed := false
	if rec != nil {
		status := strings.TrimSpace(rec.Status)
		if status != "" {
			if !strings.EqualFold(status, pausesnap.StatusFailed) {
				return nil, nil
			}
			pauseFailed = true
		}
	}

	raw, err := readPublishedRouteFn(sandboxID)
	if err != nil {
		return nil, fmt.Errorf("read published route for %s: %w", sandboxID, err)
	}
	storedHostIP := strings.TrimSpace(raw["HostIP"])
	if len(raw) == 0 || storedHostIP == "" {
		// Route is absent or already deleted; do not fabricate one without
		// its access policy fields.
		return nil, nil
	}
	if pauseFailed && strings.TrimSpace(raw["SandboxIP"]) == "" {
		// Pause already stripped dial fields before Complete failed and
		// marked the binding FAILED; do not restore them from an in-flight
		// pre-pause Running report.
		return nil, nil
	}

	hostIP := ""
	if hostID != "" {
		ip, ipErr := publishedNodeIPFn(hostID)
		if ipErr == nil {
			hostIP = strings.TrimSpace(ip)
		} else if !errors.Is(ipErr, redis.ErrNil) {
			return nil, fmt.Errorf("read node endpoint %s: %w", hostID, ipErr)
		}
	}
	if hostIP == "" {
		hostIP = strings.TrimSpace(resolveNodeIPFn(hostID, storedHostIP))
	}
	if hostIP == "" {
		hostIP = storedHostIP
	}

	storedHostID := strings.TrimSpace(raw["HostID"])
	if storedHostID != "" && hostID != "" && storedHostID != hostID {
		return nil, nil
	}
	if storedHostID == "" && hostID != "" && storedHostIP != hostIP {
		return nil, nil
	}
	effectiveHostID := hostID
	if effectiveHostID == "" {
		effectiveHostID = storedHostID
	}

	var desiredPorts map[string]string
	if enableExposedPortFn() {
		desiredPorts = sanitizeRoutePorts(ports)
	}

	// Backfill the stable routing name (issue #2005) from the persisted spec
	// when the stored route hash predates it, so a restart refresh repairs an
	// older route and teardown still releases the name pointer.
	storedName := strings.TrimSpace(raw["Name"])
	routeName := storedName
	if routeName == "" {
		if spec, err := sandboxspec.Get(ctx, sandboxID); err == nil && spec != nil {
			routeName = strings.TrimSpace(spec.Name)
		}
	}

	if storedHostID == effectiveHostID &&
		storedHostIP == hostIP &&
		strings.TrimSpace(raw["SandboxIP"]) == sandboxIP &&
		routeName == storedName &&
		routePortsEqualRaw(raw, desiredPorts) {
		return nil, nil
	}

	allowPublic := true
	if v, ok := raw["AllowPublicTraffic"]; ok {
		allowPublic, _ = strconv.ParseBool(v)
	}
	createdAt := strings.TrimSpace(raw["CreatedAt"])
	if createdAt == "" {
		createdAt = strconv.FormatInt(time.Now().UnixNano(), 10)
	}

	return &proxytypes.SandboxProxyMap{
		HostID:               effectiveHostID,
		HostIP:               hostIP,
		SandboxID:            sandboxID,
		Name:                 routeName,
		SandboxIP:            sandboxIP,
		CreatedAt:            createdAt,
		ContainerToHostPorts: desiredPorts,
		AllowPublicTraffic:   allowPublic,
		TrafficAccessToken:   raw["TrafficAccessToken"],
		MaskRequestHost:      raw["MaskRequestHost"],
	}, nil
}

func sanitizeRoutePorts(ports map[string]string) map[string]string {
	if len(ports) == 0 {
		return nil
	}
	out := make(map[string]string, len(ports))
	for k, v := range ports {
		ck := strings.TrimSpace(k)
		hv := strings.TrimSpace(v)
		if !numericPortRE.MatchString(ck) || !numericPortRE.MatchString(hv) {
			continue
		}
		cn, err1 := strconv.Atoi(ck)
		hn, err2 := strconv.Atoi(hv)
		if err1 != nil || err2 != nil || cn <= 0 || hn <= 0 {
			continue
		}
		out[ck] = hv
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func routePortsEqualRaw(raw, desired map[string]string) bool {
	rawCount := 0
	for k := range raw {
		if numericPortRE.MatchString(k) {
			rawCount++
		}
	}
	if rawCount != len(desired) {
		return false
	}
	for k, v := range desired {
		if raw[k] != v {
			return false
		}
	}
	return true
}
