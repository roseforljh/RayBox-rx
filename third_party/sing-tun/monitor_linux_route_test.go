//go:build linux && !android

package tun

import (
	"syscall"
	"testing"
	"unsafe"

	"github.com/sagernet/netlink"
	"github.com/sagernet/netlink/nl"
	"golang.org/x/sys/unix"
)

func buildRouteMessage(msgType uint16, rtType uint8, dstLen uint8, table uint8, attrs ...nl.NetlinkRequestData) []byte {
	rt := nl.NewRtMsg()
	rt.Family = unix.AF_INET
	rt.Dst_len = dstLen
	rt.Table = table
	rt.Type = rtType
	body := rt.Serialize()
	for _, attr := range attrs {
		body = append(body, attr.Serialize()...)
	}
	hdr := syscall.NlMsghdr{
		Len:  uint32(unix.SizeofNlMsghdr + len(body)),
		Type: msgType,
	}
	raw := make([]byte, hdr.Len)
	copy(raw, (*[unix.SizeofNlMsghdr]byte)(unsafe.Pointer(&hdr))[:])
	copy(raw[unix.SizeofNlMsghdr:], body)
	return raw
}

func TestIsNetworkUpdateFiltersGatewayRoutes(t *testing.T) {
	oif := nl.NewRtAttr(unix.RTA_OIF, nl.Uint32Attr(5))
	gw := nl.NewRtAttr(unix.RTA_GATEWAY, []byte{192, 0, 2, 1})

	// 大路由表中带下一跳的非默认路由变化不应唤醒监控器。
	gatewayRoute := buildRouteMessage(unix.RTM_NEWROUTE, unix.RTN_UNICAST, 24, unix.RT_TABLE_MAIN, oif, gw)
	if isNetworkUpdate(gatewayRoute) {
		t.Fatal("non-default gateway route should not trigger network update")
	}

	// 默认路由变化必须触发。
	defaultRoute := buildRouteMessage(unix.RTM_NEWROUTE, unix.RTN_UNICAST, 0, unix.RT_TABLE_MAIN, oif, gw)
	if !isNetworkUpdate(defaultRoute) {
		t.Fatal("default route should trigger network update")
	}

	// 直连接口路由（有 RTA_OIF 无网关）必须触发。
	interfaceRoute := buildRouteMessage(unix.RTM_NEWROUTE, unix.RTN_UNICAST, 24, unix.RT_TABLE_MAIN, oif)
	if !isNetworkUpdate(interfaceRoute) {
		t.Fatal("direct interface route should trigger network update")
	}
}

func TestDefaultRouteLinkIndexSkipsBlackholeAndDeadMultipath(t *testing.T) {
	// blackhole 默认路由必须跳过。
	blackhole := buildRouteMessage(unix.RTM_NEWROUTE, unix.RTN_BLACKHOLE, 0, unix.RT_TABLE_MAIN)[unix.SizeofNlMsghdr:]
	if idx := defaultRouteLinkIndex(blackhole); idx != 0 {
		t.Fatalf("blackhole route returned linkIndex=%d, want 0", idx)
	}

	// 多路径默认路由：首个 nexthop 标记 RTNH_F_DEAD，必须选取第二个存活 nexthop。
	deadNH := nl.RtNexthop{RtNexthop: unix.RtNexthop{Len: unix.SizeofRtNexthop, Flags: unix.RTNH_F_DEAD, Ifindex: 3}}
	liveNH := nl.RtNexthop{RtNexthop: unix.RtNexthop{Len: unix.SizeofRtNexthop, Flags: 0, Ifindex: 9}}
	mp := nl.NewRtAttr(unix.RTA_MULTIPATH, append(deadNH.Serialize(), liveNH.Serialize()...))
	multipath := buildRouteMessage(unix.RTM_NEWROUTE, unix.RTN_UNICAST, 0, unix.RT_TABLE_MAIN, mp)[unix.SizeofNlMsghdr:]
	if idx := defaultRouteLinkIndex(multipath); idx != 9 {
		t.Fatalf("multipath route returned linkIndex=%d, want 9", idx)
	}

	// 非主表默认路由必须跳过。
	nonMain := buildRouteMessage(unix.RTM_NEWROUTE, unix.RTN_UNICAST, 0, 200, nl.NewRtAttr(unix.RTA_OIF, nl.Uint32Attr(7)))[unix.SizeofNlMsghdr:]
	if idx := defaultRouteLinkIndex(nonMain); idx != 0 {
		t.Fatalf("non-main table route returned linkIndex=%d, want 0", idx)
	}
}

func TestFindDefaultRouteLinkIndexMatchesNetlink(t *testing.T) {
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_ALL, &netlink.Route{Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_TABLE)
	if err != nil {
		t.Fatal(err)
	}
	var want int
	for _, route := range routes {
		if route.Dst != nil || route.Type != unix.RTN_UNICAST {
			continue
		}
		if len(route.MultiPath) == 0 {
			want = route.LinkIndex
		} else {
			for _, nh := range route.MultiPath {
				if nh.Flags&unix.RTNH_F_DEAD == 0 && nh.LinkIndex > 0 {
					want = nh.LinkIndex
					break
				}
			}
		}
		if want != 0 {
			break
		}
	}
	got, err := findDefaultRouteLinkIndex()
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("findDefaultRouteLinkIndex() = %d, want %d", got, want)
	}
}
