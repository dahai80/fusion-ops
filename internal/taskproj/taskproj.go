package taskproj

import (
    "context"
    "errors"
    "fmt"
    "time"

    "github.com/jackc/pgx/v5"
    "github.com/jackc/pgx/v5/pgxpool"
)

// Task-efficiency projection (issue #30, plan §3.6/§4): idempotent upsert of
// metadata-only work-item and model-call facts, watermarked incremental
// export support, and the read contracts (item usage bill, cohort compare,
// weekly aggregate). Accounting invariants: unknown usage is never coerced
// to 0 (NULL tokens), aborted/missing usage renders as lower bounds, and
// incomplete cohorts suppress winner verdicts.

const (
    // SchemaVersion bumps when the projection tables change shape.
    SchemaVersion = 1
    // AccountingVersion bumps when the billing/completeness rules change —
    // snapshots computed under different rules are not comparable.
    AccountingVersion = 1
)

// Usage quality sources (plan §3.2).
const (
    QualityReported     = "reported"
    QualityEstimated    = "estimated"
    QualityUnknown      = "unknown"
    QualityConfirmedZero = "confirmed_zero"
)

// Event is one metadata-only model-call fact to project.
type Event struct {
    EventID          string `json:"event_id"`
    Product          string `json:"product"`
    WorkItemID       string `json:"work_item_id"`
    AttemptID        string `json:"attempt_id"`
    LogicalCallID    string `json:"logical_call_id"`
    TraceID          string `json:"trace_id"`
    Arm              string `json:"arm"`
    Model            string `json:"model"`
    InputTokens      *int64 `json:"input_tokens"` // nil = unknown (never 0)
    OutputTokens     *int64 `json:"output_tokens"`
    CacheReadTokens  *int64 `json:"cache_read_tokens"`
    CacheWriteTokens *int64 `json:"cache_write_tokens"`
    UsageQuality     string `json:"usage_quality"`
    Status           string `json:"status"`
    EventTime        time.Time `json:"event_time"`
}

// Item is the work-item projection row (acceptance outcome lives here).
type Item struct {
    TenantID               string     `json:"tenant_id"`
    Product                string     `json:"product"`
    WorkItemID             string     `json:"work_item_id"`
    TaskType               string     `json:"task_type"`
    BusinessRef            string     `json:"business_ref"`
    AcceptanceRuleVersion  string     `json:"acceptance_rule_version"`
    Outcome                string     `json:"outcome"`
    OutcomeVersion         string     `json:"outcome_version"`
    AcceptedAt             *time.Time `json:"accepted_at"`
}

// Watermark is the per-(tenant, source) export cursor.
type Watermark struct {
    TenantID      string
    Source        string
    LastEventID   string
    LastEventTime time.Time
}

// ErrNotFound marks a read that matched nothing under the caller's tenant.
var ErrNotFound = errors.New("task projection: not found under tenant")

// UpsertEvents projects a batch of call events for one (tenant, source).
// Replay-safe: (tenant, source, event_id) conflicts are no-ops and a
// logical_call_id already projected from any source is skipped, so the
// same call reported by two planes lands exactly once (plan §4). Returns
// the number of rows actually inserted.
func UpsertEvents(ctx context.Context, pool *pgxpool.Pool, tenantID, source string, events []Event) (int, error) {
    if tenantID == "" || source == "" {
        return 0, fmt.Errorf("tenant and source are required")
    }
    inserted := 0
    for _, e := range events {
        if e.WorkItemID == "" || e.EventID == "" {
            return inserted, fmt.Errorf("event %q: work_item_id and event_id are required", e.EventID)
        }
        if e.UsageQuality == "" {
            e.UsageQuality = QualityUnknown
        }
        var n int64
        err := pool.QueryRow(ctx, `
            WITH probe AS (
                SELECT 1 AS ok
                WHERE NOT EXISTS (
                    SELECT 1 FROM task_call_events
                    WHERE tenant_id = $1 AND logical_call_id = $3 AND logical_call_id <> ''
                )
            )
            INSERT INTO task_call_events
                (tenant_id, source, event_id, product, work_item_id, attempt_id,
                 logical_call_id, trace_id, arm, model,
                 input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
                 usage_quality, status, event_time, schema_version)
            SELECT $1, $2, $4, $5, $6, $7, $3, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18
            FROM probe
            ON CONFLICT (tenant_id, source, event_id) DO NOTHING
            RETURNING 1`,
            tenantID, source, e.LogicalCallID, e.EventID, e.Product, e.WorkItemID,
            e.AttemptID, e.TraceID, e.Arm, e.Model,
            e.InputTokens, e.OutputTokens, e.CacheReadTokens, e.CacheWriteTokens,
            e.UsageQuality, e.Status, e.EventTime, SchemaVersion,
        ).Scan(&n)
        if err != nil && !errors.Is(err, pgx.ErrNoRows) {
            return inserted, fmt.Errorf("upsert event %q: %w", e.EventID, err)
        }
        inserted += int(n)
    }
    return inserted, nil
}

// UpsertItem projects work-item identity + acceptance outcome.
func UpsertItem(ctx context.Context, pool *pgxpool.Pool, it Item) error {
    if it.TenantID == "" || it.Product == "" || it.WorkItemID == "" {
        return fmt.Errorf("tenant, product and work_item_id are required")
    }
    if it.Outcome == "" {
        it.Outcome = "pending"
    }
    _, err := pool.Exec(ctx, `
        INSERT INTO task_items
            (tenant_id, product, work_item_id, task_type, business_ref,
             acceptance_rule_version, outcome, outcome_version, accepted_at, schema_version)
        VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
        ON CONFLICT (tenant_id, product, work_item_id) DO UPDATE SET
            task_type = EXCLUDED.task_type,
            business_ref = EXCLUDED.business_ref,
            acceptance_rule_version = EXCLUDED.acceptance_rule_version,
            outcome = EXCLUDED.outcome,
            outcome_version = EXCLUDED.outcome_version,
            accepted_at = EXCLUDED.accepted_at,
            schema_version = EXCLUDED.schema_version,
            updated_at = now()`,
        it.TenantID, it.Product, it.WorkItemID, it.TaskType, it.BusinessRef,
        it.AcceptanceRuleVersion, it.Outcome, it.OutcomeVersion, it.AcceptedAt, SchemaVersion)
    return err
}

// LoadWatermark / SaveWatermark back the incremental export cursor.
func LoadWatermark(ctx context.Context, pool *pgxpool.Pool, tenantID, source string) (Watermark, error) {
    var w Watermark
    err := pool.QueryRow(ctx,
        `SELECT tenant_id, source, last_event_id, last_event_time
         FROM task_export_watermarks WHERE tenant_id = $1 AND source = $2`,
        tenantID, source).Scan(&w.TenantID, &w.Source, &w.LastEventID, &w.LastEventTime)
    if errors.Is(err, pgx.ErrNoRows) {
        return Watermark{TenantID: tenantID, Source: source, LastEventTime: time.Unix(0, 0)}, nil
    }
    return w, err
}

func SaveWatermark(ctx context.Context, pool *pgxpool.Pool, w Watermark) error {
    _, err := pool.Exec(ctx, `
        INSERT INTO task_export_watermarks (tenant_id, source, last_event_id, last_event_time, updated_at)
        VALUES ($1, $2, $3, $4, now())
        ON CONFLICT (tenant_id, source) DO UPDATE
        SET last_event_id = EXCLUDED.last_event_id,
            last_event_time = EXCLUDED.last_event_time,
            updated_at = now()`,
        w.TenantID, w.Source, w.LastEventID, w.LastEventTime)
    return err
}
