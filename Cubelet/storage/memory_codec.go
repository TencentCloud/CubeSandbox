// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package storage

import (
	"bytes"
	"context"
	"errors"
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

	"golang.org/x/sys/unix"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
	"github.com/tencentcloud/CubeSandbox/Cubelet/storage/cow"
)

// Memory image encodings, recorded in SnapshotCatalogEntry.MemoryEncoding.
//
// A raw image is guest RAM laid out exactly as the hypervisor maps it. An
// encoded image is one compressed stream at the start of the same file,
// followed by a hole up to the image's logical size: the file keeps its name,
// owner and size, so cleanup and upload that work by name need no change, but
// only the codec that produced it can turn it back into guest RAM. Every
// consumer that maps, clones or overlays a memory image therefore has to
// check the encoding first.
const (
	MemoryEncodingRaw          = ""
	MemoryEncodingCubeIAA      = "cubeiaa"
	MemoryEncodingCubeIAADirty = "cubeiaa-dirty"
)

// Node settings. Cubelet reads them each time it needs one, so an operator
// can change them without restarting anything that holds a pause open.
const (
	// EnvPauseMemoryCodec names the codec for new pause packages (currently
	// only "cubeiaa"). Unset, "raw" or "none" keeps memory images raw.
	EnvPauseMemoryCodec = "CUBE_PAUSE_MEMORY_CODEC"
	// EnvCubeIAABin is the cubeiaa program. Unset, Cubelet looks for
	// "cubeiaa" next to its own executable and then in PATH.
	EnvCubeIAABin = "CUBE_CUBEIAA_BIN"
	// EnvCubeIAAEngine is the engine cubeiaa compresses with: iaa is the
	// default; "sw" and "zlib" compress in software on hosts without IAA.
	EnvCubeIAAEngine = "CUBE_CUBEIAA_ENGINE"
	// EnvCubeIAAChunk is the size of the chunks a pause package is compressed
	// in, as cubeiaa takes it: 64K to 256M, 4M by default.
	EnvCubeIAAChunk = "CUBE_CUBEIAA_CHUNK"
	// EnvCubeIAADecodeSync says whether a resume that decodes an encoded pause
	// package waits for the decoded image to be on the disk before the VM
	// starts. Unset or "1" it does, which is the default. "0" and the VM starts
	// as soon as the image is written. The decoded image is a copy of the pause
	// package, which is on the disk, and a pause or a snapshot syncs the file
	// it overlays on.
	EnvCubeIAADecodeSync = "CUBE_CUBEIAA_DECODE_SYNC"
	// EnvCubeIAASnapshot is "dirty" when a snapshot this node takes, a pause
	// package or a runtime snapshot alike, keeps a reflink clone of its base
	// memory image and compresses only the pages the VM modified, where they
	// lie, while the VM is stopped for the snapshot (Sabre, OSDI 2024); a VM
	// is restored from it by mapping the base and writing those pages over it
	// before the VM starts. "1", "true", "on" and "yes" are the same. Unset or
	// any other value leaves snapshots as they were, which is the default. See
	// memory_snapshot.go.
	EnvCubeIAASnapshot = "CUBE_CUBEIAA_SNAPSHOT"
	// EnvCubeIAASnapshotSync is "1" when a pause or a snapshot whose memory
	// is compressed (EnvCubeIAASnapshot) waits for its stream to be on the
	// disk before the package or the snapshot is recorded. Unset or any other
	// value the stream is put in its place and left to the kernel to write
	// back on XFS, as the pages of a snapshot that is not compressed are,
	// which is the default. On any other backend the stream is always waited
	// for (SnapshotLeftToWriteback).
	EnvCubeIAASnapshotSync = "CUBE_CUBEIAA_SNAPSHOT_SYNC"
	// EnvCubeIAAStagingDir names the directory where the stream of a
	// compressed snapshot is written for the time the VM is stopped. It should
	// be on a fast disk or in memory (tmpfs): as many streams may be there at
	// once as Cubelet runs cubeiaa processes (EnvCubeIAAProcs), each as long
	// as the compressed memory of a VM. Unset, a directory under /dev/shm when
	// the node has it, else beside the sockets of the sandboxes. It has to
	// belong to the user of Cubelet and to be open to nobody else, and it is
	// used for nothing else: it is emptied when Cubelet starts.
	EnvCubeIAAStagingDir = "CUBE_CUBEIAA_STAGING_DIR"
	// EnvCubeIAAJobs is the number of worker threads cubeiaa runs. Every
	// thread stays on its CPU until its job returns, so the default is small.
	EnvCubeIAAJobs = "CUBE_CUBEIAA_JOBS"
	// EnvCubeIAAProcs is how many cubeiaa processes may run on the node at
	// the same time. Every process starts EnvCubeIAAJobs threads, and they
	// all hand work to the same accelerators. With hundreds of such threads
	// at once the work queues fill up and jobs are not taken; with more than
	// about a thousand, most decompress processes fail. Compression is as
	// fast with a few processes as with more, so a small number costs no
	// throughput. Cubelet reads it once; 8 is the default.
	EnvCubeIAAProcs = "CUBE_CUBEIAA_PROCS"
)

