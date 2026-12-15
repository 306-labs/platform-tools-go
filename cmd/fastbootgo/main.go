// fastbootgo talks to Android bootloaders over the fastboot protocol.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/306-labs/platform-tools-go/internal/fastboot"
	"github.com/306-labs/platform-tools-go/internal/usb"
)

const usageText = `fastbootgo - Android fastboot, reimplemented

Usage: fastbootgo [-s serial | -s tcp:<host[:port]>] [--set-active[=S]] <command> [args]

  devices                           list USB devices in fastboot mode
  getvar <name>|all                 read a bootloader variable
  flash [--slot S] <part> <image>   write an image (raw or sparse) to a partition
  erase [--slot S] <part>           erase a partition
  update [options] <update.zip>     flash a whole build from a zip
  flashall [options] [dir]          flash a whole build from a directory
                                    (default $ANDROID_PRODUCT_OUT)
  boot <image>                      boot an image without flashing it
  set-active <a|b|other>            choose the slot to boot
  reboot [bootloader|fastboot|recovery]
  continue                          continue the normal boot
  fetch [--slot S] <part> <file>    copy a partition to a file (fastbootd only)
  logical create|resize <part> <size>
  logical delete <part>             manage logical partitions (fastbootd only)
  oem <args...>                     run a vendor command
  flashing <subcommand>             unlock, lock, unlock_critical, ...
  version                           print the fastbootgo version

--slot takes a slot letter, "other" or "all"; the default is the active slot.
--set-active[=S] (or -a[S]) switches slot once the command is done, or on its own;
  with no S it activates the slot named by --slot, else the current one.
update and flashall options: --slot S, --wipe, --dry-run, --force, --skip-reboot,
  --skip-secondary, --disable-verity, --disable-verification, --tmp DIR
Deprecated stock spellings, accepted with a warning: set_active, reboot-bootloader,
  reboot-recovery, reboot-fastboot, {create,delete,resize}-logical-partition
Sizes are bytes, or take a K, M or G suffix. "reboot fastboot" enters fastbootd.
With no device in fastboot mode a command waits for one; Ctrl-C gives up.
Environment: FASTBOOT_DEVICE, then ANDROID_SERIAL, name the device when -s does not
`

// Set by the release build with -ldflags "-X main.version=...".
var version = "dev"

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	consoleInit()
	fs := flag.NewFlagSet("fastbootgo", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usageText) }
	serial := fs.String("s", envSerial(), "")
	args, active := takeSetActive(args)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	args = fs.Args()
	if len(args) == 0 {
		if active == nil {
			fs.Usage()
			return 2
		}
		args = []string{""}
	}
	if args[0] == "help" {
		fmt.Print(usageText)
		return 0
	}
	if args[0] == "version" {
		fmt.Println("fastbootgo", version)
		return 0
	}
	if err := dispatch(*serial, args[0], args[1:], active); err != nil {
		fmt.Fprintln(os.Stderr, "fastbootgo:", err)
		var u usageError
		if errors.As(err, &u) {
			return 2
		}
		return 1
	}
	return 0
}

// takeSetActive pulls stock fastboot's --set-active[=S] and -a[S] out of args.
// The slot is nil when the option is absent and "" when it names no slot.
// flag cannot parse an option whose value is optional, and stock takes the long
// form anywhere on the line.
func takeSetActive(args []string) (rest []string, slot *string) {
	global := true
	for i := 0; i < len(args); i++ {
		a := args[i]
		long := strings.TrimPrefix(a, "-")
		switch {
		case long == "-set-active":
			slot = new(string)
		case strings.HasPrefix(long, "-set-active="):
			v := strings.TrimPrefix(long, "-set-active=")
			slot = &v
		case global && strings.HasPrefix(a, "-a"):
			v := strings.TrimPrefix(a[2:], "=")
			slot = &v
		default:
			rest = append(rest, a)
			if global && (a == "-s" || a == "--s") && i+1 < len(args) {
				i++
				rest = append(rest, args[i])
			} else if !strings.HasPrefix(a, "-") {
				global = false
			}
		}
	}
	return rest, slot
}

