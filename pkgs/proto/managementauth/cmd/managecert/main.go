// SPDX-License-Identifier: Apache-2.0

// Command managecert prepares credentials for an offline single-node trial.
package main

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"time"

	auth "github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth"
)

var usage = errors.New(`managecert init -out DIR -cluster NAME -node NAME -addr IPv4:port
managecert rotate -in DIR -out DIR [-issuer DIR] [-addr IPv4:port] [-revoke-previous]
managecert move -in DIR -out DIR -addr IPv4:port
managecert pin -in PEER_DIR -role master|node -out STATE_DIR
managecert check -in DIR [-min-validity DURATION] [-min-root-validity DURATION]`)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("OK")
}

func run(args []string) error {
	if len(args) == 0 {
		return usage
	}
	cmd := args[0]
	f := flag.NewFlagSet(cmd, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var in, out, addr, cluster, node, issuer, role string
	var revoke bool
	var minValidity, minRootValidity time.Duration
	if cmd != "init" {
		f.StringVar(&in, "in", "", "")
	}
	if cmd != "check" {
		f.StringVar(&out, "out", "", "")
	}
	if cmd != "check" && cmd != "pin" {
		f.StringVar(&addr, "addr", "", "")
	}
	switch cmd {
	case "init":
		f.StringVar(&cluster, "cluster", "", "")
		f.StringVar(&node, "node", "", "")
	case "rotate":
		f.StringVar(&issuer, "issuer", "", "")
		f.BoolVar(&revoke, "revoke-previous", false, "")
	case "pin":
		f.StringVar(&role, "role", "", "")
	case "check":
		f.DurationVar(&minValidity, "min-validity", 0, "")
		f.DurationVar(&minRootValidity, "min-root-validity", 0, "")
	case "move":
	default:
		return usage
	}
	if f.Parse(args[1:]) != nil || f.NArg() != 0 || cmd != "check" && out == "" || cmd != "init" && in == "" {
		return usage
	}
	if minValidity < 0 || minRootValidity < 0 {
		return usage
	}
	if cmd != "check" {
		out = filepath.Clean(out)
		if _, err := os.Lstat(out); !os.IsNotExist(err) {
			return errors.New("use a new output directory")
		}
		parent := filepath.Dir(out)
		if _, err := os.Lstat(filepath.Join(parent, "bundle.json")); !os.IsNotExist(err) {
			return errors.New("keep output outside peer credential directories")
		}
		info, err := os.Lstat(parent)
		if err != nil || !info.IsDir() || runtime.GOOS != "windows" && info.Mode().Perm()&0022 != 0 {
			return errors.New("use a trusted output parent without group or public write access")
		}
	}
	if cmd == "pin" {
		r, ok := map[string]auth.Role{"master": auth.Master, "node": auth.Node}[role]
		if !ok {
			return usage
		}
		if err := privateFile(filepath.Join(in, "bundle.json")); err != nil {
			return err
		}
		return auth.Pin(in, r, out)
	}

	var p pair
	if cmd == "init" {
		if node == "" || cluster == "" || addr == "" {
			return usage
		}
		prefix := "urn:cubesandbox:" + cluster + ":"
		p.master.Self = prefix + "master"
		p.node.Self = prefix + "node:" + node
		p.node.Master = p.master.Self
	} else {
		prev, err := check(in)
		if err != nil {
			return err
		}
		if cmd == "check" {
			return prev.checkValidity(minValidity, minRootValidity)
		}
		p = prev
		if p.master.Revision == math.MaxUint64 {
			return errors.New("revision exhausted")
		}
		if cmd == "move" && (addr == "" || p.master.Nodes[addr] != "") {
			return errors.New("move requires a new address")
		}
		if issuer == "" {
			issuer = filepath.Join(in, "issuer")
		}
	}
	if addr != "" {
		p.master.Nodes = map[string]string{addr: p.node.Self}
	}
	p.master.Revision++
	p.node.Revision++
	stage, err := os.MkdirTemp(filepath.Dir(out), ".managecert-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if cmd == "init" {
		issuer = filepath.Join(stage, "issuer")
		if err := os.Mkdir(issuer, 0700); err != nil {
			return err
		}
	}
	if cmd != "move" {
		if err := issue(issuer, &p, cmd == "init", revoke); err != nil {
			return err
		}
	}
	for role, b := range map[string]bundle{"master": p.master, "node": p.node} {
		dir := filepath.Join(stage, role)
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		data, err := json.Marshal(b)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "bundle.json"), data, 0600); err != nil {
			return err
		}
	}
	if _, err := check(stage); err != nil {
		return err
	}
	return os.Rename(stage, out)
}

func privateFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return errors.New("use a private regular file")
	}
	return nil
}

func readBundle(dir string, role auth.Role, b *bundle) (*auth.Snapshot, error) {
	if err := privateFile(filepath.Join(dir, "bundle.json")); err != nil {
		return nil, err
	}
	store, err := auth.Open(dir, role)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "bundle.json"))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, b); err != nil {
		return nil, errors.New("invalid bundle")
	}
	return store.Current()
}

func check(dir string) (pair, error) {
	var p pair
	m, err := readBundle(filepath.Join(dir, "master"), auth.Master, &p.master)
	if err != nil {
		return pair{}, err
	}
	n, err := readBundle(filepath.Join(dir, "node"), auth.Node, &p.node)
	if err != nil {
		return pair{}, err
	}
	if len(p.master.Nodes) != 1 || m.Revision() != n.Revision() || p.master.Own != p.node.Peer || p.node.Own != p.master.Peer {
		return pair{}, errors.New("expected a matching single-node generation")
	}
	for addr := range p.master.Nodes {
		if handshake(m, n, addr) != nil {
			return pair{}, errors.New("offline mutual TLS handshake failed")
		}
	}
	return p, nil
}

func handshake(master, node *auth.Snapshot, addr string) error {
	client, err := master.ClientTLS(addr)
	if err != nil {
		return err
	}
	a, b := net.Pipe()
	deadline := time.Now().Add(4 * time.Second)
	a.SetDeadline(deadline)
	b.SetDeadline(deadline)
	done := make(chan error, 1)
	go func() {
		done <- tls.Client(a, client).Handshake()
		a.Close()
	}()
	err = tls.Server(b, node.ServerTLS()).Handshake()
	b.Close()
	return errors.Join(err, <-done)
}
