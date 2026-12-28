package cubevs

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"golang.org/x/sys/unix"
)

func TestCgroupDirFromContentV2(t *testing.T) {
	if _, err := cgroupDirFromContent("0::/cube-egress-missing-cgroup\n"); err == nil {
		t.Fatal("missing cgroup directory must fail")
	}
}

func TestProcessRootLooksLikeCubeEgress(t *testing.T) {
	root := t.TempDir()
	if processRootLooksLikeCubeEgress(root) {
		t.Fatal("empty root must not match CubeEgress")
	}
	marker := filepath.Join(root, cubeEgressMarkerFile)
	if err := os.MkdirAll(filepath.Dir(marker), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("-- marker\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if !processRootLooksLikeCubeEgress(root) {
		t.Fatal("CubeEgress marker file must match")
	}
}

func TestFindCubeEgressCgroupOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CUBE_EGRESS_CGROUP", dir)
	got, err := findCubeEgressCgroup()
	if err != nil {
		t.Fatal(err)
	}
	if got != dir {
		t.Fatalf("got %s want %s", got, dir)
	}
}

func TestFindCubeEgressCgroupOverrideMissing(t *testing.T) {
	t.Setenv("CUBE_EGRESS_CGROUP", filepath.Join(os.TempDir(), "cube-egress-missing-cgroup"))
	if _, err := findCubeEgressCgroup(); err == nil {
		t.Fatal("missing override must fail")
	}
}

func TestRecordedCgroupRoundTrip(t *testing.T) {
	dir := t.TempDir()
	oldReady := l3FallbackReadyPath
	oldCgroup := l3FallbackCgroupPath
	l3FallbackReadyPath = filepath.Join(dir, ".l3-fallback-ready")
	l3FallbackCgroupPath = filepath.Join(dir, ".l3-fallback-cgroup")
	t.Cleanup(func() {
		l3FallbackReadyPath = oldReady
		l3FallbackCgroupPath = oldCgroup
	})
	if err := writeCgroupRecord("/sys/fs/cgroup/cube-egress"); err != nil {
		t.Fatal(err)
	}
	if got := recordedCgroup(); got != "/sys/fs/cgroup/cube-egress" {
		t.Fatalf("recorded cgroup = %q", got)
	}
}

func TestAttachLockedWritesReadyAfterCgroupExists(t *testing.T) {
	cgroup := createSockoptTestCgroup(t)
	env := loadL3FallbackSockoptTestEnv(t)
	dir := t.TempDir()
	oldReady := l3FallbackReadyPath
	oldCgroup := l3FallbackCgroupPath
	l3FallbackReadyPath = filepath.Join(dir, ".l3-fallback-ready")
	l3FallbackCgroupPath = filepath.Join(dir, ".l3-fallback-cgroup")
	t.Cleanup(func() {
		l3FallbackReadyPath = oldReady
		l3FallbackCgroupPath = oldCgroup
	})
	t.Setenv("CUBE_EGRESS_CGROUP", cgroup)

	s := &l3FallbackSockopt{
		gateway:      ipToUint32(net.ParseIP("169.254.68.5").To4()),
		replacements: env.replacements,
	}
	t.Cleanup(func() {
		s.releaseLinkLocked(true)
		if s.coll != nil {
			s.coll.Close()
		}
	})
	if err := s.attachLocked(); err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("cgroup getsockopt attach unavailable: %v", err)
		}
		t.Fatalf("attachLocked: %v", err)
	}
	if _, err := os.Stat(l3FallbackReadyPath); err != nil {
		t.Fatalf("ready file missing after attach: %v", err)
	}
	if got := recordedCgroup(); got != cgroup {
		t.Fatalf("recorded cgroup = %q, want %q", got, cgroup)
	}
}

