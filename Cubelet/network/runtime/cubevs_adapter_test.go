package runtime

import (
	"fmt"
	"net"
	"sync"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/tencentcloud/CubeSandbox/CubeNet/cubevs"
)

type fakeCubeVSAdapter struct {
	addTAPDeviceCalls      []uint32
	upsertTAPDeviceCalls   []uint32
	addPortMappings        []PortMapping
	deletePortMappings     []PortMapping
	cleanupPolicyCalls     []uint32
	defaultDenyPolicyCalls []uint32
	defaultDenyPolicyErr   error
	defaultDenyInstalled   map[uint32]bool
	ensuredMetricsIPs      []string
	listPortMappings       map[uint16]cubevs.MVMPort
	getTAPDeviceByIndex    map[uint32]*cubevs.TAPDevice
	deletedTAPDevices      map[uint32]struct{}
	cleanupPolicyErr       error
	deleteMetadataErr      error
	ensureMetricsErr       error
	deletePortMappingErr   error
	updatedPolicies        []updatedPolicy
	installedPolicies      []cubevs.MVMOptions
	updateTAPPolicyErr     error
	convergedAndBumped     []uint32
	convergeAndBumpErr     error
	recorder               *createOrderRecorder
	attachFilterMu         sync.Mutex
	attachFilterCalls      []uint32
	attachFilterErr        error
	attachFilterEntered    chan struct{}
	attachFilterRelease    chan struct{}
	attachInFlight         int
	attachMaxInFlight      int
	syncGlobalPolicyErr    error
	syncedGlobalPolicies   []cubevs.GlobalEgressPolicyOptions
	legacyDenyUnpins       int
	globalPolicySynced     chan struct{}
	syncDNSLearnErr        error
	syncedDNSLearnChecks   []bool
	dnsLearnSynced         chan struct{}
}

// updatedPolicy records one UpdateTAPPolicy call so tests can assert both that
// the policy update reached CubeVS and what it carried.
type updatedPolicy struct {
	ifindex uint32
	opts    cubevs.MVMOptions
}

func (f *fakeCubeVSAdapter) AddTAPDevice(_ uint32, _ net.IP, _ string, _ uint32, opts cubevs.MVMOptions) error {
	f.installedPolicies = append(f.installedPolicies, opts)
	if f.recorder != nil {
		f.recorder.record("cubevs_tap")
	}
	return nil
}

func (f *fakeCubeVSAdapter) UpsertTAPDevice(ifindex uint32, _ net.IP, _ string, _ uint32, opts cubevs.MVMOptions) error {
	f.installedPolicies = append(f.installedPolicies, opts)
	f.upsertTAPDeviceCalls = append(f.upsertTAPDeviceCalls, ifindex)
	return nil
}

func (f *fakeCubeVSAdapter) UpsertTAPDeviceMetadata(_ uint32, _ net.IP, _ string, _ uint32) error {
	return nil
}

func (f *fakeCubeVSAdapter) UpdateTAPPolicy(ifindex uint32, opts cubevs.MVMOptions) error {
	f.updatedPolicies = append(f.updatedPolicies, updatedPolicy{ifindex: ifindex, opts: opts})
	return f.updateTAPPolicyErr
}

func (f *fakeCubeVSAdapter) ConvergeAndBumpPolicy(ifindex uint32) error {
	f.convergedAndBumped = append(f.convergedAndBumped, ifindex)
	return f.convergeAndBumpErr
}

func (f *fakeCubeVSAdapter) GetTAPDevice(ifindex uint32) (*cubevs.TAPDevice, error) {
	if _, deleted := f.deletedTAPDevices[ifindex]; deleted {
		return nil, ebpf.ErrKeyNotExist
	}
	if f.getTAPDeviceByIndex == nil {
		return nil, ebpf.ErrKeyNotExist
	}
	if dev := f.getTAPDeviceByIndex[ifindex]; dev != nil {
		return dev, nil
	}
	return nil, ebpf.ErrKeyNotExist
}

func (f *fakeCubeVSAdapter) CleanupTAPPolicy(ifindex uint32) error {
	if f.recorder != nil {
		f.recorder.record("cubevs_policy_cleaned")
	}
	delete(f.defaultDenyInstalled, ifindex)
	f.cleanupPolicyCalls = append(f.cleanupPolicyCalls, ifindex)
	return f.cleanupPolicyErr
}

func (f *fakeCubeVSAdapter) DeleteTAPDeviceMetadata(ifindex uint32, _ net.IP) error {
	if f.recorder != nil {
		f.recorder.record("cubevs_tap_metadata_deleted")
	}
	if f.deleteMetadataErr != nil {
		return f.deleteMetadataErr
	}
	if f.deletedTAPDevices == nil {
		f.deletedTAPDevices = make(map[uint32]struct{})
	}
	f.deletedTAPDevices[ifindex] = struct{}{}
	if f.recorder != nil {
		f.recorder.record("cubevs_metrics_deleted")
	}
	return nil
}

