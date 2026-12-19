# fusion_ops Operations

## fusion-broker (issue #10)

Runs on the VPS as `fusion-broker.service` (systemd, port 11401, localhost bind;
public entry is nginx 443 `/link/` → WSS). Durable state in `fusion_ops`
(`device_registry`, `task_mailbox`, migration 0003) — a broker restart preserves
registry and mailbox; stale online rows are reset at boot without events.

Event discipline: `ops_events` gains `broker` rows only for state transitions
and failures (`device_online`, `device_offline`, `task_failed`). Heartbeats
update `last_seen` only. Device `error` uplinks are
accepted (issue #19) and audited as `device_error`; processed uplinks (`error`,
`task.event`, `task.result`) get an `ack` frame with `ack_seq` so the device
outbox drops them — heartbeats stay unacked (cleared on hello_ack). The 24h mailbox TTL is purged by the nightly
retention job (`mailbox_deleted` in the job result).

Provisioning (token via env, hashed at rest):

```bash
sudo systemctl set-environment FUSION_BROKER_PROVISION_DEVICE=<id> \
    FUSION_BROKER_PROVISION_TOKEN=<secret> FUSION_BROKER_PROVISION_VERSION=<v> \
    FUSION_BROKER_PROVISION_HOSTNAME=<host> FUSION_BROKER_PROVISION_PLATFORM=<platform>
sudo systemctl restart fusion-broker   # provision mode runs and exits
sudo systemctl start fusion-broker     # serve mode
sudo systemctl unset-environment FUSION_BROKER_PROVISION_DEVICE FUSION_BROKER_PROVISION_TOKEN FUSION_BROKER_PROVISION_VERSION FUSION_BROKER_PROVISION_HOSTNAME FUSION_BROKER_PROVISION_PLATFORM
```

Dispatch: `POST http://127.0.0.1:11401/api/tasks` `{device_id, task_id, type,
params}`. Metrics: `GET /metrics`. Verified live 2026-11-25: offline park →
dispatch API → reconnect drain; real systemd restart preserved a parked task;
event counters showed exactly 4 `device_online` + 4 `device_offline` and zero
heartbeat rows; 1k-device reconnect storm covered by
`TestBrokerReconnectStormDrainsMailbox`.

## fusion-broker read surface (issue #11)

Migration 0004 widens the read model: `task_mailbox` gains the full status
machine (`queued/dispatched/running/awaiting_local_confirm/completed/failed/
expired`) plus `updated_at`/`steps`/`error_code`/`error_message`;
`device_registry` gains hello-reported `hostname`/`platform`, `connected_since`,
heartbeat `last_health` and provisioning `tags`; new `task_events` table stores
progress history. Read endpoints (issue #11 contract, consumed by the
fusion-site console + task bridge):

- `GET /api/devices` — device table; `online` = live WSS session, `services`
  parsed from heartbeat `last_health.services` (empty until devices report it),
  `is_default_execution` = tags contains `default-execution`
- `GET /api/tasks?limit=50` (cap 200) and `GET /api/tasks/{task_id}` — list
  newest-first; queued tasks past TTL flip to `expired` on read
- `GET /api/tasks/{task_id}/events` — polling progress feed (v1; SSE deferred)