const (
	cubeIAAMagic        = "CUBEIAC1"
	cubeiaaName         = "cubeiaa"
	cubeiaaEncodeEngine = "iaa"
	cubeiaaDecodeEngine = "auto"
	cubeiaaSoftwareDec  = "zlib"
	defaultCubeIAAJobs  = 8
	defaultCubeIAAProcs = 8
)

// ErrMemoryEncodingNoGain is returned by Encode when the encoded form is not
// smaller than the image. The image is untouched and stays raw.
var ErrMemoryEncodingNoGain = errors.New("encoded memory image is not smaller than the raw image")

// MemoryCodec turns a raw memory image into an encoded one and back.
type MemoryCodec interface {
	// Encoding is the catalog value for the images this codec produces.
	Encoding() string
	// Encode writes the encoded form of the image at path to a temporary
	// file beside it. The image itself is not modified, also when Encode
	// returns an error.
	Encode(ctx context.Context, path string) (*EncodedMemoryImage, error)
	// Decode writes the raw image stored in src over dst.
	Decode(ctx context.Context, src, dst string) error
}

// EncodedMemoryImage is the encoded form of one memory image, waiting to
// replace it. Close removes the temporary file.
type EncodedMemoryImage struct {
	Path   string
	Raw    uint64
	Stored uint64
	codec  MemoryCodec
}

// Replace rewrites the memory image at path with the encoded form and syncs it
// to disk. The file keeps its inode and its logical size. Once Replace has
// been called an error means the image is damaged and must not be restored
// from.
func (e *EncodedMemoryImage) Replace(path string) error {
	return e.replace(path)
}

func (e *EncodedMemoryImage) replace(path string) error {
	// The image ends at its original size, so a stream that is not shorter
	// would be cut off. No codec hands out such a stream; make sure none can.
	if e.Stored >= e.Raw {
		return fmt.Errorf("encoded image %s has %d bytes and is not smaller than the %d bytes it replaces",
			e.Path, e.Stored, e.Raw)
	}
	dst, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer dst.Close()
	// Dropping every extent first keeps the new bytes off the blocks this
	// clone may still share with the image it was overlaid on.
	if err := syscall.Ftruncate(int(dst.Fd()), 0); err != nil {
		return fmt.Errorf("truncate %s: %w", path, err)
	}
	written, err := writeEncodedStream(dst, e.Path, e.Stored)
	if err != nil {
		return fmt.Errorf("write encoded image into %s: %w", path, err)
	}
	// The clone ioctl may share less than asked for when the stream is short.
	if written != int64(e.Stored) {
		return fmt.Errorf("write encoded image into %s: %d of %d bytes", path, written, e.Stored)
	}
	if err := syscall.Ftruncate(int(dst.Fd()), int64(e.Raw)); err != nil {
		return fmt.Errorf("restore image size of %s: %w", path, err)
	}
	if err := syscall.Fdatasync(int(dst.Fd())); err != nil {
		return fmt.Errorf("sync %s: %w", path, err)
	}
	return nil
}

