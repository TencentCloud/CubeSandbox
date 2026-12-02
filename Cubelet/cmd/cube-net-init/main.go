package main

import (
	"flag"
	"log"
	"os"

	"github.com/tencentcloud/CubeSandbox/Cubelet/internal/netupgrade"
)

func main() {
	var opts netupgrade.InitOptions
	flag.StringVar(&opts.PinDir, "pin-dir", "/run/cube-node-netns", "host mount namespace directory")
	flag.StringVar(&opts.SandboxCIDR, "sandbox-cidr", os.Getenv("CUBE_SANDBOX_NETWORK_CIDR"), "sandbox IPv4 CIDR")
	flag.IntVar(&opts.IfindexFloor, "ifindex-floor", netupgrade.IfindexFloor, "minimum automatic ifindex allocation watermark")
	strategy := flag.String("upgrade-strategy", "", "CubeNode upgrade strategy (required)")
	gateOnly := flag.Bool("startup-gate", false, "only install the Pod startup firewall gate")
	gateDevice := flag.String("startup-gate-interface", "", "Pod interface for the startup gate (default: auto-detect)")
	flag.Parse()

	if *gateOnly {
		if err := netupgrade.RunGate(*strategy, *gateDevice); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := netupgrade.RunInit(*strategy, opts); err != nil {
		log.Fatal(err)
	}
}
