// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCubestorFindDeviceDiscoversCurrentAttachment(t *testing.T) {
	s, calls := newFakeCubestorStore(t)
	current := "/dev/ublkb0"
	s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		if cubestorTestArgs(args)[0] == "devices" {
			if current == "" {
				return nil, nil
			}
			return []byte(filepath.Base(current) + " size 8192 plugin cubestor name base\n"), nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}
	s.rememberDevice("base", "/dev/ublkb0")
	if d, e := s.findDevice(context.Background(), "base"); e != nil || d != "/dev/ublkb0" {
		t.Fatalf("%s %v", d, e)
	}
	// Daemon restart or slot reuse reassigns or drops the attachment; findDevice
	// always consults `cubestorcli devices` rather than trusting a stale slot.
	current = "/dev/ublkb9"
	if d, e := s.findDevice(context.Background(), "base"); e != nil || d != "/dev/ublkb9" {
		t.Fatalf("reassigned device = (%q, %v), want (/dev/ublkb9, nil)", d, e)
	}
	current = ""
	if d, e := s.findDevice(context.Background(), "base"); e != nil || d != "" {
		t.Fatalf("detached device = (%q, %v), want (\"\", nil)", d, e)
	}
	if s.ownsDevice("base") {
		t.Fatal("missing device must clear ownership")
	}
}

func TestCubestorTemplateClonesOverlapAndFencePublisher(t *testing.T) {
	for _, suffix := range []string{"memory", "rootfs"} {
		t.Run(suffix, func(t *testing.T) {
			testCubestorTemplateClonesOverlapAndFencePublisher(t, "tpl-tpl-concurrent-"+suffix)
		})
	}
}

func testCubestorTemplateClonesOverlapAndFencePublisher(t *testing.T, src string) {
	s, _ := newFakeCubestorStore(t)
	if err := os.WriteFile(filepath.Join(s.localDir, src), []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	s.run = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		args = cubestorTestArgs(args)
		switch args[0] {
		case "devices":
			return nil, nil
		case "clone":
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			src, dst := args[len(args)-2], args[len(args)-1]
			for _, dir := range []string{s.localDir, s.sharedDir} {
				raw, err := os.ReadFile(filepath.Join(dir, src))
				if err != nil {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, dst), raw, 0o600); err != nil {
					return nil, err
				}
			}
			return []byte("cloned a -> b\n"), nil
		case "info":
			return cubestorInfoResponse(args, 8192), nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func(i int) {
			_, e := s.clone(context.Background(), src, fmt.Sprintf("clone-%d", i), cowKindSnapshot)
			errs <- e
		}(i)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("same-template clones serialized")
		}
	}
	locked := make(chan struct{})
	go func() { unlock := s.nameLocks.lock(src); close(locked); unlock() }()
	select {
	case <-locked:
		t.Fatal("publisher acquired source while clones read it")
	case <-time.After(20 * time.Millisecond):
	}
	once.Do(func() { close(release) })
	for i := 0; i < 2; i++ {
		if e := <-errs; e != nil {
			t.Fatal(e)
		}
	}
	select {
	case <-locked:
	case <-time.After(time.Second):
		t.Fatal("writer never resumed")
	}
}

func TestCubestorResolveAttachedSourceDuringClone(t *testing.T) {
	s, _ := newFakeCubestorStore(t)
	src := "tpl-tpl-concurrent-memory"
	if _, err := s.ResolveDevPath(context.Background(), src, cowKindSnapshot); err != nil {
		t.Fatal(err)
	}
	base := s.run
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	s.run = func(ctx context.Context, path string, args ...string) ([]byte, error) {
		if stripped := cubestorTestArgs(args); len(stripped) > 0 && stripped[0] == "clone" {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			src, dst := stripped[len(stripped)-2], stripped[len(stripped)-1]
			for _, dir := range []string{s.localDir, s.sharedDir} {
				raw, err := os.ReadFile(filepath.Join(dir, src))
				if err != nil {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, dst), raw, 0o600); err != nil {
					return nil, err
				}
			}
			return []byte("cloned a -> b\n"), nil
		}
		return base(ctx, path, args...)
	}
	cloned := make(chan error, 1)
	go func() {
		_, err := s.clone(context.Background(), src, "clone-destination", cowKindSnapshot)
		cloned <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("clone did not start")
	}
	resolved := make(chan error, 1)
	go func() {
		_, err := s.ResolveDevPath(context.Background(), src, cowKindSnapshot)
		resolved <- err
	}()
	select {
	case err := <-resolved:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("resolving an attached source waited for clone")
	}
	once.Do(func() { close(release) })
	if err := <-cloned; err != nil {
		t.Fatal(err)
	}
}

func TestCubestorDiscoverySharesOverlappingCalls(t *testing.T) {
	s, _ := newFakeCubestorStore(t)
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	s.run = func(context.Context, string, ...string) ([]byte, error) {
		calls.Add(1)
		close(entered)
		<-release
		return nil, errors.New("discovery failed")
	}
	done := make(chan error, 2)
	go func() { _, e := s.findDevice(context.Background(), "a"); done <- e }()
	<-entered
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _, e := s.findDevice(ctx, "b"); done <- e }()
	// A canceled waiter must be able to leave without canceling the discovery
	// used by the first request.
	cancel()
	if e := <-done; !errors.Is(e, context.Canceled) {
		t.Fatalf("waiter: %v", e)
	}
	close(release)
	if e := <-done; e == nil {
		t.Fatal("lost discovery error")
	}
	if calls.Load() != 1 {
		t.Fatalf("discovery calls=%d", calls.Load())
	}
}

// A slow upload must not serialize restoration, while deletion remains fenced.
func TestCubestorRestoreDuringPublication(t *testing.T) {
	s, calls := newFakeCubestorStore(t)
	name := "tpl-snap-online-memory"
	for _, dir := range []string{s.localDir, s.sharedDir} {
		if err := os.WriteFile(filepath.Join(dir, name), cubestorTestImageData(8192), 0600); err != nil {
			t.Fatal(err)
		}
	}
	base := s.run
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	s.run = func(ctx context.Context, path string, args ...string) ([]byte, error) {
		args = cubestorTestArgs(args)
		if len(args) >= 1 && args[0] == "sync" {
			close(started)
			<-release
			return nil, nil
		}
		return base(ctx, path, args...)
	}
	published := make(chan error, 1)
	go func() { published <- s.publishVolume(context.Background(), name) }()
	<-started
	restored := make(chan error, 1)
	go func() {
		_, err := s.ResolveSnapshotMemory(context.Background(), name, cowKindSnapshot)
		restored <- err
	}()
	select {
	case err := <-restored:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("restore waited for upload")
	}
	once.Do(func() { close(release) })
	if err := <-published; err != nil {
		t.Fatal(err)
	}
	for _, call := range *calls {
		if strings.HasPrefix(call, "detach") || strings.HasPrefix(call, "clone") {
			t.Fatalf("restore changed shared snapshot: %s", call)
		}
	}
}

