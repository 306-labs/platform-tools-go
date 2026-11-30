package fastboot

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// File is one image from a Package.
type File interface {
	io.ReaderAt
	io.Closer
}

// Package is a set of images to flash together: a build output directory or
// an update zip. Open reports fs.ErrNotExist for a name it does not have.
type Package interface {
	Has(name string) bool
	Open(name string) (File, int64, error)
}

type dirPackage string

// DirPackage reads images from a directory such as $ANDROID_PRODUCT_OUT.
func DirPackage(dir string) Package { return dirPackage(dir) }

func (d dirPackage) Has(name string) bool {
	fi, err := os.Stat(filepath.Join(string(d), name))
	return err == nil && fi.Mode().IsRegular()
}

func (d dirPackage) Open(name string) (File, int64, error) {
	f, err := os.Open(filepath.Join(string(d), name))
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, 0, fmt.Errorf("%s is not a regular file", name)
	}
	return f, fi.Size(), nil
}

type zipPackage struct {
	f     *os.File
	r     *zip.Reader
	tmp   string
	files map[string]*zip.File
}

// ZipPackage reads images from an update zip. Compressed images are unpacked
// one at a time into tmpDir, which must have room for the largest of them.
func ZipPackage(path, tmpDir string) (Package, io.Closer, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	r, err := zip.NewReader(f, fi.Size())
	if err != nil {
		f.Close()
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	z := &zipPackage{f: f, r: r, tmp: tmpDir, files: map[string]*zip.File{}}
	for _, zf := range r.File {
		z.files[zf.Name] = zf
	}
	return z, f, nil
}

type noClose struct{ io.ReaderAt }

func (noClose) Close() error { return nil }

// tempFile deletes itself when closed.
type tempFile struct{ *os.File }

func (t tempFile) Close() error {
	err := t.File.Close()
	os.Remove(t.Name())
	return err
}

func (z *zipPackage) Has(name string) bool { return z.files[name] != nil }

func (z *zipPackage) Open(name string) (File, int64, error) {
	zf := z.files[name]
	if zf == nil {
		return nil, 0, fmt.Errorf("%s: %w", name, fs.ErrNotExist)
	}
	size := int64(zf.UncompressedSize64)
	if zf.Method == zip.Store {
		// Stored entries can be read in place.
		off, err := zf.DataOffset()
		if err != nil {
			return nil, 0, err
		}
		return noClose{io.NewSectionReader(z.f, off, size)}, size, nil
	}
	rc, err := zf.Open()
	if err != nil {
		return nil, 0, err
	}
	defer rc.Close()
	out, err := os.CreateTemp(z.tmp, "fastbootgo-*.img")
	if err != nil {
		return nil, 0, fmt.Errorf("unpacking %s: %w", name, err)
	}
	t := tempFile{out}
	n, err := io.Copy(out, rc)
	if err == nil && n != size {
		err = errors.New("size does not match the zip directory")
	}
	if err != nil {
		t.Close()
		return nil, 0, fmt.Errorf("unpacking %s: %w", name, err)
	}
	return t, size, nil
}
