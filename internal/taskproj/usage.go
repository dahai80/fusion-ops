package taskproj

import (
    "context"
    "errors"
    "fmt"
    "time"

    "github.com/jackc/pgx/v5"
    "github.com/jackc/pgx/v5/pgxpool"
)

// Read contracts (plan §3.6). Every read is tenant-pinned: callers must
// name one tenant; wildcard/empty tenants are rejected and results never
// leak across tenants. Outputs carry schema_version, accounting_version,
// as_of and sample_count so snapshots are recomputable without mutating
// historical raw evidence.

// ItemUsage is the single-item bill (the standard output row).
type ItemUsage struct {
    SchemaVersion      int            `json:"schema_version"`
    AccountingVersion  int            `json:"accounting_version"`
    TenantID           string         `json:"tenant"`
    WorkItemID         string         `json:"work_item"`
    Product            string         `json:"product"`
    TaskType           string         `json:"task_type"`
    Attempts           int            `json:"attempts"`
    ModelCalls         int            `json:"model_calls"`
    KnownTokens        int64          `json:"known_tokens"`
    EstimatedTokens    int64          `json:"estimated_tokens"`
    UnknownCalls       int            `json:"unknown_calls"`
    ZeroConfirmedCalls int            `json:"zero_confirmed_calls"`
    CacheReadTokens    int64          `json:"cache_read_tokens"`
    Completeness       string         `json:"completeness"` // complete | partial
    Outcome            string         `json:"outcome"`
    FirstSeen          time.Time      `json:"first_seen"`
    AcceptedAt         *time.Time     `json:"accepted_at,omitempty"`
    Stages             []StageUsage   `json:"stages"`
    AsOf               time.Time      `json:"as_of"`
    Comparable         bool           `json:"comparable"`
    // KnownLowerBound is true when unknown/estimated calls exist: the
    // token figure is a lower bound, never presented as exact.
    KnownLowerBound bool `json:"known_lower_bound"`
}

// StageUsage breaks consumption down per attempt/stage.
type StageUsage struct {
    AttemptID          string `json:"attempt_id"`
    ModelCalls         int    `json:"model_calls"`
    KnownTokens        int64  `json:"known_tokens"`
    EstimatedTokens    int64  `json:"estimated_tokens"`
    UnknownCalls       int    `json:"unknown_calls"`
    ZeroConfirmedCalls int    `json:"zero_confirmed_calls"`
}

// GetItemUsage renders the single-item bill for one work item under the
// tenant. ErrNotFound when the item (or its calls) does not exist under
// that tenant — cross-tenant reads never leak data.
func GetItemUsage(ctx context.Context, pool *pgxpool.Pool, tenantID, product, workItemID string) (ItemUsage, error) {
    if tenantID == "" {
        return ItemUsage{}, fmt.Errorf("tenant is required (cross-tenant wildcards are rejected)")
    }
    u := ItemUsage{
        SchemaVersion:     SchemaVersion,
        AccountingVersion: AccountingVersion,
        TenantID:          tenantID,
        WorkItemID:        workItemID,
        AsOf:              time.Now().UTC(),
    }
    var acceptedAt *time.Time
    err := pool.QueryRow(ctx, `
        SELECT product, task_type, outcome, first_seen_at, accepted_at
        FROM task_items WHERE tenant_id = $1 AND work_item_id = $2
          AND ($3 = '' OR product = $3)`,
        tenantID, workItemID, product).
        Scan(&u.Product, &u.TaskType, &u.Outcome, &u.FirstSeen, &acceptedAt)
    if err != nil {
        if errors.Is(err, pgx.ErrNoRows) {
            return ItemUsage{}, ErrNotFound
        }
        return ItemUsage{}, err
    }
    u.AcceptedAt = acceptedAt

    rows, err := pool.Query(ctx, `
        SELECT COALESCE(attempt_id, ''),
               count(*),
               COALESCE(sum(input_tokens) FILTER (WHERE usage_quality = 'reported'), 0)
                   + COALESCE(sum(output_tokens) FILTER (WHERE usage_quality = 'reported'), 0),
               COALESCE(sum(input_tokens) FILTER (WHERE usage_quality = 'estimated'), 0)
                   + COALESCE(sum(output_tokens) FILTER (WHERE usage_quality = 'estimated'), 0),
               count(*) FILTER (WHERE usage_quality = 'unknown'),
               count(*) FILTER (WHERE usage_quality = 'confirmed_zero')
        FROM task_call_events
        WHERE tenant_id = $1 AND work_item_id = $2
        GROUP BY 1 ORDER BY 1`, tenantID, workItemID)
    if err != nil {
        return ItemUsage{}, err
    }
    defer rows.Close()
    for rows.Next() {
        var s StageUsage
        if err := rows.Scan(&s.AttemptID, &s.ModelCalls, &s.KnownTokens,
            &s.EstimatedTokens, &s.UnknownCalls, &s.ZeroConfirmedCalls); err != nil {
            return ItemUsage{}, err
        }
        u.Stages = append(u.Stages, s)
        u.Attempts++
        u.ModelCalls += s.ModelCalls
        u.KnownTokens += s.KnownTokens
        u.EstimatedTokens += s.EstimatedTokens
        u.UnknownCalls += s.UnknownCalls
        u.ZeroConfirmedCalls += s.ZeroConfirmedCalls
    }
    if err := rows.Err(); err != nil {
        return ItemUsage{}, err
    }
    if err := pool.QueryRow(ctx, `
        SELECT COALESCE(sum(cache_read_tokens), 0)
        FROM task_call_events WHERE tenant_id = $1 AND work_item_id = $2`,
        tenantID, workItemID).Scan(&u.CacheReadTokens); err != nil {
        return ItemUsage{}, err
    }
    u.Completeness = "complete"
    if u.UnknownCalls > 0 || u.ModelCalls == 0 {
        u.Completeness = "partial"
    }
    u.KnownLowerBound = u.UnknownCalls > 0
    u.Comparable = u.Completeness == "complete" && u.Outcome != "pending"
    return u, nil
}

