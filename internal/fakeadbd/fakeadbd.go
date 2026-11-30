// Package fakeadbd is a minimal adbd stand-in for tests. It listens on TCP,
// runs shell commands on the host, and serves sync from a local directory.
package fakeadbd

import (
	"bufio"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/306-labs/platform-tools-go/internal/auth"
	"github.com/306-labs/platform-tools-go/internal/wire"
)

const sideloadKeepMax = 16 << 20

const banner = "::ro.product.name=fake_product;ro.product.model=Fake_Phone;ro.product.device=fakedev;features=shell_v2,cmd,stat_v2,fixed_push_mkdir"

type Options struct {
	// Root is the directory exposed as "/" over sync.
	Root        string
	RequireAuth bool
	// AutoAccept approves unknown public keys, like a user tapping "Allow".
	AutoAccept bool
	// Sideload makes the device behave like recovery waiting for a package.
	Sideload bool
	// TLS makes the device act like wireless debugging: it upgrades to TLS
	// and only accepts hosts whose key was given to Authorize.
	TLS bool
}

type Device struct {
	o  Options
	ln net.Listener

	mu   sync.Mutex
	keys []*rsa.PublicKey
	// What recovery assembled from the last sideload, and the services opened so far.
	sideloaded   []byte
	sideloadSum  [32]byte
	sideloadSize int64
	opened       []string
	reverses     map[string]*reverseListener
	mux          *wire.Mux
	conns        map[net.Conn]struct{}
}

func Start(o Options) (*Device, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	d := &Device{o: o, ln: ln, conns: map[net.Conn]struct{}{}, reverses: map[string]*reverseListener{}}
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

func (d *Device) serve(nc net.Conn) {
	t := wire.NewStreamTransport(nc)
	defer func() {
		t.Close()
		d.mu.Lock()
		delete(d.conns, nc)
		d.mu.Unlock()
	}()
	p, err := t.ReadPacket()
	if err != nil || p.Cmd != wire.CmdCNXN {
		return
	}
	if d.o.TLS && !d.startTLS(t) {
		return
	}
	if d.o.RequireAuth && !d.authenticate(t) {
		return
	}
	if t.WritePacket(wire.Packet{Cmd: wire.CmdCNXN, Arg0: wire.Version, Arg1: wire.MaxPayload, Data: []byte(d.state() + banner)}) != nil {
		return
	}
	// Handlers run after NewMux returns, but the accept callback can fire before it.
	ready := make(chan struct{})
	var m *wire.Mux
	m = wire.NewMux(t, wire.MaxPayload, func(service string) func(*wire.Stream) {
		return d.accept(service, func() *wire.Mux { <-ready; return m })
	})
	close(ready)
	d.mu.Lock()
	d.mux = m
	d.mu.Unlock()
	<-m.Done()
}

// Authorize adds a host key, as pairing or approving a USB prompt would.
func (d *Device) Authorize(pub *rsa.PublicKey) {
	d.mu.Lock()
	d.keys = append(d.keys, pub)
	d.mu.Unlock()
}

func (d *Device) startTLS(t wire.Transport) bool {
	key, err := auth.Generate()
	if err != nil {
		return false
	}
	cert, err := key.Certificate()
	if err != nil {
		return false
	}
	if t.WritePacket(wire.Packet{Cmd: wire.CmdSTLS, Arg0: wire.TLSVersion}) != nil {
		return false
	}
	if p, err := t.ReadPacket(); err != nil || p.Cmd != wire.CmdSTLS {
		return false
	}
	_, err = t.(wire.TLSUpgrader).UpgradeTLS(&tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		ClientAuth:   tls.RequireAnyClientCert,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			peer, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, _ := peer.PublicKey.(*rsa.PublicKey)
			d.mu.Lock()
			defer d.mu.Unlock()
			for _, k := range d.keys {
				if pub != nil && k.Equal(pub) {
					return nil
				}
			}
			return errors.New("unknown host key")
		},
	}, true)
	return err == nil
}

