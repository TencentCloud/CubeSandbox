package cubevs

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

func newTestHashMap(t *testing.T, keySize, valueSize, maxEntries uint32) *ebpf.Map {
	t.Helper()

	m, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.Hash,
		KeySize:    keySize,
		ValueSize:  valueSize,
		MaxEntries: maxEntries,
	})
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("bpf map unavailable: %v", err)
		}
		t.Fatalf("new hash map: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// Deleting the key that GET_NEXT_KEY is about to use makes Linux start over
// at bucket 0. reapSessionMaps deletes the previous key on the next step.
func TestDeletingCurrentHashKeyRestartsIteration(t *testing.T) {
	const n = 32
	m := newTestHashMap(t, 4, 4, n)
	for i := uint32(0); i < n; i++ {
		if err := m.Put(i, i); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}

	order := hashMapOrder[uint32, uint32](t, m)
	if len(order) != n {
		t.Fatalf("iterated %d keys, want %d", len(order), n)
	}

	victim := order[n/2]
	var key, value uint32
	iter := m.Iterate()
	restarted := false
	for iter.Next(&key, &value) {
		if key != victim {
			continue
		}
		if err := m.Delete(&key); err != nil {
			t.Fatalf("delete %d: %v", key, err)
		}
		if !iter.Next(&key, &value) {
			t.Fatalf("iteration ended after deleting key %d: %v", victim, iter.Err())
		}
		if key != order[0] {
			t.Fatalf("key after deleting current key = %d, want restart at %d", key, order[0])
		}
		restarted = true
		break
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iterate: %v", err)
	}
	if !restarted {
		t.Fatal("deleting the current key did not restart iteration")
	}
}

func TestReapSessionMapsDeletesExpiredWithoutRevisiting(t *testing.T) {
	const n = 32
	egress := newTestHashMap(t, uint32(unsafe.Sizeof(sessionKey{})), uint32(unsafe.Sizeof(natSession{})), n)
	ingress := newTestHashMap(t, uint32(unsafe.Sizeof(sessionKey{})), uint32(unsafe.Sizeof(ingressSessionValue{})), n)

	now := uint64(4 * time.Hour)
	ingressByEgress := make(map[sessionKey]sessionKey, n)
	for i := 0; i < n; i++ {
		key := sessionKey{
			SourceIP:   0x0a000001,
			TargetIP:   0x0a000002,
			SourcePort: uint16(10000 + i),
			TargetPort: 80,
			Protocol:   unix.IPPROTO_TCP,
		}
		sess := natSession{
			AccessTime: now,
			NodeIP:     0x0a000003,
			VMIP:       0x0a000001,
			NodePort:   uint16(40000 + i),
			State:      uint8(tcpCTEstablished),
		}
		if err := egress.Put(&key, &sess); err != nil {
			t.Fatalf("put egress %d: %v", i, err)
		}
		inKey := ingressKeyForSession(&key, &sess)
		ingressByEgress[key] = inKey
		var inVal ingressSessionValue
		if err := ingress.Put(&inKey, &inVal); err != nil {
			t.Fatalf("put ingress %d: %v", i, err)
		}
	}

	order := hashMapOrder[sessionKey, natSession](t, egress)
	if len(order) != n {
		t.Fatalf("iterated %d sessions, want %d", len(order), n)
	}

	// Expire keys that are not first in bucket order. Deleting the first key
	// and restarting would still walk each remaining key once, so it would
	// hide the bug.
	expired := map[sessionKey]struct{}{
		order[n/2]: {},
		order[n-1]: {},
	}
	for key := range expired {
		var sess natSession
		if err := egress.Lookup(&key, &sess); err != nil {
			t.Fatalf("lookup %v: %v", key, err)
		}
		sess.AccessTime = 0
		sess.State = uint8(tcpCTClose)
		if err := egress.Update(&key, &sess, ebpf.UpdateExist); err != nil {
			t.Fatalf("expire %v: %v", key, err)
		}
	}

	count, err := reapSessionMaps(egress, ingress, now)
	if err != nil {
		t.Fatalf("reapSessionMaps: %v", err)
	}
	if count != n {
		t.Fatalf("visited %d sessions, want %d", count, n)
	}
	snatPortUsageByNodeIP, err := readCachedSNATPortUsage(time.Now())
	if err != nil {
		t.Fatalf("readCachedSNATPortUsage: %v", err)
	}
	wantUsage := snatPortUsage{
		portsInUse: n - uint64(len(expired)),
	}
	if got := snatPortUsageByNodeIP[0x0a000003]; got != wantUsage {
		t.Fatalf("SNAT usage = %+v, want %+v", got, wantUsage)
	}
	sessionsBySandboxIPAndPacketClass, err := readCachedSessionUsage(time.Now())
	if err != nil {
		t.Fatalf("readCachedSessionUsage: %v", err)
	}
	sessionKey := sessionUsageKey{sandboxIP: 0x0a000001, packetClass: packetClassSNAT}
	if got, want := sessionsBySandboxIPAndPacketClass[sessionKey], uint64(n-len(expired)); got != want {
		t.Fatalf("SNAT sessions = %d, want %d", got, want)
	}

	for _, key := range order {
		inKey, ok := ingressByEgress[key]
		if !ok {
			t.Fatalf("no ingress key recorded for %v", key)
		}
		var sess natSession
		lookupErr := egress.Lookup(&key, &sess)
		var inVal ingressSessionValue
		inErr := ingress.Lookup(&inKey, &inVal)
		if _, wantGone := expired[key]; wantGone {
			if !errors.Is(lookupErr, ebpf.ErrKeyNotExist) {
				t.Fatalf("expired egress key %v still present: %v", key, lookupErr)
			}
			if !errors.Is(inErr, ebpf.ErrKeyNotExist) {
				t.Fatalf("expired ingress key %v still present: %v", inKey, inErr)
			}
			continue
		}
		if lookupErr != nil {
			t.Fatalf("live egress key %v missing: %v", key, lookupErr)
		}
		if inErr != nil {
			t.Fatalf("live ingress key %v missing: %v", inKey, inErr)
		}
	}
}

func TestReapSessionMapsEmpty(t *testing.T) {
	egress := newTestHashMap(t, uint32(unsafe.Sizeof(sessionKey{})), uint32(unsafe.Sizeof(natSession{})), 8)
	ingress := newTestHashMap(t, uint32(unsafe.Sizeof(sessionKey{})), uint32(unsafe.Sizeof(ingressSessionValue{})), 8)

	count, err := reapSessionMaps(egress, ingress, 1)
	if err != nil {
		t.Fatalf("reapSessionMaps: %v", err)
	}
	if count != 0 {
		t.Fatalf("visited %d sessions, want 0", count)
	}
}

func hashMapOrder[K comparable, V any](t *testing.T, m *ebpf.Map) []K {
	t.Helper()

	var (
		key   K
		value V
		order []K
	)
	iter := m.Iterate()
	for iter.Next(&key, &value) {
		order = append(order, key)
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("iterate: %v", err)
	}
	return order
}

type recordingSessionMap struct {
	*ebpf.Map
	name                string
	failBatchLookupWith error
	failBatchDeleteWith error
	batchLookupCalls    int
	batchDeleteCalls    int
	deleteCalls         int
	iterateCalls        int
	eventsMu            *sync.Mutex
	events              *[]string
}

func (m *recordingSessionMap) record(op string) {
	if m.events == nil {
		return
	}
	if m.eventsMu != nil {
		m.eventsMu.Lock()
		defer m.eventsMu.Unlock()
	}
	*m.events = append(*m.events, m.name+":"+op)
}

func (m *recordingSessionMap) BatchLookup(cursor *ebpf.MapBatchCursor, keysOut, valuesOut any, opts *ebpf.BatchOptions) (int, error) {
	m.batchLookupCalls++
	m.record("BatchLookup")
	if m.failBatchLookupWith != nil {
		return 0, m.failBatchLookupWith
	}
	return m.Map.BatchLookup(cursor, keysOut, valuesOut, opts)
}

func (m *recordingSessionMap) BatchDelete(keys any, opts *ebpf.BatchOptions) (int, error) {
	m.batchDeleteCalls++
	m.record("BatchDelete")
	if m.failBatchDeleteWith != nil {
		return 0, m.failBatchDeleteWith
	}
	return m.Map.BatchDelete(keys, opts)
}

func (m *recordingSessionMap) Delete(key any) error {
	m.deleteCalls++
	m.record("Delete")
	return m.Map.Delete(key)
}

func (m *recordingSessionMap) IterateSessions() sessionMapIterator {
	m.iterateCalls++
	m.record("Iterate")
	return m.Map.Iterate()
}

func populateTestSessionMaps(tb testing.TB, total, expiredCount int) (*ebpf.Map, *ebpf.Map, uint64, []sessionKey, []sessionKey, []natSession) {
	tb.Helper()

	maxEntries := uint32(total + 1024)
	egress, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.Hash,
		KeySize:    uint32(unsafe.Sizeof(sessionKey{})),
		ValueSize:  uint32(unsafe.Sizeof(natSession{})),
		MaxEntries: maxEntries,
	})
	if err != nil {
		if bpfTestUnavailable(err) {
			tb.Skipf("bpf map unavailable: %v", err)
		}
		tb.Fatalf("new egress map: %v", err)
	}
	tb.Cleanup(func() { _ = egress.Close() })

	ingress, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.Hash,
		KeySize:    uint32(unsafe.Sizeof(sessionKey{})),
		ValueSize:  uint32(unsafe.Sizeof(ingressSessionValue{})),
		MaxEntries: maxEntries,
	})
	if err != nil {
		tb.Fatalf("new ingress map: %v", err)
	}
	tb.Cleanup(func() { _ = ingress.Close() })

	now := uint64(4 * time.Hour)
	allEgressKeys := make([]sessionKey, total)
	allEgressVals := make([]natSession, total)
	allIngressKeys := make([]sessionKey, total)
	allIngressVals := make([]ingressSessionValue, total)

	expEgressKeys := make([]sessionKey, 0, expiredCount)
	expIngressKeys := make([]sessionKey, 0, expiredCount)
	expValues := make([]natSession, 0, expiredCount)

	for i := range total {
		sandboxIdx := uint32(i % 256)
		nodeIPIdx := uint32(i % 4)
		key := sessionKey{
			SourceIP:   0x0a000001 + sandboxIdx,
			TargetIP:   0xc6336401 + uint32(i>>16),
			SourcePort: uint16(10000 + (i % 50000)),
			TargetPort: uint16(80 + (i / 50000)),
			Protocol:   unix.IPPROTO_TCP,
		}
		sess := natSession{
			AccessTime:  now,
			NodeIP:      0xcb007101 + nodeIPIdx,
			VMIP:        key.SourceIP,
			NodePort:    uint16(30000 + (i % 35000)),
			State:       uint8(tcpCTEstablished),
			PacketClass: packetClassSNAT,
		}
		if i < expiredCount {
			sess.AccessTime = 0
			sess.State = uint8(tcpCTClose)
			expEgressKeys = append(expEgressKeys, key)
			expIngressKeys = append(expIngressKeys, ingressKeyForSession(&key, &sess))
			expValues = append(expValues, sess)
		}
		allEgressKeys[i] = key
		allEgressVals[i] = sess
		allIngressKeys[i] = ingressKeyForSession(&key, &sess)
	}

	if total > 0 {
		if _, err := egress.BatchUpdate(allEgressKeys, allEgressVals, nil); err != nil {
			for i := range total {
				if putErr := egress.Put(&allEgressKeys[i], &allEgressVals[i]); putErr != nil {
					tb.Fatalf("put egress %d: %v", i, putErr)
				}
			}
		}
		if _, err := ingress.BatchUpdate(allIngressKeys, allIngressVals, nil); err != nil {
			for i := range total {
				if putErr := ingress.Put(&allIngressKeys[i], &allIngressVals[i]); putErr != nil {
					tb.Fatalf("put ingress %d: %v", i, putErr)
				}
			}
		}
	}

	return egress, ingress, now, expEgressKeys, expIngressKeys, expValues
}