// writeEncodedStream puts the first stored bytes of the stream at the start
// of dst and returns how many bytes the image now holds. Where the filesystem
// shares extents (XFS) the stream's blocks are cloned into the image, as a
// snapshot clone is, instead of being copied. Elsewhere the bytes are copied,
// which on a JuiceFS mount is a clone as well.
func writeEncodedStream(dst *os.File, streamPath string, stored uint64) (int64, error) {
	src, err := os.Open(streamPath)
	if err != nil {
		return 0, err
	}
	defer src.Close()
	if err := unix.IoctlFileCloneRange(int(dst.Fd()), &unix.FileCloneRange{
		Src_fd: int64(src.Fd()), Src_offset: 0, Src_length: stored, Dest_offset: 0,
	}); err == nil {
		info, statErr := dst.Stat()
		if statErr != nil {
			return 0, statErr
		}
		return info.Size(), nil
	}
	// No more than the stream: a stream staged as an image ends at the size of
	// the memory, with a hole after the stream.
	return io.CopyN(dst, src, int64(stored))
}

// Close removes the temporary file. It is safe to call more than once.
func (e *EncodedMemoryImage) Close() error {
	if e == nil || e.Path == "" {
		return nil
	}
	err := os.Remove(e.Path)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		e.Path = ""
		return nil
	}
	return err
}

// MemoryImageEncoded reports whether a catalog entry's memory image needs a
// codec before the hypervisor can map it.
func MemoryImageEncoded(entry *SnapshotCatalogEntry) bool {
	return entry != nil && strings.TrimSpace(entry.MemoryEncoding) != MemoryEncodingRaw
}

// MemoryImageLooksEncoded reports whether the file at path starts with the
// signature of encoding. A catalog entry that claims an encoding the image
// does not have describes a raw image: encoding replaces the image only after
// it has been written completely.
func MemoryImageLooksEncoded(path, encoding string) bool {
	switch strings.TrimSpace(encoding) {
	case MemoryEncodingCubeIAA, MemoryEncodingCubeIAADirty:
		return fileHasPrefix(path, cubeIAAMagic)
	}
	return false
}

func fileHasPrefix(path, prefix string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, len(prefix))
	if _, err := io.ReadFull(f, buf); err != nil {
		return false
	}
	return bytes.Equal(buf, []byte(prefix))
}

var (
	memoryCodecsMu sync.RWMutex
	memoryCodecs   = map[string]MemoryCodec{MemoryEncodingCubeIAA: cubeIAACodec{}}
)

// RegisterMemoryCodec makes codec available under name for
// EnvPauseMemoryCodec. It is how a codec other than cubeiaa is added.
func RegisterMemoryCodec(name string, codec MemoryCodec) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || codec == nil {
		return
	}
	memoryCodecsMu.Lock()
	defer memoryCodecsMu.Unlock()
	memoryCodecs[name] = codec
}

// LookupMemoryCodec returns the codec named in encoding, or nil when the node
// does not have it.
func LookupMemoryCodec(encoding string) MemoryCodec {
	name := strings.ToLower(strings.TrimSpace(encoding))
	memoryCodecsMu.RLock()
	codec := memoryCodecs[name]
	memoryCodecsMu.RUnlock()
	if codec == nil {
		return nil
	}
	if probe, ok := codec.(interface{ Available() error }); ok {
		if err := probe.Available(); err != nil {
			log.G(context.Background()).Warnf("memory codec %q is selected but not usable on this node: %v", name, err)
			return nil
		}
	}
	return codec
}

