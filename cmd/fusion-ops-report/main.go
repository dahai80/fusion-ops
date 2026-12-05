package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"time"

	"github.com/dahai80/fusion-ops/internal/report"
	"github.com/dahai80/fusion-ops/internal/store"
)

// fusion-ops-report publishes operational reports (issue #24):
// daily always, weekly when run on Monday, monthly when run on the 1st
// (-kind=auto, timer default). One-shot, supervisor/timer style; the
// web-shell report viewer reads the rows through the :11400 API
// (web-shell#206). Usage: fusion-ops-report [-kind=auto|daily|weekly|monthly] [-end=2006-01-02]
func main() {
	dsn := os.Getenv("FUSION_OPS_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://127.0.0.1:5432/fusion_ops?sslmode=disable"
	}
	kind := flag.String("kind", "auto", "report kind: auto|daily|weekly|monthly")
	dir := flag.String("dir", "migrations", "migrations directory")
	endFlag := flag.String("end", "", "window end date 2006-01-02 (exclusive); default = today local midnight")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	pool, err := store.Connect(ctx, dsn)
	if err != nil {
		slog.Error("report: database unavailable", "error", err)
		os.Exit(1)
	}
	defer pool.Close()
	if err := store.Migrate(ctx, pool, *dir); err != nil {
		slog.Error("report: migrate failed", "error", err)
		os.Exit(1)
	}

	end := time.Now()
	if *endFlag != "" {
		end, err = time.ParseInLocation("2006-01-02", *endFlag, time.Local)
		if err != nil {
			slog.Error("report: bad -end date", "value", *endFlag, "error", err)
			os.Exit(2)
		}
	}
	end = end.Truncate(24 * time.Hour)

	kinds, err := resolveKinds(*kind, end)
	if err != nil {
		slog.Error("report: bad -kind", "value", *kind, "error", err)
		os.Exit(2)
	}
	for _, k := range kinds {
		r, err := report.Generate(ctx, pool, k, end)
		if err != nil {
			slog.Error("report: generate failed", "kind", string(k), "error", err)
			os.Exit(1)
		}
		id, err := report.Store(ctx, pool, r)
		if err != nil {
			slog.Error("report: store failed", "kind", string(k), "period", r.Period, "error", err)
			os.Exit(1)
		}
		slog.Info("report: published", "kind", string(k), "period", r.Period, "id", id)
	}
}

// resolveKinds maps the requested kind to the window(s) to publish. auto =
// daily always, weekly when the window end is a Monday (covers Mon..Sun),
// monthly when the window end is the 1st (covers the previous calendar
// month). The VPS timer runs daily at 07:30 with end = today midnight.
func resolveKinds(kind string, end time.Time) ([]report.Kind, error) {
	switch kind {
	case "auto":
		out := []report.Kind{report.Daily}
		if end.Day() == 1 {
			out = append(out, report.Monthly)
		}
		if end.Weekday() == time.Monday {
			out = append(out, report.Weekly)
		}
		return out, nil
	case "daily":
		return []report.Kind{report.Daily}, nil
	case "weekly":
		return []report.Kind{report.Weekly}, nil
	case "monthly":
		return []report.Kind{report.Monthly}, nil
	default:
		return nil, os.ErrInvalid
	}
}
