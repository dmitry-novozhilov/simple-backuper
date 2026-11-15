// Package meta is the layout of a storage (spec, section 7): the names of
// its objects and the two small objects that are neither parts nor
// database dumps, meta and lock.
package meta

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/cdc"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
)

// Format is the version of the layout this build writes and reads.
// Format 1 kept every part directly under parts/; servers that store an
// object as a directory hit the limit of subdirectories per directory of
// the file system, ext4 without dir_nlink stops at 65000.
const Format = 2

// TimeFormat is how timestamps are written everywhere: local time, no
// zone.
const TimeFormat = "2006-01-02 15:04:05"

// Object names.
const (
	MetaName   = "meta"
	LockName   = "lock"
	DBPrefix   = "db/"
	PartPrefix = "parts/"
)

// DBName is the object holding the database after backup n.
func DBName(n int64) string { return DBPrefix + strconv.FormatInt(n, 10) }

// ParseDBName returns the backup number of a database object.
func ParseDBName(name string) (int64, bool) {
	s, ok := strings.CutPrefix(name, DBPrefix)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 1 || DBName(n) != name {
		return 0, false
	}
	return n, true
}

// DeltaName is the k-th delta (spec, section 6) on the dump db/<base>
// whose signature starts with sig: the start of the signature tells it
// from another dump of the name, which a delta must never be applied to.
func DeltaName(base int64, sig []byte, k int) string {
	return fmt.Sprintf("%s%d.%x.%d", DBPrefix, base, sig[:min(len(sig), deltaSig)], k)
}

const deltaSig = 8 // bytes of the base's signature in a delta's name

// ParseDeltaName returns what a delta's name says: the dump it goes on, the
// start of that dump's signature, and its place in the chain, from 1.
func ParseDeltaName(name string) (base int64, sig []byte, k int, ok bool) {
	s, ok := strings.CutPrefix(name, DBPrefix)
	if !ok {
		return 0, nil, 0, false
	}
	fields := strings.Split(s, ".")
	if len(fields) != 3 {
		return 0, nil, 0, false
	}
	base, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || base < 0 {
		return 0, nil, 0, false
	}
	if sig, err = hex.DecodeString(fields[1]); err != nil || len(sig) != deltaSig {
		return 0, nil, 0, false
	}
	k, err = strconv.Atoi(fields[2])
	if err != nil || k < 1 || DeltaName(base, sig, k) != name {
		return 0, nil, 0, false
	}
	return base, sig, k, true
}

// DeltaSigMatches tells whether a delta's start of a signature is that of
// the dump sig.
func DeltaSigMatches(start, sig []byte) bool {
	return len(start) == deltaSig && len(sig) >= deltaSig && string(start) == string(sig[:deltaSig])
}

// PartListPrefixes split the parts for listing, parts/0 to parts/f by the
// first hex digit of the id: each is listed apart, and the listings can
// go at once. Sixteen keep the cost low, since every listing takes at
// least one request, and still give eight listings at once work to share.
func PartListPrefixes() []string {
	prefixes := make([]string, 16)
	for i := range prefixes {
		prefixes[i] = fmt.Sprintf("%s%x", PartPrefix, i)
	}
	return prefixes
}

// PartName is the object holding the part with this id: parts/ab/ab12...,
// fanned out by the first byte of the id into 256 directories.
func PartName(id [32]byte) string {
	h := hex.EncodeToString(id[:])
	return PartPrefix + h[:2] + "/" + h
}

// PackName is the object holding a pack of small parts: parts/ab/ab12...pack,
// beside the parts, so that one listing finds both.
func PackName(id [32]byte) string { return PartName(id) + packSuffix }

const packSuffix = ".pack"

// ParsePackName returns the id of a pack object.
func ParsePackName(name string) (id [32]byte, ok bool) {
	s, ok := strings.CutSuffix(name, packSuffix)
	if !ok {
		return id, false
	}
	return ParsePartName(s)
}

// ParsePartName returns the id of a part object.
func ParsePartName(name string) (id [32]byte, ok bool) {
	s, ok := strings.CutPrefix(name, PartPrefix)
	if !ok || len(s) < 3 || s[2] != '/' {
		return id, false
	}
	b, err := hex.DecodeString(s[3:])
	if err != nil || len(b) != len(id) {
		return id, false
	}
	copy(id[:], b)
	return id, PartName(id) == name
}

