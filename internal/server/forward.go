package server

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/306-labs/platform-tools-go/internal/wire"
)

// forward is a host listener whose connections are carried to a device service.
type forward struct {
	local, remote string
	d             *dev
	ln            net.Listener
}

// socketAddr turns "tcp:8080", "tcp:host:8080" or "local:/path" into a network and address.
func socketAddr(spec string) (network, addr string, err error) {
	kind, rest, _ := strings.Cut(spec, ":")
	switch kind {
	case "tcp":
		host, port := "127.0.0.1", rest
		if i := strings.LastIndexByte(rest, ':'); i >= 0 {
			host, port = rest[:i], rest[i+1:]
		}
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return "", "", fmt.Errorf("bad port in '%s'", spec)
		}
		return "tcp", net.JoinHostPort(host, port), nil
	case "local", "localfilesystem":
		if rest == "" {
			break
		}
		return "unix", rest, nil
	}
	return "", "", fmt.Errorf("unsupported socket '%s' (use tcp:<port> or local:<path>)", spec)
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

// addForward returns the port chosen by the system when local is "tcp:0".
func (s *Server) addForward(d *dev, local, remote string, noRebind bool) (string, error) {
	network, addr, err := socketAddr(local)
	if err != nil {
		return "", err
	}
	if remote == "" {
		return "", errors.New("missing remote socket")
	}
	s.mu.Lock()
	old := s.forwards[local]
	if old != nil && noRebind {
		s.mu.Unlock()
		return "", fmt.Errorf("cannot rebind existing socket '%s'", local)
	}
	if old != nil && old.d == d {
		// Same listener, new destination.
		old.remote = remote
		s.mu.Unlock()
		return "", nil
	}
	delete(s.forwards, local)
	s.mu.Unlock()
	if old != nil {
		old.ln.Close()
	}

	ln, err := net.Listen(network, addr)
	if err != nil {
		return "", fmt.Errorf("cannot bind listener: %w", err)
	}
	port := ""
	if local == "tcp:0" {
		port = strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
		local = "tcp:" + port
	}
	f := &forward{local: local, remote: remote, d: d, ln: ln}
	s.mu.Lock()
	if s.devs[d.serial] != d || s.closed {
		s.mu.Unlock()
		ln.Close()
		return "", errors.New("device disconnected")
	}
	s.forwards[local] = f
	s.mu.Unlock()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				s.mu.Lock()
				remote := f.remote
				s.mu.Unlock()
				conn, err := s.online(d)
				if err != nil {
					c.Close()
					return
				}
				st, err := conn.Open(remote)
				if err != nil {
					c.Close()
					return
				}
				pipe(c, st)
			}()
		}
	}()
	return port, nil
}

// removeForwards closes the listener on local, or all of them when local is
// empty. A non-nil d limits it to that device's listeners.
func (s *Server) removeForwards(local string, d *dev) int {
	s.mu.Lock()
	var gone []*forward
	for k, f := range s.forwards {
		if (local == "" || k == local) && (d == nil || f.d == d) {
			gone = append(gone, f)
			delete(s.forwards, k)
		}
	}
	s.mu.Unlock()
	for _, f := range gone {
		f.ln.Close()
	}
	return len(gone)
}

func (s *Server) listForwards() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	lines := make([]string, 0, len(s.forwards))
	for _, f := range s.forwards {
		lines = append(lines, fmt.Sprintf("%s %s %s\n", f.d.serial, f.local, f.remote))
	}
	sort.Strings(lines)
	return strings.Join(lines, "")
}

// forwardRequest answers forward:, killforward: and killforward-all. Stock
// clients expect one OKAY for the request and a second status for the result.
func (s *Server) forwardRequest(c net.Conn, sel selector, cmd string) {
	if okay(c) != nil {
		return
	}
	switch {
	case cmd == "killforward-all":
		s.removeForwards("", nil)
		okay(c)
	case strings.HasPrefix(cmd, "killforward:"):
		local := cmd[len("killforward:"):]
		if s.removeForwards(local, nil) == 0 {
			fail(c, fmt.Errorf("listener '%s' not found", local))
			return
		}
		okay(c)
	default:
		spec := cmd[len("forward:"):]
		spec, noRebind := strings.CutPrefix(spec, "norebind:")
		local, remote, ok := strings.Cut(spec, ";")
		if !ok {
			fail(c, errors.New("malformed forward request; want <local>;<remote>"))
			return
		}
		d, err := s.resolve(sel)
		if err == nil {
			_, err = s.online(d)
		}
		if err != nil {
			fail(c, err)
			return
		}
		port, err := s.addForward(d, local, remote, noRebind)
		if err != nil {
			fail(c, err)
			return
		}
		okay(c)
		if port != "" {
			fmt.Fprintf(c, "%04x%s", len(port), port)
		}
	}
}

