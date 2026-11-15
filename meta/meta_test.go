package meta

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dmitry-novozhilov/simple-backuper/cdc"
	"github.com/dmitry-novozhilov/simple-backuper/crypt"
)

func TestNames(t *testing.T) {
	id := [32]byte{1, 2, 0xab}
	if got := PartName(id); got != "parts/01/0102ab"+strings.Repeat("00", 29) {
		t.Errorf("PartName: %s", got)
	}
	if got, ok := ParsePartName(PartName(id)); !ok || got != id {
		t.Errorf("ParsePartName roundtrip: %x, %v", got, ok)
	}
	full := strings.Repeat("00", 32)
	for _, bad := range []string{"parts/", "parts/zz", "parts/0102", "parts/00/", "parts/00/0102",
		"part/00/" + full, "parts/" + full, "parts/01/" + full, "parts/000/" + full, "parts/AB/" + strings.Repeat("AB", 32), full} {
		if _, ok := ParsePartName(bad); ok {
			t.Errorf("ParsePartName accepted %q", bad)
		}
	}
	if got := PackName(id); got != PartName(id)+".pack" {
		t.Errorf("PackName: %s", got)
	}
	if got, ok := ParsePackName(PackName(id)); !ok || got != id {
		t.Errorf("ParsePackName roundtrip: %x, %v", got, ok)
	}
	if _, ok := ParsePartName(PackName(id)); ok {
		t.Error("ParsePartName accepted a pack")
	}
	for _, bad := range []string{PartName(id), PartName(id) + ".pak", "parts/01/" + full + ".pack"} {
		if _, ok := ParsePackName(bad); ok {
			t.Errorf("ParsePackName accepted %q", bad)
		}
	}
	sig := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	if got := DeltaName(42, sig, 3); got != "db/42.0102030405060708.3" {
		t.Errorf("DeltaName: %s", got)
	}
	if base, start, k, ok := ParseDeltaName(DeltaName(42, sig, 3)); !ok || base != 42 || k != 3 || !DeltaSigMatches(start, sig) {
		t.Errorf("ParseDeltaName roundtrip: %d %x %d %v", base, start, k, ok)
	}
	if _, _, _, ok := ParseDeltaName(DeltaName(0, make([]byte, 64), 1)); !ok {
		t.Error("a delta on no dump does not parse")
	}
	for _, bad := range []string{"db/42", "db/42.0102030405060708", "db/42.0102030405060708.0", "db/42.01020304.3", "db/x.0102030405060708.3", "db/42.0102030405060708.03", "parts/42.0102030405060708.3"} {
		if _, _, _, ok := ParseDeltaName(bad); ok {
			t.Errorf("ParseDeltaName accepted %q", bad)
		}
	}
	if _, ok := ParseDBName(DeltaName(42, sig, 3)); ok {
		t.Error("ParseDBName accepted a delta")
	}
	if DeltaSigMatches(sig[:8], []byte{9, 2, 3, 4, 5, 6, 7, 8, 9}) {
		t.Error("another signature matches")
	}
	if got := DBName(42); got != "db/42" {
		t.Errorf("DBName: %s", got)
	}
	if n, ok := ParseDBName("db/42"); !ok || n != 42 {
		t.Errorf("ParseDBName: %d, %v", n, ok)
	}
	for _, bad := range []string{"db/", "db/0", "db/-1", "db/042", "db/+1", "db/1/2", "dbx/1", "1"} {
		if _, ok := ParseDBName(bad); ok {
			t.Errorf("ParseDBName accepted %q", bad)
		}
	}
}

