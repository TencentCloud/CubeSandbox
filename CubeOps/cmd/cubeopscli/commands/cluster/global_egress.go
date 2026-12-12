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
			Name:  "allow",
			Usage: "add or remove global_allow_out exemptions (CIDRs or <ip>:<port>:tcp|udp, <ip>:icmp)",
			Subcommands: []cli.Command{
				{
					Name:      "add",
					ArgsUsage: "<target...>",
					Flags:     globalEgressWriteFlags(),
					Action:    globalEgressPatchListAction("add_allow"),
				},
				{
					Name:      "remove",
					Aliases:   []string{"rm", "del"},
					ArgsUsage: "<target...>",
					Flags:     globalEgressWriteFlags(),
					Action:    globalEgressPatchListAction("remove_allow"),
				},
			},
		},
		{
			Name:  "deny",
			Usage: "add or remove global_deny_out IPv4 CIDRs",
			Subcommands: []cli.Command{
				{
					Name:      "add",
					ArgsUsage: "<cidr...>",
					Flags:     globalEgressWriteFlags(),
					Action:    globalEgressPatchListAction("add_deny"),
				},
				{
					Name:      "remove",
					Aliases:   []string{"rm", "del"},
					ArgsUsage: "<cidr...>",
					Flags:     globalEgressWriteFlags(),
					Action:    globalEgressPatchListAction("remove_deny"),
				},
			},
		},
		{
			Name:  "patch",
			Usage: "incrementally update global egress lists and/or auto flags without replacing the whole policy",
			Flags: append(globalEgressWriteFlags(),
				cli.StringSliceFlag{Name: "add-deny", Usage: "IPv4 CIDR to add to deny_out (repeatable)"},
				cli.StringSliceFlag{Name: "remove-deny", Usage: "IPv4 CIDR to remove from deny_out (repeatable)"},
				cli.StringSliceFlag{Name: "add-allow", Usage: "target to add to allow_out (repeatable)"},
				cli.StringSliceFlag{Name: "remove-allow", Usage: "target to remove from allow_out (repeatable)"},
				cli.StringFlag{Name: "auto-allow-default-dns", Usage: "true or false"},
				cli.StringFlag{Name: "auto-deny-node-local", Usage: "true or false"},
			),
			Action: globalEgressPatchAction,
		},
		{
			Name:  "set",
			Usage: "replace the entire cluster global egress policy from flags or a JSON/YAML file",
			Flags: append(globalEgressWriteFlags(),
				cli.StringFlag{Name: "file, f", Usage: "path to JSON or YAML spec file"},
				cli.StringSliceFlag{Name: "deny", Usage: "IPv4 CIDR to deny (repeatable)"},
				cli.BoolFlag{Name: "clear-deny", Usage: "explicitly replace deny_out with an empty list (required when omitting --deny)"},
				cli.StringSliceFlag{Name: "allow", Usage: "IPv4 CIDR or <ip>:<port>:tcp|udp / <ip>:icmp to allow (repeatable)"},
				cli.StringFlag{Name: "auto-allow-default-dns", Usage: "true or false"},
				cli.StringFlag{Name: "auto-deny-node-local", Usage: "true or false"},
			),
			Action: globalEgressSetAction,
		},
		{
			Name:   "reset-defaults",
			Usage:  "reset global egress policy to built-in RFC 6890 defaults",
			Flags:  globalEgressWriteFlags(),
			Action: globalEgressResetAction,
		},
		{
			Name:  "history",
			Usage: "show global egress policy audit history",
			Flags: []cli.Flag{
				cli.IntFlag{Name: "limit", Value: 20, Usage: "max audit entries"},
				cli.BoolFlag{Name: "json", Usage: "print raw json response"},
			},
			Action: globalEgressHistoryAction,
		},
	},
}

func globalEgressWriteFlags() []cli.Flag {
	return []cli.Flag{
		cli.StringFlag{Name: "operator", Value: "cli", Usage: "operator name recorded in the audit"},
		cli.BoolFlag{Name: "json", Usage: "print raw json response"},
	}
}

func globalEgressGetAction(c *cli.Context) error {
	if err := setupClient(c); err != nil {
		return err
	}
	u := buildURL(c, "/internal/v1/cluster/network/global-egress-policy?requestID="+uuid.New().String())
	var view model.GlobalEgressView
	if err := doReq(c, u, http.MethodGet, nil, &view); err != nil {
		return err
	}
	if c.Bool("json") {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(&view)
	}
	printGlobalEgressView(&view)
	return nil
}

