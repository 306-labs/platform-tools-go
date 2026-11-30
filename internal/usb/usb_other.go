//go:build !linux && !windows

package usb

// Dev is a claimed interface. It cannot be obtained on this platform.
type Dev struct{ Info }

func List(protocol uint8) ([]Info, error) { return nil, ErrUnsupported }

func Open(info Info) (*Dev, error) { return nil, ErrUnsupported }

func (d *Dev) transfer(ep uint8, p []byte) (int, error) { return 0, ErrUnsupported }

func (d *Dev) Close() error { return nil }
