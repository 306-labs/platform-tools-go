package fastboot_test

import (
	"bytes"
	"crypto/rand"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/306-labs/platform-tools-go/internal/fakefastboot"
	"github.com/306-labs/platform-tools-go/internal/fastboot"
	"github.com/306-labs/platform-tools-go/internal/sparse"
)

func setup(t *testing.T, maxDownload int64) (*fastboot.Conn, *fakefastboot.Device) {
	t.Helper()
	dev, err := fakefastboot.Start(fakefastboot.Options{MaxDownload: maxDownload})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dev.Close)
	tr, err := fastboot.DialTCP(dev.Addr())
	if err != nil {
		t.Fatal(err)
	}
	c := fastboot.New(tr)
	t.Cleanup(func() { c.Close() })
	return c, dev
}

func TestCommands(t *testing.T) {
	c, dev := setup(t, 1<<20)
	var info []string
	c.Info = func(s string) { info = append(info, s) }

	if v, err := c.GetVar("product"); err != nil || v != "fakeboot" {
		t.Fatalf("product = %q, %v", v, err)
	}
	if n, err := c.MaxDownloadSize(); err != nil || n != 1<<20 {
		t.Fatalf("max download = %d, %v", n, err)
	}
	if _, err := c.GetVar("nope"); err == nil || err.Error() != "remote: unknown variable" {
		t.Fatalf("unknown var: %v", err)
	}
	if _, err := c.GetVar("all"); err != nil || !slices.Contains(info, "product:fakeboot") {
		t.Fatalf("getvar all: %v, %v", info, err)
	}

	for in, want := range map[string]string{"boot": "boot_a", "misc": "misc"} {
		if got, err := c.Partitions(in, ""); err != nil || len(got) != 1 || got[0] != want {
			t.Fatalf("Partitions(%s) = %v, %v", in, got, err)
		}
	}
	if got, _ := c.Partitions("boot", "other"); len(got) != 1 || got[0] != "boot_b" {
		t.Fatalf("other slot = %v", got)
	}
	if got, _ := c.Partitions("boot", "all"); !slices.Equal(got, []string{"boot_a", "boot_b"}) {
		t.Fatalf("all slots = %v", got)
	}
	if _, err := c.Partitions("boot", "c"); err == nil {
		t.Fatal("slot c accepted")
	}
	if _, err := c.Partitions("misc", "b"); err == nil {
		t.Fatal("slot accepted for unslotted partition")
	}

	if s, err := c.SetActive("other"); err != nil || s != "b" || dev.ActiveSlot() != "b" {
		t.Fatalf("set active: %q %v (device %q)", s, err, dev.ActiveSlot())
	}
	if got, _ := c.Partitions("boot", ""); got[0] != "boot_b" {
		t.Fatalf("default slot after switch = %v", got)
	}

	if err := c.Erase("nope"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("erase missing: %v", err)
	}
	if _, err := c.Command("boot"); err == nil {
		t.Fatal("boot without a download succeeded")
	}
	if err := c.Download(bytes.NewReader(make([]byte, 2<<20)), 2<<20, nil); err == nil {
		t.Fatal("oversized download accepted")
	}
	// The connection must still be usable after the rejections.
	if err := c.Reboot("bootloader"); err != nil {
		t.Fatal(err)
	}
	if log := dev.Log(); log[len(log)-1] != "reboot-bootloader" {
		t.Fatalf("last command = %q", log[len(log)-1])
	}
}

func TestFlash(t *testing.T) {
	c, dev := setup(t, 1<<20)

	small := make([]byte, 300_000)
	rand.Read(small)
	var steps []fastboot.FlashStep
	var sent int64
	if err := c.FlashImage("boot_a", bytes.NewReader(small), int64(len(small)),
		func(s fastboot.FlashStep) { steps = append(steps, s) }, func(n int64) { sent += n }); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dev.Partition("boot_a"), small) || sent != int64(len(small)) || len(steps) != 3 {
		t.Fatalf("small flash: sent %d, steps %+v", sent, steps)
	}

	// Larger than max-download-size: must arrive as several sparse pieces.
	big := make([]byte, 5<<20+777)
	rand.Read(big)
	downloads := func() (n int) {
		for _, l := range dev.Log() {
			if strings.HasPrefix(l, "download:") {
				n++
			}
		}
		return
	}
	before := downloads()
	if err := c.FlashImage("system_b", bytes.NewReader(big), int64(len(big)), nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := downloads() - before; n < 6 {
		t.Fatalf("big image sent in %d downloads", n)
	}
	got := dev.Partition("system_b")
	if !bytes.Equal(got[:len(big)], big) || len(got) != 5<<20+4096 || !bytes.Equal(got[len(big):], make([]byte, 4096-777)) {
		t.Fatalf("big flash differs (partition is %d bytes)", len(got))
	}

	// An image that is already sparse and too large is re-split.
	im, _ := sparse.FromRaw(bytes.NewReader(big), int64(len(big)), 4096)
	enc, _ := io.ReadAll(im.Reader())
	if err := c.FlashImage("userdata", bytes.NewReader(enc), int64(len(enc)), nil, nil); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dev.Partition("userdata"), got) {
		t.Fatal("sparse input flash differs")
	}

	if err := c.FlashImage("nope", bytes.NewReader(small), int64(len(small)), nil, nil); err == nil {
		t.Fatal("flash to missing partition succeeded")
	}
	if err := c.Erase("boot_a"); err != nil || len(dev.Partition("boot_a")) != 0 {
		t.Fatalf("erase: %v", err)
	}
}

