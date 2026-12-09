# Inspection checklist (daily / weekly / monthly)

Standing inspection list for the fusion ops surface. Automated items run
via the Mac probe daemon (5m rounds, 2-round debounce, ntfy alerts) and
VPS systemd timers; manual items are the operator review below each
section. Review cadence agreed with the user 2026-12-10 — this list is
part of the daily routine, not a one-off.

Legend: 🤖 = automated (fusion-ops), ✋ = manual review.

## Daily ( automated + 5-minute glance )

| Item | How | Source |
|---|---|---|
| Site paths 200 (`/`, `/auth/`) | 🤖 probe `site:*` | #4/#34 |
| TLS expiry (FAIL <14d) | 🤖 probe `tls` | #4 |
| DNS = expected IP | 🤖 probe `dns` | #4 |
| TCP 443 + ICMP ping | 🤖 probe `tcp:*` / `ping:*` | #34 |
| Login chain alive (site captcha gate + portal jwks) | 🤖 probe `login:*` | #35 |
| Office/benchmarks HTTP checks (307/401/200+JSON) | 🤖 probe `http:*` | #38 |
| Push heartbeats fresh (nightly-job = daily report published) | 🤖 probe `push:*` | #35 |
| Host disk (<10 GB free / <15% headroom), mem, cpu | 🤖 probe `host:*` | #35 |
| Alerts delivered (ntfy topic reachable, token valid) | ✋ glance at phone/ntfy | #8 |
| Daily ops report published 07:30 | 🤖 fusion-ops-report.timer + heartbeat; ✋ skim report | #24 |
| Cluster pass ran hourly, no ERROR lines | ✋ `journalctl -u fusion-ops-cluster` | #2 |
| Mailbox poll green (once IMAP creds exist) | ✋ `journalctl -u fusion-ops-mailbox` | #23 |
| Backup finished (`fusion-sv backup`) | ✋ `fusion-sv status` | #5 |

## Weekly

| Item | How |
|---|---|
| Weekly ops report (Monday auto) content sanity | ✋ `GET /api/reports?kind=weekly` |
| `mined_issues` backlog triage: new clusters worth an issue? | ✋ `GET /api/clusters?threshold=5&hours=168` |
| Retention actually deleting (ops_events size bounded) | ✋ row counts vs last week |
| Disk trend on VPS (55% → ?), clean-job dry-run plan review | ✋ `df -h`, clean-plan.json candidate list |
| Task-efficiency weekly verdicts not `insufficient_evidence` (when data flows) | ✋ `GET /api/task-weekly` |
| Homebrew tap + latest release assets sane | ✋ `brew audit`-style glance, release page |

## Monthly

| Item | How |
|---|---|
| Monthly ops report (1st auto) + §7 support-mailbox summary | ✋ report detail |
| TLS renewal runway (>30d) + cert rotation plan if <45d | ✋ probe history |
| Retention/cleanup policy review: age floors, budgets, quarantine purge | ✋ clean-config.json + cleanup_audit |
| Dependency lock refresh (`requirements.lock`, go deps) | ✋ sync-deps.sh dry run |
| Env inventory drift vs #38 §5 manifest (when shipped) | 🤖 planned |
| Restore drill: pick one recent backup, verify readable | ✋ fusion-sv backup target |

## Open monitoring gaps (tracked in #38, items 3-7)

- HK tunnel monitor (15436 reverse forward, gateway 11432, ntfy 2586)
- nginx route-drift check (explicit `location /api/office/` before catch-all)
- Env inventory drift (bench-site drop-ins, both hosts)
- SQLite schema drift vs `fusion-site/src/db/schema.ts`
- Log watchers: SqliteError / readonly-transaction / pgpool-must-stay-down
- bench.dpdns.org (HK host) probe base
