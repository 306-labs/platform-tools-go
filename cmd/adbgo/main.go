// adbgo is an adb client and server in one binary.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/306-labs/platform-tools-go/internal/auth"
	"github.com/306-labs/platform-tools-go/internal/client"
	"github.com/306-labs/platform-tools-go/internal/server"
)

const usageText = `adbgo - Android Debug Bridge, reimplemented

Usage: adbgo [-s serial] [-H host] [-P port] <command> [args]

Devices
  devices [--json]            list connected devices
  connect <host[:port]>       attach a device over TCP (default port 5555)
  disconnect [host[:port]]    detach one TCP device, or all of them

Device commands
  shell [-t|-T] [command]     run a command, or an interactive shell
  push <local>... <remote>    copy files or directories to the device
  pull <remote> [local]       copy a file or directory from the device
  ls <remote>                 list a directory on the device
  sideload <package.zip>      install an OTA package on a device in sideload mode
  reboot [bootloader|recovery|sideload|sideload-auto-reboot]
  install [flags] <apk>...    install an app; several APKs are its splits
  logcat [--app <package>] [logcat options]
                              show the device log, optionally for one app
  forward <host socket> [device socket]
                              carry host connections to the device
  reverse <device socket> [host socket]
                              carry device connections to the host
  forward|reverse list|remove <socket>|remove all
  wait [--timeout 30s] [device|recovery|sideload|bootloader|any|gone]
                              block until the device reaches a state

Server
  server start|stop|status    manage the background server
  server run [--key file] [--no-usb]
                              run the server in the foreground

  version, --version          print the adbgo version

Environment: ANDROID_SERIAL, ANDROID_ADB_SERVER_PORT
Deprecated, accepted with a warning: ADB_SERVER_SOCKET=tcp:[<host>:]<port>, which
  -H and -P override
`

// Set by the release build with -ldflags "-X main.version=...".
var version = "dev"

type app struct {
	c          *client.Client
	host, port string
}

func main() { os.Exit(run(os.Args[1:])) }

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// serverSocket reads stock adb's ADB_SERVER_SOCKET: tcp:<port> or
// tcp:<host>:<port>. The server only listens on TCP, so stock's other socket
// kinds are refused.
func serverSocket(spec string) (host, port string, err error) {
	bad := fmt.Errorf("ADB_SERVER_SOCKET=%s: want tcp:<port> or tcp:<host>:<port>", spec)
	rest, ok := strings.CutPrefix(spec, "tcp:")
	if !ok {
		return "", "", bad
	}
	host, port = "127.0.0.1", rest
	if strings.Contains(rest, ":") {
		if host, port, err = net.SplitHostPort(rest); err != nil || host == "" {
			return "", "", bad
		}
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", "", bad
	}
	return host, port, nil
}

