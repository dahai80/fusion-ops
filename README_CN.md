# fusion-ops（中文版）

Fusion 飞轮的运营数据仓库（architecture/fusion-flywheel-1119.md）：拥有 `fusion_ops` PostgreSQL 数据库、喂给 `mined_issues` 的失败聚类引擎，以及控制增长边界、满足隐私合规的保留/清理任务。

## 组件

| 二进制 | 用途 |
|---|---|
| `cmd/migrate` | 独立的部署期迁移执行器（幂等，advisory-locked） |
| `cmd/fusion-ops` | API 服务：阈值查询 + issue 回填 + 周期性聚类；缺少 DB 权限时 fail-closed |
| `cmd/fusion-ops-job` | 一次性维护任务（`-job=retention\|cluster\|migrate\|taskproj`），供 supervisor T2 调度；`-job=taskproj -taskproj-file=<jsonl>` 导入仅元数据的任务效率导出（issue #30） |
| `cmd/fusion-ops-probe` | 黑盒站点健康探测（issue #4）：HTTP 路径 + TLS 到期 + DNS 与期望 IP 比对；2 轮防抖；经 supervisor 通道 webhook 告警 |
| `cmd/fusion-broker` | fusion-link 设备 broker（issue #10）：nginx `/link/` 后的 WSS 端点，`fusion_ops` 中的设备注册表 + 24h 任务邮箱，Prometheus 指标在 `:11401` |
| `cmd/fusion-ops-clean` | 计划垃圾/日志清扫（issue #15）：glob 策略 + 年龄下限 + 单次运行大小预算，默认 dry-run，每个决定都审计进 `cleanup_audit`；绝不触碰 git 跟踪文件。两阶段确认（issue #17）：实删必须先审 plan 清单（`-confirm` 且候选集指纹一致），确认后的文件先进 7 天隔离区、到期才真删；模型权重（`checkpoints/`、`*.safetensors`、`*.gguf`、`*.ckpt`、`*.pt`、`*.pth`）永不进候选。VPS timer 04:10（`/opt/fusion-ops`）；Mac launchd 10:00（`~/fusion`，见 docs/operations.md） |
| `cmd/fusion-ops-report` | 运营报告生成器（issue #24）：按已认可模板从真实运营数据生成日报/周报/月报，写入 `ops_reports`（按 kind+period 幂等 upsert）；VPS timer 07:30 跑 `-kind=auto`（每天日报、周一出周报、每月 1 号出月报）。读取走 `GET /api/reports` / `GET /api/reports/{id}`——web-shell 报告页面消费（web-shell#206）；`kind` 同时接受 `business-daily/weekly/monthly`（issue #29，web-shell#208——workspace 经营报告生成器直接入库，无写接口） |
| `cmd/fusion-ops-drift` | 主机漂移检查器（issue #38 items 3-7）：隧道监听、nginx 路由覆盖、bench-site 进程环境必需变量、网关 `site-bff` 模型白名单（按服务作用域解析 yaml）、SQLite schema 与期望表清单比对、journal 错误模式（单单元变量或多单元 `JOURNAL_SPECS`）、必须保持 inactive 的服务、ntfy 发布+消费回环、办公端 key 哈希对检查。每次运行写一行 `drift_report`（source=`ops`）供 Mac 探针监视（`FUSION_OPS_DRIFT_WATCH`）；双主机 15 分钟 timer每次运行写一行 `drift_report`（source=`ops`）供 Mac 探针监视（`FUSION_OPS_DRIFT_WATCH`）；双主机 15 分钟 timer |
| `cmd/fusion-ops-mailbox` | 支持邮箱采集（issue #23）：IMAP 轮询 `support@fusion-mlx.cn`（15 分钟一次，VPS timer）写入 `support_tickets`——Message-ID 去重、In-Reply-To 串线程、规则打标（spam/abuse/sales/bug；自动化通知邮件按 List-Id/Auto-Submitted/Precedence + noreply 发件人启发式打 `notification` 标，issue #28）、附件只记元数据。控制台 API：`GET /api/tickets`、`POST /api/tickets/{id}/status`（new→replied→closed，回复仍由人工发出）、`GET /api/tickets/summary` 汇入日报 |

