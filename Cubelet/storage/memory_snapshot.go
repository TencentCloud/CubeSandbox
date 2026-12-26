// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

// Snapshots with only the pages the VM modified compressed
// (EnvCubeIAASnapshot).
//
// The memory of a snapshot, a pause package or a runtime snapshot, is two
// files: a reflink clone of the memory image the VM was restored from, which
// nothing writes to, and a stream of the pages the VM has modified since. The
// stream is compressed where the pages lie, in the VM, while the VM is
// stopped for the snapshot: the hypervisor names those pages on a socket to
// the process started here ("cubeiaa snap"), which reads them through
// /proc/<pid>/mem of the hypervisor and writes the stream. No byte of guest
// memory reaches the disk uncompressed. The stream is put beside catalog.json
// as DirtyMemoryStreamFile, and the catalog records MemoryEncodingCubeIAADirty
// with the clone as the memory volume.
//
// A VM restored from such a snapshot maps the clone, as it maps a raw image,
// and the decoded pages of the stream are written over it before the VM starts
// ("cubeiaa serve", see MemoryPrefetcher). The pages written are
// anonymous, so the next snapshot finds them as modified again.
//
// The stream is written while the VM is stopped, into the staging directory
// (EnvCubeIAAStagingDir: a fast disk or memory). The VM runs on again as soon
// as the stream is written: writing to a slow disk is throttled to the speed of
// that disk, and the VM is not to be kept for it. The stream is put in place
// right after (MemorySnapper.PutAway), before the package or the snapshot is
// recorded. On XFS it is then left to the kernel to write it to the disk, as
// the pages of a snapshot that is not compressed are, so that a pause or a
// snapshot on a slow disk does not wait for the disk (SnapshotLeftToWriteback);
// CUBE_CUBEIAA_SNAPSHOT_SYNC=1 has it waited for instead.
//
// Such a snapshot can be the base of the next incremental one but not of a
// soft-dirty one, and it is restored by writing its stream over its base as
// long as the node has cubeiaa, the setting on or off.

// DirtySnapshotsOn reports whether this node stores snapshots as a base memory
// clone plus a compressed stream of only the pages the VM modified
// (EnvCubeIAASnapshot=dirty; "1", "true", "on" and "yes" are the same), and
// can: the codec has to be on the node.
func DirtySnapshotsOn() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvCubeIAASnapshot))) {
	case "1", "true", "on", "yes", "dirty":
	default:
		return false
	}
	return LookupMemoryCodec(MemoryEncodingCubeIAA) != nil
}

// PrefetchMemoryImage reports whether a VM restored from an image with this
// encoding has its memory written before it starts: for
// MemoryEncodingCubeIAADirty whenever the node has the cubeiaa codec, as such
// a snapshot is restored by mapping its base and writing the decoded stream of
// modified pages over it before the VM starts.
func PrefetchMemoryImage(encoding string) bool {
	if strings.TrimSpace(encoding) != MemoryEncodingCubeIAADirty {
		return false
	}
	return LookupMemoryCodec(MemoryEncodingCubeIAA) != nil
}

// DirtyMemoryStreamFile is the filename of the compressed dirty-page stream
// stored inside a snapshot's metadata directory (beside catalog.json) when
// MemoryEncoding is MemoryEncodingCubeIAADirty.
const DirtyMemoryStreamFile = "memory.stream"

// What a snapshot configuration names as its memory volume when the pages the
// VM modified are compressed where they lie: this, then the path of the socket
// the hypervisor names them on. The hypervisor writes no memory page then.
const compressURLPrefix = "compress://"

// The names of what a snapper or a prefetcher leaves in the directory of its
// sandbox, and how long a prefetcher waits for the hypervisor to hand over the
// memory of the VM: one whose VM was not started after all has to let go.
const (
	snapSock     = "snap.sock"
	snapLog      = "snap.log"
	snapStream   = "snap.stream" // the stream, for the time the VM is stopped
	stagingName  = "cubeiaa-staging"
	prefetchSock = "prefetch.sock"
	prefetchLog  = "prefetch.log"
	prefetchWait = "120"
	// listenTimeout is how long a snapper or a prefetcher has to listen.
	listenTimeout = 10 * time.Second
	// unixSocketPathMax is the limit the kernel puts on the path of a Unix
	// socket.
	unixSocketPathMax = 108
)

