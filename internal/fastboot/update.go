package fastboot

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
)

// task is one step of flashing a whole build.
type task struct {
	op string // "flash", "reboot", "update-super", "erase"
	// flash: partition and image file; erase: partition; reboot: target.
	part, image string
	// slotOther flashes the slot that is not being updated (system_other.img).
	slotOther bool
	// applyVbmeta marks the image the --disable-verity flags are applied to.
	applyVbmeta bool
	ifWipe      bool
}

func (t task) String() string {
	s := t.op
	switch t.op {
	case "flash":
		s += " " + t.part + " from " + t.image
		if t.slotOther {
			s += " (other slot)"
		}
	case "erase", "reboot":
		s += " " + t.part
	}
	if t.ifWipe {
		s += " (only with wipe)"
	}
	return strings.TrimSpace(s)
}

// The images stock fastboot looks for when a build has no fastboot-info.txt,
// in its order. Boot-critical ones are written before entering fastbootd.
var legacyImages = []struct {
	part     string
	critical bool
}{
	{"boot", true}, {"init_boot", true}, {"dtbo", true}, {"pvmfw", true}, {"recovery", true},
	{"vbmeta", true}, {"vbmeta_system", true}, {"vbmeta_vendor", true}, {"vendor_boot", true},
	{"vendor_kernel_boot", true},
	{"odm", false}, {"odm_dlkm", false}, {"product", false}, {"system", false}, {"system_dlkm", false},
	{"system_ext", false}, {"vendor", false}, {"vendor_dlkm", false},
}

func readSmall(pkg Package, name string, limit int64) ([]byte, error) {
	f, size, err := pkg.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if size > limit {
		return nil, fmt.Errorf("%s is implausibly large (%d bytes)", name, size)
	}
	b := make([]byte, size)
	if _, err := f.ReadAt(b, 0); err != nil && err != io.EOF {
		return nil, err
	}
	return b, nil
}

// parseInfo reads fastboot-info.txt, the build's own list of flashing steps.
func parseInfo(text string) ([]task, error) {
	var tasks []task
	sc := bufio.NewScanner(strings.NewReader(text))
	for n := 1; sc.Scan(); n++ {
		f := strings.Fields(sc.Text())
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		bad := func(why string) error { return fmt.Errorf("fastboot-info.txt line %d: %s", n, why) }
		var t task
		if f[0] == "if-wipe" {
			t.ifWipe, f = true, f[1:]
			if len(f) == 0 {
				return nil, bad("if-wipe with nothing after it")
			}
		}
		switch f[0] {
		case "version":
			if len(f) != 2 || (f[1] != "1" && !strings.HasPrefix(f[1], "1.")) {
				return nil, bad("unsupported version; this tool understands version 1")
			}
			continue
		case "flash":
			var args []string
			for _, a := range f[1:] {
				switch a {
				case "--slot-other":
					t.slotOther = true
				case "--apply-vbmeta":
					t.applyVbmeta = true
				default:
					if strings.HasPrefix(a, "--") {
						return nil, bad("unknown flash option " + a)
					}
					args = append(args, a)
				}
			}
			if len(args) < 1 || len(args) > 2 {
				return nil, bad("flash needs a partition and at most one image")
			}
			t.op, t.part, t.image = "flash", args[0], args[0]+".img"
			if len(args) == 2 {
				t.image = args[1]
			}
		case "erase":
			if len(f) != 2 {
				return nil, bad("erase needs one partition")
			}
			t.op, t.part = "erase", f[1]
		case "reboot":
			if len(f) > 2 {
				return nil, bad("reboot takes at most one target")
			}
			t.op = "reboot"
			if len(f) == 2 {
				t.part = f[1]
			}
		case "update-super":
			t.op = "update-super"
		default:
			return nil, bad("unknown command " + f[0])
		}
		tasks = append(tasks, t)
	}
	return tasks, nil
}

