package report

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// tzName pins trend bucketing to the operator clock (VPS local time).
const tzName = "Asia/Shanghai"

// probeStats aggregates health_probe verdicts per probe name over [start, end).
// Verdict lives in payload->>'ok' (status column is unused by the probe writer).
func probeStats(ctx context.Context, pool *pgxpool.Pool, start, end time.Time) ([]probeStat, error) {
	rows, err := pool.Query(ctx, `
        SELECT COALESCE(payload->>'probe', 'unknown') AS probe,
               (payload->>'ok')::boolean AS ok, count(*)
        FROM ops_events
        WHERE event_type = 'health_probe' AND ts >= $1 AND ts < $2
        GROUP BY 1, 2`, start, end)
	if err != nil {
		return nil, fmt.Errorf("probe stats query: %w", err)
	}
	defer rows.Close()
	order := []string{"site:/", "site:/auth/", "tls", "dns"}
	agg := map[string]*probeStat{}
	for rows.Next() {
		var name string
		var ok bool
		var n int64
		if err := rows.Scan(&name, &ok, &n); err != nil {
			return nil, err
		}
		st := agg[name]
		if st == nil {
			st = &probeStat{Probe: name}
			agg[name] = st
		}
		if ok {
			st.OK += n
		} else {
			st.Fail += n
		}
	}
	out := make([]probeStat, 0, len(agg))
	for _, name := range order {
		if st, ok := agg[name]; ok {
			out = append(out, *st)
			delete(agg, name)
		}
	}
	for name, st := range agg { // any nonstandard probe names keep a stable order
		_ = name
		out = append(out, *st)
	}
	return out, nil
}

// failTrend buckets health_probe failures over the window: per day for
// daily/weekly, per week for monthly. Buckets use date_trunc in the report
// timezone so day boundaries follow the operator's clock, not UTC.
func failTrend(ctx context.Context, pool *pgxpool.Pool, start, end time.Time, bucket time.Duration) ([]probeStat, error) {
	trunc := "day"
	if bucket > 24*time.Hour {
		trunc = "week"
	}
	rows, err := pool.Query(ctx, `
        SELECT (date_trunc($3, ts AT TIME ZONE $4))::date AS day,
               count(*)
        FROM ops_events
        WHERE event_type = 'health_probe' AND ts >= $1 AND ts < $2
          AND (payload->>'ok')::boolean = false
        GROUP BY 1 ORDER BY 1`, start, end, trunc, tzName)
	if err != nil {
		return nil, fmt.Errorf("fail trend query: %w", err)
	}
	defer rows.Close()
	var out []probeStat
	for rows.Next() {
		var day time.Time
		var n int64
		if err := rows.Scan(&day, &n); err != nil {
			return nil, err
		}
		out = append(out, probeStat{Probe: day.Format("01-02"), Fail: n})
	}
	return out, nil
}

func eventCount(ctx context.Context, pool *pgxpool.Pool, start, end time.Time) (int64, error) {
	var n int64
	err := pool.QueryRow(ctx,
		`SELECT count(*) FROM ops_events WHERE ts >= $1 AND ts < $2`, start, end).Scan(&n)
	return n, err
}

func activeIssues(ctx context.Context, pool *pgxpool.Pool) ([]issueRow, error) {
	rows, err := pool.Query(ctx, `
        SELECT cluster_key, count, first_seen, last_seen, state
        FROM mined_issues
        WHERE state = 'new'
        ORDER BY last_seen DESC LIMIT 20`)
	if err != nil {
		return nil, fmt.Errorf("active issues query: %w", err)
	}
	defer rows.Close()
	var out []issueRow
	for rows.Next() {
		var r issueRow
		if err := rows.Scan(&r.Key, &r.Count, &r.First, &r.Last, &r.State); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func deviceStates(ctx context.Context, pool *pgxpool.Pool) ([]deviceRow, error) {
	rows, err := pool.Query(ctx, `
        SELECT device_id, state, last_seen FROM device_registry ORDER BY last_seen DESC LIMIT 20`)
	if err != nil {
		return nil, fmt.Errorf("device states query: %w", err)
	}
	defer rows.Close()
	var out []deviceRow
	for rows.Next() {
		var r deviceRow
		if err := rows.Scan(&r.ID, &r.State, &r.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func taskStates(ctx context.Context, pool *pgxpool.Pool) (map[string]int64, error) {
	rows, err := pool.Query(ctx,
		`SELECT state, count(*) FROM task_mailbox GROUP BY state`)
	if err != nil {
		return nil, fmt.Errorf("task states query: %w", err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var state string
		var n int64
		if err := rows.Scan(&state, &n); err != nil {
			return nil, err
		}
		out[state] = n
	}
	return out, nil
}

// feedbackDaily counts in-site feedback rows per day and class over the
// window (fusion-site#215): source of the daily report's feedback section.
// created_at is written by the gateway ingest (migration 0008).
func feedbackDaily(ctx context.Context, pool *pgxpool.Pool, start, end time.Time) ([]feedbackStat, error) {
	rows, err := pool.Query(ctx, `
        SELECT (date_trunc('day', created_at AT TIME ZONE $3))::date AS day,
               class, count(*)
        FROM feedback
        WHERE created_at >= $1 AND created_at < $2
        GROUP BY 1, 2 ORDER BY 1, 2`, start, end, tzName)
	if err != nil {
		return nil, fmt.Errorf("feedback daily query: %w", err)
	}
	defer rows.Close()
	var out []feedbackStat
	for rows.Next() {
		var day time.Time
		var class string
		var n int64
		if err := rows.Scan(&day, &class, &n); err != nil {
			return nil, err
		}
		out = append(out, feedbackStat{Day: day.Format("01-02"), Class: class, N: n})
	}
	return out, nil
}

func cleanupCount(ctx context.Context, pool *pgxpool.Pool, start, end time.Time) (int64, error) {
	var n int64
	err := pool.QueryRow(ctx,
		`SELECT count(*) FROM cleanup_audit WHERE ts >= $1 AND ts < $2`, start, end).Scan(&n)
	return n, err
}

// mailboxStat is the support-mailbox aggregate for one report window
// (issue #23 req 5 — the business-ops daily report data source).
type mailboxStat struct {
	Received int64
	Handled  int64
	Backlog  int64
}

func mailboxStats(ctx context.Context, pool *pgxpool.Pool, start, end time.Time) (mailboxStat, error) {
	var m mailboxStat
	err := pool.QueryRow(ctx, `
        SELECT count(*),
               count(*) FILTER (WHERE status <> 'new')
        FROM support_tickets WHERE received_at >= $1 AND received_at < $2`,
		start, end).Scan(&m.Received, &m.Handled)
	if err != nil {
		return m, fmt.Errorf("mailbox stats query: %w", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM support_tickets WHERE status = 'new'`).Scan(&m.Backlog); err != nil {
		return m, fmt.Errorf("mailbox backlog query: %w", err)
	}
	return m, nil
}
