package cdc

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

// Small parameters keep the tests fast; the algorithm does not care.
var testParams = Params{Min: 1024, Avg: 2048, Max: 8192}

var testKey = [32]byte{'k'}

func random(n int, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, 0))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

func newChunker(t *testing.T, p Params) *Chunker {
	t.Helper()
	c, err := New(testKey, p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// frames cuts data read through r and returns copies of the frames.
func frames(t *testing.T, c *Chunker, r io.Reader) [][]byte {
	t.Helper()
	rd := c.NewReader(r)
	var out [][]byte
	for {
		f, err := rd.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, slices.Clone(f))
	}
}

// cuts returns the end offset of every frame.
func cuts(fs [][]byte) []int {
	var out []int
	off := 0
	for _, f := range fs {
		off += len(f)
		out = append(out, off)
	}
	return out
}

func TestParams(t *testing.T) {
	for _, c := range []struct {
		p    Params
		want string
	}{
		{Params{0, 1024, 2048}, "min 0"},
		{Params{1024, 1024, 2048}, "= 0 is not a power of two"},
		{Params{1024, 1600, 2048}, "= 576 is not a power of two"},
		{Params{1024, 4000, 8192}, "= 2976 is not a power of two"},
		{Params{1024, 2048, 2047}, "max 2047 is below avg 2048"},
	} {
		_, err := New(testKey, c.p)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.p, err, c.want)
		}
	}
	for _, p := range []Params{Default, testParams, {1, 2, 2}, {1024, 1025, 1025}} {
		if c, err := New(testKey, p); err != nil || c.Params() != p {
			t.Errorf("%+v: %v", p, err)
		}
	}
}

func TestSmallStreams(t *testing.T) {
	c := newChunker(t, testParams)
	if fs := frames(t, c, bytes.NewReader(nil)); len(fs) != 0 {
		t.Errorf("empty stream gave %d frames", len(fs))
	}
	for _, n := range []int{1, 63, testParams.Min - 1, testParams.Min} {
		data := random(n, 1)
		fs := frames(t, c, bytes.NewReader(data))
		if len(fs) != 1 || !bytes.Equal(fs[0], data) {
			t.Errorf("%d bytes gave %d frames", n, len(fs))
		}
	}
}

func TestBounds(t *testing.T) {
	c := newChunker(t, testParams)
	data := random(4<<20, 2)
	fs := frames(t, c, bytes.NewReader(data))
	if !bytes.Equal(bytes.Join(fs, nil), data) {
		t.Fatal("frames do not reassemble into the data")
	}
	for i, f := range fs {
		if len(f) > testParams.Max || (len(f) < testParams.Min && i != len(fs)-1) {
			t.Errorf("frame %d of %d has %d bytes", i, len(fs), len(f))
		}
	}
	mean := len(data) / len(fs)
	if mean < testParams.Avg*9/10 || mean > testParams.Avg*11/10 {
		t.Errorf("mean frame %d bytes, want about %d", mean, testParams.Avg)
	}
}

func TestMax(t *testing.T) {
	p := Params{Min: 1024, Avg: 2048, Max: 2560}
	c := newChunker(t, p)
	fs := frames(t, c, bytes.NewReader(random(1<<20, 3)))
	atMax := 0
	for _, f := range fs {
		if len(f) > p.Max {
			t.Fatalf("frame of %d bytes above max %d", len(f), p.Max)
		}
		if len(f) == p.Max {
			atMax++
		}
	}
	// A gap above Max - Min = 1536 has probability e^-1.5, about 22%.
	if atMax < len(fs)/10 {
		t.Errorf("%d of %d frames cut at max, expected about a fifth", atMax, len(fs))
	}
}

// resync checks that the cut offsets a and b, both relative to the same
// data, first coincide at most limit bytes after from and are identical
// from there on. It returns the first common offset.
func resync(t *testing.T, a, b []int, from, limit int) int {
	t.Helper()
	for i, off := range a {
		if off < from {
			continue
		}
		j := slices.Index(b, off)
		if j < 0 {
			continue
		}
		if off-from > limit {
			t.Errorf("first common cut %d bytes after %d, limit %d", off-from, from, limit)
		}
		if !slices.Equal(a[i:], b[j:]) {
			t.Errorf("cuts differ after the common cut at %d", off)
		}
		return off
	}
	t.Fatalf("no common cut after %d", from)
	return 0
}

