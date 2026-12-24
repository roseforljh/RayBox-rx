package tun

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type captureUDPHandler struct {
	conns chan N.PacketConn
}

func (h *captureUDPHandler) NewPacketConnectionEx(_ context.Context, conn N.PacketConn, _ M.Socksaddr, _ M.Socksaddr, _ N.CloseHandlerFunc) {
	h.conns <- conn
}

type noopPacketWriter struct{}

func (noopPacketWriter) WritePacket(buffer *buf.Buffer, _ M.Socksaddr) error {
	buffer.Release()
	return nil
}

func TestUDPNatBurstBackpressureAndMemoryPressure(t *testing.T) {
	var pressure atomic.Uint32
	handler := &captureUDPHandler{conns: make(chan N.PacketConn, 4)}
	nat := NewUDPNat(UDPNatOptions{
		Handler: handler,
		Prepare: func(_ M.Socksaddr, _ M.Socksaddr, _ any) (bool, context.Context, N.PacketWriter, N.CloseHandlerFunc) {
			return true, context.Background(), noopPacketWriter{}, nil
		},
		Timeout: time.Minute,
		MemoryPressure: func() MemoryPressure {
			return MemoryPressure(pressure.Load())
		},
	})
	if err := nat.Start(); err != nil {
		t.Fatal(err)
	}
	defer nat.Close()

	src := M.SocksaddrFrom(netip.MustParseAddr("198.18.0.1"), 12345)
	dst := M.SocksaddrFrom(netip.MustParseAddr("1.1.1.1"), 53)

	// 突发发送 100 个小包（超过旧 64 槽上限但远小于单连接字节预算），不应丢包。
	const smallBurst = 100
	payload := make([]byte, 128)
	for i := range smallBurst {
		payload[0] = byte(i)
		nat.NewPacket([][]byte{payload}, src, dst, nil)
	}
	conn := <-handler.conns
	readBuf := buf.NewSize(2048)
	defer readBuf.Release()
	for i := range smallBurst {
		readBuf.Reset()
		gotDst, err := conn.ReadPacket(readBuf)
		if err != nil {
			t.Fatalf("read packet %d: %v", i, err)
		}
		if gotDst != dst || readBuf.Len() != len(payload) || readBuf.Bytes()[0] != byte(i) {
			t.Fatalf("packet %d mismatch: dst=%v len=%d first=%d", i, gotDst, readBuf.Len(), readBuf.Bytes()[0])
		}
	}
	if nat.queuedBytes.Load() != 0 {
		t.Fatalf("queuedBytes after drain = %d, want 0", nat.queuedBytes.Load())
	}

	// 严重内存压力下，队列已有包时必须立即背压丢弃并释放缓冲，关闭后归零。
	pressure.Store(uint32(MemoryPressureCritical))
	bigPayload := make([]byte, 1024)
	nat.NewPacket([][]byte{bigPayload}, src, dst, nil)
	beforeDrops := nat.droppedPackets.total.Load()
	for range 10 {
		nat.NewPacket([][]byte{bigPayload}, src, dst, nil)
	}
	if nat.droppedPackets.total.Load()-beforeDrops != 10 {
		t.Fatalf("critical pressure drops = %d, want 10", nat.droppedPackets.total.Load()-beforeDrops)
	}
	_ = conn.Close()
	if nat.queuedBytes.Load() != 0 {
		t.Fatalf("queuedBytes after close = %d, want 0", nat.queuedBytes.Load())
	}
}