// plan lists the steps for a package and the images it names but lacks.
func plan(pkg Package) (tasks []task, missing []string, err error) {
	if pkg.Has("fastboot-info.txt") {
		info, err := readSmall(pkg, "fastboot-info.txt", 1<<20)
		if err != nil {
			return nil, nil, err
		}
		if tasks, err = parseInfo(string(info)); err != nil {
			return nil, nil, err
		}
	} else {
		dynamic := pkg.Has("super_empty.img")
		for _, im := range legacyImages {
			if im.critical {
				tasks = append(tasks, task{op: "flash", part: im.part, image: im.part + ".img", applyVbmeta: im.part == "vbmeta"})
			}
		}
		if dynamic {
			tasks = append(tasks, task{op: "reboot", part: "fastboot"}, task{op: "update-super"})
		}
		for _, im := range legacyImages {
			if !im.critical {
				tasks = append(tasks, task{op: "flash", part: im.part, image: im.part + ".img"})
			}
		}
		tasks = append(tasks,
			task{op: "flash", part: "system", image: "system_other.img", slotOther: true},
			task{op: "flash", part: "vendor", image: "vendor_other.img", slotOther: true},
			task{op: "erase", part: "userdata", ifWipe: true},
			task{op: "erase", part: "cache", ifWipe: true},
			task{op: "erase", part: "metadata", ifWipe: true})
	}

	kept := tasks[:0]
	for _, t := range tasks {
		if t.op == "flash" && !pkg.Has(t.image) {
			missing = append(missing, t.image)
			continue
		}
		kept = append(kept, t)
	}
	// Stock fastboot treats every other image as optional.
	for _, need := range []string{"boot.img", "system.img"} {
		for _, m := range missing {
			if m == need {
				return nil, nil, fmt.Errorf("the package has no %s", need)
			}
		}
	}
	return kept, missing, nil
}

// requirement is one line of android-info.txt.
type requirement struct {
	product string // only applies to this product when set
	name    string
	options []string
	reject  bool
}

func parseRequirements(text string) []requirement {
	var out []requirement
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		var r requirement
		switch {
		case strings.HasPrefix(line, "require-for-product:"):
			rest := line[len("require-for-product:"):]
			prod, after, ok := strings.Cut(rest, " ")
			if !ok {
				continue
			}
			r.product, line = prod, strings.TrimSpace(after)
		case strings.HasPrefix(line, "require "):
			line = strings.TrimSpace(line[len("require "):])
		case strings.HasPrefix(line, "reject "):
			r.reject, line = true, strings.TrimSpace(line[len("reject "):])
		}
		name, opts, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		r.name = strings.TrimSpace(name)
		// Old files say "board" for what bootloaders call "product".
		if r.name == "board" {
			r.name = "product"
		}
		for _, o := range strings.Split(opts, "|") {
			r.options = append(r.options, strings.TrimSpace(o))
		}
		out = append(out, r)
	}
	return out
}

func matches(value string, options []string) bool {
	for _, o := range options {
		if prefix, ok := strings.CutSuffix(o, "*"); ok && strings.HasPrefix(value, prefix) {
			return true
		}
		if o == value {
			return true
		}
	}
	return false
}

// CheckRequirements compares android-info.txt with the device, so a build
// for another device or bootloader is refused before anything is written.
func (c *Conn) CheckRequirements(androidInfo string) error {
	product, err := c.GetVar("product")
	if err != nil {
		return fmt.Errorf("reading the device's product name: %w", err)
	}
	for _, r := range parseRequirements(androidInfo) {
		if r.product != "" && r.product != product {
			continue
		}
		if r.name == "partition-exists" {
			for _, p := range r.options {
				names, err := c.Partitions(p, "")
				if err == nil {
					_, err = c.GetVar("partition-size:" + names[0])
				}
				if err != nil {
					return fmt.Errorf("this build needs a %s partition, which the device does not have", p)
				}
			}
			continue
		}
		value, err := c.GetVar(r.name)
		if err != nil {
			return fmt.Errorf("this build checks %s, which the device does not report: %w", r.name, err)
		}
		if ok := matches(value, r.options); ok == r.reject {
			verb := "needs"
			if r.reject {
				verb = "rejects"
			}
			return fmt.Errorf("this build %s %s %s, but the device has %s",
				verb, r.name, strings.Join(r.options, " or "), value)
		}
	}
	return nil
}

// Formattable reports whether a partition-type names a filesystem that can
// be made on the host.
func Formattable(fsType string) bool { return fsType == "ext4" || fsType == "f2fs" }

