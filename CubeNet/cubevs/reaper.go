package cubevs

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

const (
	MapNameIngressSessions = "ingress_sessions"
	MapNameEgressSessions  = "egress_sessions"
)

const (
	reapSessionsInterval = time.Second * 5
	sessionUsageMaxAge   = reapSessionsInterval * 2
	maxSessions          = 1048576
	maxSessionPercentage = 0.8
	sessionReapBatchSize = 4096
)

type tcpConntrackState uint8

// enum tcp_conntrack in kernel.
const (
	tcpCTNone        tcpConntrackState = 0
	tcpCTSynSent     tcpConntrackState = 1
	tcpCTSynRecv     tcpConntrackState = 2
	tcpCTEstablished tcpConntrackState = 3
	tcpCTFinWait     tcpConntrackState = 4
	tcpCTCloseWait   tcpConntrackState = 5
	tcpCTLastAck     tcpConntrackState = 6
	tcpCTTimeWait    tcpConntrackState = 7
	tcpCTClose       tcpConntrackState = 8
	tcpCTSynSent2    tcpConntrackState = 9  // listen
	tcpCTInvalid     tcpConntrackState = 10 // max
	tcpCTIgnored     tcpConntrackState = 11
)

type udpConntrackState uint8

// enum udp_conntrack in kernel.
const (
	udpCTUnreplied udpConntrackState = 0
	udpCTReplied   udpConntrackState = 1
)

// icmpConntrackState mirrors ICMP_CT_* constants in icmp.h.
type icmpConntrackState uint8

const (
	icmpCTUnreplied icmpConntrackState = 0
	icmpCTReplied   icmpConntrackState = 1
)

func (s tcpConntrackState) String() string {
	switch s {
	case tcpCTNone:
		return "none"
	case tcpCTSynSent:
		return "syn_sent"
	case tcpCTSynRecv:
		return "syn_recv"
	case tcpCTEstablished:
		return "established"
	case tcpCTFinWait:
		return "fin_wait"
	case tcpCTCloseWait:
		return "close_wait"
	case tcpCTLastAck:
		return "last_ack"
	case tcpCTTimeWait:
		return "time_wait"
	case tcpCTClose:
		return "close"
	case tcpCTSynSent2:
		return "syn_sent2"
	case tcpCTInvalid:
		return "invalid"
	case tcpCTIgnored:
		return "ignored"
	}
	return strconv.Itoa(int(s))
}

func (s udpConntrackState) String() string {
	switch s {
	case udpCTUnreplied:
		return "unreplied"
	case udpCTReplied:
		return "replied"
	}
	return strconv.Itoa(int(s))
}

func (s icmpConntrackState) String() string {
	switch s {
	case icmpCTUnreplied:
		return "unreplied"
	case icmpCTReplied:
		return "replied"
	}
	return strconv.Itoa(int(s))
}

var (
	once     sync.Once
	vsEvents = make(chan Event, 1024)

	cachedSessionUsage   atomic.Pointer[sessionUsageSnapshot]
	defaultSessionReaper = &sessionReaper{}
)

type sessionUsageSnapshot struct {
	snatPortUsageByNodeIP             map[uint32]snatPortUsage
	sessionsBySandboxIPAndPacketClass map[sessionUsageKey]uint64
	collectedAt                       time.Time
}

type snatPortUsage struct {
	portsInUse uint64
}

type sessionUsageKey struct {
	sandboxIP   uint32
	packetClass uint8
}

var tcpTimeouts = map[tcpConntrackState]time.Duration{
	tcpCTNone:        time.Second * 0, // 2 mins in kernel
	tcpCTSynSent:     time.Minute,     // 2 mins in kernel
	tcpCTSynRecv:     time.Minute,     // the same
	tcpCTEstablished: time.Hour * 3,   // 5 days in kernel
	tcpCTFinWait:     time.Minute * 2,
	tcpCTCloseWait:   time.Minute,
	tcpCTLastAck:     time.Second * 30,
	tcpCTTimeWait:    time.Minute * 2,
	tcpCTClose:       time.Second * 10,
	tcpCTSynSent2:    time.Minute, // 2 mins in kernel
	tcpCTInvalid:     0,
	tcpCTIgnored:     0,
}

