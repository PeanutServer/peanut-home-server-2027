package store

import (
	"strings"
	"testing"
)

// TestJournalModeMatchesUnderlyingFS verifies the auto-detected journal
// mode is actually applied to the open index (storage independence, D6).
func TestJournalModeMatchesUnderlyingFS(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, mode := s.FS()
	var actual string
	if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&actual); err != nil {
		t.Fatal(err)
	}
	if strings.ToUpper(actual) != mode {
		t.Errorf("reported %s, PRAGMA says %s", mode, actual)
	}
}