func TestAttachLockedDoesNotPinProgram(t *testing.T) {
	mountBpffs(t)
	cgroup := createSockoptTestCgroup(t)
	env := loadL3FallbackSockoptTestEnv(t)
	dir := t.TempDir()
	oldReady := l3FallbackReadyPath
	oldCgroup := l3FallbackCgroupPath
	l3FallbackReadyPath = filepath.Join(dir, "ready")
	l3FallbackCgroupPath = filepath.Join(dir, "cgroup")
	t.Cleanup(func() {
		l3FallbackReadyPath = oldReady
		l3FallbackCgroupPath = oldCgroup
	})
	t.Setenv("CUBE_EGRESS_CGROUP", cgroup)

	s := &l3FallbackSockopt{
		gateway:      ipToUint32(net.ParseIP("169.254.68.5").To4()),
		replacements: env.replacements,
	}
	t.Cleanup(func() {
		s.releaseLinkLocked(true)
		if s.coll != nil {
			s.coll.Close()
		}
	})
	if err := s.attachLocked(); err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("cgroup getsockopt attach unavailable: %v", err)
		}
		t.Fatalf("attachLocked: %v", err)
	}
	if _, err := os.Stat(pinPath(l3FallbackProgPin)); err == nil {
		t.Fatal("unused program pin must not be written")
	}
}

func TestAttachLockedFailsWhenReadyWriteFails(t *testing.T) {
	cgroup := createSockoptTestCgroup(t)
	env := loadL3FallbackSockoptTestEnv(t)
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	oldReady := l3FallbackReadyPath
	oldCgroup := l3FallbackCgroupPath
	l3FallbackReadyPath = filepath.Join(blocker, "ready")
	l3FallbackCgroupPath = filepath.Join(dir, "cgroup")
	t.Cleanup(func() {
		l3FallbackReadyPath = oldReady
		l3FallbackCgroupPath = oldCgroup
	})
	t.Setenv("CUBE_EGRESS_CGROUP", cgroup)

	s := &l3FallbackSockopt{
		gateway:      ipToUint32(net.ParseIP("169.254.68.5").To4()),
		replacements: env.replacements,
	}
	t.Cleanup(func() {
		s.releaseLinkLocked(true)
		if s.coll != nil {
			s.coll.Close()
		}
	})
	err := s.attachLocked()
	if err == nil {
		t.Fatal("ready write failure must fail attach")
	}
	if bpfTestUnavailable(err) {
		t.Skipf("cgroup getsockopt attach unavailable: %v", err)
	}
}

func TestAttachLockedRetriesPin(t *testing.T) {
	mountBpffs(t)
	cgroup := createSockoptTestCgroup(t)
	env := loadL3FallbackSockoptTestEnv(t)
	dir := t.TempDir()
	oldReady := l3FallbackReadyPath
	oldCgroup := l3FallbackCgroupPath
	l3FallbackReadyPath = filepath.Join(dir, "ready")
	l3FallbackCgroupPath = filepath.Join(dir, "cgroup")
	t.Cleanup(func() {
		l3FallbackReadyPath = oldReady
		l3FallbackCgroupPath = oldCgroup
	})
	t.Setenv("CUBE_EGRESS_CGROUP", cgroup)

	s := &l3FallbackSockopt{
		gateway:      ipToUint32(net.ParseIP("169.254.68.5").To4()),
		replacements: env.replacements,
	}
	t.Cleanup(func() {
		s.releaseLinkLocked(true)
		if s.coll != nil {
			s.coll.Close()
		}
	})
	if err := s.attachLocked(); err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("cgroup getsockopt attach unavailable: %v", err)
		}
		t.Fatalf("attachLocked: %v", err)
	}
	pin := pinPath(l3FallbackLinkPin)
	if _, err := os.Stat(pin); err != nil {
		t.Fatalf("link pin missing after attach: %v", err)
	}
	if err := s.link.Unpin(); err != nil {
		t.Fatalf("unpin link: %v", err)
	}
	if err := s.attachLocked(); err != nil {
		t.Fatalf("pin retry attachLocked: %v", err)
	}
	if _, err := os.Stat(pin); err != nil {
		t.Fatalf("link pin missing after retry: %v", err)
	}
}