func TestReapSessionMapsBatchMultiBatchExpiryAndMissingIngress(t *testing.T) {
	const (
		total        = sessionReapBatchSize + 512
		expiredCount = 1000
	)
	egress, ingress, now, expEgress, expIngress, _ := populateTestSessionMaps(t, total, expiredCount)

	// Pre-delete several expired ingress entries so BatchDelete encounters
	// ebpf.ErrKeyNotExist mid-batch and must still delete all remaining keys.
	for _, idx := range []int{0, 17, 500, expiredCount - 1} {
		if err := ingress.Delete(&expIngress[idx]); err != nil {
			t.Fatalf("pre-delete ingress[%d]: %v", idx, err)
		}
	}

	count, err := reapSessionMaps(egress, ingress, now)
	if err != nil {
		t.Fatalf("reapSessionMaps: %v", err)
	}
	if count != total {
		t.Fatalf("visited %d sessions, want %d", count, total)
	}

	for i, key := range expEgress {
		var sess natSession
		if err := egress.Lookup(&key, &sess); !errors.Is(err, ebpf.ErrKeyNotExist) {
			t.Fatalf("expired egress[%d] still present: %v", i, err)
		}
		var inVal ingressSessionValue
		if err := ingress.Lookup(&expIngress[i], &inVal); !errors.Is(err, ebpf.ErrKeyNotExist) {
			t.Fatalf("expired ingress[%d] still present: %v", i, err)
		}
	}

	remaining := hashMapOrder[sessionKey, natSession](t, egress)
	if len(remaining) != total-expiredCount {
		t.Fatalf("remaining egress=%d, want %d", len(remaining), total-expiredCount)
	}

	sessions, err := readCachedSessionUsage(time.Now())
	if err != nil {
		t.Fatalf("readCachedSessionUsage: %v", err)
	}
	var totalLive uint64
	for _, n := range sessions {
		totalLive += n
	}
	if totalLive != uint64(total-expiredCount) {
		t.Fatalf("cached live sessions=%d, want %d", totalLive, total-expiredCount)
	}
}

