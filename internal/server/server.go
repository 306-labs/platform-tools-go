// Package server implements the adb host server: it owns device connections
// and speaks the stock smart-socket protocol to clients.
package server

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/306-labs/platform-tools-go/internal/auth"
	"github.com/306-labs/platform-tools-go/internal/device"
	"github.com/306-labs/platform-tools-go/internal/usb"
	"github.com/306-labs/platform-tools-go/internal/wire"
)

// Stock clients refuse to talk to a server reporting a different version.
const protocolVersion = 41

const connectTimeout = 10 * time.Second

type dev struct {
	id     uint64
	serial string
	state  string
	// usbPath is the sysfs port path for USB devices, empty for TCP ones.
	usbPath string
	t       wire.Transport
	conn    *device.Conn
	// reverses maps device-side sockets to the host sockets they may open.
	reverses map[string]string
}

type Server struct {
	keys []*auth.Key

	mu       sync.Mutex
	devs     map[string]*dev
	nextID   uint64
	watchers map[chan struct{}]struct{}
	forwards map[string]*forward
	ln       net.Listener
	closed   bool
}

func New(keys ...*auth.Key) *Server {
	return &Server{keys: keys, devs: map[string]*dev{}, watchers: map[chan struct{}]struct{}{}, forwards: map[string]*forward{}}
}

// Serve accepts clients until Close is called.
func (s *Server) Serve(ln net.Listener) error {
	s.mu.Lock()
	s.ln = ln
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return ln.Close()
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return nil
			}
			return err
		}
		go s.handle(c)
	}
}

func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	ln := s.ln
	devs := make([]*dev, 0, len(s.devs))
	for _, d := range s.devs {
		devs = append(devs, d)
	}
	s.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
	for _, d := range devs {
		s.remove(d)
	}
}

func (s *Server) notifyLocked() {
	for w := range s.watchers {
		select {
		case w <- struct{}{}:
		default:
		}
	}
}

func (s *Server) remove(d *dev) {
	s.mu.Lock()
	if s.devs[d.serial] == d {
		delete(s.devs, d.serial)
		s.notifyLocked()
	}
	t := d.t
	s.mu.Unlock()
	s.removeForwards("", d)
	if t != nil {
		t.Close()
	}
}

func normalizeAddr(addr string) string {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return net.JoinHostPort(addr, "5555")
	}
	return addr
}

// Connect attaches a TCP device and returns the stock-style status message.
func (s *Server) Connect(addr string) string {
	addr = normalizeAddr(addr)
	s.mu.Lock()
	if _, ok := s.devs[addr]; ok {
		s.mu.Unlock()
		return "already connected to " + addr
	}
	s.nextID++
	d := &dev{id: s.nextID, serial: addr, state: "offline"}
	s.devs[addr] = d
	s.notifyLocked()
	s.mu.Unlock()

	nc, err := net.DialTimeout("tcp", addr, connectTimeout)
	if err != nil {
		s.remove(d)
		return fmt.Sprintf("failed to connect to %s: %v", addr, err)
	}
	t := wire.NewStreamTransport(nc)
	s.mu.Lock()
	gone := s.devs[addr] != d
	d.t = t
	s.mu.Unlock()
	if gone {
		t.Close()
		return "failed to connect to " + addr + ": disconnected"
	}

	ready := make(chan error, 2)
	go s.run(d, t, ready)

	select {
	case err := <-ready:
		if err != nil {
			return fmt.Sprintf("failed to connect to %s: %v", addr, err)
		}
	case <-time.After(connectTimeout):
		s.remove(d)
		return "failed to connect to " + addr + ": handshake timed out"
	}
	s.mu.Lock()
	state := d.state
	s.mu.Unlock()
	if state == "unauthorized" {
		return "failed to authenticate to " + addr
	}
	return "connected to " + addr
}

// run handshakes with a registered device and keeps it listed until the
// connection ends. ready gets at most two values: one when the device turns
// out to need approval, and one when the handshake finishes.
func (s *Server) run(d *dev, t wire.Transport, ready chan<- error) {
	conn, err := device.Handshake(t, device.Options{
		Keys:   s.keys,
		Accept: s.acceptor(d),
		OnUnauthorized: func() {
			s.mu.Lock()
			d.state = "unauthorized"
			s.notifyLocked()
			s.mu.Unlock()
			ready <- nil
		},
	})
	if err != nil {
		s.remove(d)
		ready <- err
		return
	}
	s.mu.Lock()
	d.conn = conn
	d.state = conn.State
	s.notifyLocked()
	s.mu.Unlock()
	ready <- nil
	<-conn.Done()
	s.remove(d)
}

