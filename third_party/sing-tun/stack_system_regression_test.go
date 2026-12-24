package tun

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-tun/gtcpip/header"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
)

func TestTCPNatStateTimeoutsAndRSTReopen(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 即使传入极短的 UDP 超时，TCP 会话仍应按自身状态超时回收。
	nat := NewNat(ctx, 10*time.Millisecond)
	src := netip.MustParseAddrPort("192.0.2.10:12345")
	dst := netip.MustParseAddrPort("198.51.100.20:443")

	port := nat.lookup(src, dst, header.TCPFlagSyn)
	if port == 0 {
		t.Fatal("failed to allocate NAT port")
	}
	session := nat.lookupBack(port, 0)
	if session == nil {
		t.Fatal("missing allocated session")
	}

	now := time.Now()
	session.LastActive = now.Add(-time.Minute)
	if session.expiredLocked(now) {
		t.Fatal("transitory TCP session expired on UDP timeout")
	}
	session.LastActive = now.Add(-tcpTransitoryTimeout - time.Second)
	if !session.expiredLocked(now) {
		t.Fatal("transitory TCP session did not expire after transitory timeout")
	}

	// 客户端发送非 SYN 的 ACK 后应进入已建立状态。
	nat.lookup(src, dst, header.TCPFlagAck)
	if !session.established {
		t.Fatal("session was not marked established on client ACK")
	}
	session.LastActive = now.Add(-tcpTransitoryTimeout - time.Second)
	if session.expiredLocked(now) {
		t.Fatal("established TCP session expired after transitory timeout")
	}
	session.LastActive = now.Add(-tcpEstablishedTimeout - time.Second)
	if !session.expiredLocked(now) {
		t.Fatal("established TCP session did not expire after established timeout")
	}

	// RST 关闭后迟到的 FIN 不应把会话重新打开。
	nat.lookupBack(port, header.TCPFlagRst)
	if !session.closed {
		t.Fatal("RST did not close TCP session")
	}
	nat.lookup(src, dst, header.TCPFlagFin)
	if !session.closed {
		t.Fatal("late FIN reopened RST-closed TCP session")
	}
	session.LastActive = now.Add(-tcpClosingTimeout - time.Second)
	if !session.expiredLocked(now) {
		t.Fatal("closed TCP session did not expire after closing timeout")
	}

	// 已关闭会话收到新 SYN 应重新分配端口并清理旧 portMap 条目。
	newPort := nat.lookup(src, dst, header.TCPFlagSyn)
	if newPort == 0 || newPort == port {
		t.Fatalf("expected new NAT port for SYN after close, old=%d new=%d", port, newPort)
	}
	if nat.LookupBack(port) != nil {
		t.Fatalf("old closed port %d remained in portMap", port)
	}
	if nat.LookupBack(newPort) == nil {
		t.Fatalf("new port %d missing from portMap", newPort)
	}
}

func TestTCPNatPeakShrink(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nat := NewNat(ctx, time.Minute)
	src := netip.MustParseAddrPort("192.0.2.1:1000")
	const total = 300
	const expireCount = 250
	now := time.Now()
	for i := range total {
		dst := netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}), 443)
		port := nat.lookup(src, dst, header.TCPFlagSyn)
		if port == 0 {
			t.Fatal("failed to allocate NAT port")
		}
		if i < expireCount {
			session := nat.portMap[port]
			session.closed = true
			session.LastActive = now.Add(-tcpClosingTimeout - time.Second)
		}
	}
	if nat.peakSize != total {
		t.Fatalf("unexpected peakSize: got=%d want=%d", nat.peakSize, total)
	}
	nat.checkTimeout()
	remain := total - expireCount
	if len(nat.portMap) != remain || len(nat.addrMap) != remain {
		t.Fatalf("unexpected map sizes after sweep: portMap=%d addrMap=%d want=%d", len(nat.portMap), len(nat.addrMap), remain)
	}
	if nat.peakSize != remain {
		t.Fatalf("peakSize did not shrink after sweep: got=%d want=%d", nat.peakSize, remain)
	}
}

func TestSystemUnknownProtocolNotWrittenBack(t *testing.T) {
	system := &System{}
	pkt4 := make([]byte, header.IPv4MinimumSize)
	header.IPv4(pkt4).Encode(&header.IPv4Fields{
		TotalLength: header.IPv4MinimumSize,
		TTL:         64,
		Protocol:    253,
		SrcAddr:     netip.MustParseAddr("192.0.2.1"),
		DstAddr:     netip.MustParseAddr("198.51.100.1"),
	})
	if writeBack, err := system.processIPv4(pkt4); err != nil || writeBack {
		t.Fatalf("unknown IPv4 protocol should be dropped: writeBack=%v err=%v", writeBack, err)
	}

	pkt6 := make([]byte, header.IPv6MinimumSize)
	header.IPv6(pkt6).Encode(&header.IPv6Fields{
		PayloadLength:     0,
		TransportProtocol: 253,
		HopLimit:          64,
		SrcAddr:           netip.MustParseAddr("2001:db8::1"),
		DstAddr:           netip.MustParseAddr("2001:db8::2"),
	})
	if writeBack, err := system.processIPv6(pkt6); err != nil || writeBack {
		t.Fatalf("unknown IPv6 protocol should be dropped: writeBack=%v err=%v", writeBack, err)
	}
}

