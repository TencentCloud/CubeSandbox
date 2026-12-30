// SPDX-License-Identifier: Apache-2.0

package managementauth

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth/authtest"
)

const target = "127.0.0.1:12345"

func mustOpen(t *testing.T, dir string, role Role) *Store {
	t.Helper()
	st, err := Open(dir, role)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func current(t *testing.T, st *Store) *Snapshot {
	t.Helper()
	s, err := st.Current()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRejectInvalidBundle(t *testing.T) {
	p := authtest.New(t)
	p.Write(t, 1, target)
	if _, err := Open("", Node); err == nil {
		t.Error("empty directory accepted")
	}
	if _, err := Open(p.NodeDir, Master); err == nil {
		t.Error("node loaded for master")
	}
	orig := authtest.ReadBundle(t, p.MasterDir)
	var other map[string]any
	if err := json.Unmarshal(authtest.ReadBundle(t, p.NodeDir), &other); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(map[string]any){
		"unknown":     func(m map[string]any) { m["SECRET_TOKEN"] = "PRIVATE DATA" },
		"case":        func(m map[string]any) { m["Revision"] = m["revision"]; delete(m, "revision") },
		"revision":    func(m map[string]any) { m["revision"] = 0 },
		"missing":     func(m map[string]any) { delete(m, "revokedPeerLeafSHA256") },
		"null":        func(m map[string]any) { m["revokedPeerLeafSHA256"] = nil },
		"fingerprint": func(m map[string]any) { m["revokedPeerLeafSHA256"] = []string{"not-hex"} },
		"duplicate fingerprint": func(m map[string]any) {
			m["revokedPeerLeafSHA256"] = []string{strings.Repeat("a", 64), strings.Repeat("A", 64)}
		},
		"wrong role":        func(m map[string]any) { m["masterURI"] = nil },
		"bad identity":      func(m map[string]any) { m["selfURI"] = "urn:cubesandbox:foreign:master" },
		"same roots":        func(m map[string]any) { m["peerRootsPEM"] = m["ownRootsPEM"] },
		"wrong anchor":      func(m map[string]any) { m["ownRootsPEM"], m["peerRootsPEM"] = m["peerRootsPEM"], m["ownRootsPEM"] },
		"leaf as root":      func(m map[string]any) { m["peerRootsPEM"] = m["certChainPEM"] },
		"key mismatch":      func(m map[string]any) { m["keyPEM"] = other["keyPEM"] },
		"key in roots":      func(m map[string]any) { m["ownRootsPEM"] = m["ownRootsPEM"].(string) + m["keyPEM"].(string) },
		"key trailing data": func(m map[string]any) { m["keyPEM"] = m["keyPEM"].(string) + "PRIVATE DATA" },
		"unknown cluster":   func(m map[string]any) { m["nodes"] = map[string]string{target: "urn:cubesandbox:foreign:node:n01"} },
		"empty nodes":       func(m map[string]any) { m["nodes"] = map[string]string{} },
		"repeated URI":      func(m map[string]any) { n := m["nodes"].(map[string]any); n["127.0.0.2:12345"] = n[target] },
		"wrong address": func(m map[string]any) {
			n := m["nodes"].(map[string]any)
			n["127.0.0.1:012345"] = n[target]
			delete(n, target)
		},
	} {
		t.Run(name, func(t *testing.T) {
			authtest.WriteBundle(t, p.MasterDir, orig)
			authtest.EditBundle(t, p.MasterDir, change)
			if _, err := Open(p.MasterDir, Master); err == nil {
				t.Fatal("invalid bundle accepted")
			} else if strings.Contains(err.Error(), "SECRET_TOKEN") || strings.Contains(err.Error(), "PRIVATE DATA") {
				t.Fatal("bundle contents leaked")
			}
		})
	}
	duplicateNode := strings.Replace(string(orig), `"nodes":{`, `"nodes":{"127.0.0.1:12345":"urn:cubesandbox:demo:node:other",`, 1)
	for _, bad := range []string{
		strings.TrimSpace(string(orig)) + "{}",
		`{"revision":1,` + strings.TrimSpace(string(orig))[1:],
		duplicateNode,
	} {
		authtest.WriteBundle(t, p.MasterDir, []byte(bad))
		if _, err := Open(p.MasterDir, Master); err == nil {
			t.Fatal("malformed JSON accepted")
		}
	}
}

func TestLeafConstraints(t *testing.T) {
	p := authtest.New(t)
	for name, change := range map[string]func(*x509.Certificate){
		"expired":       func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) },
		"not yet valid": func(c *x509.Certificate) { c.NotBefore = time.Now().Add(time.Minute) },
		"wrong role":    func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} },
		"both roles":    func(c *x509.Certificate) { c.ExtKeyUsage = append(c.ExtKeyUsage, x509.ExtKeyUsageClientAuth) },
		"unrestricted":  func(c *x509.Certificate) { c.ExtKeyUsage = nil },
		"two URIs":      func(c *x509.Certificate) { c.URIs = append(c.URIs, c.URIs[0]) },
		"missing IP":    func(c *x509.Certificate) { c.IPAddresses = nil },
	} {
		t.Run(name, func(t *testing.T) {
			p.WriteWith(t, 1, target, func(_, node *x509.Certificate) { change(node) })
			if _, err := Open(p.NodeDir, Node); err == nil {
				t.Fatal("invalid local certificate accepted")
			}
		})
	}
}

