package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/306-labs/platform-tools-go/internal/fastboot"
)

// bootFlags are the options for building a boot image from a bare kernel.
// Stock takes them before the command, so they are registered there too.
type bootFlags struct {
	o   fastboot.BootImage
	dtb string
}

func (b *bootFlags) register(fs *flag.FlagSet) {
	hex := func(dst *uint32) func(string) error {
		return func(s string) error {
			n, err := strconv.ParseUint(strings.TrimPrefix(s, "0x"), 16, 32)
			*dst = uint32(n)
			return err
		}
	}
	fs.StringVar(&b.o.Cmdline, "cmdline", b.o.Cmdline, "")
	fs.StringVar(&b.dtb, "dtb", b.dtb, "")
	fs.Func("base", "", hex(&b.o.Base))
	fs.Func("kernel-offset", "", hex(&b.o.KernelOffset))
	fs.Func("ramdisk-offset", "", hex(&b.o.RamdiskOffset))
	fs.Func("tags-offset", "", hex(&b.o.TagsOffset))
	fs.Func("dtb-offset", "", func(s string) error {
		n, err := strconv.ParseUint(strings.TrimPrefix(s, "0x"), 16, 64)
		b.o.DTBOffset = n
		return err
	})
	fs.Func("page-size", "", func(s string) error {
		n, err := strconv.ParseUint(s, 0, 32)
		b.o.PageSize = uint32(n)
		return err
	})
	fs.Func("header-version", "", func(s string) error {
		n, err := strconv.ParseUint(s, 0, 32)
		b.o.HeaderVersion = uint32(n)
		return err
	})
	// os_version packs A.B.C into the top 21 bits, 7 each, and the patch
	// level's year-2000 and month into the low 11.
	fs.Func("os-version", "", func(s string) error {
		var v [3]uint64
		f := strings.Split(s, ".")
		if len(f) > 3 {
			return errors.New("expected A[.B[.C]]")
		}
		for i, p := range f {
			n, err := strconv.ParseUint(p, 10, 32)
			if err != nil || n > 0x7f {
				return errors.New("expected A[.B[.C]], each at most 127")
			}
			v[i] = n
		}
		b.o.OSVersion = b.o.OSVersion&(1<<11-1) | uint32(v[0]<<25|v[1]<<18|v[2]<<11)
		return nil
	})
	fs.Func("os-patch-level", "", func(s string) error {
		var y, m, d uint32
		if n, _ := fmt.Sscanf(s, "%d-%d-%d", &y, &m, &d); n != 3 || y < 2000 || y >= 2128 || m < 1 || m > 12 {
			return errors.New("expected YYYY-MM-DD")
		}
		b.o.OSVersion = b.o.OSVersion&^(1<<11-1) | (y-2000)<<4 | m
		return nil
	})
}

const bootUsage = "[options] <kernel|boot.img> [ramdisk [second]]"

// bootable returns the image to send: the file itself when it is already a
// boot image, else one built around it.
func (b *bootFlags) bootable(files []string) ([]byte, error) {
	read := func(i int) ([]byte, error) {
		if i >= len(files) {
			return nil, nil
		}
		return os.ReadFile(files[i])
	}
	kernel, err := read(0)
	if err != nil {
		return nil, err
	}
	// Stock's check: nothing shorter than a v3 header can be either kind.
	if len(kernel) < 1580 {
		return nil, fmt.Errorf("%s is too short to be a kernel or a boot image", files[0])
	}
	if fastboot.IsBootImage(kernel) {
		if len(files) > 1 {
			return nil, errors.New("cannot take a boot image and a ramdisk")
		}
		if b.o.Cmdline != "" {
			return kernel, fastboot.SetBootCmdline(kernel, b.o.Cmdline)
		}
		return kernel, nil
	}
	ramdisk, err := read(1)
	if err != nil {
		return nil, err
	}
	second, err := read(2)
	if err != nil {
		return nil, err
	}
	var dtb []byte
	if b.dtb != "" {
		if dtb, err = os.ReadFile(b.dtb); err != nil {
			return nil, err
		}
	}
	return b.o.Build(kernel, ramdisk, second, dtb)
}
