// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/plugins/cube/internals/cubes"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// The volume locks serialize device I/O. mu protects the table, refs and FIFO
// and is never held across I/O or while taking a volume lock.
type memoryDevices struct {
	uncertain map[string]bool // only for unverifiable owners or bindings at startup
	mu        sync.Mutex
	idle      list.List // *memoryDevice in order of last release
	changed   chan struct{}
	entries   map[string]*memoryDevice
	dir       string
	ttl       time.Duration
	cancel    context.CancelFunc
	done      chan struct{}
}

// Only the attachment survives Cubelet restart. The pod's restore base and
// rollback guards are committed to CubeStore before the shim can use them.
type memoryAttachment struct {
	Path    string
	Binding cubestorDeviceIdentity
	// Most volumes use tpl-<id>-memory. Keep only non-standard ID mappings.
	Aliases []string `json:",omitempty"`
}

type memoryDevice struct {
	memoryAttachment
	refs       map[string]string // ref ID -> sandbox ID
	unrecorded bool              // first tmpfs write failed, retry before any handoff
	publishing bool
	idle       time.Time
	element    *list.Element
	pin        *os.File
}

func (m *memoryDevices) get(name string) *memoryDevice {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.entries[name]
}

func (m *memoryDevices) save(name string, d *memoryDevice) error {
	data, err := json.Marshal(d.memoryAttachment)
	if err != nil {
		return err
	}
	path := filepath.Join(m.dir, name)
	tmp := path + ".tmp"
	if err = os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// A missing binding or sysfs read error does not establish that the block
// device disappeared. A zero-size slot or a changed kernel inode does.
func (s *HybridStore) memoryBinding(d *memoryDevice) (cubestorDeviceIdentity, bool, error) {
	actual, err := s.deviceIdentity(d.Path)
	if err != nil {
		if errors.Is(err, errCubestorDeviceNotAttached) ||
			(errors.Is(err, errCubestorStaleBinding) && actual.SysfsIno != d.Binding.SysfsIno) {
			return actual, false, nil
		}
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Stat(d.Path); os.IsNotExist(statErr) {
				return actual, false, nil
			}
		}
		return actual, false, err
	}
	return actual, actual.matchesCached(d.Binding) && s.identityMatchesStore(actual), nil
}

// owners maps the canonical volume name of each possible restore to its users.
func (s *HybridStore) loadMemoryDevices(dir string, ttl time.Duration, owners map[string][]string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	m := &memoryDevices{entries: make(map[string]*memoryDevice), changed: make(chan struct{}, 1), dir: dir, ttl: ttl, done: make(chan struct{}), uncertain: make(map[string]bool)}
	defer func() {
		if s.memory != m {
			m.stop()
		}
	}()
	for _, f := range files {
		name := f.Name()
		if strings.HasSuffix(name, ".tmp") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		var d memoryDevice
		if json.Unmarshal(data, &d.memoryAttachment) != nil || d.Binding.Name != name {
			m.uncertain[name] = true
			log.G(context.Background()).Warnf("cubestor memory %s: invalid recovery record, skipping", name)
			continue
		}
		d.refs = make(map[string]string)
		for _, key := range append([]string{name}, d.Aliases...) {
			for _, owner := range owners[key] {
				d.refs[uuid.NewString()] = owner
			}
		}
		actual, matches, err := s.memoryBinding(&d)
		switch {
		case !s.identityMatchesStore(d.Binding) && (err != nil || actual.matchesCached(d.Binding)):
			// A frontend change may leave a stale record. Protect the old
			// export only while it might still exist on its original device.
			m.uncertain[name] = true
			log.G(context.Background()).Warnf("cubestor memory %s: cannot rule out a live binding on the previous endpoint", name)
			continue
		case err != nil:
			// Preserve the last verified binding. Idle eviction will recheck it.
			log.G(context.Background()).Warnf("cubestor memory %s: cannot verify binding: %v", name, err)
		case !matches:
			if len(d.refs) == 0 {
				if rmErr := os.Remove(filepath.Join(dir, name)); rmErr != nil && !os.IsNotExist(rmErr) {
					return rmErr
				}
				continue
			}
			m.uncertain[name] = true
			log.G(context.Background()).Warnf("cubestor memory %s: binding changed with live users", name)
			continue
		default:
			d.Binding = actual
			if len(d.refs) > 0 {
				d.pin = pinMemory(context.Background(), d.Path)
			}
			s.rememberDeviceWithIdentity(name, d.Path, actual, nil)
		}
		m.replace(name, &d)
	}
	s.memory = m
	return nil
}

