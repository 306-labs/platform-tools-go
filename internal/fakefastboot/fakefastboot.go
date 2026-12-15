// Package fakefastboot is a minimal bootloader stand-in speaking fastboot over TCP.
package fakefastboot

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/306-labs/platform-tools-go/internal/fastboot"
	"github.com/306-labs/platform-tools-go/internal/sparse"
)

const partitionSize = 64 << 20

var (
	slotted   = []string{"boot", "system", "vendor_boot"}
	unslotted = []string{"userdata", "misc"}
)

type Options struct {
	MaxDownload int64
	// Userspace makes the device act as fastbootd: logical partitions and fetch.
	Userspace bool
	// Dynamic models a device with a super partition: it starts in the
	// bootloader knowing only physical partitions, "reboot-fastboot" moves it
	// to fastbootd, and update-super creates these logical partitions.
	Dynamic []string
	// Vars overrides or adds getvar values.
	Vars map[string]string
	// OnCommand is called with each command as it arrives.
	OnCommand func(cmd string)
	// OnFlash is called with the partition's full contents after each flash.
	OnFlash func(partition string, contents []byte)
}

type Device struct {
	o  Options
	ln net.Listener

	mu    sync.Mutex
	parts map[string][]byte
	// logical holds the current size of each logical partition.
	logical map[string]int64
	active  string
	// staged is the last download; like device memory it outlives a connection.
	staged []byte
	// userspace is whether the device is currently in fastbootd.
	userspace bool
	superWipe bool
	log       []string
	conns     map[net.Conn]struct{}
}

func Start(o Options) (*Device, error) {
	if o.MaxDownload == 0 {
		o.MaxDownload = 256 << 20
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	d := &Device{o: o, ln: ln, parts: map[string][]byte{}, active: "a", conns: map[net.Conn]struct{}{}, userspace: o.Userspace}
	for _, p := range slotted {
		if p == "system" && o.Dynamic != nil {
			continue
		}
		d.parts[p+"_a"], d.parts[p+"_b"] = nil, nil
	}
	for _, p := range unslotted {
		d.parts[p] = nil
	}
	if o.Dynamic != nil {
		for _, p := range []string{"vbmeta", "dtbo"} {
			d.parts[p+"_a"], d.parts[p+"_b"] = nil, nil
		}
		d.parts["metadata"], d.parts["super"] = nil, nil
	}
	d.logical = map[string]int64{}
	if o.Userspace {
		for _, p := range []string{"product_a", "product_b"} {
			d.parts[p], d.logical[p] = nil, 0
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			d.mu.Lock()
			d.conns[c] = struct{}{}
			d.mu.Unlock()
			go d.serve(c)
		}
	}()
	return d, nil
}

func (d *Device) Addr() string { return d.ln.Addr().String() }

func (d *Device) Close() {
	d.ln.Close()
	d.mu.Lock()
	defer d.mu.Unlock()
	for c := range d.conns {
		c.Close()
	}
}

func (d *Device) Partition(name string) []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	return bytes.Clone(d.parts[name])
}

// SuperWiped reports whether update-super was ever sent with the wipe flag.
func (d *Device) SuperWiped() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.superWipe
}

// Staged returns the last download.
func (d *Device) Staged() []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	return bytes.Clone(d.staged)
}

func (d *Device) ActiveSlot() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.active
}

// Log returns every command received so far.
func (d *Device) Log() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.log...)
}

func (d *Device) vars() map[string]string {
	v := map[string]string{
		"version":           "0.4",
		"product":           "fakeboot",
		"serialno":          "FAKE0001",
		"max-download-size": fmt.Sprintf("0x%08x", d.o.MaxDownload),
		"slot-count":        "2",
		"current-slot":      d.active,
		"unlocked":          "yes",
		"is-userspace":      "no",
	}
	if d.userspace {
		v["is-userspace"] = "yes"
		v["super-partition-name"] = "super"
		v["max-fetch-size"] = fmt.Sprintf("0x%x", d.o.MaxDownload)
		v["snapshot-update-status"] = "none"
	}
	for p := range d.parts {
		if base, ok := strings.CutSuffix(p, "_a"); ok {
			v["has-slot:"+base] = "yes"
		} else if !strings.HasSuffix(p, "_b") {
			v["has-slot:"+p] = "no"
		}
	}
	for p := range d.parts {
		v["partition-size:"+p] = fmt.Sprintf("0x%x", d.size(p))
		v["partition-type:"+p] = "raw"
		if d.userspace {
			_, logical := d.logical[p]
			v["is-logical:"+p] = map[bool]string{true: "yes", false: "no"}[logical]
		}
	}
	for k, val := range d.o.Vars {
		v[k] = val
	}
	return v
}