func run(args []string) int {
	consoleInit()
	fs := flag.NewFlagSet("adbgo", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usageText) }
	serial := fs.String("s", os.Getenv("ANDROID_SERIAL"), "")
	host := fs.String("H", "127.0.0.1", "")
	port := fs.String("P", envOr("ANDROID_ADB_SERVER_PORT", "5037"), "")
	showVersion := fs.Bool("version", false, "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		fmt.Println("adbgo", version)
		return 0
	}
	// -H and -P win, which also keeps the server this starts on the address it
	// was given: it inherits the variable.
	flagged := false
	fs.Visit(func(f *flag.Flag) { flagged = flagged || f.Name == "H" || f.Name == "P" })
	if spec := os.Getenv("ADB_SERVER_SOCKET"); spec != "" && !flagged {
		h, p, err := serverSocket(spec)
		if err != nil {
			fmt.Fprintln(os.Stderr, "adbgo:", err)
			return 2
		}
		fmt.Fprintln(os.Stderr, "adbgo: ADB_SERVER_SOCKET is deprecated and will be removed; use -H and -P, or ANDROID_ADB_SERVER_PORT")
		*host, *port = h, p
	}
	args = fs.Args()
	if len(args) == 0 {
		fs.Usage()
		return 2
	}
	a := &app{
		c:    &client.Client{Addr: net.JoinHostPort(*host, *port), Serial: *serial},
		host: *host,
		port: *port,
	}

	cmd, args := args[0], args[1:]
	var err error
	code := 0
	if cmd == "server" {
		err = a.server(args)
	} else if cmd == "help" {
		fmt.Print(usageText)
	} else if cmd == "version" {
		fmt.Println("adbgo", version)
	} else if err = a.ensureServer(); err == nil {
		switch cmd {
		case "devices":
			err = a.devices(args)
		case "connect":
			err = a.connect(args)
		case "disconnect":
			err = a.disconnect(args)
		case "shell":
			code, err = a.shell(args)
		case "push":
			err = a.push(args)
		case "pull":
			err = a.pull(args)
		case "ls":
			err = a.ls(args)
		case "sideload":
			err = a.sideload(args)
		case "reboot":
			err = a.reboot(args)
		case "wait":
			err = a.wait(args)
		case "logcat":
			code, err = a.logcat(args)
		case "forward", "reverse":
			err = a.forward(cmd, args)
		case "install":
			err = a.install(args)
		default:
			fmt.Fprintf(os.Stderr, "adbgo: unknown command %q\n\n", cmd)
			fs.Usage()
			return 2
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "adbgo:", err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

func (a *app) serverUp() bool {
	c, err := net.DialTimeout("tcp", a.c.Addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func (a *app) logPath() string {
	dir := envOr("XDG_RUNTIME_DIR", os.TempDir())
	return filepath.Join(dir, "adbgo-"+a.port+".log")
}

// ensureServer starts a background server when none is listening locally.
func (a *app) ensureServer() error {
	if a.serverUp() {
		return nil
	}
	if a.host != "127.0.0.1" && a.host != "localhost" {
		return fmt.Errorf("no server at %s", a.c.Addr)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	log, err := os.OpenFile(a.logPath(), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	p := exec.Command(self, "-H", a.host, "-P", a.port, "server", "run")
	p.Stdout, p.Stderr = log, log
	detach(p)
	if err := p.Start(); err != nil {
		return fmt.Errorf("starting server: %w", err)
	}
	p.Process.Release()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if a.serverUp() {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("server did not come up; see %s", a.logPath())
}

func (a *app) server(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: adbgo server start|stop|status|run")
	}
	switch args[0] {
	case "start":
		if a.serverUp() {
			fmt.Println("server already running on", a.c.Addr)
			return nil
		}
		if err := a.ensureServer(); err != nil {
			return err
		}
		fmt.Println("server started on", a.c.Addr)
	case "stop":
		if !a.serverUp() {
			fmt.Println("server is not running")
			return nil
		}
		if err := a.c.Kill(); err != nil {
			return err
		}
		fmt.Println("server stopped")
	case "status":
		if !a.serverUp() {
			return fmt.Errorf("no server on %s", a.c.Addr)
		}
		v, err := a.c.ServerVersion()
		if err != nil {
			return err
		}
		fmt.Printf("server running on %s (protocol version %d)\n", a.c.Addr, v)
	case "run":
		fs := flag.NewFlagSet("server run", flag.ContinueOnError)
		keyPath := fs.String("key", auth.DefaultPath(), "private key file")
		noUSB := fs.Bool("no-usb", false, "do not attach USB devices")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		key, err := auth.LoadOrCreate(*keyPath)
		if err != nil {
			return fmt.Errorf("loading key: %w", err)
		}
		ln, err := net.Listen("tcp", a.c.Addr)
		if err != nil {
			return err
		}
		srv := server.New(key)
		if !*noUSB {
			srv.WatchUSB(log.Printf)
		}
		return srv.Serve(ln)
	default:
		return fmt.Errorf("unknown server command %q", args[0])
	}
	return nil
}

func (a *app) devices(args []string) error {
	fs := flag.NewFlagSet("devices", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	devs, err := a.c.Devices()
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(devs)
	}
	if len(devs) == 0 {
		fmt.Println("no devices connected")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SERIAL\tSTATE\tMODEL\tPRODUCT\tDEVICE")
	for _, d := range devs {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", d.Serial, d.State,
			strings.ReplaceAll(d.Model, "_", " "), d.Product, d.Device)
	}
	w.Flush()
	for _, d := range devs {
		if d.State == "unauthorized" {
			fmt.Fprintf(os.Stderr, "\n%s: accept the debugging prompt on the device to authorize this computer\n", d.Serial)
		}
	}
	return nil
}

func (a *app) connect(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: adbgo connect <host[:port]>")
	}
	msg, err := a.c.Connect(args[0])
	if err != nil {
		return err
	}
	if strings.HasPrefix(msg, "failed to authenticate to ") {
		serial := strings.TrimPrefix(msg, "failed to authenticate to ")
		fmt.Fprintf(os.Stderr, "waiting for approval: accept the debugging prompt on %s (Ctrl-C to stop waiting)\n", serial)
		if err := a.waitAuthorized(serial, approvalTimeout); err != nil {
			return err
		}
		msg = "connected to " + serial
	}
	if strings.HasPrefix(msg, "failed") {
		return errors.New(msg)
	}
	fmt.Println(msg)
	return nil
}

const approvalTimeout = 60 * time.Second

func (a *app) waitAuthorized(serial string, timeout time.Duration) error {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		devs, err := a.c.Devices()
		if err != nil {
			return err
		}
		state := ""
		for _, d := range devs {
			if d.Serial == serial {
				state = d.State
			}
		}
		switch state {
		case "unauthorized":
		case "":
			return fmt.Errorf("%s disconnected before it was approved", serial)
		default:
			return nil
		}
	}
	return fmt.Errorf("%s was not approved in time; it stays listed as unauthorized until you accept the prompt", serial)
}

func (a *app) disconnect(args []string) error {
	if len(args) > 1 {
		return errors.New("usage: adbgo disconnect [host[:port]]")
	}
	addr := ""
	if len(args) == 1 {
		addr = args[0]
	}
	msg, err := a.c.Disconnect(addr)
	if err != nil {
		return err
	}
	fmt.Println(msg)
	return nil
}

func (a *app) shell(args []string) (int, error) {
	fs := flag.NewFlagSet("shell", flag.ContinueOnError)
	forcePTY := fs.Bool("t", false, "allocate a pty")
	noPTY := fs.Bool("T", false, "do not allocate a pty")
	if err := fs.Parse(args); err != nil {
		return 2, err
	}
	cmd := strings.Join(fs.Args(), " ")
	stdinTTY := term.IsTerminal(int(os.Stdin.Fd()))

	o := client.ShellOptions{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	o.PTY = !*noPTY && (*forcePTY || (cmd == "" && stdinTTY))
	if o.PTY && stdinTTY {
		fd := int(os.Stdin.Fd())
		o.Term = termName()
		o.Size = func() (int, int, bool) {
			cols, rows, err := term.GetSize(sizeFd())
			return cols, rows, err == nil
		}
		resize := make(chan struct{}, 1)
		o.Resize = resize
		watchResize(resize)
		old, err := term.MakeRaw(fd)
		if err != nil {
			return 1, err
		}
		defer term.Restore(fd, old)
		rawInput(fd)
	}
	return a.c.Shell(cmd, o)
}

func (a *app) ls(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: adbgo ls <remote>")
	}
	s, err := a.c.Sync()
	if err != nil {
		return err
	}
	defer s.Close()
	entries, err := s.List(args[0])
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	for _, e := range entries {
		name, size := e.Name, humanSize(e.Size)
		mode := os.FileMode(e.Mode & 0o777)
		switch {
		case e.IsDir():
			name, size, mode = name+"/", "-", mode|os.ModeDir
		case e.IsSymlink():
			mode |= os.ModeSymlink
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t %s\n", mode, size, e.ModTime.Format("2006-01-02 15:04"), name)
	}
	return w.Flush()
}

func (a *app) reboot(args []string) error {
	target := ""
	if len(args) == 1 {
		target = args[0]
	}
	switch {
	case len(args) > 1:
		return errors.New("usage: adbgo reboot [bootloader|recovery|sideload|sideload-auto-reboot]")
	case target != "" && target != "bootloader" && target != "recovery" && target != "sideload" && target != "sideload-auto-reboot":
		return fmt.Errorf("unknown reboot target %q", target)
	}
	if err := a.c.Reboot(target); err != nil {
		return err
	}
	fmt.Println(strings.TrimSpace("rebooting " + target))
	return nil
}

func (a *app) sideload(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: adbgo sideload <package.zip>")
	}
	f, err := os.Open(args[0])
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Size() == 0 {
		return fmt.Errorf("%s is not a package file", args[0])
	}
	size, name := fi.Size(), filepath.Base(args[0])

	tty := term.IsTerminal(int(os.Stderr.Fd()))
	start, last := time.Now(), time.Time{}
	var total int64
	pushed := false
	err = a.c.Sideload(f, size, func(served int64) {
		total = served
		// The device can hold the connection open long after it has the whole file.
		if !pushed && served >= size {
			pushed = true
			if tty {
				fmt.Fprint(os.Stderr, "\r\x1b[K")
			}
			fmt.Fprintln(os.Stderr, "file pushed; if this hangs, check the phone screen")
		}
		if !tty || time.Since(last) < 100*time.Millisecond {
			return
		}
		last = time.Now()
		// Recovery reads the package more than once, so this is a ratio, not a percentage done.
		fmt.Fprintf(os.Stderr, "\r\x1b[Kserving %s: %s sent (%.2fx of %s)", name,
			humanSize(served), float64(served)/float64(size), humanSize(size))
	})
	if tty {
		fmt.Fprint(os.Stderr, "\r\x1b[K")
	}
	if err != nil {
		return err
	}
	fmt.Printf("device finished reading %s: %s sent (%.2fx) in %s\n", name, humanSize(total),
		float64(total)/float64(size), time.Since(start).Round(time.Second))
	fmt.Println("check the device screen for the install result")
	return nil
}
