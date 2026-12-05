// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package pausesnap

import (
	"context"
	"strings"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/log"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	volrefcount "github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/refcount"
	"github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	cubeleterrorcode "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/errorcode/v1"
)

// DestroyCrossNodeRemnant best-effort destroys the instance on the authoritative
// node when a pause binding still names another one.
func DestroyCrossNodeRemnant(ctx context.Context, req *cubebox.DestroyCubeSandboxRequest,
	rec *Record, authHostID, authHostIP string) {
	if rec == nil || authHostIP == "" {
		return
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
		return
	}
	if _, ok := localcache.LookupNode(authHostID, authHostIP); !ok {
		return
	}
	rsp, err := cubelet.Destroy(ctx, cubeletAddr(authHostIP), req)
	if err != nil {
		log.G(ctx).Warnf("delete: destroy cross-node resume remnant sandbox=%s node=%s: %v",
			req.GetSandboxID(), authHostIP, err)
		return
	}
	if rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_Success &&
		rsp.GetRet().GetRetCode() != cubeleterrorcode.ErrorCode_OK {
		log.G(ctx).Warnf("delete: destroy cross-node resume remnant sandbox=%s node=%s: code=%v msg=%s",
			req.GetSandboxID(), authHostIP, rsp.GetRet().GetRetCode(), rsp.GetRet().GetRetMsg())
		return
	}
	volrefcount.ApplyFromExtInfo(ctx, rsp.GetExtInfo())
}
