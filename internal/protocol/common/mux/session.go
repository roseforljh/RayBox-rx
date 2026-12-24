package mux

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/roseforljh/RayBox-rx/internal/protocol/common"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/buf"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/errors"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/net"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/protocol"
	"github.com/roseforljh/RayBox-rx/internal/protocol/common/signal/done"
	"github.com/roseforljh/RayBox-rx/internal/protocol/transport/pipe"
)

type SessionManager struct {
	sync.RWMutex
	sessions map[uint16]*Session
	count    uint16
	closed   bool
}

func NewSessionManager() *SessionManager {
	return &SessionManager{
		count:    0,
		sessions: make(map[uint16]*Session, 16),
	}
}

func (m *SessionManager) Closed() bool {
	m.RLock()
	defer m.RUnlock()

	return m.closed
}

func (m *SessionManager) Size() int {
	m.RLock()
	defer m.RUnlock()

	return len(m.sessions)
}

func (m *SessionManager) Count() int {
	m.RLock()
	defer m.RUnlock()

	return int(m.count)
}

func (m *SessionManager) Allocate(Strategy *ClientStrategy, input buf.Reader, output buf.Writer) *Session {
	m.Lock()
	defer m.Unlock()

	MaxConcurrency := int(Strategy.MaxConcurrency)
	MaxConnection := uint16(Strategy.MaxConnection)

	if m.closed || (MaxConcurrency > 0 && len(m.sessions) >= MaxConcurrency) || (MaxConnection > 0 && m.count >= MaxConnection) {
		return nil
	}

	m.count++
	s := &Session{
		input:  input,
		output: output,
		ID:     m.count,
		parent: m,
		done:   done.New(),
	}
	m.sessions[s.ID] = s
	return s
}

func (m *SessionManager) Add(s *Session) bool {
	m.Lock()
	defer m.Unlock()
	return m.addLocked(s)
}

func (m *SessionManager) addLocked(s *Session) bool {
	if m.closed {
		return false
	}

	m.count++
	m.sessions[s.ID] = s
	return true
}

func (m *SessionManager) Remove(locked bool, id uint16) {
	if !locked {
		m.Lock()
		defer m.Unlock()
	}
	locked = true

	if m.closed {
		return
	}

	delete(m.sessions, id)

	/*
		if len(m.sessions) == 0 {
			m.sessions = make(map[uint16]*Session, 16)
		}
	*/
}

func (m *SessionManager) Get(id uint16) (*Session, bool) {
	m.RLock()
	defer m.RUnlock()

	if m.closed {
		return nil, false
	}

	s, found := m.sessions[id]
	return s, found
}

func (m *SessionManager) CloseIfNoSessionAndIdle(checkSize int, checkCount int) bool {
	m.Lock()
	defer m.Unlock()

	if m.closed {
		return true
	}

	if len(m.sessions) != 0 || checkSize != 0 || checkCount != int(m.count) {
		return false
	}

	m.closed = true

	m.sessions = nil
	return true
}

func (m *SessionManager) Close() error {
	m.Lock()
	defer m.Unlock()

	if m.closed {
		return nil
	}

	m.closed = true

	for _, s := range m.sessions {
		s.Close(true)
	}

	m.sessions = nil
	return nil
}

// Session represents a client connection in a Mux connection.
type Session struct {
	input        buf.Reader
	output       buf.Writer
	parent       *SessionManager
	ID           uint16
	transferType protocol.TransferType
	closed       bool
	done         *done.Instance
	XUDP         *XUDP
	readerDone   chan struct{}
}

// Close closes all resources associated with this session.
func (s *Session) Close(locked bool) error {
	if !locked {
		s.parent.Lock()
		defer s.parent.Unlock()
	}
	locked = true
	if s.closed {
		return nil
	}
	s.closed = true
	if s.done != nil {
		s.done.Close()
	}
	if s.XUDP == nil {
		common.Interrupt(s.input)
		common.Close(s.output)
	} else {
		// A reconnect must observe readerDone before reusing the pipe.
		s.input.(*pipe.Reader).ReturnAnError(io.EOF)
		XUDPManager.Lock()
		if s.XUDP.Status == Active && s.XUDP.Mux == s && XUDPManager.Map[s.XUDP.xudpKey] == s.XUDP {
			s.XUDP.Expire = time.Now().Add(time.Minute)
			s.XUDP.Status = Expiring
			s.XUDP.scheduleExpire()
			errors.LogDebug(context.Background(), "XUDP put ", s.XUDP.GlobalID)
		}
		XUDPManager.Unlock()
	}
	s.parent.Remove(locked, s.ID)
	return nil
}

// NewReader creates a buf.Reader based on the transfer type of this Session.
func (s *Session) NewReader(reader *buf.BufferedReader, dest *net.Destination) buf.Reader {
	if s.transferType == protocol.TransferTypeStream {
		return NewStreamReader(reader)
	}
	return NewPacketReader(reader, dest)
}

const (
	Initializing = 0
	Active       = 1
	Expiring     = 2
)

type xudpKey struct {
	GlobalID [8]byte
	owner    <-chan struct{}
}

type XUDP struct {
	xudpKey
	stopRevoke func() bool
	Status     uint64
	Expire     time.Time
	Mux        *Session
	timer      *time.Timer
}

func (x *XUDP) Interrupt() {
	common.Interrupt(x.Mux.input)
	common.Close(x.Mux.output)
}

// Called with the manager locked, just like scheduleExpire.
func (x *XUDP) activate(owner context.Context, s *Session) {
	x.Mux, x.Status = s, Active
	if owner == nil || x.stopRevoke != nil {
		return
	}
	x.stopRevoke = context.AfterFunc(owner, func() {
		XUDPManager.Lock()
		defer XUDPManager.Unlock()
		if XUDPManager.Map[x.xudpKey] != x {
			return
		}
		delete(XUDPManager.Map, x.xudpKey)
		if x.timer != nil {
			x.timer.Stop()
		}
		x.Interrupt()
	})
}

func (x *XUDP) scheduleExpire() {
	if x.timer != nil {
		x.timer.Stop()
	}
	x.timer = time.AfterFunc(time.Until(x.Expire), func() {
		XUDPManager.Lock()
		defer XUDPManager.Unlock()
		if XUDPManager.Map[x.xudpKey] != x || x.Status != Expiring {
			return
		}
		if remaining := time.Until(x.Expire); remaining > 0 {
			x.scheduleExpire()
			return
		}
		if x.stopRevoke != nil {
			x.stopRevoke()
		}
		x.Interrupt()
		delete(XUDPManager.Map, x.xudpKey)
		errors.LogDebug(context.Background(), "XUDP del ", x.GlobalID)
	})
}

var XUDPManager = struct {
	sync.Mutex
	Map map[xudpKey]*XUDP
}{
	Map: make(map[xudpKey]*XUDP),
}