// slotOption is the --slot value among a command's arguments.
func slotOption(args []string) string {
	for i, a := range args {
		a = strings.TrimLeft(a, "-")
		if v, ok := strings.CutPrefix(a, "slot="); ok {
			return v
		}
		if a == "slot" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

type usageError string

func (u usageError) Error() string { return "usage: fastbootgo " + string(u) }

// open connects to the chosen device. The second result reconnects to the
// same device after it has been told to reboot into another fastboot mode.
func open(serial string) (*fastboot.Conn, func() (*fastboot.Conn, error), error) {
	wrap := func(t fastboot.Transport) *fastboot.Conn {
		c := fastboot.New(t)
		c.Info = func(msg string) { fmt.Fprintln(os.Stderr, "(bootloader)", msg) }
		return c
	}
	if addr, ok := strings.CutPrefix(serial, "tcp:"); ok {
		tcp, err := waitFor(serial, func() (*fastboot.TCP, error) {
			tcp, err := fastboot.DialTCP(addr)
			if err != nil {
				err = fmt.Errorf("%w: %w", errNoDevice, err)
			}
			return tcp, err
		})
		if err != nil {
			return nil, nil, err
		}
		again := func() (*fastboot.Conn, error) {
			var err error
			for deadline := time.Now().Add(rebootTimeout); time.Now().Before(deadline); time.Sleep(time.Second) {
				var tcp *fastboot.TCP
				if tcp, err = fastboot.DialTCP(addr); err == nil {
					return wrap(tcp), nil
				}
			}
			return nil, err
		}
		return wrap(tcp), again, nil
	}
	name := serial
	if name == "" {
		name = "any device"
	}
	var info usb.Info
	waited := false
	// udev can still be setting permissions on a device that has only just
	// enumerated, so one that was waited for gets a few tries at opening.
	tries := 10
	d, err := waitFor(name, func() (*usb.Dev, error) {
		var err error
		if info, err = pickUSB(serial); err != nil {
			waited = waited || errors.Is(err, errNoDevice)
			return nil, err
		}
		d, err := usb.Open(info)
		if tries--; err != nil && waited && tries > 0 {
			err = fmt.Errorf("%w: %w", errNoDevice, err)
		}
		return d, err
	})
	if err != nil {
		return nil, nil, err
	}
	again := func() (*fastboot.Conn, error) {
		d, err := reopenUSB(info)
		if err != nil {
			return nil, err
		}
		return wrap(usb.Fastboot{D: d}), nil
	}
	return wrap(usb.Fastboot{D: d}), again, nil
}

var errNoDevice = errors.New("no fastboot device")

var waitInterval = time.Second

// waitFor retries try for as long as it reports errNoDevice. Stock fastboot
// waits the same way, with no timeout, so a command can be queued behind a
// reboot into the bootloader.
func waitFor[T any](name string, try func() (T, error)) (T, error) {
	for announced := false; ; time.Sleep(waitInterval) {
		v, err := try()
		if err == nil || !errors.Is(err, errNoDevice) {
			return v, err
		}
		if !announced {
			announced = true
			fmt.Fprintf(os.Stderr, "fastbootgo: %v\n< waiting for %s >\n", err, name)
		}
	}
}

const rebootTimeout = 2 * time.Minute

func sameDevice(a, b usb.Info) bool {
	if a.Serial != "" || b.Serial != "" {
		return a.Serial == b.Serial
	}
	return a.Path == b.Path
}

// reopenUSB waits for a device that was told to reboot to drop off the bus
// and come back, then opens it.
func reopenUSB(old usb.Info) (*usb.Dev, error) {
	find := func() (usb.Info, bool) {
		infos, _ := usb.List(usb.ProtocolFastbt)
		for _, i := range infos {
			if sameDevice(i, old) {
				return i, true
			}
		}
		return usb.Info{}, false
	}
	// The old instance can stay listed for a moment after the command returns.
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if i, ok := find(); !ok || i.Dev != old.Dev {
			break
		}
	}
	var err error = errors.New("timed out")
	for deadline := time.Now().Add(rebootTimeout); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		i, ok := find()
		if !ok {
			continue
		}
		var d *usb.Dev
		if d, err = usb.Open(i); err == nil {
			return d, nil
		}
	}
	return nil, err
}

