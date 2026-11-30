package client

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Quote makes s safe to pass as one word to the device's shell.
func Quote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`&|;<>()*?[]#~!{}") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func quoteAll(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = Quote(a)
	}
	return strings.Join(q, " ")
}

// pm runs a package manager command over a raw stream, feeding it r if given,
// and returns what it printed.
func (c *Client) pm(args string, r io.Reader, progress func(int64)) (string, error) {
	conn, err := c.Open("exec:cmd package " + args)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if r != nil {
		buf := make([]byte, 64<<10)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				if _, werr := conn.Write(buf[:n]); werr != nil {
					// pm may have rejected the install early; its message says why.
					break
				}
				if progress != nil {
					progress(int64(n))
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", err
			}
		}
	}
	out, _ := io.ReadAll(conn)
	return strings.TrimSpace(string(out)), nil
}

func pmResult(out string) error {
	if strings.HasPrefix(out, "Success") {
		return nil
	}
	if out == "" {
		out = "device closed the connection without a result"
	}
	return errors.New(out)
}

type apk struct {
	path string
	f    *os.File
	size int64
}

var sessionID = regexp.MustCompile(`\[(\d+)\]`)

// Install installs one APK, or several as the splits of one app. flags are
// passed to the package manager as given (-r, -d, -g, -t, ...). progress is
// called with byte counts as the files are sent.
func (c *Client) Install(paths []string, flags []string, progress func(int64)) error {
	if len(paths) == 0 {
		return errors.New("no APK given")
	}
	var apks []apk
	var total int64
	defer func() {
		for _, a := range apks {
			a.f.Close()
		}
	}()
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		fi, err := f.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			f.Close()
			return fmt.Errorf("%s is not a regular file", p)
		}
		apks = append(apks, apk{p, f, fi.Size()})
		total += fi.Size()
	}

	feats, err := c.Features()
	if err != nil {
		return err
	}
	if !feats["cmd"] {
		if len(apks) > 1 {
			return errors.New("this device is too old to install split APKs")
		}
		return c.legacyInstall(apks[0], flags, progress)
	}

	fl := quoteAll(flags)
	if len(apks) == 1 {
		out, err := c.pm(fmt.Sprintf("install -S %d %s", total, fl), apks[0].f, progress)
		if err != nil {
			return err
		}
		return pmResult(out)
	}

	out, err := c.pm(fmt.Sprintf("install-create -S %d %s", total, fl), nil, nil)
	if err != nil {
		return err
	}
	m := sessionID.FindStringSubmatch(out)
	if !strings.HasPrefix(out, "Success") || m == nil {
		return pmResult(out)
	}
	id := m[1]
	for i, a := range apks {
		name := fmt.Sprintf("%d_%s", i, filepath.Base(a.path))
		out, err := c.pm(fmt.Sprintf("install-write -S %d %s %s -", a.size, id, Quote(name)), a.f, progress)
		if err == nil {
			err = pmResult(out)
		}
		if err != nil {
			c.pm("install-abandon "+id, nil, nil)
			return fmt.Errorf("%s: %w", a.path, err)
		}
	}
	out, err = c.pm("install-commit "+id, nil, nil)
	if err != nil {
		return err
	}
	return pmResult(out)
}

// legacyInstall is for devices without streamed installs: push, pm install, delete.
func (c *Client) legacyInstall(a apk, flags []string, progress func(int64)) error {
	remote := path.Join("/data/local/tmp", filepath.Base(a.path))
	sc, err := c.Sync()
	if err != nil {
		return err
	}
	fi, err := a.f.Stat()
	if err == nil {
		err = sc.Push(a.f, remote, 0o644, fi.ModTime(), progress)
	}
	sc.Close()
	if err != nil {
		return err
	}
	var out strings.Builder
	_, err = c.Shell(fmt.Sprintf("pm install %s %s; rm -f %s", quoteAll(flags), Quote(remote), Quote(remote)),
		ShellOptions{Stdout: &out, Stderr: &out})
	if err != nil {
		return err
	}
	if strings.Contains(out.String(), "Success") {
		return nil
	}
	return pmResult(strings.TrimSpace(out.String()))
}
