// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package buildstep carries fine-grained progress of the current build step
// (layers applied, bytes written, hashed or uploaded) from deep inside a
// build to the job reporter, through the context.
package buildstep

import (
	"context"
	"io"

	basetypes "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/types"
)

const (
	UnitLayers  = basetypes.BuildStepUnitLayers
	UnitBytes   = basetypes.BuildStepUnitBytes
	UnitPercent = basetypes.BuildStepUnitPercent
)

// Progress is one snapshot of the running step. Total is zero when the step
// has no measurable size.
type Progress struct {
	Step  string
	Unit  string
	Done  int64
	Total int64
}

// Func receives step progress. It is called from build goroutines and must be
// safe for concurrent use.
type Func func(Progress)

type ctxKey struct{}

// WithReporter returns a context whose Report calls go to fn.
func WithReporter(ctx context.Context, fn Func) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, fn)
}

func reporter(ctx context.Context) Func {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(ctxKey{}).(Func)
	return fn
}

// Report publishes step progress. It is a no-op without a reporter.
func Report(ctx context.Context, step, unit string, done, total int64) {
	if fn := reporter(ctx); fn != nil {
		fn(Progress{Step: step, Unit: unit, Done: done, Total: total})
	}
}

// Reader reports the bytes read from r as progress of step.
func Reader(ctx context.Context, step string, r io.Reader, total int64) io.Reader {
	fn := reporter(ctx)
	if fn == nil {
		return r
	}
	fn(Progress{Step: step, Unit: UnitBytes, Total: total})
	return &countingReader{r: r, step: step, total: total, fn: fn}
}

type countingReader struct {
	r     io.Reader
	step  string
	done  int64
	total int64
	fn    Func
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.done += int64(n)
		c.fn(Progress{Step: c.step, Unit: UnitBytes, Done: c.done, Total: c.total})
	}
	return n, err
}
