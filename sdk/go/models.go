// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"encoding/json"
	"strings"
	"time"
)

// Sandbox is a connected CubeSandbox instance returned by create/connect.
type Sandbox struct {
	client       *Client       `json:"-"`
	cloneCleanup *cloneCleanup `json:"-"`
	mcpToken     string

	TemplateID         string `json:"templateID"`
	SandboxID          string `json:"sandboxID"`
	Alias              string `json:"alias,omitempty"`
	ClientID           string `json:"clientID"`
	EnvdVersion        string `json:"envdVersion"`
	EnvdAccessToken    string `json:"envdAccessToken,omitempty"`
	TrafficAccessToken string `json:"trafficAccessToken,omitempty"`
	Domain             string `json:"domain,omitempty"`
}

// SandboxInfo is returned by list and get-info endpoints.
type SandboxInfo struct {
	TemplateID  string     `json:"templateID"`
	Alias       string     `json:"alias,omitempty"`
	SandboxID   string     `json:"sandboxID"`
	ClientID    string     `json:"clientID"`
	StartedAt   time.Time  `json:"startedAt"`
	EndAt       *time.Time `json:"endAt,omitempty"`
	EnvdVersion string     `json:"envdVersion"`
	Domain      string     `json:"domain,omitempty"`
	CPUCount    int        `json:"cpuCount"`
	// CPUMilli is the exact CPU allocation in millicores (e.g. 500 for 0.5
	// vCPU). It is nil when the server omits it; CPUCount truncates sub-core
	// values to 0, so prefer CPUMilli for fractional CPU.
	CPUMilli *int `json:"cpuMilli,omitempty"`
	// MemoryMB is memory in MiB; the historical field name is retained.
	MemoryMB          int               `json:"memoryMB"`
	DiskSizeMB        *int              `json:"diskSizeMB,omitempty"`
	Metadata          map[string]string `json:"metadata,omitempty"`
	State             string            `json:"state"`
	VolumeMounts      []VolumeMount     `json:"volumeMounts,omitempty"`
	Backend           string            `json:"backend,omitempty"`
	PauseSnapshotID   string            `json:"pauseSnapshotID,omitempty"`
	PauseRemoteStatus string            `json:"pauseRemoteStatus,omitempty"`
}

// IsPauseRemoteReady reports whether the paused sandbox's remote snapshot
// artifact has finished replicating and is ready for cross-node resume.
func (s SandboxInfo) IsPauseRemoteReady() bool {
	return strings.EqualFold(strings.TrimSpace(s.PauseRemoteStatus), "ready")
}

type VolumeMount struct {
	Name string `json:"name"`
	Path string `json:"path"`
	// ReadOnly is false when the API omits the field (CubeAPI skips serializing false).
	ReadOnly bool `json:"readOnly,omitempty"`
}

type NetworkOptions struct {
	// AllowPublicTraffic gates default public egress; nil leaves it to the
	// server default. AllowOut/DenyOut are L3/L4 CIDRs or hostnames; an
	// AllowOut entry may be limited to one port and protocol
	// ("<host>:<port>:tcp", "<host>:<port>:udp", "<host>:icmp"; host is a
	// single IPv4 address or a domain), DenyOut takes no such entries. Rules
	// are L7 host/path/SNI matches with audit and credential injection.
	AllowPublicTraffic *bool
	AllowOut           []string
	DenyOut            []string
	Rules              []Rule
	// MaskRequestHost is the Host authority forwarded to user services.
	// ${PORT} expands to the requested sandbox port.
	MaskRequestHost *string
}

