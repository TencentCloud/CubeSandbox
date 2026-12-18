package cubevs

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

// Errors the scripted walks return. err113 wants errors to be static.
var (
	errMapDisappeared    = errors.New("map disappeared")
	errWalkFailed        = errors.New("walk failed")
	errUnexpectedKey     = errors.New("unexpected key type handed to the walk")
	errUnexpectedNextKey = errors.New("unexpected next key output type")
)

// pinTestOuterMap creates a hash-of-maps with the given ifindex keys and pins
// it under name, the way the datapath leaves its policy maps behind.
func pinTestOuterMap(t *testing.T, name string, ifindexes []uint32) {
	t.Helper()
	pinTestOuterMapLimit(t, name, ifindexes, 64)
}

// pinTestOuterMapLimit is pinTestOuterMap with a chosen entry limit.
func pinTestOuterMapLimit(t *testing.T, name string, ifindexes []uint32, maxEntries uint32) {
	t.Helper()
	innerSpec := &ebpf.MapSpec{
		Type:       ebpf.Hash,
		KeySize:    uint32(unsafe.Sizeof(uint32(0))),
		ValueSize:  uint32(unsafe.Sizeof(uint32(0))),
		MaxEntries: 4,
	}
	inner, err := ebpf.NewMap(innerSpec)
	if err != nil {
		t.Fatalf("create inner map for %s: %v", name, err)
	}
	t.Cleanup(func() { inner.Close() })
	outer, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.HashOfMaps,
		KeySize:    uint32(unsafe.Sizeof(uint32(0))),
		ValueSize:  uint32(unsafe.Sizeof(uint32(0))),
		MaxEntries: maxEntries,
		InnerMap:   innerSpec,
	})
	if err != nil {
		t.Fatalf("create outer map %s: %v", name, err)
	}
	t.Cleanup(func() { outer.Close() })
	for _, ifindex := range ifindexes {
		if err := outer.Put(&ifindex, inner); err != nil {
			t.Fatalf("add key %d to %s: %v", ifindex, name, err)
		}
	}
	if err := outer.Pin(pinPath(name)); err != nil {
		t.Fatalf("pin %s: %v", name, err)
	}
}

// pinnedOuterKeys returns the sorted keys left in a pinned map.
func pinnedOuterKeys(t *testing.T, name string) []uint32 {
	t.Helper()
	outer, err := ebpf.LoadPinnedMap(pinPath(name), nil)
	if err != nil {
		t.Fatalf("load pinned %s: %v", name, err)
	}
	defer outer.Close()

	var (
		keys    []uint32
		prev    any // nil for the first call, as in staleOuterKeys
		nextKey uint32
	)
	for {
		err := outer.NextKey(prev, &nextKey)
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			break
		}
		if err != nil {
			t.Fatalf("walk %s: %v", name, err)
		}
		keys = append(keys, nextKey)
		key := nextKey
		prev = &key
	}
	slices.Sort(keys)
	return keys
}

func TestGCStaleNetPolicyMapsRemovesOnlyStaleKeys(t *testing.T) {
	mountBpffs(t)
	SetPolicySnapshotDir(t.TempDir())
	keep := map[uint32]struct{}{20: {}, 22: {}}
	for _, name := range netPolicyOuterMaps {
		pinTestOuterMap(t, name, []uint32{20, 21, 22, 23})
	}

	deleted, err := GCStaleNetPolicyMaps(keep, nil, nil)
	if err != nil {
		t.Fatalf("GCStaleNetPolicyMaps: %v", err)
	}
	if want := 2 * len(netPolicyOuterMaps); deleted != want {
		t.Fatalf("deleted %d keys, want %d", deleted, want)
	}
	for _, name := range netPolicyOuterMaps {
		got := pinnedOuterKeys(t, name)
		if len(got) != 2 || got[0] != 20 || got[1] != 22 {
			t.Fatalf("%s keys after gc = %v, want [20 22]", name, got)
		}
	}
}

