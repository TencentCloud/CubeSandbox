// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/goccy/go-yaml"
	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/urfave/cli"
)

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
			Usage: "update the global egress policy via PUT (from --file or inline flags)",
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
	u := buildURL(c, "/internal/v1/cluster/network/global-egress-policy?requestID="+url.QueryEscape(uuid.New().String()))
	var view model.GlobalEgressView
	if err := doReq(c, u, http.MethodGet, nil, &view); err != nil {
		return err
	}
	return renderGlobalEgressView(c, &view)
}

func globalEgressSetAction(c *cli.Context) error {
	if err := setupClient(c); err != nil {
		return err
	}
	req, err := buildGlobalEgressSetRequest(c)
	if err != nil {
		return err
	}
	data, _ := json.Marshal(req)
	q := url.Values{}
	q.Set("requestID", uuid.New().String())
	q.Set("operator", c.String("operator"))
	u := buildURL(c, "/internal/v1/cluster/network/global-egress-policy?"+q.Encode())

	var view model.GlobalEgressView
	if err := doReq(c, u, http.MethodPut, data, &view); err != nil {
		return err
	}
	return renderGlobalEgressView(c, &view)
}

func parseStrictReplaceSpec(raw []byte) (model.GlobalEgressReplaceRequest, error) {
	var req model.GlobalEgressReplaceRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err == nil {
		// Ensure no trailing non-whitespace tokens remain.
		if err := dec.Decode(&struct{}{}); err == io.EOF {
			return req, nil
		}
	}
	req = model.GlobalEgressReplaceRequest{}
	if err := yaml.UnmarshalWithOptions(raw, &req, yaml.Strict()); err != nil {
		return model.GlobalEgressReplaceRequest{}, fmt.Errorf("strict JSON/YAML decode failed (note: pass a spec object with enabled/deny_out/allow_out, not `get --json` output): %w", err)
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
			return req, errors.New("--file cannot be combined with inline spec flags (--enabled, --deny, --clear-deny, --allow, --clear-allow, --auto-allow-default-dns, --auto-deny-node-local)")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return req, fmt.Errorf("read file %s: %w", path, err)
		}
		req, err = parseStrictReplaceSpec(raw)
		if err != nil {
			return req, fmt.Errorf("parse spec file %s: %w", path, err)
		}
	} else {
		if !hasInline {
			return req, errors.New("set requires --file <spec> or at least one inline flag (--enabled, --deny, --clear-deny, --allow, --clear-allow, --auto-allow-default-dns, --auto-deny-node-local)")
		}
		deny := c.StringSlice("deny")
		clearDeny := c.Bool("clear-deny")
		if len(deny) > 0 && clearDeny {
			return req, errors.New("--clear-deny cannot be combined with --deny")
		}
		if clearDeny {
			empty := []string{}
			req.DenyOut = &empty
		} else if len(deny) > 0 {
			denyCopy := append([]string(nil), deny...)
			req.DenyOut = &denyCopy
		}

		allow := c.StringSlice("allow")
		clearAllow := c.Bool("clear-allow")
		if len(allow) > 0 && clearAllow {
			return req, errors.New("--clear-allow cannot be combined with --allow")
		}
		if clearAllow {
			empty := []string{}
			req.AllowOut = &empty
		} else if len(allow) > 0 {
			allowCopy := append([]string(nil), allow...)
			req.AllowOut = &allowCopy
		}

		if v := strings.TrimSpace(c.String("enabled")); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return req, fmt.Errorf("invalid --enabled %q: %w", v, err)
			}
			req.Enabled = &b
		}
		if v := strings.TrimSpace(c.String("auto-allow-default-dns")); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return req, fmt.Errorf("invalid --auto-allow-default-dns %q: %w", v, err)
			}
			req.AutoAllowDefaultDNS = &b
		}
		if v := strings.TrimSpace(c.String("auto-deny-node-local")); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return req, fmt.Errorf("invalid --auto-deny-node-local %q: %w", v, err)
			}
			req.AutoDenyNodeLocal = &b
		}
	}

	if v := strings.TrimSpace(c.String("revision")); v != "" {
		rev, err := strconv.ParseInt(v, 10, 64)
		if err != nil || rev < 0 {
			return req, fmt.Errorf("invalid --revision %q: expected non-negative integer", v)
		}
		req.Revision = &rev
	}
	return req, nil
}

func renderGlobalEgressView(c *cli.Context, view *model.GlobalEgressView) error {
	if c.Bool("json") {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(view)
	}
	printGlobalEgressView(view)
	return nil
}

func printGlobalEgressView(v *model.GlobalEgressView) {
	fmt.Printf("enabled: %t  revision: %d  source: %s  updated_by: %s\n",
		v.Spec.Enabled, v.Revision, v.Source, v.UpdatedBy)
	fmt.Printf("auto_allow_default_dns: %t  auto_deny_node_local: %t\n",
		v.Spec.AutoAllowDefaultDNS, v.Spec.AutoDenyNodeLocal)
	fmt.Printf("deny_out (%d): %s\n", len(v.Spec.DenyOut), strings.Join(v.Spec.DenyOut, ", "))
	fmt.Printf("allow_out (%d): %s\n", len(v.Spec.AllowOut), strings.Join(v.Spec.AllowOut, ", "))
	fmt.Printf("nodes: synced=%d drifted=%d unknown=%d\n", v.SyncedCount, v.DriftedCount, v.UnknownCount)
	if len(v.Nodes) > 0 {
		w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "NODE\tIP\tSTATUS\tREV\tDENY\tALLOW\tERROR")
		for _, n := range v.Nodes {
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%d\t%s\n",
				n.NodeID, n.HostIP, n.Status, n.AppliedRevision, n.DenyCount, n.AllowCount, n.LastError)
		}
		_ = w.Flush()
	}
}