// CohortUsage aggregates one cohort (plan: items grouped by arm/experiment
// label) — the building block of compare_cohort.
type CohortUsage struct {
    Label            string `json:"label"`
    SampleCount      int    `json:"sample_count"`
    AcceptedCount    int    `json:"accepted_count"`
    RejectedCount    int    `json:"rejected_count"`
    KnownTokens      int64  `json:"known_tokens"`
    EstimatedTokens  int64  `json:"estimated_tokens"`
    UnknownCalls     int    `json:"unknown_calls"`
    TokensPerAccepted int64 `json:"tokens_per_accepted_item"` // lower bound when incomplete
    Complete         bool   `json:"complete"`
}

// CohortCompare is the compare_cohort(baseline, candidate) output.
type CohortCompare struct {
    SchemaVersion     int          `json:"schema_version"`
    AccountingVersion int          `json:"accounting_version"`
    TenantID          string       `json:"tenant"`
    Baseline          CohortUsage  `json:"baseline"`
    Candidate         CohortUsage  `json:"candidate"`
    // Verdict is suppressed ("insufficient_evidence") whenever either arm
    // is incomplete, has zero accepted items, or coverage is partial —
    // missing data never produces a winner (plan §3.3/§5).
    Verdict    string `json:"verdict"`
    DeltaPct   *float64 `json:"delta_pct,omitempty"`
    AsOf       time.Time `json:"as_of"`
    Comparable bool     `json:"comparable"`
}

// CompareCohorts compares two arm labels under one tenant. Cohorts are
// incomplete when any contributing item has unknown usage or is pending —
// then comparable=false and the verdict stays suppressed.
func CompareCohorts(ctx context.Context, pool *pgxpool.Pool, tenantID, baseline, candidate string) (CohortCompare, error) {
    if tenantID == "" {
        return CohortCompare{}, fmt.Errorf("tenant is required (cross-tenant wildcards are rejected)")
    }
    out := CohortCompare{
        SchemaVersion:     SchemaVersion,
        AccountingVersion: AccountingVersion,
        TenantID:          tenantID,
        AsOf:              time.Now().UTC(),
    }
    for _, label := range []struct {
        name string
        dst  *CohortUsage
    }{{baseline, &out.Baseline}, {candidate, &out.Candidate}} {
        cu, err := cohortUsage(ctx, pool, tenantID, label.name)
        if err != nil {
            return CohortCompare{}, err
        }
        *label.dst = cu
    }
    out.Comparable = out.Baseline.Complete && out.Candidate.Complete &&
        out.Baseline.AcceptedCount > 0 && out.Candidate.AcceptedCount > 0
    out.Verdict = "insufficient_evidence"
    if out.Comparable {
        b := float64(out.Baseline.TokensPerAccepted)
        c := float64(out.Candidate.TokensPerAccepted)
        d := (c - b) / b * 100
        out.DeltaPct = &d
        switch {
        case d <= -10 && out.Candidate.AcceptedCount >= out.Baseline.AcceptedCount:
            out.Verdict = "candidate_more_efficient"
        case d >= 10:
            out.Verdict = "candidate_less_efficient"
        default:
            out.Verdict = "no_material_difference"
        }
    }
    return out, nil
}

