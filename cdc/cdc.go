// Package cdc cuts a stream into frames by content (spec, section 5): a
// simplified FastCDC over a Gear hash. A frame ends at a byte at which the
// top bits of the rolling hash of the last 64 bytes are zero, no earlier
// than Min bytes and no later than Max bytes from the start of the frame.
// The condition depends only on the bytes around it, so the same data is
// cut at the same places whatever its offset in the file. After one common
// boundary all following boundaries coincide too, which makes a shifted or
// partly changed file share all its frames with the original except the
// few around the change.
//
// The Gear table is derived from a key, so a storage that sees frame sizes
// cannot tell how data known to it would have been cut.
package cdc

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"math/bits"
)

// Params are the cut parameters. They are fixed per storage in meta:
// changing them breaks nothing but ends deduplication between old and new
// frames.
type Params struct {
	Min int `json:"min"` // no frame is shorter, except the last of a stream
	Avg int `json:"avg"` // mean frame length, about; Avg - Min must be a power of two
	Max int `json:"max"` // no frame is longer
}

// Default is 1 MiB, 2 MiB, 8 MiB.
var Default = Params{Min: 1 << 20, Avg: 2 << 20, Max: 8 << 20}

// window is how many bytes the Gear hash remembers: one per bit of state.
const window = 64

// Chunker cuts streams with one key and one set of parameters.
type Chunker struct {
	p    Params
	mask uint64
	gear [256]uint64
}

// New validates p and derives the Gear table from key.
func New(key [32]byte, p Params) (*Chunker, error) {
	gap := p.Avg - p.Min
	switch {
	case p.Min < 1:
		return nil, fmt.Errorf("cdc: min %d, want at least 1", p.Min)
	case gap < 1 || gap&(gap-1) != 0:
		return nil, fmt.Errorf("cdc: avg %d - min %d = %d is not a power of two", p.Avg, p.Min, gap)
	case p.Max < p.Avg:
		return nil, fmt.Errorf("cdc: max %d is below avg %d", p.Max, p.Avg)
	}
	// A hit has probability 2^-k per byte once Min is reached, so frames
	// run Min + 2^k = Avg on average, apart from the cut at Max.
	k := bits.TrailingZeros(uint(gap))
	c := &Chunker{p: p, mask: ^uint64(0) << (64 - k)}
	if k == 0 {
		c.mask = 0
	}
	for i := 0; i < len(c.gear)/4; i++ {
		sum := sha256.Sum256(append(key[:], byte(i)))
		for j := 0; j < 4; j++ {
			c.gear[i*4+j] = binary.BigEndian.Uint64(sum[j*8:])
		}
	}
	return c, nil
}

// Params returns the parameters the chunker was made with.
func (c *Chunker) Params() Params { return c.p }

// cut returns the length of the frame at the start of data, which holds at
// least Max bytes or the rest of the stream.
func (c *Chunker) cut(data []byte) int {
	n := min(len(data), c.p.Max)
	if n <= c.p.Min {
		return n
	}
	// The hash forgets everything older than the window, so it is warmed
	// up only from window bytes before the first possible cut.
	var h uint64
	for i := max(c.p.Min-window, 0); i < n; i++ {
		h = h<<1 + c.gear[data[i]]
		if i+1 >= c.p.Min && h&c.mask == 0 {
			return i + 1
		}
	}
	return n
}

// Reader cuts one stream into frames.
type Reader struct {
	c   *Chunker
	r   io.Reader
	buf []byte // buf[pos:] is read from r and not yet returned
	pos int
	err error // the first error from r, sticky
}

// NewReader returns a Reader that cuts r. Its buffer is twice the largest
// frame, 16 MiB with the default parameters: a reader of many small files
// should Reset one rather than make a new one for each.
func (c *Chunker) NewReader(r io.Reader) *Reader {
	return &Reader{c: c, r: r, buf: make([]byte, 0, 2*c.p.Max)}
}

// Reset makes the Reader cut r from its start, keeping the buffer.
func (rd *Reader) Reset(r io.Reader) {
	rd.r, rd.buf, rd.pos, rd.err = r, rd.buf[:0], 0, nil
}

// Next returns the next frame, or io.EOF after the last one. The slice is
// valid until the next call. A read error is returned as it is, even if
// some data was buffered before it.
func (rd *Reader) Next() ([]byte, error) {
	if err := rd.fill(); err != nil {
		return nil, err
	}
	n := rd.c.cut(rd.buf[rd.pos:])
	if n == 0 {
		return nil, io.EOF
	}
	frame := rd.buf[rd.pos : rd.pos+n]
	rd.pos += n
	return frame, nil
}

// fill reads until buf[pos:] holds Max bytes or the stream has ended.
func (rd *Reader) fill() error {
	if cap(rd.buf)-rd.pos < rd.c.p.Max {
		rd.buf = rd.buf[:copy(rd.buf, rd.buf[rd.pos:])]
		rd.pos = 0
	}
	for len(rd.buf)-rd.pos < rd.c.p.Max && rd.err == nil {
		n, err := rd.r.Read(rd.buf[len(rd.buf):cap(rd.buf)])
		rd.buf = rd.buf[:len(rd.buf)+n]
		rd.err = err
	}
	if rd.err != nil && rd.err != io.EOF {
		return rd.err
	}
	return nil
}
