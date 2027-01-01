// SPDX-License-Identifier: Apache-2.0

package managementauth

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tencentcloud/CubeSandbox/pkgs/proto/managementauth/authtest"
)

func TestDirectoryOption(t *testing.T) {
	p := authtest.New(t)
	p.Write(t, 1, target)
	parse := func(args ...string) (*Store, error) {
		var dir DirectoryFlag
		flags := flag.NewFlagSet("master", flag.ContinueOnError)
		flags.Var(&dir, DirectoryOption, "")
		if err := flags.Parse(args); err != nil {
			return nil, err
		}
		return dir.Open(Master, flags.Args())
	}
	if store, err := parse(); store != nil || err != nil {
		t.Fatal("legacy mode should require no credentials")
	}
	opt := "--" + DirectoryOption
	pinForService(t, p.MasterDir, Master)
	if store, err := parse(opt, p.MasterDir); store == nil || err != nil {
		t.Fatal("expected strict mode", err)
	}
	for _, args := range [][]string{
		{opt + "="}, {opt, t.TempDir()}, {opt, p.NodeDir}, {opt, p.MasterDir, opt, p.MasterDir},
		{"--", opt + "=" + p.MasterDir}, {"positional", opt, p.MasterDir},
	} {
		if _, err := parse(args...); err == nil {
			t.Fatalf("expected startup error for %q", args)
		}
	}
}

func TestRotationAndRevocation(t *testing.T) {
	p := authtest.New(t)
	p.Write(t, 1, target)
	s := mustOpen(t, p.NodeDir, Node)
	v1 := current(t, s)
	master, err := x509.ParseCertificate(p.MasterDER)
	if err != nil {
		t.Fatal(err)
	}
	peer := []*x509.Certificate{master}
	if err := v1.VerifyMaster(peer); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.Reload(); err != nil || changed || current(t, s) != v1 {
		t.Fatal("identical read changed snapshot", err)
	}
	for _, rev := range []uint64{2, 1, 3} {
		p.Write(t, rev, target)
		if rev == 3 {
			authtest.EditBundle(t, p.NodeDir, func(m map[string]any) {
				m["revokedPeerLeafSHA256"] = []string{fmt.Sprintf("%x", sha256.Sum256(master.Raw))}
			})
		}
		changed, err := s.Reload()
		snap := current(t, s)
		if rev == 1 {
			if changed || err == nil || snap.Revision() != 2 {
				t.Fatal("accepted rollback")
			}
			continue
		}
		if !changed || err != nil || snap.Revision() != rev {
			t.Fatalf("rotation to %d failed: %v", rev, err)
		}
		if snap.TrustChanged(v1) != (rev == 3) {
			t.Fatalf("unexpected urgency at %d", rev)
		}
		if (snap.VerifyMaster(peer) != nil) != (rev == 3) {
			t.Fatalf("wrong decision on existing peer at %d", rev)
		}
	}
	p.Write(t, 4, target)
	if _, err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	if !current(t, s).TrustChanged(v1) {
		t.Error("missed intermediate revocation")
	}
	if err := v1.VerifyMaster(peer); err != nil {
		t.Fatal("rotation mutated old snapshot", err)
	}
}

func TestRejectChangedRevisionOrEnrollment(t *testing.T) {
	p := authtest.New(t)
	p.Write(t, 1, target)
	s := mustOpen(t, p.MasterDir, Master)
	before := current(t, s)
	for i, addr := range []string{target, "127.0.0.1:23456"} {
		p.Write(t, uint64(i+1), addr)
		if changed, err := s.Reload(); changed || err == nil || current(t, s) != before {
			t.Fatal("accepted changed content at same revision or changed enrollment")
		}
	}
}

