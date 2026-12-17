// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package webhook

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/config"
)

func TestSignAndVerifyPayloadV1(t *testing.T) {
	secret := "whsec_test_secret_123"
	body := []byte(`{"id":"evt-1","type":"sandbox.lifecycle.created","sandbox_id":"sb-1"}`)

	sum := sha256.Sum256(append([]byte(secret), body...))
	want := strings.TrimRight(base64.StdEncoding.EncodeToString(sum[:]), "=")

	got := SignPayloadV1(secret, body)
	require.Equal(t, want, got)
	require.NotContains(t, got, "=", "E2B v1 base64 signature must omit trailing padding")

	require.True(t, VerifySignatureV1(secret, body, SignatureVersionV1, got))
	require.False(t, VerifySignatureV1("wrong-secret", body, SignatureVersionV1, got))
	require.False(t, VerifySignatureV1(secret, append(body, ' '), SignatureVersionV1, got))
	require.False(t, VerifySignatureV1(secret, body, "v2", got))
	require.False(t, VerifySignatureV1(secret, body, "", got))
	require.False(t, VerifySignatureV1(secret, body, SignatureVersionV1, ""))
	require.False(t, VerifySignatureV1("", body, SignatureVersionV1, got))
}

func TestSenderSignsConfiguredSubscriptionsAndOmitsWhenUnconfigured(t *testing.T) {
	t.Setenv("TEST_SENDER_WEBHOOK_SECRET", "env-secret-value")

	type captured struct {
		subID   string
		sig     string
		version string
		body    []byte
	}
	gotCh := make(chan captured, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotCh <- captured{
			subID:   r.Header.Get("e2b-webhook-id"),
			sig:     r.Header.Get(HeaderSignature),
			version: r.Header.Get(HeaderSignatureVersion),
			body:    b,
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := localConf()
	c.Subscriptions = []config.WebhookSubscription{
		{ID: "sub-inline", Enabled: true, URL: srv.URL, Events: []string{TypeCreated}, Secret: "inline-secret-value"},
		{ID: "sub-env", Enabled: true, URL: srv.URL, Events: []string{TypeCreated}, SecretEnv: "TEST_SENDER_WEBHOOK_SECRET"},
		{ID: "sub-unsigned", Enabled: true, URL: srv.URL, Events: []string{TypeCreated}},
	}
	s := NewSender(c)
	defer s.Close()

	for _, tc := range []struct {
		subID  string
		secret string
	}{
		{"sub-inline", "inline-secret-value"},
		{"sub-env", "env-secret-value"},
		{"sub-unsigned", ""},
	} {
		task := testTask()
		task.SubscriptionID = tc.subID
		task.Target = srv.URL
		res := s.Send(testCtx, task, uuid.NewString())
		require.True(t, res.Succeeded)
		require.Equal(t, http.StatusNoContent, res.Summary.HTTPStatus)

		rec := <-gotCh
		require.Equal(t, tc.subID, rec.subID)
		if tc.secret == "" {
			require.Empty(t, rec.sig)
			require.Empty(t, rec.version)
		} else {
			require.Equal(t, SignatureVersionV1, rec.version)
			require.True(t, VerifySignatureV1(tc.secret, rec.body, rec.version, rec.sig))
		}
	}
}

func TestSenderFailsClosedWhenSecretEnvUnresolved(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := localConf()
	c.Subscriptions = []config.WebhookSubscription{
		{ID: "sub-broken-env", Enabled: true, URL: srv.URL, Events: []string{TypeCreated}, SecretEnv: "UNSET_WEBHOOK_SECRET_FOR_TEST"},
	}
	s := NewSender(c)
	defer s.Close()

	task := testTask()
	task.SubscriptionID = "sub-broken-env"
	task.Target = srv.URL
	res := s.Send(testCtx, task, uuid.NewString())
	require.False(t, res.Succeeded)
	require.False(t, res.Attempted)
	require.Equal(t, "signing_failed", res.Summary.Code)
	require.Zero(t, hits.Load(), "sender must never silently downgrade a broken secret config to an unsigned request")
}

func TestRuntimeFanoutAndRetryPreserveValidSignatures(t *testing.T) {
	type delivery struct {
		path       string
		subID      string
		deliveryID string
		sig        string
		ver        string
		body       []byte
	}
	deliveries := make(chan delivery, 8)
	var retryHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		deliveries <- delivery{
			path:       r.URL.Path,
			subID:      r.Header.Get("e2b-webhook-id"),
			deliveryID: r.Header.Get("e2b-delivery-id"),
			sig:        r.Header.Get(HeaderSignature),
			ver:        r.Header.Get(HeaderSignatureVersion),
			body:       b,
		}
		if r.URL.Path == "/retry" && retryHits.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := localConf()
	c.MaxAttempts = 2
	c.Subscriptions = []config.WebhookSubscription{
		{ID: "signed-retry", Enabled: true, URL: srv.URL + "/retry", Events: []string{TypeCreated}, Secret: "secret-alpha"},
		{ID: "signed-other", Enabled: true, URL: srv.URL + "/other", Events: []string{TypeCreated}, Secret: "secret-beta"},
		{ID: "unsigned", Enabled: true, URL: srv.URL + "/plain", Events: []string{TypeCreated}},
	}
	p, err := testSubscriptions(c)
	require.NoError(t, err)
	store, err := NewMemoryDeliveryStore(c.Store.MaxRecords)
	require.NoError(t, err)
	sender := NewSender(c)
	opts := RuntimeOptions{
		IngressCapacity:       c.IngressCapacity,
		Workers:               c.Workers,
		RequestTimeout:        c.RequestTimeout,
		MaxAttempts:           c.MaxAttempts,
		StoreOperationTimeout: time.Second,
	}
	rt, err := NewRuntime(context.Background(), opts, p, store, sender)
	require.NoError(t, err)
	defer rt.Shutdown(context.Background())

	ev, err := Capture(CaptureInput{
		ID:         uuid.New(),
		Type:       TypeCreated,
		Origin:     OriginLifecycle,
		SandboxID:  "sb-signed",
		TemplateID: "tpl-1",
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Equal(t, PublishAccepted, rt.Publisher().TryPublish(ev).Status)

	var seen []delivery
	deadline := time.After(5 * time.Second)
	for len(seen) < 4 {
		select {
		case d := <-deliveries:
			seen = append(seen, d)
		case <-deadline:
			t.Fatalf("expected 4 deliveries (2 retry attempts + 2 fanout), got %d", len(seen))
		}
	}

	var retryAttempts []delivery
	var otherSeen, plainSeen bool
	for _, d := range seen {
		switch d.subID {
		case "signed-retry":
			require.Equal(t, SignatureVersionV1, d.ver)
			require.True(t, VerifySignatureV1("secret-alpha", d.body, d.ver, d.sig))
			retryAttempts = append(retryAttempts, d)
		case "signed-other":
			require.Equal(t, SignatureVersionV1, d.ver)
			require.True(t, VerifySignatureV1("secret-beta", d.body, d.ver, d.sig))
			require.False(t, VerifySignatureV1("secret-alpha", d.body, d.ver, d.sig))
			otherSeen = true
		case "unsigned":
			require.Empty(t, d.sig)
			require.Empty(t, d.ver)
			plainSeen = true
		default:
			t.Fatalf("unexpected subscription %s", d.subID)
		}
	}
	require.Len(t, retryAttempts, 2)
	require.NotEqual(t, retryAttempts[0].deliveryID, retryAttempts[1].deliveryID)
	require.Equal(t, retryAttempts[0].sig, retryAttempts[1].sig, "retry must send identical body and signature")
	require.True(t, otherSeen)
	require.True(t, plainSeen)
}
