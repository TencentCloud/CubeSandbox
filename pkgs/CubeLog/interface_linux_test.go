// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package CubeLog

import (
	"net"
	"syscall"
	"testing"
)

func TestInterfaceForAddrs(t *testing.T) {
	want, err := net.InterfaceByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	index, err := linkIndex("lo")
	if err != nil || index != want.Index {
		t.Fatalf("linkIndex(lo) = %d, %v, want %d", index, err, want.Index)
	}
	got, err := interfaceForAddrs("lo")
	if err != nil || got == nil || got.Index != want.Index || got.Name != want.Name {
		t.Fatalf("interfaceForAddrs(lo) = %v, %v", got, err)
	}
	a, err := got.Addrs()
	if err != nil {
		t.Fatal(err)
	}
	b, err := want.Addrs()
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != len(b) {
		t.Fatalf("different address counts: %d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i].String() != b[i].String() {
			t.Fatalf("address %d: got %s, want %s", i, a[i], b[i])
		}
	}
}

func TestInterfaceForAddrsUsesLookupIndex(t *testing.T) {
	// Exercise a nontrivial index even in a namespace with only loopback.
	got, err := lookupInterfaceForAddrs("test0", func(string) (int, error) {
		return 37, nil
	})
	if err != nil || got == nil || got.Index != 37 || got.Name != "test0" {
		t.Fatalf("lookup returned %v, %v, want test0 at index 37", got, err)
	}
}

func TestInterfaceForAddrsIndexAboveOne(t *testing.T) {
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range ifaces {
		if want.Index <= 1 {
			continue
		}
		// Check the ioctl result directly so a fallback cannot hide a broken lookup.
		index, err := linkIndex(want.Name)
		if err != nil || index != want.Index {
			t.Fatalf("linkIndex(%q) = %d, %v, want %d", want.Name, index, err, want.Index)
		}
		got, err := interfaceForAddrs(want.Name)
		if err != nil || got == nil || got.Index != want.Index || got.Name != want.Name {
			t.Fatalf("interfaceForAddrs(%q) = %v, %v, want index %d", want.Name, got, err, want.Index)
		}
		return
	}
	t.Skip("no interface with an index greater than 1 in this network namespace")
}

func TestInterfaceForAddrsLookupDenied(t *testing.T) {
	want, err := net.InterfaceByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	called := false
	got, err := lookupInterfaceForAddrs(want.Name, func(name string) (int, error) {
		called = true
		if name != want.Name {
			t.Fatalf("lookup called with %q, want %q", name, want.Name)
		}
		return 0, syscall.EPERM
	})
	if !called {
		t.Fatal("index lookup was bypassed")
	}
	if err != nil || got == nil || got.Index != want.Index || got.Name != want.Name ||
		got.Flags != want.Flags {
		t.Fatalf("fallback after EPERM = %v, %v, want %v", got, err, want)
	}
}

func TestInterfaceForAddrsInvalidName(t *testing.T) {
	for _, name := range []string{"", "lo:1", "lo\x00bad", "0123456789abcdef"} {
		if _, err := interfaceForAddrs(name); err == nil {
			t.Errorf("unexpected match for %q", name)
		}
	}
}