func (f *fakeCubeVSAdapter) EnsureSandboxTrafficMetrics(ip net.IP) error {
	f.ensuredMetricsIPs = append(f.ensuredMetricsIPs, ip.String())
	return f.ensureMetricsErr
}

func (f *fakeCubeVSAdapter) EnsureTAPActivity(ifindex uint32) error {
	return nil
}

func (f *fakeCubeVSAdapter) AttachFilter(ifindex uint32) error {
	if f.attachFilterEntered != nil || f.attachFilterRelease != nil {
		f.attachFilterMu.Lock()
		f.attachInFlight++
		if f.attachInFlight > f.attachMaxInFlight {
			f.attachMaxInFlight = f.attachInFlight
		}
		f.attachFilterMu.Unlock()
		if f.attachFilterEntered != nil {
			f.attachFilterEntered <- struct{}{}
		}
		if f.attachFilterRelease != nil {
			<-f.attachFilterRelease
		}
		f.attachFilterMu.Lock()
		f.attachInFlight--
		f.attachFilterMu.Unlock()
	}
	f.attachFilterMu.Lock()
	defer f.attachFilterMu.Unlock()
	f.attachFilterCalls = append(f.attachFilterCalls, ifindex)
	return f.attachFilterErr
}

func (f *fakeCubeVSAdapter) attachFilterCount() int {
	if f == nil {
		return 0
	}
	f.attachFilterMu.Lock()
	defer f.attachFilterMu.Unlock()
	return len(f.attachFilterCalls)
}

func (f *fakeCubeVSAdapter) attachFilterMaxInFlight() int {
	if f == nil {
		return 0
	}
	f.attachFilterMu.Lock()
	defer f.attachFilterMu.Unlock()
	return f.attachMaxInFlight
}

func (f *fakeCubeVSAdapter) InstallTAPDefaultDenyPolicy(ifindex uint32) error {
	if f.recorder != nil {
		f.recorder.record("cubevs_default_deny")
	}
	if f.defaultDenyPolicyErr == nil {
		if f.defaultDenyInstalled == nil {
			f.defaultDenyInstalled = make(map[uint32]bool)
		}
		f.defaultDenyInstalled[ifindex] = true
	}
	f.defaultDenyPolicyCalls = append(f.defaultDenyPolicyCalls, ifindex)
	return f.defaultDenyPolicyErr
}

func (f *fakeCubeVSAdapter) GCStaleNetPolicyMaps(_ map[uint32]struct{}, _ func(uint32) bool, _ func(uint32)) (int, error) {
	return 0, nil
}

func (f *fakeCubeVSAdapter) AddPortMapping(ifindex uint32, containerPort, hostPort uint16) error {
	if f.recorder != nil {
		f.recorder.record("cubevs_port_mapping")
	}
	f.addPortMappings = append(f.addPortMappings, PortMapping{
		HostPort:      int32(hostPort),
		ContainerPort: int32(containerPort),
	})
	if f.listPortMappings == nil {
		f.listPortMappings = make(map[uint16]cubevs.MVMPort)
	}
	if existing, ok := f.listPortMappings[hostPort]; ok &&
		(existing.Ifindex != ifindex || existing.ListenPort != containerPort) {
		return fmt.Errorf("host port %d belongs to another tuple", hostPort)
	}
	f.listPortMappings[hostPort] = cubevs.MVMPort{Ifindex: ifindex, ListenPort: containerPort}
	return nil
}

func (f *fakeCubeVSAdapter) DelPortMapping(ifindex uint32, containerPort, hostPort uint16) error {
	if f.recorder != nil {
		f.recorder.record("cubevs_port_mapping_deleted")
	}
	if f.deletePortMappingErr != nil {
		return f.deletePortMappingErr
	}
	if f.listPortMappings != nil {
		current, ok := f.listPortMappings[hostPort]
		if !ok || current.Ifindex != ifindex || current.ListenPort != containerPort {
			return nil
		}
		f.deletePortMappings = append(f.deletePortMappings, PortMapping{
			HostPort:      int32(hostPort),
			ContainerPort: int32(containerPort),
		})
		delete(f.listPortMappings, hostPort)
		return nil
	}
	f.deletePortMappings = append(f.deletePortMappings, PortMapping{
		HostPort:      int32(hostPort),
		ContainerPort: int32(containerPort),
	})
	return nil
}

func (f *fakeCubeVSAdapter) DeletePortMappingsByIfindex(ifindex uint32) error {
	if f.deletePortMappingErr != nil {
		return f.deletePortMappingErr
	}
	for hostPort, mapping := range f.listPortMappings {
		if mapping.Ifindex != ifindex {
			continue
		}
		f.deletePortMappings = append(f.deletePortMappings, PortMapping{
			HostPort:      int32(hostPort),
			ContainerPort: int32(mapping.ListenPort),
		})
		delete(f.listPortMappings, hostPort)
	}
	return nil
}

