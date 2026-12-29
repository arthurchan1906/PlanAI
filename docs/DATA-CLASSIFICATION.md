# AIPM 数据分类清单（R0-C，2026-12-29）

基于当前 schema v13 与 `aipmc sync stats` 对真实 AIPM 项目库的只读结构统计（`docs/DATA-STATS-2026-12-29.json`，仅行数/字节/列宽，不含正文）。

分类：

- **shared**：项目共享数据，当前或未来进入增量同步 / 共享基线。
- **local**：设备本地数据，不同步；共享基线中保留空 schema（不携带行）。
- **derived**：可重建派生数据，不同步、不进基线，目标端按需重建。
- **secret**：凭据/敏感配置，永不进入项目库同步、共享基线或明文备份。
- **internal**：同步协议内部状态，按协议重建。

任何表加入共享同步前必须补齐：冲突/删除语义、历史回填归属、重绑保留清单、两端注册表与迁移测试。

> 2026-12-29 R5 更新：schema v14 起共享同步表已从六表扩展到 14 张（新增
> decisions / bugs / plans / roadmap / visions / principles / ideas / verification_log）；
> 下文第 1/2 节为 R0-C 时点记录，具体以 `sync/engine.go` syncedTables 与
> `aipmc-server/syncsvc/registry.go` Registry 为准。

## 1. 当前增量同步六表（shared，R0-C 时点；R5 已扩展至 14 表）

| 表 | 捕获/冲突 | 关键字段与备注 | 统计（真实库） |
|---|---|---|---|
| tasks | full / field3 | 全列同步；`last_note` 含摘要文本（展示需内容授权） | 215 行 / 185 KB；max 17.5 KB |
| task_notes | key / append | `content` 共享；无删除同步 | 701 行 / 361 KB |
| commits | full / field3，filter：40/64 位小写 hex | `files_json` / `review_notes` / `evidence_summary` 属内容；短/空 hash 仅本地 | 510 行 / 190 KB |
| commit_tasks | full / field3，filter：引用有效 commit | 多任务关联语义键 | 493 行 / 36 KB |
| links | full / lww，允许删除 | `note` 共享 | 2,163 行 / 390 KB |
| discussion_log | key / append，**AllowDelete=false** | 推送/拉取 payload 为整行（含 `content` + `metadata`）：content 16.7 MB、metadata **88.2 MB**（工具记录/元数据为主）；单行 max ~915 KB、P95 6.8 KB、P99 15.8 KB；`embedding_json`（若有）属 derived，不应同步；删除不传播 | 49.8k 行 / 109.8 MB |

## 2. 待纳入共享同步的业务表（shared 目标，当前仍为 local / 基线仅空 schema；R5 分批）

| 表 | 备注 | 统计 |
|---|---|---|
| decisions | title/background/decision_text/impact_json/alternatives_json/related_tasks_json | 60 行 / 74 KB |
| bugs | description/error/root_cause/fix/tags | 52 行 / 90 KB |
| plans | scope_json/risks_json/assumptions_json/task_ids_json/source | 13 行 / 13 KB |
| roadmap / visions / principles / canon / canon_items | 规划层 | roadmap 6、visions 1 |
| ideas / idea_comments | 想法与评论 | 6 行 |
| verification_log | detail/session_id/project/task_id | 78 行 / 60 KB |
| threads / thread_items / doc_records / daily_notes | 聚合/文档元数据/日记：是否共享需在 R5 逐表确认 | threads 17、thread_items 92 |

## 3. 设备本地 / 运行态（local；不同步，基线裁剪为空）

| 表/文件 | 说明 | 统计 |
|---|---|---|
| session_summaries | AI 复盘派生 + 原始版本；`review_json` 1.17 MB；R5 项目记忆批次需单独授权 | 167 行 / 1.37 MB |
| inject_log | 上下文注入调试记录；`segments_json` 7.0 MB | 2,332 行 / 7.3 MB |
| graph_edges | 派生知识关联（含 evidence_json） | 17,757 行 / 3.3 MB |
| events / agent_status / audit_log / agent_profiles | 事件队列/在线状态/审计/Agent 配置 | events 942、agent_status 200、audit 20 |
| ~/.aipmc/projects.json、device_id | 本机项目路径映射与设备标识 | — |