func TestAttachLockedPinFailureStillWritesReady(t *testing.T) {
	cgroup := createSockoptTestCgroup(t)
	env := loadL3FallbackSockoptTestEnv(t)
	dir := t.TempDir()
	oldReady := l3FallbackReadyPath
	oldCgroup := l3FallbackCgroupPath
	oldBPF := bpfFSPath
	l3FallbackReadyPath = filepath.Join(dir, "ready")
	l3FallbackCgroupPath = filepath.Join(dir, "cgroup")
	bpfFSPath = dir
	t.Cleanup(func() {
		l3FallbackReadyPath = oldReady
		l3FallbackCgroupPath = oldCgroup
		bpfFSPath = oldBPF
	})
	t.Setenv("CUBE_EGRESS_CGROUP", cgroup)

	s := &l3FallbackSockopt{
		gateway:      ipToUint32(net.ParseIP("169.254.68.5").To4()),
		replacements: env.replacements,
	}
	t.Cleanup(func() {
		s.releaseLinkLocked(true)
		if s.coll != nil {
			s.coll.Close()
		}
	})
	if err := s.attachLocked(); err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("cgroup getsockopt attach unavailable: %v", err)
		}
		t.Fatalf("attachLocked: %v", err)
	}
	if _, err := os.Stat(l3FallbackReadyPath); err != nil {
		t.Fatalf("ready file missing after pin failure: %v", err)
	}
}

func TestAttachLockedFromProcMarker(t *testing.T) {
	if os.Getenv("CUBE_L3_FALLBACK_PROC_HELPER") == "1" {
		os.Exit(runL3FallbackProcHelper())
	}
	if os.Geteuid() != 0 {
		t.Skip("chroot marker helper requires root")
	}

	root := t.TempDir()
	marker := filepath.Join(root, cubeEgressMarkerFile)
	if err := os.MkdirAll(filepath.Dir(marker), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("-- marker\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cgroup := createSockoptTestCgroup(t)
	cmd := exec.Command(os.Args[0], "-test.run", "TestAttachLockedFromProcMarker")
	cmd.Env = append(os.Environ(),
		"CUBE_L3_FALLBACK_PROC_HELPER=1",
		"CUBE_L3_FALLBACK_PROC_ROOT="+root,
		"CUBE_L3_FALLBACK_SOCKOPT_CGROUP="+cgroup,
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	deadline := time.Now().Add(5 * time.Second)
	pid := strconv.Itoa(cmd.Process.Pid)
	for !processLooksLikeCubeEgress(pid) {
		if time.Now().After(deadline) {
			t.Fatal("chroot helper did not present the CubeEgress marker")
		}
		time.Sleep(50 * time.Millisecond)
	}
	got, err := cgroupDirFromProc(pid)
	if err != nil {
		t.Fatal(err)
	}
	if got != cgroup {
		t.Fatalf("marker process cgroup = %s, want %s", got, cgroup)
	}

	env := loadL3FallbackSockoptTestEnv(t)
	dir := t.TempDir()
	oldReady := l3FallbackReadyPath
	oldCgroup := l3FallbackCgroupPath
	l3FallbackReadyPath = filepath.Join(dir, "ready")
	l3FallbackCgroupPath = filepath.Join(dir, "cgroup")
	t.Cleanup(func() {
		l3FallbackReadyPath = oldReady
		l3FallbackCgroupPath = oldCgroup
	})
	t.Setenv("CUBE_EGRESS_CGROUP", "")

	s := &l3FallbackSockopt{
		gateway:      ipToUint32(net.ParseIP("169.254.68.5").To4()),
		replacements: env.replacements,
	}
	t.Cleanup(func() {
		s.releaseLinkLocked(true)
		if s.coll != nil {
			s.coll.Close()
		}
	})
	if err := s.attachToCgroupLocked(got); err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("cgroup getsockopt attach unavailable: %v", err)
		}
		t.Fatalf("attachToCgroupLocked: %v", err)
	}
	if _, err := os.Stat(l3FallbackReadyPath); err != nil {
		t.Fatalf("ready file missing after marker attach: %v", err)
	}
}

func runL3FallbackProcHelper() int {
	cgroup := os.Getenv("CUBE_L3_FALLBACK_SOCKOPT_CGROUP")
	root := os.Getenv("CUBE_L3_FALLBACK_PROC_ROOT")
	if err := os.WriteFile(filepath.Join(cgroup, "cgroup.procs"), []byte(fmt.Sprintf("%d\n", os.Getpid())), 0644); err != nil {
		fmt.Fprintf(os.Stderr, "join cgroup: %v\n", err)
		return 1
	}
	if err := unix.Chroot(root); err != nil {
		fmt.Fprintf(os.Stderr, "chroot: %v\n", err)
		return 1
	}
	if err := os.Chdir("/"); err != nil {
		fmt.Fprintf(os.Stderr, "chdir: %v\n", err)
		return 1
	}
	time.Sleep(30 * time.Second)
	return 0
}

func TestL3FallbackLuaObservesHookMark(t *testing.T) {
	if _, err := exec.LookPath("luajit"); err != nil {
		t.Skip("luajit is required for the Lua+hook test")
	}
	cgroup := createSockoptTestCgroup(t)
	env := loadL3FallbackSockoptTestEnv(t)
	prog := env.coll.Programs["cube_l3_fallback_getsockopt"]
	if prog == nil {
		t.Fatal("cube_l3_fallback_getsockopt program missing")
	}
	lnk, err := link.AttachCgroup(link.CgroupOptions{
		Path:    cgroup,
		Attach:  ebpf.AttachCGroupGetsockopt,
		Program: prog,
	})
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("cgroup getsockopt attach unavailable: %v", err)
		}
		t.Fatalf("attach getsockopt: %v", err)
	}
	t.Cleanup(func() { _ = lnk.Close() })

	cmd := exec.Command("luajit", "tests/bpf_session_hook_test.lua")
	cmd.Dir = filepath.Join("..", "..", "CubeEgress")
	cmd.Env = append(os.Environ(), "CUBE_L3_FALLBACK_SOCKOPT_CGROUP="+cgroup)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("lua listen: %v", err)
	}
	var localIP, remoteIP string
	var localPort, remotePort uint16
	if _, err := fmt.Sscanf(strings.TrimSpace(line), "LISTEN %s %d PEER %s %d", &localIP, &localPort, &remoteIP, &remotePort); err != nil {
		t.Fatalf("lua listen line %q: %v", line, err)
	}

	ifindex := uint32(4343)
	sandboxIP := ipToUint32(net.ParseIP(remoteIP).To4())
	destIP := ipToUint32(net.ParseIP(localIP).To4())
	if err := env.mvmip.Put(sandboxIP, ifindex); err != nil {
		t.Fatalf("insert mvmip_to_ifindex: %v", err)
	}
	ikey := sessionKey{
		SourceIP:   destIP,
		TargetIP:   sandboxIP,
		SourcePort: htonsPort(localPort),
		TargetPort: htonsPort(remotePort),
		Protocol:   ipprotoTCP,
	}
	if err := env.ingress.Put(ikey, ingressSessionValue{Version: 1, VMIP: sandboxIP, VMPort: htonsPort(remotePort)}); err != nil {
		t.Fatalf("insert ingress session: %v", err)
	}
	if _, err := io.WriteString(stdin, "CHECK\n"); err != nil {
		t.Fatal(err)
	}
	result, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("lua result: %v", err)
	}
	if strings.TrimSpace(result) != "ALLOW" {
		t.Fatalf("lua hook verdict %q, want ALLOW", strings.TrimSpace(result))
	}
}

