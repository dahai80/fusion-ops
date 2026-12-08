package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dahai80/fusion-ops/internal/taskproj"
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

// Business ops kinds (issue #29, web-shell#208): accepted by the API and
// storable under the widened CHECK (migration 0010).
func TestReportsBusinessKinds(t *testing.T) {
	pool := testutil.Fresh(t)
	s := NewServer(pool)
	h := s.Handler()

	if _, err := pool.Exec(context.Background(),
		`INSERT INTO ops_reports (kind, period, title, body_md) VALUES ('business-daily', '2026-12-05', '经营日报 12-05', 'body')`); err != nil {
		t.Fatalf("business-daily insert: %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO ops_reports (kind, period, title, body_md) VALUES ('business-weekly', '2026-11-30..2026-12-06', '经营周报 W48', 'body')`); err != nil {
		t.Fatalf("business-weekly insert: %v", err)
	}
	// Regeneration stays idempotent per (kind, period).
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO ops_reports (kind, period, title, body_md) VALUES ('business-daily', '2026-12-05', '经营日报 12-05 v2', 'body2')
		 ON CONFLICT (kind, period) DO UPDATE SET title = EXCLUDED.title`); err != nil {
		t.Fatalf("business-daily upsert: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/reports?kind=business-daily", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("business-daily list status = %d", rec.Code)
	}
	var list struct {
		Reports []map[string]any `json:"reports"`
		Count   int              `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if list.Count != 1 || list.Reports[0]["title"] != "经营日报 12-05 v2" {
		t.Errorf("business-daily list = %+v", list)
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

func TestTicketsListStatusAndSummary(t *testing.T) {
	pool := testutil.Fresh(t)
	s := NewServer(pool)
	h := s.Handler()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO support_tickets (message_id, from_addr, subject, body_text, tags, status, received_at)
		 VALUES ('m1', 'a@x.com', 'subject', 'body', '{bug}', 'new', now() - interval '1 hour'),
		        ('m2', 'b@x.com', 'subject2', 'body2', '{sales}', 'replied', now() - interval '25 hours')`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tickets?status=new", nil))
	var list struct {
		Tickets []map[string]any `json:"tickets"`
		Count   int              `json:"count"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if list.Count != 1 || list.Tickets[0]["status"] != "new" {
		t.Fatalf("status filter = %d rows, want 1 new", list.Count)
	}

	// Transition new → replied stamps replied_at.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tickets/1/status",
		strings.NewReader(`{"status":"replied"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status update = %d", rec.Code)
	}
	var repliedAt any
	if err := pool.QueryRow(context.Background(),
		`SELECT replied_at FROM support_tickets WHERE id = 1`).Scan(&repliedAt); err != nil || repliedAt == nil {
		t.Fatalf("replied_at not stamped (err=%v)", err)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tickets/summary?days=7", nil))
	var sum struct {
		Total   int `json:"total"`
		Backlog int `json:"backlog"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &sum)
	if sum.Total != 2 || sum.Backlog != 0 {
		t.Fatalf("summary = %+v, want total 2 backlog 0", sum)
	}

	// Desensitize: body must not leak the raw address.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tickets", nil))
	if strings.Contains(rec.Body.String(), "a@x.com") {
		t.Errorf("raw address leaked through the API")
	}
}

// TestTaskUsageCrossTenant404 pins the HTTP contract (issue #33): a
// cross-tenant item read maps ErrNotFound to 404, wildcard tenant to 400.
func TestTaskUsageCrossTenant404(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	e := taskproj.Event{
		EventID: "x1", WorkItemID: "XW1", Product: "factory",
		UsageQuality: taskproj.QualityReported,
		InputTokens:  func() *int64 { v := int64(10); return &v }(),
		OutputTokens: func() *int64 { v := int64(5); return &v }(),
		EventTime:    time.Now().UTC(),
	}
	if _, err := taskproj.UpsertEvents(ctx, pool, "tenant-a", "cowork", []taskproj.Event{e}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := taskproj.UpsertItem(ctx, pool, taskproj.Item{
		TenantID: "tenant-a", Product: "factory", WorkItemID: "XW1", Outcome: "accepted",
	}); err != nil {
		t.Fatalf("item: %v", err)
	}
	s := NewServer(pool)
	h := s.Handler()

	// Owner reads fine.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/task-usage?tenant=tenant-a&item=XW1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("owner read = %d", rec.Code)
	}
	// Cross tenant: 404, no leak.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/task-usage?tenant=tenant-b&item=XW1", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("cross-tenant read = %d, want 404", rec.Code)
	}
	// Wildcard tenant: 400 at the handler layer.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/task-usage?tenant=*&item=XW1", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("wildcard read = %d, want 400", rec.Code)
	}
}
