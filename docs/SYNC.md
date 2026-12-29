# AIPM 数据库增量同步（M2a / M2b / M3）使用与运维手册

2026-12-29。设计见 `../aipmc-server/M2-DESIGN.md`（§10.4 M2a / §10.5 M2b）与
`../aipmc-server/M2B-COMMITS-DESIGN.md` §7（M3 commits）；服务端在 `../aipmc-server`
（`aipmc-server` 二进制）。

## 1. 范围

| 同步 | 表 | 语义 |
|---|---|---|
| ✅ | `discussion_log` | 追加；INSERT + metadata/session_id UPDATE；DELETE 不传播 |
| ✅ | `links` | 语义键（5 元组）归并，canonical id `link-<sha256(json_array(key))[:16]>` |
| ✅ | `tasks` | 字段级三方合并（`updated_at` 取较新 / `created_at` 取较早；合并后校验 title/priority/status） |
| ✅ | `task_notes` | append-only（仅 INSERT，删除不传播） |
| ✅ | `commits` | 一 commit_hash 一行；canonical id `commit-<sha256(json_array(commit_hash))[:16]>`；field3 + review/test 严格者胜；仅完整 40/64 位 SHA 进入同步 |
| ✅ | `commit_tasks` | commit↔task 多对多关系（替代 `commits.task_id` 作为权威关系；`commits.task_id` 仅兼容镜像） |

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
- 无 `--yes` 只打印 preview（tasks/task_notes/discussion_log/commits/commit_tasks/links
  + 全业务行数）后退出。
- 流程：检查 outbox 为空 → commit/link id 迁移 → 注册项目 → 快照（`VACUUM INTO`）→ 上传 → bootstrap →
  本地 InitLocal → 写 `.pmai/sync.json`（0600）。
- 幂等：若服务器已有 baseline，仅当本设备创建过该 baseline（cfg 匹配或 pending 快照 id
  匹配服务端 `baseline_snapshot_id`）才续跑；其他设备会报错并提示用 `sync bind`。
- schema preflight：`sync enable` / `sync bind` 在注册后的 `GET /sync/status` 先校验
  `server_schema == client v13`；不匹配直接报错，不上传快照、不下载/替换本地库。

## 5. 其他设备接入

```sh
aipmc sync bind --server http://127.0.0.1:8787 --project-id <主设备 project_id>
```

- `<主设备 project_id>` 从主设备 `aipmc sync status` 的 `config.project_id` 获取，或查
  `~/.aipmc/projects.json` 中对应路径的 `project_id`。
- 本机无数据：直接下载并校验 baseline（sha256 + integrity_check + schema v10–v13 + cursor）后安装。
- 安装后自动 `EnsureSchema` 升级到 v13、归并迁移 commits/links，并 `InitLocal` 重建
  revisions（不依赖下载基线的本地 revisions 是否涵盖新注册表）。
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
- `commits`：field3；`review_status` 严格者胜（approved > pending > rejected > auto），
  `test_status` 严格者胜（passed > failed > auto > not_run）；`task_id` 兼容镜像差异
  不阻塞同步（权威关系在 `commit_tasks`）；相同 payload 的 base-version 冲突自动收敛。
  注意：先按 base 判定——一侧未改时取另一侧，只有两端都改且不同才走 rank
  （因此显式 `rejected`/`failed` 不会被对端未改的 `auto` 覆盖）。
- `commit_tasks`：field3（`created_at` 取较早）；双端独立创建同一关系时先自动
  合并/收敛，不产生手工冲突。
- `aipm_update_commit(task_id=...)` 是显式重绑（替换全部关系）；追加多 task 请用
  `aipm_record_commit` / `AttachCommitTask`。

## 8. 排障与升级

- schema 版本两端必须一致（当前 **v13**）；不一致时 push 返回 `schema_mismatch`。
  升级 M3 时必须 **server + 所有设备一起升级到 v13**；v12 客户端会被服务端拒绝，
  旧设备完成升级后首次 `sync enable/status` 会触发本地迁移与服务端 registry/基线迁移。
- 本机 `aipmc` 二进制升级（重建 `dist/aipmc` + 重启 serve/MCP + 首次 schema 迁移 +
  回滚）的固定步骤见 **§10**；迁移前会自动备份旧库。
- 升级自旧 baseline（M2a/M2b 的 v10–v12）：服务端 `EnsureRegistryTables` 自动从
  `baseline.db` 回填新表 revisions/current；M3 还会原地迁移旧 baseline 的 commits
  canonical id / `commit_tasks` / 引用与 link id，并重写服务端 links 状态键、刷新
  `baseline.json` 的 sha256/size。客户端 `EnsureSchema` 补齐 sync 触发器并补种
  tasks/task_notes/commits/commit_tasks revisions v1。
  `AIPMC_REAL_E2E=1` 的 `TestRealServerUpgradeBackfillE2E` 与
  `TestRealServerV12BaselineMigrationE2E` / `TestRealServerCommitsSyncE2E`
  覆盖新旧路径（前者在真实 server 的 v12 baseline 文件上触发 commit canonical 化、
  commit_tasks/links 迁移、sidecar digest 刷新，并验证新设备 Bind 成功）。
- `sync enable` 前 outbox 必须为空；`bind` 会拒绝仍在运行的数据库实例（WAL 非空）。
- 日志：`aipmc serve` / `sync` 的同步事件经 `u.LogShared("SYNC", ...)` 写入
  `<项目>/.pmai/logs/aipmc.log`（`grep '\[SYNC\]'`）。