func pickUSB(serial string) (usb.Info, error) {
	infos, err := usb.List(usb.ProtocolFastbt)
	if errors.Is(err, usb.ErrUnsupported) {
		return usb.Info{}, fmt.Errorf("%w; network devices work with -s tcp:<host[:port]>", err)
	}
	if err != nil {
		return usb.Info{}, err
	}
	var match []usb.Info
	for _, i := range infos {
		if serial == "" || i.Serial == serial {
			match = append(match, i)
		}
	}
	switch {
	case len(match) == 0 && serial != "":
		return usb.Info{}, fmt.Errorf("%w with serial %s on USB", errNoDevice, serial)
	case len(match) == 0:
		return usb.Info{}, fmt.Errorf("%w on USB (network devices need -s tcp:<host[:port]> or FASTBOOT_DEVICE)", errNoDevice)
	case len(match) > 1:
		return usb.Info{}, errors.New("more than one fastboot device; pick one with -s <serial> (see fastbootgo devices)")
	}
	return match[0], nil
}

// envSerial is the device named by the environment, in stock fastboot's order.
func envSerial() string {
	if s := os.Getenv("FASTBOOT_DEVICE"); s != "" {
		return s
	}
	return os.Getenv("ANDROID_SERIAL")
}

// networkDevices lists the tcp: addresses there is reason to show: the one the
// environment names, and those `fastboot connect` recorded in
// ~/.fastboot/devices, which is the list stock fastboot shows.
func networkDevices() []string {
	var out []string
	add := func(a string) {
		a = strings.TrimSpace(a)
		if !strings.HasPrefix(a, "tcp:") || slices.Contains(out, a) {
			return
		}
		out = append(out, a)
	}
	add(envSerial())
	if home, err := os.UserHomeDir(); err == nil {
		b, _ := os.ReadFile(filepath.Join(home, ".fastboot", "devices"))
		for _, line := range strings.Split(string(b), "\n") {
			add(line)
		}
	}
	return out
}

