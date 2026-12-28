// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const cubestorBindingsDir = "/run/cubestor/bindings"

// errCubestorBindingNotFound indicates that the block device itself is live
// and attached (valid block node with non-zero sectors), but no unified binding
// record exists at /run/cubestor/bindings/<major>:<minor> (e.g. a device kept
// across an online NVMe upgrade from a pre-binding cubestord/cubestorcli).
var errCubestorBindingNotFound = errors.New("cubestor unified binding not found")

var errCubestorDeviceNotAttached = errors.New("not attached")
var errCubestorStaleBinding = errors.New("stale cubestor binding")

// cubestorDeviceIdentity captures the frontend-neutral binding identity read
// from /dev/... (<major>:<minor>), /sys/dev/block/<major>:<minor> (sysfs_ino
// and size), and /run/cubestor/bindings/<major>:<minor> (export, instance,
// control, gen).
//
// Checking both sysfs_ino (catches kernel <major>:<minor> reuse on dynamic
// devices such as NVMe and ublk) and gen (catches same-slot re-attach on static
// slots such as NBD) prevents stale cache hits across all frontends without
// Cubelet knowing frontend-specific protocols.
type cubestorDeviceIdentity struct {
	Major     uint32
	Minor     uint32
	SysfsIno  uint64
	Gen       uint64
	Frontend  string
	Name      string
	Instance  string
	Control   string
	SizeBytes uint64
}

func (id cubestorDeviceIdentity) matchesCached(expected cubestorDeviceIdentity) bool {
	return id.Major == expected.Major &&
		id.Minor == expected.Minor &&
		id.SysfsIno == expected.SysfsIno &&
		id.Gen == expected.Gen &&
		id.Frontend == expected.Frontend &&
		id.Name == expected.Name &&
		id.Instance == expected.Instance
}

type cubestorConfig struct {
	ControlSocket   string
	FrontendType    string
	Listen          string
	LocalDir        string
	SharedDir       string
	HasSharedPlugin bool
}

// defaultCubestorListen matches Cubestor's config.rs default loopback listen
// address when [frontend] listen is omitted for a known frontend type.
func defaultCubestorListen(frontendType string) string {
	switch strings.ToLower(strings.TrimSpace(frontendType)) {
	case "", "nvme":
		return "127.0.0.1:4420"
	case "nbd":
		return "127.0.0.1:10809"
	case "ublk":
		return "127.0.0.1:10810"
	default:
		return ""
	}
}

// normalizeCubestorEndpoint canonicalizes a Cubestor listen/control endpoint
// using the same prefix rules as Cubestor's control::parse_endpoint:
//   - "unix:///path" or "unix:/path" -> cleaned "/path"
//   - "tcp:127.0.0.1:4420"           -> "127.0.0.1:4420"
//   - "/path/to/sock"                -> cleaned "/path/to/sock"
func normalizeCubestorEndpoint(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if path, ok := strings.CutPrefix(raw, "unix:"); ok {
		path = strings.TrimPrefix(path, "//")
		if path == "" {
			return ""
		}
		return filepath.Clean(path)
	}
	if tcp, ok := strings.CutPrefix(raw, "tcp:"); ok {
		return strings.TrimSpace(tcp)
	}
	if strings.HasPrefix(raw, "/") {
		return filepath.Clean(raw)
	}
	return raw
}

// cubestorEndpointMatches reports whether a normalized binding endpoint matches
// a configured store endpoint. When the configured endpoint requests an
// ephemeral TCP port (":0"), any bound port on the same host matches.
func cubestorEndpointMatches(configured, reported string) bool {
	if configured == reported {
		return true
	}
	cfgHost, cfgPort, err := net.SplitHostPort(configured)
	if err != nil || cfgPort != "0" {
		return false
	}
	repHost, repPort, err := net.SplitHostPort(reported)
	if err != nil || repPort == "" || repPort == "0" {
		return false
	}
	return cfgHost == repHost
}

// listenEndpoint returns the normalized [frontend] listen endpoint from
// cubestor.conf, or empty when omitted (e.g. frontends that rely on cubestord
// defaults).
func (c cubestorConfig) listenEndpoint() string {
	return normalizeCubestorEndpoint(c.Listen)
}

// controlEndpoint returns the normalized [common] control-socket from
// cubestor.conf, if configured.
func (c cubestorConfig) controlEndpoint() string {
	return normalizeCubestorEndpoint(c.ControlSocket)
}

// frontendEndpoint returns the canonical daemon endpoint configured in
// cubestor.conf without hardcoding any specific frontend type or default port.
func (c cubestorConfig) frontendEndpoint() string {
	if ep := c.listenEndpoint(); ep != "" {
		return ep
	}
	return c.controlEndpoint()
}

