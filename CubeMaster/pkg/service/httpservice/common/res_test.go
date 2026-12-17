// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package common

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type decodeOptionalBodyTarget struct {
	Name string `json:"name"`
}

// TestDecodeOptionalBody_NilBody: a nil body is not an error.
func TestDecodeOptionalBody_NilBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodDelete, "/x", nil)
	req.Body = nil
	out := &decodeOptionalBodyTarget{}
	require.NoError(t, DecodeOptionalBody(req, out))
	assert.Equal(t, "", out.Name)
}

// TestDecodeOptionalBody_NoBody: http.NoBody is not an error.
func TestDecodeOptionalBody_NoBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodDelete, "/x", nil)
	req.Body = http.NoBody
	out := &decodeOptionalBodyTarget{}
	require.NoError(t, DecodeOptionalBody(req, out))
	assert.Equal(t, "", out.Name)
}

// TestDecodeOptionalBody_BlankBody: a whitespace-only body is not an error.
func TestDecodeOptionalBody_BlankBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodDelete, "/x", strings.NewReader("   \n"))
	out := &decodeOptionalBodyTarget{}
	require.NoError(t, DecodeOptionalBody(req, out))
	assert.Equal(t, "", out.Name)
}

// TestDecodeOptionalBody_NegativeContentLength: a non-empty body is still
// decoded when ContentLength is -1, as on chunked / HTTP/2 requests.
func TestDecodeOptionalBody_NegativeContentLength(t *testing.T) {
	req := httptest.NewRequest(http.MethodDelete, "/x", strings.NewReader(`{"name":"foo"}`))
	req.ContentLength = -1
	out := &decodeOptionalBodyTarget{}
	require.NoError(t, DecodeOptionalBody(req, out))
	assert.Equal(t, "foo", out.Name)
}

// TestDecodeOptionalBody_MalformedBody: invalid JSON is an error.
func TestDecodeOptionalBody_MalformedBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodDelete, "/x", strings.NewReader(`{"name":`))
	out := &decodeOptionalBodyTarget{}
	assert.Error(t, DecodeOptionalBody(req, out))
}
