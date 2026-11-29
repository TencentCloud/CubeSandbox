// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Command facade is the Phase 0/1 prototype of an envd-compatible data plane
// for Sandswap-backed sandboxes. See prototypes/sandswap-facade/README.md.
package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/facade"
	"github.com/tencentcloud/CubeSandbox/prototypes/sandswap-facade/internal/sandswap"
)

func main() {
	var (
		listen      = flag.String("listen", ":49983", "HTTP listen address of the facade (the envd port CubeProxy dials)")
		gateway     = flag.String("gateway", "http://127.0.0.1:13000", "Sandswap gateway agent-API base URL")
		cubeletSock = flag.String("cubelet-socket", "/data/cubelet/cubelet-operation.sock",
			"Cubelet operation socket that answers GET /tinyvm/binding/{id}; empty disables it and uses -bindings")
		bindingTTL   = flag.Duration("binding-cache-ttl", 10*time.Minute, "how long a fetched binding is cached")
		bindingWait  = flag.Duration("binding-timeout", 2*time.Second, "per-lookup timeout against Cubelet")
		bindings     = flag.String("bindings", "", "JSON file mapping sandbox id -> {sandfs_id, api_key}; used when -cubelet-socket is empty")
		retry        = flag.Duration("retry-budget", 2*time.Second, "total time to retry retryable gateway errors (SANDBOX_CLEANING, NO_AVAILABLE_SANDBOX, ...)")
		maxTimeout   = flag.Int("max-timeout", 180, "gateway's maximum sync command timeout in seconds")
		loginShell   = flag.Bool("login-shell", false, "run SDK commands as \"bash -l -c\" (envd parity, sources /etc/profile); off by default because a Sandswap sandbox is not a login session and profile sourcing costs ~9 ms per command over virtio-fs")
		execAPI      = flag.String("exec-api", "argv", "how the SDK's process spec reaches Sandswap: \"argv\" (direct exec, no shell, needs Sandswap with exec extras) or \"shell\" (a shell string, for older gateways)")
		timing       = flag.Bool("timing", false, "log per-request stage durations (binding lookup, gateway round trip, total)")
		allowSources = flag.String("allow-sources", "", "comma-separated CIDRs allowed to call the facade; empty accepts every source")
	)
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	gw := sandswap.New(*gateway, "")

	var lookup facade.BindingLookup
	switch {
	case *cubeletSock != "":
		lookup = facade.NewBindingResolver(facade.NewCubeletFetcher(*cubeletSock, *bindingWait), *bindingTTL)
	case *bindings != "":
		lookup = facade.NewBindingStore(*bindings)
	default:
		lookup = facade.NewBindingStore("")
	}

	srv := facade.New(gw, lookup, *retry, *maxTimeout)
	srv.LoginShell = *loginShell
	switch *execAPI {
	case "argv":
		srv.ExecArgv = true
	case "shell":
		srv.ExecArgv = false
	default:
		log.Printf("invalid -exec-api %q: want argv or shell", *execAPI)
		os.Exit(2)
	}
	srv.Timing = *timing
	sources, err := facade.ParseSources(*allowSources)
	if err != nil {
		log.Printf("invalid -allow-sources: %v", err)
		os.Exit(2)
	}
	srv.AllowedSources = sources

	log.Printf("sandswap-facade listening on %s -> %s (bindings=%s, exec-api=%s, timing=%v)",
		*listen, *gateway, describeBindingSource(*cubeletSock, *bindings), *execAPI, *timing)
	if err := http.ListenAndServe(*listen, srv.Handler()); err != nil {
		log.Printf("facade exited: %v", err)
		os.Exit(1)
	}
}

func describeBindingSource(socket, bindings string) string {
	if socket != "" {
		return "cubelet:" + socket
	}
	if bindings != "" {
		return "file:" + bindings
	}
	return "none"
}