func TestGCStaleNetPolicyMapsKeepsLiveKeyRecheckedBeforeDelete(t *testing.T) {
	mountBpffs(t)
	SetPolicySnapshotDir(t.TempDir())
	const stale, live = uint32(31), uint32(32)
	for _, name := range netPolicyOuterMaps {
		pinTestOuterMap(t, name, []uint32{stale, live})
	}

	// Both keys are outside keep. stillPresent reports 32 as live, so only 31
	// is deleted; 32 is re-checked after its delete was skipped.
	deleted, err := GCStaleNetPolicyMaps(map[uint32]struct{}{}, func(ifindex uint32) bool {
		return ifindex == live
	}, nil)
	if err != nil {
		t.Fatalf("GCStaleNetPolicyMaps: %v", err)
	}
	if want := len(netPolicyOuterMaps); deleted != want {
		t.Fatalf("deleted %d keys, want %d", deleted, want)
	}
	for _, name := range netPolicyOuterMaps {
		got := pinnedOuterKeys(t, name)
		if len(got) != 1 || got[0] != live {
			t.Fatalf("%s keys after gc = %v, want [32]", name, got)
		}
	}
}

func TestGCStaleNetPolicyMapsHandlesEmptyMaps(t *testing.T) {
	mountBpffs(t)
	SetPolicySnapshotDir(t.TempDir())
	for _, name := range netPolicyOuterMaps {
		pinTestOuterMap(t, name, nil)
	}

	deleted, err := GCStaleNetPolicyMaps(map[uint32]struct{}{7: {}}, nil, nil)
	if err != nil {
		t.Fatalf("GCStaleNetPolicyMaps on empty maps: %v", err)
	}
	if deleted != 0 {
		t.Fatalf("deleted %d keys from empty maps, want 0", deleted)
	}
}

func TestStaleOuterKeysWalksEveryKeyOnce(t *testing.T) {
	mountBpffs(t)
	ifindexes := []uint32{1, 2, 3, 4095, 65535, 65536}
	pinTestOuterMap(t, MapNameDenyOut, ifindexes)

	outer, err := ebpf.LoadPinnedMap(pinPath(MapNameDenyOut), nil)
	if err != nil {
		t.Fatalf("load pinned %s: %v", MapNameDenyOut, err)
	}
	defer outer.Close()

	stale, err := staleOuterKeys(outer, MapNameDenyOut, map[uint32]struct{}{2: {}, 65535: {}})
	if err != nil {
		t.Fatalf("staleOuterKeys: %v", err)
	}
	want := []uint32{1, 3, 4095, 65536}
	if len(stale) != len(want) {
		t.Fatalf("stale keys = %v, want %v", stale, want)
	}
	slices.Sort(stale)
	for i := range want {
		if stale[i] != want[i] {
			t.Fatalf("stale keys = %v, want %v", stale, want)
		}
	}

	all, err := staleOuterKeys(outer, MapNameDenyOut, nil)
	if err != nil {
		t.Fatalf("staleOuterKeys with nil keep: %v", err)
	}
	if len(all) != len(ifindexes) {
		t.Fatalf("stale keys with empty keep = %v, want %d keys", all, len(ifindexes))
	}
}

// scriptNextKey lets a test script the sequence of keys a walk sees. It
// restores the real Map.NextKey when the test ends.
func scriptNextKey(t *testing.T, fn func(key *uint32, nextKeyOut *uint32) error) *int {
	t.Helper()
	calls := 0
	realNext := nextOuterKey
	nextOuterKey = func(_ *ebpf.Map, key, nextKeyOut any) error {
		calls++
		out, ok := nextKeyOut.(*uint32)
		if !ok {
			return errUnexpectedNextKey
		}
		if key == nil {
			return fn(nil, out)
		}
		k, ok := key.(*uint32)
		if !ok {
			return errUnexpectedKey
		}
		return fn(k, out)
	}
	t.Cleanup(func() { nextOuterKey = realNext })
	return &calls
}