// fillDir holds what the cubeiaa processes started beside Cubelet need: their
// sockets and their logs, one directory per sandbox. It lies beside the data
// path of this plugin, under the data path of the storage where the backends
// are, for two reasons: the hypervisor connects to the socket from where it
// runs, so it has to be where both see it, and the path of a Unix socket is at
// most 107 bytes long. Under the data path of the plugin itself it is longer.
const fillDir = "cubeiaa-fill"

// fillRoot returns the directory that holds the directories of the sandboxes.
func fillRoot(dataPath string) string {
	return filepath.Join(filepath.Dir(dataPath), fillDir)
}

// fillDirectory returns the directory of the cubeiaa processes of a sandbox.
func fillDirectory(dataPath, sandboxID string) string {
	return filepath.Join(fillRoot(dataPath), sandboxID)
}

// ------------------------------------------------------- the process beside

// cubeIAAProcess is a cubeiaa program started beside Cubelet. What it has to
// say goes into a log file, and the last line of that file says how it ended:
// what it did when it ended well, and why it did not otherwise.
type cubeIAAProcess struct {
	cmd  *exec.Cmd
	log  *os.File
	done chan struct{} // closed when the process has left
}

// startCubeIAAProcess starts cubeiaa with args, logging into dir/logName. A
// gated process takes one of the node's slots (see cubeIAASlots) until it has
// left, and waits for one before it starts.
func startCubeIAAProcess(ctx context.Context, dir, logName string, gated bool, args ...string) (*cubeIAAProcess, error) {
	bin, err := cubeIAABinary()
	if err != nil {
		return nil, err
	}
	var slots chan struct{}
	if gated {
		slots = cubeIAASlots()
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	logFile, err := os.OpenFile(filepath.Join(dir, logName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		if slots != nil {
			<-slots
		}
		return nil, err
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		if slots != nil {
			<-slots
		}
		return nil, fmt.Errorf("%s %s: %w", filepath.Base(bin), args[0], err)
	}
	p := &cubeIAAProcess{cmd: cmd, log: logFile, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		if slots != nil {
			defer func() { <-slots }()
		}
		_ = cmd.Wait()
	}()
	return p, nil
}

// waitListening returns once the process listens on sock: until then the
// hypervisor cannot come. It ends the process when it left first, when the
// context ended or when it does not listen in time.
func (p *cubeIAAProcess) waitListening(ctx context.Context, sock string) error {
	deadline := time.Now().Add(listenTimeout)
	for {
		if _, err := os.Stat(sock); err == nil {
			return nil
		}
		select {
		case <-p.done:
			why := p.lastLine()
			_ = p.log.Close()
			return fmt.Errorf("%s ended before it was ready: %s", filepath.Base(p.cmd.Path), why)
		case <-ctx.Done():
			p.stop()
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			p.stop()
			return fmt.Errorf("%s did not listen on %s within %s", filepath.Base(p.cmd.Path), sock, listenTimeout)
		}
	}
}

// stop asks the process to end, if it has not, and waits until it has. It is
// not killed at once, see runCubeIAA.
func (p *cubeIAAProcess) stop() {
	select {
	case <-p.done:
	default:
		askCubeIAAToStop(p.cmd, p.done, p.cmd.Args[1])
	}
	_ = p.log.Close()
}

// lastLine returns the last thing the process wrote, which is how it ended.
func (p *cubeIAAProcess) lastLine() string {
	tail, _ := readFileTail(p.log.Name(), 4096)
	return lastNonEmptyLine(tail)
}

func (p *cubeIAAProcess) closeLog() {
	_ = p.log.Close()
}

// lastLineValue returns the value of key in a summary line such as
// "snap engine=iaa raw_bytes=100 seconds=1.5", and whether it is there.
func lastLineValue(line, key string) (string, bool) {
	for _, field := range strings.Fields(line) {
		if name, value, found := strings.Cut(field, "="); found && name == key {
			return value, true
		}
	}
	return "", false
}

func lastLineUint(line, key string) uint64 {
	value, _ := lastLineValue(line, key)
	number, _ := strconv.ParseUint(value, 10, 64)
	return number
}

func lastLineSeconds(line, key string) float64 {
	value, _ := lastLineValue(line, key)
	number, _ := strconv.ParseFloat(value, 64)
	return number
}

// ------------------------------------------- compressing a snapshot's memory

// MemorySnapper is the process that compresses the pages the VM has modified,
// where they lie, for a snapshot. It leaves once the hypervisor has named
// those pages and the stream is written.
type MemorySnapper struct {
	// Sock is the Unix socket the hypervisor names the modified pages on.
	Sock string
	// URL is what the snapshot configuration names as its memory volume.
	URL string
	// image is the stream file PutAway writes: DirtyMemoryStreamFile in the
	// metadata directory of the snapshot.
	image  string // the stream file the snapshot keeps
	stream string // the stream in the staging directory

	// syncOnDisk is true until LeaveToWriteback: PutAway waits for the disk
	// before returning.
	syncOnDisk bool

	mu      sync.Mutex
	encoded *EncodedMemoryImage // the stream, once it is whole and not in place yet
	put     bool                // putting it in place has begun
	p       *cubeIAAProcess
}

// startMemorySnapper starts the process that compresses the pages the VM has
// modified into the stream that PutAway writes to streamPath. dir is the
// directory of the sandbox under fillRoot. It returns once the process
// listens, so the hypervisor may be asked for its snapshot afterwards.
//
// The caller must call Finish exactly once, or Abort when the hypervisor is
// not asked: until then a slot of the node and the log are held. After a
// Finish that ended well, PutAway puts the stream in place.
func startMemorySnapper(ctx context.Context, streamPath, dir string) (*MemorySnapper, error) {
	if LookupMemoryCodec(MemoryEncodingCubeIAA) == nil {
		return nil, fmt.Errorf("this node cannot store %s memory images", MemoryEncodingCubeIAADirty)
	}
	if strings.TrimSpace(streamPath) == "" {
		return nil, fmt.Errorf("compressing the modified pages of a VM needs the stream file to compress them into")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("make the directory of the snapper: %w", err)
	}
	sock := filepath.Join(dir, snapSock)
	if len(sock) >= unixSocketPathMax {
		return nil, fmt.Errorf("the path of the socket of the snapper, %s, is longer than %d bytes", sock,
			unixSocketPathMax-1)
	}
	engine := strings.ToLower(strings.TrimSpace(os.Getenv(EnvCubeIAAEngine)))
	if engine == "" {
		engine = cubeiaaEncodeEngine
	}
	args := []string{"snap"}
	args = append(args, cubeIAAThreads()...)
	args = append(args, "-e", engine)
	if chunk := strings.TrimSpace(os.Getenv(EnvCubeIAAChunk)); chunk != "" {
		args = append(args, "-c", chunk)
	}
	// The disk is not waited for while the VM is stopped, see PutAway. (A
	// cubeiaa that still syncs in snap is told not to.)
	args = append(args, "--no-sync")
	// The stream always goes through the staging directory: the shim remakes
	// the metadata directory of the snapshot while the snapshot is taken, so
	// the stream is put into it after the shim returns, and the disk of the
	// snapshot is not written while the VM is stopped.
	stream := filepath.Join(dir, snapStream)
	if root := stagingRoot(); root != "" {
		var err error
		if stream, err = stagingStream(root, filepath.Base(dir), snapStream); err != nil {
			_ = os.Remove(dir)
			return nil, fmt.Errorf("make the stream of the snapshot in %s: %w", root, err)
		}
	}
	args = append(args, "-s", sock, stream)
	p, err := startCubeIAAProcess(ctx, dir, snapLog, true, args...)
	if err != nil {
		// What was made for it is of no use now.
		(&MemorySnapper{stream: stream}).removeStaging()
		_ = os.Remove(filepath.Join(dir, snapLog))
		_ = os.Remove(dir)
		return nil, fmt.Errorf("start the snapshot of the memory into %s: %w", streamPath, err)
	}
	if err := p.waitListening(ctx, sock); err != nil {
		// Nothing was asked of it: its socket, its log and the staged stream go.
		(&MemorySnapper{Sock: sock, stream: stream, p: p}).removeWhatItLeft()
		(&MemorySnapper{stream: stream}).removeStaging()
		return nil, fmt.Errorf("start the snapshot of the memory into %s: %w", streamPath, err)
	}
	return &MemorySnapper{Sock: sock, URL: compressURLPrefix + sock, image: streamPath, stream: stream, syncOnDisk: true, p: p}, nil
}

// SnapshotLeftToWriteback reports whether a pause or a snapshot whose memory
// is compressed on backend is put in place without waiting for the disk, as
// one that is not compressed is on XFS: its pages stay in the page cache and
// the kernel writes them back. That is so on XFS unless
// EnvCubeIAASnapshotSync asks for the wait. Elsewhere the stream is always
// waited for: on JuiceFS the hypervisor syncs what it writes; the cubestor
// backend has no such stream, its memory images being block devices.
func SnapshotLeftToWriteback(backend string) bool {
	normalized, err := cow.NormalizeBackend(backend)
	if err != nil || normalized != cow.BackendXFS {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvCubeIAASnapshotSync))) {
	case "1", "true", "on", "yes":
		return false
	}
	return true
}