func TestL3FallbackGetsockoptLiveVerdict(t *testing.T) {
	if os.Getenv("CUBE_L3_FALLBACK_SOCKOPT_HELPER") == "1" {
		os.Exit(runL3FallbackSockoptHelper())
	}

	cgroup := createSockoptTestCgroup(t)
	env := loadL3FallbackSockoptTestEnv(t)
	prog := env.coll.Programs["cube_l3_fallback_getsockopt"]
	if prog == nil {
		t.Fatal("cube_l3_fallback_getsockopt program missing")
	}
	lnk, err := link.AttachCgroup(link.CgroupOptions{
		Path:    cgroup,
		Attach:  ebpf.AttachCGroupGetsockopt,
		Program: prog,
	})
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("cgroup getsockopt attach unavailable: %v", err)
		}
		t.Fatalf("attach getsockopt: %v", err)
	}
	t.Cleanup(func() { _ = lnk.Close() })

	helper := startL3FallbackSockoptHelper(t, cgroup)
	localIP, localPort := helper.localIP, helper.localPort
	if localIP.Equal(helper.remoteIP) {
		t.Fatalf("TPROXY tuple needs distinct destination and sandbox IPs, both %s", localIP)
	}
	if localPort == helper.remotePort {
		t.Fatalf("TPROXY tuple needs distinct destination and sandbox ports, both %d", localPort)
	}

	if got := helper.mark(t); got != 0 {
		t.Fatalf("missing ingress session mark=%d, want 0", got)
	}

	ifindex := uint32(4242)
	sandboxIP := ipToUint32(helper.remoteIP)
	destIP := ipToUint32(localIP)
	if err := env.mvmip.Put(sandboxIP, ifindex); err != nil {
		t.Fatalf("insert mvmip_to_ifindex: %v", err)
	}
	// A swapped 5-tuple must miss: GETSOCKOPT keys ingress_sessions as
	// dest ↔ sandbox, matching the TPROXY accept socket.
	swapped := sessionKey{
		SourceIP:   sandboxIP,
		TargetIP:   destIP,
		SourcePort: htonsPort(helper.remotePort),
		TargetPort: htonsPort(localPort),
		Protocol:   ipprotoTCP,
	}
	if err := env.ingress.Put(swapped, ingressSessionValue{Version: 1, VMIP: destIP, VMPort: htonsPort(localPort)}); err != nil {
		t.Fatalf("insert swapped ingress session: %v", err)
	}
	if got := helper.mark(t); got != 0 {
		t.Fatalf("swapped ingress session mark=%d, want 0", got)
	}
	if err := env.ingress.Delete(swapped); err != nil {
		t.Fatalf("delete swapped ingress session: %v", err)
	}

	ikey := sessionKey{
		SourceIP:   destIP,
		TargetIP:   sandboxIP,
		SourcePort: htonsPort(localPort),
		TargetPort: htonsPort(helper.remotePort),
		Protocol:   ipprotoTCP,
	}
	if err := env.ingress.Put(ikey, ingressSessionValue{Version: 1, VMIP: sandboxIP, VMPort: htonsPort(helper.remotePort)}); err != nil {
		t.Fatalf("insert ingress session: %v", err)
	}

	allowInner := newSockoptInnerMap(t, env.allowSpec, "allow_sockopt")
	if err := env.allowOut.Put(ifindex, allowInner); err != nil {
		t.Fatalf("attach allow inner map: %v", err)
	}
	denyInner := newSockoptInnerMap(t, env.denySpec, "deny_sockopt")
	if err := env.denyOut.Put(ifindex, denyInner); err != nil {
		t.Fatalf("attach deny inner map: %v", err)
	}
	denyAll := mustParseCIDRForTest(t, "0.0.0.0/0")
	denyValue := uint32(1)
	if err := denyInner.Put(&denyAll, &denyValue); err != nil {
		t.Fatalf("insert deny-all: %v", err)
	}

	dport := htonsPort(localPort)
	l7Key := lpmKeyV3{Prefixlen: 58, IP: destIP, Port: dport, Proto: ipprotoTCP}
	if err := allowInner.Put(&l7Key, &netPolicyValueV3{
		Flags: uint8(netPolicyFlagL7Required), Scheme: L7SchemeHTTPS, KeyPrefixlen: 58,
	}); err != nil {
		t.Fatalf("insert /58 L7 row: %v", err)
	}
	if got := helper.mark(t); got != 0 {
		t.Fatalf("/58 L7 row is not an L3 grant, mark=%d, want 0", got)
	}

	l3Key := lpmKeyV3{Prefixlen: 32, IP: destIP}
	if err := allowInner.Put(&l3Key, &netPolicyValueV3{KeyPrefixlen: 32}); err != nil {
		t.Fatalf("insert /32 allow: %v", err)
	}
	if got := helper.mark(t); got != l3FallbackAllowMark {
		t.Fatalf("/58 L7 row must stay invisible to /56 fallback, mark=%d, want %d", got, l3FallbackAllowMark)
	}

	if err := allowInner.Delete(&l3Key); err != nil {
		t.Fatalf("delete /32 allow: %v", err)
	}
	if got := helper.mark(t); got != 0 {
		t.Fatalf("L3 deny mark=%d, want 0", got)
	}

	if err := allowInner.Put(&l3Key, &netPolicyValueV3{KeyPrefixlen: 32, ExpiresAtNS: 1}); err != nil {
		t.Fatalf("insert expired /32 allow: %v", err)
	}
	if got := helper.mark(t); got != 0 {
		t.Fatalf("expired /32 allow must not grant L3, mark=%d, want 0", got)
	}
	if err := allowInner.Delete(&l3Key); err != nil {
		t.Fatalf("delete expired /32 allow: %v", err)
	}

	if err := denyInner.Delete(&denyAll); err != nil {
		t.Fatalf("delete deny-all: %v", err)
	}
	if got := helper.mark(t); got != l3FallbackAllowMark {
		t.Fatalf("default allow mark=%d, want %d", got, l3FallbackAllowMark)
	}

	if err := env.mvmip.Delete(sandboxIP); err != nil {
		t.Fatalf("delete mvmip_to_ifindex: %v", err)
	}
	if got := helper.mark(t); got != 0 {
		t.Fatalf("missing mvmip_to_ifindex mark=%d, want 0", got)
	}
}

