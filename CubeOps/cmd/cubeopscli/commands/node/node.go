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
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/nodemanagement/model"
	"github.com/urfave/cli"
)

// CubeOps internal endpoints return the domain object directly, not an envelope.

var NodeCommand = cli.Command{
	Name:    "node",
	Aliases: []string{"nodes"},
	Usage:   "list / groups / label / machine-type / isolate / unisolate / delete / quota CubeOps nodes",
	Subcommands: []cli.Command{
		{
			Name:    "list",
			Aliases: []string{"ls"},
			Usage:   "list node status from CubeOps internal endpoint",
			Flags: []cli.Flag{
				cli.StringFlag{Name: "hostid", Usage: "query single host/node id"},
				cli.BoolFlag{Name: "score-only", Usage: "only query score/update timestamps"},
				cli.BoolFlag{Name: "show-local-templates", Usage: "show local templates in table/json output"},
				cli.BoolFlag{Name: "json", Usage: "print raw json response"},
				cli.StringFlag{Name: "machine-type", Usage: "only nodes bound to this machine type"},
				cli.BoolFlag{Name: "unassigned-machine-type", Usage: "only nodes with no machine type"},
			},
			Action: listAction,
		},
		groupsCommand,
		quotaCommand,
		labelCommand,
		MachineTypeCommand,
		{
			Name:      "isolate",
			Usage:     "cordon node(s)",
			ArgsUsage: "<node-id> [node-id ...]",
			Flags:     []cli.Flag{cli.BoolFlag{Name: "json", Usage: "print raw json response"}},
			Action: func(c *cli.Context) error {
				return doIsolation(c, http.MethodPut)
			},
		},
		{
			Name:      "unisolate",
			Usage:     "remove cordon from node(s)",
			ArgsUsage: "<node-id> [node-id ...]",
			Flags:     []cli.Flag{cli.BoolFlag{Name: "json", Usage: "print raw json response"}},
			Action: func(c *cli.Context) error {
				return doIsolation(c, http.MethodDelete)
			},
		},
		{
			Name:      "delete",
			Aliases:   []string{"rm"},
			Usage:     "delete isolated, empty node(s)",
			ArgsUsage: "<node-id> [node-id ...]",
			Flags: []cli.Flag{
				cli.BoolFlag{Name: "force", Usage: "skip deletion checks and force-clean residual control-plane records and volume references (isolation still required)"},
				cli.BoolFlag{Name: "dry-run", Usage: "only check whether node(s) can be deleted"},
				cli.BoolFlag{Name: "json", Usage: "print raw json response"},
			},
			Action: deleteAction,
		},
	},
}

func listAction(c *cli.Context) error {
	if err := initNodeHTTP(c); err != nil {
		return err
	}
	requestID := uuid.New().String()
	host, err := pickHost()
	if err != nil {
		return err
	}

	hostID := c.String("hostid")
	scoreOnly := c.Bool("score-only")
	machineType := strings.TrimSpace(c.String("machine-type"))
	unassigned := c.Bool("unassigned-machine-type")
	if machineType != "" && unassigned {
		return errors.New("use only one of --machine-type and --unassigned-machine-type")
	}
	serverFilter := machineType
	if unassigned {
		serverFilter = model.MachineTypeUnassigned
	}

	var rsp []*model.SchedulerNode
	if hostID != "" && serverFilter == "" {
		reqURL := buildURL(host, fmt.Sprintf("/internal/v1/nodes/%s?requestID=%s", url.PathEscape(hostID), requestID))
		if scoreOnly {
			reqURL += "&score_only=true"
		}
		var single *model.SchedulerNode
		if err := doHttpReq(c, reqURL, http.MethodGet, requestID, nil, &single); err != nil {
			return err
		}
		if single != nil {
			rsp = []*model.SchedulerNode{single}
		}
	} else {
		// The server applies machineType before building the score view. A
		// --hostid + machine-type query therefore uses the ids filter of the
		// list endpoint: the single-node endpoint has no machine-type filter,
		// and its full view does not carry Score.
		reqURL := buildURL(host, fmt.Sprintf("/internal/v1/nodes?requestID=%s", requestID))
		if hostID != "" {
			reqURL += "&ids=" + url.QueryEscape(hostID)
		}
		if scoreOnly {
			reqURL += "&score_only=true"
		}
		if serverFilter != "" {
			reqURL += "&machineType=" + url.QueryEscape(serverFilter)
		}
		if err := doHttpReq(c, reqURL, http.MethodGet, requestID, nil, &rsp); err != nil {
			return err
		}
		sort.Slice(rsp, func(i, j int) bool { return rsp[i].ID() < rsp[j].ID() })
	}
	// Full views carry NodeLabels, so the local pass is idempotent and keeps
	// compatibility with servers that do not know machineType. Score views do
	// not carry labels; their filtering must happen server-side.
	if !scoreOnly {
		rsp = filterSchedulerNodes(rsp, machineType, unassigned)
	}
	if c.Bool("json") {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if c.Bool("show-local-templates") {
			return enc.Encode(rsp)
		}
		return enc.Encode(stripLocalTemplates(rsp))
	}
	printNodeSummary(rsp, c.Bool("score-only"), c.Bool("show-local-templates"))
	return nil
}

