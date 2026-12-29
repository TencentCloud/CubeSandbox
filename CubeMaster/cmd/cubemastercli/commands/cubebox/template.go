// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
	jsoniter "github.com/json-iterator/go"
	commands "github.com/tencentcloud/CubeSandbox/CubeMaster/cmd/cubemastercli/commands"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/utils"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/qos"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/kernelcmdline"
	api "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"github.com/urfave/cli"
)

type templateReplicaStatus struct {
	NodeID       string `json:"node_id"`
	NodeIP       string `json:"node_ip"`
	InstanceType string `json:"instance_type,omitempty"`
	Spec         string `json:"spec,omitempty"`
	SnapshotPath string `json:"snapshot_path,omitempty"`
	Status       string `json:"status"`
	Phase        string `json:"phase,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

type templateResponse struct {
	Training                   *sourceTrainingResult       `json:"training,omitempty"`
	RequestID                  string                      `json:"requestID,omitempty"`
	Ret                        *types.Ret                  `json:"ret,omitempty"`
	TemplateID                 string                      `json:"template_id,omitempty"`
	InstanceType               string                      `json:"instance_type,omitempty"`
	Version                    string                      `json:"version,omitempty"`
	Status                     string                      `json:"status,omitempty"`
	LastError                  string                      `json:"last_error,omitempty"`
	DisplayName                string                      `json:"display_name,omitempty"`
	StorageBackend             string                      `json:"storage_backend,omitempty"`
	Backend                    string                      `json:"backend,omitempty"`
	CreatedAt                  string                      `json:"created_at,omitempty"`
	ImageInfo                  string                      `json:"image_info,omitempty"`
	JobID                      string                      `json:"job_id,omitempty"`
	Replicas                   []templateReplicaStatus     `json:"replicas,omitempty"`
	CreateRequest              *types.CreateCubeSandboxReq `json:"create_request,omitempty"`
	ConfiguredQos              *qos.Config                 `json:"configured_qos,omitempty"`
	CubeEgressCABaked          bool                        `json:"cube_egress_ca_baked,omitempty"`
	CubeEgressCAFingerprint    string                      `json:"cube_egress_ca_fingerprint,omitempty"`
	CubeEgressCATargetsWritten int                         `json:"cube_egress_ca_targets_written,omitempty"`
}

type templateListResponse struct {
	Ret   *types.Ret        `json:"ret,omitempty"`
	Data  []templateSummary `json:"data,omitempty"`
	Total int               `json:"total,omitempty"`
}

type templateSummary struct {
	TemplateID     string `json:"template_id,omitempty"`
	InstanceType   string `json:"instance_type,omitempty"`
	Version        string `json:"version,omitempty"`
	Status         string `json:"status,omitempty"`
	LastError      string `json:"last_error,omitempty"`
	DisplayName    string `json:"display_name,omitempty"`
	StorageBackend string `json:"storage_backend,omitempty"`
	Backend        string `json:"backend,omitempty"`
	OriginNodeID   string `json:"origin_node_id,omitempty"`
	OriginNodeIP   string `json:"origin_node_ip,omitempty"`
	CreatedAt      string `json:"created_at,omitempty"`
	ImageInfo      string `json:"image_info,omitempty"`
	JobID          string `json:"job_id,omitempty"`
}

type templateImageJobResponse struct {
	Training  *sourceTrainingResult       `json:"training,omitempty"`
	RequestID string                      `json:"requestID,omitempty"`
	Ret       *types.Ret                  `json:"ret,omitempty"`
	Job       *types.TemplateImageJobInfo `json:"job,omitempty"`
}

type templateCommitRequest struct {
	RequestID     string                      `json:"requestID,omitempty"`
	SandboxID     string                      `json:"sandbox_id,omitempty"`
	CreateRequest *types.CreateCubeSandboxReq `json:"create_request,omitempty"`
}

type templateCommitResponse struct {
	RequestID  string     `json:"requestID,omitempty"`
	Ret        *types.Ret `json:"ret,omitempty"`
	TemplateID string     `json:"template_id,omitempty"`
	BuildID    string     `json:"build_id,omitempty"`
}

type templateBuildStatusResponse struct {
	Diagnostics *types.BuildDiagnostics `json:"diagnostics,omitempty"`

	RequestID    string     `json:"requestID,omitempty"`
	Ret          *types.Ret `json:"ret,omitempty"`
	BuildID      string     `json:"build_id,omitempty"`
	TemplateID   string     `json:"template_id,omitempty"`
	AttemptNo    int32      `json:"attempt_no,omitempty"`
	RetryOfJobID string     `json:"retry_of_job_id,omitempty"`
	Status       string     `json:"status,omitempty"`
	Progress     int        `json:"progress,omitempty"`
	Message      string     `json:"message,omitempty"`
}

type sandboxPreviewResponse struct {
	RequestID      string                      `json:"requestID,omitempty"`
	Ret            *types.Ret                  `json:"ret,omitempty"`
	APIRequest     *types.CreateCubeSandboxReq `json:"api_request,omitempty"`
	MergedRequest  *types.CreateCubeSandboxReq `json:"merged_request,omitempty"`
	CubeletRequest *api.RunCubeSandboxRequest  `json:"cubelet_request,omitempty"`
}

type templateDeleteRequest struct {
	RequestID    string `json:"RequestID,omitempty"`
	TemplateID   string `json:"template_id,omitempty"`
	InstanceType string `json:"instance_type,omitempty"`
	Sync         bool   `json:"sync,omitempty"`
	Force        bool   `json:"force,omitempty"`
}

type templateMigrateRequest struct {
	RequestID  string `json:"requestID,omitempty"`
	TemplateID string `json:"template_id,omitempty"`
}

func mergeCubeNetworkConfigFlags(c *cli.Context, existing *types.CubeNetworkConfig) *types.CubeNetworkConfig {
	hasAllowInternetAccess := c.IsSet("allow-internet-access")
	allowOut := dedupeCIDRs(c.StringSlice("allow-out-cidr"))
	denyOut := dedupeCIDRs(c.StringSlice("deny-out-cidr"))
	return mergeCubeNetworkConfigValues(existing, hasAllowInternetAccess, c.Bool("allow-internet-access"), allowOut, denyOut)
}

func mergeCubeNetworkConfigValues(existing *types.CubeNetworkConfig, hasAllowInternetAccess bool, allowInternetAccess bool, allowOut []string, denyOut []string) *types.CubeNetworkConfig {
	if !hasAllowInternetAccess && len(allowOut) == 0 && len(denyOut) == 0 {
		return existing
	}

	out := cloneCubeNetworkConfig(existing)
	if out == nil {
		out = &types.CubeNetworkConfig{}
	}
	if hasAllowInternetAccess {
		out.AllowInternetAccess = &allowInternetAccess
	}
	if len(allowOut) > 0 {
		out.AllowOut = appendUniqueCIDRs(out.AllowOut, allowOut)
	}
	if len(denyOut) > 0 {
		out.DenyOut = appendUniqueCIDRs(out.DenyOut, denyOut)
	}
	return out
}

type createFromImageExtraNetworkFlags struct {
	hasAllowInternetAccess bool
	allowInternetAccess    bool
	allowOut               []string
	denyOut                []string
}

func mergeCreateFromImageCubeNetworkConfigFlags(c *cli.Context, existing *types.CubeNetworkConfig) (*types.CubeNetworkConfig, error) {
	extra, err := parseCreateFromImageExtraNetworkFlags(c)
	if err != nil {
		return nil, err
	}
	hasAllowInternetAccess := c.IsSet("allow-internet-access") || extra.hasAllowInternetAccess
	allowInternetAccess := c.Bool("allow-internet-access")
	if extra.hasAllowInternetAccess {
		allowInternetAccess = extra.allowInternetAccess
	}
	allowOut := appendUniqueCIDRs(dedupeCIDRs(c.StringSlice("allow-out-cidr")), extra.allowOut)
	denyOut := appendUniqueCIDRs(dedupeCIDRs(c.StringSlice("deny-out-cidr")), extra.denyOut)
	return mergeCubeNetworkConfigValues(existing, hasAllowInternetAccess, allowInternetAccess, allowOut, denyOut), nil
}

func applyCreateFromImageRuntimeCAFlags(c *cli.Context, req *types.CreateTemplateFromImageReq) {
	// The CLI always sends explicit values.
	withCubeCA := c.BoolT("with-cube-ca")
	req.WithCubeCA = &withCubeCA
	withCubeCAEnv := c.BoolT("with-cube-ca-env")
	req.WithCubeCAEnv = &withCubeCAEnv
}

func applyCreateFromImageIvshmemFlag(c *cli.Context, req *types.CreateTemplateFromImageReq) {
	if !c.IsSet("enable-ivshmem") {
		return
	}
	enableIvshmem := c.Bool("enable-ivshmem")
	req.EnableIvshmem = &enableIvshmem
}

func applyCreateFromImageCgroupModeFlag(c *cli.Context, req *types.CreateTemplateFromImageReq) {
	if !c.IsSet("cgroup-mode") {
		return
	}
	mode := c.String("cgroup-mode")
	req.CgroupMode = &mode
}

func applyCreateFromImageMaxResourceFlags(c *cli.Context, req *types.CreateTemplateFromImageReq) {
	if c.IsSet("max-cpu") {
		req.MaxCPU = fmt.Sprintf("%dm", c.Int("max-cpu"))
	}
	if c.IsSet("max-memory") {
		req.MaxMemory = fmt.Sprintf("%dMi", c.Int("max-memory"))
	}
}

func parseCreateFromImageExtraNetworkFlags(c *cli.Context) (*createFromImageExtraNetworkFlags, error) {
	extraArgs := make([]string, 0, c.NArg())
	for i := 0; i < c.NArg(); i++ {
		extraArgs = append(extraArgs, c.Args().Get(i))
	}
	if len(extraArgs) == 0 {
		return &createFromImageExtraNetworkFlags{}, nil
	}
	extra := &createFromImageExtraNetworkFlags{}
	idx := 0

	if c.IsSet("allow-internet-access") {
		if value, ok := parseBoolToken(extraArgs[idx]); ok {
			extra.hasAllowInternetAccess = true
			extra.allowInternetAccess = value
			idx++
		}
	}

	for idx < len(extraArgs) {
		arg := extraArgs[idx]
		switch {
		case arg == "--allow-out-cidr":
			idx++
			if idx >= len(extraArgs) {
				return nil, errors.New("--allow-out-cidr requires a value")
			}
			extra.allowOut = append(extra.allowOut, extraArgs[idx])
			idx++
		case strings.HasPrefix(arg, "--allow-out-cidr="):
			extra.allowOut = append(extra.allowOut, strings.TrimPrefix(arg, "--allow-out-cidr="))
			idx++
		case arg == "--deny-out-cidr":
			idx++
			if idx >= len(extraArgs) {
				return nil, errors.New("--deny-out-cidr requires a value")
			}
			extra.denyOut = append(extra.denyOut, extraArgs[idx])
			idx++
		case strings.HasPrefix(arg, "--deny-out-cidr="):
			extra.denyOut = append(extra.denyOut, strings.TrimPrefix(arg, "--deny-out-cidr="))
			idx++
		case arg == "--allow-internet-access":
			idx++
			if idx >= len(extraArgs) {
				return nil, errors.New("--allow-internet-access requires true or false when passed as a trailing argument")
			}
			value, ok := parseBoolToken(extraArgs[idx])
			if !ok {
				return nil, fmt.Errorf("invalid --allow-internet-access value %q: want true or false", extraArgs[idx])
			}
			extra.hasAllowInternetAccess = true
			extra.allowInternetAccess = value
			idx++
		case strings.HasPrefix(arg, "--allow-internet-access="):
			value, ok := parseBoolToken(strings.TrimPrefix(arg, "--allow-internet-access="))
			if !ok {
				return nil, fmt.Errorf("invalid --allow-internet-access value %q: want true or false", strings.TrimPrefix(arg, "--allow-internet-access="))
			}
			extra.hasAllowInternetAccess = true
			extra.allowInternetAccess = value
			idx++
		default:
			return nil, fmt.Errorf("unexpected positional or trailing argument %q; use --allow-internet-access=false or place bool values at the end only when explicitly supported", arg)
		}
	}

	extra.allowOut = dedupeCIDRs(extra.allowOut)
	extra.denyOut = dedupeCIDRs(extra.denyOut)
	return extra, nil
}

func parseBoolToken(value string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

func cloneCubeNetworkConfig(in *types.CubeNetworkConfig) *types.CubeNetworkConfig {
	return in.DeepCopy()
}

func dedupeCIDRs(values []string) []string {
	return appendUniqueCIDRs(nil, values)
}

func appendUniqueCIDRs(base []string, extra []string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	out := append([]string(nil), base...)
	for _, cidr := range base {
		seen[cidr] = struct{}{}
	}
	for _, cidr := range extra {
		if cidr == "" {
			continue
		}
		if _, ok := seen[cidr]; ok {
			continue
		}
		seen[cidr] = struct{}{}
		out = append(out, cidr)
	}
	return out
}

func formatCubeNetworkConfig(cfg *types.CubeNetworkConfig) string {
	if cfg == nil {
		return "allow_internet_access=default(true) allow_out=[] deny_out=[] rules=0"
	}
	allow := "default(true)"
	if cfg.AllowInternetAccess != nil {
		allow = fmt.Sprintf("%t", *cfg.AllowInternetAccess)
	}
	return fmt.Sprintf("allow_internet_access=%s allow_out=%v deny_out=%v rules=%d", allow, cfg.AllowOut, cfg.DenyOut, len(cfg.Rules))
}

func formatProtoCubeNetworkConfig(cfg *api.CubeNetworkConfig) string {
	if cfg == nil {
		return "allow_internet_access=default(true) allow_out=[] deny_out=[] rules=0"
	}
	allow := "default(true)"
	if cfg.AllowInternetAccess != nil {
		allow = fmt.Sprintf("%t", cfg.GetAllowInternetAccess())
	}
	return fmt.Sprintf("allow_internet_access=%s allow_out=%v deny_out=%v rules=%d", allow, cfg.GetAllowOut(), cfg.GetDenyOut(), len(cfg.GetRules()))
}

var TemplateCommand = cli.Command{
	Name:    "template",
	Aliases: []string{"tpl"},
	Usage:   "manage cubebox templates",
	Subcommands: cli.Commands{
		TemplateCreateCommand,
		TemplateCommitCommand,
		TemplateCreateFromImageCommand,
		TemplateMergeCommand,
		TemplateRedoCommand,
		TemplateDeleteCommand,
		TemplateSetAliasCommand,
		TemplateConvertCommand,
		TemplateStatusCommand,
		TemplateLogsCommand,
		TemplateWatchCommand,
		TemplateBuildStatusCommand,
		TemplateBuildWatchCommand,
		TemplateListCommand,
		TemplateInfoCommand,
		TemplateRenderCommand,
	},
}

var TemplateCreateCommand = cli.Command{
	Name:  "create",
	Usage: "create template snapshots on healthy nodes",
	Flags: []cli.Flag{
		cli.BoolFlag{Name: "train", Usage: "wait for creation, then train the source (default: disabled)"},
		cli.DurationFlag{Name: "interval", Value: defaultWatchInterval, Usage: "poll interval while waiting for source readiness"},
		cli.StringFlag{
			Name:  "file, f",
			Usage: "template create request json file",
		},
		cli.StringFlag{
			Name:  "version",
			Value: "v2",
			Usage: "template version annotation",
		},
		cli.StringFlag{
			Name:  "snapshot-dir",
			Usage: "override snapshot dir passed to cubemaster",
		},
		cli.StringFlag{
			Name:  "instance-type",
			Usage: "override instance type in request body",
		},
		cli.StringSliceFlag{
			Name:  "node",
			Usage: "create template only on the specified node id or host ip; repeat to specify multiple nodes",
		},
		cli.BoolFlag{
			Name:  "allow-internet-access",
			Usage: "set allowInternetAccess on the network config for the template request",
		},
		cli.StringSliceFlag{
			Name:  "allow-out-cidr",
			Usage: "append an allowed egress CIDR to cube_network_config; repeat the flag to specify multiple CIDRs",
		},
		cli.StringSliceFlag{
			Name:  "deny-out-cidr",
			Usage: "append a denied egress CIDR to cube_network_config; repeat the flag to specify multiple CIDRs",
		},
		cli.BoolFlag{
			Name:  "json",
			Usage: "print raw json response",
		},
	},
	Action: func(c *cli.Context) error {
		filePath := c.String("file")
		if filePath == "" && c.NArg() > 0 {
			filePath = c.Args().First()
		}
		if filePath == "" {
			return errors.New("file is required")
		}

		reqBytes, err := getParams(filePath)
		if err != nil {
			return err
		}
		req := &types.CreateCubeSandboxReq{}
		if err = jsoniter.Unmarshal(reqBytes, req); err != nil {
			return err
		}
		if req.Request == nil {
			req.Request = &types.Request{}
		}
		req.RequestID = uuid.New().String()
		if req.Annotations == nil {
			req.Annotations = map[string]string{}
		}
		req.Annotations[constants.CubeAnnotationsAppSnapshotCreate] = "true"
		version := c.String("version")
		if version != "" {
			req.Annotations[constants.CubeAnnotationAppSnapshotVersion] = version
			req.Annotations[constants.CubeAnnotationAppSnapshotTemplateVersion] = version
		}
		if snapshotDir := c.String("snapshot-dir"); snapshotDir != "" {
			req.SnapshotDir = snapshotDir
		}
		if instanceType := c.String("instance-type"); instanceType != "" {
			req.InstanceType = instanceType
		}
		if scope := c.StringSlice("node"); len(scope) > 0 {
			req.DistributionScope = scope
		}
		req.CubeNetworkConfig = mergeCubeNetworkConfigFlags(c, req.CubeNetworkConfig)

		serverList = getServerAddrs(c)
		if len(serverList) == 0 {
			log.Printf("no server addr\n")
			return errors.New("no server addr")
		}
		port = c.GlobalString("port")
		host := serverList[rand.Int()%len(serverList)]
		url := fmt.Sprintf("http://%s/cube/template", net.JoinHostPort(host, port))
		body, err := jsoniter.Marshal(req)
		if err != nil {
			return err
		}
		rsp := &templateResponse{}
		if err = doHttpReq(c, url, http.MethodPost, req.RequestID, bytes.NewBuffer(body), rsp); err != nil {
			log.Printf("template create request err. %s. RequestId: %s\n", err.Error(), req.RequestID)
			return err
		}
		if rsp.Ret == nil {
			return errors.New("empty response")
		}
		if rsp.Ret.RetCode != 200 {
			log.Printf("template create failed. %s. RequestId: %s\n", rsp.Ret.RetMsg, req.RequestID)
			return errors.New(rsp.Ret.RetMsg)
		}
		if c.Bool("train") {
			rsp.Training, err = trainTemplateSource(c, rsp)
		}
		if c.Bool("json") {
			commands.PrintAsJSON(rsp)
		} else {
			printTemplateSummary(rsp)
			printSourceTraining(rsp.Training)
		}
		return err
	},
}

// resolveTemplateID returns the template ID from the --template-id flag,
// falling back to the first positional argument to match docker/kubectl
// conventions (e.g. `cubemastercli tpl info <template-id>`).
func resolveTemplateID(c *cli.Context) string {
	if id := c.String("template-id"); id != "" {
		return id
	}
	if c.NArg() > 0 {
		return c.Args().First()
	}
	return ""
}

var TemplateInfoCommand = cli.Command{
	Name:      "info",
	Usage:     "show template metadata and node replicas",
	ArgsUsage: "<template-id>",
	Flags: []cli.Flag{
		cli.StringFlag{
			Name:  "template-id",
			Usage: "template id to query",
		},
		cli.BoolFlag{
			Name:  "include-request",
			Usage: "include the stored create request in the response",
		},
		cli.BoolFlag{
			Name:  "json",
			Usage: "print raw json response",
		},
	},
	Action: func(c *cli.Context) error {
		templateID := resolveTemplateID(c)
		if templateID == "" {
			return errors.New("template-id is required")
		}

		serverList = getServerAddrs(c)
		if len(serverList) == 0 {
			log.Printf("no server addr\n")
			return errors.New("no server addr")
		}
		port = c.GlobalString("port")
		requestID := uuid.New().String()
		host := serverList[rand.Int()%len(serverList)]
		url := fmt.Sprintf("http://%s/cube/template?template_id=%s", net.JoinHostPort(host, port), templateID)
		if c.Bool("include-request") {
			url += "&include_request=true"
		}

		rsp := &templateResponse{}
		if err := doHttpReq(c, url, http.MethodGet, requestID, nil, rsp); err != nil {
			log.Printf("template info request err. %s. RequestId: %s\n", err.Error(), requestID)
			return err
		}
		if rsp.Ret == nil {
			return errors.New("empty response")
		}
		if rsp.Ret.RetCode != 200 {
			log.Printf("template info failed. %s. RequestId: %s\n", rsp.Ret.RetMsg, requestID)
			return errors.New(rsp.Ret.RetMsg)
		}
		if c.Bool("json") {
			commands.PrintAsJSON(rsp)
			return nil
		}
		printTemplateSummary(rsp)
		return nil
	},
}

var TemplateRenderCommand = cli.Command{
	Name:  "render",
	Usage: "preview the effective sandbox request for a template",
	Flags: []cli.Flag{
		cli.StringFlag{
			Name:  "file, f",
			Usage: "sandbox create request json file used as preview input",
		},
		cli.StringFlag{
			Name:  "template-id",
			Usage: "template id to preview; overrides the request file annotation",
		},
		cli.BoolFlag{
			Name:  "json",
			Usage: "print raw json response",
		},
	},
	Action: func(c *cli.Context) error {
		req := &types.CreateCubeSandboxReq{}
		filePath := c.String("file")
		if filePath == "" && c.NArg() > 0 {
			filePath = c.Args().First()
		}
		if filePath != "" {
			reqBytes, err := getParams(filePath)
			if err != nil {
				return err
			}
			if err = jsoniter.Unmarshal(reqBytes, req); err != nil {
				return err
			}
		}
		if req.Request == nil {
			req.Request = &types.Request{}
		}
		req.RequestID = uuid.New().String()
		if req.Annotations == nil {
			req.Annotations = map[string]string{}
		}
		if templateID := c.String("template-id"); templateID != "" {
			req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] = templateID
		}
		if req.Annotations[constants.CubeAnnotationAppSnapshotTemplateID] == "" {
			return errors.New("template-id is required, either in request file or flag")
		}
		if constants.GetAppSnapshotVersion(req.Annotations) == "" {
			constants.SetAppSnapshotVersion(req.Annotations, "v2")
		}

		serverList = getServerAddrs(c)
		if len(serverList) == 0 {
			log.Printf("no server addr\n")
			return errors.New("no server addr")
		}
		port = c.GlobalString("port")
		host := serverList[rand.Int()%len(serverList)]
		url := fmt.Sprintf("http://%s/cube/sandbox/preview", net.JoinHostPort(host, port))

		body, err := jsoniter.Marshal(req)
		if err != nil {
			return err
		}
		rsp := &sandboxPreviewResponse{}
		if err = doHttpReq(c, url, http.MethodPost, req.RequestID, bytes.NewBuffer(body), rsp); err != nil {
			log.Printf("template render request err. %s. RequestId: %s\n", err.Error(), req.RequestID)
			return err
		}
		if rsp.Ret == nil {
			return errors.New("empty response")
		}
		if rsp.Ret.RetCode != 200 {
			log.Printf("template render failed. %s. RequestId: %s\n", rsp.Ret.RetMsg, req.RequestID)
			return errors.New(rsp.Ret.RetMsg)
		}
		if c.Bool("json") {
			commands.PrintAsJSON(rsp)
			return nil
		}
		printSandboxPreviewSummary(rsp)
		return nil
	},
}

var TemplateDeleteCommand = cli.Command{
	Name:      "delete",
	Usage:     "delete template metadata and node replicas",
	ArgsUsage: "<template-id> [template-id ...]",
	Flags: []cli.Flag{
		cli.StringFlag{
			Name:  "template-id",
			Usage: "template id to delete",
		},
		cli.BoolFlag{
			Name:  "force",
			Usage: "clear stuck builds before deleting; templates in use cannot be deleted",
		},
	},
	Action: func(c *cli.Context) error {
		templateIDs := resolveTemplateIDs(c)
		if len(templateIDs) == 0 {
			return errors.New("template-id is required")
		}

		serverList = getServerAddrs(c)
		if len(serverList) == 0 {
			return errors.New("no server addr")
		}
		port = c.GlobalString("port")
		host := serverList[rand.Int()%len(serverList)]
		url := fmt.Sprintf("http://%s/cube/template", net.JoinHostPort(host, port))

		var deleteErr error
		for _, templateID := range templateIDs {
			if err := deleteTemplate(c, url, templateID); err != nil {
				deleteErr = errors.Join(deleteErr, fmt.Errorf("%s: %w", templateID, err))
				continue
			}
			log.Printf("template deleted: %s\n", templateID)
		}
		return deleteErr
	},
}

func resolveTemplateIDs(c *cli.Context) []string {
	if id := c.String("template-id"); id != "" {
		return []string{id}
	}
	return c.Args()
}

func deleteTemplate(c *cli.Context, url, templateID string) error {
	requestID := uuid.New().String()
	req := &templateDeleteRequest{
		RequestID:  requestID,
		TemplateID: templateID,
		Force:      c.Bool("force"),
	}
	body, err := jsoniter.Marshal(req)
	if err != nil {
		return err
	}

	rsp := &templateResponse{}
	if err := doHttpReq(c, url, http.MethodDelete, requestID, bytes.NewBuffer(body), rsp); err != nil {
		log.Printf("template delete request err. %s. TemplateId: %s. RequestId: %s\n", err.Error(), templateID, requestID)
		return err
	}
	if rsp.Ret == nil {
		return errors.New("empty response")
	}
	if rsp.Ret.RetCode != 200 {
		log.Printf("template delete failed. %s. TemplateId: %s. RequestId: %s\n", rsp.Ret.RetMsg, templateID, requestID)
		return errors.New(rsp.Ret.RetMsg)
	}
	return nil
}

// templateSetAliasRequest is the JSON body for PUT /cube/template/:id/alias.
type templateSetAliasRequest struct {
	Alias string `json:"alias,omitempty"`
}

var TemplateSetAliasCommand = cli.Command{
	Name:      "set-alias",
	Usage:     "set, change, or clear the alias of an existing template",
	ArgsUsage: "<template-id>",
	Flags: []cli.Flag{
		cli.StringFlag{
			Name:  "template-id",
			Usage: "template id (or current alias) to update",
		},
		cli.StringFlag{
			Name:  "alias",
			Usage: "new alias for the template; pass empty string (or --clear) to remove the alias",
		},
		cli.BoolFlag{
			Name:  "clear",
			Usage: "clear the template's alias; takes precedence over --alias (equivalent to --alias \"\")",
		},
		cli.BoolFlag{
			Name:  "json",
			Usage: "print raw json response",
		},
	},
	Action: func(c *cli.Context) error {
		templateID := resolveTemplateID(c)
		if templateID == "" {
			return errors.New("template-id is required")
		}
		serverList = getServerAddrs(c)
		if len(serverList) == 0 {
			return errors.New("no server addr")
		}
		port = c.GlobalString("port")
		host := serverList[rand.Int()%len(serverList)]

		// --clear takes precedence and sends alias="". Otherwise forward the
		// --alias value (which may itself be "" to clear, per the shared
		// contract).
		alias := c.String("alias")
		if !c.Bool("clear") && !c.IsSet("alias") {
			return errors.New("must specify --alias <alias> or --clear")
		}
		if c.Bool("clear") {
			alias = ""
		}

		bodyReq := &templateSetAliasRequest{Alias: alias}
		body, err := jsoniter.Marshal(bodyReq)
		if err != nil {
			return err
		}
		url := fmt.Sprintf("http://%s/cube/template/%s/alias", net.JoinHostPort(host, port), templateID)
		requestID := uuid.New().String()
		rsp := &templateResponse{}
		if err := doHttpReq(c, url, http.MethodPut, requestID, bytes.NewBuffer(body), rsp); err != nil {
			log.Printf("template set-alias request err. %s. RequestId: %s\n", err.Error(), requestID)
			return err
		}
		if rsp.Ret == nil {
			return errors.New("empty response")
		}
		if rsp.Ret.RetCode != 200 {
			log.Printf("template set-alias failed. %s. RequestId: %s\n", rsp.Ret.RetMsg, requestID)
			return errors.New(rsp.Ret.RetMsg)
		}
		if c.Bool("json") {
			commands.PrintAsJSON(rsp)
			return nil
		}
		printTemplateSummary(rsp)
		return nil
	},
}

type convertBackendRequest struct {
	TemplateID string `json:"template_id,omitempty"`
	SnapshotID string `json:"snapshot_id,omitempty"`
	Backend    string `json:"backend,omitempty"`
}

type convertBackendResponse struct {
	Ret      *types.Ret `json:"ret,omitempty"`
	SourceID string     `json:"source_id,omitempty"`
	ID       string     `json:"id,omitempty"`
	Backend  string     `json:"backend,omitempty"`
	NodeID   string     `json:"node_id,omitempty"`
}

func runConvert(c *cli.Context, endpoint string, req convertBackendRequest) error {
	req.Backend = strings.TrimSpace(c.String("backend"))
	if err := requireCubestorTarget(req.Backend); err != nil {
		return err
	}
	body, err := jsoniter.Marshal(&req)
	if err != nil {
		return err
	}
	if !c.GlobalIsSet("timeout") {
		timeout := templatecenter.SnapshotOperationTimeout()
		if req.TemplateID != "" {
			timeout = templatecenter.TemplateConvertTimeout
		}
		_ = c.GlobalSet("timeout", (timeout + time.Minute).String())
	}
	rsp := &convertBackendResponse{}
	if err := doSnapshotReq(c, http.MethodPost, endpoint, uuid.New().String(), bytes.NewReader(body), rsp); err != nil {
		return err
	}
	if err := ensureSuccessRet(rsp.Ret); err != nil {
		return err
	}
	if c.Bool("json") {
		commands.PrintAsJSON(rsp)
	} else {
		fmt.Printf("source_id=%s id=%s backend=%s node_id=%s\n", rsp.SourceID, rsp.ID, rsp.Backend, rsp.NodeID)
	}
	return nil
}

func requireCubestorTarget(backend string) error {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "":
		return errors.New("backend is required")
	case "cubestor":
		return nil
	default:
		return errors.New("backend must be cubestor; only xfs and juicefs can be converted to cubestor")
	}
}

var TemplateConvertCommand = cli.Command{
	Name:  "convert",
	Usage: "copy an xfs or juicefs template onto cubestor; the new template id changes and the alias stays on the original",
	Flags: []cli.Flag{
		cli.StringFlag{Name: "template-id", Usage: "template id or current alias"},
		cli.StringFlag{Name: "backend", Usage: "target backend; must be cubestor"},
		cli.BoolFlag{Name: "json", Usage: "print raw json response"},
	},
	Action: func(c *cli.Context) error {
		templateID := strings.TrimSpace(resolveTemplateID(c))
		if templateID == "" {
			return errors.New("template-id is required")
		}
		return runConvert(c, "/cube/template/convert", convertBackendRequest{TemplateID: templateID})
	},
}

var TemplateCommitCommand = cli.Command{
	Name:  "commit",
	Usage: "commit an existing sandbox into a template",
	Flags: []cli.Flag{
		cli.StringFlag{
			Name:  "sandbox-id",
			Usage: "sandbox id to commit",
		},
		cli.StringFlag{
			Name:  "file, f",
			Usage: "optional complete create_sandbox request json override",
		},
		cli.BoolFlag{
			Name:  "allow-internet-access",
			Usage: "set allowInternetAccess on the network config for the create_request (requires --file)",
		},
		cli.StringSliceFlag{
			Name:  "allow-out-cidr",
			Usage: "append an allowed egress CIDR to create_request.cube_network_config; repeat the flag to specify multiple CIDRs (requires --file)",
		},
		cli.StringSliceFlag{
			Name:  "deny-out-cidr",
			Usage: "append a denied egress CIDR to create_request.cube_network_config; repeat the flag to specify multiple CIDRs (requires --file)",
		},
		cli.BoolFlag{
			Name:  "detach, no-wait",
			Usage: "submit and exit immediately instead of watching the build to completion",
		},
		cli.DurationFlag{
			Name:  "interval",
			Value: defaultWatchInterval,
			Usage: "poll interval while watching the build",
		},
		cli.BoolFlag{
			Name:  "json",
			Usage: "print raw json response",
		},
	},
	Action: func(c *cli.Context) error {
		sandboxID := c.String("sandbox-id")
		filePath := c.String("file")
		if filePath == "" && c.NArg() > 0 {
			filePath = c.Args().First()
		}
		if sandboxID == "" {
			return errors.New("sandbox-id is required")
		}

		serverList = getServerAddrs(c)
		if len(serverList) == 0 {
			return errors.New("no server addr")
		}
		port = c.GlobalString("port")

		hasNetworkOverrides := c.IsSet("allow-internet-access") || len(c.StringSlice("allow-out-cidr")) > 0 || len(c.StringSlice("deny-out-cidr")) > 0
		if filePath == "" && hasNetworkOverrides {
			return errors.New("network override flags require --file <create-request.json>: --allow-internet-access/--allow-out-cidr/--deny-out-cidr apply on top of a complete create_sandbox request; pass --file, or remove these flags (see 'cubemastercli tpl commit --help')")
		}

		var createReq *types.CreateCubeSandboxReq
		if filePath != "" {
			reqBytes, err := getParams(filePath)
			if err != nil {
				return err
			}
			createReq = &types.CreateCubeSandboxReq{}
			if err = jsoniter.Unmarshal(reqBytes, createReq); err != nil {
				return err
			}
			createReq.CubeNetworkConfig = mergeCubeNetworkConfigFlags(c, createReq.CubeNetworkConfig)
		}

		requestID := uuid.New().String()
		req := &templateCommitRequest{
			RequestID:     requestID,
			SandboxID:     sandboxID,
			CreateRequest: createReq,
		}
		host := serverList[rand.Int()%len(serverList)]
		url := fmt.Sprintf("http://%s/cube/sandbox/commit", net.JoinHostPort(host, port))
		body, err := jsoniter.Marshal(req)
		if err != nil {
			return err
		}

		rsp := &templateCommitResponse{}
		if err = doHttpReq(c, url, http.MethodPost, requestID, bytes.NewBuffer(body), rsp); err != nil {
			log.Printf("template commit request err. %s. RequestId: %s\n", err.Error(), requestID)
			return err
		}
		if rsp.Ret == nil {
			return errors.New("empty response")
		}
		if rsp.Ret.RetCode != 200 {
			log.Printf("template commit failed. %s. RequestId: %s\n", rsp.Ret.RetMsg, requestID)
			return errors.New(rsp.Ret.RetMsg)
		}
		if c.Bool("json") {
			commands.PrintAsJSON(rsp)
			return nil
		}
		log.Printf("template_id: %s\n", rsp.TemplateID)
		log.Printf("build_id: %s\n", rsp.BuildID)
		if detachRequested(c) || rsp.BuildID == "" {
			return nil
		}
		return runBuildWatch(c, rsp.BuildID)
	},
}

var TemplateCreateFromImageCommand = cli.Command{
	Name:  "create-from-image",
	Usage: "build ext4 rootfs from OCI image and create template asynchronously",
	Flags: []cli.Flag{
		cli.BoolFlag{Name: "train", Usage: "wait for creation and validated source training (default: disabled; incompatible with --detach)"},
		cli.StringFlag{Name: "image", Usage: "source OCI image reference"},
		cli.StringFlag{Name: "alias", Usage: "human-readable stable alias for the template (e.g. my-app); sandboxes can reference the template by this alias instead of the generated template ID; valid: [a-z0-9-], max 64 chars"},
		cli.StringFlag{Name: "writable-layer-size", Usage: "immutable writable layer size, e.g. 20Gi"},
		cli.StringSliceFlag{Name: "expose-port", Usage: "container port to expose for the template; repeat the flag to specify multiple ports"},
		cli.StringFlag{Name: "instance-type", Value: "cubebox", Usage: "instance type"},
		cli.StringFlag{Name: "backend", Usage: "CoW backend for this template and its sandboxes/snapshots (xfs|jfs|cubestor; jfs keeps volumes and snapshots on the JuiceFS mount; cubestor uses cubestord local overlays over a shared baseline); omit to keep the historical xfs path"},
		cli.StringFlag{Name: "network-type", Value: "tap", Usage: "network type"},
		cli.StringSliceFlag{Name: "node", Usage: "create template only on the specified node id or host ip; repeat to specify multiple nodes"},
		cli.BoolFlag{Name: "allow-internet-access", Usage: "set allowInternetAccess on the network config for the generated template request"},
		cli.StringSliceFlag{Name: "allow-out-cidr", Usage: "append an allowed egress CIDR to cube_network_config; repeat the flag to specify multiple CIDRs"},
		cli.StringSliceFlag{Name: "deny-out-cidr", Usage: "append a denied egress CIDR to cube_network_config; repeat the flag to specify multiple CIDRs"},
		cli.StringFlag{Name: "qos", Usage: "template QoS JSON or @path to a JSON file, e.g. '{\"network\":{\"bandwidthMbps\":100,\"packetsPerSecond\":5000},\"blockIo\":{\"throughputMiBps\":64,\"iops\":1000}}'"},
		cli.StringFlag{Name: "registry-username", Usage: "registry username"},
		cli.StringFlag{Name: "registry-password", Usage: "registry password"},
		cli.BoolFlag{Name: "enable-ivshmem", Usage: "boot the template build sandbox with ivshmem enabled"},
		cli.StringFlag{Name: "cgroup-mode", Usage: "cgroup hierarchy for the template and every sandbox created from it: empty (default) = unified v2; legacy = guest mounts cgroup v1 itself (e.g. Android)"},

		cli.StringSliceFlag{Name: "cmd", Usage: "override container ENTRYPOINT (command); repeat for multiple elements, e.g. --cmd /bin/sh --cmd -c"},
		cli.StringSliceFlag{Name: "arg", Usage: "override container CMD (args); repeat for multiple elements"},
		cli.StringSliceFlag{Name: "env", Usage: "set environment variable, KEY=VALUE format; repeat for multiple envs. Merged over the image ENV (same key overrides, like docker run -e)"},
		cli.StringFlag{Name: "user", Usage: "container user for the template build and later sandboxes: uid, uid:gid, username, or username:gid (gid must be numeric). Omit to keep the default root user"},
		cli.StringSliceFlag{Name: "dns", Usage: "set container DNS nameserver; repeat for multiple servers"},
		cli.StringSliceFlag{Name: "host", Usage: "extra /etc/hosts entry as hostname:ip; repeat to add names. Several names can share one address with commas. Quote IPv6 addresses so the shell keeps the brackets, e.g. --host registry.internal:10.0.0.8 --host 'git.internal:[2001:db8::1]'"},
		cli.IntFlag{Name: "probe", Usage: "enable HTTP GET probe on the specified port (e.g. --probe 9000); sets period_ms=100 and probe_timeout_ms=300, with timeout_ms taken from --probe-timeout"},
		cli.StringFlag{Name: "probe-path", Value: "/health", Usage: "HTTP path for the readiness probe (default: /health); only effective when --probe is set"},
		cli.DurationFlag{Name: "probe-timeout", Value: 30 * time.Second, Usage: "overall probe timeout as a duration (default: 30s, e.g. 90s or 2m); only effective when --probe is set; raise it for guests that need a long boot before the probe endpoint listens, e.g. Android starts adbd after 1-2 minutes"},
		cli.IntFlag{Name: "cpu", Value: 2000, Usage: "CPU millicores for the template container (default: 2000, i.e. 2 cores)"},
		cli.IntFlag{Name: "memory", Value: 2000, Usage: "Memory for the template container in MB (default: 2000 MB)"},
		cli.IntFlag{Name: "max-cpu", Usage: "Maximum hotplug vCPU ceiling in millicores (whole vCPUs >= --cpu, e.g. 8000 for 8 cores)"},
		cli.IntFlag{Name: "max-memory", Usage: "Maximum hotplug memory ceiling in MiB (>= --memory, delta must be a multiple of 128 MiB)"},
		cli.BoolTFlag{Name: "with-cube-ca", Usage: "bake the CubeEgress root CA at /etc/cube/ca/cube-root-ca.crt into the template rootfs so sandboxes trust CubeEgress's MITM. Pass --with-cube-ca=false to skip (default: true)"},
		cli.BoolTFlag{Name: "with-cube-ca-env", Usage: "configure application runtime CA defaults when baking the CA; false keeps CA baking without injecting environment variables (default: true)"},
		cli.BoolFlag{Name: "enable-inject-envd", Usage: "enable cubesandbox-envd injection for this template build"},
		cli.StringFlag{Name: "envd-path", Usage: "local envd binary path to upload when --enable-inject-envd is set; defaults to the CLI-embedded envd if available"},
		cli.StringSliceFlag{Name: "kernel-cmdline-append", Usage: "append guest kernel cmdline params; repeat for multiple params; only page_reporting.* and damon_reclaim.* are allowed, e.g. --kernel-cmdline-append page_reporting.page_reporting_order=6 --kernel-cmdline-append damon_reclaim.enabled=Y"},
		cli.BoolFlag{Name: "detach, no-wait", Usage: "submit and exit immediately instead of watching the job to completion"},
		cli.DurationFlag{Name: "interval", Value: defaultWatchInterval, Usage: "poll interval while watching the job"},
		cli.BoolFlag{Name: "json", Usage: "print raw json response"},
	},
	Action: func(c *cli.Context) error {
		if c.Bool("train") && detachRequested(c) {
			return errors.New("--train cannot be combined with --detach/--no-wait")
		}
		if c.String("image") == "" {
			return errors.New("image is required")
		}
		if c.String("writable-layer-size") == "" {
			return errors.New("writable-layer-size is required")
		}
		serverList = getServerAddrs(c)
		if len(serverList) == 0 {
			return errors.New("no server addr")
		}
		port = c.GlobalString("port")
		host := serverList[rand.Int()%len(serverList)]
		exposedPorts, err := parseExposePortFlags(c.StringSlice("expose-port"))
		if err != nil {
			return err
		}
		containerOverrides, err := parseContainerOverrides(c)
		if err != nil {
			return err
		}
		qosConfig, err := parseCreateFromImageQos(c)
		if err != nil {
			return err
		}
		backend := c.String("backend")
		req := &types.CreateTemplateFromImageReq{
			Request:        &types.Request{RequestID: uuid.New().String()},
			SourceImageRef: c.String("image"),
			Alias:          c.String("alias"),
			// TemplateID is auto-generated by normalizeTemplateImageRequest.
			WritableLayerSize:  c.String("writable-layer-size"),
			DistributionScope:  c.StringSlice("node"),
			ExposedPorts:       exposedPorts,
			InstanceType:       c.String("instance-type"),
			NetworkType:        c.String("network-type"),
			Backend:            backend,
			RegistryUsername:   c.String("registry-username"),
			RegistryPassword:   c.String("registry-password"),
			Qos:                qosConfig,
			ContainerOverrides: containerOverrides,
		}
		applyCreateFromImageRuntimeCAFlags(c, req)
		applyCreateFromImageIvshmemFlag(c, req)
		applyCreateFromImageCgroupModeFlag(c, req)
		applyCreateFromImageMaxResourceFlags(c, req)
		req.CubeNetworkConfig, err = mergeCreateFromImageCubeNetworkConfigFlags(c, req.CubeNetworkConfig)
		if err != nil {
			return err
		}
		envdPayload, err := selectEnvdUploadPayload(c)
		if err != nil {
			return err
		}
		url := fmt.Sprintf("http://%s/cube/template/from-image", net.JoinHostPort(host, port))
		rsp := &templateImageJobResponse{}
		if envdPayload != nil {
			body, contentType, err := buildCreateFromImageMultipartBody(req, envdPayload)
			if err != nil {
				return err
			}
			if err := doHttpReqWithContentType(c, url, http.MethodPost, req.RequestID, body, contentType, rsp); err != nil {
				return err
			}
		} else {
			body, err := jsoniter.Marshal(req)
			if err != nil {
				return err
			}
			if err := doHttpReq(c, url, http.MethodPost, req.RequestID, bytes.NewBuffer(body), rsp); err != nil {
				return err
			}
		}
		if rsp.Ret == nil {
			return errors.New("empty response")
		}
		if rsp.Ret.RetCode != 200 {
			return errors.New(rsp.Ret.RetMsg)
		}
		if c.Bool("train") {
			rsp.Training, err = trainImageSource(c, rsp)
			if c.Bool("json") {
				commands.PrintAsJSON(rsp)
			} else {
				printTemplateImageJob(rsp.Job)
				printSourceTraining(rsp.Training)
			}
			return err
		}
		if c.Bool("json") {
			commands.PrintAsJSON(rsp)
			return nil
		}
		if detachRequested(c) || rsp.Job == nil {
			printTemplateImageJob(rsp.Job)
			return nil
		}
		log.Printf("submitted template image job: job_id=%s template_id=%s\n", rsp.Job.JobID, rsp.Job.TemplateID)
		return runImageJobWatch(c, rsp.Job.JobID)
	},
}

var TemplateMergeCommand = cli.Command{
	Name: "merge",
	// "merge" is the CLI spelling of the /cube/template/migrate API; the usage
	// text keeps the word "migrate" so docs/errors that mention `tpl migrate`
	// still lead here.
	Usage:     "migrate one template artifact to the template center (the CLI command is `merge`; the API is /cube/template/migrate)",
	ArgsUsage: "<template-id>",
	Flags: []cli.Flag{
		cli.StringFlag{Name: "template-id", Usage: "template id (or alias) to migrate"},
		cli.BoolFlag{Name: "detach, no-wait", Usage: "submit and exit immediately instead of watching the merge job to completion"},
		cli.DurationFlag{Name: "interval", Value: defaultWatchInterval, Usage: "poll interval while watching the job"},
		cli.BoolFlag{Name: "json", Usage: "print raw json response"},
	},
	Action: func(c *cli.Context) error {
		templateID := resolveTemplateID(c)
		if templateID == "" {
			return errors.New("template-id is required")
		}
		serverList = getServerAddrs(c)
		if len(serverList) == 0 {
			return errors.New("no server addr")
		}
		port = c.GlobalString("port")
		host := serverList[rand.Int()%len(serverList)]
		req := &templateMigrateRequest{
			RequestID:  uuid.New().String(),
			TemplateID: templateID,
		}
		body, err := jsoniter.Marshal(req)
		if err != nil {
			return err
		}
		url := fmt.Sprintf("http://%s/cube/template/migrate", net.JoinHostPort(host, port))
		rsp := &templateImageJobResponse{}
		if err := doHttpReq(c, url, http.MethodPost, req.RequestID, bytes.NewBuffer(body), rsp); err != nil {
			return err
		}
		if rsp.Ret == nil {
			return errors.New("empty response")
		}
		if rsp.Ret.RetCode != 200 {
			return errors.New(rsp.Ret.RetMsg)
		}
		if c.Bool("json") {
			commands.PrintAsJSON(rsp)
			return nil
		}
		if detachRequested(c) || rsp.Job == nil {
			printTemplateImageJob(rsp.Job)
			return nil
		}
		log.Printf("submitted merge job: job_id=%s template_id=%s\n", rsp.Job.JobID, rsp.Job.TemplateID)
		// Watch through the dedicated migrate endpoint, not the from-image one:
		// the from-image status handler happens to return MIGRATE rows today
		// only because it does not filter by operation.
		return runMigrateJobWatch(c, rsp.Job.JobID)
	},
}

var TemplateRedoCommand = cli.Command{
	Name:      "redo",
	Usage:     "redo a template on all, specific, or failed nodes",
	ArgsUsage: "<template-id>",
	Flags: []cli.Flag{
		cli.StringFlag{Name: "template-id", Usage: "template id to redo"},
		cli.StringSliceFlag{Name: "node", Usage: "redo only the specified node id or host ip; repeat to specify multiple nodes"},
		cli.BoolFlag{Name: "failed-only", Usage: "redo only failed nodes"},
		cli.BoolFlag{Name: "all-nodes", Usage: "redo on all healthy nodes and clear any previous node scope so future nodes are backfilled automatically (cannot be combined with --node or --failed-only)"},
		cli.BoolFlag{Name: "wait", Usage: "deprecated: redo now waits by default; use --detach to opt out"},
		cli.BoolFlag{Name: "detach, no-wait", Usage: "submit and exit immediately instead of watching the redo job to completion"},
		cli.DurationFlag{Name: "interval", Value: defaultWatchInterval, Usage: "poll interval while watching the job"},
		cli.BoolFlag{Name: "json", Usage: "print raw json response"},
	},
	Action: func(c *cli.Context) error {
		templateID := resolveTemplateID(c)
		if templateID == "" {
			return errors.New("template-id is required")
		}
		serverList = getServerAddrs(c)
		if len(serverList) == 0 {
			return errors.New("no server addr")
		}
		port = c.GlobalString("port")
		host := serverList[rand.Int()%len(serverList)]
		req := &types.RedoTemplateFromImageReq{
			Request:           &types.Request{RequestID: uuid.New().String()},
			TemplateID:        templateID,
			DistributionScope: c.StringSlice("node"),
			FailedOnly:        c.Bool("failed-only"),
			AllNodes:          c.Bool("all-nodes"),
			Wait:              c.Bool("wait"),
		}
		body, err := jsoniter.Marshal(req)
		if err != nil {
			return err
		}
		url := fmt.Sprintf("http://%s/cube/template/redo", net.JoinHostPort(host, port))
		rsp := &templateImageJobResponse{}
		if err := doHttpReq(c, url, http.MethodPost, req.RequestID, bytes.NewBuffer(body), rsp); err != nil {
			return err
		}
		if rsp.Ret == nil {
			return errors.New("empty response")
		}
		if rsp.Ret.RetCode != 200 {
			return errors.New(rsp.Ret.RetMsg)
		}
		if c.Bool("json") {
			commands.PrintAsJSON(rsp)
			return nil
		}
		if detachRequested(c) || rsp.Job == nil {
			printTemplateImageJob(rsp.Job)
			return nil
		}
		log.Printf("submitted redo job: job_id=%s template_id=%s\n", rsp.Job.JobID, rsp.Job.TemplateID)
		return runImageJobWatch(c, rsp.Job.JobID)
	},
}

// Each node and stream rotates independently. Match the longest old suffix
// against the new prefix so repeated lines within a tail retain their count.
func newBuildLogLines(previous, current []templatecenter.BuildEvent) []string {
	type source struct{ node, ip, component, stream string }
	key := func(e templatecenter.BuildEvent) source {
		return source{e.NodeID, e.NodeIP, e.Component, e.Stream}
	}
	old := make(map[source][]string)
	for _, e := range previous {
		old[key(e)] = append(old[key(e)], e.Line())
	}
	var lines []string
	for len(current) > 0 {
		// Master emits each stream as a contiguous block.
		k := key(current[0])
		var block []string
		for len(current) > 0 && key(current[0]) == k {
			block = append(block, current[0].Line())
			current = current[1:]
		}
		prev := old[k]
		overlap := min(len(prev), len(block))
		for overlap > 0 && !slices.Equal(prev[len(prev)-overlap:], block[:overlap]) {
			overlap--
		}
		lines = append(lines, block[overlap:]...)
	}
	return lines
}

var TemplateLogsCommand = cli.Command{
	Name:  "logs",
	Usage: "read the build timeline for one job",
	Flags: []cli.Flag{
		cli.StringFlag{Name: "job-id", Required: true},
		cli.BoolFlag{Name: "follow, f", Usage: "follow live output until the build finishes"},
		cli.StringFlag{Name: "component", Usage: "filter by component (CubeMaster, CubeTemplateCenter, Cubelet, container)"},
		cli.StringFlag{Name: "level", Usage: "filter by level (info, warn, error)"},
		cli.StringFlag{Name: "node", Usage: "filter by node ID or IP address"},
		cli.Uint64Flag{Name: "since", Usage: "read persisted events after this cursor"},
	},
	Action: func(c *cli.Context) error {
		id := strings.TrimSpace(c.String("job-id"))
		if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\?#") {
			return errors.New("invalid job-id")
		}
		hosts := getServerAddrs(c)
		if len(hosts) == 0 {
			return errors.New("no server addr")
		}
		endpoint := "http://" + net.JoinHostPort(hosts[0], c.GlobalString("port")) + "/cube/template/build/" + url.PathEscape(id) + "/logs"
		query := url.Values{}
		for _, k := range []string{"component", "node", "level"} {
			if v := c.String(k); v != "" {
				query.Set(k, v)
			}
		}
		cursor := c.Uint64("since")
		var previous, pending []templatecenter.BuildEvent
		for {
			query.Set("since", strconv.FormatUint(cursor, 10))
			var rsp struct {
				templatecenter.BuildLogPage
				Ret    *types.Ret `json:"ret"`
				Status string     `json:"status"`
			}
			if err := doHttpReq(c, endpoint+"?"+query.Encode(), http.MethodGet, uuid.NewString(), nil, &rsp); err != nil {
				return err
			}
			if rsp.Ret == nil || rsp.Ret.RetCode != 200 {
				return errors.New("build log query failed")
			}
			if len(previous) == 0 {
				for _, line := range rsp.Lines {
					fmt.Println(line)
				}
			} else {
				// A frozen stream can straddle a page boundary. Drain the
				// bounded history before matching it against the last live tail.
				pending = append(pending, rsp.Events...)
			}
			if rsp.HasMore && rsp.NextCursor <= cursor {
				return errors.New("non-advancing build cursor")
			}
			cursor = rsp.NextCursor
			if rsp.HasMore {
				continue
			}
			for _, line := range newBuildLogLines(previous, append(pending, rsp.Live...)) {
				fmt.Println(line)
			}
			previous, pending = rsp.Live, nil
			if !c.Bool("follow") || rsp.Status != "building" {
				if rsp.Availability != "available" {
					fmt.Fprintln(os.Stderr, "Build log history:", rsp.Availability)
				}
				return nil
			}
			time.Sleep(2 * time.Second)
		}
	},
}

var TemplateStatusCommand = cli.Command{
	Name:  "status",
	Usage: "show template image/merge job status",
	Flags: []cli.Flag{
		cli.StringFlag{Name: "job-id", Usage: "template image job id"},
		cli.BoolFlag{Name: "json", Usage: "print raw json response"},
	},
	Action: func(c *cli.Context) error {
		jobID := c.String("job-id")
		if jobID == "" {
			return errors.New("job-id is required")
		}
		rsp, err := fetchTemplateImageJob(c, jobID)
		if err != nil {
			return err
		}
		if c.Bool("json") {
			commands.PrintAsJSON(rsp)
			return nil
		}
		printTemplateImageJob(rsp.Job)
		return nil
	},
}

var TemplateWatchCommand = cli.Command{
	Name:  "watch",
	Usage: "watch template image/merge job progress until completion",
	Flags: []cli.Flag{
		cli.StringFlag{Name: "job-id", Usage: "template image job id"},
		cli.DurationFlag{Name: "interval", Value: 2 * time.Second, Usage: "poll interval"},
		cli.BoolFlag{Name: "json", Usage: "print final raw json response"},
	},
	Action: func(c *cli.Context) error {
		jobID := c.String("job-id")
		if jobID == "" {
			return errors.New("job-id is required")
		}
		return runImageJobWatch(c, jobID)
	},
}

var TemplateBuildStatusCommand = cli.Command{
	Name:  "build-status",
	Usage: "show sandbox commit build status",
	Flags: []cli.Flag{
		cli.StringFlag{Name: "build-id", Usage: "template build id"},
		cli.BoolFlag{Name: "json", Usage: "print raw json response"},
	},
	Action: func(c *cli.Context) error {
		buildID := c.String("build-id")
		if buildID == "" {
			return errors.New("build-id is required")
		}
		rsp, err := fetchTemplateBuildStatus(c, buildID)
		if err != nil {
			return err
		}
		if c.Bool("json") {
			commands.PrintAsJSON(rsp)
			return nil
		}
		printTemplateBuildStatus(rsp)
		return nil
	},
}

var TemplateBuildWatchCommand = cli.Command{
	Name:  "build-watch",
	Usage: "watch sandbox commit build status until completion",
	Flags: []cli.Flag{
		cli.StringFlag{Name: "build-id", Usage: "template build id"},
		cli.DurationFlag{Name: "interval", Value: 2 * time.Second, Usage: "poll interval"},
		cli.BoolFlag{Name: "json", Usage: "print final raw json response"},
	},
	Action: func(c *cli.Context) error {
		buildID := c.String("build-id")
		if buildID == "" {
			return errors.New("build-id is required")
		}
		return runBuildWatch(c, buildID)
	},
}

var TemplateListCommand = cli.Command{
	Name:    "list",
	Aliases: []string{"ls"},
	Usage:   "list templates",
	Flags: []cli.Flag{
		cli.BoolFlag{
			Name:  "json",
			Usage: "print raw json response",
		},
		cli.IntFlag{
			Name:  "limit",
			Usage: "max templates to return (0 = all)",
		},
		cli.IntFlag{
			Name:  "offset",
			Usage: "number of templates to skip",
		},
		cli.StringFlag{
			Name:  "output,o",
			Usage: "output format, set to wide for more columns",
		},
	},
	Action: func(c *cli.Context) error {
		serverList = getServerAddrs(c)
		if len(serverList) == 0 {
			log.Printf("no server addr\n")
			return errors.New("no server addr")
		}
		port = c.GlobalString("port")
		requestID := uuid.New().String()
		host := serverList[rand.Int()%len(serverList)]
		url := fmt.Sprintf("http://%s/cube/template", net.JoinHostPort(host, port))
		paged := false
		if query := templateListQuery(c); query != "" {
			url += "?" + query
			paged = true
		}

		rsp := &templateListResponse{}
		if err := doHttpReq(c, url, http.MethodGet, requestID, nil, rsp); err != nil {
			log.Printf("template list request err. %s. RequestId: %s\n", err.Error(), requestID)
			return err
		}
		if rsp.Ret == nil {
			return errors.New("empty response")
		}
		if rsp.Ret.RetCode != 200 {
			log.Printf("template list failed. %s. RequestId: %s\n", rsp.Ret.RetMsg, requestID)
			return errors.New(rsp.Ret.RetMsg)
		}
		if c.Bool("json") {
			commands.PrintAsJSON(rsp)
			return nil
		}
		if paged {
			log.Printf("total: %d\n", rsp.Total)
		}
		wideOutput := strings.EqualFold(strings.TrimSpace(c.String("output")), "wide")
		w := tabwriter.NewWriter(os.Stdout, 4, 8, 4, ' ', 0)
		tabHeader := "TEMPLATE_ID\tALIAS\tSTATUS\tBACKEND\tJOB_ID\tCREATED_AT\tIMAGE_INFO"
		if wideOutput {
			tabHeader = "TEMPLATE_ID\tALIAS\tSTATUS\tBACKEND\tJOB_ID\tLAST_ERROR\tCREATED_AT\tIMAGE_INFO"
		}
		fmt.Fprintln(w, tabHeader)
		for _, item := range rsp.Data {
			jobID := item.JobID
			if jobID == "" {
				jobID = "-"
			}
			alias := item.DisplayName
			if alias == "" {
				alias = "-"
			}
			backend := firstNonEmptyCLI(item.Backend, item.StorageBackend)
			var row string
			if wideOutput {
				row = fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s",
					item.TemplateID, alias, item.Status, backend, jobID, item.LastError, item.CreatedAt, item.ImageInfo)
			} else {
				row = fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s",
					item.TemplateID, alias, item.Status, backend, jobID, item.CreatedAt, item.ImageInfo)
			}
			fmt.Fprintln(w, row)
		}
		return w.Flush()
	},
}

// templateListQuery builds the paging query string for tpl ls; empty when no
// paging flag is set, keeping the request identical to the historical one.
func templateListQuery(c *cli.Context) string {
	query := url.Values{}
	if c.IsSet("limit") {
		if limit := c.Int("limit"); limit > 0 {
			query.Set("limit", strconv.Itoa(limit))
		}
	}
	if c.IsSet("offset") {
		if offset := c.Int("offset"); offset > 0 {
			query.Set("offset", strconv.Itoa(offset))
		}
	}
	if len(query) == 0 {
		return ""
	}
	return query.Encode()
}

func printTemplateSummary(rsp *templateResponse) {
	log.Printf("template_id: %s\n", rsp.TemplateID)
	if rsp.DisplayName != "" {
		log.Printf("alias: %s\n", rsp.DisplayName)
	}
	log.Printf("instance_type: %s\n", rsp.InstanceType)
	if backend := firstNonEmptyCLI(rsp.Backend, rsp.StorageBackend); backend != "" {
		log.Printf("backend: %s\n", backend)
	}
	log.Printf("version: %s\n", rsp.Version)
	log.Printf("status: %s\n", rsp.Status)
	if rsp.CreatedAt != "" {
		log.Printf("created_at: %s\n", rsp.CreatedAt)
	}
	if rsp.ImageInfo != "" {
		log.Printf("image_info: %s\n", rsp.ImageInfo)
	}
	if rsp.LastError != "" {
		log.Printf("last_error: %s\n", rsp.LastError)
	}
	if jobID := strings.TrimSpace(rsp.JobID); jobID != "" {
		log.Printf("job_id: %s\n", jobID)
	}
	if rsp.ConfiguredQos == nil || rsp.ConfiguredQos.Network == nil {
		log.Printf("network_qos: disabled\n")
	} else {
		log.Printf("network_qos: %s\n", formatNetworkQosLimits(rsp.ConfiguredQos.Network.BandwidthMbps, rsp.ConfiguredQos.Network.PacketsPerSecond))
	}
	if rsp.ConfiguredQos == nil || rsp.ConfiguredQos.BlockIO == nil {
		log.Printf("block_io_qos: disabled\n")
	} else {
		log.Printf("block_io_qos: %s\n", formatBlockIOQosLimits(rsp.ConfiguredQos.BlockIO.ThroughputMiBps, rsp.ConfiguredQos.BlockIO.IOPS))
	}
	// CubeEgress CA bake status. Always print so an operator can tell
	// at a glance whether sandboxes from this template will trust
	// CubeEgress's MITM certs. baked=false on a deployment that ships
	// CubeEgress is a yellow flag worth investigating (most likely a
	// distroless image that didn't have a ca-bundle to update).
	log.Printf("cube_egress_ca: baked=%t fingerprint=%s targets_written=%d\n",
		rsp.CubeEgressCABaked, fingerprintShortOrEmpty(rsp.CubeEgressCAFingerprint), rsp.CubeEgressCATargetsWritten)
	if rsp.CreateRequest != nil {
		log.Printf("cube_network_config: %s\n", formatCubeNetworkConfig(rsp.CreateRequest.CubeNetworkConfig))
	}
	w := tabwriter.NewWriter(os.Stdout, 4, 8, 4, ' ', 0)
	fmt.Fprintln(w, "NODE_ID\tNODE_IP\tSTATUS\tPHASE\tSPEC\tERROR")
	for _, replica := range rsp.Replicas {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			replica.NodeID, replica.NodeIP, replica.Status, replica.Phase, replica.Spec, replica.ErrorMessage)
	}
	_ = w.Flush()
}

func formatNetworkQosLimits(bandwidthMbps, packetsPerSecond uint32) string {
	var limits []string
	if bandwidthMbps > 0 {
		limits = append(limits, fmt.Sprintf("%d Mbit/s per direction", bandwidthMbps))
	}
	if packetsPerSecond > 0 {
		limits = append(limits, fmt.Sprintf("%d packets/s per direction", packetsPerSecond))
	}
	return strings.Join(limits, ", ")
}

func formatBlockIOQosLimits(throughputMiBps, iops uint32) string {
	var limits []string
	if throughputMiBps > 0 {
		limits = append(limits, fmt.Sprintf("%d MiB/s per block device", throughputMiBps))
	}
	if iops > 0 {
		limits = append(limits, fmt.Sprintf("%d IOPS per block device", iops))
	}
	return strings.Join(limits, ", ")
}

// fingerprintShortOrEmpty trims a sha256 hex fingerprint to the first
// 16 chars for printing. Full 64-char string is usable for grep but
// noisy in info output; the short form is enough for human eyeballing
// and the field gets shipped raw in the JSON --json mode.
func fingerprintShortOrEmpty(fp string) string {
	if fp == "" {
		return "(none)"
	}
	if len(fp) > 16 {
		return fp[:16]
	}
	return fp
}

func printSandboxPreviewSummary(rsp *sandboxPreviewResponse) {
	if rsp == nil {
		return
	}
	log.Printf("request_id: %s\n", rsp.RequestID)
	if rsp.APIRequest != nil {
		log.Printf("api_request: template=%s containers=%d volumes=%d network=%s\n",
			rsp.APIRequest.Annotations[constants.CubeAnnotationAppSnapshotTemplateID],
			len(rsp.APIRequest.Containers), len(rsp.APIRequest.Volumes), rsp.APIRequest.NetworkType)
		log.Printf("api_request_cube_network_config: %s\n", formatCubeNetworkConfig(rsp.APIRequest.CubeNetworkConfig))
	}
	if rsp.MergedRequest != nil {
		log.Printf("merged_request: containers=%d volumes=%d network=%s runtime=%s namespace=%s\n",
			len(rsp.MergedRequest.Containers), len(rsp.MergedRequest.Volumes), rsp.MergedRequest.NetworkType,
			rsp.MergedRequest.RuntimeHandler, rsp.MergedRequest.Namespace)
		log.Printf("merged_request_cube_network_config: %s\n", formatCubeNetworkConfig(rsp.MergedRequest.CubeNetworkConfig))
	}
	if rsp.CubeletRequest != nil {
		log.Printf("cubelet_request: containers=%d volumes=%d exposed_ports=%d\n",
			len(rsp.CubeletRequest.Containers), len(rsp.CubeletRequest.Volumes), len(rsp.CubeletRequest.ExposedPorts))
		log.Printf("cubelet_request_cube_network_config: %s\n", formatProtoCubeNetworkConfig(rsp.CubeletRequest.CubeNetworkConfig))
	}
}

func fetchTemplateImageJob(c *cli.Context, jobID string) (*templateImageJobResponse, error) {
	serverList = getServerAddrs(c)
	if len(serverList) == 0 {
		return nil, errors.New("no server addr")
	}
	port = c.GlobalString("port")
	requestID := uuid.New().String()
	host := serverList[rand.Int()%len(serverList)]
	url := fmt.Sprintf("http://%s/cube/template/from-image?job_id=%s", net.JoinHostPort(host, port), jobID)
	rsp := &templateImageJobResponse{}
	if err := doHttpReq(c, url, http.MethodGet, requestID, nil, rsp); err != nil {
		return nil, err
	}
	if rsp.Ret == nil {
		return nil, errors.New("empty response")
	}
	if rsp.Ret.RetCode != 200 {
		return nil, errors.New(rsp.Ret.RetMsg)
	}
	return rsp, nil
}

func fetchTemplateMigrateJob(c *cli.Context, jobID string) (*templateImageJobResponse, error) {
	serverList = getServerAddrs(c)
	if len(serverList) == 0 {
		return nil, errors.New("no server addr")
	}
	port = c.GlobalString("port")
	requestID := uuid.New().String()
	host := serverList[rand.Int()%len(serverList)]
	url := fmt.Sprintf("http://%s/cube/template/migrate?job_id=%s", net.JoinHostPort(host, port), jobID)
	rsp := &templateImageJobResponse{}
	if err := doHttpReq(c, url, http.MethodGet, requestID, nil, rsp); err != nil {
		return nil, err
	}
	if rsp.Ret == nil {
		return nil, errors.New("empty response")
	}
	if rsp.Ret.RetCode != 200 {
		return nil, errors.New(rsp.Ret.RetMsg)
	}
	return rsp, nil
}

func printTemplateImageJob(job *types.TemplateImageJobInfo) {
	if job == nil {
		fmt.Println("job: <nil>")
		return
	}
	log.Printf("job_id: %s\n", job.JobID)
	log.Printf("template_id: %s\n", job.TemplateID)
	if job.AttemptNo > 0 {
		log.Printf("attempt_no: %d\n", job.AttemptNo)
	}
	if job.RetryOfJobID != "" {
		log.Printf("retry_of_job_id: %s\n", job.RetryOfJobID)
	}
	if job.Operation != "" {
		log.Printf("operation: %s\n", job.Operation)
	}
	if job.RedoMode != "" {
		log.Printf("redo_mode: %s\n", job.RedoMode)
	}
	if len(job.RedoScope) > 0 {
		log.Printf("redo_scope: %s\n", strings.Join(job.RedoScope, ","))
	}
	if job.ResumePhase != "" {
		log.Printf("resume_phase: %s\n", job.ResumePhase)
	}
	log.Printf("artifact_id: %s\n", job.ArtifactID)
	log.Printf("status: %s\n", job.Status)
	log.Printf("phase: %s\n", job.Phase)
	log.Printf("progress: %d%%\n", job.Progress)
	if job.PullTotalBytes > 0 {
		pullLine := fmt.Sprintf("pull: %s/%s", utils.HumanBytes(job.PullDownloadedBytes), utils.HumanBytes(job.PullTotalBytes))
		if job.PullSpeedBPS > 0 {
			pullLine += fmt.Sprintf(" %s/s", utils.HumanBytes(job.PullSpeedBPS))
		}
		log.Printf("%s\n", pullLine)
	}
	if job.PullTotalLayers > 0 {
		log.Printf("pull_layers: %d/%d\n", job.PullCompletedLayers, job.PullTotalLayers)
	}
	if step := job.BuildStepText(); step != "" {
		log.Printf("build_step: %s\n", step)
	}
	log.Printf("distribution: %d/%d ready, %d failed\n", job.ReadyNodeCount, job.ExpectedNodeCount, job.FailedNodeCount)
	if job.TemplateSpecFingerprint != "" {
		log.Printf("template_spec_fingerprint: %s\n", job.TemplateSpecFingerprint)
	}
	if job.Artifact != nil {
		log.Printf("artifact_status: %s\n", job.Artifact.Status)
		log.Printf("artifact_sha256: %s\n", job.Artifact.Ext4SHA256)
	}
	if job.TemplateStatus != "" {
		log.Printf("template_status: %s\n", job.TemplateStatus)
	}
	if job.ErrorMessage != "" {
		log.Printf("error: %s\n", job.ErrorMessage)
	}
	printBuildDiagnostics(job.Diagnostics)
}

func printBuildDiagnostics(d *types.BuildDiagnostics) {
	if d == nil {
		return
	}
	log.Printf("build diagnostics: %s phase=%s last_completed=%s failed_step=%s budget_ms=%d\n", d.Availability, d.Phase, d.LastCompletedStep, d.FailingStep, d.BudgetMS)
	seen := make(map[string]bool)
	if d.Cause != "" {
		log.Println("first diagnostic:", d.Cause)
		seen[d.Cause] = true
	}
	for _, lines := range [][]string{d.Errors, d.Stderr} {
		for _, line := range lines {
			if !seen[line] {
				log.Println(line)
				seen[line] = true
			}
		}
	}
	if d.Hint != "" {
		log.Println("hint:", d.Hint)
	}
}

func formatTemplateImageJobWatchPhase(job *types.TemplateImageJobInfo) string {
	phase := "UNKNOWN"
	if job != nil {
		if job.Status == "READY" {
			if job.Operation == "MIGRATE" {
				return "READY"
			}
			return "[7/7] READY"
		}
		if job.Phase != "" {
			phase = job.Phase
		}
	}

	// Migrate jobs have a single transfer phase; the 7-step build progress
	// display is meaningless for them.
	if job != nil && job.Operation == "MIGRATE" {
		return phase
	}

	phaseOrder := map[string]int{
		"PULLING":           1,
		"UNPACKING":         2,
		"BUILDING_EXT4":     3,
		"GENERATING_JSON":   4,
		"DISTRIBUTING":      5,
		"CREATING_TEMPLATE": 6,
	}
	if step, ok := phaseOrder[phase]; ok {
		return fmt.Sprintf("[%d/7] %s", step, phase)
	}
	return fmt.Sprintf("[?/7] %s", phase)
}

func formatTemplateImageJobWatchLine(job *types.TemplateImageJobInfo) string {
	if job == nil {
		return "[?/7] UNKNOWN"
	}
	parts := []string{formatTemplateImageJobWatchPhase(job)}
	parts = append(parts, fmt.Sprintf("progress=%d%%", job.Progress))
	if step := job.BuildStepText(); step != "" {
		parts = append(parts, "step="+step)
	}
	if job.ExpectedNodeCount > 0 || job.ReadyNodeCount > 0 || job.FailedNodeCount > 0 {
		parts = append(parts, fmt.Sprintf("distribution=%d/%d ready, %d failed", job.ReadyNodeCount, job.ExpectedNodeCount, job.FailedNodeCount))
	}
	if job.TemplateID != "" {
		parts = append(parts, fmt.Sprintf("template_id=%s", job.TemplateID))
	}
	if job.JobID != "" {
		parts = append(parts, fmt.Sprintf("job_id=%s", job.JobID))
	}
	if job.ArtifactID != "" {
		parts = append(parts, fmt.Sprintf("artifact_id=%s", job.ArtifactID))
	}
	if job.ErrorMessage != "" {
		parts = append(parts, fmt.Sprintf("error=%s", job.ErrorMessage))
	}
	return strings.Join(parts, " ")
}

func formatTemplateImageJobCompletionSummary(job *types.TemplateImageJobInfo) string {
	if job == nil {
		return "template image job finished with empty response"
	}
	status := "finished"
	if job.Status == "READY" {
		status = "succeeded"
		if job.TemplateStatus == templatecenter.StatusPartiallyReady {
			status = "partially ready"
		}
	} else if job.Status == "FAILED" {
		status = "failed"
	}
	parts := []string{fmt.Sprintf("template image job %s", status)}
	if job.TemplateID != "" {
		parts = append(parts, fmt.Sprintf("template_id=%s", job.TemplateID))
	}
	if job.JobID != "" {
		parts = append(parts, fmt.Sprintf("job_id=%s", job.JobID))
	}
	if job.ArtifactID != "" {
		parts = append(parts, fmt.Sprintf("artifact_id=%s", job.ArtifactID))
	}
	if job.ExpectedNodeCount > 0 || job.ReadyNodeCount > 0 || job.FailedNodeCount > 0 {
		parts = append(parts, fmt.Sprintf("distribution=%d/%d ready, %d failed", job.ReadyNodeCount, job.ExpectedNodeCount, job.FailedNodeCount))
	}
	if job.ErrorMessage != "" {
		parts = append(parts, fmt.Sprintf("error=%s", job.ErrorMessage))
	}
	return strings.Join(parts, " ")
}

func printTemplateImageJobWatchLine(job *types.TemplateImageJobInfo) {
	log.Print(formatTemplateImageJobWatchLine(job) + "\n")
}

func printTemplateImageJobCompletionSummary(job *types.TemplateImageJobInfo) {
	log.Print(formatTemplateImageJobCompletionSummary(job) + "\n")
	if job != nil {
		printBuildDiagnostics(job.Diagnostics)
	}
}

func fetchTemplateBuildStatus(c *cli.Context, buildID string) (*templateBuildStatusResponse, error) {
	serverList = getServerAddrs(c)
	if len(serverList) == 0 {
		return nil, errors.New("no server addr")
	}
	port = c.GlobalString("port")
	requestID := uuid.New().String()
	host := serverList[rand.Int()%len(serverList)]
	url := fmt.Sprintf("http://%s/cube/template/build/%s/status", net.JoinHostPort(host, port), buildID)
	rsp := &templateBuildStatusResponse{}
	if err := doHttpReq(c, url, http.MethodGet, requestID, nil, rsp); err != nil {
		return nil, err
	}
	if rsp.Ret == nil {
		return nil, errors.New("empty response")
	}
	if rsp.Ret.RetCode != 200 {
		return nil, errors.New(rsp.Ret.RetMsg)
	}
	return rsp, nil
}

func printTemplateBuildStatus(rsp *templateBuildStatusResponse) {
	if rsp == nil {
		fmt.Println("build: <nil>")
		return
	}
	log.Printf("build_id: %s\n", rsp.BuildID)
	log.Printf("template_id: %s\n", rsp.TemplateID)
	if rsp.AttemptNo > 0 {
		log.Printf("attempt_no: %d\n", rsp.AttemptNo)
	}
	if rsp.RetryOfJobID != "" {
		log.Printf("retry_of_job_id: %s\n", rsp.RetryOfJobID)
	}
	log.Printf("status: %s\n", rsp.Status)
	log.Printf("progress: %d%%\n", rsp.Progress)
	if rsp.Message != "" {
		log.Printf("message: %s\n", rsp.Message)
	}
	printBuildDiagnostics(rsp.Diagnostics)
}

func parseExposePortFlags(values []string) ([]int32, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make([]int32, 0, len(values))
	for _, value := range values {
		port, err := strconv.ParseInt(value, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid expose-port %q: %w", value, err)
		}
		out = append(out, int32(port))
	}
	return out, nil
}

// maxCreateFromImageQosPayloadBytes bounds both inline JSON and @file input;
// the file path reads at most one byte beyond it to detect an oversized file.
const maxCreateFromImageQosPayloadBytes = 64 << 10

func parseCreateFromImageQos(c *cli.Context) (*qos.Config, error) {
	raw := strings.TrimSpace(c.String("qos"))
	if raw == "" {
		return nil, nil
	}
	var payload []byte
	if strings.HasPrefix(raw, "@") {
		path := strings.TrimSpace(strings.TrimPrefix(raw, "@"))
		if path == "" {
			return nil, errors.New("invalid qos value: @ must be followed by a file path")
		}
		file, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("read qos file %q: %w", path, err)
		}
		defer file.Close()
		payload, err = io.ReadAll(io.LimitReader(file, maxCreateFromImageQosPayloadBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read qos file %q: %w", path, err)
		}
	} else {
		if !strings.HasPrefix(raw, "{") {
			return nil, errors.New("invalid qos value: expected inline JSON object or @path")
		}
		payload = []byte(raw)
	}
	if len(payload) == 0 {
		return nil, errors.New("qos configuration must not be empty")
	}
	if len(payload) > maxCreateFromImageQosPayloadBytes {
		return nil, fmt.Errorf("qos configuration exceeds %d bytes", maxCreateFromImageQosPayloadBytes)
	}
	configured := &qos.Config{}
	if err := jsoniter.Unmarshal(payload, configured); err != nil {
		return nil, fmt.Errorf("parse qos configuration: %w", err)
	}
	if err := configured.Validate(); err != nil {
		return nil, err
	}
	return configured, nil
}

// parseHostAliasFlags accepts hostname:ip, comma-separated names sharing one
// address, and bracketed IPv6 (name:[2001:db8::1]). Repeated flags for the
// same IP are merged.
func parseHostAliasFlags(values []string) ([]*types.HostAlias, error) {
	if len(values) == 0 {
		return nil, nil
	}
	order := make([]string, 0, len(values))
	byIP := make(map[string]*types.HostAlias, len(values))
	for _, value := range values {
		names, ip, err := splitHostAliasFlag(value)
		if err != nil {
			return nil, err
		}
		alias, ok := byIP[ip]
		if !ok {
			alias = &types.HostAlias{Ip: ip}
			byIP[ip] = alias
			order = append(order, ip)
		}
		seen := make(map[string]struct{}, len(alias.Hostnames))
		for _, name := range alias.Hostnames {
			seen[name] = struct{}{}
		}
		for _, name := range names {
			if _, exists := seen[name]; exists {
				continue
			}
			seen[name] = struct{}{}
			alias.Hostnames = append(alias.Hostnames, name)
		}
	}
	out := make([]*types.HostAlias, 0, len(order))
	for _, ip := range order {
		out = append(out, byIP[ip])
	}
	return out, nil
}

// splitHostAliasFlag only parses the flag syntax. Address and hostname rules
// belong to CubeMaster, which every client reaches through
// normalizeTemplateImageRequest; a second copy here could only drift from it.
func splitHostAliasFlag(value string) ([]string, string, error) {
	value = strings.TrimSpace(value)
	var namesPart, ip string
	if idx := strings.Index(value, ":["); idx >= 0 && strings.HasSuffix(value, "]") {
		namesPart = value[:idx]
		ip = value[idx+2 : len(value)-1]
	} else {
		idx := strings.LastIndex(value, ":")
		if idx <= 0 || idx == len(value)-1 {
			return nil, "", fmt.Errorf("invalid host %q: expected hostname:ip", value)
		}
		namesPart = value[:idx]
		ip = value[idx+1:]
	}
	ip = strings.TrimSpace(ip)
	rawNames := strings.Split(namesPart, ",")
	names := make([]string, 0, len(rawNames))
	for _, name := range rawNames {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, "", fmt.Errorf("invalid host %q: expected hostname:ip", value)
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, "", fmt.Errorf("invalid host %q: expected hostname:ip", value)
	}
	return names, ip, nil
}

func parseContainerOverrides(c *cli.Context) (*types.ContainerOverrides, error) {
	cmds := c.StringSlice("cmd")
	args := c.StringSlice("arg")
	rawEnvs := c.StringSlice("env")
	dnsServers := c.StringSlice("dns")
	hostFlags := c.StringSlice("host")
	probePort := c.Int("probe")
	probeTimeout := c.Duration("probe-timeout")
	cpuMillicores := c.Int("cpu")
	memoryMB := c.Int("memory")
	enableInjectEnvd := c.Bool("enable-inject-envd")
	kernelCmdline := c.StringSlice("kernel-cmdline-append")
	user := strings.TrimSpace(c.String("user"))

	if len(cmds) == 0 && len(args) == 0 && len(rawEnvs) == 0 && len(dnsServers) == 0 && len(hostFlags) == 0 && probePort == 0 && !c.IsSet("cpu") && !c.IsSet("memory") && !enableInjectEnvd && len(kernelCmdline) == 0 && user == "" {
		return nil, nil
	}

	overrides := &types.ContainerOverrides{}
	if len(cmds) > 0 {
		overrides.Command = cmds
	}
	if len(args) > 0 {
		overrides.Args = args
	}
	for _, kv := range rawEnvs {
		idx := strings.IndexByte(kv, '=')
		if idx < 0 {
			return nil, fmt.Errorf("invalid env %q: expected KEY=VALUE format", kv)
		}
		overrides.Envs = append(overrides.Envs, &types.KeyValue{
			Key:   kv[:idx],
			Value: kv[idx+1:],
		})
	}
	if len(dnsServers) > 0 {
		for _, dnsServer := range dnsServers {
			if dnsServer == "" || net.ParseIP(dnsServer) == nil {
				return nil, fmt.Errorf("invalid dns server %q", dnsServer)
			}
		}
		overrides.DnsConfig = &types.DNSConfig{Servers: dnsServers}
	}
	hostAliases, err := parseHostAliasFlags(hostFlags)
	if err != nil {
		return nil, err
	}
	overrides.HostAliases = hostAliases
	if c.IsSet("cpu") || c.IsSet("memory") {
		overrides.Resources = &types.Resource{
			Cpu: fmt.Sprintf("%dm", cpuMillicores),
			Mem: fmt.Sprintf("%dMi", memoryMB),
		}
	}
	if probePort > 0 {
		timeoutMs := probeTimeout.Milliseconds()
		if timeoutMs <= 0 {
			return nil, fmt.Errorf("invalid probe-timeout %s: must be at least 1ms", probeTimeout)
		}
		if timeoutMs > math.MaxInt32 {
			return nil, fmt.Errorf("invalid probe-timeout %s: must not exceed %dms", probeTimeout, math.MaxInt32)
		}
		probePath := c.String("probe-path")
		if probePath == "" {
			probePath = "/health"
		}
		host := ""
		// FailureThreshold bounds the overall budget: the probe gives up after
		// timeout/period failed attempts. Keep the period fixed so changing the
		// timeout only changes how long a slow guest may take to come up.
		const probePeriodMs = int32(100)
		overrides.Probe = &types.Probe{
			ProbeHandler: &types.ProbeHandler{
				HttpGet: &types.HTTPGetAction{
					Path: &probePath,
					Port: int32(probePort),
					Host: &host,
				},
			},
			TimeoutMs:        int32(timeoutMs),
			PeriodMs:         probePeriodMs,
			FailureThreshold: int32((timeoutMs + int64(probePeriodMs) - 1) / int64(probePeriodMs)),
			SuccessThreshold: 1,
			ProbeTimeoutMs:   300,
		}
	}
	if user != "" {
		securityContext, err := templatecenter.ParseTemplateUser(user)
		if err != nil {
			return nil, err
		}
		overrides.SecurityContext = securityContext
	}
	if enableInjectEnvd {
		if overrides.Annotations == nil {
			overrides.Annotations = map[string]string{}
		}
		overrides.Annotations[constants.CubeAnnotationsInjectEnvd] = constants.CubeAnnotationsInjectEnvdOptIn
	}
	if len(kernelCmdline) > 0 {
		if overrides.Annotations == nil {
			overrides.Annotations = map[string]string{}
		}
		raw, err := jsoniter.Marshal(kernelCmdline)
		if err != nil {
			return nil, fmt.Errorf("marshal kernel cmdline append failed: %w", err)
		}
		// Validate here so bad params fail at submit time, not at build time.
		filtered, err := kernelcmdline.Validate(string(raw))
		if err != nil {
			return nil, err
		}
		if filtered != "" {
			overrides.Annotations[constants.CubeAnnotationVMKernelCmdlineAppend] = filtered
		}
	}
	return overrides, nil
}
