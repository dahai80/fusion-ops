package taskproj

import (
    "context"
    "encoding/json"
    "fmt"
    "time"

    "github.com/jackc/pgx/v5/pgxpool"
)

// Bench-bill ingest (fusion-bench#142 accounting format, schema_version
// 1.0.0): one bill per JSONL line —
//
//	{"schema_version":"1.0.0","accounting_version":"1.0.0","cohort":"…",
//	 "work_item":{…},"attempts":[…],"model_calls":[…],"outcomes":[…]}
//
// Field mapping to the fusion_ops projection (bench schema is canonical per
// the task-efficiency plan §7 item 1):
//   - work_item.final_status → outcome, final_status_at → accepted_at,
//     accepted_rule_version → acceptance_rule_version
//   - model_call.upstream_call_id → event_id (fallback logical_call_id),
//     usage_source → usage_quality; usage_source "unknown" is stored with
//     NULL tokens (bench bills carry a literal 0 for unknown — plan §3.2
//     forbids accounting that as zero), "confirmed_zero" keeps its 0
//   - arm/trace_id come from the matching attempt record; event_time falls
//     back to the attempt started_at (bench calls carry no timestamp)
//
// Bills carry no watermark — the native JSONL path (import.go) stays the
// incremental/exporter contract.
type benchBill struct {
    WorkItem benchItem    `json:"work_item"`
    Attempts []benchAtt   `json:"attempts"`
    Calls    []benchCall  `json:"model_calls"`
    Outcomes []benchOut   `json:"outcomes"`
}

type benchItem struct {
    TenantID             string `json:"tenant_id"`
    Product              string `json:"product"`
    WorkItemID           string `json:"work_item_id"`
    TaskType             string `json:"task_type"`
    BusinessRef          string `json:"business_ref"`
    AcceptedRuleVersion  string `json:"accepted_rule_version"`
    FinalStatus          string `json:"final_status"`
    FinalStatusAt        string `json:"final_status_at"`
}

type benchAtt struct {
    AttemptID string `json:"attempt_id"`
    TraceID   string `json:"trace_id"`
    Arm       string `json:"arm"`
    StartedAt string `json:"started_at"`
}

type benchCall struct {
    LogicalCallID   string `json:"logical_call_id"`
    UpstreamCallID  string `json:"upstream_call_id"`
    WorkItemID      string `json:"work_item_id"`
    AttemptID       string `json:"attempt_id"`
    Model           string `json:"model"`
    UsageSource     string `json:"usage_source"`
    InputTokens     int64  `json:"input_tokens"`
    OutputTokens    int64  `json:"output_tokens"`
}

type benchOut struct {
    WorkItemID string `json:"work_item_id"`
    Status     string `json:"status"`
    DecidedAt  string `json:"decided_at"`
}

// ImportBenchBill ingests one bench-format bill line under the given source
// label. Returns rows inserted/upserted.
func ImportBenchBill(ctx context.Context, pool *pgxpool.Pool, line []byte, source string) (int, int, error) {
    var b benchBill
    if err := json.Unmarshal(line, &b); err != nil {
        return 0, 0, err
    }
    if b.WorkItem.TenantID == "" || b.WorkItem.WorkItemID == "" {
        return 0, 0, fmt.Errorf("bill: work_item.tenant_id and work_item_id are required")
    }
    if source == "" {
        source = "bench"
    }

    atts := map[string]benchAtt{}
    starts := map[string]time.Time{}
    for _, a := range b.Attempts {
        atts[a.AttemptID] = a
        if t, err := time.Parse(time.RFC3339, a.StartedAt); err == nil {
            starts[a.AttemptID] = t
        }
    }

    events := make([]Event, 0, len(b.Calls))
    for _, c := range b.Calls {
        id := c.UpstreamCallID
        if id == "" {
            id = c.LogicalCallID
        }
        q := c.UsageSource
        switch q {
        case QualityReported, QualityEstimated, QualityUnknown, QualityConfirmedZero:
        default:
            q = QualityUnknown
        }
        e := Event{
            EventID:       id,
            Product:       b.WorkItem.Product,
            WorkItemID:    c.WorkItemID,
            AttemptID:     c.AttemptID,
            LogicalCallID: c.LogicalCallID,
            TraceID:       atts[c.AttemptID].TraceID,
            Arm:           atts[c.AttemptID].Arm,
            Model:         c.Model,
            UsageQuality:  q,
            Status:        "ok",
            EventTime:     starts[c.AttemptID],
        }
        if e.EventTime.IsZero() {
            e.EventTime = time.Now().UTC()
        }
        if q != QualityUnknown {
            e.InputTokens = &c.InputTokens
            e.OutputTokens = &c.OutputTokens
        }
        events = append(events, e)
    }
    n, err := UpsertEvents(ctx, pool, b.WorkItem.TenantID, source, events)
    if err != nil {
        return n, 0, err
    }

    outcome := b.WorkItem.FinalStatus
    if outcome == "" && len(b.Outcomes) > 0 {
        outcome = b.Outcomes[len(b.Outcomes)-1].Status
    }
    it := Item{
        TenantID:              b.WorkItem.TenantID,
        Product:               b.WorkItem.Product,
        WorkItemID:            b.WorkItem.WorkItemID,
        TaskType:              b.WorkItem.TaskType,
        BusinessRef:           b.WorkItem.BusinessRef,
        AcceptanceRuleVersion: b.WorkItem.AcceptedRuleVersion,
        Outcome:               outcome,
    }
    if t, err := time.Parse(time.RFC3339, b.WorkItem.FinalStatusAt); err == nil {
        it.AcceptedAt = &t
    } else if len(b.Outcomes) > 0 {
        if t, err := time.Parse(time.RFC3339, b.Outcomes[len(b.Outcomes)-1].DecidedAt); err == nil {
            it.AcceptedAt = &t
        }
    }
    if err := UpsertItem(ctx, pool, it); err != nil {
        return n, 0, err
    }
    return n, 1, nil
}
