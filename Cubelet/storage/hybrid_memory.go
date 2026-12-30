// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	cubeboxstore "github.com/tencentcloud/CubeSandbox/Cubelet/pkg/store/cubebox"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/utils"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
)

// The volume locks serialize device I/O. mu protects the table, refs and FIFO
// and is never held across I/O or while taking a volume lock.
type memoryDevices struct {
	mu        sync.Mutex
	closed    bool
	idle      list.List // *memoryDevice in order of last release
	changed   chan struct{}
	entries   map[string]*memoryDevice
	pending   map[string]map[string]string // volume -> ref ID -> sandbox before binding verification
	bySandbox map[string]map[string]string // sandbox ID -> ref ID -> volume name
	dir       string
	ttl       time.Duration
	label     string
	stopOnce  sync.Once
	cancel    context.CancelFunc
	done      chan struct{}
}

func (m *memoryDevices) kindLabel() string {
	if m.label != "" {
		return m.label
	}
	return "memory"
}

// Only the attachment survives Cubelet restart. The pod's restore base and
// rollback guards are committed to CubeStore before the shim can use them.
type memoryAttachment struct {
	Path    string
	Binding cubestorDeviceIdentity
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

func (m *memoryDevices) has(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.entries[name] != nil || len(m.pending[name]) > 0
}

func (m *memoryDevices) isPublishing(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.entries[name]
	return d != nil && d.publishing
}

func (m *memoryDevices) save(name string, att memoryAttachment) error {
	data, err := json.Marshal(att)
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
			((errors.Is(err, errCubestorStaleBinding) || errors.Is(err, errCubestorBindingNotFound)) &&
				actual.SysfsIno != 0 && actual.SysfsIno != d.Binding.SysfsIno) {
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
func (s *HybridStore) loadDevices(dir string, ttl time.Duration, label string, owners map[string][]string) (loaded *memoryDevices, err error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	m := &memoryDevices{
		entries:   make(map[string]*memoryDevice),
		pending:   make(map[string]map[string]string),
		bySandbox: make(map[string]map[string]string),
		changed:   make(chan struct{}, 1),
		dir:       dir,
		ttl:       ttl,
		label:     label,
		done:      make(chan struct{}),
	}
	defer func() {
		if loaded != m {
			m.closePins()
		}
	}()
	kind := m.kindLabel()
	for _, f := range files {
		name := f.Name()
		if f.IsDir() || strings.HasSuffix(name, ".tmp") {
			continue
		}
		recordPath := filepath.Join(dir, name)
		data, err := os.ReadFile(recordPath)
		if err != nil {
			return nil, err
		}
		var d memoryDevice
		if json.Unmarshal(data, &d.memoryAttachment) != nil || d.Binding.Name != name {
			log.G(context.Background()).Warnf("cubestor %s %s: invalid recovery record, removing", kind, name)
			_ = os.Remove(recordPath)
			continue
		}
		if !s.identityMatchesStore(d.Binding) {
			// Stale record from a previous frontend/endpoint; leave the old
			// export untouched and drop the stale tmpfs file.
			log.G(context.Background()).Warnf("cubestor %s %s: endpoint changed, dropping stale record", kind, name)
			_ = os.Remove(recordPath)
			continue
		}
		d.refs = make(map[string]string)
		for _, owner := range owners[name] {
			d.refs[uuid.NewString()] = owner
		}
		actual, matches, err := s.memoryBinding(&d)
		switch {
		case err != nil:
			// Preserve the last verified binding. Idle eviction will recheck it.
			log.G(context.Background()).Warnf("cubestor %s %s: cannot verify binding: %v", kind, name, err)
		case !matches:
			if rmErr := os.Remove(recordPath); rmErr != nil && !os.IsNotExist(rmErr) {
				return nil, rmErr
			}
			continue
		default:
			d.Binding = actual
			if len(d.refs) > 0 {
				d.pin = pinDevice(context.Background(), kind, d.Path)
			}
			s.rememberDeviceWithIdentity(name, d.Path, actual, nil)
		}
		for id, owner := range d.refs {
			m.indexRefLocked(name, id, owner)
		}
		m.replaceLocked(name, &d)
	}
	return m, nil
}

// Keep live owners even when the daemon or a legacy binding is unavailable.
// No device is pinned, persisted or eligible for eviction until verified.
func (m *memoryDevices) deferRef(name, refID, sandbox string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	if m.pending[name] == nil {
		m.pending[name] = make(map[string]string)
	}
	m.pending[name][refID] = sandbox
	m.indexRefLocked(name, refID, sandbox)
	return true
}

func (m *memoryDevices) indexRefLocked(name, refID, sandbox string) {
	refs := m.bySandbox[sandbox]
	if refs == nil {
		refs = make(map[string]string)
		m.bySandbox[sandbox] = refs
	}
	refs[refID] = name
}

func (m *memoryDevices) unindexRefLocked(refID, sandbox string) {
	refs := m.bySandbox[sandbox]
	if refs == nil {
		return
	}
	delete(refs, refID)
	if len(refs) == 0 {
		delete(m.bySandbox, sandbox)
	}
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
	old := m.entries[name]
	if old != nil && old.element != nil {
		m.idle.Remove(old.element)
	}
	if d == nil {
		if old != nil {
			for id, owner := range old.refs {
				m.unindexRefLocked(id, owner)
			}
		}
		delete(m.entries, name)
	} else {
		if d.refs == nil {
			d.refs = make(map[string]string)
		}
		if refs := m.pending[name]; len(refs) > 0 {
			maps.Copy(d.refs, refs)
			delete(m.pending, name)
		}
		d.element = nil
		d.idle = time.Time{}
		if len(d.refs) == 0 && !d.publishing {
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

func (s *HybridStore) runDeviceSweep(m *memoryDevices) {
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
				s.sweepDevices(ctx, m, time.Now())
			}
		}
	}()
}

func (m *memoryDevices) closePins() {
	m.mu.Lock()
	m.closed = true
	pins := make([]*os.File, 0, len(m.entries))
	for _, d := range m.entries {
		if d.pin != nil {
			pins = append(pins, d.pin)
			d.pin = nil
		}
	}
	m.mu.Unlock()
	for _, pin := range pins {
		_ = pin.Close()
	}
}

func (m *memoryDevices) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

func (m *memoryDevices) stop() {
	m.stopOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		m.mu.Unlock()
		if m.cancel != nil {
			m.cancel()
			<-m.done
		}
		m.closePins()
	})
}

// Use the snapshot read lock even for template memory so a live sync can
// continue during acquire. The device is never handed out without a ref.
func (s *HybridStore) acquireMemory(ctx context.Context, name, sandbox, snapshotID string) (string, uint64, string, error) {
	if err := validateCubestorName(name); err != nil {
		return "", 0, "", err
	}
	// Restart recovery derives the volume name from the snapshot ID alone.
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID != "" && name != cowTemplateMemoryName(snapshotID) {
		return "", 0, "", fmt.Errorf("unexpected cubestor memory volume %q for snapshot %q", name, snapshotID)
	}
	if sandbox == "" {
		return "", 0, "", errors.New("missing memory ref owner")
	}
	defer s.nameLocks.rlock(name)()
	defer s.restoreLocks.lock(name)()
	if s.memory.isClosed() {
		return "", 0, "", errors.New("cubestor memory pool closed")
	}
	att, err := s.attachWithPolicyAndIdentityLocked(ctx, name, true)
	if err != nil {
		return "", 0, "", err
	}
	refID := uuid.NewString()
	tracked, actual, err := s.trackDevice(ctx, s.memory, name, att, refID, sandbox)
	if err != nil {
		return "", 0, "", err
	}
	if !tracked {
		if !s.memory.deferRef(name, refID, sandbox) {
			return "", 0, "", errors.New("cubestor memory pool closed")
		}
		return att.path, 0, refID, nil
	}
	return att.path, actual.SizeBytes, refID, nil
}

func (s *HybridStore) trackDevice(ctx context.Context, m *memoryDevices, name string, att cubestorAttachment, refID, sandbox string) (bool, cubestorDeviceIdentity, error) {
	kind := m.kindLabel()
	path := att.path
	var actual cubestorDeviceIdentity
	if att.identity != nil {
		actual = *att.identity
	} else {
		var err error
		actual, err = s.deviceIdentity(path)
		if err != nil {
			// Mirror findDevice/attachLocked: an already-attached device from a
			// pre-binding cubestord has no unified binding record yet. Keep it
			// unmanaged rather than failing restores across an online upgrade.
			if m.get(name) == nil && errors.Is(err, errCubestorBindingNotFound) {
				return false, actual, nil
			}
			return false, actual, err
		}
	}
	if actual.Name != name || !s.identityMatchesStore(actual) {
		return false, actual, fmt.Errorf("cubestor %s %s changed binding on %s", kind, name, path)
	}

	// Snapshot the current entry metadata under m.mu so concurrent m.stop()
	// (which sets closed and clears pins under m.mu) cannot race with reads here.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return false, actual, fmt.Errorf("cubestor %s pool closed", kind)
	}
	old := m.entries[name]
	var (
		same       bool
		oldBusy    bool
		oldPath    string
		oldBinding cubestorDeviceIdentity
		unrecorded bool
		hasPin     bool
	)
	if old != nil {
		oldPath = old.Path
		oldBinding = old.Binding
		same = oldPath == path && actual.matchesCached(oldBinding)
		oldBusy = len(old.refs) > 0 || old.publishing
		unrecorded = old.unrecorded
		hasPin = old.pin != nil
	}
	m.mu.Unlock()

	if old != nil && !same {
		if oldBusy {
			return false, actual, fmt.Errorf("cubestor %s %s changed binding on %s", kind, name, path)
		}
		if oldPath != path {
			_, matches, err := s.memoryBinding(&memoryDevice{memoryAttachment: memoryAttachment{Path: oldPath, Binding: oldBinding}})
			if err != nil {
				return false, actual, err
			}
			if matches {
				return false, actual, fmt.Errorf("cubestor %s %s still attached on %s", kind, name, oldPath)
			}
		}
	}

	attachment := memoryAttachment{Path: path, Binding: actual}
	var saveErr error
	if !same || unrecorded {
		saveErr = m.save(name, attachment)
		if saveErr != nil && (!att.fresh || same) {
			return false, actual, fmt.Errorf("record %s attachment: %w", kind, saveErr)
		}
	}
	var newPin *os.File
	if saveErr == nil && (!same || !hasPin) {
		newPin = pinDevice(ctx, kind, path)
	}

	var closePin *os.File
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		if newPin != nil {
			_ = newPin.Close()
		}
		return false, actual, fmt.Errorf("cubestor %s pool closed", kind)
	}
	old = m.entries[name]
	if saveErr != nil {
		// No path was handed out. A verified new device can expire normally.
		if !same && old != nil {
			closePin = old.pin
			old.pin = nil
		}
		d := &memoryDevice{
			memoryAttachment: attachment,
			refs:             make(map[string]string),
			unrecorded:       true,
		}
		m.replaceLocked(name, d)
		m.mu.Unlock()
		if closePin != nil {
			_ = closePin.Close()
		}
		return false, actual, fmt.Errorf("record %s attachment: %w", kind, saveErr)
	}

	var d *memoryDevice
	if same && old != nil {
		if !old.idle.IsZero() {
			// Replace the pointer when leaving idle so an in-flight sweepDevices
			// holding the old pointer observes the change without mutating old.idle.
			copied := *old
			d = &copied
		} else {
			d = old
		}
		d.memoryAttachment = attachment
		d.unrecorded = false
		if d.pin == nil {
			d.pin = newPin
		} else {
			closePin = newPin
		}
	} else {
		if old != nil {
			closePin = old.pin
			old.pin = nil
		}
		d = &memoryDevice{
			memoryAttachment: attachment,
			refs:             make(map[string]string),
			pin:              newPin,
		}
	}
	if refID == "" {
		d.publishing = true
	} else {
		if d.refs == nil {
			d.refs = make(map[string]string)
		}
		d.refs[refID] = sandbox
		m.indexRefLocked(name, refID, sandbox)
	}
	m.replaceLocked(name, d)
	m.mu.Unlock()
	if closePin != nil {
		_ = closePin.Close()
	}
	return true, actual, nil
}