// Reusing an already-attached snapshot memory export must stay off the shared
// JuiceFS path (`overlay prepare` and `os.Stat` on sharedDir) and must not
// serialize behind restoreLocks.
func TestCubestorRestoreAttachedMemorySkipsPrepareAndLock(t *testing.T) {
	s, calls := newFakeCubestorStore(t)
	s.listenEndpoint = "127.0.0.1:10810"
	name := "tpl-snap-attached-memory"
	cubestorTestImages(t, name, 8192, s.localDir, s.sharedDir)
	s.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		if dev != "/dev/ublkb2" {
			return cubestorDeviceIdentity{}, os.ErrNotExist
		}
		return cubestorDeviceIdentity{
			Major:     259,
			Minor:     2,
			SysfsIno:  77702,
			Gen:       888002,
			Frontend:  "ublk",
			Name:      name,
			Instance:  "127.0.0.1:10810",
			SizeBytes: 8192,
		}, nil
	}
	s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		return nil, fmt.Errorf("unexpected subprocess on verified binding fast path: %v", args)
	}
	s.rememberDevice(name, "/dev/ublkb2")

	// Remove the shared file after ownership is established to prove neither
	// ResolveSnapshotMemory nor ResolveDevPath stats sharedDir on the fast path
	// (which would block in JuiceFS FUSE_GETATTR during background overlay sync).
	if err := os.Remove(filepath.Join(s.sharedDir, name)); err != nil {
		t.Fatal(err)
	}

	// Hold restoreLocks to prove the owned-attachment fast path does not block
	// on it (and never runs overlay prepare against the shared JuiceFS file).
	releaseRestoreLock := s.restoreLocks.lock(name)
	defer releaseRestoreLock()

	done := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		dev, err := s.ResolveSnapshotMemory(context.Background(), name, cowKindSnapshot)
		if err != nil {
			errCh <- err
			return
		}
		done <- dev
	}()

	select {
	case err := <-errCh:
		t.Fatalf("ResolveSnapshotMemory error: %v", err)
	case dev := <-done:
		if dev != "/dev/ublkb2" {
			t.Fatalf("device = %q, want /dev/ublkb2", dev)
		}
	case <-time.After(time.Second):
		t.Fatal("ResolveSnapshotMemory blocked on restoreLocks for already-attached memory")
	}

	if dev, err := s.ResolveDevPath(context.Background(), name, cowKindSnapshot); err != nil || dev != "/dev/ublkb2" {
		t.Fatalf("ResolveDevPath on owned device = (%q, %v), want (/dev/ublkb2, nil)", dev, err)
	}

	if len(*calls) != 0 {
		t.Fatalf("expected zero subprocesses when reusing attached memory with verified binding, got: %v", *calls)
	}
}

// A package published on another node has no local overlay here. `cubestorcli
// attach` materializes the local overlay itself before connecting, so restore
// attaches directly without a redundant `prepare` or `seal`.
func TestCubestorRestoreAttachesWithoutRedundantPrepare(t *testing.T) {
	s, calls := newFakeCubestorStore(t)
	name := "tpl-snap-peer-memory"
	base := s.run
	attached := false
	s.run = func(ctx context.Context, path string, args ...string) ([]byte, error) {
		args = cubestorTestArgs(args)
		if len(args) >= 1 && args[0] == "attach" {
			attached = true
		}
		if len(args) >= 1 && args[0] == "devices" && !attached {
			return nil, nil
		}
		return base(ctx, path, args...)
	}
	if _, err := s.ResolveSnapshotMemory(context.Background(), name, cowKindSnapshot); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(*calls, "\n")
	if strings.Contains(joined, "seal") {
		t.Fatalf("seal must not be part of the flow: %s", joined)
	}
	if strings.Contains(joined, "prepare") {
		t.Fatalf("restore must not spawn redundant prepare before attach: %s", joined)
	}
	if strings.Count(joined, "attach --name "+name) != 1 {
		t.Fatalf("restore must attach exactly once: %s", joined)
	}
}

