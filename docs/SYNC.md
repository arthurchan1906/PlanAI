# AIPM 数据库增量同步（M2a / M2b）使用与运维手册

2026-12-28。设计见 `../aipmc-server/M2-DESIGN.md`（§10.4 M2a / §10.5 M2b）；服务端在
`../aipmc-server`（`aipmc-server` 二进制）。

## 1. 范围

| 同步 | 表 | 语义 |
|---|---|---|
| ✅ | `discussion_log` | 追加；INSERT + metadata/session_id UPDATE；DELETE 不传播 |
| ✅ | `links` | 语义键（5 元组）归并，canonical id `link-<sha256(json_array(key))[:16]>` |
| ✅ | `tasks` | 字段级三方合并（`updated_at` 取较新 / `created_at` 取较早；合并后校验 title/priority/status） |
| ✅ | `task_notes` | append-only（仅 INSERT，删除不传播） |
| ⏳ | `commits` | M3（`../aipmc-server/M2B-COMMITS-DESIGN.md`），当前设备本地 |

不同步：`_aipmc_*` 系统表、FTS 派生索引、`vectors`、`inject_log`、`agent_status` 等
设备本地/派生数据。

## 2. 服务端

```sh
cd ../aipmc-server
CGO_ENABLED=0 go build -o aipmc-server .
./aipmc-server serve --data-dir ./data --token "$AIPMC_SYNC_TOKEN" --addr 127.0.0.1:8787
```

- 非 loopback 地址必须配 `--tls-cert/--tls-key`（或显式 `--insecure-http`）。
- 数据布局：`<data-dir>/projects/<project_id>/sync/{state.db,baseline.db,baseline.json}`。
- 健康检查：`GET /healthz`。

## 3. Token

解析顺序：`AIPMC_SYNC_TOKEN` 环境变量 → `.pmai/sync.json` 的 `token`（interim）→
aipmc 凭据库 `aipmc-sync`（`aipmc key set aipmc-sync <token>`）。
来自环境变量 / 凭据库的 token **不会**写入 `sync.json`；只有显式 `--token` 会临时落盘。

## 4. 选主（第一台设备）

```sh
aipmc sync enable --server http://127.0.0.1:8787 --yes
```

- `--server` 默认取 `AIPMC_SYNC_SERVER`，`--token` 默认取 `AIPMC_SYNC_TOKEN`（均可显式传参覆盖）。
- 无 `--yes` 只打印 preview（tasks/discussion_log/commits/links + 全业务行数）后退出。
- 流程：检查 outbox 为空 → 注册项目 → 快照（`VACUUM INTO`）→ 上传 → bootstrap →
  本地 InitLocal → 写 `.pmai/sync.json`（0600）。
- 幂等：若服务器已有 baseline，仅当本设备创建过该 baseline（cfg 匹配或 pending 快照 id
  匹配服务端 `baseline_snapshot_id`）才续跑；其他设备会报错并提示用 `sync bind`。

## 5. 其他设备接入

```sh
aipmc sync bind --server http://127.0.0.1:8787 --project-id <主设备 project_id>
```

- `<主设备 project_id>` 从主设备 `aipmc sync status` 的 `config.project_id` 获取，或查
  `~/.aipmc/projects.json` 中对应路径的 `project_id`。
- 本机无数据：直接下载并校验 baseline（sha256 + integrity_check + schema v12 + cursor）后安装。
- 本机有数据：先报 `ConfirmError`（本地 vs 基线计数）且不改任何文件；加 `--yes` 才继续：
  - 默认**软丢弃**：`pmai.db`（含 `-wal/-shm`）改名归档为 `pmai.db.discarded-<ts>`；
  - `--yes --discard-local` 才硬删。
- 安装前先写同目录 `*.bind-staging-*` 校验，再换入；失败不会丢本地库。
- 绑定 `~/.aipmc/projects.json` 的 project_id 为主设备 id；保留 `.pmai/config.json`。

