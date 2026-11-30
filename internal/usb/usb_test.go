//go:build linux

package usb

import (
	"os"
	"testing"
)

// A phone-like descriptor set: MTP interface first, then adb with SuperSpeed
// companion descriptors between the endpoints.
var phone = []byte{
	18, 1, 0x20, 0x03, 0, 0, 0, 9, 0xd1, 0x18, 0xe7, 0x4e, 0x40, 0x04, 1, 2, 3, 1, // device
	9, 2, 0, 0, 2, 1, 0, 0x80, 0xfa, // configuration
	9, 4, 0, 0, 3, 0xff, 0xff, 0x00, 4, // interface 0: MTP
	7, 5, 0x81, 2, 0x00, 0x04, 0, 6, 0x30, 0, 0, 0, 0,
	7, 5, 0x01, 2, 0x00, 0x04, 0, 6, 0x30, 0, 0, 0, 0,
	7, 5, 0x82, 3, 0x1c, 0x00, 6, 6, 0x30, 0, 0, 0x1c, 0,
	9, 4, 1, 0, 2, 0xff, 0x42, 0x01, 5, // interface 1: adb
	7, 5, 0x02, 2, 0x00, 0x04, 0, 6, 0x30, 0, 0, 0, 0,
	7, 5, 0x83, 2, 0x00, 0x04, 0, 6, 0x30, 0, 0, 0, 0,
}

func TestFindInterface(t *testing.T) {
	ep, ok := findInterface(phone, ProtocolADB)
	if !ok || ep.iface != 1 || ep.in != 0x83 || ep.out != 0x02 || ep.maxPacket != 1024 {
		t.Fatalf("adb interface = %+v, %v", ep, ok)
	}
	if _, ok := findInterface(phone, ProtocolFastbt); ok {
		t.Fatal("found a fastboot interface on an adb-only device")
	}
	// adb as the first interface, and truncated or garbage input.
	if ep, ok := findInterface(phone[18+9+9+3*13:], ProtocolADB); !ok || ep.iface != 1 {
		t.Fatalf("adb-first = %+v, %v", ep, ok)
	}
	for _, b := range [][]byte{nil, {1}, {0, 4}, {9, 4, 1}, phone[:len(phone)-13]} {
		if _, ok := findInterface(b, ProtocolADB); ok {
			t.Fatalf("matched malformed descriptors % x", b)
		}
	}
	// A vendor interface with the right class but only an interrupt endpoint.
	odd := []byte{9, 4, 0, 0, 1, 0xff, 0x42, 0x01, 0, 7, 5, 0x81, 3, 8, 0, 1}
	if _, ok := findInterface(odd, ProtocolADB); ok {
		t.Fatal("matched an interface without bulk endpoints")
	}
}

// Reads sysfs only. Run with PTGO_USB_LIST=1 to see what the scanner finds on this machine.
func TestListReal(t *testing.T) {
	if os.Getenv("PTGO_USB_LIST") == "" {
		t.Skip("set PTGO_USB_LIST=1 to list real devices")
	}
	for name, proto := range map[string]uint8{"adb": ProtocolADB, "fastboot": ProtocolFastbt} {
		infos, err := List(proto)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s interfaces: %d", name, len(infos))
		for _, i := range infos {
			t.Logf("  %s bus %d dev %d %q %q iface %d in %#x out %#x maxpacket %d",
				i.Path, i.Bus, i.Dev, i.Manufacturer, i.Product, i.Iface, i.EpIn, i.EpOut, i.MaxPacket)
		}
	}
}