func TestReapSessionMapsIngressDeletedBeforeEgress(t *testing.T) {
	const (
		total        = 64
		expiredCount = 16
	)
	egress, ingress, now, _, _, _ := populateTestSessionMaps(t, total, expiredCount)

	var (
		mu     sync.Mutex
		events []string
	)
	recEgress := &recordingSessionMap{Map: egress, name: "egress", eventsMu: &mu, events: &events}
	recIngress := &recordingSessionMap{Map: ingress, name: "ingress", eventsMu: &mu, events: &events}

	var reaper sessionReaper
	count, err := reaper.reapMaps(recEgress, recIngress, now)
	if err != nil {
		t.Fatalf("reapMaps: %v", err)
	}
	if count != total {
		t.Fatalf("visited %d, want %d", count, total)
	}

	ingressDeleteIdx := -1
	egressDeleteIdx := -1
	for i, ev := range events {
		if ev == "ingress:BatchDelete" && ingressDeleteIdx == -1 {
			ingressDeleteIdx = i
		}
		if ev == "egress:BatchDelete" && egressDeleteIdx == -1 {
			egressDeleteIdx = i
		}
	}
	if ingressDeleteIdx == -1 || egressDeleteIdx == -1 {
		t.Fatalf("expected both ingress and egress BatchDelete events, got %v", events)
	}
	if ingressDeleteIdx >= egressDeleteIdx {
		t.Fatalf("expected ingress delete before egress delete, got events=%v", events)
	}
}