func TestStaleOuterKeysSingleKey(t *testing.T) {
	mountBpffs(t)
	for _, tc := range []struct {
		name  string
		keep  map[uint32]struct{}
		stale []uint32
	}{
		{name: "one stale key", keep: map[uint32]struct{}{9: {}}, stale: []uint32{7}},
		{name: "one kept key", keep: map[uint32]struct{}{7: {}}, stale: nil},
	} {
		name := MapNameAllowOutV3
		if tc.stale == nil {
			name = MapNameDenyOut
		}
		pinTestOuterMap(t, name, []uint32{7})
		outer, err := ebpf.LoadPinnedMap(pinPath(name), nil)
		if err != nil {
			t.Fatalf("%s: load pinned: %v", tc.name, err)
		}
		got, err := staleOuterKeys(outer, name, tc.keep)
		outer.Close()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(got) != len(tc.stale) || (len(got) == 1 && got[0] != tc.stale[0]) {
			t.Fatalf("%s: stale keys = %v, want %v", tc.name, got, tc.stale)
		}
	}
}

// TestNextKeyRestartsAfterTheGivenKeyIsRemoved shows the kernel behaviour the
// walk limit exists for: once the key handed to BPF_MAP_GET_NEXT_KEY is gone,
// the call answers with the first key of the map again instead of carrying on
// with the successor that key had.
func TestNextKeyRestartsAfterTheGivenKeyIsRemoved(t *testing.T) {
	mountBpffs(t)
	pinTestOuterMap(t, MapNameDenyOut, []uint32{1, 2, 3, 4, 5})
	outer, err := ebpf.LoadPinnedMap(pinPath(MapNameDenyOut), nil)
	if err != nil {
		t.Fatalf("load pinned %s: %v", MapNameDenyOut, err)
	}
	defer outer.Close()

	first, second, third := uint32(0), uint32(0), uint32(0)
	if err := outer.NextKey(nil, &first); err != nil {
		t.Fatalf("first key: %v", err)
	}
	if err := outer.NextKey(&first, &second); err != nil {
		t.Fatalf("second key: %v", err)
	}
	if err := outer.NextKey(&second, &third); err != nil {
		t.Fatalf("third key: %v", err)
	}
	if err := outer.Delete(&second); err != nil {
		t.Fatalf("delete the given key: %v", err)
	}
	again := uint32(0)
	// In the kernels checked (v4.19 to v6.12) the hash map answers with the
	// first key when the key it is given is not in the map, and with ENOENT
	// only when the map is empty. Four keys are left here, so any error is
	// unexpected.
	if err := outer.NextKey(&second, &again); err != nil {
		t.Fatalf("next key after removing the given key: %v", err)
	}
	// Carrying on would answer with third, the successor second had. A restart
	// answers with the first key that is left, which is first.
	if again == third {
		t.Fatalf("kernel carried on with the old successor %d; the restart behaviour this test documents is absent", third)
	}
	if again != first {
		t.Fatalf("next key after removing the given key = %d; want the first key %d (a restart)", again, first)
	}
}

// loadedTestOuter returns a pinned test map with 64 as its entry limit.
func loadedTestOuter(t *testing.T) *ebpf.Map {
	t.Helper()
	mountBpffs(t)
	pinTestOuterMap(t, MapNameDenyOut, []uint32{21, 22})
	outer, err := ebpf.LoadPinnedMap(pinPath(MapNameDenyOut), nil)
	if err != nil {
		t.Fatalf("load pinned %s: %v", MapNameDenyOut, err)
	}
	t.Cleanup(func() { outer.Close() })
	return outer
}