// stripLocalTemplates returns a shallow copy of nodes with LocalTemplates
// cleared so that --json default output does not include the (often large)
// stale snapshot list. The original nodes are not modified.
func stripLocalTemplates(nodes []*model.SchedulerNode) []*model.SchedulerNode {
	out := make([]*model.SchedulerNode, len(nodes))
	for i, n := range nodes {
		if n == nil {
			continue
		}
		cp := *n
		cp.LocalTemplates = nil
		out[i] = &cp
	}
	return out
}

func doIsolation(c *cli.Context, method string) error {
	if c.NArg() == 0 {
		return errors.New("node id is required")
	}
	if err := initNodeHTTP(c); err != nil {
		return err
	}

	var opErr error
	for _, nodeID := range c.Args() {
		if err := isolateOne(c, method, nodeID); err != nil {
			opErr = errors.Join(opErr, fmt.Errorf("%s: %w", nodeID, err))
		}
	}
	return opErr
}

func isolateOne(c *cli.Context, method, nodeID string) error {
	requestID := uuid.New().String()
	host, err := pickHost()
	if err != nil {
		return err
	}
	u := buildURL(host, fmt.Sprintf("/internal/v1/nodes/%s/isolation?requestID=%s", url.PathEscape(nodeID), requestID))
	var rsp *model.NodeSnapshot
	if err := doHttpReq(c, u, method, requestID, marshalBody(nil), &rsp); err != nil {
		return err
	}
	if c.Bool("json") {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rsp)
	}
	disabled := false
	if rsp != nil {
		disabled = rsp.SchedulingDisabled
		nodeID = rsp.NodeID
	}
	fmt.Printf("node %s %s: scheduling_disabled=%t\n", nodeID, isolationAction(method), disabled)
	return nil
}

func isolationAction(method string) string {
	if method == http.MethodPut {
		return "isolated"
	}
	return "unisolated"
}

func printNodeSummary(nodes []*model.SchedulerNode, scoreOnly, showLocalTemplates bool) {
	w := tabwriter.NewWriter(os.Stdout, 4, 8, 4, ' ', 0)
	if scoreOnly {
		fmt.Fprintln(w, "NODE_ID\tSCORE\tMETRIC_UPDATE\tMETRIC_LOCAL_UPDATE\tMETADATA_UPDATE")
		for _, item := range nodes {
			fmt.Fprintf(w, "%s\t%.4f\t%s\t%s\t%s\n",
				item.ID(), item.Score,
				formatNodeTime(item.MetricUpdate),
				formatNodeTime(item.MetricLocalUpdateAt),
				formatNodeTime(item.MetaDataUpdateAt))
		}
		_ = w.Flush()
		return
	}
	if showLocalTemplates {
		fmt.Fprintln(w, "NODE_ID\tNODE_IP\tINSTANCE_TYPE\tMACHINE_TYPE\tZONE\tCPU_TYPE\tHEALTHY\tSCHEDULING_DISABLED\tHOST_STATUS\tLOCAL_TEMPLATES")
		for _, item := range nodes {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%t\t%t\t%s\t%d\n",
				item.ID(), item.HostIP(), item.InstanceType, machineTypeColumn(item), item.Zone, item.CPUType, item.Healthy,
				item.SchedulingDisabled, item.HostStatus, len(item.LocalTemplates))
		}
	} else {
		fmt.Fprintln(w, "NODE_ID\tNODE_IP\tINSTANCE_TYPE\tMACHINE_TYPE\tZONE\tCPU_TYPE\tHEALTHY\tSCHEDULING_DISABLED\tHOST_STATUS")
		for _, item := range nodes {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%t\t%t\t%s\n",
				item.ID(), item.HostIP(), item.InstanceType, machineTypeColumn(item), item.Zone, item.CPUType, item.Healthy,
				item.SchedulingDisabled, item.HostStatus)
		}
	}
	_ = w.Flush()
}

func formatNodeTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Format("2006-01-02 15:04:05")
}

