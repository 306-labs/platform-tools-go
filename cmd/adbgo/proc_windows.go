package main

import (
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

const (
	detachedProcess       = 0x00000008
	createNewProcessGroup = 0x00000200
)

// detach keeps the background server alive after the console closes.
func detach(p *exec.Cmd) {
	p.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcess | createNewProcessGroup}
}

func addMode(f *os.File, flag uint32) {
	h := windows.Handle(f.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) == nil {
		windows.SetConsoleMode(h, mode|flag)
	}
}

// Older consoles print escape sequences literally unless asked not to.
func consoleInit() {
	addMode(os.Stdout, windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
	addMode(os.Stderr, windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
}

// rawInput makes arrow and function keys arrive as the escape sequences the
// remote shell expects. term.Restore puts the old mode back.
func rawInput(fd int) { addMode(os.Stdin, windows.ENABLE_VIRTUAL_TERMINAL_INPUT) }

func termName() string {
	if t := os.Getenv("TERM"); t != "" {
		return t
	}
	return "xterm-256color"
}

// The console size can only be read from an output handle.
func sizeFd() int { return int(os.Stdout.Fd()) }

// Windows has no SIGWINCH, so poll.
func watchResize(resize chan<- struct{}) {
	go func() {
		w, h, _ := term.GetSize(sizeFd())
		for range time.Tick(500 * time.Millisecond) {
			nw, nh, err := term.GetSize(sizeFd())
			if err != nil || (nw == w && nh == h) {
				continue
			}
			w, h = nw, nh
			select {
			case resize <- struct{}{}:
			default:
			}
		}
	}()
}
