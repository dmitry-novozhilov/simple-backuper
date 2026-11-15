package compression

import (
	"bytes"
	"strings"
	"testing"
)

func TestSignature(t *testing.T) {
	long := strings.Repeat("ж", sniffLen) // 2 bytes a letter: the head ends on a whole one
	cut := "a" + long                     // ends inside a letter
	for _, tc := range []struct {
		name, data, want string
	}{
		{"text", "hello, world\n", Text},
		{"utf-8", "привет", Text},
		{"long text", long, Text},
		{"a letter cut at the end of the head", cut, Text},
		{"a letter cut at the end of the file", "привет"[:5], "d0bfd180"},
		{"NUL", "abc\x00def", "61626300"},
		{"invalid UTF-8", "abc\xffdef", "616263ff"},
		{"JPEG", "\xff\xd8\xff\xe0\x00\x10JFIF", "ffd8ffe0"},
		{"short binary", "\x00\x01", "0001"},
		{"empty", "", ""},
	} {
		if got := Signature([]byte(tc.data)); got != tc.want {
			t.Errorf("%s: Signature = %q, want %q", tc.name, got, tc.want)
		}
	}
	// NUL after the head does not count.
	if got := Signature([]byte(long + "\x00")); got != Text {
		t.Errorf("NUL after the head: %q", got)
	}
}

// add measures plain bytes of a class giving out.
func add(s *Stats, ext, sig string, plain, out int64) {
	for plain > 0 {
		n := min(plain, 1<<20)
		o := out * n / plain
		s.Add(ext, sig, n, o)
		plain -= n
		out -= o
	}
}

func TestBackOff(t *testing.T) {
	s := New(1)
	if c := s.Judge("jpg", "ffd8ffe0"); c != nil || s.Choose("jpg", "ffd8ffe0") != Best {
		t.Fatalf("unknown class: judged by %+v", c)
	}
	// Under the minimum nothing is judged.
	add(s, "jpg", "ffd8ffe0", MinMeasured-1, MinMeasured-1)
	if c := s.Judge("jpg", "ffd8ffe0"); c != nil {
		t.Errorf("judged under the minimum by %+v", c)
	}
	add(s, "jpg", "ffd8ffe0", 1, 1)
	if c := s.Judge("jpg", "ffd8ffe0"); c == nil || c.Kind != Pair || c.Worth() {
		t.Errorf("JPEG: judged by %+v, want the pair, not worth it", c)
	}
	// Another name, the same signature: the signature decides.
	if c := s.Judge("jpg (16)", "ffd8ffe0"); c == nil || c.Kind != Sig || c.Worth() {
		t.Errorf("jpg (16): judged by %+v, want the signature", c)
	}
	// Another signature of the same extension: the extension decides.
	if c := s.Judge("jpg", "ffd8ffe1"); c == nil || c.Kind != Extension || c.Ext != "jpg" {
		t.Errorf("jpg with another signature: judged by %+v, want the extension", c)
	}
	// A pair of its own wins over its signature and extension.
	add(s, "dat", "ffd8ffe0", 2*MinMeasured, MinMeasured)
	if c := s.Judge("dat", "ffd8ffe0"); c == nil || c.Kind != Pair || !c.Worth() {
		t.Errorf("dat: judged by %+v, want its pair, worth it", c)
	}
	// Text compresses anywhere.
	add(s, "txt", Text, MinMeasured, MinMeasured/4)
	if s.Choose("weird", Text) != Best {
		t.Error("text of an unknown extension is not compressed")
	}
	// The threshold: 3% saved is worth it, less is not.
	for _, tc := range []struct {
		out  int64
		want bool
	}{{970, true}, {971, false}} {
		c := Class{Plain: 1000, Out: tc.out}
		if c.Worth() != tc.want {
			t.Errorf("1000 bytes to %d: worth %v", tc.out, !tc.want)
		}
	}
	// Long extensions are cut, so they still meet their statistics.
	long := strings.Repeat("x", 40)
	add(s, long, "00000000", MinMeasured, MinMeasured)
	if c := s.Judge(long, "00000000"); c == nil || len(c.Ext) != maxExt {
		t.Errorf("long extension: judged by %+v", c)
	}
}

