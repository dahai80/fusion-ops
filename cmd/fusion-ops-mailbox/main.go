package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/dahai80/fusion-ops/internal/mailbox"
	"github.com/dahai80/fusion-ops/internal/store"
)

// fusion-ops-mailbox polls the support mailbox over IMAP and ingests new
// messages as support_tickets rows (issue #23). Credentials come from the
// environment only: FUSION_MAIL_IMAP_HOST / _PORT / _USER / _PASSWORD.
// One-shot (supervisor/timer style), VPS timer every 15 minutes.
func main() {
	dsn := os.Getenv("FUSION_OPS_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://127.0.0.1:5432/fusion_ops?sslmode=disable"
	}
	cfg := mailbox.Config{
		Host:     os.Getenv("FUSION_MAIL_IMAP_HOST"),
		Port:     993,
		User:     os.Getenv("FUSION_MAIL_IMAP_USER"),
		Password: os.Getenv("FUSION_MAIL_IMAP_PASSWORD"),
		Mailbox:  "support",
		Timeout:  60 * time.Second,
	}
	if v := os.Getenv("FUSION_MAIL_IMAP_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			cfg.Port = p
		}
	}
	once := flag.Bool("once", true, "one poll pass (only mode for now)")
	flag.Parse()
	if !*once {
		slog.Error("mailbox: only -once mode is supported")
		os.Exit(2)
	}
	if cfg.Host == "" || cfg.User == "" || cfg.Password == "" {
		slog.Error("mailbox: FUSION_MAIL_IMAP_HOST/_USER/_PASSWORD are required")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool, err := store.Connect(ctx, dsn)
	if err != nil {
		slog.Error("mailbox: database unavailable", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	n, err := mailbox.RunOnce(ctx, pool, cfg)
	if err != nil {
		slog.Error("mailbox: poll failed", "error", err)
		os.Exit(1)
	}
	slog.Info("mailbox: pass complete", "tickets_created", n)
}
