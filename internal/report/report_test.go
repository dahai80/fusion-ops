package report

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dahai80/fusion-ops/internal/testutil"
	"github.com/jackc/pgx/v5/pgxpool"
)

// seedProbe inserts one health_probe event with the given verdict.
func seedProbe(t *testing.T, pool *pgxpool.Pool, ts time.Time, probe string, ok bool) {
	t.Helper()
	payload := map[string]any{"ok": ok, "probe": probe, "detail": "seed"}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO ops_events (ts, source, event_type, payload) VALUES ($1, 'ops', 'health_probe', $2)`,
		ts, payload); err != nil {
		t.Fatalf("seed probe: %v", err)
	}
}

func TestGenerateDailyReflectsWindow(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	end := time.Date(2026, 12, 5, 0, 0, 0, 0, time.Local)
	seedProbe(t, pool, end.Add(-time.Hour), "site:/", true)
	seedProbe(t, pool, end.Add(-2*time.Hour), "site:/", false)
	seedProbe(t, pool, end.Add(-25*time.Hour), "site:/", false) // outside window

	r, err := Generate(ctx, pool, Daily, end)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if r.Period != "2026-12-04" {
		t.Errorf("period = %q, want 2026-12-04", r.Period)
	}
	if !strings.Contains(r.Body, "| site:/ | 1 | 1 | 50.0% |") {
		t.Errorf("body missing per-probe row:\n%s", r.Body)
	}
	if !strings.Contains(r.Body, "ops_events` 总量：**2 条**") {
		t.Errorf("body missing event count:\n%s", r.Body)
	}
}

func TestStoreUpsertIsIdempotent(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	r := Report{Kind: Daily, Period: "2026-12-04", Title: "t1", Body: "b1"}
	id1, err := Store(ctx, pool, r)
	if err != nil {
		t.Fatalf("store 1: %v", err)
	}
	r.Body = "b2"
	id2, err := Store(ctx, pool, r)
	if err != nil {
		t.Fatalf("store 2: %v", err)
	}
	if id1 != id2 {
		t.Fatalf("upsert created second row: %d vs %d", id1, id2)
	}
	_, _, body, err := Load(ctx, pool, "daily", "2026-12-04")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if body != "b2" {
		t.Errorf("body = %q, want b2", body)
	}
}

func TestDailyReportIncludesFeedback(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	end := time.Date(2026, 12, 5, 0, 0, 0, 0, time.Local)
	if _, err := pool.Exec(ctx,
		`INSERT INTO feedback (message_id, class, payload, created_at) VALUES ('fb-test-1', 'bug', '{"description":"seed"}'::jsonb, $1)`,
		end.Add(-time.Hour)); err != nil {
		t.Fatalf("seed feedback: %v", err)
	}
	r, err := Generate(ctx, pool, Daily, end)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if !strings.Contains(r.Body, "| bug | 1 |") {
		t.Errorf("body missing feedback row:\n%s", r.Body)
	}
}

func TestWeeklyReportHasDailyTrendRows(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	end := time.Date(2026, 12, 7, 0, 0, 0, 0, time.Local)       // Monday
	seedProbe(t, pool, end.Add(-24*time.Hour), "site:/", false) // Sunday
	seedProbe(t, pool, end.Add(-48*time.Hour), "site:/", false) // Saturday

	r, err := Generate(ctx, pool, Weekly, end)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if !strings.Contains(r.Period, "..") {
		t.Errorf("weekly period = %q, want start..end range", r.Period)
	}
	if !strings.Contains(r.Body, "| 12-06 | 1 |") {
		t.Errorf("weekly body missing trend row:\n%s", r.Body)
	}
}
