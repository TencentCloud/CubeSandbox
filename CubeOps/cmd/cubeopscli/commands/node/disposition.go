// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"

	"github.com/google/uuid"
	"github.com/urfave/cli"
)

func init() {
	NodeCommand.Subcommands = append(NodeCommand.Subcommands, dispositionCommands...)
}

var dispositionCommands = []cli.Command{
	{
		Name:      "status",
		Usage:     "show node disposition and recovery readiness",
		ArgsUsage: "<node-id>",
		Flags:     []cli.Flag{cli.BoolFlag{Name: "json", Usage: "print raw json"}},
		Action:    dispositionStatusAction,
	},
	{
		Name:      "recover",
		Usage:     "finish recovering a node that came back (clears disposition)",
		ArgsUsage: "<node-id>",
		Flags: []cli.Flag{
			cli.BoolFlag{Name: "keep-exited", Usage: "keep every no_restart sandbox instead of deleting them"},
			cli.BoolFlag{Name: "force", Usage: "also delete Running no_restart sandboxes (default: skip them)"},
			cli.BoolFlag{Name: "json", Usage: "print raw json"},
		},
		Action: dispositionRecoverAction,
	},
	{
		Name:      "mark-down",
		Usage:     "confirm a cubelet_down node as down",
		ArgsUsage: "<node-id>",
		Flags: []cli.Flag{
			cli.BoolFlag{Name: "force", Usage: "create/override the down row even without a disposition row (mass-unreachable override)"},
			cli.BoolFlag{Name: "json", Usage: "print raw json"},
		},
		Action: dispositionMarkDownAction,
	},
	{
		Name:      "destroy-sandboxes",
		Usage:     "destroy sandboxes on a down node without contacting it",
		ArgsUsage: "<node-id>",
		Flags: []cli.Flag{
			cli.StringSliceFlag{Name: "group", Usage: "only this affected group (repeatable)"},
			cli.StringSliceFlag{Name: "sandbox", Usage: "only this sandbox id (repeatable)"},
			cli.BoolFlag{Name: "json", Usage: "print raw json"},
		},
		Action: dispositionDestroyAction,
	},
	{
		Name:      "evacuate",
		Usage:     "rebuild a lost node's restartable sandboxes on healthy peers",
		ArgsUsage: "<node-id>",
		Flags: []cli.Flag{
			cli.BoolFlag{Name: "confirm-host-down", Usage: "confirm the host is powered off (required unless --dry-run)"},
			cli.BoolFlag{Name: "dry-run", Usage: "only print the plan"},
			cli.StringSliceFlag{Name: "sandbox", Usage: "only this sandbox id (repeatable)"},
			cli.BoolFlag{Name: "json", Usage: "print raw json"},
		},
		Action: dispositionEvacuateAction,
	},
}

func dispositionPrepare(c *cli.Context) (string, string, error) {
	if c.NArg() == 0 {
		return "", "", errors.New("node id is required")
	}
	serverList = getServerAddrs(c)
	if len(serverList) == 0 {
		return "", "", errors.New("no server addr")
	}
	host, err := pickHost()
	if err != nil {
		return "", "", err
	}
	return host, c.Args().First(), nil
}

func dispositionCall(c *cli.Context, method, host, path string, body interface{}, out interface{}) error {
	requestID := uuid.New().String()
	u := buildURL(host, fmt.Sprintf("%s?requestID=%s", path, requestID))
	return doHttpReq(c, u, method, requestID, marshalBody(body), out)
}

func printRaw(c *cli.Context, v interface{}) error {
	if c.Bool("json") {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	data, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(data))
	return nil
}

func dispositionStatusAction(c *cli.Context) error {
	host, nodeID, err := dispositionPrepare(c)
	if err != nil {
		return err
	}
	var rec map[string]any
	if err := dispositionCall(c, http.MethodGet, host, "/internal/v1/nodes/"+url.PathEscape(nodeID)+"/disposition", nil, &rec); err != nil {
		return err
	}
	var check map[string]any
	_ = dispositionCall(c, http.MethodGet, host, "/internal/v1/nodes/"+url.PathEscape(nodeID)+"/recovery-check", nil, &check)
	return printRaw(c, map[string]any{"disposition": rec, "recovery": check})
}

func dispositionRecoverAction(c *cli.Context) error {
	host, nodeID, err := dispositionPrepare(c)
	if err != nil {
		return err
	}
	var out map[string]any
	if err := dispositionCall(c, http.MethodPost, host, "/internal/v1/nodes/"+url.PathEscape(nodeID)+"/recovery",
		map[string]any{
			"keep_exited": c.Bool("keep-exited"),
			"force":       c.Bool("force"),
		}, &out); err != nil {
		return err
	}
	return printRaw(c, out)
}

func dispositionMarkDownAction(c *cli.Context) error {
	host, nodeID, err := dispositionPrepare(c)
	if err != nil {
		return err
	}
	var out map[string]any
	if err := dispositionCall(c, http.MethodPost, host, "/internal/v1/nodes/"+url.PathEscape(nodeID)+"/down",
		map[string]any{"force": c.Bool("force")}, &out); err != nil {
		return err
	}
	return printRaw(c, out)
}

func dispositionDestroyAction(c *cli.Context) error {
	host, nodeID, err := dispositionPrepare(c)
	if err != nil {
		return err
	}
	var out map[string]any
	if err := dispositionCall(c, http.MethodPost, host, "/internal/v1/nodes/"+url.PathEscape(nodeID)+"/sandboxes/destroy",
		map[string]any{"groups": c.StringSlice("group"), "sandbox_ids": c.StringSlice("sandbox")}, &out); err != nil {
		return err
	}
	return printRaw(c, out)
}

func dispositionEvacuateAction(c *cli.Context) error {
	host, nodeID, err := dispositionPrepare(c)
	if err != nil {
		return err
	}
	dryRun := c.Bool("dry-run")
	if !dryRun && !c.Bool("confirm-host-down") {
		return errors.New("--confirm-host-down is required unless --dry-run")
	}
	body := map[string]any{
		"dry_run":     dryRun,
		"sandbox_ids": c.StringSlice("sandbox"),
	}
	if !dryRun {
		body["confirm_node_id"] = nodeID
	}
	var out map[string]any
	if err := dispositionCall(c, http.MethodPost, host, "/internal/v1/nodes/"+url.PathEscape(nodeID)+"/evacuations", body, &out); err != nil {
		return err
	}
	return printRaw(c, out)
}