// replace is called with the volume locked or during startup. Assign the
// timestamp under the queue lock so concurrent releases preserve FIFO order.
func (m *memoryDevices) replace(name string, d *memoryDevice) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.replaceLocked(name, d)
}

func (m *memoryDevices) replaceLocked(name string, d *memoryDevice) {
	head := m.idle.Front()
	if old := m.entries[name]; old != nil && old.element != nil {
		m.idle.Remove(old.element)
	}
	if d == nil {
		delete(m.entries, name)
	} else {
		d.element = nil
		d.idle = time.Time{}
		if len(d.refs) == 0 && !d.publishing && !m.uncertain[name] {
			d.idle = time.Now()
			d.element = m.idle.PushBack(d)
		}
		m.entries[name] = d
	}
	if head != m.idle.Front() {
		select {
		case m.changed <- struct{}{}:
		default:
		}
	}
}

func (m *memoryDevices) oldest() *memoryDevice {
	m.mu.Lock()
	defer m.mu.Unlock()
	if head := m.idle.Front(); head != nil {
		return head.Value.(*memoryDevice)
	}
	return nil
}

func (s *HybridStore) runMemorySweep() {
	m := s.memory
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	go func() {
		defer close(m.done)
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			if head := m.oldest(); head != nil {
				timer.Reset(time.Until(head.idle.Add(m.ttl)))
			} else {
				timer.Stop()
			}
			select {
			case <-ctx.Done():
				return
			case <-m.changed:
				// Coalesced notifications only invalidate the deadline. Re-read the head.
			case <-timer.C:
				s.sweepMemory(ctx, time.Now())
			}
		}
	}()
}

func (m *memoryDevices) stop() {
	if m.cancel != nil {
		m.cancel()
		<-m.done
	}
	m.mu.Lock()
	pins := make([]*os.File, 0, len(m.entries))
	for _, d := range m.entries {
		if d.pin != nil {
			pins = append(pins, d.pin)
		}
	}
	m.mu.Unlock()
	for _, pin := range pins {
		pin.Close()
	}
}

// Use the snapshot read lock even for template memory so a live sync can
// continue during acquire. The device is never handed out without a ref.
func (s *HybridStore) acquireMemory(ctx context.Context, name, kind, sandbox, snapshotID string) (string, string, error) {
	path, refID, err := s.tryAcquireMemory(ctx, name, kind, sandbox, snapshotID)
	if err != nil && ctx.Err() == nil {
		msg := strings.ToLower(err.Error())
		if (strings.Contains(msg, "too many open files") || strings.Contains(msg, "no space left on device") || strings.Contains(msg, "no free nbd")) && s.evictOldest(ctx) {
			return s.tryAcquireMemory(ctx, name, kind, sandbox, snapshotID)
		}
	}
	return path, refID, err
}

func (s *HybridStore) tryAcquireMemory(ctx context.Context, name, kind, sandbox, snapshotID string) (string, string, error) {
	if err := validateCubestorName(name); err != nil {
		return "", "", err
	}
	if err := validateCubestorKind(kind); err != nil {
		return "", "", err
	}
	if sandbox == "" {
		return "", "", errors.New("missing memory ref owner")
	}
	defer s.nameLocks.rlock(name)()
	defer s.restoreLocks.lock(name)()
	path, fresh, err := s.attachWithIdentityLocked(ctx, name)
	if err != nil {
		return "", "", err
	}
	refID := uuid.NewString()
	tracked, err := s.trackMemory(ctx, name, path, refID, sandbox, snapshotID, fresh)
	if err != nil {
		return "", "", err
	}
	if !tracked {
		return path, "", nil
	}
	return path, refID, nil
}