Auth: `FUSION_BROKER_API_KEY` env (static bearer key, provisioned alongside
the other broker env). All `GET /api/*` require `Authorization: Bearer <key>`;
`POST /api/tasks` stays localhost-only; `/healthz` + `/metrics` stay
unauthenticated for supervisor probes. Task state transitions ride `task.event`
uplinks (`started|running → running`, `awaiting_local_confirm`, `completed|
succeeded → completed`, `failed → failed`); `failed` uplinks keep emitting the
`task_failed` ops_event (issue #10 discipline unchanged). Device tags are set
at provisioning via `FUSION_BROKER_PROVISION_TAGS` (comma-separated).

## Retention jobs (issue #2)

Nightly, off-peak (supervisor T2 schedules `fusion-ops-job -job=retention`):

1. `ops_events` rows older than 90 days deleted in batches of 5000 (logged).
2. `ops_prompts.prompt_text` older than 180 days set to NULL — `prompt_hash`,
   category, and counters persist (issue #2 req 1).
3. `drop_counters` buckets from past months roll up into `ops_events` as
   `emitter_drop` rows and are marked aggregated — idempotent, reruns never
   duplicate (issue #2 req 3).

Failures exit non-zero and surface in supervisor health history.

## Task-efficiency projection (issue #30)

Storage + read side of the task-efficiency plan
(architecture/task-efficiency-1207.md §3.6/§4). fusion-ops owns the facts
tables (`task_items`, `task_call_events`, `task_export_watermarks`, migration
0011), the watermarked JSONL import and the tenant-pinned read contracts.
Producers emit either the native record or the fusion-bench accounting bill
format (bench#142); the gateway carries work-item/attempt/arm keys upstream
(gateway#790).

Import (incremental, replay-safe; lines in bench bill format are
auto-detected and mapped — `usage_source: unknown` is stored with NULL
tokens even though the bill carries a literal 0; lines in the harness
stage-1b settlement format (`request_id` + `metrics`, or a
`{"settlements":[…]}` batch) map stage-0 effective compute onto
input/output with cache kept separate — a settlement without a usage
report stays unknown/NULL, never free):

```bash
fusion-ops-job -job=taskproj -taskproj-file=/path/to/export.jsonl
```

The JSONL record is `{"tenant","source","items":[…],"events":[…],"watermark":{"last_event_id","last_event_time"}}`.
Events upsert idempotently per `(tenant, source, event_id)`; a `logical_call_id`
already projected from any source is skipped (same call reported by two planes
lands exactly once). The watermark is saved only after the record succeeds, so
a crashed run replays safely. Unknown usage stays NULL (never coerced to 0);
aborted/missing usage renders as a lower bound.

Reads (all on :11400, tenant-pinned — empty or `*` tenant rejected):

| Endpoint | Description |
|---|---|
| `GET /api/task-usage?tenant=&item=[&product=]` | Single-item bill: attempts, model calls, known/estimated tokens, unknown calls, per-attempt stages, completeness (`complete`/`partial`), `known_lower_bound` flag |
| `GET /api/task-cohort-compare?tenant=&baseline=&candidate=` | Arm comparison; verdict suppressed (`insufficient_evidence`) unless both cohorts complete with accepted items; `delta_pct` only when comparable |
| `GET /api/task-weekly?tenant=&start=&end=` | ISO-week aggregate (`2026-W49` style): samples, accepted, known tokens, coverage % (disclosed only when the denominator is non-zero), top rework items |
| `GET /api/task-items?tenant=&limit=[&product=]` | Recent work items (issue #32), newest first: outcome, task type, accepted_at, completeness hint (`model_calls` / `unknown_calls` / `known_tokens` aggregated from call events) |

Every output carries `schema_version` / `accounting_version` / `as_of` /
`sample_count` — snapshots are recomputable and versions are not silently
mixed.

### Workspace read surface (issue #32, RFC-012 stage 4)

Three discovery/serving additions for the web-shell efficiency workspace:

- `GET /api/task-items?tenant=&limit=[&product=]` — recent work items,
  newest first, with a per-item completeness hint (`model_calls`,
  `unknown_calls`, `known_tokens`) aggregated from `task_call_events`.
  Tenant pinning identical to the other task reads.
- `GET /api/eval-reports[?limit=]` + `GET /api/eval-reports/{name}` —
  read-only serving of `eval_report_v1` JSON files from
  `FUSION_OPS_EVAL_REPORTS_DIR` (e.g. `fusion-eval` nightly
  `results/nightly/`). The list peeks `run_id`, `created_at` and
  `gate_decision.decision` from each file so screens render decisions
  without fetching every body.
- `GET /api/episode-manifests[?limit=]` + `GET /api/episode-manifests/{name}`
  — same pattern for stage-3b episode manifests
  (`<output>.from_eval.json`) from `FUSION_OPS_EPISODE_MANIFESTS_DIR`,
  peeking `source`, `records_total`, `records_passed`.

Both file surfaces are read-only; filenames must match
`^[A-Za-z0-9][A-Za-z0-9._-]*\.json$` (no traversal, no hidden files).
Missing peeked fields render as null — never coerced. Unconfigured
directory (env unset) answers 503 so the shell keeps its honest degraded
state; a configured-but-missing directory yields an empty list. Metadata
only — no raw prompts or tool payloads flow through any of these
endpoints.

## Cleanup pass (issue #15)

`fusion-ops-clean` (systemd timer `fusion-ops-clean.timer`, daily 04:10) sweeps
junk and stale logs so nothing piles up again (workspace audit dahai80/fusion#9):

- **Policy** (`/opt/fusion-ops/env/clean-config.json`, installed first-run and
  never overwritten; template `deploy/clean-config.json`): `roots`, `include`
  globs (build artifacts `target/ dist/ .build/ .bun-build/`, caches
  `__pycache__/ .ruff_cache/ runtime_cache/`, coverage files, `*.log`,
  `.DS_Store`, `out/ tmp/`), `exclude` globs (`.git/ .venv/ node_modules/
  *.sql.gz`), `min_age_days` (default 7), `max_delete_mb` per-run budget
  (default 2048), `dry_run` (**default true**).
- **Safety**: deletion candidates must match an include glob AND be older than
  the age floor; git-tracked files are never touched (`git ls-files` of every
  nested repo under each root forms the protected set); the per-run size
  budget caps blast radius; real runs refuse to start without the audit DB.
- **Audit**: every candidate gets a `cleanup_audit` row (`path`, `bytes`,
  `decision` = `deleted|would_delete|kept`, `reason`, `dry_run`) — query with
  `SELECT decision, count(*), pg_size_pretty(sum(bytes)) FROM cleanup_audit
  GROUP BY decision;` (retention of audit rows: 90d via future retention
  wiring if volume warrants).
- **First run is dry-run by design**: flip `"dry_run": false` in the config
  after reviewing the `would_delete` rows.
- **Two-stage confirmation (issue #17)**: even with `dry_run: false`, nothing
  is deleted on the first pass. The run writes a plan manifest
  (`clean-plan.json` next to the config: candidate paths + bytes + sha256 of
  the set) and exits. After reviewing the plan, rerun with `-confirm`: the
  workspace is re-scanned and hashed — a match moves the candidates into the
  quarantine dir, any change (files added/removed/resized since review)
  refuses with a hash mismatch and the plan must be regenerated. The timer
  never passes `-confirm`, so scheduled runs always stay in plan mode.
- **Quarantine (issue #17)**: confirmed candidates are renamed into
  `<config-dir>/quarantine/<batch>/` (with a `manifest.json` recording the
  original paths) instead of deleted. Batches older than `quarantine_days`
  (default 7) are purged by the next real (non-dry) run — the final,
  twice-confirmed deletion, audited as `deleted` with reason
  `quarantine expired`. Recovery before expiry: copy files back from the
  paths in `manifest.json`. Audit decisions: `quarantined` (moved out of the
  workspace), `deleted` (expiry purge or in-place fallback when the
  quarantine rename fails).
- **Model weights are never candidates (issue #17)**: default excludes now
  include `checkpoints/`, `*.safetensors`, `*.gguf`, `*.ckpt`, `*.pt`,
  `*.pth` — trainer checkpoints live under the included `runtime_cache/`
  tree, so both a directory-name and an extension guard are in place.
- Never deletes: git-tracked files, acceptance evidence (outside include
  globs), model weights (excluded by name/extension, issue #17), final
  deliverables.

Mac side (workspace sweep over `~/fusion`, the 456M-logs finding): same
binary, launchd agent `com.fusion.ops-clean` (daily 10:00), policy at
`~/.fusion-ops/clean-config.json` (dry-run first; `business/` and
`MlxGEMM/` added to the exclude list on the Mac). Audit DSN comes from
`~/.fusion-ops/env`, so Mac deletions land in the same `cleanup_audit`
table. Install:

```bash
go build -o ~/.fusion-ops/bin/fusion-ops-clean ./cmd/fusion-ops-clean
cp deploy/launchd/run-clean.sh ~/.fusion-ops/bin/ && chmod +x ~/.fusion-ops/bin/run-clean.sh
cp deploy/launchd/com.fusion.ops-clean.plist ~/Library/LaunchAgents/
launchctl bootstrap gui/501 ~/Library/LaunchAgents/com.fusion.ops-clean.plist
```

First run is a manual `-dry-run`; review candidates (all decision rows also
land in `~/.fusion-ops/logs/clean.log`) before flipping `dry_run` to false.


Real deletion automation (issue #36, shipped 2026-12-10): the daily
04:10 pass writes the reviewed plan manifest; a second timer
(`fusion-ops-clean-confirm.timer`, 04:40) runs `-confirm`, which deletes
exactly the intersection of the reviewed plan and the fresh candidate
set (candidates that appeared after the review are audited `kept` —
never deleted; live files that changed size no longer block the run
because the plan hash covers paths only). Both units run as root
(root-owned service logs/caches were previously undeletable, issue #36).
Excludes also cover served UI bundles (`vendor/`, `web/dist/`,
`internal/admin/ui/dist/`) and gateway runtime state
(`~/.fusion-gateway/data/`).

## Partitioning trigger point (issue #2 req 4)

`ops_events` stays unpartitioned until it exceeds ~50M rows. At that point:

1. Check actual size: `SELECT reltuples::bigint FROM pg_class WHERE relname='ops_events';`
2. Create `ops_events_yYYmMM` partitions by `ts` range (monthly), attach to a
   partitioned parent in a new migration (DB-9: replayable).
3. Only implement when the trigger is hit — do not pre-partition.

## Restore drill (issue #1 req 4)

`fusion-sv backup` covers fusion_ops via `pg_dumpall` (plane=native). Extract
and verify quarterly:

```bash
# 1. Locate latest backup
ls -t ~/.fusion-sv/backups/*.sql.gz | head -1

# 2. Extract the fusion_ops section
gunzip -c ~/.fusion-sv/backups/fusion-pg-<date>.sql.gz \
    | sed -n '/^--.*Database: fusion_ops/,/^--.*Database: /p' > /tmp/fusion_ops_restore.sql

# 3. Restore into a scratch database
psql postgres -c "CREATE DATABASE fusion_ops_drill"
psql fusion_ops_drill -f /tmp/fusion_ops_restore.sql

# 4. Verify: table count + row counts match live, then drop scratch
psql fusion_ops_drill -c "\dt"
psql postgres -c "DROP DATABASE fusion_ops_drill"
rm /tmp/fusion_ops_restore.sql
```

A full drill result is recorded in the release notes of v0.0.1.

Drill 2026-11-19 (v0.0.1): fresh `pg_dumpall` (3.0G) → `fusion_ops` section
extracted → restored to scratch DB `fusion_ops_drill` → all 6 tables created,
legacy `fusion_ops.ops_events` 26/26 rows and `public` schema v1 verified,
row counts matched live → scratch dropped. Note: the dump section begins with
`\connect fusion_ops` — strip that line when restoring into a differently
named scratch database, or psql reconnects to the live DB mid-restore.

## Supervisor wiring (upstream)

Job scheduling belongs to fusion-supervisor's T2 tier. Registration request
filed upstream (dahai80/fusion-supervisor#137) — this repo ships the one-shot
binary (`fusion-ops-job`) and does not modify the supervisor codebase.

## Deployment topology (issue #5)

Decision: **option (a) — jobs + API server run on the VPS next to the prod
ops store; the blackbox probe stays on the Mac.** One store
(`fusion-vps` PG `fusion_ops`) receives gateway, probe and job outputs.

| Component | Where | Managed by | Notes |
|---|---|---|---|
| ops store | VPS PG `fusion_ops` | PostgreSQL 16 | gateway emitter + jobs + probe all write here |
| `fusion-ops` API server | VPS `127.0.0.1:11400` | systemd `fusion-ops.service` | healthz + threshold API |
| `fusion-artifacts-engine` | VPS `127.0.0.1:11451` | systemd `fusion-artifacts-engine.service` | JSON-RPC artifact store (issue #22); gateway proxies `/api/v1/artifacts` here |
| retention job | VPS | systemd timer, daily 03:30 | `fusion-ops-retention.{service,timer}` |
| cluster job | VPS | systemd timer, hourly | `fusion-ops-cluster.{service,timer}` |
| blackbox probe | Mac | launchd `com.fusion.ops-probe` | true off-VPS vantage; 5-min daemon |
| PG tunnel | Mac | launchd `com.fusion.ops-pg-tunnel` | `127.0.0.1:15432` → VPS `127.0.0.1:5432`; prod PG never exposes a public port |

Deploy: `./scripts/deploy-vps.sh` builds linux/amd64 binaries, stages to
`/tmp/fusion-ops-deploy`, installs into `/opt/fusion-ops/{bin,migrations,env}`,
runs `cmd/migrate` once as the postgres admin (peer auth), then enables the
service + timers. The env file (`/opt/fusion-ops/env/fusion-ops.env`,
root:ops 640) holds the app-role DSN; the Mac-side copy is `~/.fusion-ops/env`
(600). Passwords are generated locally into `deploy/env/` (git-ignored) and
never committed. Re-running the script upgrades in place and never overwrites
the env file.

### Support mailbox (issue #23)

`cmd/fusion-ops-mailbox` polls `support@fusion-mlx.cn` over IMAP every 15
minutes (VPS systemd timer `fusion-ops-mailbox.timer`) and ingests new
messages into `support_tickets` (migration 0009). Dedup = Message-ID
UNIQUE (no Message-ID → synthesized `<mailbox>-uid-N` key); threading via
In-Reply-To; attachments noted as filename+size metadata only; body stored
as text (charset map: UTF-8/GBK/GB18030/Big5/UTF-16).

- Credentials live in `/opt/fusion-ops/env/fusion-ops.env`:
  `FUSION_MAIL_IMAP_HOST` / `_PORT` (default 993) / `_USER` /
  `_PASSWORD` — never committed. The poller exits with an error when they
  are missing, so the timer stays disabled until they exist.
- Cursor: `mailbox_state(mailbox, uidvalidity, last_uid)`; a UIDVALIDITY
  change resets the cursor and re-ingests from scratch (dedup guards).
- Classification is rule-only for now (issue #23 req 3): spam / abuse /
  sales / bug tags on the ticket row; automated notifications (List-Id,
  Auto-Submitted, Precedence bulk/list, noreply-style senders) get a
  `notification` tag so the human queue stays clean (issue #28); plain
  inquiries get no tag.
- Status machine `new → replied → closed` is console-driven:
  `GET /api/tickets?status=&limit=`, `POST /api/tickets/{id}/status` —
  replies stay human (sent from the same address in the operator's mail
  client); the console records the transition time.
- Aggregates: `GET /api/tickets/summary?days=7` (received/handled per day
  + backlog) — also rendered into the daily report §7.

### Shell keepalive (issue #26)

`fusion-ops` (API server) registers the `fusion-ops` shell manifest with
fusion-gateway and heartbeats it every 15s (`POST /api/v1/shell/manifests/
fusion-ops/heartbeat`), so the gateway staleness sweep never greys the
ops-reports viewer out of the shell menu (the manifest used to expire
within minutes). Key flow mirrors fusion-agent-studio shell_registry.py
(#436 K4): first registration authenticates with `FUSION_OPS_SHELL_ADMIN_KEY`
(= gateway `web_shell.admin_key`, in `/opt/fusion-ops/env/fusion-ops.env`,
never committed); the gateway-issued fm- key from the response (`raw_key`)
is persisted 0600 to `~/.fusion-ops/web_module_key` and used for later
heartbeats. A 403/404 heartbeat triggers an explicit admin-plane key
rotation (`POST /api/v1/shell/manifests/fusion-ops/key/rotate`, issue #39):
the returned plaintext is persisted and confirmed with a fresh heartbeat —
this heals stale-key loops where the gateway suppresses rotation on plain
admin re-register (gateway #468). Older gateways without the rotate route
fall back to plain re-registration (gateway #369 self-heal). Env-gated —
unset admin key disables the loop entirely (log only). Registration payload
matches the live manifest (id `fusion-ops`, entry `/shell/fusion-ops/`,
upstream `:11400`, category `governance`).

### Shell module entry document (issue #39)

The gateway shell proxy rewrites `/shell/fusion-ops/...` to the upstream
root, so the API server serves a self-contained HTML module document at
`GET /` (`internal/api/module.go`, no external assets, dark-mode aware):
it lists the latest reports and loads bodies client-side through the same
gateway-fronted `/api/reports` path. Without this route the proxy surfaced
404 while the registry reported online. All other unmatched paths still
answer 404.

### Ops reports (issue #24)

`cmd/fusion-ops-report` publishes daily / weekly / monthly operational
reports (approved template in `reports/samples/`) from live
`ops_events` / `mined_issues` / `device_registry` / `task_mailbox` /
`cleanup_audit` data into the `ops_reports` table (migration 0007,
UNIQUE(kind, period) — regeneration is an idempotent upsert). The
web-shell report viewer reads them through the :11400 API
(`GET /api/reports?kind=&limit=` + `GET /api/reports/{id}`,
web-shell#206) — no new credentials. The workspace business-ops
generator (reports/business-ops/generate.py, web-shell#208) inserts
`business-daily` / `business-weekly` / `business-monthly` rows
directly via psql (issue #29): the kind CHECK was widened in
migration 0010 and the API `kind` filter accepts the three kinds;
there is no write API by design.

Cadence: VPS systemd timer `fusion-ops-report.timer` runs daily 07:30 with
`-kind=auto` — daily always (previous day), weekly when the run lands on a
Monday (Mon..Sun window), monthly when it lands on the 1st (previous
calendar month). Windows are [start, end), trend buckets use
`date_trunc` in Asia/Shanghai. Manual backfill:
`fusion-ops-report -kind=weekly -end=2026-12-07`.

### fusion-artifacts-engine (issue #22)

Runs on the VPS as `fusion-artifacts-engine.service` (systemd, port 11451,
localhost bind; public traffic only through the gateway's artifacts proxy).
Engine source lives in the `fusion-artifacts-engine` repo — synced to
`/opt/fusion-artifacts-engine` and installed with its own venv
(`pip install -e .`), so `deploy-vps.sh` only ships the unit file
(`deploy/fusion-artifacts-engine.service`) and enables the service; the
engine code itself is upgraded by re-running the rsync + pip install from
that repo.

Config: `/opt/fusion-artifacts-engine/env/engine.env` (root:ops 640) holds
`FUSION_ARTIFACTS_HOST=127.0.0.1`, `FUSION_ARTIFACTS_PORT=11451`,
`FUSION_ARTIFACTS_API_KEY` (generated once, 48 hex chars) and
`FUSION_ARTIFACTS_DATA_DIR=/opt/fusion-artifacts-engine/data`. The gateway
reads the same key from `/opt/fusion-gateway/.env`
(`FUSION_ARTIFACTS_URL=http://127.0.0.1:11451` +
`FUSION_ARTIFACTS_API_KEY`) — rotate by editing both files and restarting
both units.

Verify:
```bash
curl -s -X POST http://127.0.0.1:11451 -H "Content-Type: application/json" \
  -H "X-API-Key: $KEY" -d '{"jsonrpc":"2.0","method":"ping","id":1}'
# {"jsonrpc": "2.0", "id": 1, "result": {"pong": true, ...}}
```
Unauthenticated requests return 401; a gateway session reaching
`/api/v1/artifacts` gets `session_required`-style auth errors instead of
`502 upstream_error` once the engine is up.

### Probe breadth (issue #34, phase 1)

Beyond the original HTTP/TLS/DNS set the probe carries TCP connect and
ICMP ping checks plus HTTP hardening, all env-configured:

- `FUSION_OPS_PROBE_TCP` — comma list of `host:port` connect checks
  (result names `tcp:<host:port>`); pass = dial within timeout.
- `FUSION_OPS_PROBE_PING` — one ICMP echo target via the platform
  `ping` binary (`ping:<host>`), unprivileged, `-c 1`; missing binary
  records a skipped-OK result (mirrors the DNS skip, never false-alarms).
- `FUSION_OPS_PROBE_KEYWORD` — site HTTP checks must find this substring
  in the body (result names unchanged); `FUSION_OPS_PROBE_KEYWORD_INVERT=1`
  inverts the rule (body must NOT contain it — e.g. probe an error banner).
- Every check records `latency_ms` (connect time / RTT / response time)
  in the `health_probe` payload and the `ops_events.latency_ms` column
  (column pre-existed; no migration).

### Operator-configured HTTP checks (issue #38)

`FUSION_OPS_PROBE_HTTP` adds arbitrary HTTP checks to every round, spec
`name=path@codes[~keyword]` per entry (comma-separated, `!` keyword prefix
inverts, a 3xx accepted code judges the redirect response itself instead of
following it). Shipped coverage for the 2026-12-09 office-suite rollout
gaps (issue #37/#38, CN host):

- `office-home=/office@307` — SSR page + identity session path alive
- `office-models=/api/office/models@401` — route + DB reachable, auth-gated
- `benchmarks=/api/benchmarks?limit=1@200~data` — JSON body sanity

### Host drift checks (issue #38 items 3-7)

`cmd/fusion-ops-drift` runs local checks on each host and writes one
`drift_report` row (source=`ops`) per run; the Mac probe
(`FUSION_OPS_DRIFT_WATCH=cn,hk`, `FUSION_OPS_DRIFT_MAX_AGE=45m`) FAILs
`drift:<host>` on a missing/stale/failed report. Checks are env-driven
(EnvironmentFile), each optional:

- `FUSION_OPS_DRIFT_PORTS` — TCP dial `127.0.0.1:<port>` (tunnel/gateway/ntfy listeners)
- `FUSION_OPS_DRIFT_NGINX_LOCATIONS` — `nginx -T` must contain each `location`
- `FUSION_OPS_DRIFT_ENV_SERVICE` + `FUSION_OPS_DRIFT_ENV_REQUIRED` — required vars present in `/proc/<MainPID>/environ` (catches systemd silently ignoring malformed drop-in lines, #37 §5)
- `FUSION_OPS_DRIFT_GATEWAY_CONFIG` + `ALLOWED_SERVICE` + `ALLOWED_MODELS` — the named api_keys entry's allowlist must equal the expected set exactly (user ruling: `site-bff` = `[glm-5]`)
- `FUSION_OPS_DRIFT_SQLITE_DB` + `SQLITE_TABLES` — `sqlite3 sqlite_master` vs the table list from `fusion-site/src/db/schema.ts` (caught the CN `link_bind_codes` drift on first prod run)
- `FUSION_OPS_DRIFT_JOURNAL_UNIT/WINDOW/PATTERNS` — journalctl error patterns (`SqliteError`, `no such table`, `invalid ELF`)
- `FUSION_OPS_DRIFT_JOURNAL_SPECS` — multi-unit variant, `unit:pat1,pat2;unit2:pat` (CN: `bench-site` + `fusion-identity` `ReadOnlySQLTransactionError`)
- `FUSION_OPS_DRIFT_SERVICES_INACTIVE` — services that must never run again (`pgpool2` + leftover `fusion-ops` on CN)
- `FUSION_OPS_DRIFT_NTFY_URL` + `NTFY_TOKEN` + `NTFY_ROUNDTRIP_TOPIC` — ntfy publish+consume round-trip on a topic-scoped token (HK, topic `factory-sf-smoke-19844`); proves the alert pipeline can both publish and read back
- `FUSION_OPS_DRIFT_KEY_HASH_ENV_SERVICE` + `KEY_HASH_ENV_VAR` — the env var inside the named service process must equal the gateway `site-bff` key in raw or sha256 form (CN: bench-site `FUSION_FEEDBACK_GATEWAY_KEY`); neither value is ever logged. This replaces the authenticated `/api/office/models` probe idea: the endpoint needs an identity user session (site-bff key alone gets 401), so the key-drift root cause (#37 §5) is covered by the hash-pair comparison instead

Deployment (2026-12-10): both hosts run 15-min timers. HK (fusion-vps):
`/opt/fusion-ops/bin/fusion-ops-drift` + `/opt/fusion-ops/env/drift.env`
(repo units `deploy/fusion-ops-drift.{service,timer}`); DSN uses the
INSERT-only `fusion_ops_drift` role on the local PG. CN (tx-sh):
`/usr/local/bin/fusion-ops-drift` + `/etc/fusion-ops-drift/drift.env`;
DSN rides the CN→HK tunnel's `-L 127.0.0.1:15432 → HK PG 5432` forward,
same role. Full env name sets differ between hosts by design (different
deploy surfaces), so cross-host parity is enforced by giving both hosts
the SAME `ENV_REQUIRED` list rather than by set equality.

Second blackbox probe instance (Mac): `com.fusion.ops-probe-bench`
launchd daemon watches `https://bench.dpdns.org` (`~/.fusion-ops/env-probe-bench`
600: `FUSION_OPS_PROBE_PREFIX=bench` prefixes every result name — `bench:site:/`,
`bench:tls`, ... — so the two probe instances never collide in
`health_probe`/ops_events verdict seeding; inherited check groups are
explicitly blanked).

### Login-chain watching, push heartbeats, host metrics (issue #35, phase 2)

Born from the 2026-12-09 fusion-mlx.cn login outage (stale deployed
site build — the blackbox probe saw green site paths while login was
broken; see fusion-site#234):

- `FUSION_OPS_PROBE_LOGIN_BASE` — two checks per round:
  `login:site` POSTs dummy credentials to `/api/auth/login` (pass =
  400/401/403/422/429, i.e. the captcha/credential gates answering;
  FAIL on 404/5xx/network — exactly the outage shape) and
  `login:identity` GETs `/auth/api/identity/.well-known/jwks.json`
  (proves gateway portal → identity). Never carries real credentials.
- `FUSION_OPS_PUSH_TOKENS` (API server) / `FUSION_OPS_PUSH_WATCH`
  (Mac probe) — uptime-kuma-style push heartbeats: any script or
  broker device POSTs `?status=up|down&msg=&ping=` to
  `/api/push/{token}`; rows land as `ops_events` source=`push`
  `health_probe` payloads (`probe="push:<name>"`), and the probe FAILs
  a watched name that is missing, stale past its timeout, unparsable,
  or last-reported-down. Rides the standard 2-round debounce →
  webhook/ntfy alert path.
- Host resource thresholds: the VPS API server self-reports disk
  (statfs), memory (/proc/meminfo) and CPU (/proc/stat delta) into
  `ops_events` every 5m (source=`ops`, `host_metrics`; disable with
  `FUSION_OPS_HOST_METRICS=0`, extra paths via
  `FUSION_OPS_HOST_DISK_PATHS`). The Mac probe with
  `FUSION_OPS_HOST_WATCH=1` FAILs `host:disk` (free <10 GB or busiest
  disk >85% used), `host:memory` (>90%), `host:cpu` (>90%, 2-round
  debounce filters spikes); a missing/stale/unparsable metrics row
  FAILs all three — a silent reporter is an incident, not a pass.

Mac probe install (one-off):
```bash
mkdir -p ~/.fusion-ops/bin ~/.fusion-ops/logs
go build -o ~/.fusion-ops/bin/fusion-ops-probe ./cmd/fusion-ops-probe
cp deploy/launchd/run-probe.sh ~/.fusion-ops/bin/ && chmod +x ~/.fusion-ops/bin/run-probe.sh
cp deploy/launchd/com.fusion.ops-*.plist ~/Library/LaunchAgents/
launchctl bootstrap gui/501 ~/Library/LaunchAgents/com.fusion.ops-pg-tunnel.plist
launchctl bootstrap gui/501 ~/Library/LaunchAgents/com.fusion.ops-probe.plist
```
Bootstrap the tunnel first — the probe retries via KeepAlive, but starting
both at once costs one failed round to the race.

Alert channel (issues #5/#6/#7/#8): `DeliverAlert` posts the
2-consecutive-fail payload to `FUSION_OPS_ALERT_WEBHOOK` — the fusion-sv
ingest route (`http://127.0.0.1:9100/api/v1/alerts/ingest`,
fusion-supervisor#139). The webhook body follows the ingest contract
(`source`/`kind`/`severity`/`detail`/`dedup_key`; structured `probe` +
`results` ride along as extra keys). The ingest gate records the event
into history.db with `plane=external`. `dedup_key` carries direction
(`<probe>` for fail, `<probe>:recover` for recovery) so a recovery
arriving inside the ingest dedup window is recorded instead of deduped
away (issue #7); repeated fail alerts for the same probe stay suppressed
inside the window.

Push topology (issue #8, updated 2026-11-20 for the self-hosted ntfy): in
addition to the ingest record, the probe pushes a human-readable
notification (plain-text body, `X-Title`, `X-Priority` high for fails) to
`FUSION_OPS_ALERT_PUSH_URL` — a dedicated ntfy topic used only by the
health probe (URL + token live in `~/.fusion-ops/env`, never committed;
subscribe from a phone).

Migrated 2026-11-20 from public ntfy.sh to the self-hosted server
`https://ntfy.fusion-mlx.cn` (fusion-remote issue #3, deny-all token
auth): the probe now sends `Authorization: Bearer <FUSION_OPS_ALERT_PUSH_TOKEN>`
when the token env is set (unset = old public-topic behavior, no header).
Server-side principals (ntfy 2.11 CLI, run as root on the VPS):

- producer: user `ops-monitor`, token in `~/.fusion-ops/env`,
  `ntfy access ops-monitor 'ops-health-*' write-only`
- consumer: user `dahai-phone` (password handed to the owner, not
  committed), `ntfy access dahai-phone 'ops-health-*' read-only`

Topic rules that survive the migration: **high-entropy topic names
still required** (defense in depth — the ACL is per-topic-pattern, and
the name must not leak the feed even if a token leaks) and **one
producer class per topic** — health alerts keep their own topic so a
flapping service flooding the supervisor-wide `alert_url` topic cannot
drown them (seen live 2026-11-19: 109 flood messages in 30 min on the
shared topic).

## VPS nginx hardening (issue #9)

Applied 2026-11-19 (nginx 1.24.0, Ubuntu; pre-change copies in
`/root/nginx-issue9-backup/`):

- `/etc/nginx/nginx.conf`: global `ssl_protocols TLSv1.2 TLSv1.3;`
  (was TLSv1/1.1/1.2/1.3 — inert under OpenSSL 3 seclevel but able to
  regress), `server_tokens off;` uncommented.
- `headscale.conf`: added `ssl_protocols TLSv1.2 TLSv1.3;`, HSTS,
  `X-Content-Type-Options nosniff`.
- `client_max_body_size` explicit per vhost: 20m on fusion-mlx.cn and
  bench-site (headroom for API/BFF payloads; no known large uploads),
  1m on headscale (control plane).
- Stale `bench-site.bak-xray-out` moved out of `sites-enabled/` — nginx
  includes every file in that directory, so the old full server copy was
  live configuration with duplicate `server_name`s.
- The reported duplicate `location /api/auth/` blocks turned out to be in
  *different* `server` blocks (http vs https) — legal config, no same-block
  duplicate existed.
- Live acceptance: TLS1.0 handshake rejected, `Server: nginx` (no
  version), headscale headers present, fusion-mlx.cn root/auth/BFF/shell
  unchanged (gateway 404s verified identical to loopback baseline).

Item 4 (0.0.0.0:8100 listener): the listener was the legacy LinguaKids
deploy (`frontend/serve.py`, not tracked in any repo tree). Loopback bind
was applied live (`127.0.0.1`, verified via `ss`), then the owner
decommissioned LinguaKids on this VPS the same evening — the whole app
moved to `/root/decommissioned/linguakids-1119/`, `linguakids-serve` and
`linguakids-agent` are stopped + disabled, port 8100 closed. An upstream
issue filed against fusion-k12-teacher (#42) was closed as wrong-repo —
the code never lived there. Default-host (bench.dpdns.org) surface
trimming and the xray location remain owner decisions.
