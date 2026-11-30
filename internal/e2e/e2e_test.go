// Package e2e drives client -> server -> fake device over real sockets.
package e2e

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/306-labs/platform-tools-go/internal/auth"
	"github.com/306-labs/platform-tools-go/internal/client"
	"github.com/306-labs/platform-tools-go/internal/fakeadbd"
	"github.com/306-labs/platform-tools-go/internal/server"
)

func setup(t *testing.T, o fakeadbd.Options) (*client.Client, *fakeadbd.Device) {
	t.Helper()
	if o.Root == "" {
		o.Root = t.TempDir()
	}
	fake, err := fakeadbd.Start(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	key, err := auth.LoadOrCreate(filepath.Join(t.TempDir(), "adbkey"))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(key)
	go srv.Serve(ln)
	t.Cleanup(srv.Close)
	return &client.Client{Addr: ln.Addr().String()}, fake
}

func connect(t *testing.T, c *client.Client, fake *fakeadbd.Device) {
	t.Helper()
	msg, err := c.Connect(fake.Addr())
	if err != nil || msg != "connected to "+fake.Addr() {
		t.Fatalf("connect: %q, %v", msg, err)
	}
}

func waitState(t *testing.T, c *client.Client, state string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		devs, _ := c.Devices()
		if len(devs) == 1 && devs[0].State == state {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("device never reached state %q: %+v", state, devs)
		}
	}
}

func TestDevicesAndAuth(t *testing.T) {
	c, fake := setup(t, fakeadbd.Options{RequireAuth: true, AutoAccept: true})

	if v, err := c.ServerVersion(); err != nil || v != 41 {
		t.Fatalf("version = %d, %v", v, err)
	}
	if devs, err := c.Devices(); err != nil || len(devs) != 0 {
		t.Fatalf("devices = %v, %v", devs, err)
	}
	if _, err := c.Features(); err == nil || !strings.Contains(err.Error(), "no devices") {
		t.Fatalf("features with no device: %v", err)
	}

	// An unknown key is reported as unauthenticated until the device approves it.
	msg, err := c.Connect(fake.Addr())
	if err != nil || (msg != "failed to authenticate to "+fake.Addr() && msg != "connected to "+fake.Addr()) {
		t.Fatalf("first connect: %q, %v", msg, err)
	}
	waitState(t, c, "device")
	if _, err := c.Disconnect(fake.Addr()); err != nil {
		t.Fatal(err)
	}

	// Now the key is known, so a signature alone must be enough.
	for range 2 {
		connect(t, c, fake)
		devs, err := c.Devices()
		if err != nil || len(devs) != 1 {
			t.Fatalf("devices = %v, %v", devs, err)
		}
		d := devs[0]
		if d.Serial != fake.Addr() || d.State != "device" || d.Model != "Fake_Phone" || d.Device != "fakedev" {
			t.Fatalf("device = %+v", d)
		}
		if msg, err := c.Connect(fake.Addr()); err != nil || !strings.HasPrefix(msg, "already connected") {
			t.Fatalf("second connect: %q, %v", msg, err)
		}
		if _, err := c.Disconnect(fake.Addr()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Disconnect(fake.Addr()); err == nil {
		t.Fatal("disconnecting an unknown device succeeded")
	}

	// Serial selection, including host-serial requests where the serial has a colon.
	connect(t, c, fake)
	byName := &client.Client{Addr: c.Addr, Serial: fake.Addr()}
	if f, err := byName.Features(); err != nil || !f["shell_v2"] {
		t.Fatalf("features by serial = %v, %v", f, err)
	}
	wrong := &client.Client{Addr: c.Addr, Serial: "nope"}
	if _, err := wrong.Open("sync:"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("open on unknown serial: %v", err)
	}
	if _, err := c.Open("bogus:"); err == nil {
		t.Fatal("unknown device service opened")
	}
}

func TestUnauthorized(t *testing.T) {
	c, fake := setup(t, fakeadbd.Options{RequireAuth: true})
	msg, err := c.Connect(fake.Addr())
	if err != nil || msg != "failed to authenticate to "+fake.Addr() {
		t.Fatalf("connect: %q, %v", msg, err)
	}
	devs, _ := c.Devices()
	if len(devs) != 1 || devs[0].State != "unauthorized" {
		t.Fatalf("devices = %+v", devs)
	}
	if _, err := c.Open("sync:"); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("open on unauthorized device: %v", err)
	}
}

func TestDeviceDisappears(t *testing.T) {
	c, fake := setup(t, fakeadbd.Options{})
	connect(t, c, fake)
	fake.Close()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if devs, _ := c.Devices(); len(devs) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("device still listed after it went away")
		}
	}
}