## 6. 后台同步与命令

`aipmc serve` 在 `.pmai/sync.json` enabled 且有 token 时自动启停 worker：
- push 排空：200 ops/批；pull 追平：50 行/批 + 10ms pause（见 SPIKE-ATTRIBUTION）；
- 失败指数退避（≤5×poll interval，±20% jitter）。

```sh
aipmc sync status                 # 本地 + 远端状态（不显示 token）
aipmc sync disable                # 停止捕获（保留数据与 outbox）
aipmc sync conflicts              # 列出未解决冲突（fields_json 为冲突字段）
aipmc sync resolve <id> --keep-local
aipmc sync resolve <id> --accept-remote
aipmc sync resolve <id> --select title=remote,status=local
aipmc sync resolve <id> --discard-local   # 仅 err-* 毒丸
```

## 7. 冲突语义

- `discussion_log` / `links`：LWW + 冲突留档（`keep_local` 重定基重推；`accept_remote` 应用远端）。
- `tasks`：字段级三方合并（共同祖先 = `_aipmc_sync_revisions.base_json`）：
  - 仅一侧改动 → 取改动侧；两侧同值 → 合并；两侧不同值 → 字段冲突；
  - `updated_at` 取较新、`created_at` 取较早非空；
  - 自动合并后校验 `title` 非空 / `priority∈{P0,P1,P2}` / `status` 非空，不合规转字段冲突；
  - `field_select` 必须对**每个冲突字段**显式选 `local` 或 `remote`。
- `task_notes`：append-only，无冲突。

## 8. 排障与升级

- schema 版本两端必须一致（当前 **v12**）；不一致时 push 返回 `schema_mismatch`。
- 升级自旧 baseline（如 M2a 的 v10/v11）：服务端 `EnsureRegistryTables` 自动从
  `baseline.db` 回填新表 revisions/current；客户端 `EnsureSchema` 补种
  tasks/task_notes revisions v1。`AIPMC_REAL_E2E=1` 的
  `TestRealServerUpgradeBackfillE2E` 覆盖该路径。
- `sync enable` 前 outbox 必须为空；`bind` 会拒绝仍在运行的数据库实例（WAL 非空）。
- 日志：`aipmc serve` / `sync` 的同步事件经 `u.LogShared("SYNC", ...)` 写入
  `<项目>/.pmai/logs/aipmc.log`（`grep '\[SYNC\]'`）。
- 回归：
  ```sh
  GOCACHE=/tmp/gocache-aipmc ./scripts/regression.sh
  AIPMC_REAL_E2E=1 AIPMC_SYNC_DRILL_DB=/tmp/m1a-drill/m2src.db GOCACHE=/tmp/gocache-aipmc ./scripts/regression.sh
  ```
  （`AIPMC_REAL_E2E=1` 跑真实服务端三库 E2E、升级回填 E2E、2000 条积压、pull 期间前台写
  延迟复测；`AIPMC_SYNC_DRILL_DB` 另跑 171MiB 真实库全量演练。）

## 9. 实测口径说明

- 积压吞吐（`TestRealBacklogSyncDrill`）：`WorkerOptions.Pause` 用 **1ms**（生产默认 10ms），
  所以“pull 2000 ≈ 245ms”是激进回放上界；生产默认 10ms 时 40 批约多 +400ms。
- 前台写延迟（`TestRealPullLatencyWithForegroundWrites`）：单机、同进程双连接（非跨进程
  hook）、2KB 行、3 轮 × 2000 变更；每轮 200 次前台写无间隔，约 0.1–0.2s 写完，只与
  ~0.5s 的回放前段重叠。结论与 SPIKE-ATTRIBUTION 同量级（p95 ≈ 9.5ms / max ≈ 10–11ms）。
- 升级回填 E2E（`TestRealServerUpgradeBackfillE2E`）：在 v12 baseline 上删
  registry/revisions/current 做**行级模拟**，并非真实 v10/v11 旧 schema 快照。