## 黑盒站点健康探测（issue #4）

在 Mac 侧、VPS 之外运行（off-host 视角：能看到 on-box 进程监控看不见的 TLS 链、DNS、网关级故障）。确定性判定 —— 不用 LLM。每轮向 `ops_events` 追加 `health_probe` 事件；告警（`health_alert`）仅在连续 2 轮失败后触发，处于告警 FAIL 状态后的首次成功发恢复通知；探测端自身断网只记日志、绝不告警（连通性哨兵）。

```bash
FUSION_OPS_EXPECTED_SITE_IP=47.82.117.121 go run ./cmd/fusion-ops-probe        # 守护进程，5m 间隔
FUSION_OPS_EXPECTED_SITE_IP=... go run ./cmd/fusion-ops-probe -once            # 单轮（supervisor T2 风格）
```

| 环境变量 | 默认值 | 含义 |
|---|---|---|
| `FUSION_OPS_PROBE_SITE` | `https://fusion-mlx.cn` | 探测目标基址 |
| `FUSION_OPS_PROBE_PATHS` | `/,/auth/` | HTTP 路径（状态码白名单 + 非空 body = 通过） |
| `FUSION_OPS_PROBE_KEYWORD` | 未设置（规则关闭） | body 必须包含该子串；`FUSION_OPS_PROBE_KEYWORD_INVERT=1` 反转（必须不包含）— issue #34 |
| `FUSION_OPS_PROBE_TCP` | 未设置（检查关闭） | 逗号分隔的 `host:port` 连接检查 — issue #34 |
| `FUSION_OPS_PROBE_PING` | 未设置（检查关闭） | 经 `ping` 二进制的 ICMP 回声目标（非特权；无 ping 二进制则跳过）— issue #34 |
| `FUSION_OPS_PROBE_LOGIN_BASE` | 未设置（检查关闭） | 登录链检查：POST `/api/auth/login` 携带假凭证（400/401/403/422/429 = 存活；404/5xx = FAIL）+ GET `/auth/api/identity/.well-known/jwks.json`（网关→identity 链）— issue #35 |
| `FUSION_OPS_PROBE_HTTP` | 未设置（检查关闭） | 运维自定义 HTTP 检查，逗号分隔的 `name=path@codes[~keyword]`（keyword `!` 前缀反转；含 3xx 期望码时判定重定向响应本身）— issue #38 |
| `FUSION_OPS_PUSH_WATCH` | 未设置（监控关闭） | 逗号分隔的 `name:timeout` push 心跳监控（如 `nightly:30m`）；心跳缺失/过期/报 down 会 FAIL 并走既有去抖告警管线 — issue #35 |
| `FUSION_OPS_HOST_WATCH` | `0`（关闭） | `1` = 监控 API server 上报的 VPS 主机指标行：磁盘（最小剩余 GB / 最大使用率）、内存、CPU；阈值可经 `FUSION_OPS_HOST_DISK_MIN_GB`（10）、`FUSION_OPS_HOST_DISK_MAX_PCT`（85）、`FUSION_OPS_HOST_MEM_MAX_PCT`（90）、`FUSION_OPS_HOST_CPU_MAX_PCT`（90）、`FUSION_OPS_HOST_MAX_AGE`（15m）覆盖 — issue #35 |
| `FUSION_OPS_DRIFT_WATCH` | 未设（关） | 监视这些主机的 `drift_report` 行（如 `cn,hk`）；缺失/过期/失败均 FAIL；`FUSION_OPS_DRIFT_MAX_AGE`（45m）限制报告时效 — issue #38 |
| `FUSION_OPS_PROBE_PREFIX` | _（空）_ | 给所有探针结果名加前缀（`bench:site:/`），同主机第二探针实例的判定数据互不串扰 — issue #38 |
| `FUSION_OPS_EXPECTED_SITE_IP` | 未设置（跳过 DNS 探测） | DNS 检查用的期望 VPS IP |
| `FUSION_OPS_PROBE_INTERVAL` | `5m` | 守护进程节奏 |
| `FUSION_OPS_ALERT_WEBHOOK` | 未设置（仅记日志） | 告警 payload 的 POST 目标（ingest 契约 body；生产：fusion-sv `:9100/api/v1/alerts/ingest`） |
| `FUSION_OPS_ALERT_PUSH_URL` | 未设置（不推送） | 人类可读通知的直接推送目标；生产：自托管 ntfy 主题 `https://ntfy.fusion-mlx.cn/ops-health-…` |
| `FUSION_OPS_ALERT_PUSH_TOKEN` | 未设置（无认证头） | 推送目标的 Bearer token —— 自托管 ntfy（deny-all 认证）必填；公开 ntfy.sh 主题可不设 |
| `FUSION_OPS_PROBE_CONTROL` | `cloudflare.com` | 探测端连通性哨兵 |

