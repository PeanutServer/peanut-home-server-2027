package store

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestEncryptedAtRest: a blob Put through the real store path is ciphertext
// on disk (plaintext bytes absent), dedups to one file, and reads back.
func TestEncryptedAtRest(t *testing.T) {
	s := openTemp(t)
	data := bytes.Repeat([]byte("peanut-backup"), 100) // 1200 bytes
	id, err := s.Put(data)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(objectPath(s.root(), id))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, data) {
		t.Fatalf("plaintext visible at rest - object not encrypted (%d bytes on disk)", len(raw))
	}
	// Dedup: a second Put of the same data is a hit, still one on-disk file.
	id2, err := s.Put(data)
	if err != nil {
		t.Fatal(err)
	}
	if id2 != id {
		t.Fatalf("dedup id mismatch: %q vs %q", id2, id)
	}
	files, _ := filepath.Glob(filepath.Join(s.root(), "*", "*"))
	if len(files) != 1 {
		t.Fatalf("on-disk object files = %d, want 1 (dedup)", len(files))
	}
	got, err := s.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("Get did not return the original plaintext")
	}
}

// TestLegacyPlaintextReadable: an object written before encryption (no magic
// prefix) is still read back unchanged - the upgrade path loses no data.
func TestLegacyPlaintextReadable(t *testing.T) {
	s := openTemp(t)
	data := []byte("an object written before encryption was turned on")
	id := ID(data)
	p := objectPath(s.root(), id)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO objects(id,size,created) VALUES(?,?,?)`,
		id, len(data), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("legacy plaintext object was altered")
	}
	if s.Verify(id) != nil {
		t.Fatal("Verify failed on a legacy plaintext object")
	}
}
