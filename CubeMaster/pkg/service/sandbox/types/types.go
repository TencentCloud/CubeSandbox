// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

// Package types common definitions of common types of cube master.
package types

import (
	"time"

	jsoniter "github.com/json-iterator/go"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/node"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/qos"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	imagev1 "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/images/v1"
)

// NeverTimeout is the never-timeout idle TTL sentinel (-1).
// See docs/guide/lifecycle.md — Timeout semantics (canonical).
const NeverTimeout = -1

// endAtStatus values carried on the sandbox query responses, so callers can
// tell a real never-timeout from a failed deadline lookup.
const (
	EndAtStatusDeadline = "deadline"
	EndAtStatusNever    = "never"
	EndAtStatusUnknown  = "unknown"
)

// TimeoutPtr is a convenience constructor for the pointer-typed
// CreateCubeSandboxReq.Timeout field.
func TimeoutPtr(v int) *int {
	return &v
}

type Request struct {
	RequestID string `json:"requestID"`
}

type Res struct {
	RequestID string `json:"requestID,omitempty"`
	Ret       *Ret   `json:"ret,omitempty"`
}

type Ret struct {
	RetCode   int    `json:"ret_code"`
	RetMsg    string `json:"ret_msg"`
	RetReason string `json:"ret_reason,omitempty"`
}

type HostChangeEvent struct {
	*Request
	HostIDs   []string
	EventType string
}

type CreateCubeSandboxReq struct {
	*Request

	// Name is the optional caller-specified stable routing name (issue #2005).
	// CubeProxy accepts it in host (`<port>-<name>.<domain>`) and path
	// (`/sandbox/<name>/<port>/`) routes the same way as sandbox_id, so URLs
	// survive kill + recreate with the same name. Uniquely held by one live
	// sandbox cluster-wide; validated by sandbox.ValidateSandboxName and
	// persisted on t_cube_sandbox_spec. Empty = no stable name.
	Name string `json:"name,omitempty"`
	// Optional idle TTL in seconds; nil = client omitted the field.
	// See docs/guide/lifecycle.md — Timeout semantics (canonical).
	Timeout           *int               `json:"timeout,omitempty"`
	SnapshotDir       string             `json:"snapshot_dir,omitempty"`
	InsId             string             `json:"ins_id,omitempty"`
	InsIp             string             `json:"ins_ip,omitempty"`
	Volumes           []*Volume          `json:"volumes,omitempty"`
	CubeNetworkConfig *CubeNetworkConfig `json:"cube_network_config,omitempty"`

	Containers []*Container `json:"containers,omitempty"`

	Annotations map[string]string `json:"annotations,omitempty" `
	Labels      map[string]string `json:"labels,omitempty" `
	// CreateTimeEnvVars carries sandbox-level env vars requested at create
	// time. CubeMaster serializes them into an internal annotation so cubelet
	// can initialize envd after sandbox startup.
	CreateTimeEnvVars map[string]string `json:"create_time_env_vars,omitempty"`
	DistributionScope []string          `json:"distribution_scope,omitempty"`
	InstanceType      string            `json:"instance_type,omitempty"`
	NetworkType       string            `json:"network_type,omitempty"`
	// Backend is the CoW store (xfs/jfs/cubestor) for snapshot restore / create-from-snap.
	// Empty means xfs.
	Backend string `json:"backend,omitempty"`

	// SnapshotMode is the artifact mode of the snapshot this sandbox is created
	// from. Master sets it from the snapshot record; the public create DTO never
	// exposes it (constructCreateReq clears any client value).
	SnapshotMode string `json:"snapshot_mode,omitempty"`

	// RestartPolicy is Never, OnFailure or Always. Empty means Never.
	RestartPolicy  string                          `json:"restart_policy,omitempty"`
	RestartBackoff *cubeboxv1.RestartBackoffConfig `json:"restart_backoff,omitempty"`
	// LivenessProbe is applied to the first container when that container
	// has none. CubeAPI has no per-container body, so this is how a caller
	// names a probe.
	LivenessProbe *cubeboxv1.LivenessProbe `json:"liveness_probe,omitempty"`

	RuntimeHandler string `json:"runtime_handler,omitempty"`
	Namespace      string `json:"namespace,omitempty"`

	// AutoPause selects pause instead of kill when the node confirms idle expiry.
	AutoPause bool `json:"auto_pause,omitempty"`

	// AutoResume signals that an incoming request hitting a paused sandbox
	// should transparently resume it. Default false means a request hitting a
	// paused sandbox returns an error instead.
	AutoResume bool `json:"auto_resume,omitempty"`

	// Resources optionally overrides the template's CPU and/or memory within
	// the template's [boot, max] hotplug bounds.
	Resources *Resource `json:"resources,omitempty"`

	// RootfsSize optionally expands the sandbox's private writable rootfs
	// (Kubernetes quantity syntax in 512Mi steps, up to 1Pi, e.g. "2560Mi", "4Gi")
	// above the template/snapshot baseline.
	RootfsSize string `json:"rootfs_size,omitempty"`
}

func (r *CreateCubeSandboxReq) UnmarshalJSON(data []byte) error {
	type rawCreateCubeSandboxReq CreateCubeSandboxReq
	type requestIDEnvelope struct {
		RequestID      string `json:"requestID"`
		SnakeRequestID string `json:"request_id"`
	}
	var aux rawCreateCubeSandboxReq
	if err := FastestJsoniter.Unmarshal(data, &aux); err != nil {
		return err
	}
	var envelope requestIDEnvelope
	if err := FastestJsoniter.Unmarshal(data, &envelope); err != nil {
		return err
	}
	*r = CreateCubeSandboxReq(aux)
	if r.Request == nil {
		r.Request = &Request{}
	}
	r.RequestID = envelope.RequestID
	if envelope.SnakeRequestID != "" {
		r.RequestID = envelope.SnakeRequestID
	}
	return nil
}

