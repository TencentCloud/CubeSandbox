// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cubesandbox

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParsePortScopedTargetAcceptsValidEntries(t *testing.T) {
	cases := map[string]string{
		"203.0.113.10:993:tcp":        "203.0.113.10",
		"1.2.3.4:65535:tcp":           "1.2.3.4",
		"8.8.8.8:53:UDP":              "8.8.8.8",
		"8.8.8.8:icmp":                "8.8.8.8",
		"api.example.com:8080:http":   "api.example.com",
		"API.Example.com.:8443:HTTPS": "API.Example.com.",
		"*.example.com:9443:https":    "*.example.com",
		"10.0.0.56/32:3000:tcp":       "10.0.0.56",
		"10.0.0.56/32:icmp":           "10.0.0.56",
	}
	for target, want := range cases {
		if !isPortScopedTarget(target) {
			t.Errorf("%s: not recognised as port-scoped", target)
			continue
		}
		got, err := parsePortScopedTarget(target)
		if err != nil || got != want {
			t.Errorf("%s: host=%q err=%v, want %q", target, got, err, want)
		}
	}
}

func TestValidateRejectsInvalidAllowOutEntries(t *testing.T) {
	for _, target := range []string{
		"12345",
		"1.2.3:443:https",
		"*.1.2.3.4",
		"example.org..",
		"example.org..:80:http",
		"*",
		"1.2.3.4:993",
		"1.2.3.4:tcp",
		"1.2.3.4:0:tcp",
		"1.2.3.4:65536:tcp",
		"1.2.3.4:099:tcp",
		"1.2.3.4:+99:tcp",
		"1.2.3.4: 99:tcp",
		"1.2.3.4:0:icmp",
		"1.2.3.4:993:icmp",
		"1.2.3.4:icmp:8",
		"1.2.3.4:993:sctp",
		"1.2.3.4:443:https",
		"1.2.3.4:993:tcp:x",
		"10.0.0.0/24:993:tcp",
		"1.2.3.4/31:993:tcp",
		"/32:993:tcp",
		"10.0.0.56/32/24:3000:tcp",
		"10.0.0.56/32/:3000:tcp",
		"foo.com/32:53:udp",
		"1.2.3.4/032:icmp",
		":993:tcp",
		"999.1.1.1:53:udp",
		"a b.com:8443:https",
		"api.*.example.com:8443:https",
		"imap.qq.com:993:tcp",
		"dns.example.com:53:udp",
		"example.com:icmp",
	} {
		err := validateAllowOutDomainsRequireDenyAll([]string{target}, nil, true)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: err=%v, want a 400 APIError", target, err)
		}
	}
}

