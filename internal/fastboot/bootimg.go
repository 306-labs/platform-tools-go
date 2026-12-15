package fastboot

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// Field offsets of the Android boot image headers (bootimg.h).
const (
	bootMagic = "ANDROID!"

	bootV0Cmdline    = 64
	bootV0CmdlineLen = 512
	bootV1Size       = 1648
	bootV2Size       = 1660

	bootV3Cmdline    = 44
	bootV3CmdlineLen = 1536
	bootV3Size       = 1580
	bootV3Page       = 4096

	bootHeaderVersion = 40 // the same offset in every header version
)

// BootImage describes the header of a boot image built from a bare kernel.
// The offsets are added to Base.
type BootImage struct {
	Base                                                  uint32
	KernelOffset, RamdiskOffset, SecondOffset, TagsOffset uint32
	DTBOffset                                             uint64
	PageSize                                              uint32
	HeaderVersion                                         uint32
	// OSVersion is the packed version and patch level field.
	OSVersion uint32
	Cmdline   string
}

// DefaultBootImage holds stock fastboot's defaults.
func DefaultBootImage() BootImage {
	return BootImage{
		Base:          0x10000000,
		KernelOffset:  0x00008000,
		RamdiskOffset: 0x01000000,
		SecondOffset:  0x00f00000,
		TagsOffset:    0x00000100,
		DTBOffset:     0x01100000,
		PageSize:      2048,
	}
}

// IsBootImage reports whether b already starts with a boot image header.
func IsBootImage(b []byte) bool { return bytes.HasPrefix(b, []byte(bootMagic)) }

// SetBootCmdline overwrites the kernel command line of a boot image in place.
func SetBootCmdline(img []byte, cmdline string) error {
	if !IsBootImage(img) || len(img) < bootV3Size {
		return errors.New("not a boot image")
	}
	off, max := bootV0Cmdline, bootV0CmdlineLen
	if binary.LittleEndian.Uint32(img[bootHeaderVersion:]) >= 3 {
		off, max = bootV3Cmdline, bootV3CmdlineLen
	}
	if len(cmdline) >= max {
		return fmt.Errorf("command line too large: %d bytes", len(cmdline))
	}
	// Like stock's strcpy: the old tail past the new terminator stays.
	copy(img[off:], cmdline)
	img[off+len(cmdline)] = 0
	return nil
}

// Build lays out a boot image the way stock fastboot does, byte for byte.
func (o BootImage) Build(kernel, ramdisk, second, dtb []byte) ([]byte, error) {
	le := binary.LittleEndian
	align := func(n int, page int) int { return (n + page - 1) / page * page }
	var out []byte
	if o.HeaderVersion >= 3 {
		if len(second) != 0 || len(dtb) != 0 {
			return nil, fmt.Errorf("a second stage bootloader and dtb are not supported in a v%d boot image", o.HeaderVersion)
		}
		k := align(len(kernel), bootV3Page)
		out = make([]byte, bootV3Page+k+align(len(ramdisk), bootV3Page))
		copy(out, bootMagic)
		le.PutUint32(out[8:], uint32(len(kernel)))
		le.PutUint32(out[12:], uint32(len(ramdisk)))
		le.PutUint32(out[16:], o.OSVersion)
		// Stock writes the v3 size for v4 too.
		le.PutUint32(out[20:], bootV3Size)
		le.PutUint32(out[bootHeaderVersion:], o.HeaderVersion)
		copy(out[bootV3Page:], kernel)
		copy(out[bootV3Page+k:], ramdisk)
	} else {
		page := int(o.PageSize)
		if page < 2048 || page&(page-1) != 0 {
			return nil, fmt.Errorf("page size %d is not a power of two of at least 2048", page)
		}
		if len(dtb) != 0 && o.HeaderVersion != 2 {
			return nil, fmt.Errorf("a dtb is not supported in a v%d boot image", o.HeaderVersion)
		}
		k, r, s := align(len(kernel), page), align(len(ramdisk), page), align(len(second), page)
		out = make([]byte, align(bootV1Size, page)+k+r+s+align(len(dtb), page))
		copy(out, bootMagic)
		le.PutUint32(out[8:], uint32(len(kernel)))
		le.PutUint32(out[12:], o.Base+o.KernelOffset)
		le.PutUint32(out[16:], uint32(len(ramdisk)))
		le.PutUint32(out[20:], o.Base+o.RamdiskOffset)
		le.PutUint32(out[24:], uint32(len(second)))
		le.PutUint32(out[28:], o.Base+o.SecondOffset)
		le.PutUint32(out[32:], o.Base+o.TagsOffset)
		le.PutUint32(out[36:], o.PageSize)
		le.PutUint32(out[bootHeaderVersion:], o.HeaderVersion)
		le.PutUint32(out[44:], o.OSVersion)
		// Stock copies a whole v2 header whatever the version, so older
		// ones carry the dtb address too, without the base added.
		le.PutUint64(out[1652:], o.DTBOffset)
		switch o.HeaderVersion {
		case 1:
			le.PutUint32(out[1644:], bootV1Size)
		case 2:
			le.PutUint32(out[1644:], bootV2Size)
			le.PutUint32(out[1648:], uint32(len(dtb)))
			le.PutUint64(out[1652:], o.DTBOffset+uint64(o.Base))
		}
		copy(out[page:], kernel)
		copy(out[page+k:], ramdisk)
		copy(out[page+k+r:], second)
		copy(out[page+k+r+s:], dtb)
	}
	if o.Cmdline != "" {
		if err := SetBootCmdline(out, o.Cmdline); err != nil {
			return nil, err
		}
	}
	return out, nil
}
