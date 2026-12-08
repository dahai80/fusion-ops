package taskproj

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/dahai80/fusion-ops/internal/testutil"
)

func i64(v int64) *int64 { return &v }

func ev(id, item string, mods ...func(*Event)) Event {
	e := Event{
		EventID: id, WorkItemID: item, Product: "factory",
		AttemptID: "a1", LogicalCallID: "call-" + id, Arm: "baseline",
		UsageQuality: QualityReported, Status: "ok",
		InputTokens: i64(100), OutputTokens: i64(50),
		EventTime: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
	}
	for _, m := range mods {
		m(&e)
	}
	return e
}

func TestUpsertEventsIdempotentAndCallKeyDedupe(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	n, err := UpsertEvents(ctx, pool, "t1", "cowork", []Event{ev("e1", "W1"), ev("e2", "W1")})
	if err != nil || n != 2 {
		t.Fatalf("first: n=%d err=%v", n, err)
	}
	// Same (tenant, source, event_id) replay: no-op.
	n, err = UpsertEvents(ctx, pool, "t1", "cowork", []Event{ev("e1", "W1")})
	if err != nil || n != 0 {
		t.Fatalf("replay: n=%d err=%v", n, err)
	}
	// Same logical call, different source (gateway plane): deduped by call key.
	dup := ev("e1g", "W1", func(e *Event) { e.LogicalCallID = "call-e1" })
	n, err = UpsertEvents(ctx, pool, "t1", "gateway", []Event{dup})
	if err != nil || n != 0 {
		t.Fatalf("call-key dedupe: n=%d err=%v", n, err)
	}
}