func devices() error {
	infos, err := usb.List(usb.ProtocolFastbt)
	network := networkDevices()
	if err != nil && (len(network) == 0 || !errors.Is(err, usb.ErrUnsupported)) {
		return err
	}
	if len(infos) == 0 && len(network) == 0 {
		fmt.Println("no fastboot devices on USB")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SERIAL\tPRODUCT\tUSB")
	for _, i := range infos {
		fmt.Fprintf(w, "%s\t%s\t%s\n", i.Serial, i.Product, i.Path)
	}
	for _, a := range network {
		// Only the handshake: a command could sit behind another client's flash.
		state := "offline"
		if t, err := fastboot.DialTCP(strings.TrimPrefix(a, "tcp:")); err == nil {
			t.Close()
			state = "network"
		}
		fmt.Fprintf(w, "%s\t\t%s\n", a, state)
	}
	return w.Flush()
}

// stockSpellings maps stock fastboot's command names to the ones used here.
var stockSpellings = map[string][]string{
	"set_active":               {"set-active"},
	"reboot-bootloader":        {"reboot", "bootloader"},
	"reboot-recovery":          {"reboot", "recovery"},
	"reboot-fastboot":          {"reboot", "fastboot"},
	"create-logical-partition": {"logical", "create"},
	"delete-logical-partition": {"logical", "delete"},
	"resize-logical-partition": {"logical", "resize"},
}

func dispatch(serial, cmd string, args []string, active *string) error {
	if to, ok := stockSpellings[cmd]; ok {
		fmt.Fprintf(os.Stderr, "fastbootgo: %s is deprecated and will be removed; use %s\n", cmd, strings.Join(to, " "))
		cmd, args = to[0], append(to[1:len(to):len(to)], args...)
	}
	switch cmd {
	case "devices":
		return devices()
	case "":
	case "getvar", "flash", "erase", "boot", "set-active", "reboot", "continue", "oem", "flashing", "fetch", "logical", "update", "flashall":
	default:
		return usageError("<command>; unknown command " + cmd)
	}
	c, reconnect, err := open(serial)
	if err != nil {
		return err
	}
	if cmd == "update" || cmd == "flashall" {
		// The connection changes when the device reboots part-way.
		c, err = update(c, reconnect, cmd, args, active)
		c.Close()
		return err
	}
	defer c.Close()

	activate := func() error {
		if active == nil {
			return nil
		}
		target := *active
		if target == "" {
			target = slotOption(args)
		}
		slot, err := c.SetActive(target)
		if err != nil {
			return fmt.Errorf("setting the active slot: %w", err)
		}
		fmt.Println("active slot is now", slot)
		return nil
	}
	// These leave fastboot, so the slot has to be switched first.
	if cmd == "boot" || cmd == "reboot" || cmd == "continue" {
		if err := activate(); err != nil {
			return err
		}
		return command(c, cmd, args)
	}
	if err := command(c, cmd, args); err != nil {
		return err
	}
	return activate()
}

func command(c *fastboot.Conn, cmd string, args []string) error {
	switch cmd {
	case "getvar":
		if len(args) != 1 {
			return usageError("getvar <name>|all")
		}
		if args[0] == "all" {
			c.Info = func(msg string) { fmt.Println(msg) }
			_, err := c.GetVar("all")
			return err
		}
		v, err := c.GetVar(args[0])
		if err != nil {
			return err
		}
		fmt.Println(v)
	case "flash":
		return flash(c, args)
	case "erase":
		fs := flag.NewFlagSet("erase", flag.ContinueOnError)
		slot := fs.String("slot", "", "")
		if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
			return usageError("erase [--slot S] <partition>")
		}
		parts, err := c.Partitions(fs.Arg(0), *slot)
		if err != nil {
			return err
		}
		for _, p := range parts {
			if err := c.Erase(p); err != nil {
				return fmt.Errorf("erasing %s: %w", p, err)
			}
			fmt.Println("erased", p)
		}
	case "boot":
		if len(args) != 1 {
			return usageError("boot <image>")
		}
		f, size, err := openImage(args[0])
		if err != nil {
			return err
		}
		defer f.Close()
		p := newProgress("sending " + args[0])
		err = c.Download(f, size, p.add)
		p.clear()
		if err != nil {
			return err
		}
		if _, err := c.Command("boot"); err != nil {
			return err
		}
		fmt.Println("booting", args[0])
	case "set-active":
		if len(args) != 1 {
			return usageError("set-active <a|b|other>")
		}
		slot, err := c.SetActive(args[0])
		if err != nil {
			return err
		}
		fmt.Println("active slot is now", slot)
	case "reboot":
		target := ""
		if len(args) == 1 {
			target = args[0]
		}
		if len(args) > 1 || (target != "" && target != "bootloader" && target != "fastboot" && target != "recovery") {
			return usageError("reboot [bootloader|fastboot|recovery]")
		}
		if err := c.Reboot(target); err != nil {
			return err
		}
		fmt.Println(strings.TrimSpace("rebooting " + target))
	case "continue":
		_, err := c.Command("continue")
		return err
	case "fetch":
		return fetch(c, args)
	case "logical":
		return logical(c, args)
	case "oem", "flashing":
		if len(args) == 0 {
			return usageError(cmd + " <args...>")
		}
		msg, err := c.Command(cmd + " " + strings.Join(args, " "))
		if err != nil {
			return err
		}
		if msg != "" {
			fmt.Println(msg)
		}
	}
	return nil
}

func openImage(path string) (*os.File, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, 0, fmt.Errorf("%s is not a regular file", path)
	}
	return f, fi.Size(), nil
}