// parseCubestorDevicePath validates a block device path returned by cubestorcli
// without restricting to specific frontend prefixes (nbd, nvme, ublk, etc.).
// Any clean absolute path strictly under /dev/ is accepted.
func parseCubestorDevicePath(device string) (string, bool) {
	device = strings.TrimSpace(device)
	if !strings.HasPrefix(device, "/dev/") || len(device) <= len("/dev/") {
		return "", false
	}
	if filepath.Clean(device) != device {
		return "", false
	}
	return device, true
}

// parseCubestorDeviceToken resolves the first column of `cubestorcli devices`
// into a canonical /dev/... path. It accepts either a bare device name
// (e.g. "nbd7", "nvme1n1", "ublkb0") or a full /dev/... path.
func parseCubestorDeviceToken(token string) (string, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", false
	}
	if strings.HasPrefix(token, "/dev/") {
		return parseCubestorDevicePath(token)
	}
	if strings.ContainsRune(token, '/') || token == "." || token == ".." {
		return "", false
	}
	return parseCubestorDevicePath(filepath.Join("/dev", token))
}

type cubestorSysOps struct {
	statBlockDev func(path string) (major, minor uint32, err error)
	statSysfsIno func(path string) (uint64, error)
	readFile     func(path string) ([]byte, error)
	bindingsDir  string
}

func defaultCubestorSysOps() cubestorSysOps {
	return cubestorSysOps{
		statBlockDev: statBlockDeviceMajorMinor,
		statSysfsIno: statPathInode,
		readFile:     os.ReadFile,
		bindingsDir:  cubestorBindingsDir,
	}
}

func statBlockDeviceMajorMinor(path string) (uint32, uint32, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, 0, err
	}
	if (st.Mode & unix.S_IFMT) != unix.S_IFBLK {
		return 0, 0, fmt.Errorf("%s is not a block device", path)
	}
	return unix.Major(st.Rdev), unix.Minor(st.Rdev), nil
}

func statPathInode(path string) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, err
	}
	return st.Ino, nil
}

func (s *HybridStore) deviceIdentity(device string) (cubestorDeviceIdentity, error) {
	if s.readDevice != nil {
		return s.readDevice(device)
	}
	return readCubestorDeviceIdentityWith(defaultCubestorSysOps(), device)
}

func (s *HybridStore) identityMatchesStore(id cubestorDeviceIdentity) bool {
	matched := false
	if s.listenEndpoint != "" {
		if !cubestorEndpointMatches(s.listenEndpoint, id.Instance) {
			return false
		}
		matched = true
	}
	// Bindings written by daemons without a control socket omit control=; only
	// enforce a control match when the record carries a control endpoint.
	if s.controlSocket != "" && id.Control != "" {
		if !cubestorEndpointMatches(s.controlSocket, id.Control) {
			return false
		}
		matched = true
	}
	// Only fall back to legacy socketPath matching when no cubestor.conf is
	// configured. Require at least one positive ownership match so we never
	// fail open when neither listen nor control-socket can verify the binding.
	if !matched && s.configPath == "" && s.listenEndpoint == "" && s.controlSocket == "" && s.socketPath != "" {
		sock := normalizeCubestorEndpoint(s.socketPath)
		if cubestorEndpointMatches(sock, id.Instance) || cubestorEndpointMatches(sock, id.Control) {
			matched = true
		}
	}
	return matched
}

