package netupgrade

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestRemoveReportsFirewallErrors(t *testing.T) {
	commitError := errors.New("restore failed")
	changed, err := update(false, "", func(stdin, name string, args ...string) (string, error) {
		if name == "iptables" {
			return "-N " + inputChain + "\n-N " + outputChain + "\n", nil
		}
		if name != "iptables-restore" || !strings.Contains(stdin, "-D INPUT -j "+inputChain) || !strings.Contains(stdin, "-D OUTPUT -j "+outputChain) {
			t.Fatalf("unexpected remove command: %s %v\n%s", name, args, stdin)
		}
		return "", commitError
	})
	if changed || !errors.Is(err, commitError) {
		t.Fatalf("changed = %t, error = %v; want false, %v", changed, err, commitError)
	}
}

func TestGateLifecycle(t *testing.T) {
	if os.Getenv("CUBE_TEST_NETNS_GATE") != "1" {
		t.Skip("requires an isolated network namespace with CAP_NET_ADMIN")
	}
	if output, err := exec.Command("iptables", "-A", "INPUT", "-i", "lo", "-j", "ACCEPT").CombinedOutput(); err != nil {
		t.Fatalf("add pre-existing rule: %v: %s", err, output)
	}
	t.Cleanup(func() {
		_, _ = update(false, "", run)
		_ = exec.Command("iptables", "-D", "INPUT", "-i", "lo", "-j", "ACCEPT").Run()
	})
	for _, step := range []struct {
		name string
		run  func() (bool, error)
		want bool
	}{
		{"install", func() (bool, error) { return update(true, "eth0", run) }, true},
		{"retry install", func() (bool, error) { return update(true, "eth0", run) }, false},
		{"remove", func() (bool, error) { return update(false, "", run) }, true},
		{"retry remove", func() (bool, error) { return update(false, "", run) }, false},
	} {
		t.Run(step.name, func(t *testing.T) {
			changed, err := step.run()
			if err != nil || changed != step.want {
				t.Fatalf("changed = %t, error = %v; want %t, nil", changed, err, step.want)
			}
		})
	}
	rules, err := run("", "iptables", "-S")
	if err != nil || !strings.Contains(rules, "-A INPUT -i lo -j ACCEPT\n") || strings.Contains(rules, "CUBE-NETNS-STARTUP") {
		t.Fatalf("unexpected filter rules after removal: %v\n%s", err, rules)
	}
}