TLS 探测在剩余有效期 <14 天时 FAIL；判定状态从 ops_events 历史播种，单轮运行会延续 FAIL 状态而不是重置。

## 部署（issue #5）

唯一事实源：生产 ops 存储是 VPS PostgreSQL `fusion_ops`。任务（`fusion-ops-job` 经 systemd timers：retention 每日 03:30，聚类每小时）与 API 服务（`fusion-ops.service`，监听 `127.0.0.1:11400`）运行在 VPS；黑盒探测留在 Mac，通过 launchd 保活的 SSH 隧道写入（`127.0.0.1:15432` → VPS PG，生产 PG 绝不暴露公网端口）。单一存储接收 gateway + 探测 + 任务的全部输出。

```bash
./scripts/deploy-vps.sh    # 构建 linux/amd64、上传、安装、迁移、启用
```

细节、Mac 探测安装与告警通道状态见 `docs/operations.md` § Deployment topology。

VPS 上还托管 `fusion-artifacts-engine`（issue #22，端口 11451，仅本机绑定的 JSON-RPC artifact 存储；源码在 `fusion-artifacts-engine` 仓库，`deploy-vps.sh` 负责下发 systemd unit 并启用服务）。网关通过共享 API key 把 `/api/v1/artifacts` 代理到该服务——详见 `docs/operations.md` § fusion-artifacts-engine。

## Schema v1

- `ops_events` — 运营事件（gateway/identity/commerce/cowork/autotest/support/ops/broker）；索引 `(source, ts)`、`(event_type, ts)`
- `ops_prompts` — prompt 样本（仅 opt-in 或双重脱敏文本，上游采样上限 10%）
- `mined_issues` — 失败聚类（`cluster_key = source|error_signature`），阈值 + 回填工作流（`new` → `open` → `closed`）
- `feedback` — support-agent 结构化消息分类
- `drop_counters` — 发射端背压丢弃审计；每月 rollup 进 `ops_events`（`emitter_drop`）
- `cleanup_audit` — 计划清扫任务的删除审计（issue #15）：每个候选一行（`deleted` / `would_delete` / `kept` + 原因），psql 可查
- `device_registry` — fusion-link 绑定设备（issue #10）；token 以 sha256 哈希存储，状态镜像在线连接；hello 上报的 hostname/platform、心跳健康快照与 console `tags`（issue #11）
- `task_mailbox` — 为离线设备暂存的任务；由 retention 任务执行 24h TTL，按 (device, task) 幂等；宽状态机 + steps/error 读模型（issue #11）
- `task_events` — 尽力而为的任务进度历史（设备 `task.event` 上行，issue #11）
- `task_items` / `task_call_events` / `task_export_watermarks` — 任务效率投影（issue #30，migration 0011）：仅元数据的工作项结果 + 模型调用 token 事实，按 `(tenant, source, event_id)` 幂等，`logical_call_id` 跨源去重；未知用量持久化为 NULL（绝不强转 0）；按 (tenant, source) 的导出水线支持增量重放

