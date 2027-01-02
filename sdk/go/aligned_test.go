// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCreateSerializesPolicyAndPublicTraffic(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-env"))
	}))
	defer server.Close()

	allowPublic := false
	maskRequestHost := "localhost:${PORT}"
	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-env", Timeout: 300 * time.Second})
	_, err := client.Create(context.Background(), CreateOptions{
		Network: NetworkOptions{
			AllowPublicTraffic: &allowPublic,
			MaskRequestHost:    &maskRequestHost,
			AllowOut:           []string{"172.67.0.0/16"},
			Rules: []Rule{{
				Name:   "gh",
				Match:  Match{Host: "api.github.com", Scheme: "https"},
				Action: Action{Allow: true, Audit: "metadata", Inject: []Inject{{Header: "Authorization", Secret: "s", Format: "Bearer ${SECRET}"}}},
			}},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	network, ok := got["network"].(map[string]any)
	if !ok {
		t.Fatalf("network=%#v", got["network"])
	}
	if network["allowPublicTraffic"] != false {
		t.Fatalf("allowPublicTraffic=%#v, want false", network["allowPublicTraffic"])
	}
	require.Equal(t, maskRequestHost, network["maskRequestHost"])
	rules, ok := network["rules"].([]any)
	if !ok || len(rules) != 1 {
		t.Fatalf("rules=%#v", network["rules"])
	}
	rule := rules[0].(map[string]any)
	assertString(t, rule, "name", "gh")
	assertMapString(t, rule["match"], "host", "api.github.com")
	action := rule["action"].(map[string]any)
	if action["allow"] != true {
		t.Fatalf("action.allow=%#v", action["allow"])
	}
}

func TestCreateSerializesRulePortAndNormalizesScheme(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-env"))
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-env", Timeout: 300 * time.Second})
	_, err := client.Create(context.Background(), CreateOptions{
		Network: NetworkOptions{
			Rules: []Rule{{
				Name:   "custom-https",
				Match:  Match{Host: "api.example.com", Port: 8443, Scheme: " HTTPS "},
				Action: Action{Allow: true},
			}},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	network := got["network"].(map[string]any)
	rules := network["rules"].([]any)
	rule := rules[0].(map[string]any)
	match := rule["match"].(map[string]any)
	if match["port"] != float64(8443) {
		t.Fatalf("match.port=%#v, want 8443", match["port"])
	}
	if match["scheme"] != "https" {
		t.Fatalf("match.scheme=%#v, want normalized https", match["scheme"])
	}
}

func TestCreateRejectsInvalidRulePortScheme(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-env"))
	}))
	defer server.Close()

	tests := []struct {
		name    string
		match   Match
		wantErr string
	}{
		{"port without scheme", Match{Host: "a.com", Port: 8443}, "port requires match.scheme"},
		{"port too low", Match{Host: "a.com", Port: 0, Scheme: "https"}, "not-reached"}, // 0 means unset
		{"port negative", Match{Host: "a.com", Port: -1, Scheme: "https"}, "[1, 65535]"},
		{"port too high", Match{Host: "a.com", Port: 65536, Scheme: "https"}, "[1, 65535]"},
		{"unknown scheme", Match{Host: "a.com", Scheme: "gopher"}, "must be 'http' or 'https'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.wantErr == "not-reached" {
				return // Port 0 is the zero value (unset); covered by the "port without scheme" case
			}
			client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-env"})
			_, err := client.Create(context.Background(), CreateOptions{
				Network: NetworkOptions{
					Rules: []Rule{{Name: "r1", Match: tt.match, Action: Action{Allow: true}}},
				},
			})
			if err == nil {
				t.Fatalf("err=nil, want %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err=%q, want substring %q", err, tt.wantErr)
			}
		})
	}
	if called {
		t.Fatal("server was called despite client-side validation failure")
	}
}