// PauseMemoryEncoding is the encoding a new pause package's memory image
// gets on backend. It is MemoryEncodingRaw unless EnvPauseMemoryCodec selects
// a codec the node has and the backend keeps memory images in files. The
// cubestor backend keeps them in block devices, which Replace cannot rewrite.
func PauseMemoryEncoding(backend string) string {
	name := strings.ToLower(strings.TrimSpace(os.Getenv(EnvPauseMemoryCodec)))
	if name == "" || name == MemoryEncodingRaw || name == "raw" || name == "none" {
		return MemoryEncodingRaw
	}
	if !cow.IsReflinkBackend(backend) {
		return MemoryEncodingRaw
	}
	if LookupMemoryCodec(name) == nil {
		return MemoryEncodingRaw
	}
	return name
}

// EncodeMemoryImage encodes the memory image at path with the codec named by
// encoding. A nil result with a nil error means there is nothing to do.
func EncodeMemoryImage(ctx context.Context, encoding, path string) (*EncodedMemoryImage, error) {
	codec := LookupMemoryCodec(encoding)
	if codec == nil {
		return nil, nil
	}
	return codec.Encode(ctx, path)
}

// DecodeMemoryImage writes the raw image that encoding stores in src over
// dst. dst must be a file the hypervisor can map afterwards. The image is on
// the disk when this returns, unless EnvCubeIAADecodeSync is off.
func DecodeMemoryImage(ctx context.Context, encoding, src, dst string) error {
	codec := LookupMemoryCodec(encoding)
	if codec == nil {
		return fmt.Errorf("this node cannot decode %s memory images", encoding)
	}
	if !decodeWaitsForDisk() {
		return DecodeMemoryImageReplacing(ctx, encoding, src, dst)
	}
	return codec.Decode(ctx, src, dst)
}

// decodeWaitsForDisk reports whether a resume that decodes an encoded image
// is to wait for the decoded image to reach the disk.
func decodeWaitsForDisk() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvCubeIAADecodeSync))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// NewCubeIAACodec returns the built-in cubeiaa codec, for putting it back
// after RegisterMemoryCodec replaced it.
func NewCubeIAACodec() MemoryCodec { return cubeIAACodec{} }

// cubeIAACodec stores memory images as CubeIAA files: chunked DEFLATE where
// every chunk is decodable on its own, compressed by Intel IAA through the
// cubeiaa program. See CubeIAA/README.md in the CubeSandbox repository.
type cubeIAACodec struct{}

func (cubeIAACodec) Encoding() string { return MemoryEncodingCubeIAA }

// Available reports whether the cubeiaa program can be run.
func (cubeIAACodec) Available() error {
	_, err := cubeIAABinary()
	return err
}

func (cubeIAACodec) Encode(ctx context.Context, path string) (*EncodedMemoryImage, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf("memory image %s is empty", path)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".cubeiaa-*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	tmp.Close()
	image := &EncodedMemoryImage{Path: tmpPath, Raw: uint64(info.Size()), codec: cubeIAACodec{}}
	engine := strings.ToLower(strings.TrimSpace(os.Getenv(EnvCubeIAAEngine)))
	if engine == "" {
		engine = cubeiaaEncodeEngine
	}
	compress := []string{"compress", "-e", engine}
	if chunk := strings.TrimSpace(os.Getenv(EnvCubeIAAChunk)); chunk != "" {
		compress = append(compress, "-c", chunk)
	}
	compress = append(compress, path, tmpPath)
	if err := runCubeIAA(ctx, compress...); err != nil {
		_ = image.Close()
		return nil, err
	}
	stored, err := fileSize(tmpPath)
	if err != nil {
		_ = image.Close()
		return nil, err
	}
	image.Stored = stored
	if stored >= image.Raw {
		_ = image.Close()
		return nil, fmt.Errorf("%w: %d of %d bytes in %s", ErrMemoryEncodingNoGain, stored, image.Raw, path)
	}
	return image, nil
}

