//go:build !linux

package sparse

import "os"

func dataExtents(f *os.File, size int64) []extent { return []extent{{0, size}} }