func TestCubestorDevicePathValidation(t *testing.T) {
	validPaths := []string{
		"/dev/nbd0",
		"/dev/nvme2n1",
		"/dev/ublkb0",
		"/dev/mapper/cubestor-vol1",
		"/dev/cubestor/sb-1-rootfs",
		"/dev/futureblk99",
	}
	for _, p := range validPaths {
		got, ok := parseCubestorDevicePath(p)
		if !ok || got != p {
			t.Fatalf("parseCubestorDevicePath(%q) = (%q, %v), want (%q, true)", p, got, ok, p)
		}
	}

	invalidPaths := []string{
		"",
		"/dev",
		"/dev/",
		"ublkb0",
		"/tmp/ublkb0",
		"/dev/../etc/passwd",
		"/dev/ublkb0/",
		"/dev//ublkb0",
	}
	for _, p := range invalidPaths {
		if got, ok := parseCubestorDevicePath(p); ok {
			t.Fatalf("parseCubestorDevicePath(%q) = (%q, true), want false", p, got)
		}
	}

	tokenCases := []struct {
		token string
		want  string
		ok    bool
	}{
		{token: "nbd7", want: "/dev/nbd7", ok: true},
		{token: "nvme1n1", want: "/dev/nvme1n1", ok: true},
		{token: "ublkb0", want: "/dev/ublkb0", ok: true},
		{token: "/dev/ublkb0", want: "/dev/ublkb0", ok: true},
		{token: "/dev/cubestor/vol1", want: "/dev/cubestor/vol1", ok: true},
		{token: "", ok: false},
		{token: ".", ok: false},
		{token: "..", ok: false},
		{token: "a/b", ok: false},
		{token: "/tmp/ublkb0", ok: false},
	}
	for _, tc := range tokenCases {
		got, ok := parseCubestorDeviceToken(tc.token)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("parseCubestorDeviceToken(%q) = (%q, %v), want (%q, %v)", tc.token, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseCubestorConfigFrontendsAndDirs(t *testing.T) {
	cases := []struct {
		name         string
		conf         string
		wantEndpoint string
		wantLocal    string
		wantShared   string
	}{
		{
			name:         "nbd explicit listen",
			conf:         "[frontend]\ntype = nbd\nlisten = 127.0.0.1:10809\n[backend]\nlocal-dir = /l\nshared-dir = /s\n",
			wantEndpoint: "127.0.0.1:10809", wantLocal: "/l", wantShared: "/s",
		},
		{
			name:         "nvme explicit listen",
			conf:         "[frontend]\ntype = nvme\nlisten = 127.0.0.1:4420\nio-queues = 4\n[backend]\nlocal-dir = /lv\nshared-dir = /sv\n",
			wantEndpoint: "127.0.0.1:4420", wantLocal: "/lv", wantShared: "/sv",
		},
		{
			name:         "ublk with control-socket",
			conf:         "[common]\ncontrol-socket = /run/cubestor/cubestord.ctl\n[frontend]\ntype = ublk\n[backend]\nlocal-dir = /lu\nshared-dir = /su\n",
			wantEndpoint: "127.0.0.1:10810", wantLocal: "/lu", wantShared: "/su",
		},
		{
			name:         "minimal nbd omits listen and control-socket",
			conf:         "[frontend]\ntype = nbd\n[backend]\nlocal-dir = /ln\nshared-dir = /sn\n",
			wantEndpoint: "127.0.0.1:10809", wantLocal: "/ln", wantShared: "/sn",
		},
		{
			name:         "inline comments and underscore keys match cubestor",
			conf:         "[common]\ncontrol_socket = /run/cubestor/cubestord.ctl # unix ctl\n[frontend]\ntype = nbd # default port\n[backend]\nlocal_dir = /l_u # local\nshared_dir = \"/s#dir\" # quoted hash\n",
			wantEndpoint: "127.0.0.1:10809", wantLocal: "/l_u", wantShared: "/s#dir",
		},
		{
			name:         "arbitrary future frontend without endpoint",
			conf:         "[frontend]\ntype = future-blk\n[backend]\nlocal-dir = /lf\nshared-dir = /sf\n",
			wantEndpoint: "", wantLocal: "/lf", wantShared: "/sf",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			read := func(string) ([]byte, error) { return []byte(tc.conf), nil }
			cfg, err := parseCubestorConfig(read, "/etc/cubestor.conf")
			if err != nil {
				t.Fatalf("parseCubestorConfig: %v", err)
			}
			if got := cfg.frontendEndpoint(); got != tc.wantEndpoint {
				t.Fatalf("endpoint = %q, want %q", got, tc.wantEndpoint)
			}
			if cfg.LocalDir != tc.wantLocal || cfg.SharedDir != tc.wantShared {
				t.Fatalf("dirs = (%q, %q), want (%q, %q)", cfg.LocalDir, cfg.SharedDir, tc.wantLocal, tc.wantShared)
			}
		})
	}
}

func TestParseCubestorInfoLayeredOutput(t *testing.T) {
	// local has no full flag, shared is present and full -> full must be true.
	layeredFull := `layer local
state present
file /local/vol
virtual_size 16777216
flags follow
layer shared
state present
file /shared/vol
virtual_size 16777216
flags full
`
	info, err := parseCubestorInfo([]byte(layeredFull))
	if err != nil {
		t.Fatalf("parseCubestorInfo(layeredFull): %v", err)
	}
	if info.virtualSize != 16777216 || !info.full {
		t.Fatalf("got %+v, want size=16777216 full=true", info)
	}

	// local has full flag (hypothetical) but shared is absent -> full must be false.
	layeredSharedAbsent := `layer local
state present
file /local/vol
virtual_size 16777216
flags full
layer shared
state absent
`
	info, err = parseCubestorInfo([]byte(layeredSharedAbsent))
	if err != nil {
		t.Fatalf("parseCubestorInfo(layeredSharedAbsent): %v", err)
	}
	if info.virtualSize != 16777216 || info.full {
		t.Fatalf("got %+v, want size=16777216 full=false", info)
	}
}

func TestCubestorGenericFrontendLifecycle(t *testing.T) {
	cases := []struct {
		name         string
		frontendType string
		devicePath   string
		devicesToken string
	}{
		{
			name:         "ublk",
			frontendType: "ublk",
			devicePath:   "/dev/ublkb0",
			devicesToken: "ublkb0",
		},
		{
			name:         "future_frontend_full_path",
			frontendType: "vhost-blk",
			devicePath:   "/dev/cubestor/sb-generic-vol",
			devicesToken: "/dev/cubestor/sb-generic-vol",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			localDir := filepath.Join(root, "local")
			sharedDir := filepath.Join(root, "shared")
			if err := os.MkdirAll(localDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(sharedDir, 0o755); err != nil {
				t.Fatal(err)
			}
			confPath := filepath.Join(root, "cubestor.conf")
			confBody := fmt.Sprintf("[common]\ncontrol-socket = /run/cubestor/cubestord.ctl\n\n[frontend]\ntype = %s\n\n[backend]\ntype = overlay\nlocal-dir = %s\nshared-dir = %s\n",
				tc.frontendType, localDir, sharedDir)
			if err := os.WriteFile(confPath, []byte(confBody), 0o644); err != nil {
				t.Fatal(err)
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			previous := checkJFSMount
			t.Cleanup(func() { checkJFSMount = previous })
			checkJFSMount = func(string) error { return nil }

			store, err := newCubestorStore(&Config{
				DataPath: root,
				Cow: CowInlineConfig{
					Cubestor: CowCubestorUserConfig{
						Enable:          true,
						ConfigPath:      confPath,
						CubestorCLIPath: executable,
					},
				},
			})
			if err != nil {
				t.Fatalf("newCubestorStore(%s): %v", tc.frontendType, err)
			}

			volName := "sb-" + tc.name + "-vol"
			attached := false
			store.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
				if !attached || dev != tc.devicePath {
					return cubestorDeviceIdentity{}, errCubestorBindingNotFound
				}
				return cubestorDeviceIdentity{
					Major:     259,
					Minor:     0,
					SysfsIno:  4001,
					Gen:       101,
					Frontend:  tc.frontendType,
					Name:      volName,
					Instance:  "127.0.0.1:10810",
					Control:   "/run/cubestor/cubestord.ctl",
					SizeBytes: 8 << 20,
				}, nil
			}
			var calls []string
			store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				calls = append(calls, cubestorTestCLI(args))
				cmd := cubestorTestArgs(args)
				switch cmd[0] {
				case "create":
					cubestorTestImages(t, volName, 8<<20, localDir, sharedDir)
					return []byte("created\n"), nil
				case "info":
					return cubestorInfoResponse(cmd, 8<<20), nil
				case "attach":
					attached = true
					return []byte("name " + volName + "\ndevice " + tc.devicePath + "\nsize 8388608\n"), nil
				case "devices":
					if attached {
						return []byte(tc.devicesToken + " size 8388608 plugin cubestor name " + volName + "\n"), nil
					}
					return nil, nil
				case "flush":
					return []byte("flushed\n"), nil
				case "detach":
					attached = false
					return []byte("detached " + tc.devicePath + "\n"), nil
				case "delete":
					_ = os.Remove(filepath.Join(localDir, volName))
					_ = os.Remove(filepath.Join(sharedDir, volName))
					return []byte("deleted\n"), nil
				}
				return []byte("ok\n"), nil
			}

			ctx := context.Background()
			vol, err := store.create(ctx, volName, 8<<20, cowKindVolume)
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			if vol.FilePath != tc.devicePath {
				t.Fatalf("device = %q, want %q", vol.FilePath, tc.devicePath)
			}
			size, err := store.GetSizeBytes(ctx, volName)
			if err != nil || size != 8<<20 {
				t.Fatalf("GetSizeBytes = (%d, %v), want (%d, nil)", size, err, 8<<20)
			}
			if err := store.FlushDeviceLight(ctx, volName, cowKindVolume); err != nil {
				t.Fatalf("FlushDeviceLight: %v", err)
			}
			store.forgetDevice(volName)
			dev, err := store.ResolveDevPath(ctx, volName, cowKindVolume)
			if err != nil || dev != tc.devicePath {
				t.Fatalf("ResolveDevPath = (%q, %v), want (%q, nil)", dev, err, tc.devicePath)
			}
			if err := store.DeleteByKind(ctx, volName, cowKindVolume); err != nil {
				t.Fatalf("DeleteByKind: %v", err)
			}
			joined := strings.Join(calls, "\n")
			for _, want := range []string{
				"create --size 8388608 --name " + volName,
				"attach --name " + volName,
				"flush --light --device " + tc.devicePath,
				"detach --name " + volName,
				"delete --name " + volName,
			} {
				if !strings.Contains(joined, want) {
					t.Fatalf("missing %q in:\n%s", want, joined)
				}
			}
		})
	}
}

func TestCubestorUnifiedBindingIdentity(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		device   string
		major    uint32
		minor    uint32
		liveIno  uint64
		sectors  string
		binding  string
		wantID   cubestorDeviceIdentity
		wantFail string
	}{
		{
			name:    "ublk with control and unknown future field",
			device:  "/dev/ublkb3",
			major:   259,
			minor:   12,
			liveIno: 9876543,
			sectors: "16384\n",
			binding: "version=1\nfrontend=ublk\ndev=ublkb3\nsysfs_ino=9876543\nexport=vol-a\ninstance=127.0.0.1:10810\ncontrol=/run/cubestor/cubestord.ctl\npid=4242\ngen=123456789\nfuture_key=ignored\n",
			wantID: cubestorDeviceIdentity{
				Major:     259,
				Minor:     12,
				SysfsIno:  9876543,
				Gen:       123456789,
				Frontend:  "ublk",
				Name:      "vol-a",
				Instance:  "127.0.0.1:10810",
				Control:   "/run/cubestor/cubestord.ctl",
				SizeBytes: 16384 * 512,
			},
		},
		{
			name:    "nvme without control field",
			device:  "/dev/nvme1n1",
			major:   259,
			minor:   1,
			liveIno: 1002,
			sectors: "2048\n",
			binding: "version=1\nfrontend=nvme\ndev=nvme1n1\nsysfs_ino=1002\nexport=vol-nvme\ninstance=127.0.0.1:4420\npid=111\ngen=55556\n",
			wantID: cubestorDeviceIdentity{
				Major:     259,
				Minor:     1,
				SysfsIno:  1002,
				Gen:       55556,
				Frontend:  "nvme",
				Name:      "vol-nvme",
				Instance:  "127.0.0.1:4420",
				SizeBytes: 2048 * 512,
			},
		},
		{
			name:    "nbd static slot",
			device:  "/dev/nbd0",
			major:   43,
			minor:   0,
			liveIno: 2001,
			sectors: "4096\n",
			binding: "version=1\nfrontend=nbd\ndev=nbd0\nsysfs_ino=2001\nexport=vol-nbd\ninstance=127.0.0.1:10809\npid=222\ngen=55557\n",
			wantID: cubestorDeviceIdentity{
				Major:     43,
				Minor:     0,
				SysfsIno:  2001,
				Gen:       55557,
				Frontend:  "nbd",
				Name:      "vol-nbd",
				Instance:  "127.0.0.1:10809",
				SizeBytes: 4096 * 512,
			},
		},
		{
			name:    "subdirectory alias path verified via major:minor and live sysfs_ino",
			device:  "/dev/cubestor/sb-1-rootfs",
			major:   259,
			minor:   20,
			liveIno: 3001,
			sectors: "8192\n",
			binding: "version=1\nfrontend=vhost-blk\ndev=futureblk0\nsysfs_ino=3001\nexport=sb-1-rootfs\ninstance=127.0.0.1:10900\npid=333\ngen=777\n",
			wantID: cubestorDeviceIdentity{
				Major:     259,
				Minor:     20,
				SysfsIno:  3001,
				Gen:       777,
				Frontend:  "vhost-blk",
				Name:      "sb-1-rootfs",
				Instance:  "127.0.0.1:10900",
				SizeBytes: 8192 * 512,
			},
		},
		{
			name:     "sysfs_ino mismatch rejects dynamic major:minor reuse",
			device:   "/dev/ublkb3",
			major:    259,
			minor:    12,
			liveIno:  9999999,
			sectors:  "16384\n",
			binding:  "version=1\nfrontend=ublk\ndev=ublkb3\nsysfs_ino=9876543\nexport=vol-a\ninstance=127.0.0.1:10810\npid=4242\ngen=123456789\n",
			wantFail: "sysfs_ino=",
		},
		{
			name:     "zero sectors rejects disconnected NBD slot",
			device:   "/dev/nbd0",
			major:    43,
			minor:    0,
			liveIno:  2001,
			sectors:  "0\n",
			binding:  "version=1\nfrontend=nbd\ndev=nbd0\nsysfs_ino=2001\nexport=vol-nbd\ninstance=127.0.0.1:10809\npid=222\ngen=55557\n",
			wantFail: "not attached",
		},
		{
			name:     "dev basename mismatch rejected for direct /dev path",
			device:   "/dev/ublkb3",
			major:    259,
			minor:    12,
			liveIno:  9876543,
			sectors:  "16384\n",
			binding:  "version=1\nfrontend=ublk\ndev=ublkb4\nsysfs_ino=9876543\nexport=vol-a\ninstance=127.0.0.1:10810\npid=4242\ngen=123456789\n",
			wantFail: "device mismatch",
		},
		{
			name:     "unsupported binding version rejected",
			device:   "/dev/ublkb3",
			major:    259,
			minor:    12,
			liveIno:  9876543,
			sectors:  "16384\n",
			binding:  "version=2\nfrontend=ublk\ndev=ublkb3\nsysfs_ino=9876543\nexport=vol-a\ninstance=127.0.0.1:10810\npid=4242\ngen=123456789\n",
			wantFail: "unsupported binding version",
		},
		{
			name:     "zero gen rejected",
			device:   "/dev/ublkb3",
			major:    259,
			minor:    12,
			liveIno:  9876543,
			sectors:  "16384\n",
			binding:  "version=1\nfrontend=ublk\ndev=ublkb3\nsysfs_ino=9876543\nexport=vol-a\ninstance=127.0.0.1:10810\npid=4242\ngen=0\n",
			wantFail: "incomplete unified binding",
		},
		{
			name:     "missing binding file returns sentinel error for graceful fallback",
			device:   "/dev/ublkb3",
			major:    259,
			minor:    12,
			liveIno:  9876543,
			sectors:  "16384\n",
			binding:  "",
			wantFail: errCubestorBindingNotFound.Error(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mm := fmt.Sprintf("%d:%d", tc.major, tc.minor)
			sysfsDir := filepath.Join("/sys/dev/block", mm)
			bindPath := filepath.Join("/fake/bindings", mm)
			ops := cubestorSysOps{
				statBlockDev: func(path string) (uint32, uint32, error) {
					if path != tc.device {
						return 0, 0, fmt.Errorf("unexpected stat %s", path)
					}
					return tc.major, tc.minor, nil
				},
				statSysfsIno: func(path string) (uint64, error) {
					if path != sysfsDir {
						return 0, fmt.Errorf("unexpected sysfs stat %s", path)
					}
					return tc.liveIno, nil
				},
				readFile: func(path string) ([]byte, error) {
					switch path {
					case filepath.Join(sysfsDir, "size"):
						return []byte(tc.sectors), nil
					case bindPath:
						if tc.binding == "" {
							return nil, os.ErrNotExist
						}
						return []byte(tc.binding), nil
					default:
						return nil, fmt.Errorf("unexpected read %s", path)
					}
				},
				bindingsDir: "/fake/bindings",
			}

			got, err := readCubestorDeviceIdentityWith(ops, tc.device)
			if tc.wantFail != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantFail) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantFail)
				}
				return
			}
			if err != nil {
				t.Fatalf("readCubestorDeviceIdentityWith: %v", err)
			}
			if got != tc.wantID {
				t.Fatalf("identity = %+v, want %+v", got, tc.wantID)
			}
		})
	}
}

