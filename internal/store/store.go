package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/peanut-hs/peanut/internal/fsinfo"
	_ "modernc.org/sqlite"
)

const (
	// ObjectSize is the nominal chunk size for backed-up file data (Phase 3
	// chunking). The object store itself is size-agnostic: any blob hashes
	// to its own id.
	ObjectSize = 4 << 20 // 4 MiB
)

type Store struct {
	db          *sql.DB
	root        string // <data>/store
	fs          fsinfo.Info
	journalMode string
}

// Open opens (creating if needed) the object store rooted at
// <data>/store with its SQLite index at <data>/meta.sqlite. The data dir
// may sit on any POSIX mount (local disk, network share, USB, VM shared
// folder); the SQLite journal mode is chosen from the detected
// filesystem.
func Open(dataDir string) (*Store, error) {
	return OpenWith(dataDir, "")
}

// OpenWith is Open with an explicit SQLite journal mode override
// ("WAL", "DELETE", "TRUNCATE", "MEMORY"); empty = auto-detect.
func OpenWith(dataDir, journalOverride string) (*Store, error) {
	s := &Store{root: filepath.Join(dataDir, "store")}
	for _, d := range []string{s.root, filepath.Join(dataDir, "work")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "meta.sqlite"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // sqlite: single writer
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	s.fs, _ = fsinfo.Detect(dataDir)
	mode := fsinfo.JournalModeFor(s.fs.FSType)
	if journalOverride != "" {
		mode = strings.ToUpper(journalOverride)
	}
	if _, err := db.Exec("PRAGMA journal_mode=" + mode); err != nil {
		db.Close()
		return nil, err
	}
	s.db = db
	s.journalMode = mode
	return s, nil
}

// FS reports the detected underlying filesystem and the SQLite journal
// mode in use (storage independence, D6: the store is a POSIX path, so
// the mount may be local disk, a network share, USB media, or a VM shared
// folder).
func (s *Store) FS() (fsinfo.Info, string) { return s.fs, s.journalMode }

var schema = `
CREATE TABLE IF NOT EXISTS objects (
  id      TEXT PRIMARY KEY,
  size    INTEGER NOT NULL,
  created INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS machines (
  id      TEXT PRIMARY KEY,
  name    TEXT NOT NULL,
  os      TEXT NOT NULL,
  created INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS files (
  id      TEXT PRIMARY KEY,
  machine TEXT NOT NULL,
  path    TEXT NOT NULL,
  mtime   INTEGER NOT NULL,
  size    INTEGER NOT NULL,
  objects TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_files_machine ON files(machine, path);
`

func objectPath(root, id string) string {
	if len(id) < 2 {
		return filepath.Join(root, id)
	}
	return filepath.Join(root, id[:2], id[2:])
}

// ID returns the sha256 content id for data.
func ID(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Put stores the blob, returning its content id. Identical content from any
// machine resolves to the same id and a single on-disk copy (global dedup).
func (s *Store) Put(data []byte) (string, error) {
	id := ID(data)
	p := objectPath(s.root, id)
	if _, err := os.Stat(p); err == nil {
		return id, nil // already present: dedup hit
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return "", err
	}
	_, err := s.db.Exec(`INSERT OR IGNORE INTO objects(id, size, created) VALUES(?,?,?)`,
		id, len(data), time.Now().Unix())
	return id, err
}

// Get returns the blob for id.
func (s *Store) Get(id string) ([]byte, error) {
	data, err := os.ReadFile(objectPath(s.root, id))
	if err != nil {
		return nil, err
	}
	return data, nil
}

// Has reports whether the object exists on disk.
func (s *Store) Has(id string) bool {
	_, err := os.Stat(objectPath(s.root, id))
	return err == nil
}

// Verify recomputes the sha256 of an object and checks it matches its id.
func (s *Store) Verify(id string) error {
	data, err := s.Get(id)
	if err != nil {
		return err
	}
	if ID(data) != id {
		return fmt.Errorf("object %s: checksum mismatch", id)
	}
	return nil
}

// AddMachine registers a machine (idempotent on id).
func (s *Store) AddMachine(id, name, os string) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO machines(id, name, os, created)
		VALUES(?,?,?,?)`, id, name, os, time.Now().Unix())
	return err
}

// Machine returns the name/os of a machine.
func (s *Store) Machine(id string) (name, os string, err error) {
	err = s.db.QueryRow(`SELECT name, os FROM machines WHERE id=?`, id).Scan(&name, &os)
	return
}

// MachineCount counts registered machines.
func (s *Store) MachineCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM machines`).Scan(&n)
	return n, err
}

// AddFile records a file's object list (Phase 2 backup index).
func (s *Store) AddFile(id, machine, path string, mtime, size int64, objectIDs []string) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO files(id, machine, path, mtime, size, objects)
		VALUES(?,?,?,?,?,?)`, id, machine, path, mtime, size, strings.Join(objectIDs, ","))
	return err
}

// FileCount counts indexed files.
func (s *Store) FileCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM files`).Scan(&n)
	return n, err
}

// ObjectCount counts objects in the index.
func (s *Store) ObjectCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM objects`).Scan(&n)
	return n, err
}

// ObjectBytes sums object sizes from the index.
func (s *Store) ObjectBytes() (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COALESCE(SUM(size),0) FROM objects`).Scan(&n)
	return n, err
}

// Integrity runs PRAGMA integrity_check on the index.
func (s *Store) Integrity() (string, error) {
	var out string
	err := s.db.QueryRow(`PRAGMA integrity_check`).Scan(&out)
	return out, err
}

// Machine is a registered client machine.
type Machine struct {
	ID      string
	Name    string
	OS      string
	Created int64
}

// Machines lists registered machines (oldest first).
func (s *Store) Machines() ([]Machine, error) {
	rows, err := s.db.Query(`SELECT id, name, os, created FROM machines ORDER BY created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Machine{}
	for rows.Next() {
		var m Machine
		if err := rows.Scan(&m.ID, &m.Name, &m.OS, &m.Created); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Close closes the index.
func (s *Store) Close() error { return s.db.Close() }

var _ = strconv.Itoa // (used by callers that format ids)
