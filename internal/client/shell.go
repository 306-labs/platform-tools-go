package client

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
)

// Shell protocol v2 packet ids.
const (
	shStdin      = 0
	shStdout     = 1
	shStderr     = 2
	shExit       = 3
	shCloseStdin = 4
	shWindowSize = 5
)

type ShellOptions struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	PTY            bool
	Term           string
	// Size reports the local terminal size; Resize fires when it changes.
	Size   func() (cols, rows int, ok bool)
	Resize <-chan struct{}
}

// Shell runs cmd (or an interactive shell when empty) and returns its exit code.
// Devices without shell_v2 cannot report one, so 0 is returned for them.
func (c *Client) Shell(cmd string, o ShellOptions) (int, error) {
	feats, err := c.Features()
	if err != nil {
		return 0, err
	}
	if !feats["shell_v2"] {
		return 0, c.legacyShell(cmd, o)
	}

	service := "shell,v2,"
	if o.PTY {
		if o.Term != "" {
			service += "TERM=" + o.Term + ","
		}
		service += "pty:"
	} else {
		service += "raw:"
	}
	conn, err := c.Open(service + cmd)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	var wmu sync.Mutex
	write := func(id byte, data []byte) error {
		buf := make([]byte, 5+len(data))
		buf[0] = id
		binary.LittleEndian.PutUint32(buf[1:], uint32(len(data)))
		copy(buf[5:], data)
		wmu.Lock()
		defer wmu.Unlock()
		_, err := conn.Write(buf)
		return err
	}

	sendSize := func() {
		if cols, rows, ok := o.Size(); ok {
			write(shWindowSize, fmt.Appendf(nil, "%dx%d,0x0", rows, cols))
		}
	}
	if o.PTY && o.Size != nil {
		sendSize()
		if o.Resize != nil {
			go func() {
				for range o.Resize {
					sendSize()
				}
			}()
		}
	}

	if o.Stdin != nil {
		go func() {
			buf := make([]byte, 32<<10)
			for {
				n, err := o.Stdin.Read(buf)
				if n > 0 && write(shStdin, buf[:n]) != nil {
					return
				}
				if err != nil {
					write(shCloseStdin, nil)
					return
				}
			}
		}()
	} else {
		write(shCloseStdin, nil)
	}

	var hdr [5]byte
	for {
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return 0, errors.New("connection to device lost before the command exited")
		}
		data := make([]byte, binary.LittleEndian.Uint32(hdr[1:]))
		if _, err := io.ReadFull(conn, data); err != nil {
			return 0, errors.New("connection to device lost before the command exited")
		}
		switch hdr[0] {
		case shStdout:
			o.Stdout.Write(data)
		case shStderr:
			o.Stderr.Write(data)
		case shExit:
			if len(data) == 0 {
				return 0, errors.New("malformed exit packet from device")
			}
			return int(data[0]), nil
		}
	}
}

func (c *Client) legacyShell(cmd string, o ShellOptions) error {
	conn, err := c.Open("shell:" + cmd)
	if err != nil {
		return err
	}
	defer conn.Close()
	if o.Stdin != nil {
		go io.Copy(conn, o.Stdin)
	}
	_, err = io.Copy(o.Stdout, conn)
	return err
}
