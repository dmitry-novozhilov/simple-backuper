// Package crypt is the cryptography of spec section 3: the keys derived
// from the password, sealing to the public key, signing, and the host key
// with what the host derives from it: frame MACs, name encryption and the
// key of the chunker.
//
// Who holds what: Secrets come from the password and exist only in the
// memory of restore, connect and rekey. The host keeps EncPub, SignSeed and
// HostKey, which let it write the storage, sign and read names, but not
// content.
package crypt

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"fmt"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/nacl/box"
)

const (
	SaltLen        = 16
	SealedOverhead = box.AnonymousOverhead    // 48: ephemeral public key and tag
	SigLen         = ed25519.SignatureSize    // 64
	NameOverhead   = nameNonceLen + gcmTagLen // 28
	nameNonceLen   = 12
	gcmTagLen      = 16
)

// KDFParams are the Argon2id parameters. They lie openly in meta.
type KDFParams struct {
	Salt    []byte `json:"salt"`
	Memory  uint32 `json:"memory"` // KiB
	Time    uint32 `json:"time"`
	Threads uint8  `json:"threads"`
}

// NewKDFParams returns the default parameters, 1 GiB, 3 passes and 4
// lanes, with a fresh salt.
func NewKDFParams() KDFParams {
	p := KDFParams{Salt: make([]byte, SaltLen), Memory: 1 << 20, Time: 3, Threads: 4}
	rand.Read(p.Salt)
	return p
}

func (p KDFParams) check() error {
	switch {
	case len(p.Salt) != SaltLen:
		return fmt.Errorf("crypt: salt of %d bytes, want %d", len(p.Salt), SaltLen)
	case p.Threads < 1:
		return fmt.Errorf("crypt: argon2 threads %d, want at least 1", p.Threads)
	case p.Time < 1:
		return fmt.Errorf("crypt: argon2 time %d, want at least 1", p.Time)
	case p.Memory < 8*uint32(p.Threads):
		return fmt.Errorf("crypt: argon2 memory %d KiB, want at least 8 per thread, %d", p.Memory, 8*uint32(p.Threads))
	}
	return nil
}

// expand derives a 32-byte key for one purpose from a secret.
func expand(secret []byte, purpose string) []byte {
	key, err := hkdf.Key(sha256.New, secret, nil, purpose, 32)
	if err != nil {
		panic(err) // only for bad lengths, which are constant here
	}
	return key
}

// RandomKey returns 32 random bytes: the key of a new part.
func RandomKey() (k [32]byte) {
	rand.Read(k[:])
	return k
}

// Secrets

// Secrets are the keys derived from the password: the only way to read
// content, and the source of everything the host keeps.
type Secrets struct {
	EncPub   [32]byte // X25519 public key that part keys and the host key are sealed to
	SignSeed [32]byte // Ed25519 seed the host signs with
	decPriv  [32]byte
}

// Derive runs Argon2id over the password and derives the keys from the
// result. With the default parameters it takes a gigabyte of memory and a
// few seconds.
func Derive(password []byte, p KDFParams) (*Secrets, error) {
	if err := p.check(); err != nil {
		return nil, err
	}
	seed := argon2.IDKey(password, p.Salt, p.Time, p.Memory, p.Threads, 32)
	defer clear(seed)
	s := &Secrets{}
	copy(s.decPriv[:], expand(seed, "x25519"))
	copy(s.SignSeed[:], expand(seed, "ed25519"))
	curve25519.ScalarBaseMult(&s.EncPub, &s.decPriv)
	return s, nil
}

// Seal encrypts msg to pub so that only the matching Secrets can read it:
// libsodium's crypto_box_seal, an ephemeral X25519 key with
// XSalsa20-Poly1305. The result is SealedOverhead bytes longer than msg
// and differs every time.
func Seal(pub [32]byte, msg []byte) []byte {
	sealed, err := box.SealAnonymous(nil, msg, &pub, nil)
	if err != nil {
		panic(err) // crypto/rand does not fail
	}
	return sealed
}

// Open decrypts what Seal produced for these secrets.
func (s *Secrets) Open(sealed []byte) ([]byte, error) {
	msg, ok := box.OpenAnonymous(nil, sealed, &s.EncPub, &s.decPriv)
	if !ok {
		return nil, fmt.Errorf("crypt: sealed box of %d bytes does not open: wrong password or corrupt data", len(sealed))
	}
	return msg, nil
}

// Signing

// Signer signs meta and database dumps with the Ed25519 key of a seed. The
// signature is Ed25519ph, over the SHA-512 of the data, so a large object
// can be hashed as a stream and signed or verified by its digest. By
// convention the signature is appended to the object it signs.
type Signer struct{ priv ed25519.PrivateKey }

var ph = &ed25519.Options{Hash: crypto.SHA512}

// NewSigner returns the signer of a seed.
func NewSigner(seed [32]byte) *Signer {
	return &Signer{ed25519.NewKeyFromSeed(seed[:])}
}

// Public returns the key that verifies this signer's signatures.
func (s *Signer) Public() (pub [32]byte) {
	copy(pub[:], s.priv.Public().(ed25519.PublicKey))
	return pub
}

// Sign returns the signature of data.
func (s *Signer) Sign(data []byte) []byte {
	return s.SignDigest(sha512.Sum512(data))
}

// SignDigest returns the signature of data whose SHA-512 is digest.
func (s *Signer) SignDigest(digest [64]byte) []byte {
	sig, err := s.priv.Sign(nil, digest[:], ph)
	if err != nil {
		panic(err) // only for a wrong digest length
	}
	return sig
}

