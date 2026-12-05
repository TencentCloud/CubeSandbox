// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubevs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/perf"
	"golang.org/x/sys/unix"
)

const (
	mapNameSandboxActivity = "tap_activity"
	mapNameActivityEvents  = "activity_events"
)

type activitySample struct {
	Lock, Reserved uint32
	LastNS         uint64
	NotifiedNS     uint64
}

func resetActivity(ifindex uint32) {
	m, err := loadPinnedMap(mapNameSandboxActivity)
	if err != nil {
		if !isPinnedObjectNotExist(err) {
			log.Printf("cubevs: activity map unavailable: %v", err)
		}
		return
	}
	defer m.Close()
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil || now.Nano() <= 0 {
		_ = m.Delete(ifindex)
		return
	}
	// Start a fresh window even when a sandbox keeps its ifindex on rollback.
	if err := m.Put(ifindex, activitySample{LastNS: uint64(now.Nano())}); err != nil {
		_ = m.Delete(ifindex)
		log.Printf("cubevs: cannot reset activity for TAP %d: %v", ifindex, err)
	}
}

func removeActivity(ifindex uint32) {
	m, err := loadPinnedMap(mapNameSandboxActivity)
	if err == nil {
		defer m.Close()
		err = m.Delete(ifindex)
	}
	if err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) && !isPinnedObjectNotExist(err) {
		log.Printf("cubevs: cannot remove activity for TAP %d: %v", ifindex, err)
	}
}

// EnsureTAPActivity installs a baseline activity entry when missing, preserving
// any existing timestamp. Recovery paths call this so surviving sandboxes after
// an in-place upgrade participate in inbound activity tracking.
func EnsureTAPActivity(ifindex uint32) error {
	m, err := loadPinnedMap(mapNameSandboxActivity)
	if err != nil {
		if isPinnedObjectNotExist(err) {
			return nil
		}
		return err
	}
	defer m.Close()
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil || now.Nano() <= 0 {
		return fmt.Errorf("read monotonic clock: %w", err)
	}
	err = m.Update(ifindex, activitySample{LastNS: uint64(now.Nano())}, ebpf.UpdateNoExist)
	if errors.Is(err, ebpf.ErrKeyExist) {
		return nil
	}
	return err
}

// ReadPortMappingActivity returns the monotonic activity timestamp of a TAP.
func ReadPortMappingActivity(ifindex uint32) (uint64, error) {
	m, err := loadPinnedMap(mapNameSandboxActivity)
	if err != nil {
		return 0, err
	}
	defer m.Close()
	var sample activitySample
	if err := m.LookupWithFlags(ifindex, &sample, ebpf.LookupLock); err != nil {
		return 0, err
	}
	return sample.LastNS, nil
}

type ActivityEvent struct {
	AtNS    uint64
	Ifindex uint32
}

// ActivityReader reads best-effort hints. Lost samples do not invalidate
// ReadPortMappingActivity. Close the reader to interrupt a blocked Read.
type ActivityReader struct{ reader *perf.Reader }

func NewActivityReader() (*ActivityReader, error) {
	m, err := loadPinnedMap(mapNameActivityEvents)
	if err != nil {
		return nil, err
	}
	defer m.Close()
	r, err := perf.NewReader(m, os.Getpagesize())
	if err != nil {
		return nil, err
	}
	return &ActivityReader{reader: r}, nil
}

func (r *ActivityReader) Close() error { return r.reader.Close() }

// Read returns either an event or a nonzero count of lost events.
func (r *ActivityReader) Read() (ActivityEvent, uint64, error) {
	rec, err := r.reader.Read()
	if err != nil || rec.LostSamples != 0 {
		return ActivityEvent{}, rec.LostSamples, err
	}
	event, err := decodeActivityEvent(rec.RawSample)
	return event, 0, err
}

func decodeActivityEvent(raw []byte) (ActivityEvent, error) {
	if len(raw) < 16 || len(raw) >= 24 || binary.NativeEndian.Uint32(raw[12:16]) != 2 {
		return ActivityEvent{}, fmt.Errorf("invalid cubevs activity record (length %d)", len(raw))
	}
	return ActivityEvent{
		AtNS:    binary.NativeEndian.Uint64(raw[:8]),
		Ifindex: binary.NativeEndian.Uint32(raw[8:12]),
	}, nil
}
