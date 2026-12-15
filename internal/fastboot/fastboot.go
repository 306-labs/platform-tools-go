// Package fastboot implements the host side of the fastboot protocol.
package fastboot

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/306-labs/platform-tools-go/internal/sparse"
)

// Transport carries fastboot packets. Recv returns exactly one response.
type Transport interface {
	Send(b []byte) error
	Recv() ([]byte, error)
	SendData(r io.Reader, size int64, progress func(int64)) error
	// RecvData reads exactly size bytes of a device-to-host data phase.
	RecvData(w io.Writer, size int64, progress func(int64)) error
	Close() error
}

// RemoteError is a FAIL response from the device.
type RemoteError struct{ Msg string }

func (e *RemoteError) Error() string { return "remote: " + e.Msg }

type Conn struct {
	t Transport
	// Info receives INFO and TEXT messages the device sends while a command runs.
	Info func(string)
}

func New(t Transport) *Conn { return &Conn{t: t} }

func (c *Conn) Close() error { return c.t.Close() }

func (c *Conn) response() (kind, msg string, err error) {
	b, err := c.t.Recv()
	if err != nil {
		return "", "", fmt.Errorf("reading response: %w", err)
	}
	if len(b) < 4 {
		return "", "", fmt.Errorf("malformed response %q", b)
	}
	return string(b[:4]), string(b[4:]), nil
}

// wait reads responses until one of the terminal kinds arrives.
func (c *Conn) wait(want string) (string, error) {
	for {
		kind, msg, err := c.response()
		if err != nil {
			return "", err
		}
		switch kind {
		case "INFO", "TEXT":
			if c.Info != nil {
				c.Info(msg)
			}
		case "FAIL":
			return "", &RemoteError{msg}
		case want:
			return msg, nil
		default:
			return "", fmt.Errorf("unexpected %s response (%q)", kind, msg)
		}
	}
}

// Command runs a command and returns the text of its OKAY response.
func (c *Conn) Command(cmd string) (string, error) {
	if err := c.t.Send([]byte(cmd)); err != nil {
		return "", err
	}
	return c.wait("OKAY")
}

func (c *Conn) GetVar(name string) (string, error) { return c.Command("getvar:" + name) }

// Download stages size bytes in device memory for a following flash or boot.
func (c *Conn) Download(r io.Reader, size int64, progress func(int64)) error {
	if size > 0xffffffff {
		return errors.New("download larger than 4 GiB")
	}
	if err := c.t.Send(fmt.Appendf(nil, "download:%08x", size)); err != nil {
		return err
	}
	msg, err := c.wait("DATA")
	if err != nil {
		return err
	}
	if n, err := strconv.ParseUint(msg, 16, 32); err != nil || int64(n) != size {
		return fmt.Errorf("device asked for %q bytes, expected %08x", msg, size)
	}
	if err := c.t.SendData(r, size, progress); err != nil {
		return fmt.Errorf("sending data: %w", err)
	}
	_, err = c.wait("OKAY")
	return err
}

func (c *Conn) Flash(partition string) error {
	_, err := c.Command("flash:" + partition)
	return err
}

func (c *Conn) Erase(partition string) error {
	_, err := c.Command("erase:" + partition)
	return err
}

// Reboot target is "", "bootloader", "fastboot" or "recovery".
func (c *Conn) Reboot(target string) error {
	cmd := "reboot"
	if target != "" {
		cmd += "-" + target
	}
	_, err := c.Command(cmd)
	return err
}