func (s *HybridStore) trackMemory(ctx context.Context, name, path, refID, sandbox, snapshotID string, fresh *cubestorDeviceIdentity) (bool, error) {
	m := s.memory
	old := m.get(name)
	var actual cubestorDeviceIdentity
	if fresh != nil {
		actual = *fresh
	} else {
		var err error
		actual, err = s.deviceIdentity(path)
		if err != nil {
			// Mirror findDevice/attachLocked: an already-attached device from a
			// pre-binding cubestord has no unified binding record yet. Keep it
			// unmanaged rather than failing restores across an online upgrade.
			if old == nil && errors.Is(err, errCubestorBindingNotFound) {
				return false, nil
			}
			return false, err
		}
	}
	if actual.Name != name || !s.identityMatchesStore(actual) {
		return false, fmt.Errorf("cubestor memory %s changed binding on %s", name, path)
	}
	same := old != nil && old.Path == path && actual.matchesCached(old.Binding)
	d := memoryDevice{memoryAttachment: memoryAttachment{Path: path}, refs: make(map[string]string)}
	if same {
		d = *old
	} else if old != nil {
		if len(old.refs) > 0 || old.publishing {
			return false, fmt.Errorf("cubestor memory %s changed binding on %s", name, path)
		}
		if old.Path != path {
			_, matches, err := s.memoryBinding(old)
			if err != nil {
				return false, err
			}
			if matches {
				return false, fmt.Errorf("cubestor memory %s still attached on %s", name, old.Path)
			}
		}
	}
	d.Binding = actual
	changed := !same || d.unrecorded
	if snapshotID != "" {
		key := cowTemplateMemoryName(snapshotID)
		if key != name && !slices.Contains(d.Aliases, key) {
			d.Aliases = append(slices.Clone(d.Aliases), key)
			changed = true
		}
	}
	var err error
	if changed {
		err = m.save(name, &d)
		d.unrecorded = err != nil
		if err != nil && (fresh == nil || same) {
			return false, fmt.Errorf("record memory attachment: %w", err)
		}
	}
	if !same && old != nil && old.pin != nil {
		old.pin.Close()
	}
	if err != nil {
		// No path was handed out. A verified new device can expire normally.
		m.replace(name, &d)
		return false, fmt.Errorf("record memory attachment: %w", err)
	}
	if d.pin == nil {
		d.pin = pinMemory(ctx, path)
	}
	m.mu.Lock()
	if refID == "" {
		d.publishing = true
	} else {
		d.refs[refID] = sandbox
	}
	m.replaceLocked(name, &d)
	m.mu.Unlock()
	return true, nil
}

// Keeping the block device open is an optimization, independent of ownership.
func pinMemory(ctx context.Context, path string) *os.File {
	f, err := os.Open(path)
	if err != nil {
		log.G(ctx).Warnf("cubestor memory pin %s: %v", path, err)
		return nil
	}
	return f
}

func (s *HybridStore) releaseMemory(name, refID string) {
	defer s.nameLocks.rlock(name)()
	defer s.restoreLocks.lock(name)()
	m := s.memory
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.entries[name]
	if old == nil || (refID == "" && !old.publishing) || (refID != "" && old.refs[refID] == "") {
		return
	}
	d := *old
	if refID == "" {
		d.publishing = false
	} else {
		delete(d.refs, refID)
	}
	m.replaceLocked(name, &d)
}

// Release only refs observed before taking the per-volume locks.
func (s *HybridStore) releaseSandboxMemory(sandbox, keep string) {
	m := s.memory
	if m == nil {
		return
	}
	type ref struct{ name, id string }
	var found []ref
	m.mu.Lock()
	for name, d := range m.entries {
		for id, owner := range d.refs {
			if owner == sandbox && id != keep {
				found = append(found, ref{name, id})
			}
		}
	}
	m.mu.Unlock()
	for _, r := range found {
		s.releaseMemory(r.name, r.id)
	}
}

func (s *HybridStore) evictOldest(ctx context.Context) bool {
	d := s.memory.oldest()
	return d != nil && !s.memory.uncertain[d.Binding.Name] && s.evictMemory(ctx, d.Binding.Name, d) == nil
}

// Scan all idle entries at expiry. Snapshot candidates before doing any
// blocking I/O. Acquire and release replace the entry, invalidating the scan.
func (s *HybridStore) sweepMemory(ctx context.Context, now time.Time) {
	m := s.memory
	var due []*memoryDevice
	m.mu.Lock()
	for elem := m.idle.Front(); elem != nil; elem = elem.Next() {
		d := elem.Value.(*memoryDevice)
		if now.Sub(d.idle) >= m.ttl {
			due = append(due, d)
		}
	}
	m.mu.Unlock()
	for _, d := range due {
		if ctx.Err() != nil {
			return
		}
		name := d.Binding.Name
		if err := s.evictMemory(ctx, name, d); err != nil {
			log.G(ctx).Warnf("expire cubestor memory %s: %v", name, err)
		}
	}
}

func (s *HybridStore) evictMemory(ctx context.Context, name string, candidate *memoryDevice) error {
	defer s.nameLocks.lock(name)()
	// An acquire followed by release replaces the entry even if it's idle again.
	if s.memory.get(name) != candidate || candidate.idle.IsZero() || s.memory.uncertain[name] {
		return nil
	}
	return s.deactivateLocked(ctx, name)
}

func (s *HybridStore) captureMemory(ctx context.Context, v *cowVolume) (*cowVolume, error) {
	if s.memory == nil {
		return v, nil
	}
	name := v.VolumeName
	defer s.nameLocks.lock(name)()
	if _, err := s.trackMemory(ctx, name, v.FilePath, "", "", "", nil); err != nil {
		return nil, errors.Join(err, s.deleteLocked(context.WithoutCancel(ctx), name))
	}
	return v, nil
}

