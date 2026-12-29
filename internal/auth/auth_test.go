package auth

import (
	"strings"
	"testing"
)

func TestHashVerifyRoundtrip(t *testing.T) {
	for _, pw := range []string{"s3cret", "", "unicode-\U0001F95C", "a", strings.Repeat("x", 200)} {
		h, err := HashPassword(pw)
		if err != nil {
			t.Fatalf("HashPassword(%q): %v", pw, err)
		}
		if !VerifyPassword(h, pw) {
			t.Errorf("VerifyPassword(%q) = false, want true", pw)
		}
	}
}

func TestVerifyWrongPassword(t *testing.T) {
	h, _ := HashPassword("right")
	if VerifyPassword(h, "wrong") {
		t.Error("wrong password verified")
	}
	if VerifyPassword(h, "Right") {
		t.Error("case-insensitive match (should be sensitive)")
	}
}

func TestVerifyMalformed(t *testing.T) {
	bad := []string{
		"",
		"pbkdf2-sha256$100000$zz",    // too few parts
		"pbkdf2-sha256$abc$aa$bb",    // bad iterations
		"pbkdf2-sha256$0$aa$bb",      // zero iterations
		"scrypt$1$aa$bb",             // wrong scheme
		"pbkdf2-sha256$100000$zz$bb", // bad salt hex
		"pbkdf2-sha256$100000$aa$zz", // bad hash hex
		"pbkdf2-sha256$100000$aa$",   // empty hash
	}
	for _, s := range bad {
		if VerifyPassword(s, "anything") {
			t.Errorf("malformed hash %q verified", s)
		}
	}
}

func TestHashesAreSalted(t *testing.T) {
	h1, _ := HashPassword("same")
	h2, _ := HashPassword("same")
	if h1 == h2 {
		t.Error("two hashes of the same password are identical — salt missing")
	}
}
