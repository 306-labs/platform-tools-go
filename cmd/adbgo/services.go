package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/306-labs/platform-tools-go/internal/client"
)

func (a *app) wait(args []string) error {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	timeout := fs.Duration("timeout", 0, "give up after this long, e.g. 30s")
	usage := errors.New("usage: adbgo wait [--timeout 30s] [device|recovery|sideload|rescue|bootloader|any|gone]")
	if err := fs.Parse(args); err != nil || fs.NArg() > 1 {
		return usage
	}
	state := "device"
	if fs.NArg() == 1 {
		state = fs.Arg(0)
	}
	if state == "gone" {
		state = "disconnect"
	}
	return a.c.WaitFor(state, *timeout)
}

func (a *app) logcat(args []string) (int, error) {
	cmd := "logcat"
	if len(args) > 0 && args[0] == "--app" {
		if len(args) < 2 {
			return 2, errors.New("usage: adbgo logcat [--app <package>] [logcat options]")
		}
		var out strings.Builder
		code, err := a.c.Shell("pidof -s "+client.Quote(args[1]), client.ShellOptions{Stdout: &out, Stderr: os.Stderr})
		if err != nil {
			return 1, err
		}
		pid := strings.TrimSpace(out.String())
		if code != 0 || pid == "" {
			return 1, fmt.Errorf("%s is not running", args[1])
		}
		cmd += " --pid=" + pid
		args = args[2:]
	}
	for _, arg := range args {
		cmd += " " + client.Quote(arg)
	}
	return a.c.Shell(cmd, client.ShellOptions{Stdout: os.Stdout, Stderr: os.Stderr})
}

// socketSpec lets a bare port number stand for tcp:<port>.
func socketSpec(s string) string {
	if _, err := strconv.ParseUint(s, 10, 16); err == nil {
		return "tcp:" + s
	}
	return s
}

// forward handles both directions: the first socket is on the host for
// "forward" and on the device for "reverse".
func (a *app) forward(name string, args []string) error {
	reverse := name == "reverse"
	near, far := "host", "device"
	if reverse {
		near, far = far, near
	}
	usage := fmt.Errorf(`usage: adbgo %[1]s <%[2]s socket> [%[3]s socket]
       adbgo %[1]s list [--json]
       adbgo %[1]s remove <%[2]s socket>|all
a socket is a port number, tcp:<port>, localabstract:<name> or local:<path>`, name, near, far)
	if len(args) == 0 {
		return usage
	}
	switch args[0] {
	case "list":
		var list []client.Forward
		var err error
		if reverse {
			list, err = a.c.Reverses()
		} else {
			list, err = a.c.Forwards()
		}
		if err != nil {
			return err
		}
		if len(args) > 1 && args[1] == "--json" {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(list)
		}
		if len(list) == 0 {
			fmt.Println("no", name, "sockets")
			return nil
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		if reverse {
			fmt.Fprintln(w, "DEVICE SOCKET\tHOST SOCKET")
			for _, f := range list {
				fmt.Fprintf(w, "%s\t%s\n", f.Remote, f.Local)
			}
		} else {
			fmt.Fprintln(w, "SERIAL\tHOST SOCKET\tDEVICE SOCKET")
			for _, f := range list {
				fmt.Fprintf(w, "%s\t%s\t%s\n", f.Serial, f.Local, f.Remote)
			}
		}
		return w.Flush()
	case "remove":
		if len(args) != 2 {
			return usage
		}
		target := socketSpec(args[1])
		if args[1] == "all" {
			target = ""
		}
		var err error
		if reverse {
			err = a.c.RemoveReverse(target)
		} else {
			err = a.c.RemoveForward(target)
		}
		if err != nil {
			return err
		}
		fmt.Println("removed", args[1])
		return nil
	}
	if len(args) > 2 {
		return usage
	}
	first := socketSpec(args[0])
	second := first
	if len(args) == 2 {
		second = socketSpec(args[1])
	} else if first == "tcp:0" {
		return errors.New("port 0 lets the system pick, so the other side must be given")
	}
	var port string
	var err error
	if reverse {
		port, err = a.c.Reverse(first, second, false)
	} else {
		port, err = a.c.Forward(first, second, false)
	}
	if err != nil {
		return err
	}
	if port != "" {
		first = "tcp:" + port
	}
	fmt.Printf("%s %s -> %s %s\n", near, first, far, second)
	return nil
}

func (a *app) install(args []string) error {
	var flags, apks []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			flags = append(flags, arg)
		} else {
			apks = append(apks, arg)
		}
	}
	if len(apks) == 0 {
		return errors.New(`usage: adbgo install [package manager flags] <apk>...
several APKs are installed together as the splits of one app
common flags: -r replace, -d allow downgrade, -g grant all permissions, -t allow test APKs`)
	}
	t := newTransfer("installed")
	t.begin(strings.Join(apks, " "), 0)
	t.files = len(apks)
	for _, p := range apks {
		if fi, err := os.Stat(p); err == nil {
			t.fileN += fi.Size()
		}
	}
	start := time.Now()
	err := a.c.Install(apks, flags, t.add)
	if err != nil {
		if t.tty {
			fmt.Fprint(os.Stderr, "\r\x1b[K")
		}
		return fmt.Errorf("install failed after %s: %w", time.Since(start).Round(time.Millisecond), err)
	}
	t.finish()
	return nil
}
