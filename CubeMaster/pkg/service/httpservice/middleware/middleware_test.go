// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package middleware

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
)

func TestDumpRequestRedactsCredentialsWithoutChangingRequest(t *testing.T) {
	for _, body := range []bool{false, true} {
		req := httptest.NewRequest("POST", "/cube/test?token=private-query", strings.NewReader("payload"))
		headers := []string{
			"Authorization",
			"Proxy-Authorization",
			"X-Api-Key",
			"X-Cube-Admin-Token",
			"X-Cube-Artifact-Token",
			"X-Cube-Template-Callback-Token",
			"E2b-Traffic-Access-Token",
		}
		for _, name := range headers {
			req.Header.Set(name, "private-"+name)
		}
		dump := string(dumpRequest(req, body))
		assert.Contains(t, dump, "POST /cube/test HTTP")
		assert.NotContains(t, dump, "private-")
		assert.Equal(t, body, strings.Contains(dump, "payload"))
		for _, name := range headers {
			assert.Equal(t, "private-"+name, req.Header.Get(name))
		}
		assert.Equal(t, "/cube/test?token=private-query", req.RequestURI)
		assert.Equal(t, "private-query", req.URL.Query().Get("token"))
		got, err := io.ReadAll(req.Body)
		assert.NoError(t, err)
		assert.Equal(t, "payload", string(got))
	}
}

func TestGetCallerHostIP(t *testing.T) {
	t.Run("prefer explicit header", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set(constants.CallerHostIP, "10.0.0.8")

		assert.Equal(t, "10.0.0.8", getCallerHostIP(req))
	})

	t.Run("fallback to remote addr", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "10.0.0.9:23456"

		assert.Equal(t, "10.0.0.9", getCallerHostIP(req))
	})
}
