package crypto

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
)

func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRoundtrip(t *testing.T) {
	key, _ := GenerateKey()
	plain := randBytes(t, 1234)
	frame, err := Encrypt(plain, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(frame) != len(plain)+Overhead {
		t.Fatalf("frame len = %d, want %d (plaintext %d + overhead %d)",
			len(frame), len(plain)+Overhead, len(plain), Overhead)
	}
	got, err := Decrypt(frame, key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("roundtrip mismatch")
	}
}

func TestCiphertextDiffersFromPlaintext(t *testing.T) {
	key, _ := GenerateKey()
	plain := []byte("the quick brown fox jumps over the lazy dog")
	frame, _ := Encrypt(plain, key)
	if bytes.Contains(frame, plain) {
		t.Fatal("plaintext bytes visible in the on-disk frame - not encrypted")
	}
}

func TestWrongKeyFails(t *testing.T) {
	key, _ := GenerateKey()
	other, _ := GenerateKey()
	frame, _ := Encrypt(randBytes(t, 100), key)
	if _, err := Decrypt(frame, other); err == nil {
		t.Fatal("decrypted with the wrong key - AEAD tag not checked")
	}
}

func TestTamperFails(t *testing.T) {
	key, _ := GenerateKey()
	frame, _ := Encrypt(randBytes(t, 100), key)
	frame[len(frame)-1] ^= 0xff // flip a tag byte
	if _, err := Decrypt(frame, key); err == nil {
		t.Fatal("tampered frame accepted")
	}
}

func TestLegacyPlaintextPassthrough(t *testing.T) {
	key, _ := GenerateKey()
	legacy := []byte("old plaintext object without a magic prefix")
	got, err := Decrypt(legacy, key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, legacy) {
		t.Fatal("legacy bytes were altered")
	}
}

func TestLoadOrCreate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "master.key")
	k1, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key file perms = %o, want 600", info.Mode().Perm())
	}
	// A second load returns the SAME key (reads, does not regenerate).
	k2, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(k1, k2) {
		t.Fatal("LoadOrCreate regenerated the key on the second call")
	}
}