func globalEgressPatchListAction(mode string) cli.ActionFunc {
	return func(c *cli.Context) error {
		if err := setupClient(c); err != nil {
			return err
		}
		if c.NArg() == 0 {
			return errors.New("expected at least one target argument")
		}
		args := append([]string(nil), c.Args()...)
		var patch model.GlobalEgressPatchRequest
		switch mode {
		case "add_allow":
			patch.AddAllowOut = args
		case "remove_allow":
			patch.RemoveAllowOut = args
		case "add_deny":
			patch.AddDenyOut = args
		case "remove_deny":
			patch.RemoveDenyOut = args
		}
		data, _ := json.Marshal(patch)
		q := url.Values{}
		q.Set("requestID", uuid.New().String())
		q.Set("operator", c.String("operator"))
		u := buildURL(c, "/internal/v1/cluster/network/global-egress-policy?"+q.Encode())

		var out struct {
			View        model.GlobalEgressView        `json:"view"`
			Propagation model.GlobalEgressPropagation `json:"propagation"`
		}
		if err := doReq(c, u, http.MethodPatch, data, &out); err != nil {
			return err
		}
		return renderGlobalEgressMutation(c, &out.View, &out.Propagation)
	}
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
		return model.GlobalEgressReplaceRequest{}, fmt.Errorf("strict JSON/YAML decode failed (note: pass a spec object with deny_out/allow_out, not `get --json` output): %w", err)
	}
	return req, nil
}

func globalEgressPatchAction(c *cli.Context) error {
	if err := setupClient(c); err != nil {
		return err
	}
	var patch model.GlobalEgressPatchRequest
	patch.AddDenyOut = c.StringSlice("add-deny")
	patch.RemoveDenyOut = c.StringSlice("remove-deny")
	patch.AddAllowOut = c.StringSlice("add-allow")
	patch.RemoveAllowOut = c.StringSlice("remove-allow")
	if v := strings.TrimSpace(c.String("auto-allow-default-dns")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid --auto-allow-default-dns %q: %w", v, err)
		}
		patch.AutoAllowDefaultDNS = &b
	}
	if v := strings.TrimSpace(c.String("auto-deny-node-local")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid --auto-deny-node-local %q: %w", v, err)
		}
		patch.AutoDenyNodeLocal = &b
	}
	if len(patch.AddDenyOut) == 0 && len(patch.RemoveDenyOut) == 0 &&
		len(patch.AddAllowOut) == 0 && len(patch.RemoveAllowOut) == 0 &&
		patch.AutoAllowDefaultDNS == nil && patch.AutoDenyNodeLocal == nil {
		return errors.New("patch requires at least one flag (--add-deny, --remove-deny, --add-allow, --remove-allow, --auto-allow-default-dns, or --auto-deny-node-local)")
	}
	data, _ := json.Marshal(patch)
	q := url.Values{}
	q.Set("requestID", uuid.New().String())
	q.Set("operator", c.String("operator"))
	u := buildURL(c, "/internal/v1/cluster/network/global-egress-policy?"+q.Encode())

	var out struct {
		View        model.GlobalEgressView        `json:"view"`
		Propagation model.GlobalEgressPropagation `json:"propagation"`
	}
	if err := doReq(c, u, http.MethodPatch, data, &out); err != nil {
		return err
	}
	return renderGlobalEgressMutation(c, &out.View, &out.Propagation)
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

	var out struct {
		View        model.GlobalEgressView        `json:"view"`
		Propagation model.GlobalEgressPropagation `json:"propagation"`
	}
	if err := doReq(c, u, http.MethodPut, data, &out); err != nil {
		return err
	}
	return renderGlobalEgressMutation(c, &out.View, &out.Propagation)
}