## 任务效率投影（issue #30）

任务效率方案（architecture/task-efficiency-1207.md §3.6/§4）的存储 + 读取侧。fusion-ops 持有事实表、带水线的 JSONL 导入（`fusion-ops-job -job=taskproj -taskproj-file=…`）与租户锚定的读契约。导入器自动识别 fusion-bench 记账账单格式（bench#142：`model_calls`/`work_item.final_status`/`usage_source`；`-taskproj-source` 标注批次，默认 `bench`）——bench 账单里 unknown 用量（字面 0）入库为 NULL，绝不按 0 记账——以及 harness stage-1b 结算格式（harness#279：`request_id`/`metrics`，批量走 `settlements`；`-taskproj-settlement-source` 默认 `harness`）。结算映射：按 stage-0 有效算力 `uncached_input`+`visible_output`+`reasoning` 入账，缓存单列；无用量报告的结算保持 `unknown`/NULL——缺失成本按未知呈现，绝不免费（issue #31）。网关侧已在调用链携带任务键（gateway#790）。记账不变量：未知用量保持 NULL 并以下界呈现；不完整 cohort 抑制胜负判定（`insufficient_evidence`）；每次读取都带 `schema_version` / `accounting_version` / `as_of` / `sample_count`。

| 端点 | 说明 |
|---|---|
| `GET /api/task-usage?tenant=&item=[&product=]` | 单项账单：尝试次数、模型调用、已知/估计 token、未知调用数、按尝试分段、完整性 |
| `GET /api/task-cohort-compare?tenant=&baseline=&candidate=` | 分臂对比；除非两臂完整且都有 accepted 项，否则判定被抑制 |
| `GET /api/task-weekly?tenant=&start=&end=` | ISO 周聚合：样本、accepted、已知 token、覆盖率 %（仅在分母已知时给出）、返工重的条目 |
| `GET /api/task-items?tenant=&limit=[&product=]` | 近期工作项列表（新→旧）：outcome、任务类型、accepted_at、单项完整性提示（调用数 / unknown 调用 / 已知 token）|

三个接口都拒绝空或通配（`*`）租户——读取绝不跨租户。

## Broker（issue #10）

设备向外连接 `wss://fusion-mlx.cn/link/ws`（nginx TLS → `127.0.0.1:11401`）。协议 = PRD §7 envelope `{v, type, ts, device_id, seq, payload}`；通过绑定 token（hello/hello_ack）认证。任务直接派发给在线设备；离线设备进入 PG 邮箱、重连时排空（重连风暴安全）。`ops_events` 只为失败/状态迁移增加 `broker` 发射行（`device_online`、`device_offline`、`task_failed`）—— 心跳流量绝不入流。

开通设备（token 走环境变量，绝不走 argv）：

```bash
FUSION_OPS_DATABASE_URL=... FUSION_BROKER_PROVISION_DEVICE=<id> \
FUSION_BROKER_PROVISION_TOKEN=<secret> FUSION_BROKER_PROVISION_VERSION=<v> \
go run ./cmd/fusion-broker
```

派发：`POST /api/tasks`，body `{device_id, task_id, type, params}`（仅 localhost）。指标：`GET /metrics`（`broker_devices_online`、`broker_tasks_queued`、`broker_tasks_dispatched_total`、`broker_wss_errors_total`）。

面向 site console 的读接口（issue #11，bearer key 经 `FUSION_BROKER_API_KEY`，请求头 `Authorization: Bearer <key>`）：

