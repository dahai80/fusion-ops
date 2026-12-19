package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/dahai80/fusion-ops/internal/cluster"
	"github.com/dahai80/fusion-ops/internal/desensitize"
	"github.com/dahai80/fusion-ops/internal/retention"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Server exposes the Loop C threshold API consumed by fusion-autotest#55
// plus operational endpoints. Binds localhost only — front traffic goes
// through fusion-gateway (:11432), never exposed directly.
type Server struct {
	pool *pgxpool.Pool
	// Read-only JSON file surfaces (issue #32). Empty = surface
	// unavailable; handlers answer 503 rather than pretending.
	evalReportsDir      string
	episodeManifestsDir string
	pushTokens          map[string]string
}

func NewServer(pool *pgxpool.Pool) *Server {
	return &Server{
		pool:                pool,
		evalReportsDir:      os.Getenv("FUSION_OPS_EVAL_REPORTS_DIR"),
		episodeManifestsDir: os.Getenv("FUSION_OPS_EPISODE_MANIFESTS_DIR"),
		pushTokens:          ParsePushTokens(os.Getenv("FUSION_OPS_PUSH_TOKENS")),
	}
}

// Handler exposes the router for httptest and embedding.
func (s *Server) Handler() http.Handler { return s.routes() }

func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleModuleDocument)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /api/clusters", s.handleClusters)
	mux.HandleFunc("POST /api/clusters/backfill", s.handleBackfill)
	mux.HandleFunc("POST /api/clusters/close", s.handleClose)
	mux.HandleFunc("POST /api/jobs/retention", s.handleRetention)
	mux.HandleFunc("GET /api/reports", s.handleReports)
	mux.HandleFunc("GET /api/reports/{id}", s.handleReport)
	mux.HandleFunc("GET /api/tickets", s.handleTickets)
	mux.HandleFunc("GET /api/tickets/summary", s.handleTicketSummary)
	mux.HandleFunc("POST /api/tickets/{id}/status", s.handleTicketStatus)
	mux.HandleFunc("GET /api/task-usage", s.handleTaskUsage)
	mux.HandleFunc("GET /api/task-items", s.handleTaskItems)
	mux.HandleFunc("GET /api/task-cohort-compare", s.handleTaskCohortCompare)
	mux.HandleFunc("GET /api/task-weekly", s.handleTaskWeekly)
	mux.HandleFunc("GET /api/eval-reports", s.handleEvalReports)
	mux.HandleFunc("GET /api/eval-reports/{name}", s.handleEvalReport)
	mux.HandleFunc("GET /api/episode-manifests", s.handleEpisodeManifests)
	mux.HandleFunc("GET /api/episode-manifests/{name}", s.handleEpisodeManifest)
	mux.HandleFunc("POST /api/push/{token}", s.handlePush)
	mux.HandleFunc("GET /api/push/{token}", s.handlePush)
	return mux
}

// Run starts the HTTP server; blocks until ctx is cancelled or ListenAndServe
// fails.
func (s *Server) Run(ctx context.Context, addr string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	// Graceful shutdown on SIGTERM/SIGINT: without this the process hung
	// in ListenAndServe until systemd SIGKILLed it 90s later.
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	slog.Info("api server listening", "addr", addr)
	err := srv.ListenAndServe()
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("write response", "error", err)
	}
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := s.pool.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "down", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleClusters serves the threshold query: GET /api/clusters?threshold=5&hours=24.
// Output is audited PII-free: signature text passes desensitize v1 before it
// is served (issue #3 req 4).
func (s *Server) handleClusters(w http.ResponseWriter, r *http.Request) {
	threshold := int64(5)
	if v := r.URL.Query().Get("threshold"); v != "" {
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil || parsed < 1 {
			writeErr(w, http.StatusBadRequest, "threshold must be a positive integer")
			return
		}
		threshold = parsed
	}
	window := 24 * time.Hour
	if v := r.URL.Query().Get("hours"); v != "" {
		parsed, err := strconv.ParseFloat(v, 64)
		if err != nil || parsed <= 0 {
			writeErr(w, http.StatusBadRequest, "hours must be a positive number")
			return
		}
		window = time.Duration(parsed * float64(time.Hour))
	}
	issues, err := cluster.Threshold(r.Context(), s.pool, threshold, window)
	if err != nil {
		slog.Error("threshold query failed", "error", err)
		writeErr(w, http.StatusInternalServerError, "threshold query failed")
		return
	}
	for i := range issues {
		issues[i].Signature = desensitize.Text(issues[i].Signature)
		issues[i].ClusterKey = desensitize.Text(issues[i].ClusterKey)
	}
	writeJSON(w, http.StatusOK, map[string]any{"clusters": issues, "count": len(issues)})
}