func TestUnknownUsageNeverCoercedToZero(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	aborted := ev("e3", "W2", func(e *Event) {
		e.AttemptID = "a2"
		e.InputTokens = nil
		e.OutputTokens = nil
		e.UsageQuality = QualityUnknown
		e.Status = "aborted"
	})
	if _, err := UpsertEvents(ctx, pool, "t1", "cowork", []Event{aborted}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := UpsertItem(ctx, pool, Item{TenantID: "t1", Product: "factory", WorkItemID: "W2", Outcome: "accepted"}); err != nil {
		t.Fatalf("item: %v", err)
	}
	u, err := GetItemUsage(ctx, pool, "t1", "", "W2")
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if u.KnownTokens != 0 && u.KnownLowerBound {
		t.Errorf("known tokens = %d", u.KnownTokens)
	}
	if u.KnownTokens != 0 {
		t.Errorf("known tokens = %d, want 0 (lower bound, not lie)", u.KnownTokens)
	}
	if u.UnknownCalls != 1 || u.Completeness != "partial" || !u.KnownLowerBound || u.Comparable {
		t.Errorf("usage = %+v", u)
	}
	var in, out *int64
	if err := pool.QueryRow(ctx,
		`SELECT input_tokens, output_tokens FROM task_call_events WHERE event_id='e3'`).Scan(&in, &out); err != nil {
		t.Fatalf("row: %v", err)
	}
	if in != nil || out != nil {
		t.Errorf("unknown usage stored as non-NULL: %v %v", in, out)
	}
}

func TestCrossTenantReadRejected(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	if _, err := UpsertEvents(ctx, pool, "tenant-a", "cowork", []Event{ev("e1", "W1")}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := UpsertItem(ctx, pool, Item{TenantID: "tenant-a", Product: "factory", WorkItemID: "W1", Outcome: "accepted"}); err != nil {
		t.Fatalf("item: %v", err)
	}
	// Other tenant: not found — no leak.
	if _, err := GetItemUsage(ctx, pool, "tenant-b", "", "W1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("cross-tenant read err = %v, want ErrNotFound", err)
	}
	// Wildcard tenant: rejected outright.
	if _, err := GetItemUsage(ctx, pool, "", "", "W1"); err == nil {
		t.Error("wildcard tenant accepted")
	}
	if _, err := CompareCohorts(ctx, pool, "", "a", "b"); err == nil {
		t.Error("wildcard tenant accepted in compare")
	}
	if _, err := Weekly(ctx, pool, "*", time.Now(), time.Now().Add(time.Hour)); err == nil {
		t.Error("wildcard tenant accepted in weekly")
	}
}

func TestCompareCohortsSuppressesIncompleteVerdicts(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	seed := func(arm, item string, accepted bool, unknown bool) {
		q := QualityReported
		var in *int64 = i64(100)
		if unknown {
			q = QualityUnknown
			in = nil
		}
		e := ev("e-"+item, item, func(e *Event) { e.Arm = arm; e.UsageQuality = q; e.InputTokens = in })
		if _, err := UpsertEvents(ctx, pool, "t1", "cowork", []Event{e}); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		outcome := "accepted"
		if !accepted {
			outcome = "rejected"
		}
		if err := UpsertItem(ctx, pool, Item{TenantID: "t1", Product: "factory", WorkItemID: item, Outcome: outcome}); err != nil {
			t.Fatalf("item: %v", err)
		}
	}
	// Complete baseline (2 accepted x 150 tokens = 150/accepted) vs
	// incomplete candidate (unknown usage): comparable=false, verdict
	// suppressed.
	seed("baseline", "B1", true, false)
	seed("baseline", "B2", true, false)
	seed("candidate", "C1", true, true)
	c, err := CompareCohorts(ctx, pool, "t1", "baseline", "candidate")
	if err != nil {
		t.Fatalf("compare: %v", err)
	}
	if c.Comparable || c.Verdict != "insufficient_evidence" || c.DeltaPct != nil {
		t.Errorf("incomplete compare = %+v", c)
	}
	// Complete both: candidate half the tokens per accepted item
	// (C2 confirmed_zero, still in the accepted denominator).
	seed("candidate", "C2", true, false)
	if _, err := pool.Exec(ctx,
		`UPDATE task_call_events SET usage_quality = 'confirmed_zero', input_tokens = NULL, output_tokens = NULL WHERE work_item_id = 'C1'`); err != nil {
		t.Fatalf("zero C1: %v", err)
	}
	c, err = CompareCohorts(ctx, pool, "t1", "baseline", "candidate")
	if err != nil {
		t.Fatalf("compare2: %v", err)
	}
	if !c.Comparable || c.Verdict != "candidate_more_efficient" || c.DeltaPct == nil || *c.DeltaPct > -10 {
		t.Errorf("complete compare = %+v", c)
	}
	if c.Baseline.TokensPerAccepted != 150 || c.Candidate.TokensPerAccepted != 75 {
		t.Errorf("per-accepted: base=%d cand=%d, want 150/75",
			c.Baseline.TokensPerAccepted, c.Candidate.TokensPerAccepted)
	}
}

func TestWeeklyAggregatesAndRework(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	// Window anchored to "now" (first_seen_at defaults to now()): a fixed
	// date goes stale the next day. ISO week label asserted dynamically.
	start := time.Now().UTC().Truncate(24 * time.Hour)
	end := start.AddDate(0, 0, 1)
	isoYear, isoWeek := start.ISOWeek()
	wantPeriod := fmt.Sprintf("%d-W%02d", isoYear, isoWeek)
	// W1: 3 attempts (2 distinct), reported, 900 tokens.
	for i, att := range []string{"a1", "a1", "a2"} {
		e := ev("w1-"+string(rune('0'+i)), "W1", func(e *Event) {
			e.AttemptID = att
			e.EventTime = start.Add(time.Hour)
		})
		if _, err := UpsertEvents(ctx, pool, "t1", "cowork", []Event{e}); err != nil {
			t.Fatalf("upsert: %v", err)
		}
	}
	if err := UpsertItem(ctx, pool, Item{TenantID: "t1", Product: "factory", WorkItemID: "W1", Outcome: "accepted"}); err != nil {
		t.Fatalf("item: %v", err)
	}
	w, err := Weekly(ctx, pool, "t1", start, end)
	if err != nil {
		t.Fatalf("weekly: %v", err)
	}
	if w.Period != wantPeriod || w.SampleCount != 1 || w.AcceptedCount != 1 || w.KnownTokens != 450 {
		t.Errorf("weekly = %+v", w)
	}
	if w.CoveragePct == nil || *w.CoveragePct != 100 {
		t.Errorf("coverage = %v", w.CoveragePct)
	}
	if len(w.ReworkItems) != 1 || w.ReworkItems[0].WorkItemID != "W1" || w.ReworkItems[0].Attempts != 2 {
		t.Errorf("rework = %+v", w.ReworkItems)
	}
}

func TestWatermarkRoundtripAndImportFile(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	if _, err := LoadWatermark(ctx, pool, "t1", "cowork"); err != nil {
		t.Fatalf("empty watermark: %v", err)
	}
	ts := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if err := SaveWatermark(ctx, pool, Watermark{TenantID: "t1", Source: "cowork", LastEventID: "e9", LastEventTime: ts}); err != nil {
		t.Fatalf("save: %v", err)
	}
	w, err := LoadWatermark(ctx, pool, "t1", "cowork")
	if err != nil || w.LastEventID != "e9" || !w.LastEventTime.Equal(ts) {
		t.Fatalf("roundtrip: %+v %v", w, err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "export.jsonl")
	body := `{"tenant":"t1","source":"cowork","events":[{"event_id":"i1","work_item_id":"W9","product":"factory","event_time":"2026-12-01T10:00:00Z","usage_quality":"reported","input_tokens":10,"output_tokens":5}],"items":[{"tenant_id":"t1","product":"factory","work_item_id":"W9","outcome":"accepted"}],"watermark":{"last_event_id":"i1","last_event_time":"2026-12-01T10:00:00Z"}}` + "\n"
	if err := os.WriteFile(path, []byte(body+body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	n, items, err := ImportFile(ctx, pool, path, "bench", "harness")
	if err != nil || n != 1 { // events dedupe on replay, items upsert idempotently
		t.Fatalf("import: n=%d items=%d err=%v", n, items, err)
	}
	if items != 2 { // item counter = processed (UpsertItem has no row-diff)
		t.Errorf("items=%d, want 2", items)
	}
}

func TestImportBenchBillFormat(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	// Mirrors the fusion-bench#142 golden layout (stream-abort-unknown):
	// one reported call, one unknown call with literal 0 tokens, plus the
	// bench field vocabulary (final_status, accepted_rule_version,
	// upstream_call_id, usage_source).
	bill := `{"schema_version":"1.0.0","accounting_version":"1.0.0","cohort":"g1","work_item":{"tenant_id":"tb","product":"compare-suite","work_item_id":"wi-1","business_ref":"task/1","task_type":"code-fix","accepted_rule_version":"verify-v1","final_status":"cancelled","final_status_at":"2026-12-07T12:10:00Z"},"attempts":[{"attempt_id":"att-1","trace_id":"tr-1","arm":"own","started_at":"2026-12-07T12:05:00Z"}],"model_calls":[{"logical_call_id":"c1","upstream_call_id":"up-1","work_item_id":"wi-1","attempt_id":"att-1","model":"m1","usage_source":"reported","input_tokens":5000,"output_tokens":0},{"logical_call_id":"c2","upstream_call_id":"up-2","work_item_id":"wi-1","attempt_id":"att-1","model":"m1","usage_source":"unknown","input_tokens":0,"output_tokens":0}],"outcomes":[{"work_item_id":"wi-1","status":"cancelled","decided_at":"2026-12-07T12:10:00Z"}]}` + "\n"
	dir := t.TempDir()
	path := filepath.Join(dir, "bill.jsonl")
	if err := os.WriteFile(path, []byte(bill+bill), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	n, items, err := ImportFile(ctx, pool, path, "bench", "harness")
	if err != nil || n != 2 || items != 2 {
		t.Fatalf("import: n=%d items=%d err=%v", n, items, err)
	}
	// Unknown call must be stored with NULL tokens (bench carries literal 0).
	var in, out *int64
	if err := pool.QueryRow(ctx,
		`SELECT input_tokens, output_tokens FROM task_call_events WHERE event_id='up-2'`).Scan(&in, &out); err != nil {
		t.Fatalf("row: %v", err)
	}
	if in != nil || out != nil {
		t.Errorf("unknown usage stored as non-NULL: %v %v", in, out)
	}
	// Field mapping + attempt join.
	var arm, trace, quality string
	if err := pool.QueryRow(ctx,
		`SELECT arm, trace_id, usage_quality FROM task_call_events WHERE event_id='up-1'`).Scan(&arm, &trace, &quality); err != nil {
		t.Fatalf("row: %v", err)
	}
	if arm != "own" || trace != "tr-1" || quality != "reported" {
		t.Errorf("mapping: arm=%q trace=%q quality=%q", arm, trace, quality)
	}
	var outcome string
	var acceptedAt *time.Time
	if err := pool.QueryRow(ctx,
		`SELECT outcome, accepted_at FROM task_items WHERE tenant_id='tb' AND work_item_id='wi-1'`).Scan(&outcome, &acceptedAt); err != nil {
		t.Fatalf("item: %v", err)
	}
	if outcome != "cancelled" || acceptedAt == nil {
		t.Errorf("item mapping: outcome=%q accepted_at=%v", outcome, acceptedAt)
	}
}

func TestImportSettlements(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	// Shape mirrors harness budget_settlement.settle() records
	// (stage-1b, harness#279): metrics per stage-0 compute_usage_metrics.
	i64s := func(v int64) string { return strconv.FormatInt(v, 10) }
	rec := func(req string, uncached, cached, visible, reasoning int64) string {
		return `{"tenant":"ts1","work_item_id":"SW1","request_id":"` + req + `","status":"settled","attempt_id":"a1","metrics":{"schema_version":1,"prompt_total":` +
			i64s(cached+uncached) + `,"prompt_cached":` + i64s(cached) + `,"uncached_input":` + i64s(uncached) +
			`,"reasoning":` + i64s(reasoning) + `,"visible_output":` + i64s(visible) + `,"effective_compute":` +
			i64s(uncached+visible+reasoning) + `,"ledger_volume":` + i64s(cached+uncached+visible+reasoning) + `}}`
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "settle.jsonl")
	lines := rec("r1", 300, 700, 80, 20) + "\n" + // reported: E = 400
		rec("r2", 0, 0, 0, 0) + "\n" + // no usage report: unknown, never free
		`{"settlements":[` + rec("r3", 100, 0, 10, 0) + `]}` + "\n" // batch form
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	n, items, err := ImportFile(ctx, pool, path, "bench", "harness")
	if err != nil || n != 3 || items != 0 {
		t.Fatalf("import: n=%d items=%d err=%v", n, items, err)
	}
	// Replay of the same batch: identical totals (idempotent upsert).
	n2, _, err := ImportFile(ctx, pool, path, "bench", "harness")
	if err != nil || n2 != 0 {
		t.Fatalf("replay: n=%d err=%v", n2, err)
	}
	// Settlements carry no outcomes — the item row arrives via the
	// outcome-bearing formats; seed it to read the bill.
	if err := UpsertItem(ctx, pool, Item{TenantID: "ts1", Product: "harness", WorkItemID: "SW1", Outcome: "pending"}); err != nil {
		t.Fatalf("item: %v", err)
	}
	u, err := GetItemUsage(ctx, pool, "ts1", "", "SW1")
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	// r1: uncached 300 + (visible 80 + reasoning 20) = 400 known; r3: 110.
	if u.KnownTokens != 510 || u.ModelCalls != 3 || u.UnknownCalls != 1 {
		t.Errorf("usage = known=%d calls=%d unknown=%d, want 510/3/1", u.KnownTokens, u.ModelCalls, u.UnknownCalls)
	}
	if u.Completeness != "partial" || !u.KnownLowerBound {
		t.Errorf("completeness=%s lower_bound=%v, want partial/true", u.Completeness, u.KnownLowerBound)
	}
	var in *int64
	if err := pool.QueryRow(ctx,
		`SELECT input_tokens FROM task_call_events WHERE event_id='r2'`).Scan(&in); err != nil || in != nil {
		t.Errorf("missing-cost event not NULL: %v %v", in, err)
	}
}

func TestListItemsTenantPinnedWithHint(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	if _, err := UpsertEvents(ctx, pool, "tl1", "cowork", []Event{
		ev("l1", "LW1"), ev("l2", "LW1"),
		func() Event {
			e := ev("l3", "LW2")
			e.UsageQuality = QualityUnknown
			e.InputTokens = nil
			e.OutputTokens = nil
			return e
		}(),
		func() Event { e := ev("l4", "LW2"); e.Product = "other"; return e }(),
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := UpsertItem(ctx, pool, Item{TenantID: "tl1", Product: "factory", WorkItemID: "LW1", Outcome: "accepted", TaskType: "code-fix"}); err != nil {
		t.Fatalf("item: %v", err)
	}
	if err := UpsertItem(ctx, pool, Item{TenantID: "tl1", Product: "other", WorkItemID: "LW2", Outcome: "pending"}); err != nil {
		t.Fatalf("item: %v", err)
	}
	// Second tenant stays invisible.
	if err := UpsertItem(ctx, pool, Item{TenantID: "tl2", Product: "factory", WorkItemID: "LW9", Outcome: "accepted"}); err != nil {
		t.Fatalf("item: %v", err)
	}
	items, err := ListItems(ctx, pool, "tl1", "", 50)
	if err != nil || len(items) != 2 {
		t.Fatalf("list: n=%d err=%v", len(items), err)
	}
	if items[0].WorkItemID != "LW2" || items[1].WorkItemID != "LW1" {
		t.Errorf("order = %s,%s, want LW2,LW1 (newest first)", items[0].WorkItemID, items[1].WorkItemID)
	}
	byID := map[string]ItemSummary{}
	for _, it := range items {
		byID[it.WorkItemID] = it
	}
	if byID["LW1"].ModelCalls != 2 || byID["LW1"].KnownTokens != 300 || byID["LW1"].UnknownCalls != 0 {
		t.Errorf("LW1 hint = %+v", byID["LW1"])
	}
	if byID["LW2"].UnknownCalls != 1 || byID["LW2"].KnownTokens != 150 {
		t.Errorf("LW2 hint = %+v (unknown call excluded from known tokens)", byID["LW2"])
	}
	if byID["LW1"].Outcome != "accepted" || byID["LW1"].TaskType != "code-fix" {
		t.Errorf("LW1 outcome = %+v", byID["LW1"])
	}
	// Product filter.
	if items, err := ListItems(ctx, pool, "tl1", "other", 50); err != nil || len(items) != 1 || items[0].WorkItemID != "LW2" {
		t.Errorf("product filter: %d items err=%v", len(items), err)
	}
	// Tenant pinning.
	if items, err := ListItems(ctx, pool, "tl2", "", 50); err != nil || len(items) != 1 || items[0].WorkItemID != "LW9" {
		t.Errorf("other tenant: %d items err=%v", len(items), err)
	}
	if _, err := ListItems(ctx, pool, "", "", 50); err == nil {
		t.Error("empty tenant accepted")
	}
	if _, err := ListItems(ctx, pool, "*", "", 50); err == nil {
		t.Error("wildcard tenant accepted")
	}
}

func TestWildcardTenantPinnedAtLibraryLayer(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	// Real data lives under t1; the wildcard tenant must never see it.
	if _, err := UpsertEvents(ctx, pool, "t1", "cowork", []Event{ev("w1", "W1")}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := UpsertItem(ctx, pool, Item{TenantID: "t1", Product: "factory", WorkItemID: "W1", Outcome: "accepted"}); err != nil {
		t.Fatalf("item: %v", err)
	}
	// GetItemUsage("*"): rejected — no leak of t1 rows.
	if _, err := GetItemUsage(ctx, pool, "*", "", "W1"); err == nil {
		t.Error("wildcard usage accepted")
	}
	// CompareCohorts("*"): rejected outright.
	if _, err := CompareCohorts(ctx, pool, "*", "a", "b"); err == nil {
		t.Error("wildcard compare accepted")
	}
	// Weekly("*"): rejected outright.
	now := time.Now()
	if _, err := Weekly(ctx, pool, "*", now, now.Add(time.Hour)); err == nil {
		t.Error("wildcard weekly accepted")
	}
	// The real tenant still reads fine (control).
	if _, err := GetItemUsage(ctx, pool, "t1", "", "W1"); err != nil {
		t.Errorf("control read failed: %v", err)
	}
}

func TestWeeklyCoverageBranches(t *testing.T) {
	pool := testutil.Fresh(t)
	ctx := context.Background()
	start := time.Now().UTC().Truncate(24 * time.Hour)
	end := start.AddDate(0, 0, 1)

	// Nil-denominator branch: no call events in the window -> CoveragePct
	// stays nil (unknown denominators are never dressed up as 100%).
	if err := UpsertItem(ctx, pool, Item{TenantID: "tw1", Product: "factory", WorkItemID: "NW1", Outcome: "accepted"}); err != nil {
		t.Fatalf("item: %v", err)
	}
	w, err := Weekly(ctx, pool, "tw1", start, end)
	if err != nil {
		t.Fatalf("weekly: %v", err)
	}
	if w.SampleCount != 1 || w.CoveragePct != nil {
		t.Errorf("nil-denominator weekly = %+v", w)
	}

	// Partial coverage branch: 1 reported + 1 unknown call -> 50%, partial.
	reported := ev("wp1", "PW1", func(e *Event) { e.EventTime = start.Add(time.Hour) })
	unknown := ev("wp2", "PW1", func(e *Event) {
		e.EventTime = start.Add(2 * time.Hour)
		e.UsageQuality = QualityUnknown
		e.InputTokens = nil
		e.OutputTokens = nil
	})
	if _, err := UpsertEvents(ctx, pool, "tw2", "cowork", []Event{reported, unknown}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := UpsertItem(ctx, pool, Item{TenantID: "tw2", Product: "factory", WorkItemID: "PW1", Outcome: "accepted"}); err != nil {
		t.Fatalf("item tw2: %v", err)
	}
	w, err = Weekly(ctx, pool, "tw2", start, end)
	if err != nil {
		t.Fatalf("weekly2: %v", err)
	}
	if w.CoveragePct == nil || *w.CoveragePct != 50 {
		t.Errorf("partial coverage = %v, want 50", w.CoveragePct)
	}
	if w.Completeness != "partial" || w.UnknownCalls != 1 {
		t.Errorf("partial weekly = %+v", w)
	}
}
