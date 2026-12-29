package cubevs

import (
	"errors"
	"fmt"
	"log"
	"net"

	"github.com/cilium/ebpf"
)

// L7Target describes one (host-or-CIDR, port, scheme) tuple carried inside
// MVMOptions.L7AllowOut. Host is either a domain (with optional wildcard) or
// an IPv4 / IPv4-CIDR literal. Port == 0 with SchemeNone signals the legacy
// default port set {80/http, 443/https}; when Port > 0, Scheme must be
// L7SchemeHTTP or L7SchemeHTTPS.
type L7Target struct {
	Host   string
	Port   uint16 // 0 = unspecified (default port set)
	Scheme uint8  // one of L7SchemeNone / L7SchemeHTTP / L7SchemeHTTPS
}

// DNSCatchAllPort is one explicit (port, scheme) tuple on a catch-all rule.
// Port is host byte order. Scheme is L7SchemeHTTP or L7SchemeHTTPS.
type DNSCatchAllPort struct {
	Port   uint16
	Scheme uint8
}

// DNSCatchAll is the userspace description of one dns_allow_v2 rule that
// matches every queried name. It is not stored in mvm_meta.
//
// An empty Ports slice means port_count 0: the datapath expands it to
// {80/http, 443/https}. That form is used only when every catch-all rule
// omitted both port and scheme. A non-empty Ports slice is the explicit set,
// the same encoding as a per-host L7 rule. A scheme without a port is stored
// as that scheme's default port (http → 80, https → 443).
type DNSCatchAll struct {
	Ports []DNSCatchAllPort
}

type MVMOptions struct {
	AllowInternetAccess *bool
	AllowOut            *[]string   // CIDR, IP, or domain
	L7AllowOut          *[]L7Target // Host + optional (port, scheme) for L7 policy handling
	DenyOut             *[]string   // CIDR or IP
	DNSCatchAll         *DNSCatchAll
}

type tapMetadataMapOps interface {
	Lookup(key, valueOut interface{}) error
	Delete(key interface{}) error
}

// ListTAPDevices lists all TAP devices that managed by CubeVS.
func ListTAPDevices() ([]TAPDevice, error) {
	m, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		return nil, err
	}
	defer m.Close()

	var taps []TAPDevice
	var key uint32
	var value mvmMetadata
	iter := m.Iterate()
	for iter.Next(&key, &value) {
		taps = append(taps, TAPDevice{
			IP:           uint32ToIP(value.IP),
			ID:           bytesToString(value.UUID[:]),
			Ifindex:      int(key),
			LastActiveNS: value.LastActiveNS,
		})
	}
	err = iter.Err()
	if err != nil {
		return nil, fmt.Errorf("map.Iterate failed: %w, name: %s", err, MapNameIfindexToMVMMetadata)
	}

	return taps, nil
}

// AddTAPDevice adds a new device to CubeVS.
func AddTAPDevice(ifindex uint32, ip net.IP, id string, version uint32, opts MVMOptions) error {
	if err := UpsertTAPDeviceMetadata(ifindex, ip, id, version); err != nil {
		return err
	}
	if err := setDNSTrackRateLimit(ifindex); err != nil {
		_ = DeleteTAPDevice(ifindex, ip)
		return err
	}
	if err := applyNetPolicy(ifindex, opts); err != nil {
		_ = DeleteTAPDevice(ifindex, ip)
		return err
	}
	return nil
}

// setDNSTrackRateLimit installs the sandbox's zeroed DNS query-tracking
// counter. It is installed before any policy so the ceiling is in place for the
// sandbox's very first query — a missing entry means "unlimited" on the BPF
// side, which is the right default for an unregistered ifindex but not for a
// live one.
func setDNSTrackRateLimit(ifindex uint32) error {
	m, err := loadPinnedMap(MapNameDNSTrackRL)
	if err != nil {
		return err
	}
	defer m.Close()

	// All-zero: the first BPF access sees window_end_ns == 0 and opens a fresh
	// window. The Lock field's contents belong to the kernel.
	state := dnsTrackRLState{}
	if err := m.Update(&ifindex, &state, ebpf.UpdateAny); err != nil {
		return fmt.Errorf("map.Update failed: %w, name: %s", err, MapNameDNSTrackRL)
	}
	return nil
}