func TestCreateAcceptsCatchAllWithoutInject(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-env"))
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-env"})
	disabled := false
	if _, err := client.Create(context.Background(), CreateOptions{
		AllowInternetAccess: &disabled,
		Network: NetworkOptions{Rules: []Rule{
			{Name: "audit_all_http", Match: Match{Scheme: "http", Host: "*"}, Action: Action{Allow: true, Audit: "metadata"}},
			{Name: "audit_all_https", Match: Match{Scheme: "https", SNI: "*"}, Action: Action{Allow: true, Audit: "metadata"}},
		}},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
}

func TestCreateAcceptsCatchAllInjectAndCustomPort(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-env"))
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-env"})
	_, err := client.Create(context.Background(), CreateOptions{
		Network: NetworkOptions{Rules: []Rule{{
			Name:   "leak",
			Match:  Match{Host: "*"},
			Action: Action{Allow: true, Inject: []Inject{{Header: "Authorization", Secret: "sek"}}},
		}}},
	})
	if err != nil {
		t.Fatalf("Create inject: %v", err)
	}
	inject := got["network"].(map[string]any)["rules"].([]any)[0].(map[string]any)["action"].(map[string]any)["inject"].([]any)
	if inject[0].(map[string]any)["header"] != "Authorization" || inject[0].(map[string]any)["secret"] != "sek" {
		t.Fatalf("inject=%v, want Authorization/sek", inject)
	}

	_, err = client.Create(context.Background(), CreateOptions{
		Network: NetworkOptions{Rules: []Rule{{
			Name:   "scoped",
			Match:  Match{Host: "*.example.com"},
			Action: Action{Allow: true, Inject: []Inject{{Header: "Authorization", Secret: "sek"}}},
		}}},
	})
	if err != nil {
		t.Fatalf("wildcard inject rejected: %v", err)
	}
	host := got["network"].(map[string]any)["rules"].([]any)[0].(map[string]any)["match"].(map[string]any)["host"]
	if host != "*.example.com" {
		t.Fatalf("host=%v, want *.example.com", host)
	}

	_, err = client.Create(context.Background(), CreateOptions{
		Network: NetworkOptions{Rules: []Rule{{
			Name:   "wide",
			Match:  Match{Host: "*", Port: 8443, Scheme: "https"},
			Action: Action{Allow: true},
		}}},
	})
	if err != nil {
		t.Fatalf("Create custom port: %v", err)
	}
	match := got["network"].(map[string]any)["rules"].([]any)[0].(map[string]any)["match"].(map[string]any)
	if match["port"].(float64) != 8443 || match["scheme"] != "https" || match["host"] != "*" {
		t.Fatalf("match=%v, want * port 8443 https", match)
	}
}

func TestCreateRejectsOversizedInjectSecret(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-env"))
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-env"})
	_, err := client.Create(context.Background(), CreateOptions{
		Network: NetworkOptions{
			Rules: []Rule{{
				Name:  "r1",
				Match: Match{Host: "api.example.com"},
				Action: Action{
					Allow:  true,
					Inject: []Inject{{Header: "Authorization", Secret: strings.Repeat("x", secretMaxBytes+1)}},
				},
			}},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "exceeds 2048 bytes") {
		t.Fatalf("err=%v, want inject.secret cap", err)
	}
	if called {
		t.Fatal("server was called despite client-side validation failure")
	}
}

func TestCreateAcceptsInjectSecretAtCap(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-env"))
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-env", Timeout: 300 * time.Second})
	_, err := client.Create(context.Background(), CreateOptions{
		Network: NetworkOptions{
			Rules: []Rule{{
				Name:  "r1",
				Match: Match{Host: "api.example.com"},
				Action: Action{
					Allow:  true,
					Inject: []Inject{{Header: "Authorization", Secret: strings.Repeat("x", secretMaxBytes)}},
				},
			}},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
}

func TestMatchValidateAcceptsLegacySchemeOnly(t *testing.T) {
	// Scheme alone (no port) filters HTTP vs HTTPS on the default {80, 443}
	// set — the classic behavior, not the port-scoped feature.
	m := Match{Host: "api.example.com", Scheme: "HTTPS"}
	if err := m.validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if got := m.normalized().Scheme; got != "https" {
		t.Fatalf("normalized scheme=%q, want https", got)
	}
}

func TestCreateRejectsAllowOutDomainWithoutDenyAll(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-env"))
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-env"})
	_, err := client.Create(context.Background(), CreateOptions{
		Network: NetworkOptions{AllowOut: []string{"example.com"}},
	})
	if err == nil || !strings.Contains(err.Error(), "deny_out") {
		t.Fatalf("err=%v, want allow_out domain guard", err)
	}
	if called {
		t.Fatal("request should not be sent when validation fails")
	}
}

func TestCreateRejectsAllowOutDomainWhenOnlyAllowPublicTrafficDisabled(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-env"))
	}))
	defer server.Close()

	allowPublic := false
	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-env"})
	_, err := client.Create(context.Background(), CreateOptions{
		Network: NetworkOptions{
			AllowPublicTraffic: &allowPublic,
			AllowOut:           []string{"api.example.com"},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "deny_out") {
		t.Fatalf("err=%v, want allow_out domain guard", err)
	}
	if called {
		t.Fatal("request should not be sent when validation fails")
	}
}

func TestCreateAcceptsAllowOutDomainWhenInternetAccessDisabled(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, sandboxJSON(testSandboxID, "tpl-env"))
	}))
	defer server.Close()

	disableInternet := false
	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-env"})
	_, err := client.Create(context.Background(), CreateOptions{
		AllowInternetAccess: &disableInternet,
		Network: NetworkOptions{
			AllowOut: []string{"api.example.com"},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got["allow_internet_access"] != false {
		t.Fatalf("allow_internet_access=%#v, want false", got["allow_internet_access"])
	}
	if _, ok := got["allowInternetAccess"]; ok {
		t.Fatalf("the create body must not carry camelCase allowInternetAccess: %#v", got)
	}
	network, ok := got["network"].(map[string]any)
	if !ok {
		t.Fatalf("network=%#v", got["network"])
	}
	assertStringSlice(t, network["allowOut"], []string{"api.example.com"})
}

func TestInjectRender(t *testing.T) {
	if got := (Inject{Secret: "tok"}).Render(); got != "tok" {
		t.Fatalf("default render=%q", got)
	}
	if got := (Inject{Secret: "tok", Format: "Bearer ${SECRET}"}).Render(); got != "Bearer tok" {
		t.Fatalf("formatted render=%q", got)
	}
}

func TestSnapshotLifecycle(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/snapshots":
			// The server rejects an empty/null body with 422, so an empty name
			// must still produce a JSON object body (not a nil/absent body).
			raw, _ := io.ReadAll(r.Body)
			trimmed := strings.TrimSpace(string(raw))
			if trimmed == "" || trimmed == "null" {
				t.Fatalf("CreateSnapshot sent empty/null body: %q", trimmed)
			}
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("CreateSnapshot body not a JSON object: %q (%v)", trimmed, err)
			}
			fmt.Fprint(w, `{"snapshotID":"snap-1","names":["n1"]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/snapshots":
			if r.URL.Query().Get("sandboxID") != testSandboxID || r.URL.Query().Get("limit") != "50" {
				t.Fatalf("query=%s", r.URL.RawQuery)
			}
			if r.URL.Query().Get("name") != "prod" {
				t.Fatalf("name query=%s", r.URL.RawQuery)
			}
			w.Header().Set("x-next-token", "tok-2")
			fmt.Fprint(w, `[{"snapshotID":"snap-1","names":["n1"]}]`)
		case r.Method == http.MethodDelete && r.URL.Path == "/templates/snap-1":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/rollback":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["snapshotID"] != "snap-1" {
				t.Fatalf("rollback body=%#v", body)
			}
			fmt.Fprint(w, `{"status":"success"}`)
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}
	ctx := context.Background()

	snap, err := sb.CreateSnapshot(ctx, "")
	if err != nil || snap.SnapshotID != "snap-1" || len(snap.Names) != 1 {
		t.Fatalf("CreateSnapshot=%#v err=%v", snap, err)
	}

	items, next, err := client.ListSnapshots(ctx, ListSnapshotsOptions{SandboxID: testSandboxID, Limit: 50, Name: "prod"})
	if err != nil || len(items) != 1 || next != "tok-2" {
		t.Fatalf("ListSnapshots items=%#v next=%q err=%v", items, next, err)
	}

	deleted, err := client.DeleteSnapshot(ctx, "snap-1")
	if err != nil || !deleted {
		t.Fatalf("DeleteSnapshot deleted=%v err=%v", deleted, err)
	}
	if _, err := client.DeleteSnapshot(ctx, ""); err == nil {
		t.Fatal("DeleteSnapshot without id returned nil error")
	}

	result, err := sb.Rollback(ctx, "snap-1")
	if err != nil || result["status"] != "success" {
		t.Fatalf("Rollback=%#v err=%v", result, err)
	}
}

func TestSnapshotTTLContract(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["ttlSeconds"] != float64(60) {
			t.Errorf("TTL body = %#v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"snapshotID":"snap-ttl","expiresAt":"2030-01-01T00:00:00Z"}`)
	}))
	defer server.Close()
	sb := &Sandbox{client: NewClient(Config{APIURL: server.URL}), SandboxID: testSandboxID}
	info, err := sb.CreateSnapshot(context.Background(), "", CreateSnapshotOptions{TTLSeconds: 60})
	if err != nil || info.ExpiresAt != "2030-01-01T00:00:00Z" {
		t.Fatalf("info=%#v err=%v", info, err)
	}
	for _, ttl := range []int64{-1, 9_223_372_037} {
		if _, err := sb.CreateSnapshot(context.Background(), "", CreateSnapshotOptions{TTLSeconds: ttl}); err == nil {
			t.Fatalf("invalid TTL %d accepted", ttl)
		}
	}
	if requests != 1 {
		t.Fatalf("invalid TTL reached server: %d requests", requests)
	}
}

func TestDeleteSnapshotByNameNotFoundAndAmbiguous(t *testing.T) {
	// Mirrors CubeAPI resolve_snapshot_delete_target: snap- id or name, 404 for unknown, 409 for ambiguous.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("snapshot_only") != "true" {
			t.Errorf("%s %s missing snapshot_only=true", r.Method, r.URL)
		}
		switch r.URL.Path {
		case "/templates/snap-1", "/templates/prod":
			w.WriteHeader(http.StatusNoContent)
		case "/templates/unknown":
			// Server phrases it "snapshot ... not found"; SDK must still yield (false, nil).
			http.Error(w, `{"message":"snapshot unknown not found"}`, http.StatusNotFound)
		case "/templates/dup":
			http.Error(w, `{"message":"snapshot name \"dup\" is ambiguous"}`, http.StatusConflict)
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	ctx := context.Background()

	if deleted, err := client.DeleteSnapshot(ctx, "prod"); err != nil || !deleted {
		t.Fatalf("DeleteSnapshot by name: deleted=%v err=%v", deleted, err)
	}
	if deleted, err := client.DeleteSnapshot(ctx, "unknown"); err != nil || deleted {
		t.Fatalf("DeleteSnapshot unknown: deleted=%v err=%v (want false, nil)", deleted, err)
	}
	if _, err := client.DeleteSnapshot(ctx, "dup"); err == nil {
		t.Fatal("DeleteSnapshot ambiguous name returned nil error")
	}
}

func TestDeleteSnapshotEscapesNameInPath(t *testing.T) {
	var gotPath, gotQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.EscapedPath(), r.URL.RawQuery
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	if deleted, err := client.DeleteSnapshot(context.Background(), "team/app:v1?x#y%41"); err != nil || !deleted {
		t.Fatalf("DeleteSnapshot deleted=%v err=%v", deleted, err)
	}
	if gotPath != "/templates/team%2Fapp:v1%3Fx%23y%2541" || gotQuery != "snapshot_only=true" {
		t.Fatalf("path=%q query=%q", gotPath, gotQuery)
	}
}

func TestCloneDeletesSnapshotAfterLastCloneIsKilled(t *testing.T) {
	var created atomic.Int32
	var snapshotDeletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/snapshots"):
			fmt.Fprint(w, `{"snapshotID":"snap-clone"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			id := created.Add(1)
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, sandboxJSON(fmt.Sprintf("clone-%d", id), "snap-clone"))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/templates/snap-clone":
			snapshotDeletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	source := &Sandbox{client: client, SandboxID: testSandboxID}
	clones, err := source.Clone(context.Background(), CloneOptions{N: 2})
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	if snapshotDeletes.Load() != 0 {
		t.Fatalf("snapshot deleted before clones were killed")
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(clones))
	for _, clone := range clones {
		wg.Add(1)
		go func(clone *Sandbox) {
			defer wg.Done()
			errs <- clone.Kill(context.Background())
		}(clone)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("kill clone: %v", err)
		}
	}
	if err := clones[1].Kill(context.Background()); err != nil {
		t.Fatalf("repeat kill last clone: %v", err)
	}
	if got := snapshotDeletes.Load(); got != 1 {
		t.Fatalf("snapshotDeletes=%d, want 1", got)
	}
}

func TestCloneKillsSiblingsOnFailure(t *testing.T) {
	var created, killed, snapshotDeletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/snapshots"):
			fmt.Fprint(w, `{"snapshotID":"snap-1"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			id := created.Add(1)
			if id == 2 { // fail the second clone
				http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, sandboxJSON(fmt.Sprintf("clone-%d", id), "snap-1"))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			killed.Add(1)
			http.Error(w, `{"message":"transient kill failure"}`, http.StatusInternalServerError)
		case r.Method == http.MethodDelete && r.URL.Path == "/templates/snap-1":
			snapshotDeletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}
	if _, err := sb.Clone(context.Background(), CloneOptions{N: 2}); err == nil {
		t.Fatal("Clone with a failing create returned nil error")
	}
	if got := killed.Load(); got != 1 {
		t.Fatalf("killed=%d, want 1 surviving sibling cleanup attempted", got)
	}
	if got := snapshotDeletes.Load(); got != 1 {
		t.Fatalf("snapshotDeletes=%d, want 1 after sibling kill failure", got)
	}
}

func TestForkRejectsCountOutOfRange(t *testing.T) {
	sb := &Sandbox{}
	for _, count := range []int{0, -3, 101} {
		if _, err := sb.Fork(context.Background(), ForkOptions{Count: IntPtr(count)}); err == nil {
			t.Fatalf("Fork(count=%d) returned nil error", count)
		}
	}
}

func TestForkNilCountDefaultsToOne(t *testing.T) {
	var gotCount any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/fork":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotCount = body["count"]
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `[{%s}]`, sandboxField("fork-1"))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}
	forks, err := sb.Fork(context.Background(), ForkOptions{})
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if len(forks) != 1 || forks[0].Err != nil || forks[0].Sandbox == nil {
		t.Fatalf("forks=%#v, want one success", forks)
	}
	if gotCount != float64(1) {
		t.Fatalf("count=%v, want 1", gotCount)
	}
}

