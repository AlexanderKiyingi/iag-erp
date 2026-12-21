package payeecrypto

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func randomKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func ring(t *testing.T, cur, prev string) *Keyring {
	t.Helper()
	k, err := New(cur, prev)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestRoundTrip(t *testing.T) {
	k := ring(t, randomKey(t), "")
	const number = "0123456789012"
	a, err := k.Encrypt(number, "row-1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(a, number) || !strings.HasPrefix(a, k.CurrentID()+":") || !k.IsCurrent(a) {
		t.Fatalf("sealed = %q", a)
	}
	got, err := k.Decrypt(a, "row-1")
	if err != nil || got != number {
		t.Fatalf("opened = %q, %v", got, err)
	}
	// A fresh nonce every time: the same number does not seal the same twice.
	if b, _ := k.Encrypt(number, "row-1"); a == b {
		t.Fatal("two seals of one number are identical")
	}
	if empty, err := k.Encrypt("", "r"); err != nil {
		t.Fatal(err)
	} else if got, err := k.Decrypt(empty, "r"); err != nil || got != "" {
		t.Fatalf("empty = %q, %v", got, err)
	}
}

func TestWrongKeyAndWrongRow(t *testing.T) {
	k := ring(t, randomKey(t), "")
	other := ring(t, randomKey(t), "")
	sealed, _ := k.Encrypt("0771234567", "row-1")
	if _, err := other.Decrypt(sealed, "row-1"); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("another key: %v", err)
	}
	// A value copied onto another row does not open.
	if _, err := k.Decrypt(sealed, "row-2"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("another row: %v", err)
	}
	for _, bad := range []string{"", "nocolon", k.CurrentID() + ":", k.CurrentID() + ":!!!", k.CurrentID() + ":AAAA"} {
		if _, err := k.Decrypt(bad, "row-1"); err == nil {
			t.Fatalf("%q opened", bad)
		}
	}
}

func TestTamperIsDetected(t *testing.T) {
	k := ring(t, randomKey(t), "")
	sealed, _ := k.Encrypt("0771234567", "row-1")
	id, body, _ := strings.Cut(sealed, ":")
	raw, _ := base64.RawURLEncoding.DecodeString(body)
	for i := range raw {
		flipped := append([]byte(nil), raw...)
		flipped[i] ^= 1
		if _, err := k.Decrypt(id+":"+base64.RawURLEncoding.EncodeToString(flipped), "row-1"); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("byte %d flipped: %v", i, err)
		}
	}
	if _, err := k.Decrypt(id+":"+base64.RawURLEncoding.EncodeToString(raw[:len(raw)-1]), "row-1"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("truncated: %v", err)
	}
	// A swapped key id does not make it open under another key.
	if _, err := k.Decrypt("kdeadbeef:"+body, "row-1"); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("swapped id: %v", err)
	}
}

func TestRotation(t *testing.T) {
	oldKey, newKey := randomKey(t), randomKey(t)
	before := ring(t, oldKey, "")
	sealed, _ := before.Encrypt("0771234567", "row-1")
	hashBefore := before.Hash("0771234567")

	after := ring(t, newKey, oldKey)
	if after.IsCurrent(sealed) {
		t.Fatal("an old value reads as current")
	}
	if got, err := after.Decrypt(sealed, "row-1"); err != nil || got != "0771234567" {
		t.Fatalf("old value under the new ring = %q, %v", got, err)
	}
	fresh, _ := after.Encrypt("0771234567", "row-1")
	if !after.IsCurrent(fresh) || fresh[:strings.Index(fresh, ":")] == sealed[:strings.Index(sealed, ":")] {
		t.Fatalf("fresh = %q", fresh)
	}
	// The old fingerprint is still recognised while the rotation runs, the new one is current.
	if after.Hash("0771234567") == hashBefore || after.Hashes("0771234567")[1] != hashBefore {
		t.Fatal("fingerprints across a rotation")
	}
	// Once the previous key is dropped, old values no longer open.
	if _, err := ring(t, newKey, "").Decrypt(sealed, "row-1"); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("after dropping the old key: %v", err)
	}
	// Naming the same key as current and previous is not a rotation.
	same := ring(t, newKey, newKey)
	if len(same.Hashes("1")) != 1 {
		t.Fatal("one key counted twice")
	}
}

func TestHash(t *testing.T) {
	k := ring(t, randomKey(t), "")
	if k.Hash("0771234567") != k.Hash("0771234567") || k.Hash("0771234567") == k.Hash("0771234568") {
		t.Fatal("hash is not a function of the number")
	}
	if strings.Contains(k.Hash("0771234567"), "0771234567") {
		t.Fatal("hash shows the number")
	}
	if ring(t, randomKey(t), "").Hash("0771234567") == k.Hash("0771234567") {
		t.Fatal("two keys give one fingerprint")
	}
}

func TestBadKeys(t *testing.T) {
	short := base64.StdEncoding.EncodeToString(make([]byte, 16))
	for name, c := range map[string]string{"empty": "", "spaces": "  ", "not base64": "%%%", "short": short} {
		if _, err := New(c, ""); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if _, err := New(randomKey(t), "garbage"); err == nil {
		t.Fatal("a bad previous key accepted")
	}
	if k, err := New(" "+randomKey(t)+"\n", "  "); err != nil || k == nil {
		t.Fatalf("whitespace around a key: %v", err)
	}
}
