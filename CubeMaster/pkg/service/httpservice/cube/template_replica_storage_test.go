// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package cube

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

func TestTemplateReplicaStorageHandler(t *testing.T) {
	oldResolve, oldInfo := resolveTemplateIdentifierFn, getTemplateInfoFn
	t.Cleanup(func() { resolveTemplateIdentifierFn = oldResolve; getTemplateInfoFn = oldInfo })
	resolveTemplateIdentifierFn = func(ctx context.Context, id string) (string, error) {
		if id == "missing" {
			return "", templatecenter.ErrTemplateNotFound
		}
		if id == "broken" {
			return "", errors.New("database")
		}
		require.Equal(t, "alias", id)
		return "tpl", nil
	}
	getTemplateInfoFn = func(ctx context.Context, id string) (*templatecenter.TemplateInfo, error) {
		require.Equal(t, "tpl", id)
		return &templatecenter.TemplateInfo{TemplateID: id, Replicas: []templatecenter.ReplicaStatus{{NodeID: "n", Status: "PENDING"}}}, nil
	}
	for _, tc := range []struct {
		id   string
		code errorcode.ErrorCode
	}{{"", errorcode.ErrorCode_MasterParamsError}, {"missing", errorcode.ErrorCode_NotFound}, {"broken", errorcode.ErrorCode_MasterInternalError}, {"alias", errorcode.ErrorCode_Success}} {
		t.Run(tc.id, func(t *testing.T) {
			rt := &CubeLog.RequestTrace{}
			out := getTemplateReplicaStorage(httptest.NewRequest("GET", "/cube/template/replicas/storage?template_id="+tc.id, nil), rt).(*templateReplicaStorageResponse)
			require.EqualValues(t, tc.code, out.Ret.RetCode)
			require.EqualValues(t, tc.code, rt.RetCode)
			if tc.id == "alias" {
				require.Equal(t, "tpl", out.TemplateID)
				require.Equal(t, "REPLICA_NOT_READY", out.Replicas[0].Error.Code)
				data, err := json.Marshal(out)
				require.NoError(t, err)
				require.Contains(t, string(data), `"storage":null`)
			}
		})
	}
}