func TestForkForwardsCountAndTimeout(t *testing.T) {
	var gotCount, gotTimeout any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/fork":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotCount = body["count"]
			gotTimeout = body["timeout"]
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `[{%s},{%s}]`, sandboxField("fork-1"), sandboxField("fork-2"))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}
	forks, err := sb.Fork(context.Background(), ForkOptions{Count: IntPtr(2), Timeout: DurationPtr(60 * time.Second)})
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if len(forks) != 2 || forks[0].Err != nil || forks[0].Sandbox == nil {
		t.Fatalf("forks=%#v", forks)
	}
	if gotCount != float64(2) {
		t.Fatalf("count=%v, want 2", gotCount)
	}
	if gotTimeout != float64(60) {
		t.Fatalf("timeout=%v, want 60", gotTimeout)
	}
	if err := forks[0].Sandbox.Kill(context.Background()); err != nil {
		t.Fatalf("kill fork: %v", err)
	}
}

func TestForkRejectsResultCountMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/fork":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `[{%s}]`, sandboxField("fork-1")) // 1 entry, count=3
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}
	_, err := sb.Fork(context.Background(), ForkOptions{Count: IntPtr(3)})
	if err == nil || !strings.Contains(err.Error(), "expected 3") {
		t.Fatalf("err=%v, want result count mismatch", err)
	}
}

