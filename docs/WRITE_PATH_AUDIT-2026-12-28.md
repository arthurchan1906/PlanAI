# 写路径审计与不变量（2026-12-28）

起因：2026-12-28 Claude/Codex 五轮交叉审核（远程数据库增量同步技术验证）暴露了
部分提交、吞错、`INSERT OR REPLACE` 语义、并发重试覆盖不足等问题。本文件固化
审计结论；自动检查见 [`store/write_invariants_test.go`](../store/write_invariants_test.go)，
一键回归见 [`scripts/regression.sh`](../scripts/regression.sh)。

## 五条写路径不变量

1. 一次业务操作涉及多张表/多步写入 → 必须走 `writeTx`（含读），任一步失败整体回滚。
2. 不允许丢弃写错误（`execBusy(...)` / `.Exec(...)` / `.ExecContext(...)` /
   `_, _ =` / `defer` / `go`）。确属派生的 fail-open 写必须在下方显式登记。
3. 可同步业务表禁止 `INSERT OR REPLACE`，统一 `ON CONFLICT DO UPDATE`。
   唯一白名单：`fts5_index`（派生索引，本地重建）。
4. 修改公开函数错误契约 → 检查所有调用方（MCP / Web / CLI / Agent 文案）。
5. 每个业务写入口必须有失败回滚回归测试。

## 业务写入口（store 核心层）

| 入口 | 事务 | 失败回滚测试 | 备注 |
|---|---|---|---|
| `CreateTask` | `writeTx` | `TestTaskCreationAtomic` | tasks + event + plan 同事务 |
| `UpdateTask` / `UpdateTaskWithFields` | `writeTx` | `TestTaskUpdateAtomic` / `TestCombinedTaskUpdateRollsBack` | status/note/title/priority/phase 同事务；done-gate 拒绝不残留笔记 |
| `ReviewIdea` | `writeTx` | `TestRelatedWritesAtomic` | |
| `UpdateCanon` | `writeTx` | `TestCanonAtomicAndUpsert` | canon + canon_items 同事务，读取也在事务内 |
| `DeleteThread` | `writeTx` | `TestRelatedWritesAtomic` | thread + thread_items 同事务 |
| `AddToThread` | `writeTx` | `TestRelatedWritesAtomic` | `ON CONFLICT DO UPDATE` |
| `UpdateTaskFields` | 单语句 | `TestStoreReturnsInjectedWriteErrors` 等 | 单条 UPDATE（含 updated_at）；缺失目标统一 `missingTarget` |
| `PlanTask` / `UpdateTaskCheckpoint` | 单语句 | `TestStoreReturnsInjectedWriteErrors` | 单条 UPDATE |
| `UpsertDaily` | 独占连接 + `BEGIN IMMEDIATE` | `TestDailyUpsertUsesUpdate` | 读改写同一连接；rollback 失败已记共享日志 |
| `StoreGitCommit` | 单事务 INSERT + deferred 派生 FTS | — | `refreshCommitSearch` 失败只记日志（设计如此，不阻塞 Git 同步） |
| `BackfillCommitTask` | 单 UPDATE + 本地 event 标记 | — | `markEventProcessed` 是本地观测状态，fail-open |
| 其余 `Create*` / `Update*`（Plan、Bug、Decision、Idea、Comment、Roadmap、Principle、Link、DocRecord、Vision、Thread、AgentProfile、GraphEdge、Event） | 单语句 `execBusy` | — | 不跨表，无部分提交风险 |
| `LogDiscussion`（`store/discussion.go`） | 单 INSERT + fail-open 派生 | `m05` 真实写路径测试 | `discussion_log` 是同步表，单行写入可与 outbox 同事务；`agent_status`/FTS 为本地/派生，失败不阻塞（fail-open），另有 spool 兜底 |

## 显式豁免（fail-open / 派生 / 本地）

- `refreshCommitSearch`：FTS 派生刷新，失败记日志。
- `touchAgentStatus`：本机 agent 状态（设备本地数据，不同步）。
- `pmdb.SyncFTS5Entity`：FTS 派生索引，`fts5_index` 是唯一 REPLACE 白名单。
- `markEventProcessed` / `MarkEventsConsumed`：本地已读/已处理状态，不同步。
- `RecordAudit` 失败写共享日志（审计失败不阻塞业务）。

## 自动检查

- `go test ./store -run TestWriteInvariants`
  - 全仓非测试 Go 代码 AST 扫描；
  - 禁止丢弃 `execBusy` / `.Exec` / `.ExecContext` 返回值；
  - 禁止同步表 `INSERT OR REPLACE`（仅 `fts5_index` 白名单）。
- `./scripts/regression.sh`
  - 客户端 `go vet ./...` + `go test ./...`；
  - `aipmc-server/m05` `go vet` + `go test -count=1 ./...`；
  - `GOOS=windows GOARCH=amd64 go build ./...`；
  - 两条都绿作为后续每轮门槛。

## 已知未闭环（下一轮）

- `LogDiscussion` 目前 `touchAgentStatus` / `SyncFTS5Entity` 仍以 `_ =` 忽略（fail-open，已豁免）；
  接入 outbox 时只需保证 discussion_log 单行与 outbox 同事务，不需要把三个写包成一个大事务。
- 多字段冲突合并（真实 tasks 12+ 列）、300–350ms 写入尖峰归因、快照内嵌一致游标（M1a）仍待做。
