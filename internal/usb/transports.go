package usb

import (
	"fmt"
	"io"
	"sync"

	"github.com/306-labs/platform-tools-go/internal/wire"
)

type adbTransport struct {
	d  *Dev
	mu sync.Mutex
}

// ADB frames adb packets over USB: the header and the payload travel as separate transfers.
func ADB(d *Dev) wire.Transport { return &adbTransport{d: d} }

func (t *adbTransport) ReadPacket() (wire.Packet, error) {
	var h [wire.HeaderLen]byte
	if err := t.d.ReadFull(h[:]); err != nil {
		return wire.Packet{}, err
	}
	p, n, _, err := wire.ParseHeader(h[:])
	if err != nil {
		return p, err
	}
	if n > 0 {
		p.Data = make([]byte, n)
		if err := t.d.ReadFull(p.Data); err != nil {
			return p, err
		}
	}
	return p, nil
}

func (t *adbTransport) WritePacket(p wire.Packet) error {
	h := wire.Header(p)
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.d.Write(h[:], true); err != nil {
		return err
	}
	if len(p.Data) == 0 {
		return nil
	}
	return t.d.Write(p.Data, true)
}

func (t *adbTransport) Close() error { return t.d.Close() }

// Fastboot adapts a device to the fastboot transport: every command and
// response is one transfer.
type Fastboot struct{ D *Dev }

func (f Fastboot) Send(b []byte) error { return f.D.Write(b, false) }

func (f Fastboot) Recv() ([]byte, error) {
	buf := make([]byte, 4096)
	n, err := f.D.Read(buf)
	return buf[:n], err
}

func (f Fastboot) SendData(r io.Reader, size int64, progress func(int64)) error {
	buf := make([]byte, 1<<20)
	var sent int64
	for sent < size {
		n, err := io.ReadFull(r, buf[:min(int64(len(buf)), size-sent)])
		if n > 0 {
			if werr := f.D.Write(buf[:n], false); werr != nil {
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

func (f Fastboot) RecvData(w io.Writer, size int64, progress func(int64)) error {
	buf := make([]byte, maxTransfer)
	for got := int64(0); got < size; {
		// Never ask for more than is left: the next transfer is the OKAY.
		n, err := f.D.Read(buf[:min(int64(len(buf)), size-got)])
		if err != nil {
			return fmt.Errorf("data ended after %d of %d bytes: %w", got, size, err)
		}
		if _, err := w.Write(buf[:n]); err != nil {
			return err
		}
		got += int64(n)
		if progress != nil {
			progress(int64(n))
		}
	}
	return nil
}

func (f Fastboot) Close() error { return f.D.Close() }
