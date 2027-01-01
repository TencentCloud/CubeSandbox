// SPDX-License-Identifier: Apache-2.0

package managementauth

import (
	"crypto/sha256"
	"crypto/x509"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth/authtest"
)

func pinForService(t *testing.T, dir string, role Role) {
	t.Helper()
	dest := dir + ".state"
	if err := Pin(dir, role, dest); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dest); err != nil {
			t.Error(err)
		}
	})
}

func TestProcessRestart(t *testing.T) {
	if dir := os.Getenv("MANAGEMENT_TEST_NODE_DIR"); dir != "" {
		s, err := DirectoryFlag(dir).Open(Node, nil)
		if err != nil {
			fmt.Println("startup rejected")
			return
		}
		fmt.Println("accepted", current(t, s).Revision())
		return
	}
	p := authtest.New(t)
	p.Write(t, 1, ipA)
	start := func(want string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestProcessRestart$")
		cmd.Env = append(os.Environ(), "MANAGEMENT_TEST_NODE_DIR="+p.NodeDir)
		b, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(b), want+"\n") {
			t.Fatalf("restart: %q, %v, expected %q", b, err, want)
		}
	}
	start("startup rejected")
	pinForService(t, p.NodeDir, Node)
	start("accepted 1")
	old := authtest.ReadBundle(t, p.NodeDir)
	master, err := x509.ParseCertificate(p.MasterDER)
	if err != nil {
		t.Fatal(err)
	}
	revoked := fmt.Sprintf("%x", sha256.Sum256(master.Raw))
	deny := func() {
		authtest.EditBundle(t, p.NodeDir, func(m map[string]any) { m["revokedPeerLeafSHA256"] = []string{revoked} })
	}
	p.Write(t, 2, ipA)
	deny()
	start("accepted 2")
	authtest.WriteBundle(t, p.NodeDir, old)
	start("startup rejected")
	p.Write(t, 2, ipA)
	deny()
	start("startup rejected")
	p.Write(t, 3, ipA)
	start("startup rejected")
	deny()
	start("accepted 3")
	s, err := DirectoryFlag(p.NodeDir).Open(Node, nil)
	if err != nil {
		t.Fatal(err)
	}
	if current(t, s).VerifyMaster([]*x509.Certificate{master}) == nil {
		t.Fatal("accepted a revoked Master")
	}
}

func TestStateBeforePublication(t *testing.T) {
	p := authtest.New(t)
	p.Write(t, 1, ipA)
	dir := DirectoryFlag(p.MasterDir)
	pinForService(t, p.MasterDir, Master)
	state := p.MasterDir + ".state"
	if err := Pin(p.MasterDir, Master, state); err == nil {
		t.Fatal("reinitialized state")
	}
	s, err := dir.Open(Master, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.Write(t, 2, ipA)
	lock := filepath.Join(state, "updating")
	if err := os.Mkdir(lock, 0700); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.Reload(); err == nil || changed || current(t, s).Revision() != 1 {
		t.Fatal("published without durable record")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.Reload(); err != nil || !changed || current(t, s).Revision() != 2 {
		t.Fatal("did not recover", err)
	}
	file := filepath.Join(state, "floor.json")
	if err := os.WriteFile(file, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.Open(Master, nil); err == nil {
		t.Fatal("accepted corrupt state")
	}
	if _, err := s.Reload(); err == nil {
		t.Fatal("renewed freshness despite damaged state")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.Open(Master, nil); err == nil {
		t.Fatal("recreated missing state")
	}
}

func TestAddressHistoryOnRestart(t *testing.T) {
	p := authtest.New(t)
	p.Write(t, 1, ipA)
	namedMap(t, p, 1, map[string]string{ipA: idOne, ipB: idTwo})
	pinForService(t, p.MasterDir, Master)
	dir := DirectoryFlag(p.MasterDir)
	namedMap(t, p, 2, map[string]string{ipC: idOne, ipB: idTwo})
	if _, err := dir.Open(Master, nil); err != nil {
		t.Fatal(err)
	}
	namedMap(t, p, 3, map[string]string{ipC: idOne, ipA: idTwo})
	if _, err := dir.Open(Master, nil); err == nil {
		t.Fatal("reassigned an old address")
	}
	namedMap(t, p, 3, map[string]string{ipA: idOne, ipB: idTwo})
	if _, err := dir.Open(Master, nil); err != nil {
		t.Fatal(err)
	}
}

func TestRestartRollback(t *testing.T) {
	p := authtest.New(t)
	p.Write(t, 1, ipA)
	old := authtest.ReadBundle(t, p.NodeDir)
	dir := DirectoryFlag(p.NodeDir)
	pinForService(t, p.NodeDir, Node)
	s, err := dir.Open(Node, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.Write(t, 2, ipA)
	if changed, err := s.Reload(); err != nil || !changed {
		t.Fatal(err)
	}
	authtest.WriteBundle(t, p.NodeDir, old)
	if _, err := s.Reload(); err == nil {
		t.Fatal("live downgrade")
	}
	if _, err := dir.Open(Node, nil); err == nil {
		t.Fatal("restart accepted revision 1 after revision 2")
	}
}

func TestStaleWriterCannotRefreshAfterExternalAdvance(t *testing.T) {
	p := authtest.New(t)
	p.Write(t, 1, ipA)
	old := authtest.ReadBundle(t, p.NodeDir)
	dir := DirectoryFlag(p.NodeDir)
	pinForService(t, p.NodeDir, Node)
	s, err := dir.Open(Node, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.Write(t, 2, ipA)
	fresh := authtest.ReadBundle(t, p.NodeDir)
	if _, err := dir.Open(Node, nil); err != nil {
		t.Fatal(err)
	}
	authtest.WriteBundle(t, p.NodeDir, old)
	if _, err := s.Reload(); err == nil {
		t.Fatal("refreshed stale generation")
	}
	authtest.WriteBundle(t, p.NodeDir, fresh)
	if changed, err := s.Reload(); err != nil || !changed || current(t, s).Revision() != 2 {
		t.Fatal("same revision recovery", err)
	}
}
