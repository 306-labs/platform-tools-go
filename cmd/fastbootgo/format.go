package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/306-labs/platform-tools-go/internal/fastboot"
	"github.com/306-labs/platform-tools-go/internal/sparse"
)

// findTool looks next to this binary first, where stock fastboot keeps its
// helpers, then on PATH.
func findTool(names ...string) (string, error) {
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		for _, n := range names {
			for _, ext := range []string{"", ".exe"} {
				p := filepath.Join(filepath.Dir(exe), n+ext)
				if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
					return p, nil
				}
			}
		}
	}
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found next to fastbootgo or on PATH", names[0])
}

type fsOptions struct{ casefold, projid, compress bool }

func parseFSOptions(s string) (o fsOptions, err error) {
	for _, f := range strings.Split(s, ",") {
		switch f {
		case "":
		case "casefold":
			o.casefold = true
		case "projid":
			o.projid = true
		case "compress":
			o.compress = true
		default:
			return o, fmt.Errorf("unsupported filesystem option %q (casefold, projid, compress)", f)
		}
	}
	return o, nil
}

// blockSizeVar reads one of the flash geometry variables; 0 when the device
// does not report a usable one.
func blockSizeVar(c *fastboot.Conn, name string) int64 {
	v, err := c.GetVar(name)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(v), "0x"), 16, 64)
	if err != nil || n <= 0 || n&(n-1) != 0 {
		return 0
	}
	return n
}