func TestForwardDispatcherAndReverseNATFixes(t *testing.T) {
	d := NewForwardDispatcher(nil, nil, logger.NOP(), time.Minute, time.Minute)
	key := flowKey{
		protocol:    uint8(header.TCPProtocolNumber),
		source:      netip.MustParseAddrPort("192.0.2.1:1234"),
		destination: netip.MustParseAddrPort("198.51.100.1:443"),
	}
	entry := &flowEntry{action: ActionAccept, idle: tcpTransitoryTimeout, deadline: d.now() + int64(tcpTransitoryTimeout)}
	d.insertEntry(key, entry, d.now())
	pkt := &forwardPacket{protocol: uint8(header.TCPProtocolNumber), tcpFlags: header.TCPFlagAck}
	if handled := d.handleHit(key, entry, pkt, nil, d.now()); handled {
		t.Fatal("accepted TCP packet should not be handled")
	}
	if _, exists := d.table[key]; exists {
		t.Fatal("accepted TCP entry was not removed after handshake")
	}

	flow := &forwardFlow{}
	flow.CloseFlow()
	if !d.entryExpired(&flowEntry{flow: flow, deadline: d.now() + int64(time.Hour)}, d.now()) {
		t.Fatal("aborted flow should expire immediately")
	}

	// 验证 reverse NAT 单分片在峰值回落后通过 delete 自动收缩。
	nat := newPortNAT(nil)
	var shard0Keys []flowKey
	for i := 0; len(shard0Keys) < 300; i++ {
		k := flowKey{
			protocol:    uint8(header.UDPProtocolNumber),
			source:      netip.AddrPortFrom(netip.AddrFrom4([4]byte{203, 0, byte(i >> 8), byte(i)}), uint16(1000+(i%50000))),
			destination: netip.MustParseAddrPort("192.0.2.1:50000"),
		}
		if nat.shard(k) != &nat.shards[0] {
			continue
		}
		nat.insert(k, flow)
		shard0Keys = append(shard0Keys, k)
	}
	if nat.shards[0].peak != 300 {
		t.Fatalf("unexpected shard peak before delete: got=%d want=300", nat.shards[0].peak)
	}
	for i := range 225 {
		nat.delete(shard0Keys[i])
	}
	// 300 -> 75 触发一次缩容，peak 同步重置为 75。
	if nat.shards[0].peak != 75 || len(nat.shards[0].flows) != 75 {
		t.Fatalf("shard did not shrink at ratio threshold: peak=%d len=%d", nat.shards[0].peak, len(nat.shards[0].flows))
	}
	for i := 225; i < 250; i++ {
		nat.delete(shard0Keys[i])
	}
	if nat.shards[0].peak != 75 || len(nat.shards[0].flows) != 50 {
		t.Fatalf("unexpected shard state below shrink threshold: peak=%d len=%d", nat.shards[0].peak, len(nat.shards[0].flows))
	}
}

func TestInet4DNSAddressOnlyV4Slash32(t *testing.T) {
	opts := Options{
		Inet4Address: []netip.Prefix{netip.MustParsePrefix("172.19.0.1/32")},
	}
	if _, err := opts.Inet4DNSAddress(); err == nil {
		t.Fatal("expected error for IPv4-only /32 tun address without DNS servers")
	}
}

func TestSynthesizedUDPIPv4HeaderIDIncrements(t *testing.T) {
	var id atomic.Uint32
	source := M.SocksaddrFrom(netip.MustParseAddr("192.0.2.10"), 53000)
	destination := M.SocksaddrFrom(netip.MustParseAddr("198.51.100.53"), 53)
	replyHeader := make([]byte, header.IPv4MinimumSize+header.UDPMinimumSize)
	header.IPv4(replyHeader).Encode(&header.IPv4Fields{
		TTL:      synthesizedTTL,
		Protocol: uint8(header.UDPProtocolNumber),
		DstAddr:  source.Addr,
	})
	header.UDP(replyHeader[header.IPv4MinimumSize:]).SetDestinationPort(source.Port)
	writer := &systemUDPPacketWriter4{
		header:         replyHeader,
		identification: &id,
	}
	b1 := buf.As([]byte("a"))
	p1 := writer.preparePacket(b1, destination)
	id1 := header.IPv4(p1.Bytes()).ID()
	dst1 := header.IPv4(p1.Bytes()).DestinationAddr()
	dstPort1 := header.UDP(header.IPv4(p1.Bytes()).Payload()).DestinationPort()
	p1.Release()

	b2 := buf.As([]byte("b"))
	p2 := writer.preparePacket(b2, destination)
	id2 := header.IPv4(p2.Bytes()).ID()
	p2.Release()

	if id1 == 0 || id2 != id1+1 {
		t.Fatalf("expected incrementing IPv4 IDs, got id1=%d id2=%d", id1, id2)
	}
	if dst1 != source.Addr || dstPort1 != source.Port {
		t.Fatalf("unexpected reply destination: %s:%d", dst1, dstPort1)
	}
}