func TestReapSessionMapsUsesBatchSyscallsRegression(t *testing.T) {
	const (
		total        = 5000
		expiredCount = 500
	)
	egress, ingress, now, _, _, _ := populateTestSessionMaps(t, total, expiredCount)

	// Skip only if the running kernel truly lacks BPF batch support.
	var probeCursor ebpf.MapBatchCursor
	probeKeys := make([]sessionKey, 1)
	probeVals := make([]natSession, 1)
	if _, err := egress.BatchLookup(&probeCursor, probeKeys, probeVals, nil); errors.Is(err, ebpf.ErrNotSupported) {
		t.Skipf("kernel does not support BPF batch lookup: %v", err)
	}

	recEgress := &recordingSessionMap{Map: egress, name: "egress"}
	recIngress := &recordingSessionMap{Map: ingress, name: "ingress"}

	var reaper sessionReaper
	count, err := reaper.reapMaps(recEgress, recIngress, now)
	if err != nil {
		t.Fatalf("reapMaps: %v", err)
	}
	if count != total {
		t.Fatalf("visited %d, want %d", count, total)
	}
	if recEgress.batchLookupCalls == 0 {
		t.Fatal("expected BatchLookup to be used on batch-capable kernel")
	}
	if recEgress.iterateCalls != 0 {
		t.Fatalf("expected 0 Iterate calls on batch-capable kernel, got %d", recEgress.iterateCalls)
	}
	if recIngress.batchDeleteCalls == 0 || recEgress.batchDeleteCalls == 0 {
		t.Fatalf("expected BatchDelete calls on both maps, got ingress=%d egress=%d", recIngress.batchDeleteCalls, recEgress.batchDeleteCalls)
	}
	if recIngress.deleteCalls != 0 || recEgress.deleteCalls != 0 {
		t.Fatalf("expected 0 per-entry Delete calls on batch-capable kernel, got ingress=%d egress=%d", recIngress.deleteCalls, recEgress.deleteCalls)
	}
}