func TestStaleOuterKeysStopsWhenTheWalkKeepsRestarting(t *testing.T) {
	outer := loadedTestOuter(t)
	calls := scriptNextKey(t, func(_ *uint32, out *uint32) error {
		*out = 11
		return nil
	})
	got, err := staleOuterKeys(outer, MapNameDenyOut, nil)
	if !errors.Is(err, ebpf.ErrIterationAborted) || *calls != 65 {
		t.Fatalf("a walk that never ends made %d calls and returned %v, %v; "+
			"want the limit of 64 keys plus one, then an abort error", *calls, got, err)
	}
	if got != nil {
		t.Fatalf("a walk that never ends returned the keys %v; want none", got)
	}
}

func TestStaleOuterKeysCollectsEachKeyOnce(t *testing.T) {
	restarted := false
	scriptNextKey(t, func(key *uint32, out *uint32) error {
		switch {
		case key == nil:
			*out = 21
		case *key == 21 && !restarted:
			*out = 22
		case *key == 22 && !restarted:
			*out = 21 // the walk restarts because key 22 was removed
			restarted = true
		case *key == 21 && restarted:
			*out = 23
		default:
			return ebpf.ErrKeyNotExist
		}
		return nil
	})
	got, err := staleOuterKeys(loadedTestOuter(t), MapNameDenyOut, nil)
	if err != nil || len(got) != 3 || got[0] != 21 || got[1] != 22 || got[2] != 23 {
		t.Fatalf("stale keys = %v, %v; want [21 22 23] with 21 collected once", got, err)
	}
}

func TestStaleOuterKeysReturnsNothingWhenTheWalkFails(t *testing.T) {
	scriptNextKey(t, func(key *uint32, out *uint32) error {
		if key == nil {
			*out = 21
			return nil
		}
		return errMapDisappeared
	})
	got, err := staleOuterKeys(loadedTestOuter(t), MapNameDenyOut, nil)
	if !errors.Is(err, errMapDisappeared) {
		t.Fatalf("want the walk error, got %v, %v", got, err)
	}
	if got != nil {
		t.Fatalf("keys collected before the error were returned: %v; want none", got)
	}
}

func TestStaleOuterKeysAcceptsAFullMap(t *testing.T) {
	const limit = uint32(64)
	seen := uint32(0)
	scriptNextKey(t, func(key *uint32, out *uint32) error {
		if key != nil && *key == limit {
			return ebpf.ErrKeyNotExist
		}
		seen++
		*out = seen
		return nil
	})
	got, err := staleOuterKeys(loadedTestOuter(t), MapNameDenyOut, nil)
	want := make([]uint32, limit)
	for i := range want {
		want[i] = uint32(i) + 1
	}
	slices.Sort(got)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("a walk over all %d keys returned %v, %v; want exactly the keys 1 to %d, each once", limit, got, err, limit)
	}
}

// background is a helper goroutine that ends once stop is closed and closes
// done when it has ended. It lets a test end its goroutines on every exit
// path, including the ones that go through t.Fatalf.
type background struct {
	stop    chan struct{}
	done    chan struct{}
	stopped bool
}

// startBackground runs fn in a goroutine and returns a handle to stop it.
func startBackground(fn func(stop <-chan struct{})) *background {
	b := &background{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(b.done)
		fn(b.stop)
	}()
	return b
}

// wait ends the goroutine if it is still running and returns once it has
// ended. It may be called more than once.
func (b *background) wait() {
	if !b.stopped {
		close(b.stop)
		b.stopped = true
	}
	<-b.done
}

// walkResult is what a walk reports to the test goroutine.
type walkResult struct {
	keys []uint32
	err  error
}

// walkInBackground walks a map in a goroutine and reports the outcome on ch,
// which must have room for one value so that the goroutine never blocks. The
// goroutine counts as a user of the map until it has ended.
func walkInBackground(outer *ebpf.Map, keep map[uint32]struct{}, ch chan<- walkResult, users *sync.WaitGroup) {
	users.Add(1)
	go func() {
		defer users.Done()
		keys, err := staleOuterKeys(outer, MapNameDenyOut, keep)
		ch <- walkResult{keys, err}
	}()
}

