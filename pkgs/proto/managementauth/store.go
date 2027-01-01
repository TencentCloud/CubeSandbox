// SPDX-License-Identifier: Apache-2.0

package managementauth

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	pollInterval  = time.Second
	staleAfter    = time.Minute
	maxBundleSize = 4 << 20
)

var errStale = errors.New("management credentials have not been refreshed within the grace period")

const DirectoryOption = "management-tls-dir"

// DirectoryFlag implements flag.Value and cli.Generic. Only an omitted option
// selects legacy mode. Both parsers may stop at a positional argument or "--".
type DirectoryFlag string

func (d *DirectoryFlag) String() string { return string(*d) }

func (d *DirectoryFlag) Set(value string) error {
	if *d != "" || strings.TrimSpace(value) == "" {
		return errors.New("management-tls-dir requires a single nonempty directory")
	}
	*d = DirectoryFlag(value)
	return nil
}

func (d DirectoryFlag) Open(role Role, remaining []string) (*Store, error) {
	for _, arg := range remaining {
		name, _, _ := strings.Cut(arg, "=")
		if strings.TrimLeft(name, "-") == DirectoryOption {
			return nil, errors.New("unparsed management-tls-dir option")
		}
	}
	if d == "" {
		return nil, nil
	}
	dir := filepath.Clean(string(d))
	return openStore(dir, role, dir+".state")
}

// Store publishes a snapshot and the time of its last successful read together.
// The reload lock never blocks handshakes, RPC admission or pool acquisition.
type Store struct {
	path     string
	stateDir string
	role     Role
	reload   sync.Mutex
	current  atomic.Pointer[publication]
	// Owned by reload. An old address must never refer to a different
	// enrolled identity during this process, even across several moves.
	owners map[string]string
}

type publication struct {
	snapshot *Snapshot
	digest   [sha256.Size]byte
	readAt   time.Time
}

// Open validates a bundle in isolation for offline tooling and tests.
// Services use DirectoryFlag.Open, which also requires durable state.
func Open(dir string, role Role) (*Store, error) {
	return openStore(dir, role, "")
}

func openStore(dir string, role Role, stateDir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("empty management TLS directory")
	}
	s := &Store{path: filepath.Join(dir, "bundle.json"), role: role, stateDir: stateDir}
	if _, err := s.Reload(); err != nil {
		return nil, err
	}
	return s, nil
}

// Current fails closed if polling stalls, even if the watcher is blocked in I/O.
func (s *Store) Current() (*Snapshot, error) {
	p := s.current.Load()
	if p == nil || time.Since(p.readAt) >= staleAfter {
		return nil, errStale
	}
	if err := p.snapshot.Valid(); err != nil {
		return nil, err
	}
	return p.snapshot, nil
}

// Reload reopens the path for each read, including projected volume swaps.
// A failed read leaves both the snapshot and its freshness deadline untouched.
func (s *Store) Reload() (bool, error) {
	s.reload.Lock()
	defer s.reload.Unlock()

	f, err := os.Open(s.path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBundleSize+1))
	if err != nil {
		return false, err
	}
	if len(data) > maxBundleSize {
		return false, errors.New("management bundle exceeds size limit")
	}

	prev := s.current.Load()
	digest := sha256.Sum256(data)
	now := time.Now()
	if prev != nil && digest == prev.digest {
		if s.stateDir != "" {
			// Another writer or an interrupted publish may have advanced
			// the floor. Never renew the old snapshot in that case.
			last, err := readFloor(s.stateDir)
			if err != nil {
				return false, err
			}
			if last.Revision != prev.snapshot.revision || last.Digest != digest {
				return false, errors.New("published credentials no longer match management state")
			}
		}
		if err := prev.snapshot.Valid(); err != nil {
			return false, err
		}
		s.current.Store(&publication{prev.snapshot, digest, now})
		return false, nil
	}

	next, err := loadBundle(data, s.role, now)
	if err != nil {
		return false, err
	}
	if prev != nil {
		last := prev.snapshot
		if next.revision <= last.revision {
			return false, errors.New("changed management bundle requires a higher revision")
		}
		if next.selfURI != last.selfURI || next.masterURI != last.masterURI || next.named != last.named {
			return false, errors.New("management identity or node enrollment changed")
		}
		moved := !maps.Equal(next.nodes, last.nodes)
		if moved && (!next.named || !sameNodes(s.owners, last.nodes, next.nodes)) {
			return false, errors.New("management node enrollment or address owner changed")
		}
		next.trustGeneration = last.trustGeneration
		if !containsAll(next.peerRoots, last.peerRoots) || !containsAll(last.revoked, next.revoked) {
			next.trustGeneration++
		}
	}
	if s.stateDir != "" {
		if err := s.acceptRevision(next, digest); err != nil {
			return false, err
		}
	}
	if next.named {
		if s.owners == nil {
			s.owners = make(map[string]string)
		}
		next.boundSince = make(map[string]uint64, len(next.nodes))
		for addr, id := range next.nodes {
			s.owners[addr] = id
			next.boundSince[addr] = next.revision
			if prev != nil && prev.snapshot.nodes[addr] == id {
				next.boundSince[addr] = prev.snapshot.boundSince[addr]
			}
		}
	}
	s.current.Store(&publication{next, digest, now})
	return true, nil
}

// Both tables were parsed with unique URIs. A move preserves every identity.
func sameNodes(owners, old, next map[string]string) bool {
	if len(old) != len(next) {
		return false
	}
	ids := make(map[string]bool, len(old))
	for _, id := range old {
		ids[id] = true
	}
	for addr, id := range next {
		if prior := owners[addr]; !ids[id] || (prior != "" && prior != id) {
			return false
		}
	}
	return true
}

func containsAll(set, subset fingerprints) bool {
	for id := range subset {
		if _, ok := set[id]; !ok {
			return false
		}
	}
	return true
}

// Watch notifies the caller after rotation, on failure transitions (including
// staleness), and on recovery. A nil notification indicates success.
func (s *Store) Watch(ctx context.Context, notify func(error)) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var previous string
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			changed, err := s.Reload()
			if _, currentErr := s.Current(); currentErr != nil {
				err = currentErr
			}
			var message string
			if err != nil {
				message = err.Error()
			}
			if notify != nil && (changed || previous != message) {
				notify(err)
			}
			previous = message
		}
	}
}
