// Package usb talks to adb and fastboot interfaces over USB, through usbfs on
// Linux and WinUSB on Windows. Elsewhere List and Open return ErrUnsupported.
package usb

import (
	"encoding/binary"
	"errors"
)

const (
	classVendor    = 0xff
	subclassADB    = 0x42
	ProtocolADB    = 0x01
	ProtocolFastbt = 0x03

	// Must stay a multiple of every bulk max packet size (512, 1024) so a
	// split read never ends inside a packet.
	maxTransfer = 16 << 10
)

// Info describes one adb or fastboot interface found on the bus.
type Info struct {
	// Path is the sysfs port path, e.g. "1-4.2". It is stable across re-enumeration.
	Path         string
	Bus, Dev     int
	Serial       string
	Product      string
	Manufacturer string

	Iface       uint8
	EpIn, EpOut uint8
	MaxPacket   int

	// node is what Open opens on platforms where Bus and Dev do not name it.
	node string
}

type endpoints struct {
	iface, in, out uint8
	maxPacket      int
}

// findInterface walks a descriptor blob (device descriptor followed by the
// configurations) for a ff/42/<protocol> interface with bulk in and out.
func findInterface(b []byte, protocol uint8) (endpoints, bool) {
	var cur endpoints
	match, haveIn, haveOut := false, false, false
	done := func() bool { return match && haveIn && haveOut }
	for len(b) >= 2 {
		l := int(b[0])
		if l < 2 || l > len(b) {
			break
		}
		switch b[1] {
		case 4: // interface
			if done() {
				return cur, true
			}
			match, haveIn, haveOut = false, false, false
			if l >= 9 {
				match = b[3] == 0 && b[5] == classVendor && b[6] == subclassADB && b[7] == protocol
				cur = endpoints{iface: b[2]}
			}
		case 5: // endpoint
			if match && l >= 7 && b[3]&3 == 2 {
				if b[2]&0x80 != 0 {
					cur.in, haveIn = b[2], true
				} else {
					cur.out, haveOut = b[2], true
					cur.maxPacket = int(binary.LittleEndian.Uint16(b[4:]))
				}
			}
		}
		b = b[l:]
	}
	return cur, done()
}

var (
	ErrBusy        = errors.New("interface is in use by another program (is another adb server running?)")
	ErrPermission  = errors.New("no permission to open the USB device (udev rules?)")
	ErrDeviceGone  = errors.New("device disconnected")
	ErrUnsupported = errors.New("USB is not supported on this platform yet")
	errShortWrite  = errors.New("short USB write")
)

// Read performs a single IN transfer, returning when the device ends it.
func (d *Dev) Read(p []byte) (int, error) {
	return d.transfer(d.EpIn, p[:min(len(p), maxTransfer)])
}

// ReadFull fills p, which the device may deliver across several transfers.
func (d *Dev) ReadFull(p []byte) error {
	for len(p) > 0 {
		n, err := d.Read(p)
		if err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

// Write sends all of p. With zlp set, a payload ending exactly on a packet
// boundary is followed by a zero-length packet so the device sees it end.
func (d *Dev) Write(p []byte, zlp bool) error {
	needZero := zlp && d.MaxPacket > 0 && len(p)%d.MaxPacket == 0
	for len(p) > 0 {
		chunk := p[:min(len(p), maxTransfer)]
		n, err := d.transfer(d.EpOut, chunk)
		if err != nil {
			return err
		}
		if n != len(chunk) {
			return errShortWrite
		}
		p = p[n:]
	}
	if needZero {
		_, err := d.transfer(d.EpOut, nil)
		return err
	}
	return nil
}