func (d *Device) authenticate(t wire.Transport) bool {
	for {
		token := make([]byte, 20)
		rand.Read(token)
		if t.WritePacket(wire.Packet{Cmd: wire.CmdAUTH, Arg0: wire.AuthToken, Data: token}) != nil {
			return false
		}
		p, err := t.ReadPacket()
		if err != nil || p.Cmd != wire.CmdAUTH {
			return false
		}
		switch p.Arg0 {
		case wire.AuthSignature:
			d.mu.Lock()
			keys := d.keys
			d.mu.Unlock()
			for _, k := range keys {
				if auth.Verify(k, token, p.Data) {
					return true
				}
			}
		case wire.AuthPublicKey:
			pub, err := auth.DecodePublicKey(p.Data)
			if err != nil {
				return false
			}
			if !d.o.AutoAccept {
				// Wait on the prompt forever, as a device nobody is looking at would.
				for {
					if _, err := t.ReadPacket(); err != nil {
						return false
					}
				}
			}
			d.mu.Lock()
			d.keys = append(d.keys, pub)
			d.mu.Unlock()
			return true
		}
	}
}

func (d *Device) state() string {
	if d.o.Sideload {
		return "sideload"
	}
	return "device"
}

// Sideloaded returns the package as recovery read it, or nil if none completed.
func (d *Device) Sideloaded() []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sideloaded
}

// SideloadSum returns the SHA-256 and size of the last completed sideload.
func (d *Device) SideloadSum() ([32]byte, int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sideloadSum, d.sideloadSize
}

// Opened lists every service the host has opened.
func (d *Device) Opened() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.opened...)
}

// sideload pulls the package the way recovery does: once back to front to
// verify (the signature lives at the end), then front to back to install.
func (d *Device) sideload(s *wire.Stream, spec string) {
	defer s.Close()
	sizeStr, bsStr, _ := strings.Cut(spec, ":")
	size, err1 := strconv.ParseInt(sizeStr, 10, 64)
	bs, err2 := strconv.ParseInt(bsStr, 10, 64)
	if err1 != nil || err2 != nil || bs <= 0 {
		s.Write([]byte("FAILFAIL"))
		return
	}
	if bs > 1<<20 {
		s.Write([]byte("FAILFAIL"))
		return
	}
	blocks := (size + bs - 1) / bs
	// Packages are multi-gigabyte in real use: hash them, and keep the bytes
	// only when they are small enough for a test to want them.
	var pkg []byte
	if size <= sideloadKeepMax {
		pkg = make([]byte, 0, size)
	}
	sum := sha256.New()
	buf := make([]byte, bs)
	fetch := func(b int64, keep bool) bool {
		if _, err := fmt.Fprintf(s, "%08d", b); err != nil {
			return false
		}
		chunk := buf[:min(bs, size-b*bs)]
		if _, err := io.ReadFull(s, chunk); err != nil {
			return false
		}
		if keep {
			sum.Write(chunk)
			if pkg != nil {
				pkg = append(pkg, chunk...)
			}
		}
		return true
	}
	for b := blocks - 1; b >= 0; b-- {
		if !fetch(b, false) {
			return
		}
	}
	for b := int64(0); b < blocks; b++ {
		if !fetch(b, true) {
			return
		}
	}
	d.mu.Lock()
	d.sideloaded = pkg
	d.sideloadSum = [32]byte(sum.Sum(nil))
	d.sideloadSize = size
	d.mu.Unlock()
	s.Write([]byte("DONEDONE"))
}

func (d *Device) accept(service string, mux func() *wire.Mux) func(*wire.Stream) {
	d.mu.Lock()
	d.opened = append(d.opened, service)
	d.mu.Unlock()
	if d.o.Sideload {
		if spec, ok := strings.CutPrefix(service, "sideload-host:"); ok {
			return func(s *wire.Stream) { d.sideload(s, spec) }
		}
		return nil
	}
	switch {
	case strings.HasPrefix(service, "reboot:"):
		return func(s *wire.Stream) { s.Close() }
	case service == "sync:":
		return d.sync
	case strings.HasPrefix(service, "shell,v2,"):
		_, cmd, _ := strings.Cut(service, ":")
		return func(s *wire.Stream) { shellV2(s, cmd) }
	case strings.HasPrefix(service, "shell:"):
		return func(s *wire.Stream) {
			defer s.Close()
			c := command(service[len("shell:"):])
			c.Stdout, c.Stderr = s, s
			c.Run()
		}
	case strings.HasPrefix(service, "exec:"):
		return func(s *wire.Stream) {
			defer s.Close()
			c := command(service[len("exec:"):])
			c.Stdout, c.Stderr = s, s
			// Not c.Stdin = s: Run would then wait for the host to close the stream.
			if in, err := c.StdinPipe(); err == nil {
				go func() { io.Copy(in, s); in.Close() }()
			}
			c.Run()
		}
	case strings.HasPrefix(service, "tcp:"):
		return func(s *wire.Stream) {
			c, err := net.Dial("tcp", "127.0.0.1:"+service[len("tcp:"):])
			if err != nil {
				s.Close()
				return
			}
			pipe(c, s)
		}
	case strings.HasPrefix(service, "reverse:"):
		return func(s *wire.Stream) { d.reverse(s, service[len("reverse:"):], mux()) }
	}
	return nil
}

