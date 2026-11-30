//go:build !windows

package main

import (
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

// detach keeps the background server alive after the terminal closes.
func detach(p *exec.Cmd) { p.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

func consoleInit() {}

func rawInput(fd int) {}

func termName() string { return os.Getenv("TERM") }

func sizeFd() int { return int(os.Stdin.Fd()) }

func watchResize(resize chan<- struct{}) {
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	go func() {
		for range winch {
			select {
			case resize <- struct{}{}:
			default:
			}
		}
	}()
}
