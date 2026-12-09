package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dahai80/fusion-ops/internal/testutil"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Issue #35: push heartbeat ingest — token gate, status validation,
// ping parsing, and the ops_events row shape the Mac probe watches.

func newPushServer(t *testing.T) (*httptest.Server, *pgxpool.Pool) {
	t.Helper()
	t.Setenv("FUSION_OPS_PUSH_TOKENS", "tok1:nightly,tok2:broker")
	pool := testutil.Fresh(t)
	s := NewServer(pool)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts, pool
}

func TestPushHeartbeatValidation(t *testing.T) {
	ts, _ := newPushServer(t)
	for _, c := range []struct {
		url    string
		method string
		want   int
	}{
		{"/api/push/tok1?status=up&ping=120", http.MethodPost, http.StatusOK},
		{"/api/push/tok1?ping=0", http.MethodGet, http.StatusOK},
		{"/api/push/tok1?status=down&msg=job%20crashed", http.MethodPost, http.StatusOK},
		{"/api/push/unknown?status=up", http.MethodPost, http.StatusNotFound},
		{"/api/push/tok1?status=sideways", http.MethodPost, http.StatusBadRequest},
		{"/api/push/tok1?ping=-5", http.MethodPost, http.StatusBadRequest},
		{"/api/push/tok1?ping=abc", http.MethodPost, http.StatusBadRequest},
	} {
		req, _ := http.NewRequest(c.method, ts.URL+c.url, nil)
		rec := httptest.NewRecorder()
		ts.Config.Handler.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s %s = %d, want %d", c.method, c.url, rec.Code, c.want)
		}
	}
}

func TestPushHeartbeatPersistsRowShape(t *testing.T) {
	ts, pool := newPushServer(t)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/push/tok1?status=down&msg=job+crashed&ping=250", nil)
	rec := httptest.NewRecorder()
	ts.Config.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("push = %d", rec.Code)
	}

	rows, err := pool.Query(context.Background(),
		`SELECT source, event_type, latency_ms, payload FROM ops_events WHERE source = 'push'`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		var source, eventType string
		var latency *int64
		var raw []byte
		if err := rows.Scan(&source, &eventType, &latency, &raw); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if source != "push" || eventType != "health_probe" {
			t.Errorf("row = %s/%s", source, eventType)
		}
		if latency == nil || *latency != 250 {
			t.Errorf("latency = %v, want 250", latency)
		}
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("payload decode: %v", err)
		}
		if payload["probe"] != "push:nightly" {
			t.Errorf("probe = %v", payload["probe"])
		}
		if payload["ok"] != false {
			t.Errorf("ok = %v, want false for status=down", payload["ok"])
		}
		if payload["detail"] != "heartbeat down: job crashed" {
			t.Errorf("detail = %v", payload["detail"])
		}
	}
	if count != 1 {
		t.Fatalf("rows = %d, want 1", count)
	}
}

func TestParsePushTokens(t *testing.T) {
	tokens := ParsePushTokens("tok1:nightly, tok2:broker:prod, , bad")
	if len(tokens) != 2 {
		t.Fatalf("got %+v", tokens)
	}
	if tokens["tok1"] != "nightly" {
		t.Errorf("tok1 = %q", tokens["tok1"])
	}
	// Value may contain colons: split on the FIRST colon only.
	if tokens["tok2"] != "broker:prod" {
		t.Errorf("tok2 = %q", tokens["tok2"])
	}
	if _, ok := tokens["bad"]; ok {
		t.Error("entry without colon must be ignored")
	}
	if len(ParsePushTokens("")) != 0 {
		t.Error("empty env must yield empty map")
	}
}
