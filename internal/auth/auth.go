// Package auth handles Shell admin credentials.
//
// Passwords are PBKDF2-SHA256 (crypto/pbkdf2 is stdlib — no external
// crypto dependency), stored as "pbkdf2-sha256$<iterations>$<salt>$<hash>".
package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	iterations = 100_000
	saltLen    = 16
	keyLen     = 32
	scheme     = "pbkdf2-sha256"
)

// HashPassword returns the stored form of pw: scheme$iterations$salt$hash
// (salt and hash hex-encoded).
func HashPassword(pw string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk, err := pbkdf2.Key(sha256.New, pw, salt, iterations, keyLen)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s$%d$%s$%s", scheme, iterations,
		hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

// VerifyPassword checks pw against a stored hash string.
// Comparison is constant-time; malformed input is a (safe) mismatch.
func VerifyPassword(stored, pw string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != scheme {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter <= 0 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false
	}
	dk, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(dk, want) == 1
}

// CheckPasswordPolicy enforces the product password policy: at least 12
// characters, mixed case, and at least one letter and one digit. Symbols
// are allowed but never required.
func CheckPasswordPolicy(pw string) error {
	if utf8.RuneCountInString(pw) < 12 {
		return errors.New("password must be at least 12 characters")
	}
	var upper, lower, digit bool
	for _, r := range pw {
		switch {
		case unicode.IsUpper(r):
			upper = true
		case unicode.IsLower(r):
			lower = true
		case unicode.IsDigit(r):
			digit = true
		}
	}
	if !upper || !lower {
		return errors.New("password must mix upper and lower case letters")
	}
	if !digit {
		return errors.New("password must include at least one number")
	}
	return nil
}
