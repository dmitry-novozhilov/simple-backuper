package db

import (
	"math/rand/v2"
	"slices"
	"testing"
)

// valuedSQL is the value order as SQL computed it before order: the
// reference the Go one is checked against.
const valuedSQL = `
SELECT v.id AS id, f.priority AS priority, (?1 - v.last_n + 1) * COALESCE(s.size, 0) AS weight
FROM versions v
JOIN files f ON f.id = v.file_id
LEFT JOIN (
	SELECT vp.version_id, SUM(p.size) AS size
	FROM version_parts vp JOIN parts p ON p.n = vp.part
	GROUP BY vp.version_id
) s ON s.version_id = v.id`

const valueOrderSQL = "priority DESC, weight ASC, id ASC"

// TestValueOrderAgainstSQL: on random databases, with ties of priority
// and weight, shared and repeated parts, versions without parts and a
// version of a file that is gone, the order and group_seq are those SQL
// computed.
func TestValueOrderAgainstSQL(t *testing.T) {
	for seed := range uint64(20) {
		r := rand.New(rand.NewPCG(seed, 7))
		d := open(t)
		var parts []Part
		for i := range 30 + r.IntN(30) {
			p := mkPart(byte(i), 1+r.IntN(3))
			parts = append(parts, p)
		}
		addParts(t, d, parts...)
		n := int64(1 + r.IntN(5))
		for f := range 20 + r.IntN(20) {
			fid := addFile(t, d, 0, string(rune('a'+f%26))+string(rune('a'+f/26)), []int{0, 5, 5, 50}[r.IntN(4)])
			for range 1 + r.IntN(3) {
				last := int64(1 + r.IntN(int(n)))
				var ps []Part
				for range r.IntN(4) {
					ps = append(ps, parts[r.IntN(len(parts))])
				}
				addVersion(t, d, fid, 1, last, ps...)
			}
		}
		// A version of a file that is gone weighs nothing in either.
		if _, err := d.sql.Exec("INSERT INTO versions(file_id, first_n, last_n, mode, uid, gid, size, mtime) VALUES (9999, 1, 1, 0, 0, 0, 0, 0)"); err != nil {
			t.Fatal(err)
		}
		want, err := queryInt64s(d.sql, "SELECT id FROM ("+valuedSQL+") ORDER BY "+valueOrderSQL, n)
		if err != nil {
			t.Fatal(err)
		}
		got, err := d.VersionsByValue(n)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("seed %d: order %v, SQL %v", seed, got, want)
		}
		d.ClearChanges()
		if err := d.RecountGroupSeq(n); err != nil {
			t.Fatal(err)
		}
		// group_seq alone is not journalled; any other column of a part is.
		if c, _ := d.Changed(); c != 0 {
			t.Errorf("seed %d: the recount journalled %d rows", seed, c)
		}
		if err := d.SetZBest(parts[0].ID); err != nil {
			t.Fatal(err)
		}
		if c, _ := d.Changed(); c != 1 {
			t.Errorf("seed %d: zbest of a part journalled %d rows", seed, c)
		}
		wantSeq, err := queryInt64s(d.sql, `
WITH vseq AS (SELECT id AS version_id, ROW_NUMBER() OVER (ORDER BY `+valueOrderSQL+`) AS seq FROM (`+valuedSQL+`))
SELECT COALESCE(MIN(s.seq), 0) FROM parts p LEFT JOIN version_parts vp ON vp.part = p.n
LEFT JOIN vseq s ON s.version_id = vp.version_id GROUP BY p.n ORDER BY p.n`, n)
		if err != nil {
			t.Fatal(err)
		}
		gotSeq, err := queryInt64s(d.sql, "SELECT group_seq FROM parts ORDER BY n")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(gotSeq, wantSeq) {
			t.Fatalf("seed %d: group_seq %v, SQL %v", seed, gotSeq, wantSeq)
		}
		// Recounting with nothing changed writes nothing.
		d.ClearChanges()
		if err := d.RecountGroupSeq(n); err != nil {
			t.Fatal(err)
		}
		if c, _ := d.Changed(); c != 0 {
			t.Errorf("seed %d: a second recount wrote %d rows", seed, c)
		}
	}
}
