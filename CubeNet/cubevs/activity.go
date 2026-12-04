// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubevs

import (
	"errors"
	"fmt"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

func monotonicNowNS() (uint64, error) {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil || now.Nano() <= 0 {
		return 0, fmt.Errorf("read monotonic clock: %w", err)
	}
	return uint64(now.Nano()), nil
}

// EnsureTAPActivity installs a baseline activity timestamp into mvm_meta when
// it is zero (e.g. a TAP created before last_active_ns existed), preserving
// any existing non-zero timestamp.
func EnsureTAPActivity(ifindex uint32) error {
	m, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		if isPinnedObjectNotExist(err) {
			return nil
		}
		return err
	}
	defer m.Close()

	var meta mvmMetadata
	if err := m.Lookup(&ifindex, &meta); err != nil {
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			return nil
		}
		return err
	}
	if meta.LastActiveNS != 0 {
		return nil
	}
	now, err := monotonicNowNS()
	if err != nil {
		return err
	}
	meta.LastActiveNS = now
	return m.Update(&ifindex, &meta, ebpf.UpdateExist)
}

// ReadPortMappingActivity returns the approximate monotonic activity timestamp
// (updated at most once per second) stored in mvm_meta for a TAP.
func ReadPortMappingActivity(ifindex uint32) (uint64, error) {
	m, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		return 0, err
	}
	defer m.Close()
	var meta mvmMetadata
	if err := m.Lookup(&ifindex, &meta); err != nil {
		return 0, err
	}
	if meta.LastActiveNS == 0 {
		return 0, ebpf.ErrKeyNotExist
	}
	return meta.LastActiveNS, nil
}
