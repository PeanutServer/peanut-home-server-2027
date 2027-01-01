package main

import "testing"

// TestAutostartTasks pins the Windows parity tasks (v0.5.14): the
// Linux packages enable a listener + daily timer via postinst; the
// bare exe must register the same two pieces via schtasks at enroll.
// Data-level assertions so they run on any OS.
func TestAutostartTasks(t *testing.T) {
	exe := `C:\Users\bob\Downloads\peanut.exe`
	tasks := autostartTasks(exe)
	if len(tasks) != 2 {
		t.Fatalf("want 2 scheduled tasks, got %d", len(tasks))
	}
	byName := map[string][]string{}
	for _, tk := range tasks {
		byName[tk.name] = tk.args
	}

	watch, okWatch := byName["Peanut backup listener"]
	backup, okBackup := byName["Peanut daily backup"]
	if !okWatch || !okBackup {
		t.Fatalf("missing tasks: listener=%v backup=%v", okWatch, okBackup)
	}

	// Listener: runs `watch` at logon, overwrite-safe.
	if !hasArgPair(watch, "/sc", "onlogon") ||
		!hasArgPair(watch, "/tr", `"`+exe+`" watch`) ||
		!hasArgValue(watch, "/f") {
		t.Fatalf("listener task args wrong: %v", watch)
	}

	// Daily backup: runs scope-aware `backup` (NO directory - the
	// Shell's configured scope decides) at 03:00, overwrite-safe.
	if !hasArgPair(backup, "/sc", "daily") ||
		!hasArgPair(backup, "/st", "03:00") ||
		!hasArgPair(backup, "/tr", `"`+exe+`" backup`) ||
		!hasArgValue(backup, "/f") {
		t.Fatalf("backup task args wrong: %v", backup)
	}

	// Exe path with spaces must survive: /tr quotes the whole path.
	for _, tk := range autostartTasks(`C:\Program Files\peanut\peanut.exe`) {
		tr := argValue(tk.args, "/tr")
		if tr == "" || tr[0] != '"' {
			t.Fatalf("spaced exe path not quoted in /tr for %s: %q", tk.name, tr)
		}
	}
}

func hasArgPair(args []string, flag, want string) bool {
	return argValue(args, flag) == want
}

func hasArgValue(args []string, v string) bool {
	for _, a := range args {
		if a == v {
			return true
		}
	}
	return false
}

func argValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}
