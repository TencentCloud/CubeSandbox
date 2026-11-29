// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package facade

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/connect"
	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/sandswap"
)

// processStartRequest is the envd proto3 JSON shape the SDKs POST to
// process.Process/Start: {"process":{"cmd":"/bin/bash","args":["-l","-c",...],
// "envs":{...},"cwd":""},"stdin":false}.
type processStartRequest struct {
	Process struct {
		Cmd  string            `json:"cmd"`
		Args []string          `json:"args"`
		Envs map[string]string `json:"envs"`
		Cwd  string            `json:"cwd"`
	} `json:"process"`
	Stdin bool `json:"stdin"`
	// Pty is set only by PTY sessions (the SDK's pty.create uses this same
	// RPC with "pty":{"size":{...}} and an interactive shell argv).
	Pty json.RawMessage `json:"pty"`
}

// The envd ProcessEvent oneof rendered as proto3 JSON (lowerCamelCase).
type processEventStart struct {
	Pid uint32 `json:"pid"`
}

type processEventData struct {
	Stdout string `json:"stdout,omitempty"` // base64 (proto3 JSON bytes)
	Stderr string `json:"stderr,omitempty"`
}

type processEventEnd struct {
	ExitCode int    `json:"exitCode"`
	Exited   bool   `json:"exited"`
	Status   string `json:"status,omitempty"`
}

type processEvent struct {
	Start *processEventStart `json:"start,omitempty"`
	Data  *processEventData  `json:"data,omitempty"`
	End   *processEventEnd   `json:"end,omitempty"`
}

type processStartResponse struct {
	Event processEvent `json:"event"`
}

var (
	envKeyRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	shellCmds = map[string]bool{"bash": true, "sh": true, "dash": true, "ash": true, "zsh": true}
)

// reservedEnvKeys are fixed by the warden's agent environment; the exec
// extras refuse them. A request that overrides one falls back to the shell
// preamble, which can still export it for the command.
var reservedEnvKeys = map[string]bool{
	"HOME": true, "PATH": true, "PYTHONUSERBASE": true,
	"npm_config_prefix": true, "CARGO_HOME": true, "GOPATH": true,
}

var errReservedEnv = errors.New("environment variable is reserved by the sandbox")

// shQuote quotes s for /bin/sh (POSIX single-quote escaping is valid in bash
// as well).
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildCommand turns an envd process spec into the shell program the warden
// runs under `/bin/sh -c`. The warden sets a fixed agent environment and a
// fixed cwd (/workspace), so per-request env vars and cwd become a preamble.
//
// envd runs the SDK's command as `/bin/bash -l -c <script>`. With LoginShell
// on, that argv is reproduced for envd parity (profile sourcing included);
// the default drops `-l`, because a Sandswap sandbox is not a login session.
func (s *Server) buildCommand(p processStartRequest) (string, error) {
	if err := validateEnvs(p.Process.Envs); err != nil {
		return "", err
	}
	var sb strings.Builder
	keys := make([]string, 0, len(p.Process.Envs))
	for k := range p.Process.Envs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&sb, "export %s=%s; ", k, shQuote(p.Process.Envs[k]))
	}
	if cwd := p.Process.Cwd; cwd != "" {
		// envd hands cwd to the process as cmd.Dir; a relative one resolves
		// against envd's own cwd (/). The warden's fixed cwd is /workspace, so
		// resolve here and cd explicitly.
		if !strings.HasPrefix(cwd, "/") {
			cwd = "/" + cwd
		}
		fmt.Fprintf(&sb, "cd %s && ", shQuote(filepath.Clean(cwd)))
	}
	sb.WriteString("exec ")
	s.writeArgv(&sb, p.Process.Cmd, p.Process.Args)
	return sb.String(), nil
}