type CreateCubeSandboxRes struct {
	// CreateNotStarted certifies that no node RPC was issued and none can start
	// after this response. Internal callers may release pre-create reservations.
	CreateNotStarted bool `json:"-"`
	RequestID        string
	Ret              *Ret   `json:"ret,omitempty"`
	SandboxID        string `json:"sandbox_id,omitempty"`
	SandboxIP        string `json:"sandbox_ip,omitempty"`
	HostID           string `json:"host_id,omitempty"`
	HostIP           string `json:"host_ip,omitempty"`
	// Name echoes the caller-specified stable routing name from the request.
	// Empty when the sandbox was created without one.
	Name string `json:"name,omitempty"`
	// TrafficAccessToken is populated only when the request set
	// CubeNetworkConfig.AllowPublicTraffic = false. Empty otherwise.
	TrafficAccessToken string            `json:"traffic_access_token,omitempty"`
	ExtInfo            map[string]string `json:"ext_info,omitempty"`
}

type Resource struct {
	Cpu string `json:"cpu,omitempty"`

	Mem string `json:"mem,omitempty"`

	Limit *RequestLimit `json:"limit,omitempty"`
}

type RequestLimit struct {
	Cpu string `json:"cpu,omitempty"`

	Mem string `json:"mem,omitempty"`
}

type CubeNetworkConfig struct {
	AllowInternetAccess *bool `json:"allowInternetAccess,omitempty"`
	// AllowPublicTraffic gates inbound public-URL access. nil leaves the
	// server-side default (true / publicly reachable). false makes the
	// sandbox require a matching traffic-access-token header on every
	// request hitting CubeProxy. See plan/restrict-public-access.md.
	AllowPublicTraffic *bool         `json:"allowPublicTraffic,omitempty"`
	AllowOut           []string      `json:"allowOut,omitempty"`
	DenyOut            []string      `json:"denyOut,omitempty"`
	Rules              []*EgressRule `json:"rules,omitempty"`
	// MaskRequestHost is an ingress-only Host authority template consumed by
	// CubeProxy. It is intentionally not forwarded to Cubelet.
	MaskRequestHost *string `json:"maskRequestHost,omitempty"`
	// Set when the config carried rules, which are scrubbed from this echo.
	RulesPresent *bool `json:"rules_present,omitempty"`
}

// EgressRule is an L7 egress rule, evaluated first-match-wins.
type EgressRule struct {
	Name   string            `json:"name"`
	Match  *EgressRuleMatch  `json:"match,omitempty"`
	Action *EgressRuleAction `json:"action,omitempty"`
}

// EgressRuleMatch holds the per-request match conditions for an EgressRule.
// All fields are optional; an empty match matches any request.
//
// Port + Scheme together select which TCP port CubeEgress intercepts:
//   - both nil: legacy behavior — CubeEgress captures the default {80/http,
//     443/https} pair.
//   - both set: CubeEgress captures the specific (host, port) tuple, routing
//     via skb->mark to the HTTP (scheme="http") or HTTPS (scheme="https")
//     TPROXY listener. Every rule sharing the same (host, port) MUST agree on
//     scheme; the server rejects the whole policy if it detects a mismatch.
type EgressRuleMatch struct {
	SNI    *string  `json:"sni,omitempty"`
	Host   *string  `json:"host,omitempty"`
	Method []string `json:"method,omitempty"`
	Path   *string  `json:"path,omitempty"`
	Scheme *string  `json:"scheme,omitempty"`
	Port   *int     `json:"port,omitempty"`
}

// EgressRuleAction holds the action taken when an EgressRule matches.
type EgressRuleAction struct {
	Allow  bool                `json:"allow"`
	Audit  *string             `json:"audit,omitempty"`
	Inject []*EgressRuleInject `json:"inject,omitempty"`
}

// EgressRuleInject is a credential injection. Honored when Action.Allow=true
// and the request is HTTPS with matching SNI/Host (downstream enforces).
type EgressRuleInject struct {
	Header string  `json:"header"`
	Secret string  `json:"secret"`
	Format *string `json:"format,omitempty"`
}

// DeepCopy returns an independent copy of the network configuration, including
// all nested rule pointers. Keep field-copy knowledge here so template, HTTP,
// and CLI paths cannot drift when the contract grows.
func (c *CubeNetworkConfig) DeepCopy() *CubeNetworkConfig {
	if c == nil {
		return nil
	}
	out := &CubeNetworkConfig{
		AllowInternetAccess: cloneBoolPtr(c.AllowInternetAccess),
		AllowPublicTraffic:  cloneBoolPtr(c.AllowPublicTraffic),
		AllowOut:            append([]string(nil), c.AllowOut...),
		DenyOut:             append([]string(nil), c.DenyOut...),
		MaskRequestHost:     cloneStringPtr(c.MaskRequestHost),
		RulesPresent:        cloneBoolPtr(c.RulesPresent),
	}
	if len(c.Rules) > 0 {
		out.Rules = make([]*EgressRule, 0, len(c.Rules))
		for _, rule := range c.Rules {
			out.Rules = append(out.Rules, rule.DeepCopy())
		}
	}
	return out
}

func (r *EgressRule) DeepCopy() *EgressRule {
	if r == nil {
		return nil
	}
	out := &EgressRule{Name: r.Name}
	if r.Match != nil {
		out.Match = &EgressRuleMatch{
			SNI:    cloneStringPtr(r.Match.SNI),
			Host:   cloneStringPtr(r.Match.Host),
			Method: append([]string(nil), r.Match.Method...),
			Path:   cloneStringPtr(r.Match.Path),
			Scheme: cloneStringPtr(r.Match.Scheme),
			Port:   cloneIntPtr(r.Match.Port),
		}
	}
	if r.Action != nil {
		out.Action = &EgressRuleAction{
			Allow: r.Action.Allow,
			Audit: cloneStringPtr(r.Action.Audit),
		}
		if len(r.Action.Inject) > 0 {
			out.Action.Inject = make([]*EgressRuleInject, 0, len(r.Action.Inject))
			for _, inject := range r.Action.Inject {
				if inject == nil {
					continue
				}
				out.Action.Inject = append(out.Action.Inject, &EgressRuleInject{
					Header: inject.Header,
					Secret: inject.Secret,
					Format: cloneStringPtr(inject.Format),
				})
			}
		}
	}
	return out
}