// readCubestorDeviceIdentityWith verifies device against live kernel sysfs
// (/sys/dev/block/<major>:<minor>) and the unified Cubestor binding record
// (/run/cubestor/bindings/<major>:<minor>).
func readCubestorDeviceIdentityWith(ops cubestorSysOps, device string) (cubestorDeviceIdentity, error) {
	var id cubestorDeviceIdentity
	cleanDev, ok := parseCubestorDevicePath(device)
	if !ok {
		return id, fmt.Errorf("invalid cubestor block device %q", device)
	}
	major, minor, err := ops.statBlockDev(cleanDev)
	if err != nil {
		return id, err
	}
	mm := fmt.Sprintf("%d:%d", major, minor)
	sysfsDir := filepath.Join("/sys/dev/block", mm)
	liveIno, err := ops.statSysfsIno(sysfsDir)
	if err != nil {
		return id, err
	}
	rawSize, err := ops.readFile(filepath.Join(sysfsDir, "size"))
	if err != nil {
		return id, err
	}
	sectors, err := strconv.ParseUint(strings.TrimSpace(string(rawSize)), 10, 64)
	if err != nil {
		return id, fmt.Errorf("parse block device %s size: %w", cleanDev, err)
	}
	if sectors == 0 {
		return id, fmt.Errorf("cubestor block device %s is %w", cleanDev, errCubestorDeviceNotAttached)
	}

	bindPath := filepath.Join(ops.bindingsDir, mm)
	rawBinding, err := ops.readFile(bindPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			id.SysfsIno = liveIno
			return id, fmt.Errorf("%w: %s", errCubestorBindingNotFound, bindPath)
		}
		return id, err
	}
	parsed, devName, err := parseCubestorUnifiedBinding(string(rawBinding), major, minor)
	if err != nil {
		return id, fmt.Errorf("%s: %w", bindPath, err)
	}
	if parsed.SysfsIno != liveIno {
		id.SysfsIno = liveIno
		return id, fmt.Errorf("%w %s: sysfs_ino=%d live=%d", errCubestorStaleBinding, bindPath, parsed.SysfsIno, liveIno)
	}
	// Direct /dev/<name> paths must match the binding's dev basename;
	// subdirectory alias paths (e.g. /dev/cubestor/<alias>, /dev/mapper/<name>)
	// rely on major:minor, live sysfs_ino, gen, export, and instance/control.
	if filepath.Dir(cleanDev) == "/dev" && filepath.Base(cleanDev) != devName {
		return id, fmt.Errorf("cubestor binding %s device mismatch: dev=%q path=%q", bindPath, devName, cleanDev)
	}
	parsed.SizeBytes = sectors * 512
	return parsed, nil
}

// parseCubestorUnifiedBinding parses a /run/cubestor/bindings/<major>:<minor>
// key=value record written by cubestord / cubestorcli (version=1).
func parseCubestorUnifiedBinding(text string, major, minor uint32) (cubestorDeviceIdentity, string, error) {
	var (
		id      cubestorDeviceIdentity
		version string
		devName string
	)
	id.Major = major
	id.Minor = minor
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "version":
			version = v
		case "frontend":
			id.Frontend = v
		case "dev":
			devName = v
		case "sysfs_ino":
			ino, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return id, "", fmt.Errorf("invalid sysfs_ino %q", v)
			}
			id.SysfsIno = ino
		case "export":
			id.Name = v
		case "instance":
			id.Instance = normalizeCubestorEndpoint(v)
		case "control":
			id.Control = normalizeCubestorEndpoint(v)
		case "gen":
			gen, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return id, "", fmt.Errorf("invalid gen %q", v)
			}
			id.Gen = gen
		}
	}
	if version != "1" {
		return id, "", fmt.Errorf("unsupported binding version %q", version)
	}
	if id.Frontend == "" || devName == "" || id.Name == "" || id.Instance == "" || id.SysfsIno == 0 || id.Gen == 0 {
		return id, "", fmt.Errorf("incomplete unified binding record")
	}
	return id, devName, nil
}

// stripCubestorConfigComment strips unquoted inline '#' comments to match
// Cubestor's config::strip_comment.
func stripCubestorConfigComment(line string) string {
	inQuote := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"':
			inQuote = !inQuote
		case '#':
			if !inQuote {
				return line[:i]
			}
		}
	}
	return line
}

// parseCubestorConfig parses the minimal subset of cubestor.conf needed by
// Cubelet: [common] (control-socket), [frontend] (type, listen), and [backend]
// (local-dir, shared-dir, shared plugins), aligning comment stripping, key
// normalization ('_' -> '-'), and default listen ports with Cubestor.
func parseCubestorConfig(read func(string) ([]byte, error), path string) (cubestorConfig, error) {
	var cfg cubestorConfig
	raw, err := read(path)
	if err != nil {
		return cfg, err
	}
	section := "common"
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(stripCubestorConfigComment(line))
		if line == "" || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(strings.Trim(line, "[]")))
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(key)), "_", "-")
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch section {
		case "common":
			switch key {
			case "control-socket":
				cfg.ControlSocket = value
			}
		case "frontend":
			switch key {
			case "type":
				cfg.FrontendType = strings.ToLower(value)
			case "listen":
				cfg.Listen = value
			}
		case "backend":
			switch key {
			case "local-dir":
				cfg.LocalDir = value
			case "shared-dir":
				cfg.SharedDir = value
			case "shared-plugin-so", "shared-plugin-grpc":
				if value != "" {
					cfg.HasSharedPlugin = true
				}
			}
		}
	}
	if cfg.Listen == "" {
		cfg.Listen = defaultCubestorListen(cfg.FrontendType)
	}
	return cfg, nil
}
