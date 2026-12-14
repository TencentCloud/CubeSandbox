// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/tencentcloud/CubeSandbox/pkgs/globalegress"
	"github.com/urfave/cli"
)

type globalEgressNodeConvergence struct {
	NodeID          string `json:"node_id"`
	HostIP          string `json:"host_ip"`
	Status          string `json:"status"` // synced | drifted | unknown
	AppliedRevision int64  `json:"applied_revision"`
	DenyCount       int    `json:"deny_count"`
	AllowCount      int    `json:"allow_count"`
	LastError       string `json:"last_error,omitempty"`
}

type globalEgressGetView struct {
	Spec         globalegress.Spec             `json:"spec"`
	Revision     int64                         `json:"revision"`
	UpdatedBy    string                        `json:"updated_by,omitempty"`
	UpdatedAt    time.Time                     `json:"updated_at"`
	SyncedCount  int                           `json:"synced_count"`
	DriftedCount int                           `json:"drifted_count"`
	UnknownCount int                           `json:"unknown_count"`
	Nodes        []globalEgressNodeConvergence `json:"nodes"`
}

var globalEgressCommand = cli.Command{
	Name:    "global-egress",
	Aliases: []string{"globalegress"},
	Usage:   "inspect and manage the cluster-wide platform global egress policy",
	Subcommands: []cli.Command{
		{
			Name:   "get",
			Usage:  "show the desired global egress policy and per-node convergence status",
			Flags:  []cli.Flag{cli.BoolFlag{Name: "json", Usage: "print raw json response"}},
			Action: globalEgressGetAction,
		},
		{
			Name:  "set",
			Usage: "update the global egress policy via read-modify-write PUT (from --file or inline flags)",
			Flags: []cli.Flag{
				cli.StringFlag{Name: "file, f", Usage: "path to JSON or YAML spec file"},
				cli.StringFlag{Name: "enabled", Usage: "enable or disable global egress enforcement (true|false)"},
				cli.StringSliceFlag{Name: "deny", Usage: "replace deny_out CIDR list (repeatable)"},
				cli.BoolFlag{Name: "clear-deny", Usage: "explicitly replace deny_out with an empty list"},
				cli.StringSliceFlag{Name: "allow", Usage: "replace allow_out target list (repeatable)"},
				cli.BoolFlag{Name: "clear-allow", Usage: "explicitly replace allow_out with an empty list"},
				cli.StringFlag{Name: "auto-allow-default-dns", Usage: "true|false"},
				cli.StringFlag{Name: "auto-deny-node-local", Usage: "true|false"},
				cli.StringFlag{Name: "revision", Usage: "expected current revision for optimistic concurrency check (409 on mismatch)"},
				cli.StringFlag{Name: "operator", Value: "cli", Usage: "operator recorded in audit history"},
				cli.BoolFlag{Name: "json", Usage: "print raw json response"},
			},
			Action: globalEgressSetAction,
		},
	},
}

func globalEgressGetAction(c *cli.Context) error {
	if err := setupClient(c); err != nil {
		return err
	}
	reqID := url.QueryEscape(uuid.New().String())
	var policy model.GlobalEgressPolicy
	if err := doReq(c, buildURL(c, "/internal/v1/cluster/network/global-egress-policy?requestID="+reqID), http.MethodGet, nil, &policy); err != nil {
		return err
	}
	var nodes []*model.SchedulerNode
	if err := doReq(c, buildURL(c, "/internal/v1/nodes?requestID="+reqID), http.MethodGet, nil, &nodes); err != nil {
		return err
	}
	view := buildGlobalEgressGetView(&policy, nodes)
	return renderGlobalEgress(c, &policy, view)
}