// LeaveToWriteback has PutAway put the stream in place without waiting for the
// disk when SnapshotLeftToWriteback says so for backend. A snapper waits for
// the disk until this is called.
func (s *MemorySnapper) LeaveToWriteback(backend string) {
	if s == nil {
		return
	}
	if !SnapshotLeftToWriteback(backend) {
		return
	}
	s.mu.Lock()
	s.syncOnDisk = false
	s.mu.Unlock()
}

// stagingRoot returns the directory the streams of compressed snapshots are
// written to for the time the VM is stopped: EnvCubeIAAStagingDir, or a
// directory under /dev/shm when the node has it. Empty when the streams are
// to be written beside the sockets of the sandboxes.
func stagingRoot() string {
	if dir := strings.TrimSpace(os.Getenv(EnvCubeIAAStagingDir)); dir != "" {
		return dir
	}
	if info, err := os.Stat("/dev/shm"); err == nil && info.IsDir() {
		return filepath.Join("/dev/shm", stagingName)
	}
	return ""
}

// stagingStream makes, under the staging root, the file the stream of a
// snapshot is written to for the time the VM is stopped, in a directory of the
// sandbox, and returns its path.
//
// The file is made here, by Cubelet, and not by cubeiaa, which opens what it
// writes with O_TRUNC and follows a symbolic link: behind the name of the
// stream there is nothing but a file that was made here.
//
// The staging root has to belong to the user of Cubelet and to be open to
// nobody else. The default lies in /dev/shm, where everybody may make a
// directory: one that another user made, or that other users may read or
// write, is refused.
func stagingStream(root, sandboxDir, name string) (string, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", root)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Uid != uint32(os.Getuid()) {
		return "", fmt.Errorf("the staging directory %s belongs to another user", root)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("the staging directory %s may be read or written by other users (mode %o)",
			root, info.Mode().Perm())
	}
	// What an earlier attempt for this sandbox left is of no use. No two
	// snapshots of one sandbox are taken at the same time.
	dir := filepath.Join(root, sandboxDir)
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	stream := filepath.Join(dir, name)
	f, err := os.OpenFile(stream, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = os.Remove(dir)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(dir)
		return "", err
	}
	return stream, nil
}