var udpTimeouts = map[udpConntrackState]time.Duration{
	udpCTUnreplied: time.Second * 30,  // UDP_TIMEOUT_UNREPLIED in kernel
	udpCTReplied:   time.Second * 180, // UDP_TIMEOUT_REPLIED in kernel
}

// icmpTimeout is the fixed timeout for ICMP echo sessions (30 s).
// Matches ICMP_TIMEOUT in icmp.h.
const icmpTimeout = time.Second * 30

var (
	ErrSessionsTooMany         = errors.New("too many sessions")
	ErrSessionExpiredNotClosed = errors.New("sessions expired but not closed")
)

type Event struct {
	Error   error
	Message string
}

type sessionKey struct {
	SourceIP   uint32
	TargetIP   uint32
	SourcePort uint16
	TargetPort uint16
	Version    uint32
	Protocol   uint8
	Reserved   [3]uint8
}

type natSession struct {
	AccessTime    uint64
	NodeIfindex   uint32
	NodeIP        uint32
	VMIfindex     uint32
	VMIP          uint32
	NodePort      uint16
	VMPort        uint16
	State         uint8
	ActiveClose   uint8
	PacketClass   uint8
	L7Scheme      uint8
	PolicyVersion uint32
	Gen           uint32
	Reserved      [24]uint8
}

// timeout returns the timeout for the session in nanoseconds.
func (s *natSession) tcpTimeout() uint64 {
	guestActiveClose := s.ActiveClose == 1
	if s.PacketClass == packetClassPortMapping {
		// Port mapping reverses the usual conntrack orientation: ORIGINAL is
		// the external client and REPLY is the guest server.
		guestActiveClose = s.ActiveClose == 0
	}
	if s.State == uint8(tcpCTTimeWait) && guestActiveClose {
		// The guest kernel actively closed the connection.
		return uint64(tcpTimeouts[tcpCTClose].Nanoseconds())
	}

	return uint64(tcpTimeouts[tcpConntrackState(s.State)].Nanoseconds())
}

func (s *natSession) udpTimeout() uint64 {
	return uint64(udpTimeouts[udpConntrackState(s.State)].Nanoseconds())
}

func (s *natSession) icmpTimeout() uint64 {
	return uint64(icmpTimeout.Nanoseconds())
}

func sessionStateString(protocol uint8, state uint8) string {
	switch protocol {
	case unix.IPPROTO_UDP:
		return udpConntrackState(state).String()
	case unix.IPPROTO_ICMP:
		return icmpConntrackState(state).String()
	default:
		return tcpConntrackState(state).String()
	}
}

func egressSession(key *sessionKey, value *natSession, now uint64) string {
	var timeout uint64
	switch key.Protocol {
	case unix.IPPROTO_UDP:
		timeout = value.udpTimeout()
	case unix.IPPROTO_ICMP:
		timeout = value.icmpTimeout()
	default:
		timeout = value.tcpTimeout()
	}
	duration := time.Duration(value.AccessTime+timeout-now) * time.Nanosecond
	return fmt.Sprintf("%s:%d(%s:%d)->%s:%d in state %s, expire in %s",
		uint32ToIP(key.SourceIP), ntohs(key.SourcePort), uint32ToIP(value.NodeIP), ntohs(value.NodePort),
		uint32ToIP(key.TargetIP), ntohs(key.TargetPort), sessionStateString(key.Protocol, value.State),
		duration.String())
}

type ingressSessionValue struct {
	Version    uint32
	VMIP       uint32
	VMPort     uint16
	L3Fallback uint8
	Reserved   [5]uint8
}

// StartSessionReaper starts background goroutines that periodically
// check for expired sessions and DNS-learned policies and remove them.
func StartSessionReaper() <-chan Event {
	once.Do(func() {
		startReaperLoops(reapSessionsInterval, nil, reapSessions, reapDNSState)
	})
	return vsEvents
}

func startReaperLoops(interval time.Duration, stop <-chan struct{}, sessionFn, dnsFn func()) {
	go runPeriodicReaper(interval, stop, sessionFn)
	go runPeriodicReaper(interval, stop, dnsFn)
}

