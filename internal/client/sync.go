package client

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"time"
)

const (
	syncDataMax = 64 << 10

	modeTypeMask = 0o170000
	modeDir      = 0o040000
	modeRegular  = 0o100000
	modeSymlink  = 0o120000

	enoent = 2
)

type FileInfo struct {
	Name    string
	Mode    uint32 // Linux st_mode
	Size    int64
	ModTime time.Time
}

func (f FileInfo) IsDir() bool     { return f.Mode&modeTypeMask == modeDir }
func (f FileInfo) IsRegular() bool { return f.Mode&modeTypeMask == modeRegular }
func (f FileInfo) IsSymlink() bool { return f.Mode&modeTypeMask == modeSymlink }

// Sync is a file transfer session. A failed transfer may leave it unusable; close it.
type Sync struct {
	conn   net.Conn
	r      *bufio.Reader
	statV2 bool
}

func (c *Client) Sync() (*Sync, error) {
	feats, err := c.Features()
	if err != nil {
		return nil, err
	}
	conn, err := c.Open("sync:")
	if err != nil {
		return nil, err
	}
	return &Sync{conn: conn, r: bufio.NewReader(conn), statV2: feats["stat_v2"]}, nil
}

func (s *Sync) Close() error {
	s.request("QUIT", "")
	return s.conn.Close()
}

func (s *Sync) request(id, arg string) error {
	buf := make([]byte, 8, 8+len(arg))
	copy(buf, id)
	binary.LittleEndian.PutUint32(buf[4:], uint32(len(arg)))
	_, err := s.conn.Write(append(buf, arg...))
	return err
}

// readHeader reads a response id and its 32-bit argument.
func (s *Sync) readHeader() (string, uint32, error) {
	var h [8]byte
	if _, err := io.ReadFull(s.r, h[:]); err != nil {
		return "", 0, fmt.Errorf("sync: connection lost: %w", err)
	}
	return string(h[:4]), binary.LittleEndian.Uint32(h[4:]), nil
}

func (s *Sync) readFail(n uint32) error {
	msg := make([]byte, n)
	if _, err := io.ReadFull(s.r, msg); err != nil {
		return err
	}
	return errors.New(string(msg))
}

// Stat follows symlinks when the device supports stat_v2.
func (s *Sync) Stat(path string) (FileInfo, error) {
	le := binary.LittleEndian
	notExist := &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
	if !s.statV2 {
		if err := s.request("STAT", path); err != nil {
			return FileInfo{}, err
		}
		var b [16]byte
		if _, err := io.ReadFull(s.r, b[:]); err != nil {
			return FileInfo{}, err
		}
		fi := FileInfo{
			Name:    path,
			Mode:    le.Uint32(b[4:]),
			Size:    int64(le.Uint32(b[8:])),
			ModTime: time.Unix(int64(le.Uint32(b[12:])), 0),
		}
		// v1 has no error field; a missing file comes back all zero.
		if fi.Mode == 0 {
			return FileInfo{}, notExist
		}
		return fi, nil
	}

	if err := s.request("STA2", path); err != nil {
		return FileInfo{}, err
	}
	// id, error, dev, ino, mode, nlink, uid, gid, size, atime, mtime, ctime
	var b [72]byte
	if _, err := io.ReadFull(s.r, b[:]); err != nil {
		return FileInfo{}, err
	}
	switch errno := le.Uint32(b[4:]); errno {
	case 0:
	case enoent:
		return FileInfo{}, notExist
	default:
		return FileInfo{}, fmt.Errorf("stat %s: errno %d", path, errno)
	}
	return FileInfo{
		Name:    path,
		Mode:    le.Uint32(b[24:]),
		Size:    int64(le.Uint64(b[40:])),
		ModTime: time.Unix(int64(le.Uint64(b[56:])), 0),
	}, nil
}

func (s *Sync) List(path string) ([]FileInfo, error) {
	if err := s.request("LIST", path); err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	var out []FileInfo
	for {
		// id, mode, size, mtime, namelen
		var b [20]byte
		if _, err := io.ReadFull(s.r, b[:]); err != nil {
			return nil, err
		}
		switch id := string(b[:4]); id {
		case "DONE":
			return out, nil
		case "DENT":
		default:
			return nil, fmt.Errorf("sync: unexpected %q in directory listing", id)
		}
		name := make([]byte, le.Uint32(b[16:]))
		if _, err := io.ReadFull(s.r, name); err != nil {
			return nil, err
		}
		if n := string(name); n != "." && n != ".." {
			out = append(out, FileInfo{
				Name:    n,
				Mode:    le.Uint32(b[4:]),
				Size:    int64(le.Uint32(b[8:])),
				ModTime: time.Unix(int64(le.Uint32(b[12:])), 0),
			})
		}
	}
}

// Push writes r to the remote path. perm is the permission bits only.
func (s *Sync) Push(r io.Reader, remote string, perm uint32, mtime time.Time, progress func(int64)) error {
	if err := s.request("SEND", fmt.Sprintf("%s,%d", remote, modeRegular|perm&0o7777)); err != nil {
		return err
	}
	le := binary.LittleEndian
	buf := make([]byte, 8+syncDataMax)
	copy(buf, "DATA")
	var werr error
	for werr == nil {
		n, err := io.ReadFull(r, buf[8:])
		if n > 0 {
			le.PutUint32(buf[4:], uint32(n))
			if _, werr = s.conn.Write(buf[:8+n]); werr == nil && progress != nil {
				progress(int64(n))
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading local data: %w", err)
		}
	}
	if werr == nil {
		copy(buf, "DONE")
		le.PutUint32(buf[4:], uint32(mtime.Unix()))
		_, werr = s.conn.Write(buf[:8])
	}
	// A device that rejects the file reports why even if it stopped reading.
	id, n, err := s.readHeader()
	switch {
	case err != nil && werr != nil:
		return werr
	case err != nil:
		return err
	case id == "FAIL":
		return s.readFail(n)
	case id != "OKAY":
		return fmt.Errorf("sync: unexpected %q after push", id)
	}
	return werr
}

func (s *Sync) Pull(remote string, w io.Writer, progress func(int64)) error {
	if err := s.request("RECV", remote); err != nil {
		return err
	}
	for {
		id, n, err := s.readHeader()
		if err != nil {
			return err
		}
		switch id {
		case "DATA":
			if _, err := io.CopyN(w, s.r, int64(n)); err != nil {
				return err
			}
			if progress != nil {
				progress(int64(n))
			}
		case "DONE":
			return nil
		case "FAIL":
			return s.readFail(n)
		default:
			return fmt.Errorf("sync: unexpected %q during pull", id)
		}
	}
}
