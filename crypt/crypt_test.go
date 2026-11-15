package crypt

import (
	"bytes"
	"crypto/sha512"
	"slices"
	"strings"
	"testing"
)

// testKDF is Argon2id at its cheapest: the tests are about the keys, not
// the cost.
var testKDF = KDFParams{Salt: bytes.Repeat([]byte{7}, SaltLen), Memory: 64, Time: 1, Threads: 1}

func derive(t *testing.T, password string) *Secrets {
	t.Helper()
	s, err := Derive([]byte(password), testKDF)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestKDFParams(t *testing.T) {
	p := NewKDFParams()
	if len(p.Salt) != SaltLen || p.Memory != 1<<20 || p.Time != 3 || p.Threads != 4 {
		t.Errorf("defaults: %+v", p)
	}
	if bytes.Equal(p.Salt, NewKDFParams().Salt) {
		t.Error("two salts are equal")
	}
	for _, c := range []struct {
		p    KDFParams
		want string
	}{
		{KDFParams{Salt: make([]byte, 15), Memory: 64, Time: 1, Threads: 1}, "salt of 15 bytes"},
		{KDFParams{Salt: make([]byte, 16), Memory: 64, Time: 1, Threads: 0}, "threads 0"},
		{KDFParams{Salt: make([]byte, 16), Memory: 64, Time: 0, Threads: 1}, "time 0"},
		{KDFParams{Salt: make([]byte, 16), Memory: 7, Time: 1, Threads: 1}, "memory 7 KiB"},
	} {
		if _, err := Derive([]byte("pw"), c.p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.p, err, c.want)
		}
	}
}

func TestDerive(t *testing.T) {
	a, b := derive(t, "correct horse"), derive(t, "correct horse")
	if a.EncPub != b.EncPub || a.SignSeed != b.SignSeed || a.decPriv != b.decPriv {
		t.Error("the same password derives different keys")
	}
	c := derive(t, "correct horsf")
	if a.EncPub == c.EncPub || a.SignSeed == c.SignSeed {
		t.Error("another password derives the same keys")
	}
	other := testKDF
	other.Salt = bytes.Repeat([]byte{8}, SaltLen)
	d, err := Derive([]byte("correct horse"), other)
	if err != nil || a.EncPub == d.EncPub {
		t.Errorf("another salt derives the same keys, %v", err)
	}
	if a.SignSeed == [32]byte(a.decPriv) || a.EncPub == a.SignSeed {
		t.Error("derived keys coincide")
	}
}

func TestSeal(t *testing.T) {
	s := derive(t, "pw")
	key := RandomKey()
	if key == RandomKey() {
		t.Error("two random keys are equal")
	}
	sealed := Seal(s.EncPub, key[:])
	if len(sealed) != 32+SealedOverhead {
		t.Errorf("sealed key has %d bytes, want 80", len(sealed))
	}
	if bytes.Equal(sealed, Seal(s.EncPub, key[:])) {
		t.Error("sealing twice gives the same box")
	}
	got, err := s.Open(sealed)
	if err != nil || !bytes.Equal(got, key[:]) {
		t.Errorf("Open: %x, %v", got, err)
	}
	if _, err := derive(t, "pw2").Open(sealed); err == nil || !strings.Contains(err.Error(), "80 bytes") {
		t.Errorf("open with another password: %v", err)
	}
	bad := slices.Clone(sealed)
	bad[40] ^= 1
	if _, err := s.Open(bad); err == nil {
		t.Error("tampered box opened")
	}
	if _, err := s.Open(sealed[:47]); err == nil || !strings.Contains(err.Error(), "47 bytes") {
		t.Errorf("short box: %v", err)
	}
}

