package main

// Backup scopes (v0.5.13): what this nut backs up. The general case is
// the WHOLE SYSTEM; an admin can narrow a nut to specific folders or
// files in the Shell ("configure backup"). The Shell is the source of
// truth: the nut fetches its scope before every backup, so a change in
// the dashboard takes effect on the next nudge or scheduled run —
// without reinstalling or restarting anything.
//
// Precedence: an explicit directory argument (a human at the keyboard)
// always wins; otherwise the Shell's configuration; with no
// configuration, the whole system.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// backupScope is what this nut backs up. Mode is "whole" (the entire
// system) or "paths" (an explicit list). Excludes carries the Shell's
// own pool paths so a co-located nut never backs its backups into
// themselves.
type backupScope struct {
	Mode     string   `json:"mode"`
	Paths    []string `json:"paths,omitempty"`
	Excludes []string `json:"excludes,omitempty"`
}

// fetchScope asks the Shell what this nut should back up. ok=false
// means the Shell could not answer (an old Shell without the endpoint,
// or a network problem): callers fall back to their defaults.
func fetchScope(client *http.Client, server, token string) (backupScope, bool) {
	resp, err := authed(client, http.MethodGet, strings.TrimSuffix(server, "/")+"/api/machines/config", token, "", nil)
	if err != nil {
		return backupScope{Mode: "whole"}, false
	}
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return backupScope{Mode: "whole"}, false
	}
	var doc struct {
		Mode     string   `json:"mode"`
		Paths    []string `json:"paths"`
		Excludes []string `json:"excludes"`
	}
	if json.Unmarshal(rb, &doc) != nil {
		return backupScope{Mode: "whole"}, false
	}
	if doc.Mode != "whole" && doc.Mode != "paths" {
		return backupScope{Mode: "whole"}, false
	}
	if doc.Mode == "whole" {
		doc.Paths = nil
	}
	return backupScope{Mode: doc.Mode, Paths: doc.Paths, Excludes: doc.Excludes}, true
}

// scopeFor resolves what to back up: an explicit directory argument
// always wins; otherwise the Shell's configuration; with no
// configuration, the whole system — the general case needs no setup.
func scopeFor(client *http.Client, server, token, dir string) backupScope {
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
		return backupScope{Mode: "paths", Paths: []string{dir}}
	}
	sc, ok := fetchScope(client, server, token)
	if !ok {
		return backupScope{Mode: "whole"}
	}
	if sc.Mode == "paths" && len(sc.Paths) == 0 {
		return backupScope{Mode: "whole"}
	}
	return sc
}

// scopeLabel describes a scope for console output.
func scopeLabel(sc backupScope) string {
	if sc.Mode == "paths" {
		if len(sc.Paths) == 1 {
			return "the folder " + sc.Paths[0]
		}
		return strconv.Itoa(len(sc.Paths)) + " folders/files chosen in the Shell"
	}
	return "the whole system"
}

// runBackupScope backs up the scope's roots into the Shell: it walks
// each root, uploads changed files, registers them by absolute path,
// and stamps the machine's last-backup. Warnings (a configured path
// that does not exist on this machine) never fail the run — everything
// else still backs up.
func runBackupScope(sc backupScope, server, token string, client *http.Client) (backupStats, []string, error) {
	var st backupStats
	var warns []string
	uploaded := map[string]bool{}
	m := loadManifest()

	roots, whole := []string{}, false
	if sc.Mode == "paths" {
		roots = append(roots, sc.Paths...)
	} else {
		roots = wholeSystemRoots()
		whole = true
	}
	if len(roots) == 0 {
		return st, warns, fmt.Errorf("nothing to back up: configure this nut in the Shell (Configure backup), or pass a directory: peanut backup <directory>")
	}

	for _, root := range roots {
		root = filepath.Clean(root)
		if _, err := os.Lstat(root); err != nil {
			warns = append(warns, fmt.Sprintf("%s does not exist on this machine (skipped)", root))
			continue
		}
		// Whole-system mode only walks one device: mounted filesystems
		// (/home on another disk, USB drives, network shares) are not
		// part of "the system" and are left to their own backups.
		var rootDev uint64
		var haveRootDev bool
		if whole {
			rootDev, haveRootDev = fileDevice(root)
		}
		werr := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if d.IsDir() {
				if whole {
					rel, rerr := filepath.Rel(root, p)
					if rerr != nil || skipWholeDir(root, rel, sc.Excludes) {
						return fs.SkipDir
					}
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return nil // symlinks, sockets, devices, fifos
			}
			if whole && haveRootDev {
				if dev, ok := fileDevice(p); ok && dev != rootDev {
					return nil // another filesystem mounted inside
				}
			}
			info, ierr := d.Info()
			if ierr != nil {
				return nil
			}
			mtime := info.ModTime().Unix()
			size := info.Size()
			if e, ok := m[p]; ok && e.Mtime == mtime && e.Size == size {
				st.FilesSkipped++
				return nil
			}
			objects, nc, dc, nb, uerr := backupFile(client, server, token, p, uploaded)
			if uerr != nil {
				return uerr
			}
			reg := filepath.ToSlash(p) // register by absolute path
			payload, _ := json.Marshal(map[string]any{
				"path": reg, "mtime": mtime, "size": size, "objects": objects,
			})
			resp, perr := authed(client, http.MethodPost,
				strings.TrimSuffix(server, "/")+"/api/files", token, "application/json", bytes.NewReader(payload))
			if perr != nil {
				return perr
			}
			rb, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("register file: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
			}
			st.FilesChanged++
			st.NewChunks += nc
			st.DupChunks += dc
			st.NewBytes += nb
			m[p] = manifestEntry{Mtime: mtime, Size: size, Path: reg, Objects: objects}
			return nil
		})
		if werr != nil {
			return st, warns, werr
		}
	}
	// Stamp the machine's last-backup: the Shell's schedule monitor and
	// stale detection read it to decide when the nut is overdue.
	resp, err := authed(client, http.MethodPost,
		strings.TrimSuffix(server, "/")+"/api/machines/backup", token, "application/json", bytes.NewReader([]byte("{}")))
	if err != nil {
		return st, warns, err
	}
	rb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return st, warns, fmt.Errorf("stamping backup: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	saveManifest(m)
	return st, warns, nil
}

// skipWholeDir reports whether a directory under a whole-system root
// should be pruned: virtual filesystems, temp space, caches, the
// Shell's own data (when it runs on this very machine), and anything
// the Shell listed as an exclude.
func skipWholeDir(root, rel string, excludes []string) bool {
	if rel == "." {
		return false
	}
	relSlash := strings.ToLower(filepath.ToSlash(rel))
	parts := strings.Split(relSlash, "/")
	if wholeSkipTop[parts[0]] {
		return true
	}
	for _, d := range wholeSkipDeep {
		if relSlash == d || strings.HasPrefix(relSlash, d+"/") {
			return true
		}
	}
	// Shell pool paths: skip the pool itself and everything under it.
	dirSlash := filepath.ToSlash(filepath.Join(root, rel))
	for _, ex := range excludes {
		exClean := strings.TrimSuffix(strings.ReplaceAll(filepath.ToSlash(filepath.Clean(ex)), "\\", "/"), "/")
		if exClean == "" {
			continue
		}
		if dirSlash == exClean || strings.HasPrefix(dirSlash, exClean+"/") {
			return true
		}
	}
	return false
}