| 端点 | 说明 |
|---|---|
| `GET /api/devices` | 设备表：hostname/platform、实时 `online` 标志、`connected_since`、心跳推导的 `services`、`tags`（`is_default_execution` = tags 包含 `default-execution`） |
| `GET /api/tasks?limit=50` | 任务列表（最新在前，上限 200）；超过 TTL 的滞留 queued 任务在读取时翻转为 `expired` |
| `GET /api/tasks/{task_id}` | 任务详情：状态、`steps`（设备上报进度）、结构化 `error` `{code,message}` |
| `GET /api/tasks/{task_id}/events` | 进度历史，最旧在前（轮询 feed，活跃时约 2s） |

任务状态机：`queued → dispatched → running → awaiting_local_confirm → completed|failed|expired`。设备经 `task.event` 帧上报进度（`started`/`running`、`awaiting_local_confirm`、`completed`/`succeeded`、`failed`）；失败上行同时发出 `task_failed` ops_event。 设备上行的 `error` 帧（issue #19）会被接受（每帧一条 `device_error` ops_event）而不再被拒收；已处理的上行会回 `ack` 帧（引用 `seq`），设备 outbox 据此丢弃已重放帧（PRD §11）。

## API（默认 `127.0.0.1:11400`，仅 localhost）

| 端点 | 说明 |
|---|---|
| `GET /` | Shell 模块入口文档（issue #39）：自包含 HTML 页面，列出最新报告——网关代理把 `/shell/fusion-ops/` 重写到该上游根路径 |
| `GET /healthz` | 存活检查 + DB ping |
| `GET /api/clusters?threshold=5&hours=24` | 可起草 issue 的聚类（窗口内 count >= threshold，或 P0 单例）；输出为脱敏 v1 |
| `POST /api/clusters/backfill` | `{"cluster_key","issue_url"}` —— 记录已起草 issue，停止重复起草 |
| `POST /api/clusters/close` | `{"cluster_key"}` —— 标记 issue 已关闭，停止起草 |
| `POST /api/jobs/retention` | 触发一轮 retention（演练 / 手动运行） |
| `GET /api/task-usage` / `GET /api/task-cohort-compare` / `GET /api/task-weekly` / `GET /api/task-items` | 任务效率读接口（issue #30/#32；租户绑定，见上节） |
| `GET /api/eval-reports[?limit=]` / `GET /api/eval-reports/{name}` | 只读 eval 报告服务（issue #32），目录由 `FUSION_OPS_EVAL_REPORTS_DIR` 配置；列表窥探 `run_id` / `gate_decision.decision` |
| `GET /api/episode-manifests[?limit=]` / `GET /api/episode-manifests/{name}` | 只读 episode manifest 服务（issue #32），目录由 `FUSION_OPS_EPISODE_MANIFESTS_DIR` 配置；列表窥探 `records_total` / `records_passed` |
| `POST /api/push/{token}?status=up\|down[&msg=][&ping=ms]` | Push 心跳上报（issue #35）：脚本/设备自报存活；落为 `ops_events` source=`push` 行，Mac 探测端监控其过期 |

## 配置（环境变量）

