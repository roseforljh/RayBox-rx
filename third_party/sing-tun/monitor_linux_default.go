//go:build linux && !android

package tun

import (
	"errors"
	"syscall"
	"time"

	"github.com/sagernet/netlink"
	"github.com/sagernet/netlink/nl"
	E "github.com/sagernet/sing/common/exceptions"

	"golang.org/x/sys/unix"
)

func (m *defaultInterfaceMonitor) checkUpdate() error {
	linkIndex, err := findDefaultRouteLinkIndex()
	if err != nil {
		return E.Cause(err, "list routes")
	}
	if linkIndex == 0 {
		return ErrNoRoute
	}

	link, err := netlink.LinkByIndex(linkIndex)
	if err != nil {
		return E.Cause(err, "find link by index")
	}

	newInterface, err := m.interfaceFinder.ByIndex(link.Attrs().Index)
	if err != nil {
		return E.Cause(err, "find updated interface: ", link.Attrs().Name)
	}
	oldInterface := m.defaultInterface.Swap(newInterface)
	if !defaultInterfaceChanged(oldInterface, newInterface) {
		return nil
	}
	m.emit(newInterface, 0)
	return nil
}

// 流式读取内核路由转储，命中首条主表有效单播默认路由（含多路径存活下一跳）即提前结束，避免大路由表全量分配。
func findDefaultRouteLinkIndex() (int, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)

	tv := unix.NsecToTimeval((5 * time.Second).Nanoseconds())
	_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &tv)
	_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)

	if err = unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return 0, err
	}
	lsa, err := unix.Getsockname(fd)
	if err != nil {
		return 0, err
	}
	pid := lsa.(*unix.SockaddrNetlink).Pid

	req := nl.NewNetlinkRequest(unix.RTM_GETROUTE, unix.NLM_F_DUMP)
	rtmsg := nl.NewRtMsg()
	rtmsg.Family = unix.AF_UNSPEC
	req.AddData(rtmsg)
	if err = unix.Sendto(fd, req.Serialize(), 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return 0, err
	}

	recvBuf := make([]byte, max(unix.Getpagesize(), 8192))
	for {
		peekN, _, err := unix.Recvfrom(fd, recvBuf, unix.MSG_PEEK|unix.MSG_TRUNC)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return 0, err
		}
		if peekN > len(recvBuf) {
			recvBuf = make([]byte, peekN)
		}
		n, from, err := unix.Recvfrom(fd, recvBuf, 0)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return 0, err
		}
		if fromNL, ok := from.(*unix.SockaddrNetlink); !ok || fromNL.Pid != nl.PidKernel {
			continue
		}
		msgs, err := syscall.ParseNetlinkMessage(recvBuf[:n])
		if err != nil {
			return 0, err
		}
		for _, m := range msgs {
			if m.Header.Seq != req.Seq || m.Header.Pid != pid {
				continue
			}
			if m.Header.Type == unix.NLMSG_DONE {
				return 0, nil
			}
			if m.Header.Type == unix.NLMSG_ERROR {
				if len(m.Data) >= 4 {
					errno := int32(nl.NativeEndian().Uint32(m.Data[:4]))
					if errno != 0 {
						return 0, syscall.Errno(-errno)
					}
				}
				return 0, nil
			}
			if m.Header.Type == unix.RTM_NEWROUTE {
				if linkIndex := defaultRouteLinkIndex(m.Data); linkIndex != 0 {
					return linkIndex, nil
				}
			}
			if m.Header.Flags&unix.NLM_F_MULTI == 0 {
				return 0, nil
			}
		}
	}
}

func defaultRouteLinkIndex(data []byte) int {
	if len(data) < unix.SizeofRtMsg {
		return 0
	}
	msg := nl.DeserializeRtMsg(data)
	if msg.Flags&unix.RTM_F_CLONED != 0 || msg.Dst_len != 0 || msg.Type != unix.RTN_UNICAST {
		return 0
	}
	attrs, err := nl.ParseRouteAttr(data[msg.Len():])
	if err != nil {
		return 0
	}
	table := int(msg.Table)
	var (
		oif                int
		hasMultipath       bool
		multipathLinkIndex int
	)
	for _, attr := range attrs {
		switch attr.Attr.Type {
		case unix.RTA_TABLE:
			if len(attr.Value) >= 4 {
				table = int(nl.NativeEndian().Uint32(attr.Value[:4]))
			}
		case unix.RTA_OIF:
			if len(attr.Value) >= 4 {
				oif = int(nl.NativeEndian().Uint32(attr.Value[:4]))
			}
		case unix.RTA_MULTIPATH:
			hasMultipath = true
			rest := attr.Value
			for len(rest) >= unix.SizeofRtNexthop {
				nh := nl.DeserializeRtNexthop(rest)
				nhLen := int(nh.RtNexthop.Len)
				if nhLen < unix.SizeofRtNexthop || nhLen > len(rest) {
					break
				}
				if multipathLinkIndex == 0 && nh.RtNexthop.Flags&unix.RTNH_F_DEAD == 0 && nh.RtNexthop.Ifindex > 0 {
					multipathLinkIndex = int(nh.RtNexthop.Ifindex)
				}
				rest = rest[nhLen:]
			}
		}
	}
	if table != unix.RT_TABLE_MAIN {
		return 0
	}
	if hasMultipath {
		return multipathLinkIndex
	}
	return oif
}