const usbScanInterval = time.Second

// WatchUSB attaches adb devices as they are plugged in. It claims their adb
// interface, so only one adb server can use a device at a time.
func (s *Server) WatchUSB(logf func(format string, args ...any)) {
	go func() {
		// Keyed by port path and device number: a re-enumerated device is a new attempt.
		var mu sync.Mutex
		tried := map[string]bool{}
		for {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return
			}
			infos, err := usb.List(usb.ProtocolADB)
			if err != nil {
				logf("usb: %v", err)
				return
			}
			present := map[string]bool{}
			for _, info := range infos {
				key := fmt.Sprintf("%s#%d", info.Path, info.Dev)
				present[key] = true
				mu.Lock()
				seen := tried[key]
				tried[key] = true
				mu.Unlock()
				if seen {
					continue
				}
				var detached func()
				// Windows has no device number, so a device that re-enumerates
				// between scans keeps its key and has to be forgotten by hand.
				if info.Dev == 0 {
					detached = func() {
						mu.Lock()
						delete(tried, key)
						mu.Unlock()
					}
				}
				s.attachUSB(info, logf, detached)
			}
			mu.Lock()
			for key := range tried {
				if !present[key] {
					delete(tried, key)
				}
			}
			mu.Unlock()
			time.Sleep(usbScanInterval)
		}
	}()
}

func (s *Server) attachUSB(info usb.Info, logf func(string, ...any), detached func()) {
	serial := info.Serial
	if serial == "" {
		serial = "usb:" + info.Path
	}
	d := &dev{serial: serial, state: "offline", usbPath: info.Path}
	u, err := usb.Open(info)
	switch {
	case errors.Is(err, usb.ErrPermission):
		d.state = "no permissions"
	case err != nil:
		logf("usb: %s (%s): %v", serial, info.Path, err)
		return
	}
	s.mu.Lock()
	if _, dup := s.devs[serial]; dup || s.closed {
		s.mu.Unlock()
		if u != nil {
			u.Close()
		}
		return
	}
	s.nextID++
	d.id = s.nextID
	s.devs[serial] = d
	if u != nil {
		d.t = usb.ADB(u)
	}
	s.notifyLocked()
	s.mu.Unlock()
	logf("usb: attached %s (%s), %s", serial, info.Path, d.state)

	if u == nil {
		// Nothing to read from, so poll for the unplug.
		go func() {
			for ; ; time.Sleep(usbScanInterval) {
				infos, _ := usb.List(usb.ProtocolADB)
				still := false
				for _, i := range infos {
					still = still || (i.Path == info.Path && i.Dev == info.Dev)
				}
				if !still {
					s.remove(d)
					return
				}
			}
		}()
		return
	}
	ready := make(chan error, 2)
	go func() {
		s.run(d, d.t, ready)
		logf("usb: detached %s (%s)", serial, info.Path)
		if detached != nil {
			detached()
		}
	}()
}

func (s *Server) Disconnect(addr string) (string, error) {
	if addr == "" {
		s.mu.Lock()
		devs := make([]*dev, 0, len(s.devs))
		for _, d := range s.devs {
			devs = append(devs, d)
		}
		s.mu.Unlock()
		for _, d := range devs {
			s.remove(d)
		}
		return "disconnected everything", nil
	}
	addr = normalizeAddr(addr)
	s.mu.Lock()
	d := s.devs[addr]
	s.mu.Unlock()
	if d == nil {
		return "", fmt.Errorf("no such device '%s'", addr)
	}
	s.remove(d)
	return "disconnected " + addr, nil
}

func (s *Server) list(long bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	devs := make([]*dev, 0, len(s.devs))
	for _, d := range s.devs {
		devs = append(devs, d)
	}
	sort.Slice(devs, func(i, j int) bool { return devs[i].id < devs[j].id })
	var b strings.Builder
	for _, d := range devs {
		if !long {
			fmt.Fprintf(&b, "%s\t%s\n", d.serial, d.state)
			continue
		}
		fmt.Fprintf(&b, "%-22s %s", d.serial, d.state)
		if d.usbPath != "" {
			fmt.Fprintf(&b, " usb:%s", d.usbPath)
		}
		if d.conn != nil {
			// Fields are space-separated on the wire, so stock adb turns spaces into underscores.
			p := func(k string) string { return strings.ReplaceAll(d.conn.Props[k], " ", "_") }
			fmt.Fprintf(&b, " product:%s model:%s device:%s",
				p("ro.product.name"), p("ro.product.model"), p("ro.product.device"))
		}
		fmt.Fprintf(&b, " transport_id:%d\n", d.id)
	}
	return b.String()
}