// deleteDNSTrackRateLimit drops the sandbox's counter on teardown. A destroyed
// TAP's ifindex is not reused, so leaving the entry would leak a slot in
// dns_track_rl until the map hits its max and AddTAPDevice fails. A missing
// key is already gone.
func deleteDNSTrackRateLimit(ifindex uint32) error {
	m, err := loadPinnedMap(MapNameDNSTrackRL)
	if err != nil {
		return err
	}
	defer m.Close()

	if err := m.Delete(&ifindex); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
		return fmt.Errorf("map.Delete failed: %w, name: %s", err, MapNameDNSTrackRL)
	}
	return nil
}

// UpsertTAPDeviceMetadata registers or refreshes TAP metadata without touching
// per-sandbox policy maps. It resets traffic metrics before publishing metadata.
// Recovery paths use this to repair metadata while preserving allow_out_v3,
// deny_out and dns_allow_v2 contents.
func UpsertTAPDeviceMetadata(ifindex uint32, ip net.IP, id string, version uint32) error {
	if len(id) > maxIDLength {
		return ErrTooLong
	}
	if err := EnsureSandboxTrafficMetrics(ip); err != nil {
		log.Printf("cubevs tap: ensure sandbox traffic metrics failed; continuing with best-effort counters: sandbox_id=%s ifindex=%d sandbox_ip=%s err=%v",
			id, ifindex, ip.String(), err)
	}

	mvmIP := ipToUint32(ip)
	// A fresh TAP starts at generation 0, which is also what metadata and
	// sessions written before this field existed carry. Matching them keeps an
	// upgrade from re-checking anything: those flows were admitted under the
	// policy the sandbox still has, so the only thing a forced re-check could
	// find is a DNS-learned allow entry that has since aged out -- and it would
	// drop the flow for it. The first real update bumps the generation and makes
	// them stale, which is when a re-check is actually owed.
	mvmID := mvmMetadata{
		IP:            mvmIP,
		UUID:          stringToByteArray(id),
		Version:       version,
		PolicyVersion: 0,
	}

	// ifindex <-> MVM metadata (IP, ID and tunnels)
	m, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		return err
	}
	defer m.Close()

	var oldMVMID mvmMetadata
	oldMVMIP := uint32(0)
	if err := m.Lookup(&ifindex, &oldMVMID); err == nil {
		oldMVMIP = oldMVMID.IP
		mvmID.DNSPolicyFlags = oldMVMID.DNSPolicyFlags
		mvmID.Reserved = oldMVMID.Reserved
		// Carry the policy generation across metadata rewrites (recovery bumps
		// Version on every restart). Resetting it here would make every live
		// session look stale before recover has attached the new program and
		// converged maps. Recover bumps the generation after that work.
		mvmID.PolicyVersion = oldMVMID.PolicyVersion
	} else if !errors.Is(err, ebpf.ErrKeyNotExist) {
		return fmt.Errorf("map.Lookup failed: %w, name: %s", err, MapNameIfindexToMVMMetadata)
	}

	if now, err := monotonicNowNS(); err == nil {
		mvmID.LastActiveNS = now
	}
	if err := m.Update(&ifindex, &mvmID, ebpf.UpdateAny); err != nil {
		return fmt.Errorf("publish TAP metadata: %w", err)
	}

	// MVM IP <-> ifindex
	m, err = loadPinnedMap(MapNameMVMIPToIfindex)
	if err != nil {
		return err
	}
	defer m.Close()

	if oldMVMIP != 0 && oldMVMIP != mvmIP {
		if err := m.Delete(&oldMVMIP); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return fmt.Errorf("map.Delete failed: %w, name: %s", err, MapNameMVMIPToIfindex)
		}
		oldIP := uint32ToIP(oldMVMIP)
		if err := DeleteSandboxTrafficMetrics(oldIP); err != nil {
			log.Printf("cubevs tap: delete previous sandbox traffic metrics failed; continuing after TAP re-IP: ifindex=%d sandbox_ip=%s err=%v",
				ifindex, oldIP.String(), err)
		}
	}

	err = m.Update(&mvmIP, &ifindex, ebpf.UpdateAny)
	if err != nil {
		return fmt.Errorf("map.Update failed: %w, name: %s", err, MapNameMVMIPToIfindex)
	}

	return nil
}

