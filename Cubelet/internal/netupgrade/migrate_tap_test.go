package netupgrade

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestManagedLink(t *testing.T) {
	prefix := netip.MustParsePrefix("192.168.0.0/18")
	for _, test := range []struct {
		link netlink.Link
		want bool
	}{
		{&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "cube-dev"}}, true},
		{&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "cube-router"}}, true},
		{&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "192.168.0.2"}}, false},
		{&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "eth0"}}, false},
		{&netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: "192.168.0.2"}, Mode: netlink.TUNTAP_MODE_TAP}, true},
		{&netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: "z192.168.0.2"}, Mode: netlink.TUNTAP_MODE_TAP}, true},
		{&netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: "192.168.64.1"}, Mode: netlink.TUNTAP_MODE_TAP}, false},
		{&netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: "192.168.0.2"}, Mode: netlink.TUNTAP_MODE_TUN}, false},
	} {
		if got := managedLink(test.link, prefix); got != test.want {
			t.Errorf("managedLink(%s %s) = %v, want %v", test.link.Type(), test.link.Attrs().Name, got, test.want)
		}
	}
}

func TestPadIfindexes(t *testing.T) {
	runtime.LockOSThread()
	original := openCurrentNS(t)
	defer original.Close()
	if err := unix.Unshare(unix.CLONE_NEWNET); errors.Is(err, unix.EPERM) {
		t.Skipf("requires CAP_SYS_ADMIN: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	defer enterNetNS(t, original)

	unrelated := addDummy(t, padPrefix+"0", 0)
	must(t, netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: padPrefix + "1", Group: padGroup}}))
	start := time.Now()
	must(t, padIfindexes(64))
	t.Logf("padding took %v", time.Since(start))
	assertLink(t, unrelated.Attrs().Name, unrelated.Attrs().Index, false)
	links, err := netlink.LinkList()
	must(t, err)
	for _, link := range links {
		if link.Attrs().Group == padGroup {
			t.Fatalf("padding left link %s behind", link.Attrs().Name)
		}
	}
	if index := addDummy(t, "next", 0).Attrs().Index; index <= 64 {
		t.Fatalf("next ifindex = %d, want above 64", index)
	}
	foreign := addDummy(t, "foreign", 0)
	must(t, netlink.LinkSetGroup(foreign, padGroup))
	if err := padIfindexes(64); err == nil {
		t.Fatal("padding accepted an unrelated link in its deletion group")
	}
	assertLink(t, foreign.Attrs().Name, foreign.Attrs().Index, false)
}

func TestMigrationAcrossInterruptedPodReplacement(t *testing.T) {
	runtime.LockOSThread()
	original := openCurrentNS(t)
	defer original.Close()
	if err := unix.Unshare(unix.CLONE_NEWNET | unix.CLONE_NEWNS); errors.Is(err, unix.EPERM) {
		t.Skipf("requires CAP_SYS_ADMIN: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	defer enterNetNS(t, original)
	must(t, unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""))
	dir := t.TempDir()
	must(t, makePrivate(dir))
	defer unix.Unmount(dir, unix.MNT_DETACH)
	firstPath, secondPath, thirdPath := filepath.Join(dir, "first"), filepath.Join(dir, "second"), filepath.Join(dir, "third")
	must(t, pin(firstPath))
	must(t, padIfindexes(64))
	dev := addDummy(t, "cube-dev", 0)
	if dev.Attrs().Index <= 64 {
		t.Fatalf("cube-dev ifindex = %d, want above 64", dev.Attrs().Index)
	}
	const tapName = "z192.168.0.2"
	tapFD, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	must(t, err)
	defer unix.Close(tapFD)
	request, err := unix.NewIfreq(tapName)
	must(t, err)
	request.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI)
	must(t, unix.IoctlIfreq(tapFD, unix.TUNSETIFF, request))
	tap, err := netlink.LinkByName(tapName)
	must(t, err)
	must(t, netlink.LinkSetUp(tap))
	first := openCurrentNS(t)
	defer first.Close()
	must(t, unix.Unshare(unix.CLONE_NEWNET))
	must(t, pin(secondPath))
	second := openCurrentNS(t)
	defer second.Close()
	collision := addDummy(t, "cni", tap.Attrs().Index)
	enterNetNS(t, first)
	prefix := netip.MustParsePrefix("192.168.0.0/18")
	if err := moveLinks(int(second.Fd()), prefix); !errors.Is(err, unix.EBUSY) && !errors.Is(err, unix.EEXIST) {
		t.Fatalf("moving onto occupied ifindex: %v", err)
	}
	assertLink(t, tapName, tap.Attrs().Index, true)
	enterNetNS(t, second)
	assertLink(t, "cube-dev", dev.Attrs().Index, false)
	assertLink(t, "cni", collision.Attrs().Index, false)
	must(t, unix.Unshare(unix.CLONE_NEWNET))
	must(t, pin(thirdPath))
	third := openCurrentNS(t)
	defer third.Close()
	hostIno, err := inode(original)
	must(t, err)
	must(t, drain(firstPath, third, hostIno, prefix))
	must(t, drain(secondPath, third, hostIno, prefix))
	assertLink(t, "cube-dev", dev.Attrs().Index, false)
	newTap := assertLink(t, tapName, tap.Attrs().Index, false)
	if _, err := netlink.LinkByName("cni"); err == nil {
		t.Fatal("unmanaged CNI link was moved")
	}
	for _, path := range []string{firstPath, secondPath} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("drained anchor %s still present: %v", path, err)
		}
	}
	must(t, netlink.LinkSetUp(newTap))
	before, err := netlink.LinkByName(tapName)
	must(t, err)
	frame := make([]byte, 60)
	copy(frame, newTap.Attrs().HardwareAddr)
	copy(frame[6:], []byte{2, 0, 0, 0, 0, 1})
	copy(frame[12:], []byte{0x88, 0xb5})
	if size, err := unix.Write(tapFD, frame); err != nil || size != len(frame) {
		t.Fatalf("write through original TAP FD: size=%d err=%v", size, err)
	}
	after, err := netlink.LinkByName(tapName)
	must(t, err)
	if after.Attrs().Statistics.RxPackets != before.Attrs().Statistics.RxPackets+1 {
		t.Fatal("migrated TAP did not receive the frame from the original FD")
	}
	packetFD, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0)
	must(t, err)
	defer unix.Close(packetFD)
	must(t, unix.Sendto(packetFD, frame, 0, &unix.SockaddrLinklayer{Ifindex: newTap.Attrs().Index}))
	received := make([]byte, 1514)
	deadline := time.Now().Add(time.Second)
	matched := false
	for time.Now().Before(deadline) {
		ready, err := unix.Poll([]unix.PollFd{{Fd: int32(tapFD), Events: unix.POLLIN}}, int(time.Until(deadline).Milliseconds()))
		must(t, err)
		if ready == 0 {
			break
		}
		size, err := unix.Read(tapFD, received)
		must(t, err)
		if bytes.Equal(received[:size], frame) {
			matched = true
			break
		}
	}
	if !matched {
		t.Fatal("migrated TAP did not deliver the frame to the original FD")
	}
	must(t, unix.Unmount(thirdPath, unix.MNT_DETACH))
}

