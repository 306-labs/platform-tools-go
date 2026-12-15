package main

import (
	"bytes"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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

func TestStageGsiSuperAndNetwork(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dev, err := fakefastboot.Start(fakefastboot.Options{MaxDownload: 1 << 20, Userspace: true})
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	addr := "tcp:" + dev.Addr()
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in"), filepath.Join(dir, "out")
	if err := os.WriteFile(in, []byte("staged bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"connect", dev.Addr()},
		{"-s", addr, "stage", in},
		{"-s", addr, "wipe-super", in},
		{"-s", addr, "get_staged", out},
		{"-s", addr, "gsi", "status"},
		{"-s", addr, "snapshot-update", "merge"},
	} {
		if code := run(args); code != 0 {
			t.Fatalf("%v: exit %d", args, code)
		}
	}
	if got, _ := os.ReadFile(out); string(got) != "staged bytes" {
		t.Fatalf("get_staged wrote %q", got)
	}
	for _, want := range []string{"update-super:super:wipe", "gsi:status", "snapshot-update:merge"} {
		if !slices.Contains(dev.Log(), want) {
			t.Fatalf("device never saw %s: %v", want, dev.Log())
		}
	}
	if !dev.SuperWiped() {
		t.Fatal("super not wiped")
	}
	if code := run([]string{"-s", addr, "gsi", "bogus"}); code != 2 {
		t.Fatalf("gsi bogus: exit %d", code)
	}

	if got := networkDevices(); !slices.Equal(got, []string{addr}) {
		t.Fatalf("after connect: %v", got)
	}
	// The one connected device is used without -s.
	if code := run([]string{"snapshot-update", "cancel"}); code != 0 || dev.Log()[len(dev.Log())-1] != "snapshot-update:cancel" {
		t.Fatalf("no -s: exit %d, device last saw %s", code, dev.Log()[len(dev.Log())-1])
	}
	if code := run([]string{"connect", "127.0.0.1:1"}); code == 0 || len(networkDevices()) != 1 {
		t.Fatalf("unreachable device recorded: exit %d, %v", code, networkDevices())
	}
	if code := run([]string{"disconnect", addr}); code != 0 || len(networkDevices()) != 0 {
		t.Fatalf("disconnect: exit %d, %v", code, networkDevices())
	}
	if code := run([]string{"disconnect", addr}); code == 0 {
		t.Fatal("disconnected a device that was not connected")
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
	errFile, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = errFile
	code := run([]string{"-s", "tcp:" + ln.Addr().String(), "set-active", "b"})
	os.Stderr = old
	errFile.Close()
	if code != 0 || dev.ActiveSlot() != "b" {
		t.Fatalf("exit %d, active slot %s", code, dev.ActiveSlot())
	}
	// A hang-up is only a device that is not there yet.
	if said, _ := os.ReadFile(errFile.Name()); !strings.Contains(string(said), "< waiting for") || strings.Contains(string(said), "EOF") {
		t.Fatalf("stderr while waiting:\n%s", said)
	}
	if n := refused.Load(); n != 4 {
		t.Fatalf("%d connections, want 4", n)
	}
}

func TestBootImage(t *testing.T) {
	dev, err := fakefastboot.Start(fakefastboot.Options{MaxDownload: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	addr := "tcp:" + dev.Addr()
	dir := t.TempDir()
	file := func(name string, n int, fill byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, bytes.Repeat([]byte{fill}, n), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	kernel, ramdisk, second, dtb := file("kernel", 5000, 'k'), file("ramdisk", 3000, 'r'), file("second", 100, 's'), file("dtb", 700, 'd')

	if code := run([]string{"-s", addr, "flash:raw", "boot", kernel, ramdisk}); code != 0 {
		t.Fatalf("flash:raw: exit %d", code)
	}
	img := dev.Partition("boot_a")
	// One 2048-byte header page, then the kernel in three pages and the ramdisk in two.
	if len(img) != 6*2048 || string(img[:8]) != "ANDROID!" || img[2048] != 'k' || img[4*2048] != 'r' {
		t.Fatalf("flash:raw wrote %d bytes starting %q", len(img), img[:min(8, len(img))])
	}
	// A finished boot image goes out unchanged.
	built := file("boot.img", 0, 0)
	os.WriteFile(built, img, 0o644)
	if code := run([]string{"-s", addr, "boot", built}); code != 0 || !bytes.Equal(dev.Staged(), img) {
		t.Fatalf("boot of a boot image: exit %d", code)
	}
	if code := run([]string{"-s", addr, "boot", built, ramdisk}); code == 0 {
		t.Fatal("boot image plus ramdisk accepted")
	}
	if code := run([]string{"-s", addr, "--header-version", "3", "boot", kernel, ramdisk, second}); code == 0 {
		t.Fatal("second stage accepted in a v3 image")
	}

	stock, err := exec.LookPath("fastboot")
	if err != nil {
		t.Skip("no stock fastboot to compare against")
	}
	for _, args := range [][]string{
		{"boot", kernel},
		{"boot", kernel, ramdisk},
		{"boot", kernel, ramdisk, second},
		{"--cmdline", "console=ttyS0 quiet", "--base", "0x80000000", "--kernel-offset", "0x10000", "--ramdisk-offset", "2000000", "--tags-offset", "0x200", "--page-size", "4096", "boot", kernel, ramdisk},
		{"--header-version", "1", "--os-version", "14.0.1", "--os-patch-level", "2024-05-01", "boot", kernel, ramdisk, second},
		{"--header-version", "2", "--dtb", dtb, "--dtb-offset", "0x2000000", "boot", kernel, ramdisk},
		{"--header-version", "3", "--os-version", "13", "--cmdline", "androidboot.x=1", "boot", kernel, ramdisk},
		{"--header-version", "4", "boot", kernel, ramdisk},
		{"--cmdline", "patched", "boot", built},
	} {
		full := append([]string{"-s", addr}, args...)
		if out, err := exec.Command(stock, full...).CombinedOutput(); err != nil {
			t.Fatalf("stock %v: %v\n%s", args, err, out)
		}
		want := dev.Staged()
		if code := run(full); code != 0 {
			t.Fatalf("%v: exit %d", args, code)
		}
		if got := dev.Staged(); !bytes.Equal(got, want) {
			for i := range min(len(got), len(want)) {
				if got[i] != want[i] {
					t.Fatalf("%v: differs from stock at byte %d (%#x, stock %#x); lengths %d and %d", args, i, got[i], want[i], len(got), len(want))
				}
			}
			t.Fatalf("%v: %d bytes, stock sent %d", args, len(got), len(want))
		}
	}
}

func TestFormat(t *testing.T) {
	if _, err := findTool("mke2fs"); err != nil {
		t.Skip(err)
	}
	const size = 8 << 20
	dev, err := fakefastboot.Start(fakefastboot.Options{MaxDownload: 1 << 20, Vars: map[string]string{
		"partition-type:userdata": "ext4",
		"partition-size:userdata": "0x800000",
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	addr := "tcp:" + dev.Addr()

	if code := run([]string{"-s", addr, "format", "misc"}); code == 0 {
		t.Fatal("formatted a raw partition")
	}
	if code := run([]string{"-s", addr, "format", "userdata"}); code != 0 {
		t.Fatalf("format: exit %d", code)
	}
	// The ext4 superblock sits 1024 bytes in, its magic 56 bytes into that.
	if got := dev.Partition("userdata"); len(got) < 2048 || got[1080] != 0x53 || got[1081] != 0xef {
		t.Fatalf("no ext4 superblock in the %d bytes written", len(got))
	}
	if fsck, err := exec.LookPath("e2fsck"); err == nil {
		img := filepath.Join(t.TempDir(), "userdata.img")
		if err := os.WriteFile(img, append(dev.Partition("userdata"), make([]byte, size-len(dev.Partition("userdata")))...), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(fsck, "-fn", img).CombinedOutput(); err != nil {
			t.Fatalf("e2fsck: %v\n%s", err, out)
		}
	}
	var sent int64
	for _, l := range dev.Log() {
		if hex, ok := strings.CutPrefix(l, "download:"); ok {
			n, _ := strconv.ParseInt(hex, 16, 64)
			sent += n
		}
	}
	if sent == 0 || sent > size/2 {
		t.Fatalf("sent %d bytes for an empty %d byte filesystem", sent, size)
	}

	if code := run([]string{"-s", addr, "format:ext4:400000", "userdata"}); code != 0 {
		t.Fatalf("stock spelling: exit %d", code)
	}
}

func TestWipeFormats(t *testing.T) {
	if _, err := findTool("mke2fs"); err != nil {
		t.Skip(err)
	}
	start := func() (*fakefastboot.Device, string) {
		dev, err := fakefastboot.Start(fakefastboot.Options{MaxDownload: 1 << 20, Vars: map[string]string{
			"partition-type:userdata": "ext4",
			"partition-size:userdata": "0x800000",
		}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(dev.Close)
		return dev, "tcp:" + dev.Addr()
	}
	check := func(dev *fakefastboot.Device, what string) {
		t.Helper()
		log := dev.Log()
		erase := slices.Index(log, "erase:userdata")
		if erase < 0 || !slices.Contains(log[erase:], "flash:userdata") {
			t.Fatalf("%s: userdata not erased then formatted: %v", what, log)
		}
		if got := dev.Partition("userdata"); len(got) < 2048 || got[1080] != 0x53 || got[1081] != 0xef {
			t.Fatalf("%s: no ext4 superblock on userdata", what)
		}
	}

	dev, addr := start()
	if code := run([]string{"-s", addr, "-w"}); code != 0 {
		t.Fatalf("-w alone: exit %d", code)
	}
	check(dev, "-w alone")
	// misc is raw: -w leaves it alone rather than erasing everything in sight.
	if slices.Contains(dev.Log(), "erase:misc") {
		t.Fatal("-w erased misc")
	}

	dev, addr = start()
	if code := run([]string{"-s", addr, "-w", "reboot", "bootloader"}); code != 0 {
		t.Fatalf("-w reboot: exit %d", code)
	}
	check(dev, "-w reboot")
	if log := dev.Log(); log[len(log)-1] != "reboot-bootloader" {
		t.Fatalf("reboot did not come last: %v", log)
	}

	dir := t.TempDir()
	for _, name := range []string{"boot.img", "system.img"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"flashall", "-w", "--force", "--skip-reboot", dir},
		{"-w", "flashall", "--force", "--skip-reboot", dir},
	} {
		dev, addr = start()
		if code := run(append([]string{"-s", addr}, args...)); code != 0 {
			t.Fatalf("%v: exit %d", args, code)
		}
		check(dev, strings.Join(args, " "))
		if log := dev.Log(); slices.Index(log, "flash:boot_a") > slices.Index(log, "erase:userdata") {
			t.Fatalf("%v: wiped before flashing: %v", args, log)
		}
	}
}

func TestWaitTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	waitInterval = 10 * time.Millisecond
	defer func() { waitInterval = time.Second }()
	start := time.Now()
	if code := run([]string{"-s", "tcp:" + ln.Addr().String(), "--wait-timeout", "100ms", "getvar", "product"}); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if d := time.Since(start); d < 100*time.Millisecond || d > 5*time.Second {
		t.Fatalf("gave up after %s", d)
	}
}
