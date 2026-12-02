package netupgrade

import (
	"fmt"
	"log"
	"net/netip"
	"os"
	"runtime"
	"strings"
)

const (
	StrategyMigrateTap  = "migrate-tap"
	StrategyPauseResume = "pause-resume"
)

type InitOptions struct {
	PinDir       string
	SandboxCIDR  string
	IfindexFloor int
}

func RunGate(strategy, device string) error {
	switch strategy {
	case StrategyMigrateTap:
		return installStartupGate(device)
	case StrategyPauseResume:
	default:
		return fmt.Errorf("unsupported upgrade strategy %q", strategy)
	}
	return nil
}

func RunInit(strategy string, opts InitOptions) error {
	if strategy != StrategyMigrateTap && strategy != StrategyPauseResume {
		return fmt.Errorf("unsupported upgrade strategy %q", strategy)
	}
	runtime.LockOSThread()
	if strategy == StrategyPauseResume {
		return cleanupStaleAnchors(opts.PinDir)
	}
	prefix, err := netip.ParsePrefix(opts.SandboxCIDR)
	if err != nil || !prefix.Addr().Is4() || opts.IfindexFloor < 1 {
		return fmt.Errorf("a valid IPv4 sandbox-cidr and positive ifindex-floor are required")
	}
	return runMigrateTapInit(opts.PinDir, prefix, opts.IfindexFloor)
}

func StartupHookFromEnv() func() error {
	strategy := strings.TrimSpace(os.Getenv("CUBE_UPGRADE_STRATEGY"))
	if strategy != StrategyMigrateTap {
		return nil
	}
	return func() error {
		removed, err := update(false, "", run)
		if err != nil {
			return err
		}
		if removed {
			log.Print("Pod startup gate removed after network recovery")
		}
		return nil
	}
}