type CreateOptions struct {
	TemplateID string
	// Optional idle TTL; nil omits the field. See docs/guide/lifecycle.md.
	Timeout             *time.Duration
	EnvVars             map[string]string
	Metadata            map[string]string
	AllowInternetAccess *bool
	Network             NetworkOptions
	// VolumeMounts attaches existing persistent volumes at creation. Each
	// mount's Name must be an existing volumeID (see Client.CreateVolume) and
	// Path a clean absolute path inside the sandbox.
	VolumeMounts []VolumeMount
	// MCP starts mcp-gateway with these servers after the sandbox is created.
	// Without TemplateID, Config.MCPTemplateID is tried first and
	// Config.TemplateID is used only if that template does not exist. Connect
	// with Sandbox.GetMCPURL and Sandbox.GetMCPToken.
	MCP MCPServers
	// CPU is the optional requested CPU in millicores (NOT vCPU count — e.g.
	// 4000 = 4 vCPUs; positive multiple of 1000 within template [cpu, maxCpu],
	// x86_64 only).
	CPU *uint32
	// Memory is the optional requested memory in MiB (within template
	// [memory, maxMemory] in 128 MiB steps, x86_64 only).
	Memory *uint32
	// RootfsSize is the optional target writable rootfs size as a Kubernetes
	// quantity string in 512Mi steps, up to 1Pi (e.g. "2560Mi", "20Gi").
	// Scale-up only against the template or snapshot baseline; shrinking is
	// rejected. Sent as CubeAPI rootfsSize.
	RootfsSize string
	Extra      map[string]any
}

// ConnectOptions configures Client.Connect.
type ConnectOptions struct {
	// Optional minimum remaining idle TTL; nil omits the field.
	Timeout *time.Duration
	// DistributionScope restricts resume placement to specific compute node IDs
	// or host IPs when resuming a paused sandbox (ignored if already running).
	DistributionScope []string
}

// UpdateNetworkOptions is the desired egress policy for Sandbox.UpdateNetwork.
//
// It embeds NetworkOptions and carries AllowInternetAccess alongside it rather
// than beside it, mirroring E2B's SandboxNetworkUpdate so code written against
// either SDK works unchanged. CreateOptions keeps the flag as a sibling of
// Network because E2B's create draws the same line.
//
// The whole struct is the desired state, not a patch: a zero-valued egress field
// is cleared rather than left as it was. AllowInternetAccess is presence-based —
// nil is not the same as pointing at true. The embedded NetworkOptions fields
// AllowPublicTraffic and MaskRequestHost are create-only and ignored here;
// their create-time values stay unchanged.
type UpdateNetworkOptions struct {
	NetworkOptions
	// AllowInternetAccess gates traffic outside the allow list; nil leaves the
	// field off the request entirely, so the server applies its default.
	AllowInternetAccess *bool
}

// DurationPtr returns a pointer to d. It is a convenience for optional
// duration fields such as CreateOptions.Timeout and Sandbox.Resume, where nil
// means "not provided; let the server decide".
func DurationPtr(d time.Duration) *time.Duration {
	return &d
}

// IntPtr returns a pointer to i, for optional int fields such as
// ForkOptions.Count, where nil means "not provided; use the default".
func IntPtr(i int) *int {
	return &i
}

// Uint32Ptr returns a pointer to v, for optional uint32 fields such as
// CreateOptions.CPU, CreateOptions.Memory, BuildTemplateOptions.MaxCPU,
// and BuildTemplateOptions.MaxMemory.
func Uint32Ptr(v uint32) *uint32 {
	return &v
}

// NeverTimeout requests a sandbox that never idle-times-out. See docs/guide/lifecycle.md.
const NeverTimeout time.Duration = -1

type PauseOptions struct {
	Wait     *bool
	Timeout  time.Duration
	Interval time.Duration
}

type RunCodeOptions struct {
	Language string
	Envs     map[string]string
	Timeout  time.Duration

	OnStdout func(OutputMessage)
	OnStderr func(OutputMessage)
	OnResult func(Result)
	OnError  func(ExecutionError)
}

type CommandOptions struct {
	Timeout time.Duration
	Envs    map[string]string
	Cwd     string
	// User authenticates the envd process call (Basic auth). Empty defaults to
	// "root" to match the Python SDK and avoid old-envd "no user specified".
	User string
	// Stdin enables stdin on processes launched with Commands.Start so
	// Commands.SendStdin and Commands.CloseStdin can write to them.
	// Ignored by Commands.Run, which does not return a handle.
	Stdin bool

	// OnStdout and OnStderr receive decoded output chunks while Run or Start is
	// reading the command stream. They run synchronously, in stream order, so
	// callbacks should not block. Chunks are not necessarily lines. Output is
	// still collected in CommandResult when callbacks are set.
	OnStdout func(string)
	OnStderr func(string)
}

