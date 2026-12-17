// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type processStarter interface {
	startProcess(context.Context, processStartRequest, CommandOptions) (*processStartResult, error)
}

type Commands struct {
	starter processStarter
	sandbox *Sandbox
}

func (c *Commands) Run(ctx context.Context, cmd string, opts CommandOptions) (*CommandResult, error) {
	if c == nil || c.starter == nil {
		return nil, fmt.Errorf("commands is not attached to a sandbox")
	}

	envs := opts.Envs
	if envs == nil {
		envs = map[string]string{}
	}
	stdin := opts.Stdin
	process, err := c.starter.startProcess(ctx, processStartRequest{
		Process: processConfig{
			Cmd:  "/bin/bash",
			Args: []string{"-l", "-c", cmd},
			Envs: envs,
			Cwd:  opts.Cwd,
		},
		Stdin: &stdin,
	}, opts)
	if err != nil {
		return nil, err
	}

	return &CommandResult{
		Stdout:   process.Stdout,
		Stderr:   process.Stderr,
		ExitCode: process.ExitCode,
	}, nil
}

// Start launches a shell command in the background and returns a CommandHandle
// as soon as envd emits the start event with the process PID.
//
// Unlike Pty.Create, a zero or negative Timeout leaves Connect-Timeout-Ms unset
// so long-running background commands are not terminated automatically.
func (c *Commands) Start(ctx context.Context, cmd string, opts CommandOptions) (*CommandHandle, error) {
	if c == nil || c.sandbox == nil {
		return nil, fmt.Errorf("commands is not attached to a sandbox")
	}

	envs := opts.Envs
	if envs == nil {
		envs = map[string]string{}
	}
	user := opts.User
	if user == "" {
		user = defaultEnvdUser
	}
	stdin := opts.Stdin
	payload := processStartRequest{
		Process: processConfig{
			Cmd:  "/bin/bash",
			Args: []string{"-l", "-c", cmd},
			Envs: envs,
			Cwd:  opts.Cwd,
		},
		Stdin: &stdin,
	}
	return c.openStream(ctx, "Start", payload, user, opts.Timeout, opts.OnStdout, opts.OnStderr)
}

// List returns the processes currently tracked by envd inside the sandbox.
func (c *Commands) List(ctx context.Context) ([]ProcessInfo, error) {
	if c == nil || c.sandbox == nil {
		return nil, fmt.Errorf("commands is not attached to a sandbox")
	}

	body, found, err := c.unary(ctx, "List", struct{}{}, false)
	if err != nil {
		return nil, err
	}
	if !found || len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}

	var resp processListResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("List: decode response: %w", err)
	}

	out := make([]ProcessInfo, 0, len(resp.Processes))
	for _, p := range resp.Processes {
		info := ProcessInfo{
			PID: p.PID,
			Tag: p.Tag,
		}
		if p.Config != nil {
			info.Cmd = p.Config.Cmd
			info.Args = p.Config.Args
			info.Envs = p.Config.Envs
			info.Cwd = p.Config.Cwd
		}
		if info.Args == nil {
			info.Args = []string{}
		}
		if info.Envs == nil {
			info.Envs = map[string]string{}
		}
		out = append(out, info)
	}
	return out, nil
}

// Connect reattaches to an already-running process identified by pid, returning
// a fresh CommandHandle that streams its output.
func (c *Commands) Connect(ctx context.Context, pid int, opts CommandConnectOptions) (*CommandHandle, error) {
	if c == nil || c.sandbox == nil {
		return nil, fmt.Errorf("commands is not attached to a sandbox")
	}
	payload := ptySelectorRequest{Process: ptyProcessSelector{PID: pid}}
	return c.openStream(ctx, "Connect", payload, "", opts.Timeout, opts.OnStdout, opts.OnStderr)
}

// Kill sends SIGKILL to the process identified by pid. It reports (false, nil)
// when the PID could not be found (e.g. it already exited).
func (c *Commands) Kill(ctx context.Context, pid int) (bool, error) {
	if c == nil || c.sandbox == nil {
		return false, fmt.Errorf("commands is not attached to a sandbox")
	}
	_, found, err := c.unary(ctx, "SendSignal", ptySignalRequest{
		Process: ptyProcessSelector{PID: pid},
		Signal:  signalSIGKILL,
	}, true)
	return found, err
}