func TestReapSessionMapsFallbackOnBatchLookupNotSupported(t *testing.T) {
	const (
		total        = 32
		expiredCount = 8
	)
	egress, ingress, now, expEgress, expIngress, _ := populateTestSessionMaps(t, total, expiredCount)

	recEgress := &recordingSessionMap{Map: egress, name: "egress", failBatchLookupWith: ebpf.ErrNotSupported}
	recIngress := &recordingSessionMap{Map: ingress, name: "ingress"}

	var reaper sessionReaper
	count, err := reaper.reapMaps(recEgress, recIngress, now)
	if err != nil {
		t.Fatalf("first reapMaps: %v", err)
	}
	if count != total {
		t.Fatalf("visited %d, want %d", count, total)
	}
	if !reaper.batchLookupUnsupported {
		t.Fatal("expected batchLookupUnsupported to be cached after ErrNotSupported")
	}
	if recEgress.iterateCalls != 1 {
		t.Fatalf("iterateCalls=%d, want 1", recEgress.iterateCalls)
	}

	for i, key := range expEgress {
		var sess natSession
		if err := egress.Lookup(&key, &sess); !errors.Is(err, ebpf.ErrKeyNotExist) {
			t.Fatalf("expired egress[%d] still present after fallback: %v", i, err)
		}
		var inVal ingressSessionValue
		if err := ingress.Lookup(&expIngress[i], &inVal); !errors.Is(err, ebpf.ErrKeyNotExist) {
			t.Fatalf("expired ingress[%d] still present after fallback: %v", i, err)
		}
	}

	// Second tick should skip BatchLookup directly because unsupported is cached.
	prevBatchCalls := recEgress.batchLookupCalls
	count, err = reaper.reapMaps(recEgress, recIngress, now)
	if err != nil {
		t.Fatalf("second reapMaps: %v", err)
	}
	if count != total-expiredCount {
		t.Fatalf("second visited %d, want %d", count, total-expiredCount)
	}
	if recEgress.batchLookupCalls != prevBatchCalls {
		t.Fatalf("BatchLookup called again after ErrNotSupported: before=%d after=%d", prevBatchCalls, recEgress.batchLookupCalls)
	}
}