type UpdateOptions struct {
	// Slot is "" for the active slot, a letter, "other" or "all".
	Slot string
	// Active is the slot to boot afterwards; "" leaves the flashed one active.
	Active string
	// Wipe erases user data after flashing.
	Wipe bool
	// Format puts an empty filesystem back on a wiped ext4 or f2fs partition.
	// Without it a wipe only erases.
	Format func(c *Conn, partition, fsType string) error
	// WipeSuper replaces the super partition layout instead of merging into
	// it, which drops the other slot's logical partitions.
	WipeSuper bool
	// Force skips the android-info.txt checks.
	Force         bool
	SkipSecondary bool
	SkipReboot    bool
	// DisableVerity and DisableVerification set the matching flags in vbmeta.
	DisableVerity, DisableVerification bool
	// DryRun checks requirements and reports the steps without writing anything.
	DryRun bool

	// Reconnect is called after the device was told to reboot into another
	// fastboot mode, and returns a connection to it once it is back.
	Reconnect func() (*Conn, error)
	// Log reports each step. Step and Progress are passed to FlashImage.
	Log      func(msg string)
	Step     func(partition string, s FlashStep)
	Progress func(int64)
}

const (
	vbmetaFlagsOffset = 123
	vbmetaMax         = 8 << 20
)

// patchVbmeta sets the disable flags in a vbmeta image's header.
func patchVbmeta(img []byte, verity, verification bool) error {
	if len(img) <= vbmetaFlagsOffset || string(img[:4]) != "AVB0" {
		return errors.New("not a vbmeta image")
	}
	if verity {
		img[vbmetaFlagsOffset] |= 1
	}
	if verification {
		img[vbmetaFlagsOffset] |= 2
	}
	return nil
}

type updater struct {
	c    *Conn
	pkg  Package
	o    UpdateOptions
	slot string
}

func (u *updater) log(format string, args ...any) {
	if u.o.Log != nil {
		u.o.Log(fmt.Sprintf(format, args...))
	}
}

func (u *updater) reboot(target string) error {
	if u.o.Reconnect == nil {
		return errors.New("this build needs a reboot into " + target + " part-way, which this connection cannot follow")
	}
	u.log("rebooting into %s", target)
	if err := u.c.Reboot(target); err != nil {
		return err
	}
	u.c.Close()
	c, err := u.o.Reconnect()
	if err != nil {
		return fmt.Errorf("device did not come back after rebooting into %s: %w", target, err)
	}
	c.Info = u.c.Info
	u.c = c
	return nil
}

// targets returns the real partition names a flash task writes.
func (u *updater) targets(t task) ([]string, error) {
	slot := u.slot
	if t.slotOther {
		if slot == "all" {
			return nil, nil
		}
		cur, err := u.c.ResolveSlot(slot)
		if err != nil {
			return nil, nil // no slots, so no other slot
		}
		all, err := u.c.slots()
		if err != nil || len(all) < 2 {
			return nil, nil
		}
		for i, s := range all {
			if s == cur[0] {
				slot = all[(i+1)%len(all)]
			}
		}
	}
	if v, err := u.c.GetVar("has-slot:" + t.part); err != nil || v != "yes" {
		if t.slotOther {
			return nil, nil
		}
		return []string{t.part}, nil
	}
	return u.c.Partitions(t.part, slot)
}

func (u *updater) flash(t task) error {
	names, err := u.targets(t)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		u.log("skipping %s: the device has no second slot for it", t.image)
		return nil
	}
	f, size, err := u.pkg.Open(t.image)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.ReaderAt = f
	if t.applyVbmeta && (u.o.DisableVerity || u.o.DisableVerification) {
		if size > vbmetaMax {
			return fmt.Errorf("%s is too large to be a vbmeta image", t.image)
		}
		img := make([]byte, size)
		if _, err := f.ReadAt(img, 0); err != nil && err != io.EOF {
			return err
		}
		if err := patchVbmeta(img, u.o.DisableVerity, u.o.DisableVerification); err != nil {
			return fmt.Errorf("%s: %w", t.image, err)
		}
		r = bytes.NewReader(img)
	}
	for _, name := range names {
		step := func(s FlashStep) {
			if u.o.Step != nil {
				u.o.Step(name, s)
			}
		}
		if err := u.c.FlashImage(name, r, size, step, u.o.Progress); err != nil {
			return fmt.Errorf("flashing %s: %w", name, err)
		}
	}
	return nil
}