func setupUserspace(t *testing.T, maxDownload int64) (*fastboot.Conn, *fakefastboot.Device) {
	t.Helper()
	dev, err := fakefastboot.Start(fakefastboot.Options{MaxDownload: maxDownload, Userspace: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dev.Close)
	tr, err := fastboot.DialTCP(dev.Addr())
	if err != nil {
		t.Fatal(err)
	}
	c := fastboot.New(tr)
	t.Cleanup(func() { c.Close() })
	return c, dev
}

func TestLogicalAndFetch(t *testing.T) {
	c, dev := setupUserspace(t, 1<<20)
	if !c.Userspace() || !c.IsLogical("product_a") || c.IsLogical("boot_a") {
		t.Fatal("userspace/logical detection is wrong")
	}

	// 2.5 MiB through a 1 MiB limit: resized to the padded size, then split.
	img := make([]byte, 5<<19)
	rand.Read(img)
	if err := c.FlashImage("product_a", bytes.NewReader(img), int64(len(img)), nil, nil); err != nil {
		t.Fatal(err)
	}
	log := dev.Log()
	resize := slices.Index(log, "resize-logical-partition:product_a:2621440")
	flash := slices.Index(log, "flash:product_a")
	if resize < 0 || flash < resize {
		t.Fatalf("no resize before the flash: %v", log)
	}
	if !bytes.Equal(dev.Partition("product_a"), img) {
		t.Fatal("product_a contents differ")
	}

	// Fetch goes through the same 1 MiB limit, so it takes three rounds.
	var got bytes.Buffer
	var total, seen int64
	err := c.Fetch("product_a", &got, func(n int64) { total = n }, func(n int64) { seen += n })
	if err != nil || !bytes.Equal(got.Bytes(), img) || total != int64(len(img)) || seen != total {
		t.Fatalf("fetch: %v (%d of %d bytes, %d reported)", err, got.Len(), len(img), seen)
	}
	fetches := 0
	for _, l := range dev.Log() {
		if strings.HasPrefix(l, "fetch:product_a:") {
			fetches++
		}
	}
	if fetches != 3 {
		t.Fatalf("%d fetch rounds, want 3", fetches)
	}

	if err := c.CreateLogical("scratch", 4096); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateLogical("scratch", 4096); err == nil {
		t.Fatal("created the same partition twice")
	}
	if err := c.ResizeLogical("scratch", 8192); err != nil || !c.IsLogical("scratch") {
		t.Fatalf("resize: %v", err)
	}
	if err := c.DeleteLogical("scratch"); err != nil || c.IsLogical("scratch") {
		t.Fatalf("delete: %v", err)
	}
	if err := c.ResizeLogical("scratch", 1); err == nil {
		t.Fatal("resized a deleted partition")
	}
}

func TestBootloaderHasNoFetchOrResize(t *testing.T) {
	c, dev := setup(t, 1<<20)
	if c.Userspace() {
		t.Fatal("bootloader reported as userspace")
	}
	if err := c.Fetch("boot_a", io.Discard, nil, nil); err == nil || !strings.Contains(err.Error(), "fastbootd") {
		t.Fatalf("fetch in the bootloader: %v", err)
	}
	if err := c.FlashImage("boot_a", bytes.NewReader(make([]byte, 4096)), 4096, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, l := range dev.Log() {
		if strings.HasPrefix(l, "resize-logical-partition") {
			t.Fatalf("resize sent to a bootloader: %v", dev.Log())
		}
	}
}