// mapCloser closes maps once no goroutine uses them any more. It is the only
// place that closes them, so a close never overlaps a call made through a map,
// however the test ends: a goroutine counts as a user of the maps from the
// moment it is started until it has ended, and the maps are closed once no
// user is left. wait blocks until then; a walk that does not end is left to
// the time limit of go test.
type mapCloser struct {
	users     sync.WaitGroup
	closed    chan struct{}
	closeMaps func()
	start     sync.Once
}

func newMapCloser(closeMaps func()) *mapCloser {
	return &mapCloser{closed: make(chan struct{}), closeMaps: closeMaps}
}

// close starts the goroutine that closes the maps; it does nothing when it is
// called a second time.
func (c *mapCloser) close() {
	c.start.Do(func() {
		go func() {
			c.users.Wait()
			c.closeMaps()
			close(c.closed)
		}()
	})
}

// wait returns once the maps have been closed.
func (c *mapCloser) wait() {
	<-c.closed
}

// deleteSomeKeys deletes keys[1] and then up to 29 more keys of the map, one
// after the other. firstDeleted is closed once a deletion has succeeded. A
// deletion with an unexpected result is sent to errs, which has room for it,
// and ends the goroutine; the send does not depend on stop, so stopping the
// goroutine cannot drop the error.
func deleteSomeKeys(
	outer *ebpf.Map, keys []uint32, stop <-chan struct{}, firstDeleted chan<- struct{}, errs chan<- error,
) {
	for i := 1; i <= 30 && i < len(keys)-1; i++ {
		select {
		case <-stop:
			return
		default:
		}
		k := keys[i]
		if err := outer.Delete(&k); err != nil {
			errs <- fmt.Errorf("delete key %d: %w", k, err)
			return
		}
		if i == 1 {
			close(firstDeleted)
		}
	}
}

// checkReportedKeys fails when a walk reported a key that is kept, was never
// in the map or is reported twice.
func checkReportedKeys(t *testing.T, round int, reported, keys []uint32, keep map[uint32]struct{}) {
	t.Helper()
	dup := map[uint32]struct{}{}
	for _, k := range reported {
		if _, kept := keep[k]; kept || k < keys[0] || k > keys[len(keys)-1] {
			t.Fatalf("round %d: reported key %d, which is kept or was never in the map", round, k)
		}
		if _, seen := dup[k]; seen {
			t.Fatalf("round %d: key %d reported twice", round, k)
		}
		dup[k] = struct{}{}
	}
}

// TestStaleOuterKeysSurvivesConcurrentDeletion walks a real map five times
// while another goroutine deletes keys from it. The walk must finish, and
// every key it reports must be one that was in the map and is not in keep.
// The deletions and the walk run at the same time, but nothing makes sure
// that a deletion falls between two calls of the walk; that case is covered
// by the tests that script the sequence of keys.
func TestStaleOuterKeysSurvivesConcurrentDeletion(t *testing.T) {
	mountBpffs(t)
	const count = 100
	keys := make([]uint32, count)
	for i := range keys {
		keys[i] = uint32(i+1) + 100000
	}
	keep := map[uint32]struct{}{keys[0]: {}, keys[count-1]: {}}
	completed := 0
	for round := range 5 {
		if walkWhileKeysAreDeleted(t, round, keys, keep) {
			completed++
		}
	}
	if completed == 0 {
		t.Fatal("every walk aborted; no walk was seen to finish while keys were being deleted")
	}
}