func (d *Device) size(part string) int64 {
	if n, ok := d.logical[part]; ok {
		return n
	}
	return partitionSize
}

type growBuf struct{ b []byte }

func (g *growBuf) WriteAt(p []byte, off int64) (int, error) {
	if end := int(off) + len(p); end > len(g.b) {
		g.b = append(g.b, make([]byte, end-len(g.b))...)
	}
	return copy(g.b[off:], p), nil
}

func (d *Device) flash(part string, staged []byte) error {
	if _, ok := d.parts[part]; !ok {
		return fmt.Errorf("partition %s does not exist", part)
	}
	if staged == nil {
		return fmt.Errorf("no image downloaded")
	}
	r := bytes.NewReader(staged)
	if !sparse.IsSparse(r) {
		if int64(len(staged)) > d.size(part) {
			return fmt.Errorf("image larger than partition")
		}
		d.parts[part] = bytes.Clone(staged)
		return nil
	}
	im, err := sparse.Parse(r, int64(len(staged)))
	if err != nil {
		return err
	}
	if int64(im.TotalBlocks)*int64(im.BlockSize) > d.size(part) {
		return fmt.Errorf("image larger than partition")
	}
	g := &growBuf{d.parts[part]}
	if err := im.Unsparse(g); err != nil {
		return err
	}
	d.parts[part] = g.b
	return nil
}

