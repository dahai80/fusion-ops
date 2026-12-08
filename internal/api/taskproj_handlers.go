package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/dahai80/fusion-ops/internal/taskproj"
)

// Task-efficiency read surface (issue #30, plan §3.6): aggregates and the
// single-item bill only. Every handler pins one tenant — an empty or
// wildcard tenant is rejected so cross-tenant reads are impossible.

func (s *Server) handleTaskUsage(w http.ResponseWriter, r *http.Request) {
	tenant := r.URL.Query().Get("tenant")
	item := r.URL.Query().Get("item")
	product := r.URL.Query().Get("product")
	if tenant == "" || tenant == "*" {
		writeErr(w, http.StatusBadRequest, "tenant is required (wildcards rejected)")
		return
	}
	if item == "" {
		writeErr(w, http.StatusBadRequest, "item is required")
		return
	}
	u, err := taskproj.GetItemUsage(r.Context(), s.pool, tenant, product, item)
	if err != nil {
		if errors.Is(err, taskproj.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "work item not found under tenant")
			return
		}
		slog.Error("task usage read failed", "error", err)
		writeErr(w, http.StatusInternalServerError, "task usage read failed")
		return
	}
	writeJSON(w, http.StatusOK, u)
}

// handleTaskItems serves the tenant-pinned work-item discovery list
// (issue #32): recent items with outcome + completeness hint, newest first.
func (s *Server) handleTaskItems(w http.ResponseWriter, r *http.Request) {
	tenant := r.URL.Query().Get("tenant")
	if tenant == "" || tenant == "*" {
		writeErr(w, http.StatusBadRequest, "tenant is required (wildcards rejected)")
		return
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 || limit > 200 {
		limit = 50
	}
	items, err := taskproj.ListItems(r.Context(), s.pool, tenant, r.URL.Query().Get("product"), limit)
	if err != nil {
		slog.Error("task items list failed", "error", err)
		writeErr(w, http.StatusInternalServerError, "task items list failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

func (s *Server) handleTaskCohortCompare(w http.ResponseWriter, r *http.Request) {
	tenant := r.URL.Query().Get("tenant")
	baseline := r.URL.Query().Get("baseline")
	candidate := r.URL.Query().Get("candidate")
	if tenant == "" || tenant == "*" {
		writeErr(w, http.StatusBadRequest, "tenant is required (wildcards rejected)")
		return
	}
	if baseline == "" || candidate == "" {
		writeErr(w, http.StatusBadRequest, "baseline and candidate are required")
		return
	}
	c, err := taskproj.CompareCohorts(r.Context(), s.pool, tenant, baseline, candidate)
	if err != nil {
		slog.Error("cohort compare failed", "error", err)
		writeErr(w, http.StatusInternalServerError, "cohort compare failed")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleTaskWeekly(w http.ResponseWriter, r *http.Request) {
	tenant := r.URL.Query().Get("tenant")
	if tenant == "" || tenant == "*" {
		writeErr(w, http.StatusBadRequest, "tenant is required (wildcards rejected)")
		return
	}
	startS := r.URL.Query().Get("start")
	endS := r.URL.Query().Get("end")
	if startS == "" || endS == "" {
		writeErr(w, http.StatusBadRequest, "start and end (RFC3339 or YYYY-MM-DD) are required")
		return
	}
	start, err := parseDay(startS)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid start")
		return
	}
	end, err := parseDay(endS)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid end")
		return
	}
	rep, err := taskproj.Weekly(r.Context(), s.pool, tenant, start, end)
	if err != nil {
		slog.Error("task weekly failed", "error", err)
		writeErr(w, http.StatusInternalServerError, "task weekly failed")
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func parseDay(s string) (time.Time, error) {
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}