// Keeping the block device open is an optimization, independent of ownership.
func pinDevice(ctx context.Context, kind, path string) *os.File {
	f, err := os.Open(path)
	if err != nil {
		log.G(ctx).Warnf("cubestor %s pin %s: %v", kind, path, err)
		return nil
	}
	return f
}

func (s *HybridStore) releaseMemory(name, refID string) {
	s.releaseDevice(s.memory, name, refID)
}

func (s *HybridStore) releaseDevice(m *memoryDevices, name, refID string) {
	if m == nil {
		return
	}
	defer s.nameLocks.rlock(name)()
	defer s.restoreLocks.lock(name)()
	s.releaseDeviceLocked(m, name, refID)
}

func (s *HybridStore) releaseDeviceLocked(m *memoryDevices, name, refID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.entries[name]
	if old == nil {
		if refs := m.pending[name]; refs[refID] != "" {
			m.unindexRefLocked(refID, refs[refID])
			delete(refs, refID)
			if len(refs) == 0 {
				delete(m.pending, name)
			}
		}
		return
	}
	if (refID == "" && !old.publishing) || (refID != "" && old.refs[refID] == "") {
		return
	}
	if refID == "" {
		old.publishing = false
	} else {
		owner := old.refs[refID]
		delete(old.refs, refID)
		m.unindexRefLocked(refID, owner)
	}
	m.replaceLocked(name, old)
}

