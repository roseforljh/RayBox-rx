package internet

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/http2"
)

type sizeConn struct {
	net.Conn
	sizes []int
	data  bytes.Buffer
}

func (c *sizeConn) Write(b []byte) (int, error) {
	c.sizes = append(c.sizes, len(b))
	return c.data.Write(b)
}

func TestFullRecordConnFillsRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		under := &sizeConn{}
		c := NewFullRecordConn(under)
		var want []byte
		write := func(n int) {
			b := bytes.Repeat([]byte{byte(n)}, n)
			want = append(want, b...)
			if m, err := c.Write(b); m != n || err != nil {
				t.Fatal(m, err)
			}
		}
		write(100)
		for range 3 {
			write(9 + recordSize)
			write(9 + 42)
			write(4096)
		}
		time.Sleep(recordFlushDelay)
		synctest.Wait()
		if len(under.sizes) != 4 {
			t.Fatal(under.sizes)
		}
		for _, n := range under.sizes[:3] {
			if n != recordSize {
				t.Fatal(under.sizes)
			}
		}
		if !bytes.Equal(under.data.Bytes(), want) {
			t.Fatal("idle tail lost")
		}
		// Even a continuous stream of control frames must eventually flush.
		for range 20 {
			write(13)
			time.Sleep(recordFlushDelay / 2)
		}
		synctest.Wait()
		if !bytes.Equal(under.data.Bytes(), want) {
			t.Fatal("control frames held past maximum delay")
		}
	})
}

func TestH2RecordRefunds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		defer b.Close()
		under := &sizeConn{Conn: a}
		c := NewH2ClientRecordConn(under).(*fullRecordConn)
		write := func(p []byte) {
			t.Helper()
			if n, err := c.Write(p); err != nil || n != len(p) {
				t.Fatal(n, err)
			}
		}
		check := func(want []byte) {
			t.Helper()
			synctest.Wait()
			c.mu.Lock()
			defer c.mu.Unlock()
			if !bytes.Equal(under.data.Bytes(), want) {
				t.Fatalf("got %x, want %x", under.data.Bytes(), want)
			}
			under.data.Reset()
		}
		pair := func(id, n uint32) []byte {
			var buf bytes.Buffer
			f := http2.NewFramer(&buf, nil)
			if f.WriteWindowUpdate(0, n) != nil || f.WriteWindowUpdate(id, n) != nil {
				t.Fatal("invalid WINDOW_UPDATE")
			}
			return buf.Bytes()
		}
		preface := []byte(http2.ClientPreface)
		write(preface[:5])
		write(preface[5:])
		time.Sleep(recordFlushDelay)
		check(preface)
		p := pair(1, 8192)
		write(p)
		time.Sleep(300 * time.Millisecond)
		write(append(p, p...))
		check(nil)
		time.Sleep(100 * time.Millisecond)
		check(pair(1, 3*8192)) // fixed deadline, not reset by the last refund
		for range 1024 {
			write(p)
		}
		check(pair(1, 8<<20))
		// Go servers can interleave multiple connection-only and stream-only
		// updates, including credit for padding or an abandoned response.
		write(p[:13])
		write(p[:13])
		write(p[13:])
		time.Sleep(400 * time.Millisecond)
		check(append(pair(1, 16384)[:13], p[13:]...))
		var data bytes.Buffer
		f := http2.NewFramer(&data, nil)
		if err := f.WriteData(1, false, append(p, p...)); err != nil {
			t.Fatal(err)
		}
		write(data.Bytes()[:5])
		write(data.Bytes()[5:9])
		write(p)
		write(p)
		time.Sleep(recordFlushDelay)
		check(data.Bytes()) // two apparent refunds inside a split DATA frame
		write(p)
		write(pair(3, 4096))
		check(p)
		time.Sleep(recordFlushDelay)
		check(pair(3, 4096))
		data.Reset()
		if err := f.WriteRSTStream(1, http2.ErrCodeCancel); err != nil {
			t.Fatal(err)
		}
		write(p)
		write(p)
		write(data.Bytes())
		time.Sleep(recordFlushDelay)
		check(append(pair(1, 16384), data.Bytes()...))
		write(p)
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		check(p)
	})
}

func TestFullRecordConnClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		defer b.Close()
		c := NewFullRecordConn(a)
		if _, err := c.Write([]byte("tail")); err != nil {
			t.Fatal(err)
		}
		go func() {
			got, err := io.ReadAll(b)
			if err != nil || string(got) != "tail" {
				t.Errorf("tail: %q, %v", got, err)
			}
		}()
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if n, err := c.Write([]byte("late")); n != 0 || !errors.Is(err, net.ErrClosed) {
			t.Fatal(n, err)
		}
	})
}

type blockedRecordConn struct {
	net.Conn
	started chan struct{}
}

func (c blockedRecordConn) Write(b []byte) (int, error) {
	close(c.started)
	return c.Conn.Write(b)
}

func TestFullRecordConnCloseUnblocksWrite(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	started := make(chan struct{})
	c := NewFullRecordConn(blockedRecordConn{a, started})
	written := make(chan error, 1)
	go func() { _, err := c.Write(make([]byte, recordSize)); written <- err }()
	<-started
	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case err := <-closed:
		if err == nil || <-written == nil {
			t.Fatal("write succeeded without reader")
		}
	case <-time.After(time.Second):
		t.Fatal("Close stuck behind Write")
	}
}

func TestFullRecordConnFlushFailure(t *testing.T) {
	for _, async := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			a, b := net.Pipe()
			b.Close()
			c := NewFullRecordConn(a)
			if _, err := c.Write([]byte("tail")); err != nil {
				t.Fatal(err)
			}
			if async {
				time.Sleep(recordFlushDelay)
				synctest.Wait()
				if n, err := c.Write([]byte("next")); n != 0 || !errors.Is(err, io.ErrClosedPipe) {
					t.Fatal(n, err)
				}
			}
			if err := c.Close(); !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("flush error: %v", err)
			}
		})
	}
}

type shortRecordConn struct{ net.Conn }

func (shortRecordConn) Write([]byte) (int, error) { return 7, nil }

func TestFullRecordConnShortWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		defer b.Close()
		c := NewFullRecordConn(shortRecordConn{a})
		if _, err := c.Write([]byte("tail")); err != nil {
			t.Fatal(err)
		}
		// Four of the seven written bytes belong to the earlier call.
		if n, err := c.Write(make([]byte, recordSize)); n != 3 || !errors.Is(err, io.ErrShortWrite) {
			t.Fatal(n, err)
		}
		if err := c.Close(); !errors.Is(err, io.ErrShortWrite) {
			t.Fatal(err)
		}
	})
}

func TestFullRecordListenerTLSState(t *testing.T) {
	seed := httptest.NewTLSServer(http.NotFoundHandler())
	defer seed.Close()
	cfg := seed.TLS.Clone()
	cfg.NextProtos = []string{"h2", "http/1.1"}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || !r.TLS.HandshakeComplete {
			t.Error("missing TLS state")
			return
		}
		w.Header().Set("ALPN", r.TLS.NegotiatedProtocol)
	})}
	go srv.Serve(FullRecordListener{Listener: ln, XHTTP: true})
	defer srv.Close()
	for _, proto := range []string{"h2", "http/1.1"} {
		tr := seed.Client().Transport.(*http.Transport).Clone()
		tr.TLSClientConfig.NextProtos = []string{proto}
		tr.ForceAttemptHTTP2 = proto == "h2"
		client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
		defer client.CloseIdleConnections()
		resp, err := client.Get("https://" + ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("ALPN"); got != proto {
			t.Fatalf("want %s, got %q", proto, got)
		}
	}
}