func runPeriodicReaper(interval time.Duration, stop <-chan struct{}, fn func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			fn()
		}
	}
}

func currentNS() (uint64, error) {
	t := &unix.Timespec{}
	err := unix.ClockGettime(unix.CLOCK_MONOTONIC, t)
	if err != nil {
		return 0, fmt.Errorf("unix.ClockGettime failed: %w", err)
	}
	return uint64(t.Nano()), nil
}

func enqueueEvent(event Event) {
	select {
	case vsEvents <- event:
	default:
		// If the channel is full, drop the event.
		break
	}
}

func reportCount(count int) {
	if float64(count) > maxSessions*maxSessionPercentage {
		enqueueEvent(Event{
			Error:   ErrSessionsTooMany,
			Message: fmt.Sprintf("too many sessions: %d/%d", count, maxSessions),
		})
	}
}

// publishSessionUsage stores a newly built usage snapshot for lock-free
// readers. It takes ownership of both maps without copying; callers must not
// mutate either map after calling publishSessionUsage.
func publishSessionUsage(snatPortUsageByNodeIP map[uint32]snatPortUsage, sessionsBySandboxIPAndPacketClass map[sessionUsageKey]uint64, collectedAt time.Time) {
	snapshot := &sessionUsageSnapshot{
		snatPortUsageByNodeIP:             snatPortUsageByNodeIP,
		sessionsBySandboxIPAndPacketClass: sessionsBySandboxIPAndPacketClass,
		collectedAt:                       collectedAt,
	}
	cachedSessionUsage.Store(snapshot)
}

func invalidateSessionUsage() {
	cachedSessionUsage.Store(nil)
}

func loadCachedSessionUsage(now time.Time) (*sessionUsageSnapshot, error) {
	snapshot := cachedSessionUsage.Load()
	if snapshot == nil {
		return nil, errors.New("session usage cache is not initialized")
	}
	if age := now.Sub(snapshot.collectedAt); age > sessionUsageMaxAge {
		return nil, fmt.Errorf("session usage cache is stale: age=%s max_age=%s", age, sessionUsageMaxAge)
	}
	return snapshot, nil
}

func readCachedSNATPortUsage(now time.Time) (map[uint32]snatPortUsage, error) {
	snapshot, err := loadCachedSessionUsage(now)
	if err != nil {
		return nil, err
	}
	snatPortUsageByNodeIP := make(map[uint32]snatPortUsage, len(snapshot.snatPortUsageByNodeIP))
	for nodeIP, usage := range snapshot.snatPortUsageByNodeIP {
		snatPortUsageByNodeIP[nodeIP] = usage
	}
	return snatPortUsageByNodeIP, nil
}

func readCachedSessionUsage(now time.Time) (map[sessionUsageKey]uint64, error) {
	snapshot, err := loadCachedSessionUsage(now)
	if err != nil {
		return nil, err
	}
	sessionsBySandboxIPAndPacketClass := make(map[sessionUsageKey]uint64, len(snapshot.sessionsBySandboxIPAndPacketClass))
	for key, sessions := range snapshot.sessionsBySandboxIPAndPacketClass {
		sessionsBySandboxIPAndPacketClass[key] = sessions
	}
	return sessionsBySandboxIPAndPacketClass, nil
}

func sessionExpired(now uint64, key *sessionKey, sess *natSession) bool {
	var timeout uint64
	switch key.Protocol {
	case unix.IPPROTO_UDP:
		timeout = sess.udpTimeout()
	case unix.IPPROTO_ICMP:
		timeout = sess.icmpTimeout()
	default:
		timeout = sess.tcpTimeout()
	}
	return now > sess.AccessTime+timeout
}

// sessionClosedNormally returns true if the session expired in a normal
// terminal state. For TCP this means Close or TimeWait; for UDP and ICMP
// any expired session is considered normal (no explicit close handshake).
func sessionClosedNormally(key *sessionKey, sess *natSession) bool {
	switch key.Protocol {
	case unix.IPPROTO_UDP, unix.IPPROTO_ICMP:
		return true
	default:
		return sess.State == uint8(tcpCTClose) || sess.State == uint8(tcpCTTimeWait)
	}
}

