package wire

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"testing"
)

func TestPacketEncoding(t *testing.T) {
	got := AppendPacket(nil, Packet{CmdOPEN, 1, 0, []byte("sync:\x00")})
	// OPEN, local-id 1, remote-id 0, length 6, checksum 0x1f7, magic ^OPEN, payload.
	want, _ := hex.DecodeString("4f50454e" + "01000000" + "00000000" + "06000000" + "f7010000" + "b0afbab1" + "73796e633a00")
	if !bytes.Equal(got, want) {
		t.Fatalf("got  %x\nwant %x", got, want)
	}
	p, n, sum, err := ParseHeader(got)
	if err != nil || p.Cmd != CmdOPEN || p.Arg0 != 1 || n != 6 || sum != 0x1f7 {
		t.Fatalf("ParseHeader = %+v %d %#x %v", p, n, sum, err)
	}
	got[20] ^= 1
	if _, _, _, err := ParseHeader(got); err == nil {
		t.Fatal("bad magic accepted")
	}
}

func pair(t *testing.T, accept Acceptor, maxPayload int) *Mux {
	a, b := net.Pipe()
	host := NewMux(NewStreamTransport(a), maxPayload, nil)
	dev := NewMux(NewStreamTransport(b), maxPayload, accept)
	t.Cleanup(func() { host.Close(); dev.Close() })
	return host
}

func TestMuxEchoLarge(t *testing.T) {
	host := pair(t, func(service string) func(*Stream) {
		if service != "echo:" {
			return nil
		}
		return func(s *Stream) { io.Copy(s, s); s.Close() }
	}, 4096)

	if _, err := host.Open("nope:"); err == nil {
		t.Fatal("refused service opened")
	}

	// Several streams at once, each far larger than one payload.
	done := make(chan error, 4)
	for range 4 {
		go func() {
			s, err := host.Open("echo:")
			if err != nil {
				done <- err
				return
			}
			defer s.Close()
			data := make([]byte, 300_000)
			rand.Read(data)
			go s.Write(data)
			got := make([]byte, len(data))
			if _, err := io.ReadFull(s, got); err != nil {
				done <- err
				return
			}
			if !bytes.Equal(got, data) {
				done <- io.ErrUnexpectedEOF
				return
			}
			done <- nil
		}()
	}
	for range 4 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestMuxCloseDeliversPendingData(t *testing.T) {
	host := pair(t, func(string) func(*Stream) {
		return func(s *Stream) { s.Write([]byte("bye")); s.Close() }
	}, MaxPayload)
	s, err := host.Open("x:")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(s)
	if err != nil || string(got) != "bye" {
		t.Fatalf("got %q, %v", got, err)
	}
}