// Release only refs observed before taking the per-volume locks.
func (s *HybridStore) releaseSandboxMemory(sandbox, keep string) {
	s.releaseSandboxDevices(s.memory, sandbox, keep)
}

func (s *HybridStore) releaseSandboxDevices(m *memoryDevices, sandbox, keep string) {
	if m == nil || sandbox == "" {
		return
	}
	type ref struct{ name, id string }
	var found []ref
	m.mu.Lock()
	for id, name := range m.bySandbox[sandbox] {
		if id != keep {
			found = append(found, ref{name, id})
		}
	}
	m.mu.Unlock()
	for _, r := range found {
		s.releaseDevice(m, r.name, r.id)
	}
}

// Scan due idle entries in FIFO order. Snapshot candidates before doing any
// blocking I/O. Acquire and release replace the entry, invalidating the scan.
func (s *HybridStore) sweepDevices(ctx context.Context, m *memoryDevices, now time.Time) {
	if m == nil {
		return
	}
	var due []*memoryDevice
	m.mu.Lock()
	for elem := m.idle.Front(); elem != nil; elem = elem.Next() {
		d := elem.Value.(*memoryDevice)
		if now.Sub(d.idle) < m.ttl {
			break
		}
		due = append(due, d)
	}
	m.mu.Unlock()
	kind := m.kindLabel()
	for _, d := range due {
		if ctx.Err() != nil {
			return
		}
		name := d.Binding.Name
		if err := s.evictDevice(ctx, m, name, d); err != nil {
			log.G(ctx).Warnf("expire cubestor %s %s: %v", kind, name, err)
		}
	}
}

