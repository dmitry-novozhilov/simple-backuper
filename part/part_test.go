package part

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

var testKey = Key{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32}

// compressible returns n bytes of text-like data that zstd shrinks a lot.
func compressible(n int, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, 0))
	words := []string{"alpha ", "beta ", "gamma ", "delta ", "epsilon ", "\n"}
	var b strings.Builder
	for b.Len() < n {
		b.WriteString(words[r.IntN(len(words))])
	}
	return []byte(b.String()[:n])
}

// incompressible returns n random bytes.
func incompressible(n int, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, 1))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// encode writes plains as one part and returns the stored bytes and frames.
// level is a zstd level, 0 for no compression.
func encode(t *testing.T, level int, plains [][]byte) ([]byte, []Frame) {
	t.Helper()
	encs := make([]*zstd.Encoder, len(plains))
	for i := range encs {
		encs[i] = encoder(t, level)
	}
	return encodeWith(t, encs, plains)
}

// encoder returns an encoder of a zstd level, nil for 0.
func encoder(t *testing.T, level int) *zstd.Encoder {
	t.Helper()
	if level == 0 {
		return nil
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { enc.Close() })
	return enc
}

// encodeWith writes plains as one part, each with its own encoder.
func encodeWith(t *testing.T, encs []*zstd.Encoder, plains [][]byte) ([]byte, []Frame) {
	t.Helper()
	var buf bytes.Buffer
	w, err := NewWriter(&buf, testKey)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range plains {
		var z []byte
		if encs[i] != nil {
			z = encs[i].EncodeAll(p, nil)
		}
		if _, err := w.WriteFrame(p, z); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	return buf.Bytes(), w.Frames()
}

// decode reads every frame of a stored part.
func decode(t *testing.T, data []byte) ([][]byte, []Frame, error) {
	t.Helper()
	r, err := NewReader(bytes.NewReader(data), testKey)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var plains [][]byte
	var frames []Frame
	for {
		p, f, err := r.ReadFrame()
		if err == io.EOF {
			return plains, frames, nil
		}
		if err != nil {
			return plains, frames, err
		}
		plains = append(plains, bytes.Clone(p))
		frames = append(frames, f)
	}
}

func TestRoundTrip(t *testing.T) {
	cases := []struct {
		name       string
		level      int
		plains     [][]byte
		compressed []bool // expected FlagCompressed per frame
	}{
		{
			name:       "compressible level 3",
			level:      3,
			plains:     [][]byte{compressible(300_000, 1), compressible(1000, 2), compressible(70_000, 3)},
			compressed: []bool{true, true, true},
		},
		{
			name:       "incompressible is stored raw even with compression on",
			level:      3,
			plains:     [][]byte{incompressible(200_000, 1), incompressible(10, 2)},
			compressed: []bool{false, false},
		},
		{
			name:       "level 0 stores raw",
			level:      0,
			plains:     [][]byte{compressible(100_000, 4)},
			compressed: []bool{false},
		},
		{
			name:       "empty frame and mixed frames",
			level:      9,
			plains:     [][]byte{{}, compressible(50_000, 5), incompressible(50_000, 6), {7}},
			compressed: []bool{false, true, false, false},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			data, frames := encode(t, c.level, c.plains)

			var total int64
			for i, f := range frames {
				if f.Seq != uint32(i) {
					t.Errorf("frame %d: seq %d", i, f.Seq)
				}
				if int(f.PlainLen) != len(c.plains[i]) {
					t.Errorf("frame %d: plain len %d, want %d", i, f.PlainLen, len(c.plains[i]))
				}
				got := f.Flags&FlagCompressed != 0
				if got != c.compressed[i] {
					t.Errorf("frame %d: compressed %v, want %v", i, got, c.compressed[i])
				}
				if got && int(f.BodyLen) >= len(c.plains[i])+TagLen {
					t.Errorf("frame %d: compressed body %d is not smaller than plain %d", i, f.BodyLen, f.PlainLen)
				}
				total += f.Len()
			}
			if total != int64(len(data)) {
				t.Errorf("frames sum to %d bytes, stored %d", total, len(data))
			}

			plains, rframes, err := decode(t, data)
			if err != nil {
				t.Fatal(err)
			}
			if len(plains) != len(c.plains) {
				t.Fatalf("decoded %d frames, want %d", len(plains), len(c.plains))
			}
			for i := range plains {
				if !bytes.Equal(plains[i], c.plains[i]) {
					t.Errorf("frame %d: plaintext differs", i)
				}
			}
			if !slices.Equal(rframes, frames) {
				t.Errorf("reader frames differ from writer frames:\n%+v\n%+v", rframes, frames)
			}

			sframes, err := Scan(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(sframes, frames) {
				t.Errorf("scanned frames differ from writer frames:\n%+v\n%+v", sframes, frames)
			}
			if pid(sframes) != pid(frames) {
				t.Errorf("ID from scan %x differs from ID from writer %x", pid(sframes), pid(frames))
			}
		})
	}
}

// TestSplit is the property the whole format exists for: cutting the stored
// bytes between two frames yields two valid parts whose IDs were computable
// in advance, and both decrypt with the original key.
func TestSplit(t *testing.T) {
	plains := [][]byte{
		compressible(120_000, 10),
		incompressible(30_000, 11),
		compressible(250_000, 12),
		{},
		compressible(5_000, 13),
		incompressible(90_000, 14),
	}
	data, frames := encode(t, 3, plains)

	for k := 0; k <= len(frames); k++ {
		off, err := Offset(frames, k)
		if err != nil {
			t.Fatal(err)
		}
		a, b := data[:off], data[off:]

		// IDs predicted from metadata match IDs scanned from the halves.
		sa, err := Scan(bytes.NewReader(a))
		if err != nil {
			t.Fatalf("k=%d: scan a: %v", k, err)
		}
		sb, err := Scan(bytes.NewReader(b))
		if err != nil {
			t.Fatalf("k=%d: scan b: %v", k, err)
		}
		if hexID(sa) != hexID(frames[:k]) {
			t.Errorf("k=%d: id(a) %s, predicted %s", k, hexID(sa), hexID(frames[:k]))
		}
		if hexID(sb) != hexID(frames[k:]) {
			t.Errorf("k=%d: id(b) %s, predicted %s", k, hexID(sb), hexID(frames[k:]))
		}

		// Both halves decrypt: the second one starts at a non-zero seq.
		pa, fa, err := decode(t, a)
		if err != nil {
			t.Fatalf("k=%d: decode a: %v", k, err)
		}
		pb, fb, err := decode(t, b)
		if err != nil {
			t.Fatalf("k=%d: decode b: %v", k, err)
		}
		if len(pa) != k || len(pb) != len(frames)-k {
			t.Fatalf("k=%d: got %d + %d frames, want %d + %d", k, len(pa), len(pb), k, len(frames)-k)
		}
		for i := range pa {
			if !bytes.Equal(pa[i], plains[i]) {
				t.Errorf("k=%d: a frame %d differs", k, i)
			}
		}
		for i := range pb {
			if !bytes.Equal(pb[i], plains[k+i]) {
				t.Errorf("k=%d: b frame %d differs", k, i)
			}
			if fb[i].Seq != uint32(k+i) {
				t.Errorf("k=%d: b frame %d has seq %d, want %d", k, i, fb[i].Seq, k+i)
			}
		}
		if k > 0 && fa[k-1].Seq != uint32(k-1) {
			t.Errorf("k=%d: a last seq %d", k, fa[k-1].Seq)
		}
	}
}

// TestSplitTwice cuts a part into three and checks the middle piece, which
// starts at a non-zero seq and does not end at the end of the original.
func TestSplitTwice(t *testing.T) {
	plains := [][]byte{
		compressible(10_000, 20), compressible(20_000, 21), incompressible(30_000, 22),
		compressible(40_000, 23), compressible(50_000, 24),
	}
	data, frames := encode(t, 3, plains)

	off1, _ := Offset(frames, 1)
	off4, _ := Offset(frames, 4)
	middle := data[off1:off4]

	sm, err := Scan(bytes.NewReader(middle))
	if err != nil {
		t.Fatal(err)
	}
	if hexID(sm) != hexID(frames[1:4]) {
		t.Errorf("middle id %s, predicted %s", hexID(sm), hexID(frames[1:4]))
	}
	pm, fm, err := decode(t, middle)
	if err != nil {
		t.Fatal(err)
	}
	if len(pm) != 3 {
		t.Fatalf("middle has %d frames, want 3", len(pm))
	}
	for i := range pm {
		if !bytes.Equal(pm[i], plains[1+i]) {
			t.Errorf("middle frame %d differs", i)
		}
		if fm[i].Seq != uint32(1+i) {
			t.Errorf("middle frame %d seq %d, want %d", i, fm[i].Seq, 1+i)
		}
	}
	// The ID of the whole is not the concatenation of the IDs of the pieces,
	// but every piece is predictable from the frame list alone.
	if pid(frames) == pid(frames[:1]) || pid(frames[:1]) == pid(frames[1:4]) {
		t.Error("distinct frame ranges produced the same ID")
	}
}

func TestOffsetRange(t *testing.T) {
	_, frames := encode(t, 0, [][]byte{{1}, {2}})
	for _, k := range []int{-1, 3} {
		if _, err := Offset(frames, k); err == nil {
			t.Errorf("k=%d: expected an error", k)
		}
	}
	off, err := Offset(frames, 2)
	if err != nil || off != 2*(HeaderLen+1+TagLen) {
		t.Errorf("offset of the end: %d, %v", off, err)
	}
}

func TestTamper(t *testing.T) {
	plains := [][]byte{compressible(40_000, 30), incompressible(40_000, 31)}
	data, frames := encode(t, 3, plains)
	off1, _ := Offset(frames, 1)

	t.Run("body byte", func(t *testing.T) {
		d := bytes.Clone(data)
		d[off1+HeaderLen+100] ^= 0x01
		if _, _, err := decode(t, d); err == nil || !strings.Contains(err.Error(), "seq 1") {
			t.Errorf("expected an authentication error for frame seq 1, got %v", err)
		}
		// Scan has no key and cannot notice, but the ID changes.
		s, err := Scan(bytes.NewReader(d))
		if err != nil {
			t.Fatal(err)
		}
		if pid(s) == pid(frames) {
			t.Error("ID did not change after tampering with a body")
		}
	})

	t.Run("header flags byte", func(t *testing.T) {
		d := bytes.Clone(data)
		d[off1+7] ^= byte(FlagCompressed) // frame 1 is raw, claim it is compressed
		_, _, err := decode(t, d)
		if err == nil {
			t.Error("expected an error: the header is authenticated")
		}
	})

	t.Run("header unknown flag", func(t *testing.T) {
		d := bytes.Clone(data)
		d[7] |= 0x80
		_, err := Scan(bytes.NewReader(d))
		if err == nil || !strings.Contains(err.Error(), "unknown flags 0x81") {
			t.Errorf("expected an unknown-flags error naming the value, got %v", err)
		}
	})

	t.Run("header body length", func(t *testing.T) {
		d := bytes.Clone(data)
		d[12], d[13], d[14], d[15] = 0xff, 0xff, 0xff, 0xff
		_, err := Scan(bytes.NewReader(d))
		if err == nil || !strings.Contains(err.Error(), "4294967295") {
			t.Errorf("expected a body-length error naming the value, got %v", err)
		}
	})

	t.Run("raw frame length mismatch", func(t *testing.T) {
		d := bytes.Clone(data)
		d[off1+11] ^= 0x01 // plain_len of the raw frame 1 no longer matches body_len
		_, err := Scan(bytes.NewReader(d))
		if err == nil || !strings.Contains(err.Error(), "raw frame") {
			t.Errorf("expected a raw-frame length error, got %v", err)
		}
	})
}

func TestWrongKey(t *testing.T) {
	data, _ := encode(t, 3, [][]byte{compressible(1000, 40)})
	other := testKey
	other[0] ^= 1
	r, err := NewReader(bytes.NewReader(data), other)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, _, err := r.ReadFrame(); err == nil {
		t.Error("expected an authentication error with a wrong key")
	}
}

func TestTruncated(t *testing.T) {
	data, _ := encode(t, 3, [][]byte{compressible(1000, 50), compressible(1000, 51)})
	for _, cut := range []int{len(data) - 1, len(data) - TagLen, len(data) - HeaderLen - 5, HeaderLen + 3} {
		d := data[:cut]
		if _, err := Scan(bytes.NewReader(d)); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("cut at %d: scan error %v, want ErrUnexpectedEOF", cut, err)
		}
		if _, _, err := decode(t, d); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("cut at %d: decode error %v, want ErrUnexpectedEOF", cut, err)
		}
	}
	// A cut exactly between frames is a shorter, valid part.
	frames, _ := Scan(bytes.NewReader(data))
	off, _ := Offset(frames, 1)
	if s, err := Scan(bytes.NewReader(data[:off])); err != nil || len(s) != 1 {
		t.Errorf("cut between frames: %d frames, %v", len(s), err)
	}
}