// buildExecRequest turns an envd process spec into Sandswap's argv/env/cwd
// extras: the warden execs the vector directly, with no shell in between. The
// SDK's shell command is `/bin/bash -l -c <script>`; `-l` is dropped unless
// LoginShell is on, because a Sandswap sandbox is not a login session.
func (s *Server) buildExecRequest(p processStartRequest) (sandswap.ExecuteRequest, error) {
	var out sandswap.ExecuteRequest
	if err := validateEnvs(p.Process.Envs); err != nil {
		return out, err
	}
	for k := range p.Process.Envs {
		if reservedEnvKeys[k] {
			return out, fmt.Errorf("%w: %s", errReservedEnv, k)
		}
	}
	if strings.TrimSpace(p.Process.Cmd) == "" {
		return out, fmt.Errorf("process cmd is empty")
	}
	argv := make([]string, 0, 1+len(p.Process.Args))
	argv = append(argv, p.Process.Cmd)
	for _, a := range p.Process.Args {
		if !s.LoginShell && a == "-l" && shellCmds[filepath.Base(p.Process.Cmd)] {
			continue
		}
		argv = append(argv, a)
	}
	out.Argv = argv
	if len(p.Process.Envs) > 0 {
		out.Env = p.Process.Envs
	}
	if cwd := p.Process.Cwd; cwd != "" {
		// envd resolves a relative cwd against its own cwd (/).
		if !strings.HasPrefix(cwd, "/") {
			cwd = "/" + cwd
		}
		out.Cwd = filepath.Clean(cwd)
	}
	return out, nil
}

func validateEnvs(envs map[string]string) error {
	for k := range envs {
		if !envKeyRe.MatchString(k) {
			return fmt.Errorf("invalid environment variable name %q", k)
		}
	}
	return nil
}

// writeArgv appends a shell-quoted argv, recognising the `shell -c script`
// form so the script is passed through verbatim instead of being executed
// twice.
func (s *Server) writeArgv(sb *strings.Builder, cmd string, args []string) {
	if shellCmds[filepath.Base(cmd)] {
		for i, a := range args {
			if a == "-c" && i+1 < len(args) {
				sb.WriteString(shQuote(cmd))
				for _, f := range args[:i] {
					if !s.LoginShell && f == "-l" {
						continue
					}
					sb.WriteByte(' ')
					sb.WriteString(shQuote(f))
				}
				sb.WriteString(" -c ")
				sb.WriteString(shQuote(args[i+1]))
				return
			}
		}
	}
	sb.WriteString(shQuote(cmd))
	for _, a := range args {
		sb.WriteByte(' ')
		sb.WriteString(shQuote(a))
	}
}

