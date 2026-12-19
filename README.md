# fusion-ops

Operational data store for the Fusion flywheel (architecture/fusion-flywheel-1119.md):
owns the `fusion_ops` PostgreSQL database, the failure clustering engine that feeds
`mined_issues`, and the retention/cleanup jobs that keep growth bounded and
privacy-compliant.

## Components

| Binary | Purpose |
|---|---|
| `cmd/migrate` | Standalone deploy-time migration runner (idempotent, advisory-locked) |
| `cmd/fusion-ops` | API server: threshold query + issue backfill + periodic clustering; fails closed on missing DB privileges |
| `cmd/fusion-ops-job` | One-shot maintenance jobs (`-job=retention\|cluster\|migrate\|taskproj`) for supervisor T2 scheduling; `-job=taskproj -taskproj-file=<jsonl>` imports a metadata-only task-efficiency export (issue #30) |
| `cmd/fusion-ops-probe` | Blackbox site-health probe (issue #4/#34): HTTP paths (keyword + status-code rules) + TLS expiry + DNS vs expected IP + TCP connect + ICMP ping; latency recorded per check; 2-round debounce; alerts via supervisor channel webhook |
| `cmd/fusion-broker` | fusion-link device broker (issue #10): WSS endpoint behind nginx `/link/`, device registry + 24h task mailbox in `fusion_ops`, Prometheus metrics on `:11401` |
| `cmd/fusion-ops-clean` | scheduled junk/log sweep (issue #15): glob policy + age floor + per-run size budget, dry-run by default, every decision audited into `cleanup_audit`; never touches git-tracked files. Two-stage confirmation (issue #17): real deletion needs a reviewed plan manifest (`-confirm` with a matching candidate-set hash) and confirmed files sit in a 7-day quarantine before expiry purge; model weights (`checkpoints/`, `*.safetensors`, `*.gguf`, `*.ckpt`, `*.pt`, `*.pth`) are never candidates. VPS timer 04:10 (`/opt/fusion-ops`); Mac launchd 10:00 (`~/fusion`, see docs/operations.md) |
| `cmd/fusion-ops-report` | operational report publisher (issue #24): renders the approved daily/weekly/monthly template from live ops data into `ops_reports` (idempotent per kind+period); VPS timer 07:30 with `-kind=auto` (daily always, weekly on Monday, monthly on the 1st). Read back via `GET /api/reports` / `GET /api/reports/{id}` — consumed by the web-shell report viewer (web-shell#206); `kind` also accepts `business-daily/weekly/monthly` (issue #29, web-shell#208 — the workspace business-ops generator inserts directly, no write API) |
| `cmd/fusion-ops-drift` | host-local drift checks (issue #38 items 3-7): tunnel listeners, nginx route coverage, bench-site process-env required vars, gateway `site-bff` model allowlist (service-scoped yaml parse), SQLite schema vs expected table list, journal error patterns (single-unit or multi-unit `JOURNAL_SPECS`), must-stay-inactive services, ntfy publish+consume round-trip, and the office-chat key-hash pair check. Writes one `drift_report` row (source=`ops`) per run for the Mac probe to watch (`FUSION_OPS_DRIFT_WATCH`); runs on both hosts via 15-min timers Writes one `drift_report` row (source=`ops`) per run for the Mac probe to watch (`FUSION_OPS_DRIFT_WATCH`); runs on both hosts via 15-min timers |
| `cmd/fusion-ops-mailbox` | support mailbox ingestion (issue #23): IMAP poll of `support@fusion-mlx.cn` (every 15 min, VPS timer) into `support_tickets` — Message-ID dedup, In-Reply-To threading, rule-based tagging (spam/abuse/sales/bug; automated notifications tagged `notification` via List-Id/Auto-Submitted/Precedence + noreply-sender heuristics, issue #28), attachments as metadata. Console API: `GET /api/tickets`, `POST /api/tickets/{id}/status` (new→replied→closed; replies stay human), `GET /api/tickets/summary` feeds the daily report |

## Blackbox site-health probe (issue #4)

Runs on the Mac side, outside the VPS (off-host view: TLS chain, DNS,
gateway-level failures invisible to on-box process monitoring). Deterministic
verdicts — no LLM. Every round appends `health_probe` events to
`ops_events`; alerts (`health_alert`) fire only after 2 consecutive failed
rounds, recovery notice on first success after an alerted FAIL episode,
prober-side network outages logged but never alerted (connectivity sentinel).

```bash
FUSION_OPS_EXPECTED_SITE_IP=47.82.117.121 go run ./cmd/fusion-ops-probe        # daemon, 5m interval
FUSION_OPS_EXPECTED_SITE_IP=... go run ./cmd/fusion-ops-probe -once            # single round (supervisor T2 style)
```

| Env | Default | Meaning |
|---|---|---|
| `FUSION_OPS_PROBE_SITE` | `https://fusion-mlx.cn` | Probe target base |
| `FUSION_OPS_PROBE_PATHS` | `/,/auth/` | HTTP paths (accepted status + non-empty body = pass) |
| `FUSION_OPS_PROBE_KEYWORD` | unset (rule off) | Body must contain this substring; `FUSION_OPS_PROBE_KEYWORD_INVERT=1` inverts (must NOT contain) — issue #34 |
| `FUSION_OPS_PROBE_TCP` | unset (checks off) | Comma list of `host:port` connect checks — issue #34 |
| `FUSION_OPS_PROBE_PING` | unset (check off) | ICMP echo target via the `ping` binary (unprivileged; missing binary = skipped) — issue #34 |
| `FUSION_OPS_PROBE_LOGIN_BASE` | unset (checks off) | Login-chain checks against this base: POST `/api/auth/login` with dummy creds (400/401/403/422/429 = alive; 404/5xx = FAIL) + GET `/auth/api/identity/.well-known/jwks.json` (gateway→identity) — issue #35 |
| `FUSION_OPS_PROBE_HTTP` | unset (checks off) | Operator-configured HTTP checks, comma-separated `name=path@codes[~keyword]` (keyword `!` prefix inverts; a 3xx code judges the redirect itself) — issue #38 |
| `FUSION_OPS_PUSH_WATCH` | unset (watch off) | Comma list of `name:timeout` push heartbeats to watch (e.g. `nightly:30m`); stale/missing/down heartbeat FAILs and rides the normal debounce/alert pipeline — issue #35 |
| `FUSION_OPS_HOST_WATCH` | `0` (off) | `1` = watch the VPS host-metrics row written by the API server: disk (min free GB / max used pct), memory, CPU; thresholds overridable via `FUSION_OPS_HOST_DISK_MIN_GB` (10), `FUSION_OPS_HOST_DISK_MAX_PCT` (85), `FUSION_OPS_HOST_MEM_MAX_PCT` (90), `FUSION_OPS_HOST_CPU_MAX_PCT` (90), `FUSION_OPS_HOST_MAX_AGE` (15m) — issue #35 |
| `FUSION_OPS_DRIFT_WATCH` | unset (off) | Comma list of hosts whose `drift_report` rows to watch (e.g. `cn,hk`); missing/stale/failed reports FAIL; `FUSION_OPS_DRIFT_MAX_AGE` (45m) caps report age — issue #38 |
| `FUSION_OPS_PROBE_PREFIX` | _(empty)_ | Prepended to every result name (`bench:site:/`) so a second probe instance on the same host never collides in verdict seeding — issue #38 |
| `FUSION_OPS_EXPECTED_SITE_IP` | unset (DNS probe skips) | Expected VPS IP for the DNS check |
| `FUSION_OPS_PROBE_INTERVAL` | `5m` | Daemon cadence |
| `FUSION_OPS_ALERT_WEBHOOK` | unset (log only) | POST target for alert payloads (ingest-contract body; prod: fusion-sv `:9100/api/v1/alerts/ingest`) |
| `FUSION_OPS_ALERT_PUSH_URL` | unset (no push) | Direct push target for the human-readable notification; prod: self-hosted ntfy topic `https://ntfy.fusion-mlx.cn/ops-health-…` |
| `FUSION_OPS_ALERT_PUSH_TOKEN` | unset (no auth header) | Bearer token for the push target — required for the self-hosted ntfy (deny-all auth); leave unset for public ntfy.sh topics |
| `FUSION_OPS_PROBE_CONTROL` | `cloudflare.com` | Prober connectivity sentinel |

TLS probe FAILs when <14 days remain; verdict state seeds from ops_events
history so one-shot runs continue FAIL episodes instead of resetting them.

## Deployment (issue #5)

Single source of truth: the prod ops store is the VPS PostgreSQL
`fusion_ops`. Jobs (`fusion-ops-job` via systemd timers: retention daily
03:30, clustering hourly) and the API server (`fusion-ops.service` on
`127.0.0.1:11400`) run on the VPS; the blackbox probe stays on the Mac and
writes through a launchd-kept SSH tunnel (`127.0.0.1:15432` → VPS PG, the
prod PG never exposes a public port). One store receives gateway + probe +
job outputs.

```bash
./scripts/deploy-vps.sh    # build linux/amd64, stage, install, migrate, enable
```

Details, Mac probe install and the alert-channel status:
`docs/operations.md` § Deployment topology.

The VPS also hosts `fusion-artifacts-engine` (issue #22, port 11451,
localhost-only JSON-RPC artifact store; source lives in the
`fusion-artifacts-engine` repo, `deploy-vps.sh` ships its systemd unit and
enables the service). The gateway proxies `/api/v1/artifacts` to it with a
shared API key — see `docs/operations.md` § fusion-artifacts-engine.

## Schema v1

- `ops_events` — operational events (gateway/identity/commerce/cowork/autotest/support/ops/broker); indexed `(source, ts)`, `(event_type, ts)`
- `ops_prompts` — prompt samples (only opt-in or double-pass desensitized text, 10% sampling cap upstream)
- `mined_issues` — failure clusters (`cluster_key = source|error_signature`), threshold + backfill workflow (`new` → `open` → `closed`)
- `feedback` — support-agent structured message classifications
- `drop_counters` — emitter backpressure drop audit; monthly rollup into `ops_events` as `emitter_drop`
- `cleanup_audit` — deletion audit for the scheduled cleanup pass (issue #15): every candidate gets one row (`deleted` / `would_delete` / `kept` + reason), queryable via psql
- `device_registry` — fusion-link bound devices (issue #10); tokens stored sha256-hashed, state mirrors live connections; hello-reported hostname/platform, heartbeat health snapshot and console `tags` (issue #11)
- `task_mailbox` — tasks parked for offline devices; 24h TTL enforced by the retention job, idempotent per (device, task); wide state machine + steps/error read model (issue #11)
- `task_events` — best-effort task progress history (device `task.event` uplinks, issue #11)
- `task_items` / `task_call_events` / `task_export_watermarks` — task-efficiency projection (issue #30, migration 0011): metadata-only work-item outcomes + model-call token facts, idempotent per `(tenant, source, event_id)` with `logical_call_id` cross-source dedupe; unknown usage persists as NULL (never coerced to 0); per-(tenant, source) export watermark backs incremental replay

## Task-efficiency projection (issue #30)

Storage + read side of the task-efficiency plan (architecture/task-efficiency-1207.md §3.6/§4). fusion-ops owns the facts, the watermarked JSONL import
(`fusion-ops-job -job=taskproj -taskproj-file=…`) and the tenant-pinned read contracts. The importer auto-detects lines in the fusion-bench accounting bill format (bench#142: `model_calls`/`work_item.final_status`/`usage_source`; `-taskproj-source` labels the batch, default `bench`) — unknown usage in a bench bill (literal 0) is stored NULL, never accounted as zero — and in the harness stage-1b settlement format (harness#279: `request_id`/`metrics`, batch via `settlements`; `-taskproj-settlement-source` default `harness`). Settlement mapping: `uncached_input`+`visible_output`+`reasoning` per stage-0 effective compute, cache kept separate; a settlement with no usage report stays `unknown`/NULL — missing cost fields surface as unknown, not free (issue #31). Gateway side carries the task keys upstream (gateway#790). Accounting invariants:
unknown usage stays NULL and renders as a lower bound; incomplete cohorts suppress winner verdicts
(`insufficient_evidence`); every read carries `schema_version` / `accounting_version` / `as_of` / `sample_count`.

| Endpoint | Description |
|---|---|
| `GET /api/task-usage?tenant=&item=[&product=]` | Single-item bill: attempts, model calls, known/estimated tokens, unknown calls, per-attempt stages, completeness |
| `GET /api/task-cohort-compare?tenant=&baseline=&candidate=` | Arm comparison; verdict suppressed unless both cohorts complete with accepted items |
| `GET /api/task-weekly?tenant=&start=&end=` | ISO-week aggregate: samples, accepted, known tokens, coverage % (only when denominator known), rework-heavy items |
| `GET /api/task-items?tenant=&limit=[&product=]` | Recent work items, newest first: outcome, task type, accepted_at, per-item completeness hint (calls / unknown calls / known tokens) |

All task reads reject an empty or wildcard (`*`) tenant — reads never cross tenants.

## Broker (issue #10)

Devices connect out to `wss://fusion-mlx.cn/link/ws` (nginx TLS → `127.0.0.1:11401`).
Protocol = PRD §7 envelope `{v, type, ts, device_id, seq, payload}`; auth via bound
token (hello/hello_ack). Tasks dispatch straight to online devices; offline devices
get a PG-backed mailbox drained on reconnect (reconnect-storm safe). `ops_events`
gains `broker` emitter rows only for failures/state transitions (`device_online`,
`device_offline`, `task_failed`) — heartbeat traffic never enters the stream.

Provision a device (token via env, never argv):

```bash
FUSION_OPS_DATABASE_URL=... FUSION_BROKER_PROVISION_DEVICE=<id> \
FUSION_BROKER_PROVISION_TOKEN=<secret> FUSION_BROKER_PROVISION_VERSION=<v> \
go run ./cmd/fusion-broker
```

Dispatch: `POST /api/tasks` with `{device_id, task_id, type, params}` (localhost only).
Metrics: `GET /metrics` (`broker_devices_online`, `broker_tasks_queued`,
`broker_tasks_dispatched_total`, `broker_wss_errors_total`).

Read surface for the site console (issue #11, bearer key via
`FUSION_BROKER_API_KEY` on `Authorization: Bearer <key>`):

| Endpoint | Description |
|---|---|
| `GET /api/devices` | Device table: hostname/platform, live `online` flag, `connected_since`, heartbeat-derived `services`, `tags` (`is_default_execution` = tags contains `default-execution`) |
| `GET /api/tasks?limit=50` | Task list (newest first, cap 200); stale queued tasks past TTL flip to `expired` on read |
| `GET /api/tasks/{task_id}` | Task detail: status, `steps` (device-reported progress), structured `error` `{code,message}` |
| `GET /api/tasks/{task_id}/events` | Progress history, oldest first (polling feed, ~2s while active) |

Task status machine: `queued → dispatched → running → awaiting_local_confirm → completed|failed|expired`.
Devices report progress via `task.event` frames (`started`/`running`, `awaiting_local_confirm`,
`completed`/`succeeded`, `failed`); failed uplinks also emit the `task_failed` ops_event. Device-originated `error` frames (issue #19) are accepted (one
`device_error` ops_event each) instead of bounced; processed uplinks are answered with an
`ack` frame referencing `seq`, so the device outbox stops replaying them (PRD §11).

## API (default `127.0.0.1:11400`, localhost only)

| Endpoint | Description |
|---|---|
| `GET /` | Shell module entry document (issue #39): self-contained HTML page listing the latest reports — the gateway proxy rewrites `/shell/fusion-ops/` to this upstream root |
| `GET /healthz` | Liveness + DB ping |
| `GET /api/clusters?threshold=5&hours=24` | Clusters ready for issue drafting (count >= threshold in window, or P0 singletons); output desensitized v1 |
| `POST /api/clusters/backfill` | `{"cluster_key","issue_url"}` — record drafted issue, stops re-drafting |
| `POST /api/clusters/close` | `{"cluster_key"}` — mark issue closed, stops drafting |
| `POST /api/jobs/retention` | Trigger one retention pass (drills / manual runs) |
| `GET /api/task-usage` / `GET /api/task-cohort-compare` / `GET /api/task-weekly` / `GET /api/task-items` | Task-efficiency reads (issue #30/#32; tenant-pinned, see section above) |
| `GET /api/eval-reports[?limit=]` / `GET /api/eval-reports/{name}` | Read-only eval report serving (issue #32) from `FUSION_OPS_EVAL_REPORTS_DIR`; list peeks `run_id` / `gate_decision.decision` |
| `GET /api/episode-manifests[?limit=]` / `GET /api/episode-manifests/{name}` | Read-only episode manifest serving (issue #32) from `FUSION_OPS_EPISODE_MANIFESTS_DIR`; list peeks `records_total` / `records_passed` |
| `POST /api/push/{token}?status=up\|down[&msg=][&ping=ms]` | Push heartbeat ingest (issue #35): scripts/devices self-report liveness; lands as `ops_events` source=`push` rows the Mac probe watches for staleness |

## Configuration (env)

| Variable | Default | Notes |
|---|---|---|
| `FUSION_OPS_DATABASE_URL` | `postgres://127.0.0.1:5432/fusion_ops?sslmode=disable` | DSN, DB-3 compliant |
| `FUSION_OPS_LISTEN` | `127.0.0.1:11400` | API bind address |
| `FUSION_OPS_CLUSTER_INTERVAL` | `15m` | Periodic clustering cadence |
| `FUSION_OPS_THRESHOLD` | `5` | Default draft threshold |
| `FUSION_OPS_MIGRATIONS_DIR` | `migrations` | Migration SQL directory |
| `FUSION_BROKER_LISTEN` | `127.0.0.1:11401` | Broker bind address (issue #10) |
| `FUSION_BROKER_API_KEY` | _(empty)_ | Bearer key gating `GET /api/*` reads (issue #11); empty = loopback-only callers |
| `FUSION_BROKER_PROVISION_TAGS` | _(empty)_ | Comma-separated device tags at provisioning (issue #11) |
| `FUSION_BROKER_PROVISION_HOSTNAME` | _(empty)_ | Seed `device_registry.hostname` at provisioning (issue #12) |
| `FUSION_BROKER_PROVISION_PLATFORM` | _(empty)_ | Seed `device_registry.platform` at provisioning (issue #12) |
| `FUSION_OPS_SHELL_GATEWAY_URL` | `http://127.0.0.1:11432` | Gateway base for the shell keepalive (issue #26) |
| `FUSION_OPS_SHELL_ADMIN_KEY` | _(empty)_ | Gateway `web_shell.admin_key` — unset disables shell registration/heartbeat |
| `FUSION_OPS_SHELL_UPSTREAM` | `http://127.0.0.1:11400` | Upstream advertised in the fusion-ops shell manifest |
| `FUSION_OPS_SHELL_KEY_FILE` | `~/.fusion-ops/web_module_key` | Gateway-issued fm- module key store (0600, persisted from the registration response) |
| `FUSION_OPS_PUSH_TOKENS` | _(empty)_ | Push heartbeat tokens, `token:name` pairs comma-separated (generate with `openssl rand -hex 16`); restart to apply — issue #35 |
| `FUSION_OPS_HOST_METRICS` | `1` | `0` disables the API server's host self-report (disk/mem/CPU into `ops_events` every 5m, source=`ops`); `FUSION_OPS_HOST_DISK_PATHS` adds statfs paths (default `/`) — issue #35 |
| `FUSION_OPS_DRIFT_*` | _(empty)_ | Host drift checker config (read by `fusion-ops-drift` via its EnvironmentFile, issue #38): `HOST` identity, `PORTS` tcp listeners, `NGINX_LOCATIONS`, `ENV_SERVICE`+`ENV_REQUIRED` (from `/proc/<pid>/environ`), `GATEWAY_CONFIG`+`ALLOWED_SERVICE`+`ALLOWED_MODELS`, `SQLITE_DB`+`SQLITE_TABLES`, `JOURNAL_UNIT`+`JOURNAL_WINDOW`+`JOURNAL_PATTERNS` or `JOURNAL_SPECS` (`unit:pat1,pat2;...`), `SERVICES_INACTIVE`, `NTFY_URL`+`NTFY_TOKEN`+`NTFY_ROUNDTRIP_TOPIC`, `KEY_HASH_ENV_SERVICE`+`KEY_HASH_ENV_VAR` (service env value must equal the gateway key, raw or sha256; values never logged) |

## Development

```bash
go build ./...
go test ./...          # needs local PostgreSQL; uses fusion_ops_test DB (recreated each run)
go test ./internal/desensitize/   # pure unit tests, no DB
```

CI runs the same suite against a Postgres 16 service container.

## Data policies

- **Retention** (issue #2): `ops_events` raw 90d; `ops_prompts.prompt_text` 180d
  (hash + counters persist); `mined_issues` / `feedback` unlimited. Nightly
  batched cleanup, off-peak; partitioning of `ops_events` becomes worthwhile
  past ~50M rows — see `docs/operations.md` for the trigger point.
- **Desensitize v1** (`internal/desensitize`): regex layer per flywheel plan §3 —
  email, CN phone, ID card, API keys/tokens, Luhn-checked cards, IPs, URL
  credentials, tenant/user hashing. Anything served over the API passes this
  layer; raw PII is never persisted into `mined_issues`.
- **Privilege probe**: server startup fails closed unless the role holds full
  DML on all tables (catalog check + rolled-back canary roundtrip).

See `docs/provisioning.md` for database/role provisioning and backup/restore.