// Meta describes a storage to whoever opens it. It lies openly as the
// object "meta" with the host's signature appended. The signing key is
// derived from the password, so a restorer verifies it without trusting
// the storage.
type Meta struct {
	Format   int             `json:"format"`
	KDF      crypt.KDFParams `json:"kdf"`
	CDC      cdc.Params      `json:"cdc"`
	SignPub  []byte          `json:"sign_pub"`  // Ed25519 public key of the host
	HKSealed []byte          `json:"hk_sealed"` // host key sealed to EncPub
	signed   []byte          // what Decode read, for Verify
}

// Encode returns the JSON with its signature appended.
func (m *Meta) Encode(signer *crypt.Signer) ([]byte, error) {
	if err := m.check(); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("meta: %w", err)
	}
	return append(data, signer.Sign(data)...), nil
}

// Decode parses a signed meta without verifying it: the parameters of the
// password are needed before the verifying key exists. Verify follows
// once the keys are derived.
func Decode(signed []byte) (*Meta, error) {
	if len(signed) < crypt.SigLen {
		return nil, fmt.Errorf("meta: object of %d bytes is shorter than a signature, %d", len(signed), crypt.SigLen)
	}
	m := &Meta{signed: signed}
	if err := json.Unmarshal(signed[:len(signed)-crypt.SigLen], m); err != nil {
		return nil, fmt.Errorf("meta: bad JSON: %w", err)
	}
	if err := m.check(); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Meta) check() error {
	switch {
	case m.Format != Format:
		return fmt.Errorf("meta: format %d, this build supports %d", m.Format, Format)
	case len(m.SignPub) != 32:
		return fmt.Errorf("meta: sign_pub of %d bytes, want 32", len(m.SignPub))
	case len(m.HKSealed) != 32+crypt.SealedOverhead:
		return fmt.Errorf("meta: hk_sealed of %d bytes, want %d", len(m.HKSealed), 32+crypt.SealedOverhead)
	}
	return nil
}

// Verify checks that the decoded object was signed by pub and names pub
// as its signing key.
func (m *Meta) Verify(pub [32]byte) error {
	if m.signed == nil {
		return fmt.Errorf("meta: nothing to verify, not decoded from an object")
	}
	if _, err := crypt.VerifySigned(pub, m.signed); err != nil {
		return fmt.Errorf("meta: %w", err)
	}
	if [32]byte(m.SignPub) != pub {
		return fmt.Errorf("meta: sign_pub %x is not the key %x derived from the password", m.SignPub, pub)
	}
	return nil
}

// Lock is the object "lock": who runs a backup on this storage and since
// when. A second host refuses to run while a lock younger than LockTTL
// exists; an older one is the leftover of a crash.
type Lock struct {
	Host        string `json:"host"`
	Dir         string `json:"dir,omitempty"` // the run's work directory, where its flock is
	Started     string `json:"started"`       // TimeFormat, local time of the host
	StartedUnix int64  `json:"started_unix"`  // the same instant, for arithmetic
}

// LockTTL is how long a lock is believed.
const LockTTL = 24 * time.Hour

// NewLock returns a lock taken now by host.
func NewLock(host string, now time.Time) Lock {
	return Lock{Host: host, Started: now.Format(TimeFormat), StartedUnix: now.Unix()}
}

// Encode returns the JSON of the lock.
func (l Lock) Encode() []byte {
	b, _ := json.Marshal(l)
	return b
}

// DecodeLock parses a lock object.
func DecodeLock(data []byte) (Lock, error) {
	var l Lock
	if err := json.Unmarshal(data, &l); err != nil {
		if len(data) > 200 {
			data = data[:200]
		}
		return l, fmt.Errorf("meta: lock %q: %w", data, err)
	}
	return l, nil
}

// Expired reports whether the lock is older than LockTTL at now.
func (l Lock) Expired(now time.Time) bool {
	return now.Sub(time.Unix(l.StartedUnix, 0)) > LockTTL
}
