// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

// cubestorPublisher implements [cow.Uploader] for the cubestor backend.
//
// Hybrid keeps a volume in two layers: the local XFS overlay holds every page
// the guest wrote, and the shared JuiceFS image holds the baseline those writes
// were layered on. Merging the two (cubestorcli sync) is what makes the package
// readable from another node. Completed immutable exports can remain attached
// while the publisher persists the local page cache and merges the image.
//
// The snapshot RPC returns after local capture. Publishing runs in the
// background while Master polls UploadStatus. Hybrid's JuiceFS mount must
// disable writeback: cubestorcli sync fsyncs the shared image before returning,
// and only then may UploadStatus report that object storage publication is ready.
type cubestorPublisher struct {
	store *HybridStore

	mu     sync.Mutex
	states map[string]*cubestorPublishState
	probes map[string]*cubestorPublishProbe
}

// A probe is shared while in flight. Only an inconclusive result survives
// completion, so a successful check never hides a later change to the image.
type cubestorPublishProbe struct {
	done      chan struct{}
	status    cow.RemoteStatus
	err       error
	forgotten bool
	canceled  bool
	backoff   time.Duration
	nextCheck time.Time // zero while the probe is in flight
}

type cubestorPublishState struct {
	done     chan struct{}
	started  time.Time
	finished time.Time
	err      error

	// busyRetries counts how many times the merge was deferred because an
	// export still held the object. Surfaced through UploadStatus so a package
	// that stays busy is visible instead of looking stuck.
	busyRetries int
}

func newCubestorPublisher(store *HybridStore) *cubestorPublisher {
	return &cubestorPublisher{
		store:  store,
		states: make(map[string]*cubestorPublishState),
		probes: make(map[string]*cubestorPublishProbe),
	}
}

// Upload starts publishing the package in the background and returns
// immediately. RemoteUUIDs are only known after the merge, so the reply carries
// the object names the caller can already reference.
func (p *cubestorPublisher) Upload(ctx context.Context, snapshotID string) (*cow.RemoteUUIDs, error) {
	id := strings.TrimSpace(snapshotID)
	if id == "" {
		return nil, fmt.Errorf("snapshot_id is required")
	}
	uuids, err := cubestorPackageFiles(ctx, id)
	if err != nil {
		// Acquire the per-volume locks before p.mu so global publisher
		// operations never wait on a slow attach/detach/sync, while still
		// serializing the p.states[id] check with clearing publishing.
		p.store.finishMemoryPublishWithGuard(cowTemplateMemoryName(id), func(release func()) {
			p.mu.Lock()
			defer p.mu.Unlock()
			if st := p.states[id]; st == nil || !st.finished.IsZero() {
				release()
			}
		})
		return nil, err
	}
	p.start(id)
	return uuids, nil
}

const (
	cubestorPublishStateTTL = 10 * time.Minute
	cubestorProbeRetryMin   = 100 * time.Millisecond
	cubestorProbeRetryMax   = time.Second
	cubestorProbeIdleGrace  = time.Second
)

// start launches one background publish per snapshot id. A second call for the
// same id joins the running one instead of queueing another merge.
func (p *cubestorPublisher) start(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.startLocked(id)
}

func (p *cubestorPublisher) startLocked(id string) {
	now := time.Now()
	// Evict finished states past TTL so a long-lived Cubelet does not leak map
	// entries across tens of thousands of snapshots/pauses.
	for oldID, oldState := range p.states {
		if oldID != id && !oldState.finished.IsZero() && now.Sub(oldState.finished) > cubestorPublishStateTTL {
			delete(p.states, oldID)
		}
	}
	if st, ok := p.states[id]; ok && st.finished.IsZero() {
		return
	}
	state := &cubestorPublishState{done: make(chan struct{}), started: now}
	p.forgetProbeLocked(id)
	p.states[id] = state

	go func() {
		// Deliberately detached from the request context: the snapshot RPC has
		// already returned, so its context is cancelled.
		ctx, cancel := context.WithTimeout(context.Background(), cubestorPublishTimeout)
		defer cancel()
		// A busy object is not a failure: another export (usually a restore
		// mapping this package's memory) still holds its overlay lock, and
		// there is nothing to do but wait for it. Keeping the state alive keeps
		// remote_status in progress, which is what Master polls.
		names, err := cubestorPackageObjectNames(ctx, id)
		for err == nil {
			err = p.publish(ctx, id, names)
			if !errors.Is(err, errCubestorPublishBusy) {
				break
			}
			p.mu.Lock()
			state.busyRetries++
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				err = fmt.Errorf("publish %s still busy after %s: %w", id, cubestorPublishTimeout, ctx.Err())
			case <-time.After(cubestorPublishBusyRetry):
				err = nil
			}
		}
		if err != nil {
			log.G(ctx).WithFields(map[string]interface{}{"snapshot_id": id}).Errorf("cubestor publish failed: %v", err)
		}
		if len(names) == 0 {
			names = []string{cowTemplateMemoryName(id)}
		}
		p.store.finishMemoryPublish(names)
		p.mu.Lock()
		state.err = err
		state.finished = time.Now()
		p.mu.Unlock()
		close(state.done)
	}()
}