func pipe(a, b io.ReadWriteCloser) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(a, b); done <- struct{}{} }()
	go func() { io.Copy(b, a); done <- struct{}{} }()
	<-done
	a.Close()
	b.Close()
	<-done
}

// reverse implements adbd's side of "adb reverse" for tcp sockets.
func (d *Device) reverse(s *wire.Stream, req string, m *wire.Mux) {
	defer s.Close()
	reply := func(msg string) { fmt.Fprintf(s, "%04x%s", len(msg), msg) }
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case req == "list-forward":
		var b strings.Builder
		for remote, r := range d.reverses {
			fmt.Fprintf(&b, "(reverse) %s %s\n", remote, r.local)
		}
		// Real adbd sends no status before the list.
		reply(b.String())
	case req == "killforward-all":
		for remote, r := range d.reverses {
			r.ln.Close()
			delete(d.reverses, remote)
		}
		s.Write([]byte("OKAY"))
	case strings.HasPrefix(req, "killforward:"):
		remote := req[len("killforward:"):]
		r := d.reverses[remote]
		if r == nil {
			s.Write([]byte("FAIL"))
			reply("listener '" + remote + "' not found")
			return
		}
		r.ln.Close()
		delete(d.reverses, remote)
		s.Write([]byte("OKAY"))
	case strings.HasPrefix(req, "forward:"):
		remote, local, _ := strings.Cut(strings.TrimPrefix(req[len("forward:"):], "norebind:"), ";")
		ln, err := net.Listen("tcp", "127.0.0.1:"+strings.TrimPrefix(remote, "tcp:"))
		if err != nil {
			s.Write([]byte("FAIL"))
			reply("cannot bind listener: " + err.Error())
			return
		}
		s.Write([]byte("OKAY"))
		if remote == "tcp:0" {
			port := fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
			remote = "tcp:" + port
			reply(port)
		}
		if old := d.reverses[remote]; old != nil {
			old.ln.Close()
		}
		d.reverses[remote] = &reverseListener{local, ln}
		go func() {
			<-m.Done()
			ln.Close()
		}()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					st, err := m.Open(local)
					if err != nil {
						c.Close()
						return
					}
					pipe(c, st)
				}()
			}
		}()
	}
}

// OpenToHost opens a service on the host over the latest connection, as a
// device would when something connects to a reverse-forwarded socket.
func (d *Device) OpenToHost(service string) (*wire.Stream, error) {
	d.mu.Lock()
	m := d.mux
	d.mu.Unlock()
	if m == nil {
		return nil, errors.New("no host connected")
	}
	return m.Open(service)
}

type reverseListener struct {
	local string
	ln    net.Listener
}

func command(cmd string) *exec.Cmd {
	if cmd == "" {
		return exec.Command("sh")
	}
	return exec.Command("sh", "-c", cmd)
}

type shellWriter struct {
	mu *sync.Mutex
	s  *wire.Stream
	id byte
}

func (w shellWriter) Write(b []byte) (int, error) {
	buf := make([]byte, 5+len(b))
	buf[0] = w.id
	binary.LittleEndian.PutUint32(buf[1:], uint32(len(b)))
	copy(buf[5:], b)
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := w.s.Write(buf); err != nil {
		return 0, err
	}
	return len(b), nil
}

func shellV2(s *wire.Stream, cmd string) {
	defer s.Close()
	var mu sync.Mutex
	c := command(cmd)
	c.Stdout = shellWriter{&mu, s, 1}
	c.Stderr = shellWriter{&mu, s, 2}
	stdin, err := c.StdinPipe()
	if err != nil || c.Start() != nil {
		return
	}
	go func() {
		defer stdin.Close()
		r := bufio.NewReader(s)
		var h [5]byte
		for {
			if _, err := io.ReadFull(r, h[:]); err != nil {
				return
			}
			data := make([]byte, binary.LittleEndian.Uint32(h[1:]))
			if _, err := io.ReadFull(r, data); err != nil {
				return
			}
			switch h[0] {
			case 0:
				stdin.Write(data)
			case 4:
				return
			}
		}
	}()
	code := 0
	if err := c.Wait(); err != nil {
		code = 1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
	}
	shellWriter{&mu, s, 3}.Write([]byte{byte(code)})
}

