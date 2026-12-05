package report

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Kind identifies a report cadence (ops_reports.kind CHECK).
type Kind string

const (
	Daily   Kind = "daily"
	Weekly  Kind = "weekly"
	Monthly Kind = "monthly"
)

// Report is one rendered operational report, ready to persist.
type Report struct {
	Kind   Kind
	Period string // daily: 2026-12-04; weekly: 2026-11-29..2026-12-05; monthly: 2026-11
	Title  string
	Body   string
}

// probeStat aggregates one probe verdict split for a window.
type probeStat struct {
	Probe string
	OK    int64
	Fail  int64
}

// issueRow is one active mined-issue cluster.
type issueRow struct {
	Key   string
	Count int64
	First time.Time
	Last  time.Time
	State string
}

// feedbackStat is one day x class feedback count (fusion-site#215).
type feedbackStat struct {
	Day   string
	Class string
	N     int64
}

// deviceRow is one registered device.
type deviceRow struct {
	ID       string
	State    string
	LastSeen time.Time
}

// Generate builds the report for the window ending at `end` (exclusive).
// Daily/weekly/monthly share the query set and differ only in window and
// trend granularity: daily = single day, weekly = per-day trend,
// monthly = per-week trend.
func Generate(ctx context.Context, pool *pgxpool.Pool, kind Kind, end time.Time) (Report, error) {
	var start time.Time
	var trendDiv time.Duration // trend bucket width
	switch kind {
	case Daily:
		start = end.AddDate(0, 0, -1)
		trendDiv = 24 * time.Hour
	case Weekly:
		start = end.AddDate(0, 0, -7)
		trendDiv = 24 * time.Hour
	case Monthly:
		start = end.AddDate(0, -1, 0)
		trendDiv = 7 * 24 * time.Hour
	default:
		return Report{}, fmt.Errorf("unknown report kind %q", kind)
	}
	probes, err := probeStats(ctx, pool, start, end)
	if err != nil {
		return Report{}, err
	}
	trends, err := failTrend(ctx, pool, start, end, trendDiv)
	if err != nil {
		return Report{}, err
	}
	events, err := eventCount(ctx, pool, start, end)
	if err != nil {
		return Report{}, err
	}
	issues, err := activeIssues(ctx, pool)
	if err != nil {
		return Report{}, err
	}
	devices, err := deviceStates(ctx, pool)
	if err != nil {
		return Report{}, err
	}
	tasks, err := taskStates(ctx, pool)
	if err != nil {
		return Report{}, err
	}
	cleanup, err := cleanupCount(ctx, pool, start, end)
	if err != nil {
		return Report{}, err
	}
	feedback, err := feedbackDaily(ctx, pool, start, end)
	if err != nil {
		return Report{}, err
	}
	mail, err := mailboxStats(ctx, pool, start, end)
	if err != nil {
		return Report{}, err
	}
	r := Report{Kind: kind, Period: periodLabel(kind, start, end)}
	r.Title = fmt.Sprintf("运营%s — %s", kindLabel(kind), humanPeriod(r.Period))
	r.Body = render(kind, r.Period, start, end, trendDiv, probes, trends, events, issues, devices, tasks, cleanup, feedback, mail)
	return r, nil
}

// Store upserts the report (idempotent per kind+period, migration 0007).
func Store(ctx context.Context, pool *pgxpool.Pool, r Report) (int64, error) {
	var id int64
	err := pool.QueryRow(ctx, `
        INSERT INTO ops_reports (kind, period, title, body_md)
        VALUES ($1, $2, $3, $4)
        ON CONFLICT (kind, period) DO UPDATE
        SET title = EXCLUDED.title, body_md = EXCLUDED.body_md, created_at = now()
        RETURNING id`,
		string(r.Kind), r.Period, r.Title, r.Body).Scan(&id)
	return id, err
}

// Load returns the report id, title and body for one kind+period.
func Load(ctx context.Context, pool *pgxpool.Pool, kind string, period string) (int64, string, string, error) {
	var id int64
	var title, body string
	err := pool.QueryRow(ctx,
		`SELECT id, title, body_md FROM ops_reports WHERE kind=$1 AND period=$2`,
		kind, period).Scan(&id, &title, &body)
	return id, title, body, err
}

func periodLabel(kind Kind, start, end time.Time) string {
	switch kind {
	case Daily:
		return start.Format("2006-01-02")
	case Weekly:
		return start.Format("2006-01-02") + ".." + end.AddDate(0, 0, -1).Format("2006-01-02")
	default:
		return start.Format("2006-01")
	}
}

func kindLabel(kind Kind) string {
	switch kind {
	case Daily:
		return "日报"
	case Weekly:
		return "周报"
	default:
		return "月报"
	}
}

func humanPeriod(period string) string {
	if strings.Contains(period, "..") {
		parts := strings.Split(period, "..")
		return parts[0] + " ~ " + parts[1]
	}
	return period
}
