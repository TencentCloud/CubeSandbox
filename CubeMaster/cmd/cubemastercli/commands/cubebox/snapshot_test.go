// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubebox

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/cmd/cubemastercli/commands"
	"github.com/urfave/cli"
)

func TestSnapshotListPagination(t *testing.T) {
	const escapedQuery = "next_token=a+b%26c%3D%27d%27"
	for _, tt := range []struct {
		name     string
		argv0    string
		args     []string
		query    string
		wantID   string
		wantHint string
		wantErr  string
	}{
		{
			name: "default", args: []string{"snapshot", "list"}, wantID: "snap-21",
			wantHint: "Next page: cubemastercli snapshot list --next-token 20\n",
		},
		{
			name: "wide", args: []string{"snapshot", "list", "--output", "wide"}, wantID: "snap-21",
			wantHint: "Next page: cubemastercli snapshot list --output wide --next-token 20\n",
		},
		{
			name:     "ls with server flags",
			args:     []string{"-a", "127.0.0.1", "-p", "9090", "--timeout", "5s", "snapshot", "ls"},
			wantID:   "snap-21",
			wantHint: "Next page: cubemastercli --address 127.0.0.1 --port 9090 --timeout 5s snapshot list --next-token 20\n",
		},
		{name: "json", args: []string{"snapshot", "list", "--json"}, wantID: "snap-21"},
		{
			name:     "custom executable and escaped tokens",
			argv0:    "./my cli",
			args:     []string{"snapshot", "list", "--next-token", "a b&c='d'"},
			query:    escapedQuery,
			wantID:   "snap-11",
			wantHint: "Next page: './my cli' snapshot list --next-token 'e f&g='\\''h'\\'''\n",
		},
		{
			name: "last page", args: []string{"snapshot", "list", "--next-token", "20"},
			query: "next_token=20", wantID: "snap-01",
		},
		{
			name: "last page json", args: []string{"snapshot", "list", "--next-token", "20", "--json"},
			query: "next_token=20", wantID: "snap-01",
		},
		{
			name: "invalid token", args: []string{"snapshot", "ls", "--next-token", "bad"},
			query: "next_token=bad", wantErr: "invalid next_token",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			original, stderr := http.DefaultClient, cli.ErrWriter
			defer func() { http.DefaultClient, cli.ErrWriter = original, stderr }()
			var hints strings.Builder
			cli.ErrWriter = &hints
			http.DefaultClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodGet, req.Method)
				require.Equal(t, "/cube/snapshot", req.URL.Path)
				require.Equal(t, tt.query, req.URL.RawQuery)
				body := `{"ret":{"ret_code":200},"data":[{"snapshot_id":"snap-21"}],"next_token":"20"}`
				switch tt.query {
				case escapedQuery:
					body = `{"ret":{"ret_code":200},"data":[{"snapshot_id":"snap-11"}],"next_token":"e f&g='h'"}`
				case "next_token=20":
					body = `{"ret":{"ret_code":200},"data":[{"snapshot_id":"snap-01"}]}`
				case "next_token=bad":
					body = `{"ret":{"ret_code":400,"ret_msg":"invalid next_token"}}`
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}

			originalArgs := os.Args
			defer func() { os.Args = originalArgs }()
			os.Args = append([]string{cmp.Or(tt.argv0, "cubemastercli")}, tt.args...)
			app := cli.NewApp()
			app.Commands = cli.Commands{SnapshotCommand}
			app.Flags = commands.PublicConnectionFlags()
			var err error
			out := captureStdout(t, func() {
				err = app.Run(os.Args)
			})
			require.Equal(t, tt.wantHint, hints.String())
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				require.Empty(t, out)
				return
			}
			require.NoError(t, err)
			require.NotContains(t, out, "--next-token")
			require.Contains(t, out, tt.wantID)
			if slices.Contains(tt.args, "--json") {
				var rsp map[string]any
				require.NoError(t, json.Unmarshal([]byte(out), &rsp))
				if tt.query == "" {
					require.Equal(t, "20", rsp["next_token"])
				} else {
					require.NotContains(t, rsp, "next_token")
				}
			}
		})
	}
}