func TestZeroIPv4Target(t *testing.T) {
	for _, target := range []string{"0.0.0.0", " 0.0.0.0/32 ", "0.0.0.0:443:tcp", "0.0.0.0/32:53:udp", "0.0.0.0:icmp"} {
		_, err := buildNetworkPayload(NetworkOptions{AllowOut: []string{target}}, true)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
			t.Errorf("allow_out %q: got %v, want a 400 APIError", target, err)
		}
		if _, err := buildTemplatePayload(BuildTemplateOptions{Image: "example", AllowOut: []string{target}}); err == nil {
			t.Errorf("template accepted %q", target)
		}
	}
	for _, match := range []Match{
		{Host: "0.0.0.0"}, {Host: "0.0.0.0/32"}, {Host: "0.0.0.0:80"},
		{Host: "[0.0.0.0]:80"}, {SNI: "0.0.0.0"}, {SNI: "0.0.0.0."},
	} {
		_, err := buildNetworkPayload(NetworkOptions{Rules: []Rule{{Match: match}}}, true)
		if err == nil || !strings.Contains(err.Error(), "0.0.0.0") {
			t.Errorf("match %+v: expected zero address error, got %v", match, err)
		}
	}
	_, err := buildNetworkPayload(NetworkOptions{
		AllowOut: []string{"0.0.0.0/0", "0.0.0.0/31", "198.51.100.0/24"},
		DenyOut:  []string{"0.0.0.0", "0.0.0.0/32", "203.0.113.0/24"},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
}

func TestMatchCIDR(t *testing.T) {
	for _, match := range []Match{
		{Host: "0.0.0.0/0"},
		{SNI: "0.0.0.0/0"},
		{Host: "198.51.100.0/24"},
		{SNI: "198.51.100.0/31"},
		{Host: "198.51.100.0/24:443", Scheme: "https"},
	} {
		_, err := buildNetworkPayload(NetworkOptions{Rules: []Rule{{Match: match}}}, true)
		if err == nil {
			t.Errorf("accepted subnet: %+v", match)
		}
	}
}

func TestMatchHostAndSNIScheme(t *testing.T) {
	for _, match := range []Match{
		{Host: "198.51.100.1/32"},
		{Host: "198.51.100.1"},
		{Host: "198.51.100.1", Scheme: "HTTPS"},
		{Host: "198.51.100.1:8443", Scheme: "https", Port: 8443},
		{Host: "198.51.100.1/32:443", Scheme: "https"},
		{SNI: "198.51.100.1"},
		{SNI: "198.51.100.1/32", Scheme: "https"},
		{SNI: "2001:db8::1"},
		{SNI: "   "},
		{SNI: "*.1.2.3.4"},
		{Host: "1.2.3", Scheme: "http"},
		{Host: "example.org..:443", Scheme: "https"},
		{SNI: "example.com", Scheme: " HTTP "},
		{SNI: "*", Scheme: "http"},
	} {
		if _, err := buildNetworkPayload(NetworkOptions{Rules: []Rule{{Match: match}}}, true); err == nil {
			t.Errorf("accepted invalid match %+v", match)
		}
	}
	for _, match := range []Match{
		{},
		{Scheme: "https"},
		{Host: "198.51.100.1", Scheme: "http"},
		{Host: "198.51.100.1/32", Scheme: "HTTP"},
		{Host: "198.51.100.1/32:80", Scheme: "http"},
		{Host: "*"},
		{SNI: "example.com"},
		{SNI: "*.example.com"},
		{SNI: "*.123.Example."},
		{SNI: "*"},
	} {
		if err := match.validate(); err != nil {
			t.Errorf("%+v: %v", match, err)
		}
	}
}

func TestIPv6IsNotPortScoped(t *testing.T) {
	for _, target := range []string{"2001:db8::1", "2001:db8::/32"} {
		if isPortScopedTarget(target) {
			t.Errorf("%s: recognised as port-scoped", target)
		}
	}
}

func TestPortScopedDomainRequiresDenyAll(t *testing.T) {
	for _, target := range []string{"api.example.com:8443:https", "web.example.com:8080:http"} {
		err := validateAllowOutDomainsRequireDenyAll([]string{"203.0.113.10:993:tcp", target}, nil, false)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Message != allowOutDomainRequiresDenyAll {
			t.Fatalf("%s: err=%v, want the deny-all guard", target, err)
		}
	}
	for _, tc := range []struct {
		allowOut, denyOut []string
		denyAll           bool
	}{
		{[]string{"api.example.com:8443:https"}, []string{"0.0.0.0/0"}, false},
		{[]string{"web.example.com:8080:http"}, nil, true},
		{[]string{"203.0.113.10:993:tcp", "8.8.8.8:icmp"}, nil, false},
	} {
		if err := validateAllowOutDomainsRequireDenyAll(tc.allowOut, tc.denyOut, tc.denyAll); err != nil {
			t.Errorf("%v / %v / denyAll=%v: %v", tc.allowOut, tc.denyOut, tc.denyAll, err)
		}
	}
}

func TestMatchHostPort(t *testing.T) {
	for _, match := range []Match{
		{Host: "example.com:80", Scheme: " HTTP "},
		{Host: "*.example.com:443", Scheme: "https"},
		{Host: "198.51.100.1:8080", Scheme: " Http ", Port: 8080},
	} {
		if err := match.validate(); err != nil {
			t.Errorf("%+v: %v", match, err)
		}
	}
	for _, match := range []Match{
		{Host: "example.com:80"},
		{Host: "example.com:80", Scheme: "https"},
		{Host: "example.com:443", Scheme: "https", Port: 8443},
		{Host: "example.com:080", Scheme: "http"},
		{Host: "example.com:http", Scheme: "http"},
		{Host: "example.com:", Scheme: "http"},
		{Host: "[::1]:443", Scheme: "https"},
		{Host: ":80", Scheme: "http"},
	} {
		if err := match.validate(); err == nil {
			t.Errorf("accepted invalid host port: %+v", match)
		}
	}
}

func TestOnlyAllowOutDomainsRequireDenyAllWithRules(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-test"})
	opts := NetworkOptions{Rules: []Rule{
		{Name: "allow-host", Match: Match{Host: "example.com"}, Action: Action{Allow: true}},
		{Name: "deny-sni", Match: Match{SNI: "blocked.example.com"}, Action: Action{Allow: false}},
	}}
	payload, err := client.createPayload(CreateOptions{Network: opts})
	if err != nil || payload["allow_internet_access"] != nil || payload["network"].(map[string]any)["denyOut"] != nil {
		t.Fatalf("rules-only create: %v, %v", payload, err)
	}
	sb := &Sandbox{client: client}
	update := UpdateNetworkOptions{NetworkOptions: opts}
	if err := sb.UpdateNetwork(context.Background(), update); err != nil {
		t.Fatal(err)
	}
	on := true
	update.AllowInternetAccess = &on
	if err := sb.UpdateNetwork(context.Background(), update); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"api.example.com", "api.example.com:8443:https"} {
		mixed := opts
		mixed.AllowOut = []string{target}
		_, err := client.createPayload(CreateOptions{Network: mixed})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
			t.Errorf("create with %s and rules: expected deny-all error, got %v", target, err)
		}
		err = sb.UpdateNetwork(context.Background(), UpdateNetworkOptions{NetworkOptions: mixed})
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
			t.Errorf("replace with %s and rules: expected deny-all error, got %v", target, err)
		}
	}
	update.DenyOut = []string{"0.0.0.0/0"}
	if err := sb.UpdateNetwork(context.Background(), update); err != nil {
		t.Fatal(err)
	}
	off := false
	update.DenyOut, update.AllowInternetAccess = nil, &off
	if err := sb.UpdateNetwork(context.Background(), update); err != nil {
		t.Fatal(err)
	}
}

func TestDenyOutRejectsPortScopedEntries(t *testing.T) {
	err := validateAllowOutDomainsRequireDenyAll(nil, []string{"1.2.3.4:22:tcp"}, false)
	if err == nil || !strings.Contains(err.Error(), "deny_out does not support port-scoped targets") {
		t.Fatalf("err=%v, want deny_out rejection", err)
	}
}

func TestCreateRejectsMalformedPortScopedAllowOutBeforeSending(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	disableInternet := false
	client := NewClient(Config{APIURL: server.URL, TemplateID: "tpl-env"})
	_, err := client.Create(context.Background(), CreateOptions{
		AllowInternetAccess: &disableInternet,
		Network:             NetworkOptions{AllowOut: []string{"10.0.0.0/24:993:tcp"}},
	})
	if err == nil || !strings.Contains(err.Error(), "not a CIDR") {
		t.Fatalf("err=%v, want port-scoped syntax error", err)
	}
	if called {
		t.Fatal("request should not be sent when validation fails")
	}
}
