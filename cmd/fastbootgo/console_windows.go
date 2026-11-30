package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// Older consoles print the progress line's escape sequences literally unless asked not to.
func consoleInit() {
	h := windows.Handle(os.Stderr.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) == nil {
		windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
	}
}
