package db

import (
	"cmp"
	"database/sql"
	"fmt"
	"slices"
)

// Value order (spec, section 8). It is computed here rather than in SQL:
// on 408 thousand versions the joins, the sum and the sort took SQLite on
// Go 3.7 s, four plain reads and a sort in memory a fraction of it.

// valued is a version with the keys of its value: the priority of its
// file and its weight, rank × stored size.
type valued struct {
	id       int64
	priority int
	weight   int64
}

// order returns the versions from the most valuable to the least: higher
// priority first, then lower weight, rank × stored size where rank = n -
// last_n + 1, then lower id. A version of a file the database lacks is
// left out, a part it lacks weighs nothing. Rows are found by number in
// slices, which the dense row ids allow, rather than in maps.
func (d *DB) order(n int64) (*ordering, error) {
	o := &ordering{}
	var maxFile, maxVersion int64
	err := d.sql.QueryRow("SELECT (SELECT COALESCE(MAX(id), 0) FROM files), (SELECT COALESCE(MAX(n), 0) FROM parts), (SELECT COALESCE(MAX(id), 0) FROM versions)").Scan(&maxFile, &o.maxPart, &maxVersion)
	if err != nil {
		return nil, fmt.Errorf("db: value order: %w", err)
	}
	priority := make([]int32, maxFile+1) // priority + 1, 0 for no such file
	err = scanRows(d.sql, "SELECT id, priority FROM files", func(r *sql.Rows) error {
		var id int64
		var p int32
		err := r.Scan(&id, &p)
		priority[id] = p + 1
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("db: value order: files: %w", err)
	}
	o.size = make([]int64, o.maxPart+1)
	o.groupSeq = make([]int64, o.maxPart+1)
	err = scanRows(d.sql, "SELECT n, size, group_seq FROM parts", func(r *sql.Rows) error {
		var pn int64
		var sz, gs int64
		err := r.Scan(&pn, &sz, &gs)
		o.size[pn], o.groupSeq[pn] = sz, gs
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("db: value order: parts: %w", err)
	}
	stored := make([]int64, maxVersion+1)
	err = scanRows(d.sql, "SELECT version_id, part FROM version_parts", func(r *sql.Rows) error {
		var vid, pn int64
		if err := r.Scan(&vid, &pn); err != nil {
			return err
		}
		if pn <= o.maxPart {
			stored[vid] += o.size[pn]
		}
		o.vpVersion = append(o.vpVersion, vid)
		o.vpPart = append(o.vpPart, pn)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("db: value order: version_parts: %w", err)
	}
	var vs []valued
	err = scanRows(d.sql, "SELECT id, file_id, last_n FROM versions", func(r *sql.Rows) error {
		var id, file, last int64
		if err := r.Scan(&id, &file, &last); err != nil {
			return err
		}
		if file >= 0 && file <= maxFile && priority[file] > 0 {
			vs = append(vs, valued{id, int(priority[file] - 1), (n - last + 1) * stored[id]})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("db: value order: versions: %w", err)
	}
	slices.SortFunc(vs, func(a, b valued) int {
		return cmp.Or(cmp.Compare(b.priority, a.priority), cmp.Compare(a.weight, b.weight), cmp.Compare(a.id, b.id))
	})
	o.ids = make([]int64, len(vs))
	o.rank = make([]int64, maxVersion+1)
	for i, v := range vs {
		o.ids[i] = v.id
		o.rank[v.id] = int64(i + 1)
	}
	return o, nil
}

// ordering is the value order and what it was computed from.
type ordering struct {
	ids               []int64 // versions, most valuable first
	rank              []int64 // by version id: its place in ids from 1, 0 if left out
	maxPart           int64
	size, groupSeq    []int64 // by parts.n
	vpVersion, vpPart []int64 // the rows of version_parts
}

// scanRows calls fn for every row of a query.
func scanRows(q querier, query string, fn func(*sql.Rows) error) error {
	rows, err := q.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// VersionsByValue returns the ids of all versions from the most valuable to
// the least: higher priority first, then lower rank × stored size, then
// lower id. Ranks are relative to backup n, which must not be older than
// any version. Deletion for space takes versions from the end of this list.
func (d *DB) VersionsByValue(n int64) ([]int64, error) {
	if err := d.checkRankBase(n); err != nil {
		return nil, err
	}
	o, err := d.order(n)
	if err != nil {
		return nil, err
	}
	return o.ids, nil
}

// RecountGroupSeq stores in every part the position, counted from 1, that
// the most valuable version referencing it has in the value order: the
// version whose deletion frees the part. A replica takes parts by ascending
// group_seq. Parts no version references get 0. Only the parts whose
// group_seq changes are written; the journal does not hold them, as the
// recount comes before a full dump alone.
func (d *DB) RecountGroupSeq(n int64) error {
	if err := d.checkRankBase(n); err != nil {
		return err
	}
	o, err := d.order(n)
	if err != nil {
		return err
	}
	seq := make([]int64, o.maxPart+1)
	for i, vid := range o.vpVersion {
		pn := o.vpPart[i]
		if r := o.rank[vid]; r > 0 && pn <= o.maxPart && (seq[pn] == 0 || r < seq[pn]) {
			seq[pn] = r
		}
	}
	return d.inTx(func(tx *sql.Tx) error {
		st, err := tx.Prepare("UPDATE parts SET group_seq = ? WHERE n = ?")
		if err != nil {
			return fmt.Errorf("db: recount group_seq: %w", err)
		}
		defer st.Close()
		for pn := range seq {
			if s := seq[pn]; s != o.groupSeq[pn] {
				if _, err := st.Exec(s, pn); err != nil {
					return fmt.Errorf("db: recount group_seq of part %d: %w", pn, err)
				}
			}
		}
		return nil
	})
}