func cohortUsage(ctx context.Context, pool *pgxpool.Pool, tenantID, arm string) (CohortUsage, error) {
    cu := CohortUsage{Label: arm, Complete: true}
    if arm == "" {
        return cu, fmt.Errorf("cohort label is required")
    }
    err := pool.QueryRow(ctx, `
        SELECT count(*),
               count(*) FILTER (WHERE outcome = 'accepted'),
               count(*) FILTER (WHERE outcome = 'rejected'),
               count(*) FILTER (WHERE outcome = 'pending')
        FROM task_items
        WHERE tenant_id = $1
          AND (product, work_item_id) IN (
              SELECT product, work_item_id FROM task_call_events
              WHERE tenant_id = $1 AND arm = $2)`,
        tenantID, arm).
        Scan(&cu.SampleCount, &cu.AcceptedCount, &cu.RejectedCount, new(int))
    if err != nil {
        return cu, err
    }
    err = pool.QueryRow(ctx, `
        SELECT COALESCE(sum(input_tokens) FILTER (WHERE usage_quality = 'reported'), 0)
                   + COALESCE(sum(output_tokens) FILTER (WHERE usage_quality = 'reported'), 0),
               COALESCE(sum(input_tokens) FILTER (WHERE usage_quality = 'estimated'), 0)
                   + COALESCE(sum(output_tokens) FILTER (WHERE usage_quality = 'estimated'), 0),
               count(*) FILTER (WHERE usage_quality = 'unknown')
        FROM task_call_events WHERE tenant_id = $1 AND arm = $2`,
        tenantID, arm).
        Scan(&cu.KnownTokens, &cu.EstimatedTokens, &cu.UnknownCalls)
    if err != nil {
        return cu, err
    }
    if cu.AcceptedCount > 0 {
        cu.TokensPerAccepted = cu.KnownTokens / int64(cu.AcceptedCount)
    }
    if cu.UnknownCalls > 0 || cu.SampleCount == 0 ||
        cu.SampleCount != cu.AcceptedCount+cu.RejectedCount {
        cu.Complete = false
    }
    return cu, nil
}

// WeeklyReport is the efficiency-weekly aggregate read surface (plan §4:
// business ops pulls aggregates only — no item bodies, no gateway admin).
type WeeklyReport struct {
    SchemaVersion     int          `json:"schema_version"`
    AccountingVersion int          `json:"accounting_version"`
    TenantID          string       `json:"tenant"`
    Period            string       `json:"period"` // ISO week label, e.g. 2026-W49
    Start             time.Time    `json:"start"`
    End               time.Time    `json:"end"`
    SampleCount       int          `json:"sample_count"`
    AcceptedCount     int          `json:"accepted_count"`
    KnownTokens       int64        `json:"known_tokens"`
    UnknownCalls      int          `json:"unknown_calls"`
    Completeness      string       `json:"completeness"`
    CoveragePct       *float64     `json:"coverage_pct,omitempty"`
    TopCostlyItems    []ItemUsage  `json:"top_costly_items"`
    ReworkItems       []ReworkRow  `json:"rework_items"`
    AsOf              time.Time    `json:"as_of"`
}

// ReworkRow names one rework-heavy item as the weekly action candidate.
type ReworkRow struct {
    WorkItemID  string `json:"work_item"`
    Product     string `json:"product"`
    Attempts    int    `json:"attempts"`
    KnownTokens int64  `json:"known_tokens"`
    Outcome     string `json:"outcome"`
}