// publish merges every object of the package from the local overlay into the
// shared image, in the order the package was assembled.
func (p *cubestorPublisher) publish(ctx context.Context, snapshotID string, names []string) error {
	for _, name := range names {
		if err := p.store.publishVolume(ctx, name); err != nil {
			return fmt.Errorf("publish %s: %w", name, err)
		}
		log.G(ctx).WithFields(map[string]interface{}{
			"snapshot_id": snapshotID,
			"volume":      name,
		}).Infof("cubestor publish: %s is in the shared image", name)
	}
	return publishCubestorMetadata(ctx, snapshotID)
}

// UploadStatus reports the merge progress for Master's remote_status poller.
func (p *cubestorPublisher) UploadStatus(ctx context.Context, snapshotID string) (*cow.RemoteStatus, error) {
	id := strings.TrimSpace(snapshotID)
	if id == "" {
		return nil, fmt.Errorf("snapshot_id is required")
	}
	p.mu.Lock()
	for p.states[id] == nil {
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		last := p.probes[id]
		if last != nil && (last.nextCheck.IsZero() || time.Now().Before(last.nextCheck)) {
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-last.done:
				if last.canceled {
					// Only the caller that owned the probe was canceled.
					p.mu.Lock()
					continue
				}
				return last.result()
			}
		}

		probe := &cubestorPublishProbe{done: make(chan struct{}), backoff: cubestorProbeRetryMin}
		if last != nil {
			probe.backoff = min(last.backoff*2, cubestorProbeRetryMax)
		}
		p.probes[id] = probe
		p.mu.Unlock()
		return p.recoverPublish(ctx, id, probe)
	}
	state := p.states[id]
	p.mu.Unlock()

	select {
	case <-state.done:
		if state.err != nil {
			return &cow.RemoteStatus{SnapshotID: id, State: cow.RemoteStateFailed, Message: state.err.Error()}, nil
		}
		return &cow.RemoteStatus{
			SnapshotID: id,
			State:      cow.RemoteStateReady,
			Message:    fmt.Sprintf("all volumes uploaded in %s", state.finished.Sub(state.started).Round(time.Millisecond)),
		}, nil
	default:
		p.mu.Lock()
		retries := state.busyRetries
		p.mu.Unlock()
		message := fmt.Sprintf("publishing for %s", time.Since(state.started).Round(time.Second))
		if retries > 0 {
			message += fmt.Sprintf(", deferred %d time(s): an export still holds the object", retries)
		}
		return &cow.RemoteStatus{
			SnapshotID: id,
			State:      cow.RemoteStateRunning,
			Message:    message,
		}, nil
	}
}

// recoverPublish handles a snapshot with no publish in this process. Reserve
// the probe under mu, but never hold it across catalog reads or cubestorcli.
func (p *cubestorPublisher) recoverPublish(ctx context.Context, id string, probe *cubestorPublishProbe) (*cow.RemoteStatus, error) {
	names, catalogErr := cubestorPackageObjectNames(ctx, id)
	// Match Cubestor's valid_export_name, including the 256-byte UUID field.
	// A malformed catalog is terminal, not an inconclusive image probe.
	for _, name := range names {
		if name == "." || name == ".." || strings.ContainsAny(name, "/\x00") || len(name) >= 256 {
			catalogErr = fmt.Errorf("invalid cubestor object name %q", name)
			break
		}
	}
	var ready bool
	var err error
	if catalogErr == nil {
		ready, err = p.alreadyPublished(ctx, id, names)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	defer close(probe.done)
	delete(p.probes, id)
	probe.status.SnapshotID = id
	switch {
	case probe.forgotten:
		probe.err = errors.New("cubestor publish probe superseded")
	case ctx.Err() != nil:
		probe.canceled = true
		probe.err = ctx.Err()
	case catalogErr != nil:
		probe.status.State = cow.RemoteStateFailed
		probe.status.Message = catalogErr.Error()
	case err != nil:
		// A failed probe says nothing about the publish. Keep it nonterminal
		// and avoid running cubestorcli on every 100ms wait_ready_ms poll.
		probe.err = err
		probe.nextCheck = time.Now().Add(probe.backoff)
		p.probes[id] = probe
		// Allow one second past the retry deadline for the next poll.
		// A prior timer must not evict a newer probe for the same ID.
		time.AfterFunc(probe.backoff+cubestorProbeIdleGrace, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.probes[id] == probe {
				delete(p.probes, id)
			}
		})
	case ready:
		probe.status.State = cow.RemoteStateReady
		probe.status.Message = "all volumes present in shared image"
	default:
		// Restart only for confirmed absence, before admitting another probe.
		p.startLocked(id)
		probe.status.State = cow.RemoteStateRunning
		probe.status.Message = "publish restarted"
	}
	return probe.result()
}

