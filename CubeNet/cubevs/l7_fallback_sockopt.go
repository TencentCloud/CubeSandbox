package cubevs

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"golang.org/x/sys/unix"
)

const (
	l3FallbackAttachPeriod = 2 * time.Second
	cgroupRoot             = "/sys/fs/cgroup"
	l3FallbackProgPin      = "cube_l3_fallback_getsockopt"
	l3FallbackLinkPin      = "cube_l3_fallback_getsockopt_link"
	cubeEgressMarkerFile   = "usr/local/openresty/nginx/lua/bpf_session.lua"
)

var (
	l3FallbackReadyPath  = "/data/cubelet/state/l3-fallback/ready"
	l3FallbackCgroupPath = "/data/cubelet/state/l3-fallback/cgroup"
)

type l3FallbackSockopt struct {
	mu           sync.Mutex
	coll         *ebpf.Collection
	prog         *ebpf.Program
	link         link.Link
	cgroup       string
	maps         []*ebpf.Map
	gateway      uint32
	replacements map[string]*ebpf.Map
}

var (
	l3FallbackStartOnce sync.Once
	l3FallbackHandle    *l3FallbackSockopt
)

func mapsReady() bool {
	for _, name := range []string{
		MapNameMVMIPToIfindex,
		MapNameIngressSessions,
		MapNameAllowOutV3,
		MapNameDenyOut,
	} {
		if _, err := os.Stat(pinPath(name)); err != nil {
			return false
		}
	}
	return true
}

func loadPinnedMapsForSockopt() (map[string]*ebpf.Map, []*ebpf.Map, error) {
	names := []string{
		MapNameMVMIPToIfindex,
		MapNameIngressSessions,
		MapNameAllowOutV3,
		MapNameDenyOut,
	}
	replacements := make(map[string]*ebpf.Map, len(names))
	opened := make([]*ebpf.Map, 0, len(names))
	for _, name := range names {
		m, err := loadPinnedMap(name)
		if err != nil {
			for _, openedMap := range opened {
				openedMap.Close()
			}
			return nil, nil, err
		}
		replacements[name] = m
		opened = append(opened, m)
	}
	return replacements, opened, nil
}

func loadL3FallbackProgram(gateway uint32, replacements map[string]*ebpf.Map) (*ebpf.Collection, *ebpf.Program, []*ebpf.Map, error) {
	var opened []*ebpf.Map
	if replacements == nil {
		var err error
		replacements, opened, err = loadPinnedMapsForSockopt()
		if err != nil {
			return nil, nil, nil, err
		}
	}
	spec, err := loadL7fallback()
	if err != nil {
		for _, m := range opened {
			m.Close()
		}
		return nil, nil, nil, fmt.Errorf("load l7 fallback sockopt spec: %w", err)
	}
	if spec.Variables[globalNameMVMGatewayIP] == nil {
		for _, m := range opened {
			m.Close()
		}
		return nil, nil, nil, fmt.Errorf("mvm_gateway_ip variable missing")
	}
	if err := spec.Variables[globalNameMVMGatewayIP].Set(gateway); err != nil {
		for _, m := range opened {
			m.Close()
		}
		return nil, nil, nil, fmt.Errorf("set mvm_gateway_ip: %w", err)
	}
	coll, err := ebpf.NewCollectionWithOptions(spec, ebpf.CollectionOptions{
		MapReplacements: replacements,
	})
	if err != nil {
		for _, m := range opened {
			m.Close()
		}
		return nil, nil, nil, fmt.Errorf("load l7 fallback sockopt collection: %w", err)
	}
	prog := coll.Programs["cube_l3_fallback_getsockopt"]
	if prog == nil {
		coll.Close()
		for _, m := range opened {
			m.Close()
		}
		return nil, nil, nil, fmt.Errorf("cube_l3_fallback_getsockopt program missing")
	}
	return coll, prog, opened, nil
}

func processRootLooksLikeCubeEgress(root string) bool {
	_, err := os.Stat(filepath.Join(root, cubeEgressMarkerFile))
	return err == nil
}

func processLooksLikeCubeEgress(pid string) bool {
	// Identify CubeEgress by a file that exists in the container root for
	// both start.sh and nginx. Host processes inherit .one-click.env, so
	// CUBE_EGRESS_* environment variables are not a unique identity.
	return processRootLooksLikeCubeEgress(filepath.Join("/proc", pid, "root"))
}

func cgroupDirFromProc(pid string) (string, error) {
	cgroupBytes, err := os.ReadFile(filepath.Join("/proc", pid, "cgroup"))
	if err != nil {
		return "", err
	}
	return cgroupDirFromContent(string(cgroupBytes))
}

