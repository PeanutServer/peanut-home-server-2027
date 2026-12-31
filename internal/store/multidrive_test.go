package store

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// TestMultiDriveSpread: objects spread across the pool's drives instead
// of filling one at a time, and Get finds them on whichever drive.
func TestMultiDriveSpread(t *testing.T) {
	dir := t.TempDir()
	d1, d2 := filepath.Join(dir, "d1"), filepath.Join(dir, "d2")
	for _, d := range []string{d1, d2} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s, err := OpenWithDrives(dir, []Drive{{Path: d1}, {Path: d2}}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.PoolSet() {
		t.Fatal("pool should be set")
	}
	var ids []string
	for i := 0; i < 40; i++ {
		id, err := s.Put([]byte{byte(i), byte(i >> 8), 7, 8, 9})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	// Both drives must hold objects (spread placement).
	n1, _ := s.driveUsed(d1)
	n2, _ := s.driveUsed(d2)
	if n1 == 0 || n2 == 0 {
		t.Fatalf("objects did not spread: d1=%d bytes d2=%d bytes", n1, n2)
	}
	// Every object reads back, on whichever drive it landed.
	for _, id := range ids {
		if _, err := s.Get(id); err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
	}
	// DriveStats reports both drives online with usage.
	stats := s.DriveStats()
	if len(stats) != 2 {
		t.Fatalf("want 2 drive stats, got %d", len(stats))
	}
	total := int64(0)
	for _, st := range stats {
		if !st.Online {
			t.Errorf("%s should be online", st.Path)
		}
		total += st.UsedBytes
	}
	if total == 0 {
		t.Error("drive stats should report usage")
	}
}

// TestDriveLimitRefuses: a single drive at its limit makes Put refuse
// with ErrPoolFull (nothing is silently dropped).
func TestDriveLimitRefuses(t *testing.T) {
	dir := t.TempDir()
	d1 := filepath.Join(dir, "d1")
	os.MkdirAll(d1, 0o755)
	s, err := OpenWithDrives(dir, []Drive{{Path: d1, LimitGB: 1}}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Fill the drive's 1 GB limit through the index (as if real objects).
	_, err = s.db.Exec(`INSERT INTO objects(id, size, created, drive) VALUES(?,?,?,?)`,
		"full-obj", int64(1)<<30, 1, d1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(bytes.Repeat([]byte("x"), 1024)); err != ErrPoolFull {
		t.Fatalf("want ErrPoolFull, got %v", err)
	}
	// The limit is measured per drive: a MAX drive next door takes it.
	d2 := filepath.Join(dir, "d2")
	os.MkdirAll(d2, 0o755)
	if err := s.SetDrives([]Drive{{Path: d1, LimitGB: 1}, {Path: d2}}); err != nil {
		t.Fatal(err)
	}
	id, err := s.Put(bytes.Repeat([]byte("x"), 1024))
	if err != nil {
		t.Fatalf("spill to MAX drive: %v", err)
	}
	if _, err := os.Stat(objectPath(driveRoot(d2), id)); err != nil {
		t.Fatalf("object should be on the MAX drive: %v", err)
	}
}

// TestGCDrives: GC deletes an orphan's file from the drive the index
// recorded, and the row goes with it.
func TestGCDrives(t *testing.T) {
	dir := t.TempDir()
	d1 := filepath.Join(dir, "d1")
	os.MkdirAll(d1, 0o755)
	s, err := OpenWithDrives(dir, []Drive{{Path: d1}}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id, err := s.Put([]byte("orphan-data"))
	if err != nil {
		t.Fatal(err)
	}
	if !s.Has(id) {
		t.Fatal("object should exist")
	}
	res, err := s.GC() // no file references it -> orphan
	if err != nil {
		t.Fatal(err)
	}
	if res.Objects != 1 {
		t.Fatalf("want 1 object GC'd, got %d", res.Objects)
	}
	if s.Has(id) {
		t.Fatal("object should be gone")
	}
}

// TestLegacyBackfill: an index from the single-pool era (objects with no
// drive recorded, or an objects table without the drive column at all)
// migrates: the drive column appears and legacy rows are attributed to
// the first pool drive.
func TestLegacyBackfill(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	d1 := filepath.Join(dir, "d1")
	os.MkdirAll(home, 0o755)
	os.MkdirAll(d1, 0o755)
	// Build a pre-multi-drive index by hand: old objects schema.
	db, err := sql.Open("sqlite", filepath.Join(home, "meta.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE objects (
  id      TEXT PRIMARY KEY,
  size    INTEGER NOT NULL,
  created INTEGER NOT NULL
)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO objects(id, size, created) VALUES('legacy-1', 10, 1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := OpenWithDrives(home, []Drive{{Path: d1}}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var drive string
	if err := s.db.QueryRow(`SELECT drive FROM objects WHERE id='legacy-1'`).Scan(&drive); err != nil {
		t.Fatal(err)
	}
	if drive != d1 {
		t.Fatalf("legacy object should be attributed to the first drive, got %q", drive)
	}
}

// TestSetDrivesRemovalKeepsObjects: removing a drive from the pool keeps
// its objects on disk and reachable; re-adding the path brings them
// back into the pool.
func TestSetDrivesRemovalKeepsObjects(t *testing.T) {
	dir := t.TempDir()
	d1, d2 := filepath.Join(dir, "d1"), filepath.Join(dir, "d2")
	os.MkdirAll(d1, 0o755)
	os.MkdirAll(d2, 0o755)
	s, err := OpenWithDrives(dir, []Drive{{Path: d1}}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id, err := s.Put([]byte("keep-me"))
	if err != nil {
		t.Fatal(err)
	}
	// Drop d1, add d2: the object stays on disk (index still records d1)
	// and Get finds it via the recorded drive.
	if err := s.SetDrives([]Drive{{Path: d2}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(id); err != nil {
		t.Fatalf("object on removed drive should still read: %v", err)
	}
	// Re-adding d1 puts it back in the pool.
	if err := s.SetDrives([]Drive{{Path: d1}, {Path: d2}}); err != nil {
		t.Fatal(err)
	}
	if !s.Has(id) {
		t.Fatal("object should be back in the pool")
	}
}