func (d *Device) serve(nc net.Conn) {
	defer func() {
		nc.Close()
		d.mu.Lock()
		delete(d.conns, nc)
		d.mu.Unlock()
	}()
	t := fastboot.NewTCP(nc)
	if t.Handshake() != nil {
		return
	}
	reply := func(kind, msg string) { t.Send([]byte(kind + msg)) }
	result := func(err error) {
		if err != nil {
			reply("FAIL", err.Error())
		} else {
			reply("OKAY", "")
		}
	}
	for {
		msg, err := t.Recv()
		if err != nil {
			return
		}
		cmd := string(msg)
		name, arg, _ := strings.Cut(cmd, ":")
		if d.o.OnCommand != nil {
			d.o.OnCommand(cmd)
		}
		d.mu.Lock()
		d.log = append(d.log, cmd)
		vars := d.vars()
		userspace := d.userspace
		staged := d.staged
		d.mu.Unlock()

		switch {
		case name == "getvar" && arg == "all":
			keys := make([]string, 0, len(vars))
			for k := range vars {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				reply("INFO", k+":"+vars[k])
			}
			reply("OKAY", "")
		case name == "getvar":
			if v, ok := vars[arg]; ok {
				reply("OKAY", v)
			} else {
				reply("FAIL", "unknown variable")
			}
		case name == "download":
			size, err := strconv.ParseUint(arg, 16, 32)
			if err != nil || int64(size) > d.o.MaxDownload {
				reply("FAIL", "data too large")
				continue
			}
			reply("DATA", fmt.Sprintf("%08x", size))
			staged = make([]byte, size)
			if _, err := io.ReadFull(t, staged); err != nil {
				return
			}
			d.mu.Lock()
			d.staged = staged
			d.mu.Unlock()
			reply("OKAY", "")
		case name == "flash":
			d.mu.Lock()
			err := d.flash(arg, staged)
			contents := bytes.Clone(d.parts[arg])
			d.mu.Unlock()
			if err == nil && d.o.OnFlash != nil {
				d.o.OnFlash(arg, contents)
			}
			result(err)
		case name == "erase":
			d.mu.Lock()
			_, ok := d.parts[arg]
			if ok {
				d.parts[arg] = nil
			}
			d.mu.Unlock()
			if !ok {
				reply("FAIL", "partition "+arg+" does not exist")
			} else {
				reply("INFO", "erasing "+arg)
				reply("OKAY", "")
			}
		case userspace && strings.HasSuffix(name, "-logical-partition"):
			pname, sizeStr, _ := strings.Cut(arg, ":")
			size, _ := strconv.ParseInt(sizeStr, 10, 64)
			d.mu.Lock()
			_, exists := d.logical[pname]
			var err error
			switch {
			case name == "create-logical-partition" && exists:
				err = fmt.Errorf("partition %s already exists", pname)
			case name != "create-logical-partition" && !exists:
				err = fmt.Errorf("partition %s does not exist", pname)
			case name == "delete-logical-partition":
				delete(d.logical, pname)
				delete(d.parts, pname)
			default:
				d.logical[pname] = size
				if int64(len(d.parts[pname])) > size {
					d.parts[pname] = d.parts[pname][:size]
				} else if !exists {
					d.parts[pname] = nil
				}
			}
			d.mu.Unlock()
			result(err)
		case userspace && name == "fetch":
			f := strings.Split(arg, ":")
			d.mu.Lock()
			data, ok := d.parts[f[0]]
			total := d.size(f[0])
			d.mu.Unlock()
			var off, n int64
			if len(f) == 3 {
				off, _ = strconv.ParseInt(strings.TrimPrefix(f[1], "0x"), 16, 64)
				n, _ = strconv.ParseInt(strings.TrimPrefix(f[2], "0x"), 16, 64)
			}
			if !ok || len(f) != 3 || n <= 0 || off+n > total || n > d.o.MaxDownload {
				reply("FAIL", "bad fetch request")
				continue
			}
			full := make([]byte, total)
			copy(full, data)
			reply("DATA", fmt.Sprintf("%08x", n))
			if t.SendData(bytes.NewReader(full[off:off+n]), n, nil) != nil {
				return
			}
			reply("OKAY", "")
		case name == "set_active":
			if arg != "a" && arg != "b" {
				reply("FAIL", "invalid slot")
				continue
			}
			d.mu.Lock()
			d.active = arg
			d.mu.Unlock()
			reply("OKAY", "")
		case cmd == "boot":
			if staged == nil {
				reply("FAIL", "no image downloaded")
			} else {
				reply("OKAY", "")
			}
		case name == "update-super":
			_, wipe := strings.CutSuffix(arg, ":wipe")
			switch {
			case !userspace:
				reply("FAIL", "unknown command")
			case staged == nil:
				reply("FAIL", "no super metadata downloaded")
			default:
				d.mu.Lock()
				d.superWipe = d.superWipe || wipe
				for _, p := range d.o.Dynamic {
					for _, slot := range []string{"_a", "_b"} {
						if _, ok := d.logical[p+slot]; !ok || wipe {
							d.parts[p+slot], d.logical[p+slot] = nil, 0
						}
					}
				}
				d.mu.Unlock()
				reply("OKAY", "")
			}
		case cmd == "snapshot-update:cancel", userspace && cmd == "snapshot-update:merge":
			reply("OKAY", "")
		case cmd == "upload":
			if staged == nil {
				reply("FAIL", "nothing staged")
				continue
			}
			reply("DATA", fmt.Sprintf("%08x", len(staged)))
			if t.SendData(bytes.NewReader(staged), int64(len(staged)), nil) != nil {
				return
			}
			reply("OKAY", "")
		case userspace && name == "gsi":
			reply("INFO", "gsi "+arg)
			reply("OKAY", "")
		case d.o.Dynamic != nil && (cmd == "reboot-fastboot" || cmd == "reboot-bootloader"):
			reply("OKAY", "")
			d.mu.Lock()
			d.userspace = cmd == "reboot-fastboot"
			d.mu.Unlock()
			// A reboot drops the connection.
			return
		case cmd == "continue", strings.HasPrefix(cmd, "reboot"):
			reply("OKAY", "")
		case strings.HasPrefix(cmd, "oem "):
			reply("INFO", "oem command: "+cmd[4:])
			reply("OKAY", "")
		case strings.HasPrefix(cmd, "flashing "):
			reply("OKAY", "")
		default:
			reply("FAIL", "unknown command")
		}
	}
}
