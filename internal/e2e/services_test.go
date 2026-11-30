package e2e

import (
	"fmt"
	"io"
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

// echoServer answers every connection with "<prefix>" followed by what it reads.
func echoServer(t *testing.T, prefix string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.WriteString(c, prefix)
				io.Copy(c, c)
			}()
		}
	}()
	return fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
}

func roundTrip(t *testing.T, port, prefix string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	io.WriteString(c, "ping")
	buf := make([]byte, len(prefix)+4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != prefix+"ping" {
		t.Fatalf("got %q, %v", buf, err)
	}
}

func TestWaitFor(t *testing.T) {
	c, fake := setup(t, fakeadbd.Options{})
	if err := c.WaitFor("device", 50*time.Millisecond); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("wait with no device: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- c.WaitFor("device", 5*time.Second) }()
	time.Sleep(20 * time.Millisecond)
	connect(t, c, fake)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := c.WaitFor("any", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := c.WaitFor("recovery", 50*time.Millisecond); err == nil {
		t.Fatal("device is not in recovery")
	}
	go func() { done <- c.WaitFor("disconnect", 5*time.Second) }()
	time.Sleep(20 * time.Millisecond)
	c.Disconnect(fake.Addr())
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := c.WaitFor("bogus", time.Second); err == nil {
		t.Fatal("bogus state accepted")
	}
}

func TestForward(t *testing.T) {
	c, fake := setup(t, fakeadbd.Options{})
	connect(t, c, fake)
	target := echoServer(t, "dev:")

	port, err := c.Forward("tcp:0", "tcp:"+target, false)
	if err != nil || port == "" {
		t.Fatalf("forward: %q, %v", port, err)
	}
	roundTrip(t, port, "dev:")
	roundTrip(t, port, "dev:")

	list, err := c.Forwards()
	if err != nil || len(list) != 1 || list[0].Local != "tcp:"+port || list[0].Remote != "tcp:"+target || list[0].Serial != fake.Addr() {
		t.Fatalf("list: %+v, %v", list, err)
	}
	if _, err := c.Forward("tcp:"+port, "tcp:1", true); err == nil {
		t.Fatal("norebind replaced a listener")
	}
	// Rebinding points the same port somewhere else.
	other := echoServer(t, "other:")
	if _, err := c.Forward("tcp:"+port, "tcp:"+other, false); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, port, "other:")

	if err := c.RemoveForward("tcp:" + port); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveForward("tcp:" + port); err == nil {
		t.Fatal("removing twice succeeded")
	}
	if _, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 200*time.Millisecond); err == nil {
		t.Fatal("listener still open after remove")
	}

	// Listeners die with their device.
	port, _ = c.Forward("tcp:0", "tcp:"+target, false)
	c.Disconnect(fake.Addr())
	if list, _ := c.Forwards(); len(list) != 0 {
		t.Fatalf("forwards outlived the device: %+v", list)
	}
	if _, err := c.Forward("tcp:0", "tcp:1", false); err == nil {
		t.Fatal("forward without a device succeeded")
	}
	if _, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 200*time.Millisecond); err == nil {
		t.Fatal("listener still open after disconnect")
	}
}

func TestReverse(t *testing.T) {
	c, fake := setup(t, fakeadbd.Options{})
	connect(t, c, fake)
	target := echoServer(t, "host:")
	secret := echoServer(t, "secret:")

	port, err := c.Reverse("tcp:0", "tcp:"+target, false)
	if err != nil || port == "" {
		t.Fatalf("reverse: %q, %v", port, err)
	}
	roundTrip(t, port, "host:")

	list, err := c.Reverses()
	if err != nil || len(list) != 1 || list[0].Remote != "tcp:"+port || list[0].Local != "tcp:"+target {
		t.Fatalf("list: %+v, %v", list, err)
	}

	// A device may only reach host sockets it was pointed at.
	if _, err := fake.OpenToHost("tcp:" + secret); err == nil {
		t.Fatal("device opened a host port that was never reverse-forwarded")
	}
	if st, err := fake.OpenToHost("tcp:" + target); err != nil {
		t.Fatalf("device could not open the forwarded port: %v", err)
	} else {
		st.Close()
	}

	if err := c.RemoveReverse("tcp:" + port); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.OpenToHost("tcp:" + target); err == nil {
		t.Fatal("host port still reachable after the reverse was removed")
	}
	if err := c.RemoveReverse("tcp:" + port); err == nil {
		t.Fatal("removing twice succeeded")
	}
}

