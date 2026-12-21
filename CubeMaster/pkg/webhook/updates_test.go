// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	cubebox "github.com/tencentcloud/CubeSandbox/pkgs/proto/services/cubebox/v1"
	"google.golang.org/protobuf/proto"
)

func TestNetworkProtoProjection(t *testing.T) {
	for _, empty := range [][]string{nil, {}} {
		raw := &cubebox.CubeNetworkConfig{AllowOut: empty, DenyOut: empty}
		b, e := proto.Marshal(raw)
		require.NoError(t, e)
		decoded := &cubebox.CubeNetworkConfig{}
		require.NoError(t, proto.Unmarshal(b, decoded))
		n := mapNetwork(&NetworkFields{AllowOut: decoded.AllowOut, DenyOut: decoded.DenyOut})
		b, e = json.Marshal(n)
		require.NoError(t, e)
		require.JSONEq(t, `{"allowed_cidrs":null,"denied_cidrs":null,"allowed_domains":null}`, string(b))
	}
	for _, deny := range []bool{false, true} {
		n := mapNetwork(&NetworkFields{AllowOut: []string{"8.8.8.8", "10.1.2.3/8", "*.EXAMPLE.com."}, DenyOut: []string{"1.2.3.4"}, DenyInternet: deny})
		require.Equal(t, []string{"8.8.8.8/32", "10.0.0.0/8"}, n.AllowedCIDRs)
		require.Equal(t, []string{"*.example.com"}, n.AllowedDomains)
		if deny {
			require.Equal(t, []string{"0.0.0.0/0"}, n.DeniedCIDRs)
		} else {
			require.Equal(t, []string{"1.2.3.4/32"}, n.DeniedCIDRs)
		}
	}
}

func TestNetworkProjectionPortScopedEntries(t *testing.T) {
	n := mapNetwork(&NetworkFields{
		AllowOut: []string{
			"8.8.8.8",
			"api.example.com",
			"203.0.113.10:993:tcp",
			"203.0.113.10/32:993:tcp", // same address in /32 form
			"API.Example.com.:8443:HTTPS",
			"*.example.com:8080:http",
			"10.0.0.56/32:3000:tcp",
			"8.8.4.4:ICMP",
			"183.60.83.19:53:udp",
			"2001:db8::1",   // IPv6 literal: still dropped
			"2001:db8::/32", // IPv6 CIDR: still dropped
		},
		DenyInternet: true,
	})
	require.Equal(t, []string{"8.8.8.8/32"}, n.AllowedCIDRs)
	require.Equal(t, []string{"api.example.com"}, n.AllowedDomains)
	require.Equal(t, []string{
		"203.0.113.10:993:tcp",
		"api.example.com:8443:https",
		"*.example.com:8080:http",
		"10.0.0.56:3000:tcp",
		"8.8.4.4:icmp",
		"183.60.83.19:53:udp",
	}, n.AllowedPorts)
	require.Equal(t, []string{"0.0.0.0/0"}, n.DeniedCIDRs)

	b, err := json.Marshal(mapNetwork(&NetworkFields{AllowOut: []string{"8.8.8.8"}}))
	require.NoError(t, err)
	require.JSONEq(t, `{"allowed_cidrs":["8.8.8.8/32"],"denied_cidrs":null,"allowed_domains":null}`, string(b),
		"allowed_ports must be omitted when the request has no port-scoped entries")
}

func TestPortScopedAllowOutRejectsNonPortEntries(t *testing.T) {
	for _, raw := range []string{
		"", "8.8.8.8", "10.0.0.0/8", "api.example.com", "2001:db8::1", "2001:db8::/32",
		"1.2.3.4:993", "1.2.3.4:0:tcp", "1.2.3.4:65536:tcp", "1.2.3.4:993:sctp",
		"1.2.3.4:443:https", "imap.qq.com:993:tcp", "example.com:icmp",
		"1.2.3.4/24:993:tcp", "1.2.3.4:993:tcp:x", ":993:tcp",
		// Rejected upstream; never rewritten into a different, valid entry.
		"1.2.3.4:099:tcp", "1.2.3.4:00053:udp", "1.2.3.4:+99:tcp",
		"foo.com/32:53:udp", "/32:53:udp", "1.2.3.4/032:icmp",
	} {
		require.Empty(t, portScopedAllowOut(raw), raw)
	}
}

func TestUpdateCaptureBudgetAndSnapshot(t *testing.T) {
	p, _ := NewBufferedPublisher(10)
	var h PublisherHolder
	h.Set(p)
	n := &NetworkFields{AllowOut: []string{"1.2.3.4"}}
	h.PublishContext(context.Background(), TypeUpdated, "sb", "", LifecycleFields{Network: n})
	n.AllowOut[0] = "mutated"
	d, e := MapToProtocol(<-p.Events())
	require.NoError(t, e)
	require.Equal(t, []string{"1.2.3.4/32"}, d.NetworkEgress.AllowedCIDRs)
	for _, n := range []*NetworkFields{{AllowOut: make([]string, 257)}, {AllowOut: []string{strings.Repeat("a", 1025)}}, {AllowOut: make([]string, 32)}} {
		if len(n.AllowOut) == 32 {
			for i := range n.AllowOut {
				n.AllowOut[i] = strings.Repeat("a", 1024)
			}
		}
		h.Publish(TypeUpdated, "sb", "", LifecycleFields{Network: n})
		require.Empty(t, p.Events())
	}
	for _, origin := range []Origin{OriginCreateFailover, OriginPauseTeardown, OriginResumeTimeoutRefresh} {
		h.PublishContext(WithOrigin(context.Background(), origin), TypeUpdated, "sb", "", LifecycleFields{EndAtMS: 1})
		require.Empty(t, p.Events())
	}
}