func newMeta(t *testing.T) (*Meta, *crypt.Secrets) {
	t.Helper()
	s, err := crypt.Derive([]byte("pw"), crypt.KDFParams{Salt: make([]byte, 16), Memory: 64, Time: 1, Threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	hk := crypt.NewHostKey().Bytes()
	pub := crypt.NewSigner(s.SignSeed).Public()
	m := &Meta{
		Format:   Format,
		KDF:      crypt.KDFParams{Salt: bytes.Repeat([]byte{9}, 16), Memory: 1 << 20, Time: 3, Threads: 4},
		CDC:      cdc.Default,
		SignPub:  pub[:],
		HKSealed: crypt.Seal(s.EncPub, hk[:]),
	}
	return m, s
}

func TestMeta(t *testing.T) {
	m, s := newMeta(t)
	signer := crypt.NewSigner(s.SignSeed)
	signed, err := m.Encode(signer)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(signed, []byte(`"format": 2`)) || !bytes.Contains(signed, []byte(`"min": 1048576`)) {
		t.Errorf("encoded meta is not readable JSON: %q", signed[:min(len(signed), 200)])
	}
	got, err := Decode(signed)
	if err != nil {
		t.Fatal(err)
	}
	if got.Format != m.Format || !bytes.Equal(got.KDF.Salt, m.KDF.Salt) || got.CDC != m.CDC ||
		!bytes.Equal(got.SignPub, m.SignPub) || !bytes.Equal(got.HKSealed, m.HKSealed) {
		t.Errorf("decoded %+v, want %+v", got, m)
	}
	if got.KDF.Memory != 1<<20 || got.KDF.Threads != 4 {
		t.Errorf("kdf params %+v", got.KDF)
	}
	if err := got.Verify(signer.Public()); err != nil {
		t.Errorf("Verify: %v", err)
	}
	if err := m.Verify(signer.Public()); err == nil || !strings.Contains(err.Error(), "not decoded") {
		t.Errorf("Verify of an undecoded meta: %v", err)
	}
	other := crypt.NewSigner(crypt.RandomKey()).Public()
	if err := got.Verify(other); err == nil || !strings.Contains(err.Error(), "does not verify") {
		t.Errorf("Verify with another key: %v", err)
	}
	// The host key sealed inside opens with the secrets.
	if hk, err := s.Open(got.HKSealed); err != nil || len(hk) != 32 {
		t.Errorf("unseal hk: %x, %v", hk, err)
	}
	// Tampering with a parameter breaks the signature.
	bad := bytes.Replace(signed, []byte(`"time": 3`), []byte(`"time": 1`), 1)
	if bad2, err := Decode(bad); err != nil || bad2.KDF.Time != 1 {
		t.Fatalf("decode of a tampered meta: %v", err)
	} else if err := bad2.Verify(signer.Public()); err == nil {
		t.Error("tampered meta verified")
	}
	// A meta signed by the right key but naming another one.
	m2 := *m
	m2.SignPub = slices.Clone(other[:])
	signed2, _ := m2.Encode(signer)
	if got2, err := Decode(signed2); err != nil {
		t.Fatal(err)
	} else if err := got2.Verify(signer.Public()); err == nil || !strings.Contains(err.Error(), "is not the key") {
		t.Errorf("meta naming another key: %v", err)
	}
}

func TestMetaErrors(t *testing.T) {
	m, s := newMeta(t)
	signer := crypt.NewSigner(s.SignSeed)
	if _, err := Decode([]byte("short")); err == nil || !strings.Contains(err.Error(), "5 bytes") {
		t.Errorf("short object: %v", err)
	}
	garbage := append([]byte("not json at all"), make([]byte, crypt.SigLen)...)
	if _, err := Decode(garbage); err == nil || !strings.Contains(err.Error(), "bad JSON") {
		t.Errorf("garbage: %v", err)
	}
	for _, c := range []struct {
		change func(*Meta)
		want   string
	}{
		{func(m *Meta) { m.Format = 1 }, "format 1"},
		{func(m *Meta) { m.SignPub = m.SignPub[:31] }, "sign_pub of 31 bytes"},
		{func(m *Meta) { m.HKSealed = append(m.HKSealed, 0) }, "hk_sealed of 81 bytes"},
	} {
		bad := *m
		bad.SignPub = slices.Clone(m.SignPub)
		bad.HKSealed = slices.Clone(m.HKSealed)
		c.change(&bad)
		if _, err := bad.Encode(signer); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("encode: %v, want %q", err, c.want)
		}
	}
	// The same checks apply on decode: forge the JSON by hand.
	signed, _ := m.Encode(signer)
	forged := bytes.Replace(signed, []byte(`"format": 2`), []byte(`"format": 7`), 1)
	if _, err := Decode(forged); err == nil || !strings.Contains(err.Error(), "format 7") {
		t.Errorf("decode of format 7: %v", err)
	}
}

func TestLock(t *testing.T) {
	now := time.Date(2025, 11, 10, 12, 0, 0, 0, time.Local)
	l := NewLock("host.example", now)
	if l.Started != "2025-11-10 12:00:00" {
		t.Errorf("Started %q", l.Started)
	}
	got, err := DecodeLock(l.Encode())
	if err != nil || got != l {
		t.Errorf("roundtrip: %+v, %v", got, err)
	}
	if l.Expired(now.Add(23 * time.Hour)) {
		t.Error("expired after 23 hours")
	}
	if !l.Expired(now.Add(25 * time.Hour)) {
		t.Error("not expired after 25 hours")
	}
	if _, err := DecodeLock([]byte("{broken")); err == nil || !strings.Contains(err.Error(), `"{broken"`) {
		t.Errorf("broken lock: %v", err)
	}
}
