package resourcemetrics

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSandboxResourceCacheProjectsIndependentScopes(t *testing.T) {
	guest := &GuestWorkloadSampler{
		config: GuestWorkloadSamplerConfig{StaleAfter: time.Minute},
		latest: map[string]GuestWorkloadLatest{
			"sandbox/sandbox": {
				Workload:            WorkloadRef{SandboxID: "sandbox", ContainerID: "sandbox"},
				CollectedAt:         time.Unix(10, 0),
				Availability:        GuestWorkloadAvailable,
				CumulativeAvailable: true,
				MemoryCurrentBytes:  11,
			},
		},
	}
	host := &HostSandboxSampler{
		config: HostSandboxSamplerConfig{StaleAfter: time.Minute},
		latest: map[string]HostSandboxLatest{
			"sandbox": {
				SandboxID:    "sandbox",
				CollectedAt:  time.Unix(20, 0),
				Availability: HostSandboxAvailable,
				Snapshot:     &HostSandboxSnapshot{SandboxID: "sandbox", CPUUsageTotalNS: 22},
			},
		},
	}
	cache, err := NewSandboxResourceCache(guest, host)
	require.NoError(t, err)

	guestView, ok, err := cache.Latest("sandbox", ResourceScopeGuestWorkload, time.Unix(21, 0))
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, guestView.GuestWorkload)
	require.Nil(t, guestView.HostSandbox)
	require.Equal(t, time.Unix(10, 0), guestView.GuestWorkload.CollectedAt)

	hostView, ok, err := cache.Latest("sandbox", ResourceScopeHostSandbox, time.Unix(21, 0))
	require.NoError(t, err)
	require.True(t, ok)
	require.Nil(t, hostView.GuestWorkload)
	require.NotNil(t, hostView.HostSandbox)
	require.Equal(t, time.Unix(20, 0), hostView.HostSandbox.CollectedAt)

	all, ok, err := cache.Latest("sandbox", ResourceScopeAll, time.Unix(21, 0))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, time.Unix(21, 0), all.QueriedAt)
	require.Equal(t, time.Unix(10, 0), all.GuestWorkload.CollectedAt)
	require.Equal(t, time.Unix(20, 0), all.HostSandbox.CollectedAt)
}

func TestSandboxResourceCacheDoesNotSuppressHealthyScope(t *testing.T) {
	guest := &GuestWorkloadSampler{
		config: GuestWorkloadSamplerConfig{StaleAfter: time.Minute},
		latest: map[string]GuestWorkloadLatest{
			"sandbox/sandbox": {
				Workload:     WorkloadRef{SandboxID: "sandbox", ContainerID: "sandbox"},
				Availability: GuestWorkloadUnavailable,
				LastError:    "guest unavailable",
			},
		},
	}
	host := &HostSandboxSampler{
		config: HostSandboxSamplerConfig{StaleAfter: time.Minute},
		latest: map[string]HostSandboxLatest{
			"sandbox": {
				SandboxID:    "sandbox",
				CollectedAt:  time.Unix(30, 0),
				Availability: HostSandboxAvailable,
				Snapshot:     &HostSandboxSnapshot{SandboxID: "sandbox", MemoryCurrentBytes: 44},
			},
		},
	}

	cache, err := NewSandboxResourceCache(guest, host)
	require.NoError(t, err)
	all, ok, err := cache.Latest("sandbox", "", time.Unix(31, 0))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, GuestWorkloadUnavailable, all.GuestWorkload.Availability)
	require.Equal(t, HostSandboxAvailable, all.HostSandbox.Availability)
	require.Equal(t, uint64(44), all.HostSandbox.Snapshot.MemoryCurrentBytes)
}

func TestSandboxResourceCacheRejectsUnknownScope(t *testing.T) {
	cache, err := NewSandboxResourceCache(&GuestWorkloadSampler{config: GuestWorkloadSamplerConfig{StaleAfter: time.Minute}, latest: map[string]GuestWorkloadLatest{}}, &HostSandboxSampler{config: HostSandboxSamplerConfig{StaleAfter: time.Minute}, latest: map[string]HostSandboxLatest{}})
	require.NoError(t, err)
	_, _, err = cache.Latest("sandbox", ResourceScope("unexpected"), time.Now())
	require.Error(t, err)
}

func TestSandboxResourceCacheAppliesConfiguredExportScopes(t *testing.T) {
	guest := &GuestWorkloadSampler{
		config: GuestWorkloadSamplerConfig{StaleAfter: time.Minute},
		latest: map[string]GuestWorkloadLatest{
			"sandbox/sandbox": {Workload: WorkloadRef{SandboxID: "sandbox", ContainerID: "sandbox"}, Availability: GuestWorkloadAvailable},
		},
	}
	host := &HostSandboxSampler{
		config: HostSandboxSamplerConfig{StaleAfter: time.Minute},
		latest: map[string]HostSandboxLatest{
			"sandbox": {SandboxID: "sandbox", Availability: HostSandboxAvailable},
		},
	}
	cache, err := NewSandboxResourceCache(guest, host, ResourceScopeGuestWorkload)
	require.NoError(t, err)

	all, ok, err := cache.Latest("sandbox", ResourceScopeAll, time.Now())
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, all.GuestWorkload)
	require.Nil(t, all.HostSandbox)

	_, _, err = cache.Latest("sandbox", ResourceScopeHostSandbox, time.Now())
	require.Error(t, err)
}

func TestSandboxResourceCacheRejectsInvalidConfiguredExportScopes(t *testing.T) {
	_, err := NewSandboxResourceCache(nil, nil, ResourceScopeAll, ResourceScopeGuestWorkload)
	require.Error(t, err)
	_, err = NewSandboxResourceCache(nil, nil, ResourceScope("unexpected"))
	require.Error(t, err)
	_, err = NewSandboxResourceCache(nil, nil, ResourceScope(""))
	require.Error(t, err)
}

func TestSandboxResourceCacheListLatest(t *testing.T) {
	now := time.Unix(120, 0)
	guest := &GuestWorkloadSampler{latest: make(map[string]GuestWorkloadLatest)}
	for _, id := range []string{"shared", "guest"} {
		ref := WorkloadRef{SandboxID: id, ContainerID: id}
		guest.latest[guestWorkloadKey(ref)] = GuestWorkloadLatest{Workload: ref}
	}
	host := &HostSandboxSampler{latest: map[string]HostSandboxLatest{
		"host":   {SandboxID: "host"},
		"shared": {SandboxID: "shared"},
	}}
	cache, err := NewSandboxResourceCache(guest, host)
	require.NoError(t, err)

	// The union is sorted, and a sandbox reported by both samplers appears once.
	got, err := cache.ListLatest(ResourceScopeAll, now)
	require.NoError(t, err)
	require.Len(t, got, 3)
	for i, id := range []string{"guest", "host", "shared"} {
		want, ok, err := cache.Latest(id, ResourceScopeAll, now)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, want, got[i])
	}
}

func BenchmarkSandboxResourceCacheListLatest(b *testing.B) {
	for _, scope := range []ResourceScope{ResourceScopeHostSandbox, ResourceScopeAll} {
		b.Run(string(scope), func(b *testing.B) {
			cache := makeSyntheticResourceCache(b, 1000, scope)
			now := time.Unix(120, 0)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := cache.ListLatest(scope, now); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
