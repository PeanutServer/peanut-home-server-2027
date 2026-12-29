// Package schedule runs the Shell's backup fallback monitor (DESIGN D7).
//
// The nut's own OS scheduler (systemd timer / Task Scheduler / cron) is
// primary. The Shell keeps each nut's self-declared schedule as the
// secondary fallback record: each tick the monitor asks the store which
// nuts have lapsed a scheduled backup window (store.Overdue) and nudges
// each such nut once with a beacon backup frame, so a nut that missed its
// window (power cycle, clock skew, a scheduler that didn't fire) still
// gets a backup from the persistent `peanut watch` listener on that nut.
package schedule

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/peanut-hs/peanut/internal/store"
)

// Run monitors scheduled backups until stop closes. Every `every` it asks
// the store for overdue nuts and sends one nudge per nut per missed
// occurrence (it never re-nudges the same window). send delivers a nudge
// for the named nut with the given nonce (the daemon wraps it into a
// beacon backup frame and broadcasts it); now is injected for tests.
func Run(st *store.Store, send func(nut, nonce string), every time.Duration, now func() time.Time, stop <-chan struct{}) {
	// lastNudged[machineID] = the missed occurrence (unix) we already
	// nudged for, so a lapsed window is nudged exactly once.
	lastNudged := map[string]int64{}
	check(st, send, now(), lastNudged)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			check(st, send, now(), lastNudged)
		case <-stop:
			return
		}
	}
}

// check is one monitor tick: it nudges each overdue nut once per missed
// occurrence, recording what it has already nudged in lastNudged. Kept as
// its own function (not exported) so tests can drive it without a ticker.
func check(st *store.Store, send func(nut, nonce string), now time.Time, lastNudged map[string]int64) {
	overdue, err := st.Overdue(now)
	if err != nil {
		return
	}
	for id, missed := range overdue {
		if lastNudged[id] == missed {
			continue
		}
		name, _, err := st.Machine(id)
		if err != nil || name == "" {
			continue
		}
		send(name, nonce())
		lastNudged[id] = missed
	}
}

// nonce returns a short random token so a nudge delivered twice (UDP
// retransmit, a restarted listener re-receiving) is acted on only once.
func nonce() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing on a home box is nearly impossible; fall
		// back to a time-based token rather than dropping the nudge.
		return hex.EncodeToString([]byte(time.Now().String()))
	}
	return hex.EncodeToString(b[:])
}
