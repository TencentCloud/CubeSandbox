// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestWebhookConfigIsolation(t *testing.T) {
	for _, block := range []string{"enabled: null", "subscriptions: [{id: 123, url: https://x.test, events: [sandbox.lifecycle.created]}]", "enabled: token-secret", "workers: nope", "workers: 0", "workers: 99999999", "request_timeout: forever", "request_timeout: 0s", "lease: 1s", "lease: 15s", "secret: token-secret", "secret_env: token-secret", "subscriptions: nope", "subscriptions: [{id: one, url: 'https://x.test', events: []}]", "store: {backend: unknown}", "store: {backend: redis}", "store: {redis: {nodes: localhost:6379}}", "store: {max_active: 8}", "store: {max_idle: 4}", "store: {terminal_retention: 24h}", "store: {max_records: 0}", "store: {max_records: 1000001}", "store: {operation_timeout: 1h}", "store: {operation_timeout: 2s}", "store: {redis: {nodes: new.test, password: secret, unknown: bad}}", "subscriptions: [{id: one, url: 'https://u:token-secret@x.test', events: [sandbox.lifecycle.created]}]", "subscriptions: [{id: one, url: 'https://x.test', events: [wrong]}]"} {
		t.Run(block, func(t *testing.T) {
			var c Config
			require.NoError(t, yaml.Unmarshal([]byte("common: {http_port: 8089}\nwebhooks:\n  "+block+"\n"), &c))
			require.True(t, c.Webhooks.Invalid)
			require.False(t, c.Webhooks.Enabled)
			require.Equal(t, 8089, c.Common.HttpPort)
			b, _ := json.Marshal(c)
			require.NotContains(t, string(b), "token-secret")
			require.NotContains(t, fmt.Sprintf("%+v", c), "token-secret")
		})
	}
	var c Config
	require.NoError(t, yaml.Unmarshal([]byte("webhooks: {}"), &c))
	require.False(t, c.Webhooks.Enabled)
	require.Equal(t, DefaultWebhookConf().Workers, c.Webhooks.Workers)
	good := "webhooks:\n  enabled: true\n  subscriptions:\n    - id: one\n      url: https://example.test/path?token=token-secret\n      events: [sandbox.lifecycle.created]\n"
	require.NoError(t, yaml.Unmarshal([]byte(good), &c))
	require.NoError(t, c.Webhooks.Validate())
	require.False(t, c.Webhooks.Subscriptions[0].Enabled)
	raw, err := yaml.Marshal(c)
	require.NoError(t, err)
	require.Contains(t, string(raw), "token-secret", "watcher comparison must retain actual configuration")
	b, _ := json.Marshal(c)
	require.NotContains(t, string(b), "token-secret")
	c.Webhooks.Subscriptions = append(c.Webhooks.Subscriptions, c.Webhooks.Subscriptions[0])
	require.Error(t, c.Webhooks.Validate())
	c.Webhooks.Subscriptions = make([]WebhookSubscription, 65)
	require.Error(t, c.Webhooks.Validate())
	for _, u := range []string{"https://127.1", "https://2130706433", "https://0x7f000001", "https://127.000.0.1", "http://example.test", "https://x.test/#token-secret", "https://x.test:99999", "https://x.test:", "https://[fe80::1%25eth0]", "//example.test", "https://u:secret@example.test", "https://x.test/\n"} {
		_, err := ValidateWebhookURL(u, false)
		require.Error(t, err, u)
	}
}
func TestWebhookConfigProcessHelper(t *testing.T) {
	mode := os.Getenv("WEBHOOK_TEST_CONFIG_HELPER")
	if mode == "" {
		return
	}
	c, err := Init()
	if mode == "syntax" || mode == "other-type" {
		require.Error(t, err)
		return
	}
	require.NoError(t, err)
	require.True(t, c.Webhooks.Invalid)
	if mode == "listener-fatal" {
		c.ExtraConf.BlkQos = "invalid-json"
		(&listener{}).OnEvent(c)
		t.Fatal("expected existing Fatal policy")
	}
	var next Config
	raw, err := os.ReadFile(os.Getenv("CUBE_MASTER_CONFIG_PATH"))
	require.NoError(t, err)
	raw = []byte(strings.ReplaceAll(string(raw), "enabled: token-secret", "workers: token-secret"))
	require.NoError(t, yaml.Unmarshal(raw, &next))
	(&listener{}).OnEvent(&next)
	require.True(t, GetConfig().Webhooks.Invalid)
}
func TestWebhookActualInitAndListener(t *testing.T) {
	fixture := []byte("common: {http_port: 8089}\nlog: {level: info}\n")
	for _, mode := range []string{"valid-main", "syntax", "other-type", "listener-fatal"} {
		t.Run(mode, func(t *testing.T) {
			body := string(fixture) + "\nwebhooks:\n  enabled: token-secret\n  store:\n    redis:\n      nodes: localhost:1234\n      password: redis-secret-injected\n"
			if mode == "syntax" {
				body += "broken: [\n"
			}
			if mode == "other-type" {
				body = "common: {http_port: nope}\n"
			}
			file := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(file, []byte(body), 0600))
			cmd := exec.Command(os.Args[0], "-test.run=^TestWebhookConfigProcessHelper$")
			cmd.Env = append(os.Environ(), "WEBHOOK_TEST_CONFIG_HELPER="+mode, "CUBE_MASTER_CONFIG_PATH="+file)
			out, err := cmd.CombinedOutput()
			if mode == "listener-fatal" {
				require.Error(t, err, string(out))
			} else {
				require.NoError(t, err, string(out))
			}
			require.NotContains(t, string(out), "token-secret")
			require.NotContains(t, string(out), "redis-secret-injected")
		})
	}
}

