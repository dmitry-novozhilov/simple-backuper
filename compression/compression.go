// Package compression decides how the frames of a file are compressed,
// from what compressing data of the same class saved before (spec, section
// 5.1): a class that saves little is stored as is without trying, the rest
// is compressed at the best level. A class is the extension of the file
// and the signature of its first bytes; the decision backs off from the
// pair to the signature alone and then to the extension alone, taking the
// first that has been measured enough.
package compression

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

const (
	// MinMeasured is the plaintext a class needs measured before it is
	// judged.
	MinMeasured = 8 << 20
	// MinSaving is the share a class has to save to be compressed.
	MinSaving = 0.03
	// ProbeEvery: of the frames of a class stored as is, one in this many
	// is compressed at the fastest level to keep its statistics fresh.
	ProbeEvery = 32

	halveAbove = 1 << 30 // a class above this much plaintext has its counters halved
	maxClasses = 4096    // kept in the blob, the least recently seen go first
	maxExt     = 32      // longer extensions are cut, which bounds the blob
	sniffLen   = 4096    // the head of a file the text test looks at
	version    = 1       // of the blob
)

// Ext is the extension of a file, lower case and without the dot. A
// dotfile such as ".bashrc" has none.
func Ext(path string) string {
	base := filepath.Base(path)
	ext := filepath.Ext(base)
	if ext == base {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(ext, "."))
}

// Text is the signature of text: no NUL and valid UTF-8 in the head.
const Text = "text"

// Signature names the kind of data by the first bytes of a file: Text
// when the first 4 KiB hold no NUL and are valid UTF-8, where a character
// cut at the end of a longer head counts as valid, else the first 4 bytes
// in hex.
func Signature(first []byte) string {
	head := first[:min(len(first), sniffLen)]
	if len(head) > 0 && bytes.IndexByte(head, 0) < 0 {
		if utf8.Valid(head) {
			return Text
		}
		if len(first) > len(head) {
			for i := 1; i < utf8.UTFMax && i < len(head); i++ {
				if !utf8.FullRune(head[len(head)-i:]) && utf8.Valid(head[:len(head)-i]) {
					return Text
				}
			}
		}
	}
	return hex.EncodeToString(head[:min(len(head), 4)])
}

// Choice is what to do with a frame.
type Choice int

const (
	Best  Choice = iota // compress at the best level
	AsIs                // store as is, without trying
	Probe               // compress at the fastest level, to measure the class
)

// Kind is the level of a class in the back-off.
type Kind uint8

const (
	Pair      Kind = iota // extension and signature
	Sig                   // signature, any extension
	Extension             // extension, any signature
)

func (k Kind) String() string {
	return [...]string{"pair", "signature", "extension"}[k]
}

type key struct {
	kind     Kind
	ext, sig string
}

// Class is what compressing the frames of a class saved.
type Class struct {
	Kind     Kind
	Ext, Sig string // Ext is empty for Sig, Sig for Extension
	Plain    int64  // plaintext measured
	Out      int64  // what compressing it gave, a frame that did not shrink counted as is
	Last     int64  // the backup that last measured it
}

// Worth tells whether a class saves enough to be compressed.
func (c *Class) Worth() bool { return float64(c.Plain-c.Out) >= MinSaving*float64(c.Plain) }

// Stats is what compressing saved, by class. Its methods may be called
// from several goroutines at once.
type Stats struct {
	// Min is the plaintext a class needs measured before it is judged,
	// MinMeasured unless a test sets less. Set it before use.
	Min     int64
	mu      sync.Mutex
	n       int64 // the current backup
	classes map[key]*Class
	probes  map[key]int // frames of a pair stored as is in this run
}

// New returns empty statistics for backup n.
func New(n int64) *Stats {
	return &Stats{Min: MinMeasured, n: n, classes: map[key]*Class{}, probes: map[key]int{}}
}

// keys are the classes of a frame, in the order of the back-off.
func keys(ext, sig string) [3]key {
	if len(ext) > maxExt {
		ext = ext[:maxExt]
	}
	return [3]key{{Pair, ext, sig}, {Sig, "", sig}, {Extension, ext, ""}}
}

// Judge returns a copy of the class that decides for the extension and
// signature, the first in the back-off measured enough, or nil when none
// is: such data is compressed, which measures it.
func (s *Stats) Judge(ext, sig string) *Class {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.judge(ext, sig); c != nil {
		cc := *c
		return &cc
	}
	return nil
}

