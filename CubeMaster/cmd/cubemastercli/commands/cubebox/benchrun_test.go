// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/urfave/cli"
)

func TestMultiRunCreateHTTPFailureReturnsError(t *testing.T) {
	var req types.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode create request: %v", err)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	host, serverPort := splitHostPort(t, server.URL)
	oldServers, oldPort := serverList, port
	defer func() { serverList, port = oldServers, oldPort }()
	serverList, port = []string{host}, serverPort
	ctx := cli.NewContext(cli.NewApp(), flag.NewFlagSet("multirun", flag.ContinueOnError), nil)

	_, err := doCreateByDefault(&wrapWg{cliContext: ctx}, []byte(`{}`), 1)
	server.Close()
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("error=%v, want HTTP 503", err)
	}
	if req.RequestID == "" || !strings.Contains(err.Error(), req.RequestID) {
		t.Fatalf("error=%v, want create request ID %q", err, req.RequestID)
	}
}
