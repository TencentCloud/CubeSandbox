// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	auth "github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/peer"
)

const endpoint = "127.0.0.1:9999"

func invoke(t *testing.T, args ...string) {
	t.Helper()
	if err := run(args); err != nil {
		t.Fatal(args[0], err)
	}
}

func destination(t *testing.T) string {
	t.Helper()
	parent := t.TempDir()
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(parent, "release")
}

func start(t *testing.T) string {
	t.Helper()
	dir := destination(t)
	invoke(t, "init", "-out", dir, "-cluster", "demo", "-node", "n01", "-addr", endpoint)
	return dir
}

func read(t *testing.T, dir, role string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, role, "bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func current(t *testing.T, dir string, role auth.Role) *auth.Snapshot {
	t.Helper()
	name := "master"
	if role == auth.Node {
		name = "node"
	}
	store, err := auth.Open(filepath.Join(dir, name), role)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Current()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRotate(t *testing.T) {
	first := start(t)
	issuer := filepath.Join(first, "issuer")
	for _, role := range []string{"master", "node"} {
		files, err := os.ReadDir(filepath.Join(first, role))
		if err != nil || len(files) != 1 || files[0].Name() != "bundle.json" {
			t.Fatal("unexpected delivery files")
		}
		if runtime.GOOS != "windows" {
			info, err := files[0].Info()
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("wrong file permissions")
			}
		}
		key, err := os.ReadFile(filepath.Join(issuer, role+".key"))
		if err != nil {
			t.Fatal(err)
		}
		for _, peer := range []string{"master", "node"} {
			if bytes.Contains(read(t, first, peer), bytes.Split(key, []byte("\n"))[1]) {
				t.Fatal("issuer key in bundle")
			}
		}
	}
	m, n := current(t, first, auth.Master), current(t, first, auth.Node)
	old := first
	for i := 2; i <= 4; i++ {
		next := destination(t)
		args := []string{"rotate", "-in", old, "-out", next, "-issuer", issuer}
		if i == 2 {
			args = append(args, "-revoke-previous")
		}
		invoke(t, args...)
		invoke(t, "check", "-in", next)
		sm, sn := current(t, next, auth.Master), current(t, next, auth.Node)
		if sm.Revision() != uint64(i) || sn.Revision() != uint64(i) {
			t.Fatal("wrong revision")
		}
		if handshake(sm, n, endpoint) == nil || handshake(m, sn, endpoint) == nil {
			t.Fatal("revoked peer accepted")
		}
		if i > 2 && (handshake(sm, current(t, old, auth.Node), endpoint) != nil || handshake(current(t, old, auth.Master), sn, endpoint) != nil) {
			t.Fatal("routine rotation rejected valid previous credentials")
		}
		if _, err := os.Stat(filepath.Join(next, "issuer")); !os.IsNotExist(err) {
			t.Fatal("issuer material copied")
		}
		old = next
	}
}

func TestPinnedGRPCRotation(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	addr := l.Addr().String()
	dir := destination(t)
	invoke(t, "init", "-out", dir, "-cluster", "demo", "-node", "n01", "-addr", addr)
	invoke(t, "check", "-in", dir)
	pin := func(name string, role auth.Role) *auth.Store {
		t.Helper()
		path := filepath.Join(dir, name)
		invoke(t, "pin", "-in", path, "-role", name, "-out", path+".state")
		store, err := auth.DirectoryFlag(path).Open(role, nil)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	master, node := pin("master", auth.Master), pin("node", auth.Node)
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS13,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			s, err := node.Current()
			if err != nil {
				return nil, err
			}
			return s.ServerTLS(), nil
		},
	})))
	healthpb.RegisterHealthServer(server, health.NewServer())
	defer server.Stop()
	go server.Serve(l)

	probe := func() (masterLeaf, nodeLeaf []byte) {
		t.Helper()
		s, err := master.Current()
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := s.ClientTLS(addr)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(cfg)), grpc.WithNoProxy())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var p peer.Peer
		reply, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}, grpc.Peer(&p))
		if err != nil || reply.GetStatus() != healthpb.HealthCheckResponse_SERVING {
			t.Fatalf("health check: %v, %v", reply, err)
		}
		info, ok := p.AuthInfo.(credentials.TLSInfo)
		if !ok || info.State.ServerName != "n01.cubelet.invalid" || len(info.State.VerifiedChains) == 0 {
			t.Fatal("RPC did not authenticate the registered node name")
		}
		return cfg.Certificates[0].Certificate[0], info.State.PeerCertificates[0].Raw
	}
	oldMaster, oldNode := probe()
	next := destination(t)
	invoke(t, "rotate", "-in", dir, "-out", next)
	invoke(t, "check", "-in", next)
	for name, store := range map[string]*auth.Store{"master": master, "node": node} {
		if err := os.WriteFile(filepath.Join(dir, name, "bundle.json"), read(t, next, name), 0600); err != nil {
			t.Fatal(err)
		}
		if changed, err := store.Reload(); err != nil || !changed {
			t.Fatalf("%s reload: changed=%t, err=%v", name, changed, err)
		}
	}
	newMaster, newNode := probe()
	if bytes.Equal(oldMaster, newMaster) || bytes.Equal(oldNode, newNode) {
		t.Fatal("expected new master and node certificates after rotation")
	}
}

