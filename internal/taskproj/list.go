package taskproj

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ItemSummary is one row of the tenant-pinned work-item list (issue #32):
// identity + outcome plus a per-item completeness hint aggregated from the
// call events. Missing values stay null/zero — never coerced.
type ItemSummary struct {
	TenantID     string     `json:"tenant_id"`
	Product      string     `json:"product"`
	WorkItemID   string     `json:"work_item_id"`
	TaskType     string     `json:"task_type"`
	BusinessRef  string     `json:"business_ref"`
	Outcome      string     `json:"outcome"`
	AcceptedAt   *time.Time `json:"accepted_at"`
	FirstSeenAt  time.Time  `json:"first_seen_at"`
	ModelCalls   int64      `json:"model_calls"`
	UnknownCalls int64      `json:"unknown_calls"`
	KnownTokens  int64      `json:"known_tokens"`
}

// ListItems returns recent work items under one tenant, newest first by
// first_seen_at. product filters when non-empty; limit clamps to [1,200].
func ListItems(ctx context.Context, pool *pgxpool.Pool, tenantID, product string, limit int) ([]ItemSummary, error) {
	if tenantID == "" || tenantID == "*" {
		return nil, ErrNotFound
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	rows, err := pool.Query(ctx, `
        SELECT i.tenant_id, i.product, i.work_item_id, i.task_type, i.business_ref,
               i.outcome, i.accepted_at, i.first_seen_at,
               COALESCE(c.calls, 0), COALESCE(c.unknown_calls, 0), COALESCE(c.known_tokens, 0)
        FROM task_items i
        LEFT JOIN LATERAL (
            SELECT count(*) AS calls,
                   count(*) FILTER (WHERE usage_quality = 'unknown') AS unknown_calls,
                   COALESCE(sum(COALESCE(input_tokens, 0) + COALESCE(output_tokens, 0)), 0) AS known_tokens
            FROM task_call_events e
            WHERE e.tenant_id = i.tenant_id AND e.work_item_id = i.work_item_id
        ) c ON true
        WHERE i.tenant_id = $1 AND ($2 = '' OR i.product = $2)
        ORDER BY i.first_seen_at DESC, i.work_item_id DESC
        LIMIT $3`, tenantID, product, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ItemSummary{}
	for rows.Next() {
		var s ItemSummary
		if err := rows.Scan(&s.TenantID, &s.Product, &s.WorkItemID, &s.TaskType, &s.BusinessRef,
			&s.Outcome, &s.AcceptedAt, &s.FirstSeenAt,
			&s.ModelCalls, &s.UnknownCalls, &s.KnownTokens); err != nil {
			return nil, err
		}
		items = append(items, s)
	}
	return items, rows.Err()
}
