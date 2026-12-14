package main

import (
	"slices"
	"testing"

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