func cloneBoolPtr(value *bool) *bool {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneIntPtr(value *int) *int {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

type Volume struct {
	Name string `json:"name,omitempty"`

	VolumeSource *VolumeSource `json:"volume_source,omitempty"`
}

type VolumeSource struct {
	EmptyDir             *EmptyDirVolumeSource    `json:"empty_dir,omitempty"`
	SandboxPath          *SandboxPathVolumeSource `json:"sandbox_path,omitempty"`
	HostDirVolumeSources *HostDirVolumeSources    `json:"host_dir_volumes,omitempty"`

	Image *imagev1.ImageVolumeSource `protobuf:"bytes,9,opt,name=image,proto3" json:"image,omitempty"`

	// PluginVolume delegates provisioning to a named external VolumePlugin
	// (built-in, binary or RPC) on the Cubelet node.
	// Field number 11 matches cubebox.proto VolumeSource.plugin_volume.
	PluginVolume *PluginVolumeSource `json:"plugin_volume,omitempty"`
}

type HostDirVolumeSources struct {
	VolumeSources []*HostDirSource `json:"volume_sources,omitempty"`
}

type HostDirSource struct {
	Name string `json:"name,omitempty"`

	HostPath string `json:"host_path,omitempty"`
}

type EmptyDirVolumeSource struct {
	Medium int32 `json:"medium,omitempty"`

	SizeLimit string `json:"size_limit,omitempty"`
}

type SandboxPathVolumeSource struct {
	Path string `json:"path,omitempty"`

	Type string `json:"type,omitempty"`
}

type Container struct {
	Name string `json:"name,omitempty"`

	Image *ImageSpec `json:"image,omitempty"`

	Command []string `json:"command,omitempty"`

	Args []string `json:"args,omitempty"`

	WorkingDir string `json:"working_dir,omitempty"`

	Envs []*KeyValue `json:"envs,omitempty"`

	VolumeMounts []*cubeboxv1.VolumeMounts `json:"volume_mounts,omitempty"`

	RLimit *RLimit `json:"r_limit,omitempty"`

	Resources *Resource `json:"resources,omitempty"`

	SecurityContext *ContainerSecurityContext `json:"security_context,omitempty"`

	Probe *Probe `json:"probe,omitempty"`

	// LivenessProbe is the runtime health check (seconds). Distinct from Probe.
	LivenessProbe *cubeboxv1.LivenessProbe `json:"liveness_probe,omitempty"`

	Sysctls map[string]string `json:"sysctls,omitempty" `

	Syscalls []*SysCall `json:"syscalls,omitempty"`

	DnsConfig *DNSConfig `json:"dns_config,omitempty"`

	Annotations map[string]string `json:"annotations,omitempty" `
	HostAliases []*HostAlias      `json:"host_aliases,omitempty"`
	Prestop     *PreStop          `json:"prestop,omitempty"`
	Poststop    *PostStop         `json:"poststop,omitempty"`

	Lifecycle *cubeboxv1.TemplateLifecycleCommands `json:"lifecycle,omitempty"`

	Id    string `json:"id,omitempty"`
	Hooks *Hooks `json:"hooks,omitempty"`
}

type Hooks struct {
	Prestart []*Hook `json:"prestart,omitempty"`
}

type Hook struct {
	Path    string   `json:"path,omitempty"`
	Args    []string `json:"args,omitempty"`
	Env     []string `json:"env,omitempty"`
	Timeout *int32   `json:"timeout,omitempty"`
}

type PreStop struct {
	TerminationGracePeriodMs int32 `json:"termination_grace_period_ms,omitempty"`

	LifecyleHandler *LifecycleHandler `json:"lifecyle_handler,omitempty"`
}

type PostStop struct {
	TimeoutMs int32 `json:"timeout_ms,omitempty"`

	LifecyleHandler *LifecycleHandler `json:"lifecyle_handler,omitempty"`
}

type LifecycleHandler struct {
	HttpGet *HTTPGetAction `json:"http_get,omitempty"`
}

type HostAlias struct {
	Hostnames []string `json:"hostnames,omitempty"`
	Ip        string   `json:"ip,omitempty"`
}

type ImageSpec struct {
	Image             string            `json:"image,omitempty"`
	Name              string            `json:"name,omitempty"`
	Token             string            `json:"token,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty" `
	StorageMedia      string            `json:"storage_media,omitempty"`
	WritableLayerSize string            `json:"writable_layer_size,omitempty"`
}

type KeyValue struct {
	Key   string `json:"key,omitempty"`
	Value string `json:"value,omitempty"`
}

type RLimit struct {
	NoFile uint64 `json:"no_file,omitempty"`
}

type ContainerSecurityContext struct {
	Capabilities *Capability `json:"capabilities,omitempty"`

	Privileged bool `json:"privileged,omitempty"`

	RunAsUser *Int64Value `json:"run_as_user,omitempty"`

	NoNewPrivs bool `json:"no_new_privs,omitempty"`

	RunAsGroup *Int64Value `json:"run_as_group,omitempty"`

	RunAsUsername string `json:"run_as_username,omitempty"`

	ReadonlyRootfs bool `json:"readonly_rootfs,omitempty"`
}

type Int64Value struct {
	Value int64 `json:"value,omitempty"`
}

type Capability struct {
	AddCapabilities []string `json:"add_capabilities,omitempty"`

	DropCapabilities []string `json:"drop_capabilities,omitempty"`

	AddAmbientCapabilities []string `json:"add_ambient_capabilities,omitempty"`
}

type Probe struct {
	ProbeHandler *ProbeHandler `json:"probe_handler,omitempty"`

	InitialDelaySeconds int32 `json:"initial_delay_seconds,omitempty"`

	TimeoutSeconds int32 `json:"timeout_seconds,omitempty"`

	InitialDelayMs int32 `json:"initial_delay_ms,omitempty"`

	TimeoutMs int32 `json:"timeout_ms,omitempty"`

	PeriodMs int32 `json:"period_ms,omitempty"`

	SuccessThreshold int32 `json:"success_threshold,omitempty"`

	FailureThreshold int32 `json:"failure_threshold,omitempty"`

	ProbeTimeoutMs int32 `json:"probe_timeout_ms,omitempty"`
}

type ProbeHandler struct {
	TCPSocket *TCPSocketAction `json:"tcp_socket,omitempty"`
	Ping      *PingAction      `json:"ping,omitempty"`
	HttpGet   *HTTPGetAction   `json:"http_get,omitempty"`
}

type HTTPGetAction struct {
	Path *string `json:"path,omitempty"`

	Port int32 `json:"port,omitempty"`

	Host *string `json:"host,omitempty"`

	HttpHeaders []*HTTPHeader `json:"http_headers,omitempty"`
}

type HTTPHeader struct {
	Name *string `json:"name,omitempty"`

	Value *string `json:"value,omitempty"`
}

type TCPSocketAction struct {
	Port int32  `json:"port,omitempty"`
	Host string `json:"host,omitempty"`
}

type PingAction struct {
	Udp bool `json:"udp,omitempty"`
}

type SysCall struct {
	Names []string `json:"names,omitempty"`

	Action string `json:"action,omitempty"`
	Errno  uint32 `json:"errno,omitempty"`

	Args []*LinuxSeccompArg `json:"args,omitempty"`
}

type LinuxSeccompArg struct {
	Index    uint32 `json:"index,omitempty"`
	Value    uint64 `json:"value,omitempty"`
	ValueTwo uint64 `json:"value_two,omitempty"`

	Op string `json:"op,omitempty"`
}

type DNSConfig struct {
	Servers []string `json:"servers,omitempty"`

	Searches []string `json:"searches,omitempty"`

	Options []string `json:"options,omitempty"`
}

type CubeSandboxFilter struct {
	LabelSelector map[string]string `json:"label_selector,omitempty"`
}

type DeleteCubeSandboxRes struct {
	RequestID string `json:"requestID,omitempty"`

	Ret *Ret `json:"ret,omitempty"`

	SandboxID string            `json:"sandbox_id,omitempty"`
	ExtInfo   map[string]string `json:"ext_info,omitempty"`
}

type DeleteCubeSandboxReq struct {
	RequestID   string            `json:"requestID,omitempty"`
	SandboxID   string            `json:"sandbox_id,omitempty"`
	HostIP      string            `json:"host_ip,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty" `

	Filter       *CubeSandboxFilter `json:"filter,omitempty"`
	InstanceType string             `json:"instance_type,omitempty"`

	Sync bool `json:"sync,omitempty"`

	// KillReason is a free-form string explaining why this destroy was
	// initiated. Mirrors e2b's KillReason enum (request | timeout | orphaned
	// | base_template_missing | ...).
	KillReason string `json:"kill_reason,omitempty"`
}

type ListCubeSandboxReq struct {
	RequestID string `json:"requestID,omitempty"`
	StartIdx  int    `json:"start_idx,omitempty"`
	Size      int    `json:"size,omitempty"`

	HostID string `json:"host_id,omitempty"`

	Filter       *CubeSandboxFilter `json:"filter,omitempty"`
	InstanceType string             `json:"instance_type,omitempty"`

	// SkipPauseBindings leaves out Master pause-binding rows synthesized on
	// top of the Cubelet scan (used by the node deletion live inventory check).
	SkipPauseBindings bool `json:"-"`
}

type ListCubeSandboxRes struct {
	RequestID string              `json:"requestID,omitempty"`
	Ret       *Ret                `json:"ret,omitempty"`
	EndIdx    int                 `json:"end_idx,omitempty"`
	Size      int                 `json:"size,omitempty"`
	Total     int                 `json:"total,omitempty"`
	Data      []*SandboxBriefData `json:"data,omitempty"`
}

// SandboxBriefData is the list view of one sandbox. CreateAt and PauseAt are
// Unix nanoseconds; EndAt is Unix milliseconds.
type SandboxBriefData struct {
	SandboxID string `json:"sandbox_id,omitempty"`
	// Name is the optional caller-specified stable routing name (issue #2005).
	// Echoed from the persisted spec; empty when the sandbox has none.
	Name       string `json:"name,omitempty"`
	Status     int32  `json:"status,omitempty"`
	HostID     string `json:"host_id,omitempty"`
	HostIP     string `json:"host_ip,omitempty"`
	TemplateID string `json:"template_id,omitempty"`
	Backend    string `json:"backend,omitempty"`
	// PauseSnapshotID / RemoteStatus / PauseStatus come from the Master pause
	// binding, not from the node. RemoteStatus is the shared-backend upload
	// state of the pause snapshot (empty on xfs); cross-node Resume needs "ready".
	// PauseStatus is only worth showing when it is not READY, e.g.
	// DELETE_FAILED for a package the node could not sweep.
	PauseSnapshotID string             `json:"pause_snapshot_id,omitempty"`
	RemoteStatus    string             `json:"remote_status,omitempty"`
	PauseStatus     string             `json:"pause_status,omitempty"`
	CpuCount        int32              `json:"cpu_count,omitempty"`
	MemoryMB        int32              `json:"memory_mb,omitempty"`
	CPUMilli        int32              `json:"cpu_milli,omitempty"`
	MemoryMiB       int32              `json:"memory_mib,omitempty"`
	DiskSizeMB      int32              `json:"disk_size_mb,omitempty"`
	Annotations     map[string]string  `json:"annotations,omitempty"`
	Labels          map[string]string  `json:"labels,omitempty"`
	NameSpace       string             `json:"namespace,omitempty"`
	CreateAt        int64              `json:"create_at,omitempty"`
	PauseAt         int64              `json:"pause_at,omitempty"`
	EndAt           int64              `json:"end_at,omitempty"`
	VolumeMounts    []*VolumeMountInfo `json:"volume_mounts,omitempty"`
	RestartStatus   *RestartStatus     `json:"restart_status,omitempty"`
	// Echo of the persisted spec; pointers distinguish "spec not read" from explicit false.
	AutoPause         *bool              `json:"auto_pause,omitempty"`
	AutoResume        *bool              `json:"auto_resume,omitempty"`
	CubeNetworkConfig *CubeNetworkConfig `json:"cube_network_config,omitempty"`
	// One of the EndAtStatus* constants; empty when the spec was not read.
	EndAtStatus string `json:"end_at_status,omitempty"`
}

// MarshalJSON scrubs egress rules on the wire; see scrubEchoNetworkConfig.
func (d SandboxBriefData) MarshalJSON() ([]byte, error) {
	type alias SandboxBriefData
	return FastestJsoniter.Marshal(&struct {
		CubeNetworkConfig *CubeNetworkConfig `json:"cube_network_config,omitempty"`
		*alias
	}{
		CubeNetworkConfig: scrubEchoNetworkConfig(d.CubeNetworkConfig),
		alias:             (*alias)(&d),
	})
}

type GetCubeSandboxReq struct {
	RequestID     string `json:"requestID,omitempty"`
	SandboxID     string `json:"sandbox_id,omitempty"`
	HostID        string `json:"host_id,omitempty"`
	InstanceType  string `json:"instance_type,omitempty"`
	ContainerPort int32  `json:"container_port,omitempty"`
}

type GetCubeSandboxRes struct {
	RequestID string         `json:"requestID,omitempty"`
	Ret       *Ret           `json:"ret,omitempty"`
	Data      []*SandboxData `json:"data,omitempty"`
}

// SandboxData is the detail view of one sandbox. CreateAt is Unix
// nanoseconds; EndAt is Unix milliseconds.
type SandboxData struct {
	SandboxID string `json:"sandbox_id,omitempty"`
	// Name is the optional caller-specified stable routing name (issue #2005).
	// Echoed from the persisted spec; empty when the sandbox has none.
	Name                   string            `json:"name,omitempty"`
	Status                 int32             `json:"status,omitempty"`
	ErrorReason            string            `json:"error_reason,omitempty"`
	HostID                 string            `json:"host_id,omitempty"`
	HostIP                 string            `json:"host_ip,omitempty"`
	SandboxIP              string            `json:"sandbox_ip,omitempty"`
	TemplateID             string            `json:"template_id,omitempty"`
	Backend                string            `json:"backend,omitempty"`
	PauseSnapshotID        string            `json:"pause_snapshot_id,omitempty"`
	RemoteStatus           string            `json:"remote_status,omitempty"`
	DiskSizeMB             int32             `json:"disk_size_mb,omitempty"`
	Annotations            map[string]string `json:"annotations,omitempty"`
	Labels                 map[string]string `json:"labels,omitempty"`
	Containers             []*ContainerInfo  `json:"containers,omitempty"`
	NameSpace              string            `json:"namespace,omitempty"`
	ExposedPortEndpoint    string            `json:"exposed_port_endpoint,omitempty"`
	ExposedPortMode        string            `json:"exposed_port_mode,omitempty"`
	RequestedContainerPort int32             `json:"requested_container_port,omitempty"`
	// ExposedPortHostPort is the node-level host port when ExposedPortMode is
	// host_port, so callers do not have to parse ExposedPortEndpoint.
	ExposedPortHostPort int32              `json:"exposed_port_host_port,omitempty"`
	CreateAt            int64              `json:"create_at,omitempty"`
	EndAt               int64              `json:"end_at,omitempty"`
	VolumeMounts        []*VolumeMountInfo `json:"volume_mounts,omitempty"`
	RestartStatus       *RestartStatus     `json:"restart_status,omitempty"`
	ConfiguredQos       *qos.Config        `json:"configured_qos,omitempty"`
	// Echo of the persisted spec; pointers distinguish "spec not read" from explicit false.
	AutoPause         *bool              `json:"auto_pause,omitempty"`
	AutoResume        *bool              `json:"auto_resume,omitempty"`
	CubeNetworkConfig *CubeNetworkConfig `json:"cube_network_config,omitempty"`
	// One of the EndAtStatus* constants; empty when the spec was not read.
	EndAtStatus string `json:"end_at_status,omitempty"`
}

// MarshalJSON scrubs egress rules on the wire; see SandboxBriefData.
func (d SandboxData) MarshalJSON() ([]byte, error) {
	type alias SandboxData
	return FastestJsoniter.Marshal(&struct {
		CubeNetworkConfig *CubeNetworkConfig `json:"cube_network_config,omitempty"`
		*alias
	}{
		CubeNetworkConfig: scrubEchoNetworkConfig(d.CubeNetworkConfig),
		alias:             (*alias)(&d),
	})
}

func scrubEchoNetworkConfig(cfg *CubeNetworkConfig) *CubeNetworkConfig {
	if cfg == nil {
		return nil
	}
	out := *cfg
	out.Rules = nil
	return &out
}

// RestartStatus is the control-plane view of node-local restarts. It is
// separate from the sandbox lifecycle state (running / paused).
type RestartStatus struct {
	RestartPolicy           string     `json:"restart_policy,omitempty"`
	RestartState            string     `json:"restart_state,omitempty"`
	RestartCount            int32      `json:"restart_count,omitempty"`
	LastExitCode            *int32     `json:"last_exit_code,omitempty"`
	LastExitReason          string     `json:"last_exit_reason,omitempty"`
	LastRestartAt           *time.Time `json:"last_restart_at,omitempty"`
	LastSuccessfulRestartAt *time.Time `json:"last_successful_restart_at,omitempty"`
	LastFailedRestartAt     *time.Time `json:"last_failed_restart_at,omitempty"`
	NextRestartAt           *time.Time `json:"next_restart_at,omitempty"`
}

// VolumeMountInfo is one container volume mount exposed in sandbox info/list APIs.
type VolumeMountInfo struct {
	Name          string `json:"name,omitempty"`
	ContainerPath string `json:"container_path,omitempty"`
	Readonly      bool   `json:"readonly,omitempty"`
}

type ContainerInfo struct {
	Name        string `json:"name,omitempty"`
	ContainerID string `json:"container_id,omitempty"`
	Status      int32  `json:"status,omitempty"`
	Image       string `json:"image,omitempty"`
	CreateAt    int64  `json:"create_at,omitempty"`
	Cpu         string `json:"cpu,omitempty"`
	Mem         string `json:"mem,omitempty"`
	CpuMilli    int32  `json:"cpu_milli,omitempty"`
	MemoryMiB   int32  `json:"memory_mib,omitempty"`
	Type        string `json:"type,omitempty"`
	PauseAt     int64  `json:"pause_at,omitempty"`
}

type CreateImageReq struct {
	RequestID         string            `json:"requestID,omitempty"`
	Image             string            `json:"image,omitempty"`
	Username          string            `json:"username,omitempty"`
	Token             string            `json:"token,omitempty"`
	StorageMedia      string            `json:"storage_media,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	WritableLayerSize string            `json:"writable_layer_size,omitempty"`
	InstanceType      string            `json:"instance_type,omitempty"`
}

type ContainerOverrides struct {
	Command         []string                  `json:"command,omitempty"`
	Args            []string                  `json:"args,omitempty"`
	WorkingDir      string                    `json:"working_dir,omitempty"`
	Envs            []*KeyValue               `json:"envs,omitempty"`
	DnsConfig       *DNSConfig                `json:"dns_config,omitempty"`
	HostAliases     []*HostAlias              `json:"host_aliases,omitempty"`
	Resources       *Resource                 `json:"resources,omitempty"`
	SecurityContext *ContainerSecurityContext `json:"security_context,omitempty"`
	Probe           *Probe                    `json:"probe,omitempty"`
	Annotations     map[string]string         `json:"annotations,omitempty"`
	VolumeMounts    []*cubeboxv1.VolumeMounts `json:"volume_mounts,omitempty"`
	RLimit          *RLimit                   `json:"r_limit,omitempty"`
}

type CreateTemplateFromImageReq struct {
	*Request
	SourceImageRef   string `json:"source_image_ref,omitempty"`
	RegistryUsername string `json:"registry_username,omitempty"`
	RegistryPassword string `json:"registry_password,omitempty"`
	TemplateID       string `json:"template_id,omitempty"`
	// Alias is a human-readable, stable name for the template. When set,
	// sandboxes can reference the template by this alias instead of the
	// auto-generated template ID, surviving rebuilds that produce a new ID.
	// Valid: ^[a-z0-9][a-z0-9-]{0,63}$ , must not start with tpl-/snap-.
	Alias              string              `json:"alias,omitempty"`
	InstanceType       string              `json:"instance_type,omitempty"`
	NetworkType        string              `json:"network_type,omitempty"`
	CubeNetworkConfig  *CubeNetworkConfig  `json:"cube_network_config,omitempty"`
	WritableLayerSize  string              `json:"writable_layer_size,omitempty"`
	ExposedPorts       []int32             `json:"exposed_ports,omitempty"`
	DistributionScope  []string            `json:"distribution_scope,omitempty"`
	Qos                *qos.Config         `json:"qos,omitempty"`
	ContainerOverrides *ContainerOverrides `json:"container_overrides,omitempty"`
	Wait               bool                `json:"wait,omitempty"`

	Lifecycle *cubeboxv1.TemplateLifecycleCommands `json:"lifecycle,omitempty"`

	// WithCubeCA controls whether CubeMaster bakes the host-side
	// CubeEgress root CA into the template's rootfs. *bool gives a
	// three-state wire encoding so the CLI can ship a "default true"
	// without ambiguating it with an explicit --with-cube-ca=false:
	//   nil   → server-side default (true, see resolveWithCubeCA)
	//   true  → bake; hard-error only on a missing host CA file.
	//           Distroless / scratch images (no trust store of their
	//           own) are seeded with a fresh bundle, not rejected.
	//   false → skip the bake entirely
	// See design/cube-egress-ca-bake.md.
	WithCubeCA *bool `json:"with_cube_ca,omitempty"`

	// WithCubeCAEnv defaults to true when CA baking is enabled. False keeps
	// the baked CA but disables automatic application runtime trust variables.
	WithCubeCAEnv *bool `json:"with_cube_ca_env,omitempty"`

	// EnableIvshmem controls whether the template build sandbox should boot
	// with ivshmem enabled so the captured snapshot already contains the
	// device topology.
	EnableIvshmem *bool `json:"enable_ivshmem,omitempty"`

	// CgroupMode selects the cgroup hierarchy for the template and every
	// sandbox created from it. Empty keeps the default unified (v2)
	// hierarchy; "legacy" lets the guest mount cgroup v1 controllers itself
	// (required by Android init).
	CgroupMode *string `json:"cgroup_mode,omitempty"`

	// Backend is the CoW store (xfs/jfs/cubestor) for this template and every
	// sandbox / pause-snap / commit snapshot created from it. Empty means xfs.
	Backend string `json:"backend,omitempty"`

	// MaxCPU and MaxMemory declare the upper vCPU and memory hotplug ceilings
	// reserved in the template VM snapshot (e.g. "8000m" / "8192Mi"). Sandboxes
	// created from this template may request specs within [boot, max].
	MaxCPU    string `json:"max_cpu,omitempty"`
	MaxMemory string `json:"max_memory,omitempty"`
}

type RedoTemplateFromImageReq struct {
	*Request
	TemplateID        string   `json:"template_id,omitempty"`
	DistributionScope []string `json:"distribution_scope,omitempty"`
	FailedOnly        bool     `json:"failed_only,omitempty"`
	Wait              bool     `json:"wait,omitempty"`
}

type RootfsArtifactInfo struct {
	ArtifactID              string `json:"artifact_id,omitempty"`
	TemplateSpecFingerprint string `json:"template_spec_fingerprint,omitempty"`
	SourceImageRef          string `json:"source_image_ref,omitempty"`
	SourceImageDigest       string `json:"source_image_digest,omitempty"`
	MasterNodeID            string `json:"master_node_id,omitempty"`
	MasterNodeIP            string `json:"master_node_ip,omitempty"`
	Ext4Path                string `json:"ext4_path,omitempty"`
	Ext4SHA256              string `json:"ext4_sha256,omitempty"`
	Ext4SizeBytes           int64  `json:"ext4_size_bytes,omitempty"`
	WritableLayerSize       string `json:"writable_layer_size,omitempty"`
	Status                  string `json:"status,omitempty"`
	LastError               string `json:"last_error,omitempty"`
}

type BuildDiagnostics struct {
	Cause             string   `json:"cause,omitempty"`
	Phase             string   `json:"phase"`
	LastCompletedStep string   `json:"lastCompletedStep,omitempty"`
	FailingStep       string   `json:"failingStep,omitempty"`
	BudgetMS          int64    `json:"budgetMs,omitempty"`
	Errors            []string `json:"errors,omitempty"`
	Stderr            []string `json:"stderr,omitempty"`
	Hint              string   `json:"hint,omitempty"`
	Availability      string   `json:"availability"`
}

type TemplateImageJobInfo struct {
	Diagnostics             *BuildDiagnostics   `json:"diagnostics,omitempty"`
	JobID                   string              `json:"job_id,omitempty"`
	TemplateID              string              `json:"template_id,omitempty"`
	RequestID               string              `json:"request_id,omitempty"`
	SandboxID               string              `json:"sandbox_id,omitempty"`
	ResourceType            string              `json:"resource_type,omitempty"`
	ResourceID              string              `json:"resource_id,omitempty"`
	AttemptNo               int32               `json:"attempt_no,omitempty"`
	RetryOfJobID            string              `json:"retry_of_job_id,omitempty"`
	Operation               string              `json:"operation,omitempty"`
	RedoMode                string              `json:"redo_mode,omitempty"`
	RedoScope               []string            `json:"redo_scope,omitempty"`
	ResumePhase             string              `json:"resume_phase,omitempty"`
	ArtifactID              string              `json:"artifact_id,omitempty"`
	TemplateSpecFingerprint string              `json:"template_spec_fingerprint,omitempty"`
	Status                  string              `json:"status,omitempty"`
	Phase                   string              `json:"phase,omitempty"`
	Progress                int32               `json:"progress,omitempty"`
	ErrorMessage            string              `json:"error_message,omitempty"`
	ExpectedNodeCount       int32               `json:"expected_node_count,omitempty"`
	ReadyNodeCount          int32               `json:"ready_node_count,omitempty"`
	FailedNodeCount         int32               `json:"failed_node_count,omitempty"`
	TemplateStatus          string              `json:"template_status,omitempty"`
	ArtifactStatus          string              `json:"artifact_status,omitempty"`
	NeedsFullRebuild        bool                `json:"-"`
	PullTotalBytes          int64               `json:"pull_total_bytes,omitempty"`
	PullDownloadedBytes     int64               `json:"pull_downloaded_bytes,omitempty"`
	PullTotalLayers         int32               `json:"pull_total_layers,omitempty"`
	PullCompletedLayers     int32               `json:"pull_completed_layers,omitempty"`
	PullSpeedBPS            int64               `json:"pull_speed_bps,omitempty"`
	BuildStep               string              `json:"build_step,omitempty"`
	BuildStepUnit           string              `json:"build_step_unit,omitempty"`
	BuildStepDone           int64               `json:"build_step_done,omitempty"`
	BuildStepTotal          int64               `json:"build_step_total,omitempty"`
	Artifact                *RootfsArtifactInfo `json:"artifact,omitempty"`
	Template                *Res                `json:"template,omitempty"`
}

type CreateTemplateFromImageRes struct {
	RequestID string                `json:"requestID,omitempty"`
	Ret       *Ret                  `json:"ret,omitempty"`
	Job       *TemplateImageJobInfo `json:"job,omitempty"`
}

type DeleteImageReq struct {
	RequestID    string `json:"requestID,omitempty"`
	Image        string `json:"image,omitempty"`
	StorageMedia string `json:"storage_media,omitempty"`
	InstanceType string `json:"instance_type,omitempty"`
}

type GetNodeReq struct {
	RequestID    string `json:"requestID,omitempty"`
	HostID       string `json:"host_id,omitempty"`
	ScoreOnly    bool   `json:"score_only,omitempty"`
	InstanceType string `json:"instance_type,omitempty"`
}

type GetNodeRes struct {
	Ret  *Ret         `json:"ret,omitempty"`
	Data []*node.Node `json:"data,omitempty"`
}

type FakeCreateSandboxRes struct {
	RequestID  string `json:"requestID,omitempty"`
	Ret        *Ret   `json:"ret,omitempty"`
	HostID     string `json:"host_id,omitempty"`
	HostIP     string `json:"host_ip,omitempty"`
	SelectCost int64  `json:"select_cost,omitempty"`
	AllCost    int64  `json:"all_cost,omitempty"`
}

type ExecRequest struct {
	RequestID    string   `json:"requestID,omitempty"`
	SandboxID    string   `json:"sandbox_id"`
	ContainerID  string   `json:"container_id"`
	Terminal     bool     `json:"terminal,omitempty"`
	Args         []string `json:"args"`
	Env          []string `json:"env,omitempty"`
	Cwd          string   `json:"cwd,omitempty"`
	InstanceType string   `json:"instance_type,omitempty"`
}

type contextKey string

const (
	StartTime contextKey = "startTime"
)

var FastestJsoniter = jsoniter.Config{
	EscapeHTML:                    false,
	UseNumber:                     true,
	MarshalFloatWith6Digits:       true,
	ObjectFieldMustBeSimpleString: true,
}.Froze()

type UpdateRequest struct {
	RequestID    string `json:"requestID"`
	SandboxID    string `json:"sandbox_id"`
	InstanceType string `json:"instance_type"`
	Action       string `json:"action"`
	// Timeout is the optional idle TTL for resume. nil or 0 keeps the stored
	// timeout; -1 (NeverTimeout) disables expiry; N>0 opens an N-second
	// window from now. Values below -1 are rejected. Immediate expiry is
	// set_timeout(0) only. See docs/guide/lifecycle.md — Timeout semantics (canonical).
	Timeout *int `json:"timeout,omitempty"`
	// Only Connect requests a minimum window; a direct Resume can replace it.
	MinimumRemaining bool `json:"minimum_remaining,omitempty"`
	// Backend is the CoW store (xfs/jfs/cubestor) forwarded to Cubelet as
	// cube.master.storage.backend. Empty means xfs.
	Backend string `json:"backend,omitempty"`
	// DistributionScope optionally constrains which compute node IDs or host IPs
	// may host the sandbox when resuming from a pause snapshot.
	DistributionScope []string `json:"distribution_scope,omitempty"`
}

// UpdateNetworkRequest is the wire shape for POST /cube/sandbox/network. The
// config is the complete desired egress policy, not a patch: an omitted or
// empty field clears whatever the sandbox currently has.
type UpdateNetworkRequest struct {
	RequestID         string             `json:"requestID"`
	SandboxID         string             `json:"sandboxID"`
	InstanceType      string             `json:"instanceType"`
	CubeNetworkConfig *CubeNetworkConfig `json:"cube_network_config"`
}

// UpdateNetworkRes is the master-side response for /cube/sandbox/network.
type UpdateNetworkRes struct {
	RequestID string `json:"requestID,omitempty"`
	SandboxID string `json:"sandboxID,omitempty"`
	Ret       *Ret   `json:"ret,omitempty"`
}

// AttachVolumeRequest is the wire shape for POST /cube/sandbox/volume/attach.
// VolumeID is an existing plugin volume. The mount is recorded into the
// sandbox's cold-start spec after the node accepts it.
type AttachVolumeRequest struct {
	RequestID     string `json:"requestID"`
	SandboxID     string `json:"sandboxID"`
	InstanceType  string `json:"instanceType"`
	VolumeID      string `json:"volumeID"`
	ContainerPath string `json:"containerPath"`
	ReadOnly      bool   `json:"readonly"`
}

// AttachVolumeRes is the master-side response for /cube/sandbox/volume/attach.
type AttachVolumeRes struct {
	RequestID string `json:"requestID,omitempty"`
	SandboxID string `json:"sandboxID,omitempty"`
	Ret       *Ret   `json:"ret,omitempty"`
}

// SetTimeoutRequest is the wire shape for POST /cube/sandbox/timeout.
// Mirrors CubeAPI's SandboxTimeoutRequest field-for-field. `timeout` is the
// new idle TTL in seconds counted from "now": the master refreshes the
// lifecycle meta's CreatedAt so the sweeper's
//
//	baseline = max(LastActiveMs, CreatedAt)
//
// rule treats the sandbox as freshly active and re-arms the
// timeout-then-kill (or pause) ladder.
type SetTimeoutRequest struct {
	RequestID    string `json:"requestID"`
	SandboxID    string `json:"sandboxID"`
	InstanceType string `json:"instanceType"`
	Timeout      int32  `json:"timeout"`
	// MinimumRemaining is the internal Connect contract, not set_timeout.
	MinimumRemaining bool `json:"minimum_remaining,omitempty"`
}

// SetTimeoutRes is the master-side response for /cube/sandbox/timeout.
// EndAt is unix milliseconds and lets CubeAPI / SDK return a deterministic
type SetTimeoutRes struct {
	RequestID string `json:"requestID,omitempty"`
	SandboxID string `json:"sandboxID,omitempty"`
	EndAt     int64  `json:"end_at,omitempty"`
	Ret       *Ret   `json:"ret,omitempty"`
}

// RefreshSandboxRequest extends the sandbox idle window by `duration`
// seconds. Semantically `refresh(d)` is identical to `set_timeout(d)` in
// this implementation: both rebase CreatedAt to "now" and set the new
// TimeoutSeconds. Mirrors e2b's refresh-then-set-timeout convergence.
type RefreshSandboxRequest struct {
	RequestID    string `json:"requestID"`
	SandboxID    string `json:"sandboxID"`
	InstanceType string `json:"instanceType"`
	Duration     int32  `json:"duration"`
}

// RefreshSandboxRes mirrors SetTimeoutRes.
type RefreshSandboxRes struct {
	RequestID string `json:"requestID,omitempty"`
	SandboxID string `json:"sandboxID,omitempty"`
	EndAt     int64  `json:"end_at,omitempty"`
	Ret       *Ret   `json:"ret,omitempty"`
}

type ListInventoryReq struct {
	RequestID    string        `json:"requestID,omitempty"`
	Filters      []*FilterItem `json:"filters,omitempty"`
	InstanceType string        `json:"instance_type,omitempty"`
}

type FilterItem struct {
	Name   string   `json:"name,omitempty"`
	Values []string `json:"values,omitempty"`
}

type ListInventoryRes struct {
	RequestID string                   `json:"requestID,omitempty"`
	Ret       *Ret                     `json:"ret,omitempty"`
	Data      []*InstanceTypeQuotaItem `json:"data,omitempty"`
}

type InstanceTypeQuotaItem struct {
	Zone    string `json:"zone,omitempty"`
	CPUType string `json:"cpu_type,omitempty"`
	CPU     int64  `json:"cpu,omitempty"`
	Memory  int64  `json:"memory,omitempty"`
}

// PluginVolumeSource mirrors cubelet.services.volumeplugin.v1.PluginVolumeSource.
// It selects an external VolumePlugin on the Cubelet node by driver name.
type PluginVolumeSource struct {
	// Driver is the registered plugin name, e.g. "nfs", "cos", "host-mount".
	// Must match a VolumePlugin registered in Cubelet's volume.Manager.
	Driver string `json:"driver"`
	// Options are driver-specific key-value pairs forwarded verbatim to the
	// Node Hook plugin.  At minimum contains "volume_id".
	Options map[string]string `json:"options,omitempty"`
}