// MaxDownloadSize returns 0 when the device does not report a limit.
func (c *Conn) MaxDownloadSize() (int64, error) {
	v, err := c.GetVar("max-download-size")
	var re *RemoteError
	if errors.As(err, &re) || (err == nil && v == "") {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(v, 0, 64)
	if err != nil {
		return 0, fmt.Errorf("device reported max-download-size %q", v)
	}
	return n, nil
}

func (c *Conn) CurrentSlot() (string, error) {
	v, err := c.GetVar("current-slot")
	if err != nil {
		return "", fmt.Errorf("device has no slots: %w", err)
	}
	// Older bootloaders report "_a".
	return strings.TrimPrefix(v, "_"), nil
}

func (c *Conn) slots() ([]string, error) {
	v, err := c.GetVar("slot-count")
	if err != nil {
		return nil, fmt.Errorf("device has no slots: %w", err)
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 26 {
		return nil, fmt.Errorf("device reported slot-count %q", v)
	}
	out := make([]string, n)
	for i := range out {
		out[i] = string(rune('a' + i))
	}
	return out, nil
}

// ResolveSlot turns a slot choice ("" for current, a letter, "other", "all") into slot names.
func (c *Conn) ResolveSlot(slot string) ([]string, error) {
	switch slot {
	case "all":
		return c.slots()
	case "", "other":
		cur, err := c.CurrentSlot()
		if err != nil || slot == "" {
			return []string{cur}, err
		}
		all, err := c.slots()
		if err != nil {
			return nil, err
		}
		for i, s := range all {
			if s == cur {
				return []string{all[(i+1)%len(all)]}, nil
			}
		}
		return nil, fmt.Errorf("current slot %q is not one of %v", cur, all)
	}
	all, err := c.slots()
	if err != nil {
		return nil, err
	}
	for _, s := range all {
		if s == slot {
			return []string{s}, nil
		}
	}
	return nil, fmt.Errorf("no slot %q (device has %s)", slot, strings.Join(all, ", "))
}

// Partitions expands a partition name to the real names for the chosen slot.
// Unslotted partitions come back unchanged.
func (c *Conn) Partitions(name, slot string) ([]string, error) {
	if v, err := c.GetVar("has-slot:" + name); err != nil || v != "yes" {
		var re *RemoteError
		if err != nil && !errors.As(err, &re) {
			return nil, err
		}
		if slot != "" {
			return nil, fmt.Errorf("partition %s has no slots", name)
		}
		return []string{name}, nil
	}
	slots, err := c.ResolveSlot(slot)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(slots))
	for i, s := range slots {
		out[i] = name + "_" + s
	}
	return out, nil
}

func (c *Conn) SetActive(slot string) (string, error) {
	slots, err := c.ResolveSlot(slot)
	if err != nil {
		return "", err
	}
	if len(slots) != 1 {
		return "", errors.New("pick a single slot")
	}
	_, err = c.Command("set_active:" + slots[0])
	return slots[0], err
}

func (c *Conn) sizeVar(name string) (int64, error) {
	v, err := c.GetVar(name)
	if err != nil {
		return 0, err
	}
	// Bootloaders disagree on whether hex values carry a 0x prefix.
	n, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(v), "0x"), 16, 64)
	if err != nil {
		return 0, fmt.Errorf("device reported %s as %q", name, v)
	}
	return n, nil
}

// PartitionSize is the size in bytes the device reports for a partition.
func (c *Conn) PartitionSize(partition string) (int64, error) {
	return c.sizeVar("partition-size:" + partition)
}

// Userspace reports whether the device is in fastbootd rather than the bootloader.
func (c *Conn) Userspace() bool {
	v, err := c.GetVar("is-userspace")
	return err == nil && v == "yes"
}

// IsLogical reports whether a partition lives inside super. Bootloaders do
// not know the variable, which counts as no.
func (c *Conn) IsLogical(partition string) bool {
	v, err := c.GetVar("is-logical:" + partition)
	return err == nil && v == "yes"
}

func (c *Conn) CreateLogical(name string, size int64) error {
	_, err := c.Command(fmt.Sprintf("create-logical-partition:%s:%d", name, size))
	return err
}

func (c *Conn) DeleteLogical(name string) error {
	_, err := c.Command("delete-logical-partition:" + name)
	return err
}

func (c *Conn) ResizeLogical(name string, size int64) error {
	_, err := c.Command(fmt.Sprintf("resize-logical-partition:%s:%d", name, size))
	return err
}

// Fetch reads a whole partition from a device in fastbootd.
func (c *Conn) Fetch(partition string, w io.Writer, total func(int64), progress func(int64)) error {
	size, err := c.sizeVar("partition-size:" + partition)
	if err != nil {
		return err
	}
	chunk, err := c.sizeVar("max-fetch-size")
	if err != nil || chunk <= 0 {
		return fmt.Errorf("device does not support fetch (is it in fastbootd?): %w", err)
	}
	if total != nil {
		total(size)
	}
	for off := int64(0); off < size; {
		n := min(chunk, size-off)
		if err := c.t.Send(fmt.Appendf(nil, "fetch:%s:0x%08x:0x%08x", partition, off, n)); err != nil {
			return err
		}
		msg, err := c.wait("DATA")
		if err != nil {
			return err
		}
		if got, err := strconv.ParseInt(msg, 16, 64); err != nil || got != n {
			return fmt.Errorf("device offered %q bytes, expected %08x", msg, n)
		}
		if err := c.t.RecvData(w, n, progress); err != nil {
			return fmt.Errorf("receiving data: %w", err)
		}
		if _, err := c.wait("OKAY"); err != nil {
			return err
		}
		off += n
	}
	return nil
}

