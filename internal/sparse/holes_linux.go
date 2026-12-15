package sparse

import (
	"errors"
	"os"
	"syscall"
)

// lseek whence values Go's os package does not name.
const (
	seekData = 3
	seekHole = 4
)

func dataExtents(f *os.File, size int64) []extent {
	var out []extent
	for off := int64(0); off < size; {
		start, err := f.Seek(off, seekData)
		if errors.Is(err, syscall.ENXIO) {
			break
		}
		end, err2 := f.Seek(start, seekHole)
		if err != nil || err2 != nil || end <= start {
			// The filesystem cannot report holes.
			return []extent{{0, size}}
		}
		out = append(out, extent{start, min(end, size)})
		off = end
	}
	return out
}