| 变量 | 默认值 | 说明 |
|---|---|---|
| `FUSION_OPS_DATABASE_URL` | `postgres://127.0.0.1:5432/fusion_ops?sslmode=disable` | DSN，符合 DB-3 |
| `FUSION_OPS_LISTEN` | `127.0.0.1:11400` | API 绑定地址 |
| `FUSION_OPS_CLUSTER_INTERVAL` | `15m` | 周期聚类节奏 |
| `FUSION_OPS_THRESHOLD` | `5` | 默认起草阈值 |
| `FUSION_OPS_MIGRATIONS_DIR` | `migrations` | 迁移 SQL 目录 |
| `FUSION_BROKER_LISTEN` | `127.0.0.1:11401` | Broker 绑定地址（issue #10） |
| `FUSION_BROKER_API_KEY` | _（空）_ | 门禁 `GET /api/*` 读接口的 Bearer key（issue #11）；空 = 仅限 loopback 调用方 |
| `FUSION_BROKER_PROVISION_TAGS` | _（空）_ | 开通时的逗号分隔设备 tags（issue #11） |
| `FUSION_BROKER_PROVISION_HOSTNAME` | _（空）_ | 开通时预置 `device_registry.hostname`（issue #12） |
| `FUSION_BROKER_PROVISION_PLATFORM` | _（空）_ | 开通时预置 `device_registry.platform`（issue #12） |
| `FUSION_OPS_SHELL_GATEWAY_URL` | `http://127.0.0.1:11432` | shell 保活用的网关基址（issue #26） |
| `FUSION_OPS_SHELL_ADMIN_KEY` | _（空）_ | 网关 `web_shell.admin_key` —— 未设置则禁用 shell 注册/心跳 |
| `FUSION_OPS_SHELL_UPSTREAM` | `http://127.0.0.1:11400` | fusion-ops shell 清单里声明的 upstream |
| `FUSION_OPS_SHELL_KEY_FILE` | `~/.fusion-ops/web_module_key` | 网关签发的 fm- 模块密钥存储（0600，来自注册响应） |
| `FUSION_OPS_PUSH_TOKENS` | _（空）_ | Push 心跳 token，逗号分隔的 `token:name` 对（用 `openssl rand -hex 16` 生成）；重启生效 — issue #35 |
| `FUSION_OPS_HOST_METRICS` | `1` | `0` 关闭 API server 的主机自报（磁盘/内存/CPU 每 5 分钟写入 `ops_events`，source=`ops`）；`FUSION_OPS_HOST_DISK_PATHS` 追加 statfs 路径（默认 `/`）— issue #35 |
| `FUSION_OPS_DRIFT_*` | _（空）_ | 主机漂移检查配置（`fusion-ops-drift` 经 EnvironmentFile 读取，issue #38）：`HOST`、`PORTS`、`NGINX_LOCATIONS`、`ENV_SERVICE`+`ENV_REQUIRED`、`GATEWAY_CONFIG`+`ALLOWED_SERVICE`+`ALLOWED_MODELS`、`SQLITE_DB`+`SQLITE_TABLES`、`JOURNAL_UNIT`+`JOURNAL_WINDOW`+`JOURNAL_PATTERNS` 或 `JOURNAL_SPECS`（`unit:pat1,pat2;...`）、`SERVICES_INACTIVE`、`NTFY_URL`+`NTFY_TOKEN`+`NTFY_ROUNDTRIP_TOPIC`、`KEY_HASH_ENV_SERVICE`+`KEY_HASH_ENV_VAR`（服务进程环境值须等于网关 key，raw 或 sha256 均可；值永不落日志） |

## 开发

```bash
go build ./...
go test ./...          # 需要本地 PostgreSQL；使用 fusion_ops_test DB（每次运行重建）
go test ./internal/desensitize/   # 纯单元测试，无需 DB
```

CI 在 Postgres 16 service 容器上跑同一套测试。

## 数据策略

- **保留**（issue #2）：`ops_events` 原始 90d；`ops_prompts.prompt_text` 180d（哈希 + 计数器永久保留）；`mined_issues` / `feedback` 不限。夜间分批清理、避开高峰；`ops_events` 超过约 5000 万行后分区才开始划算 —— 触发点见 `docs/operations.md`。
- **脱敏 v1**（`internal/desensitize`）：按飞轮方案 §3 的 regex 层 —— 邮箱、中国大陆手机号、身份证、API key/token、Luhn 校验的银行卡、IP、URL 凭证、租户/用户哈希。所有经 API 输出的内容都过这一层；原始 PII 绝不持久化进 `mined_issues`。
- **权限探针**：服务启动时 fail-closed，除非角色对全部表持有完整 DML（catalog 检查 + 回滚的金丝雀往返）。

数据库/角色开通与备份/恢复见 `docs/provisioning.md`。