func TestCubestorFindDeviceUnifiedBindingCache(t *testing.T) {
	t.Parallel()

	s, calls := newFakeCubestorStore(t)
	s.listenEndpoint = "127.0.0.1:10810"
	s.controlSocket = "/run/cubestor/cubestord.ctl"

	currentDev := "/dev/ublkb3"
	liveByDev := map[string]cubestorDeviceIdentity{
		"/dev/ublkb3": {
			Major:     259,
			Minor:     3,
			SysfsIno:  5001,
			Gen:       90001,
			Frontend:  "ublk",
			Name:      "vol-a",
			Instance:  "127.0.0.1:10810",
			Control:   "/run/cubestor/cubestord.ctl",
			SizeBytes: 8192,
		},
	}
	s.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		id, ok := liveByDev[dev]
		if !ok {
			return cubestorDeviceIdentity{}, os.ErrNotExist
		}
		return id, nil
	}
	s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*calls = append(*calls, cubestorTestCLI(args))
		if cubestorTestArgs(args)[0] == "devices" {
			if currentDev == "" {
				return nil, nil
			}
			return []byte(filepath.Base(currentDev) + " size 8192 plugin cubestor name vol-a\n"), nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}

	// 1. Cold discovery populates ownedDevice and unified binding cache.
	dev, err := s.findDevice(context.Background(), "vol-a")
	if err != nil || dev != "/dev/ublkb3" {
		t.Fatalf("cold findDevice = (%q, %v), want (/dev/ublkb3, nil)", dev, err)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected 1 devices call on cold miss, got %v", *calls)
	}

	// 2. Warm hit: zero subprocesses.
	*calls = nil
	dev, err = s.findDevice(context.Background(), "vol-a")
	if err != nil || dev != "/dev/ublkb3" {
		t.Fatalf("warm findDevice = (%q, %v), want (/dev/ublkb3, nil)", dev, err)
	}
	if len(*calls) != 0 {
		t.Fatalf("expected zero CLI calls on warm unified binding hit, got %v", *calls)
	}

	// 3. Daemon restart / ublk USER_RECOVERY refreshes pid (and ephemeral
	// control endpoint when configured with :0) while preserving sysfs_ino + gen:
	// cache must stay warm with zero subprocesses.
	s.controlSocket = "127.0.0.1:0"
	rec := liveByDev["/dev/ublkb3"]
	rec.Control = "127.0.0.1:41234"
	liveByDev["/dev/ublkb3"] = rec
	dev, err = s.findDevice(context.Background(), "vol-a")
	if err != nil || dev != "/dev/ublkb3" {
		t.Fatalf("post-recovery findDevice = (%q, %v), want (/dev/ublkb3, nil)", dev, err)
	}
	if len(*calls) != 0 {
		t.Fatalf("expected zero CLI calls after USER_RECOVERY preserving gen, got %v", *calls)
	}
	// Restore fixed control socket for subsequent assertions.
	s.controlSocket = "/run/cubestor/cubestord.ctl"
	rec = liveByDev["/dev/ublkb3"]
	rec.Control = "/run/cubestor/cubestord.ctl"
	liveByDev["/dev/ublkb3"] = rec

	// 4. Static-slot re-attach (gen changes, same major:minor & sysfs_ino):
	// cache invalidates and rediscovers via `cubestorcli devices`.
	rec = liveByDev["/dev/ublkb3"]
	rec.Gen++
	liveByDev["/dev/ublkb3"] = rec
	dev, err = s.findDevice(context.Background(), "vol-a")
	if err != nil || dev != "/dev/ublkb3" {
		t.Fatalf("after gen bump findDevice = (%q, %v), want (/dev/ublkb3, nil)", dev, err)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected 1 devices call after gen bump, got %v", *calls)
	}

	// 5. Dynamic major:minor reuse (sysfs_ino changes, vol-a moved to /dev/ublkb8):
	// cache invalidates and discovers /dev/ublkb8.
	*calls = nil
	rec = liveByDev["/dev/ublkb3"]
	rec.SysfsIno = 6001
	rec.Name = "vol-other"
	liveByDev["/dev/ublkb3"] = rec
	liveByDev["/dev/ublkb8"] = cubestorDeviceIdentity{
		Major:     259,
		Minor:     8,
		SysfsIno:  6008,
		Gen:       90008,
		Frontend:  "ublk",
		Name:      "vol-a",
		Instance:  "127.0.0.1:10810",
		Control:   "/run/cubestor/cubestord.ctl",
		SizeBytes: 8192,
	}
	currentDev = "/dev/ublkb8"
	dev, err = s.findDevice(context.Background(), "vol-a")
	if err != nil || dev != "/dev/ublkb8" {
		t.Fatalf("after sysfs_ino reuse findDevice = (%q, %v), want (/dev/ublkb8, nil)", dev, err)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected 1 devices call after sysfs_ino reuse, got %v", *calls)
	}

	// 6. External detach removes binding and device: cache evicts and clears ownership.
	*calls = nil
	delete(liveByDev, "/dev/ublkb8")
	currentDev = ""
	dev, err = s.findDevice(context.Background(), "vol-a")
	if err != nil || dev != "" {
		t.Fatalf("after external detach findDevice = (%q, %v), want (\"\", nil)", dev, err)
	}
	if s.ownsDevice("vol-a") {
		t.Fatal("ownership must be cleared after external detach")
	}
}

