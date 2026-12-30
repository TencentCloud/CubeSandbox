// SPDX-License-Identifier: Apache-2.0

// Package managementauth loads the role-specific credentials for management TCP RPCs.
package managementauth

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Role is the local process's role.
type Role uint8

const (
	Master Role = iota + 1
	Node
)

type fingerprints map[[sha256.Size]byte]struct{}

// Snapshot is a validated, immutable policy generation. Get it through Store.Current.
type Snapshot struct {
	revision, trustGeneration uint64
	selfURI, masterURI        string
	nodes                     map[string]string // canonical IPv4:port to node URI
	boundSince                map[string]uint64 // first revision of each uninterrupted named route
	named                     bool              // opt-in, verify the stable DNS SAN instead of an IP SAN
	cert                      tls.Certificate
	roots                     *x509.CertPool
	peerRoots, revoked        fingerprints
	validFrom, expires        time.Time
}

func (s *Snapshot) Revision() uint64 { return s.revision }

// Valid checks local chain validity for leases that outlive a rotation.
// Check Store.Current separately for polling freshness before dispatch.
func (s *Snapshot) Valid() error {
	now := time.Now()
	if now.Before(s.validFrom) || !now.Before(s.expires) {
		return errors.New("management certificate outside validity period")
	}
	return nil
}

// TrustChanged detects peer root removal or a new revocation, including changes
// in intervening revisions skipped by a reader of the same Store.
func (s *Snapshot) TrustChanged(previous *Snapshot) bool {
	return previous == nil || s.trustGeneration != previous.trustGeneration
}

// BindingChanged also catches A -> B -> A when a borrower missed a reload.
// The caller obtains both snapshots from the same Store.
func (s *Snapshot) BindingChanged(previous *Snapshot, addr string) bool {
	return s.named && (previous == nil || s.nodes[addr] == "" || s.boundSince[addr] != previous.boundSince[addr])
}

var (
	errFields   = errors.New("invalid management bundle fields")
	errIdentity = errors.New("invalid management identity or certificate purpose")
	errChain    = errors.New("invalid management certificate chain")
	errRoots    = errors.New("invalid or overlapping management trust roots")
	masterName  = regexp.MustCompile(`^urn:cubesandbox:[a-zA-Z0-9_.-]+:master$`)
	nodeName    = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
)

// Read keys explicitly. encoding/json's struct decoder folds case and accepts
// repeated keys. Neither is safe for the enrollment map or the top-level fields.
func readObject[T any](data []byte) (map[string]T, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil, errFields
	}
	fields := make(map[string]T)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return nil, errFields
		}
		if _, exists := fields[name]; exists {
			return nil, errFields
		}
		var value T
		if err := d.Decode(&value); err != nil {
			return nil, errFields
		}
		fields[name] = value
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return nil, errFields
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errFields
	}
	return fields, nil
}