// A stand-in for Android's "cmd package": checks the byte count it is fed.
const fakeCmd = `#!/bin/sh
[ "$1" = package ] || exit 1
shift
case "$1" in
install)
	[ "$4" = "-r" ] || { echo "Failure [missing flag: $*]"; exit 1; }
	n=$(head -c "$3" | wc -c)
	[ "$n" -eq "$3" ] && echo "Success" || echo "Failure [short read $n]";;
install-create) echo "Success: created install session [42]";;
install-write)
	n=$(head -c "$3" | wc -c)
	echo "$4 $5 $n" >> "$FAKE_PM_LOG"
	[ "$5" = "1_bad.apk" ] && { echo "Failure [INSTALL_FAILED_INVALID_APK]"; exit 1; }
	echo "Success: streamed $n bytes";;
install-commit) echo "commit $2" >> "$FAKE_PM_LOG"; echo "Success";;
install-abandon) echo "abandon $2" >> "$FAKE_PM_LOG"; echo "Success";;
esac
`

func TestInstall(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "cmd"), []byte(fakeCmd), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(bin, "log")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_PM_LOG", log)

	c, fake := setup(t, fakeadbd.Options{})
	connect(t, c, fake)
	dir := t.TempDir()
	mk := func(name string, size int) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	base, split, bad := mk("base.apk", 300_000), mk("split.apk", 70_000), mk("bad.apk", 10)

	var sent int64
	if err := c.Install([]string{base}, []string{"-r"}, func(n int64) { sent += n }); err != nil || sent != 300_000 {
		t.Fatalf("install: %v (sent %d)", err, sent)
	}
	if err := c.Install([]string{base}, nil, nil); err == nil || !strings.Contains(err.Error(), "missing flag") {
		t.Fatalf("failure message not passed on: %v", err)
	}

	if err := c.Install([]string{base, split}, nil, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(log)
	if want := "42 0_base.apk 300000\n42 1_split.apk 70000\ncommit 42\n"; string(got) != want {
		t.Fatalf("split install log:\n%s", got)
	}

	os.Remove(log)
	err := c.Install([]string{base, bad}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "INSTALL_FAILED_INVALID_APK") {
		t.Fatalf("bad split: %v", err)
	}
	got, _ = os.ReadFile(log)
	if !strings.HasSuffix(string(got), "abandon 42\n") {
		t.Fatalf("session not abandoned:\n%s", got)
	}

	if err := c.Install([]string{filepath.Join(dir, "missing.apk")}, nil, nil); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestWirelessTLS(t *testing.T) {
	fake, err := fakeadbd.Start(fakeadbd.Options{Root: t.TempDir(), TLS: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	key, err := auth.Generate()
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
	c := &client.Client{Addr: ln.Addr().String()}

	msg, err := c.Connect(fake.Addr())
	if err != nil || !strings.Contains(msg, "pair first") {
		t.Fatalf("unknown key: %q, %v", msg, err)
	}
	if devs, _ := c.Devices(); len(devs) != 0 {
		t.Fatalf("rejected device still listed: %+v", devs)
	}

	fake.Authorize(key.RSAPublic())
	connect(t, c, fake)
	var out strings.Builder
	code, err := c.Shell("echo over-tls", client.ShellOptions{Stdout: &out, Stderr: &out})
	if err != nil || code != 0 || out.String() != "over-tls\n" {
		t.Fatalf("shell over TLS: %q, %d, %v", out.String(), code, err)
	}
}
