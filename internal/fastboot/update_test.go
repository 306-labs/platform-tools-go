package fastboot_test

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/306-labs/platform-tools-go/internal/fakefastboot"
	"github.com/306-labs/platform-tools-go/internal/fastboot"
)

const fastbootInfo = `# fastboot-info for fakeboot
version 1
flash boot
flash pvmfw
flash --apply-vbmeta vbmeta
reboot fastboot
update-super
flash product
flash system
flash --slot-other system system_other.img
if-wipe erase userdata
if-wipe erase metadata
if-wipe erase nonexistent
`

func randBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// build returns the files of a small build for the fake device.
func build() map[string][]byte {
	vbmeta := make([]byte, 4096)
	copy(vbmeta, "AVB0")
	return map[string][]byte{
		"android-info.txt":  []byte("require board=other|fakeboot\nrequire version-bootloader=1.*\nrequire partition-exists=boot\n"),
		"fastboot-info.txt": []byte(fastbootInfo),
		"boot.img":          randBytes(8192),
		"vbmeta.img":        vbmeta,
		"super_empty.img":   randBytes(4096),
		"product.img":       randBytes(3 << 20),
		"system.img":        randBytes(5 << 19),
		"system_other.img":  randBytes(4096),
	}
}

func writeDir(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func dynamicDevice(t *testing.T) (*fastboot.Conn, *fakefastboot.Device, func() (*fastboot.Conn, error)) {
	t.Helper()
	dev, err := fakefastboot.Start(fakefastboot.Options{
		MaxDownload: 1 << 20,
		Dynamic:     []string{"system", "product"},
		Vars:        map[string]string{"version-bootloader": "1.2-fake"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dev.Close)
	dial := func() (*fastboot.Conn, error) {
		tr, err := fastboot.DialTCP(dev.Addr())
		if err != nil {
			return nil, err
		}
		return fastboot.New(tr), nil
	}
	c, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	return c, dev, dial
}

func index(log []string, prefix string) int {
	return slices.IndexFunc(log, func(l string) bool { return strings.HasPrefix(l, prefix) })
}

func writes(log []string) []string {
	var out []string
	for _, l := range log {
		if !strings.HasPrefix(l, "getvar:") {
			out = append(out, l)
		}
	}
	return out
}

func TestUpdate(t *testing.T) {
	files := build()
	c, dev, dial := dynamicDevice(t)
	var msgs []string
	c, err := fastboot.Update(c, fastboot.DirPackage(writeDir(t, files)), fastboot.UpdateOptions{
		Reconnect:     dial,
		Log:           func(m string) { msgs = append(msgs, m) },
		DisableVerity: true,
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(msgs, "\n"))
	}
	c.Close()

	for part, file := range map[string]string{
		"boot_a": "boot.img", "product_a": "product.img", "system_a": "system.img", "system_b": "system_other.img",
	} {
		if !bytes.Equal(dev.Partition(part), files[file]) {
			t.Errorf("%s does not hold %s", part, file)
		}
	}
	if vb := dev.Partition("vbmeta_a"); len(vb) != 4096 || vb[123] != 1 {
		t.Errorf("vbmeta_a flags byte = %v, want 1 (verity disabled)", vb[120:124])
	}
	if dev.Partition("boot_b") != nil || dev.Partition("product_b") != nil {
		t.Error("the inactive slot was written")
	}

	log := dev.Log()
	order := []string{"flash:boot_a", "flash:vbmeta_a", "reboot-fastboot", "update-super:super",
		"resize-logical-partition:product_a:0", "resize-logical-partition:system_a:0", "resize-logical-partition:system_b:0",
		"resize-logical-partition:product_a:3145728", "flash:product_a", "flash:system_a", "flash:system_b", "reboot"}
	last := -1
	for _, want := range order {
		i := slices.Index(log, want)
		if i <= last {
			t.Fatalf("%q missing or out of order in:\n%s", want, strings.Join(writes(log), "\n"))
		}
		last = i
	}
	if index(log, "erase:") >= 0 || dev.SuperWiped() || dev.ActiveSlot() != "a" || writes(log)[0] != "set_active:a" {
		t.Fatalf("wiped or switched slot without being asked:\n%s", strings.Join(writes(log), "\n"))
	}
	if !slices.Contains(msgs, "not in the package, skipped: pvmfw.img") {
		t.Errorf("no note about the missing optional image: %v", msgs)
	}
}

func TestUpdateWipeSlotAndZip(t *testing.T) {
	files := build()
	delete(files, "fastboot-info.txt") // exercise the built-in image order

	zipPath := filepath.Join(t.TempDir(), "update.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	for name, data := range files {
		method := zip.Deflate
		if name == "product.img" {
			method = zip.Store
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: method})
		if err != nil {
			t.Fatal(err)
		}
		w.Write(data)
	}
	zw.Close()
	zf.Close()

	tmp := t.TempDir()
	pkg, closer, err := fastboot.ZipPackage(zipPath, tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()

	c, dev, dial := dynamicDevice(t)
	c, err = fastboot.Update(c, pkg, fastboot.UpdateOptions{Reconnect: dial, Slot: "b", Wipe: true, WipeSuper: true, SkipReboot: true, SkipSecondary: true})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()

	for part, file := range map[string]string{"boot_b": "boot.img", "product_b": "product.img", "system_b": "system.img"} {
		if !bytes.Equal(dev.Partition(part), files[file]) {
			t.Errorf("%s does not hold %s", part, file)
		}
	}
	if dev.Partition("boot_a") != nil || dev.Partition("system_a") != nil {
		t.Error("slot a was written")
	}
	log := dev.Log()
	if dev.ActiveSlot() != "b" || !dev.SuperWiped() {
		t.Errorf("active slot %s, super wiped %v", dev.ActiveSlot(), dev.SuperWiped())
	}
	if index(log, "erase:userdata") < 0 || index(log, "erase:metadata") < 0 || index(log, "erase:cache") >= 0 {
		t.Errorf("wipe erased the wrong things:\n%s", strings.Join(writes(log), "\n"))
	}
	if log[len(log)-1] == "reboot" {
		t.Error("rebooted despite SkipReboot")
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("%d unpacked images left behind", len(left))
	}
}

func TestUpdateRefusals(t *testing.T) {
	noWrites := func(t *testing.T, dev *fakefastboot.Device) {
		t.Helper()
		if w := writes(dev.Log()); len(w) != 0 {
			t.Fatalf("device was sent commands: %v", w)
		}
	}
	run := func(t *testing.T, files map[string][]byte, o fastboot.UpdateOptions) (error, *fakefastboot.Device, []string) {
		t.Helper()
		c, dev, dial := dynamicDevice(t)
		var msgs []string
		o.Reconnect, o.Log = dial, func(m string) { msgs = append(msgs, m) }
		c, err := fastboot.Update(c, fastboot.DirPackage(writeDir(t, files)), o)
		c.Close()
		return err, dev, msgs
	}

	t.Run("wrong device", func(t *testing.T) {
		files := build()
		files["android-info.txt"] = []byte("require board=redfin\n")
		err, dev, _ := run(t, files, fastboot.UpdateOptions{})
		if err == nil || !strings.Contains(err.Error(), "redfin") {
			t.Fatalf("err = %v", err)
		}
		noWrites(t, dev)
	})
	t.Run("old bootloader", func(t *testing.T) {
		files := build()
		files["android-info.txt"] = []byte("require board=fakeboot\nrequire version-bootloader=2.0|2.1\n")
		err, dev, _ := run(t, files, fastboot.UpdateOptions{})
		if err == nil || !strings.Contains(err.Error(), "version-bootloader") {
			t.Fatalf("err = %v", err)
		}
		noWrites(t, dev)
	})
	t.Run("no android-info", func(t *testing.T) {
		files := build()
		delete(files, "android-info.txt")
		err, dev, _ := run(t, files, fastboot.UpdateOptions{})
		if err == nil {
			t.Fatal("flashed a package that could not be checked")
		}
		noWrites(t, dev)
	})
	t.Run("no boot image", func(t *testing.T) {
		files := build()
		delete(files, "boot.img")
		err, dev, _ := run(t, files, fastboot.UpdateOptions{})
		if err == nil || !strings.Contains(err.Error(), "boot.img") {
			t.Fatalf("err = %v", err)
		}
		noWrites(t, dev)
	})
	t.Run("bad fastboot-info", func(t *testing.T) {
		files := build()
		files["fastboot-info.txt"] = []byte("version 1\nflash boot\nformat userdata\n")
		err, dev, _ := run(t, files, fastboot.UpdateOptions{})
		if err == nil || !strings.Contains(err.Error(), "line 3") {
			t.Fatalf("err = %v", err)
		}
		noWrites(t, dev)
	})
	t.Run("dry run", func(t *testing.T) {
		err, dev, msgs := run(t, build(), fastboot.UpdateOptions{DryRun: true, Wipe: true})
		if err != nil {
			t.Fatal(err)
		}
		noWrites(t, dev)
		text := strings.Join(msgs, "\n")
		for _, want := range []string{"flash boot from boot.img", "update-super", "erase userdata", "reboot"} {
			if !strings.Contains(text, want) {
				t.Errorf("dry run does not mention %q:\n%s", want, text)
			}
		}
	})
	t.Run("force", func(t *testing.T) {
		files := build()
		files["android-info.txt"] = []byte("require board=redfin\n")
		if err, _, _ := run(t, files, fastboot.UpdateOptions{Force: true}); err != nil {
			t.Fatal(err)
		}
	})
}
