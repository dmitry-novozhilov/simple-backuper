package db

import (
	"slices"
	"testing"
)

// inPack places parts one after another in a pack.
func inPack(parts ...Part) (Pack, []Part) {
	ids := make([][32]byte, len(parts))
	for i, p := range parts {
		ids[i] = p.ID
	}
	k := Pack{ID: PackOf(ids)}
	out := slices.Clone(parts)
	for i := range out {
		out[i].Pack, out[i].PackOffset = k.ID, k.Size
		k.Size += out[i].Size
	}
	return k, out
}

func TestPacks(t *testing.T) {
	d := open(t)
	a, b, c := mkPart('a', 1), mkPart('b', 2), mkPart('c', 1)
	addParts(t, d, b) // b is an object of its own until it moves in
	k, ps := inPack(a, b, c)
	if err := d.AddPack(k, ps, nil); err != nil {
		t.Fatal(err)
	}
	got, err := d.PackParts(k.ID)
	if err != nil || len(got) != 3 {
		t.Fatalf("parts of the pack: %d, %v", len(got), err)
	}
	for i, p := range got {
		if p.ID != ps[i].ID || p.Pack != k.ID || p.PackOffset != ps[i].PackOffset || !p.Packed() {
			t.Errorf("part %d: %+v", i, p)
		}
	}
	if packs, err := d.Packs(); err != nil || len(packs) != 1 || packs[0] != k {
		t.Errorf("packs: %+v, %v", packs, err)
	}
	if g, err := d.GarbagePacks(0.25); err != nil || len(g) != 0 {
		t.Errorf("garbage in a full pack: %+v, %v", g, err)
	}

	// Splitting a part in a pack leaves its halves where they were.
	bb := got[1]
	h1, h2, _, err := bb.Split(1)
	if err != nil {
		t.Fatal(err)
	}
	if h1.PackOffset != bb.PackOffset || h2.PackOffset != bb.PackOffset+h1.Size || h1.Pack != k.ID || h2.Pack != k.ID {
		t.Errorf("halves at %d and %d of %x, the part at %d", h1.PackOffset, h2.PackOffset, h2.Pack, bb.PackOffset)
	}
	if err := d.SplitPart(&bb, &h1, &h2); err != nil {
		t.Fatal(err)
	}
	if got, err := d.PackParts(k.ID); err != nil || len(got) != 4 || got[1].ID != h1.ID || got[2].ID != h2.ID {
		t.Errorf("parts after the split: %d, %v", len(got), err)
	}

	// a freed: 100 bytes of 500 are garbage, under a quarter, over a tenth.
	if _, err := d.sql.Exec("DELETE FROM parts WHERE id = ?", a.ID[:]); err != nil {
		t.Fatal(err)
	}
	if g, err := d.GarbagePacks(0.25); err != nil || len(g) != 0 {
		t.Errorf("a fifth of garbage over a quarter: %+v, %v", g, err)
	}
	if g, err := d.GarbagePacks(0.1); err != nil || len(g) != 1 || g[0] != k {
		t.Errorf("a fifth of garbage under a tenth: %+v, %v", g, err)
	}
	// Compacted: the rest moves into a new pack, the old one is gone.
	rest, err := d.PackParts(k.ID)
	if err != nil {
		t.Fatal(err)
	}
	k2, moved := inPack(rest...)
	if err := d.AddPack(k2, moved, &k.ID); err != nil {
		t.Fatal(err)
	}
	if packs, err := d.Packs(); err != nil || len(packs) != 1 || packs[0] != k2 {
		t.Errorf("packs after compacting: %+v, %v", packs, err)
	}
	if got, err := d.PackParts(k2.ID); err != nil || len(got) != 3 || got[0].PackOffset != 0 {
		t.Errorf("parts after compacting: %+v, %v", got, err)
	}
	if err := d.DeletePack(k2.ID); err != nil {
		t.Fatal(err)
	}
	// A part claiming another pack is refused.
	bad := mkPart('x', 1)
	bad.Pack = [32]byte{9}
	if err := d.AddPack(Pack{ID: [32]byte{8}, Size: bad.Size}, []Part{bad}, nil); err == nil {
		t.Error("a part of another pack was added")
	}
}