func cgroupDirFromContent(content string) (string, error) {
	var fallback string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		rel := strings.TrimPrefix(parts[2], "/")
		if parts[0] == "0" && parts[1] == "" {
			full := filepath.Join(cgroupRoot, rel)
			if st, err := os.Stat(full); err == nil && st.IsDir() {
				return full, nil
			}
		}
		if fallback == "" {
			candidate := filepath.Join(cgroupRoot, rel)
			if st, err := os.Stat(candidate); err == nil && st.IsDir() {
				fallback = candidate
			}
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("cgroup path not found")
}

func findCubeEgressCgroupFromProc() (string, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid := entry.Name()
		if pid[0] < '0' || pid[0] > '9' {
			continue
		}
		if !processLooksLikeCubeEgress(pid) {
			continue
		}
		cgroup, err := cgroupDirFromProc(pid)
		if err == nil {
			return cgroup, nil
		}
	}
	return "", fmt.Errorf("cube-egress process not found")
}

func cgroupContainsCubeEgress(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return false
	}
	for _, pid := range strings.Fields(string(data)) {
		if processLooksLikeCubeEgress(pid) {
			return true
		}
	}
	return false
}

func findCubeEgressCgroupFromSiblings() (string, error) {
	self, err := cgroupDirFromProc("self")
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(self)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(parent, entry.Name())
		if cgroupContainsCubeEgress(dir) {
			return dir, nil
		}
	}
	return "", fmt.Errorf("cube-egress sibling cgroup not found")
}

func findCubeEgressCgroupFromDocker() (string, error) {
	name := strings.TrimSpace(os.Getenv("CUBE_EGRESS_CONTAINER"))
	if name == "" {
		name = "cube-egress"
	}
	out, err := exec.Command("docker", "inspect", "-f", "{{.State.Pid}}", name).Output()
	if err != nil {
		return "", err
	}
	pid := strings.TrimSpace(string(out))
	if pid == "" || pid == "0" {
		return "", fmt.Errorf("cube-egress container pid missing")
	}
	if !processLooksLikeCubeEgress(pid) {
		return "", fmt.Errorf("cube-egress container pid %s is not a CubeEgress process", pid)
	}
	return cgroupDirFromProc(pid)
}

func findCubeEgressCgroup() (string, error) {
	if override := strings.TrimSpace(os.Getenv("CUBE_EGRESS_CGROUP")); override != "" {
		st, err := os.Stat(override)
		if err != nil || !st.IsDir() {
			return "", fmt.Errorf("CUBE_EGRESS_CGROUP is not a directory: %s", override)
		}
		return override, nil
	}
	if cgroup, err := findCubeEgressCgroupFromDocker(); err == nil {
		return cgroup, nil
	}
	if cgroup, err := findCubeEgressCgroupFromProc(); err == nil {
		return cgroup, nil
	}
	return findCubeEgressCgroupFromSiblings()
}