func (s *Server) handleProcessStart(w http.ResponseWriter, r *http.Request, b Binding) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, "read request: "+err.Error())
		return
	}
	env, err := connect.NewDecoder(strings.NewReader(string(body))).Next()
	if err != nil {
		connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, "decode Connect request: "+err.Error())
		return
	}
	var req processStartRequest
	if err := json.Unmarshal(env.Data, &req); err != nil {
		connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, "decode process start: "+err.Error())
		return
	}
	if len(req.Pty) > 0 && string(req.Pty) != "null" || hasFlag(req.Process.Args, "-i") {
		connect.WriteError(w, http.StatusNotImplemented, connect.CodeUnimplemented,
			"PTY sessions are not supported by sandswap-backed sandboxes (commands.run and files work; pty does not)")
		return
	}
	if req.Stdin {
		connect.WriteError(w, http.StatusNotImplemented, connect.CodeUnimplemented,
			"stdin is not supported by sandswap-backed sandboxes")
		return
	}
	execReq := sandswap.ExecuteRequest{}
	if s.ExecArgv {
		execReq, err = s.buildExecRequest(req)
		if errors.Is(err, errReservedEnv) {
			// The warden's env is fixed; the preamble can still override a
			// reserved key for this command, so keep that behavior.
			var code string
			code, err = s.buildCommand(req)
			execReq = sandswap.ExecuteRequest{Code: code, Language: "shell"}
		}
	} else {
		var code string
		code, err = s.buildCommand(req)
		execReq = sandswap.ExecuteRequest{Code: code, Language: "shell"}
	}
	if err != nil {
		connect.WriteError(w, http.StatusBadRequest, connect.CodeInvalidArgument, err.Error())
		return
	}
	timeout := s.timeoutSeconds(r)
	// The SDK applies the SAME deadline on its own HTTP read. envd wins that
	// race server-side; the facade must too, or the client sees a transport
	// timeout instead of a deadline error. The facade therefore answers
	// deadline_exceeded a little before the gateway's own kill fires (the
	// gateway still kills the process at its timeout, so nothing leaks).
	// Without a client deadline the gateway's maximum is used: "no timeout"
	// means no timeout, not the gateway's 30 s default.
	clientDeadline := time.Duration(0)
	if ms := r.Header.Get("Connect-Timeout-Ms"); strings.TrimSpace(ms) != "" {
		clientDeadline = time.Duration(timeout) * time.Second
	}
	if clientDeadline > earlyDeadline {
		clientDeadline -= earlyDeadline
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(timeout+s.maxTimeoutSec+30)*time.Second)
	defer cancel()
	if clientDeadline > 0 {
		var cancelCmd context.CancelFunc
		ctx, cancelCmd = context.WithTimeout(ctx, clientDeadline)
		defer cancelCmd()
	}

	gwStart := s.now()
	execReq.SandfsID = b.SandfsID
	execReq.Timeout = timeout
	resp, err := s.execute(ctx, b.APIKey, execReq)
	s.logStageTimings(r.Context(), "process.Process/Start", s.now().Sub(gwStart))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			writeDeadline(w, timeout)
			return
		}
		writeSandswapError(w, err)
		return
	}

	w.Header().Set("Content-Type", connect.ContentTypeStream)
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	write := streamWriter(w, flusher)
	// The start event carries a placeholder pid: the warden does not report
	// one and the SDKs do not read it.
	write(0, processStartResponse{Event: processEvent{Start: &processEventStart{Pid: 1}}})

	switch {
	case resp.Status == "done":
		if resp.Stdout != "" || resp.Stderr != "" {
			write(0, processStartResponse{Event: processEvent{Data: &processEventData{
				Stdout: base64.StdEncoding.EncodeToString([]byte(resp.Stdout)),
				Stderr: base64.StdEncoding.EncodeToString([]byte(resp.Stderr)),
			}}})
		}
		write(0, processStartResponse{Event: processEvent{End: &processEventEnd{ExitCode: resp.ExitCode, Exited: true, Status: "exited"}}})
		// The Connect end-of-stream frame is empty unless it carries an error;
		// a JSON "null" payload would trip the SDK's end-frame parser.
		_, _ = w.Write(connect.Encode(connect.FlagEndStream, nil))
		if flusher != nil {
			flusher.Flush()
		}
	default:
		// timed_out / killed / expired / error: whatever the command managed
		// to write before it ended is still delivered (envd streams it before
		// the failure), then the terminating error frame.
		writeData := func() {
			if resp.Stdout != "" || resp.Stderr != "" {
				write(0, processStartResponse{Event: processEvent{Data: &processEventData{
					Stdout: base64.StdEncoding.EncodeToString([]byte(resp.Stdout)),
					Stderr: base64.StdEncoding.EncodeToString([]byte(resp.Stderr)),
				}}})
			}
		}
		if resp.Status == "timed_out" {
			writeData()
			frame, _ := connect.EndStreamError(connect.CodeDeadlineExceeded, fmt.Sprintf("command timed out after %ds", timeout))
			_, _ = w.Write(frame)
			break
		}
		writeData()
		msg := resp.Error
		if msg == "" {
			msg = "process " + resp.Status
		}
		frame, _ := connect.EndStreamError(connect.CodeInternal, connect.SanitizeMessage(msg))
		_, _ = w.Write(frame)
	}
	if flusher != nil {
		flusher.Flush()
	}
}

// earlyDeadline is how long before the client's own deadline the facade
// reports deadline_exceeded.
const earlyDeadline = 250 * time.Millisecond

func streamWriter(w http.ResponseWriter, flusher http.Flusher) func(flags byte, v any) {
	return func(flags byte, v any) {
		frame, err := connect.EncodeJSON(flags, v)
		if err != nil {
			return
		}
		_, _ = w.Write(frame)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// writeDeadline renders the stream shape the SDK turns into
// "deadline_exceeded: command timed out".
func writeDeadline(w http.ResponseWriter, timeout int) {
	w.Header().Set("Content-Type", connect.ContentTypeStream)
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	write := streamWriter(w, flusher)
	write(0, processStartResponse{Event: processEvent{Start: &processEventStart{Pid: 1}}})
	frame, _ := connect.EndStreamError(connect.CodeDeadlineExceeded, fmt.Sprintf("command timed out after %ds", timeout))
	_, _ = w.Write(frame)
	if flusher != nil {
		flusher.Flush()
	}
}

// hasFlag reports whether argv carries an option verbatim.
func hasFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}