// Weekly aggregates one [start, end) window for the tenant. Rework rows
// and costly items link back to the single-item bill (evidence path).
func Weekly(ctx context.Context, pool *pgxpool.Pool, tenantID string, start, end time.Time) (WeeklyReport, error) {
    if tenantID == "" || tenantID == "*" {
        return WeeklyReport{}, fmt.Errorf("tenant is required (cross-tenant wildcards are rejected)")
    }
    if !start.Before(end) {
        return WeeklyReport{}, fmt.Errorf("window end must be after start")
    }
    w := WeeklyReport{
        SchemaVersion:     SchemaVersion,
        AccountingVersion: AccountingVersion,
        TenantID:          tenantID,
        Start:             start.UTC(),
        End:               end.UTC(),
        AsOf:              time.Now().UTC(),
    }
    isoYear, isoWeek := start.ISOWeek()
    w.Period = fmt.Sprintf("%d-W%02d", isoYear, isoWeek)

    err := pool.QueryRow(ctx, `
        SELECT count(DISTINCT i.work_item_id),
               count(DISTINCT i.work_item_id) FILTER (WHERE i.outcome = 'accepted'),
               COALESCE(sum(e.input_tokens) FILTER (WHERE e.usage_quality = 'reported'), 0)
                   + COALESCE(sum(e.output_tokens) FILTER (WHERE e.usage_quality = 'reported'), 0),
               count(*) FILTER (WHERE e.usage_quality = 'unknown'),
               count(*) FILTER (WHERE e.usage_quality IN ('reported', 'confirmed_zero'))
        FROM task_items i
        LEFT JOIN task_call_events e
            ON e.tenant_id = i.tenant_id AND e.product = i.product
            AND e.work_item_id = i.work_item_id AND e.event_time >= $2 AND e.event_time < $3
        WHERE i.tenant_id = $1 AND i.first_seen_at >= $2 AND i.first_seen_at < $3`,
        tenantID, start, end).
        Scan(&w.SampleCount, &w.AcceptedCount, &w.KnownTokens, &w.UnknownCalls, new(int))
    if err != nil {
        return WeeklyReport{}, err
    }
    w.Completeness = "complete"
    if w.UnknownCalls > 0 {
        w.Completeness = "partial"
    }

    // Coverage: share of calls whose usage was actually metered. Disclosed
    // only when the denominator is non-zero (plan: unknown denominators stay
    // unknown, never dressed up as 100%).
    var metered, total int
    if err := pool.QueryRow(ctx, `
        SELECT count(*) FILTER (WHERE usage_quality IN ('reported', 'confirmed_zero')), count(*)
        FROM task_call_events WHERE tenant_id = $1 AND event_time >= $2 AND event_time < $3`,
        tenantID, start, end).Scan(&metered, &total); err != nil {
        return WeeklyReport{}, err
    }
    if total > 0 {
        c := float64(metered) / float64(total) * 100
        w.CoveragePct = &c
    }

    // Rework-heavy items (>=2 attempts) as weekly action candidates.
    rows, err := pool.Query(ctx, `
        SELECT e.work_item_id, MAX(e.product), count(DISTINCT e.attempt_id),
               COALESCE(sum(e.input_tokens) FILTER (WHERE e.usage_quality = 'reported'), 0)
                   + COALESCE(sum(e.output_tokens) FILTER (WHERE e.usage_quality = 'reported'), 0),
               COALESCE(MAX(i.outcome), 'pending')
        FROM task_call_events e
        LEFT JOIN task_items i ON i.tenant_id = e.tenant_id
            AND i.product = e.product AND i.work_item_id = e.work_item_id
        WHERE e.tenant_id = $1 AND e.event_time >= $2 AND e.event_time < $3
        GROUP BY e.work_item_id
        HAVING count(DISTINCT e.attempt_id) >= 2
        ORDER BY 4 DESC LIMIT 5`, tenantID, start, end)
    if err != nil {
        return WeeklyReport{}, err
    }
    defer rows.Close()
    for rows.Next() {
        var r ReworkRow
        if err := rows.Scan(&r.WorkItemID, &r.Product, &r.Attempts, &r.KnownTokens, &r.Outcome); err != nil {
            return WeeklyReport{}, err
        }
        w.ReworkItems = append(w.ReworkItems, r)
    }
    if err := rows.Err(); err != nil {
        return WeeklyReport{}, err
    }
    return w, nil
}
