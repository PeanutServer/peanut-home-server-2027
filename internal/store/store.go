package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/peanut-hs/peanut/internal/crypto"
	"github.com/peanut-hs/peanut/internal/fsinfo"
	_ "modernc.org/sqlite"
)

const (
	// ObjectSize is the nominal chunk size for backed-up file data (Phase 3
	// chunking). The object store itself is size-agnostic: any blob hashes
	// to its own id.
	ObjectSize = 4 << 20 // 4 MiB

	// StaleDays: a nut with no new backup for this many days is "stale" -
	// the tray shows the rotten black peanut (no new backups = the nut is
	// going bad).
	StaleDays = 30

	// OverdueGrace: once a nut's scheduled backup time has passed by this
	// much with no new backup, the Shell considers it overdue and nudges
	// it (DESIGN D7 fallback). 5 minutes covers clock skew and a slow
	// backup that is still in progress.
	OverdueGrace = 5 * time.Minute
)

// ErrNoPool: Put while the pool is BLANK (fresh install, wizard pending).
var ErrNoPool = errors.New("storage pool not set yet - finish setup in the web UI")

// ErrPoolFull: Put while every drive in the pool is at its limit - the
// backup is refused (nothing is silently dropped) and the dashboard
// raises the storage alert. Raise a drive's limit or add a drive in
// Settings to keep backing up.
var ErrPoolFull = errors.New("storage pool full: every drive is at its limit - raise a limit or add a drive in Settings")

// Drive is one drive of the storage pool: objects live under
// <Path>/store and LimitGB caps how much of the drive peanut may use
// for backups (0 = MAX: the whole drive).
type Drive struct {
	Path    string
	LimitGB int64
}

type Store struct {
	db          *sql.DB
	home        string  // index + scratch (always local: <data_dir>)
	drives      []Drive // the pool: objects are spread across drives
	fs          fsinfo.Info
	journalMode string
	key         []byte // master key for at-rest object encryption (D9)
}

// Open opens the pre-split single-directory layout: index and objects
// both under dataDir (pool == home).
func Open(dataDir string) (*Store, error) {
	return OpenWith(dataDir, dataDir, "")
}

// OpenWith opens the index under home and the object store under a
// single pool drive (MAX limit). pool == "" means BLANK: the index
// works and Put returns ErrNoPool until SetDrives (the web wizard).
// journalOverride: "" = auto-detect.
func OpenWith(home, pool, journalOverride string) (*Store, error) {
	var drives []Drive
	if pool != "" {
		drives = []Drive{{Path: pool}}
	}
	return OpenWithDrives(home, drives, journalOverride)
}