// flashReporter draws FlashImage's progress and returns the bytes sent so far.
func flashReporter() (step func(part string, s fastboot.FlashStep), sent func(int64), finish func() int64) {
	var p *progress
	var total int64
	step = func(part string, s fastboot.FlashStep) {
		label := part
		if s.Pieces > 1 {
			label = fmt.Sprintf("%s [%d/%d]", part, s.Piece, s.Pieces)
		}
		switch s.Stage {
		case "send":
			p = newProgress("sending " + label)
			p.total = s.Size
			total += s.Size
		case "write":
			p.clear()
			p.status("writing " + label)
		case "done":
			p.clear()
		}
	}
	sent = func(n int64) {
		if p != nil {
			p.add(n)
		}
	}
	finish = func() int64 {
		if p != nil {
			p.clear()
		}
		return total
	}
	return
}

func update(c *fastboot.Conn, reconnect func() (*fastboot.Conn, error), cmd string, args []string, active *string) (*fastboot.Conn, error) {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	o := fastboot.UpdateOptions{}
	// Without a slot --set-active means the flashed one, which Update activates anyway.
	if active != nil {
		o.Active = *active
	}
	fs.StringVar(&o.Slot, "slot", "", "")
	fs.BoolVar(&o.Wipe, "wipe", false, "")
	fs.BoolVar(&o.Wipe, "w", false, "")
	fs.BoolVar(&o.DryRun, "dry-run", false, "")
	fs.BoolVar(&o.Force, "force", false, "")
	fs.BoolVar(&o.SkipReboot, "skip-reboot", false, "")
	fs.BoolVar(&o.SkipSecondary, "skip-secondary", false, "")
	fs.BoolVar(&o.DisableVerity, "disable-verity", false, "")
	fs.BoolVar(&o.DisableVerification, "disable-verification", false, "")
	tmp := fs.String("tmp", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() > 1 {
		return c, usageError(cmd + " [options] <package>")
	}

	var pkg fastboot.Package
	src := fs.Arg(0)
	if cmd == "flashall" {
		if src == "" {
			src = os.Getenv("ANDROID_PRODUCT_OUT")
		}
		if src == "" {
			return c, errors.New("no directory given and ANDROID_PRODUCT_OUT is not set")
		}
		if fi, err := os.Stat(src); err != nil || !fi.IsDir() {
			return c, fmt.Errorf("%s is not a directory", src)
		}
		pkg = fastboot.DirPackage(src)
		// Like stock: a wiping flashall starts super from scratch, update never does.
		o.WipeSuper = o.Wipe
	} else {
		if src == "" {
			return c, usageError("update [options] <update.zip>")
		}
		// Unpack next to the zip by default: the system temp directory is
		// often RAM-backed and images run to gigabytes.
		if *tmp == "" {
			*tmp = filepath.Dir(src)
		}
		z, closer, err := fastboot.ZipPackage(src, *tmp)
		if err != nil {
			return c, err
		}
		defer closer.Close()
		pkg = z
	}

	step, progress, finish := flashReporter()
	var current string
	var began time.Time
	flashed := func() {
		if current != "" {
			fmt.Printf("flashed %s: %s in %s\n", current, humanSize(finish()), time.Since(began).Round(time.Millisecond))
			current = ""
		}
	}
	o.Step = func(part string, s fastboot.FlashStep) {
		if part != current {
			flashed()
			step, progress, finish = flashReporter()
			current, began = part, time.Now()
		}
		step(part, s)
	}
	o.Progress = func(n int64) { progress(n) }
	o.Log = func(msg string) {
		flashed()
		fmt.Println(msg)
	}
	o.Reconnect = func() (*fastboot.Conn, error) {
		fmt.Println("waiting for the device to come back")
		return reconnect()
	}

	start := time.Now()
	c, err := fastboot.Update(c, pkg, o)
	finish()
	if err != nil {
		return c, err
	}
	flashed()
	if o.DryRun {
		fmt.Println("dry run: nothing was written")
	} else {
		fmt.Printf("finished in %s\n", time.Since(start).Round(time.Second))
	}
	return c, nil
}

func flash(c *fastboot.Conn, args []string) error {
	fs := flag.NewFlagSet("flash", flag.ContinueOnError)
	slot := fs.String("slot", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 2 {
		return usageError("flash [--slot S] <partition> <image>")
	}
	f, size, err := openImage(fs.Arg(1))
	if err != nil {
		return err
	}
	defer f.Close()
	parts, err := c.Partitions(fs.Arg(0), *slot)
	if err != nil {
		return err
	}
	for _, part := range parts {
		start := time.Now()
		step, progress, finish := flashReporter()
		err := c.FlashImage(part, f, size, func(s fastboot.FlashStep) { step(part, s) }, progress)
		total := finish()
		if err != nil {
			return fmt.Errorf("flashing %s: %w", part, err)
		}
		fmt.Printf("flashed %s: %s in %s\n", part, humanSize(total), time.Since(start).Round(time.Millisecond))
	}
	return nil
}

func fetch(c *fastboot.Conn, args []string) error {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	slot := fs.String("slot", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 2 {
		return usageError("fetch [--slot S] <partition> <file>")
	}
	parts, err := c.Partitions(fs.Arg(0), *slot)
	if err != nil {
		return err
	}
	if len(parts) != 1 {
		return errors.New("fetch reads one partition; pick a single slot")
	}
	out, err := os.OpenFile(fs.Arg(1), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	start := time.Now()
	p := newProgress("fetching " + parts[0])
	err = c.Fetch(parts[0], out, func(n int64) { p.total = n }, p.add)
	p.clear()
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(fs.Arg(1))
		return fmt.Errorf("fetching %s: %w", parts[0], err)
	}
	fmt.Printf("fetched %s: %s in %s\n", parts[0], humanSize(p.done), time.Since(start).Round(time.Millisecond))
	return nil
}

func parseSize(s string) (int64, error) {
	mult := int64(1)
	if n := len(s); n > 1 {
		switch s[n-1] {
		case 'K', 'k':
			mult, s = 1<<10, s[:n-1]
		case 'M', 'm':
			mult, s = 1<<20, s[:n-1]
		case 'G', 'g':
			mult, s = 1<<30, s[:n-1]
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("bad size %q", s)
	}
	return v * mult, nil
}

func logical(c *fastboot.Conn, args []string) error {
	usage := usageError("logical create|resize <partition> <size> | logical delete <partition>")
	if len(args) < 2 {
		return usage
	}
	if !c.Userspace() {
		return errors.New("logical partitions can only be changed in fastbootd; run: fastbootgo reboot fastboot")
	}
	name := args[1]
	switch {
	case args[0] == "delete" && len(args) == 2:
		if err := c.DeleteLogical(name); err != nil {
			return err
		}
		fmt.Println("deleted", name)
	case (args[0] == "create" || args[0] == "resize") && len(args) == 3:
		size, err := parseSize(args[2])
		if err != nil {
			return err
		}
		if args[0] == "create" {
			err = c.CreateLogical(name, size)
		} else {
			err = c.ResizeLogical(name, size)
		}
		if err != nil {
			return err
		}
		fmt.Printf("%sd %s: %s\n", args[0], name, humanSize(size))
	default:
		return usage
	}
	return nil
}

func humanSize(n int64) string {
	const units = "KMGT"
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	f, i := float64(n)/1024, 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %ciB", f, units[i])
}

// progress draws a single status line on stderr when it is a terminal.
type progress struct {
	label       string
	tty         bool
	done, total int64
	last        time.Time
}

func newProgress(label string) *progress {
	return &progress{label: label, tty: term.IsTerminal(int(os.Stderr.Fd()))}
}

func (p *progress) status(s string) {
	if p.tty {
		fmt.Fprintf(os.Stderr, "\r\x1b[K%s", s)
	}
}

func (p *progress) add(n int64) {
	p.done += n
	if time.Since(p.last) < 100*time.Millisecond {
		return
	}
	p.last = time.Now()
	if p.total > 0 {
		p.status(fmt.Sprintf("%s %3d%%", p.label, p.done*100/p.total))
	} else {
		p.status(fmt.Sprintf("%s %s", p.label, humanSize(p.done)))
	}
}

func (p *progress) clear() { p.status("") }