// VerifySigned checks the signature appended to an object and returns the
// object without it.
func VerifySigned(pub [32]byte, signed []byte) ([]byte, error) {
	if len(signed) < SigLen {
		return nil, fmt.Errorf("crypt: signed object of %d bytes is shorter than a signature, %d", len(signed), SigLen)
	}
	data, sig := signed[:len(signed)-SigLen], signed[len(signed)-SigLen:]
	if err := VerifyDigest(pub, sha512.Sum512(data), sig); err != nil {
		return nil, err
	}
	return data, nil
}

// VerifyDigest checks the signature of data whose SHA-512 is digest.
func VerifyDigest(pub [32]byte, digest [64]byte, sig []byte) error {
	if err := ed25519.VerifyWithOptions(ed25519.PublicKey(pub[:]), digest[:], sig, ph); err != nil {
		return fmt.Errorf("crypt: signature does not verify with key %x: %w", pub, err)
	}
	return nil
}

// Host key

// HostKey is the random key the host works with and what it derives from
// it. It reveals names and lets the storage be written, but reads no
// content. It is sealed to EncPub in meta and is not derived from the
// password, so a password change leaves MACs and names alone.
type HostKey struct {
	raw   [32]byte
	mac   []byte
	nonce []byte
	gear  [32]byte
	names cipher.AEAD
	blobs cipher.AEAD
}

// NewHostKey returns a fresh random host key.
func NewHostKey() *HostKey {
	var raw [32]byte
	rand.Read(raw[:])
	return HostKeyFrom(raw)
}

// HostKeyFrom rebuilds the host key from its bytes.
func HostKeyFrom(raw [32]byte) *HostKey {
	h := &HostKey{raw: raw, mac: expand(raw[:], "mac"), nonce: expand(raw[:], "names-nonce")}
	copy(h.gear[:], expand(raw[:], "gear"))
	h.names = newGCM(expand(raw[:], "names"))
	h.blobs = newGCM(expand(raw[:], "blobs"))
	return h
}

func newGCM(key []byte) cipher.AEAD {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // the key length is constant
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return aead
}

// Bytes returns the key itself, for the config and for sealing.
func (h *HostKey) Bytes() [32]byte { return h.raw }

// RekeySalt is the salt of the keys that replace those of salt old when
// the password changes: random to anyone without the host key, but the
// same each time, so that a change of password cut short derives the same
// keys from the same new password when it runs again.
func (h *HostKey) RekeySalt(old []byte) []byte {
	salt, err := hkdf.Key(sha256.New, h.raw[:], old, "rekey-salt", SaltLen)
	if err != nil {
		panic(err) // only for bad lengths, which are constant here
	}
	return salt
}

// Gear returns the key of the chunker's Gear table.
func (h *HostKey) Gear() [32]byte { return h.gear }

// MAC is the keyed hash of a frame's plaintext, the dedup key: HMAC-SHA256
// truncated to 16 bytes. Keyed, so the storage cannot check whether
// content known to it is present.
func (h *HostKey) MAC(plain []byte) (mac [16]byte) {
	m := hmac.New(sha256.New, h.mac)
	m.Write(plain)
	copy(mac[:], m.Sum(nil))
	return mac
}

// EncryptName encrypts a file name, a symlink target or an owner name
// bound to a context, such as the id of the parent directory: AES-256-GCM
// with the context as additional data and a nonce derived from context and
// plaintext. The same plaintext in the same context gives the same
// ciphertext, so the host finds a file by its encrypted name. The result
// is NameOverhead bytes longer than the plaintext.
func (h *HostKey) EncryptName(ctx, plain []byte) []byte {
	m := hmac.New(sha256.New, h.nonce)
	m.Write(binary.BigEndian.AppendUint32(nil, uint32(len(ctx))))
	m.Write(ctx)
	m.Write(plain)
	nonce := m.Sum(nil)[:nameNonceLen:nameNonceLen]
	return h.names.Seal(nonce, nonce, plain, ctx)
}

// DecryptName reverses EncryptName in the same context.
func (h *HostKey) DecryptName(ctx, encrypted []byte) ([]byte, error) {
	if len(encrypted) < NameOverhead {
		return nil, fmt.Errorf("crypt: encrypted name of %d bytes is shorter than nonce and tag, %d", len(encrypted), NameOverhead)
	}
	plain, err := h.names.Open(nil, encrypted[:nameNonceLen], encrypted[nameNonceLen:], ctx)
	if err != nil {
		return nil, fmt.Errorf("crypt: encrypted name of %d bytes in context %x: wrong host key, context or corrupt data", len(encrypted), ctx)
	}
	return plain, nil
}

// SealBlob encrypts a blob the host keeps in the database, such as the
// compression statistics: AES-256-GCM under a key of its own with a random
// nonce, bound to the name of the blob. The result is NameOverhead bytes
// longer than the plaintext.
func (h *HostKey) SealBlob(name string, plain []byte) []byte {
	nonce := make([]byte, nameNonceLen, nameNonceLen+len(plain)+gcmTagLen)
	rand.Read(nonce)
	return h.blobs.Seal(nonce, nonce, plain, []byte(name))
}

// OpenBlob reverses SealBlob under the same name.
func (h *HostKey) OpenBlob(name string, sealed []byte) ([]byte, error) {
	if len(sealed) < NameOverhead {
		return nil, fmt.Errorf("crypt: blob %s of %d bytes is shorter than nonce and tag, %d", name, len(sealed), NameOverhead)
	}
	plain, err := h.blobs.Open(nil, sealed[:nameNonceLen], sealed[nameNonceLen:], []byte(name))
	if err != nil {
		return nil, fmt.Errorf("crypt: blob %s of %d bytes: wrong host key, name or corrupt data", name, len(sealed))
	}
	return plain, nil
}