func (s *Server) handleBackfill(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClusterKey string `json:"cluster_key"`
		IssueURL   string `json:"issue_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ClusterKey == "" || req.IssueURL == "" {
		writeErr(w, http.StatusBadRequest, "cluster_key and issue_url are required")
		return
	}
	if err := cluster.Backfill(r.Context(), s.pool, req.ClusterKey, req.IssueURL); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "backfilled", "cluster_key": req.ClusterKey})
}

func (s *Server) handleClose(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClusterKey string `json:"cluster_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ClusterKey == "" {
		writeErr(w, http.StatusBadRequest, "cluster_key is required")
		return
	}
	if err := cluster.Close(r.Context(), s.pool, req.ClusterKey); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "closed", "cluster_key": req.ClusterKey})
}

// handleRetention triggers one cleanup pass on demand (supervisor invokes the
// jobs binary nightly; this endpoint exists for drills and manual runs).
func (s *Server) handleRetention(w http.ResponseWriter, r *http.Request) {
	res, err := retention.Run(r.Context(), s.pool)
	if err != nil {
		slog.Error("retention job failed", "error", err)
		writeErr(w, http.StatusInternalServerError, "retention job failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// validReportKinds mirrors the ops_reports.kind CHECK (migrations 0007 +
// 0010): cluster-ops cadence plus the business-ops kinds (issue #29,
// consumed by the web-shell#208 panel).
var validReportKinds = map[string]bool{
	"daily": true, "weekly": true, "monthly": true,
	"business-daily": true, "business-weekly": true, "business-monthly": true,
}

// handleReports lists published reports (web-shell#206): newest first,
// optionally filtered by kind. Metadata only — the body rides the detail
// endpoint so list views stay light.
func (s *Server) handleReports(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed < 1 || parsed > 200 {
			writeErr(w, http.StatusBadRequest, "limit must be an integer in [1,200]")
			return
		}
		limit = parsed
	}
	kind := r.URL.Query().Get("kind")
	if kind != "" && !validReportKinds[kind] {
		writeErr(w, http.StatusBadRequest,
			"kind must be daily|weekly|monthly|business-daily|business-weekly|business-monthly")
		return
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT id, kind, period, title, created_at FROM ops_reports
		WHERE ($1 = '' OR kind = $1)
		ORDER BY created_at DESC LIMIT $2`, kind, limit)
	if err != nil {
		slog.Error("reports list failed", "error", err)
		writeErr(w, http.StatusInternalServerError, "reports query failed")
		return
	}
	defer rows.Close()
	type reportMeta struct {
		ID        int64     `json:"id"`
		Kind      string    `json:"kind"`
		Period    string    `json:"period"`
		Title     string    `json:"title"`
		CreatedAt time.Time `json:"created_at"`
	}
	reports := []reportMeta{}
	for rows.Next() {
		var m reportMeta
		if err := rows.Scan(&m.ID, &m.Kind, &m.Period, &m.Title, &m.CreatedAt); err != nil {
			slog.Error("reports list scan failed", "error", err)
			writeErr(w, http.StatusInternalServerError, "reports query failed")
			return
		}
		reports = append(reports, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{"reports": reports, "count": len(reports)})
}

// handleReport serves one full report body (web-shell#206 detail view).
func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeErr(w, http.StatusBadRequest, "id must be a positive integer")
		return
	}
	var kind, period, title, body string
	var createdAt time.Time
	err = s.pool.QueryRow(r.Context(), `
		SELECT kind, period, title, body_md, created_at FROM ops_reports WHERE id = $1`, id).
		Scan(&kind, &period, &title, &body, &createdAt)
	if err != nil {
		writeErr(w, http.StatusNotFound, "report not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "kind": kind, "period": period, "title": title,
		"body_md": body, "created_at": createdAt,
	})
}

// handleTickets lists support tickets (issue #23): newest first, filtered
// by status. Output passes desensitize v1 — bodies/subjects may carry PII.
func (s *Server) handleTickets(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed < 1 || parsed > 200 {
			writeErr(w, http.StatusBadRequest, "limit must be an integer in [1,200]")
			return
		}
		limit = parsed
	}
	status := r.URL.Query().Get("status")
	if status != "" && status != "new" && status != "replied" && status != "closed" {
		writeErr(w, http.StatusBadRequest, "status must be new|replied|closed")
		return
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT id, from_addr, subject, body_text, tags, status, received_at
		FROM support_tickets
		WHERE ($1 = '' OR status = $1)
		ORDER BY received_at DESC LIMIT $2`, status, limit)
	if err != nil {
		slog.Error("tickets list failed", "error", err)
		writeErr(w, http.StatusInternalServerError, "tickets query failed")
		return
	}
	defer rows.Close()
	type ticket struct {
		ID         int64     `json:"id"`
		From       string    `json:"from"`
		Subject    string    `json:"subject"`
		Body       string    `json:"body"`
		Tags       []string  `json:"tags"`
		Status     string    `json:"status"`
		ReceivedAt time.Time `json:"received_at"`
	}
	tickets := []ticket{}
	for rows.Next() {
		var t ticket
		var from, subject, body string
		if err := rows.Scan(&t.ID, &from, &subject, &body, &t.Tags, &t.Status, &t.ReceivedAt); err != nil {
			slog.Error("tickets list scan failed", "error", err)
			writeErr(w, http.StatusInternalServerError, "tickets query failed")
			return
		}
		t.From, t.Subject, t.Body = desensitize.Text(from), desensitize.Text(subject), desensitize.Text(body)
		tickets = append(tickets, t)
	}
	writeJSON(w, http.StatusOK, map[string]any{"tickets": tickets, "count": len(tickets)})
}

// handleTicketStatus moves one ticket along new → replied → closed and
// stamps the transition time (replies stay human; the console records it).
func (s *Server) handleTicketStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeErr(w, http.StatusBadRequest, "id must be a positive integer")
		return
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "json body required")
		return
	}
	if req.Status != "replied" && req.Status != "closed" {
		writeErr(w, http.StatusBadRequest, "status must be replied|closed")
		return
	}
	col := "replied_at"
	if req.Status == "closed" {
		col = "closed_at"
	}
	ct, err := s.pool.Exec(r.Context(),
		`UPDATE support_tickets SET status = $2, `+col+` = now() WHERE id = $1`, id, req.Status)
	if err != nil {
		slog.Error("ticket status update failed", "id", id, "error", err)
		writeErr(w, http.StatusInternalServerError, "ticket update failed")
		return
	}
	if ct.RowsAffected() == 0 {
		writeErr(w, http.StatusNotFound, "ticket not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": req.Status})
}

