// SPDX-License-Identifier: Apache-2.0

// Package authtest issues short-lived test certificates for management RPC tests.
package authtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	masterURI = "urn:cubesandbox:demo:master"
	nodeURI   = "urn:cubesandbox:demo:node:n01"
)

type authority struct {
	cert *x509.Certificate
	key  ed25519.PrivateKey
}

type Pair struct {
	MasterDir, NodeDir string
	MasterDER, NodeDER []byte
	master, node       authority
}

func New(t testing.TB) *Pair {
	t.Helper()
	return &Pair{MasterDir: t.TempDir(), NodeDir: t.TempDir(), master: root(t, "controller"), node: root(t, "node")}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func root(t testing.TB, name string) authority {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(7 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	return authority{must(x509.ParseCertificate(must(x509.CreateCertificate(rand.Reader, ca, ca, pub, key)))), key}
}

func ReadBundle(t testing.TB, dir string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func WriteBundle(t testing.TB, dir string, b []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "bundle.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
}

func EditBundle(t testing.TB, dir string, update func(map[string]any)) {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(ReadBundle(t, dir), &fields); err != nil {
		t.Fatal(err)
	}
	update(fields)
	b, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	WriteBundle(t, dir, b)
}

func (p *Pair) Write(t testing.TB, revision uint64, addr string) {
	t.Helper()
	p.WriteWith(t, revision, addr, nil)
}

func (p *Pair) WriteWith(t testing.TB, revision uint64, addr string, mutate func(master, node *x509.Certificate)) {
	t.Helper()
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	template := func(id string, usage x509.ExtKeyUsage) *x509.Certificate {
		return &x509.Certificate{
			SerialNumber: new(big.Int).Add(new(big.Int).SetUint64(revision), big.NewInt(1)),
			NotBefore:    time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
			URIs: []*url.URL{must(url.Parse(id))},
		}
	}
	master, node := template(masterURI, x509.ExtKeyUsageClientAuth), template(nodeURI, x509.ExtKeyUsageServerAuth)
	node.IPAddresses = []net.IP{net.ParseIP(host)}
	if mutate != nil {
		mutate(master, node)
	}
	write := func(dir, id string, leaf *x509.Certificate, own, peer authority) []byte {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		cert := must(x509.CreateCertificate(rand.Reader, leaf, own.cert, pub, own.key))
		encode := func(kind string, data []byte) string {
			return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data}))
		}
		fields := map[string]any{
			"revision": revision, "selfURI": id,
			"certChainPEM":          encode("CERTIFICATE", cert),
			"keyPEM":                encode("PRIVATE KEY", must(x509.MarshalPKCS8PrivateKey(key))),
			"ownRootsPEM":           encode("CERTIFICATE", own.cert.Raw),
			"peerRootsPEM":          encode("CERTIFICATE", peer.cert.Raw),
			"revokedPeerLeafSHA256": []string{},
		}
		if id == masterURI {
			fields["nodes"] = map[string]string{addr: nodeURI}
		} else {
			fields["masterURI"] = masterURI
		}
		WriteBundle(t, dir, must(json.Marshal(fields)))
		return cert
	}
	p.MasterDER = write(p.MasterDir, masterURI, master, p.master, p.node)
	p.NodeDER = write(p.NodeDir, nodeURI, node, p.node, p.master)
}
