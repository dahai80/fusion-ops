// fusion-ops-drift runs the host-local drift checks (issue #38 items 3-7)
// and writes one drift_report row into ops_events for the Mac probe to
// watch. Without a DSN it only prints the result (local debugging).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"os"
	"time"

	"github.com/dahai80/fusion-ops/internal/drift"

	"github.com/jackc/pgx/v5"
)

func main() {
	dsn := flag.String("dsn", os.Getenv("FUSION_OPS_DATABASE_URL"), "ops DB DSN for the drift_report row (empty = print only)")
	timeout := flag.Duration("timeout", 2*time.Minute, "overall check timeout")
	flag.Parse()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	cfg := drift.LoadConfig(os.Getenv)
	res := drift.Run(ctx, cfg)
	slog.Info("drift run complete", "line", res.FormatLine())
	for _, c := range res.Checks {
		if !c.OK {
			slog.Warn("drift check failed", "check", c.Name, "detail", c.Detail)
		}
	}

	raw, err := json.Marshal(res)
	if err != nil {
		slog.Error("drift result marshal failed", "error", err)
		os.Exit(1)
	}
	if *dsn == "" {
		os.Stdout.Write(raw)
		os.Stdout.Write([]byte("\n"))
		return
	}
	connCtx, connCancel := context.WithTimeout(ctx, 15*time.Second)
	defer connCancel()
	conn, err := pgx.Connect(connCtx, *dsn)
	if err != nil {
		slog.Error("drift DB connect failed", "error", err)
		os.Exit(2)
	}
	defer conn.Close(connCtx)
	if _, err := conn.Exec(connCtx,
		`INSERT INTO ops_events (source, event_type, payload) VALUES ('ops', 'drift_report', $1)`,
		raw); err != nil {
		slog.Error("drift row insert failed", "error", err)
		os.Exit(2)
	}
	if !res.OK {
		os.Exit(3)
	}
}