// removeWhatTheSnappersLeft removes the staging directory. It is for when
// cubelet starts: a stream in it belongs to a snapshot of before, which was
// not put in place and will not be.
func removeWhatTheSnappersLeft() {
	if root := stagingRoot(); root != "" {
		_ = os.RemoveAll(root)
	}
}

// removeWhatTheProcessesLeft removes the directory that holds the directories
// of the cubeiaa processes of the sandboxes. It is for when cubelet starts:
// what is in them, the sockets and logs of snappers and prefetchers, belongs
// to snapshots and restores of before. A stale socket would be taken for one
// that is listened on.
func removeWhatTheProcessesLeft(dataPath string) {
	if strings.TrimSpace(dataPath) == "" {
		return
	}
	if err := os.RemoveAll(fillRoot(dataPath)); err != nil {
		log.G(context.Background()).Warnf("cannot remove the directory of the cubeiaa processes: %v", err)
	}
}

// SnapOutcome is what a snapper did.
type SnapOutcome struct {
	// Raw is the size of the memory the pages were compressed from.
	Raw uint64 // image_bytes of the summary: the memory as a whole, zeros included
	// DirtyRaw is the uncompressed byte count of the regions fed to snap
	// (raw_bytes of the summary: non-zero/dirty spans).
	DirtyRaw uint64
	// Stored is how many bytes the compressed stream holds.
	Stored uint64
	// Seconds is how long the compression took, from the moment the hypervisor
	// named the modified pages.
	Seconds float64
}

