package main

import (
	"context"
	"fmt"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
)

const (
	migrateTap         = "migrate-tap"
	upgradeStrategyKey = "cube.tencent.com/upgrade-strategy"
	upgradePhaseKey    = "cube.tencent.com/upgrade-phase"
	preparingPhase     = "preparing"
	finalizingPhase    = "finalizing"
)

type upgradeStrategyConfig struct {
	Type string `json:"type"`
}

type upgradeStrategy interface {
	Name() string
	// When ready, a nonempty phase requests finalization.
	Prepare(context.Context, *core.Node, *apps.StatefulSet, *apps.StatefulSet) (ready bool, phase string, err error)
	Finalize(context.Context, *core.Node, *apps.StatefulSet) (done bool, phase string, err error)
	Abort(context.Context, *core.Node, *apps.StatefulSet) error
}

func newUpgradeStrategy(config upgradeStrategyConfig) (upgradeStrategy, error) {
	if config.Type == migrateTap {
		return migrateTapStrategy{}, nil
	}
	return nil, fmt.Errorf("unsupported upgrade strategy %q (supported: %s)", config.Type, migrateTap)
}

type migrateTapStrategy struct{}

func (migrateTapStrategy) Name() string { return migrateTap }

func (migrateTapStrategy) Prepare(context.Context, *core.Node, *apps.StatefulSet, *apps.StatefulSet) (bool, string, error) {
	return true, "", nil
}

func (migrateTapStrategy) Finalize(context.Context, *core.Node, *apps.StatefulSet) (bool, string, error) {
	return true, "", nil
}

func (migrateTapStrategy) Abort(context.Context, *core.Node, *apps.StatefulSet) error { return nil }

func strategyForSet(configured upgradeStrategy, set *apps.StatefulSet) (upgradeStrategy, error) {
	if name := set.Annotations[upgradeStrategyKey]; name != "" && name != configured.Name() {
		return newUpgradeStrategy(upgradeStrategyConfig{Type: name})
	}
	return configured, nil
}

func strategyPhase(stage, detail string) string {
	if detail == "" {
		return stage
	}
	return stage + ":" + detail
}