func TestCubestorIdentityMatchesStore(t *testing.T) {
	t.Parallel()

	ublkNoListen := &HybridStore{
		configPath:    "/etc/cubestor.conf",
		socketPath:    "/run/cubestor/cubestord.ctl",
		controlSocket: "/run/cubestor/cubestord.ctl",
	}
	if !ublkNoListen.identityMatchesStore(cubestorDeviceIdentity{
		Instance: "127.0.0.1:10810",
		Control:  "/run/cubestor/cubestord.ctl",
	}) {
		t.Fatal("ublk without explicit listen should match via control-socket")
	}
	if ublkNoListen.identityMatchesStore(cubestorDeviceIdentity{
		Instance: "127.0.0.1:10810",
		Control:  "/run/cubestor/other.ctl",
	}) {
		t.Fatal("mismatched control-socket must be rejected")
	}

	// Control-socket-only store must reject bindings that omit control=
	// (no positive instance-ownership evidence).
	if ublkNoListen.identityMatchesStore(cubestorDeviceIdentity{
		Instance: "127.0.0.1:10810",
		Control:  "",
	}) {
		t.Fatal("control-socket-only store must fail closed when binding lacks control=")
	}

	explicitListen := &HybridStore{
		configPath:     "/etc/cubestor.conf",
		listenEndpoint: "127.0.0.1:4420",
		controlSocket:  "/run/cubestor/cubestord.ctl",
	}
	if explicitListen.identityMatchesStore(cubestorDeviceIdentity{
		Instance: "127.0.0.1:4421",
		Control:  "/run/cubestor/cubestord.ctl",
	}) {
		t.Fatal("mismatched explicit listen endpoint must be rejected")
	}

	legacySocketOnly := &HybridStore{
		socketPath: "/run/cubestor.sock",
	}
	if !legacySocketOnly.identityMatchesStore(cubestorDeviceIdentity{
		Instance: "/run/cubestor.sock",
	}) {
		t.Fatal("config-less store should match legacy socketPath against instance")
	}
	if legacySocketOnly.identityMatchesStore(cubestorDeviceIdentity{
		Instance: "127.0.0.1:4420",
	}) {
		t.Fatal("config-less store should reject unrelated instance")
	}

	// Minimal cubestor.conf (configPath set, no listen, no control-socket):
	// fail closed because there is no instance-ownership evidence to match.
	minimalConfigStore := &HybridStore{
		configPath: "/etc/cubestor.conf",
		socketPath: defaultCubestorSocketPath,
	}
	if minimalConfigStore.identityMatchesStore(cubestorDeviceIdentity{
		Instance: "127.0.0.1:10810",
	}) {
		t.Fatal("config-backed store without listen/control-socket must fail closed")
	}

	// Prefix normalization (unix:/, unix:///, tcp:) matches Cubestor's parse_endpoint.
	cfg, err := parseCubestorConfig(func(string) ([]byte, error) {
		return []byte("[common]\ncontrol-socket = unix:///run/cubestor//cubestord.ctl\n[frontend]\ntype = nvme\nlisten = tcp:127.0.0.1:4420\n"), nil
	}, "/etc/cubestor.conf")
	if err != nil {
		t.Fatalf("parseCubestorConfig failed: %v", err)
	}
	if cfg.listenEndpoint() != "127.0.0.1:4420" {
		t.Fatalf("listenEndpoint() = %q, want 127.0.0.1:4420", cfg.listenEndpoint())
	}
	if cfg.controlEndpoint() != "/run/cubestor/cubestord.ctl" {
		t.Fatalf("controlEndpoint() = %q, want /run/cubestor/cubestord.ctl", cfg.controlEndpoint())
	}
	prefixedStore := &HybridStore{
		configPath:     "/etc/cubestor.conf",
		listenEndpoint: cfg.listenEndpoint(),
		controlSocket:  cfg.controlEndpoint(),
	}
	if !prefixedStore.identityMatchesStore(cubestorDeviceIdentity{
		Instance: "127.0.0.1:4420",
		Control:  "/run/cubestor/cubestord.ctl",
	}) {
		t.Fatal("normalized tcp:/unix:/// config should match canonical binding record")
	}

	// Ephemeral :0 control socket matches any non-zero port on the same host.
	ephemeralStore := &HybridStore{
		configPath:    "/etc/cubestor.conf",
		controlSocket: "127.0.0.1:0",
	}
	if !ephemeralStore.identityMatchesStore(cubestorDeviceIdentity{
		Instance: "127.0.0.1:10810",
		Control:  "127.0.0.1:49152",
	}) {
		t.Fatal("ephemeral 127.0.0.1:0 controlSocket should match bound loopback port")
	}
	if ephemeralStore.identityMatchesStore(cubestorDeviceIdentity{
		Instance: "127.0.0.1:10810",
		Control:  "10.0.0.1:49152",
	}) {
		t.Fatal("ephemeral 127.0.0.1:0 controlSocket must reject different host")
	}
}

