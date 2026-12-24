package ping

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing/common/control"
	"github.com/sagernet/sing/common/logger"
)

func TestPortUsesDestinationConnector(t *testing.T) {
	want := errors.New("connector called")
	var got netip.Addr
	port := NewPortWithDestinationConnector(context.Background(), logger.NOP(), nil, time.Minute,
		func(_ context.Context, _ logger.ContextLogger, _ control.Func, destination netip.Addr, _ PacketWriter, _ time.Duration) (*Destination, error) {
			got = destination
			return nil, want
		})
	_, err := port.endpointFor(false)
	if !errors.Is(err, want) || got != netip.IPv4Unspecified() {
		t.Fatalf("connector destination=%v error=%v", got, err)
	}
}

func TestPortSharesSocketPerAddressFamilyAndReopensOnClose(t *testing.T) {
	var calls atomic.Int32
	var receivedTables []*requestTable
	port := NewPortWithDestinationConnector(context.Background(), logger.NOP(), nil, time.Minute,
		func(ctx context.Context, _ logger.ContextLogger, _ control.Func, destination netip.Addr, _ PacketWriter, _ time.Duration) (*Destination, error) {
			calls.Add(1)
			table, _ := ctx.Value(requestTableContextKey{}).(*requestTable)
			receivedTables = append(receivedTables, table)
			a, b := net.Pipe()
			_ = b.Close()
			return &Destination{
				conn:      &Conn{closer: a},
				isIPv6:    destination.Is6(),
				requests:  table,
				closeDone: make(chan struct{}),
			}, nil
		})
	defer port.Close()

	ep4a, err := port.endpointFor(false)
	if err != nil {
		t.Fatal(err)
	}
	ep4b, err := port.endpointFor(false)
	if err != nil {
		t.Fatal(err)
	}
	if ep4a != ep4b || calls.Load() != 1 {
		t.Fatalf("IPv4 endpoints should be shared: calls=%d", calls.Load())
	}

	ep6, err := port.endpointFor(true)
	if err != nil {
		t.Fatal(err)
	}
	if ep6 == ep4a || calls.Load() != 2 {
		t.Fatalf("IPv6 endpoint should be distinct from IPv4: calls=%d", calls.Load())
	}

	// 关闭后下次获取应重建，且继续共用同一协议族请求表。
	_ = ep4a.Close()
	ep4c, err := port.endpointFor(false)
	if err != nil {
		t.Fatal(err)
	}
	if ep4c == ep4a || calls.Load() != 3 {
		t.Fatalf("closed IPv4 endpoint should reopen: calls=%d", calls.Load())
	}
	if receivedTables[0] == nil || receivedTables[0] != receivedTables[2] {
		t.Fatal("reopened IPv4 endpoint did not preserve shared request table")
	}
}

func TestRequestTableRemapsCollidingWireIdentifier(t *testing.T) {
	var table requestTable
	table.init(time.Minute)
	now := time.Now()
	dst := netip.MustParseAddr("198.51.100.1")
	src1 := netip.MustParseAddr("10.0.0.1")
	src2 := netip.MustParseAddr("10.0.0.2")

	k1 := table.register(src1, dst, 0x1234, 7, now)
	k2 := table.register(src2, dst, 0x1234, 7, now)
	if k1.wireIdentifier == k2.wireIdentifier {
		t.Fatalf("colliding sources must get distinct wire identifiers: %#x", k1.wireIdentifier)
	}
	gotSrc1, gotID1, ok1 := table.take(k1)
	gotSrc2, gotID2, ok2 := table.take(k2)
	if !ok1 || !ok2 || gotSrc1 != src1 || gotSrc2 != src2 || gotID1 != 0x1234 || gotID2 != 0x1234 {
		t.Fatalf("unexpected take results: (%v,%#x,%v) (%v,%#x,%v)", gotSrc1, gotID1, ok1, gotSrc2, gotID2, ok2)
	}
}