- 回归：
  ```sh
  GOCACHE=/tmp/gocache-aipmc ./scripts/regression.sh
  AIPMC_REAL_E2E=1 AIPMC_SYNC_DRILL_DB=/tmp/m1a-drill/m2src.db GOCACHE=/tmp/gocache-aipmc ./scripts/regression.sh
  ```
  （`AIPMC_REAL_E2E=1` 跑真实服务端三库 E2E、升级回填 E2E、commits E2E、2000 条积压、
  pull 期间前台写延迟复测；`AIPMC_SYNC_DRILL_DB` 另跑 171MiB 真实库全量演练。）

## 9. 实测口径说明

- 积压吞吐（`TestRealBacklogSyncDrill`）：`WorkerOptions.Pause` 用 **1ms**（生产默认 10ms），
  所以“pull 2000 ≈ 245ms”是激进回放上界；生产默认 10ms 时 40 批约多 +400ms。
- 前台写延迟（`TestRealPullLatencyWithForegroundWrites`）：单机、同进程双连接（非跨进程
  hook）、2KB 行、3 轮 × 2000 变更；每轮 200 次前台写无间隔，约 0.1–0.2s 写完，只与
  ~0.5s 的回放前段重叠。结论与 SPIKE-ATTRIBUTION 同量级（p95 ≈ 9.5ms / max ≈ 10–11ms）。
- 升级回填 E2E（`TestRealServerUpgradeBackfillE2E`）：在 v12 baseline 上删
  registry/revisions/current 做**行级模拟**，并非真实 v10/v11 旧 schema 快照。
- v12 baseline 原地迁移 E2E（`TestRealServerV12BaselineMigrationE2E`）：真实
  `aipmc-server` 的 `baseline.db` 上构造 v12 + legacy commit id + link，调用
  `/sync/status` 触发 `EnsureRegistryTablesReport` 迁移，校验 commit canonical、
  `commit_tasks`/link 重写、`baseline.json` SHA 与文件一致，并验证新设备 `Bind`。
- commits E2E（`TestRealServerCommitsSyncE2E`）：A 创建 commit + `commit_tasks` →
  B bind/pull → 双端分别改 review/test（approved/passed vs rejected/failed）→
  严格者胜自动合并并收敛；不覆盖真实 git 短 hash（服务端无仓库，短/空 hash 不同步）。

## 10. 本机 aipmc 二进制升级（含 schema 迁移）

2026-12-29 实测事故：替换 `dist/aipmc` 后，仍在运行的旧 `aipmc serve` / MCP / hook
会在下一次调用时立刻用新二进制打开 `.pmai/data/pmai.db`，触发一次性 schema 迁移
（v9→v13）；旧进程继续运行会报 `数据库 schema 为 vN，当前 aipmc 二进制只支持到 vM`。
（hook/MCP 配置里写的是可移植名 `aipmc`——`paths.ConfigCommand` 在 PATH 命中同一文件
时即存 `aipmc`——因此任何新起的 hook 调用都会直接用 PATH 上的新二进制。）

升级顺序固定为 **先停进程 → 再换二进制 → 最后启动并核验**：

1. 记录现状：`aipmc doctor`（看 `schema_version` / `binary_schema_version` /
   `build_version` / `binary_mtime` / `backup_dir`）。
2. 停掉全部 aipmc 进程：主终端的 `aipmc serve`（其 proxy 子进程随之退出）、各终端的
   `aipmc agent claude` / `aipmc agent codex`（退出会话时 MCP server 也会退出）。
   注意：`aipmc doctor` 只能比较「当前进程自己的二进制」与 `dist/aipmc`，会在从旧拷贝
   启动 doctor 时告警；它**无法识别**内存里仍映射旧 inode 的长期进程（serve/MCP），
   所以这一步必须手动确认全部停掉。
3. 构建：`./build.sh -f`（或 `go build -o dist/aipmc .`；Windows 为 `dist/aipmc.exe`）。
   替换前若仍想手动留一份：
   `sqlite3 .pmai/data/pmai.db "VACUUM INTO '.pmai/backups/pmai-manual-$(date +%Y%m%d-%H%M%S).db'"`。
4. 启动新二进制：`aipmc serve` → 各终端 `aipmc agent claude` / `aipmc agent codex`。
5. 核验：`aipmc doctor`（`schema_version == binary_schema_version`）、`aipmc sync status`；
   首次迁移后应能看到 `.pmai/backups/pmai-pre-migrate-v<旧>-to-v<新>-<ts>.db`。

**迁移前自动备份（2026-12-29 起）**：`db.EnsureSchema` 在库非空且
`user_version < SCHEMA_VERSION`（或触发同步表修复）时，先用 `VACUUM INTO` 备份到
`<项目>/.pmai/backups/pmai-pre-migrate-v<旧>-to-v<新>-<YYYYMMDD-HHMMSS>.db`
（`PMAI_HOME` 模式为 `<PMAI_HOME>/backups/`；文件权限 0600）。
先写 `*.tmp`，只读校验 `quick_check=ok` 且 `user_version == 旧版本` 后才 rename 为正式文件；
复用时同样先校验——0 字节/损坏/版本不符的同名残留不会被复用，会重新备份。
同一 from→to 版本只保留第一份有效备份，迁移重试不会覆盖原始快照；
**备份失败会中止迁移**（fail-closed），不会在无备份时动库。

注意：若手动把另一份同版本旧库恢复到项目路径，请先移走 `.pmai/backups/pmai-pre-migrate-*`
（否则可能复用与当前库不匹配的旧备份）。

**回滚**：

1. 停掉全部 aipmc 进程（同步骤 2）；
2. 用迁移前备份覆盖 `.pmai/data/pmai.db`，并删除同目录的 `pmai.db-wal` / `pmai.db-shm`；
3. 把旧二进制放回 `dist/aipmc`，再按步骤 4 启动。

注意：回滚会丢掉备份时间点之后的写入；旧二进制无法打开已被迁移过的新库。