func (s *HybridStore) evictDevice(ctx context.Context, m *memoryDevices, name string, candidate *memoryDevice) error {
	defer s.nameLocks.lock(name)()
	// An acquire followed by release replaces the entry even if it's idle again.
	if m.get(name) != candidate || candidate.idle.IsZero() {
		return nil
	}
	return s.detachManagedDevice(ctx, m, name, candidate)
}

func (s *HybridStore) captureMemory(ctx context.Context, v *cowVolume) (*cowVolume, error) {
	if s.memory == nil {
		return v, nil
	}
	name := v.VolumeName
	defer s.nameLocks.lock(name)()
	if _, _, err := s.trackDevice(ctx, s.memory, name, cubestorAttachment{path: v.FilePath}, "", ""); err != nil {
		return nil, errors.Join(err, s.deleteLocked(context.WithoutCancel(ctx), name))
	}
	return v, nil
}

func (s *HybridStore) finishMemoryPublish(names []string) {
	if s.memory == nil {
		return
	}
	for _, name := range names {
		if s.memory.isPublishing(name) {
			s.releaseMemory(name, "")
		}
	}
}

func (s *HybridStore) finishMemoryPublishWithGuard(name string, guard func(release func())) {
	if s.memory == nil || !s.memory.isPublishing(name) {
		return
	}
	defer s.nameLocks.rlock(name)()
	defer s.restoreLocks.lock(name)()
	if !s.memory.isPublishing(name) {
		return
	}
	guard(func() {
		s.releaseDeviceLocked(s.memory, name, "")
	})
}

