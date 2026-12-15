// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// createTemplate must map ErrNoRootfsFormatNodes to a 400 MasterParamsError,
// the same family as ErrNoTemplateNodes: the caller asked for a rootfs
// format no node in scope can serve, which is a bad request, not a server
// failure.
func TestCreateTemplateMapsNoRootfsFormatNodesToParamsError(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(templatecenter.CreateTemplate, func(context.Context, *types.CreateCubeSandboxReq) (*templatecenter.TemplateInfo, error) {
		return nil, templatecenter.ErrNoRootfsFormatNodes
	})

	req := httptest.NewRequest(http.MethodPost, "/cube/template", strings.NewReader(`{
		"requestID":"req-no-format-nodes",
		"annotations":{"cube.master.appsnapshot.template.id":"tpl-no-format-nodes"}
	}`))
	rt := &CubeLog.RequestTrace{}
	resp := createTemplate(req, rt)

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
	assert.Equal(t, int64(errorcode.ErrorCode_MasterParamsError), rt.RetCode)
}
