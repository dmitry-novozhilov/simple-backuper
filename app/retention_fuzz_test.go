package app

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/meta"
	"github.com/dmitry-novozhilov/simple-backuper/part"
)

// FuzzBackupRetention gives the deletion policy a tree whose part sizes
// and sharing are known in advance: one raw frame per distinct payload.
// The expected survivors come from the input and spec §8, not from the
// backup's version queue, database or deletion log.
func FuzzBackupRetention(f *testing.F) {
	const (
		// Two bits per historical path, in order b through f.
		reprioritized = uint16(0b10_01_00_10_00)
		equal         = uint16(0b10_10_10_10_10)
	)
	f.Add(int64(1), reprioritized, uint8(0))   // exactly fits; no deletions
	f.Add(int64(2), reprioritized, uint8(1))   // delete an alias (frees nothing), then the excluded file
	f.Add(int64(3), equal, uint8(1))           // age and size break the priority tie
	f.Add(int64(4), equal, uint8(255))         // reclaim all available bytes without dropping current files
	f.Add(int64(5), reprioritized, uint8(120)) // evict some, but not all, historical content
	f.Fuzz(func(t *testing.T, seed int64, policy uint16, pressure uint8) {
		packing(t, 0, 64<<10)
		oldRaw := rawFrames
		rawFrames = true
		t.Cleanup(func() { rawFrames = oldRaw })
		bs := newBackupSite(t)
		h := &fuzzHistory{bsite: bs, password: testPassword}

		const (
			live     = "a-live.bin"
			alias    = "b-live-copy.bin"
			old      = "c-old.bin"
			stale    = "d-stale.bin"
			changing = "e-changing.bin"
			copyOld  = "f-old-copy.bin"
			fresh    = "z-new.bin" // visited after live has become current
		)
		const (
			pLive = iota
			pOld
			pStale
			pChanging1
			pChanging2
			pFresh
		)
		// These ranges stay below testCDC.Min and give distinct weights
		// to the evictable versions when priorities tie.
		bases := [...]int{1536, 2048, 768, 3072, 512, 2752}
		var payloads [len(bases)][]byte
		var stored [len(bases)]int64
		for i, base := range bases {
			size := base + int(uint64(seed)>>(8*i)&127)
			payloads[i] = fuzzBytes(seed, int64(i), size)
			stored[i] = int64(size + part.HeaderLen + part.TagLen)
		}
		save := func() {
			// Keep a single, current root version; this test models file
			// eviction, not old directory entries that hold no data.
			stamp := time.Unix(1_700_000_000, 0)
			mustFS(t, os.Chtimes(bs.data, stamp, stamp))
			bs.mustBackup(BackupOptions{Name: fuzzBackupName(h.next())})
			h.remember()
		}
		h.write(live, payloads[pLive])
		h.write(alias, payloads[pLive])
		h.write(old, payloads[pOld])
		h.write(stale, payloads[pStale])
		h.write(changing, payloads[pChanging1])
		h.write(copyOld, payloads[pOld])
		save()
		mustFS(t, os.Remove(filepath.Join(bs.data, alias)))
		mustFS(t, os.Remove(filepath.Join(bs.data, old)))
		h.write(changing, payloads[pChanging2])
		save()
		checkFuzzPartSizes(bs, slices.Clone(stored[:pFresh]))

		type version struct {
			path        string
			first, last int
			payload     int
		}
		// live is not a candidate: it is extended to backup 3 before
		// z-new.bin needs room. Its bytes remain referenced even if its
		// less valuable alias is removed.
		candidates := []version{
			{alias, 1, 1, pLive},
			{old, 1, 1, pOld},
			{stale, 1, 2, pStale},
			{changing, 1, 1, pChanging1},
			{changing, 2, 2, pChanging2},
			{copyOld, 1, 2, pOld},
		}

		// All paths initially inherited priority 5; the new values must
		// apply to historical entries even if they are no longer on disk.
		priorities := map[string]int{live: 1}
		rules := []string{fmt.Sprintf("%q: 1", filepath.Join(bs.data, live))}
		for i, path := range []string{alias, old, stale, changing, copyOld} {
			p := int(policy >> (2 * i) & 3)
			priorities[path] = p
			rules = append(rules, fmt.Sprintf("%q: %d", filepath.Join(bs.data, path), p))
		}
		bs.addRule(strings.Join(rules, ", "))
		for _, path := range []string{stale, changing, copyOld} {
			if priorities[path] != 0 {
				mustFS(t, os.Remove(filepath.Join(bs.data, path)))
			} // priority-zero paths stay on disk but must not be backed up
		}
		h.write(fresh, payloads[pFresh])

		var used, reclaimable int64
		for _, o := range bs.objects(meta.DBPrefix) {
			used += o.Size // the actual fixed cost of the signed dumps
		}
		for _, size := range stored[pOld:pFresh] {
			reclaimable += size
		}
		used += stored[pLive] + reclaimable
		need := (int64(pressure)*reclaimable + 254) / 255
		if pressure == 1 {
			need = 1 // the smallest possible shortage
		}
		limit := used + stored[pFresh] - need
		t.Logf("policy=%010b used=%d add=%d limit=%d need=%d", policy&1023, used, stored[pFresh], limit, need)
		bs.setLimit(limit)

		var refs [len(bases)]int
		refs[pLive], refs[pFresh] = 1, 1
		for _, v := range candidates {
			refs[v.payload]++
		}
		const lastFinished = 2
		weight := func(v version) int64 { return int64(lastFinished-v.last+1) * stored[v.payload] }
		slices.SortFunc(candidates, func(a, b version) int {
			return cmp.Or(cmp.Compare(priorities[a.path], priorities[b.path]), cmp.Compare(weight(b), weight(a)))
		})
		for _, v := range candidates {
			if need <= 0 {
				break
			}
			refs[v.payload]--
			if refs[v.payload] == 0 {
				need -= stored[v.payload]
			}
			t.Logf("want eviction of %s in backups %d-%d", v.path, v.first, v.last)
			for n := v.first; n <= v.last; n++ {
				delete(h.snapshots[n-1], v.path)
			}
		}
		if need > 0 {
			t.Fatalf("fixture cannot reclaim the requested space: %d bytes short", need)
		}
		save()
		for path, p := range priorities {
			if p == 0 {
				delete(h.snapshots[2], path)
			}
		}
		var survivors []int64
		for i, ref := range refs {
			if ref > 0 {
				survivors = append(survivors, stored[i])
			}
		}
		checkFuzzPartSizes(bs, survivors)
		h.checkLatest()
		h.restoreOffline()
	})
}

func checkFuzzPartSizes(bs *bsite, want []int64) {
	bs.t.Helper()
	var sizes []int64
	for _, o := range bs.objects(meta.PartPrefix) {
		if _, packed := meta.ParsePackName(o.Name); packed {
			bs.t.Fatalf("unexpected packed part in single-frame fixture: %s", o.Name)
		}
		sizes = append(sizes, o.Size)
	}
	slices.Sort(sizes)
	slices.Sort(want)
	if !slices.Equal(sizes, want) {
		bs.t.Fatalf("parts on disk have sizes %v, want %v", sizes, want)
	}
}
