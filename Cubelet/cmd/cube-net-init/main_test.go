package main

import (
	"errors"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestPadIfindexes(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	original, err := os.Open("/proc/thread-self/ns/net")
	must(t, err)
	defer original.Close()
	if err := unix.Unshare(unix.CLONE_NEWNET); errors.Is(err, unix.EPERM) {
		if os.Getenv("CUBELET_REQUIRE_NETNS_TESTS") == "1" {
			t.Fatalf("requires CAP_SYS_ADMIN: %v", err)
		}
		t.Skipf("requires CAP_SYS_ADMIN: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	defer func() { must(t, unix.Setns(int(original.Fd()), unix.CLONE_NEWNET)) }()

	unrelated := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: padPrefix + "0"}}
	must(t, netlink.LinkAdd(unrelated))
	must(t, netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: padPrefix + "1", Group: padGroup}}))
	start := time.Now()
	must(t, padIfindexes())
	t.Logf("padding took %v", time.Since(start))
	link, err := netlink.LinkByName(unrelated.Name)
	must(t, err)
	if link.Attrs().Index != unrelated.Index {
		t.Fatalf("unrelated link ifindex = %d, want %d", link.Attrs().Index, unrelated.Index)
	}
	links, err := netlink.LinkList()
	must(t, err)
	for _, link := range links {
		if link.Attrs().Group == padGroup {
			t.Fatalf("padding left link %s behind", link.Attrs().Name)
		}
	}
	next := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "next"}}
	must(t, netlink.LinkAdd(next))
	if index := next.Index; index <= 64 {
		t.Fatalf("next ifindex = %d, want above 64", index)
	}
	foreign := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "foreign", Group: padGroup}}
	must(t, netlink.LinkAdd(foreign))
	if err := padIfindexes(); err == nil {
		t.Fatal("padding accepted an unrelated link in its deletion group")
	}
	_, err = netlink.LinkByName(foreign.Name)
	must(t, err)
}

func must(test *testing.T, err error) {
	test.Helper()
	if err != nil {
		test.Fatal(err)
	}
}