func TestMove(t *testing.T) {
	dir, next := start(t), destination(t)
	const changed = "127.0.0.2:9999"
	invoke(t, "move", "-in", dir, "-out", next, "-addr", changed)
	m := current(t, next, auth.Master)
	if _, err := m.ClientTLS(endpoint); err == nil {
		t.Fatal("old endpoint retained")
	}
	if handshake(m, current(t, dir, auth.Node), changed) != nil {
		t.Fatal("original node rejected")
	}
	if !bytes.Equal(current(t, dir, auth.Node).ServerTLS().Certificates[0].Certificate[0], current(t, next, auth.Node).ServerTLS().Certificates[0].Certificate[0]) {
		t.Fatal("move replaced node certificate")
	}
}

func TestValidityWindow(t *testing.T) {
	dir := start(t)
	invoke(t, "check", "-in", dir, "-min-validity", "6h", "-min-root-validity", "48h")
	for _, tc := range []struct {
		chain, root string
		want        error
	}{
		{"24h", "48h", errChainExpiry},
		{"6h", "168h", errRootExpiry},
		{"24h", "168h", errRootExpiry},
		{"168h", "0", errRootExpiry},
	} {
		err := run([]string{"check", "-in", dir, "-min-validity", tc.chain, "-min-root-validity", tc.root})
		if !errors.Is(err, tc.want) {
			t.Errorf("window (%s, %s) got %v, want %v", tc.chain, tc.root, err, tc.want)
		}
	}
	for _, args := range [][]string{
		{"check", "-in", dir, "-min-validity", "-1h"},
		{"check", "-in", dir, "-min-root-validity", "-1h"},
		{"rotate", "-in", dir, "-out", destination(t), "-min-validity", "6h"},
	} {
		if run(args) == nil {
			t.Fatal("accepted invalid request", args)
		}
	}
	invoke(t, "check", "-in", dir)
}

func TestRefuse(t *testing.T) {
	dir, other := start(t), start(t)
	before := read(t, dir, "master")
	out := destination(t)
	for _, args := range [][]string{
		{"rotate", "-in", dir, "-out", dir},
		{"rotate", "-in", dir, "-out", filepath.Join(dir, "node", "spill")},
		{"rotate", "-in", dir, "-out", out, "-issuer", filepath.Join(other, "issuer")},
		{"init", "-out", out, "-cluster", "demo", "-node", "bad:name", "-addr", endpoint},
		{"init", "-out", out, "-cluster", "demo", "-node", "n01", "-addr", "127.0.0.1:0"},
		{"move", "-in", dir, "-out", out, "-addr", "bad"},
		{"move", "-in", dir, "-out", out, "-addr", endpoint},
		{"check", "-in", dir, "-out", out},
	} {
		if run(args) == nil {
			t.Fatal("accepted invalid request", args)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("published invalid pair")
		}
	}
	if !bytes.Equal(before, read(t, dir, "master")) {
		t.Fatal("overwrote generation")
	}
	if _, err := os.Stat(filepath.Join(dir, "node", "spill")); !os.IsNotExist(err) {
		t.Fatal("wrote both bundles into one delivery directory")
	}
	if err := os.WriteFile(filepath.Join(other, "node", "bundle.json"), read(t, dir, "node"), 0600); err != nil {
		t.Fatal(err)
	}
	if run([]string{"check", "-in", other}) == nil {
		t.Fatal("accepted mixed issuers")
	}
	if run([]string{"check", "-in", other, "-min-validity", "6h"}) == nil {
		t.Fatal("expiry preflight accepted mixed issuers")
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(filepath.Join(dir, "issuer", "node.key"), 0644); err != nil {
			t.Fatal(err)
		}
		if run([]string{"rotate", "-in", dir, "-out", out}) == nil {
			t.Fatal("accepted readable issuer key")
		}
		if err := os.Chmod(filepath.Join(dir, "master", "bundle.json"), 0644); err != nil {
			t.Fatal(err)
		}
		if run([]string{"check", "-in", dir}) == nil {
			t.Fatal("accepted readable peer key")
		}
		if run([]string{"pin", "-in", filepath.Join(dir, "master"), "-role", "master", "-out", out}) == nil {
			t.Fatal("pinned a publicly readable key")
		}
	}
}

func TestPin(t *testing.T) {
	first := start(t)
	for name, role := range map[string]auth.Role{"master": auth.Master, "node": auth.Node} {
		dir := filepath.Join(first, name)
		out := dir + ".state"
		args := []string{"pin", "-in", dir, "-out", out, "-role", name}
		invoke(t, args...)
		if _, err := auth.DirectoryFlag(dir).Open(role, nil); err != nil {
			t.Fatal(err)
		}
		if run(args) == nil {
			t.Fatal("reinitialized existing durable state")
		}
		if _, err := auth.DirectoryFlag(dir).Open(role, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{"node", "other", ""} {
		out := filepath.Join(first, "unexpected")
		if run([]string{"pin", "-in", filepath.Join(first, "master"), "-role", role, "-out", out}) == nil {
			t.Fatal("accepted wrong role")
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("pinned invalid input")
		}
	}
}
