package schedule

import (
	"regexp"
	"testing"
	"time"

	"github.com/peanut-hs/peanut/internal/store"
)

// testNow is a fixed 2026-12-29 10:30:00 UTC - well past a 09:00 window.
var testNow = time.Date(2026, 12, 29, 10, 30, 0, 0, time.UTC)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func addMachine(t *testing.T, st *store.Store, id, name, os string) {
	t.Helper()
	if err := st.AddMachine(id, name, os); err != nil {
		t.Fatalf("AddMachine(%s): %v", id, err)
	}
}

// The monitor nudges exactly the nuts whose scheduled backup window has
// lapsed: a never-backed-up scheduled nut and an overdue-but-stale nut are
// both nudged; a nut that backed up after the window, and a nut with no
// schedule, are not.
func TestCheckNudgesOnlyOverdueMachines(t *testing.T) {
	st := newTestStore(t)

	// Overdue, never backed up -> nudged.
	addMachine(t, st, "id-laptop", "laptop", "linux")
	if err := st.SetSchedule("id-laptop", "09:00"); err != nil {
		t.Fatal(err)
	}

	// Backed up after the window (09:30 > 09:00) -> not overdue.
	addMachine(t, st, "id-desktop", "desktop", "linux")
	if err := st.SetSchedule("id-desktop", "09:00"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetLastBackup("id-desktop", time.Date(2026, 12, 29, 9, 30, 0, 0, time.UTC).Unix()); err != nil {
		t.Fatal(err)
	}

	// No schedule -> never judged overdue.
	addMachine(t, st, "id-phone", "phone", "ios")

	// Overdue (last backup 40 days ago) -> nudged.
	addMachine(t, st, "id-ancient", "ancient", "linux")
	if err := st.SetSchedule("id-ancient", "09:00"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetLastBackup("id-ancient", testNow.AddDate(0, 0, -40).Unix()); err != nil {
		t.Fatal(err)
	}

	lastNudged := map[string]int64{}
	var got map[string]int
	send := func(nut, nonce string) { gotCount(nut, &got) }
	got = map[string]int{}
	check(st, send, testNow, lastNudged)

	if len(got) != 2 {
		t.Fatalf("expected 2 nudged nuts, got %d: %v", len(got), got)
	}
	if got["laptop"] != 1 || got["ancient"] != 1 {
		t.Fatalf("expected laptop and ancient to be nudged once each, got %v", got)
	}
	if got["desktop"] != 0 || got["phone"] != 0 {
		t.Fatalf("desktop/phone should not be nudged, got %v", got)
	}
}

// The same missed window is nudged once (dedup by lastNudged); a later
// missed window (a new occurrence) is nudged again.
func TestCheckDedupsSameWindow(t *testing.T) {
	st := newTestStore(t)
	addMachine(t, st, "id-a", "a", "linux")
	if err := st.SetSchedule("id-a", "09:00"); err != nil {
		t.Fatal(err)
	}

	lastNudged := map[string]int64{}
	var count int
	send := func(nut, nonce string) { count++ }

	check(st, send, testNow, lastNudged)
	if count != 1 {
		t.Fatalf("first tick: expected 1 nudge, got %d", count)
	}
	// Same window on the next tick -> already nudged, no re-nudge.
	check(st, send, testNow, lastNudged)
	if count != 1 {
		t.Fatalf("second tick: expected no new nudge (dedup), count=%d", count)
	}
	// A later missed window -> new occurrence -> nudged again.
	next := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	check(st, send, next, lastNudged)
	if count != 2 {
		t.Fatalf("next day: expected a new nudge, count=%d", count)
	}
}

// nonce is a short random token: 16 hex chars, and (over many draws) unique
// enough that a retransmitted nudge frame is recognised as a duplicate.
func TestNonceIsUniqueToken(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{16}$`)
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		n := nonce()
		if !re.MatchString(n) {
			t.Fatalf("nonce %q is not 16 lowercase hex chars", n)
		}
		if seen[n] {
			t.Fatalf("nonce collision after %d draws: %q", i, n)
		}
		seen[n] = true
	}
}

func gotCount(nut string, got *map[string]int) { (*got)[nut]++ }