type sessionMapIterator interface {
	Next(keyOut, valueOut any) bool
	Err() error
}

type sessionMap interface {
	BatchLookup(cursor *ebpf.MapBatchCursor, keysOut, valuesOut any, opts *ebpf.BatchOptions) (int, error)
	BatchDelete(keys any, opts *ebpf.BatchOptions) (int, error)
	Delete(key any) error
	IterateSessions() sessionMapIterator
}

type ebpfSessionMap struct {
	*ebpf.Map
}

func (m ebpfSessionMap) IterateSessions() sessionMapIterator {
	return m.Iterate()
}

type snatPortBitset [65536 / 64]uint64

type sessionReaper struct {
	batchKeys      []sessionKey
	batchValues    []natSession
	expiredEgress  []sessionKey
	expiredIngress []sessionKey
	expiredValues  []natSession

	portBitsets map[uint32]*snatPortBitset

	lastNodeIPCount       int
	lastSessionUsageCount int

	batchLookupUnsupported bool
	batchDeleteUnsupported bool
}

func ingressKeyForSession(egressKey *sessionKey, sess *natSession) sessionKey {
	return sessionKey{
		SourceIP:   egressKey.TargetIP,
		TargetIP:   sess.NodeIP,
		SourcePort: egressKey.TargetPort,
		TargetPort: sess.NodePort,
		Version:    0,
		Protocol:   egressKey.Protocol,
	}
}

func deleteSessions(egressSessions, ingressSessions sessionMap,
	egressKey *sessionKey, sess *natSession,
) error {
	// delete ingress session first because we need egress session to
	// construct the ingress session key.
	ingressKey := ingressKeyForSession(egressKey, sess)
	err := ingressSessions.Delete(&ingressKey)
	if err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
		return fmt.Errorf("failed to delete ingress session: %w", err)
	}

	err = egressSessions.Delete(egressKey)
	if err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
		return fmt.Errorf("failed to delete egress session: %w", err)
	}

	return nil
}

func (r *sessionReaper) ensureBatchBuffers() {
	if len(r.batchKeys) != sessionReapBatchSize {
		r.batchKeys = make([]sessionKey, sessionReapBatchSize)
	}
	if len(r.batchValues) != sessionReapBatchSize {
		r.batchValues = make([]natSession, sessionReapBatchSize)
	}
	if cap(r.expiredEgress) < sessionReapBatchSize {
		r.expiredEgress = make([]sessionKey, 0, sessionReapBatchSize)
	} else {
		r.expiredEgress = r.expiredEgress[:0]
	}
	if cap(r.expiredIngress) < sessionReapBatchSize {
		r.expiredIngress = make([]sessionKey, 0, sessionReapBatchSize)
	} else {
		r.expiredIngress = r.expiredIngress[:0]
	}
	if cap(r.expiredValues) < sessionReapBatchSize {
		r.expiredValues = make([]natSession, 0, sessionReapBatchSize)
	} else {
		r.expiredValues = r.expiredValues[:0]
	}
}

func (r *sessionReaper) resetPortBitsets() {
	for _, bs := range r.portBitsets {
		clear(bs[:])
	}
}

func (r *sessionReaper) recordUsage(snatPortUsageByNodeIP map[uint32]snatPortUsage, sessionsBySandboxIPAndPacketClass map[sessionUsageKey]uint64, value *natSession) {
	key := sessionUsageKey{sandboxIP: value.VMIP, packetClass: value.PacketClass}
	sessionsBySandboxIPAndPacketClass[key]++
	if (value.PacketClass != packetClassSNAT && value.PacketClass != packetClassHairpin) || value.NodeIP == 0 {
		return
	}

	if r.portBitsets == nil {
		r.portBitsets = make(map[uint32]*snatPortBitset, 4)
	}
	bs := r.portBitsets[value.NodeIP]
	if bs == nil {
		bs = new(snatPortBitset)
		r.portBitsets[value.NodeIP] = bs
	}
	word := value.NodePort >> 6
	bit := uint64(1) << (value.NodePort & 63)
	if bs[word]&bit == 0 {
		bs[word] |= bit
		usage := snatPortUsageByNodeIP[value.NodeIP]
		usage.portsInUse++
		snatPortUsageByNodeIP[value.NodeIP] = usage
	}
}

