package netupgrade

import (
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/moby/sys/mountinfo"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

const (
	padPrefix    = "_cube_pad"
	padGroup     = 0x43554245
	IfindexFloor = 64
)

func runMigrateTapInit(dir string, prefix netip.Prefix, floor int) error {
	current, err := os.Open("/proc/thread-self/ns/net")
	if err != nil {
		return err
	}
	defer current.Close()
	ino, err := inode(current)
	if err != nil {
		return err
	}
	hostNet, err := checkedHostNetNS(ino)
	if err != nil {
		return err
	}
	if err := enterHostMounts(); err != nil {
		return fmt.Errorf("enter host mount namespace: %w", err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := lockAnchors(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := makePrivate(dir); err != nil {
		return err
	}
	anchor := anchorPrefix + strconv.FormatUint(ino, 10)
	if err := pin(filepath.Join(dir, anchor)); err != nil {
		return fmt.Errorf("pin current Pod namespace: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == anchor || !strings.HasPrefix(entry.Name(), anchorPrefix) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if err := drain(path, current, hostNet, prefix); err != nil {
			return fmt.Errorf("drain %s: %w", path, err)
		}
	}
	return padIfindexes(floor)
}

func makePrivate(dir string) error {
	mounted, err := mountinfo.Mounted(dir)
	if err != nil {
		return err
	}
	if !mounted {
		if err := unix.Mount(dir, dir, "", unix.MS_BIND, ""); err != nil {
			return err
		}
	}
	return unix.Mount("", dir, "", unix.MS_PRIVATE, "")
}

func pin(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	mounted, err := isNamespace(file)
	if err != nil || mounted {
		return err
	}
	return unix.Mount("/proc/thread-self/ns/net", path, "", unix.MS_BIND, "")
}

func drain(path string, current *os.File, hostIno uint64, prefix netip.Prefix) error {
	return detachAnchor(path, hostIno, func(source *os.File) error { return migrate(source, current, prefix) })
}

func migrate(source, target *os.File, prefix netip.Prefix) error {
	if err := unix.Setns(int(source.Fd()), unix.CLONE_NEWNET); err != nil {
		return err
	}
	err := moveLinks(int(target.Fd()), prefix)
	if restoreErr := unix.Setns(int(target.Fd()), unix.CLONE_NEWNET); restoreErr != nil {
		return fmt.Errorf("restore destination namespace: %w", restoreErr)
	}
	return err
}

func moveLinks(target int, prefix netip.Prefix) error {
	started := time.Now()
	links, err := netlink.LinkList()
	if err != nil {
		return err
	}
	moved := 0
	for _, link := range links {
		if !managedLink(link, prefix) {
			continue
		}
		if err := moveLink(link, target); err != nil {
			return fmt.Errorf("after moving %d links: %w", moved, err)
		}
		moved++
	}
	log.Printf("moved %d managed links in %s", moved, time.Since(started))
	return nil
}

func moveLink(link netlink.Link, target int) error {
	attrs := link.Attrs()
	req := nl.NewNetlinkRequest(unix.RTM_SETLINK, unix.NLM_F_ACK)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(attrs.Index)
	req.AddData(msg)
	req.AddData(nl.NewRtAttr(unix.IFLA_NET_NS_FD, nl.Uint32Attr(uint32(target))))
	req.AddData(nl.NewRtAttr(unix.IFLA_NEW_IFINDEX, nl.Uint32Attr(uint32(attrs.Index))))
	if _, err := req.Execute(unix.NETLINK_ROUTE, 0); err != nil {
		return fmt.Errorf("move %s with ifindex %d: %w", attrs.Name, attrs.Index, err)
	}
	return nil
}

func managedLink(link netlink.Link, prefix netip.Prefix) bool {
	name := link.Attrs().Name
	switch device := link.(type) {
	case *netlink.Dummy:
		return name == "cube-dev" || name == "cube-router"
	case *netlink.Tuntap:
		ip, err := netip.ParseAddr(strings.TrimPrefix(name, "z"))
		return device.Mode == netlink.TUNTAP_MODE_TAP && err == nil && prefix.Contains(ip)
	default:
		return false
	}
}

func padIfindexes(floor int) (err error) {
	links, err := netlink.LinkList()
	if err != nil {
		return err
	}
	names := make(map[string]bool, len(links))
	var havePads bool
	for _, link := range links {
		attrs := link.Attrs()
		names[attrs.Name] = true
		if attrs.Group != padGroup {
			continue
		}
		if _, ok := link.(*netlink.Dummy); !ok || !strings.HasPrefix(attrs.Name, padPrefix) {
			return fmt.Errorf("ifindex padding group contains unexpected link %s", attrs.Name)
		}
		havePads = true
	}
	defer func() {
		if havePads {
			req := nl.NewNetlinkRequest(unix.RTM_DELLINK, unix.NLM_F_ACK)
			req.AddData(nl.NewIfInfomsg(unix.AF_UNSPEC))
			req.AddData(nl.NewRtAttr(unix.IFLA_GROUP, nl.Uint32Attr(padGroup)))
			if _, cleanupErr := req.Execute(unix.NETLINK_ROUTE, 0); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("delete ifindex padding group: %w", cleanupErr))
			}
		}
	}()
	for seq := 0; ; seq++ {
		name := padPrefix + strconv.FormatInt(int64(seq), 36)
		if names[name] {
			continue
		}
		pad := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name, Group: padGroup}}
		if err := netlink.LinkAdd(pad); err != nil {
			return err
		}
		havePads = true
		if pad.Index == 0 {
			return fmt.Errorf("failed to resolve ifindex for %s", name)
		}
		if pad.Index >= floor {
			return nil
		}
	}
}