func TestTrustOverlapThenRemoval(t *testing.T) {
	p, next := authtest.New(t), authtest.New(t)
	p.Write(t, 1, target)
	next.Write(t, 1, target)
	s := mustOpen(t, p.NodeDir, Node)
	initial := current(t, s)
	// Read only the public trust root from the second deployment.
	var bundle struct {
		Peer string `json:"peerRootsPEM"`
	}
	if err := json.Unmarshal(authtest.ReadBundle(t, next.NodeDir), &bundle); err != nil {
		t.Fatal(err)
	}
	readMaster := func(der []byte) []*x509.Certificate {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return []*x509.Certificate{c}
	}
	oldMaster, newMaster := readMaster(p.MasterDER), readMaster(next.MasterDER)
	if initial.VerifyMaster(oldMaster) != nil || initial.VerifyMaster(newMaster) == nil {
		t.Fatal("unexpected initial trust")
	}
	authtest.EditBundle(t, p.NodeDir, func(m map[string]any) {
		m["revision"] = 2
		m["peerRootsPEM"] = m["peerRootsPEM"].(string) + bundle.Peer
	})
	if _, err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	overlap := current(t, s)
	if overlap.TrustChanged(initial) || overlap.VerifyMaster(oldMaster) != nil || overlap.VerifyMaster(newMaster) != nil {
		t.Fatal("overlapping roots should permit both generations without forced invalidation")
	}
	authtest.EditBundle(t, p.NodeDir, func(m map[string]any) {
		m["revision"] = 3
		m["peerRootsPEM"] = bundle.Peer
	})
	if _, err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	final := current(t, s)
	if !final.TrustChanged(overlap) || final.VerifyMaster(oldMaster) == nil || final.VerifyMaster(newMaster) != nil {
		t.Fatal("removed root should invalidate previous credentials")
	}
}

func TestWatchStaleAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := authtest.New(t)
		p.Write(t, 1, target)
		s := mustOpen(t, p.NodeDir, Node)
		v1 := current(t, s)
		orig := authtest.ReadBundle(t, p.NodeDir)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		events := make(chan error, 10)
		go s.Watch(ctx, func(err error) { events <- err })
		expectEvent := func(wantError bool) {
			t.Helper()
			if len(events) != 1 {
				t.Fatalf("expected one notification, got %d", len(events))
			}
			if err := <-events; (err != nil) != wantError {
				t.Fatalf("unexpected notification: %v", err)
			}
		}
		synctest.Wait()
		authtest.WriteBundle(t, p.NodeDir, []byte("{"))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		expectEvent(true)
		if current(t, s) != v1 {
			t.Fatal("failed reload lost current snapshot")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		expectEvent(true)
		if _, err := s.Current(); err == nil {
			t.Fatal("missing stale failure")
		}
		authtest.WriteBundle(t, p.NodeDir, orig)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		expectEvent(false)
		if current(t, s) != v1 {
			t.Fatal("missing recovery")
		}
		p.Write(t, 2, target)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		expectEvent(false)
		if current(t, s).Revision() != 2 {
			t.Fatal("missing rotation")
		}
		cancel()
		synctest.Wait()
		time.Sleep(time.Minute)
		if _, err := s.Current(); err == nil {
			t.Fatal("stopped watcher kept stale snapshot alive")
		}
	})
}

func TestExpiryBeforeStale(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := authtest.New(t)
		p.WriteWith(t, 1, target, func(m, _ *x509.Certificate) { m.NotAfter = time.Now().Add(10 * time.Second) })
		s := mustOpen(t, p.MasterDir, Master)
		v1 := current(t, s)
		time.Sleep(11 * time.Second)
		if _, err := s.Current(); err == nil || v1.Valid() == nil {
			t.Fatal("expired credential remained available")
		}
		if _, err := s.Reload(); err == nil {
			t.Fatal("unchanged expired bundle accepted")
		}
		p.Write(t, 2, target)
		if changed, err := s.Reload(); err != nil || !changed {
			t.Fatal("valid renewal failed", err)
		}
		if current(t, s).Revision() != 2 {
			t.Fatal("renewal not published")
		}
	})
}