func (r *sessionReaper) newUsageMaps() (map[uint32]snatPortUsage, map[sessionUsageKey]uint64) {
	r.resetPortBitsets()
	return make(map[uint32]snatPortUsage, r.lastNodeIPCount),
		make(map[sessionUsageKey]uint64, r.lastSessionUsageCount)
}

func (r *sessionReaper) finishUsageSnapshot(snatPortUsageByNodeIP map[uint32]snatPortUsage, sessionsBySandboxIPAndPacketClass map[sessionUsageKey]uint64) {
	r.lastNodeIPCount = len(snatPortUsageByNodeIP)
	r.lastSessionUsageCount = len(sessionsBySandboxIPAndPacketClass)
	publishSessionUsage(snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass, time.Now())
}

func reapSessions() {
	defaultSessionReaper.reap()
}

func (r *sessionReaper) reap() {
	// A failed collection must not leave the previous snapshot visible.
	// Successful scans publish a replacement before returning.
	succeeded := false
	defer func() {
		if !succeeded {
			invalidateSessionUsage()
		}
	}()

	egressSessions, err := loadPinnedMap(MapNameEgressSessions)
	if err != nil {
		enqueueEvent(Event{
			Error:   err,
			Message: "failed to load egress session map",
		})
		return
	}
	defer egressSessions.Close()

	ingressSessions, err := loadPinnedMap(MapNameIngressSessions)
	if err != nil {
		enqueueEvent(Event{
			Error:   err,
			Message: "failed to load ingress session map",
		})
		return
	}
	defer ingressSessions.Close()

	now, err := currentNS()
	if err != nil {
		enqueueEvent(Event{
			Error:   err,
			Message: "failed to get current time",
		})
		return
	}

	count, err := r.reapMaps(ebpfSessionMap{egressSessions}, ebpfSessionMap{ingressSessions}, now)
	if err != nil {
		// Known error:
		//   - ErrIterationAborted
		//
		// See below:
		//   - https://github.com/cilium/ebpf/issues/9
		//   - https://github.com/cilium/ebpf/pull/11
		enqueueEvent(Event{
			Error:   err,
			Message: "failed to iterate session maps",
		})
		return
	}

	reportCount(count)
	succeeded = true
}

// reapSessionMaps removes expired egress sessions and their ingress
// counterparts. count is the number of entries visited.
func reapSessionMaps(egressSessions, ingressSessions *ebpf.Map, now uint64) (int, error) {
	var r sessionReaper
	return r.reapMaps(ebpfSessionMap{egressSessions}, ebpfSessionMap{ingressSessions}, now)
}

func (r *sessionReaper) reapMaps(egressSessions, ingressSessions sessionMap, now uint64) (int, error) {
	if !r.batchLookupUnsupported {
		count, err := r.reapMapsBatch(egressSessions, ingressSessions, now)
		if !errors.Is(err, ebpf.ErrNotSupported) {
			return count, err
		}
		r.batchLookupUnsupported = true
	}
	return r.reapMapsIterate(egressSessions, ingressSessions, now)
}

func (r *sessionReaper) reapMapsBatch(egressSessions, ingressSessions sessionMap, now uint64) (int, error) {
	r.ensureBatchBuffers()
	snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass := r.newUsageMaps()

	var (
		cursor ebpf.MapBatchCursor
		count  int
	)
	for {
		n, err := egressSessions.BatchLookup(&cursor, r.batchKeys, r.batchValues, nil)
		if err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return count, err
		}
		for i := range n {
			key := &r.batchKeys[i]
			val := &r.batchValues[i]
			if !sessionExpired(now, key, val) {
				r.recordUsage(snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass, val)
				continue
			}
			r.expiredEgress = append(r.expiredEgress, *key)
			r.expiredIngress = append(r.expiredIngress, ingressKeyForSession(key, val))
			r.expiredValues = append(r.expiredValues, *val)
			if len(r.expiredEgress) == sessionReapBatchSize {
				r.flushExpiredBatch(egressSessions, ingressSessions, now, snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass)
			}
		}
		count += n
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			break
		}
	}

	if len(r.expiredEgress) > 0 {
		r.flushExpiredBatch(egressSessions, ingressSessions, now, snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass)
	}
	r.finishUsageSnapshot(snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass)
	return count, nil
}