func (probe *cubestorPublishProbe) result() (*cow.RemoteStatus, error) {
	if probe.err != nil {
		return nil, probe.err
	}
	status := probe.status
	return &status, nil
}

// alreadyPublished reports whether the package has already reached the shared
// image.
//
// `cubestorcli sync` sets `CLEAN | FULL` on the shared image only after every
// page and bitmap is durable, and metadata is published last. Checking each
// volume's `FULL` flag and then the published metadata marker verifies both
// version-1 snapshots (which write `.metadata-published`) and version-0
// shared-direct templates.
func (p *cubestorPublisher) alreadyPublished(ctx context.Context, snapshotID string, names []string) (bool, error) {
	for _, name := range names {
		full, err := p.store.isSharedVolumeFull(ctx, name)
		if err != nil {
			return false, err
		}
		if !full {
			return false, nil
		}
	}
	return cubestorMetadataPublished(ctx, snapshotID)
}

// cubestorPackageObjectNames returns the data volumes a cubestor snapshot package
// consists of: the rootfs generation and its memory image.
func cubestorPackageObjectNames(ctx context.Context, snapshotID string) ([]string, error) {
	entry, err := GetLocalSnapshotFor(ctx, cow.BackendCubestor, snapshotID)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, fmt.Errorf("cubestor package %s: %w", snapshotID, ErrSnapshotCatalogNotFound)
	}
	names := make([]string, 0, 2)
	for _, name := range []string{strings.TrimSpace(entry.RootfsVol), strings.TrimSpace(entry.MemoryVol)} {
		if name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("cubestor package %s names no volumes", snapshotID)
	}
	return names, nil
}

func cubestorPackageFiles(ctx context.Context, snapshotID string) (*cow.RemoteUUIDs, error) {
	names, err := cubestorPackageObjectNames(ctx, snapshotID)
	if err != nil {
		return nil, err
	}
	return &cow.RemoteUUIDs{Rootfs: firstOr(names, 0), Memory: firstOr(names, 1)}, nil
}

func firstOr(names []string, i int) string {
	if i < len(names) {
		return names[i]
	}
	return ""
}

const cubestorPublishTimeout = 30 * time.Minute

// cubestorPublishBusyRetry spaces out retries while an export still holds the
// object. A restore attaches its memory right before mapping it and detaches it
// when the sandbox is destroyed, so the wait can legitimately be long; the
// publish is idempotent and costs one `devices` call per tick.
const cubestorPublishBusyRetry = 2 * time.Second

// getPublisher returns the publisher bound to this HybridStore, lazily
// initializing one for test-constructed stores that bypass newCubestorStore.
func (s *HybridStore) getPublisher() *cubestorPublisher {
	s.publisherOnce.Do(func() {
		if s.publisher == nil {
			s.publisher = newCubestorPublisher(s)
		}
	})
	return s.publisher
}

// activeCubestorPublisher returns the publisher for the live HybridStore, or
// nil when cubestor is not initialized.
func activeCubestorPublisher() *cubestorPublisher {
	if localStorage == nil {
		return nil
	}
	cubestor, ok := localStorage.cubestorManager.(*HybridStore)
	if !ok || cubestor == nil {
		return nil
	}
	return cubestor.getPublisher()
}

// cubestorUploaderFor returns the [cow.Uploader] for the live cubestor Store.
func cubestorUploaderFor() (cow.Uploader, error) {
	store, err := requireCowStoreFor(cow.BackendCubestor)
	if err != nil {
		return nil, err
	}
	cubestor, ok := store.(*HybridStore)
	if !ok || cubestor == nil {
		return nil, errCubestorPublishNotConfigured
	}
	return cubestor.getPublisher(), nil
}

var errCubestorPublishNotConfigured = errors.New("cubestor publisher is not configured")

// Keep an invalidated probe in flight until the CLI returns. Its stale
// result must neither restart publishing nor overlap another probe.
func (p *cubestorPublisher) forgetProbeLocked(id string) {
	if probe := p.probes[id]; probe != nil && probe.nextCheck.IsZero() {
		probe.forgotten = true
	} else {
		delete(p.probes, id)
	}
}

func (p *cubestorPublisher) forget(id string) {
	p.mu.Lock()
	p.forgetProbeLocked(id)
	if st := p.states[id]; st != nil && !st.finished.IsZero() {
		delete(p.states, id)
	}
	p.mu.Unlock()
}

// forgetCubestorSnapshotPublish invalidates any probe and drops completed
// publish state when the snapshot is cleaned up.
func forgetCubestorSnapshotPublish(id string) {
	if p := activeCubestorPublisher(); p != nil {
		p.forget(id)
	}
}
