package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"time"
)

// Read-only JSON file serving for the efficiency workspace (issue #32):
// eval reports and episode manifests live in operator-configured
// directories; the shell reads them through these endpoints. Metadata
// only in list views — the full JSON rides the detail endpoint.
// Filenames are strictly validated (no traversal); directories are read,
// never written.

// fileNameRe admits only flat names starting alnum — no slashes, no
// leading dot, so ".." and any traversal attempt are rejected outright.
var fileNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.json$`)

// fileMeta is one list-view row. Peeked fields carry whatever the surface
// extractor found in the JSON head; absent values stay null.
type fileMeta struct {
	Name     string         `json:"name"`
	Size     int64          `json:"size"`
	Modified time.Time      `json:"modified_at"`
	Peeked   map[string]any `json:"-"`
}

func (m fileMeta) marshal() map[string]any {
	out := map[string]any{
		"name": m.Name, "size": m.Size, "modified_at": m.Modified,
	}
	for k, v := range m.Peeked {
		out[k] = v
	}
	return out
}

// listJSONDir lists *.json files newest-first, peeking the top-level keys
// named in peekKeys (dot paths, e.g. "gate_decision.decision").
func listJSONDir(dir string, limit int, peekKeys []string) ([]fileMeta, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []fileMeta{}, nil
		}
		return nil, err
	}
	metas := []fileMeta{}
	for _, e := range entries {
		if e.IsDir() || !fileNameRe.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		m := fileMeta{Name: e.Name(), Size: info.Size(), Modified: info.ModTime().UTC()}
		if len(peekKeys) > 0 {
			m.Peeked = peekJSON(filepath.Join(dir, e.Name()), peekKeys)
		}
		metas = append(metas, m)
	}
	sort.Slice(metas, func(i, j int) bool { return metas[i].Modified.After(metas[j].Modified) })
	if limit < 1 || limit > 200 {
		limit = 50
	}
	if len(metas) > limit {
		metas = metas[:limit]
	}
	return metas, nil
}

// peekJSON extracts dot-path values from a JSON file's top-level object.
// Missing keys and unreadable files yield null — never coerced.
func peekJSON(path string, keys []string) map[string]any {
	out := map[string]any{}
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		return out
	}
	for _, k := range keys {
		cur := any(doc)
		ok := true
		for _, part := range splitDots(k) {
			obj, isObj := cur.(map[string]any)
			if !isObj {
				ok = false
				break
			}
			cur, ok = obj[part]
			if !ok {
				break
			}
		}
		if ok {
			out[k] = cur
		}
	}
	return out
}

func splitDots(k string) []string {
	parts := []string{}
	start := 0
	for i := 0; i <= len(k); i++ {
		if i == len(k) || k[i] == '.' {
			if i > start {
				parts = append(parts, k[start:i])
			}
			start = i + 1
		}
	}
	return parts
}

// readJSONFile reads one validated flat filename under dir. The regex
// already excludes separators and dot-leading names, so the joined path
// cannot escape the directory.
func readJSONFile(dir, name string) ([]byte, error) {
	if !fileNameRe.MatchString(name) {
		return nil, os.ErrInvalid
	}
	return os.ReadFile(filepath.Join(dir, name))
}

func (s *Server) handleFileList(dir string, peekKeys []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if dir == "" {
			writeErr(w, http.StatusServiceUnavailable, "directory not configured for this surface")
			return
		}
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if err != nil || limit < 1 || limit > 200 {
			limit = 50
		}
		metas, err := listJSONDir(dir, limit, peekKeys)
		if err != nil {
			slog.Error("file list failed", "dir", dir, "error", err)
			writeErr(w, http.StatusInternalServerError, "file list failed")
			return
		}
		out := make([]map[string]any, 0, len(metas))
		for _, m := range metas {
			out = append(out, m.marshal())
		}
		writeJSON(w, http.StatusOK, map[string]any{"files": out, "count": len(out)})
	}
}

func (s *Server) handleFileDetail(dir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if dir == "" {
			writeErr(w, http.StatusServiceUnavailable, "directory not configured for this surface")
			return
		}
		name := r.PathValue("name")
		raw, err := readJSONFile(dir, name)
		if err != nil {
			slog.Warn("file detail rejected", "name", name, "error", err)
			writeErr(w, http.StatusNotFound, "file not found")
			return
		}
		var doc any
		if err := json.Unmarshal(raw, &doc); err != nil {
			writeErr(w, http.StatusInternalServerError, "stored file is not valid JSON")
			return
		}
		writeJSON(w, http.StatusOK, doc)
	}
}

// handleEvalReports / handleEpisodeManifests serve the two issue #32 file
// surfaces. List peeks top-level gate/summary fields so the workspace
// renders decisions without fetching every body.
func (s *Server) handleEvalReports(w http.ResponseWriter, r *http.Request) {
	s.handleFileList(s.evalReportsDir,
		[]string{"run_id", "created_at", "gate_decision.decision"})(w, r)
}

func (s *Server) handleEvalReport(w http.ResponseWriter, r *http.Request) {
	s.handleFileDetail(s.evalReportsDir)(w, r)
}

func (s *Server) handleEpisodeManifests(w http.ResponseWriter, r *http.Request) {
	s.handleFileList(s.episodeManifestsDir,
		[]string{"source", "records_total", "records_passed"})(w, r)
}

func (s *Server) handleEpisodeManifest(w http.ResponseWriter, r *http.Request) {
	s.handleFileDetail(s.episodeManifestsDir)(w, r)
}