func globalEgressSetAction(c *cli.Context) error {
	if err := setupClient(c); err != nil {
		return err
	}
	overrides, err := buildGlobalEgressSetRequest(c)
	if err != nil {
		return err
	}

	reqID := url.QueryEscape(uuid.New().String())
	var current model.GlobalEgressPolicy
	if err := doReq(c, buildURL(c, "/internal/v1/cluster/network/global-egress-policy?requestID="+reqID), http.MethodGet, nil, &current); err != nil {
		return err
	}
	fullReq := mergeGlobalEgressReplaceRequest(&current, overrides)

	data, _ := json.Marshal(fullReq)
	q := url.Values{}
	q.Set("requestID", uuid.New().String())
	q.Set("operator", c.String("operator"))
	u := buildURL(c, "/internal/v1/cluster/network/global-egress-policy?"+q.Encode())
	var updated model.GlobalEgressPolicy
	if err := doReq(c, u, http.MethodPut, data, &updated); err != nil {
		return err
	}
	return renderGlobalEgress(c, &updated, nil)
}

func buildGlobalEgressGetView(policy *model.GlobalEgressPolicy, nodes []*model.SchedulerNode) *globalEgressGetView {
	sorted := make([]*model.SchedulerNode, 0, len(nodes))
	for _, n := range nodes {
		if n != nil {
			sorted = append(sorted, n)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID() < sorted[j].ID() })

	view := &globalEgressGetView{
		Spec:      policy.Spec,
		Revision:  policy.Revision,
		UpdatedBy: policy.UpdatedBy,
		UpdatedAt: policy.UpdatedAt,
		Nodes:     make([]globalEgressNodeConvergence, 0, len(sorted)),
	}
	for _, n := range sorted {
		st := globalEgressNodeConvergence{NodeID: n.ID(), HostIP: n.HostIP(), Status: "unknown"}
		if !n.GlobalEgress.IsZero() {
			st.AppliedRevision = n.GlobalEgress.AppliedRevision
			st.DenyCount = n.GlobalEgress.DenyCount
			st.AllowCount = n.GlobalEgress.AllowCount
			st.LastError = n.GlobalEgress.LastError
			if st.LastError == "" && st.AppliedRevision == policy.Revision {
				st.Status = "synced"
				view.SyncedCount++
			} else {
				st.Status = "drifted"
				view.DriftedCount++
			}
		} else {
			view.UnknownCount++
		}
		view.Nodes = append(view.Nodes, st)
	}
	return view
}

func mergeGlobalEgressReplaceRequest(current *model.GlobalEgressPolicy, overrides model.GlobalEgressReplaceRequest) model.GlobalEgressReplaceRequest {
	rev := current.Revision
	if overrides.Revision != nil {
		rev = *overrides.Revision
	}
	enabled := current.Spec.Enabled
	if overrides.Enabled != nil {
		enabled = *overrides.Enabled
	}
	deny := append([]string{}, current.Spec.DenyOut...)
	if overrides.DenyOut != nil {
		deny = append([]string{}, (*overrides.DenyOut)...)
	}
	allow := append([]string{}, current.Spec.AllowOut...)
	if overrides.AllowOut != nil {
		allow = append([]string{}, (*overrides.AllowOut)...)
	}
	autoDNS := current.Spec.AutoAllowDefaultDNS
	if overrides.AutoAllowDefaultDNS != nil {
		autoDNS = *overrides.AutoAllowDefaultDNS
	}
	autoNodeLocal := current.Spec.AutoDenyNodeLocal
	if overrides.AutoDenyNodeLocal != nil {
		autoNodeLocal = *overrides.AutoDenyNodeLocal
	}
	return model.GlobalEgressReplaceRequest{
		Revision: &rev,
		SpecInput: globalegress.SpecInput{
			Enabled:             &enabled,
			DenyOut:             &deny,
			AllowOut:            &allow,
			AutoAllowDefaultDNS: &autoDNS,
			AutoDenyNodeLocal:   &autoNodeLocal,
		},
	}
}