## 4. 派生索引（derived；不进基线，绑定/升级后按需重建）

- `fts5_index` 虚表及其影子表（`fts5_index_*`）：真实库 50.7k 行 / 23.8 MB；索引了 plans/commits/bugs/decisions/ideas/threads/principles/visions/roadmap/agents/discussions（未同步实体文本），基线裁剪必须清空。
- 队列：`commit_search_pending`、`task_search_pending`、`_aipmc_fts_queue`。
- `vectors`：位于独立 `pmai_vectors.db`（`db.OpenVectors`），不在主库快照内。
- `discussion_log.embedding_json` 等嵌入列：derived，不得作为共享事实传播。

## 5. 同步协议内部（internal；不进共享基线、按协议重建）

- 客户端：`_aipmc_sync_state`、`_aipmc_sync_revisions`、`_aipmc_sync_outbox`、`_aipmc_sync_shadow`、`_aipmc_sync_conflicts`、`_aipmc_snapshot_meta`。
- 服务端：`projects/<pid>/sync/state.db`（`_aipmc_server_meta/changes/revisions/current/registry`）、`baseline.db` + `baseline.json`、`rebaseline.pending.json`；`data-dir/server.db`（R1 管理库）。

## 6. 凭据与敏感配置（secret；永不同步、永不进明文备份）

| 位置 | 内容 | 保护 |
|---|---|---|
| `.pmai/sync.json` | 同步绑定信息；**token 字段禁止明文**（旧明文被忽略，解锁凭据库时自动迁移） | 0600 |
| `.pmai/config.json` | 项目配置；历史 `ai_api_key` 字段可读但环境 `AI_API_KEY` 不再回写 | 0600 |
| `~/.aipmc/config.json` | GlobalConfig；ExtraEnv 敏感键（*KEY/*TOKEN/*SECRET/*PASSWORD 等）存 `cred://env:<scope>:<KEY>` 引用 | 0600 |
| `~/.aipmc/models.json` | Provider URL / 虚拟模型（不含 key） | 0600 |
| `~/.aipmc/credentials.d/*` | AES-256-GCM profile：供应商 key、同步 token `aipmc-sync`、`env:*` 敏感 ExtraEnv | 主密码 + 0600 |
| `~/.aipmc/proxy.token` | 本机 `/__proxy/*` 管理令牌（跨进程共享） | 0600 |

## 7. 删除与保留（R5 前置）

- 当前 `discussion_log` / `task_notes` `AllowDelete=false`（append-only）；`tasks`/`commits`/`commit_tasks`/`links` 支持删除同步。
- 待定：逻辑删除 vs 物理清除、重基后历史保全（不依赖会被清空的 `changes`）、完整备份保留期、设备离线后重新接入的删除传播。
- 原始记录优先保全：摘要/分类不得覆盖原始讨论；失败/否定记录保留。

## 8. 共享基线裁剪规则（R0-C 已实现）

- **客户端** `sync/snapshot.go` `CreateSnapshot`（只改 VACUUMed 副本，不碰主库）：
  - 六表数据保留并按 registry filter 过滤（仅 40/64 小写 hex commits 及其 commit_tasks）；
  - 其余业务表 `DELETE` 保留 schema（含 `session_summaries` 空表，兼容 `migrate_baseline.go:363`）；
  - `fts5_index` 清空（保留虚表与触发器有效；影子表随虚拟表清空）；
  - 未知用户表/视图删除；内部同步状态清空；`PRAGMA secure_delete=ON` + `VACUUM` 去除空闲页残留。
- **服务端**：`Bootstrap` 防御性再裁剪一次（旧客户端上传未过滤快照也安全）；`EnsureRegistryTablesReport` 在打开项目时裁剪已有旧基线并置 `changed` 触发 sidecar 摘要刷新；raw snapshots 的旧文件待 R1 管理员角色收紧下载（新上传已经客户端过滤）。
