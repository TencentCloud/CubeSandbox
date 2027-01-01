// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type bundle struct {
	Revision uint64            `json:"revision"`
	Self     string            `json:"selfURI"`
	Cert     string            `json:"certChainPEM"`
	Key      string            `json:"keyPEM"`
	Own      string            `json:"ownRootsPEM"`
	Peer     string            `json:"peerRootsPEM"`
	Revoked  []string          `json:"revokedPeerLeafSHA256"`
	Nodes    map[string]string `json:"namedNodes,omitempty"`
	Master   string            `json:"masterURI,omitempty"`
}

type pair struct{ master, node bundle }

var (
	errRootExpiry  = errors.New("root expires within the requested window, plan a trust rollover")
	errChainExpiry = errors.New("certificate expires within the requested window, rotate credentials")
)

// Check both roots first. Rotating the leaves cannot extend the roots' lifetime.
func (p pair) checkValidity(minValidity, minRootValidity time.Duration) error {
	now := time.Now()
	minRootValidity = max(minRootValidity, minValidity)
	for _, item := range []struct {
		role   string
		certs  string
		window time.Duration
		expiry error
	}{
		{"master", p.master.Own, minRootValidity, errRootExpiry},
		{"node", p.node.Own, minRootValidity, errRootExpiry},
		{"master", p.master.Cert, minValidity, errChainExpiry},
		{"node", p.node.Cert, minValidity, errChainExpiry},
	} {
		if item.window == 0 {
			continue
		}
		rest := bytes.TrimSpace([]byte(item.certs))
		for len(rest) != 0 {
			block, tail := pem.Decode(rest)
			if block == nil {
				return errors.New("cannot read certificate lifetime")
			}
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return err
			}
			if !cert.NotAfter.After(now.Add(item.window)) {
				return fmt.Errorf("%s %w (expiry %s)", item.role, item.expiry, cert.NotAfter.UTC().Format(time.RFC3339))
			}
			rest = bytes.TrimSpace(tail)
		}
	}
	return nil
}

func sign(template, ca *x509.Certificate, signer any) (string, string, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	if template.IsCA {
		ca, signer = template, key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, pub, signer)
	if err != nil {
		return "", "", err
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded})), nil
}

func issue(dir string, p *pair, initial, revoke bool) error {
	now := time.Now()
	for _, b := range []*bundle{&p.master, &p.node} {
		peer, role, usage := &p.node, "master", x509.ExtKeyUsageClientAuth
		uri := &url.URL{Scheme: "urn", Opaque: strings.TrimPrefix(b.Self, "urn:")}
		leaf := &x509.Certificate{
			URIs: []*url.URL{uri}, KeyUsage: x509.KeyUsageDigitalSignature,
			NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour),
		}
		if b == &p.node {
			peer, role, usage = &p.master, "node", x509.ExtKeyUsageServerAuth
			leaf.DNSNames = []string{b.Self[strings.LastIndexByte(b.Self, ':')+1:] + ".cubelet.invalid"}
		}
		leaf.ExtKeyUsage = []x509.ExtKeyUsage{usage}
		path := filepath.Join(dir, role+".key")
		if initial {
			ca, key, err := sign(&x509.Certificate{
				Subject:   pkix.Name{CommonName: "CubeSandbox pilot " + role},
				NotBefore: leaf.NotBefore, NotAfter: now.Add(7 * 24 * time.Hour),
				BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
				KeyUsage: x509.KeyUsageCertSign, ExtKeyUsage: leaf.ExtKeyUsage,
			}, nil, nil)
			if err != nil {
				return err
			}
			if err := os.WriteFile(path, []byte(key), 0600); err != nil {
				return err
			}
			b.Own, peer.Peer, b.Revoked = ca, ca, []string{}
		}
		if err := privateFile(path); err != nil {
			return err
		}
		key, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		ca, err := tls.X509KeyPair([]byte(b.Own), key)
		if err != nil || len(ca.Certificate) != 1 {
			return errors.New("issuer does not match bundle")
		}
		root, err := x509.ParseCertificate(ca.Certificate[0])
		if err != nil {
			return err
		}
		if root.NotAfter.Before(leaf.NotAfter) {
			leaf.NotAfter = root.NotAfter
		}
		if revoke {
			block, _ := pem.Decode([]byte(b.Cert))
			if block == nil {
				return errors.New("missing previous certificate")
			}
			peer.Revoked = append(peer.Revoked, fmt.Sprintf("%x", sha256.Sum256(block.Bytes)))
		}
		b.Cert, b.Key, err = sign(leaf, root, ca.PrivateKey)
		if err != nil {
			return err
		}
	}
	return nil
}
