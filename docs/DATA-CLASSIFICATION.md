# AIPM 数据分类清单（R0-C，2026-12-29）

基于当前 schema v13 与 `aipmc sync stats` 对真实 AIPM 项目库的只读结构统计（`docs/DATA-STATS-2026-12-29.json`，仅行数/字节/列宽，不含正文）。

分类：

- **shared**：项目共享数据，当前或未来进入增量同步 / 共享基线。
- **local**：设备本地数据，不同步；共享基线中保留空 schema（不携带行）。
- **derived**：可重建派生数据，不同步、不进基线，目标端按需重建。
- **secret**：凭据/敏感配置，永不进入项目库同步、共享基线或明文备份。
- **internal**：同步协议内部状态，按协议重建。

任何表加入共享同步前必须补齐：冲突/删除语义、历史回填归属、重绑保留清单、两端注册表与迁移测试。

> 2026-12-30 更新。v15 新增第 15 张共享表 `shared_session_summaries`。仅在明确发布时复制
> `session_id`、`source`、`summary`、`created_at`，正文不自动脱敏。原表 `session_summaries` 仍属本地数据。
> 共享副本按会话 ID 三方合并，撤回传播删除标记，重绑保留本地原表。操作见 [同步手册](SYNC.md#共享会话总结)。

> 2026-12-29 R5 更新：schema v14 起共享同步表已从六表扩展到 14 张（新增
> decisions / bugs / plans / roadmap / visions / principles / ideas / verification_log）；
> 下文第 1/2 节为 R0-C 时点记录，具体以 `sync/engine.go` syncedTables 与
> `aipmc-server/syncsvc/registry.go` Registry 为准。

> 2026-12-30 v16/v17 更新：v16 新增 8 张共享表 `idea_comments`、`daily_notes`、`threads`、`thread_items`、
> `canon`、`canon_items`、`doc_records`、`graph_edges`（full capture + field3；`canon`/`canon_items` 主键含整数列）；
> v17 起 23 张共享表全部支持删除传播，`canon` 也支持删除。硬删除表：`discussion_log`、`task_notes`、
> `shared_session_summaries`、`idea_comments`、`daily_notes`（服务端清除 payload/历史/基线）；其余为软删除
> （保留 `_aipmc_server_history`）。细节见 [同步手册](SYNC.md) §14。`graph_edges.id` 改为确定性规范 id
> `gedge-<sha256(json_array(source_type,source_id,edge_type,target_type,target_id))[:16]>`，
> 旧随机 id 在升级/启用时迁移；升级时本地已有行以 base 0 排队上传。§2 中这些表与 §3 的原清单为
> R0-C 时点记录，以 `sync/engine.go syncedTables` 与 `aipmc-server/syncsvc/registry.go Registry` 为准；
> 仍未共享的本地/派生表见 §3/§4。

## 1. 当前增量同步六表（shared，R0-C 时点；v14 扩至 14 表，v15 加共享总结，v16 扩至 23 表，v17 全部支持删除）

| 表 | 捕获/冲突 | 关键字段与备注 | 统计（真实库） |
|---|---|---|---|
| tasks | full / field3 | 全列同步；`last_note` 含摘要文本（展示需内容授权） | 215 行 / 185 KB；max 17.5 KB |
| task_notes | key / append | `content` 共享；更新不捕获；v17 起删除同步且为硬删除（清 payload/历史/基线） | 701 行 / 361 KB |
| commits | full / field3，filter：40/64 位小写 hex | `files_json` / `review_notes` / `evidence_summary` 属内容；短/空 hash 仅本地 | 510 行 / 190 KB |
| commit_tasks | full / field3，filter：引用有效 commit | 多任务关联语义键 | 493 行 / 36 KB |
| links | full / lww，允许删除 | `note` 共享 | 2,163 行 / 390 KB |
| discussion_log | key / append，v17 起支持删除（硬删除） | 推送/拉取 payload 为整行（含 `content` + `metadata`）：content 16.7 MB、metadata **88.2 MB**（工具记录/元数据为主）；单行 max ~915 KB、P95 6.8 KB、P99 15.8 KB；`embedding_json`（若有）属 derived，不应同步；v17 起删除同步并在服务端清除 payload/历史/基线 | 49.8k 行 / 109.8 MB |

## 2. 原待纳入表（R0-C 时点记录；v14 已纳入 decisions/bugs/plans/roadmap/visions/principles/ideas/verification_log，v16 已纳入 idea_comments/daily_notes/threads/thread_items/canon/canon_items/doc_records）

| 表 | 备注 | 统计（R0-C 时点） |
|---|---|---|
| decisions | v14 已共享 | 60 行 / 74 KB |
| bugs | v14 已共享 | 52 行 / 90 KB |
| plans | v14 已共享 | 13 行 / 13 KB |
| roadmap / visions / principles | v14 已共享 | roadmap 6、visions 1 |
| ideas | v14 已共享 | 6 行 |
| verification_log | v14 已共享 | 78 行 / 60 KB |
| idea_comments | **v16 已共享**（full + field3）；**v17 硬删除** | — |
| daily_notes | **v16 已共享**（主键 note_date）；**v17 硬删除** | — |
| threads / thread_items | **v16 已共享**（thread_items 复合主键，支持删除） | threads 17、thread_items 92 |
| canon / canon_items | **v16 已共享**（`canon` 单行整数主键；`canon_items` 含整数 position）；**v17 两者均支持删除** | — |
| doc_records | **v16 已共享**（主键 path，支持删除） | — |
| graph_edges | **v16 已共享**（full + field3，规范化 id，支持删除；来源：link 双写/会话分析/Agent 声明） | — |

## 3. 设备本地 / 运行态（local；不同步，基线裁剪为空）

| 表/文件 | 说明 | 统计 |
|---|---|---|
| session_summaries | 原始复盘版本（`review_json`/`intent`/`entity_refs`/`quality_score`）；共享副本另表 `shared_session_summaries`（v15 显式发布 4 字段） | 167 行 / 1.37 MB |
| inject_log | 上下文注入调试记录；`segments_json` 7.0 MB（原始注入记录不上传） | 2,332 行 / 7.3 MB |
| events / agent_status / audit_log / agent_profiles | 事件队列/在线状态/审计/Agent 配置（设备本地运行态） | events 942、agent_status 200、audit 20 |
| ~/.aipmc/projects.json、device_id | 本机项目路径映射与设备标识 | — |

> v16 起 `idea_comments`、`daily_notes`、`threads`、`thread_items`、`canon`、`canon_items`、
> `doc_records`、`graph_edges` 已纳入共享同步（见 §2 与 `docs/SYNC.md`），不再属于本表。

## 4. 派生索引（derived；不进基线，绑定/升级后按需重建）

- `fts5_index` 虚表及其影子表（`fts5_index_*`）：真实库 50.7k 行 / 23.8 MB；索引了 plans/commits/bugs/decisions/ideas/threads/principles/visions/roadmap/agents/discussions（未同步实体文本），基线裁剪必须清空。
- 队列：`commit_search_pending`、`task_search_pending`、`_aipmc_fts_queue`。
- `vectors`：位于独立 `pmai_vectors.db`（`db.OpenVectors`），不在主库快照内。
- `discussion_log.embedding_json` 等嵌入列：derived，不得作为共享事实传播。

## 5. 同步协议内部（internal；不进共享基线、按协议重建）

- 客户端：`_aipmc_sync_state`、`_aipmc_sync_revisions`、`_aipmc_sync_outbox`、`_aipmc_sync_shadow`、`_aipmc_sync_conflicts`、`_aipmc_snapshot_meta`。
- 服务端：`projects/<pid>/sync/state.db`（`_aipmc_server_meta/changes/revisions/current/registry/history/purges`）、`baseline.db` + `baseline.json`、`rebaseline.pending.json`；`data-dir/server.db`（R1 管理库）。

## 6. 凭据与敏感配置（secret；永不同步、永不进明文备份）

| 位置 | 内容 | 保护 |
|---|---|---|
| `.pmai/sync.json` | 同步绑定信息；**token 字段禁止明文**（旧明文被忽略，解锁凭据库时自动迁移） | 0600 |
| `.pmai/config.json` | 项目配置；历史 `ai_api_key` 字段可读但环境 `AI_API_KEY` 不再回写 | 0600 |
| `~/.aipmc/config.json` | GlobalConfig；ExtraEnv 敏感键（*KEY/*TOKEN/*SECRET/*PASSWORD 等）存 `cred://env:<scope>:<KEY>` 引用 | 0600 |
| `~/.aipmc/models.json` | Provider URL / 虚拟模型（不含 key） | 0600 |
| `~/.aipmc/credentials.d/*` | AES-256-GCM profile：供应商 key、同步 token `aipmc-sync`、`env:*` 敏感 ExtraEnv | 主密码 + 0600 |
| `~/.aipmc/proxy.token` | 本机 `/__proxy/*` 管理令牌（跨进程共享） | 0600 |

## 7. 删除与保留（schema v17 已实现）

- **所有 23 张共享表的 DELETE 都会同步到服务器**：本地触发器写 outbox → 增量 push → 服务端写 seq/tombstone → 其他设备 pull 后删除（离线设备重新接入时同样追平）。
- **软删除**（保留版本历史，审计/恢复用）：`tasks`、`links`、`commits`、`commit_tasks`、`decisions`、`bugs`、`plans`、`roadmap`、`visions`、`principles`、`ideas`、`verification_log`、`threads`、`thread_items`、`canon`、`canon_items`、`doc_records`、`graph_edges`。服务端 current/revisions 变 tombstone，`_aipmc_server_history` 保留历史 payload；rebaseline 后从新基线移除但历史仍在。
- **硬删除（真删除正文）**：`discussion_log`、`task_notes`、`shared_session_summaries`、`idea_comments`、`daily_notes`。服务端同事务内：写 delete tombstone、把该 key 的所有旧 changes 行改写为 payload-less delete（保留 seq 连续性）、删除该 key 的全部 history 行、current payload 置 NULL、写入 `_aipmc_server_purges`；`baseline.db` 的清理改为惰性批量执行：在下次提供基线（下载/bind）或 rebaseline 前，于项目级锁下（不占全局 syncMu）合并清理所有待清理 key 及 `_aipmc_sync_revisions.base_json`，`secure_delete + VACUUM` 并刷新 sidecar；不在基线中的 key 跳过整库拷贝/VACUUM 仅清 marker；崩溃/失败由 durable marker 重试。客户端删除后清理 FTS/搜索队列/向量。
- 本地派生清理（FTS5、task/commit 搜索队列、`pmai_vectors.db` discussion 向量）在拉取/推送接受删除与本地删除入口 best-effort 执行；失败不阻塞删除/同步。
- 客户端本地库为 WAL 模式：本地硬删除不保证空闲页/WAL 旧帧即时物理清零（上传快照与服务端基线另行 `secure_delete + VACUUM`；本地强擦除依赖全盘加密或离线 `VACUUM`/重建）。
- 完整加密备份（设计 §6，已实现）：只存客户端加密后的密文于服务端独立目录 `backups/`，需 `backup.manage` 权限；保留期暂由管理员手动 `aipmc backup list/delete` 管理（见 [BACKUP.md](BACKUP.md)）。备份是时间点副本，硬删除不会追溯改写已创建的备份。
- 原始记录优先保全：摘要/分类不得覆盖原始讨论；失败/否定记录保留；硬删除仅由显式删除触发。

## 8. 共享基线裁剪规则（R0-C 已实现）

- **客户端** `sync/snapshot.go` `CreateSnapshot`（只改 VACUUMed 副本，不碰主库）：
  - 六表数据保留并按 registry filter 过滤（仅 40/64 小写 hex commits 及其 commit_tasks）；
  - 其余业务表 `DELETE` 保留 schema（含 `session_summaries` 空表，兼容 `migrate_baseline.go:363`）；
  - `fts5_index` 清空（保留虚表与触发器有效；影子表随虚拟表清空）；
  - 未知用户表/视图删除；内部同步状态清空；`PRAGMA secure_delete=ON` + `VACUUM` 去除空闲页残留。
- **服务端**：`Bootstrap` 防御性再裁剪一次（旧客户端上传未过滤快照也安全）；`EnsureRegistryTablesReport` 在打开项目时裁剪已有旧基线并置 `changed` 触发 sidecar 摘要刷新；硬删除表的删除写入 durable purge marker，在下次提供基线或 rebaseline 前由 `ApplyPendingBaselinePurges` 批量从基线移除对应行/修订并刷新 sidecar；raw snapshots 的旧文件待 R1 管理员角色收紧下载（新上传已经客户端过滤）。
