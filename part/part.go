// Package part implements the on-storage format of a part: a sequence of
// frames, each compressed and encrypted independently, so a part can be split
// between any two frames without touching a byte of ciphertext.
// See spec.md, section 4.
//
// Frame layout:
//
//	seq       u32 BE  number of the frame in the original, never split, part
//	flags     u32 BE  bit 0: body is zstd-compressed
//	plain_len u32 BE  length of the plaintext
//	body_len  u32 BE  length of body, including the 16-byte GCM tag
//	body      AES-256-GCM(key, nonce(seq), compressed-or-raw plaintext, aad=header)
package part

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
)

const (
	// HeaderLen is the size of a frame header in bytes.
	HeaderLen = 16
	// TagLen is the size of the AES-GCM authentication tag.
	TagLen = 16
	// FlagCompressed marks a frame whose body is zstd-compressed.
	FlagCompressed uint32 = 1
	// MaxPlainLen bounds the plaintext of one frame. CDC frames are at most
	// 8 MiB; the bound protects readers from corrupt headers.
	MaxPlainLen = 64 << 20

	// zstd may expand incompressible input a little; such frames are stored
	// raw, so the real bound is tighter, but keep a margin.
	maxBodyLen = MaxPlainLen + 1<<16 + TagLen
	nonceLen   = 12
)

// Key is a per-part AES-256 key. Parts produced by a split share the key of
// the original part.
type Key [32]byte

// Frame describes one frame as stored, without its content.
type Frame struct {
	Seq      uint32
	Flags    uint32
	PlainLen uint32
	BodyLen  uint32
	// CipherHash is SHA-256(header || body) truncated to 16 bytes. The part
	// ID is derived from these, so IDs of split halves are computable without
	// the data.
	CipherHash [16]byte
}

// Len returns the stored size of the frame, header included.
func (f Frame) Len() int64 { return HeaderLen + int64(f.BodyLen) }

func (f Frame) header() (h [HeaderLen]byte) {
	binary.BigEndian.PutUint32(h[0:], f.Seq)
	binary.BigEndian.PutUint32(h[4:], f.Flags)
	binary.BigEndian.PutUint32(h[8:], f.PlainLen)
	binary.BigEndian.PutUint32(h[12:], f.BodyLen)
	return h
}

func parseHeader(h [HeaderLen]byte) Frame {
	return Frame{
		Seq:      binary.BigEndian.Uint32(h[0:]),
		Flags:    binary.BigEndian.Uint32(h[4:]),
		PlainLen: binary.BigEndian.Uint32(h[8:]),
		BodyLen:  binary.BigEndian.Uint32(h[12:]),
	}
}

func nonce(seq uint32) []byte {
	n := make([]byte, nonceLen)
	binary.BigEndian.PutUint32(n[8:], seq)
	return n
}

func newAEAD(key Key) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// ID returns the part ID: SHA-256 over the cipher hashes of its frames in
// order. The ID of a sub-range of frames is the ID of the part obtained by
// splitting at that range, so it is computable from metadata alone.
func ID(hashes [][16]byte) [32]byte {
	h := sha256.New()
	for _, c := range hashes {
		h.Write(c[:])
	}
	var id [32]byte
	copy(id[:], h.Sum(nil))
	return id
}

// CipherHashes extracts the cipher hashes of frames, the input of ID.
func CipherHashes(frames []Frame) [][16]byte {
	hashes := make([][16]byte, len(frames))
	for i, f := range frames {
		hashes[i] = f.CipherHash
	}
	return hashes
}

// Offset returns the byte offset at which frame k starts, i.e. the split
// point that yields frames[:k] and frames[k:].
func Offset(frames []Frame, k int) (int64, error) {
	if k < 0 || k > len(frames) {
		return 0, fmt.Errorf("part: split index %d out of range for %d frames", k, len(frames))
	}
	var off int64
	for _, f := range frames[:k] {
		off += f.Len()
	}
	return off, nil
}

// Writer encodes the frames of one new part to an io.Writer.
type Writer struct {
	w      io.Writer
	aead   cipher.AEAD
	enc    *zstd.Encoder // nil when compression is off
	seq    uint32
	frames []Frame
	zbuf   []byte
	out    []byte
}

// NewWriter returns a Writer encrypting with key. level is a zstd level, 1 to
// 22; 0 stores frames uncompressed (libzstd treats 0 as "default", hence the
// explicit meaning here).
func NewWriter(w io.Writer, key Key, level int) (*Writer, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	pw := &Writer{w: w, aead: aead}
	if level != 0 {
		if level < 0 || level > 22 {
			return nil, fmt.Errorf("part: zstd level %d is outside 0..22", level)
		}
		pw.enc, err = zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)),
			zstd.WithEncoderConcurrency(1))
		if err != nil {
			return nil, err
		}
	}
	return pw, nil
}

