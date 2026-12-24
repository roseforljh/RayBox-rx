package hysteria

import "testing"

func TestFragUDPMessageFragCountBoundary(t *testing.T) {
	msg := &UDPMessage{PacketID: 1, FragCount: 1, Addr: "a.example:443", Data: make([]byte, 255*10)}
	frags := FragUDPMessage(msg, 10+msg.HeaderSize())
	if len(frags) != 255 {
		t.Fatalf("got %d fragments, want 255", len(frags))
	}
	for i, frag := range frags {
		if frag.FragID != uint8(i) || frag.FragCount != 255 {
			t.Fatalf("frag %d: got FragID=%d FragCount=%d", i, frag.FragID, frag.FragCount)
		}
	}
	if got := len(frags[254].Data); got != 10 {
		t.Fatalf("last fragment size: got %d, want 10", got)
	}

	msg.Data = make([]byte, 256*10)
	if frags := FragUDPMessage(msg, 10+msg.HeaderSize()); frags != nil {
		t.Fatalf("got %d fragments, want nil", len(frags))
	}
}