// deleteAction removes one or more nodes; a failure on one does not abort
// the rest, and the command exits non-zero if any deletion failed.
func deleteAction(c *cli.Context) error {
	if c.NArg() == 0 {
		_ = cli.ShowCommandHelp(c, "delete")
		return errors.New("node id is required")
	}
	if err := initNodeHTTP(c); err != nil {
		return err
	}
	if c.Bool("dry-run") {
		return deleteDryRun(c)
	}

	var opErr error
	for _, nodeID := range c.Args() {
		if err := deleteOne(c, nodeID); err != nil {
			opErr = errors.Join(opErr, fmt.Errorf("delete failed: %s: %w", nodeID, err))
		}
	}
	return opErr
}

type nodeDeleteCheckView struct {
	NodeID              string `json:"node_id"`
	Isolated            bool   `json:"isolated"`
	CanDelete           bool   `json:"can_delete"`
	LiveSandboxes       int    `json:"live_sandboxes"`
	SandboxSpecs        int    `json:"sandbox_specs"`
	PauseSnapshots      int    `json:"pause_snapshots"`
	SnapshotRuntimeRefs int64  `json:"snapshot_runtime_refs"`
	UploadingSnapshots  int64  `json:"uploading_snapshots"`
	JFSStagingBlocks    uint64 `json:"jfs_staging_blocks"`
	LiveCheckSkipped    bool   `json:"live_check_skipped,omitempty"`
}

func deleteDryRun(c *cli.Context) error {
	var opErr error
	views := make([]*nodeDeleteCheckView, 0, c.NArg())
	for _, nodeID := range c.Args() {
		view, err := checkDeleteOne(c, nodeID)
		if err != nil {
			opErr = errors.Join(opErr, fmt.Errorf("delete-check failed: %s: %w", nodeID, err))
			continue
		}
		views = append(views, view)
		if !view.CanDelete {
			opErr = errors.Join(opErr, fmt.Errorf("node %s cannot be deleted (isolated=%t, live=%d, specs=%d, paused=%d, snapshot_refs=%d, uploading_snapshots=%d, jfs_staging_blocks=%d)",
				nodeID, view.Isolated, view.LiveSandboxes, view.SandboxSpecs, view.PauseSnapshots,
				view.SnapshotRuntimeRefs, view.UploadingSnapshots, view.JFSStagingBlocks))
		}
	}
	if c.Bool("json") {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(views); err != nil {
			opErr = errors.Join(opErr, err)
		}
		return opErr
	}
	if len(views) > 0 {
		printDeleteCheckTable(views)
	}
	return opErr
}

func checkDeleteOne(c *cli.Context, nodeID string) (*nodeDeleteCheckView, error) {
	requestID := uuid.New().String()
	host, err := pickHost()
	if err != nil {
		return nil, err
	}
	reqURL := buildURL(host, fmt.Sprintf("/internal/v1/nodes/%s/delete-check?requestID=%s", url.PathEscape(nodeID), requestID))
	var view nodeDeleteCheckView
	if err := doHttpReq(c, reqURL, http.MethodGet, requestID, nil, &view); err != nil {
		return nil, err
	}
	return &view, nil
}

func printDeleteCheckTable(views []*nodeDeleteCheckView) {
	w := tabwriter.NewWriter(os.Stdout, 4, 8, 4, ' ', 0)
	fmt.Fprintln(w, "NODE_ID\tISOLATED\tCAN_DELETE\tLIVE_SANDBOXES\tSANDBOX_SPECS\tPAUSE_SNAPSHOTS\tSNAPSHOT_REFS\tUPLOADING_SNAPSHOTS\tJFS_STAGING_BLOCKS\tLIVE_CHECK_SKIPPED")
	for _, v := range views {
		fmt.Fprintf(w, "%s\t%t\t%t\t%d\t%d\t%d\t%d\t%d\t%d\t%t\n",
			v.NodeID, v.Isolated, v.CanDelete, v.LiveSandboxes, v.SandboxSpecs,
			v.PauseSnapshots, v.SnapshotRuntimeRefs, v.UploadingSnapshots,
			v.JFSStagingBlocks, v.LiveCheckSkipped)
	}
	_ = w.Flush()
}

// deleteOne issues DELETE /internal/v1/nodes/{nodeID}?force=... and prints
// the per-node result.
func deleteOne(c *cli.Context, nodeID string) error {
	requestID := uuid.New().String()
	host, err := pickHost()
	if err != nil {
		return err
	}
	force := c.Bool("force")
	reqURL := buildURL(host, fmt.Sprintf("/internal/v1/nodes/%s?requestID=%s", url.PathEscape(nodeID), requestID))
	if force {
		reqURL += "&force=true"
	}
	var rsp *model.NodeSnapshot
	if err := doHttpReq(c, reqURL, http.MethodDelete, requestID, marshalBody(nil), &rsp); err != nil {
		return err
	}
	if c.Bool("json") {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rsp)
	}
	fmt.Printf("node %s deleted\n", nodeID)
	return nil
}