// Finish waits for the stream to be written. The hypervisor has had its answer
// by then, as it waits for the snapper. An error means the stream is not whole
// and the snapshot that owns it must fail.
func (s *MemorySnapper) Finish() (SnapOutcome, error) {
	if s == nil {
		return SnapOutcome{}, nil
	}
	<-s.p.done
	last := s.p.lastLine()
	s.p.closeLog()
	s.removeWhatItLeft()
	outcome := SnapOutcome{
		Raw:      lastLineUint(last, "image_bytes"),
		DirtyRaw: lastLineUint(last, "raw_bytes"),
		Stored:   lastLineUint(last, "comp_bytes"),
		Seconds:  lastLineSeconds(last, "seconds"),
	}
	// The stream is put in place only once it is complete, so one without the
	// signature is not a stream to restore from.
	if state := s.p.cmd.ProcessState; state == nil || !state.Success() || !fileHasPrefix(s.stream, cubeIAAMagic) {
		s.removeStaging()
		return outcome, fmt.Errorf("the memory of the VM was not compressed into %s: %s", s.image, last)
	}
	// How much the stream holds is measured on it, not taken from the summary.
	info, err := os.Stat(s.stream)
	if err != nil {
		s.removeStaging()
		return outcome, fmt.Errorf("the stream of the memory of the VM, %s: %w", s.stream, err)
	}
	s.mu.Lock()
	s.encoded = &EncodedMemoryImage{Path: s.stream, Raw: outcome.Raw, Stored: uint64(info.Size()), codec: cubeIAACodec{}}
	s.mu.Unlock()
	outcome.Stored = uint64(info.Size())
	return outcome, nil
}

// StartDirtySnapshotSnapper starts a snapper (`cubeiaa snap`) of the
// VM of sandboxID whose compressed stream of modified pages will be written by
// PutAway to streamPath (typically filepath.Join(layout.MetaWork,
// DirtyMemoryStreamFile)).
func StartDirtySnapshotSnapper(ctx context.Context, sandboxID, streamPath string) (*MemorySnapper, error) {
	if localStorage == nil {
		return nil, fmt.Errorf("storage is not initialized")
	}
	return startMemorySnapper(ctx, streamPath, fillDirectory(localStorage.config.DataPath, sandboxID))
}

// Abort ends a snapper whose hypervisor was not asked, or did not come. It is
// a no-op after Finish, when the stream it wrote is still to be put in place.
func (s *MemorySnapper) Abort() {
	if s == nil {
		return
	}
	s.p.stop()
	s.removeWhatItLeft()
	// A stream that is whole is put in place by PutAway, which may have begun
	// already in another goroutine: it is not removed here.
	s.mu.Lock()
	whole := s.encoded != nil || s.put
	s.mu.Unlock()
	if !whole {
		s.removeStaging()
	}
}