// reapMapsIterate is the fallback path for kernels without BPF batch support.
//
// An expired key is deleted on the following step, after Iterate has moved
// the cursor past it. Deleting the key Iterate will use next restarts a hash
// map from the first bucket. The last key is deleted after the walk finishes.
func (r *sessionReaper) reapMapsIterate(egressSessions, ingressSessions sessionMap, now uint64) (int, error) {
	var (
		key                                                      sessionKey
		value                                                    natSession
		prevKey                                                  sessionKey
		prevVal                                                  natSession
		hasPrev                                                  bool
		count                                                    int
		snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass = r.newUsageMaps()
	)
	iter := egressSessions.IterateSessions()
	for iter.Next(&key, &value) {
		if hasPrev && deleteExpiredSession(egressSessions, ingressSessions, now, &prevKey, &prevVal) {
			r.recordUsage(snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass, &prevVal)
		}
		prevKey = key
		prevVal = value
		hasPrev = true
		count++
	}
	if hasPrev && deleteExpiredSession(egressSessions, ingressSessions, now, &prevKey, &prevVal) {
		r.recordUsage(snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass, &prevVal)
	}
	if err := iter.Err(); err != nil {
		return count, err
	}
	r.finishUsageSnapshot(snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass)
	return count, nil
}

func (r *sessionReaper) flushExpiredBatch(
	egressSessions, ingressSessions sessionMap,
	now uint64,
	snatPortUsageByNodeIP map[uint32]snatPortUsage,
	sessionsBySandboxIPAndPacketClass map[sessionUsageKey]uint64,
) {
	defer func() {
		r.expiredEgress = r.expiredEgress[:0]
		r.expiredIngress = r.expiredIngress[:0]
		r.expiredValues = r.expiredValues[:0]
	}()

	if r.batchDeleteUnsupported {
		r.flushExpiredRangePerEntry(egressSessions, ingressSessions, now, 0, snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass)
		return
	}

	// Delete ingress keys first because ingress keys are derived from egress values.
	ingressProcessed, err := batchDeleteKeys(ingressSessions, r.expiredIngress)
	if errors.Is(err, ebpf.ErrNotSupported) {
		r.batchDeleteUnsupported = true
		r.deleteEgressPerEntry(egressSessions, now, 0, ingressProcessed, snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass)
		r.flushExpiredRangePerEntry(egressSessions, ingressSessions, now, ingressProcessed, snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass)
		return
	}
	if err != nil {
		enqueueEvent(Event{
			Error:   fmt.Errorf("failed to delete ingress session: %w", err),
			Message: "failed to delete sessions",
		})
		r.flushExpiredEgressBatch(egressSessions, now, ingressProcessed, snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass)
		for i := ingressProcessed; i < len(r.expiredEgress); i++ {
			r.recordUsage(snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass, &r.expiredValues[i])
		}
		r.emitNotClosedEvents(now, ingressProcessed, len(r.expiredEgress))
		return
	}

	r.flushExpiredEgressBatch(egressSessions, now, len(r.expiredEgress), snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass)
}

