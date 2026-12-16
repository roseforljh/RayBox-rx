package internet

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	recordSize         = 16384
	recordFlushDelay   = time.Millisecond
	recordMaxDelay     = 10 * time.Millisecond
	recordCloseTimeout = 250 * time.Millisecond
)

// Share the same write lock, error handling and close deadline for all batches.
type fullRecordConn struct {
	net.Conn
	mu         sync.Mutex
	closed     atomic.Bool
	w          *bufio.Writer
	timer      *time.Timer
	since      time.Time
	keepChunks bool
	h2         *h2Batch
}

// net/http uses both methods for handshake deadlines, ALPN and Request.TLS.
// Don't advertise them on connections that don't expose a Go TLS state.
type tlsHandshake interface {
	HandshakeContext(context.Context) error
	ConnectionState() tls.ConnectionState
}

func NewFullRecordConn(c net.Conn) net.Conn {
	return (&fullRecordConn{Conn: c}).withTLSState()
}

func (r *fullRecordConn) withTLSState() net.Conn {
	if tc, ok := r.Conn.(tlsHandshake); ok {
		return struct {
			*fullRecordConn
			tlsHandshake
		}{r, tc}
	}
	return r
}

func (c *fullRecordConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	if len(b) == 0 {
		return 0, nil
	}
	if c.w == nil {
		c.w = bufio.NewWriterSize(c.Conn, recordSize)
		// An XHTTP server starts with HTTP/1.x headers or HTTP/2 SETTINGS.
		if c.keepChunks && len(b) >= 9 && bytes.Equal(b[3:9], []byte{4, 0, 0, 0, 0, 0}) {
			c.keepChunks = false
			c.h2 = &h2Batch{limit: 256 << 10, delay: 50 * time.Millisecond}
		}
	}
	if h := c.h2; h != nil {
		first := h.pending() == 0
		if c.w.Buffered() == 0 && h.add(b) {
			// An earlier Write may have returned both its full count and an error.
			if _, err := c.w.Write(nil); err != nil {
				return 0, err
			}
			if h.pending() >= h.limit {
				if err := c.flushLocked(); err != nil {
					return 0, err
				}
			} else if first {
				c.schedule(h.delay)
			}
			return len(b), nil
		}
		h.advance(b)
		if !first {
			if err := c.flushLocked(); err != nil {
				return 0, err
			}
		}
	}
	if c.keepChunks && len(b) > c.w.Available() {
		if err := c.w.Flush(); err != nil {
			return 0, err
		}
	}
	written := 0
	for len(b) > 0 {
		if c.w.Buffered() == 0 {
			c.since = time.Now()
		}
		n, err := c.w.Write(b[:min(len(b), c.w.Available())])
		written += n
		if err != nil {
			return written, err
		}
		b = b[n:]
		if c.w.Available() == 0 || time.Since(c.since) >= recordMaxDelay {
			if err := c.w.Flush(); err != nil {
				return max(0, written-c.w.Buffered()), err
			}
		}
	}
	if c.w.Buffered() > 0 {
		delay := recordFlushDelay
		if written >= recordSize {
			// Leave a little longer for the next DATA frame after a full record.
			delay = 3 * time.Millisecond
		}
		c.schedule(min(delay, recordMaxDelay-time.Since(c.since)))
	}
	return written, nil
}

func (c *fullRecordConn) schedule(delay time.Duration) {
	if c.timer == nil {
		c.timer = time.AfterFunc(delay, c.flush)
	} else {
		c.timer.Reset(delay)
	}
}

func (c *fullRecordConn) flushLocked() error {
	if c.h2 != nil && c.h2.pending() > 0 {
		if _, err := c.w.Write(c.h2.take()); err != nil {
			return err
		}
	}
	return c.w.Flush()
}

func (c *fullRecordConn) flush() {
	c.mu.Lock()
	err := c.flushLocked()
	c.mu.Unlock()
	// bufio retains the error for Write and Close. Wake a peer waiting on Read too.
	if err != nil {
		c.Conn.Close()
	}
}

func (c *fullRecordConn) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return net.ErrClosed
	}
	// Arm this before taking mu: either a write or the final flush may block.
	timeout := time.AfterFunc(recordCloseTimeout, func() { c.Conn.Close() })
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
	}
	var err error
	if c.w != nil {
		err = c.flushLocked()
	}
	c.mu.Unlock()
	timeout.Stop()
	closeErr := c.Conn.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// FullRecordListener wraps every accepted connection in a fullRecordConn.
type FullRecordListener struct {
	net.Listener
	XHTTP bool
}

func (l FullRecordListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return (&fullRecordConn{Conn: c, keepChunks: l.XHTTP}).withTLSState(), nil
}