func (s *Stats) judge(ext, sig string) *Class {
	for _, k := range keys(ext, sig) {
		if c := s.classes[k]; c != nil && c.Plain >= s.Min {
			return c
		}
	}
	return nil
}

// Class returns a copy of a class, nil when it has not been measured.
// ext is ignored for Sig and sig for Extension.
func (s *Stats) Class(kind Kind, ext, sig string) *Class {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := keys(ext, sig)[kind]
	if c := s.classes[k]; c != nil {
		cc := *c
		return &cc
	}
	return nil
}

// Choose says what to do with a new frame of a file.
func (s *Stats) Choose(ext, sig string) Choice {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.judge(ext, sig); c == nil || c.Worth() {
		return Best
	}
	k := keys(ext, sig)[0]
	n := s.probes[k]
	s.probes[k] = n + 1
	if n%ProbeEvery == 0 {
		return Probe
	}
	return AsIs
}

// Add counts a compressed frame: plain bytes gave out, which is plain for
// a frame that did not shrink.
func (s *Stats) Add(ext, sig string, plain, out int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys(ext, sig) {
		c := s.classes[k]
		if c == nil {
			c = &Class{Kind: k.kind, Ext: k.ext, Sig: k.sig}
			s.classes[k] = c
		}
		c.Plain += plain
		c.Out += out
		c.Last = s.n
		if c.Plain > halveAbove {
			// The old weighs as much as the new from here on.
			c.Plain /= 2
			c.Out /= 2
		}
	}
}

// Classes returns the classes, the largest first.
func (s *Stats) Classes() []Class {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Class, 0, len(s.classes))
	for _, c := range s.classes {
		out = append(out, *c)
	}
	slices.SortFunc(out, func(a, b Class) int {
		return cmp.Or(cmp.Compare(b.Plain, a.Plain), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Ext, b.Ext), cmp.Compare(a.Sig, b.Sig))
	})
	return out
}

// wire is the blob: JSON compressed with zstd. Ext is bytes, as file names
// are, so that a name that is not UTF-8 comes back the same.
type wire struct {
	Version int         `json:"v"`
	Classes []wireClass `json:"c"`
}

type wireClass struct {
	Kind  Kind   `json:"k"`
	Ext   []byte `json:"e,omitempty"`
	Sig   string `json:"s,omitempty"`
	Plain int64  `json:"p"`
	Out   int64  `json:"o"`
	Last  int64  `json:"n"`
}

// Marshal encodes the statistics, at most 4096 classes: the most recently
// measured, the largest of them first.
func (s *Stats) Marshal() []byte {
	cs := s.Classes()
	slices.SortStableFunc(cs, func(a, b Class) int { return cmp.Compare(b.Last, a.Last) })
	w := wire{Version: version, Classes: make([]wireClass, 0, min(len(cs), maxClasses))}
	for _, c := range cs[:min(len(cs), maxClasses)] {
		w.Classes = append(w.Classes, wireClass{c.Kind, []byte(c.Ext), c.Sig, c.Plain, c.Out, c.Last})
	}
	data, err := json.Marshal(w)
	if err != nil {
		panic(err) // plain structs
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		panic(err) // only for bad options
	}
	defer enc.Close()
	return enc.EncodeAll(data, nil)
}

// Unmarshal decodes statistics written by Marshal, for backup n.
func Unmarshal(blob []byte, n int64) (*Stats, error) {
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20))
	if err != nil {
		return nil, fmt.Errorf("compression: statistics: %w", err)
	}
	defer dec.Close()
	data, err := dec.DecodeAll(blob, nil)
	if err != nil {
		return nil, fmt.Errorf("compression: statistics of %d bytes: %w", len(blob), err)
	}
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return nil, fmt.Errorf("compression: statistics of %d bytes: %w", len(blob), err)
	}
	if w.Version != version {
		return nil, fmt.Errorf("compression: statistics of version %d, this build reads %d", w.Version, version)
	}
	s := New(n)
	for _, c := range w.Classes {
		if c.Kind > Extension {
			return nil, fmt.Errorf("compression: statistics: class of kind %d", c.Kind)
		}
		s.classes[key{c.Kind, string(c.Ext), c.Sig}] = &Class{c.Kind, string(c.Ext), c.Sig, c.Plain, c.Out, c.Last}
	}
	return s, nil
}