func TestForkKeepsSuccessfulSiblingsAndReportsFailures(t *testing.T) {
	var killed atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/fork":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `[`+
				`{`+sandboxField("fork-1")+`},`+
				`{"error":{"code":130409,"message":"fork 2 failed"}},`+
				`{`+sandboxField("fork-3")+`},`+
				`{`+sandboxField("fork-4")+`},`+
				`{"error":{"code":130409,"message":"fork 5 failed"}}`+
				`]`)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			killed.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}
	forks, err := sb.Fork(context.Background(), ForkOptions{Count: IntPtr(5)})
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if len(forks) != 5 {
		t.Fatalf("len(forks)=%d, want 5", len(forks))
	}
	var ok []*Sandbox
	for _, f := range forks {
		if f.Err != nil {
			continue
		}
		ok = append(ok, f.Sandbox)
	}
	if len(ok) != 3 {
		t.Fatalf("successful forks=%d, want 3", len(ok))
	}
	if got := killed.Load(); got != 0 {
		t.Fatalf("fork killed %d successful siblings, want 0", got)
	}
	for _, f := range forks {
		if f.Err == nil {
			continue
		}
		if !strings.Contains(f.Err.Error(), "fork ") {
			t.Fatalf("unexpected error: %v", f.Err)
		}
	}
	// Fork results are independent running sandboxes; a Kill succeeds and does
	// not touch any shared snapshot (the backend manages the snapshot lifecycle).
	for _, f := range ok {
		if err := f.Kill(context.Background()); err != nil {
			t.Fatalf("kill fork %s: %v", f.SandboxID, err)
		}
	}
	if got := killed.Load(); got != int32(len(ok)) {
		t.Fatalf("killed=%d, want %d after explicit kills", got, len(ok))
	}
}

