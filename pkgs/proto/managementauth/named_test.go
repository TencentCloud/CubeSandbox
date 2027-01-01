// SPDX-License-Identifier: Apache-2.0
package managementauth

import (
	"crypto/x509"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth/authtest"
)

const (
	idOne = "urn:cubesandbox:demo:node:n01"
	idTwo = "urn:cubesandbox:demo:node:n02"
	ipA   = "127.0.0.1:9999"
	ipB   = "127.0.0.2:9999"
	ipC   = "127.0.0.3:9999"
)

func namedMap(t *testing.T, p *authtest.Pair, revision int, routes map[string]string) {
	t.Helper()
	authtest.EditBundle(t, p.MasterDir, func(m map[string]any) {
		delete(m, "nodes")
		m["revision"] = revision
		m["namedNodes"] = routes
	})
}

func TestNamedEndpoints(t *testing.T) {
	p := authtest.New(t)
	p.WriteWith(t, 1, ipA, func(_, n *x509.Certificate) {
		n.IPAddresses = nil
		n.DNSNames = []string{"n01.cubelet.invalid"}
	})
	server := current(t, mustOpen(t, p.NodeDir, Node)).ServerTLS()
	original := current(t, mustOpen(t, p.MasterDir, Master))
	byIP, err := original.ClientTLS(ipA)
	if err != nil || handshake(t, byIP, server) == nil {
		t.Fatal("IP profile must still require the endpoint IP SAN")
	}
	namedMap(t, p, 1, map[string]string{ipA: idOne, ipB: idTwo})
	st := mustOpen(t, p.MasterDir, Master)
	first := current(t, st)
	wrong, err := first.ClientTLS(ipB)
	if err != nil || handshake(t, wrong, server) == nil {
		t.Fatal("accepted a different node")
	}
	good, err := first.ClientTLS(ipA)
	if err != nil || good.ServerName != "n01.cubelet.invalid" || good.InsecureSkipVerify || handshake(t, good, server) != nil {
		t.Fatal("valid node did not verify")
	}
	// Changing only the TLS name must not override the expected URI.
	wrong.ServerName = good.ServerName
	if handshake(t, wrong, server) == nil {
		t.Fatal("accepted wrong node URI")
	}
	reject := func(rev int, m map[string]string) {
		t.Helper()
		before := current(t, st)
		namedMap(t, p, rev, m)
		if changed, err := st.Reload(); err == nil || changed || current(t, st) != before {
			t.Fatal("modified a protected identity", rev)
		}
	}
	reject(2, map[string]string{ipA: idTwo, ipB: idOne})
	reject(2, map[string]string{ipA: idOne})
	reject(2, map[string]string{ipA: idOne, ipB: idOne})
	reject(2, map[string]string{ipA: idOne, ipB: idTwo, ipC: "urn:cubesandbox:demo:node:n03"})
	reject(2, map[string]string{ipA: idOne, ipC: "urn:cubesandbox:demo:node:bad_name"})
	namedMap(t, p, 2, map[string]string{ipB: idTwo, ipC: idOne})
	if changed, err := st.Reload(); err != nil || !changed {
		t.Fatal("valid address move", err)
	}
	now := current(t, st)
	if now.TrustChanged(first) || !now.BindingChanged(first, ipA) || now.BindingChanged(first, ipB) {
		t.Fatal("address move must invalidate only the changed binding")
	}
	reject(3, map[string]string{ipA: idTwo, ipC: idOne})
	reject(1, map[string]string{ipA: idOne, ipB: idTwo})
	authtest.EditBundle(t, p.MasterDir, func(m map[string]any) {
		m["revision"] = 3
		m["nodes"] = m["namedNodes"]
		delete(m, "namedNodes")
	})
	if _, err := st.Reload(); err == nil {
		t.Fatal("changed profile on reload")
	}
}
func TestNamePolicy(t *testing.T) {
	if nodeDNS("urn:cubesandbox:node:node:n01") != "n01.cubelet.invalid" {
		t.Fatal("cluster called node")
	}
	for _, dns := range []string{"*.cubelet.invalid", "N01.cubelet.invalid", "n02.cubelet.invalid", ""} {
		p := authtest.New(t)
		p.WriteWith(t, 1, ipA, func(_, n *x509.Certificate) { n.IPAddresses = nil; n.DNSNames = []string{dns} })
		if _, err := Open(p.NodeDir, Node); err == nil {
			t.Fatalf("accepted %q", dns)
		}
	}
	p := authtest.New(t)
	p.WriteWith(t, 1, ipA, func(_, n *x509.Certificate) { n.DNSNames = []string{"n01.cubelet.invalid"} })
	namedMap(t, p, 1, map[string]string{ipA: idOne})
	c, err := current(t, mustOpen(t, p.MasterDir, Master)).ClientTLS(ipA)
	if err != nil {
		t.Fatal(err)
	}
	if handshake(t, c, current(t, mustOpen(t, p.NodeDir, Node)).ServerTLS()) == nil {
		t.Fatal("accepted mixed IP / DNS certificate in named profile")
	}
}
func TestNamedInvalidUpdateRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := authtest.New(t)
		p.Write(t, 1, ipA)
		namedMap(t, p, 1, map[string]string{ipA: idOne})
		store := mustOpen(t, p.MasterDir, Master)
		namedMap(t, p, 2, map[string]string{ipA: idTwo})
		if _, err := store.Reload(); err == nil {
			t.Fatal("different node approved")
		}
		time.Sleep(time.Minute)
		if _, err := store.Current(); err != errStale {
			t.Fatalf("expected stale, got %v", err)
		}
		namedMap(t, p, 3, map[string]string{ipB: idOne})
		if changed, err := store.Reload(); !changed || err != nil || current(t, store).Revision() != 3 {
			t.Fatal("no recovery", err)
		}
	})
}
