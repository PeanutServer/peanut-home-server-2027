package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
)

// Windows parity with the Linux packages. The deb/rpm enable a
// listener service + a daily backup timer at install time (postinst);
// the Windows client is a bare exe with no installer, so enrollment
// registers the two pieces itself via schtasks (present on every
// Windows from XP up):
//
//   - Peanut backup listener — at logon, runs `peanut watch`, so the
//     Shell's backup nudges are answered with no manual step.
//   - Peanut daily backup — daily at 03:00, runs `peanut backup` with
//     no directory, i.e. the Shell's configured scope (whole system
//     by default) — the same job peanut-backup.timer runs on Linux.
//
// Both are best-effort: a locked-down machine that refuses task
// creation still enrolls fine; the note tells the user to run
// `peanut watch` by hand. /f makes re-enrollment idempotent.

type autostartTask struct {
	name string
	args []string
}

// autostartTasks returns the schtasks argument lists for the two
// Windows tasks. Data, not execution, so it is testable on any OS.
func autostartTasks(exePath string) []autostartTask {
	tr := func(args string) string { return `"` + exePath + `" ` + args }
	return []autostartTask{
		{name: "Peanut backup listener", args: []string{
			"/create", "/tn", "Peanut backup listener",
			"/tr", tr("watch"),
			"/sc", "onlogon", "/f",
		}},
		{name: "Peanut daily backup", args: []string{
			"/create", "/tn", "Peanut daily backup",
			"/tr", tr("backup"),
			"/sc", "daily", "/st", "03:00", "/f",
		}},
	}
}

// registerAutostart wires the two scheduled tasks on Windows and
// returns the lines to tell the user. A no-op everywhere else — the
// Linux packages do this with systemd units in their postinst.
func registerAutostart() []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return []string{"note: could not determine the peanut.exe path — autostart not registered (run: peanut watch to listen for Shell nudges)"}
	}
	var notes []string
	for _, t := range autostartTasks(exe) {
		if err := exec.Command("schtasks", t.args...).Run(); err != nil {
			notes = append(notes, fmt.Sprintf(
				"note: could not register %q (%v) — run: peanut watch to listen for Shell nudges", t.name, err))
			break
		}
	}
	if len(notes) == 0 {
		notes = append(notes,
			"peanut will start at logon (listening for Shell backups) and back up every day at 03:00")
	}
	return notes
}