func TestSnapshotDeleteCommand(t *testing.T) {
	for _, tt := range []struct {
		name    string
		args    []string
		wantIDs []string
		wantErr string
	}{
		{"missing ID", nil, nil, "snapshot-id is required"},
		{"single", []string{"snap-1"}, []string{"snap-1"}, ""},
		{"flag takes precedence", []string{"--snapshot-id", "snap-1", "snap-2"}, []string{"snap-1"}, ""},
		{"batch", []string{"snap-1", "snap-2"}, []string{"snap-1", "snap-2"}, ""},
		{"continue after failure", []string{"snap-1", "snap-fail", "snap-2"}, []string{"snap-1", "snap-fail", "snap-2"}, "snap-fail: delete failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var ids []string
			requestIDs := map[string]bool{}
			original := http.DefaultClient
			defer func() { http.DefaultClient = original }()
			http.DefaultClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				query := req.URL.Query()
				if req.Method != http.MethodDelete || !strings.HasPrefix(req.URL.Path, "/cube/snapshot/") || query.Get("instance_type") != "test" {
					t.Fatalf("unexpected request %s %s", req.Method, req.URL)
				}
				rid := query.Get("request_id")
				if rid == "" || requestIDs[rid] {
					t.Fatalf("missing or repeated request ID %q", rid)
				}
				requestIDs[rid] = true
				id := strings.TrimPrefix(req.URL.Path, "/cube/snapshot/")
				ids = append(ids, id)
				body := fmt.Sprintf(`{"ret":{"ret_code":200},"operation":{"snapshot_id":%q}}`, id)
				if id == "snap-fail" {
					body = `{"ret":{"ret_code":500,"ret_msg":"delete failed"}}`
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			args := append([]string{"--address", "127.0.0.1", "--port", "8089", "--instance-type", "test", "--json"}, tt.args...)
			ctx := newDeleteCommandContext(t, SnapshotDeleteCommand, args)
			var err error
			out := captureStdout(t, func() {
				err = SnapshotDeleteCommand.Action.(func(*cli.Context) error)(ctx)
			})
			if (err == nil) != (tt.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("got error %v, want %q", err, tt.wantErr)
			}
			if !reflect.DeepEqual(ids, tt.wantIDs) {
				t.Fatalf("requested %v, want %v", ids, tt.wantIDs)
			}
			if len(ids) == 1 {
				var rsp operationResponse
				if json.Unmarshal([]byte(out), &rsp) != nil || rsp.Operation == nil || rsp.Operation.SnapshotID != ids[0] {
					t.Fatalf("unexpected single response %s", out)
				}
			} else if len(ids) > 1 {
				var responses []operationResponse
				if json.Unmarshal([]byte(out), &responses) != nil || len(responses) != 2 || responses[0].Operation.SnapshotID != "snap-1" || responses[1].Operation.SnapshotID != "snap-2" {
					t.Fatalf("unexpected batch response %s", out)
				}
			}
		})
	}
}

func TestSnapshotDeleteSummary(t *testing.T) {
	original := http.DefaultClient
	defer func() { http.DefaultClient = original }()
	http.DefaultClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"ret":{"ret_code":200},"operation":{"status":"READY","progress":100}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}

	var output strings.Builder
	defer log.SetOutput(log.Writer())
	defer log.SetFlags(log.Flags())
	log.SetOutput(&output)
	log.SetFlags(0)

	ctx := newDeleteCommandContext(t, SnapshotDeleteCommand, []string{
		"--address", "127.0.0.1", "--port", "8089", "snap-1", "snap-2",
	})
	if err := SnapshotDeleteCommand.Action.(func(*cli.Context) error)(ctx); err != nil {
		t.Fatal(err)
	}
	if want := "snapshot deleted: snap-1\nsnapshot deleted: snap-2\n"; output.String() != want {
		t.Fatalf("got %q, want %q", output.String(), want)
	}
}
