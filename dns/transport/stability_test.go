package transport

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mDNS "github.com/miekg/dns"
)

type overlapCheckConn struct {
	net.Conn
	inWrite atomic.Bool
	overlap atomic.Bool
	mu      sync.Mutex
	buf     bytes.Buffer
}

func (c *overlapCheckConn) Write(p []byte) (int, error) {
	if !c.inWrite.CompareAndSwap(false, true) {
		c.overlap.Store(true)
	}
	time.Sleep(5 * time.Millisecond)
	c.mu.Lock()
	n, err := c.buf.Write(p)
	c.mu.Unlock()
	c.inWrite.Store(false)
	return n, err
}

func (c *overlapCheckConn) Read([]byte) (int, error) {
	select {}
}

func (c *overlapCheckConn) Close() error {
	return nil
}

func TestWriteMessageCompressedLengthPrefix(t *testing.T) {
	t.Parallel()
	msg := new(mDNS.Msg)
	msg.SetQuestion("www.example.com.", mDNS.TypeA)
	msg.Answer = []mDNS.RR{
		&mDNS.A{
			Hdr: mDNS.RR_Header{Name: "www.example.com.", Rrtype: mDNS.TypeA, Class: mDNS.ClassINET, Ttl: 60},
			A:   net.IPv4(1, 2, 3, 4),
		},
		&mDNS.A{
			Hdr: mDNS.RR_Header{Name: "www.example.com.", Rrtype: mDNS.TypeA, Class: mDNS.ClassINET, Ttl: 60},
			A:   net.IPv4(5, 6, 7, 8),
		},
	}

	for _, presetCompress := range []bool{false, true} {
		msg.Compress = presetCompress
		var out bytes.Buffer
		if err := WriteMessage(&out, 0x1234, msg); err != nil {
			t.Fatalf("compress=%v WriteMessage failed: %v", presetCompress, err)
		}
		raw := out.Bytes()
		if len(raw) < 2 {
			t.Fatalf("compress=%v short output: %d", presetCompress, len(raw))
		}
		prefixLen := int(binary.BigEndian.Uint16(raw[:2]))
		if prefixLen != len(raw)-2 {
			t.Fatalf("compress=%v length prefix=%d payload=%d", presetCompress, prefixLen, len(raw)-2)
		}
		decoded, err := ReadMessage(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("compress=%v ReadMessage failed: %v", presetCompress, err)
		}
		if decoded.Id != 0x1234 || len(decoded.Answer) != 2 {
			t.Fatalf("compress=%v unexpected decoded message: id=%x answers=%d", presetCompress, decoded.Id, len(decoded.Answer))
		}
	}
}

func TestQueryMultiplexerSerializesWrites(t *testing.T) {
	t.Parallel()
	conn := &overlapCheckConn{}
	m := newQueryMultiplexer(queryMultiplexerOptions{
		dial: func(context.Context) (net.Conn, error) {
			return conn, nil
		},
		write: func(c net.Conn, message *mDNS.Msg, queryId uint16) error {
			return WriteMessage(c, queryId, message)
		},
		readNext: func(c net.Conn) (*mDNS.Msg, error) {
			return nil, io.EOF
		},
	})
	// 阻止 recvLoop 立刻失效连接
	m.options.readNext = func(net.Conn) (*mDNS.Msg, error) {
		select {}
	}
	defer m.Close()

	const n = 6
	var wg sync.WaitGroup
	wg.Add(n)
	for range n {
		q := new(mDNS.Msg)
		q.SetQuestion("example.com.", mDNS.TypeA)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		m.ExchangeAsync(ctx, q, func(*mDNS.Msg, error) {
			cancel()
			wg.Done()
		})
	}
	wg.Wait()
	if conn.overlap.Load() {
		t.Fatal("detected concurrent write on shared multiplexConn")
	}
}

func TestQueryMultiplexerDispatchDoesNotBlockOnDial(t *testing.T) {
	t.Parallel()
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	m := newQueryMultiplexer(queryMultiplexerOptions{
		dial: func(context.Context) (net.Conn, error) {
			close(dialStarted)
			<-releaseDial
			return nil, io.EOF
		},
		write: func(net.Conn, *mDNS.Msg, uint16) error {
			return nil
		},
		readNext: func(net.Conn) (*mDNS.Msg, error) {
			return nil, io.EOF
		},
	})
	defer m.Close()

	done := make(chan struct{})
	q := new(mDNS.Msg)
	q.SetQuestion("example.com.", mDNS.TypeA)
	returned := make(chan struct{})
	go func() {
		m.ExchangeAsync(context.Background(), q, func(*mDNS.Msg, error) {
			close(done)
		})
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("ExchangeAsync blocked on dial")
	}
	<-dialStarted
	close(releaseDial)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("callback did not fire after dial unblocked")
	}
}
