package netupgrade

import (
	"fmt"
	"log"
	"net"
	"os/exec"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

const (
	inputChain  = "CUBE-NETNS-STARTUP-IN"
	outputChain = "CUBE-NETNS-STARTUP-OUT"
	ports       = "20000:65535"
)

func installStartupGate(device string) error {
	var current unix.Stat_t
	if err := unix.Stat("/proc/thread-self/ns/net", &current); err != nil {
		return err
	}
	if _, err := checkedHostNetNS(current.Ino); err != nil {
		return err
	}
	if device == "" {
		device = "eth0"
		if routes, err := netlink.RouteGet(net.IPv4(1, 1, 1, 1)); err == nil && len(routes) > 0 {
			if link, err := netlink.LinkByIndex(routes[0].LinkIndex); err == nil {
				device = link.Attrs().Name
			}
		}
	}
	if strings.ContainsAny(device, "+\"'\\ \t\r\n") {
		return fmt.Errorf("invalid startup gate interface %q", device)
	}
	if _, err := net.InterfaceByName(device); err != nil {
		return err
	}
	if _, err := update(true, device, run); err != nil {
		return err
	}
	log.Printf("Pod startup gate installed on %s", device)
	return nil
}

func update(install bool, device string, command func(string, string, ...string) (string, error)) (bool, error) {
	rules, err := command("", "iptables", "-w", "5", "-S")
	if err != nil {
		return false, err
	}
	lines := "\n" + rules + "\n"
	input := strings.Contains(lines, "\n-N "+inputChain+"\n")
	output := strings.Contains(lines, "\n-N "+outputChain+"\n")
	if input != output {
		return false, fmt.Errorf("incomplete Pod startup gate")
	}
	if install == input {
		return false, nil
	}
	if _, err := command(transaction(install, device), "iptables-restore", "--wait", "5", "--noflush"); err != nil {
		return false, err
	}
	return true, nil
}

func transaction(install bool, device string) string {
	if !install {
		return fmt.Sprintf(`*filter
-D INPUT -j %[1]s
-D OUTPUT -j %[2]s
-F %[1]s
-F %[2]s
-X %[1]s
-X %[2]s
COMMIT
`, inputChain, outputChain)
	}
	return fmt.Sprintf(`*filter
:%[1]s - [0:0]
:%[2]s - [0:0]
-A %[1]s -i %[3]s -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j RETURN
-A %[1]s -i %[3]s -p tcp --dport %[4]s -j DROP
-A %[1]s -i %[3]s -p udp --dport %[4]s -j DROP
-A %[2]s -o %[3]s -p tcp --sport %[4]s --tcp-flags RST RST -j DROP
-A %[2]s -o %[3]s -p icmp --icmp-type port-unreachable -j DROP
-I INPUT 1 -j %[1]s
-I OUTPUT 1 -j %[2]s
COMMIT
`, inputChain, outputChain, device, ports)
}

func run(stdin, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}