// SendStdin writes data to the stdin of the process identified by pid.
// The process must have been started with CommandOptions{Stdin: true}.
func (c *Commands) SendStdin(ctx context.Context, pid int, data []byte) error {
	if c == nil || c.sandbox == nil {
		return fmt.Errorf("commands is not attached to a sandbox")
	}
	_, _, err := c.unary(ctx, "SendInput", commandInputRequest{
		Process: ptyProcessSelector{PID: pid},
		Input:   commandInput{Stdin: base64.StdEncoding.EncodeToString(data)},
	}, false)
	return err
}

// CloseStdin closes stdin (signals EOF) for a non-PTY process identified by pid.
func (c *Commands) CloseStdin(ctx context.Context, pid int) error {
	if c == nil || c.sandbox == nil {
		return fmt.Errorf("commands is not attached to a sandbox")
	}
	_, _, err := c.unary(ctx, "CloseStdin", ptySelectorRequest{
		Process: ptyProcessSelector{PID: pid},
	}, false)
	return err
}

// CommandHandle is a handle to a running background or reattached command.
// Consume its output either by ranging over Output() or by calling Wait().
// Kill, SendStdin, CloseStdin, and Disconnect operate on this handle's PID.
type CommandHandle struct {
	pid      int
	commands *Commands
	output   chan CommandOutput
	done     chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	control  *ptyStreamControl
	body     io.ReadCloser
	once     sync.Once
	onStdout func(string)
	onStderr func(string)

	mu        sync.Mutex
	stdoutBuf strings.Builder
	stderrBuf strings.Builder
	exitCode  *int
	errMsg    string
	exited    bool
	readErr   error
}

// PID returns the process ID inside the sandbox.
func (h *CommandHandle) PID() int { return h.pid }

// Output returns the channel of incremental stdout/stderr chunks. It is closed
// when the stream ends (process exit, disconnect, or error).
func (h *CommandHandle) Output() <-chan CommandOutput { return h.output }

// Stdout returns the stdout collected so far.
func (h *CommandHandle) Stdout() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stdoutBuf.String()
}

// Stderr returns the stderr collected so far.
func (h *CommandHandle) Stderr() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stderrBuf.String()
}

// ExitCode returns the process exit code once known. The second result is false
// while the process is still running or if envd never reported one.
func (h *CommandHandle) ExitCode() (int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.exitCode == nil {
		return 0, false
	}
	return *h.exitCode, true
}

// ErrorMessage returns the error string envd reported for the process, if any.
func (h *CommandHandle) ErrorMessage() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.errMsg
}

// Kill sends SIGKILL to this process. See Commands.Kill.
func (h *CommandHandle) Kill(ctx context.Context) (bool, error) {
	return h.commands.Kill(ctx, h.pid)
}

// SendStdin writes data to this process's stdin. See Commands.SendStdin.
func (h *CommandHandle) SendStdin(ctx context.Context, data []byte) error {
	return h.commands.SendStdin(ctx, h.pid, data)
}

// CloseStdin closes this process's stdin to signal EOF. See Commands.CloseStdin.
func (h *CommandHandle) CloseStdin(ctx context.Context) error {
	return h.commands.CloseStdin(ctx, h.pid)
}

// Disconnect stops receiving events without killing the process inside the
// sandbox. The process keeps running and can be reattached via Commands.Connect.
func (h *CommandHandle) Disconnect() error {
	h.control.disconnect()
	return h.closeBody()
}

func (h *CommandHandle) closeBody() error {
	var err error
	h.once.Do(func() { err = h.body.Close() })
	return err
}

// Wait blocks until the process exits and returns its CommandResult.
// Matches Commands.Run semantics: a non-zero exit code is returned in
// CommandResult.ExitCode without an error.
func (h *CommandHandle) Wait() (*CommandResult, error) {
	for range h.output {
	}
	<-h.done

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.readErr != nil {
		return nil, h.readErr
	}
	if !h.exited {
		return nil, fmt.Errorf("process stream ended without EndEvent")
	}
	if h.exitCode == nil {
		if h.errMsg != "" {
			return nil, fmt.Errorf("process failed: %s", h.errMsg)
		}
		return nil, fmt.Errorf("process EndEvent missing exit code")
	}
	return &CommandResult{
		Stdout:   h.stdoutBuf.String(),
		Stderr:   h.stderrBuf.String(),
		ExitCode: *h.exitCode,
	}, nil
}

