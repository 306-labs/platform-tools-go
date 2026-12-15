// Package sparse reads, writes and splits Android sparse images.
package sparse

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	Magic     = 0xed26ff3a
	headerLen = 28
	chunkLen  = 12

	ChunkRaw      = 0xcac1
	ChunkFill     = 0xcac2
	ChunkDontCare = 0xcac3
	chunkCRC      = 0xcac4

	DefaultBlockSize = 4096
)

type Chunk struct {
	Type   uint16
	Blocks uint32
	Fill   [4]byte

	src io.ReaderAt
	off int64
}

// Image is a sparse image whose raw data still lives in the file it came from.
type Image struct {
	BlockSize   uint32
	TotalBlocks uint32
	Chunks      []Chunk
}

func (im *Image) dataLen(c Chunk) int64 {
	switch c.Type {
	case ChunkRaw:
		return int64(c.Blocks) * int64(im.BlockSize)
	case ChunkFill:
		return 4
	}
	return 0
}

// Size is the encoded length of the image.
func (im *Image) Size() int64 {
	n := int64(headerLen)
	for _, c := range im.Chunks {
		n += chunkLen + im.dataLen(c)
	}
	return n
}

func IsSparse(r io.ReaderAt) bool {
	var m [4]byte
	_, err := r.ReadAt(m[:], 0)
	return err == nil && binary.LittleEndian.Uint32(m[:]) == Magic
}

func Parse(r io.ReaderAt, size int64) (*Image, error) {
	le := binary.LittleEndian
	var h [headerLen]byte
	if _, err := r.ReadAt(h[:], 0); err != nil {
		return nil, fmt.Errorf("sparse: reading header: %w", err)
	}
	fileHdr, chunkHdr := int64(le.Uint16(h[8:])), int64(le.Uint16(h[10:]))
	im := &Image{BlockSize: le.Uint32(h[12:]), TotalBlocks: le.Uint32(h[16:])}
	switch {
	case le.Uint32(h[0:]) != Magic:
		return nil, errors.New("sparse: bad magic")
	case le.Uint16(h[4:]) != 1:
		return nil, fmt.Errorf("sparse: unsupported major version %d", le.Uint16(h[4:]))
	case fileHdr < headerLen || chunkHdr < chunkLen:
		return nil, errors.New("sparse: bad header sizes")
	case im.BlockSize == 0 || im.BlockSize%4 != 0:
		return nil, fmt.Errorf("sparse: bad block size %d", im.BlockSize)
	}

	off := fileHdr
	var blocks uint64
	for i := le.Uint32(h[20:]); i > 0; i-- {
		var ch [chunkLen]byte
		if _, err := r.ReadAt(ch[:], off); err != nil {
			return nil, fmt.Errorf("sparse: reading chunk header: %w", err)
		}
		c := Chunk{Type: le.Uint16(ch[0:]), Blocks: le.Uint32(ch[4:]), src: r, off: off + chunkHdr}
		total := int64(le.Uint32(ch[8:]))
		data := total - chunkHdr
		off += total
		if data < 0 || off > size {
			return nil, errors.New("sparse: truncated image")
		}
		want := im.dataLen(c)
		switch c.Type {
		case ChunkRaw, ChunkDontCare:
		case ChunkFill:
			if _, err := r.ReadAt(c.Fill[:], c.off); err != nil {
				return nil, err
			}
		case chunkCRC:
			continue
		default:
			return nil, fmt.Errorf("sparse: unknown chunk type %#x", c.Type)
		}
		if data != want {
			return nil, fmt.Errorf("sparse: chunk %#x has %d data bytes, want %d", c.Type, data, want)
		}
		blocks += uint64(c.Blocks)
		im.Chunks = append(im.Chunks, c)
	}
	if blocks > uint64(im.TotalBlocks) {
		return nil, errors.New("sparse: chunks exceed the image size")
	}
	return im, nil
}

type zeroPad struct {
	r    io.ReaderAt
	size int64
}

func (z zeroPad) ReadAt(p []byte, off int64) (int, error) {
	clear(p)
	if off < z.size {
		n := min(int64(len(p)), z.size-off)
		if _, err := z.r.ReadAt(p[:n], off); err != nil && err != io.EOF {
			return 0, err
		}
	}
	return len(p), nil
}

// FromRaw wraps a plain image as one raw chunk, zero-padded to a whole block.
func FromRaw(r io.ReaderAt, size int64, blockSize uint32) (*Image, error) {
	blocks := (size + int64(blockSize) - 1) / int64(blockSize)
	if blocks > 0xffffffff {
		return nil, errors.New("sparse: image too large")
	}
	im := &Image{BlockSize: blockSize, TotalBlocks: uint32(blocks)}
	if blocks > 0 {
		im.Chunks = []Chunk{{Type: ChunkRaw, Blocks: uint32(blocks), src: zeroPad{r, size}}}
	}
	return im, nil
}

type extent struct{ start, end int64 }