// CommandConnectOptions configures Commands.Connect.
type CommandConnectOptions struct {
	// Timeout is the optional idle/server-side deadline (Connect-Timeout-Ms).
	// Non-positive disables both.
	Timeout  time.Duration
	OnStdout func(string)
	OnStderr func(string)
}

// CommandOutput is an incremental stdout/stderr chunk delivered by CommandHandle.Output.
type CommandOutput struct {
	Stdout string
	Stderr string
}

// ProcessInfo describes a running process returned by Commands.List.
type ProcessInfo struct {
	PID  int
	Cmd  string
	Args []string
	Envs map[string]string
	Cwd  string
	Tag  string
}

type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

type Logs struct {
	Stdout []string
	Stderr []string
}

type ExecutionError struct {
	Name      string   `json:"name"`
	Value     string   `json:"value"`
	Traceback []string `json:"traceback"`
}

type Result struct {
	Text         string         `json:"text,omitempty"`
	HTML         string         `json:"html,omitempty"`
	Markdown     string         `json:"markdown,omitempty"`
	SVG          string         `json:"svg,omitempty"`
	PNG          string         `json:"png,omitempty"`
	JPEG         string         `json:"jpeg,omitempty"`
	PDF          string         `json:"pdf,omitempty"`
	Latex        string         `json:"latex,omitempty"`
	JSONData     map[string]any `json:"json_data,omitempty"`
	JavaScript   string         `json:"javascript,omitempty"`
	IsMainResult bool           `json:"is_main_result,omitempty"`
	Extra        map[string]any `json:"extra,omitempty"`
	// Data and Chart preserve the raw JSON values independently of JSONData.
	// Missing fields are nil. An explicit JSON null contains the bytes "null".
	Data  json.RawMessage `json:"data,omitempty"`
	Chart json.RawMessage `json:"chart,omitempty"`
}

// UnmarshalJSON reads application/json output from "json", the key the code
// interpreter sends, and falls back to "json_data". A "json" value that is not
// an object, such as display(JSON([1, 2])), is ignored rather than dropping the
// whole result.
func (r *Result) UnmarshalJSON(data []byte) error {
	type alias Result
	var tmp struct {
		alias
		JSON json.RawMessage `json:"json"`
	}
	if err := json.Unmarshal(data, &tmp); err != nil {
		return err
	}
	var obj map[string]any
	if json.Unmarshal(tmp.JSON, &obj) == nil && obj != nil {
		tmp.JSONData = obj
	}
	*r = Result(tmp.alias)
	return nil
}

type Execution struct {
	Results        []Result
	Logs           Logs
	Error          *ExecutionError
	ExecutionCount *int
	Text           string
}

type OutputMessage struct {
	Text string
	// Timestamp preserves the server's string value or the original text of a
	// JSON number. Missing, null, or unsupported values yield an empty string.
	Timestamp string
	IsStderr  bool
}

// WriteEntry is a path + data pair for Files.WriteFiles.
type WriteEntry struct {
	Path string
	Data []byte
}

// FileEntry represents a file or directory returned by envd filesystem RPCs.
type FileEntry struct {
	Name         string `json:"name"`
	Type         string `json:"type"`
	Path         string `json:"path"`
	Size         int64  `json:"size,string"`
	Mode         int    `json:"mode"`
	Permissions  string `json:"permissions"`
	Owner        string `json:"owner"`
	Group        string `json:"group"`
	ModifiedTime string `json:"modifiedTime"`
}

func (e FileEntry) IsDir() bool {
	return e.Type == "FILE_TYPE_DIRECTORY"
}

// NotFoundError is returned when a filesystem path does not exist.
type NotFoundError struct {
	Path    string
	Message string
}

func (e *NotFoundError) Error() string {
	return e.Message
}

// WatchEvent represents a filesystem change detected by WatchDir.
type WatchEvent struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

func (e *Execution) mainText() string {
	if e == nil {
		return ""
	}
	if e.Text != "" {
		return e.Text
	}
	for _, result := range e.Results {
		if result.IsMainResult {
			return result.Text
		}
	}
	return ""
}
