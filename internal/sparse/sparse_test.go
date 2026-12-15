package sparse

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"io"
	"os"
	"testing"
)

type buf struct{ b []byte }

func (g *buf) WriteAt(p []byte, off int64) (int, error) {
	if end := int(off) + len(p); end > len(g.b) {
		g.b = append(g.b, make([]byte, end-len(g.b))...)
	}
	return copy(g.b[off:], p), nil
}

func encode(t *testing.T, im *Image) []byte {
	t.Helper()
	b, err := io.ReadAll(im.Reader())
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(b)) != im.Size() {
		t.Fatalf("Size() = %d but encoding is %d bytes", im.Size(), len(b))
	}
	return b
}

// flashAll applies images the way a device would: parse each from bytes and unsparse in turn.
func flashAll(t *testing.T, size int, pieces ...[]byte) []byte {
	t.Helper()
	out := &buf{make([]byte, size)}
	for _, p := range pieces {
		im, err := Parse(bytes.NewReader(p), int64(len(p)))
		if err != nil {
			t.Fatal(err)
		}
		if err := im.Unsparse(out); err != nil {
			t.Fatal(err)
		}
	}
	return out.b
}

func TestHeaderLayout(t *testing.T) {
	im, _ := FromRaw(bytes.NewReader(make([]byte, 8192)), 8192, 4096)
	b := encode(t, im)
	le := binary.LittleEndian
	// magic, major 1, minor 0, header 28, chunk header 12, block 4096, 2 blocks, 1 chunk
	if le.Uint32(b) != 0xed26ff3a || le.Uint16(b[4:]) != 1 || le.Uint16(b[8:]) != 28 || le.Uint16(b[10:]) != 12 ||
		le.Uint32(b[12:]) != 4096 || le.Uint32(b[16:]) != 2 || le.Uint32(b[20:]) != 1 {
		t.Fatalf("bad header % x", b[:28])
	}
	// RAW chunk, 2 blocks, total size 12+8192
	if le.Uint16(b[28:]) != 0xcac1 || le.Uint32(b[32:]) != 2 || le.Uint32(b[36:]) != 12+8192 || len(b) != 28+12+8192 {
		t.Fatalf("bad chunk header % x (len %d)", b[28:40], len(b))
	}
}

func TestSplitRaw(t *testing.T) {
	// Not a multiple of the block size: the tail must be zero padded.
	raw := make([]byte, 1<<20+1234)
	rand.Read(raw)
	im, err := FromRaw(bytes.NewReader(raw), int64(len(raw)), 4096)
	if err != nil {
		t.Fatal(err)
	}
	padded := append(bytes.Clone(raw), make([]byte, 4096-1234)...)

	for _, max := range []int64{4096 + 64, 100_000, 300_000, 1 << 30} {
		pieces, err := im.Split(max)
		if err != nil {
			t.Fatal(err)
		}
		var enc [][]byte
		for _, p := range pieces {
			if p.Size() > max {
				t.Fatalf("max %d: piece is %d bytes", max, p.Size())
			}
			enc = append(enc, encode(t, p))
		}
		if max == 1<<30 && len(pieces) != 1 {
			t.Fatalf("image that fits was split into %d", len(pieces))
		}
		if got := flashAll(t, 0, enc...); !bytes.Equal(got, padded) {
			t.Fatalf("max %d: reassembled image differs (%d pieces)", max, len(pieces))
		}
	}
	if _, err := im.Split(1000); err == nil {
		t.Fatal("limit below one block accepted")
	}
}