func (cubeIAACodec) Decode(ctx context.Context, src, dst string) error {
	if err := runCubeIAA(ctx, "decompress", "-e", cubeiaaDecodeEngine, src, dst); err != nil {
		// A node that loses its IAA devices while it holds compressed
		// packages must still be able to restore them.
		log.G(ctx).Warnf("cubeiaa: decoding %s without the accelerator (%v); retrying in software", src, err)
		if softErr := runCubeIAA(ctx, "decompress", "-e", cubeiaaSoftwareDec, src, dst); softErr != nil {
			return softErr
		}
	}
	f, err := os.OpenFile(dst, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return syscall.Fdatasync(int(f.Fd()))
}

func fileSize(path string) (uint64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return uint64(info.Size()), nil
}

var (
	cubeIAASlotsOnce sync.Once
	cubeIAASlotsChan chan struct{}
)

// newCubeIASlots returns the gate that cubeiaa processes pass through. Its
// capacity is how many may run at once.
func newCubeIASlots() chan struct{} {
	n := defaultCubeIAAProcs
	if raw := strings.TrimSpace(os.Getenv(EnvCubeIAAProcs)); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			n = parsed
		}
	}
	return make(chan struct{}, n)
}

// cubeIAASlots is the node's gate for cubeiaa processes. A pause or a resume
// of many sandboxes at once starts one process per sandbox; without the gate
// their threads outnumber the CPUs many times over, the accelerators' queues
// are full most of the time, and a decode that is not taken in time fails.
func cubeIAASlots() chan struct{} {
	cubeIAASlotsOnce.Do(func() { cubeIAASlotsChan = newCubeIASlots() })
	return cubeIAASlotsChan
}

// cubeiaaStopGrace is how long a cubeiaa program that was asked to stop is
// given to end by itself.
var cubeiaaStopGrace = 30 * time.Second

// runCubeIAA runs one cubeiaa command and returns the last line of its
// output with any failure. It waits for a slot when the node already runs as
// many cubeiaa processes as it allows.
//
// When the context ends, the program is asked to stop, not killed: cubeiaa ends
// cleanly on TERM, once the chunk in its hands is done. A program killed with a
// job in flight at the accelerator can leave a work queue of the device
// waiting for that job for ever, and every later process that closes a queue
// of that device hangs with it.
func runCubeIAA(ctx context.Context, args ...string) error {
	bin, err := cubeIAABinary()
	if err != nil {
		return err
	}
	slots := cubeIAASlots()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-slots }()

	full := append([]string{args[0]}, cubeIAAThreads()...)
	cmd := exec.Command(bin, append(full, args[1:]...)...)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s %s: %w", filepath.Base(bin), args[0], err)
	}
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = cmd.Wait()
	}()
	select {
	case <-done:
	case <-ctx.Done():
		select {
		case <-done:
			// It ended as the context did: what it wrote stands.
		default:
			askCubeIAAToStop(cmd, done, args[0])
			return fmt.Errorf("%s %s: %w: %s", filepath.Base(bin), args[0], ctx.Err(),
				lastNonEmptyLine(output.Bytes()))
		}
	}
	if runErr != nil {
		return fmt.Errorf("%s %s: %w: %s", filepath.Base(bin), args[0], runErr,
			lastNonEmptyLine(output.Bytes()))
	}
	return nil
}

