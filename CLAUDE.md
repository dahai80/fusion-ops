# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project

fusion-ops owns the `fusion_ops` PostgreSQL database and the ops-data flywheel backend (architecture/fusion-flywheel-1119.md, Loop A/C): schema v1 + migrations, failure clustering into `mined_issues`, retention/cleanup jobs, desensitize v1 regex layer, blackbox site-health probe.

Go 1.26. Part of the Fusion monorepo workspace (`/Users/dahai/fusion`); workspace rules (port registry, DB-1~DB-10 conventions, English-only GitHub artifacts) apply. Conventions mirror fusion-commerce (pgx/v5, advisory-locked idempotent migrations).

## Commands

```bash
go build ./...
go test ./...              # per-package test DBs, auto-created; skips if no local PG
go test ./internal/desensitize/   # pure unit tests, no DB
go run ./cmd/migrate       # apply migrations (admin role needed for first apply)
go run ./cmd/fusion-ops    # API server on 127.0.0.1:11400 (registered port)
go run ./cmd/fusion-ops-job -job=retention|cluster|migrate|taskproj   # one-shot jobs for supervisor T2
go run ./cmd/fusion-ops-probe -once   # single health-probe round
```

## Architecture

- `migrations/` — numbered SQL, `schema_migrations` bookkeeping + advisory lock (`internal/store.Migrate`). First apply needs CREATE (admin role); app role `fusion_ops_app` holds DML only.
- `internal/store` — Connect/Migrate + fail-closed privilege probe (`ProbePrivileges` catalog check + `ProbeCanary` rolled-back roundtrip). Server refuses to start when probe fails.
- `internal/cluster` — watermark-based clustering (`MAX(last_event_id)` global watermark; late events below it are not retro-clustered). `cluster_key = source|error_signature` (payload `error_signature` wins, else `event_type:status`). States: new → open (issue backfilled) → closed; only `new` clusters appear in threshold query.
- `internal/retention` — batched deletes: `ops_events` raw 90d, `ops_prompts.prompt_text` 180d (hash persists), `drop_counters` monthly rollup into `ops_events` as `emitter_drop` (idempotent).
- `internal/desensitize` — regex-only PII scrub (v1, flywheel §3). All API output passes it; raw PII never persisted into `mined_issues`.
- `internal/api` — stdlib net/http, localhost bind only; front traffic goes through fusion-gateway.
- `internal/testutil` — `Fresh(t)` recreates the per-package test DB + applies migrations.
- `internal/probe` — blackbox site-health probe (issue #4): HTTP paths (2xx + non-empty body), TLS expiry (FAIL <14d), DNS vs expected IP. Debounce: FAIL only after 2 consecutive rounds; recovery notice after alerted episode; prober-down sentinel (control-domain lookup) skips verdicts. `cmd/fusion-ops-probe -once` is stateless — verdict state seeds from ops_events history (`LoadLastResults` + `LoadActiveAlerts`) so supervisor one-shot runs continue episodes.
- `cmd/fusion-ops-probe` — probe daemon (5m) / one-shot; alert payloads = 2 consecutive failing results; optional `FUSION_OPS_ALERT_WEBHOOK` POSTs to the supervisor channel.

## Environment facts (verified 2026-11-19)

- **Prod ops store (single source of truth, issue #5)**: VPS (`ssh fusion-vps`) PostgreSQL 16 `fusion_ops`. Jobs + API server run there under systemd (`/opt/fusion-ops/`, deployed by `scripts/deploy-vps.sh`); Mac keeps only the blackbox probe (launchd `com.fusion.ops-probe`) writing through a kept-alive SSH tunnel (`127.0.0.1:15432` → VPS PG). Mac local PG is dev-only.
- App role `fusion_ops_app` holds DML only; passwords live in `/opt/fusion-ops/env/fusion-ops.env` (VPS, root:ops 640) and `~/.fusion-ops/env` (Mac, 600); generator copy in `deploy/env/` (git-ignored). Never commit credentials.
- Mac probe env (`~/.fusion-ops/env`) sets `FUSION_OPS_ALERT_WEBHOOK` (fusion-sv ingest `:9100/api/v1/alerts/ingest`, issue #6), `FUSION_OPS_ALERT_PUSH_URL` (dedicated ntfy topic, issue #8 — high-entropy topic names + one producer class per topic) and `FUSION_OPS_EXPECTED_SITE_IP=47.82.117.121` — DNS probe verifies instead of skipping. Mac fusion-sv `alert_url` pushes supervisor-wide alerts to a separate ntfy topic (secret topic names live only in runtime configs, issue #7).
- Port 11400 registered in architecture/port-registry.yaml (11436 is fusion-rag — do not use).
- Gateway emitter writes `public.ops_events` v1 (legacy schema dropped, fusion-gateway#692 resolved); fusion-core Python emitter alignment still open (fusion-core#58).
- Test DBs are per-package (`fusion_ops_test_<pkg>` via `testutil.Fresh`) — parallel `go test ./...` never collides; no env setup needed.
- Job scheduling on the VPS is systemd timers (Mac fusion-sv T2 jobs for fusion-ops removed in #5); Mac fusion-sv still registers a Stopped `fusion-ops` service entry from supervisor code (start_map.rs) — removal tracked upstream.
- **fusion-broker (issue #10, v0.0.8)**: fusion-link WSS device broker, VPS systemd `fusion-broker.service`, `127.0.0.1:11401`, public via nginx `/link/`. State in `fusion_ops` (`device_registry`, `task_mailbox`, migration 0003). Device provisioning via provision-mode env vars (see docs/operations.md); dispatch via `POST /api/tasks` on localhost. `ops_events` `broker` emitter rows = failures/state transitions only. Device `error` uplinks accepted as `device_error` rows + seq acks (issue #19, v0.0.15); processed uplinks acked so the device outbox stops replaying. Port 11401 registered in port-registry.yaml.
- **fusion-broker read surface (issue #11, migration 0004)**: `GET /api/devices`, `GET /api/tasks[?limit=]`, `GET /api/tasks/{id}`, `GET /api/tasks/{id}/events` (polling v1) behind `FUSION_BROKER_API_KEY` bearer auth; `POST /api/tasks` stays localhost-only. Task machine: queued→dispatched→running→awaiting_local_confirm→completed|failed|expired; device `task.event` uplinks fold into the read model + `task_events` history; device tags (`default-execution`) via `FUSION_BROKER_PROVISION_TAGS`.
- **Cleanup pass (issue #15, migrations 0005/0006)**: `cmd/fusion-ops-clean` + systemd timer (daily 04:10 VPS). Policy JSON `/opt/fusion-ops/env/clean-config.json` (installed first-run, never overwritten; `dry_run: true` default). Include-glob junk sweep with age floor (7d) + per-run budget (2GB); git-tracked files protected via `git ls-files` of every nested repo; every decision audited into `cleanup_audit`; real run refuses to start without the audit DB. Two-stage confirmation (issue #17): real runs write a reviewed plan manifest (sha256 over candidates) and only `-confirm` with a matching re-scanned hash proceeds; confirmed files go to a 7-day quarantine (`manifest.json` keeps original paths) before expiry purge; model weights (`checkpoints/`, `*.safetensors`, `*.gguf`, `*.ckpt`, `*.pt`, `*.pth`) are never candidates.
- **fusion-artifacts-engine (issue #22)**: JSON-RPC artifact store, VPS systemd `fusion-artifacts-engine.service`, `127.0.0.1:11451`, engine source synced to `/opt/fusion-artifacts-engine` with its own venv (deploy-vps.sh ships only the unit file + enables the service). Key + data dir in `/opt/fusion-artifacts-engine/env/engine.env` (root:ops 640); gateway reads the same key via `FUSION_ARTIFACTS_URL`/`FUSION_ARTIFACTS_API_KEY` in `/opt/fusion-gateway/.env` — rotate in both files, restart both units.
- **Ops reports (issue #24)**: `cmd/fusion-ops-report` publishes daily/weekly/monthly reports into `ops_reports` (migration 0007, UNIQUE(kind, period) upsert) from live ops data; template approved in `reports/samples/`. VPS timer `fusion-ops-report.timer` daily 07:30 `-kind=auto` (daily always, weekly when run lands Monday, monthly on the 1st; windows [start,end), trend buckets date_trunc Asia/Shanghai). Read API `GET /api/reports[?kind=][&limit=]` + `GET /api/reports/{id}` on :11400 — consumed by the web-shell report viewer (web-shell#206); kind CHECK widened for `business-*` kinds in migration 0010 (issue #29, web-shell#208, direct psql insert, no write API).
- **Shell keepalive (issue #26)**: fusion-ops API server registers the `fusion-ops` shell manifest + heartbeats every 15s (env-gated via `FUSION_OPS_SHELL_ADMIN_KEY` = gateway web_shell.admin_key in `/opt/fusion-ops/env/fusion-ops.env`; issued fm- key persisted to `~/.fusion-ops/web_module_key` 0600). Also fixed: SIGTERM now shuts the HTTP server down gracefully (was SIGKILL after 90s).
- **Support mailbox (issue #23)**: `cmd/fusion-ops-mailbox` IMAP-polls `support@fusion-mlx.cn` into `support_tickets` (migration 0009; Message-ID dedup, In-Reply-To threading, rule tags spam/abuse/sales/bug + notification for automated mail (issue #28), attachments metadata-only). Timer `fusion-ops-mailbox.timer` every 15 min — **disabled until IMAP credentials exist** in `/opt/fusion-ops/env/fusion-ops.env` (`FUSION_MAIL_IMAP_HOST/_PORT/_USER/_PASSWORD`, never committed; poller exits 2 without them). Cursor `mailbox_state(mailbox, uidvalidity, last_uid)`, UIDVALIDITY change resets. Console API `GET /api/tickets`, `POST /api/tickets/{id}/status` (new→replied→closed, human replies), `GET /api/tickets/summary?days=` also feeds report §7.
- **Task-efficiency projection (issue #30)**: migration 0011 (`task_items`, `task_call_events`, `task_export_watermarks`). Metadata-only work-item outcomes + model-call token facts, idempotent per `(tenant, source, event_id)` with `logical_call_id` cross-source dedupe; unknown usage persists NULL (never 0), reads render lower bounds; incomplete cohorts suppress verdicts (`insufficient_evidence`). Import: `fusion-ops-job -job=taskproj -taskproj-file=<jsonl>` (watermark saved per record, crash-safe replay). Reads on :11400, tenant-pinned (empty/`*` rejected): `GET /api/task-usage`, `GET /api/task-cohort-compare`, `GET /api/task-weekly`. Exporters deferred to fusion-bench#142 + fusion-gateway#790 (both open).
- **Task-efficiency ingest (bench#142/gateway#790 wired)**: importer auto-detects fusion-bench accounting bill lines (`model_calls` key; bench.go) — maps `final_status`→outcome, `accepted_rule_version`, `upstream_call_id`→event_id, `usage_source`→usage_quality with unknown stored NULL (bills carry literal 0); arm/trace from matching attempt, event_time falls back to attempt `started_at`. `-taskproj-source` (default `bench`) labels the batch. Native watermarked JSONL record unchanged.
