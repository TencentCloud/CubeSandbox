// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"net"
	"strconv"
	"strings"
)

// NetworkFields holds only the requested L3/DNS projection, never L7 rules.
type NetworkFields struct {
	AllowOut, DenyOut []string
	DenyInternet      bool
}

func validateNetwork(n *NetworkFields) error {
	if n == nil {
		return nil
	}
	if len(n.AllowOut)+len(n.DenyOut) > 256 {
		return ErrCaptureTooLarge
	}
	total := 0
	for _, list := range [][]string{n.AllowOut, n.DenyOut} {
		for _, v := range list {
			if len(v) > 1024 {
				return ErrCaptureTooLarge
			}
			total += len(v)
			if total > 16*1024 {
				return ErrCaptureTooLarge
			}
		}
	}
	return nil
}
func cloneNetwork(n *NetworkFields) *NetworkFields {
	if n == nil {
		return nil
	}
	out := &NetworkFields{DenyInternet: n.DenyInternet}
	clone := func(in []string) []string {
		if in == nil {
			return nil
		}
		a := make([]string, len(in))
		for i, v := range in {
			a[i] = strings.Clone(v)
		}
		return a
	}
	out.AllowOut = clone(n.AllowOut)
	out.DenyOut = clone(n.DenyOut)
	return out
}
func networkCIDR(raw string) string {
	s := strings.TrimSpace(raw)
	if ip, n, err := net.ParseCIDR(s); err == nil && ip.To4() != nil {
		return n.String()
	}
	if ip := net.ParseIP(s); ip != nil && ip.To4() != nil {
		return ip.To4().String() + "/32"
	}
	return ""
}

// portScopedAllowOut normalizes a port-scoped AllowOut entry:
//   - IP hosts: "<ip>[/32]:<port>:tcp|udp", "<ip>[/32]:icmp"
//   - Domain hosts: "<domain>:<port>:http|https"
//
// to "<host>:<port>:<proto>" / "<host>:icmp" with a canonical IPv4 address or
// a lowercased domain without a trailing dot. It returns "" for anything else,
// including IPv6 literals and CIDRs, which also contain ':'.
func portScopedAllowOut(raw string) string {
	s := strings.TrimSpace(raw)
	if addr, _, _ := strings.Cut(s, "/"); !strings.Contains(s, ":") ||
		(strings.Contains(addr, ":") && net.ParseIP(addr) != nil) {
		return ""
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return ""
	}
	host := parts[0]
	if addr, prefix, ok := strings.Cut(host, "/"); ok {
		// "/32" is only a spelling of a single IPv4 address.
		if ip := net.ParseIP(addr); prefix != "32" || ip == nil || ip.To4() == nil {
			return ""
		}
		host = addr
	}
	isIP := false
	if ip := net.ParseIP(host); ip != nil {
		v4 := ip.To4()
		if v4 == nil {
			return ""
		}
		host = v4.String()
		isIP = true
	} else {
		host = strings.ToLower(strings.TrimSuffix(host, "."))
		if host == "" || strings.Contains(host, "/") {
			return ""
		}
	}

	var tail string
	switch len(parts) {
	case 2:
		if !isIP || !strings.EqualFold(parts[1], "icmp") {
			return ""
		}
		tail = "icmp"
	case 3:
		proto := strings.ToLower(parts[2])
		// Only the canonical spelling: no leading zero, so "099" is not
		// reported as a different entry ("99") than the one requested.
		port, err := strconv.ParseUint(parts[1], 10, 16)
		if err != nil || parts[1][0] == '0' {
			return ""
		}
		if isIP {
			if proto != "tcp" && proto != "udp" {
				return ""
			}
		} else {
			if proto != "http" && proto != "https" {
				return ""
			}
		}
		tail = strconv.FormatUint(port, 10) + ":" + proto
	}
	return host + ":" + tail
}

func mapNetwork(n *NetworkFields) *NetworkEgressData {
	if n == nil {
		return nil
	}
	// Empty repeated proto fields arrive as nil. Match the producer's nil
	// arrays, including categories with no entries after splitting AllowOut.
	out := &NetworkEgressData{}
	seenPorts := map[string]struct{}{}
	for _, raw := range n.AllowOut {
		if cidr := networkCIDR(raw); cidr != "" {
			out.AllowedCIDRs = append(out.AllowedCIDRs, cidr)
		} else if entry := portScopedAllowOut(raw); entry != "" {
			// "<ip>:<port>:tcp" and "<ip>/32:<port>:tcp" normalize to one entry.
			if _, dup := seenPorts[entry]; !dup {
				seenPorts[entry] = struct{}{}
				out.AllowedPorts = append(out.AllowedPorts, entry)
			}
		} else {
			s := strings.TrimSpace(raw)
			// Node success has already validated domain syntax. Do not reinterpret
			// unsupported IP/CIDR inputs as domains.
			if s != "" && !strings.ContainsAny(s, "/:") && net.ParseIP(s) == nil {
				out.AllowedDomains = append(out.AllowedDomains, strings.ToLower(strings.TrimSuffix(s, ".")))
			}
		}
	}
	if n.DenyInternet {
		out.DeniedCIDRs = []string{"0.0.0.0/0"}
	} else {
		for _, v := range n.DenyOut {
			if c := networkCIDR(v); c != "" {
				out.DeniedCIDRs = append(out.DeniedCIDRs, c)
			}
		}
	}
	return out
}