func TestSign(t *testing.T) {
	s := derive(t, "pw")
	signer := NewSigner(s.SignSeed)
	pub := signer.Public()
	if pub == NewSigner(derive(t, "pw2").SignSeed).Public() {
		t.Error("two passwords give the same signing key")
	}
	data := []byte("meta or a database dump")
	sig := signer.Sign(data)
	if len(sig) != SigLen {
		t.Fatalf("signature of %d bytes", len(sig))
	}
	if !bytes.Equal(sig, signer.SignDigest(sha512.Sum512(data))) {
		t.Error("signing by digest differs from signing the data")
	}
	signed := slices.Concat(data, sig)
	got, err := VerifySigned(pub, signed)
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("VerifySigned: %q, %v", got, err)
	}
	if err := VerifyDigest(pub, sha512.Sum512(data), sig); err != nil {
		t.Errorf("VerifyDigest: %v", err)
	}
	if err := VerifyDigest(pub, sha512.Sum512([]byte("other")), sig); err == nil {
		t.Error("signature verified against another digest")
	}
	bad := slices.Clone(signed)
	bad[3] ^= 1
	if _, err := VerifySigned(pub, bad); err == nil || !strings.Contains(err.Error(), "does not verify") {
		t.Errorf("tampered object: %v", err)
	}
	if _, err := VerifySigned(NewSigner(RandomKey()).Public(), signed); err == nil {
		t.Error("verified with another key")
	}
	if _, err := VerifySigned(pub, signed[:63]); err == nil || !strings.Contains(err.Error(), "63 bytes") {
		t.Errorf("short object: %v", err)
	}
}

func TestHostKey(t *testing.T) {
	hk, other := NewHostKey(), NewHostKey()
	if hk.Bytes() == other.Bytes() {
		t.Fatal("two host keys are equal")
	}
	same := HostKeyFrom(hk.Bytes())
	x, y := []byte("frame x"), []byte("frame y")
	if hk.MAC(x) != same.MAC(x) || hk.Gear() != same.Gear() {
		t.Error("rebuilt host key derives different keys")
	}
	if hk.MAC(x) == hk.MAC(y) || hk.MAC(x) == other.MAC(x) || hk.Gear() == other.Gear() {
		t.Error("MACs or Gear keys coincide")
	}
	if hk.Gear() == hk.Bytes() || hk.MAC(nil) == [16]byte{} {
		t.Error("derived key equals the raw key, or the MAC is empty")
	}
}

func TestNames(t *testing.T) {
	hk := NewHostKey()
	ctx, name := []byte("name:parent 5"), []byte("Отчёт.docx")
	enc := hk.EncryptName(ctx, name)
	if len(enc) != len(name)+NameOverhead {
		t.Errorf("encrypted name has %d bytes, want %d", len(enc), len(name)+NameOverhead)
	}
	if !bytes.Equal(enc, HostKeyFrom(hk.Bytes()).EncryptName(ctx, name)) {
		t.Error("the same name in the same context encrypts differently")
	}
	if bytes.Equal(enc, hk.EncryptName([]byte("name:parent 6"), name)) || bytes.Equal(enc, hk.EncryptName(ctx, []byte("Отчёт.doc"))) {
		t.Error("another context or name encrypts the same")
	}
	got, err := HostKeyFrom(hk.Bytes()).DecryptName(ctx, enc)
	if err != nil || !bytes.Equal(got, name) {
		t.Errorf("DecryptName: %q, %v", got, err)
	}
	if _, err := hk.DecryptName([]byte("name:parent 6"), enc); err == nil || !strings.Contains(err.Error(), "context 6e616d653a706172656e742036") {
		t.Errorf("decrypt in another context: %v", err)
	}
	if _, err := NewHostKey().DecryptName(ctx, enc); err == nil {
		t.Error("decrypted with another host key")
	}
	bad := slices.Clone(enc)
	bad[len(bad)-1] ^= 1
	if _, err := hk.DecryptName(ctx, bad); err == nil {
		t.Error("tampered name decrypted")
	}
	bad = slices.Clone(enc)
	bad[0] ^= 1
	if _, err := hk.DecryptName(ctx, bad); err == nil {
		t.Error("name with a tampered IV decrypted")
	}
	if _, err := hk.DecryptName(ctx, enc[:15]); err == nil || !strings.Contains(err.Error(), "15 bytes") {
		t.Errorf("short name: %v", err)
	}
	// Context and plaintext are hashed unambiguously: "ab"+"c" and
	// "a"+"bc" must not share an IV.
	n1, n2 := hk.EncryptName([]byte("ab"), []byte("c")), hk.EncryptName([]byte("a"), []byte("bc"))
	if bytes.Equal(n1[:sivLen], n2[:sivLen]) {
		t.Error("IV collision between shifted context and plaintext")
	}

	// Names of before: GCM, 28 bytes more, read by DecryptNameV1 only.
	old := hk.encryptNameV1(ctx, name)
	if len(old) != len(name)+BlobOverhead {
		t.Errorf("old name of %d bytes", len(old))
	}
	if got, err := hk.DecryptNameV1(ctx, old); err != nil || !bytes.Equal(got, name) {
		t.Errorf("DecryptNameV1: %q, %v", got, err)
	}
	if _, err := hk.DecryptName(ctx, old); err == nil {
		t.Error("an old name decrypts as a new one")
	}
	if _, err := hk.DecryptNameV1(ctx, enc); err == nil {
		t.Error("a new name decrypts as an old one")
	}
	if empty := hk.EncryptName(ctx, nil); len(empty) != NameOverhead {
		t.Errorf("empty name encrypts to %d bytes", len(empty))
	}
}

