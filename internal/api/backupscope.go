package api

// Backup scopes (v0.5.13): what a nut backs up. The general case is
// the WHOLE SYSTEM; an admin can narrow a nut to specific folders or
// files with the dashboard's "configure backup" button. The scope is
// stored on the machine row as JSON and served to the nut from
// GET /api/machines/config, which the nut fetches before every backup
// (nudge-driven or scheduled). An unconfigured nut ("" in the store)
// backs up the whole system — the general case needs no setup.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

const (
	scopeModeWhole = "whole" // the entire system (default)
	scopeModePaths = "paths" // explicit folders/files chosen in the Shell

	scopeMaxPaths   = 256
	scopeMaxPathLen = 4096
	scopeMaxTotal   = 1 << 16 // 64 KiB of paths, enough for any sane list
)

// scopeDoc is the wire form of a backup scope. Mode is "whole" or
// "paths"; Paths is only meaningful in paths mode.
type scopeDoc struct {
	Mode  string   `json:"mode"`
	Paths []string `json:"paths,omitempty"`
}

// defaultScopeDoc: an unconfigured nut backs up the whole system.
func defaultScopeDoc() scopeDoc { return scopeDoc{Mode: scopeModeWhole} }

// parseScopeDoc decodes stored scope JSON. "" or garbage falls back to
// the default (whole system) so a corrupt row never breaks a backup.
func parseScopeDoc(stored string) scopeDoc {
	if strings.TrimSpace(stored) == "" {
		return defaultScopeDoc()
	}
	var d scopeDoc
	if json.Unmarshal([]byte(stored), &d) != nil {
		return defaultScopeDoc()
	}
	if d.Mode != scopeModeWhole && d.Mode != scopeModePaths {
		return defaultScopeDoc()
	}
	if d.Mode == scopeModeWhole {
		d.Paths = nil
	}
	return d
}

// validateScopeDoc checks an admin-supplied scope and normalises it:
// trims whitespace, drops empties and duplicates, and bounds the list.
func validateScopeDoc(mode string, paths []string) (scopeDoc, error) {
	switch mode = strings.ToLower(strings.TrimSpace(mode)); mode {
	case scopeModeWhole:
		return scopeDoc{Mode: scopeModeWhole}, nil
	case scopeModePaths:
		seen := map[string]bool{}
		out := []string{}
		total := 0
		for _, p := range paths {
			p = strings.TrimSpace(strings.ReplaceAll(p, "\x00", ""))
			if p == "" || seen[p] {
				continue
			}
			if len(p) > scopeMaxPathLen {
				return scopeDoc{}, fmt.Errorf("path too long (max %d characters): %s…", scopeMaxPathLen, p[:60])
			}
			seen[p] = true
			total += len(p)
			if total > scopeMaxTotal {
				return scopeDoc{}, fmt.Errorf("too many paths: the list would exceed %d KB", scopeMaxTotal/1024)
			}
			out = append(out, p)
			if len(out) > scopeMaxPaths {
				return scopeDoc{}, fmt.Errorf("at most %d paths", scopeMaxPaths)
			}
		}
		if len(out) == 0 {
			return scopeDoc{}, fmt.Errorf("choose at least one folder or file, or switch back to entire system")
		}
		return scopeDoc{Mode: scopeModePaths, Paths: out}, nil
	default:
		return scopeDoc{}, fmt.Errorf("mode must be %q or %q", scopeModeWhole, scopeModePaths)
	}
}

// registerBackupScopeRoutes wires the backup-scope endpoints:
//
//	PUT /api/machines/{id}/scope  (admin)  configure what a nut backs up
//	GET /api/machines/{id}/scope  (admin)  the current scope
//	GET /api/machines/config      (nut)    this nut's scope + Shell excludes
func (s *Server) registerBackupScopeRoutes() {
	// PUT /api/machines/{id}/scope — the dashboard's "configure backup".
	s.mux.HandleFunc("PUT /api/machines/{id}/scope", func(w http.ResponseWriter, r *http.Request) {
		if !s.isAdmin(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		id := r.PathValue("id")
		if _, _, err := s.store.Machine(id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such machine"})
			return
		}
		var req struct {
			Mode  string   `json:"mode"`
			Paths []string `json:"paths"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
			return
		}
		doc, err := validateScopeDoc(req.Mode, req.Paths)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		blob, err := json.Marshal(doc)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if err := s.store.SetBackupScope(id, string(blob)); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "mode": doc.Mode, "paths": doc.Paths,
		})
	})

	// GET /api/machines/{id}/scope — the current scope for one nut.
	s.mux.HandleFunc("GET /api/machines/{id}/scope", func(w http.ResponseWriter, r *http.Request) {
		if !s.isAdmin(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		id := r.PathValue("id")
		if _, _, err := s.store.Machine(id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such machine"})
			return
		}
		stored, err := s.store.BackupScopeOf(id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such machine"})
			return
		}
		d := parseScopeDoc(stored)
		writeJSON(w, http.StatusOK, map[string]any{
			"mode": d.Mode, "paths": d.Paths,
			"configured": strings.TrimSpace(stored) != "",
		})
	})

	// GET /api/machines/config — a NUT asks what to back up. The nut
	// fetches this before every backup. The answer also carries the
	// Shell's own pool paths as excludes so a co-located nut never
	// backs the backups up into themselves.
	s.mux.HandleFunc("GET /api/machines/config", func(w http.ResponseWriter, r *http.Request) {
		machineID, _, ok := s.authNut(r)
		if !ok || machineID == "" {
			// Nut-only endpoint: an admin session carries no machine.
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		stored, err := s.store.BackupScopeOf(machineID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such machine"})
			return
		}
		d := parseScopeDoc(stored)
		excludes := []string{}
		for _, ds := range s.store.DriveStats() {
			if ds.Path != "" {
				excludes = append(excludes, ds.Path)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"machine":    machineID,
			"mode":       d.Mode,
			"paths":      d.Paths,
			"configured": strings.TrimSpace(stored) != "",
			"excludes":   excludes,
		})
	})
}
