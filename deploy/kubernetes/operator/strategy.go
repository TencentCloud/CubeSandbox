package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
)

const (
	pauseResume        = "pause-resume"
	upgradeStrategyKey = "cube.tencent.com/upgrade-strategy"
	upgradePhaseKey    = "cube.tencent.com/upgrade-phase"
	preparingPhase     = "preparing"
	finalizingPhase    = "finalizing"
)

type upgradeStrategyConfig struct {
	Type        string            `json:"type"`
	PauseResume pauseResumeConfig `json:"pauseResume"`
}

type pauseResumeConfig struct {
	DrainTimeoutSeconds  int    `json:"drainTimeoutSeconds"`
	PauseConcurrency     int    `json:"pauseConcurrency"`
	ResumeConcurrency    int    `json:"resumeConcurrency"`
	UploadPolicy         string `json:"uploadPolicy"`
	UploadTimeoutSeconds int    `json:"uploadTimeoutSeconds"`
}

func (config pauseResumeConfig) drainTimeout() time.Duration {
	return time.Duration(config.DrainTimeoutSeconds) * time.Second
}

type upgradeStrategy interface {
	Name() string
	Prepare(context.Context, *core.Node, *apps.StatefulSet, []string) (ready bool, phase string, err error)
	Finalize(context.Context, *core.Node, *apps.StatefulSet) (done bool, phase string, err error)
	Abort(ctx context.Context, set *apps.StatefulSet, retiring bool) (done bool, err error)
}

func (c *controller) newUpgradeStrategy(options settings) (upgradeStrategy, error) {
	switch options.UpgradeStrategy.Type {
	case pauseResume:
		return newPauseResumeStrategy(c, options)
	default:
		return nil, fmt.Errorf("unsupported upgrade strategy %q (supported: %s)", options.UpgradeStrategy.Type, pauseResume)
	}
}

func (c *controller) strategyForSet(options settings, set *apps.StatefulSet) (upgradeStrategy, error) {
	if name := set.Annotations[upgradeStrategyKey]; name != options.strategy.Name() {
		options.UpgradeStrategy.Type = name
		return c.newUpgradeStrategy(options)
	}
	return options.strategy, nil
}

func strategyPhase(stage, detail string) string {
	if detail == "" {
		return stage
	}
	return stage + ":" + detail
}

func isPreparingPhase(phase string) bool {
	return phase == preparingPhase || strings.HasPrefix(phase, preparingPhase+":")
}