func TestReapSessionMapsFallbackOnBatchDeleteNotSupported(t *testing.T) {
	const (
		total        = 32
		expiredCount = 8
	)
	egress, ingress, now, expEgress, expIngress, _ := populateTestSessionMaps(t, total, expiredCount)

	var (
		mu     sync.Mutex
		events []string
	)
	recEgress := &recordingSessionMap{Map: egress, name: "egress", failBatchDeleteWith: ebpf.ErrNotSupported, eventsMu: &mu, events: &events}
	recIngress := &recordingSessionMap{Map: ingress, name: "ingress", failBatchDeleteWith: ebpf.ErrNotSupported, eventsMu: &mu, events: &events}

	var reaper sessionReaper
	count, err := reaper.reapMaps(recEgress, recIngress, now)
	if err != nil {
		t.Fatalf("reapMaps: %v", err)
	}
	if count != total {
		t.Fatalf("visited %d, want %d", count, total)
	}
	if !reaper.batchDeleteUnsupported {
		t.Fatal("expected batchDeleteUnsupported to be cached after ErrNotSupported")
	}
	if recIngress.deleteCalls != expiredCount || recEgress.deleteCalls != expiredCount {
		t.Fatalf("per-entry deleteCalls ingress=%d egress=%d, want %d each", recIngress.deleteCalls, recEgress.deleteCalls, expiredCount)
	}

	// Verify per-entry fallback still deleted ingress before egress for every pair.
	var deleteSeq []string
	for _, ev := range events {
		if ev == "ingress:Delete" || ev == "egress:Delete" {
			deleteSeq = append(deleteSeq, ev)
		}
	}
	if len(deleteSeq) != expiredCount*2 {
		t.Fatalf("delete sequence length=%d, want %d", len(deleteSeq), expiredCount*2)
	}
	for i := 0; i < len(deleteSeq); i += 2 {
		if deleteSeq[i] != "ingress:Delete" || deleteSeq[i+1] != "egress:Delete" {
			t.Fatalf("pair %d deleted out of order: %s then %s", i/2, deleteSeq[i], deleteSeq[i+1])
		}
	}

	for i, key := range expEgress {
		var sess natSession
		if err := egress.Lookup(&key, &sess); !errors.Is(err, ebpf.ErrKeyNotExist) {
			t.Fatalf("expired egress[%d] still present: %v", i, err)
		}
		var inVal ingressSessionValue
		if err := ingress.Lookup(&expIngress[i], &inVal); !errors.Is(err, ebpf.ErrKeyNotExist) {
			t.Fatalf("expired ingress[%d] still present: %v", i, err)
		}
	}
}

func drainEvents() []Event {
	var events []Event
	for {
		select {
		case ev := <-vsEvents:
			events = append(events, ev)
		default:
			return events
		}
	}
}

