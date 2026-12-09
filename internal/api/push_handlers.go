package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Push heartbeat surface (issue #35, probe-breadth phase 2): scripts and
// broker devices self-report liveness against a pre-shared token; the Mac
// probe watches the resulting ops_events rows for staleness and alerts
// through the normal debounce pipeline.
//
// Token map comes from FUSION_OPS_PUSH_TOKENS ("token:name,…" — generate
// with `openssl rand -hex 16`); restart to apply changes. Rows land as
// source='push', event_type='health_probe', payload probe="push:<name>".

// ParsePushTokens parses the env value into a token→name map.
func ParsePushTokens(s string) map[string]string {
	tokens := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		i := strings.IndexByte(part, ':')
		if i <= 0 {
			slog.Warn("push token entry ignored: expected token:name", "entry", part)
			continue
		}
		tokens[part[:i]] = part[i+1:]
	}
	return tokens
}

func (s *Server) handlePush(w http.ResponseWriter, r *http.Request) {
	name, ok := s.pushTokens[r.PathValue("token")]
	if !ok {
		writeErr(w, http.StatusNotFound, "unknown push token")
		return
	}
	q := r.URL.Query()
	status := q.Get("status")
	if status == "" {
		status = "up"
	}
	if status != "up" && status != "down" {
		writeErr(w, http.StatusBadRequest, "status must be up or down")
		return
	}
	msg := q.Get("msg")
	if msg == "" {
		// POST bodies may carry the message instead (curl --data).
		msg = r.FormValue("msg")
	}
	var ping int64
	if v := q.Get("ping"); v != "" {
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil || parsed < 0 {
			writeErr(w, http.StatusBadRequest, "ping must be a non-negative integer (ms)")
			return
		}
		ping = parsed
	}
	detail := "heartbeat " + status
	if msg != "" {
		detail += ": " + msg
	}
	payload, _ := json.Marshal(map[string]any{
		"probe":      "push:" + name,
		"ok":         status == "up",
		"latency_ms": ping,
		"detail":     detail,
		"ts":         time.Now().UTC().Format(time.RFC3339),
	})
	if _, err := s.pool.Exec(r.Context(),
		`INSERT INTO ops_events (source, event_type, latency_ms, payload)
		 VALUES ('push', 'health_probe', $1, $2::jsonb)`, ping, string(payload)); err != nil {
		slog.Error("push heartbeat persist failed", "name", name, "error", err)
		writeErr(w, http.StatusInternalServerError, "heartbeat persist failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": status == "up", "probe": "push:" + name})
}
