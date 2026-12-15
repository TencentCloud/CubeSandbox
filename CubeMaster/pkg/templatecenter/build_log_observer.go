// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package templatecenter

import (
	"context"
	"sync"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
)

// Keep database waits out of the snapshot RPC receive loop. A slow writer
// must not prevent the client from receiving the result before its deadline.
// The caller drains the queue before publishing a terminal job status.
func observeBuildLogs(ctx context.Context, jobID string, target *node.Node, phase string) (context.Context, func()) {
	if jobID == "" || !isReady() {
		return ctx, func() {}
	}
	send, flush := buildLogQueue(func(events []BuildEvent) { recordBuildEvents(ctx, events) })
	return cubelet.WithBuildObserver(ctx, func(stream, code string) {
		if e, ok := nodeDiagnostic(jobID, target, stream, code); ok {
			e.Phase = phase
			send(e)
		}
	}), flush
}

// One producer per RPC. The queue covers the node's 128-frame history plus
// one of each distinct diagnostic. Backpressure bounds memory on newer nodes.
func buildLogQueue(write func([]BuildEvent)) (func(BuildEvent), func()) {
	queue := make(chan BuildEvent, 192)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for first := range queue {
			n := len(queue)
			batch := make([]BuildEvent, 1, n+1)
			batch[0] = first
			for i := 0; i < n; i++ {
				batch = append(batch, <-queue)
			}
			write(batch)
		}
	}()
	flush := sync.OnceFunc(func() { close(queue); <-done })
	return func(e BuildEvent) { queue <- e }, flush
}