func TestVerifyMasterUsesPeerIdentity(t *testing.T) {
	p := authtest.New(t)
	p.Write(t, 1, target)
	s := current(t, mustOpen(t, p.NodeDir, Node))
	for name, change := range map[string]func(*x509.Certificate){
		"unknown identity": func(c *x509.Certificate) { c.URIs[0].Opaque = "cubesandbox:other:master" },
		"no URI":           func(c *x509.Certificate) { c.URIs = nil },
		"multiple URIs":    func(c *x509.Certificate) { c.URIs = append(c.URIs, c.URIs[0]) },
		"wrong purpose":    func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth} },
		"expired":          func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			p.WriteWith(t, 2, target, func(master, _ *x509.Certificate) { change(master) })
			c, err := x509.ParseCertificate(p.MasterDER)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.VerifyMaster([]*x509.Certificate{c}); err == nil {
				t.Fatal("invalid master accepted")
			}
		})
	}
}

func handshake(t *testing.T, client, server *tls.Config) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		raw, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer raw.Close()
		done <- tls.Server(raw, server).HandshakeContext(ctx)
	}()
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	conn := tls.Client(raw, client)
	err = conn.HandshakeContext(ctx)
	serverErr := <-done
	if ctx.Err() != nil {
		t.Fatal("handshake timed out")
	}
	if err != nil {
		return err
	}
	if serverErr != nil {
		return serverErr
	}
	state := conn.ConnectionState()
	if state.Version != tls.VersionTLS13 || state.NegotiatedProtocol != "h2" {
		t.Fatal("expected h2 over TLS 1.3")
	}
	return nil
}

func TestPeerPolicy(t *testing.T) {
	p := authtest.New(t)
	p.Write(t, 1, target)
	master := current(t, mustOpen(t, p.MasterDir, Master))
	node := current(t, mustOpen(t, p.NodeDir, Node))
	for _, addr := range []string{"localhost:12345", "127.0.0.1:012345", "127.0.0.1:12346", "[::1]:12345", "[::ffff:127.0.0.1]:12345"} {
		if _, err := master.ClientTLS(addr); err == nil {
			t.Errorf("unexpected target accepted %s", addr)
		}
	}
	client, err := master.ClientTLS(target)
	if err != nil {
		t.Fatal(err)
	}
	server := node.ServerTLS()
	if client.InsecureSkipVerify || client.ClientSessionCache != nil || !server.SessionTicketsDisabled || server.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatal("incorrect TLS verification or session options")
	}
	if err := handshake(t, client, server); err != nil {
		t.Fatal(err)
	}
	authtest.EditBundle(t, p.MasterDir, func(m map[string]any) {
		m["nodes"] = map[string]string{target: "urn:cubesandbox:demo:node:other"}
	})
	mismatch, err := current(t, mustOpen(t, p.MasterDir, Master)).ClientTLS(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := handshake(t, mismatch, server); err == nil {
		t.Error("valid certificate for a different node accepted")
	}
	p.Write(t, 2, target)
	server = current(t, mustOpen(t, p.NodeDir, Node)).ServerTLS()
	authtest.EditBundle(t, p.MasterDir, func(m map[string]any) {
		m["revokedPeerLeafSHA256"] = []string{fmt.Sprintf("%x", sha256.Sum256(p.NodeDER))}
	})
	deny, err := current(t, mustOpen(t, p.MasterDir, Master)).ClientTLS(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := handshake(t, deny, server); err == nil {
		t.Error("revoked server accepted")
	}
	p.WriteWith(t, 3, target, func(_, node *x509.Certificate) { node.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 2)} })
	if err := handshake(t, client, current(t, mustOpen(t, p.NodeDir, Node)).ServerTLS()); err == nil {
		t.Error("wrong server IP accepted")
	}
}
