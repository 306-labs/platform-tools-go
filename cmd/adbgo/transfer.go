package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"
)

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

// transfer tracks totals for a push or pull and draws a progress line on a terminal.
type transfer struct {
	verb        string
	tty         bool
	start, last time.Time
	files       int
	bytes       int64

	name            string
	fileDone, fileN int64
}

func newTransfer(verb string) *transfer {
	return &transfer{verb: verb, tty: term.IsTerminal(int(os.Stderr.Fd())), start: time.Now()}
}

func (t *transfer) begin(name string, size int64) {
	t.name, t.fileDone, t.fileN = name, 0, size
	t.files++
}

func (t *transfer) add(n int64) {
	t.bytes += n
	t.fileDone += n
	if !t.tty || time.Since(t.last) < 100*time.Millisecond {
		return
	}
	t.last = time.Now()
	pct := ""
	if t.fileN > 0 {
		pct = fmt.Sprintf(" %3d%%", min(100, t.fileDone*100/t.fileN))
	}
	fmt.Fprintf(os.Stderr, "\r\x1b[K%s%s  %s", t.name, pct, humanSize(t.fileDone))
}

func (t *transfer) finish() {
	if t.tty {
		fmt.Fprint(os.Stderr, "\r\x1b[K")
	}
	el := time.Since(t.start)
	rate := float64(t.bytes) / max(el.Seconds(), 1e-3)
	plural := "s"
	if t.files == 1 {
		plural = ""
	}
	fmt.Fprintf(os.Stderr, "%s %d file%s, %s in %s (%s/s)\n", t.verb, t.files, plural,
		humanSize(t.bytes), el.Round(time.Millisecond), humanSize(int64(rate)))
}

func (a *app) push(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: adbgo push <local>... <remote>")
	}
	locals, dst := args[:len(args)-1], args[len(args)-1]
	s, err := a.c.Sync()
	if err != nil {
		return err
	}
	defer s.Close()

	st, err := s.Stat(dst)
	dstIsDir := (err == nil && st.IsDir()) || strings.HasSuffix(dst, "/")
	if len(locals) > 1 && !dstIsDir {
		return fmt.Errorf("%s is not a directory on the device", dst)
	}

	t := newTransfer("pushed")
	pushFile := func(local, remote string, fi fs.FileInfo) error {
		f, err := os.Open(local)
		if err != nil {
			return err
		}
		defer f.Close()
		t.begin(local, fi.Size())
		if err := s.Push(f, remote, uint32(fi.Mode().Perm()), fi.ModTime(), t.add); err != nil {
			return fmt.Errorf("%s: %w", remote, err)
		}
		return nil
	}

	for _, local := range locals {
		fi, err := os.Stat(local)
		if err != nil {
			return err
		}
		target := dst
		if dstIsDir {
			target = path.Join(dst, filepath.Base(local))
		}
		if !fi.IsDir() {
			if err := pushFile(local, target, fi); err != nil {
				return err
			}
			continue
		}
		err = filepath.WalkDir(local, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			fi, err := os.Stat(p)
			if err != nil {
				return err
			}
			if !fi.Mode().IsRegular() {
				fmt.Fprintf(os.Stderr, "adbgo: skipping %s: not a regular file\n", p)
				return nil
			}
			rel, _ := filepath.Rel(local, p)
			return pushFile(p, path.Join(target, filepath.ToSlash(rel)), fi)
		})
		if err != nil {
			return err
		}
	}
	t.finish()
	return nil
}

func (a *app) pull(args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return errors.New("usage: adbgo pull <remote> [local]")
	}
	remote, local := args[0], "."
	if len(args) == 2 {
		local = args[1]
	}
	s, err := a.c.Sync()
	if err != nil {
		return err
	}
	defer s.Close()

	st, err := s.Stat(remote)
	if err != nil {
		return err
	}
	if lfi, err := os.Stat(local); err == nil && lfi.IsDir() {
		local = filepath.Join(local, path.Base(remote))
	}

	t := newTransfer("pulled")
	pullFile := func(remote, local string, size int64) error {
		f, err := os.Create(local)
		if err != nil {
			return err
		}
		t.begin(remote, size)
		err = s.Pull(remote, f, t.add)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(local)
			return fmt.Errorf("%s: %w", remote, err)
		}
		return nil
	}
	var pullDir func(remote, local string) error
	pullDir = func(remote, local string) error {
		if err := os.MkdirAll(local, 0o755); err != nil {
			return err
		}
		entries, err := s.List(remote)
		if err != nil {
			return err
		}
		for _, e := range entries {
			r, l := path.Join(remote, e.Name), filepath.Join(local, e.Name)
			switch {
			case e.IsDir():
				err = pullDir(r, l)
			case e.IsRegular():
				err = pullFile(r, l, e.Size)
			default:
				fmt.Fprintf(os.Stderr, "adbgo: skipping %s: not a regular file\n", r)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}

	if st.IsDir() {
		err = pullDir(remote, local)
	} else {
		err = pullFile(remote, local, st.Size)
	}
	if err != nil {
		return err
	}
	t.finish()
	return nil
}