func TestWebhookSubscriptionSecretValidationAndRedaction(t *testing.T) {
	t.Setenv("TEST_WEBHOOK_SIGN_SECRET", "env-signing-secret-xyz")
	t.Setenv("TEST_WEBHOOK_SIGN_BLANK", "   ")

	for _, bad := range []string{
		"subscriptions: [{id: one, enabled: true, url: 'https://x.test', events: [sandbox.lifecycle.created], secret: 'a', secret_env: TEST_WEBHOOK_SIGN_SECRET}]",
		"subscriptions: [{id: one, enabled: true, url: 'https://x.test', events: [sandbox.lifecycle.created], secret: '   '}]",
		"subscriptions: [{id: one, enabled: true, url: 'https://x.test', events: [sandbox.lifecycle.created], secret: 12345}]",
		"subscriptions: [{id: one, enabled: true, url: 'https://x.test', events: [sandbox.lifecycle.created], secret: \"line1\\nline2\"}]",
		"subscriptions: [{id: one, enabled: true, url: 'https://x.test', events: [sandbox.lifecycle.created], secret_env: 123}]",
		"subscriptions: [{id: one, enabled: true, url: 'https://x.test', events: [sandbox.lifecycle.created], secret_env: '1BAD_NAME'}]",
		"subscriptions: [{id: one, enabled: true, url: 'https://x.test', events: [sandbox.lifecycle.created], secret_env: 'BAD-NAME'}]",
		"subscriptions: [{id: one, enabled: true, url: 'https://x.test', events: [sandbox.lifecycle.created], secret_env: TEST_WEBHOOK_SIGN_MISSING}]",
		"subscriptions: [{id: one, enabled: true, url: 'https://x.test', events: [sandbox.lifecycle.created], secret_env: TEST_WEBHOOK_SIGN_BLANK}]",
	} {
		t.Run(bad, func(t *testing.T) {
			var c Config
			require.NoError(t, yaml.Unmarshal([]byte("webhooks:\n  enabled: true\n  "+bad+"\n"), &c))
			require.True(t, c.Webhooks.Invalid)
			require.False(t, c.Webhooks.Enabled)
		})
	}

	// Inline secret parses, resolves, and stays redacted across JSON and fmt.
	var inlineCfg Config
	inlineYAML := "webhooks:\n  enabled: true\n  subscriptions:\n    - id: signed\n      enabled: true\n      url: https://example.test/hook\n      events: [sandbox.lifecycle.created]\n      secret: top-secret-signing-value\n"
	require.NoError(t, yaml.Unmarshal([]byte(inlineYAML), &inlineCfg))
	require.False(t, inlineCfg.Webhooks.Invalid)
	require.NoError(t, inlineCfg.Webhooks.Validate())
	sec, err := inlineCfg.Webhooks.Subscriptions[0].ResolveSecret()
	require.NoError(t, err)
	require.Equal(t, "top-secret-signing-value", sec)

	cfgJSON, err := json.Marshal(inlineCfg)
	require.NoError(t, err)
	require.NotContains(t, string(cfgJSON), "top-secret-signing-value")
	require.NotContains(t, fmt.Sprintf("%+v", inlineCfg), "top-secret-signing-value")
	subJSON, err := json.Marshal(inlineCfg.Webhooks.Subscriptions[0])
	require.NoError(t, err)
	require.NotContains(t, string(subJSON), "top-secret-signing-value")
	require.NotContains(t, fmt.Sprintf("%+v", inlineCfg.Webhooks.Subscriptions[0]), "top-secret-signing-value")

	// secret_env resolves from environment when enabled.
	var envCfg Config
	envYAML := "webhooks:\n  enabled: true\n  subscriptions:\n    - id: env-signed\n      enabled: true\n      url: https://example.test/hook\n      events: [sandbox.lifecycle.created]\n      secret_env: TEST_WEBHOOK_SIGN_SECRET\n"
	require.NoError(t, yaml.Unmarshal([]byte(envYAML), &envCfg))
	require.False(t, envCfg.Webhooks.Invalid)
	require.NoError(t, envCfg.Webhooks.Validate())
	sec, err = envCfg.Webhooks.Subscriptions[0].ResolveSecret()
	require.NoError(t, err)
	require.Equal(t, "env-signing-secret-xyz", sec)

	// Disabled subscription with unset secret_env still validates its env var
	// name without requiring the secret to be present in the environment.
	var disabledCfg Config
	disabledYAML := "webhooks:\n  enabled: true\n  subscriptions:\n    - id: off-env\n      enabled: false\n      url: https://example.test/hook\n      events: [sandbox.lifecycle.created]\n      secret_env: TEST_WEBHOOK_SIGN_MISSING\n"
	require.NoError(t, yaml.Unmarshal([]byte(disabledYAML), &disabledCfg))
	require.False(t, disabledCfg.Webhooks.Invalid)
	require.NoError(t, disabledCfg.Webhooks.Validate())
}
