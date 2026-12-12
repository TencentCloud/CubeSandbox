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
	return &cubestorPublisher{store: store, states: make(map[string]*cubestorPublishState)}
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
		return nil, err
	}
	p.start(id)
	return uuids, nil
}

const cubestorPublishStateTTL = 10 * time.Minute

// start launches one background publish per snapshot id. A second call for the
// same id joins the running one instead of queueing another merge.
func (p *cubestorPublisher) start(id string) {
	now := time.Now()
	p.mu.Lock()
	// Evict finished states past TTL so a long-lived Cubelet does not leak map
	// entries across tens of thousands of snapshots/pauses.
	for oldID, oldState := range p.states {
		if oldID != id && !oldState.finished.IsZero() && now.Sub(oldState.finished) > cubestorPublishStateTTL {
			delete(p.states, oldID)
		}
	}
	if _, ok := p.states[id]; ok {
		p.mu.Unlock()
		return
	}
	state := &cubestorPublishState{done: make(chan struct{}), started: now}
	p.states[id] = state
	p.mu.Unlock()

	go func() {
		// Deliberately detached from the request context: the snapshot RPC has
		// already returned, so its context is cancelled.
		ctx, cancel := context.WithTimeout(context.Background(), cubestorPublishTimeout)
		defer cancel()
		// A busy object is not a failure: another export (usually a restore
		// mapping this package's memory) still holds its overlay lock, and
		// there is nothing to do but wait for it. Keeping the state alive keeps
		// remote_status in progress, which is what Master polls.
		for {
			err := p.publish(ctx, id)
			if err == nil || !errors.Is(err, errCubestorPublishBusy) {
				p.mu.Lock()
				state.err = err
				p.mu.Unlock()
				if err != nil {
					// Master only sees remote_status=failed with no reason. Log it
					// here as well, otherwise a failed publication leaves no
					// trace once the row is cleaned up.
					log.G(ctx).WithFields(map[string]interface{}{
						"snapshot_id": id,
					}).Errorf("cubestor publish failed: %v", err)
				}
				break
			}
			p.mu.Lock()
			state.busyRetries++
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				wrapped := fmt.Errorf("publish %s still busy after %s: %w", id, cubestorPublishTimeout, ctx.Err())
				p.mu.Lock()
				state.err = wrapped
				p.mu.Unlock()
				log.G(ctx).WithFields(map[string]interface{}{
					"snapshot_id": id,
				}).Errorf("cubestor publish failed: %v", wrapped)
				goto done
			case <-time.After(cubestorPublishBusyRetry):
			}
		}
	done:
		p.mu.Lock()
		state.finished = time.Now()
		p.mu.Unlock()
		close(state.done)
	}()
}

// publish merges every object of the package from the local overlay into the
// shared image, in the order the package was assembled.
func (p *cubestorPublisher) publish(ctx context.Context, snapshotID string) error {
	names, err := cubestorPackageObjectNames(ctx, snapshotID)
	if err != nil {
		return err
	}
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
	state := p.states[id]
	p.mu.Unlock()

	if state == nil {
		// No publish in this process: either it already finished (a previous
		// Cubelet) or the row predates asynchronous publishing. Verify against
		// the shared image rather than guessing.
		names, err := cubestorPackageObjectNames(ctx, id)
		if err != nil {
			return &cow.RemoteStatus{SnapshotID: id, State: cow.RemoteStateFailed, Message: err.Error()}, nil
		}
		ready, err := p.alreadyPublished(ctx, id, names)
		switch {
		case err != nil:
			// A failed probe says nothing about the publish. Let Master
			// poll again without marking it failed or starting another sync.
			return nil, err
		case ready:
			return &cow.RemoteStatus{SnapshotID: id, State: cow.RemoteStateReady, Message: "all volumes present in shared image"}, nil
		default:
			// Nothing to resume from: kick one off so a Cubelet restart does
			// not strand the row in "in progress" forever.
			p.start(id)
			return &cow.RemoteStatus{SnapshotID: id, State: cow.RemoteStateRunning, Message: "publish restarted"}, nil
		}
	}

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

func (p *cubestorPublisher) forget(id string) {
	p.mu.Lock()
	if st := p.states[id]; st != nil && !st.finished.IsZero() {
		delete(p.states, id)
	}
	p.mu.Unlock()
}

// forgetCubestorSnapshotPublish removes a completed publish entry when the
// snapshot is cleaned up so p.states does not grow unboundedly.
func forgetCubestorSnapshotPublish(id string) {
	if p := activeCubestorPublisher(); p != nil {
		p.forget(id)
	}
}