// makeFS writes an empty filesystem of the given size to path. The arguments
// are stock fastboot's. Its own helpers write an Android sparse image; the
// builds Linux distributions ship cannot, so a plain image is the fallback.
func makeFS(typ, path string, size, eraseBlock, logicalBlock int64, o fsOptions) error {
	run := func(tool string, env []string, args ...string) error {
		cmd := exec.Command(tool, args...)
		cmd.Env = append(os.Environ(), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %w\n%s", tool, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	switch typ {
	case "ext4":
		tool, err := findTool("mke2fs")
		if err != nil {
			return err
		}
		const block = 4096
		var env []string
		if conf := filepath.Join(filepath.Dir(tool), "mke2fs.conf"); fileExists(conf) {
			env = []string{"MKE2FS_CONFIG=" + conf}
		}
		var geometry string
		if eraseBlock != 0 && logicalBlock != 0 {
			// The stride is at least 8 KiB, and the stripe at least the stride.
			stride := max(logicalBlock, 8192) / block
			geometry = fmt.Sprintf("stride=%d,stripe-width=%d", stride, max(eraseBlock/block, stride))
		}
		args := func(sparse bool) []string {
			a := []string{"-q", "-F", "-t", "ext4", "-b", strconv.Itoa(block)}
			ext := geometry
			if sparse {
				ext = strings.TrimSuffix("android_sparse,"+geometry, ",")
			}
			if ext != "" {
				a = append(a, "-E", ext)
			}
			a = append(a, "-O", "uninit_bg")
			if o.projid {
				a = append(a, "-I", "512")
			}
			if o.casefold {
				a = append(a, "-O", "casefold", "-E", "encoding=utf8")
			}
			return append(a, path, strconv.FormatInt(size/block, 10))
		}
		if run(tool, env, args(true)...) == nil {
			return nil
		}
		os.Remove(path)
		return run(tool, env, args(false)...)
	case "f2fs":
		tool, err := findTool("make_f2fs", "mkfs.f2fs")
		if err != nil {
			return err
		}
		args := []string{"-q", "-g", "android"}
		if o.projid {
			args = append(args, "-O", "project_quota,extra_attr")
		}
		if o.casefold {
			args = append(args, "-O", "casefold", "-C", "utf8")
		}
		if o.compress {
			args = append(args, "-O", "compression", "-O", "extra_attr")
		}
		sparseArgs := append([]string{"-S", strconv.FormatInt(size, 10)}, args...)
		if run(tool, nil, append(sparseArgs, path)...) == nil {
			return nil
		}
		// Without -S the tool formats a file that is already the right size.
		if err := os.Truncate(path, 0); err != nil {
			return err
		}
		if err := os.Truncate(path, size); err != nil {
			return err
		}
		return run(tool, nil, append(args, path)...)
	}
	return fmt.Errorf("cannot make a %s filesystem (ext4 and f2fs only)", typ)
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func format(c *fastboot.Conn, args []string) error {
	fs := flag.NewFlagSet("format", flag.ContinueOnError)
	slot := fs.String("slot", "", "")
	fsType := fs.String("fs", "", "")
	sizeArg := fs.String("size", "", "")
	optArg := fs.String("fs-options", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
		return usageError("format [--slot S] [--fs ext4|f2fs] [--size N] [--fs-options LIST] <partition>")
	}
	opts, err := parseFSOptions(*optArg)
	if err != nil {
		return err
	}
	parts, err := c.Partitions(fs.Arg(0), *slot)
	if err != nil {
		return err
	}
	eraseBlock, logicalBlock := blockSizeVar(c, "erase-block-size"), blockSizeVar(c, "logical-block-size")
	for _, part := range parts {
		typ, err := c.GetVar("partition-type:" + part)
		if err != nil {
			return fmt.Errorf("reading the type of %s: %w", part, err)
		}
		if *fsType != "" && *fsType != typ {
			fmt.Fprintf(os.Stderr, "warning: %s is %s, formatting as %s\n", part, typ, *fsType)
			typ = *fsType
		}
		if !fastboot.Formattable(typ) {
			return fmt.Errorf("%s has type %q, which cannot be formatted (ext4 and f2fs only); erase it, or name a filesystem with --fs", part, typ)
		}
		size, err := c.PartitionSize(part)
		if err != nil {
			return fmt.Errorf("reading the size of %s: %w", part, err)
		}
		if *sizeArg != "" {
			want, err := parseSize(*sizeArg)
			if err != nil {
				return err
			}
			if want != size {
				fmt.Fprintf(os.Stderr, "warning: %s is %s, formatting %s\n", part, humanSize(size), humanSize(want))
			}
			size = want
		}
		if err := formatOne(c, part, typ, size, eraseBlock, logicalBlock, opts); err != nil {
			return fmt.Errorf("formatting %s: %w", part, err)
		}
	}
	return nil
}

func formatOne(c *fastboot.Conn, part, typ string, size, eraseBlock, logicalBlock int64, opts fsOptions) error {
	tmp, err := os.CreateTemp("", "fastbootgo-format-*.img")
	if err != nil {
		return err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())
	if err := makeFS(typ, tmp.Name(), size, eraseBlock, logicalBlock, opts); err != nil {
		return err
	}
	f, n, err := openImage(tmp.Name())
	if err != nil {
		return err
	}
	defer f.Close()

	start := time.Now()
	step, progress, finish := flashReporter()
	report := func(s fastboot.FlashStep) { step(part, s) }
	if sparse.IsSparse(f) {
		err = c.FlashImage(part, f, n, report, progress)
	} else {
		var im *sparse.Image
		if im, err = sparse.FromFile(f, n, sparse.DefaultBlockSize); err == nil {
			err = c.FlashSparse(part, im, report, progress)
		}
	}
	total := finish()
	if err != nil {
		return err
	}
	fmt.Printf("formatted %s as %s: sent %s of %s in %s\n", part, typ, humanSize(total), humanSize(size), time.Since(start).Round(time.Millisecond))
	return nil
}

// formatPartition makes a filesystem of the type and size the device reports.
func formatPartition(c *fastboot.Conn, part, typ string, opts fsOptions) error {
	size, err := c.PartitionSize(part)
	if err != nil {
		return fmt.Errorf("reading the size of %s: %w", part, err)
	}
	return formatOne(c, part, typ, size, blockSizeVar(c, "erase-block-size"), blockSizeVar(c, "logical-block-size"), opts)
}

// wipe is stock's -w: erase the user data partitions the device has, and put
// a filesystem back on those it names one for.
func wipe(c *fastboot.Conn, opts fsOptions) error {
	for _, p := range []string{"userdata", "cache", "metadata"} {
		names, err := c.Partitions(p, "")
		if err != nil {
			continue
		}
		part := names[0]
		typ, err := c.GetVar("partition-type:" + part)
		if err != nil || typ == "" {
			continue
		}
		if err := c.Erase(part); err != nil {
			return fmt.Errorf("erasing %s: %w", part, err)
		}
		fmt.Println("erased", part)
		if !fastboot.Formattable(typ) {
			fmt.Printf("not formatting %s: its type is %q\n", part, typ)
			continue
		}
		// Erased is already wiped, and most devices format on the next boot.
		if err := formatPartition(c, part, typ, opts); err != nil {
			fmt.Fprintf(os.Stderr, "fastbootgo: could not format %s, it stays erased: %v\n", part, err)
		}
	}
	return nil
}

// stockFormat turns stock's "format[:FS[:SIZE]]" command word into options.
// The size is hex, with or without 0x.
func stockFormat(cmd string) ([]string, error) {
	f := strings.Split(cmd, ":")
	if len(f) > 3 {
		return nil, errors.New("expected format[:FS[:SIZE]]")
	}
	var out []string
	if f[1] != "" {
		out = append(out, "--fs", f[1])
	}
	if len(f) == 3 && f[2] != "" {
		n, err := strconv.ParseInt(strings.TrimPrefix(f[2], "0x"), 16, 64)
		if err != nil {
			return nil, fmt.Errorf("bad size %q", f[2])
		}
		out = append(out, "--size", strconv.FormatInt(n, 10))
	}
	return out, nil
}