func parseSpecFile(raw []byte) (model.GlobalEgressReplaceRequest, error) {
	jsonBytes, err := yaml.YAMLToJSON(raw)
	if err != nil {
		return model.GlobalEgressReplaceRequest{}, err
	}
	var req model.GlobalEgressReplaceRequest
	dec := json.NewDecoder(bytes.NewReader(jsonBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return model.GlobalEgressReplaceRequest{}, err
	}
	return req, nil
}

func buildGlobalEgressSetRequest(c *cli.Context) (model.GlobalEgressReplaceRequest, error) {
	path := strings.TrimSpace(c.String("file"))
	hasInline := strings.TrimSpace(c.String("enabled")) != "" ||
		len(c.StringSlice("deny")) > 0 ||
		c.Bool("clear-deny") ||
		len(c.StringSlice("allow")) > 0 ||
		c.Bool("clear-allow") ||
		strings.TrimSpace(c.String("auto-allow-default-dns")) != "" ||
		strings.TrimSpace(c.String("auto-deny-node-local")) != ""

	var req model.GlobalEgressReplaceRequest
	if path != "" {
		if hasInline {
			return req, errors.New("--file cannot be combined with inline spec flags")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return req, fmt.Errorf("read file %s: %w", path, err)
		}
		req, err = parseSpecFile(raw)
		if err != nil {
			return req, fmt.Errorf("parse spec file %s: %w", path, err)
		}
	} else {
		if !hasInline {
			return req, errors.New("set requires --file <spec> or at least one inline flag")
		}
		if deny := c.StringSlice("deny"); len(deny) > 0 && c.Bool("clear-deny") {
			return req, errors.New("--clear-deny cannot be combined with --deny")
		} else if c.Bool("clear-deny") {
			empty := []string{}
			req.DenyOut = &empty
		} else if len(deny) > 0 {
			cp := append([]string(nil), deny...)
			req.DenyOut = &cp
		}

		if allow := c.StringSlice("allow"); len(allow) > 0 && c.Bool("clear-allow") {
			return req, errors.New("--clear-allow cannot be combined with --allow")
		} else if c.Bool("clear-allow") {
			empty := []string{}
			req.AllowOut = &empty
		} else if len(allow) > 0 {
			cp := append([]string(nil), allow...)
			req.AllowOut = &cp
		}

		for _, flag := range []struct {
			name string
			dst  **bool
		}{
			{"enabled", &req.Enabled},
			{"auto-allow-default-dns", &req.AutoAllowDefaultDNS},
			{"auto-deny-node-local", &req.AutoDenyNodeLocal},
		} {
			if v := strings.TrimSpace(c.String(flag.name)); v != "" {
				b, err := strconv.ParseBool(v)
				if err != nil {
					return req, fmt.Errorf("invalid --%s %q: %w", flag.name, v, err)
				}
				*flag.dst = &b
			}
		}
	}

	if v := strings.TrimSpace(c.String("revision")); v != "" {
		rev, err := strconv.ParseInt(v, 10, 64)
		if err != nil || rev <= 0 {
			return req, fmt.Errorf("invalid --revision %q: expected positive integer", v)
		}
		req.Revision = &rev
	}
	return req, nil
}

func renderGlobalEgress(c *cli.Context, policy *model.GlobalEgressPolicy, view *globalEgressGetView) error {
	if c.Bool("json") {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if view != nil {
			return enc.Encode(view)
		}
		return enc.Encode(policy)
	}
	fmt.Printf("enabled: %t  revision: %d  updated_by: %s\n", policy.Spec.Enabled, policy.Revision, policy.UpdatedBy)
	fmt.Printf("auto_allow_default_dns: %t  auto_deny_node_local: %t\n", policy.Spec.AutoAllowDefaultDNS, policy.Spec.AutoDenyNodeLocal)
	fmt.Printf("deny_out (%d): %s\n", len(policy.Spec.DenyOut), strings.Join(policy.Spec.DenyOut, ", "))
	fmt.Printf("allow_out (%d): %s\n", len(policy.Spec.AllowOut), strings.Join(policy.Spec.AllowOut, ", "))
	if view != nil {
		fmt.Printf("nodes: synced=%d drifted=%d unknown=%d\n", view.SyncedCount, view.DriftedCount, view.UnknownCount)
		if len(view.Nodes) > 0 {
			w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "NODE\tIP\tSTATUS\tREV\tDENY\tALLOW\tERROR")
			for _, n := range view.Nodes {
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%d\t%s\n",
					n.NodeID, n.HostIP, n.Status, n.AppliedRevision, n.DenyCount, n.AllowCount, n.LastError)
			}
			_ = w.Flush()
		}
	}
	return nil
}
