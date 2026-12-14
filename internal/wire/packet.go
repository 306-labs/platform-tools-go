// Package wire implements the ADB device protocol: packets and stream multiplexing.
package wire

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
)

const (
	CmdCNXN uint32 = 0x4e584e43
	CmdAUTH uint32 = 0x48545541
	CmdOPEN uint32 = 0x4e45504f
	CmdOKAY uint32 = 0x59414b4f
	CmdCLSE uint32 = 0x45534c43
	CmdWRTE uint32 = 0x45545257
	CmdSTLS uint32 = 0x534c5453
)

const (
	// 0x01000001 is the first version where peers skip payload checksums.
	Version    = 0x01000001
	MaxPayload = 1 << 20
	HeaderLen  = 24
	// TLSVersion is the arg0 of an STLS packet.
	TLSVersion = 0x01000000
)

const (
	AuthToken     = 1
	AuthSignature = 2
	AuthPublicKey = 3
)

type Packet struct {
	Cmd, Arg0, Arg1 uint32
	Data            []byte
}

func CmdName(c uint32) string {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], c)
	return string(b[:])
}

func checksum(b []byte) uint32 {
	var s uint32
	for _, c := range b {
		s += uint32(c)
	}
	return s
}

func AppendPacket(dst []byte, p Packet) []byte {
	h := Header(p)
	return append(append(dst, h[:]...), p.Data...)
}

// Header encodes just the 24-byte header for p.
func Header(p Packet) (h [HeaderLen]byte) {
	le := binary.LittleEndian
	le.PutUint32(h[0:], p.Cmd)
	le.PutUint32(h[4:], p.Arg0)
	le.PutUint32(h[8:], p.Arg1)
	le.PutUint32(h[12:], uint32(len(p.Data)))
	le.PutUint32(h[16:], checksum(p.Data))
	le.PutUint32(h[20:], p.Cmd^0xffffffff)
	return h
}

// ParseHeader decodes a 24-byte header, returning the payload length and checksum.
func ParseHeader(h []byte) (p Packet, n int, sum uint32, err error) {
	le := binary.LittleEndian
	p.Cmd = le.Uint32(h[0:])
	p.Arg0 = le.Uint32(h[4:])
	p.Arg1 = le.Uint32(h[8:])
	n = int(le.Uint32(h[12:]))
	sum = le.Uint32(h[16:])
	if le.Uint32(h[20:]) != p.Cmd^0xffffffff {
		return p, 0, 0, fmt.Errorf("adb: bad packet magic (cmd %#x)", p.Cmd)
	}
	if n > MaxPayload {
		return p, 0, 0, fmt.Errorf("adb: %s payload too large (%d bytes)", CmdName(p.Cmd), n)
	}
	return p, n, sum, nil
}

// Transport moves whole packets. WritePacket must be safe for concurrent use.
type Transport interface {
	ReadPacket() (Packet, error)
	WritePacket(Packet) error
	Close() error
}

type streamTransport struct {
	c  io.ReadWriteCloser
	r  *bufio.Reader
	mu sync.Mutex
}

// NewStreamTransport frames packets over a byte stream such as a TCP connection.
func NewStreamTransport(c io.ReadWriteCloser) Transport {
	return &streamTransport{c: c, r: bufio.NewReaderSize(c, 64<<10)}
}

func (t *streamTransport) ReadPacket() (Packet, error) {
	var h [HeaderLen]byte
	if _, err := io.ReadFull(t.r, h[:]); err != nil {
		return Packet{}, err
	}
	p, n, sum, err := ParseHeader(h[:])
	if err != nil {
		return p, err
	}
	if n > 0 {
		p.Data = make([]byte, n)
		if _, err := io.ReadFull(t.r, p.Data); err != nil {
			return p, err
		}
	}
	// Peers that negotiated Version >= 0x01000001 send 0 instead of a checksum.
	if sum != 0 && sum != checksum(p.Data) {
		return p, fmt.Errorf("adb: %s checksum mismatch", CmdName(p.Cmd))
	}
	return p, nil
}

func (t *streamTransport) WritePacket(p Packet) error {
	buf := AppendPacket(make([]byte, 0, HeaderLen+len(p.Data)), p)
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err := t.c.Write(buf)
	return err
}

func (t *streamTransport) Close() error { return t.c.Close() }

// TLSUpgrader is a transport that can switch to TLS in place, which is how
// wireless debugging connections continue after the STLS exchange.
type TLSUpgrader interface {
	// UpgradeTLS runs a handshake as client or server and carries on over it.
	// No packet may be in flight when it is called.
	UpgradeTLS(cfg *tls.Config, server bool) (tls.ConnectionState, error)
}

// prefixConn reads bytes that were already taken off the connection first.
type prefixConn struct {
	net.Conn
	r io.Reader
}

func (c *prefixConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func (t *streamTransport) UpgradeTLS(cfg *tls.Config, server bool) (tls.ConnectionState, error) {
	nc, ok := t.c.(net.Conn)
	if !ok {
		return tls.ConnectionState{}, errors.New("adb: transport cannot carry TLS")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// The peer's ClientHello can arrive in the same read as its STLS packet.
	if n := t.r.Buffered(); n != 0 {
		early, _ := t.r.Peek(n)
		nc = &prefixConn{Conn: nc, r: io.MultiReader(bytes.NewReader(bytes.Clone(early)), nc)}
	}
	var tc *tls.Conn
	if server {
		tc = tls.Server(nc, cfg)
	} else {
		tc = tls.Client(nc, cfg)
	}
	if err := tc.Handshake(); err != nil {
		return tls.ConnectionState{}, err
	}
	t.c = tc
	t.r = bufio.NewReaderSize(tc, 64<<10)
	return tc.ConnectionState(), nil
}