var errAmbiguous = errors.New("more than one device/emulator")

type selector struct {
	serial string
	id     uint64
	usb    bool
}

func (s *Server) resolve(sel selector) (*dev, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case sel.serial != "":
		if d := s.devs[sel.serial]; d != nil {
			return d, nil
		}
		return nil, fmt.Errorf("device '%s' not found", sel.serial)
	case sel.id != 0:
		for _, d := range s.devs {
			if d.id == sel.id {
				return d, nil
			}
		}
		return nil, fmt.Errorf("no device with transport id '%d'", sel.id)
	}
	var found *dev
	for _, d := range s.devs {
		if sel.usb && d.usbPath == "" {
			continue
		}
		if found != nil {
			return nil, errAmbiguous
		}
		found = d
	}
	if found == nil {
		return nil, errors.New("no devices/emulators found")
	}
	return found, nil
}

// online returns the device's connection, or why services cannot be opened on it.
func (s *Server) online(d *dev) (*device.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case d.conn != nil:
		return d.conn, nil
	case d.state == "unauthorized":
		return nil, errors.New("device unauthorized.\nAccept the USB debugging prompt on the device, then retry.")
	case d.state == "no permissions":
		return nil, errors.New("no permissions to open the USB device; check your udev rules")
	}
	return nil, errors.New("device offline")
}

// splitSerial separates "<serial>:<request>". TCP serials contain a colon themselves.
func (s *Server) splitSerial(rest string) (serial, req string) {
	s.mu.Lock()
	known := make([]string, 0, len(s.devs))
	for k := range s.devs {
		known = append(known, k)
	}
	s.mu.Unlock()
	sort.Slice(known, func(i, j int) bool { return len(known[i]) > len(known[j]) })
	for _, k := range known {
		if strings.HasPrefix(rest, k+":") {
			return k, rest[len(k)+1:]
		}
	}
	serial, req, _ = strings.Cut(rest, ":")
	if port, after, ok := strings.Cut(req, ":"); ok {
		if _, err := strconv.ParseUint(port, 10, 16); err == nil {
			return serial + ":" + port, after
		}
	}
	return serial, req
}

func okay(c net.Conn) error {
	_, err := c.Write([]byte("OKAY"))
	return err
}

func fail(c net.Conn, err error) {
	fmt.Fprintf(c, "FAIL%04x%s", len(err.Error()), err.Error())
}

func okayData(c net.Conn, data string) error {
	_, err := fmt.Fprintf(c, "OKAY%04x%s", len(data), data)
	return err
}

