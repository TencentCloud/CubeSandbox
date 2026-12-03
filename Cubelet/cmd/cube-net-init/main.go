package main

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

const (
	padPrefix    = "_cube_pad"
	padGroup     = 0x43554245
	ifindexFloor = 64
)

func main() {
	if err := padIfindexes(); err != nil {
		log.Fatalf("advance Pod ifindex watermark: %v", err)
	}
}

func padIfindexes() (err error) {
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
		if pad.Index >= ifindexFloor {
			return nil
		}
	}
}