type l3FallbackSockoptTestEnv struct {
	coll         *ebpf.Collection
	replacements map[string]*ebpf.Map
	mvmip        *ebpf.Map
	ingress      *ebpf.Map
	allowOut     *ebpf.Map
	denyOut      *ebpf.Map
	allowSpec    *ebpf.MapSpec
	denySpec     *ebpf.MapSpec
}

func loadL3FallbackSockoptTestEnv(t *testing.T) *l3FallbackSockoptTestEnv {
	t.Helper()

	spec, err := loadL7fallback()
	if err != nil {
		t.Fatalf("load l7 fallback spec: %v", err)
	}
	allowSpec := spec.Maps[MapNameAllowOutV3]
	denySpec := spec.Maps[MapNameDenyOut]
	if allowSpec == nil || allowSpec.InnerMap == nil || denySpec == nil || denySpec.InnerMap == nil {
		t.Fatal("l7 fallback map specs or inner templates missing")
	}
	env := &l3FallbackSockoptTestEnv{
		allowSpec: allowSpec.InnerMap.Copy(),
		denySpec:  denySpec.InnerMap.Copy(),
	}
	for name, mapSpec := range spec.Maps {
		switch name {
		case MapNameMVMIPToIfindex, MapNameIngressSessions, MapNameAllowOutV3, MapNameDenyOut, ".rodata", ".bss", ".data":
			mapSpec.Pinning = ebpf.PinNone
		default:
			delete(spec.Maps, name)
		}
	}
	if spec.Variables[globalNameMVMGatewayIP] != nil {
		if err := spec.Variables[globalNameMVMGatewayIP].Set(ipToUint32(net.ParseIP("169.254.68.5").To4())); err != nil {
			t.Fatalf("set mvm_gateway_ip: %v", err)
		}
	}
	coll, err := ebpf.NewCollection(spec)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF sockopt test unavailable: %v", err)
		}
		t.Fatalf("load l7 fallback collection: %v", err)
	}
	t.Cleanup(coll.Close)
	env.coll = coll
	env.mvmip = coll.Maps[MapNameMVMIPToIfindex]
	env.ingress = coll.Maps[MapNameIngressSessions]
	env.allowOut = coll.Maps[MapNameAllowOutV3]
	env.denyOut = coll.Maps[MapNameDenyOut]
	if env.mvmip == nil || env.ingress == nil || env.allowOut == nil || env.denyOut == nil {
		t.Fatal("l7 fallback maps missing")
	}
	env.replacements = map[string]*ebpf.Map{
		MapNameMVMIPToIfindex:  env.mvmip,
		MapNameIngressSessions: env.ingress,
		MapNameAllowOutV3:      env.allowOut,
		MapNameDenyOut:         env.denyOut,
	}
	return env
}