func readRequest(c net.Conn) (string, error) {
	var l [4]byte
	if _, err := io.ReadFull(c, l[:]); err != nil {
		return "", err
	}
	n, err := strconv.ParseUint(string(l[:]), 16, 16)
	if err != nil {
		return "", errors.New("malformed request length")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(c, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

func (s *Server) handle(c net.Conn) {
	defer c.Close()
	var target *dev
	for {
		req, err := readRequest(c)
		if err != nil {
			return
		}
		if target != nil {
			// Stock clients select a transport and then send some host
			// requests (forward, killforward) down the same connection.
			if cmd, ok := strings.CutPrefix(req, "host:"); ok {
				if _, _, err := s.hostRequest(c, selector{id: target.id}, cmd); err != nil {
					fail(c, err)
				}
				return
			}
			s.proxy(c, target, req)
			return
		}

		var sel selector
		var cmd string
		switch {
		case strings.HasPrefix(req, "host-serial:"):
			sel.serial, cmd = s.splitSerial(req[len("host-serial:"):])
		case strings.HasPrefix(req, "host-transport-id:"):
			idStr, rest, _ := strings.Cut(req[len("host-transport-id:"):], ":")
			sel.id, _ = strconv.ParseUint(idStr, 10, 64)
			cmd = rest
		case strings.HasPrefix(req, "host-usb:"):
			sel.usb, cmd = true, req[len("host-usb:"):]
		case strings.HasPrefix(req, "host-local:"):
			cmd = req[len("host-local:"):]
		case strings.HasPrefix(req, "host:"):
			cmd = req[len("host:"):]
		default:
			fail(c, errors.New("no device selected; send host:transport first"))
			return
		}

		d, done, err := s.hostRequest(c, sel, cmd)
		if err != nil {
			fail(c, err)
			return
		}
		if done {
			return
		}
		target = d
	}
}

// hostRequest handles one host service. It returns the device when the request
// selected a transport, or done when the connection should be closed.
func (s *Server) hostRequest(c net.Conn, sel selector, cmd string) (target *dev, done bool, err error) {
	arg := func(prefix string) (string, bool) { return strings.CutPrefix(cmd, prefix) }

	switch cmd {
	case "version":
		return nil, true, okayData(c, fmt.Sprintf("%04x", protocolVersion))
	case "kill":
		okay(c)
		s.Close()
		return nil, true, nil
	case "devices", "devices-l":
		return nil, true, okayData(c, s.list(cmd == "devices-l"))
	case "track-devices", "track-devices-l":
		s.track(c, cmd == "track-devices-l")
		return nil, true, nil
	case "host-features":
		return nil, true, okayData(c, strings.Join(device.HostFeatures, ","))
	case "transport-any", "transport-local", "transport-usb", "tport:any", "tport:local", "tport:usb":
		sel.usb = strings.HasSuffix(cmd, "usb")
		return s.selectTransport(c, sel, strings.HasPrefix(cmd, "tport:"))
	case "features", "get-state", "get-serialno", "get-devpath":
		d, err := s.resolve(sel)
		if err != nil {
			return nil, true, err
		}
		switch cmd {
		case "get-serialno":
			return nil, true, okayData(c, d.serial)
		case "get-devpath":
			if d.usbPath != "" {
				return nil, true, okayData(c, "usb:"+d.usbPath)
			}
			return nil, true, okayData(c, d.serial)
		case "get-state":
			s.mu.Lock()
			state := d.state
			s.mu.Unlock()
			return nil, true, okayData(c, state)
		}
		conn, err := s.online(d)
		if err != nil {
			return nil, true, err
		}
		var feats []string
		for _, f := range conn.Features {
			if slices.Contains(device.HostFeatures, f) {
				feats = append(feats, f)
			}
		}
		return nil, true, okayData(c, strings.Join(feats, ","))
	}

	if cmd == "list-forward" {
		return nil, true, okayData(c, s.listForwards())
	}
	if cmd == "killforward-all" || strings.HasPrefix(cmd, "forward:") || strings.HasPrefix(cmd, "killforward:") {
		s.forwardRequest(c, sel, cmd)
		return nil, true, nil
	}
	if a, ok := arg("wait-for-"); ok {
		s.waitFor(c, sel, a)
		return nil, true, nil
	}
	if a, ok := arg("connect:"); ok {
		return nil, true, okayData(c, s.Connect(a))
	}
	if a, ok := arg("disconnect:"); ok {
		msg, err := s.Disconnect(a)
		if err != nil {
			return nil, true, err
		}
		return nil, true, okayData(c, msg)
	}
	if a, ok := arg("transport:"); ok {
		return s.selectTransport(c, selector{serial: a}, false)
	}
	if a, ok := arg("tport:serial:"); ok {
		return s.selectTransport(c, selector{serial: a}, true)
	}
	if a, ok := arg("transport-id:"); ok {
		id, _ := strconv.ParseUint(a, 10, 64)
		if id == 0 {
			return nil, true, fmt.Errorf("invalid transport id '%s'", a)
		}
		return s.selectTransport(c, selector{id: id}, false)
	}
	return nil, true, fmt.Errorf("unsupported host service '%s'", cmd)
}

func (s *Server) selectTransport(c net.Conn, sel selector, sendID bool) (*dev, bool, error) {
	d, err := s.resolve(sel)
	if err != nil {
		return nil, true, err
	}
	if _, err := s.online(d); err != nil {
		return nil, true, err
	}
	if err := okay(c); err != nil {
		return nil, true, nil
	}
	if sendID {
		var id [8]byte
		binary.LittleEndian.PutUint64(id[:], d.id)
		c.Write(id[:])
	}
	return d, false, nil
}

func (s *Server) track(c net.Conn, long bool) {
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
		l := s.list(long)
		if _, err := fmt.Fprintf(c, "%04x%s", len(l), l); err != nil {
			return
		}
		select {
		case <-w:
		case <-gone:
			return
		}
	}
}

func (s *Server) proxy(c net.Conn, d *dev, service string) {
	conn, err := s.online(d)
	if err != nil {
		fail(c, err)
		return
	}
	if req, ok := strings.CutPrefix(service, "reverse:"); ok {
		s.noteReverse(d, req)
	}
	st, err := conn.Open(service)
	if err != nil {
		fail(c, err)
		return
	}
	if okay(c) != nil {
		st.Close()
		return
	}
	if req, ok := strings.CutPrefix(service, "reverse:forward:"); ok {
		if remote, local, ok := reverseSpec(req); ok && remote == "tcp:0" {
			if s.relayReversePort(c, st, d, local) != nil {
				st.Close()
				return
			}
		}
	}
	pipe(c, st)
}