// Upload reads back what the device holds staged, usually the answer to an
// oem command.
func (c *Conn) Upload(w io.Writer, total func(int64), progress func(int64)) error {
	if err := c.t.Send([]byte("upload")); err != nil {
		return err
	}
	msg, err := c.wait("DATA")
	if err != nil {
		return err
	}
	n, err := strconv.ParseInt(msg, 16, 64)
	if err != nil || n < 0 {
		return fmt.Errorf("device offered %q bytes", msg)
	}
	if total != nil {
		total(n)
	}
	if err := c.t.RecvData(w, n, progress); err != nil {
		return fmt.Errorf("receiving data: %w", err)
	}
	_, err = c.wait("OKAY")
	return err
}

// UpdateSuper sends a super_empty.img and has fastbootd apply its layout.
// With wipe the layout replaces the old one instead of merging into it.
func (c *Conn) UpdateSuper(r io.Reader, size int64, wipe bool) error {
	name, err := c.GetVar("super-partition-name")
	if err != nil {
		return fmt.Errorf("device has no super partition: %w", err)
	}
	if err := c.Download(r, size, nil); err != nil {
		return err
	}
	cmd := "update-super:" + name
	if wipe {
		cmd += ":wipe"
	}
	_, err = c.Command(cmd)
	return err
}

// Stock fastboot never sends pieces above 1 GiB, whatever the device claims.
const resparseLimit = 1 << 30

// FlashStep describes one download+flash round of FlashImage.
type FlashStep struct {
	Piece, Pieces int
	Size          int64
	Stage         string // "send", "write", "done"
}

// FlashImage writes an image to a partition, splitting it into sparse pieces
// when it is larger than the device accepts in one download.
func (c *Conn) FlashImage(partition string, r io.ReaderAt, size int64, step func(FlashStep), progress func(int64)) error {
	if step == nil {
		step = func(FlashStep) {}
	}
	if sparse.IsSparse(r) {
		im, err := sparse.Parse(r, size)
		if err != nil {
			return err
		}
		return c.FlashSparse(partition, im, step, progress)
	}
	limit, err := c.downloadLimit()
	if err != nil {
		return err
	}
	if size > limit {
		im, err := sparse.FromRaw(r, size, sparse.DefaultBlockSize)
		if err != nil {
			return err
		}
		return c.FlashSparse(partition, im, step, progress)
	}
	if err := c.fitLogical(partition, size); err != nil {
		return err
	}
	return c.flashRound(partition, FlashStep{Piece: 1, Pieces: 1, Size: size}, io.NewSectionReader(r, 0, size), step, progress)
}

// FlashSparse writes a sparse image, in as many pieces as the device's
// download limit calls for.
func (c *Conn) FlashSparse(partition string, im *sparse.Image, step func(FlashStep), progress func(int64)) error {
	if step == nil {
		step = func(FlashStep) {}
	}
	limit, err := c.downloadLimit()
	if err != nil {
		return err
	}
	if err := c.fitLogical(partition, int64(im.TotalBlocks)*int64(im.BlockSize)); err != nil {
		return err
	}
	pieces, err := im.Split(limit)
	if err != nil {
		return err
	}
	for i, p := range pieces {
		if err := c.flashRound(partition, FlashStep{Piece: i + 1, Pieces: len(pieces), Size: p.Size()}, p.Reader(), step, progress); err != nil {
			return err
		}
	}
	return nil
}

func (c *Conn) downloadLimit() (int64, error) {
	limit, err := c.MaxDownloadSize()
	if err != nil {
		return 0, err
	}
	if limit == 0 || limit > resparseLimit {
		limit = resparseLimit
	}
	return limit, nil
}

// A logical partition has to be made the size of what is about to land in it.
func (c *Conn) fitLogical(partition string, size int64) error {
	if !c.IsLogical(partition) {
		return nil
	}
	if err := c.ResizeLogical(partition, size); err != nil {
		return fmt.Errorf("resizing %s: %w", partition, err)
	}
	return nil
}

func (c *Conn) flashRound(partition string, s FlashStep, data io.Reader, step func(FlashStep), progress func(int64)) error {
	s.Stage = "send"
	step(s)
	if err := c.Download(data, s.Size, progress); err != nil {
		return err
	}
	s.Stage = "write"
	step(s)
	if err := c.Flash(partition); err != nil {
		return err
	}
	s.Stage = "done"
	step(s)
	return nil
}