func TestReapSessionMapsBatchDeleteFatalErrorStopsImmediately(t *testing.T) {
	const (
		total        = 32
		expiredCount = 12
	)
	for _, failTarget := range []string{"ingress", "egress"} {
		t.Run(failTarget, func(t *testing.T) {
			drainEvents()
			egress, ingress, now, _, _, _ := populateTestSessionMaps(t, total, expiredCount)

			recEgress := &recordingSessionMap{Map: egress, name: "egress"}
			recIngress := &recordingSessionMap{Map: ingress, name: "ingress"}
			if failTarget == "ingress" {
				recIngress.failBatchDeleteWith = unix.EPERM
			} else {
				recEgress.failBatchDeleteWith = unix.EPERM
			}

			var reaper sessionReaper
			count, err := reaper.reapMaps(recEgress, recIngress, now)
			if err != nil {
				t.Fatalf("reapMaps: %v", err)
			}
			if count != total {
				t.Fatalf("visited %d, want %d", count, total)
			}

			if failTarget == "ingress" {
				if recIngress.batchDeleteCalls != 1 {
					t.Fatalf("ingress BatchDelete calls = %d, want 1 (must stop on non-ErrKeyNotExist error)", recIngress.batchDeleteCalls)
				}
				if recEgress.batchDeleteCalls != 0 {
					t.Fatalf("egress BatchDelete calls = %d, want 0 when ingress failed at offset 0", recEgress.batchDeleteCalls)
				}
			} else {
				if recEgress.batchDeleteCalls != 1 {
					t.Fatalf("egress BatchDelete calls = %d, want 1 (must stop on non-ErrKeyNotExist error)", recEgress.batchDeleteCalls)
				}
			}

			events := drainEvents()
			if len(events) != 1 {
				t.Fatalf("enqueued %d events, want 1: %+v", len(events), events)
			}
			if !errors.Is(events[0].Error, unix.EPERM) {
				t.Fatalf("event error = %v, want EPERM", events[0].Error)
			}

			// All failed-to-delete expired sessions must remain accounted for in usage.
			sessions, err := readCachedSessionUsage(time.Now())
			if err != nil {
				t.Fatalf("readCachedSessionUsage: %v", err)
			}
			var totalAccounted uint64
			for _, n := range sessions {
				totalAccounted += n
			}
			if totalAccounted != total {
				t.Fatalf("accounted sessions = %d, want %d (live + failed expired)", totalAccounted, total)
			}
		})
	}
}

func TestStartReaperLoopsDecouplesDNSFromBlockedSessions(t *testing.T) {
	stop := make(chan struct{})
	releaseSession := make(chan struct{})
	sessionStarted := make(chan struct{})
	var (
		sessionOnce sync.Once
		dnsTicks    atomic.Int32
	)

	startReaperLoops(5*time.Millisecond, stop, func() {
		sessionOnce.Do(func() { close(sessionStarted) })
		<-releaseSession
	}, func() {
		dnsTicks.Add(1)
	})
	defer func() {
		close(stop)
		close(releaseSession)
	}()

	select {
	case <-sessionStarted:
	case <-time.After(time.Second):
		t.Fatal("session reaper loop did not start")
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if dnsTicks.Load() >= 3 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("DNS reaper only ticked %d times while session reaper was blocked, want >= 3", dnsTicks.Load())
}

func BenchmarkReapSessionMaps(b *testing.B) {
	cases := []struct {
		total   int
		expired int
	}{
		{total: 10000, expired: 1000},
		{total: 50000, expired: 5000},
		{total: 200000, expired: 0},
	}

	for _, tc := range cases {
		name := fmt.Sprintf("sessions=%d/expired=%d", tc.total, tc.expired)
		b.Run(name, func(b *testing.B) {
			egress, ingress, now, expEgress, expIngress, expVals := populateTestSessionMaps(b, tc.total, tc.expired)
			expIngressVals := make([]ingressSessionValue, len(expIngress))
			reaper := &sessionReaper{}
			egressWrap := ebpfSessionMap{egress}
			ingressWrap := ebpfSessionMap{ingress}

			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				if i > 0 && len(expEgress) > 0 {
					b.StopTimer()
					if _, err := egress.BatchUpdate(expEgress, expVals, nil); err != nil {
						b.Fatalf("repopulate egress: %v", err)
					}
					if _, err := ingress.BatchUpdate(expIngress, expIngressVals, nil); err != nil {
						b.Fatalf("repopulate ingress: %v", err)
					}
					b.StartTimer()
				}
				count, err := reaper.reapMaps(egressWrap, ingressWrap, now)
				if err != nil {
					b.Fatalf("reapMaps: %v", err)
				}
				if count != tc.total {
					b.Fatalf("count=%d, want %d", count, tc.total)
				}
			}
		})
	}
}
