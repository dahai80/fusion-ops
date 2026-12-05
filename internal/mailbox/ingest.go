package mailbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Config is the mailbox poller configuration (credentials via env only,
// issue #23 req 6).
type Config struct {
	Host     string
	Port     int
	User     string
	Password string
	Mailbox  string // state-table key, e.g. "support"
	Timeout  time.Duration
}

// RunOnce polls the mailbox and ingests every message newer than the
// stored cursor. Returns the number of tickets created.
func RunOnce(ctx context.Context, pool *pgxpool.Pool, cfg Config) (int, error) {
	validity, lastUID, err := loadCursor(ctx, pool, cfg.Mailbox)
	if err != nil {
		return 0, err
	}
	cl, err := dialIMAP(cfg.Host, cfg.Port, cfg.Timeout)
	if err != nil {
		return 0, err
	}
	defer cl.close()
	if err := cl.login(cfg.User, cfg.Password); err != nil {
		return 0, fmt.Errorf("imap login: %w", err)
	}
	validityNow, err := cl.selectInbox()
	if err != nil {
		return 0, err
	}
	if validityNow != validity {
		slog.Info("mailbox uidvalidity changed, resetting cursor",
			"mailbox", cfg.Mailbox, "old", validity, "new", validityNow)
		lastUID = 0
	}
	uids, err := cl.searchUIDs(lastUID)
	if err != nil {
		return 0, err
	}
	msgs, err := cl.fetchUIDs(uids)
	if err != nil {
		return 0, err
	}
	created := 0
	newCursor := lastUID
	failed := false
	for _, m := range msgs {
		if failed {
			// Past the first failure the cursor can no longer advance
			// (a failed mail must not be skipped), so later messages are
			// ingested best-effort only; the next poll re-fetches them
			// and Message-ID dedup makes the replay a no-op.
			if _, err := ingest(ctx, pool, cfg.Mailbox, m); err != nil {
				slog.Error("mailbox: ingest failed", "uid", m.UID, "error", err)
			}
			continue
		}
		n, err := ingest(ctx, pool, cfg.Mailbox, m)
		if err != nil {
			failed = true
			slog.Error("mailbox: ingest failed", "uid", m.UID, "error", err)
			continue
		}
		created += n
		newCursor = m.UID
	}
	if newCursor != lastUID {
		if err := saveCursor(ctx, pool, cfg.Mailbox, validityNow, newCursor); err != nil {
			return created, err
		}
	}
	if len(msgs) > 0 {
		slog.Info("mailbox: poll done", "mailbox", cfg.Mailbox, "fetched", len(msgs), "created", created)
	}
	return created, nil
}

// ingest stores one raw message as a ticket row; the Message-ID UNIQUE
// constraint is the dedup guard (replays are no-ops).
func ingest(ctx context.Context, pool *pgxpool.Pool, mailbox string, m RawMessage) (int, error) {
	p, err := ParseMessage(m.Data)
	if err != nil {
		return 0, err
	}
	if p.MessageID == "" {
		// No Message-ID: synthesize one from UID so the dedup key holds.
		p.MessageID = fmt.Sprintf("%s-uid-%d@mailbox", mailbox, m.UID)
	}
	received := m.Internal
	if received.IsZero() {
		received = time.Now()
	}
	tags := Classify(p.Subject, p.BodyText)
	if len(tags) == 0 && IsNotification(p) {
		tags = []string{"notification"}
	}
	if tags == nil { // pgx encodes a nil slice as NULL; the column is NOT NULL
		tags = []string{}
	}
	att, _ := json.Marshal(p.Attachments)
	ct, err := pool.Exec(ctx, `
        INSERT INTO support_tickets
            (message_id, in_reply_to, from_addr, subject, body_text, tags, attachments, status, received_at)
        VALUES ($1, $2, $3, $4, $5, $6, $7, 'new', $8)
        ON CONFLICT (message_id) DO NOTHING`,
		p.MessageID, p.InReplyTo, p.From, p.Subject, p.BodyText, tags, att, received)
	if err != nil {
		return 0, err
	}
	return int(ct.RowsAffected()), nil
}

func loadCursor(ctx context.Context, pool *pgxpool.Pool, mailbox string) (int64, int64, error) {
	var validity, lastUID int64
	err := pool.QueryRow(ctx,
		`SELECT uidvalidity, last_uid FROM mailbox_state WHERE mailbox = $1`, mailbox).
		Scan(&validity, &lastUID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, err
	}
	return validity, lastUID, nil
}

func saveCursor(ctx context.Context, pool *pgxpool.Pool, mailbox string, validity, lastUID int64) error {
	_, err := pool.Exec(ctx, `
        INSERT INTO mailbox_state (mailbox, uidvalidity, last_uid, updated_at)
        VALUES ($1, $2, $3, now())
        ON CONFLICT (mailbox) DO UPDATE
        SET uidvalidity = EXCLUDED.uidvalidity, last_uid = EXCLUDED.last_uid, updated_at = now()`,
		mailbox, validity, lastUID)
	return err
}
