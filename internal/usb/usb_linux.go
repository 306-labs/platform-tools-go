//go:build linux

package usb

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// From <linux/usbdevice_fs.h>, 64-bit layout.
	ioctlBulk           = 0xc0185502
	ioctlClaimInterface = 0x8004550f
	ioctlClearHalt      = 0x80045515

	sysfsRoot      = "/sys/bus/usb/devices"
	devNodePattern = "/dev/bus/usb/%03d/%03d"
)

var devDir = regexp.MustCompile(`^\d+-\d+(\.\d+)*$`)

func attr(dir, name string) string {
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return strings.TrimSpace(string(b))
}

// List returns attached interfaces speaking the given protocol. It only reads
// the kernel's cached descriptors in sysfs and sends nothing to any device.
func List(protocol uint8) ([]Info, error) {
	entries, err := os.ReadDir(sysfsRoot)
	if err != nil {
		return nil, err
	}
	var out []Info
	for _, e := range entries {
		if !devDir.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(sysfsRoot, e.Name())
		desc, err := os.ReadFile(filepath.Join(dir, "descriptors"))
		if err != nil {
			continue
		}
		ep, ok := findInterface(desc, protocol)
		if !ok {
			continue
		}
		bus, err1 := strconv.Atoi(attr(dir, "busnum"))
		dev, err2 := strconv.Atoi(attr(dir, "devnum"))
		if err1 != nil || err2 != nil {
			continue
		}
		out = append(out, Info{
			Path: e.Name(), Bus: bus, Dev: dev,
			Serial: attr(dir, "serial"), Product: attr(dir, "product"), Manufacturer: attr(dir, "manufacturer"),
			Iface: ep.iface, EpIn: ep.in, EpOut: ep.out, MaxPacket: ep.maxPacket,
		})
	}
	return out, nil
}

// Dev is a claimed interface. One reader and one writer may use it concurrently.
type Dev struct {
	Info
	fd        int
	closeOnce sync.Once
}

func Open(info Info) (*Dev, error) {
	fd, err := unix.Open(fmt.Sprintf(devNodePattern, info.Bus, info.Dev), unix.O_RDWR|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
		return nil, ErrPermission
	case err != nil:
		return nil, err
	}
	d := &Dev{Info: info, fd: fd}
	iface := uint32(info.Iface)
	if err := d.ioctl(ioctlClaimInterface, unsafe.Pointer(&iface)); err != nil {
		unix.Close(fd)
		if errors.Is(err, unix.EBUSY) {
			return nil, ErrBusy
		}
		return nil, fmt.Errorf("claiming interface %d: %w", info.Iface, err)
	}
	// Stock adb does the same: start both pipes from a known state.
	for _, ep := range []uint8{info.EpIn, info.EpOut} {
		e := uint32(ep)
		d.ioctl(ioctlClearHalt, unsafe.Pointer(&e))
	}
	return d, nil
}

func (d *Dev) ioctl(req uintptr, arg unsafe.Pointer) error {
	_, err := d.ioctlN(req, arg)
	return err
}

func (d *Dev) ioctlN(req uintptr, arg unsafe.Pointer) (int, error) {
	for {
		n, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(d.fd), req, uintptr(arg))
		switch errno {
		case 0:
			return int(n), nil
		case unix.EINTR:
			continue
		case unix.ENODEV, unix.ESHUTDOWN:
			return 0, ErrDeviceGone
		}
		return 0, errno
	}
}

type bulkTransfer struct {
	ep      uint32
	length  uint32
	timeout uint32 // milliseconds; 0 waits forever
	_       uint32
	data    unsafe.Pointer
}

// transfer performs one bulk transfer of at most maxTransfer bytes.
func (d *Dev) transfer(ep uint8, p []byte) (int, error) {
	bt := bulkTransfer{ep: uint32(ep), length: uint32(len(p))}
	if len(p) > 0 {
		bt.data = unsafe.Pointer(&p[0])
	}
	return d.ioctlN(ioctlBulk, unsafe.Pointer(&bt))
}

// Close releases the interface. A Read blocked in the kernel only returns
// once the device sends something or is unplugged.
func (d *Dev) Close() error {
	var err error
	d.closeOnce.Do(func() { err = unix.Close(d.fd) })
	return err
}
