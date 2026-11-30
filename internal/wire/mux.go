package wire

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
)

var ErrClosed = errors.New("adb: connection closed")

// Acceptor decides whether to serve an incoming OPEN. Returning nil refuses it.
type Acceptor func(service string) func(*Stream)

// Mux multiplexes streams over an already-handshaken Transport.
type Mux struct {
	t          Transport
	maxPayload int
	accept     Acceptor

	mu      sync.Mutex
	streams map[uint32]*Stream
	nextID  uint32
	err     error
	done    chan struct{}
}

func NewMux(t Transport, maxPayload int, accept Acceptor) *Mux {
	m := &Mux{
		t:          t,
		maxPayload: maxPayload,
		accept:     accept,
		streams:    map[uint32]*Stream{},
		done:       make(chan struct{}),
	}
	go m.readLoop()
	return m
}

func (m *Mux) Done() <-chan struct{} { return m.done }

func (m *Mux) Err() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.err
}

func (m *Mux) Close() error {
	m.fail(ErrClosed)
	return nil
}

func (m *Mux) fail(err error) {
	m.mu.Lock()
	if m.err != nil {
		m.mu.Unlock()
		return
	}
	m.err = err
	streams := make([]*Stream, 0, len(m.streams))
	for _, s := range m.streams {
		streams = append(streams, s)
	}
	close(m.done)
	m.mu.Unlock()
	for _, s := range streams {
		s.shutdown()
	}
	m.t.Close()
}

func (m *Mux) newStream() (*Stream, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return nil, m.err
	}
	m.nextID++
	s := &Stream{
		m:      m,
		local:  m.nextID,
		in:     make(chan []byte, 1),
		ack:    make(chan struct{}, 1),
		closed: make(chan struct{}),
	}
	m.streams[s.local] = s
	return s, nil
}

func (m *Mux) lookup(id uint32) *Stream {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.streams[id]
}

// Open starts a service on the peer and waits for it to be accepted.
func (m *Mux) Open(service string) (*Stream, error) {
	s, err := m.newStream()
	if err != nil {
		return nil, err
	}
	if err := m.t.WritePacket(Packet{CmdOPEN, s.local, 0, []byte(service + "\x00")}); err != nil {
		s.shutdown()
		return nil, err
	}
	select {
	case <-s.ack:
		s.ack <- struct{}{}
		return s, nil
	case <-s.closed:
		if err := m.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("device refused service %q", service)
	}
}

func (m *Mux) readLoop() {
	for {
		p, err := m.t.ReadPacket()
		if err != nil {
			m.fail(err)
			return
		}
		// For every stream packet arg0 is the sender's id and arg1 the receiver's.
		switch p.Cmd {
		case CmdOPEN:
			var h func(*Stream)
			if m.accept != nil && p.Arg0 != 0 {
				h = m.accept(strings.TrimRight(string(p.Data), "\x00"))
			}
			if h == nil {
				m.t.WritePacket(Packet{CmdCLSE, 0, p.Arg0, nil})
				continue
			}
			s, err := m.newStream()
			if err != nil {
				return
			}
			s.remote.Store(p.Arg0)
			s.ack <- struct{}{}
			m.t.WritePacket(Packet{CmdOKAY, s.local, p.Arg0, nil})
			go h(s)
		case CmdOKAY:
			s := m.lookup(p.Arg1)
			if s == nil {
				continue
			}
			s.remote.CompareAndSwap(0, p.Arg0)
			select {
			case s.ack <- struct{}{}:
			default:
			}
		case CmdWRTE:
			s := m.lookup(p.Arg1)
			if s == nil {
				m.t.WritePacket(Packet{CmdCLSE, p.Arg1, p.Arg0, nil})
				continue
			}
			select {
			case s.in <- p.Data:
			default:
				m.fail(errors.New("adb: peer sent WRTE before previous one was acknowledged"))
				return
			}
		case CmdCLSE:
			if s := m.lookup(p.Arg1); s != nil {
				s.shutdown()
			}
		}
	}
}

// Stream is one bidirectional service connection. Reads and writes may run
// concurrently with each other, but not with themselves.
type Stream struct {
	m      *Mux
	local  uint32
	remote atomic.Uint32

	// The peer may not send another WRTE until we OKAY the last one, so one slot is enough.
	in  chan []byte
	buf []byte
	// Holds a token whenever the peer is ready for our next WRTE.
	ack chan struct{}

	closed    chan struct{}
	closeOnce sync.Once
	wmu       sync.Mutex
}

func (s *Stream) shutdown() {
	s.m.mu.Lock()
	delete(s.m.streams, s.local)
	s.m.mu.Unlock()
	s.closeOnce.Do(func() { close(s.closed) })
}

func (s *Stream) take(d []byte) {
	s.buf = d
	select {
	case <-s.closed:
	default:
		s.m.t.WritePacket(Packet{CmdOKAY, s.local, s.remote.Load(), nil})
	}
}

func (s *Stream) Read(b []byte) (int, error) {
	for len(s.buf) == 0 {
		select {
		case d := <-s.in:
			s.take(d)
		case <-s.closed:
			// Data delivered just before the close is still pending.
			select {
			case d := <-s.in:
				s.take(d)
			default:
				if err := s.m.Err(); err != nil && err != ErrClosed {
					return 0, err
				}
				return 0, io.EOF
			}
		}
	}
	n := copy(b, s.buf)
	s.buf = s.buf[n:]
	return n, nil
}

func (s *Stream) Write(b []byte) (int, error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	n := 0
	for len(b) > 0 {
		select {
		case <-s.ack:
		case <-s.closed:
			return n, io.ErrClosedPipe
		}
		chunk := b[:min(len(b), s.m.maxPayload)]
		if err := s.m.t.WritePacket(Packet{CmdWRTE, s.local, s.remote.Load(), chunk}); err != nil {
			return n, err
		}
		n += len(chunk)
		b = b[len(chunk):]
	}
	return n, nil
}

func (s *Stream) Close() error {
	select {
	case <-s.closed:
		return nil
	default:
	}
	if r := s.remote.Load(); r != 0 {
		s.m.t.WritePacket(Packet{CmdCLSE, s.local, r, nil})
	}
	s.shutdown()
	return nil
}
