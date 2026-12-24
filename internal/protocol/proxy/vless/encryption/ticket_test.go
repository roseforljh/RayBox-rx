package encryption

import (
	"crypto/ecdh"
	"crypto/rand"
	"net"
	"strings"
	"testing"
)

// 回归测试：客户端 0-RTT 票据过期时间必须使用墙钟，避免设备休眠导致单调时钟滞后。
func TestTicketExpiryIsWallClock(t *testing.T) {
	sk, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	server := &ServerInstance{}
	if err := server.Init([][]byte{sk.Bytes()}, 0, 600, 0, ""); err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client := &ClientInstance{}
	if err := client.Init([][]byte{sk.PublicKey().Bytes()}, 0, 1, ""); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan error, 1)
	go func() {
		b, err := l.Accept()
		if err != nil {
			done <- err
			return
		}
		defer b.Close()
		_, err = server.Handshake(b, nil)
		done <- err
	}()
	a, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := client.Handshake(a); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if client.Expire.IsZero() {
		t.Fatal("no ticket was stored")
	}
	if strings.Contains(client.Expire.String(), " m=") {
		t.Fatalf("ticket expiry carries a monotonic reading: %v", client.Expire)
	}
}