func (s *HybridStore) finishMemoryPublish(names []string) {
	if s.memory == nil {
		return
	}
	for _, name := range names {
		if d := s.memory.get(name); d != nil && d.publishing {
			s.releaseMemory(name, "")
		}
	}
}

// Caller holds the volume write lock. Never rediscover a different device
// using a stale expiry decision. A failed disconnect remains retryable.
func (s *HybridStore) detachMemory(ctx context.Context, name string, d *memoryDevice) (err error) {
	// A failed detach must not leave an overdue head spinning the timer.
	next := *d
	defer func() {
		if err != nil && s.memory.get(name) == d {
			s.memory.replace(name, &next)
		}
	}()

	_, matches, err := s.memoryBinding(d)
	if err != nil {
		return err
	}
	if d.pin != nil {
		if matches {
			pinned, err := d.pin.Stat()
			if err != nil {
				return err
			}
			current, err := os.Stat(d.Path)
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			matches = err == nil && os.SameFile(pinned, current)
		}
		d.pin.Close()
		next.pin = nil
	}
	if matches {
		if err := s.detachExport(ctx, name); err != nil {
			return err
		}
	} else {
		s.forgetDevice(name)
	}
	s.memory.replace(name, nil)
	if err := os.Remove(filepath.Join(s.memory.dir, name)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Only called during recovery, before the worker or requests can run.
func (m *memoryDevices) markUncertain(name string) {
	m.uncertain[name] = true
	if d := m.get(name); d != nil {
		next := *d
		m.replace(name, &next)
	}
}

// RecoverCubestorMemory runs after RecoverAllCubebox, before admitting work.
// Only recorded attachments and confirmed restore bases are owned by this pool.
func RecoverCubestorMemory() error {
	if localStorage == nil {
		return nil
	}
	return localStorage.startCubestorMemory()
}

var cubestorMemoryDir = "/run/cubelet/cubestor-memory"

func (l *local) startCubestorMemory() error {
	s, ok := l.cubestorManager.(*HybridStore)
	if !ok {
		return nil
	}
	ttl := time.Duration(l.config.Cow.Cubestor.MemoryDeviceIdleTTL) * time.Second
	if ttl == 0 {
		ttl = time.Minute
	}
	var status cubes.RecoveryStatus
	if recovery, ok := l.cubeboxAPI.(interface{ RecoveryStatus() cubes.RecoveryStatus }); ok {
		status = recovery.RecoveryStatus()
	}
	owners := make(map[string][]string)
	add := func(owner string, ids []string) {
		for _, id := range ids {
			name := cowTemplateMemoryName(id)
			owners[name] = append(owners[name], owner)
		}
	}
	for owner, ids := range status.UncertainSandboxes {
		add(owner, ids)
	}
	for _, cb := range l.cubeboxAPI.List() {
		if cb.CurrentState() != cubebox.ContainerState_CONTAINER_PAUSED {
			add(cb.ID, cb.RecoveryMemorySources())
		}
	}
	if err := s.loadMemoryDevices(cubestorMemoryDir, ttl, owners); err != nil {
		return err
	}
	// A normal restart needs no CLI call. Only discover attachments without
	// a recorded binding (upgrades), or protect a partial inventory.
	for name, d := range s.memory.entries {
		delete(owners, name)
		for _, key := range d.Aliases {
			delete(owners, key)
		}
		if status.Incomplete {
			s.memory.markUncertain(name)
		}
	}
	if len(owners) == 0 && !status.Incomplete {
		s.runMemorySweep()
		return nil
	}
	// Enumerate once for all possible restore and rollback mappings.
	devices, err := s.listDevices(context.Background())
	if err != nil {
		s.memory.stop()
		return fmt.Errorf("recover cubestor devices: %w", err)
	}
	if status.Incomplete {
		for name := range devices {
			if strings.HasPrefix(name, "tpl-") && strings.HasSuffix(name, "-memory") {
				s.memory.markUncertain(name)
			}
		}
	}
	// Adopt legacy attachments missing a tmpfs record. Known failed pods
	// have ordinary refs too, until their destruction is confirmed.
	for name, sandboxes := range owners {
		if devices[name] == "" || s.memory.uncertain[name] {
			continue
		}
		for _, owner := range sandboxes {
			tracked, err := s.trackMemory(context.Background(), name, devices[name], uuid.NewString(), owner, "", nil)
			if !tracked {
				s.memory.markUncertain(name)
				log.G(context.Background()).Warnf("cannot verify cubestor memory %s on %s (error=%v)", name, devices[name], err)
				break
			}
		}
	}
	s.runMemorySweep()
	return nil
}
