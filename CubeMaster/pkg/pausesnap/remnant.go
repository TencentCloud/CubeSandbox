// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package pausesnap

import (
	"context"
	"fmt"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	volrefcount "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// DestroyCrossNodeRemnant destroys the instance on the authoritative node when
// a pause binding names another one; failure keeps the route for retry.
func DestroyCrossNodeRemnant(ctx context.Context, req *cubebox.DestroyCubeSandboxRequest,
	rec *Record, authHostID, authHostIP string) error {
	if rec == nil || authHostIP == "" {
		return nil
	}
	recID := strings.TrimSpace(rec.NodeID)
	recIP := strings.TrimSpace(rec.NodeIP)
	moved := false
	switch {
	case authHostID != "" && recID != "":
		moved = authHostID != recID
	case recIP != "":
		moved = authHostIP != recIP
	}
	if !moved {
		return nil
	}
	if !localcache.IsNodeViewReady() {
		// Fail closed until the node view loads.
		return fmt.Errorf("cross-node resume remnant: node view is not ready")
	}
	if _, ok := localcache.LookupNode(authHostID, authHostIP); !ok {
		// Target node was removed: skip the node call, like a normal delete.
		log.G(ctx).Warnf("delete: cross-node resume remnant target %s (%s) is not in the node view; skipping the node call",
			authHostID, authHostIP)
		return nil
	}
	rsp, err := destroyOnCubelet(ctx, cubeletAddr(authHostIP), req)
	if err != nil {
		return fmt.Errorf("destroy cross-node resume remnant sandbox %s on %s: %w",
			req.GetSandboxID(), authHostIP, err)
	}
	if rsp == nil || rsp.GetRet() == nil {
		return fmt.Errorf("destroy cross-node resume remnant sandbox %s on %s: empty response",
			req.GetSandboxID(), authHostIP)
	}
	if err := checkDestroyRet(rsp, req.GetSandboxID(), "destroy cross-node resume remnant"); err != nil {
		return err
	}
	if code := rsp.GetRet().GetRetCode(); code == cubeleterrorcode.ErrorCode_Success ||
		code == cubeleterrorcode.ErrorCode_OK {
		volrefcount.ApplyFromExtInfo(ctx, rsp.GetExtInfo())
	}
	return nil
}
