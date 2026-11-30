package app

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/dmitry-novozhilov/simple-backuper/crypt"
	"github.com/dmitry-novozhilov/simple-backuper/db"
	"github.com/dmitry-novozhilov/simple-backuper/internal/i18n"
)

// Contexts of encrypted names (spec, section 3): a file name is bound to
// the id of its parent, a symlink target to the id of its file, an owner
// name to nothing.

// idCtx is the context of a name bound to a row id.
func idCtx(id int64) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(id))
}

// owners resolves uids and gids to encrypted names once each.
type owners struct {
	hk     *crypt.HostKey
	users  map[uint32][]byte
	groups map[uint32][]byte
}

func newOwners(hk *crypt.HostKey) *owners {
	return &owners{hk: hk, users: map[uint32][]byte{}, groups: map[uint32][]byte{}}
}

// user returns the encrypted name of a uid, nil if the system has none.
func (o *owners) user(uid uint32) []byte {
	enc, ok := o.users[uid]
	if !ok {
		if u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10)); err == nil {
			enc = o.hk.EncryptName(nil, []byte(u.Username))
		}
		o.users[uid] = enc
	}
	return enc
}

// group returns the encrypted name of a gid, nil if the system has none.
func (o *owners) group(gid uint32) []byte {
	enc, ok := o.groups[gid]
	if !ok {
		if g, err := user.LookupGroupId(strconv.FormatUint(uint64(gid), 10)); err == nil {
			enc = o.hk.EncryptName(nil, []byte(g.Name))
		}
		o.groups[gid] = enc
	}
	return enc
}

// findBackup resolves a --backup option: a number, then a name; if empty,
// the newest finished backup, which an unfinished one only replaces when
// there is no other.
func findBackup(d *db.DB, what string) (db.Backup, error) {
	backups, err := d.Backups()
	if err != nil {
		return db.Backup{}, err
	}
	if len(backups) == 0 {
		return db.Backup{}, errors.New(i18n.T("there are no backups yet"))
	}
	if what == "" {
		for i := len(backups) - 1; i >= 0; i-- {
			if backups[i].Finished != "" {
				return backups[i], nil
			}
		}
		return backups[len(backups)-1], nil
	}
	n, _ := strconv.ParseInt(what, 10, 64)
	for _, b := range backups {
		if b.N == n || b.Name == what {
			return b, nil
		}
	}
	var names []string
	for _, b := range backups {
		names = append(names, fmt.Sprintf("%d %q", b.N, b.Name))
	}
	return db.Backup{}, fmt.Errorf(i18n.T("no backup %q; there are: %s"), what, strings.Join(names, ", "))
}

// lookup finds the row of an absolute path: 0 for "/".
func (s *session) lookup(d *db.DB, path string) (int64, error) {
	id := int64(0)
	for _, name := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if name == "" {
			continue
		}
		f, ok, err := d.File(id, s.hk.EncryptName(idCtx(id), []byte(name)))
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, fmt.Errorf(i18n.T("path %s was never backed up"), path)
		}
		id = f.ID
	}
	return id, nil
}

// pathOf rebuilds the path of a row. Without the host key it is the row
// id in angle brackets.
func (s *session) pathOf(d *db.DB, id int64) (string, error) {
	if s.hk == nil {
		return fmt.Sprintf("<file %d>", id), nil
	}
	var names []string
	for id != 0 {
		f, ok, err := d.FileByID(id)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("file %d is not in the database", id)
		}
		name, err := s.hk.DecryptName(idCtx(f.ParentID), f.Name)
		if err != nil {
			return "", fmt.Errorf("name of file %d: %w", id, err)
		}
		names = append([]string{string(name)}, names...)
		id = f.ParentID
	}
	return "/" + strings.Join(names, "/"), nil
}

// ownerName decrypts an owner name, falling back to the number.
func (s *session) ownerName(enc []byte, id uint32) string {
	if enc != nil && s.hk != nil {
		if name, err := s.hk.DecryptName(nil, enc); err == nil {
			return string(name)
		}
	}
	return strconv.FormatUint(uint64(id), 10)
}

// modeString renders st_mode as ls does: "drwxr-xr-x".
func modeString(stMode uint32) string {
	var b strings.Builder
	switch stMode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		b.WriteByte('d')
	case syscall.S_IFLNK:
		b.WriteByte('l')
	case syscall.S_IFREG:
		b.WriteByte('-')
	default:
		b.WriteByte('?')
	}
	for i, c := range "rwxrwxrwx" {
		if stMode&(1<<(8-uint(i))) != 0 {
			b.WriteRune(c)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// showTable routes a report section to the frontend or its CLI rendering.
// A leading newline in heading separates sections on the terminal only.
func (e *Env) showTable(heading string, rows [][]string, empty string, right ...int) {
	if len(rows) > 0 {
		for i, header := range rows[0] {
			rows[0][i] = i18n.T(header)
		}
	}
	if e.ReportTable != nil {
		e.ReportTable(strings.TrimPrefix(heading, "\n"), rows)
		return
	}
	e.printf("%s:\n", heading)
	if len(rows) == 1 && empty != "" {
		e.printf("%s\n", empty)
		return
	}
	table(e.out(), rows, right...)
}

// table prints rows in aligned columns; right says which columns align
// to the right.
func table(w io.Writer, rows [][]string, right ...int) {
	var width []int
	for _, row := range rows {
		for i, cell := range row {
			if i >= len(width) {
				width = append(width, 0)
			}
			width[i] = max(width[i], utf8.RuneCountInString(cell))
		}
	}
	for _, row := range rows {
		for i, cell := range row {
			if i > 0 {
				fmt.Fprint(w, "  ")
			}
			if slices.Contains(right, i) {
				fmt.Fprintf(w, "%*s", width[i], cell)
			} else if i < len(row)-1 {
				fmt.Fprintf(w, "%-*s", width[i], cell)
			} else {
				fmt.Fprint(w, cell)
			}
		}
		fmt.Fprintln(w)
	}
}

// backupRange is the backups holding a version: "3", or "3-7".
func backupRange(v db.Version) string {
	if v.LastN == v.FirstN {
		return fmt.Sprint(v.FirstN)
	}
	return fmt.Sprintf("%d-%d", v.FirstN, v.LastN)
}