// OpenWithDrives opens the index under home and the object store across
// the pool's drives (spread placement with per-drive limits). drives ==
// nil means BLANK: the index works and Put returns ErrNoPool until
// SetDrives (the web wizard). journalOverride: "" = auto-detect.
func OpenWithDrives(home string, drives []Drive, journalOverride string) (*Store, error) {
	homeAbs, err := filepath.Abs(home)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(homeAbs, "work"), 0o755); err != nil {
		return nil, err
	}
	for i := range drives {
		abs, err := filepath.Abs(drives[i].Path)
		if err != nil {
			return nil, err
		}
		drives[i].Path = abs
		if err := os.MkdirAll(driveRoot(abs), 0o755); err != nil {
			return nil, err
		}
	}
	s := &Store{home: homeAbs, drives: drives}
	key, err := crypto.LoadOrCreate(filepath.Join(homeAbs, "master.key"))
	if err != nil {
		return nil, err
	}
	s.key = key
	db, err := sql.Open("sqlite", filepath.Join(homeAbs, "meta.sqlite"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // sqlite: single writer
	s.db = db
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrateSchema(); err != nil {
		db.Close()
		return nil, err
	}
	// Legacy objects (single-pool layout, no drive recorded) live on
	// the first pool drive - that is where they were written.
	if len(drives) > 0 {
		if _, err := s.db.Exec(`UPDATE objects SET drive=? WHERE drive=''`, drives[0].Path); err != nil {
			db.Close()
			return nil, err
		}
	}
	// The index journal follows the HOME filesystem (where meta.sqlite
	// lives); FS() reports the POOL filesystem (where backups live).
	homeFS, _ := fsinfo.Detect(homeAbs)
	mode := fsinfo.JournalModeFor(homeFS.FSType)
	if journalOverride != "" {
		mode = strings.ToUpper(journalOverride)
	}
	if _, err := db.Exec("PRAGMA journal_mode=" + mode); err != nil {
		db.Close()
		return nil, err
	}
	s.fs, _ = fsinfo.Detect(s.root())
	s.db = db
	s.journalMode = mode
	return s, nil
}

// SetPool points the object store at a single pool drive (MAX limit;
// the wizard, or the dashboard's "change pool" setting). The index
// stays in home.
func (s *Store) SetPool(pool string) error {
	return s.SetDrives([]Drive{{Path: pool}})
}

// SetDrives replaces the pool's drives (Settings drive management).
// Objects keep the drive recorded for them in the index; objects on a
// drive removed here stay on disk and become reachable again when the
// same path is added back. The index always stays in home.
func (s *Store) SetDrives(drives []Drive) error {
	for i := range drives {
		abs, err := filepath.Abs(drives[i].Path)
		if err != nil {
			return err
		}
		drives[i].Path = abs
		if err := os.MkdirAll(driveRoot(abs), 0o755); err != nil {
			return err
		}
	}
	s.drives = drives
	s.fs, _ = fsinfo.Detect(s.root())
	return nil
}

// PoolSet reports whether the pool has at least one drive.
func (s *Store) PoolSet() bool { return len(s.drives) > 0 }

// Drives returns a copy of the pool's drives.
func (s *Store) Drives() []Drive {
	out := make([]Drive, len(s.drives))
	copy(out, s.drives)
	return out
}

// driveRoot is where a drive's objects live.
func driveRoot(path string) string { return filepath.Join(path, "store") }

// root is the first drive's object root, or the home fallback before a
// pool is set. Used for filesystem detection and legacy paths.
func (s *Store) root() string {
	if len(s.drives) > 0 {
		return driveRoot(s.drives[0].Path)
	}
	return filepath.Join(s.home, "store")
}

// FS reports the detected underlying filesystem of the storage pool and
// the SQLite journal mode in use (storage independence, D6: the store is
// a POSIX path, so the pool may be local disk, a network share, USB
// media, or a VM shared folder).
func (s *Store) FS() (fsinfo.Info, string) { return s.fs, s.journalMode }

// migrateSchema upgrades old indexes in place (pre-0.2 machine indexes
// have no last_backup column).
func (s *Store) migrateSchema() error {
	rows, err := s.db.Query(`PRAGMA table_info(machines)`)
	if err != nil {
		return err
	}
	hasLast := false
	hasToken := false
	hasSched := false
	hasCertFP := false
	hasOwner := false
	hasScope := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "last_backup" {
			hasLast = true
		}
		if name == "token" {
			hasToken = true
		}
		if name == "schedule" {
			hasSched = true
		}
		if name == "cert_fp" {
			hasCertFP = true
		}
		if name == "owner" {
			hasOwner = true
		}
		if name == "backup_scope" {
			hasScope = true
		}
	}
	rows.Close()
	if !hasLast {
		if _, err := s.db.Exec(`ALTER TABLE machines ADD COLUMN last_backup INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if !hasToken {
		if _, err := s.db.Exec(`ALTER TABLE machines ADD COLUMN token TEXT`); err != nil {
			return err
		}
	}
	if !hasSched {
		if _, err := s.db.Exec(`ALTER TABLE machines ADD COLUMN schedule TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !hasCertFP {
		// D9: fingerprint (hex sha256 of DER) of the client certificate
		// this machine presents on mTLS. Cert-first identity; empty =
		// token grace (pre-cert clients keep working until re-enroll).
		if _, err := s.db.Exec(`ALTER TABLE machines ADD COLUMN cert_fp TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !hasOwner {
		// D8: the user this nut belongs to (""). Every nut has an owner;
		// "" just means not assigned yet.
		if _, err := s.db.Exec(`ALTER TABLE machines ADD COLUMN owner TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !hasScope {
		// Backup scope (v0.5.13): JSON describing what this nut backs
		// up - "" (unconfigured) means the whole system, the general
		// case; {"mode":"paths","paths":[...]} narrows it to specific
		// folders/files chosen in the Shell's "configure backup".
		if _, err := s.db.Exec(`ALTER TABLE machines ADD COLUMN backup_scope TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	// objects.drive records which pool drive holds each object (the
	// multi-drive pool). Pre-multi-drive indexes lack the column.
	orows, err := s.db.Query(`PRAGMA table_info(objects)`)
	if err != nil {
		return err
	}
	hasDrive := false
	for orows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := orows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			orows.Close()
			return err
		}
		if name == "drive" {
			hasDrive = true
		}
	}
	orows.Close()
	if !hasDrive {
		if _, err := s.db.Exec(`ALTER TABLE objects ADD COLUMN drive TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

var schema = `
CREATE TABLE IF NOT EXISTS objects (
  id      TEXT PRIMARY KEY,
  size    INTEGER NOT NULL,
  created INTEGER NOT NULL,
  drive   TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS users (
  id       TEXT PRIMARY KEY,
  username TEXT UNIQUE NOT NULL,
  passhash TEXT NOT NULL,
  role     TEXT NOT NULL,
  created  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS machines (
  id          TEXT PRIMARY KEY,
  name        TEXT NOT NULL,
  os          TEXT NOT NULL,
  created     INTEGER NOT NULL,
  last_backup INTEGER NOT NULL DEFAULT 0,
  token       TEXT,
  schedule    TEXT NOT NULL DEFAULT '',
  owner       TEXT NOT NULL DEFAULT '',
  backup_scope TEXT NOT NULL DEFAULT ''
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

// Put stores the blob, returning its content id. Identical content from
// any machine resolves to the same id and a single on-disk copy (global
// dedup). A BLANK pool (fresh install) rejects new data with ErrNoPool;
// a pool where every drive is at its limit rejects with ErrPoolFull.
// The object is placed on one drive of the pool (spread placement,
// per-drive limits); the index records which drive holds it.
func (s *Store) Put(data []byte) (string, error) {
	id := ID(data)
	if _, ok := s.findObject(id); ok {
		return id, nil // already present: dedup hit
	}
	if !s.PoolSet() {
		return "", ErrNoPool
	}
	d, err := s.placeDrive(id, int64(len(data)))
	if err != nil {
		return "", err
	}
	p := objectPath(driveRoot(d.Path), id)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	tmp := p + ".tmp"
	enc, err := crypto.Encrypt(data, s.key)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(tmp, enc, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return "", err
	}
	_, err = s.db.Exec(`INSERT OR IGNORE INTO objects(id, size, created, drive) VALUES(?,?,?,?)`,
		id, len(data), time.Now().Unix(), d.Path)
	return id, err
}

// placeDrive picks the drive for a new object. Drives are ordered by a
// hash of the object id, so content spreads across the pool instead of
// filling one drive at a time (the same content always aims at the
// same drive); the first drive in that order with room takes it.
func (s *Store) placeDrive(id string, size int64) (Drive, error) {
	type cand struct {
		d Drive
		h uint64
	}
	cands := make([]cand, 0, len(s.drives))
	for _, d := range s.drives {
		sum := sha256.Sum256([]byte(id + "\x00" + d.Path))
		cands = append(cands, cand{d, binary.BigEndian.Uint64(sum[:8])})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].h < cands[j].h })
	for _, c := range cands {
		room, err := s.driveHasRoom(c.d, size)
		if err != nil {
			return Drive{}, err
		}
		if room {
			return c.d, nil
		}
	}
	return Drive{}, ErrPoolFull
}

// driveHasRoom reports whether a drive can take size more bytes: within
// its limit (when set) and with physical free space to spare.
func (s *Store) driveHasRoom(d Drive, size int64) (bool, error) {
	if d.LimitGB > 0 {
		used, err := s.driveUsed(d.Path)
		if err != nil {
			return false, err
		}
		if used+size > d.LimitGB<<30 {
			return false, nil
		}
	}
	free, _, ok := fsFreeTotal(d.Path)
	if ok && free <= size {
		return false, nil
	}
	return true, nil
}

// driveUsed is the bytes of peanut objects recorded on a drive.
func (s *Store) driveUsed(path string) (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COALESCE(SUM(size),0) FROM objects WHERE drive=?`, path).Scan(&n)
	return n, err
}

// DriveStat is one pool drive's status: what peanut holds on it, its
// limit, and the filesystem's physical free/total. Online=false when
// the drive is not currently mounted/visible.
type DriveStat struct {
	Path      string `json:"path"`
	LimitGB   int64  `json:"limit_gb"`
	UsedBytes int64  `json:"used_bytes"`
	FSFree    int64  `json:"fs_free"`
	FSTotal   int64  `json:"fs_total"`
	Online    bool   `json:"online"`
}

// DriveStats reports every pool drive with its usage and filesystem
// status (the dashboard's drive list and capacity bar).
func (s *Store) DriveStats() []DriveStat {
	out := make([]DriveStat, 0, len(s.drives))
	for _, d := range s.drives {
		st := DriveStat{Path: d.Path, LimitGB: d.LimitGB}
		st.UsedBytes, _ = s.driveUsed(d.Path)
		free, total, ok := fsFreeTotal(d.Path)
		if ok {
			st.FSFree = free
			st.FSTotal = total
			st.Online = true
		}
		out = append(out, st)
	}
	return out
}

// Get returns the blob for id, on whichever pool drive holds it.
func (s *Store) Get(id string) ([]byte, error) {
	root, ok := s.findObject(id)
	if !ok {
		return nil, fmt.Errorf("object %s: %w", id, os.ErrNotExist)
	}
	raw, err := os.ReadFile(objectPath(root, id))
	if err != nil {
		return nil, err
	}
	return crypto.Decrypt(raw, s.key)
}

// Has reports whether the object exists on disk (on any pool drive).
func (s *Store) Has(id string) bool {
	_, ok := s.findObject(id)
	return ok
}

// findObject locates the drive root holding the object: the drive the
// index recorded first, then the rest of the pool (an object whose
// recorded drive went away is still found while that drive is back).
func (s *Store) findObject(id string) (string, bool) {
	recorded := ""
	s.db.QueryRow(`SELECT COALESCE(drive,'') FROM objects WHERE id=?`, id).Scan(&recorded)
	for _, root := range s.objectRoots(recorded) {
		if _, err := os.Stat(objectPath(root, id)); err == nil {
			return root, true
		}
	}
	return "", false
}

// objectRoots lists the pool's drive roots, the recorded drive (if
// any) first.
func (s *Store) objectRoots(recorded string) []string {
	out := make([]string, 0, len(s.drives)+1)
	seen := map[string]bool{}
	if recorded != "" {
		out = append(out, driveRoot(recorded))
		seen[recorded] = true
	}
	for _, d := range s.drives {
		if !seen[d.Path] {
			out = append(out, driveRoot(d.Path))
			seen[d.Path] = true
		}
	}
	return out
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

// SetMachineToken stores the nut's bearer token (issued at enroll).
// Object and file endpoints authenticate the nut with it.
func (s *Store) SetMachineToken(id, tok string) error {
	_, err := s.db.Exec(`UPDATE machines SET token=? WHERE id=?`, tok, id)
	return err
}

// MachineToken returns the machine's bearer token and whether the machine
// exists at all. An existing machine with an empty token is a legacy
// pre-token row: there is nothing to prove ownership with, so the enroll
// gate treats it as new (and the re-enroll adopts it into the token world).
func (s *Store) MachineToken(id string) (token string, exists bool, err error) {
	err = s.db.QueryRow(`SELECT COALESCE(token, '') FROM machines WHERE id=?`, id).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return token, err == nil, err
}

// SetMachineOS refreshes a machine's recorded OS (used on re-enroll).
func (s *Store) SetMachineOS(id, os string) error {
	_, err := s.db.Exec(`UPDATE machines SET os=? WHERE id=?`, os, id)
	return err
}

// MachineByToken resolves a nut bearer token to its machine id.
func (s *Store) MachineByToken(tok string) (string, error) {
	var id string
	err := s.db.QueryRow(`SELECT id FROM machines WHERE token=?`, tok).Scan(&id)
	return id, err
}

// SetMachineCertFP records the fingerprint (hex sha256 of the DER cert)
// of the client certificate a machine presents on mTLS (D9). Issued at
// enroll whenever the client sends a CSR; re-enroll rotates it.
func (s *Store) SetMachineCertFP(id, fp string) error {
	_, err := s.db.Exec(`UPDATE machines SET cert_fp=? WHERE id=?`, fp, id)
	return err
}

// MachineByCertFP resolves a client certificate fingerprint to its
// machine id (D9 cert-first identity). Returns "" when unknown.
func (s *Store) MachineByCertFP(fp string) (string, error) {
	var id string
	err := s.db.QueryRow(`SELECT id FROM machines WHERE cert_fp=? AND cert_fp<>''`, fp).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// SetLastBackup stamps the machine's last successful backup (unix).
func (s *Store) SetLastBackup(id string, ts int64) error {
	_, err := s.db.Exec(`UPDATE machines SET last_backup=? WHERE id=?`, ts, id)
	return err
}

// LastBackup returns the machine's last successful backup (unix); 0 =
// never backed up.
func (s *Store) LastBackup(id string) (int64, error) {
	var ts int64
	err := s.db.QueryRow(`SELECT last_backup FROM machines WHERE id=?`, id).Scan(&ts)
	return ts, err
}

// SetSchedule stores the nut's self-declared backup schedule (free form:
// a time like "10:00" or a cron expression). The Shell keeps it as the
// fallback record; the nut's own OS scheduler is primary (DESIGN D7).
func (s *Store) SetSchedule(id, schedule string) error {
	_, err := s.db.Exec(`UPDATE machines SET schedule=? WHERE id=?`, schedule, id)
	return err
}

// IsStale reports whether a last-backup timestamp is older than
// StaleDays (the tray's rotten-peanut threshold). A machine that never
// backed up (0) is not stale yet.
func IsStale(lastBackup int64, now time.Time) bool {
	if lastBackup == 0 {
		return false
	}
	return now.Sub(time.Unix(lastBackup, 0)) > StaleDays*24*time.Hour
}

var scheduleRe = regexp.MustCompile(`(\d{1,2}):(\d{2})`)

// parseSchedule extracts an HH:MM clock time from a free-form schedule
// string (e.g. "10:00", "back up at 02:30 daily"). It returns the first
// plausible HH:MM (hour 0-23, minute 0-59) or ok=false if none.
func parseSchedule(s string) (int, int, bool) {
	m := scheduleRe.FindStringSubmatch(s)
	if m == nil {
		return 0, 0, false
	}
	h, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	if h > 23 || min > 59 {
		return 0, 0, false
	}
	return h, min, true
}

// lastScheduled returns the most recent occurrence of the schedule's HH:MM
// time at or before now (in now's location), or ok=false if the schedule
// can't be parsed into a clock time.
func lastScheduled(schedule string, now time.Time) (time.Time, bool) {
	h, min, ok := parseSchedule(schedule)
	if !ok {
		return time.Time{}, false
	}
	t := time.Date(now.Year(), now.Month(), now.Day(), h, min, 0, 0, now.Location())
	if t.After(now) {
		t = t.AddDate(0, 0, -1)
	}
	return t, true
}

// IsOverdue reports whether a machine with the given schedule has a missed
// backup window: the most recent scheduled time is at least OverdueGrace
// past and there is no backup at or after it. A machine that never backed
// up (0) is overdue once its window has lapsed. Unparseable schedules are
// never overdue (the Shell can't judge them).
func IsOverdue(schedule string, lastBackup int64, now time.Time) bool {
	sched, ok := lastScheduled(schedule, now)
	if !ok || now.Sub(sched) < OverdueGrace {
		return false
	}
	if lastBackup == 0 {
		return true
	}
	return time.Unix(lastBackup, 0).Before(sched)
}

// Overdue returns, for each machine whose scheduled backup window has
// lapsed without a new backup, the machine ID mapped to the unix time of
// the scheduled occurrence it missed. The Shell's fallback monitor (DESIGN
// D7) reads this and nudges each such machine once.
func (s *Store) Overdue(now time.Time) (map[string]int64, error) {
	machines, err := s.Machines()
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, m := range machines {
		if IsOverdue(m.Schedule, m.LastBackup, now) {
			sched, _ := lastScheduled(m.Schedule, now)
			out[m.ID] = sched.Unix()
		}
	}
	return out, nil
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

// FileID is the stable identity of a backed-up file: machine + path.
// Re-backing up the same path replaces the same index row (latest state).
func FileID(machine, path string) string {
	sum := sha256.Sum256([]byte(machine + "\x00" + path))
	return "f-" + hex.EncodeToString(sum[:])[:24]
}

// File is an indexed backed-up file: its ordered object list.
type File struct {
	ID      string   `json:"id"`
	Machine string   `json:"machine"`
	Path    string   `json:"path"`
	Mtime   int64    `json:"mtime"`
	Size    int64    `json:"size"`
	Objects []string `json:"objects"`
}

// FileRecord returns the latest indexed state of a file on a machine
// (restore reads it, then fetches each object by id).
func (s *Store) FileRecord(machine, path string) (File, error) {
	var f File
	var objs string
	err := s.db.QueryRow(`SELECT id, machine, path, mtime, size, objects FROM files
		WHERE machine=? AND path=?`, machine, path).Scan(
		&f.ID, &f.Machine, &f.Path, &f.Mtime, &f.Size, &objs)
	if err != nil {
		return f, err
	}
	f.Objects = strings.Split(objs, ",")
	return f, nil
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
	ID         string
	Name       string
	OS         string
	Created    int64
	LastBackup int64
	Schedule   string
	CertFP     string
	Owner      string // user id this nut belongs to ("" = unassigned, D8)
	BackupScope string // JSON scope doc; "" = unconfigured (whole system)
}

// Machines lists registered machines (oldest first).
func (s *Store) Machines() ([]Machine, error) {
	rows, err := s.db.Query(`SELECT id, name, os, created, last_backup, schedule, COALESCE(cert_fp,''), COALESCE(owner,''), COALESCE(backup_scope,'') FROM machines ORDER BY created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Machine{}
	for rows.Next() {
		var m Machine
		if err := rows.Scan(&m.ID, &m.Name, &m.OS, &m.Created, &m.LastBackup, &m.Schedule, &m.CertFP, &m.Owner, &m.BackupScope); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SetBackupScope stores a nut's backup scope JSON ("" = unconfigured,
// which means the nut backs up the whole system by default).
func (s *Store) SetBackupScope(id, scope string) error {
	_, err := s.db.Exec(`UPDATE machines SET backup_scope=? WHERE id=?`, scope, id)
	return err
}

// BackupScopeOf returns a nut's stored backup scope JSON ("" = none).
func (s *Store) BackupScopeOf(id string) (string, error) {
	var scope string
	err := s.db.QueryRow(`SELECT COALESCE(backup_scope,'') FROM machines WHERE id=?`, id).Scan(&scope)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("no such machine %q", id)
	}
	return scope, err
}

// ---- D8: multi-user accounts, ownership, cascades, GC ----

// Roles (D8). The users table replaces the single config admin;
// config.AdminUser/AdminHash migrate into the first admin row on
// upgrade (see api.migrateAdminFromConfig).
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// ErrUsernameTaken: CreateUser or SetUsername collided with an existing
// username (the users.username column is UNIQUE).
var ErrUsernameTaken = errors.New("username already taken")

// User is a Shell account (D8): an admin or a user.
type User struct {
	ID       string
	Username string
	PassHash string
	Role     string
	Created  int64
}

// GCResult reports what a garbage-collection pass freed.
type GCResult struct {
	Objects int
	Bytes   int64
}

const userCols = "id, username, passhash, role, created"

// CreateUser inserts an account and returns its id ("u-..."). A
// username collision returns ErrUsernameTaken.
func (s *Store) CreateUser(username, passhash, role string) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := "u-" + hex.EncodeToString(b)
	_, err := s.db.Exec(`INSERT INTO users(`+userCols+`) VALUES(?,?,?,?,?)`,
		id, username, passhash, role, time.Now().Unix())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return "", ErrUsernameTaken
	}
	return id, err
}

// GetUserByUsername resolves a login username to its account.
func (s *Store) GetUserByUsername(username string) (User, error) {
	var u User
	err := s.db.QueryRow(`SELECT `+userCols+` FROM users WHERE username=?`,
		username).Scan(&u.ID, &u.Username, &u.PassHash, &u.Role, &u.Created)
	return u, err
}

// GetUser resolves an account id.
func (s *Store) GetUser(id string) (User, error) {
	var u User
	err := s.db.QueryRow(`SELECT `+userCols+` FROM users WHERE id=?`,
		id).Scan(&u.ID, &u.Username, &u.PassHash, &u.Role, &u.Created)
	return u, err
}

// ListUsers lists accounts (oldest first).
func (s *Store) ListUsers() ([]User, error) {
	rows, err := s.db.Query(`SELECT ` + userCols + ` FROM users ORDER BY created, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.PassHash, &u.Role, &u.Created); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// UserCount counts accounts (0 = nobody has finished setup yet).
func (s *Store) UserCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// RoleCount counts the accounts holding one role. The last-admin guard
// uses it: an admin may not demote or delete the last admin.
func (s *Store) RoleCount(role string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE role=?`, role).Scan(&n)
	return n, err
}

// SetUserPasshash resets an account's password.
func (s *Store) SetUserPasshash(id, passhash string) error {
	_, err := s.db.Exec(`UPDATE users SET passhash=? WHERE id=?`, passhash, id)
	return err
}

// SetUserRole changes an account's role (admin|user).
func (s *Store) SetUserRole(id, role string) error {
	_, err := s.db.Exec(`UPDATE users SET role=? WHERE id=?`, role, id)
	return err
}

// SetUsername renames an account; ErrUsernameTaken on collision.
func (s *Store) SetUsername(id, username string) error {
	_, err := s.db.Exec(`UPDATE users SET username=? WHERE id=?`, username, id)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return ErrUsernameTaken
	}
	return err
}

// SetMachineOwner assigns a nut to a user ("" = unassigned).
func (s *Store) SetMachineOwner(machineID, userID string) error {
	_, err := s.db.Exec(`UPDATE machines SET owner=? WHERE id=?`, userID, machineID)
	return err
}

// SetMachineName renames a nut.
// MachineOwner returns the owner id of a nut ("" when unassigned).
func (s *Store) MachineOwner(id string) (string, error) {
	var owner string
	if err := s.db.QueryRow(`SELECT owner FROM machines WHERE id=?`, id).Scan(&owner); err != nil {
		return "", err
	}
	return owner, nil
}

func (s *Store) SetMachineName(id, name string) error {
	_, err := s.db.Exec(`UPDATE machines SET name=? WHERE id=?`, name, id)
	return err
}

// MachinesByOwner lists the machines owned by a user.
func (s *Store) MachinesByOwner(userID string) ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM machines WHERE owner=?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// DeleteUser cascades (D8): the user's nuts go, then each nut's
// file-index rows, then GC frees any object no remaining file
// references. Returns what GC freed.
func (s *Store) DeleteUser(id string) (GCResult, error) {
	var res GCResult
	ids, err := s.MachinesByOwner(id)
	if err != nil {
		return res, err
	}
	for _, m := range ids {
		if _, err := s.db.Exec(`DELETE FROM files WHERE machine=?`, m); err != nil {
			return res, err
		}
		if _, err := s.db.Exec(`DELETE FROM machines WHERE id=?`, m); err != nil {
			return res, err
		}
	}
	if _, err := s.db.Exec(`DELETE FROM users WHERE id=?`, id); err != nil {
		return res, err
	}
	return s.GC()
}

// DeleteMachine cascades (D8): the nut's file-index rows go, then GC
// frees any object no remaining file references — a chunk another nut
// still references survives. Returns what GC freed.
func (s *Store) DeleteMachine(id string) (GCResult, error) {
	var res GCResult
	if _, err := s.db.Exec(`DELETE FROM files WHERE machine=?`, id); err != nil {
		return res, err
	}
	if _, err := s.db.Exec(`DELETE FROM machines WHERE id=?`, id); err != nil {
		return res, err
	}
	return s.GC()
}

// GC refcounts every object against the file index and deletes the
// object rows + pool files that no file references anymore (D8). This
// is what makes the delete cascades above actually free space: objects
// are content-addressed and shared between machines, so an object only
// dies when the LAST file referencing it is gone. It is load-bearing,
// not an optimization — objects are otherwise never deleted.
//
// A pool file that fails to delete keeps its index row so a later GC
// pass retries (self-healing); an already-absent file is not an error.
func (s *Store) GC() (GCResult, error) {
	var res GCResult
	rows, err := s.db.Query(`SELECT objects FROM files`)
	if err != nil {
		return res, err
	}
	referenced := map[string]bool{}
	for rows.Next() {
		var objs string
		if err := rows.Scan(&objs); err != nil {
			rows.Close()
			return res, err
		}
		for _, id := range strings.Split(objs, ",") {
			if id != "" {
				referenced[id] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return res, err
	}
	rows.Close()

	orows, err := s.db.Query(`SELECT id, size, COALESCE(drive,'') FROM objects`)
	if err != nil {
		return res, err
	}
	// Collect the unreferenced objects FIRST, then close the rows
	// before deleting: the db pool is single-connection
	// (SetMaxOpenConns(1)), so an Exec while orows is still open
	// would wait on the very connection the open rows holds —
	// deadlock. (Found by the D8 cascade tests.)
	type orphan struct {
		id    string
		size  int64
		drive string
	}
	var orphans []orphan
	for orows.Next() {
		var o orphan
		if err := orows.Scan(&o.id, &o.size, &o.drive); err != nil {
			orows.Close()
			return res, err
		}
		if !referenced[o.id] {
			orphans = append(orphans, o)
		}
	}
	if err := orows.Err(); err != nil {
		orows.Close()
		return res, err
	}
	orows.Close()

	for _, o := range orphans {
		stuck := false
		for _, root := range s.objectRoots(o.drive) {
			err := os.Remove(objectPath(root, o.id))
			if err == nil {
				os.Remove(filepath.Dir(objectPath(root, o.id))) // tidy the fanout dir if now empty
				break
			}
			if !os.IsNotExist(err) {
				stuck = true // a real error: keep the row, a later GC retries
				break
			}
		}
		if stuck {
			continue
		}
		// gone (deleted just now) or already absent on every drive:
		// drop the row.
		if _, err := s.db.Exec(`DELETE FROM objects WHERE id=?`, o.id); err != nil {
			return res, err
		}
		res.Objects++
		res.Bytes += o.size
	}
	return res, nil
}

// Close closes the index.
func (s *Store) Close() error { return s.db.Close() }

var _ = strconv.Itoa // (used by callers that format ids)