// BumpMvmVersion increments the sandbox's rollback generation
// (ifindex_to_mvmmeta[ifindex].version) via a read-modify-write of the map
// value, preserving IP/UUID/DNSPolicyFlags/Reserved. A sandbox rollback calls
// this after the guest has been restored and resumed; the dataplane then treats
// a session whose stamped gen differs from the current version as stale and
// resets it. This is a map RMW (not the process-local registration counter) so
// it stays monotonic per ifindex even across a Cubelet restart that reset that
// counter — otherwise a bump could write a value equal to the registration
// version and make the rollback invisible.
func BumpMvmVersion(ifindex uint32) error {
	m, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		return err
	}
	defer m.Close()
	return bumpMvmVersion(m, ifindex)
}

// LookupIfindexByIP resolves a sandbox's TAP ifindex from its IP via the
// mvmip_to_ifindex map. O(1), unlike listing and scanning every TAP device.
func LookupIfindexByIP(ip net.IP) (uint32, error) {
	m, err := loadPinnedMap(MapNameMVMIPToIfindex)
	if err != nil {
		return 0, err
	}
	defer m.Close()

	key := ipToUint32(ip)
	var ifindex uint32
	if err := m.Lookup(&key, &ifindex); err != nil {
		return 0, fmt.Errorf("map.Lookup failed: %w, name: %s", err, MapNameMVMIPToIfindex)
	}
	return ifindex, nil
}

// mvmVersionMapOps is the subset of the metadata map used to bump the version;
// it is an interface so the read-modify-write can be unit-tested against a fake.
type mvmVersionMapOps interface {
	Lookup(key, valueOut interface{}) error
	Update(key, value any, flags ebpf.MapUpdateFlags) error
}

// bumpMvmVersion does the read-modify-write on the metadata map value. It
// preserves the sandbox identity and policy, and resets the idle window.
func bumpMvmVersion(m mvmVersionMapOps, ifindex uint32) error {
	var meta mvmMetadata
	if err := m.Lookup(&ifindex, &meta); err != nil {
		return fmt.Errorf("map.Lookup failed: %w, name: %s", err, MapNameIfindexToMVMMetadata)
	}
	meta.Version++
	if now, err := monotonicNowNS(); err == nil {
		meta.LastActiveNS = now
	}
	return m.Update(&ifindex, &meta, ebpf.UpdateAny)
}

// UpsertTAPDevice registers a TAP device and replaces its desired policy state.
func UpsertTAPDevice(ifindex uint32, ip net.IP, id string, version uint32, opts MVMOptions) error {
	if err := UpsertTAPDeviceMetadata(ifindex, ip, id, version); err != nil {
		return err
	}
	return replaceNetPolicy(ifindex, opts)
}

