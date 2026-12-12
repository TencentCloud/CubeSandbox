// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
)

var (
	s3DeprecatedWarnOnce sync.Once
	s3DeprecatedLogf     = log.Printf
)

type TemplateBuildJob struct {
	JobID        string `json:"jobID"`
	TemplateID   string `json:"templateID"`
	Status       string `json:"status"`
	Phase        string `json:"phase"`
	Progress     int    `json:"progress"`
	ErrorMessage string `json:"errorMessage"`
}

type TemplateInfo struct {
	TemplateID          string `json:"templateID"`
	Name                string `json:"name,omitempty"`
	InstanceType        string `json:"instanceType,omitempty"`
	Version             string `json:"version,omitempty"`
	Status              string `json:"status,omitempty"`
	LastError           string `json:"lastError,omitempty"`
	CreatedAt           string `json:"createdAt,omitempty"`
	ImageInfo           string `json:"imageInfo,omitempty"`
	JobID               string `json:"jobID,omitempty"`
	NetworkType         string `json:"networkType,omitempty"`
	AllowInternetAccess *bool  `json:"allowInternetAccess,omitempty"`
}

// UnmarshalJSON populates Name from aliases[0] when the server omits the
// top-level name field (CubeSandbox returns only the aliases array). The
// aliases array is parsed into a local helper and not exposed as a field.
func (t *TemplateInfo) UnmarshalJSON(data []byte) error {
	type alias TemplateInfo
	var tmp struct {
		alias
		Aliases []string `json:"aliases"`
	}
	if err := json.Unmarshal(data, &tmp); err != nil {
		return err
	}
	// CubeSandbox returns only the aliases array (no top-level name); derive
	// Name from aliases[0] for E2B API compatibility.
	if len(tmp.Aliases) > 0 {
		tmp.Name = tmp.Aliases[0]
	}
	*t = TemplateInfo(tmp.alias)
	return nil
}

type TemplateBuildStatus struct {
	BuildID    string `json:"buildID"`
	TemplateID string `json:"templateID"`
	Status     string `json:"status"`
	Progress   int    `json:"progress"`
	Message    string `json:"message"`
}

// TemplateHost is one extra /etc/hosts entry written when a sandbox starts.
type TemplateHost struct {
	IP        string   `json:"ip"`
	Hostnames []string `json:"hostnames"`
}

type BuildTemplateOptions struct {
	Image             string
	Name              string
	InstanceType      string
	WritableLayerSize string
	ExposedPorts      []uint16
	ProbePort         *uint16
	ProbePath         string
	CPU               *uint32
	Memory            *uint32
	// MaxCPU is the maximum hotplug vCPU ceiling in millicores (NOT vCPU count
	// — e.g. 8000 = 8 vCPUs; positive multiple of 1000, x86_64 only).
	MaxCPU *uint32
	// MaxMemory is the maximum hotplug memory ceiling in MiB (128 MiB delta alignment, x86_64 only).
	MaxMemory           *uint32
	Env                 map[string]string
	AllowInternetAccess *bool
	NetworkType         string
	Nodes               []string
	RegistryUsername    string
	RegistryPassword    string
	Command             []string
	Args                []string
	DNS                 []string
	// Hosts are extra /etc/hosts entries for sandboxes created from this
	// template. Cubelet writes them at start; they are not stored in the image.
	Hosts    []TemplateHost
	AllowOut []string
	DenyOut  []string
	// Backend selects the CoW backend ("xfs" | "jfs" | "s3"; "s3" is deprecated and scheduled for removal in v1.0.0, use "jfs").
	Backend string
	// User is the container user for the template build and later sandboxes:
	// uid, uid:gid, username, or username:gid. The group must be numeric.
	User string
	// Extra is merged into the request payload after the named fields above,
	// so duplicate keys override those fields to match Python kwargs behavior.
	Extra map[string]any
}

func (c *Client) ListTemplates(ctx context.Context) ([]TemplateInfo, error) {
	var templates []TemplateInfo
	if err := c.doJSON(ctx, http.MethodGet, "/templates", nil, &templates, http.StatusOK); err != nil {
		return nil, err
	}
	return templates, nil
}

func (c *Client) GetTemplate(ctx context.Context, templateID string) (*TemplateInfo, error) {
	if strings.TrimSpace(templateID) == "" {
		return nil, fmt.Errorf("templateID is required")
	}
	var templateInfo TemplateInfo
	path := "/templates/" + url.PathEscape(templateID)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &templateInfo, http.StatusOK); err != nil {
		return nil, err
	}
	return &templateInfo, nil
}

func (c *Client) BuildTemplate(ctx context.Context, opts BuildTemplateOptions) (*TemplateBuildJob, error) {
	payload, err := buildTemplatePayload(opts)
	if err != nil {
		return nil, err
	}
	var job TemplateBuildJob
	if err := c.doJSON(ctx, http.MethodPost, "/templates", payload, &job, http.StatusAccepted); err != nil {
		return nil, err
	}
	return &job, nil
}

func (c *Client) RebuildTemplate(ctx context.Context, templateID string, extra map[string]any) (*TemplateBuildJob, error) {
	if strings.TrimSpace(templateID) == "" {
		return nil, fmt.Errorf("templateID is required")
	}
	if extra == nil {
		extra = map[string]any{}
	}
	var job TemplateBuildJob
	path := "/templates/" + url.PathEscape(templateID)
	if err := c.doJSON(ctx, http.MethodPost, path, extra, &job, http.StatusAccepted); err != nil {
		return nil, err
	}
	return &job, nil
}