// handleTicketSummary serves the daily mailbox aggregate consumed by the
// business-ops report (issue #23 req 5): received/replied per day + backlog.
func (s *Server) handleTicketSummary(w http.ResponseWriter, r *http.Request) {
	days := 7
	if v := r.URL.Query().Get("days"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed < 1 || parsed > 90 {
			writeErr(w, http.StatusBadRequest, "days must be an integer in [1,90]")
			return
		}
		days = parsed
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT (received_at AT TIME ZONE 'Asia/Shanghai')::date AS day,
		       count(*) AS received,
		       count(*) FILTER (WHERE status <> 'new') AS handled
		FROM support_tickets
		WHERE received_at >= now() - ($1 || ' days')::interval
		GROUP BY 1 ORDER BY 1`, strconv.Itoa(days))
	if err != nil {
		slog.Error("ticket summary failed", "error", err)
		writeErr(w, http.StatusInternalServerError, "ticket summary failed")
		return
	}
	defer rows.Close()
	type dayRow struct {
		Day      string `json:"day"`
		Received int64  `json:"received"`
		Handled  int64  `json:"handled"`
	}
	perDay := []dayRow{}
	var total, backlog int64
	for rows.Next() {
		var d dayRow
		var day time.Time
		if err := rows.Scan(&day, &d.Received, &d.Handled); err != nil {
			slog.Error("ticket summary scan failed", "error", err)
			writeErr(w, http.StatusInternalServerError, "ticket summary failed")
			return
		}
		d.Day = day.Format("2006-01-02")
		perDay = append(perDay, d)
		total += d.Received
	}
	if err := s.pool.QueryRow(r.Context(),
		`SELECT count(*) FROM support_tickets WHERE status = 'new'`).Scan(&backlog); err != nil {
		slog.Error("ticket backlog failed", "error", err)
		writeErr(w, http.StatusInternalServerError, "ticket summary failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"days": perDay, "total": total, "backlog": backlog,
	})
}
