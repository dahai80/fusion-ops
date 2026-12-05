package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dahai80/fusion-ops/internal/testutil"
)

func TestReportsListAndDetail(t *testing.T) {
	pool := testutil.Fresh(t)
	s := NewServer(pool)
	h := s.Handler()

	for _, row := range [][3]string{
		{"daily", "2026-12-03", "日报 12-03"},
		{"daily", "2026-12-04", "日报 12-04"},
		{"weekly", "2026-11-30..2026-12-06", "周报 W48"},
	} {
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO ops_reports (kind, period, title, body_md) VALUES ($1, $2, $3, 'body')`,
			row[0], row[1], row[2]); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	// List all — newest first, metadata only (no body_md in list rows).
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/reports", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	var list struct {
		Reports []map[string]any `json:"reports"`
		Count   int              `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("list decode: %v", err)
	}
	if list.Count != 3 || len(list.Reports) != 3 {
		t.Fatalf("list count = %d, want 3", list.Count)
	}
	if _, ok := list.Reports[0]["body_md"]; ok {
		t.Errorf("list rows must not carry body_md")
	}
	if _, ok := list.Reports[0]["created_at"]; !ok {
		t.Errorf("list rows must carry created_at")
	}

	// Kind filter.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/reports?kind=weekly", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("kind filter status = %d", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if list.Count != 1 || list.Reports[0]["kind"] != "weekly" {
		t.Fatalf("kind filter = %d rows, want 1 weekly", list.Count)
	}

	// Detail: full body by id.
	id := int(list.Reports[0]["id"].(float64))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/reports/"+itoa(id), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d", rec.Code)
	}
	var detail map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("detail decode: %v", err)
	}
	if detail["body_md"] != "body" {
		t.Errorf("detail body_md = %v, want 'body'", detail["body_md"])
	}

	// Unknown id → 404; bad kind → 400.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/reports/999999", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown id status = %d, want 404", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/reports?kind=hourly", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad kind status = %d, want 400", rec.Code)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
