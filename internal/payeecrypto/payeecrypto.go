// Package payeecrypto keeps staff account numbers and wallet phones
// unreadable in the database.
//
// A number is sealed with AES-256-GCM under a key from the environment
// (STAFF_PAYEE_ENCRYPTION_KEY, 32 random bytes, base64). What is stored is
//
//	<key id>:<base64url(nonce || ciphertext)>
//
// The key id is a short fingerprint of the key, so which key sealed a value is
// plain from the value, and a rotation is: put the new key in
// STAFF_PAYEE_ENCRYPTION_KEY and the old one in STAFF_PAYEE_ENCRYPTION_KEY_PREVIOUS;
// values sealed under the old one still open, and the service re-seals them at
// boot. The row's own id is bound in as additional data, so a ciphertext copied
// onto another row does not open.
//
// Two details of one account must be recognised as the same without opening
// anything, so a keyed hash (HMAC-SHA256, its key derived from the same key
// with HKDF) of the normalised number is kept next to the ciphertext.
package payeecrypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrUnknownKey is a value sealed under a key this service does not hold.
	ErrUnknownKey = errors.New("payeecrypto: sealed under a key this service does not hold")
	// ErrCorrupt is a value that does not open: altered, cut short, or sealed for another row.
	ErrCorrupt = errors.New("payeecrypto: value does not open")
)

type key struct {
	id   string
	aead cipher.AEAD
	mac  []byte
}

// Keyring holds the key in use and, while one is being rotated out, the one before.
type Keyring struct {
	current  key
	previous *key
}

func parseKey(b64 string) (key, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return key{}, fmt.Errorf("the key is not base64: %w", err)
	}
	if len(raw) != 32 {
		return key{}, fmt.Errorf("the key must be 32 bytes (openssl rand -base64 32); this one is %d", len(raw))
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return key{}, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return key{}, err
	}
	mac, err := hkdf.Key(sha256.New, raw, nil, "iag-erp staff payee hmac v1", 32)
	if err != nil {
		return key{}, err
	}
	fp := sha256.Sum256(append([]byte("iag-erp staff payee key id v1:"), raw...))
	return key{id: "k" + hex.EncodeToString(fp[:4]), aead: aead, mac: mac}, nil
}

// New builds a keyring from base64 keys. An empty current key is an error:
// the caller decides what to do when none is set. previous may be empty.
func New(current, previous string) (*Keyring, error) {
	if strings.TrimSpace(current) == "" {
		return nil, errors.New("no encryption key is set")
	}
	cur, err := parseKey(current)
	if err != nil {
		return nil, fmt.Errorf("STAFF_PAYEE_ENCRYPTION_KEY: %w", err)
	}
	k := &Keyring{current: cur}
	if strings.TrimSpace(previous) != "" {
		prev, err := parseKey(previous)
		if err != nil {
			return nil, fmt.Errorf("STAFF_PAYEE_ENCRYPTION_KEY_PREVIOUS: %w", err)
		}
		if prev.id != cur.id {
			k.previous = &prev
		}
	}
	return k, nil
}

// Encrypt seals plain under the current key, bound to aad (the row's id).
func (k *Keyring) Encrypt(plain, aad string) (string, error) {
	nonce := make([]byte, k.current.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := k.current.aead.Seal(nonce, nonce, []byte(plain), []byte(aad))
	return k.current.id + ":" + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (k *Keyring) keyFor(id string) *key {
	switch {
	case id == k.current.id:
		return &k.current
	case k.previous != nil && id == k.previous.id:
		return k.previous
	}
	return nil
}

// Decrypt opens a value sealed for aad.
func (k *Keyring) Decrypt(stored, aad string) (string, error) {
	id, body, ok := strings.Cut(stored, ":")
	if !ok {
		return "", ErrCorrupt
	}
	kk := k.keyFor(id)
	if kk == nil {
		return "", ErrUnknownKey
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || len(raw) < kk.aead.NonceSize()+kk.aead.Overhead() {
		return "", ErrCorrupt
	}
	n := kk.aead.NonceSize()
	plain, err := kk.aead.Open(nil, raw[:n], raw[n:], []byte(aad))
	if err != nil {
		return "", ErrCorrupt
	}
	return string(plain), nil
}

// IsCurrent reports whether a stored value is sealed under the current key.
func (k *Keyring) IsCurrent(stored string) bool {
	return strings.HasPrefix(stored, k.current.id+":")
}

// CurrentID is the id of the key in use (it is not secret).
func (k *Keyring) CurrentID() string { return k.current.id }

func (kk key) hash(normalised string) string {
	m := hmac.New(sha256.New, kk.mac)
	m.Write([]byte(normalised))
	return hex.EncodeToString(m.Sum(nil))
}

// Hash is the keyed fingerprint of a normalised number, for "are these the
// same details" without opening anything.
func (k *Keyring) Hash(normalised string) string { return k.current.hash(normalised) }

// Hashes is Hash under every key held, the current one first: while a
// rotation is under way a stored fingerprint may be under either.
func (k *Keyring) Hashes(normalised string) []string {
	out := []string{k.current.hash(normalised)}
	if k.previous != nil {
		out = append(out, k.previous.hash(normalised))
	}
	return out
}