func TestEmptyPart(t *testing.T) {
	data, frames := encode(t, 3, nil)
	if len(data) != 0 || len(frames) != 0 {
		t.Fatalf("empty part stored %d bytes, %d frames", len(data), len(frames))
	}
	s, err := Scan(bytes.NewReader(data))
	if err != nil || len(s) != 0 {
		t.Errorf("scan of empty part: %d frames, %v", len(s), err)
	}
}

// TestEncoderPerFrame: frames of one part go each compressed by its
// encoder, or raw, and read back the same.
func TestEncoderPerFrame(t *testing.T) {
	plains := [][]byte{compressible(100_000, 60), compressible(100_000, 61), compressible(100_000, 62), compressible(100_000, 63)}
	best, fastest := encoder(t, 11), encoder(t, 1)
	data, frames := encodeWith(t, []*zstd.Encoder{best, nil, fastest, best}, plains)
	for i, want := range []bool{true, false, true, true} {
		if got := frames[i].Flags&FlagCompressed != 0; got != want {
			t.Errorf("frame %d: compressed %v, want %v", i, got, want)
		}
	}
	if frames[0].BodyLen >= frames[2].BodyLen {
		t.Errorf("best gave %d bytes, fastest %d: want best smaller on similar data", frames[0].BodyLen, frames[2].BodyLen)
	}
	got, _, err := decode(t, data)
	if err != nil {
		t.Fatal(err)
	}
	for i := range plains {
		if !bytes.Equal(got[i], plains[i]) {
			t.Errorf("frame %d reads back different", i)
		}
	}
}

func TestFrameTooLarge(t *testing.T) {
	w, err := NewWriter(io.Discard, testKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteFrame(make([]byte, MaxPlainLen+1), nil); err == nil || !strings.Contains(err.Error(), "exceeds the limit") {
		t.Errorf("expected a limit error, got %v", err)
	}
}

func pid(frames []Frame) [32]byte { return ID(CipherHashes(frames)) }

func hexID(frames []Frame) string { return fmt.Sprintf("%x", pid(frames)) }