// FromFile wraps a plain image file like FromRaw, but leaves out the ranges
// that were never written to it and stores all-zero blocks as fill chunks.
// It suits a freshly made filesystem, which is mostly holes.
func FromFile(f *os.File, size int64, blockSize uint32) (*Image, error) {
	bs := int64(blockSize)
	blocks := (size + bs - 1) / bs
	if blocks > 0xffffffff {
		return nil, errors.New("sparse: image too large")
	}
	im := &Image{BlockSize: blockSize, TotalBlocks: uint32(blocks)}
	src := zeroPad{f, size}
	add := func(typ uint16, block, n int64) {
		if n <= 0 {
			return
		}
		if last := len(im.Chunks) - 1; last >= 0 && im.Chunks[last].Type == typ {
			im.Chunks[last].Blocks += uint32(n)
			return
		}
		im.Chunks = append(im.Chunks, Chunk{Type: typ, Blocks: uint32(n), src: src, off: block * bs})
	}

	var pos int64
	buf := make([]byte, 256*bs)
	for _, e := range dataExtents(f, size) {
		first, end := max(e.start/bs, pos), min((e.end+bs-1)/bs, blocks)
		add(ChunkDontCare, pos, first-pos)
		for b := first; b < end; {
			n := min(end-b, int64(len(buf))/bs)
			if _, err := src.ReadAt(buf[:n*bs], b*bs); err != nil {
				return nil, err
			}
			for i := int64(0); i < n; i++ {
				typ := uint16(ChunkRaw)
				if isZero(buf[i*bs : (i+1)*bs]) {
					typ = ChunkFill
				}
				add(typ, b+i, 1)
			}
			b += n
		}
		pos = max(pos, end)
	}
	add(ChunkDontCare, pos, blocks-pos)
	return im, nil
}

func isZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// Reader streams the encoded image.
func (im *Image) Reader() io.Reader {
	le := binary.LittleEndian
	h := make([]byte, headerLen)
	le.PutUint32(h[0:], Magic)
	le.PutUint16(h[4:], 1)
	le.PutUint16(h[8:], headerLen)
	le.PutUint16(h[10:], chunkLen)
	le.PutUint32(h[12:], im.BlockSize)
	le.PutUint32(h[16:], im.TotalBlocks)
	le.PutUint32(h[20:], uint32(len(im.Chunks)))
	rs := []io.Reader{bytes.NewReader(h)}
	for _, c := range im.Chunks {
		n := im.dataLen(c)
		ch := make([]byte, chunkLen, chunkLen+4)
		le.PutUint16(ch[0:], c.Type)
		le.PutUint32(ch[4:], c.Blocks)
		le.PutUint32(ch[8:], uint32(chunkLen+n))
		switch c.Type {
		case ChunkFill:
			rs = append(rs, bytes.NewReader(append(ch, c.Fill[:]...)))
		case ChunkRaw:
			rs = append(rs, bytes.NewReader(ch), io.NewSectionReader(c.src, c.off, n))
		default:
			rs = append(rs, bytes.NewReader(ch))
		}
	}
	return io.MultiReader(rs...)
}

// Unsparse writes the image's contents at their block offsets, leaving
// don't-care ranges untouched.
func (im *Image) Unsparse(w io.WriterAt) error {
	bs := int64(im.BlockSize)
	var pos int64
	for _, c := range im.Chunks {
		n := int64(c.Blocks) * bs
		switch c.Type {
		case ChunkRaw:
			if _, err := io.Copy(io.NewOffsetWriter(w, pos), io.NewSectionReader(c.src, c.off, n)); err != nil {
				return err
			}
		case ChunkFill:
			block := bytes.Repeat(c.Fill[:], int(bs/4))
			for i := int64(0); i < int64(c.Blocks); i++ {
				if _, err := w.WriteAt(block, pos+i*bs); err != nil {
					return err
				}
			}
		}
		pos += n
	}
	return nil
}

type placed struct {
	start uint32
	Chunk
}

// Split divides the image into sparse images of at most max encoded bytes.
// Each piece spans the full block range, with don't-care everywhere it has no
// data, so flashing them in any order reproduces the original.
func (im *Image) Split(max int64) ([]*Image, error) {
	// A raw chunk's total_sz field is 32 bits.
	max = min(max, 0xffffffff)
	if im.Size() <= max {
		return []*Image{im}, nil
	}
	bs := int64(im.BlockSize)
	// Every piece may need a don't-care chunk before and after its data.
	budget := max - headerLen - 2*chunkLen
	if budget < chunkLen+bs {
		return nil, fmt.Errorf("sparse: download limit of %d bytes is smaller than one block", max)
	}

	var out []*Image
	var cur []placed
	var used int64
	flush := func() {
		if len(cur) == 0 {
			return
		}
		p := &Image{BlockSize: im.BlockSize, TotalBlocks: im.TotalBlocks}
		var pos uint32
		for _, c := range cur {
			if c.start > pos {
				p.Chunks = append(p.Chunks, Chunk{Type: ChunkDontCare, Blocks: c.start - pos})
			}
			p.Chunks = append(p.Chunks, c.Chunk)
			pos = c.start + c.Blocks
		}
		if pos < im.TotalBlocks {
			p.Chunks = append(p.Chunks, Chunk{Type: ChunkDontCare, Blocks: im.TotalBlocks - pos})
		}
		out = append(out, p)
		cur, used = nil, 0
	}

	var pos uint32
	for _, c := range im.Chunks {
		switch c.Type {
		case ChunkFill:
			if used+chunkLen+4 > budget {
				flush()
			}
			cur = append(cur, placed{pos, c})
			used += chunkLen + 4
		case ChunkRaw:
			start, off, left := pos, c.off, int64(c.Blocks)
			for left > 0 {
				n := min((budget-used-chunkLen)/bs, left)
				if n < 1 {
					flush()
					continue
				}
				cur = append(cur, placed{start, Chunk{Type: ChunkRaw, Blocks: uint32(n), src: c.src, off: off}})
				used += chunkLen + n*bs
				start += uint32(n)
				off += n * bs
				left -= n
			}
		}
		pos += c.Blocks
	}
	flush()
	return out, nil
}
