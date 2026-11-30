package client

import (
	"fmt"
	"io"
	"strconv"
)

// Recovery asks for the package in blocks of this size.
const sideloadBlock = 64 << 10

// Sideload serves a package to a device in sideload mode. The device pulls
// blocks in whatever order it likes, usually reading the package more than
// once, so served counts bytes sent rather than progress through the file.
// A nil error means the device finished reading, not that the install succeeded.
func (c *Client) Sideload(r io.ReaderAt, size int64, progress func(served int64)) error {
	conn, err := c.Open(fmt.Sprintf("sideload-host:%d:%d", size, sideloadBlock))
	if err != nil {
		return fmt.Errorf("device did not accept the sideload (is it in sideload mode?): %w", err)
	}
	defer conn.Close()

	buf := make([]byte, sideloadBlock)
	var req [8]byte
	var served int64
	for {
		if _, err := io.ReadFull(conn, req[:]); err != nil {
			return fmt.Errorf("connection to device lost after serving %d bytes: %w", served, err)
		}
		switch string(req[:]) {
		case "DONEDONE":
			return nil
		case "FAILFAIL":
			return fmt.Errorf("device reported that the sideload failed")
		}
		block, err := strconv.ParseInt(string(req[:]), 10, 64)
		off := block * sideloadBlock
		if err != nil || off >= size {
			return fmt.Errorf("device asked for invalid block %q", req[:])
		}
		n := min(sideloadBlock, size-off)
		if _, err := r.ReadAt(buf[:n], off); err != nil && err != io.EOF {
			return fmt.Errorf("reading package: %w", err)
		}
		if _, err := conn.Write(buf[:n]); err != nil {
			return fmt.Errorf("connection to device lost after serving %d bytes: %w", served, err)
		}
		served += n
		if progress != nil {
			progress(served)
		}
	}
}

// Reboot target is "", "bootloader", "recovery", "sideload" or "sideload-auto-reboot".
func (c *Client) Reboot(target string) error {
	conn, err := c.Open("reboot:" + target)
	if err != nil {
		return err
	}
	defer conn.Close()
	io.Copy(io.Discard, conn)
	return nil
}
