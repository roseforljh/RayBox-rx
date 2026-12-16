package splithttp

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roseforljh/RayBox-rx/internal/protocol/transport/internet"
	"golang.org/x/net/http2"
)

type countConn struct {
	net.Conn
	n *atomic.Int64
}

func (c countConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.n.Add(int64(n))
	return n, err
}

type countListener struct {
	net.Listener
	n atomic.Int64
}

func (l *countListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return countConn{Conn: c, n: &l.n}, nil
}

func TestH2ConcurrentRefunds(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Protocols: new(http.Protocols), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(w, r.Body)
	})}
	srv.Protocols.SetUnencryptedHTTP2(true)
	go srv.Serve(internet.FullRecordListener{Listener: ln, XHTTP: true})
	defer srv.Close()
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	h2, err := http2.ConfigureTransports(&http.Transport{HTTP2: &http.HTTP2Config{MaxReceiveBufferPerStream: 64 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	cc, err := h2.NewClientConn(internet.NewH2ClientRecordConn(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	echo := func(i int, abort bool) error {
		payload := bytes.Repeat([]byte{byte(i)}, (512<<10)+i)
		req, err := http.NewRequestWithContext(ctx, "POST", "http://"+ln.Addr().String(), bytes.NewReader(payload))
		if err != nil {
			return err
		}
		resp, err := cc.RoundTrip(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if abort {
			_, err = io.ReadFull(resp.Body, make([]byte, 8192))
			return err
		}
		data, err := io.ReadAll(resp.Body)
		if err == nil && !bytes.Equal(data, payload) {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	const streams = 32
	results := make(chan error, streams)
	for i := range streams {
		go func() { results <- echo(i, i%4 == 0) }()
	}
	for range streams {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if err := echo(99, false); err != nil {
		t.Fatalf("connection reuse after reset: %v", err)
	}
}

func TestH2SlowStreamDoesNotBlockOtherRequests(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cl := &countListener{Listener: ln}
	release := make(chan struct{})
	srv := &http.Server{Protocols: new(http.Protocols), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			<-release
		}
		if _, err := io.Copy(io.Discard, r.Body); err == nil {
			w.WriteHeader(http.StatusNoContent)
		}
	})}
	srv.Protocols.SetUnencryptedHTTP2(true)
	go srv.Serve(internet.FullRecordListener{Listener: cl, XHTTP: true})
	defer srv.Close()
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	cc, err := (&http2.Transport{}).NewClientConn(raw)
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	post := func(ctx context.Context, path string, size int) error {
		req, err := http.NewRequestWithContext(ctx, "POST", "http://"+ln.Addr().String()+path, bytes.NewReader(make([]byte, size)))
		if err != nil {
			return err
		}
		res, err := cc.RoundTrip(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusNoContent {
			return io.ErrUnexpectedEOF
		}
		return nil
	}
	// With a 1 MiB connection window, withholding the first 256 KiB refund
	// lets a single unread 768 KiB stream strand every other request.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := post(ctx, "/read", 256<<10); err != nil {
		t.Fatal(err)
	}
	const slowBytes = 768 << 10
	target := cl.n.Load() + slowBytes
	slowDone := make(chan error, 1)
	go func() { slowDone <- post(ctx, "/slow", slowBytes) }()
	defer func() {
		close(release)
		if err := <-slowDone; err != nil {
			t.Error(err)
		}
	}()
	for cl.n.Load() < target {
		if ctx.Err() != nil {
			t.Fatal("slow request did not reach server")
		}
		time.Sleep(time.Millisecond)
	}
	fast, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if err := post(fast, "/fast", 1); err != nil {
		t.Fatalf("1-byte POST blocked: %v", err)
	}
}