func newSockoptInnerMap(t *testing.T, spec *ebpf.MapSpec, name string) *ebpf.Map {
	t.Helper()
	innerSpec := spec.Copy()
	innerSpec.Name = name
	innerSpec.Pinning = ebpf.PinNone
	inner, err := ebpf.NewMap(innerSpec)
	if err != nil {
		if bpfTestUnavailable(err) {
			t.Skipf("kernel BPF LPM trie unavailable: %v", err)
		}
		t.Fatalf("create %s: %v", name, err)
	}
	t.Cleanup(func() { _ = inner.Close() })
	return inner
}

func createSockoptTestCgroup(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(cgroupRoot, fmt.Sprintf("cube-l3-fallback-test-%d", os.Getpid()))
	if err := os.Mkdir(dir, 0755); err != nil {
		if os.IsPermission(err) || os.IsNotExist(err) {
			t.Skipf("cgroup create unavailable: %v", err)
		}
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = os.Remove(dir) })
	return dir
}

type l3FallbackSockoptHelper struct {
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     *bufio.Reader
	localIP    net.IP
	localPort  uint16
	remoteIP   net.IP
	remotePort uint16
}

func startL3FallbackSockoptHelper(t *testing.T, cgroup string) *l3FallbackSockoptHelper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run", "TestL3FallbackGetsockoptLiveVerdict")
	cmd.Env = append(os.Environ(),
		"CUBE_L3_FALLBACK_SOCKOPT_HELPER=1",
		"CUBE_L3_FALLBACK_SOCKOPT_CGROUP="+cgroup,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("helper listen: %v", err)
	}
	var localIP string
	var localPort, remotePort uint16
	var remoteIP string
	if _, err := fmt.Sscanf(strings.TrimSpace(line), "LISTEN %s %d PEER %s %d", &localIP, &localPort, &remoteIP, &remotePort); err != nil {
		t.Fatalf("helper listen line %q: %v", line, err)
	}
	return &l3FallbackSockoptHelper{
		cmd:        cmd,
		stdin:      stdin,
		stdout:     reader,
		localIP:    net.ParseIP(localIP).To4(),
		localPort:  localPort,
		remoteIP:   net.ParseIP(remoteIP).To4(),
		remotePort: remotePort,
	}
}