// PutAway puts the finished stream of a served snapper in place as the stream
// file of the snapshot, and returns. It waits for the stream to be on the disk
// unless LeaveToWriteback was called for the backend; then the kernel writes
// it back, as it does for a raw snapshot. There is nothing to do when Finish
// did not end well.
func (s *MemorySnapper) PutAway() error {
	s.mu.Lock()
	if s.put {
		s.mu.Unlock()
		return nil
	}
	s.put = true
	encoded := s.encoded
	syncDisk := s.syncOnDisk
	s.mu.Unlock()
	if encoded == nil {
		return nil
	}
	defer func() {
		encoded.Close()
		s.mu.Lock()
		s.encoded = nil
		s.mu.Unlock()
		s.removeStaging()
	}()
	return writePlainStreamFile(encoded.Path, s.image, syncDisk)
}

// writePlainStreamFile copies the staged dirty-page stream into dstPath (as a
// plain file, exact stream length, no sparse padding to guest RAM size) and
// renames it into place atomically. fdatasync is only called when syncDisk is
// true.
func writePlainStreamFile(srcPath, dstPath string, syncDisk bool) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return fmt.Errorf("make stream dir for %s: %w", dstPath, err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp := dstPath + ".tmp"
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("write dirty stream %s: %w", dstPath, err)
	}
	if syncDisk {
		if err := syscall.Fdatasync(int(dst.Fd())); err != nil {
			_ = dst.Close()
			_ = os.Remove(tmp)
			return fmt.Errorf("sync dirty stream %s: %w", dstPath, err)
		}
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dstPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename dirty stream %s: %w", dstPath, err)
	}
	return nil
}

// removeStaging removes the stream in the staging directory, and its
// directory there.
func (s *MemorySnapper) removeStaging() {
	if s.stream != "" {
		_ = os.Remove(s.stream)
		_ = os.Remove(filepath.Dir(s.stream))
	}
}

// removeWhatItLeft removes the socket and the log of the snapper, and its
// directory when nothing else is in it: what it had to say is in the log of
// Cubelet by then.
func (s *MemorySnapper) removeWhatItLeft() {
	_ = os.Remove(s.Sock)
	_ = os.Remove(s.p.log.Name())
	_ = os.Remove(filepath.Dir(s.Sock))
}

// ------------------------------------------- restoring a compressed snapshot

// MemoryPrefetcher is the process (`cubeiaa serve`) that writes the
// pages the VM modified, decoded from the stream of a snapshot, over the
// memory of a restored VM before the VM starts. It leaves once the hypervisor
// has handed over that memory and the pages are written.
type MemoryPrefetcher struct {
	// Sock is the Unix socket the hypervisor hands the memory over on.
	Sock string
	p    *cubeIAAProcess
}

// startMemoryPrefetcher starts the process that writes the decoded pages of
// the stream at src over the memory of the VM of sandboxID before the VM
// starts. dir is the directory of the sandbox under fillRoot; what the process
// leaves there is removed once it has left. It leaves by itself when no
// hypervisor comes.
func startMemoryPrefetcher(ctx context.Context, sandboxID, src, dir string) (*MemoryPrefetcher, error) {
	if LookupMemoryCodec(MemoryEncodingCubeIAA) == nil {
		return nil, fmt.Errorf("this node cannot decode %s memory images", MemoryEncodingCubeIAADirty)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("make the directory of the prefetcher of sandbox %s: %w", sandboxID, err)
	}
	sock := filepath.Join(dir, prefetchSock)
	if len(sock) >= unixSocketPathMax {
		return nil, fmt.Errorf("the path of the socket of the prefetcher, %s, is longer than %d bytes", sock,
			unixSocketPathMax-1)
	}
	args := []string{"serve", "-e", cubeiaaDecodeEngine, "--wait", prefetchWait, "--sock", sock, src}
	p, err := startCubeIAAProcess(ctx, dir, prefetchLog, true, args...)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("start the prefetcher of sandbox %s: %w", sandboxID, err)
	}
	if err := p.waitListening(ctx, sock); err != nil {
		// Nothing is sent to it: its socket and its log go.
		_ = os.Remove(sock)
		_ = os.Remove(p.log.Name())
		_ = os.Remove(dir)
		return nil, fmt.Errorf("start the prefetcher of sandbox %s: %w", sandboxID, err)
	}
	logName := p.log.Name()
	f := &MemoryPrefetcher{Sock: sock, p: p}
	go func() {
		// What it says about the pages it wrote is for the log of Cubelet.
		<-p.done
		last := p.lastLine()
		p.closeLog()
		_ = os.Remove(sock)
		_ = os.Remove(logName)
		_ = os.Remove(dir)
		// Its socket is gone with it: a later restore of the sandbox must not
		// be sent there. One started for the sandbox since then stays.
		prefetches.CompareAndDelete(sandboxID, f)
		if last != "" {
			log.G(context.Background()).Infof("sandbox %s: modified pages written over its memory before its VM started: %s",
				sandboxID, last)
		}
	}()
	return f, nil
}