func TestShell(t *testing.T) {
	c, fake := setup(t, fakeadbd.Options{})
	connect(t, c, fake)

	var out, errOut bytes.Buffer
	code, err := c.Shell("echo out; echo err >&2; exit 7", client.ShellOptions{Stdout: &out, Stderr: &errOut})
	if err != nil || code != 7 || out.String() != "out\n" || errOut.String() != "err\n" {
		t.Fatalf("code=%d err=%v stdout=%q stderr=%q", code, err, out.String(), errOut.String())
	}

	// Interactive shell fed from a pipe: stdin is forwarded and EOF ends it.
	out.Reset()
	code, err = c.Shell("", client.ShellOptions{Stdin: strings.NewReader("echo hi\nexit 3\n"), Stdout: &out, Stderr: &errOut})
	if err != nil || code != 3 || out.String() != "hi\n" {
		t.Fatalf("code=%d err=%v stdout=%q", code, err, out.String())
	}

	out.Reset()
	big := bytes.Repeat([]byte("x"), 2<<20)
	code, err = c.Shell("cat", client.ShellOptions{Stdin: bytes.NewReader(big), Stdout: &out, Stderr: &errOut})
	if err != nil || code != 0 || !bytes.Equal(out.Bytes(), big) {
		t.Fatalf("cat: code=%d err=%v len=%d", code, err, out.Len())
	}
}

func TestSync(t *testing.T) {
	root := t.TempDir()
	c, fake := setup(t, fakeadbd.Options{Root: root})
	connect(t, c, fake)
	s, err := c.Sync()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, err := s.Stat("/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat missing: %v", err)
	}

	data := make([]byte, 3<<20+123)
	rand.Read(data)
	mtime := time.Unix(1700000000, 0)
	var sent int64
	if err := s.Push(bytes.NewReader(data), "/sdcard/new/dir/blob.bin", 0o640, mtime, func(n int64) { sent += n }); err != nil {
		t.Fatal(err)
	}
	if sent != int64(len(data)) {
		t.Fatalf("progress reported %d of %d bytes", sent, len(data))
	}
	onDisk := filepath.Join(root, "sdcard/new/dir/blob.bin")
	got, err := os.ReadFile(onDisk)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("pushed file differs (%v)", err)
	}
	if fi, _ := os.Stat(onDisk); fi.Mode().Perm() != 0o640 || !fi.ModTime().Equal(mtime) {
		t.Fatalf("mode/mtime = %v %v", fi.Mode(), fi.ModTime())
	}
	if err := s.Push(strings.NewReader(""), "/sdcard/new/empty", 0o644, mtime, nil); err != nil {
		t.Fatal(err)
	}

	st, err := s.Stat("/sdcard/new/dir/blob.bin")
	if err != nil || st.Size != int64(len(data)) || !st.IsRegular() || !st.ModTime.Equal(mtime) {
		t.Fatalf("stat = %+v, %v", st, err)
	}
	if st, err := s.Stat("/sdcard/new"); err != nil || !st.IsDir() {
		t.Fatalf("stat dir = %+v, %v", st, err)
	}

	list, err := s.List("/sdcard/new")
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	names := map[string]client.FileInfo{}
	for _, e := range list {
		names[e.Name] = e
	}
	if !names["dir"].IsDir() || !names["empty"].IsRegular() {
		t.Fatalf("list = %+v", list)
	}

	var back bytes.Buffer
	if err := s.Pull("/sdcard/new/dir/blob.bin", &back, nil); err != nil || !bytes.Equal(back.Bytes(), data) {
		t.Fatalf("pull: %v, %d bytes", err, back.Len())
	}
	// A failed pull must report the device's error and leave the session usable.
	if err := s.Pull("/missing", &back, nil); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("pull missing: %v", err)
	}
	// Pushing onto a directory fails on the device.
	if err := s.Push(strings.NewReader("x"), "/sdcard/new/dir", 0o644, mtime, nil); err == nil {
		t.Fatal("push onto a directory succeeded")
	}
	if _, err := s.Stat("/sdcard/new/empty"); err != nil {
		t.Fatalf("session unusable after failures: %v", err)
	}
}

func TestSideload(t *testing.T) {
	c, fake := setup(t, fakeadbd.Options{Sideload: true})
	connect(t, c, fake)
	if devs, _ := c.Devices(); len(devs) != 1 || devs[0].State != "sideload" {
		t.Fatalf("devices = %+v", devs)
	}

	// Not a multiple of the block size, so the last block is short.
	pkg := make([]byte, 5*(64<<10)+4321)
	rand.Read(pkg)
	var served int64
	if err := c.Sideload(bytes.NewReader(pkg), int64(len(pkg)), func(n int64) { served = n }); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fake.Sideloaded(), pkg) {
		t.Fatal("device assembled a different package")
	}
	if sum, size := fake.SideloadSum(); sum != sha256.Sum256(pkg) || size != int64(len(pkg)) {
		t.Fatal("device hashed a different package")
	}
	if served != 2*int64(len(pkg)) {
		t.Fatalf("served %d bytes, want two passes of %d", served, len(pkg))
	}
	if _, err := c.Shell("true", client.ShellOptions{}); err == nil {
		t.Fatal("shell worked in sideload mode")
	}
}

func TestSideloadWrongModeAndReboot(t *testing.T) {
	c, fake := setup(t, fakeadbd.Options{})
	connect(t, c, fake)
	err := c.Sideload(bytes.NewReader([]byte("x")), 1, nil)
	if err == nil || !strings.Contains(err.Error(), "sideload mode") {
		t.Fatalf("sideload on a booted device: %v", err)
	}
	if err := c.Reboot("sideload"); err != nil {
		t.Fatal(err)
	}
	if o := fake.Opened(); o[len(o)-1] != "reboot:sideload" {
		t.Fatalf("opened = %v", o)
	}
}
