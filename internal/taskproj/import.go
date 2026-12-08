package taskproj

import (
    "bufio"
    "context"
    "encoding/json"
    "fmt"
    "log/slog"
    "os"
    "time"

    "github.com/jackc/pgx/v5/pgxpool"
)

// ImportFile ingests one JSONL export (metadata-only facts) produced by a
// service-side read-only exporter. One record per line:
//
//	{"tenant": "t1", "source": "cowork", "watermark": {"last_event_id": "...", "last_event_time": "..."},
//	 "items": [{...work item fields...}], "events": [{...call fields...}]}
//
// Lines in the fusion-bench accounting bill format (bench#142, detected by
// the "model_calls" key) are routed to ImportBenchBill under billSource.
// The watermark in the record is saved only after every row of the record
// upserted cleanly, so a failed import replays the whole file idempotently
// ((tenant, source, event_id) conflicts are no-ops).
func ImportFile(ctx context.Context, pool *pgxpool.Pool, path, billSource, settlementSource string) (eventsInserted int, itemsUpserted int, err error) {
    f, err := os.Open(path)
    if err != nil {
        return 0, 0, fmt.Errorf("open export: %w", err)
    }
    defer f.Close()
    sc := bufio.NewScanner(f)
    sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
    lineN := 0
    for sc.Scan() {
        lineN++
        line := sc.Bytes()
        if len(line) == 0 {
            continue
        }
        if isBenchBill(line) {
            n, items, berr := ImportBenchBill(ctx, pool, line, billSource)
            eventsInserted += n
            itemsUpserted += items
            if berr != nil {
                return eventsInserted, itemsUpserted, fmt.Errorf("line %d: %w", lineN, berr)
            }
            slog.Info("taskproj: bench bill imported", "line", lineN, "events", n, "items", items)
            continue
        }
        if isSettlement(line) {
            n, _, serr := ImportSettlementBatch(ctx, pool, line, settlementSource)
            eventsInserted += n
            if serr != nil {
                return eventsInserted, itemsUpserted, fmt.Errorf("line %d: %w", lineN, serr)
            }
            slog.Info("taskproj: settlements imported", "line", lineN, "events", n)
            continue
        }
        var rec struct {
            Tenant    string `json:"tenant"`
            Source    string `json:"source"`
            Watermark *struct {
                LastEventID   string `json:"last_event_id"`
                LastEventTime string `json:"last_event_time"`
            } `json:"watermark"`
            Items  []Item  `json:"items"`
            Events []Event `json:"events"`
        }
        if err := json.Unmarshal(line, &rec); err != nil {
            return eventsInserted, itemsUpserted, fmt.Errorf("line %d: %w", lineN, err)
        }
        n, err := UpsertEvents(ctx, pool, rec.Tenant, rec.Source, rec.Events)
        eventsInserted += n
        if err != nil {
            return eventsInserted, itemsUpserted, fmt.Errorf("line %d: %w", lineN, err)
        }
        for _, it := range rec.Items {
            if err := UpsertItem(ctx, pool, it); err != nil {
                return eventsInserted, itemsUpserted, fmt.Errorf("line %d: %w", lineN, err)
            }
            itemsUpserted++
        }
        if rec.Watermark != nil {
            ts := time.Unix(0, 0)
            if rec.Watermark.LastEventTime != "" {
                if t, perr := time.Parse(time.RFC3339, rec.Watermark.LastEventTime); perr == nil {
                    ts = t
                }
            }
            if err := SaveWatermark(ctx, pool, Watermark{
                TenantID: rec.Tenant, Source: rec.Source,
                LastEventID: rec.Watermark.LastEventID, LastEventTime: ts,
            }); err != nil {
                return eventsInserted, itemsUpserted, fmt.Errorf("line %d: watermark: %w", lineN, err)
            }
        }
        slog.Info("taskproj: record imported", "line", lineN, "tenant", rec.Tenant,
            "source", rec.Source, "events", len(rec.Events), "items", len(rec.Items))
    }
    return eventsInserted, itemsUpserted, sc.Err()
}

// isBenchBill sniffs one line for the bench bill format (bench#142): the
// "model_calls" key only exists there, never in the native record.
func isBenchBill(line []byte) bool {
    var probe map[string]json.RawMessage
    if err := json.Unmarshal(line, &probe); err != nil {
        return false
    }
    _, ok := probe["model_calls"]
    return ok
}

// isSettlement sniffs one line for the harness stage-1b settlement format
// (harness#279): "request_id" on single records, "settlements" on batches —
// neither key exists in the native or bench formats.
func isSettlement(line []byte) bool {
    var probe map[string]json.RawMessage
    if err := json.Unmarshal(line, &probe); err != nil {
        return false
    }
    _, ok := probe["request_id"]
    if !ok {
        _, ok = probe["settlements"]
    }
    return ok
}