func TestProbes(t *testing.T) {
	s := New(1)
	add(s, "zip", "504b0304", MinMeasured, MinMeasured)
	var got []Choice
	for range 2*ProbeEvery + 1 {
		got = append(got, s.Choose("zip", "504b0304"))
	}
	for i, c := range got {
		if want := map[bool]Choice{true: Probe, false: AsIs}[i%ProbeEvery == 0]; c != want {
			t.Errorf("frame %d: %v, want %v", i, c, want)
		}
	}
	// Each pair counts its own frames.
	if c := s.Choose("zip", "504b0506"); c != Probe {
		t.Errorf("the first frame of another pair: %v, want a probe", c)
	}
	// Probes that start to compress bring the class back.
	add(s, "zip", "504b0304", MinMeasured, MinMeasured/2)
	if c := s.Choose("zip", "504b0304"); c != Best {
		t.Errorf("after compressible probes: %v", c)
	}
}

func TestHalving(t *testing.T) {
	s := New(1)
	add(s, "img", "00000000", halveAbove, halveAbove)
	s.Add("img", "00000000", 1<<20, 0)
	c := s.Judge("img", "00000000")
	if c == nil || c.Plain != (halveAbove+1<<20)/2 || c.Out != halveAbove/2 {
		t.Fatalf("after passing 1 GiB: %+v", c)
	}
}

func TestMarshal(t *testing.T) {
	s := New(3)
	add(s, "txt", Text, MinMeasured, MinMeasured/4)
	add(s, "x\xff", "ffd8ffe0", 100, 100) // an extension that is not UTF-8
	s2, err := Unmarshal(s.Marshal(), 4)
	if err != nil {
		t.Fatal(err)
	}
	a, b := s.Classes(), s2.Classes()
	if len(a) != 6 || len(a) != len(b) {
		t.Fatalf("classes: %d before, %d after", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Errorf("class %d: %+v before, %+v after", i, a[i], b[i])
		}
	}
	if c := s2.Judge("x\xff", "ffd8ffe0"); c != nil {
		t.Errorf("judged under the minimum after the round trip: %+v", c)
	}
	s2.Add("txt", Text, 1, 1)
	if c := s2.Judge("txt", Text); c == nil || c.Last != 4 {
		t.Errorf("a class measured in backup 4: %+v", c)
	}

	// The most recently measured classes are kept.
	s = New(1)
	for i := range maxClasses {
		s.Add(strings.Repeat("e", i%maxExt+1)+string(rune('a'+i/maxExt%26))+string(rune('a'+i/maxExt/26)), "", 1, 1)
	}
	s.n = 2
	s.Add("new", "00000000", 1, 1)
	s2, err = Unmarshal(s.Marshal(), 3)
	if err != nil {
		t.Fatal(err)
	}
	cs := s2.Classes()
	if len(cs) != maxClasses {
		t.Errorf("%d classes kept, want %d", len(cs), maxClasses)
	}
	for _, k := range []key{{Pair, "new", "00000000"}, {Sig, "", "00000000"}, {Extension, "new", ""}} {
		if s2.classes[k] == nil {
			t.Errorf("the latest class %+v was dropped", k)
		}
	}

	for _, bad := range [][]byte{nil, []byte("garbage"), New(1).Marshal()[:5]} {
		if _, err := Unmarshal(bad, 1); err == nil {
			t.Errorf("Unmarshal(%q) succeeded", bad)
		}
	}
	if _, err := Unmarshal(bytes.Clone(New(1).Marshal()), 1); err != nil {
		t.Errorf("empty statistics: %v", err)
	}
}

func TestExt(t *testing.T) {
	for path, want := range map[string]string{
		"a.txt": "txt", "/x/photo.JPG": "jpg", "dir.d/noext": "", ".bashrc": "", "a.tar.gz": "gz",
		"foo.jpg (16)": "jpg (16)", "trailing.": "",
	} {
		if got := Ext(path); got != want {
			t.Errorf("Ext(%q) = %q, want %q", path, got, want)
		}
	}
}
