// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/pathutil"
	pb "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Each Cubelet handles at most one physical variant of a job. Only the
// snapshot handler can open a log window. A client cannot choose a path.
type buildLogs struct {
	attempts sync.Map // job ID -> *logWindow
}

type logWindow struct {
	dir   string
	start [2]os.FileInfo
	mask  *strings.Replacer
	final *pb.GetTemplateBuildLogsResponse
}

var buildLogStreams = [...]string{"stdout", "stderr"}

func (logs *buildLogs) begin(ctx context.Context, base, id string, configs []*pb.ContainerConfig) func(bool) {
	ids := metadata.ValueFromIncomingContext(ctx, pb.BuildJobMetadata)
	if len(ids) != 1 || ids[0] == "" || pathutil.ValidateSafeID(id) != nil {
		return func(bool) {}
	}
	job := ids[0]
	window := &logWindow{dir: filepath.Join(base, id)}
	for i, name := range buildLogStreams {
		st, err := os.Lstat(filepath.Join(window.dir, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return func(bool) {}
		}
		window.start[i] = st
	}
	var values []string
	for _, c := range configs {
		for _, kv := range c.GetEnvs() {
			// Short flags, locale codes and path separators occur throughout
			// ordinary tracebacks. Always mask credentials regardless of size.
			sensitive := sensitiveEnvKey.MatchString(kv.GetKey())
			for _, v := range strings.Split(kv.GetValue(), "\n") {
				v = strings.TrimSpace(v)
				if v != "" && (sensitive || (len(v) >= 8 && !filepath.IsAbs(v) && !numericEnvValue.MatchString(v))) {
					values = append(values, v)
				}
			}
		}
	}
	// Match longer values first when one environment value prefixes another.
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	pairs := make([]string, 0, 2*len(values))
	for _, v := range values {
		pairs = append(pairs, v, "[redacted]")
	}
	window.mask = strings.NewReplacer(pairs...)
	logs.attempts.Store(job, window)
	return func(failed bool) {
		if !failed {
			logs.attempts.CompareAndDelete(job, window)
			return
		}
		// A failure read may arrive after the unary RPC has returned. Freeze
		// only its sanitized tail, never later writes by a redo or a live guest.
		end := &logWindow{final: window.read(true)}
		if logs.attempts.CompareAndSwap(job, window, end) {
			time.AfterFunc(time.Minute, func() { logs.attempts.CompareAndDelete(job, end) })
		}
	}
}

func (s *service) GetTemplateBuildLogs(_ context.Context, req *pb.GetTemplateBuildLogsRequest) (*pb.GetTemplateBuildLogsResponse, error) {
	v, ok := s.buildLogs.attempts.Load(req.GetJobID())
	if !ok {
		return nil, status.Error(codes.NotFound, "build log window unavailable")
	}
	tail := v.(*logWindow).read(false)
	// A concurrent completion may have closed this window and allowed
	// another job to start on the same file. Discard the stale read.
	if current, _ := s.buildLogs.attempts.Load(req.GetJobID()); current != v {
		if current == nil || current.(*logWindow).final == nil {
			return nil, status.Error(codes.NotFound, "build log window closed")
		}
		return current.(*logWindow).final, nil
	}
	return tail, nil
}

func (w *logWindow) read(final bool) *pb.GetTemplateBuildLogsResponse {
	if w.final != nil {
		return w.final
	}
	out := new(pb.GetTemplateBuildLogsResponse)
	dir, err := os.Lstat(w.dir)
	if err != nil || !dir.IsDir() {
		return out
	}
	root, err := os.OpenRoot(w.dir)
	if err != nil {
		return out
	}
	defer root.Close()
	for i, name := range buildLogStreams {
		lines := w.tail(root, i, name, final, out)
		if i == 0 {
			out.Stdout = lines
		} else {
			out.Stderr = lines
		}
	}
	return out
}

const tailBytes = 8192
const tailLines = 16

func (w *logWindow) tail(root *os.Root, i int, name string, final bool, out *pb.GetTemplateBuildLogsResponse) []string {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	f, err := root.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !os.SameFile(st, info) {
		return nil
	}
	var from int64
	if start := w.start[i]; start != nil {
		if os.SameFile(start, st) && st.Size() >= start.Size() {
			from = start.Size()
		} else {
			out.Rotated = true
		}
	}
	// Never emit half a credential at the left or right edge of a tail.
	cut := st.Size()-from > tailBytes
	if cut {
		from = st.Size() - tailBytes
		out.Truncated = true
	}
	data, err := io.ReadAll(io.NewSectionReader(f, from, st.Size()-from))
	if err != nil {
		return nil
	}
	if cut {
		_, data, _ = bytes.Cut(data, []byte("\n"))
	}
	if !final {
		data = data[:bytes.LastIndexByte(data, '\n')+1]
	}
	var lines []string
	// If a left-truncated tail starts inside a PEM block, suppress
	// everything through its closing boundary.
	end := bytes.Index(data, []byte("-----END "))
	begin := bytes.Index(data, []byte("-----BEGIN "))
	private := cut && end >= 0 && (begin < 0 || end < begin)
	for _, raw := range bytes.Split(data, []byte("\n")) {
		line := strings.TrimSpace(strings.ToValidUTF8(string(raw), "?"))
		if strings.Contains(line, "-----BEGIN ") || strings.Contains(line, "-----END ") {
			private = true
		}
		if private {
			if strings.Contains(line, "-----END ") {
				private = false
			}
			continue
		}
		if line == "" {
			continue
		}
		if sensitiveLine.MatchString(line) {
			line = "[redacted]"
		} else {
			line = w.mask.Replace(line)
		}
		// Remove terminal control characters before rendering in a CLI.
		line = strings.Map(func(r rune) rune {
			if r < ' ' || r == 127 {
				return ' '
			}
			return r
		}, line)
		if len(line) > 512 {
			line = strings.ToValidUTF8(line[:512], "?")
			out.Truncated = true
		}
		lines = append(lines, line)
	}
	if len(lines) > tailLines {
		out.Truncated = true
		lines = lines[len(lines)-tailLines:]
	}
	return lines
}

// PWD is a working directory. DB_PWD and similar credential names still match.
var sensitiveEnvKey = regexp.MustCompile("(?i)pass(word|wd|phrase)?|_pwd|token|secret|key|auth|credential|cookie|bearer|(?:^|_)pin(?:$|_)")
var numericEnvValue = regexp.MustCompile(`^[+-]?[0-9]+(?:[.][0-9]+)?$`)

// Keep ordinary traceback and command lines. Drop whole credential-bearing
// lines (including quoted values with spaces), URL userinfo and PEM chunks.
var sensitiveLine = regexp.MustCompile("(?i)authorization|bearer\\s|(?:password|passwd|token|secret|api[-_]?key|access[-_]?key|private[-_]?key|cookie|auth|credential)[\\w.-]*[\"']?\\s*[:= ]|://[^\\s/]+@|(?:gh[pousr]_|github_pat_|sk-)[a-z0-9_-]{8,}|AKIA[A-Z0-9]{16}|(?:^|[\\s:\"'=])[a-z0-9+_=-]{40,}|-----.*KEY-----")