// BenchmarkDeriveDefault measures the cost of the password with the
// default parameters: a gigabyte of memory per run.
func BenchmarkDeriveDefault(b *testing.B) {
	p := NewKDFParams()
	for b.Loop() {
		if _, err := Derive([]byte("correct horse battery staple"), p); err != nil {
			b.Fatal(err)
		}
	}
}

// The salt of a change of password is the same each time for the same
// host key and salt, and another for another of either.
func TestRekeySalt(t *testing.T) {
	h, other := NewHostKey(), NewHostKey()
	a, b := bytes.Repeat([]byte{1}, SaltLen), bytes.Repeat([]byte{2}, SaltLen)
	s := h.RekeySalt(a)
	if len(s) != SaltLen || !bytes.Equal(s, h.RekeySalt(a)) {
		t.Fatalf("salt %x of %d bytes, not the same again", s, len(s))
	}
	if bytes.Equal(s, h.RekeySalt(b)) || bytes.Equal(s, other.RekeySalt(a)) || bytes.Equal(s, a) {
		t.Error("the salt does not depend on the old salt and the host key")
	}
}

func TestBlobs(t *testing.T) {
	hk := NewHostKey()
	plain := []byte("compression statistics")
	a, b := hk.SealBlob("stats", plain), hk.SealBlob("stats", plain)
	if bytes.Equal(a, b) || len(a) != len(plain)+BlobOverhead {
		t.Errorf("sealed twice: %x and %x; want different nonces and %d bytes", a, b, len(plain)+BlobOverhead)
	}
	got, err := HostKeyFrom(hk.Bytes()).OpenBlob("stats", a)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("OpenBlob = %q, %v", got, err)
	}
	if _, err := hk.OpenBlob("other", a); err == nil || !strings.Contains(err.Error(), "blob other of") {
		t.Errorf("another name: %v", err)
	}
	if _, err := NewHostKey().OpenBlob("stats", a); err == nil {
		t.Error("another host key opened the blob")
	}
	if _, err := hk.OpenBlob("stats", a[:BlobOverhead-1]); err == nil || !strings.Contains(err.Error(), "shorter") {
		t.Errorf("short blob: %v", err)
	}
	// The names key is not the blobs key.
	if _, err := hk.DecryptName([]byte("stats"), a); err == nil {
		t.Error("a blob decrypts as a name")
	}
}

// TestPartKey: keys of parts derive from the key of a run and a number,
// each its own; a key of a part's own wraps and comes back.
func TestPartKey(t *testing.T) {
	run, other := RandomKey(), RandomKey()
	k1, err := PartKey(run, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	k1b, _ := PartKey(run, 1, nil)
	k2, _ := PartKey(run, 2, nil)
	k1o, _ := PartKey(other, 1, nil)
	if k1 != k1b || k1 == k2 || k1 == k1o || k1 == run {
		t.Error("keys of parts do not depend on run and number alone")
	}
	own := RandomKey()
	wrapped := WrapKey(run, 7, own)
	if got, err := PartKey(run, 7, wrapped); err != nil || got != own {
		t.Errorf("unwrapped %x, %v; want %x", got, err, own)
	}
	if got, _ := PartKey(run, 8, wrapped); got == own {
		t.Error("unwrapped with another number")
	}
	if _, err := PartKey(run, 7, wrapped[:31]); err == nil || !strings.Contains(err.Error(), "31 bytes") {
		t.Errorf("short wrapped key: %v", err)
	}
}
