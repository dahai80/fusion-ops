package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/dahai80/fusion-ops/internal/testutil"
)

func TestEvalReportsServe(t *testing.T) {
	pool := testutil.Fresh(t)
	dir := t.TempDir()
	good := `{"run_id":"r1","created_at":"2026-12-08T03:30:14","domains":{},"gate_decision":{"decision":"PASS","rules":[]}}`
	if err := os.WriteFile(filepath.Join(dir, "eval-report-1208.json"), []byte(good), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "eval-report-1207.json"), []byte(`{"run_id":"r0"}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	s := NewServer(pool)
	s.evalReportsDir = dir
	h := s.Handler()

	// List: newest first, gate decision peeked, traversal names skipped.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/eval-reports", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Files []map[string]any `json:"files"`
		Count int              `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Count != 2 {
		t.Fatalf("list parse: %v count=%d", err, got.Count)
	}
	byName := map[string]map[string]any{}
	for _, f := range got.Files {
		byName[f["name"].(string)] = f
	}
	newest := byName["eval-report-1208.json"]
	if newest == nil || newest["run_id"] != "r1" {
		t.Fatalf("newest row missing = %v", got.Files)
	}
	if newest["gate_decision.decision"] != "PASS" {
		t.Errorf("gate peek = %v", newest["gate_decision.decision"])
	}
	if v, ok := byName["eval-report-1207.json"]["gate_decision.decision"]; ok {
		t.Errorf("missing gate peeked as %v, want absent/null", v)
	}

	// Detail: full body.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/eval-reports/eval-report-1208.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail: %d %s", rec.Code, rec.Body.String())
	}
	var body, want any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	_ = json.Unmarshal([]byte(good), &want)
	if len(rec.Body.Bytes()) == 0 || body.(map[string]any)["run_id"] != "r1" || body.(map[string]any)["gate_decision"].(map[string]any)["decision"] != "PASS" {
		t.Errorf("detail body = %s", rec.Body.String())
	}

	// Traversal and invalid names rejected.
	for _, name := range []string{"..%2F..%2Fetc%2Fpasswd.json", ".hidden.json", "sub%2Ffile.json", "no-extension"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/eval-reports/"+name, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("name %q: code %d, want 404", name, rec.Code)
		}
	}

	// Unknown file: 404, no path leak.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/eval-reports/eval-report-9999.json", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing file: %d", rec.Code)
	}
}

func TestEpisodeManifestsAndUnconfigured(t *testing.T) {
	pool := testutil.Fresh(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "run1.from_eval.json"),
		[]byte(`{"source":"fusion-eval","records_total":10,"records_passed":9}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	s := NewServer(pool)
	s.episodeManifestsDir = dir
	h := s.Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/episode-manifests", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d", rec.Code)
	}
	var got struct {
		Files []map[string]any `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Files) != 1 {
		t.Fatalf("parse: %v %v", err, got)
	}
	if got.Files[0]["records_passed"] != float64(9) {
		t.Errorf("peek = %v", got.Files[0]["records_passed"])
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/episode-manifests/run1.from_eval.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail: %d", rec.Code)
	}

	// Unconfigured surface: honest 503, not an empty list.
	s2 := NewServer(pool)
	rec = httptest.NewRecorder()
	s2.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/eval-reports", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("unconfigured: %d, want 503", rec.Code)
	}
	rec = httptest.NewRecorder()
	s2.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/episode-manifests/x.json", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("unconfigured detail: %d, want 503", rec.Code)
	}

	// Missing directory: empty list, not an error.
	s3 := NewServer(pool)
	s3.evalReportsDir = filepath.Join(dir, "nope")
	rec = httptest.NewRecorder()
	s3.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/eval-reports", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("missing dir: %d", rec.Code)
	}
}
