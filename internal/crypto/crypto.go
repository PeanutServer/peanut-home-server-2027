// Package crypto provides at-rest encryption for store objects (DESIGN D9).
// Objects are sealed with AES-256-GCM under a master key, so the bytes on
// the pool are ciphertext and tamper-detected. The object id stays
// SHA-256(plaintext) in the store layer, so global dedup is preserved; this
// package only shapes the on-disk bytes. A pre-encryption object (no magic
// prefix) is read back as legacy plaintext, so an upgrade loses no data.
package crypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
)

// Magic marks an encrypted object frame ("PN1\0"). A legacy object does not
// begin with it. The 4-byte tag is chosen to be unlikely at the start of a
// real file; a collision would make that one legacy object look encrypted
// (astronomically rare, documented in D9).
var Magic = [4]byte{0x50, 0x4e, 0x31, 0x00}

const (
	nonceSize = 12 // GCM nonce
	keySize   = 32 // AES-256

	// Overhead is the fixed extra bytes per encrypted object frame:
	// magic + nonce + GCM tag. The ciphertext is the same length as the
	// plaintext, so on-disk size = plaintext size + Overhead.
	Overhead = len(Magic) + nonceSize + 16
)

// ErrNoMagic is returned when Decrypt is asked to parse a frame that is too
// short to hold the magic (it is not a legacy file either).
var ErrNoMagic = errors.New("crypto: truncated object frame")

// GenerateKey returns a fresh 32-byte master key.
func GenerateKey() ([]byte, error) {
	k := make([]byte, keySize)
	if _, err := io.ReadFull(rand.Reader, k); err != nil {
		return nil, err
	}
	return k, nil
}

// LoadOrCreate reads the master key from path, generating and writing one
// (0600) if it is absent. It is the single source of the key so the daemon
// and any offline tool agree on it. The key lives in the data dir, not the
// pool, so a stolen pool drive is protected.
func LoadOrCreate(path string) ([]byte, error) {
	if k, err := os.ReadFile(path); err == nil {
		if len(k) != keySize {
			return nil, fmt.Errorf("crypto: key file %s is %d bytes, want %d", path, len(k), keySize)
		}
		return k, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	k, err := GenerateKey()
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, k, 0o600); err != nil {
		return nil, err
	}
	return k, nil
}

// Encrypt returns the on-disk frame for plaintext under key:
// magic || random-nonce || ciphertext || GCM-tag.
func Encrypt(plaintext, key []byte) ([]byte, error) {
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	ct := g.Seal(nil, nonce, plaintext, nil)
	out := make([]byte, 0, len(Magic)+nonceSize+len(ct))
	out = append(out, Magic[:]...)
	out = append(out, nonce...)
	out = append(out, ct...)
	return out, nil
}

// Decrypt inverts Encrypt. If the frame does not begin with Magic (a legacy
// plaintext object) the bytes are returned unchanged.
func Decrypt(frame, key []byte) ([]byte, error) {
	if len(frame) < len(Magic) {
		return nil, ErrNoMagic
	}
	if !bytes.Equal(frame[:len(Magic)], Magic[:]) {
		return frame, nil // legacy plaintext
	}
	body := frame[len(Magic):]
	if len(body) < nonceSize+16 {
		return nil, ErrNoMagic
	}
	nonce := body[:nonceSize]
	ct := body[nonceSize:]
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	plain, err := g.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("crypto: decrypt failed (wrong key or corrupt frame): %w", err)
	}
	return plain, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