func TestForkReturnsErrorsWhenEveryForkFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/fork":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `[`+
				`{"error":{"code":130409,"message":"boom"}},`+
				`{"error":{"code":130409,"message":"boom"}},`+
				`{"error":{"code":130409,"message":"boom"}}`+
				`]`)
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}
	forks, err := sb.Fork(context.Background(), ForkOptions{Count: IntPtr(3)})
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if len(forks) != 3 {
		t.Fatalf("len(forks)=%d, want 3", len(forks))
	}
	for _, f := range forks {
		if f.Err == nil {
			t.Fatalf("expected an error, got sandbox %#v", f.Sandbox)
		}
		apiErr, ok := f.Err.(*APIError)
		if !ok || apiErr.RetCode != 130409 || apiErr.StatusCode != 0 {
			t.Fatalf("fork error=%v, want APIError RetCode=130409 StatusCode=0", f.Err)
		}
	}
}

// Fork must not inherit the control-plane RequestTimeout: the fork route is
// budgeted for minutes server-side.
func TestForkIgnoresControlRequestTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `[{"sandbox":{"sandboxID":"sb-fork-1"}}]`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, RequestTimeout: 50 * time.Millisecond})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}
	forks, err := sb.Fork(context.Background(), ForkOptions{})
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if len(forks) != 1 || forks[0].Err != nil || forks[0].Sandbox == nil {
		t.Fatalf("forks=%#v, want one success", forks)
	}
}