func unixMode(m os.FileMode) uint32 {
	mode := uint32(m.Perm())
	switch {
	case m.IsDir():
		mode |= 0o040000
	case m&os.ModeSymlink != 0:
		mode |= 0o120000
	default:
		mode |= 0o100000
	}
	return mode
}

func (d *Device) local(path string) string {
	return filepath.Join(d.o.Root, filepath.Clean("/"+path))
}

func (d *Device) sync(s *wire.Stream) {
	defer s.Close()
	le := binary.LittleEndian
	r := bufio.NewReader(s)
	w := bufio.NewWriter(s)
	fail := func(err error) {
		msg := err.Error()
		w.WriteString("FAIL")
		binary.Write(w, le, uint32(len(msg)))
		w.WriteString(msg)
	}
	for {
		if w.Flush() != nil {
			return
		}
		var h [8]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return
		}
		arg := make([]byte, le.Uint32(h[4:]))
		if _, err := io.ReadFull(r, arg); err != nil {
			return
		}
		path := string(arg)
		switch id := string(h[:4]); id {
		case "QUIT":
			return
		case "STAT":
			var mode, size, mtime uint32
			if fi, err := os.Lstat(d.local(path)); err == nil {
				mode, size, mtime = unixMode(fi.Mode()), uint32(fi.Size()), uint32(fi.ModTime().Unix())
			}
			w.WriteString("STAT")
			binary.Write(w, le, []uint32{mode, size, mtime})
		case "STA2", "LST2":
			stat := os.Stat
			if id == "LST2" {
				stat = os.Lstat
			}
			// error, dev, ino, mode, nlink, uid, gid, size, atime, mtime, ctime
			var b [68]byte
			if fi, err := stat(d.local(path)); err != nil {
				le.PutUint32(b[0:], 2)
			} else {
				le.PutUint32(b[20:], unixMode(fi.Mode()))
				le.PutUint64(b[36:], uint64(fi.Size()))
				le.PutUint64(b[52:], uint64(fi.ModTime().Unix()))
			}
			w.WriteString(id)
			w.Write(b[:])
		case "LIST":
			entries, _ := os.ReadDir(d.local(path))
			for _, e := range entries {
				fi, err := e.Info()
				if err != nil {
					continue
				}
				w.WriteString("DENT")
				binary.Write(w, le, []uint32{unixMode(fi.Mode()), uint32(fi.Size()), uint32(fi.ModTime().Unix()), uint32(len(e.Name()))})
				w.WriteString(e.Name())
			}
			w.WriteString("DONE")
			w.Write(make([]byte, 16))
		case "SEND":
			if err := d.recvFile(r, path); err != nil {
				fail(err)
			} else {
				w.WriteString("OKAY")
				w.Write(make([]byte, 4))
			}
		case "RECV":
			f, err := os.Open(d.local(path))
			if err != nil {
				fail(err)
				continue
			}
			buf := make([]byte, 64<<10)
			for {
				n, err := f.Read(buf)
				if n > 0 {
					w.WriteString("DATA")
					binary.Write(w, le, uint32(n))
					w.Write(buf[:n])
				}
				if err != nil {
					break
				}
			}
			f.Close()
			w.WriteString("DONE")
			w.Write(make([]byte, 4))
		default:
			return
		}
	}
}

// recvFile consumes the whole SEND body even on failure so the session stays in sync.
func (d *Device) recvFile(r *bufio.Reader, spec string) error {
	i := strings.LastIndex(spec, ",")
	if i < 0 {
		return fmt.Errorf("bad SEND spec %q", spec)
	}
	mode, _ := strconv.ParseUint(spec[i+1:], 10, 32)
	path := d.local(spec[:i])
	ferr := os.MkdirAll(filepath.Dir(path), 0o755)
	var f *os.File
	if ferr == nil {
		f, ferr = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, os.FileMode(mode&0o777))
	}
	le := binary.LittleEndian
	for {
		var h [8]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return err
		}
		n := le.Uint32(h[4:])
		switch string(h[:4]) {
		case "DATA":
			var dst io.Writer = io.Discard
			if ferr == nil {
				dst = f
			}
			if _, err := io.CopyN(dst, r, int64(n)); err != nil && ferr == nil {
				ferr = err
			}
		case "DONE":
			if ferr != nil {
				return ferr
			}
			if err := f.Close(); err != nil {
				return err
			}
			mtime := time.Unix(int64(n), 0)
			return os.Chtimes(path, mtime, mtime)
		default:
			return fmt.Errorf("unexpected %q in SEND", h[:4])
		}
	}
}