func (f *fakeCubeVSAdapter) SyncGlobalEgressPolicy(opts cubevs.GlobalEgressPolicyOptions) error {
	f.syncedGlobalPolicies = append(f.syncedGlobalPolicies, cubevs.GlobalEgressPolicyOptions{
		DenyOut: append([]string(nil), opts.DenyOut...),
		SkipOut: append([]string(nil), opts.SkipOut...),
	})
	select {
	case f.globalPolicySynced <- struct{}{}:
	default:
	}
	return f.syncGlobalPolicyErr
}

func (f *fakeCubeVSAdapter) UnpinLegacyGlobalDenyOut() error {
	f.legacyDenyUnpins++
	return nil
}

func (f *fakeCubeVSAdapter) SyncDNSLearnServerIPCheck(enabled bool) error {
	f.syncedDNSLearnChecks = append(f.syncedDNSLearnChecks, enabled)
	select {
	case f.dnsLearnSynced <- struct{}{}:
	default:
	}
	return f.syncDNSLearnErr
}

func TestApplyAndClearPortMappingsUseCubeVSAdapter(t *testing.T) {
	ports, err := newPortBinder()
	if err != nil {
		t.Fatal(err)
	}
	adapter := &fakeCubeVSAdapter{}
	controller := &NetworkController{ports: ports, cubevsAdapter: adapter}
	tap := &tapDevice{
		Index:        7,
		Name:         "z10.0.0.2",
		PortMappings: []PortMapping{{HostPort: 20001, ContainerPort: 8080}},
	}

	if _, err := controller.reservePortMappings("sandbox1", tap, tap.PortMappings); err != nil {
		t.Fatal(err)
	}
	if err := controller.applyPortMappings("sandbox1", tap); err != nil {
		t.Fatal(err)
	}
	if len(adapter.addPortMappings) != 1 || adapter.addPortMappings[0].HostPort != 20001 {
		t.Fatalf("addPortMappings = %#v", adapter.addPortMappings)
	}

	if err := controller.cleanupPortMappings("sandbox1", tap); err != nil {
		t.Fatal(err)
	}
	if len(adapter.deletePortMappings) != 1 || adapter.deletePortMappings[0].HostPort != 20001 {
		t.Fatalf("deletePortMappings = %#v", adapter.deletePortMappings)
	}
}

func TestReadSandboxActivityUsesSingleTAPMetadataLookup(t *testing.T) {
	store, err := newStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ip := net.ParseIP("10.0.0.5")
	if err := store.WriteTmp(&persistedState{SandboxID: "sb-act", TapName: "tap0", TapIfIndex: 7, SandboxIP: ip.String()}); err != nil {
		t.Fatal(err)
	}
	if err := store.CommitCreating("sb-act"); err != nil {
		t.Fatal(err)
	}
	if err := store.CommitSuccess("sb-act"); err != nil {
		t.Fatal(err)
	}
	entry, err := NewTapPoolEntry("tap0", 7, ip, "sb-act", TapPoolActive)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := NewTapPool(entry)
	if err != nil {
		t.Fatal(err)
	}
	adapter := &fakeCubeVSAdapter{
		getTAPDeviceByIndex: map[uint32]*cubevs.TAPDevice{
			7: {ID: "sb-act", IP: ip, Ifindex: 7, LastActiveNS: 123456789},
		},
	}
	ctrl := &NetworkController{
		locks:         NewSandboxLocks(),
		states:        map[string]*managedState{"sb-act": {tap: &tapDevice{Index: 7, Name: "tap0", IP: ip}}},
		tapPool:       pool,
		store:         store,
		cubevsAdapter: adapter,
	}

	idx, last, err := ctrl.ReadSandboxActivity("sb-act")
	if err != nil || idx != 7 || last != 123456789 {
		t.Fatalf("ReadSandboxActivity = (%d, %d, %v), want (7, 123456789, nil)", idx, last, err)
	}

	adapter.getTAPDeviceByIndex[7].LastActiveNS = 0
	if _, _, err := ctrl.ReadSandboxActivity("sb-act"); err != ebpf.ErrKeyNotExist {
		t.Fatalf("zero LastActiveNS err = %v, want %v", err, ebpf.ErrKeyNotExist)
	}

	adapter.getTAPDeviceByIndex[7].LastActiveNS = 999
	adapter.getTAPDeviceByIndex[7].ID = "other-sb"
	if _, _, err := ctrl.ReadSandboxActivity("sb-act"); err != ErrNetworkNotActive {
		t.Fatalf("owner mismatch err = %v, want %v", err, ErrNetworkNotActive)
	}
}