func TestSplitSparseInput(t *testing.T) {
	// Build a sparse image by hand: raw, don't-care, fill, raw.
	const bs = 4096
	a, b := make([]byte, 5*bs), make([]byte, 40*bs)
	rand.Read(a)
	rand.Read(b)
	src := bytes.NewReader(append(bytes.Clone(a), b...))
	im := &Image{BlockSize: bs, TotalBlocks: 5 + 10 + 20 + 40 + 3, Chunks: []Chunk{
		{Type: ChunkRaw, Blocks: 5, src: src},
		{Type: ChunkDontCare, Blocks: 10},
		{Type: ChunkFill, Blocks: 20, Fill: [4]byte{0xde, 0xad, 0xbe, 0xef}},
		{Type: ChunkRaw, Blocks: 40, src: src, off: 5 * bs},
		{Type: ChunkDontCare, Blocks: 3},
	}}
	whole := encode(t, im)

	// Don't-care ranges keep what was there before; start from a marker pattern.
	base := func() []byte { return bytes.Repeat([]byte{0x55}, int(im.TotalBlocks)*bs) }
	want := &buf{base()}
	parsed, err := Parse(bytes.NewReader(whole), int64(len(whole)))
	if err != nil {
		t.Fatal(err)
	}
	if err := parsed.Unsparse(want); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want.b[:5*bs], a) || want.b[5*bs] != 0x55 || !bytes.Equal(want.b[15*bs:15*bs+4], []byte{0xde, 0xad, 0xbe, 0xef}) ||
		!bytes.Equal(want.b[35*bs:75*bs], b) {
		t.Fatal("unsparse of the whole image is wrong")
	}

	pieces, err := parsed.Split(12 * bs)
	if err != nil {
		t.Fatal(err)
	}
	if len(pieces) < 4 {
		t.Fatalf("expected several pieces, got %d", len(pieces))
	}
	got := &buf{base()}
	for _, p := range pieces {
		if p.Size() > 12*bs {
			t.Fatalf("piece is %d bytes", p.Size())
		}
		e := encode(t, p)
		pp, err := Parse(bytes.NewReader(e), int64(len(e)))
		if err != nil {
			t.Fatal(err)
		}
		var blocks uint32
		for _, c := range pp.Chunks {
			blocks += c.Blocks
		}
		if blocks != im.TotalBlocks {
			t.Fatalf("piece covers %d of %d blocks", blocks, im.TotalBlocks)
		}
		if err := pp.Unsparse(got); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(got.b, want.b) {
		t.Fatal("split pieces do not reproduce the image")
	}
}

func TestParseRejectsGarbage(t *testing.T) {
	im, _ := FromRaw(bytes.NewReader(make([]byte, 8192)), 8192, 4096)
	good := encode(t, im)
	for name, mutate := range map[string]func([]byte) []byte{
		"magic":     func(b []byte) []byte { b[0] ^= 1; return b },
		"truncated": func(b []byte) []byte { return b[:len(b)-100] },
		"chunk":     func(b []byte) []byte { b[28] = 0x99; return b },
		"overflow":  func(b []byte) []byte { b[16] = 1; return b },
	} {
		b := mutate(bytes.Clone(good))
		if _, err := Parse(bytes.NewReader(b), int64(len(b))); err == nil {
			t.Errorf("%s: corrupt image accepted", name)
		}
	}
}

func TestFromFile(t *testing.T) {
	const bs = DefaultBlockSize
	f, err := os.CreateTemp(t.TempDir(), "img")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Data, written zeros, a hole, data again, and a hole to the end.
	want := make([]byte, 40*bs+100)
	copy(want[0:], bytes.Repeat([]byte{1}, 2*bs))
	copy(want[20*bs:], bytes.Repeat([]byte{2}, bs+7))
	f.WriteAt(want[:4*bs], 0)
	f.WriteAt(want[20*bs:21*bs+7], 20*bs)
	if err := f.Truncate(int64(len(want))); err != nil {
		t.Fatal(err)
	}

	im, err := FromFile(f, int64(len(want)), bs)
	if err != nil {
		t.Fatal(err)
	}
	var raw, blocks uint32
	for _, c := range im.Chunks {
		blocks += c.Blocks
		if c.Type == ChunkRaw {
			raw += c.Blocks
		}
	}
	if blocks != 41 || im.TotalBlocks != 41 || raw != 4 {
		t.Fatalf("%d blocks, %d of them raw: %+v", blocks, raw, im.Chunks)
	}
	// Round-trip through the encoding onto a dirty target.
	enc, err := io.ReadAll(im.Reader())
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse(bytes.NewReader(enc), int64(len(enc)))
	if err != nil {
		t.Fatal(err)
	}
	got := &buf{b: make([]byte, 41*bs)}
	if err := back.Unsparse(got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.b[:len(want)], want) {
		t.Fatal("contents changed")
	}
}
