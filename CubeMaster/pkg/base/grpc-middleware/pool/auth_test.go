// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package pool

import (
	"context"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/internalauth"
)

func TestBearerCredentials(t *testing.T) {
	creds := internalauth.BearerCredentials("tok-123")
	if creds.RequireTransportSecurity() {
		t.Fatal("expected RequireTransportSecurity to be false")
	}
	md, err := creds.GetRequestMetadata(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := md["authorization"]; got != "Bearer tok-123" {
		t.Fatalf("authorization = %q, want Bearer tok-123", got)
	}
}

func TestDynamicBearerCredentials(t *testing.T) {
	creds := internalauth.DynamicBearerCredentials(internalauth.EnvNodeToken)
	t.Setenv(internalauth.EnvNodeToken, "")
	md, err := creds.GetRequestMetadata(context.Background())
	if err != nil || len(md) != 0 {
		t.Fatalf("empty token: got %v, %v", md, err)
	}
	t.Setenv(internalauth.EnvNodeToken, "rot-1,old")
	md, err = creds.GetRequestMetadata(context.Background())
	if err != nil || md["authorization"] != "Bearer rot-1" {
		t.Fatalf("authorization = %v, %v, want Bearer rot-1", md, err)
	}
}