// askCubeIAAToStop asks a running cubeiaa program to end and waits until it
// has. It is given cubeiaaStopGrace; one that is still there after that is
// killed, which is logged, as its job may be in flight at the accelerator.
func askCubeIAAToStop(cmd *exec.Cmd, done <-chan struct{}, what string) {
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
		return
	case <-time.After(cubeiaaStopGrace):
	}
	log.G(context.Background()).Errorf("cubeiaa %s (pid %d) did not end within %s of being asked to stop; "+
		"killing it. A job of it may be in flight at the accelerator, which can leave a work queue of the "+
		"device hanging", what, cmd.Process.Pid, cubeiaaStopGrace)
	_ = cmd.Process.Kill()
	<-done
}

func cubeIAAThreads() []string {
	jobs := defaultCubeIAAJobs
	if raw := strings.TrimSpace(os.Getenv(EnvCubeIAAJobs)); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			jobs = parsed
		}
	}
	return []string{"-j", strconv.Itoa(jobs)}
}

// cubeIAABinary returns the cubeiaa program, or an error naming the setting
// that points to it. It looks every time: a codec that lost its program must
// not be selected for the next pause.
func cubeIAABinary() (string, error) {
	candidates := []string{strings.TrimSpace(os.Getenv(EnvCubeIAABin))}
	if self, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(self), cubeiaaName))
	}
	if found, err := exec.LookPath(cubeiaaName); err == nil {
		candidates = append(candidates, found)
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s program not found: set %s", cubeiaaName, EnvCubeIAABin)
}

func lastNonEmptyLine(output []byte) string {
	lines := strings.Split(strings.TrimRight(string(output), "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			if len(line) > 300 {
				return line[len(line)-300:]
			}
			return line
		}
	}
	return ""
}

// ------------------------------------------------- decoding beside the image

// memoryReplacingDecoder is a MemoryCodec that can decode into a copy beside
// dst and put it in place of dst only once it is complete.
type memoryReplacingDecoder interface {
	// DecodeReplacing is Decode, except that the result is written beside dst
	// and put in place of dst only once it is complete: until then dst stays as
	// it was.
	DecodeReplacing(ctx context.Context, src, dst string) error
}

// readFileTail returns at most the last limit bytes of the file at path.
func readFileTail(path string, limit int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, err
	}
	if size > int64(limit) {
		if _, err := f.Seek(-int64(limit), io.SeekEnd); err != nil {
			return nil, err
		}
	} else if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(f)
}

// DecodeMemoryImageReplacing is DecodeMemoryImage for a file that others may
// find while it is being written: the result is put in place of dst only once
// it is complete. A codec that cannot do that decodes into dst directly.
func DecodeMemoryImageReplacing(ctx context.Context, encoding, src, dst string) error {
	codec := LookupMemoryCodec(encoding)
	if codec == nil {
		return fmt.Errorf("this node cannot decode %s memory images", encoding)
	}
	if replacing, ok := codec.(memoryReplacingDecoder); ok {
		return replacing.DecodeReplacing(ctx, src, dst)
	}
	return codec.Decode(ctx, src, dst)
}

func (cubeIAACodec) DecodeReplacing(ctx context.Context, src, dst string) error {
	// Without the fsync of --atomic: the data reaches the disk when the kernel
	// writes dirty pages back. Nothing is kept on that volume. What depends on
	// it, the next pause or snapshot, reads it through the page cache and syncs
	// its own clone. With the fsync, the whole image is written to the disk
	// before the VM starts, and on a slow disk that is what the resume waits
	// for (EnvCubeIAADecodeSync).
	err := runCubeIAA(ctx, "decompress", "-e", cubeiaaDecodeEngine, "--atomic", "--no-sync", src, dst)
	if ctx.Err() != nil {
		// Asked to stop: nothing to retry.
		return err
	}
	if err != nil {
		// Same as Decode: a node without a working accelerator still restores.
		log.G(ctx).Warnf("cubeiaa: decoding %s without the accelerator (%v); retrying in software", src, err)
		if softErr := runCubeIAA(ctx, "decompress", "-e", cubeiaaSoftwareDec, "--atomic", "--no-sync", src, dst); softErr != nil {
			return softErr
		}
	}
	return nil
}
