package dns

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roseforljh/RayBox-rx/adapter"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"

	mDNS "github.com/miekg/dns"
)

type fakeDNSRouter struct {
	adapter.DNSRouter
	release chan struct{}
	ready   atomic.Int32
	target  int32
}

func (r *fakeDNSRouter) ExchangeAsync(_ context.Context, message *mDNS.Msg, _ adapter.DNSQueryOptions, callback func(*mDNS.Msg, error)) {
	go func() {
		if r.ready.Add(1) == r.target {
			close(r.release)
		}
		<-r.release
		resp := new(mDNS.Msg)
		resp.SetReply(message)
		callback(resp, nil)
	}()
}

type overlapStreamConn struct {
	net.Conn
	reader  *io.PipeReader
	inWrite atomic.Bool
	overlap atomic.Bool
	mu      sync.Mutex
	written bytes.Buffer
}

func (c *overlapStreamConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

func (c *overlapStreamConn) Write(p []byte) (int, error) {
	if !c.inWrite.CompareAndSwap(false, true) {
		c.overlap.Store(true)
	}
	time.Sleep(5 * time.Millisecond)
	c.mu.Lock()
	n, err := c.written.Write(p)
	c.mu.Unlock()
	c.inWrite.Store(false)
	return n, err
}

func (c *overlapStreamConn) SetReadDeadline(time.Time) error { return nil }
func (c *overlapStreamConn) Close() error                    { return c.reader.Close() }

func TestNewDNSConnectionSerializesWrites(t *testing.T) {
	t.Parallel()
	const count = 4
	pr, pw := io.Pipe()
	conn := &overlapStreamConn{reader: pr}
	router := &fakeDNSRouter{release: make(chan struct{}), target: count}

	go func() {
		for i := range count {
			q := new(mDNS.Msg)
			q.Id = uint16(i + 1)
			q.SetQuestion("example.com.", mDNS.TypeA)
			raw, _ := q.Pack()
			var lenBuf [2]byte
			binary.BigEndian.PutUint16(lenBuf[:], uint16(len(raw)))
			pw.Write(lenBuf[:])
			pw.Write(raw)
		}
		<-router.release
		time.Sleep(100 * time.Millisecond)
		pw.Close()
	}()

	err := NewDNSConnection(context.Background(), router, conn, adapter.InboundContext{})
	if err != io.EOF {
		t.Fatalf("unexpected error: %v", err)
	}
	if conn.overlap.Load() {
		t.Fatal("detected concurrent conn.Write in NewDNSConnection")
	}
	conn.mu.Lock()
	data := conn.written.Bytes()
	conn.mu.Unlock()
	for i := range count {
		if len(data) < 2 {
			t.Fatalf("missing response %d", i)
		}
		n := int(binary.BigEndian.Uint16(data[:2]))
		if len(data) < 2+n {
			t.Fatalf("truncated response %d: need %d got %d", i, n, len(data)-2)
		}
		var msg mDNS.Msg
		if err := msg.Unpack(data[2 : 2+n]); err != nil {
			t.Fatalf("invalid response %d: %v", i, err)
		}
		data = data[2+n:]
	}
}

type overlapPacketConn struct {
	net.PacketConn
	packets chan *buf.Buffer
	inWrite atomic.Bool
	overlap atomic.Bool
	written atomic.Int32
}

func (c *overlapPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	p, ok := <-c.packets
	if !ok {
		return M.Socksaddr{}, io.EOF
	}
	defer p.Release()
	buffer.Write(p.Bytes())
	return M.SocksaddrFrom(netip.MustParseAddr("127.0.0.1"), 5353), nil
}

func (c *overlapPacketConn) WritePacket(buffer *buf.Buffer, _ M.Socksaddr) error {
	defer buffer.Release()
	if !c.inWrite.CompareAndSwap(false, true) {
		c.overlap.Store(true)
	}
	time.Sleep(5 * time.Millisecond)
	c.written.Add(1)
	c.inWrite.Store(false)
	return nil
}

func (c *overlapPacketConn) Close() error { return nil }

func TestNewDNSPacketConnectionSerializesWrites(t *testing.T) {
	t.Parallel()
	const count = 4
	packets := make(chan *buf.Buffer, count)
	for i := range count {
		q := new(mDNS.Msg)
		q.Id = uint16(i + 1)
		q.SetQuestion("example.com.", mDNS.TypeA)
		raw, _ := q.Pack()
		packets <- buf.As(raw)
	}
	close(packets)
	conn := &overlapPacketConn{packets: packets}
	router := &fakeDNSRouter{release: make(chan struct{}), target: count}
	_ = NewDNSPacketConnection(context.Background(), router, conn, nil, adapter.InboundContext{})
	if conn.overlap.Load() {
		t.Fatal("detected concurrent WritePacket in NewDNSPacketConnection")
	}
}