// Stop ends a prefetcher whose VM will not start after all. One that has
// served its VM has left by itself.
func (f *MemoryPrefetcher) Stop() {
	if f == nil {
		return
	}
	f.p.stop()
}

// StartDirtyRestorePrefetcher starts a `cubeiaa serve` prefetcher for
// a MemoryEncodingCubeIAADirty snapshot whose stream of modified pages is at
// streamPath, as a rollback needs: the caller names its socket to the
// hypervisor and ends it when the restore is over.
func StartDirtyRestorePrefetcher(ctx context.Context, sandboxID, streamPath string) (*MemoryPrefetcher, error) {
	if localStorage == nil {
		return nil, fmt.Errorf("storage is not initialized")
	}
	return startMemoryPrefetcher(ctx, sandboxID, streamPath,
		fillDirectory(localStorage.config.DataPath, sandboxID))
}

// prefetches holds the sandboxes whose VM starts from memory a prefetcher
// writes the modified pages over, by sandbox id. An entry lasts as long as
// its prefetcher does.
var prefetches sync.Map

// prefetcherFor returns the prefetcher of sandboxID, or nil when it has none.
func prefetcherFor(sandboxID string) *MemoryPrefetcher {
	v, ok := prefetches.Load(sandboxID)
	if !ok {
		return nil
	}
	f := v.(*MemoryPrefetcher)
	// One that has left took its socket with it: a VM sent there would wait
	// for a process that is not.
	select {
	case <-f.p.done:
		prefetches.CompareAndDelete(sandboxID, f)
		return nil
	default:
		return f
	}
}

// stopPrefetchOf ends the prefetcher of sandboxID, if it has one, and forgets it.
func stopPrefetchOf(sandboxID string) {
	if f, ok := prefetches.LoadAndDelete(sandboxID); ok {
		f.(*MemoryPrefetcher).Stop()
	}
}

// materializeDirtyMemory prepares a MemoryEncodingCubeIAADirty snapshot for
// restore: the hypervisor maps the raw base image at basePath (MAP_PRIVATE),
// and a `cubeiaa serve` prefetcher writes the decoded modified pages
// from streamPath into that mapped memory before the VM starts. The sandbox
// gets no volume of its own: the base is mapped privately and the pages
// written over it are anonymous.
func (l *local) materializeDirtyMemory(ctx context.Context, sandboxID, basePath, streamPath string) (string, string, error) {
	// The restore of this sandbox was tried before and that try did not end
	// well: its prefetcher may still be waiting for a VM.
	stopPrefetchOf(sandboxID)
	if strings.TrimSpace(streamPath) == "" {
		return "", "", fmt.Errorf("dirty memory snapshot for sandbox %s has no stream path recorded", sandboxID)
	}
	if !MemoryImageLooksEncoded(streamPath, MemoryEncodingCubeIAADirty) {
		return "", "", fmt.Errorf("dirty memory stream %s for sandbox %s is missing or not a cubeiaa stream", streamPath, sandboxID)
	}
	dir := fillDirectory(l.config.DataPath, sandboxID)
	f, err := startMemoryPrefetcher(ctx, sandboxID, streamPath, dir)
	if err != nil {
		return "", "", err
	}
	prefetches.Store(sandboxID, f)
	log.G(ctx).Infof("sandbox %s: mapping base memory %s and writing modified pages from %s before the VM starts",
		sandboxID, basePath, streamPath)
	return cowFileURLFromPath(basePath), "", nil
}
