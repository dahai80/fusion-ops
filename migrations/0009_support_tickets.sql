-- Support mailbox ingestion (issue #23): IMAP-polled support@fusion-mlx.cn
-- messages land here as tickets. message_id UNIQUE = the dedup key
-- (Message-ID header); in_reply_to threads replies; status machine
-- new → replied → closed is console-driven (replies stay human for now).
CREATE TABLE IF NOT EXISTS support_tickets (
    id           BIGSERIAL PRIMARY KEY,
    message_id   TEXT        NOT NULL UNIQUE,
    in_reply_to  TEXT        NOT NULL DEFAULT '',
    from_addr    TEXT        NOT NULL,
    subject      TEXT        NOT NULL DEFAULT '',
    body_text    TEXT        NOT NULL DEFAULT '',
    tags         TEXT[]      NOT NULL DEFAULT '{}',
    attachments  JSONB       NOT NULL DEFAULT '[]',
    status       TEXT        NOT NULL DEFAULT 'new' CHECK (status IN ('new', 'replied', 'closed')),
    received_at  TIMESTAMPTZ NOT NULL,
    replied_at   TIMESTAMPTZ,
    closed_at    TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_support_tickets_status ON support_tickets (status, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_support_tickets_received ON support_tickets (received_at DESC);

-- IMAP poll cursor: per-mailbox UIDVALIDITY + highest UID ingested. A
-- UIDVALIDITY change resets the cursor (mailbox reindex on the server).
CREATE TABLE IF NOT EXISTS mailbox_state (
    mailbox     TEXT PRIMARY KEY,
    uidvalidity BIGINT NOT NULL DEFAULT 0,
    last_uid    BIGINT NOT NULL DEFAULT 0,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