func (r *sessionReaper) flushExpiredEgressBatch(
	egressSessions sessionMap,
	now uint64,
	count int,
	snatPortUsageByNodeIP map[uint32]snatPortUsage,
	sessionsBySandboxIPAndPacketClass map[sessionUsageKey]uint64,
) {
	if count == 0 {
		return
	}
	egressProcessed, err := batchDeleteKeys(egressSessions, r.expiredEgress[:count])
	if errors.Is(err, ebpf.ErrNotSupported) {
		r.batchDeleteUnsupported = true
		r.emitNotClosedEvents(now, 0, egressProcessed)
		r.deleteEgressPerEntry(egressSessions, now, egressProcessed, count, snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass)
		return
	}
	if err != nil {
		enqueueEvent(Event{
			Error:   fmt.Errorf("failed to delete egress session: %w", err),
			Message: "failed to delete sessions",
		})
		for i := egressProcessed; i < count; i++ {
			r.recordUsage(snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass, &r.expiredValues[i])
		}
	}
	r.emitNotClosedEvents(now, 0, count)
}

func (r *sessionReaper) flushExpiredRangePerEntry(
	egressSessions, ingressSessions sessionMap,
	now uint64,
	start int,
	snatPortUsageByNodeIP map[uint32]snatPortUsage,
	sessionsBySandboxIPAndPacketClass map[sessionUsageKey]uint64,
) {
	for i := start; i < len(r.expiredEgress); i++ {
		if deleteExpiredSession(egressSessions, ingressSessions, now, &r.expiredEgress[i], &r.expiredValues[i]) {
			r.recordUsage(snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass, &r.expiredValues[i])
		}
	}
}

func (r *sessionReaper) deleteEgressPerEntry(
	egressSessions sessionMap,
	now uint64,
	start, end int,
	snatPortUsageByNodeIP map[uint32]snatPortUsage,
	sessionsBySandboxIPAndPacketClass map[sessionUsageKey]uint64,
) {
	for i := start; i < end; i++ {
		if err := egressSessions.Delete(&r.expiredEgress[i]); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			enqueueEvent(Event{
				Error:   fmt.Errorf("failed to delete egress session: %w", err),
				Message: "failed to delete sessions",
			})
			r.recordUsage(snatPortUsageByNodeIP, sessionsBySandboxIPAndPacketClass, &r.expiredValues[i])
		}
		if !sessionClosedNormally(&r.expiredEgress[i], &r.expiredValues[i]) {
			enqueueEvent(Event{
				Error:   ErrSessionExpiredNotClosed,
				Message: egressSession(&r.expiredEgress[i], &r.expiredValues[i], now),
			})
		}
	}
}

func (r *sessionReaper) emitNotClosedEvents(now uint64, start, end int) {
	for i := start; i < end; i++ {
		if !sessionClosedNormally(&r.expiredEgress[i], &r.expiredValues[i]) {
			enqueueEvent(Event{
				Error:   ErrSessionExpiredNotClosed,
				Message: egressSession(&r.expiredEgress[i], &r.expiredValues[i], now),
			})
		}
	}
}

// batchDeleteKeys deletes keys using BatchDelete. On BPF hash maps, the kernel
// stops a batch delete at the first missing key and returns ErrKeyNotExist with
// the count deleted so far; this helper skips that key and continues so all
// remaining keys in the batch are deleted. Any other error (including
// ErrNotSupported) is a map/syscall failure, so the loop stops immediately and
// returns the number of keys processed before the failure along with the error.
func batchDeleteKeys(m sessionMap, keys []sessionKey) (int, error) {
	offset := 0
	for offset < len(keys) {
		deleted, err := m.BatchDelete(keys[offset:], nil)
		if deleted < 0 {
			deleted = 0
		}
		if err == nil {
			return len(keys), nil
		}
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			offset += deleted + 1
			continue
		}
		return min(offset+deleted, len(keys)), err
	}
	return len(keys), nil
}

func deleteExpiredSession(egressSessions, ingressSessions sessionMap, now uint64, key *sessionKey, sess *natSession) bool {
	if !sessionExpired(now, key, sess) {
		return true
	}

	sessionPresent := true
	if err := deleteSessions(egressSessions, ingressSessions, key, sess); err != nil {
		enqueueEvent(Event{
			Error:   err,
			Message: "failed to delete sessions",
		})
	} else {
		sessionPresent = false
	}
	if !sessionClosedNormally(key, sess) {
		enqueueEvent(Event{
			Error:   ErrSessionExpiredNotClosed,
			Message: egressSession(key, sess, now),
		})
	}
	return sessionPresent
}