func TestSmallParts(t *testing.T) {
	d := open(t)
	small1, small2, big, orphan := mkPart('1', 1), mkPart('2', 1), mkPart('3', 30), mkPart('4', 1)
	addParts(t, d, small1, small2, big, orphan)
	addVersion(t, d, 7, 1, 1, small1)
	addVersion(t, d, 3, 1, 1, small2, big)
	got, err := d.SmallParts(1000)
	if err != nil {
		t.Fatal(err)
	}
	var ids [][32]byte
	for _, p := range got {
		ids = append(ids, p.ID)
	}
	if want := [][32]byte{small2.ID, small1.ID}; !slices.Equal(ids, want) {
		t.Errorf("small parts in order of the files: %x, want %x", ids, want)
	}
	k, ps := inPack(small2)
	if err := d.AddPack(k, ps, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := d.SmallParts(1000); err != nil || len(got) != 1 {
		t.Errorf("small parts after one went into a pack: %d, %v", len(got), err)
	}
}

func TestReplacePart(t *testing.T) {
	d := open(t)
	old, z := mkPart('o', 2), mkPart('z', 1)
	old.GroupSeq = 5
	addParts(t, d, old, z)
	v1 := addVersion(t, d, 1, 1, 1, old)
	v2 := addVersion(t, d, 2, 1, 1, old, z)
	p := NewPart(PartKey{Sealed: []byte("new key")}, []Frame{{MAC: old.Frames[0].MAC, CipherHash: [16]byte{1}, BodyLen: 10}, {MAC: old.Frames[1].MAC, CipherHash: [16]byte{2}, BodyLen: 10}})
	p.ZBest = true
	if err := d.ReplacePart(&old, &p); err != nil {
		t.Fatal(err)
	}
	for _, v := range []int64{v1, v2} {
		ids, err := d.VersionParts(v)
		if err != nil || ids[0] != p.ID {
			t.Errorf("version %d lists %x, %v", v, ids, err)
		}
	}
	got, ok, err := d.Part(p.ID)
	if err != nil || !ok || got.GroupSeq != 5 || !got.ZBest {
		t.Errorf("new part: %+v, %v, %v", got, ok, err)
	}
	if _, ok, _ := d.Part(old.ID); ok {
		t.Error("the old part is still there")
	}
	other := NewPart(PartKey{}, []Frame{{MAC: [16]byte{7}}, {MAC: old.Frames[1].MAC}})
	if err := d.ReplacePart(&p, &other); err == nil {
		t.Error("replaced by a part of another plaintext")
	}
	if err := d.SetZBest(old.ID); err == nil {
		t.Error("marked a part that is gone")
	}
}

func TestExcluded(t *testing.T) {
	d := open(t)
	kept, gone, bare := addFile(t, d, 0, "kept", 5), addFile(t, d, 0, "gone", 5), addFile(t, d, 0, "bare", 5)
	k, g := mkPart('k', 1), mkPart('g', 1)
	addParts(t, d, k, g)
	addVersion(t, d, kept, 1, 1, k)
	addVersion(t, d, gone, 1, 1, g)
	if err := d.SetPriorities(map[int64]int{kept: 0, gone: 0, bare: 0}); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkExcluded("2026-11-01 10:00:00"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetPriorities(map[int64]int{kept: 5}); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkExcluded("2026-11-10 10:00:00"); err != nil {
		t.Fatal(err)
	}
	if ids, err := d.Excluded("2026-11-08 10:00:00"); err != nil || !slices.Equal(ids, []int64{gone}) {
		t.Errorf("excluded since before: %v, %v; want only the one with versions, still excluded", ids, err)
	}
	if ids, err := d.Excluded("2026-10-30 10:00:00"); err != nil || len(ids) != 0 {
		t.Errorf("excluded for less: %v, %v", ids, err)
	}
	// Back in the config and out again: the clock starts anew.
	if err := d.SetPriorities(map[int64]int{gone: 5}); err != nil {
		t.Fatal(err)
	}
	d.MarkExcluded("2026-11-12 10:00:00")
	d.SetPriorities(map[int64]int{gone: 0})
	d.MarkExcluded("2026-11-13 10:00:00")
	if ids, err := d.Excluded("2026-11-12 10:00:00"); err != nil || len(ids) != 0 {
		t.Errorf("excluded again lately: %v, %v", ids, err)
	}
}

func TestRecompressible(t *testing.T) {
	d := open(t)
	big, done, small := mkPart('b', 30), mkPart('d', 30), mkPart('s', 1)
	done.ZBest = true
	addParts(t, d, big, done, small)
	vBig := addVersion(t, d, 1, 2, 2, big)
	addVersion(t, d, 2, 2, 2, done)
	addVersion(t, d, 3, 1, 1, big) // not current
	vSmall := addVersion(t, d, 4, 2, 2, small)
	vs, err := d.Recompressible(2, 1000)
	if err != nil || len(vs) != 1 || vs[0].ID != vBig {
		t.Errorf("recompressible: %+v, %v", vs, err)
	}
	if v, ok, err := d.SoleVersion(small.ID, 2); err != nil || !ok || v.ID != vSmall {
		t.Errorf("sole version of the small part: %+v, %v, %v", v, ok, err)
	}
	if _, ok, err := d.SoleVersion(small.ID, 3); err != nil || ok {
		t.Errorf("sole version in another backup: %v, %v", ok, err)
	}
}

func addFile(t *testing.T, d *DB, parent int64, name string, priority int) int64 {
	t.Helper()
	id, err := d.AddFile(parent, []byte(name), priority)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
