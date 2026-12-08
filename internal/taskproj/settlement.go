package taskproj

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Stage-1b settlement ingest (RFC-012, harness#279 budget_settlement): one
// settlement record per JSONL line —
//
//	{"tenant":…, "work_item_id":…, "status":…, "request_id":…,
//	 "attempt_id":…, "turn_id":…, "settled_at":…,
//	 "metrics": {"prompt_total","prompt_cached","uncached_input",
//	             "reasoning","visible_output","effective_compute",…}}
//
// or a batch {"settlements":[record,…]}. Mapping onto the projection:
//   - request_id → event_id, dedupe key (tenant, "harness", request_id);
//     replay of an imported batch therefore produces identical totals to a
//     single import (issue #31 acceptance)
//   - stage-0 effective_compute E = uncached_input + completion, so
//     input_tokens = uncached_input (cold), output_tokens =
//     visible_output + reasoning, cache_read_tokens = prompt_cached
//     (tracked, not part of E)
//   - a settlement whose token metrics are all zero/absent is stored as
//     usage_quality "unknown" with NULL tokens — missing cost fields
//     surface as unknown, never free (issue #31); confirmed_zero requires
//     explicit provenance, which stage 1a (fusion-mlx#1915) will attach
func SettlementToEvent(rec settlementRec) (Event, error) {
	if rec.Tenant == "" || rec.WorkItemID == "" || rec.RequestID == "" {
		return Event{}, fmt.Errorf("settlement: tenant, work_item_id and request_id are required")
	}
	m := rec.Metrics
	allZero := m.PromptTotal == 0 && m.VisibleOutput == 0 && m.Reasoning == 0 && m.Uncached == 0
	e := Event{
		EventID:       rec.RequestID,
		WorkItemID:    rec.WorkItemID,
		AttemptID:     rec.AttemptID,
		LogicalCallID: rec.LogicalCallID,
		UsageQuality:  QualityReported,
		Status:        rec.Status,
		EventTime:     rec.SettledAt,
	}
	if e.EventTime.IsZero() {
		e.EventTime = time.Now().UTC()
	}
	// Harness settlements carry no product — stamp the owning plane so
	// item rows (product required by the upsert contract) can join.
	e.Product = rec.Product
	if e.Product == "" {
		e.Product = "harness"
	}
	if allZero {
		e.UsageQuality = QualityUnknown
		return e, nil
	}
	e.InputTokens = &m.Uncached
	out := m.VisibleOutput + m.Reasoning
	e.OutputTokens = &out
	e.CacheReadTokens = &m.PromptCached
	return e, nil
}

type settlementRec struct {
	Tenant        string            `json:"tenant"`
	Product       string            `json:"product"`
	WorkItemID    string            `json:"work_item_id"`
	AttemptID     string            `json:"attempt_id"`
	TurnID        string            `json:"turn_id"`
	RequestID     string            `json:"request_id"`
	LogicalCallID string            `json:"logical_call_id"`
	Status        string            `json:"status"`
	SettledAt     time.Time         `json:"settled_at"`
	Metrics       settlementMetrics `json:"metrics"`
}

type settlementMetrics struct {
	// SchemaVersion is a string ("1.1") in real harness output — kept raw,
	// the projection stamps its own schema_version on read.
	SchemaVersion json.RawMessage `json:"schema_version"`
	PromptTotal   int64           `json:"prompt_total"`
	PromptCached  int64           `json:"prompt_cached"`
	Uncached      int64           `json:"uncached_input"`
	Reasoning     int64           `json:"reasoning"`
	VisibleOutput int64           `json:"visible_output"`
	Effective     int64           `json:"effective_compute"`
	LedgerVolume  int64           `json:"ledger_volume"`
}

// ImportSettlementBatch ingests one settlement batch line. Returns rows
// inserted and items upserted (0 — settlements carry no outcomes).
func ImportSettlementBatch(ctx context.Context, pool *pgxpool.Pool, line []byte, source string) (int, int, error) {
	if source == "" {
		source = "harness"
	}
	var batch struct {
		Settlements []settlementRec `json:"settlements"`
	}
	if err := json.Unmarshal(line, &batch); err != nil {
		return 0, 0, err
	}
	recs := batch.Settlements
	if len(recs) == 0 { // single record line
		var one settlementRec
		if err := json.Unmarshal(line, &one); err != nil {
			return 0, 0, err
		}
		recs = []settlementRec{one}
	}
	events := make([]Event, 0, len(recs))
	tenant := tenantOf(recs)
	for _, r := range recs {
		if r.Tenant != tenant {
			return 0, 0, fmt.Errorf("settlement batch mixes tenants %q and %q — split per tenant", tenant, r.Tenant)
		}
		e, err := SettlementToEvent(r)
		if err != nil {
			return 0, 0, err
		}
		events = append(events, e)
	}
	n, err := UpsertEvents(ctx, pool, tenant, source, events)
	return n, 0, err
}

func tenantOf(recs []settlementRec) string {
	for _, r := range recs {
		if r.Tenant != "" {
			return r.Tenant
		}
	}
	return ""
}
