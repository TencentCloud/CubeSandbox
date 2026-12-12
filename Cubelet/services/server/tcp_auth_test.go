// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/internalauth"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func TestVerifyGRPCContext(t *testing.T) {
	vUnset := internalauth.NewVerifier("cubelet", nil, false)
	if err := verifyGRPCContext(context.Background(), vUnset); status.Code(err) != codes.Unavailable {
		t.Fatalf("unset: got %v, want Unavailable", status.Code(err))
	}

	v := internalauth.NewVerifier("cubelet", []string{"secret-1"}, false)
	if err := verifyGRPCContext(context.Background(), v); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("missing: got %v, want Unauthenticated", status.Code(err))
	}

	badCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer wrong"))
	if err := verifyGRPCContext(badCtx, v); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("wrong: got %v, want Unauthenticated", status.Code(err))
	}

	goodCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer secret-1"))
	if err := verifyGRPCContext(goodCtx, v); err != nil {
		t.Fatalf("valid: unexpected err %v", err)
	}
}

type authTestStream struct{ grpc.ServerTransportStream }

func (authTestStream) Method() string { return "/test.Service/Check" }

func TestGRPCWarningContext(t *testing.T) {
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	ctx := grpc.NewContextWithServerTransportStream(context.Background(), authTestStream{})
	ctx = peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 1234}})
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("authorization", "Bearer private-header"))
	if err := verifyGRPCContext(ctx, internalauth.NewVerifier("cubelet", []string{"other"}, true)); err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	if !strings.Contains(got, `method="gRPC" path="/test.Service/Check" peer="192.0.2.1"`) || strings.Contains(got, "private-header") {
		t.Fatalf("unexpected warning: %s", got)
	}
}

func TestSNHostLoopbackGuard(t *testing.T) {
	handlers := serveSNHost()
	h := handlers["/v1/snhost/bdf/by-ifname"]

	req := httptest.NewRequest(http.MethodGet, "/v1/snhost/bdf/by-ifname", nil)
	req.RemoteAddr = "10.0.0.5:12345"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback: got %d, want 403", rec.Code)
	}

	reqLocal := httptest.NewRequest(http.MethodGet, "/v1/snhost/bdf/by-ifname", nil)
	reqLocal.RemoteAddr = "127.0.0.1:12345"
	recLocal := httptest.NewRecorder()
	h.ServeHTTP(recLocal, reqLocal)
	if recLocal.Code != http.StatusBadRequest {
		t.Fatalf("loopback missing param: got %d, want 400", recLocal.Code)
	}
}
