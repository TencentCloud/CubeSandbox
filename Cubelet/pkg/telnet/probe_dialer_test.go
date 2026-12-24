// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package telnet

import (
	"net"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sys/unix"
)

func probeMetricValue(t *testing.T, name string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name || len(mf.Metric) == 0 {
			continue
		}
		m := mf.Metric[0]
		if m.Gauge != nil {
			return m.GetGauge().GetValue()
		}
		if m.Counter != nil {
			return m.GetCounter().GetValue()
		}
	}
	t.Fatalf("metric %s not found", name)
	return 0
}

func TestProbeDialerMarksSocket(t *testing.T) {
	prev := probeSocketMark.Load()
	t.Cleanup(func() { probeSocketMark.Store(prev) })
	SetProbeSocketMark(DefaultProbeSocketMark)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	conn, err := NewProbeDialer(2*time.Second).Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial with SO_MARK failed: %v", err)
	}
	defer conn.Close()

	tcpConn, ok := conn.(*net.TCPConn)
	if !ok {
		t.Fatalf("expected *net.TCPConn, got %T", conn)
	}
	raw, err := tcpConn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var mark int
	var getErr error
	if err := raw.Control(func(fd uintptr) {
		mark, getErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK)
	}); err != nil {
		t.Fatal(err)
	}
	if getErr != nil {
		t.Fatalf("getsockopt(SO_MARK): %v", getErr)
	}

	checkErr := CheckProbeSocketMark()
	if checkErr != nil {
		// Unprivileged unit-test environments (no CAP_NET_ADMIN/NET_RAW)
		// must degrade gracefully: dial still succeeds without the mark.
		if got := probeMetricValue(t, "cubelet_probe_socket_mark_available"); got != 0 {
			t.Fatalf("available gauge=%v, want 0 when SO_MARK is unavailable", got)
		}
		if got := probeMetricValue(t, "cubelet_probe_socket_mark_failures_total"); got < 1 {
			t.Fatalf("failure counter=%v, want >= 1 after degraded SO_MARK", got)
		}
		t.Logf("SO_MARK unavailable in this environment (degraded): %v", checkErr)
		return
	}
	if got := probeMetricValue(t, "cubelet_probe_socket_mark_available"); got != 1 {
		t.Fatalf("available gauge=%v, want 1 after successful SO_MARK preflight", got)
	}
	if uint32(mark) != DefaultProbeSocketMark {
		t.Fatalf("socket SO_MARK=%#x, want %#x", uint32(mark), DefaultProbeSocketMark)
	}
}

func TestNewProbeTransportDisablesKeepAlives(t *testing.T) {
	tr := NewProbeTransport()
	if !tr.DisableKeepAlives {
		t.Fatal("probe transport must disable keep-alives")
	}
	if tr.DialContext == nil {
		t.Fatal("probe transport must set probe DialContext")
	}
}

func TestSetProbeSocketMarkIgnoresZero(t *testing.T) {
	prev := probeSocketMark.Load()
	t.Cleanup(func() { probeSocketMark.Store(prev) })
	SetProbeSocketMark(0xCE050000)
	SetProbeSocketMark(0)
	if got := probeSocketMark.Load(); got != 0xCE050000 {
		t.Fatalf("zero mark overwrote active mark: got %#x", got)
	}
}