func (u *updater) updateSuper(rest []task) error {
	if !u.c.Userspace() {
		if err := u.reboot("fastboot"); err != nil {
			return err
		}
	}
	if !u.c.Userspace() {
		return errors.New("device is not in fastbootd after rebooting into it")
	}
	f, size, err := u.pkg.Open("super_empty.img")
	if errors.Is(err, fs.ErrNotExist) {
		u.log("no super_empty.img in the package; leaving the super layout alone")
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	u.log("updating the super partition layout")
	if err := u.c.UpdateSuper(io.NewSectionReader(f, 0, size), size, u.o.WipeSuper); err != nil {
		return err
	}
	// Shrink every logical partition about to be flashed first, so the new
	// sizes are allocated from an empty layout instead of around old extents.
	for _, t := range rest {
		if t.op != "flash" {
			continue
		}
		names, err := u.targets(t)
		if err != nil {
			continue
		}
		for _, n := range names {
			if u.c.IsLogical(n) {
				if err := u.c.ResizeLogical(n, 0); err != nil {
					return fmt.Errorf("resetting %s: %w", n, err)
				}
			}
		}
	}
	return nil
}

// Update flashes a whole build. It returns the connection in use at the end,
// which differs from c when the device rebooted along the way.
func Update(c *Conn, pkg Package, o UpdateOptions) (*Conn, error) {
	u := &updater{c: c, pkg: pkg, o: o, slot: o.Slot}
	tasks, missing, err := plan(pkg)
	if err != nil {
		return u.c, err
	}

	switch {
	case o.Force:
		u.log("skipping the android-info.txt checks")
	case !pkg.Has("android-info.txt"):
		return u.c, errors.New("the package has no android-info.txt, so it cannot be checked against this device (--force to flash anyway)")
	default:
		info, err := readSmall(pkg, "android-info.txt", 1<<20)
		if err != nil {
			return u.c, err
		}
		if err := c.CheckRequirements(string(info)); err != nil {
			return u.c, err
		}
	}

	steps := tasks[:0:0]
	for _, t := range tasks {
		if t.ifWipe && !o.Wipe {
			continue
		}
		if t.slotOther && o.SkipSecondary {
			continue
		}
		steps = append(steps, t)
	}
	for _, m := range missing {
		u.log("not in the package, skipped: %s", m)
	}
	if o.DryRun {
		for i, t := range steps {
			u.log("%2d. %s", i+1, t)
		}
		n := len(steps)
		if o.Active != "" {
			n++
			u.log("%2d. set the active slot to %s", n, o.Active)
		}
		if !o.SkipReboot {
			u.log("%2d. reboot", n+1)
		}
		return u.c, nil
	}

	// A half-applied OTA holds space in super and would be corrupted anyway.
	if v, err := c.GetVar("snapshot-update-status"); err == nil && v != "none" {
		u.log("cancelling a pending system update (%s)", v)
		if _, err := c.Command("snapshot-update:cancel"); err != nil {
			return u.c, err
		}
	}
	// Stock fastboot activates the slot it is about to flash even when that
	// is already the current one: it also clears the slot's failed-boot state.
	if _, err := c.CurrentSlot(); err == nil {
		target := o.Slot
		if target == "all" {
			target = "a"
		}
		s, err := c.SetActive(target)
		if err != nil {
			return u.c, fmt.Errorf("setting the active slot: %w", err)
		}
		if o.Slot != "all" {
			u.slot = s
		}
	} else if o.Slot != "" {
		return u.c, fmt.Errorf("--slot was given but %w", err)
	}

	for i, t := range steps {
		var err error
		switch t.op {
		case "flash":
			err = u.flash(t)
		case "reboot":
			err = u.reboot(t.part)
		case "update-super":
			err = u.updateSuper(steps[i+1:])
		case "erase":
			names, perr := u.c.Partitions(t.part, "")
			var fsType string
			if perr == nil {
				fsType, perr = u.c.GetVar("partition-type:" + names[0])
			}
			if perr != nil {
				u.log("skipping erase of %s: the device has no such partition", t.part)
				continue
			}
			u.log("erasing %s", names[0])
			err = u.c.Erase(names[0])
			if err == nil && t.ifWipe && o.Format != nil && Formattable(fsType) {
				u.log("formatting %s as %s", names[0], fsType)
				// The partition is already empty, and most devices format
				// it themselves on the next boot, so this is not fatal.
				if ferr := o.Format(u.c, names[0], fsType); ferr != nil {
					u.log("could not format %s, it stays erased: %v", names[0], ferr)
				}
			}
		}
		if err != nil {
			return u.c, err
		}
	}
	if o.Active != "" {
		s, err := u.c.SetActive(o.Active)
		if err != nil {
			return u.c, fmt.Errorf("setting the active slot: %w", err)
		}
		u.log("active slot is now %s", s)
	}
	if !o.SkipReboot {
		u.log("rebooting")
		if err := u.c.Reboot(""); err != nil {
			return u.c, err
		}
	}
	return u.c, nil
}