func TestCubestorFindDeviceEmptyDiscoveryDoesNotClobberConcurrentAttach(t *testing.T) {
	t.Parallel()

	s, _ := newFakeCubestorStore(t)
	s.listenEndpoint = "127.0.0.1:10810"
	s.controlSocket = "/run/cubestor/cubestord.ctl"

	attachedID := cubestorDeviceIdentity{
		Major:     259,
		Minor:     1,
		SysfsIno:  7001,
		Gen:       11,
		Frontend:  "ublk",
		Name:      "vol-race",
		Instance:  "127.0.0.1:10810",
		Control:   "/run/cubestor/cubestord.ctl",
		SizeBytes: 8192,
	}
	s.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		if dev == "/dev/ublkb1" {
			return attachedID, nil
		}
		return cubestorDeviceIdentity{}, os.ErrNotExist
	}

	scanStarted := make(chan struct{})
	releaseScan := make(chan struct{})
	s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if cubestorTestArgs(args)[0] == "devices" {
			close(scanStarted)
			<-releaseScan
			// Simulate an empty snapshot taken before the concurrent attach.
			return nil, nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}

	done := make(chan error, 1)
	go func() {
		dev, err := s.findDevice(context.Background(), "vol-race")
		if err != nil {
			done <- err
			return
		}
		if dev != "" {
			done <- fmt.Errorf("stale scan returned %q, want empty", dev)
			return
		}
		done <- nil
	}()

	<-scanStarted
	// Concurrent attach completes and records ownership + binding while the scan
	// is still in flight.
	s.rememberDeviceWithIdentity("vol-race", "/dev/ublkb1", attachedID, nil)
	close(releaseScan)

	if err := <-done; err != nil {
		t.Fatalf("findDevice goroutine failed: %v", err)
	}
	if !s.ownsDevice("vol-race") {
		t.Fatal("stale empty discovery clobbered concurrently attached ownedDevice")
	}
	s.devMu.Lock()
	gotBinding, hasBinding := s.bindings["vol-race"]
	s.devMu.Unlock()
	if !hasBinding || gotBinding != attachedID {
		t.Fatalf("stale empty discovery clobbered concurrently attached binding: has=%v got=%+v", hasBinding, gotBinding)
	}
}

