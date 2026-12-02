package main

import (
	"context"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
)

type migrateTapStrategy struct{}

func (migrateTapStrategy) Name() string { return migrateTap }

func (migrateTapStrategy) Prepare(context.Context, *core.Node, *apps.StatefulSet) (bool, string, error) {
	return true, "", nil
}

func (migrateTapStrategy) Finalize(context.Context, *core.Node, *apps.StatefulSet) (bool, string, error) {
	return true, "", nil
}

func (migrateTapStrategy) Abort(context.Context, *apps.StatefulSet, bool) (bool, error) {
	return true, nil
}