func loadBundle(data []byte, role Role, now time.Time) (*Snapshot, error) {
	fields, err := readObject[json.RawMessage](data)
	if err != nil || !utf8.Valid(data) {
		return nil, errFields
	}
	var cert, key, own, peer string
	var denied []string
	s := &Snapshot{}
	required := map[string]any{
		"revision": &s.revision, "selfURI": &s.selfURI,
		"certChainPEM": &cert, "keyPEM": &key,
		"ownRootsPEM": &own, "peerRootsPEM": &peer,
		"revokedPeerLeafSHA256": &denied,
	}
	// Exactly one additional role-specific field is required.
	if len(fields) != len(required)+1 {
		return nil, errFields
	}
	for name, dest := range required {
		if err := json.Unmarshal(fields[name], dest); err != nil {
			return nil, errFields
		}
	}
	if s.revision == 0 || denied == nil {
		return nil, errFields
	}
	s.revoked = make(fingerprints)
	for _, item := range denied {
		var id [sha256.Size]byte
		if len(item) != hex.EncodedLen(len(id)) {
			return nil, errFields
		}
		if _, err := hex.Decode(id[:], []byte(item)); err != nil {
			return nil, errFields
		}
		if _, exists := s.revoked[id]; exists {
			return nil, errFields
		}
		s.revoked[id] = struct{}{}
	}

	usage, peerUsage := x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth
	switch role {
	case Master:
		usage, peerUsage = x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth
		s.masterURI = s.selfURI
		table := fields["nodes"]
		if named, ok := fields["namedNodes"]; ok {
			s.named, table = true, named
		}
		s.nodes, err = parseNodes(table, s.masterURI)
		if err != nil {
			return nil, err
		}
		if s.named {
			for _, id := range s.nodes {
				if nodeDNS(id) == "" {
					return nil, errIdentity
				}
			}
		}
	case Node:
		if err := json.Unmarshal(fields["masterURI"], &s.masterURI); err != nil || !validPair(s.masterURI, s.selfURI) {
			return nil, errIdentity
		}
	default:
		return nil, errFields
	}

	certs, err := certificates(cert)
	if err != nil {
		return nil, errChain
	}
	block, rest := decodePEM([]byte(key))
	if block == nil || len(rest) != 0 || !slices.Contains([]string{"PRIVATE KEY", "RSA PRIVATE KEY", "EC PRIVATE KEY"}, block.Type) {
		return nil, errors.New("invalid management private key")
	}
	s.cert, err = tls.X509KeyPair([]byte(cert), []byte(key))
	if err != nil {
		return nil, errors.New("invalid management key pair")
	}
	if err := checkLeaf(certs[0], s.selfURI, usage); err != nil {
		return nil, err
	}
	// Neither role's CA private key may double as this process's leaf key.
	keys := fingerprints{sha256.Sum256(certs[0].RawSubjectPublicKeyInfo): {}}
	ownPool, _, err := roots(own, now, keys, usage)
	if err != nil {
		return nil, err
	}
	s.roots, s.peerRoots, err = roots(peer, now, keys, peerUsage)
	if err != nil {
		return nil, err
	}
	chains, err := verify(certs, ownPool, usage, now)
	if err != nil {
		return nil, err
	}
	for _, chain := range chains {
		if len(chain) < len(certs) || !slices.EqualFunc(chain[:len(certs)], certs, (*x509.Certificate).Equal) {
			continue
		}
		s.validFrom, s.expires = chain[0].NotBefore, chain[0].NotAfter
		for _, c := range chain[1:] {
			if c.NotBefore.After(s.validFrom) {
				s.validFrom = c.NotBefore
			}
			if c.NotAfter.Before(s.expires) {
				s.expires = c.NotAfter
			}
		}
		return s, s.Valid()
	}
	return nil, errChain
}

func parseNodes(data []byte, master string) (map[string]string, error) {
	entries, err := readObject[string](data)
	if err != nil || len(entries) == 0 {
		return nil, errFields
	}
	seen := make(map[string]bool, len(entries))
	for addr, id := range entries {
		ap, err := netip.ParseAddrPort(addr)
		ip := ap.Addr()
		if err != nil || ap.String() != addr || ap.Port() == 0 || !ip.Is4() || !(ip.IsGlobalUnicast() || ip.IsLoopback() || ip.IsLinkLocalUnicast()) {
			return nil, errors.New("invalid management node address")
		}
		if !validPair(master, id) || seen[id] {
			return nil, errIdentity
		}
		seen[id] = true
	}
	return entries, nil
}

func validPair(master, node string) bool {
	prefix := strings.TrimSuffix(master, "master") + "node:"
	id, ok := strings.CutPrefix(node, prefix)
	return masterName.MatchString(master) && ok && nodeName.MatchString(id)
}

// pem.Decode can silently skip malformed blocks and text before a valid block.
func decodePEM(data []byte) (*pem.Block, []byte) {
	data = bytes.TrimSpace(data)
	begin := []byte("-----BEGIN ")
	block, rest := pem.Decode(data)
	if block == nil || len(block.Headers) > 0 || !bytes.HasPrefix(data, begin) || bytes.Count(data[:len(data)-len(rest)], begin) != 1 {
		return nil, nil
	}
	return block, bytes.TrimSpace(rest)
}

func certificates(input string) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	remaining := []byte(input)
	for {
		block, rest := decodePEM(remaining)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, errChain
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errChain
		}
		certs = append(certs, c)
		if len(rest) == 0 {
			return certs, nil
		}
		remaining = rest
	}
}

func roots(input string, now time.Time, keys fingerprints, usage x509.ExtKeyUsage) (*x509.CertPool, fingerprints, error) {
	certs, err := certificates(input)
	if err != nil {
		return nil, nil, errRoots
	}
	pool := x509.NewCertPool()
	ids := make(fingerprints)
	for _, c := range certs {
		key := sha256.Sum256(c.RawSubjectPublicKeyInfo)
		_, seen := keys[key]
		if seen || !c.IsCA || !c.BasicConstraintsValid || now.Before(c.NotBefore) || !now.Before(c.NotAfter) ||
			len(c.UnhandledCriticalExtensions) > 0 || (c.KeyUsage != 0 && c.KeyUsage&x509.KeyUsageCertSign == 0) {
			return nil, nil, errRoots
		}
		if len(c.ExtKeyUsage)+len(c.UnknownExtKeyUsage) > 0 &&
			!slices.Contains(c.ExtKeyUsage, usage) && !slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageAny) {
			return nil, nil, errRoots
		}
		keys[key] = struct{}{}
		ids[sha256.Sum256(c.Raw)] = struct{}{}
		pool.AddCert(c)
	}
	return pool, ids, nil
}

