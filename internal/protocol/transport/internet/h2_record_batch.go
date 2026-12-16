package internet

import (
	"encoding/binary"
	"net"
	"time"
)

// XHTTP clients advertise 64 MiB per response. The server normally has only
// 1 MiB. Neither end waits for a threshold alone: other writes flush the
// pending pair first, and a fixed timer returns credit even if reads stop.
func NewH2ClientRecordConn(c net.Conn) net.Conn {
	return (&fullRecordConn{Conn: c, h2: &h2Batch{
		skip:  len("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"),
		limit: 8 << 20, delay: 400 * time.Millisecond,
	}}).withTLSState()
}

type h2Batch struct {
	limit            uint32
	delay            time.Duration
	header           [9]byte
	have, skip       int
	conn, stream, id uint32
	pair             [26]byte
}

// Track the outbound frame boundary, including split headers. Never interpret
// bytes inside a DATA payload as a WINDOW_UPDATE, even on a separate Write.
func (h *h2Batch) advance(b []byte) {
	for len(b) > 0 {
		n := min(h.skip, len(b))
		h.skip -= n
		b = b[n:]
		n = copy(h.header[h.have:], b)
		h.have += n
		b = b[n:]
		if h.have == len(h.header) {
			h.skip = int(binary.BigEndian.Uint32(h.header[:4]) >> 8)
			h.have = 0
		}
	}
}

const updateHeader = "\x00\x00\x04\x08\x00" // length 4, WINDOW_UPDATE, flags 0

func (h *h2Batch) pending() uint32 { return max(h.conn, h.stream) }

// The server can send connection and stream refunds in separate writes and
// different amounts. Never mix two streams, or commit a partially matched write.
func (h *h2Batch) add(b []byte) bool {
	if h.skip != 0 || h.have != 0 || len(b) == 0 || len(b)%13 != 0 {
		return false
	}
	conn, stream, id := h.conn, h.stream, h.id
	for ; len(b) > 0; b = b[13:] {
		sid := binary.BigEndian.Uint32(b[5:9])
		inc := binary.BigEndian.Uint32(b[9:13])
		if string(b[:5]) != updateHeader || sid>>31 != 0 || inc == 0 || inc > h.limit {
			return false
		}
		if sid == 0 {
			conn += inc
		} else {
			if id != 0 && id != sid {
				return false
			}
			id = sid
			stream += inc
		}
		// A write can straddle the threshold. Bound both sums well below 2^31.
		if max(conn, stream) > 2*h.limit {
			return false
		}
	}
	h.conn, h.stream, h.id = conn, stream, id
	return true
}

func (h *h2Batch) take() []byte {
	b := h.pair[:0]
	put := func(id, inc uint32) {
		if inc > 0 {
			b = append(b, updateHeader...)
			b = binary.BigEndian.AppendUint32(b, id)
			b = binary.BigEndian.AppendUint32(b, inc)
		}
	}
	put(0, h.conn)
	put(h.id, h.stream)
	h.conn, h.stream, h.id = 0, 0, 0
	return b
}