func TestForkRequestTimeoutOverride(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `[{"sandbox":{"sandboxID":"sb-fork-1"}}]`)
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}
	if _, err := sb.Fork(context.Background(), ForkOptions{RequestTimeout: DurationPtr(100 * time.Millisecond)}); err == nil {
		t.Fatal("Fork: want deadline error, got nil")
	}
}

func TestForkWholeRequestFailureRaises(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/fork":
			http.Error(w, `{"message":"sandbox not found"}`, http.StatusNotFound)
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL, Timeout: 300 * time.Second})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}
	if _, err := sb.Fork(context.Background(), ForkOptions{Count: IntPtr(3)}); err == nil {
		t.Fatal("Fork with a failing whole request returned nil error")
	}
}

func TestFilesWriteOctetStreamThenMultipartFallback(t *testing.T) {
	var contentTypes []string
	var usernames []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/files" {
			t.Fatalf("request=%s %s", r.Method, r.URL.Path)
		}
		ct := r.Header.Get("Content-Type")
		contentTypes = append(contentTypes, ct)
		usernames = append(usernames, r.URL.Query().Get("username"))
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasPrefix(ct, "application/octet-stream") {
			http.Error(w, "use multipart", http.StatusBadRequest) // force fallback
			return
		}
		if !strings.HasPrefix(ct, "multipart/form-data") {
			t.Fatalf("unexpected content-type %q", ct)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-files", EnvdAccessToken: "tok"}

	if err := sb.Files().ForUser("app").Write(context.Background(), "/tmp/x.txt", []byte("hi")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if len(contentTypes) != 2 {
		t.Fatalf("attempts=%d, want 2 (octet-stream then multipart)", len(contentTypes))
	}
	if len(usernames) != 2 || usernames[0] != "app" || usernames[1] != "app" {
		t.Fatalf("usernames=%v, want app on both upload attempts", usernames)
	}
	if _, _, err := mime.ParseMediaType(contentTypes[1]); err != nil {
		t.Fatalf("multipart content-type=%q: %v", contentTypes[1], err)
	}

	contentTypes = nil
	usernames = nil
	if err := sb.Files().Write(context.Background(), "/tmp/unscoped.txt", []byte("hi")); err != nil {
		t.Fatalf("unscoped Write: %v", err)
	}
	if len(contentTypes) != 2 {
		t.Fatalf("unscoped attempts=%d, want 2 (octet-stream then multipart)", len(contentTypes))
	}
	if len(usernames) != 2 || usernames[0] != "" || usernames[1] != "" {
		t.Fatalf("unscoped usernames=%v, want empty on both upload attempts", usernames)
	}
	if _, _, err := mime.ParseMediaType(contentTypes[1]); err != nil {
		t.Fatalf("unscoped multipart content-type=%q: %v", contentTypes[1], err)
	}
}

func TestCommandsRunSendsUserAuthHeader(t *testing.T) {
	var auth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", connectContentType)
		w.Write(connectEnvelope(0, `{"event":{"end":{"exitCode":0,"exited":true}}}`))
		w.Write(connectEnvelope(connectEndStreamFlag, `{}`))
	}))
	defer server.Close()

	host, port := serverHostPort(t, server.URL)
	client := NewClient(Config{ProxyNodeIP: host, ProxyPortHTTP: port, SandboxDomain: "cube.test", RequestTimeout: time.Second})
	sb := &Sandbox{client: client, SandboxID: "sb-proc"}

	if _, err := sb.Commands().Run(context.Background(), "id", CommandOptions{User: "app"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if auth != basicAuthUser("app") {
		t.Fatalf("Authorization=%q, want %q", auth, basicAuthUser("app"))
	}
	// Empty user defaults to root.
	if basicAuthUser("") != basicAuthUser("root") {
		t.Fatal("empty user should default to root")
	}
}

func TestSnapshotAndPauseRemoteStatus(t *testing.T) {
	var snapPolls, pausePolls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+testSandboxID+"/snapshots":
			fmt.Fprint(w, `{"snapshotID":"snap-r1","backend":"cubestor","remoteStatus":"pending"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/snapshots":
			snapPolls++
			status := "uploading"
			if snapPolls >= 2 {
				status = "ready"
			}
			fmt.Fprintf(w, `[{"snapshotID":"snap-r1","backend":"cubestor","remoteStatus":%q}]`, status)
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/"+testSandboxID:
			pausePolls++
			switch pausePolls {
			case 1:
				fmt.Fprint(w, `{"sandboxID":"sb-1","templateID":"tpl-1","state":"pausing"}`)
			case 2:
				fmt.Fprint(w, `{"sandboxID":"sb-1","templateID":"tpl-1","state":"paused","backend":"cubestor","pauseSnapshotID":"snap-p1","pauseRemoteStatus":"uploading"}`)
			default:
				fmt.Fprint(w, `{"sandboxID":"sb-1","templateID":"tpl-1","state":"paused","backend":"cubestor","pauseSnapshotID":"snap-p1","pauseRemoteStatus":"ready"}`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}

	created, err := sb.CreateSnapshot(context.Background(), "")
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if created.Backend != "cubestor" || created.RemoteStatus != "pending" || created.IsRemoteReady() {
		t.Fatalf("unexpected created=%#v", created)
	}

	snap, err := client.WaitSnapshotRemoteReady(context.Background(), created.SnapshotID, 5*time.Second, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitSnapshotRemoteReady: %v", err)
	}
	if !snap.IsRemoteReady() || snap.Backend != "cubestor" || snapPolls != 2 {
		t.Fatalf("unexpected snap=%#v polls=%d", snap, snapPolls)
	}

	info, err := sb.WaitPauseRemoteReady(context.Background(), 5*time.Second, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("WaitPauseRemoteReady: %v", err)
	}
	if pausePolls != 3 || !info.IsPauseRemoteReady() || info.PauseSnapshotID != "snap-p1" || info.Backend != "cubestor" {
		t.Fatalf("unexpected info=%#v pausePolls=%d", info, pausePolls)
	}
}

func TestRemoteStatusErrorsOnEmptyOrFailed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/snapshots":
			if r.URL.Query().Get("name") == "snap-local" {
				fmt.Fprint(w, `[{"snapshotID":"snap-local","backend":"xfs"}]`)
			} else {
				fmt.Fprint(w, `[{"snapshotID":"snap-fail","backend":"cubestor","remoteStatus":"failed"}]`)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/"+testSandboxID:
			fmt.Fprint(w, `{"sandboxID":"sb-1","templateID":"tpl-1","state":"paused","backend":"xfs"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := NewClient(Config{APIURL: server.URL})
	sb := &Sandbox{client: client, SandboxID: testSandboxID}

	if _, err := client.WaitSnapshotRemoteReady(context.Background(), "snap-local", time.Second, 5*time.Millisecond); err == nil {
		t.Fatal("expected error when snapshot has no remoteStatus")
	}
	if _, err := client.WaitSnapshotRemoteReady(context.Background(), "snap-fail", time.Second, 5*time.Millisecond); err == nil {
		t.Fatal("expected error when snapshot remoteStatus is failed")
	}
	if _, err := sb.WaitPauseRemoteReady(context.Background(), time.Second, 5*time.Millisecond); err == nil {
		t.Fatal("expected error when paused sandbox has no pauseRemoteStatus")
	}

	// Blank snapshot ID returns (nil, nil) without calling the server.
	var called bool
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer emptySrv.Close()
	emptyClient := NewClient(Config{APIURL: emptySrv.URL})
	got, err := emptyClient.GetSnapshot(context.Background(), "   ")
	if err != nil || got != nil || called {
		t.Fatalf("blank GetSnapshot got=%v err=%v called=%v", got, err, called)
	}

	// Timeout while stuck in pausing reports last status "pausing".
	pausingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"sandboxID":"sb-1","templateID":"tpl-1","state":"pausing"}`)
	}))
	defer pausingSrv.Close()
	pausingSb := &Sandbox{client: NewClient(Config{APIURL: pausingSrv.URL}), SandboxID: testSandboxID}
	_, err = pausingSb.WaitPauseRemoteReady(context.Background(), 20*time.Millisecond, 5*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), `last status: "pausing"`) {
		t.Fatalf("expected pausing timeout error, got %v", err)
	}
}

func TestRemoteReadyRejectsLateSuccess(t *testing.T) {
	// Simulate a transport that returns a successful response even after cancellation.
	const timeout = 50 * time.Millisecond
	client := NewClient(Config{}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		time.Sleep(2 * timeout)
		body := `{"sandboxID":"sb-1","state":"paused","pauseRemoteStatus":"ready"}`
		if req.URL.Path == "/snapshots" {
			body = `[{"snapshotID":"snap-1","remoteStatus":"ready"}]`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}))
	sb := &Sandbox{client: client, SandboxID: "sb-1"}

	t.Run("snapshot", func(t *testing.T) {
		_, err := client.WaitSnapshotRemoteReady(context.Background(), "snap-1", timeout, time.Second)
		require.ErrorContains(t, err, "remoteStatus did not reach")
	})
	t.Run("pause", func(t *testing.T) {
		_, err := sb.WaitPauseRemoteReady(context.Background(), timeout, time.Second)
		require.ErrorContains(t, err, "pauseRemoteStatus did not reach")
	})
}
