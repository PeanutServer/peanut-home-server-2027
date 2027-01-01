package store

import "testing"

// TestBackupScopeMigrationOnOldDB reproduces the v0.5.13 deploy bug:
// an existing Shell's machines table predates the backup_scope
// column, and the migration must add it on reopen even when every
// other column (owner, cert_fp, ...) is already present. The first
// attempt nested the ALTER inside the owner check, so old DBs never
// got the column and every scope read failed with "no such machine"
// while fresh-DB tests stayed green.
func TestBackupScopeMigrationOnOldDB(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddMachine("m-old", "old-nut", "linux"); err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-v0.5.13 database: drop the column the way an old
	// database would lack it.
	if _, err := s.db.Exec(`ALTER TABLE machines DROP COLUMN backup_scope`); err != nil {
		t.Skipf("sqlite cannot drop column: %v", err)
	}
	s.Close()

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s2.Close() })

	// The migration must have restored the column.
	var n int
	if err := s2.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('machines') WHERE name='backup_scope'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatal("backup_scope column missing after reopen")
	}

	// And the scope API works on the migrated row: unconfigured means
	// the whole system, set/read round-trips, Machines() carries it.
	scope, err := s2.BackupScopeOf("m-old")
	if err != nil || scope != "" {
		t.Fatalf("BackupScopeOf = %q, %v", scope, err)
	}
	if err := s2.SetBackupScope("m-old", `{"mode":"paths","paths":["/home"]}`); err != nil {
		t.Fatal(err)
	}
	scope, err = s2.BackupScopeOf("m-old")
	if err != nil || scope != `{"mode":"paths","paths":["/home"]}` {
		t.Fatalf("roundtrip = %q, %v", scope, err)
	}
	machines, err := s2.Machines()
	if err != nil || len(machines) != 1 || machines[0].BackupScope != scope {
		t.Fatalf("Machines() = %+v, %v", machines, err)
	}
}
