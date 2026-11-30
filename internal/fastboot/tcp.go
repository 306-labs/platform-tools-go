package fastboot

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const (
	DefaultTCPPort = "5554"
	maxResponse    = 64 << 10
)

// TCP is the fastboot TCP transport: an "FB01" handshake, then messages
// prefixed with an 8-byte big-endian length. Both ends of a connection use it.
type TCP struct {
	c    net.Conn
	r    *bufio.Reader
	left uint64 // unread bytes of the current incoming message
}

func NewTCP(c net.Conn) *TCP { return &TCP{c: c, r: bufio.NewReaderSize(c, 64<<10)} }

func DialTCP(addr string) (*TCP, error) {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, DefaultTCPPort)
	}
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	t := NewTCP(c)
	if err := t.Handshake(); err != nil {
		c.Close()
		return nil, err
	}
	return t, nil
}

// Handshake is symmetric: each side sends "FB" plus a two-digit version.
func (t *TCP) Handshake() error {
	if _, err := t.c.Write([]byte("FB01")); err != nil {
		return err
	}
	var h [4]byte
	t.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer t.c.SetReadDeadline(time.Time{})
	if _, err := io.ReadFull(t.r, h[:]); err != nil {
		return fmt.Errorf("fastboot handshake: %w", err)
	}
	if h[0] != 'F' || h[1] != 'B' {
		return fmt.Errorf("fastboot handshake: unexpected reply %q", h[:])
	}
	return nil
}

func (t *TCP) header(n uint64) error {
	var h [8]byte
	binary.BigEndian.PutUint64(h[:], n)
	_, err := t.c.Write(h[:])
	return err
}

func (t *TCP) Send(b []byte) error {
	buf := make([]byte, 8+len(b))
	binary.BigEndian.PutUint64(buf, uint64(len(b)))
	copy(buf[8:], b)
	_, err := t.c.Write(buf)
	return err
}

func (t *TCP) next() error {
	var h [8]byte
	if _, err := io.ReadFull(t.r, h[:]); err != nil {
		return err
	}
	t.left = binary.BigEndian.Uint64(h[:])
	return nil
}

// Recv returns one whole message.
func (t *TCP) Recv() ([]byte, error) {
	if t.left != 0 {
		return nil, errors.New("previous message not fully read")
	}
	if err := t.next(); err != nil {
		return nil, err
	}
	if t.left > maxResponse {
		return nil, fmt.Errorf("oversized message (%d bytes)", t.left)
	}
	b := make([]byte, t.left)
	t.left = 0
	_, err := io.ReadFull(t.r, b)
	return b, err
}

// Read returns payload bytes, crossing message boundaries. The receiving side
// uses it for download data, which a sender may split across messages.
func (t *TCP) Read(p []byte) (int, error) {
	for t.left == 0 {
		if err := t.next(); err != nil {
			return 0, err
		}
	}
	n, err := t.r.Read(p[:min(uint64(len(p)), t.left)])
	t.left -= uint64(n)
	return n, err
}

func (t *TCP) SendData(r io.Reader, size int64, progress func(int64)) error {
	if err := t.header(uint64(size)); err != nil {
		return err
	}
	buf := make([]byte, 256<<10)
	var sent int64
	for sent < size {
		n, err := io.ReadFull(r, buf[:min(int64(len(buf)), size-sent)])
		if n > 0 {
			if _, werr := t.c.Write(buf[:n]); werr != nil {
				return werr
			}
			sent += int64(n)
			if progress != nil {
				progress(int64(n))
			}
		}
		if err != nil {
			return fmt.Errorf("image ended after %d of %d bytes: %w", sent, size, err)
		}
	}
	return nil
}

func (t *TCP) RecvData(w io.Writer, size int64, progress func(int64)) error {
	return copyData(w, t, size, progress)
}

func copyData(w io.Writer, r io.Reader, size int64, progress func(int64)) error {
	buf := make([]byte, 256<<10)
	for got := int64(0); got < size; {
		n, err := r.Read(buf[:min(int64(len(buf)), size-got)])
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
			got += int64(n)
			if progress != nil {
				progress(int64(n))
			}
		}
		if err != nil {
			return fmt.Errorf("data ended after %d of %d bytes: %w", got, size, err)
		}
	}
	return nil
}

func (t *TCP) Close() error { return t.c.Close() }