func ensureL3FallbackStateDir() error {
	dir := filepath.Dir(l3FallbackReadyPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	return os.Chmod(dir, 0755)
}

func writeReadyFile(ready bool) error {
	if ready {
		if err := ensureL3FallbackStateDir(); err != nil {
			return err
		}
		return os.WriteFile(l3FallbackReadyPath, []byte("ready\n"), 0644)
	}
	err := os.Remove(l3FallbackReadyPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func writeCgroupRecord(cgroup string) error {
	if err := ensureL3FallbackStateDir(); err != nil {
		return err
	}
	return os.WriteFile(l3FallbackCgroupPath, []byte(cgroup+"\n"), 0644)
}

func recordedCgroup() string {
	data, err := os.ReadFile(l3FallbackCgroupPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func cgroupID(path string) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, err
	}
	return st.Ino, nil
}

func programTag(prog *ebpf.Program) (string, error) {
	info, err := prog.Info()
	if err != nil {
		return "", err
	}
	if info.Tag == "" {
		return "", fmt.Errorf("program tag missing")
	}
	return info.Tag, nil
}

func pinnedLinkMatchesCurrent(lnk link.Link, cgroup string, prog *ebpf.Program) bool {
	info, err := lnk.Info()
	if err != nil {
		return false
	}
	cgroupInfo := info.Cgroup()
	if cgroupInfo == nil {
		return false
	}
	wantID, err := cgroupID(cgroup)
	if err != nil || cgroupInfo.CgroupId != wantID {
		return false
	}
	pinned, err := ebpf.NewProgramFromID(info.Program)
	if err != nil {
		return false
	}
	defer pinned.Close()
	pinnedTag, err := programTag(pinned)
	if err != nil {
		return false
	}
	currentTag, err := programTag(prog)
	if err != nil {
		return false
	}
	return pinnedTag == currentTag
}

func (s *l3FallbackSockopt) releaseLinkLocked(unpin bool) {
	if s.link == nil {
		return
	}
	if unpin {
		_ = s.link.Unpin()
	}
	_ = s.link.Close()
	s.link = nil
	s.cgroup = ""
}

func (s *l3FallbackSockopt) pinLinkLocked() error {
	if s.link == nil {
		return fmt.Errorf("no link to pin")
	}
	path := pinPath(l3FallbackLinkPin)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := s.link.Pin(path); err != nil {
		return fmt.Errorf("pin L3 fallback getsockopt link: %w", err)
	}
	return nil
}

func (s *l3FallbackSockopt) adoptPinnedLocked(cgroup string) (bool, error) {
	if recordedCgroup() != cgroup {
		return false, nil
	}
	if !cgroupContainsCubeEgress(cgroup) && os.Getenv("CUBE_EGRESS_CGROUP") == "" {
		return false, nil
	}
	lnk, err := link.LoadPinnedLink(pinPath(l3FallbackLinkPin), nil)
	if err != nil {
		return false, nil
	}
	if err := s.ensureProgramLocked(); err != nil {
		_ = lnk.Close()
		return false, err
	}
	if !pinnedLinkMatchesCurrent(lnk, cgroup, s.prog) {
		_ = lnk.Close()
		return false, nil
	}
	s.releaseLinkLocked(false)
	s.link = lnk
	s.cgroup = cgroup
	if err := writeReadyFile(true); err != nil {
		return true, err
	}
	log.Printf("cubelet: adopted pinned L3 fallback getsockopt on %s", cgroup)
	return true, nil
}

func (s *l3FallbackSockopt) ensureProgramLocked() error {
	if s.prog != nil {
		return nil
	}
	coll, prog, maps, err := loadL3FallbackProgram(s.gateway, s.replacements)
	if err != nil {
		return err
	}
	s.coll = coll
	s.prog = prog
	s.maps = maps
	return nil
}

func (s *l3FallbackSockopt) attachLocked() error {
	cgroup, err := findCubeEgressCgroup()
	if err != nil {
		if readyErr := writeReadyFile(false); readyErr != nil {
			log.Printf("cubelet: clear L3 fallback ready file: %v", readyErr)
		}
		return err
	}
	return s.attachToCgroupLocked(cgroup)
}

func (s *l3FallbackSockopt) attachToCgroupLocked(cgroup string) error {
	if s.link != nil && s.cgroup == cgroup {
		if err := s.pinLinkLocked(); err != nil {
			log.Printf("cubelet: %v", err)
		}
		if err := writeCgroupRecord(cgroup); err != nil {
			return fmt.Errorf("write L3 fallback cgroup record: %w", err)
		}
		return writeReadyFile(true)
	}
	if s.link == nil {
		adopted, err := s.adoptPinnedLocked(cgroup)
		if err != nil {
			return err
		}
		if adopted {
			return nil
		}
	}
	if err := s.ensureProgramLocked(); err != nil {
		if readyErr := writeReadyFile(false); readyErr != nil {
			log.Printf("cubelet: clear L3 fallback ready file: %v", readyErr)
		}
		return err
	}
	s.releaseLinkLocked(true)
	_ = os.Remove(pinPath(l3FallbackLinkPin))
	_ = os.Remove(pinPath(l3FallbackProgPin))
	lnk, err := link.AttachCgroup(link.CgroupOptions{
		Path:    cgroup,
		Attach:  ebpf.AttachCGroupGetsockopt,
		Program: s.prog,
	})
	if err != nil {
		if readyErr := writeReadyFile(false); readyErr != nil {
			log.Printf("cubelet: clear L3 fallback ready file: %v", readyErr)
		}
		return fmt.Errorf("attach getsockopt to %s: %w", cgroup, err)
	}
	s.link = lnk
	s.cgroup = cgroup
	if err := s.pinLinkLocked(); err != nil {
		// Raw cgroup attach on older kernels survives process exit even
		// without a pin. Keep the live attach and retry pin later.
		log.Printf("cubelet: %v", err)
	}
	if err := writeCgroupRecord(cgroup); err != nil {
		return fmt.Errorf("write L3 fallback cgroup record: %w", err)
	}
	if err := writeReadyFile(true); err != nil {
		return fmt.Errorf("write L3 fallback ready file: %w", err)
	}
	log.Printf("cubelet: attached L3 fallback getsockopt to %s", cgroup)
	return nil
}

func (s *l3FallbackSockopt) loop() {
	ticker := time.NewTicker(l3FallbackAttachPeriod)
	defer ticker.Stop()
	for {
		s.mu.Lock()
		if err := s.attachLocked(); err != nil {
			log.Printf("cubelet: L3 fallback sockopt attach pending: %v", err)
		}
		s.mu.Unlock()
		<-ticker.C
	}
}

// StartL3FallbackSockopt loads the CubeEgress GETSOCKOPT program and keeps it
// attached to the CubeEgress cgroup. Cubelet owns this loop. The cgroup link
// is pinned so a Cubelet restart leaves the hook in place. CubeEgress reads
// SO_MARK on unmatched non-L7-target requests; the program recomputes the
// current L3 fallback verdict at getsockopt time.
func StartL3FallbackSockopt(gatewayIP net.IP) {
	l3FallbackStartOnce.Do(func() {
		ip := gatewayIP.To4()
		if ip == nil {
			ip = net.ParseIP("169.254.68.5").To4()
		}
		gw := ipToUint32(ip)
		if err := writeReadyFile(false); err != nil {
			log.Printf("cubelet: clear L3 fallback ready file: %v", err)
		}
		l3FallbackHandle = &l3FallbackSockopt{gateway: gw}
		go func() {
			for !mapsReady() {
				time.Sleep(l3FallbackAttachPeriod)
				log.Printf("cubelet: waiting for CubeVS pins before L3 fallback sockopt attach")
			}
			l3FallbackHandle.loop()
		}()
	})
}