// Caller holds the volume write lock. Never rediscover a different device
// using a stale expiry decision. A failed disconnect remains retryable.
func (s *HybridStore) detachManagedDevice(ctx context.Context, m *memoryDevices, name string, d *memoryDevice) (err error) {
	// A failed detach must not leave an overdue head spinning the timer,
	// nor strand publishing=true outside the idle queue after cleanup fails.
	defer func() {
		if err != nil {
			m.mu.Lock()
			if !m.closed && m.entries[name] == d {
				next := *d
				next.publishing = false
				m.replaceLocked(name, &next)
			}
			m.mu.Unlock()
		}
	}()

	_, matches, err := s.memoryBinding(d)
	if err != nil {
		return err
	}
	// Take ownership before Stat so closePins cannot close the FD underneath us.
	m.mu.Lock()
	pin := d.pin
	d.pin = nil
	m.mu.Unlock()
	if pin != nil {
		matches, err = closeDevicePin(pin, d.Path, matches)
		if err != nil {
			return err
		}
	}
	if matches {
		if err = s.detachExport(ctx, name); err != nil {
			return err
		}
	} else {
		s.forgetDevice(name)
	}
	m.replace(name, nil)
	if err = os.Remove(filepath.Join(m.dir, name)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func closeDevicePin(pin *os.File, path string, matches bool) (bool, error) {
	defer pin.Close()
	if !matches {
		return false, nil
	}
	pinned, err := pin.Stat()
	if err != nil {
		return false, err
	}
	current, err := os.Stat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(pinned, current), nil
}

// RecoverCubestorMemory runs after RecoverAllCubebox, before admitting work.
// Only recorded attachments and confirmed restore bases are owned by this pool.
// Trade-off: ownership is reconstructed from sandboxes successfully loaded by
// RecoverAllCubebox; if RecoverAllCubebox skips a still-live sandbox due to a
// corrupt record or RecoverPod error, its tmpfs attachment has no ref and will
// expire after TTL rather than freezing idle eviction node-wide.
func RecoverCubestorMemory() error {
	if localStorage == nil {
		return nil
	}
	return localStorage.startCubestorMemory()
}

var cubestorMemoryDir = "/run/cubelet/cubestor-memory"

func (l *local) isKnownReflinkSandbox(ctx context.Context, id string) bool {
	if l.db == nil || id == "" {
		return false
	}
	info, err := l.readBackendFileInfoRaw(ctx, id)
	return err == nil && info.SandboxID == id && cow.IsReflinkBackend(info.Backend)
}

func (l *local) startCubestorMemory() error {
	s, ok := l.cubestorManager.(*HybridStore)
	if !ok {
		return nil
	}
	return l.startCubestorMemoryFor(s)
}

func (l *local) startCubestorMemoryFor(s *HybridStore) error {
	return l.initCubestorMemoryFor(s, true)
}

func isLiveCubeBoxForRecovery(cb *cubeboxstore.CubeBox) bool {
	if cb == nil {
		return false
	}
	state := cb.CurrentState()
	if state == cubebox.ContainerState_CONTAINER_PAUSED {
		return false
	}
	if state == cubebox.ContainerState_CONTAINER_EXITED {
		endpointHeld := (cb.Endpoint.ShimSpawned && cb.Endpoint.Pid <= 1) ||
			(utils.ProcessIdentity{
				Pid:       int(cb.Endpoint.Pid),
				StartTime: cb.Endpoint.PidStartTime,
			}).Status() != utils.LivenessGone
		var statusPid uint32
		if first := cb.FirstContainer(); first != nil && first.Status != nil {
			statusPid = first.Status.Get().Pid
		} else if cb.Status != nil {
			statusPid = cb.Status.Get().Pid
		}
		statusHeld := statusPid != 0 &&
			utils.ProcessHeld(int(statusPid), int(cb.Endpoint.Pid), cb.Endpoint.PidStartTime)
		if !endpointHeld && !statusHeld {
			return false
		}
	}
	return true
}

func (s *HybridStore) initManagedDevices(
	dir string,
	ttl time.Duration,
	label string,
	owners map[string][]string,
) (*memoryDevices, error) {
	m, err := s.loadDevices(dir, ttl, label, owners)
	if err != nil {
		return nil, err
	}
	// A normal restart needs no CLI call. Only discover attachments without
	// a recorded binding (e.g. upgrades or re-attached slots).
	for name := range m.entries {
		delete(owners, name)
	}
	if len(owners) == 0 {
		return m, nil
	}
	// Enumerate once for any live owners missing a tmpfs record. A temporarily
	// unavailable cubestord must not block Cubelet startup; unrecorded exports
	// simply remain unmanaged until re-acquired.
	devices, err := s.listDevices(context.Background())
	if err != nil {
		log.G(context.Background()).Warnf("recover cubestor %s devices skipped (daemon unavailable): %v", label, err)
	}
	for name, sandboxes := range owners {
		// One verified attachment adopts all pending owners in replaceLocked.
		refID := uuid.NewString()
		m.deferRef(name, refID, sandboxes[0])
		for _, owner := range sandboxes[1:] {
			m.deferRef(name, uuid.NewString(), owner)
		}
		if devices[name] == "" {
			continue
		}
		tracked, actual, err := s.trackDevice(context.Background(), m, name, cubestorAttachment{path: devices[name]}, refID, sandboxes[0])
		if !tracked {
			log.G(context.Background()).Warnf("cannot verify cubestor %s %s on %s (error=%v)", label, name, devices[name], err)
		} else {
			s.rememberDeviceWithIdentity(name, devices[name], actual, nil)
		}
	}
	return m, nil
}

func (l *local) initCubestorMemoryFor(s *HybridStore, recoverOwners bool) error {
	if s == nil {
		return nil
	}
	if l.config == nil {
		return errors.New("storage config is not initialized")
	}
	ttl := time.Duration(l.config.Cow.Cubestor.MemoryDeviceIdleTTL) * time.Second
	if ttl == 0 {
		ttl = time.Minute
	}
	owners := make(map[string][]string)
	if recoverOwners && l.cubeboxAPI != nil {
		for _, cb := range l.cubeboxAPI.List() {
			if !isLiveCubeBoxForRecovery(cb) {
				continue
			}
			ids := cb.RecoveryMemorySources()
			if len(ids) == 0 || l.isKnownReflinkSandbox(context.Background(), cb.ID) {
				continue
			}
			for _, id := range ids {
				name := cowTemplateMemoryName(id)
				owners[name] = append(owners[name], cb.ID)
			}
		}
	}
	m, err := s.initManagedDevices(cubestorMemoryDir, ttl, "memory", owners)
	if err != nil {
		return err
	}
	s.runDeviceSweep(m)
	s.memory = m
	return nil
}