// walkWhileKeysAreDeleted pins a map with keys, walks it once while another
// goroutine deletes keys, and reports whether the walk ended without an error.
func walkWhileKeysAreDeleted(t *testing.T, round int, keys []uint32, keep map[uint32]struct{}) bool {
	t.Helper()
	pinTestOuterMapLimit(t, MapNameDenyOut, keys, 1024)
	outer, err := ebpf.LoadPinnedMap(pinPath(MapNameDenyOut), nil)
	if err != nil {
		t.Fatalf("load pinned %s: %v", MapNameDenyOut, err)
	}
	closer := newMapCloser(func() { outer.Close() })
	var deleter *background
	// Every exit path of the round ends here, and none of them returns while a
	// goroutine of the round is still running. The deleter is stopped first.
	// The walk cannot be stopped; it reads the package variable nextOuterKey
	// on every call, so it must have ended before the test goes on, because
	// other tests replace that variable. The map is closed once both
	// goroutines have ended. A walk that does not end holds up the round until
	// go test reaches its time limit.
	defer func() {
		if deleter != nil {
			deleter.wait()
		}
		closer.close()
		closer.wait()
	}()
	// the next round pins a new map under the same name
	if err := outer.Unpin(); err != nil {
		t.Fatalf("unpin %s: %v", MapNameDenyOut, err)
	}
	firstDeleted := make(chan struct{})
	errs := make(chan error, 1)
	closer.users.Add(1)
	deleter = startBackground(func(stop <-chan struct{}) {
		defer closer.users.Done()
		deleteSomeKeys(outer, keys, stop, firstDeleted, errs)
	})
	ch := make(chan walkResult, 1)
	walkInBackground(outer, keep, ch, &closer.users)
	select {
	case <-firstDeleted:
	case err := <-errs:
		t.Fatalf("round %d: %v", round, err)
	case <-time.After(30 * time.Second):
		t.Fatalf("round %d: no key was deleted within 30 s", round)
	}
	var r walkResult
	select {
	case r = <-ch:
	case err := <-errs:
		t.Fatalf("round %d: %v", round, err)
	case <-time.After(30 * time.Second):
		t.Fatalf("round %d: the walk did not finish within 30 s", round)
	}
	deleter.wait()
	select {
	case err := <-errs:
		t.Fatalf("round %d: %v", round, err)
	default:
	}
	// Deleting keys may make the walk restart; when that reaches the limit
	// the walk reports an error and deletes nothing, which is acceptable.
	if r.err != nil {
		if !errors.Is(r.err, ebpf.ErrIterationAborted) {
			t.Fatalf("round %d: %v", round, r.err)
		}
		return false
	}
	checkReportedKeys(t, round, r.keys, keys, keep)
	return true
}

// TestStaleOuterKeysAcceptsARealFullMap walks a real map that holds exactly
// its maximum number of keys.
func TestStaleOuterKeysAcceptsARealFullMap(t *testing.T) {
	mountBpffs(t)
	keys := make([]uint32, 64)
	for i := range keys {
		keys[i] = uint32(i) + 300
	}
	pinTestOuterMap(t, MapNameDenyOut, keys)
	outer, err := ebpf.LoadPinnedMap(pinPath(MapNameDenyOut), nil)
	if err != nil {
		t.Fatalf("load pinned %s: %v", MapNameDenyOut, err)
	}
	defer outer.Close()
	got, err := staleOuterKeys(outer, MapNameDenyOut, nil)
	slices.Sort(got)
	if err != nil || !slices.Equal(got, keys) {
		t.Fatalf("a full map of %d keys: got %v, %v; want exactly %v", len(keys), got, err, keys)
	}
}

