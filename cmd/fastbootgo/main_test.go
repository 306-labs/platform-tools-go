package main

import (
	"io"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/306-labs/platform-tools-go/internal/fakefastboot"
)

func TestSetActive(t *testing.T) {
	dev, err := fakefastboot.Start(fakefastboot.Options{MaxDownload: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	fb := func(args ...string) int {
		return run(append([]string{"-s", "tcp:" + dev.Addr()}, args...))
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"set_active", "b"}, "b"},
		{[]string{"set-active", "other"}, "a"},
		{[]string{"--set-active=b"}, "b"},
		{[]string{"-aa"}, "a"},
		{[]string{"-a"}, "a"},
		{[]string{"getvar", "product", "--set-active=other"}, "b"},
		{[]string{"--set-active", "erase", "--slot", "a", "boot"}, "a"},
	} {
		if code := fb(tc.args...); code != 0 || dev.ActiveSlot() != tc.want {
			t.Fatalf("%v: exit %d, active slot %s, want %s", tc.args, code, dev.ActiveSlot(), tc.want)
		}
	}

	if code := fb("--set-active=c"); code == 0 || dev.ActiveSlot() != "a" {
		t.Fatalf("slot c: exit %d, active slot %s", code, dev.ActiveSlot())
	}
	if code := fb("--set-active=b", "reboot", "bootloader"); code != 0 {
		t.Fatalf("reboot: exit %d", code)
	}
	log := dev.Log()
	if i := slices.Index(log, "set_active:b"); i < 0 || !slices.Contains(log[i:], "reboot-bootloader") {
		t.Fatalf("slot not switched before the reboot: %v", log[max(0, len(log)-4):])
	}
}

func TestStockSpellings(t *testing.T) {
	dev, err := fakefastboot.Start(fakefastboot.Options{MaxDownload: 1 << 20, Userspace: true})
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"create-logical-partition", "odm_a", "4096"}, "create-logical-partition:odm_a:4096"},
		{[]string{"resize-logical-partition", "odm_a", "8192"}, "resize-logical-partition:odm_a:8192"},
		{[]string{"delete-logical-partition", "odm_a"}, "delete-logical-partition:odm_a"},
		{[]string{"reboot-recovery"}, "reboot-recovery"},
		{[]string{"reboot-fastboot"}, "reboot-fastboot"},
		{[]string{"reboot-bootloader"}, "reboot-bootloader"},
	} {
		code := run(append([]string{"-s", "tcp:" + dev.Addr()}, tc.args...))
		if log := dev.Log(); code != 0 || !slices.Contains(log, tc.want) {
			t.Fatalf("%v: exit %d, device saw %v", tc.args, code, log)
		}
	}
}

// A bridge with no device behind it accepts and hangs up; the command has to
// wait for the device instead of failing on the handshake.
func TestWaitsForDevice(t *testing.T) {
	dev, err := fakefastboot.Start(fakefastboot.Options{MaxDownload: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var refused atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if refused.Add(1) <= 3 {
				c.Close()
				continue
			}
			up, err := net.Dial("tcp", dev.Addr())
			if err != nil {
				c.Close()
				continue
			}
			go func() { io.Copy(up, c); up.Close() }()
			go func() { io.Copy(c, up); c.Close() }()
		}
	}()

	waitInterval = 10 * time.Millisecond
	defer func() { waitInterval = time.Second }()
	if code := run([]string{"-s", "tcp:" + ln.Addr().String(), "set-active", "b"}); code != 0 || dev.ActiveSlot() != "b" {
		t.Fatalf("exit %d, active slot %s", code, dev.ActiveSlot())
	}
	if n := refused.Load(); n != 4 {
		t.Fatalf("%d connections, want 4", n)
	}
}
