package reality

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/roseforljh/RayBox-rx/internal/protocol/transport/internet/tls"
	utls "github.com/xtls/utls"
)

type countingConn struct {
	net.Conn
	written int
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.written += n
	return n, err
}

func TestUConnCloseNotifyByFingerprint(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	cases := []struct {
		name                string
		id                  utls.ClientHelloID
		suppress, wantAlert bool
	}{
		{"chrome", utls.HelloChrome_Auto, false, false},
		{"firefox", utls.HelloFirefox_Auto, false, true},
		{"firefox_suppressed", utls.HelloFirefox_Auto, true, false},
		{"safari", utls.HelloSafari_Auto, false, true},
		{"ios", utls.HelloIOS_Auto, false, true},
		{"android", utls.HelloAndroid_11_OkHttp, false, true},
		{"edge", utls.HelloEdge_Auto, false, true},
	}
	for _, transport := range []string{"tls", "reality"} {
		for _, tc := range cases {
			t.Run(transport+"/"+tc.name, func(t *testing.T) {
				raw, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer raw.Close()
				raw.SetDeadline(time.Now().Add(3 * time.Second))
				counter := &countingConn{Conn: raw}
				cfg := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				cfg.ServerName = "example.com"
				client := tls.UClient(counter, cfg, &tc.id).(*tls.UConn)
				if err := client.HandshakeContext(t.Context()); err != nil {
					t.Fatal(err)
				}
				var conn interface {
					Close() error
					SuppressCloseNotify()
				} = client
				if transport == "reality" {
					conn = &UConn{UConn: client.UConn}
				}
				if tc.suppress {
					conn.SuppressCloseNotify()
				}
				counter.written = 0
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
				if (counter.written > 0) != tc.wantAlert {
					t.Fatalf("close wrote %d bytes, want alert=%v", counter.written, tc.wantAlert)
				}
			})
		}
	}
}