// insertKeys adds keys 1000 to 1099 to the map, one after the other, until it
// has tried all of them or stop is closed. It returns the keys it added;
// EEXIST and E2BIG mean that a key was not added and are not errors.
// firstInserted is closed after the first key was added. An unexpected result
// is sent to errs, which has room for it, and ends the loop; the send does not
// depend on stop, so stopping the goroutine cannot drop the error.
func insertKeys(
	outer *ebpf.Map, inner *ebpf.Map, stop <-chan struct{}, firstInserted chan<- struct{}, errs chan<- error,
) []uint32 {
	var added []uint32
	for i := range uint32(100) {
		select {
		case <-stop:
			return added
		default:
		}
		key := 1000 + i
		err := outer.Update(&key, inner, ebpf.UpdateNoExist)
		switch {
		case err == nil:
			added = append(added, key)
			if len(added) == 1 {
				close(firstInserted)
			}
		case errors.Is(err, unix.EEXIST), errors.Is(err, unix.E2BIG):
			// the key is already there or the map is full
		default:
			errs <- fmt.Errorf("insert key %d: %w", key, err)
			return added
		}
	}
	return added
}

// checkInsertWalk fails unless reported holds key 502 exactly once and no
// other key than 502 and the added keys. The walk need not have seen every
// added key: a key added behind the walk's position is not reported.
func checkInsertWalk(t *testing.T, reported, added []uint32) {
	t.Helper()
	const alwaysStale = 502
	isAdded := make(map[uint32]struct{}, len(added))
	for _, k := range added {
		isAdded[k] = struct{}{}
	}
	seen := make(map[uint32]int, len(reported))
	for _, k := range reported {
		if _, ok := isAdded[k]; k != alwaysStale && !ok {
			t.Fatalf("key %d reported as stale; it was never added to the map: %v", k, reported)
		}
		seen[k]++
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("key %d reported %d times: %v", k, n, reported)
		}
	}
	if seen[alwaysStale] != 1 {
		t.Fatalf("key %d, which is stale from the start, was reported %d times: %v", alwaysStale, seen[alwaysStale], reported)
	}
}