func BenchmarkMoveLinks(b *testing.B) {
	for _, tapCount := range []int{64, 500} {
		b.Run(fmt.Sprintf("%dTAPs", tapCount), func(b *testing.B) {
			benchmarkMoveLinks(b, tapCount)
		})
	}
}

func benchmarkMoveLinks(b *testing.B, tapCount int) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	original := openCurrentNS(b)
	defer original.Close()
	if err := unix.Unshare(unix.CLONE_NEWNET); errors.Is(err, unix.EPERM) {
		b.Skipf("requires CAP_SYS_ADMIN: %v", err)
	} else if err != nil {
		b.Fatal(err)
	}
	defer enterNetNS(b, original)
	source := openCurrentNS(b)
	defer source.Close()
	prefix := netip.MustParsePrefix("192.168.0.0/18")
	for ip, remaining := prefix.Addr().Next(), tapCount; remaining > 0; ip, remaining = ip.Next(), remaining-1 {
		tap := &netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: ip.String()}, Mode: netlink.TUNTAP_MODE_TAP}
		must(b, netlink.LinkAdd(tap))
		must(b, netlink.LinkSetUp(tap))
	}
	must(b, unix.Unshare(unix.CLONE_NEWNET))
	target := openCurrentNS(b)
	defer target.Close()
	enterNetNS(b, source)
	b.ResetTimer()
	for run := 0; run < b.N; run++ {
		must(b, moveLinks(int(target.Fd()), prefix))
		b.StopTimer()
		enterNetNS(b, target)
		source, target = target, source
		b.StartTimer()
	}
	b.StopTimer()
	links, err := netlink.LinkList()
	must(b, err)
	moved := 0
	for _, link := range links {
		if managedLink(link, prefix) {
			moved++
		}
	}
	if moved != tapCount {
		b.Fatalf("moved %d TAPs, want %d", moved, tapCount)
	}
}

func openCurrentNS(t testing.TB) *os.File {
	t.Helper()
	file, err := os.Open("/proc/thread-self/ns/net")
	must(t, err)
	return file
}

func enterNetNS(t testing.TB, ns *os.File) {
	t.Helper()
	must(t, unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET))
}

func addDummy(t *testing.T, name string, index int) netlink.Link {
	t.Helper()
	must(t, netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Index: index}}))
	link, err := netlink.LinkByName(name)
	must(t, err)
	return link
}

func assertLink(t *testing.T, name string, index int, up bool) netlink.Link {
	t.Helper()
	link, err := netlink.LinkByName(name)
	must(t, err)
	if attrs := link.Attrs(); attrs.Index != index || (attrs.Flags&net.FlagUp != 0) != up {
		t.Fatalf("%s: ifindex=%d flags=%s, want ifindex=%d up=%v", name, attrs.Index, attrs.Flags, index, up)
	}
	return link
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