// noteReverse records which host sockets the device was asked to connect back
// to, by watching reverse: requests on their way to it.
func (s *Server) noteReverse(d *dev, req string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case req == "killforward-all":
		d.reverses = nil
	case strings.HasPrefix(req, "killforward:"):
		delete(d.reverses, req[len("killforward:"):])
	case strings.HasPrefix(req, "forward:"):
		if remote, local, ok := reverseSpec(req); ok {
			if d.reverses == nil {
				d.reverses = map[string]string{}
			}
			d.reverses[remote] = local
		}
	}
}

func reverseSpec(req string) (remote, local string, ok bool) {
	spec := strings.TrimPrefix(strings.TrimPrefix(req, "forward:"), "norebind:")
	return strings.Cut(spec, ";")
}

// relayReversePort passes on the device's answer to a reverse forward of
// "tcp:0" and records the forward under the port the device picked, so that a
// later killforward by port number is recognised.
func (s *Server) relayReversePort(c net.Conn, st io.Reader, d *dev, local string) error {
	head := make([]byte, 8)
	if _, err := io.ReadFull(st, head[:4]); err != nil {
		return err
	}
	if string(head[:4]) != "OKAY" {
		_, err := c.Write(head[:4])
		return err
	}
	if _, err := io.ReadFull(st, head[4:]); err != nil {
		return err
	}
	n, err := strconv.ParseUint(string(head[4:]), 16, 16)
	if err != nil {
		return err
	}
	port := make([]byte, n)
	if _, err := io.ReadFull(st, port); err != nil {
		return err
	}
	s.mu.Lock()
	delete(d.reverses, "tcp:0")
	if d.reverses == nil {
		d.reverses = map[string]string{}
	}
	d.reverses["tcp:"+string(port)] = local
	s.mu.Unlock()
	_, err = c.Write(append(head, port...))
	return err
}

// acceptor serves streams the device opens towards the host. Only sockets
// named in a reverse forward are allowed, so a device cannot reach arbitrary
// host ports.
func (s *Server) acceptor(d *dev) wire.Acceptor {
	return func(service string) func(*wire.Stream) {
		s.mu.Lock()
		allowed := false
		for _, local := range d.reverses {
			allowed = allowed || local == service
		}
		s.mu.Unlock()
		if !allowed {
			return nil
		}
		network, addr, err := socketAddr(service)
		if err != nil {
			return nil
		}
		return func(st *wire.Stream) {
			c, err := net.DialTimeout(network, addr, connectTimeout)
			if err != nil {
				st.Close()
				return
			}
			pipe(c, st)
		}
	}
}

// waitFor answers wait-for-<transport>-<state>: OKAY to accept the request,
// then a second status once the selected device reaches the state.
func (s *Server) waitFor(c net.Conn, sel selector, spec string) {
	transport, want, ok := strings.Cut(spec, "-")
	if !ok {
		fail(c, fmt.Errorf("malformed wait-for request '%s'", spec))
		return
	}
	switch transport {
	case "usb":
		sel.usb = true
	case "any", "local":
	default:
		fail(c, fmt.Errorf("unknown transport '%s'", transport))
		return
	}
	switch want {
	case "device", "recovery", "rescue", "sideload", "bootloader", "any", "disconnect":
	default:
		fail(c, fmt.Errorf("unknown state '%s'", want))
		return
	}

	w := make(chan struct{}, 1)
	s.mu.Lock()
	s.watchers[w] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.watchers, w)
		s.mu.Unlock()
	}()
	gone := make(chan struct{})
	go func() {
		io.Copy(io.Discard, c)
		close(gone)
	}()
	if okay(c) != nil {
		return
	}
	for {
		d, err := s.resolve(sel)
		switch {
		case errors.Is(err, errAmbiguous):
			fail(c, err)
			return
		case err != nil:
			if want == "disconnect" {
				okay(c)
				return
			}
		default:
			s.mu.Lock()
			state, online := d.state, d.conn != nil
			s.mu.Unlock()
			if state == want || (want == "any" && online) {
				okay(c)
				return
			}
		}
		select {
		case <-w:
		case <-gone:
			return
		}
	}
}
