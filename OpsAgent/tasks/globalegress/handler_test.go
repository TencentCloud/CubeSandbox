package globalegress

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/OpsAgent/internal/upstream"
)

type fakePuller struct {
	resp *upstream.GlobalEgressSpecResponse
	err  error
}

func (f *fakePuller) PullGlobalEgressSpec(_ context.Context, _ string) (*upstream.GlobalEgressSpecResponse, error) {
	return f.resp, f.err
}

func TestPushAndReconcile(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "conf.yaml")
	if err := os.WriteFile(confPath, []byte(sampleDynamicConf), 0644); err != nil {
		t.Fatal(err)
	}

	puller := &fakePuller{}
	d := New("node-1", confPath, 3, puller)

	// 1. Valid push applies cleanly.
	now := time.Now().UTC().Truncate(time.Second)
	body, _ := json.Marshal(pushRequest{
		RequestID: "req-1",
		Revision:  2,
		Spec: &Spec{
			DenyOut:             []string{"10.0.0.0/8"},
			AllowOut:            []string{"10.96.0.10:53:udp"},
			AutoAllowDefaultDNS: true,
			AutoDenyNodeLocal:   true,
			UpdatedAt:           now,
		},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/config/global-egress", bytes.NewReader(body))
	d.handlePush(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp pushResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.Applied || resp.Noop {
		t.Fatalf("unexpected push resp: %+v err=%v", resp, err)
	}

	// 2. Same spec push returns noop=true.
	rec2 := httptest.NewRecorder()
	d.handlePush(rec2, httptest.NewRequest(http.MethodPost, "/api/v1/config/global-egress", bytes.NewReader(body)))
	var resp2 pushResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
	if !resp2.Applied || !resp2.Noop {
		t.Fatalf("expected noop on duplicate push, got %+v", resp2)
	}

	// 3. Invalid spec returns HTTP 200 with applied=false and error message.
	badBody, _ := json.Marshal(pushRequest{
		RequestID: "req-bad",
		Revision:  3,
		Spec:      &Spec{DenyOut: []string{"not-a-cidr"}},
	})
	recBad := httptest.NewRecorder()
	d.handlePush(recBad, httptest.NewRequest(http.MethodPost, "/api/v1/config/global-egress", bytes.NewReader(badBody)))
	if recBad.Code != http.StatusOK {
		t.Fatalf("expected 200 on validation rejection, got %d", recBad.Code)
	}
	var respBad pushResponse
	_ = json.Unmarshal(recBad.Body.Bytes(), &respBad)
	if respBad.Applied || respBad.Error == "" {
		t.Fatalf("expected applied=false + error, got %+v", respBad)
	}

	// 4. Reconcile heals file drift from upstream.
	puller.resp = &upstream.GlobalEgressSpecResponse{
		Managed:  true,
		Revision: 3,
		Spec: &upstream.GlobalEgressSpec{
			DenyOut:             []string{"10.0.0.0/8", "169.254.0.0/16"},
			AllowOut:            []string{"10.20.0.5:443:tcp"},
			AutoAllowDefaultDNS: true,
			AutoDenyNodeLocal:   false,
			UpdatedAt:           now.Add(time.Second),
		},
	}
	d.Reconcile(context.Background())
	after, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := Effective(string(after))
	if err != nil || eff == nil || len(eff.DenyOut) != 2 || eff.AutoDenyNodeLocal {
		t.Fatalf("unexpected effective spec after reconcile: %+v err=%v", eff, err)
	}
}

func TestAuthoritativeReconcileOverridesPoisonedPush(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "conf.yaml")
	if err := os.WriteFile(confPath, []byte(sampleDynamicConf), 0644); err != nil {
		t.Fatal(err)
	}

	puller := &fakePuller{}
	d := New("node-1", confPath, 3, puller)

	// Poison with MaxInt64 revision and far-future timestamp via Push.
	future := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	poisonBody, _ := json.Marshal(pushRequest{
		RequestID: "poison",
		Revision:  1<<62 - 1,
		Spec: &Spec{
			DenyOut:             []string{},
			AllowOut:            []string{},
			AutoAllowDefaultDNS: false,
			AutoDenyNodeLocal:   false,
			UpdatedAt:           future,
		},
	})
	rec := httptest.NewRecorder()
	d.handlePush(rec, httptest.NewRequest(http.MethodPost, "/api/v1/config/global-egress", bytes.NewReader(poisonBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("poison push status=%d", rec.Code)
	}

	// Authoritative Reconcile with lower revision + current timestamp MUST
	// override the poisoned file and reset the watermark.
	now := time.Now().UTC().Truncate(time.Second)
	puller.resp = &upstream.GlobalEgressSpecResponse{
		Managed:  true,
		Revision: 5,
		Spec: &upstream.GlobalEgressSpec{
			DenyOut:             []string{"10.0.0.0/8", "169.254.0.0/16"},
			AllowOut:            []string{"10.96.0.10:53:udp"},
			AutoAllowDefaultDNS: true,
			AutoDenyNodeLocal:   true,
			UpdatedAt:           now,
		},
	}
	d.Reconcile(context.Background())

	after, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := Effective(string(after))
	if err != nil || eff == nil || len(eff.DenyOut) != 2 || !eff.AutoDenyNodeLocal {
		t.Fatalf("reconcile failed to override poisoned push: eff=%+v err=%v", eff, err)
	}
	if d.lastAppliedRevision != 5 || !d.lastAppliedAt.Equal(now) {
		t.Fatalf("watermark not reset to authoritative values: rev=%d at=%v", d.lastAppliedRevision, d.lastAppliedAt)
	}
}

func TestSelfHealsCorruptedLocalGlobalEgressBlock(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "conf.yaml")
	corrupted := `common:
  global_egress_policy:
    deny_out:
      - "10.0.0.1"
    allow_out: []
    auto_allow_default_dns: true
    auto_deny_node_local: true

host:
  scheduler_label: "default-cluster"
`
	if err := os.WriteFile(confPath, []byte(corrupted), 0644); err != nil {
		t.Fatal(err)
	}

	d := New("node-1", confPath, 3, &fakePuller{})
	body, _ := json.Marshal(pushRequest{
		RequestID: "heal-1",
		Revision:  1,
		Spec: &Spec{
			DenyOut:             []string{"10.0.0.0/8"},
			AllowOut:            []string{},
			AutoAllowDefaultDNS: true,
			AutoDenyNodeLocal:   true,
			UpdatedAt:           time.Now().UTC(),
		},
	})
	rec := httptest.NewRecorder()
	d.handlePush(rec, httptest.NewRequest(http.MethodPost, "/api/v1/config/global-egress", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp pushResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.Applied || resp.Noop || resp.Error != "" {
		t.Fatalf("expected self-heal apply, got %+v err=%v", resp, err)
	}
	after, _ := os.ReadFile(confPath)
	eff, err := Effective(string(after))
	if err != nil || eff == nil || len(eff.DenyOut) != 1 || eff.DenyOut[0] != "10.0.0.0/8" {
		t.Fatalf("expected healed conf.yaml, got eff=%+v err=%v", eff, err)
	}
}

func TestPushRejectsOversizedBodyAndRoutes(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "conf.yaml")
	_ = os.WriteFile(confPath, []byte(sampleDynamicConf), 0644)
	d := New("node-1", confPath, 3, &fakePuller{})

	if routes := d.Routes(); routes["POST /api/v1/config/global-egress"] == nil {
		t.Fatal("missing POST /api/v1/config/global-egress route")
	}

	oversized := bytes.Repeat([]byte("a"), maxPushBodyBytes+1024)
	rec := httptest.NewRecorder()
	d.handlePush(rec, httptest.NewRequest(http.MethodPost, "/api/v1/config/global-egress", bytes.NewReader(oversized)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized body, got %d", rec.Code)
	}
}