// TestStaleOuterKeysSurvivesConcurrentInserts walks a real map while another
// goroutine adds keys to it up to its limit. The walk starts after the first
// key was added and must end without an error. Every key it reports must be
// key 502, which is stale from the start, or one of the keys that were added;
// key 502 must be reported. Nothing makes sure that an insertion falls
// between two calls of the walk; that case is covered by the tests that script
// the sequence of keys.
func TestStaleOuterKeysSurvivesConcurrentInserts(t *testing.T) {
	mountBpffs(t)
	pinTestOuterMap(t, MapNameDenyOut, []uint32{501, 502})
	inner, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.Hash,
		KeySize:    uint32(unsafe.Sizeof(uint32(0))),
		ValueSize:  uint32(unsafe.Sizeof(uint32(0))),
		MaxEntries: 4,
	})
	if err != nil {
		t.Fatalf("create inner map: %v", err)
	}
	outer, err := ebpf.LoadPinnedMap(pinPath(MapNameDenyOut), nil)
	if err != nil {
		// no goroutine has been started, so the test closes the map itself
		inner.Close()
		t.Fatalf("load pinned %s: %v", MapNameDenyOut, err)
	}
	closer := newMapCloser(func() {
		outer.Close()
		inner.Close()
	})
	// Every exit path of the test ends here: the inserter is stopped first,
	// then the maps are closed once no goroutine uses them. The walk cannot be
	// stopped; when it has not ended, the close waits for it.
	var inserter *background
	// Every exit path of the test ends here, and none of them returns while a
	// goroutine of the test is still running. The inserter is stopped first.
	// The walk cannot be stopped; it reads the package variable nextOuterKey
	// on every call, so it must have ended before the test goes on, because
	// other tests replace that variable. The maps are closed once both
	// goroutines have ended. A walk that does not end holds up the test until
	// go test reaches its time limit.
	defer func() {
		if inserter != nil {
			inserter.wait()
		}
		closer.close()
		closer.wait()
	}()
	firstInserted := make(chan struct{})
	errs := make(chan error, 1)
	addedKeys := make(chan []uint32, 1)
	closer.users.Add(1)
	inserter = startBackground(func(stop <-chan struct{}) {
		defer closer.users.Done()
		addedKeys <- insertKeys(outer, inner, stop, firstInserted, errs)
	})
	select {
	case <-firstInserted:
	case err := <-errs:
		t.Fatalf("inserting a key: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatalf("no key was inserted within 30 s")
	}

	ch := make(chan walkResult, 1)
	walkInBackground(outer, map[uint32]struct{}{501: {}}, ch, &closer.users)
	var r walkResult
	select {
	case r = <-ch:
	case err := <-errs:
		t.Fatalf("inserting a key: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatalf("the walk did not finish within 30 s")
	}
	inserter.wait()
	select {
	case err := <-errs:
		t.Fatalf("inserting a key: %v", err)
	default:
	}
	added := <-addedKeys
	if r.err != nil {
		t.Fatalf("walk with %d keys added: %v", len(added), r.err)
	}
	checkInsertWalk(t, r.keys, added)
}

// TestWalkHandlesKeyZero covers a map whose keys include 0. Zero is not a
// TAP ifindex, but BPF_MAP_GET_NEXT_KEY has to return it like any other key,
// and nil rather than a key value has to ask for the first key.
func TestWalkHandlesKeyZero(t *testing.T) {
	mountBpffs(t)
	want := []uint32{0, 1, 2}
	pinTestOuterMap(t, MapNameDenyOut, want)
	outer, err := ebpf.LoadPinnedMap(pinPath(MapNameDenyOut), nil)
	if err != nil {
		t.Fatalf("load pinned %s: %v", MapNameDenyOut, err)
	}
	defer outer.Close()
	if got := pinnedOuterKeys(t, MapNameDenyOut); !slices.Equal(got, want) {
		t.Fatalf("keys of a map with key 0 = %v; want %v", got, want)
	}
	got, err := staleOuterKeys(outer, MapNameDenyOut, nil)
	slices.Sort(got)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("stale keys of a map with key 0 = %v, %v; want %v", got, err, want)
	}
	got, err = staleOuterKeys(outer, MapNameDenyOut, map[uint32]struct{}{0: {}})
	slices.Sort(got)
	if err != nil || !slices.Equal(got, []uint32{1, 2}) {
		t.Fatalf("stale keys with key 0 kept = %v, %v; want [1 2]", got, err)
	}
}

// TestGCDeletesNothingWhenTheWalkFails checks the order of the two steps: all
// stale keys are collected first, and nothing is deleted when collecting ends
// with an error. The first key the walk sees is stale, so one key has been
// collected when the next call fails.
func TestGCDeletesNothingWhenTheWalkFails(t *testing.T) {
	mountBpffs(t)
	SetPolicySnapshotDir(t.TempDir())
	for _, name := range netPolicyOuterMaps {
		pinTestOuterMap(t, name, []uint32{20, 21, 22})
	}
	var collected uint32
	scriptNextKey(t, func(key *uint32, out *uint32) error {
		if key == nil {
			*out = 21
			return nil
		}
		collected = *key // the walk comes back for the key after the one it holds
		return errWalkFailed
	})
	deleted, err := GCStaleNetPolicyMaps(map[uint32]struct{}{20: {}}, nil, nil)
	if deleted != 0 || !errors.Is(err, errWalkFailed) {
		t.Fatalf("deleted %d keys with error %v; want 0 and the walk error %v", deleted, err, errWalkFailed)
	}
	for _, name := range netPolicyOuterMaps {
		// every map is walked with the same script, so each one collected key 21
		if got := pinnedOuterKeys(t, name); !slices.Equal(got, []uint32{20, 21, 22}) {
			t.Fatalf("%s keys after a failed walk = %v; want [20 21 22], all three keys left in place", name, got)
		}
	}
	if collected != 21 {
		t.Fatalf("the walk held key %d when it failed; want 21, a stale key it had collected", collected)
	}
}