func TestCubestorFindDeviceAndAttachRejectHardIdentityErrors(t *testing.T) {
	t.Parallel()

	hardErrs := []struct {
		name string
		err  error
	}{
		{name: "stale_sysfs_ino", err: errors.New("stale cubestor binding /run/cubestor/bindings/259:3: sysfs_ino=1 live=2")},
		{name: "not_attached_zero_sectors", err: errors.New("cubestor block device /dev/ublkb3 is not attached")},
		{name: "unsupported_version", err: errors.New("unsupported binding version \"2\"")},
		{name: "device_mismatch", err: errors.New("cubestor binding /run/cubestor/bindings/259:3 device mismatch")},
		{name: "non_block_or_missing_dev", err: os.ErrNotExist},
	}

	for _, tc := range hardErrs {
		t.Run("findDevice_"+tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := newFakeCubestorStore(t)
			s.listenEndpoint = "127.0.0.1:10810"
			s.readDevice = func(string) (cubestorDeviceIdentity, error) {
				return cubestorDeviceIdentity{}, tc.err
			}
			s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if cubestorTestArgs(args)[0] == "devices" {
					return []byte("ublkb3 size 8192 plugin cubestor name vol-a\n"), nil
				}
				return nil, fmt.Errorf("unexpected %v", args)
			}

			dev, err := s.findDevice(context.Background(), "vol-a")
			if err == nil || dev != "" {
				t.Fatalf("findDevice must surface error on %s, got (%q, %v)", tc.name, dev, err)
			}
			if s.ownsDevice("vol-a") {
				t.Fatalf("findDevice must not claim ownership on %s error", tc.name)
			}
			if err := s.FlushDeviceLight(context.Background(), "vol-a", cowKindVolume); err == nil {
				t.Fatalf("FlushDeviceLight must propagate %s verification error instead of silently succeeding", tc.name)
			}
			var calls []string
			s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				calls = append(calls, cubestorTestCLI(args))
				return nil, nil
			}
			if err := s.DeleteByKind(context.Background(), "vol-a", cowKindVolume); err != nil {
				t.Fatal(err)
			}
			if len(calls) != 2 || calls[0] != "detach --name vol-a" || !strings.HasPrefix(calls[1], "delete ") || !strings.HasSuffix(calls[1], "--name vol-a") {
				t.Fatalf("expected detach by name then delete, got %v", calls)
			}
		})

		t.Run("attachLocked_"+tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := newFakeCubestorStore(t)
			s.listenEndpoint = "127.0.0.1:10810"
			s.readDevice = func(string) (cubestorDeviceIdentity, error) {
				return cubestorDeviceIdentity{}, tc.err
			}
			var detached bool
			s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				cmd := cubestorTestArgs(args)
				switch cmd[0] {
				case "devices":
					return nil, nil
				case "attach":
					return []byte("name vol-a\ndevice /dev/ublkb3\nsize 8192\n"), nil
				case "detach":
					detached = true
					return nil, nil
				}
				return nil, fmt.Errorf("unexpected %v", args)
			}

			dev, err := s.attachLocked(context.Background(), "vol-a")
			if err == nil || dev != "" {
				t.Fatalf("attachLocked must fail on %s error, got (%q, %v)", tc.name, dev, err)
			}
			if detached {
				t.Fatalf("unexpected rollback on %s", tc.name)
			}
			if s.ownsDevice("vol-a") {
				t.Fatalf("attachLocked must not record ownership on %s error", tc.name)
			}
		})
	}

	// If attach returns a device whose valid binding belongs to another export
	// or daemon instance, reject it without detaching that device.
	t.Run("attachLocked_mismatched_binding_does_not_detach", func(t *testing.T) {
		t.Parallel()
		s, _ := newFakeCubestorStore(t)
		s.listenEndpoint = "127.0.0.1:10810"
		s.readDevice = func(string) (cubestorDeviceIdentity, error) {
			return cubestorDeviceIdentity{
				Major: 259, Minor: 3, SysfsIno: 1003, Gen: 1,
				Frontend: "ublk", Name: "other-vol", Instance: "127.0.0.1:10810", SizeBytes: 8192,
			}, nil
		}
		detachCalled := false
		s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch cubestorTestArgs(args)[0] {
			case "devices":
				return nil, nil
			case "attach":
				return []byte("name vol-a\ndevice /dev/ublkb3\nsize 8192\n"), nil
			case "detach":
				detachCalled = true
				return nil, nil
			}
			return nil, fmt.Errorf("unexpected %v", args)
		}
		dev, err := s.attachLocked(context.Background(), "vol-a")
		if err == nil || dev != "" {
			t.Fatalf("attachLocked must fail on mismatched binding, got (%q, %v)", dev, err)
		}
		if detachCalled {
			t.Fatal("attachLocked must not detach a device belonging to another export")
		}
		if s.ownsDevice("vol-a") {
			t.Fatal("attachLocked must not record ownership on mismatched binding")
		}
	})

	// Only missing binding file (errCubestorBindingNotFound) falls back to
	// uncached acceptance so devices kept across an online NVMe upgrade work.
	t.Run("missing_binding_falls_back_uncached", func(t *testing.T) {
		t.Parallel()
		s, _ := newFakeCubestorStore(t)
		s.listenEndpoint = "127.0.0.1:4420"
		s.readDevice = func(string) (cubestorDeviceIdentity, error) {
			return cubestorDeviceIdentity{}, fmt.Errorf("%w: /run/cubestor/bindings/259:1", errCubestorBindingNotFound)
		}
		s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if cubestorTestArgs(args)[0] == "devices" {
				return []byte("nvme1n1 size 8192 plugin cubestor name vol-legacy\n"), nil
			}
			return nil, fmt.Errorf("unexpected %v", args)
		}
		dev, err := s.findDevice(context.Background(), "vol-legacy")
		if err != nil || dev != "/dev/nvme1n1" {
			t.Fatalf("findDevice missing binding = (%q, %v), want (/dev/nvme1n1, nil)", dev, err)
		}
		s.devMu.Lock()
		_, cached := s.bindings["vol-legacy"]
		s.devMu.Unlock()
		if cached {
			t.Fatal("missing binding fallback must not populate bindings cache")
		}
	})
}

