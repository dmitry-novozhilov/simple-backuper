package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

func random(n int, seed uint64) []byte {
	b := make([]byte, n)
	rand.NewChaCha8([32]byte{byte(seed)}).Read(b)
	return b
}

// testBackend runs every backend through the same scenario. The big
// object is longer than a multipart part, so S3 uploads it in parts.
func testBackend(t *testing.T, b Backend) {
	t.Helper()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	list := func(prefix string) []Object {
		t.Helper()
		l, err := b.List(ctx, prefix)
		must(err)
		return l
	}
	read := func(name string, offset, length int64) []byte {
		t.Helper()
		r, err := b.Get(ctx, name, offset, length)
		must(err)
		defer r.Close()
		data, err := io.ReadAll(r)
		must(err)
		return data
	}
	if l := list(""); len(l) != 0 {
		t.Fatalf("fresh storage lists %v", l)
	}

	counter, ok := b.(Counter)
	if !ok {
		t.Fatalf("%T does not count what it sends", b)
	}
	sentBefore := counter.Sent()
	small := []byte("meta contents")
	big := random(partSize+123456, 1)
	must(b.Put(ctx, "meta", bytes.NewReader(small), int64(len(small))))
	must(b.Put(ctx, "parts/big", bytes.NewReader(big), -1))
	must(b.Put(ctx, "parts/aaa", bytes.NewReader(big[:1000]), 1000))
	must(b.Put(ctx, "db/1", bytes.NewReader(small), int64(len(small))))
	// S3 sends the list of parts of a multipart upload as well.
	if sent, want := counter.Sent()-sentBefore, int64(2*len(small)+len(big)+1000); sent < want || sent > want+4096 {
		t.Errorf("sent %d bytes, want %d and at most a few KB more", sent, want)
	}

	if got := read("meta", 0, -1); !bytes.Equal(got, small) {
		t.Errorf("meta reads back as %q", got)
	}
	if got := read("parts/big", 0, -1); !bytes.Equal(got, big) {
		t.Errorf("big reads back with %d bytes, want %d", len(got), len(big))
	}
	at := int64(partSize + 5)
	if got := read("parts/big", at, 1000); !bytes.Equal(got, big[at:at+1000]) {
		t.Errorf("range at %d reads back wrong", at)
	}
	if got := read("parts/big", int64(len(big))-10, -1); !bytes.Equal(got, big[len(big)-10:]) {
		t.Errorf("tail reads back as %x", got)
	}
	if got := read("parts/big", 0, 0); len(got) != 0 {
		t.Errorf("zero-length read gave %d bytes", len(got))
	}
	if _, err := b.Get(ctx, "parts/missing", 0, -1); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "parts/missing") {
		t.Errorf("get of a missing object: %v", err)
	}

	want := []Object{{"db/1", 13}, {"meta", 13}, {"parts/aaa", 1000}, {"parts/big", int64(len(big))}}
	if l := list(""); !reflect.DeepEqual(l, want) {
		t.Errorf("list: %v, want %v", l, want)
	}
	if l := list("parts/"); !reflect.DeepEqual(l, want[2:]) {
		t.Errorf("list parts/: %v", l)
	}
	if l := list("nothing/"); len(l) != 0 {
		t.Errorf("list nothing/: %v", l)
	}

	must(b.Put(ctx, "meta", bytes.NewReader([]byte("new")), 3))
	if got := read("meta", 0, -1); string(got) != "new" {
		t.Errorf("overwritten meta reads back as %q", got)
	}
	if l := list("meta"); !reflect.DeepEqual(l, []Object{{"meta", 3}}) {
		t.Errorf("list after overwrite: %v", l)
	}

	// Split: one half longer than a part, then both halves small.
	off := int64(partSize + 777)
	must(b.Split(ctx, "parts/big", off, "parts/a", "parts/b"))
	if !bytes.Equal(read("parts/a", 0, -1), big[:off]) || !bytes.Equal(read("parts/b", 0, -1), big[off:]) {
		t.Error("halves of big differ from the ranges")
	}
	if !bytes.Equal(read("parts/big", 0, -1), big) {
		t.Error("split changed the source")
	}
	must(b.Split(ctx, "parts/aaa", 400, "parts/aaa1", "parts/aaa2"))
	if !bytes.Equal(read("parts/aaa1", 0, -1), big[:400]) || !bytes.Equal(read("parts/aaa2", 0, -1), big[400:1000]) {
		t.Error("halves of aaa differ from the ranges")
	}
	if l := list("parts/a"); len(l) != 4 || l[0].Size != off || l[3].Size != 600 {
		t.Errorf("list after splits: %v", l)
	}
	// Into directories that do not exist yet, as parts/ab/<id> names are.
	must(b.Split(ctx, "parts/aaa", 300, "parts/c1/x", "parts/c2/y"))
	if !bytes.Equal(read("parts/c1/x", 0, -1), big[:300]) || !bytes.Equal(read("parts/c2/y", 0, -1), big[300:1000]) {
		t.Error("halves of aaa in new directories differ from the ranges")
	}
	must(b.Delete(ctx, "parts/c1/x"))
	must(b.Delete(ctx, "parts/c2/y"))
	// Prefixes that end inside a directory name, at its end and above it.
	for _, name := range []string{"parts/0a/x", "parts/0b/y", "parts/1a/z", "parts/0z"} {
		must(b.Put(ctx, name, bytes.NewReader(small[:1]), 1))
	}
	names := func(prefix string) string {
		t.Helper()
		var s []string
		for _, o := range list(prefix) {
			s = append(s, o.Name)
		}
		return strings.Join(s, " ")
	}
	for prefix, want := range map[string]string{
		"parts/0":    "parts/0a/x parts/0b/y parts/0z",
		"parts/0a":   "parts/0a/x",
		"parts/0a/":  "parts/0a/x",
		"parts/0a/x": "parts/0a/x",
		"parts/1":    "parts/1a/z",
		"parts/2":    "",
	} {
		if got := names(prefix); got != want {
			t.Errorf("list %s: %q, want %q", prefix, got, want)
		}
	}
	if got := len(list("part")); got != 10 {
		t.Errorf("list part: %d objects", got)
	}
	dl, ok := b.(DirLister)
	if !ok {
		t.Fatalf("%T does not list by directories", b)
	}
	level := func(prefix string) string {
		t.Helper()
		objs, dirs, err := dl.ListDir(ctx, prefix)
		must(err)
		var s []string
		for _, o := range objs {
			s = append(s, fmt.Sprintf("%s:%d", o.Name, o.Size))
		}
		s = append(s, "|")
		for _, d := range dirs {
			if len(list(d)) > 0 { // a file system keeps the empty ones
				s = append(s, d)
			}
		}
		return strings.Join(s, " ")
	}
	for prefix, want := range map[string]string{
		"":          "meta:3 | db/ parts/",
		"parts/":    fmt.Sprintf("parts/0z:1 parts/a:%d parts/aaa:1000 parts/aaa1:400 parts/aaa2:600 parts/b:%d parts/big:%d | parts/0a/ parts/0b/ parts/1a/", off, int64(len(big))-off, len(big)),
		"parts/0a/": "parts/0a/x:1 |",
		"nothing/":  "|",
	} {
		if got := level(prefix); got != want {
			t.Errorf("list one level of %q: %q, want %q", prefix, got, want)
		}
	}
	for _, name := range []string{"parts/0a/x", "parts/0b/y", "parts/1a/z", "parts/0z"} {
		must(b.Delete(ctx, name))
	}
	if err := b.Split(ctx, "parts/missing", 1, "parts/x", "parts/y"); !errors.Is(err, ErrNotFound) {
		t.Errorf("split of a missing object: %v", err)
	}
	for _, at := range []int64{0, 1000, 1001} {
		if err := b.Split(ctx, "parts/aaa", at, "parts/x", "parts/y"); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("at %d", at)) || !strings.Contains(err.Error(), "1000 bytes") {
			t.Errorf("split at %d: %v", at, err)
		}
	}

	must(b.Delete(ctx, "parts/big"))
	must(b.Delete(ctx, "parts/big"))
	if _, err := b.Get(ctx, "parts/big", 0, -1); !errors.Is(err, ErrNotFound) {
		t.Errorf("get after delete: %v", err)
	}
	if l := list("parts/b"); len(l) != 1 || l[0].Name != "parts/b" {
		t.Errorf("list after delete: %v", l)
	}

	for _, name := range []string{"", ".", "..", "/abs", "../up", "a/../../b", "a//b", "a/"} {
		err := b.Put(ctx, name, bytes.NewReader(nil), 0)
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", name)) {
			t.Errorf("put %q: %v", name, err)
		}
		if _, err := b.Get(ctx, name, 0, -1); err == nil {
			t.Errorf("get %q succeeded", name)
		}
	}
}