// The DNS SAN is a TLS verification name only. The dialer still uses the
// administrator's literal address. validPair separately checks the cluster URI.
var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func nodeDNS(uri string) string {
	separator := strings.LastIndex(uri, ":node:")
	if separator < 0 {
		return ""
	}
	id := uri[separator+len(":node:"):]
	const suffix = ".cubelet.invalid"
	if len(id)+len(suffix) > 253 {
		return ""
	}
	for _, part := range strings.Split(id, ".") {
		if !dnsLabel.MatchString(part) {
			return ""
		}
	}
	return id + suffix
}

func checkLeaf(c *x509.Certificate, uri string, usage x509.ExtKeyUsage) error {
	if c.IsCA || len(c.URIs) != 1 || c.URIs[0].String() != uri ||
		len(c.ExtKeyUsage) != 1 || c.ExtKeyUsage[0] != usage || len(c.UnknownExtKeyUsage) > 0 ||
		(c.KeyUsage != 0 && c.KeyUsage&x509.KeyUsageDigitalSignature == 0) {
		return errIdentity
	}
	if usage == x509.ExtKeyUsageServerAuth {
		if len(c.IPAddresses) == 0 && len(c.DNSNames) == 1 && c.DNSNames[0] != "" && c.DNSNames[0] == nodeDNS(uri) {
			return nil
		}
		for _, ip := range c.IPAddresses {
			if ip.To4() != nil {
				return nil
			}
		}
		return errIdentity
	}
	return nil
}

func verify(peer []*x509.Certificate, roots *x509.CertPool, usage x509.ExtKeyUsage, now time.Time) ([][]*x509.Certificate, error) {
	intermediate := x509.NewCertPool()
	for _, c := range peer[1:] {
		if c == nil {
			return nil, errChain
		}
		intermediate.AddCert(c)
	}
	chains, err := peer[0].Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediate, KeyUsages: []x509.ExtKeyUsage{usage}, CurrentTime: now,
	})
	if err != nil {
		return nil, errChain
	}
	return chains, nil
}

func (s *Snapshot) checkPeer(peer []*x509.Certificate, uri string, usage x509.ExtKeyUsage) error {
	if err := s.Valid(); err != nil {
		return err
	}
	if len(peer) == 0 || peer[0] == nil {
		return errChain
	}
	if _, revoked := s.revoked[sha256.Sum256(peer[0].Raw)]; revoked {
		return errors.New("revoked management certificate")
	}
	if s.named && usage == x509.ExtKeyUsageServerAuth && len(peer[0].IPAddresses) != 0 {
		return errIdentity
	}
	return checkLeaf(peer[0], uri, usage)
}

// VerifyMaster revalidates the chain of an existing connection against this
// snapshot's roots, current time, required purpose, identity and revocations.
func (s *Snapshot) VerifyMaster(peer []*x509.Certificate) error {
	if s.nodes != nil {
		return errIdentity
	}
	if err := s.checkPeer(peer, s.masterURI, x509.ExtKeyUsageClientAuth); err != nil {
		return err
	}
	_, err := verify(peer, s.roots, x509.ExtKeyUsageClientAuth, time.Now())
	return err
}

func (s *Snapshot) config(uri string, usage x509.ExtKeyUsage) *tls.Config {
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		NextProtos:             []string{"h2"},
		SessionTicketsDisabled: true,
		Certificates:           []tls.Certificate{s.cert},
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.VerifiedChains) == 0 {
				return errChain
			}
			return s.checkPeer(cs.PeerCertificates, uri, usage)
		},
	}
}

// ServerTLS returns the node's configuration for a single generation.
func (s *Snapshot) ServerTLS() *tls.Config {
	if s.nodes != nil {
		return nil
	}
	cfg := s.config(s.masterURI, x509.ExtKeyUsageClientAuth)
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	cfg.ClientCAs = s.roots.Clone()
	return cfg
}

// ClientTLS binds standard TLS IP verification and the expected URI to one
// enrolled endpoint. The caller must dial this exact address.
func (s *Snapshot) ClientTLS(addr string) (*tls.Config, error) {
	if err := s.Valid(); err != nil {
		return nil, err
	}
	uri, ok := s.nodes[addr]
	if !ok {
		return nil, errors.New("unregistered management node address")
	}
	cfg := s.config(uri, x509.ExtKeyUsageServerAuth)
	cfg.ServerName, _, _ = strings.Cut(addr, ":")
	if s.named {
		cfg.ServerName = nodeDNS(uri)
	}
	cfg.RootCAs = s.roots.Clone()
	return cfg, nil
}