func (h *CommandHandle) readLoop() {
	defer close(h.output)
	defer close(h.done)
	defer func() { _ = h.closeBody() }()
	defer h.control.clearIdle()
	defer h.cancel()

	var stdoutDec, stderrDec utf8ChunkDecoder

	emit := func(stdoutText, stderrText string) bool {
		if stdoutText == "" && stderrText == "" {
			return true
		}
		h.mu.Lock()
		if stdoutText != "" {
			h.stdoutBuf.WriteString(stdoutText)
		}
		if stderrText != "" {
			h.stderrBuf.WriteString(stderrText)
		}
		h.mu.Unlock()

		if stdoutText != "" && h.onStdout != nil {
			h.onStdout(stdoutText)
		}
		if stderrText != "" && h.onStderr != nil {
			h.onStderr(stderrText)
		}
		select {
		case h.output <- CommandOutput{Stdout: stdoutText, Stderr: stderrText}:
			return true
		case <-h.ctx.Done():
			return false
		}
	}

	for {
		ev, eos, err := readPtyEvent(h.body)
		if err != nil {
			if err != io.EOF && err != io.ErrUnexpectedEOF {
				h.setReadErr(err)
			}
			return
		}
		h.control.reset()
		if eos {
			return
		}
		if ev == nil {
			continue
		}
		if ev.Data != nil {
			var stdoutText, stderrText string
			if ev.Data.Stdout != "" {
				raw, decErr := base64.StdEncoding.DecodeString(ev.Data.Stdout)
				if decErr != nil {
					h.setReadErr(fmt.Errorf("decode stdout: %w", decErr))
					return
				}
				stdoutText = stdoutDec.Decode(raw)
			}
			if ev.Data.Stderr != "" {
				raw, decErr := base64.StdEncoding.DecodeString(ev.Data.Stderr)
				if decErr != nil {
					h.setReadErr(fmt.Errorf("decode stderr: %w", decErr))
					return
				}
				stderrText = stderrDec.Decode(raw)
			}
			if !emit(stdoutText, stderrText) {
				return
			}
		}
		if ev.End != nil {
			if !emit(stdoutDec.Flush(), stderrDec.Flush()) {
				return
			}
			h.recordEnd(ev.End)
		}
	}
}

func (h *CommandHandle) recordEnd(end *processEndEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if code, ok := end.exitCode(); ok {
		h.exitCode = &code
	} else if code, ok := exitCodeFromStatus(end.Status); ok {
		h.exitCode = &code
	} else if end.Exited {
		zero := 0
		h.exitCode = &zero
	}
	if end.Error != "" {
		h.errMsg = end.Error
	}
	h.exited = true
}

func (h *CommandHandle) setReadErr(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.readErr != nil {
		return
	}
	if h.control.isDisconnected() {
		return
	}
	if h.control.idleFired() {
		h.readErr = fmt.Errorf("command timed out after %s of inactivity", h.control.timeout)
		return
	}
	h.readErr = err
}

