// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package telnet

import (
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/sys/unix"

	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/log"
)

// DefaultProbeSocketMark matches cube_probe_mark in CubeNet/src/localgw.bpf.c.
const DefaultProbeSocketMark uint32 = 0xCE030000

var (
	probeSocketMark   atomic.Uint32
	probeMarkWarnOnce sync.Once

	probeSocketMarkAvailable = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "cubelet_probe_socket_mark_available",
		Help: "1 when the SO_MARK preflight check succeeded for internal probe sockets, 0 otherwise.",
	})
	probeSocketMarkFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cubelet_probe_socket_mark_failures_total",
		Help: "Total number of failed SO_MARK setsockopt calls on internal probe sockets.",
	})
)

func init() {
	probeSocketMark.Store(DefaultProbeSocketMark)
}

// SetProbeSocketMark updates the SO_MARK stamped on internal Cubelet->sandbox
// probe sockets so it stays in lock-step with CubeNet's resolved probe mark.
func SetProbeSocketMark(mark uint32) {
	if mark == 0 {
		return
	}
	probeSocketMark.Store(mark)
}

// CheckProbeSocketMark verifies that this process can stamp SO_MARK on a TCP
// socket without sending any traffic. The result is exposed as a gauge so a
// node that cannot set SO_MARK is detectable instead of silently degrading.
func CheckProbeSocketMark() error {
	mark := probeSocketMark.Load()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		probeSocketMarkAvailable.Set(0)
		return err
	}
	defer unix.Close(fd)
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_MARK, int(mark)); err != nil {
		probeSocketMarkAvailable.Set(0)
		return err
	}
	probeSocketMarkAvailable.Set(1)
	return nil
}

// NewProbeDialer returns a net.Dialer that stamps SO_MARK on outgoing sockets
// so CubeNet's from_envoy skips idle-activity accounting for internal probes.
func NewProbeDialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout:   timeout,
		KeepAlive: -1,
		Control: func(_, _ string, c syscall.RawConn) error {
			mark := probeSocketMark.Load()
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, int(mark))
			}); err != nil {
				return err
			}
			if sockErr != nil {
				// SO_MARK failure must not break probe connectivity and trigger
				// restartPolicy churn; degrade visibly via the failure counter.
				probeSocketMarkFailures.Inc()
				probeMarkWarnOnce.Do(func() {
					log.L.Errorf("unable to set SO_MARK=%#x on probe socket (degrading without mark; probes may delay auto-pause): %v", mark, sockErr)
				})
			}
			return nil
		},
	}
}

// NewProbeTransport returns an http.Transport for internal Cubelet->sandbox
// probes: connections are never pooled and carry the internal probe SO_MARK.
func NewProbeTransport() *http.Transport {
	return &http.Transport{
		DisableKeepAlives: true,
		DialContext:       NewProbeDialer(30 * time.Second).DialContext,
	}
}