func TestCubestorRealConfigAndOnDiskBindingFixture(t *testing.T) {
	root := t.TempDir()
	localDir := filepath.Join(root, "local")
	sharedDir := filepath.Join(root, "shared")
	bindingsDir := filepath.Join(root, "bindings")
	for _, dir := range []string{localDir, sharedDir, bindingsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	confPath := filepath.Join(root, "cubestor.conf")
	confBody := fmt.Sprintf(`[common]
control-socket = /run/cubestor/cubestord.ctl

[frontend]
type = ublk
listen = 127.0.0.1:10810
io-queues = 8

[backend]
type = overlay
local-dir = %s
shared-dir = %s
`, localDir, sharedDir)
	if err := os.WriteFile(confPath, []byte(confBody), 0o644); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	previous := checkJFSMount
	t.Cleanup(func() { checkJFSMount = previous })
	checkJFSMount = func(string) error { return nil }

	store, err := newCubestorStore(&Config{
		DataPath: root,
		Cow: CowInlineConfig{
			Cubestor: CowCubestorUserConfig{
				Enable:          true,
				ConfigPath:      confPath,
				CubestorCLIPath: executable,
			},
		},
	})
	if err != nil {
		t.Fatalf("newCubestorStore: %v", err)
	}

	// Exact format produced by Cubestor/src/bindings.rs DeviceBinding::encode().
	liveIno := uint64(9876543)
	writeOnDiskBinding := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bindingsDir, "259:12"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ops := cubestorSysOps{
		statBlockDev: func(path string) (uint32, uint32, error) {
			if path != "/dev/ublkb3" {
				return 0, 0, os.ErrNotExist
			}
			return 259, 12, nil
		},
		statSysfsIno: func(path string) (uint64, error) {
			if path != "/sys/dev/block/259:12" {
				return 0, os.ErrNotExist
			}
			return liveIno, nil
		},
		readFile: func(path string) ([]byte, error) {
			if path == "/sys/dev/block/259:12/size" {
				return []byte("16384\n"), nil
			}
			return os.ReadFile(path)
		},
		bindingsDir: bindingsDir,
	}
	store.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		return readCubestorDeviceIdentityWith(ops, dev)
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if cubestorTestArgs(args)[0] == "devices" {
			return []byte("ublkb3 size 8388608 plugin cubestor name vol-a\n"), nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}

	// 1. Valid on-disk binding matching cubestor.conf is accepted and cached.
	validBinding := "version=1\nfrontend=ublk\ndev=ublkb3\nsysfs_ino=9876543\nexport=vol-a\ninstance=127.0.0.1:10810\ncontrol=/run/cubestor/cubestord.ctl\npid=4242\ngen=123456789\n"
	writeOnDiskBinding(validBinding)
	dev, err := store.findDevice(context.Background(), "vol-a")
	if err != nil || dev != "/dev/ublkb3" {
		t.Fatalf("valid on-disk binding findDevice = (%q, %v), want (/dev/ublkb3, nil)", dev, err)
	}

	// 2. Tampered sysfs_ino on disk surfaces a verification error.
	writeOnDiskBinding(strings.Replace(validBinding, "sysfs_ino=9876543", "sysfs_ino=1111111", 1))
	dev, err = store.findDevice(context.Background(), "vol-a")
	if err == nil || dev != "" {
		t.Fatalf("stale sysfs_ino on disk findDevice = (%q, %v), want (\"\", error)", dev, err)
	}

	// 3. A listed device with conflicting ownership must not look absent.
	for _, tc := range []struct{ field, value string }{
		{"export=vol-a", "export=vol-b"},
		{"instance=127.0.0.1:10810", "instance=127.0.0.1:10899"},
		{"control=/run/cubestor/cubestord.ctl", "control=/run/cubestor/other.ctl"},
	} {
		writeOnDiskBinding(strings.Replace(validBinding, tc.field, tc.value, 1))
		dev, err = store.findDevice(context.Background(), "vol-a")
		if dev != "" || err == nil || !strings.Contains(err.Error(), "failed identity verification") {
			t.Fatalf("findDevice with %s = (%q, %v), want empty device and verification error", tc.value, dev, err)
		}
	}

	// 4. Unsupported binding version on disk surfaces a verification error.
	writeOnDiskBinding(strings.Replace(validBinding, "version=1", "version=2", 1))
	dev, err = store.findDevice(context.Background(), "vol-a")
	if err == nil || dev != "" {
		t.Fatalf("wrong version on disk findDevice = (%q, %v), want (\"\", error)", dev, err)
	}
}

func TestCubestorMinimalAndCommentedConfigAttach(t *testing.T) {
	root := t.TempDir()
	localDir := filepath.Join(root, "local")
	sharedDir := filepath.Join(root, "shared")
	for _, dir := range []string{localDir, sharedDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	previous := checkJFSMount
	t.Cleanup(func() { checkJFSMount = previous })
	checkJFSMount = func(string) error { return nil }

	// Minimal NBD config without listen/control-socket, with inline comments
	// and underscore keys, defaults listen to 127.0.0.1:10809 and attaches cleanly.
	confPath := filepath.Join(root, "cubestor.conf")
	confBody := fmt.Sprintf(`[frontend]
type = nbd # default loopback port 10809

[backend]
type = overlay
local_dir = %s # local overlay
shared_dir = %s # shared dir
`, localDir, sharedDir)
	if err := os.WriteFile(confPath, []byte(confBody), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := newCubestorStore(&Config{
		DataPath: root,
		Cow: CowInlineConfig{
			Cubestor: CowCubestorUserConfig{
				Enable:          true,
				ConfigPath:      confPath,
				CubestorCLIPath: executable,
			},
		},
	})
	if err != nil {
		t.Fatalf("newCubestorStore minimal nbd config: %v", err)
	}
	if store.listenEndpoint != "127.0.0.1:10809" {
		t.Fatalf("listenEndpoint = %q, want 127.0.0.1:10809", store.listenEndpoint)
	}
	bindingsDir := filepath.Join(root, "bindings")
	if err := os.MkdirAll(bindingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bindingsDir, "43:0"), []byte("version=1\nfrontend=nbd\ndev=nbd0\nsysfs_ino=5001\nexport=vol-min\ninstance=127.0.0.1:10809\npid=100\ngen=99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ops := cubestorSysOps{
		statBlockDev: func(path string) (uint32, uint32, error) {
			if path != "/dev/nbd0" {
				return 0, 0, os.ErrNotExist
			}
			return 43, 0, nil
		},
		statSysfsIno: func(string) (uint64, error) { return 5001, nil },
		readFile: func(path string) ([]byte, error) {
			if path == "/sys/dev/block/43:0/size" {
				return []byte("16384\n"), nil
			}
			return os.ReadFile(path)
		},
		bindingsDir: bindingsDir,
	}
	store.readDevice = func(dev string) (cubestorDeviceIdentity, error) {
		return readCubestorDeviceIdentityWith(ops, dev)
	}
	store.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch cubestorTestArgs(args)[0] {
		case "devices":
			return nil, nil
		case "attach":
			return []byte("name vol-min\ndevice /dev/nbd0\nsize 8388608\n"), nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}
	dev, err := store.attachLocked(context.Background(), "vol-min")
	if err != nil || dev != "/dev/nbd0" {
		t.Fatalf("attachLocked minimal nbd = (%q, %v), want (/dev/nbd0, nil)", dev, err)
	}

	// Unknown frontend omitting both listen and control-socket fails fast at init.
	unknownConf := filepath.Join(root, "unknown.conf")
	unknownBody := fmt.Sprintf("[frontend]\ntype = custom-blk\n[backend]\nlocal-dir = %s\nshared-dir = %s\n", localDir, sharedDir)
	if err := os.WriteFile(unknownConf, []byte(unknownBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := newCubestorStore(&Config{
		DataPath: root,
		Cow: CowInlineConfig{
			Cubestor: CowCubestorUserConfig{
				Enable:          true,
				ConfigPath:      unknownConf,
				CubestorCLIPath: executable,
			},
		},
	}); err == nil || !strings.Contains(err.Error(), "missing [frontend] listen and [common] control-socket") {
		t.Fatalf("expected missing endpoint error for unknown frontend without listen/control-socket, got %v", err)
	}
}

func TestCubestorListDevicesFiltersForeignPlugin(t *testing.T) {
	t.Parallel()
	s, _ := newFakeCubestorStore(t)
	s.listenEndpoint = "127.0.0.1:10809"
	s.readDevice = func(string) (cubestorDeviceIdentity, error) {
		return cubestorDeviceIdentity{}, fmt.Errorf("%w: /run/cubestor/bindings/43:0", errCubestorBindingNotFound)
	}
	s.run = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if cubestorTestArgs(args)[0] == "devices" {
			return []byte("nbd0 size 8388608 plugin file name foreign-vol\nnbd1 size 8388608 plugin cubestor name own-vol\nnbd2 size 8388608 name missing-plugin\n"), nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}

	dev, err := s.findDevice(context.Background(), "foreign-vol")
	if err != nil || dev != "" {
		t.Fatalf("foreign plugin device must be ignored, got (%q, %v)", dev, err)
	}
	dev, err = s.findDevice(context.Background(), "missing-plugin")
	if err != nil || dev != "" {
		t.Fatalf("device without plugin must be ignored, got (%q, %v)", dev, err)
	}
	dev, err = s.findDevice(context.Background(), "own-vol")
	if err != nil || dev != "/dev/nbd1" {
		t.Fatalf("cubestor plugin device = (%q, %v), want (/dev/nbd1, nil)", dev, err)
	}
}
