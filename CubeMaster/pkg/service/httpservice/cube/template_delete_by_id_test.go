// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/templatecenter"
	"github.com/tencentcloud/CubeSandbox/pkgs/CubeLog"
)

// TestDeleteTemplateByIDUsesPathWhenBodyEmpty: empty body uses path id.
func TestDeleteTemplateByIDUsesPathWhenBodyEmpty(t *testing.T) {
	origDeleteTemplateFn := deleteTemplateFn
	t.Cleanup(func() { deleteTemplateFn = origDeleteTemplateFn })
	deleteTemplateFn = func(ctx context.Context, templateID, instanceType string, _ templatecenter.DeleteTemplateOptions) error {
		assert.Equal(t, "tpl-1", templateID)
		return nil
	}

	req := httptest.NewRequest(http.MethodDelete, "/cube/template/tpl-1", nil)
	rt := &CubeLog.RequestTrace{}
	resp := deleteTemplateByID(req, rt, "tpl-1")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
	assert.Equal(t, "tpl-1", got.TemplateID)
}

// TestDeleteTemplateByIDPathIsAuthoritative: path id wins; body template_id is ignored.
func TestDeleteTemplateByIDPathIsAuthoritative(t *testing.T) {
	origDeleteTemplateFn := deleteTemplateFn
	t.Cleanup(func() { deleteTemplateFn = origDeleteTemplateFn })
	deleteTemplateFn = func(ctx context.Context, templateID, instanceType string, _ templatecenter.DeleteTemplateOptions) error {
		assert.Equal(t, "tpl-1", templateID)
		return nil
	}

	req := httptest.NewRequest(http.MethodDelete, "/cube/template/tpl-1", strings.NewReader(`{"template_id":"tpl-2"}`))
	rt := &CubeLog.RequestTrace{}
	resp := deleteTemplateByID(req, rt, "tpl-1")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
}

// TestDeleteTemplateByIDRejectsMalformedBody: invalid JSON body is rejected
// and the trace carries the error code for access logs.
func TestDeleteTemplateByIDRejectsMalformedBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodDelete, "/cube/template/tpl-1", strings.NewReader(`{"template_id":`))
	rt := &CubeLog.RequestTrace{}
	resp := deleteTemplateByID(req, rt, "tpl-1")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
	assert.Equal(t, int64(errorcode.ErrorCode_MasterParamsError), rt.RetCode)
}

// TestDeleteTemplateByIDHonorsForceWithNegativeContentLength: force is still
// parsed when ContentLength is -1, as on chunked / HTTP/2 requests.
func TestDeleteTemplateByIDHonorsForceWithNegativeContentLength(t *testing.T) {
	origDeleteTemplateFn := deleteTemplateFn
	t.Cleanup(func() { deleteTemplateFn = origDeleteTemplateFn })
	deleteTemplateFn = func(ctx context.Context, templateID, instanceType string, opts templatecenter.DeleteTemplateOptions) error {
		assert.Equal(t, "tpl-1", templateID)
		assert.True(t, opts.Force)
		return nil
	}

	req := httptest.NewRequest(http.MethodDelete, "/cube/template/tpl-1", strings.NewReader(`{"force":true}`))
	req.ContentLength = -1
	rt := &CubeLog.RequestTrace{}
	resp := deleteTemplateByID(req, rt, "tpl-1")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
}

// TestDeleteTemplateByIDGinHandlerWiresPathParam: the :template_id route
// parameter reaches the delete through the gin handler.
func TestDeleteTemplateByIDGinHandlerWiresPathParam(t *testing.T) {
	origResolve := resolveTemplateIdentifierFn
	origDelete := deleteTemplateFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolve
		deleteTemplateFn = origDelete
	})

	var resolvedIdentifier, deletedTemplateID string
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		resolvedIdentifier = identifier
		return identifier, nil
	}
	deleteTemplateFn = func(ctx context.Context, templateID, instanceType string, _ templatecenter.DeleteTemplateOptions) error {
		deletedTemplateID = templateID
		return nil
	}

	req := httptest.NewRequest(http.MethodDelete, "/cube/template/tpl-1", nil)
	rt := &CubeLog.RequestTrace{}
	req = req.WithContext(CubeLog.WithRequestTrace(req.Context(), rt))

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = req
	c.Params = gin.Params{{Key: "template_id", Value: "tpl-1"}}

	deleteTemplateByIDGinHandler(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "tpl-1", resolvedIdentifier)
	assert.Equal(t, "tpl-1", deletedTemplateID)
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

