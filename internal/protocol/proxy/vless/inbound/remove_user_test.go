package inbound

import (
	"context"
	stdnet "net"
	"testing"
	"time"

	"github.com/roseforljh/RayBox-rx/internal/protocol/common/net"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/protocol"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/session"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/uuid"
	"github.com/roseforljh/RayBox-rx/internal/protocol/features/policy"
	"github.com/roseforljh/RayBox-rx/internal/protocol/features/routing"
	"github.com/roseforljh/RayBox-rx/internal/protocol/proxy/vless"
	"github.com/roseforljh/RayBox-rx/internal/protocol/proxy/vless/encoding"
	"github.com/roseforljh/RayBox-rx/internal/protocol/transport"
)

type waitingDispatcher struct {
	routing.Dispatcher
	started chan struct{}
}

func (d waitingDispatcher) DispatchLink(ctx context.Context, _ net.Destination, _ *transport.Link) error {
	close(d.started)
	<-ctx.Done()
	return nil
}

func TestRemoveUserCancelsOnlyMatchingSessions(t *testing.T) {
	ctx := t.Context()
	h := &Handler{ctx: ctx, validator: new(vless.MemoryValidator), policyManager: policy.DefaultManager{}}
	add := func(email string) *protocol.MemoryUser {
		u := &protocol.MemoryUser{Email: email, Account: &vless.MemoryAccount{ID: protocol.NewID(uuid.New())}}
		if err := h.AddUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	open := func(u *protocol.MemoryUser) <-chan error {
		client, server := stdnet.Pipe()
		t.Cleanup(func() { client.Close() })
		client.SetDeadline(time.Now().Add(3 * time.Second))
		d := waitingDispatcher{started: make(chan struct{})}
		done := make(chan error, 1)
		go func() {
			defer server.Close()
			done <- h.Process(session.ContextWithInbound(ctx, &session.Inbound{}), net.Network_TCP, server, d)
		}()
		if err := encoding.EncodeRequestHeader(client, &protocol.RequestHeader{User: u, Command: protocol.RequestCommandTCP, Address: net.LocalHostIP, Port: 443}, &encoding.Addons{}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-d.started:
		case err := <-done:
			t.Fatalf("early exit: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("dispatch timed out")
		}
		return done
	}
	a, b := add("A"), add("B")
	first, second, other := open(a), open(a), open(b)
	if err := h.RemoveUser(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	replacement := open(add("A"))
	if h.userContext(a) != nil {
		t.Fatal("stale handshake accepted after re-add")
	}
	for _, ch := range []<-chan error{first, second} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("revoked session still running")
		}
	}
	select {
	case <-other:
		t.Fatal("other user disconnected")
	case <-replacement:
		t.Fatal("new generation disconnected")
	default:
	}
	late := add("late")
	base := add("")
	unnamed := open(base)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-unnamed:
	case <-time.After(3 * time.Second):
		t.Fatal("unnamed base user survived shutdown")
	}
	if h.userContext(late) != nil || h.userContext(base) != nil || h.AddUser(ctx, a) == nil {
		t.Fatal("closed handler admitted a user")
	}
}