func buildGlobalEgressSetRequest(c *cli.Context) (model.GlobalEgressReplaceRequest, error) {
	path := strings.TrimSpace(c.String("file"))
	hasInline := len(c.StringSlice("deny")) > 0 ||
		len(c.StringSlice("allow")) > 0 ||
		c.Bool("clear-deny") ||
		strings.TrimSpace(c.String("auto-allow-default-dns")) != "" ||
		strings.TrimSpace(c.String("auto-deny-node-local")) != ""

	var req model.GlobalEgressReplaceRequest
	if path != "" {
		if hasInline {
			return req, errors.New("--file cannot be combined with inline flags (--deny, --clear-deny, --allow, --auto-allow-default-dns, --auto-deny-node-local)")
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
		deny := c.StringSlice("deny")
		clearDeny := c.Bool("clear-deny")
		if len(deny) > 0 && clearDeny {
			return req, errors.New("--clear-deny cannot be combined with --deny")
		}
		if len(deny) == 0 && !clearDeny {
			return req, errors.New("refusing to clear deny_out implicitly: pass --deny <cidr>, --clear-deny, --file <spec>, or use `patch` to toggle flags")
		}
		if clearDeny {
			empty := []string{}
			req.DenyOut = &empty
		} else {
			denyCopy := append([]string(nil), deny...)
			req.DenyOut = &denyCopy
		}
		if c.IsSet("allow") {
			allowCopy := append([]string(nil), c.StringSlice("allow")...)
			req.AllowOut = &allowCopy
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
	return req, nil
}

func globalEgressResetAction(c *cli.Context) error {
	if err := setupClient(c); err != nil {
		return err
	}
	q := url.Values{}
	q.Set("requestID", uuid.New().String())
	q.Set("operator", c.String("operator"))
	u := buildURL(c, "/internal/v1/cluster/network/global-egress-policy/reset-defaults?"+q.Encode())

	var out struct {
		View        model.GlobalEgressView        `json:"view"`
		Propagation model.GlobalEgressPropagation `json:"propagation"`
	}
	if err := doReq(c, u, http.MethodPost, nil, &out); err != nil {
		return err
	}
	return renderGlobalEgressMutation(c, &out.View, &out.Propagation)
}

func globalEgressHistoryAction(c *cli.Context) error {
	if err := setupClient(c); err != nil {
		return err
	}
	q := url.Values{}
	q.Set("requestID", uuid.New().String())
	q.Set("limit", strconv.Itoa(c.Int("limit")))
	u := buildURL(c, "/internal/v1/cluster/network/global-egress-policy/history?"+q.Encode())

	var entries []model.GlobalEgressHistoryEntry
	if err := doReq(c, u, http.MethodGet, nil, &entries); err != nil {
		return err
	}
	if c.Bool("json") {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(entries)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "TIME\tTYPE\tOPERATOR\tDETAIL")
	for _, e := range entries {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", e.CreatedAt.Format("2006-01-02T15:04:05Z07:00"), e.Type, e.Operator, e.Detail)
	}
	return w.Flush()
}

func renderGlobalEgressMutation(c *cli.Context, view *model.GlobalEgressView, prop *model.GlobalEgressPropagation) error {
	if c.Bool("json") {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"view": view, "propagation": prop})
	}
	printGlobalEgressView(view)
	fmt.Printf("propagation: total=%d pushed=%d failed=%d skipped=%d\n",
		prop.Total, prop.Pushed, prop.Failed, prop.Skipped)
	return nil
}

func printGlobalEgressView(v *model.GlobalEgressView) {
	fmt.Printf("revision: %d  source: %s  updated_by: %s\n", v.Revision, v.Source, v.UpdatedBy)
	fmt.Printf("spec_hash: %s\n", v.SpecHash)
	fmt.Printf("auto_allow_default_dns: %t  auto_deny_node_local: %t\n",
		v.Spec.AutoAllowDefaultDNS, v.Spec.AutoDenyNodeLocal)
	fmt.Printf("deny_out (%d): %s\n", len(v.Spec.DenyOut), strings.Join(v.Spec.DenyOut, ", "))
	fmt.Printf("allow_out (%d): %s\n", len(v.Spec.AllowOut), strings.Join(v.Spec.AllowOut, ", "))
	fmt.Printf("nodes: synced=%d drifted=%d unknown=%d\n", v.SyncedCount, v.DriftedCount, v.UnknownCount)
	if len(v.Nodes) > 0 {
		w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "NODE\tIP\tSTATUS\tDENY\tALLOW\tERROR")
		for _, n := range v.Nodes {
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%s\n",
				n.NodeID, n.HostIP, n.Status, n.DenyCount, n.AllowCount, n.LastError)
		}
		_ = w.Flush()
	}
}