func (h *l3FallbackSockoptHelper) mark(t *testing.T) int {
	t.Helper()
	if _, err := io.WriteString(h.stdin, "CHECK\n"); err != nil {
		t.Fatalf("helper check: %v", err)
	}
	done := make(chan string, 1)
	go func() {
		line, err := h.stdout.ReadString('\n')
		if err != nil {
			done <- "ERR " + err.Error()
			return
		}
		done <- strings.TrimSpace(line)
	}()
	select {
	case line := <-done:
		var mark int
		if _, err := fmt.Sscanf(line, "MARK %d", &mark); err != nil {
			t.Fatalf("helper mark line %q: %v", line, err)
		}
		return mark
	case <-time.After(5 * time.Second):
		t.Fatal("helper mark timed out")
		return 0
	}
}

func runL3FallbackSockoptHelper() int {
	cgroup := os.Getenv("CUBE_L3_FALLBACK_SOCKOPT_CGROUP")
	if err := os.WriteFile(filepath.Join(cgroup, "cgroup.procs"), []byte(fmt.Sprintf("%d\n", os.Getpid())), 0644); err != nil {
		fmt.Fprintf(os.Stderr, "join cgroup: %v\n", err)
		return 1
	}
	// Distinct addresses so a swapped TPROXY tuple cannot hide behind
	// loopback's identical source and destination IP.
	ln, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen: %v\n", err)
		return 1
	}
	defer ln.Close()
	addr := ln.Addr().(*net.TCPAddr)

	client, err := net.DialTCP("tcp", &net.TCPAddr{IP: net.ParseIP("127.0.0.3")}, addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dial: %v\n", err)
		return 1
	}
	defer client.Close()
	server, err := ln.Accept()
	if err != nil {
		fmt.Fprintf(os.Stderr, "accept: %v\n", err)
		return 1
	}
	defer server.Close()

	remote := client.LocalAddr().(*net.TCPAddr)
	fmt.Printf("LISTEN %s %d PEER %s %d\n", addr.IP.String(), addr.Port, remote.IP.String(), remote.Port)

	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return 0
		}
		if strings.TrimSpace(line) != "CHECK" {
			continue
		}
		tcp := server.(*net.TCPConn)
		raw, err := tcp.SyscallConn()
		if err != nil {
			fmt.Fprintf(os.Stderr, "syscall conn: %v\n", err)
			return 1
		}
		mark := 0
		var sockErr error
		if err := raw.Control(func(fd uintptr) {
			mark, sockErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK)
		}); err != nil {
			fmt.Fprintf(os.Stderr, "control: %v\n", err)
			return 1
		}
		if sockErr != nil {
			fmt.Fprintf(os.Stderr, "getsockopt: %v\n", sockErr)
			return 1
		}
		fmt.Printf("MARK %d\n", mark)
	}
}