// TestDeleteTemplateByIDThroughRegisteredRoute covers the route registered by
// RegisterCubeRoutes, catching a mismatch with c.Param("template_id").
func TestDeleteTemplateByIDThroughRegisteredRoute(t *testing.T) {
	origResolve := resolveTemplateIdentifierFn
	origDelete := deleteTemplateFn
	t.Cleanup(func() {
		resolveTemplateIdentifierFn = origResolve
		deleteTemplateFn = origDelete
	})

	var resolvedIdentifier, deletedTemplateID string
	resolveTemplateIdentifierFn = func(ctx context.Context, identifier string) (string, error) {
		resolvedIdentifier = identifier
		return identifier, nil
	}
	deleteTemplateFn = func(ctx context.Context, templateID, instanceType string, _ templatecenter.DeleteTemplateOptions) error {
		deletedTemplateID = templateID
		return nil
	}

	r := newRouteInspectEngine(t, RegisterCubeRoutes)

	rt := &CubeLog.RequestTrace{}
	req := httptest.NewRequest(http.MethodDelete, "/cube/template/tpl-1", nil)
	req = req.WithContext(CubeLog.WithRequestTrace(req.Context(), rt))
	recorder := httptest.NewRecorder()
	r.ServeHTTP(recorder, req)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "tpl-1", resolvedIdentifier)
	assert.Equal(t, "tpl-1", deletedTemplateID)
	assert.Equal(t, int64(errorcode.ErrorCode_Success), rt.RetCode)
}

// TestDeleteTemplateEmptyTemplateIDRecordsRetCode checks that a missing
// template_id sets rt.RetCode on both entry points.
func TestDeleteTemplateEmptyTemplateIDRecordsRetCode(t *testing.T) {
	origDeleteTemplateFn := deleteTemplateFn
	t.Cleanup(func() { deleteTemplateFn = origDeleteTemplateFn })
	deleteTemplateFn = func(ctx context.Context, templateID, instanceType string, _ templatecenter.DeleteTemplateOptions) error {
		t.Fatalf("delete must not run without a template_id")
		return nil
	}

	for name, tc := range map[string]struct {
		body  string
		apply func(req *http.Request, rt *CubeLog.RequestTrace) interface{}
	}{
		"legacy body route": {
			body:  `{}`,
			apply: func(req *http.Request, rt *CubeLog.RequestTrace) interface{} { return deleteTemplate(req, rt) },
		},
		"path route with blank path": {
			apply: func(req *http.Request, rt *CubeLog.RequestTrace) interface{} { return deleteTemplateByID(req, rt, "") },
		},
	} {
		t.Run(name, func(t *testing.T) {
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			req := httptest.NewRequest(http.MethodDelete, "/cube/template", body)
			rt := &CubeLog.RequestTrace{}
			resp := tc.apply(req, rt)

			got, ok := resp.(*templateResponse)
			if !ok {
				t.Fatalf("unexpected response type %T", resp)
			}
			assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), got.Ret.RetCode)
			assert.Equal(t, int64(errorcode.ErrorCode_MasterParamsError), rt.RetCode)
		})
	}
}

// TestDeleteTemplateByIDEmptyBodyWithNegativeContentLength: a blank body does
// not error out when ContentLength is -1.
func TestDeleteTemplateByIDEmptyBodyWithNegativeContentLength(t *testing.T) {
	origDeleteTemplateFn := deleteTemplateFn
	t.Cleanup(func() { deleteTemplateFn = origDeleteTemplateFn })
	deleteTemplateFn = func(ctx context.Context, templateID, instanceType string, _ templatecenter.DeleteTemplateOptions) error {
		assert.Equal(t, "tpl-1", templateID)
		return nil
	}

	req := httptest.NewRequest(http.MethodDelete, "/cube/template/tpl-1", strings.NewReader(""))
	req.ContentLength = -1
	rt := &CubeLog.RequestTrace{}
	resp := deleteTemplateByID(req, rt, "tpl-1")

	got, ok := resp.(*templateResponse)
	if !ok {
		t.Fatalf("unexpected response type %T", resp)
	}
	assert.Equal(t, int(errorcode.ErrorCode_Success), got.Ret.RetCode)
}