func (c *Commands) openStream(
	ctx context.Context,
	method string,
	payload any,
	user string,
	timeout time.Duration,
	onStdout func(string),
	onStderr func(string),
) (*CommandHandle, error) {
	s := c.sandbox
	if err := s.ensureClient(); err != nil {
		return nil, err
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	streamCtx, cancel := context.WithCancel(ctx)
	control := newPtyStreamControl(timeout, cancel)

	req, err := s.newEnvdRequest(streamCtx, http.MethodPost, "/process.Process/"+method, nil, encodeConnectEnvelope(raw))
	if err != nil {
		control.disconnect()
		return nil, err
	}
	req.Header.Set("Content-Type", connectContentType)
	req.Header.Set("Connect-Protocol-Version", connectProtocolVersion)
	req.Header.Set("Connect-Content-Encoding", "identity")
	if user != "" {
		req.Header.Set("Authorization", basicAuthUser(user))
	}
	setConnectTimeout(req, timeout)

	resp, err := s.client.dataHTTP.Do(req)
	if err != nil {
		control.disconnect()
		if control.idleFired() {
			return nil, fmt.Errorf("%s timed out after %s", method, timeout)
		}
		return nil, err
	}
	body := resp.Body
	if err := validateConnectResponse(resp); err != nil {
		defer body.Close()
		control.disconnect()
		return nil, err
	}

	pid, err := readPtyStartPID(resp.Body, method, control)
	if err != nil {
		resp.Body.Close()
		control.disconnect()
		if control.idleFired() {
			return nil, fmt.Errorf("%s timed out after %s", method, timeout)
		}
		return nil, err
	}

	h := &CommandHandle{
		pid:      pid,
		commands: c,
		output:   make(chan CommandOutput, 64),
		done:     make(chan struct{}),
		ctx:      streamCtx,
		cancel:   cancel,
		control:  control,
		body:     resp.Body,
		onStdout: onStdout,
		onStderr: onStderr,
	}
	go h.readLoop()
	return h, nil
}

func (c *Commands) unary(ctx context.Context, method string, payload any, allowNotFound bool) ([]byte, bool, error) {
	s := c.sandbox
	if err := s.ensureClient(); err != nil {
		return nil, false, err
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, false, err
	}
	req, err := s.newEnvdRequest(ctx, http.MethodPost, "/process.Process/"+method, nil, bytes.NewReader(raw))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", connectProtocolVersion)

	resp, err := s.client.dataHTTP.Do(req)
	if err != nil {
		return nil, false, err
	}
	originalBody := resp.Body
	defer originalBody.Close()

	if resp.StatusCode >= http.StatusBadRequest {
		body, _ := io.ReadAll(io.LimitReader(originalBody, maxErrorBodyBytes))
		if isRoutingPage(resp.StatusCode, responseMediaType(resp), body) {
			resp.Body = io.NopCloser(bytes.NewReader(body))
			return nil, false, fmt.Errorf("%s failed: %w", method, validateConnectResponse(resp))
		}
		if allowNotFound && isConnectNotFound(resp.StatusCode, body) {
			return nil, false, nil
		}
		return nil, false, apiErrorFromStatus(resp.StatusCode, fmt.Sprintf("%s failed: %s", method, extractErrorMessage(body, resp.StatusCode)))
	}
	if diag := misroutedHTMLDiagnostic(resp); diag != nil {
		return nil, false, fmt.Errorf("%s failed: %w", method, diag)
	}
	body, err := io.ReadAll(originalBody)
	if err != nil {
		return nil, false, fmt.Errorf("%s: read response: %w", method, err)
	}
	return body, true, nil
}

type commandInputRequest struct {
	Process ptyProcessSelector `json:"process"`
	Input   commandInput       `json:"input"`
}

type commandInput struct {
	Stdin string `json:"stdin"`
}

type processListResponse struct {
	Processes []processInfoWire `json:"processes"`
}

type processInfoWire struct {
	PID    int            `json:"pid"`
	Tag    string         `json:"tag,omitempty"`
	Config *processConfig `json:"config,omitempty"`
}

// utf8ChunkDecoder buffers an incomplete trailing UTF-8 rune across streaming
// frames so multi-byte characters split across Connect envelopes decode cleanly.
type utf8ChunkDecoder struct {
	pending []byte
}

func (d *utf8ChunkDecoder) Decode(chunk []byte) string {
	if len(chunk) == 0 {
		return ""
	}
	buf := chunk
	if len(d.pending) > 0 {
		buf = append(d.pending, chunk...)
		d.pending = nil
	}
	// Hold back up to 3 trailing bytes if they begin an incomplete UTF-8 rune.
	cut := len(buf)
	for back := 1; back <= 3 && back <= len(buf); back++ {
		start := len(buf) - back
		if utf8.RuneStart(buf[start]) {
			if !utf8.FullRune(buf[start:]) {
				cut = start
			}
			break
		}
	}
	if cut < len(buf) {
		d.pending = append([]byte(nil), buf[cut:]...)
	}
	return string(buf[:cut])
}

func (d *utf8ChunkDecoder) Flush() string {
	if len(d.pending) == 0 {
		return ""
	}
	s := string(d.pending)
	d.pending = nil
	return s
}