func TestShift(t *testing.T) {
	c := newChunker(t, testParams)
	data := random(1<<20, 4)
	prefix := random(12345, 5)
	base := cuts(frames(t, c, bytes.NewReader(data)))
	shifted := cuts(frames(t, c, bytes.NewReader(slices.Concat(prefix, data))))
	for i := range shifted {
		shifted[i] -= len(prefix)
	}
	off := resync(t, base, shifted, 0, 10*testParams.Avg)
	t.Logf("shift by %d: cuts coincide from offset %d on", len(prefix), off)
}

func TestChange(t *testing.T) {
	c := newChunker(t, testParams)
	data := random(1<<20, 6)
	changed := slices.Clone(data)
	at, n := len(data)/2+777, 1000
	copy(changed[at:], random(n, 7))
	base := cuts(frames(t, c, bytes.NewReader(data)))
	after := cuts(frames(t, c, bytes.NewReader(changed)))
	// Nothing before the change moves.
	i := slices.IndexFunc(base, func(off int) bool { return off > at })
	if !slices.Equal(base[:i], after[:i]) {
		t.Errorf("cuts before the change differ: %v and %v", base[:i], after[:i])
	}
	off := resync(t, base, after, at+n, 10*testParams.Avg)
	t.Logf("%d bytes changed at %d: cuts coincide again from offset %d on", n, at, off)
}

func TestKey(t *testing.T) {
	data := random(1<<20, 8)
	a := cuts(frames(t, newChunker(t, testParams), bytes.NewReader(data)))
	b := cuts(frames(t, mustNew(t, [32]byte{'x'}, testParams), bytes.NewReader(data)))
	if slices.Equal(a, b) {
		t.Error("different keys cut at the same places")
	}
	if len(b) < len(a)/2 || len(b) > len(a)*2 {
		t.Errorf("%d frames with one key, %d with another", len(a), len(b))
	}
}

func mustNew(t *testing.T, key [32]byte, p Params) *Chunker {
	t.Helper()
	c, err := New(key, p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestReaders(t *testing.T) {
	c := newChunker(t, testParams)
	data := random(100_000, 9)
	want := frames(t, c, bytes.NewReader(data))
	for name, r := range map[string]io.Reader{
		"one byte":     iotest.OneByteReader(bytes.NewReader(data)),
		"half":         iotest.HalfReader(bytes.NewReader(data)),
		"data and EOF": iotest.DataErrReader(bytes.NewReader(data)),
	} {
		got := frames(t, c, r)
		if len(got) != len(want) || !slices.EqualFunc(got, want, bytes.Equal) {
			t.Errorf("%s reader: %d frames, want %d identical ones", name, len(got), len(want))
		}
	}
}

func TestReadError(t *testing.T) {
	c := newChunker(t, testParams)
	boom := errors.New("boom")
	r := io.MultiReader(bytes.NewReader(random(3000, 10)), iotest.ErrReader(boom))
	rd := c.NewReader(r)
	if _, err := rd.Next(); !errors.Is(err, boom) {
		t.Errorf("first Next: %v, want boom", err)
	}
	if _, err := rd.Next(); !errors.Is(err, boom) {
		t.Errorf("second Next: %v, want boom again", err)
	}
}

func BenchmarkCut(b *testing.B) {
	c, _ := New(testKey, Default)
	data := random(64<<20, 11)
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		rd := c.NewReader(bytes.NewReader(data))
		for {
			if _, err := rd.Next(); err != nil {
				break
			}
		}
	}
}

// TestReset: a reader reset onto another stream cuts it as a new one
// would, after a stream left half read or failed.
func TestReset(t *testing.T) {
	c := newChunker(t, testParams)
	a, b := random(100_000, 11), random(50_000, 12)
	rd := c.NewReader(bytes.NewReader(a))
	if _, err := rd.Next(); err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]io.Reader{
		"after a half read stream": bytes.NewReader(b),
		"after a failed one":       bytes.NewReader(a),
	} {
		rd.Reset(r)
		var got [][]byte
		for {
			f, err := rd.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, bytes.Clone(f))
		}
		data := b
		if name == "after a failed one" {
			data = a
		}
		if want := frames(t, c, bytes.NewReader(data)); !slices.EqualFunc(got, want, bytes.Equal) {
			t.Errorf("%s: %d frames, want %d identical ones", name, len(got), len(want))
		}
		rd.Reset(iotest.ErrReader(errors.New("boom")))
		if _, err := rd.Next(); err == nil {
			t.Fatal("no error from a failing stream")
		}
	}
}
