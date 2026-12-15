// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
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
			Name:   "initial-allow-out",
			Hidden: true,
			Usage:  "render the one-click installer's initial allow list offline",
			Flags: []cli.Flag{
				cli.StringFlag{Name: "defaults", Required: true},
				cli.StringFlag{Name: "legacy"},
				cli.StringFlag{Name: "allow"},
			},
			Action: func(c *cli.Context) error {
				allow, err := initialAllowOut(c.String("defaults"), c.String("legacy"), c.String("allow"))
				if err == nil {
					fmt.Println(allow)
				}
				return err
			},
		},
		{
			Name:   "get",
			Usage:  "show the desired global egress policy and per-node convergence status",
			Flags:  []cli.Flag{cli.BoolFlag{Name: "json", Usage: "print raw json response"}},
			Action: globalEgressGetAction,
		},
		{
			Name:  "set",
			Usage: "update global egress; each supplied list replaces the entire list, omitted fields are preserved",
			Flags: []cli.Flag{
				cli.StringFlag{Name: "file, f", Usage: "JSON or YAML spec file; supplied lists replace existing lists"},
				cli.StringFlag{Name: "deny-enabled", Usage: "enable or disable global egress deny rules (true|false)"},
				cli.StringSliceFlag{Name: "deny", Usage: "replace all deny_out CIDRs (repeat for each entry to keep)"},
				cli.BoolFlag{Name: "clear-deny", Usage: "explicitly replace deny_out with an empty list"},
				cli.StringSliceFlag{Name: "allow", Usage: "replace all allow_out targets, including DNS (repeat for each entry to keep)"},
				cli.BoolFlag{Name: "clear-allow", Usage: "explicitly replace allow_out with an empty list"},
				cli.StringFlag{Name: "revision", Usage: "expected current revision for optimistic concurrency check (409 on mismatch)"},
				cli.StringFlag{Name: "operator", Value: "cli", Usage: "operator recorded in audit history"},
				cli.BoolFlag{Name: "json", Usage: "print raw json response"},
			},
			Action: globalEgressSetAction,
		},
	},
}

// initialAllowOut reads local Cubelet YAML before stopping the previous install.
// Only the old file can contribute operator CIDRs. DNS can come from either
// file: existing guests and newly created guests may use different resolvers.
func initialAllowOut(defaults, legacy, previous string) (string, error) {
	var allow []string
	add := func(target string) {
		if target = strings.TrimSpace(target); target != "" && !slices.Contains(allow, target) {
			allow = append(allow, target)
		}
	}
	for _, target := range strings.Split(previous, ",") {
		add(target)
	}
	for _, path := range []string{legacy, defaults} {
		if path == "" {
			continue
		}
		var cfg struct {
			Common struct {
				Operator []string `yaml:"operator_allow_out"`
				DNS      []string `yaml:"default_dns_servers"`
			} `yaml:"common"`
		}
		data, err := os.ReadFile(path)
		if err == nil {
			err = yaml.Unmarshal(data, &cfg)
		}
		if err != nil {
			if path == legacy && !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("read legacy Cubelet policy %s: %w", path, err)
			}
			fmt.Fprintf(os.Stderr, "WARNING: %v; check global allow_out manually\n", err)
			continue
		}
		if path == legacy {
			for _, cidr := range cfg.Common.Operator {
				if strings.TrimSpace(cidr) == "" {
					continue
				}
				if _, err := globalegress.ValidateDenyTarget(cidr); err != nil {
					return "", fmt.Errorf("invalid legacy common.operator_allow_out %q: %w", cidr, err)
				}
				add(cidr)
			}
		}
		foundDNS := false
		for _, server := range cfg.Common.DNS {
			ip, err := netip.ParseAddr(strings.TrimSpace(server))
			if err == nil && ip.Is4() {
				foundDNS = true
				add(ip.String() + ":53:udp")
				add(ip.String() + ":53:tcp")
			}
		}
		if !foundDNS {
			fmt.Fprintf(os.Stderr, "WARNING: no IPv4 DNS servers in %s; check global allow_out manually\n", path)
		}
	}
	spec, err := globalegress.NormalizeSpec(globalegress.Spec{AllowOut: allow})
	if err != nil {
		return "", err
	}
	return strings.Join(spec.AllowOut, ","), nil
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
	next, err := fullReq.SpecInput.ValidateAndNormalize()
	if err != nil {
		return err
	}
	warnGlobalEgressChanges(current.Spec, next)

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

func warnGlobalEgressChanges(current, next globalegress.Spec) {
	if slices.Contains(next.AllowOut, "0.0.0.0/0") {
		fmt.Fprintln(os.Stderr, "WARNING: allow_out contains 0.0.0.0/0; all sandboxes can reach all IPv4 destinations regardless of global deny, allow_internet_access=false, sandbox deny_out or L7 proxy rules.")
	}
	if slices.Contains(next.DenyOut, "0.0.0.0/0") {
		fmt.Fprintln(os.Stderr, "WARNING: deny_out contains 0.0.0.0/0; when enabled, it denies all IPv4 destinations except exemptions.")
	}
	var removed []string
	for _, raw := range current.AllowOut {
		target, err := globalegress.ParseAllowTarget(raw)
		if err == nil && target.Port == 53 && !slices.Contains(next.AllowOut, target.Canonical) {
			removed = append(removed, target.Canonical)
		}
	}
	if len(removed) != 0 {
		fmt.Fprintf(os.Stderr, "WARNING: replacing the entire allow_out list removes DNS entries: %s. DNS resolution may fail.\n", strings.Join(removed, ", "))
	}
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
	enabled := current.Spec.DenyEnabled
	if overrides.DenyEnabled != nil {
		enabled = *overrides.DenyEnabled
	}
	deny := append([]string{}, current.Spec.DenyOut...)
	if overrides.DenyOut != nil {
		deny = append([]string{}, (*overrides.DenyOut)...)
	}
	allow := append([]string{}, current.Spec.AllowOut...)
	if overrides.AllowOut != nil {
		allow = append([]string{}, (*overrides.AllowOut)...)
	}
	return model.GlobalEgressReplaceRequest{
		Revision: &rev,
		SpecInput: globalegress.SpecInput{
			DenyEnabled: &enabled,
			DenyOut:     &deny,
			AllowOut:    &allow,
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
	hasInline := c.IsSet("deny-enabled") ||
		len(c.StringSlice("deny")) > 0 ||
		c.Bool("clear-deny") ||
		len(c.StringSlice("allow")) > 0 ||
		c.Bool("clear-allow")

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
		if req.DenyEnabled == nil && req.DenyOut == nil && req.AllowOut == nil {
			return req, errors.New("spec file requires deny_enabled, deny_out or allow_out")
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

		if c.IsSet("deny-enabled") {
			v := strings.TrimSpace(c.String("deny-enabled"))
			b, err := strconv.ParseBool(v)
			if err != nil {
				return req, fmt.Errorf("invalid --deny-enabled %q: %w", v, err)
			}
			req.DenyEnabled = &b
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
	fmt.Printf("deny_enabled: %t  revision: %d  updated_by: %s\n", policy.Spec.DenyEnabled, policy.Revision, policy.UpdatedBy)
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
