// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"context"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"sync"
)

type storeViewCubeboxAPI struct {
	fakeCubeboxAPI
	mu     sync.Mutex
	byID   map[string]*cubeboxstore.CubeBox
	list   []*cubeboxstore.CubeBox
	getErr error
}

func (f *storeViewCubeboxAPI) Get(_ context.Context, id string) (*cubeboxstore.CubeBox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.byID[id], nil
}

func (f *storeViewCubeboxAPI) List() []*cubeboxstore.CubeBox {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.list
}

func (f *storeViewCubeboxAPI) replaceRow(id string, status cubeboxstore.Status, sb *cubeboxstore.CubeBox) {
	f.mu.Lock()
	defer f.mu.Unlock()
	next := sandboxWithResourceForTest(id, status, "1000m", sb.ResourceWithOverHead.HostMemQ.String(), 1, 0, 0)
	next.SandboxID = id
	f.byID[id] = next
	for i, cur := range f.list {
		if cur != nil && cur.ID == id {
			f.list[i] = next
		}
	}
}

func (f *storeViewCubeboxAPI) dropRow(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.byID, id)
	kept := f.list[:0]
	for _, cur := range f.list {
		if cur != nil && cur.ID == id {
			continue
		}
		kept = append(kept, cur)
	}
	f.list = kept
}