// WriteFrame compresses, encrypts and writes one frame. A frame that does not
// shrink under compression is stored raw.
func (pw *Writer) WriteFrame(plain []byte) (Frame, error) {
	if len(plain) > MaxPlainLen {
		return Frame{}, fmt.Errorf("part: frame seq %d: plaintext of %d bytes exceeds the limit of %d", pw.seq, len(plain), MaxPlainLen)
	}
	body, flags := plain, uint32(0)
	if pw.enc != nil && len(plain) > 0 {
		pw.zbuf = pw.enc.EncodeAll(plain, pw.zbuf[:0])
		if len(pw.zbuf) < len(plain) {
			body, flags = pw.zbuf, FlagCompressed
		}
	}
	f := Frame{Seq: pw.seq, Flags: flags, PlainLen: uint32(len(plain)), BodyLen: uint32(len(body) + TagLen)}
	hdr := f.header()
	pw.out = append(pw.out[:0], hdr[:]...)
	pw.out = pw.aead.Seal(pw.out, nonce(f.Seq), body, hdr[:])
	sum := sha256.Sum256(pw.out)
	copy(f.CipherHash[:], sum[:16])
	if _, err := pw.w.Write(pw.out); err != nil {
		return Frame{}, fmt.Errorf("part: frame seq %d: write %d bytes: %w", f.Seq, len(pw.out), err)
	}
	pw.frames = append(pw.frames, f)
	pw.seq++
	return f, nil
}

// Frames returns the frames written so far.
func (pw *Writer) Frames() []Frame { return pw.frames }

// Close releases the compressor. The underlying io.Writer is not closed.
func (pw *Writer) Close() error {
	if pw.enc != nil {
		return pw.enc.Close()
	}
	return nil
}

// readRaw reads one frame as stored, header and body, without decrypting.
// *buf is reused and grown as needed. Returns io.EOF when r is exhausted
// exactly at a frame boundary.
func readRaw(r io.Reader, buf *[]byte) (Frame, []byte, error) {
	var hdr [HeaderLen]byte
	if n, err := io.ReadFull(r, hdr[:]); err != nil {
		if err == io.EOF {
			return Frame{}, nil, io.EOF
		}
		return Frame{}, nil, fmt.Errorf("part: read frame header: got %d of %d bytes: %w", n, HeaderLen, err)
	}
	f := parseHeader(hdr)
	switch {
	case f.Flags&^FlagCompressed != 0:
		return Frame{}, nil, fmt.Errorf("part: frame seq %d: unknown flags %#x", f.Seq, f.Flags)
	case f.BodyLen < TagLen || f.BodyLen > maxBodyLen:
		return Frame{}, nil, fmt.Errorf("part: frame seq %d: body length %d is outside %d..%d", f.Seq, f.BodyLen, TagLen, maxBodyLen)
	case f.PlainLen > MaxPlainLen:
		return Frame{}, nil, fmt.Errorf("part: frame seq %d: plain length %d exceeds the limit of %d", f.Seq, f.PlainLen, MaxPlainLen)
	case f.Flags&FlagCompressed == 0 && f.BodyLen != f.PlainLen+TagLen:
		return Frame{}, nil, fmt.Errorf("part: frame seq %d: raw frame has body length %d, want plain length %d + tag %d", f.Seq, f.BodyLen, f.PlainLen, TagLen)
	}
	need := HeaderLen + int(f.BodyLen)
	if cap(*buf) < need {
		*buf = make([]byte, need)
	}
	raw := (*buf)[:need]
	copy(raw, hdr[:])
	if n, err := io.ReadFull(r, raw[HeaderLen:]); err != nil {
		return Frame{}, nil, fmt.Errorf("part: frame seq %d: read body: got %d of %d bytes: %w", f.Seq, n, f.BodyLen, err)
	}
	sum := sha256.Sum256(raw)
	copy(f.CipherHash[:], sum[:16])
	return f, raw, nil
}

// Scan parses a stored part without a key and returns its frames. It is what
// check and split use: cipher hashes, and therefore the ID, need no secrets.
func Scan(r io.Reader) ([]Frame, error) {
	var frames []Frame
	var buf []byte
	for {
		f, _, err := readRaw(r, &buf)
		if err == io.EOF {
			return frames, nil
		}
		if err != nil {
			return frames, err
		}
		frames = append(frames, f)
	}
}

// Reader decrypts and decompresses the frames of a part.
type Reader struct {
	r     io.Reader
	aead  cipher.AEAD
	dec   *zstd.Decoder
	raw   []byte
	plain []byte
}

// NewReader returns a Reader for a part encrypted with key.
func NewReader(r io.Reader, key Key) (*Reader, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	dec, err := zstd.NewReader(nil,
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxMemory(MaxPlainLen))
	if err != nil {
		return nil, err
	}
	return &Reader{r: r, aead: aead, dec: dec}, nil
}

// ReadFrame returns the plaintext of the next frame. The slice is valid until
// the next call. At the end of the part it returns io.EOF.
func (pr *Reader) ReadFrame() ([]byte, Frame, error) {
	f, raw, err := readRaw(pr.r, &pr.raw)
	if err != nil {
		return nil, Frame{}, err
	}
	hdr, body := raw[:HeaderLen], raw[HeaderLen:]
	plain, err := pr.aead.Open(body[:0], nonce(f.Seq), body, hdr)
	if err != nil {
		return nil, f, fmt.Errorf("part: frame seq %d: authentication failed: wrong key or corrupt data", f.Seq)
	}
	if f.Flags&FlagCompressed != 0 {
		pr.plain, err = pr.dec.DecodeAll(plain, pr.plain[:0])
		if err != nil {
			return nil, f, fmt.Errorf("part: frame seq %d: zstd: %w", f.Seq, err)
		}
		plain = pr.plain
	}
	if len(plain) != int(f.PlainLen) {
		return nil, f, fmt.Errorf("part: frame seq %d: got %d bytes of plaintext, header says %d", f.Seq, len(plain), f.PlainLen)
	}
	return plain, f, nil
}

// Close releases the decompressor. The underlying io.Reader is not closed.
func (pr *Reader) Close() { pr.dec.Close() }