func (c *Client) DeleteTemplate(ctx context.Context, templateID string) error {
	if strings.TrimSpace(templateID) == "" {
		return fmt.Errorf("templateID is required")
	}
	path := "/templates/" + url.PathEscape(templateID)
	return c.doJSON(ctx, http.MethodDelete, path, nil, nil, http.StatusNoContent)
}

// SetTemplateAlias sets, reassigns, or clears the alias of an existing template
// via PUT /templates/:id/alias. An empty alias clears it. The returned
// TemplateInfo reflects the post-update state. templateID may be a canonical ID
// or the template's current alias.
func (c *Client) SetTemplateAlias(ctx context.Context, templateID, alias string) (*TemplateInfo, error) {
	if strings.TrimSpace(templateID) == "" {
		return nil, fmt.Errorf("templateID is required")
	}
	payload := map[string]any{"alias": alias}
	var templateInfo TemplateInfo
	path := "/templates/" + url.PathEscape(templateID) + "/alias"
	if err := c.doJSON(ctx, http.MethodPut, path, payload, &templateInfo, http.StatusOK); err != nil {
		return nil, err
	}
	return &templateInfo, nil
}

func (c *Client) GetTemplateBuildStatus(ctx context.Context, templateID, buildID string) (*TemplateBuildStatus, error) {
	if strings.TrimSpace(templateID) == "" || strings.TrimSpace(buildID) == "" {
		return nil, fmt.Errorf("templateID and buildID are required")
	}
	var status TemplateBuildStatus
	path := "/templates/" + url.PathEscape(templateID) + "/builds/" + url.PathEscape(buildID) + "/status"
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &status, http.StatusOK); err != nil {
		return nil, err
	}
	return &status, nil
}

func buildTemplatePayload(opts BuildTemplateOptions) (map[string]any, error) {
	image := strings.TrimSpace(opts.Image)
	if image == "" {
		return nil, fmt.Errorf("image is required")
	}

	payload := map[string]any{
		"image": image,
	}
	if name := strings.TrimSpace(opts.Name); name != "" {
		payload["name"] = name
	}
	if instanceType := strings.TrimSpace(opts.InstanceType); instanceType != "" {
		payload["instanceType"] = instanceType
	}
	if writableLayerSize := strings.TrimSpace(opts.WritableLayerSize); writableLayerSize != "" {
		payload["writableLayerSize"] = writableLayerSize
	}
	if len(opts.ExposedPorts) > 0 {
		payload["exposedPorts"] = append([]uint16(nil), opts.ExposedPorts...)
	}
	if opts.ProbePort != nil {
		payload["probePort"] = *opts.ProbePort
	}
	if probePath := strings.TrimSpace(opts.ProbePath); probePath != "" {
		payload["probePath"] = probePath
	}
	if opts.CPU != nil {
		payload["cpu"] = *opts.CPU
	}
	if opts.Memory != nil {
		payload["memory"] = *opts.Memory
	}
	if opts.MaxCPU != nil {
		payload["maxCpu"] = *opts.MaxCPU
	}
	if opts.MaxMemory != nil {
		payload["maxMemory"] = *opts.MaxMemory
	}
	if env := templateEnvList(opts.Env); len(env) > 0 {
		payload["env"] = env
	}
	if opts.AllowInternetAccess != nil {
		payload["allowInternetAccess"] = *opts.AllowInternetAccess
	}
	if networkType := strings.TrimSpace(opts.NetworkType); networkType != "" {
		payload["networkType"] = networkType
	}
	if len(opts.Nodes) > 0 {
		payload["nodes"] = append([]string(nil), opts.Nodes...)
	}
	if registryUsername := strings.TrimSpace(opts.RegistryUsername); registryUsername != "" {
		payload["registryUsername"] = registryUsername
	}
	if registryPassword := strings.TrimSpace(opts.RegistryPassword); registryPassword != "" {
		payload["registryPassword"] = registryPassword
	}
	if len(opts.Command) > 0 {
		payload["command"] = append([]string(nil), opts.Command...)
	}
	if len(opts.Args) > 0 {
		payload["args"] = append([]string(nil), opts.Args...)
	}
	if len(opts.DNS) > 0 {
		payload["dns"] = append([]string(nil), opts.DNS...)
	}
	if len(opts.Hosts) > 0 {
		payload["hosts"] = append([]TemplateHost(nil), opts.Hosts...)
	}
	if len(opts.AllowOut) > 0 {
		payload["allowOut"] = append([]string(nil), opts.AllowOut...)
	}
	if len(opts.DenyOut) > 0 {
		payload["denyOut"] = append([]string(nil), opts.DenyOut...)
	}
	if backend := strings.TrimSpace(opts.Backend); backend != "" {
		if strings.EqualFold(backend, "s3") {
			s3DeprecatedWarnOnce.Do(func() {
				s3DeprecatedLogf(
					"cubesandbox: WARNING: backend=%q (CubeS3lvol) is deprecated as of v0.9.0 and scheduled for removal in v1.0.0; migrate to backend=%q",
					backend,
					"jfs",
				)
			})
		}
		payload["backend"] = backend
	}
	if user := strings.TrimSpace(opts.User); user != "" {
		payload["user"] = user
	}
	for key, value := range opts.Extra {
		payload[key] = value
	}
	return payload, nil
}

func templateEnvList(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, key+"="+env[key])
	}
	return out
}