// DeleteTAPDevice removes all CubeVS state for a TAP device. It is a compatibility
// wrapper for callers that still want the old all-in-one behavior; new runtime
// cleanup paths should compose CleanupTAPDevicePolicy and DeleteTAPDeviceMetadata
// explicitly so policy cleanup and metadata cleanup remain separate steps.
func DeleteTAPDevice(ifindex uint32, ip net.IP) error {
	if err := CleanupTAPDevicePolicy(ifindex); err != nil {
		return err
	}
	if err := deleteDNSTrackRateLimit(ifindex); err != nil {
		return err
	}
	return DeleteTAPDeviceMetadata(ifindex, ip)
}

// DeleteTAPDeviceMetadata removes TAP identity metadata and traffic metrics
// without touching policy maps. Missing keys are treated as already-clean so
// cleanup paths remain idempotent.
func DeleteTAPDeviceMetadata(ifindex uint32, ip net.IP) error {
	mvmIP := ipToUint32(ip)

	// ifindex <-> MVM metadata
	ifindexMap, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		return err
	}
	defer ifindexMap.Close()

	// MVM IP <-> ifindex
	ipMap, err := loadPinnedMap(MapNameMVMIPToIfindex)
	if err != nil {
		return err
	}
	defer ipMap.Close()

	var meta mvmMetadata
	err = ifindexMap.Lookup(&ifindex, &meta)
	if err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
		return fmt.Errorf("lookup TAP %d before removal: %w", ifindex, err)
	}
	if err == nil && meta.IP != mvmIP {
		return nil // The ifindex has already been assigned to a different TAP binding.
	}
	canDeleteIPState, err := deleteTAPDeviceMetadataEntries(ifindexMap, ipMap, ifindex, mvmIP)
	if err != nil {
		return err
	}
	if canDeleteIPState {
		if err := DeleteSandboxTrafficMetrics(ip); err != nil {
			log.Printf("cubevs tap: delete sandbox traffic metrics failed; continuing after TAP metadata deletion: ifindex=%d sandbox_ip=%s err=%v",
				ifindex, ip.String(), err)
		}
	}
	return nil
}

// deleteTAPDeviceMetadataEntries returns whether no different ifindex owns
// mvmIP, allowing the caller to remove state keyed only by that IP.
func deleteTAPDeviceMetadataEntries(ifindexMap, ipMap tapMetadataMapOps, ifindex, mvmIP uint32) (bool, error) {
	var mappedIfindex uint32
	mappingFound := true
	if err := ipMap.Lookup(&mvmIP, &mappedIfindex); err != nil {
		if !errors.Is(err, ebpf.ErrKeyNotExist) {
			return false, fmt.Errorf("map.Lookup failed before delete: %w, name: %s", err, MapNameMVMIPToIfindex)
		}
		mappingFound = false
	}
	canDeleteIPState := !mappingFound || mappedIfindex == ifindex

	if err := ifindexMap.Delete(&ifindex); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
		return false, fmt.Errorf("map.Delete failed: %w, name: %s", err, MapNameIfindexToMVMMetadata)
	}
	if mappingFound && mappedIfindex == ifindex {
		if err := ipMap.Delete(&mvmIP); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return false, fmt.Errorf("map.Delete failed: %w, name: %s", err, MapNameMVMIPToIfindex)
		}
	}

	return canDeleteIPState, nil
}

// GetTAPDevice returns a TAP device associated with the specific ifindex.
func GetTAPDevice(ifindex uint32) (*TAPDevice, error) {
	m, err := loadPinnedMap(MapNameIfindexToMVMMetadata)
	if err != nil {
		return nil, err
	}
	defer m.Close()

	var mvmMeta mvmMetadata
	err = m.Lookup(&ifindex, &mvmMeta)
	if err != nil {
		return nil, fmt.Errorf("map.Lookup failed: %w, name: %s", err, MapNameIfindexToMVMMetadata)
	}

	return &TAPDevice{
		IP:           uint32ToIP(mvmMeta.IP),
		ID:           bytesToString(mvmMeta.UUID[:]),
		Ifindex:      int(ifindex),
		LastActiveNS: mvmMeta.LastActiveNS,
	}, nil
}
