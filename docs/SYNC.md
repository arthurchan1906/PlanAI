# AIPM 数据库增量同步（M2a / M2b / M3）使用与运维手册

2026-12-29。设计见 `../aipmc-server/M2-DESIGN.md`（§10.4 M2a / §10.5 M2b）与
`../aipmc-server/M2B-COMMITS-DESIGN.md` §7（M3 commits）；服务端在 `../aipmc-server`
（`aipmc-server` 二进制）。

## 1. 范围

| 同步 | 表 | 语义 |
|---|---|---|
| ✅ | `discussion_log` | 追加；INSERT + metadata/session_id UPDATE；**v17 起 DELETE 传播且为硬删除**（服务端清 payload/历史/基线，仅留 sync tombstone；客户端清 FTS/向量） |
| ✅ | `links` | 语义键（5 元组）归并，canonical id `link-<sha256(json_array(key))[:16]>` |
| ✅ | `tasks` | 字段级三方合并（`updated_at` 取较新 / `created_at` 取较早；合并后校验 title/priority/status） |
| ✅ | `task_notes` | 更新不捕获（append-only）；**v17 起 DELETE 传播且为硬删除** |
| ✅ | `commits` | 一 commit_hash 一行；canonical id `commit-<sha256(json_array(commit_hash))[:16]>`；field3 + review/test 严格者胜；仅完整 40/64 位 SHA 进入同步 |
| ✅ | `commit_tasks` | commit↔task 多对多关系（替代 `commits.task_id` 作为权威关系；`commits.task_id` 仅兼容镜像） |
| ✅ | `decisions` | R5 / schema v14：full capture + field3（`date` 取较早等通用规则），整行含背景/决策/影响/备选/关联任务；支持删除（tombstone） |
| ✅ | `bugs` | R5 / schema v14：full capture + field3，整行含描述/严重度/状态/根因/修复/标签/关联 commit/task；支持删除（tombstone） |
| ✅ | `plans` / `roadmap` / `visions` / `principles` | R5 / schema v14：规划与长期记忆表，full capture + field3，整行同步，支持删除 |
| ✅ | `ideas` / `verification_log` | R5 / schema v14：想法与验证记录，full capture + field3，整行同步，支持删除 |
| ✅ | `shared_session_summaries` | v15 仅同步明确发布的四个字段，按会话 ID 做字段级三方合并，支持撤回；**v17 起撤回为硬删除** |
| ✅ | `idea_comments` | v16：想法评论（full capture + field3，整行同步）；**v17 起硬删除** |
| ✅ | `daily_notes` | v16：项目日报（主键 `note_date`，四段 JSON，full + field3）；**v17 起硬删除** |
| ✅ | `threads` / `thread_items` | v16：主题及其条目（`thread_items` 复合主键 `thread_id/entity_type/entity_id`，支持删除） |
| ✅ | `canon` / `canon_items` | v16：项目规范单行表（整数主键 `id=1`）与条目（复合主键含整数 `position`）；**v17 起两者均支持删除（软删除保留历史）** |
| ✅ | `doc_records` | v16：项目文档登记（主键 `path`，full + field3，支持删除） |
| ✅ | `graph_edges` | v16：实体关系边（规范化 id `gedge-<sha256(json_array(源类型,源id,边类型,目标类型,目标id))[:16]>`，full + field3，支持删除；link 双写/会话分析/Agent 声明均用同一确定性 id） |
| 📜 | `_aipmc_server_history`（服务端） | 软删除表的每次 accepted 变更按 (table,key,version) 记录独立历史行（op_id/actor/时间/完整 payload），rebaseline 清理 changes 日志时**不会删除**历史；硬删除表删除时会删光该 key 的历史行 |

> 当前协议为 **v17**（23 张共享表），服务端和各设备需要一起升级。v14/v15/v16 新增表的
> 迁移规则保留。升级到 v16 时 8 张记忆/关系表会把本地已有行以 base 0 排队上传
> （`graph_edges` 先把旧的随机 id 规范化为确定性 id）（启用中的绑定；暂停中的库在恢复同步时补入）。
> 升级到 v17 时新增 `discussion_log`/`task_notes`/`canon` 的 DELETE 触发器与删除策略
> （见 §14）；升级前已发生的删除不会追溯补发，升级后的删除会正常同步。
> 原始复盘（`session_summaries` 的 review_json 等）继续保留在本机，共享总结仍走显式发布。

不同步：`_aipmc_*` 系统表、FTS 派生索引、`vectors`、`inject_log`、`events`、
`agent_profiles`、`agent_status`、`audit_log` 与 `session_summaries` 原表等设备本地/派生数据。

## 2. 服务端

```sh
cd ../aipmc-server
CGO_ENABLED=0 go build -o aipmc-server .
./aipmc-server serve --data-dir ./data --token '<强随机 token>' --addr 127.0.0.1:8787
```

- 非 loopback 地址必须配 `--tls-cert/--tls-key`（或显式 `--insecure-http`）。
- 服务端支持**多 token 并存与热轮换**：`--token` 可重复（或逗号分隔），`--tokens-file FILE` 为每行一个 token
  （`#` 注释），**每次鉴权都重读该文件**——增删 token 无需重启服务端。
- 数据布局：`<data-dir>/projects/<project_id>/sync/{state.db,baseline.db,baseline.json}`。
- 健康检查：`GET /healthz`。

## 3. Token

**客户端 token 来源**：只使用 aipmc 凭据库 `aipmc-sync`（AES-256-GCM 加密，主密码保护）；不再支持任何环境变量 token（`AIPMC_SYNC_TOKEN` 等已移除）。**`.pmai/sync.json` 永远不保存明文 token**
（`SaveConfig` 强制清空 token 字段；旧版本留下的明文 token 会被忽略，可在解锁凭据库后
自动迁移并清除，或运行 `aipmc sync token set` 手动迁移）。

> 完整环境变量清单与冗余说明见 [`docs/ENV.md`](ENV.md)；token 不再支持任何环境变量。

### 3.1 加密保存（唯一持久化方式）

```sh
aipmc sync token set            # 交互输入 token 与主密码（首次会创建 profile）
aipmc sync token set <token>    # 或直接传参（注意 shell history）
aipmc sync token status         # 查看来源（不会打印 token 值）
aipmc sync token clear          # 清除凭据库 + sync.json 里的 token
```

- `set` 会把 token 写入凭据库 `aipmc-sync`（主密码 → PBKDF2 → AES-256-GCM），并清除
  `.pmai/sync.json` 中的旧明文 `token`。
- `aipmc serve` 启动时，如果同步已启用且凭据库 profile 存在，
  会**提示输入一次主密码**来解锁（脚本/systemd 可用 `AIPMC_MASTER_PASSWORD` 环境变量）；
  Web UI 的 Settings 解锁凭据库同样生效（worker 每轮请求动态取 token）。
- Web UI 的启用/绑定表单与「更新同步 Token」**不会**把 token 写入 sync.json：凭据库已解锁时
  直接加密保存，否则表单里的「凭据库主密码」必填（首次会自动创建 profile）。未提供主密码且
  凭据库未解锁时，后端会拒绝；token 只能加密保存到凭据库。
- CLI `aipmc sync enable/bind --token ...` 也不会落盘明文：凭据库已解锁（如带
  `AIPMC_MASTER_PASSWORD`）时自动加密保存，否则提示运行 `aipmc sync token set`。

### 3.2 Token 轮换（服务端 + 客户端）

服务端零停机轮换（推荐用 `--tokens-file`）：

1. 在 `tokens.txt` 里**追加**新 token（旧 token 保留）——服务端每请求重读，立即生效。
   `tokens.txt` 支持明文 token，也支持 `sha256:<hex>` 哈希条目（推荐，
   `aipmc-server hash-token <token>` 生成），这样服务端磁盘上无需保存明文；
2. 每台设备轮换本机 token：
   ```sh
   aipmc sync token set <新 token>     # 或 Web UI → Remote Sync → 更新同步 Token
   ```
   worker 使用动态 token（每请求重新解析），**无需重启 `aipmc serve`**；也可 `aipmc sync status`
   确认 `token_set: true`；
3. 全量切换后，从 `tokens.txt` 删除旧 token（立即失效），或重启服务端仅带新 token。

直接 `--token` 运行的服务端则重启时同时给 `--token OLD --token NEW`（或逗号分隔），
客户端切完后再去掉旧值重启。

### 3.3 Web 端控制面板（Config → Remote Sync）

`aipmc serve` 的本地 Web UI 左侧 **Config → Remote Sync** 提供可视化控制面板（等价于上述 CLI）：

- **状态卡片**：同步开关、outbox/冲突/cursor、远端 head/changes（超阈值提示）、server_url、
  project_id、device_id、token 是否配置、基线 seq/epoch、DB 路径；`rebind_required` 与远端不可达提示条。
- **① 主设备：启用远程同步**（先预览各表行数 → 确认上传基线）。
- **② 其他设备：绑定**（本机有数据时弹窗确认：归档 `pmai.db.discarded-<ts>` 或 `--discard-local` 硬删）。
- **冲突表格**：保留本地 / 接受远端 / 逐字段选择（local|remote）/ 丢弃毒丸（`err-*`）。
- **立即同步一次 / 停用 / 重基（服务端 rebaseline）/ 更新同步 Token**。
- **使用流程 Steps + 服务端部署命令 + 等价 CLI 速查 + 注意事项**（页面内可直接复制）。

后端 API（`/pmai/sync/*`）：`GET status|conflicts`；`POST enable|bind|disable|resolve|now|token|rebaseline`。

安全约束：

- `/pmai/*` 的全部非 GET 请求校验同源：`Sec-Fetch-Site` 必须为 `same-origin`/`none`；
  带 `Origin` 时必须与请求 `Host` 同源，否则需 `X-AIPM-CSRF: 1`（跨源页面无法在不被 CORS 预检
  拦截的情况下加该自定义头）——阻止任意网页/其他源调用 `enable`（整库上传到指定 URL）、
  `bind`、`rebaseline` 等副作用接口。
- `/pmai/sync/*` 不向跨源发放 CORS 读取权限（状态含本机路径/配置）。
- 同步控制 API 之间由服务器内互斥锁串行；绑定/重绑前会自动停掉本进程 sync worker 并清理目标项目的缓存连接，
  完成后重启 worker（仍应先停掉**其他终端**里的 `aipmc agent`/MCP 进程）。

## 4. 选主（第一台设备）

```sh
aipmc sync enable --server http://127.0.0.1:8787 --yes
```

- `--server` 默认取 `AIPMC_SYNC_SERVER`，`--token` 默认取已解锁凭据库里的 `aipmc-sync`（也可显式 `--token` 传参；不再读取环境变量 token）。
- 未指定 `--yes` 时只预览。CLI 和 Web 按当前共享规则统计 23 张表，排除不符合条件的提交和关联。本机业务总行数还包含设备本地数据。确认前请检查讨论与工具元数据中的敏感内容。
- 客户端先查询项目状态。已注册项目可以使用获得该项目 `sync.exchange` 和 `sync.bootstrap` 权限的设备凭据初始化。项目不存在时会尝试注册，需要管理员令牌。
- 新建基线前读取 `GET /device/v1/manifest`，核对 schema v17、共享表清单及摘要。客户端裁剪快照后上传至 `/device/v1/projects/{id}/seeds`，核对响应中的项目、快照、操作标识、文件长度和 SHA-256，然后以 `seed_id` 创建基线。
- 仅清单接口返回 404 时兼容旧版 `snapshots` 和 `snapshot_id`。权限不足、清单不兼容、上传失败或回执不符会停止初始化。修复后可重新运行启用命令。
- 幂等：若服务器已有 baseline，仅当本设备创建过该 baseline（cfg 匹配或 pending 快照 id
  匹配服务端 `baseline_snapshot_id`）才续跑；其他设备会报错并提示用 `sync bind`。
- schema preflight：`sync enable` / `sync bind` 通过 `GET /sync/status` 校验
  `server_schema == client v17`；不匹配直接报错，不上传快照、不下载/替换本地库。

### 首次上传期间的编辑与中断恢复

客户端在上传前将已裁剪的共享快照另存到项目的 `.pmai/sync/snap_<id>.db`，权限为 0600。
`.pmai/sync.json` 保存快照 ID 和 SHA-256。首次启用时请为临时快照和恢复副本预留空间。
恢复副本含讨论内容和工具元数据，按项目数据保护，请勿提交到 Git。

- 上传期间仍可编辑。服务器确认基线后，客户端核验恢复副本，以该副本建立本地版本记录，在同一事务内比较当前共享行、登记差异并开启后续捕获。网络请求期间不持有 SQLite 写锁。
- 对账按最终行状态生成待推送记录。支持删除的表会补发删除。讨论补发新增、会话归属、元数据更新和删除，任务备注补发新增和删除。多次编辑同一条记录不会重建中间版本。
- 若成功响应丢失，请在原项目对原服务器重新执行 `sync enable --yes`。客户端先核对服务器基线快照 ID。若本地事务已完成但配置写入失败，则沿用已有队列。完成后清理恢复副本。恢复期间避免切换项目或执行绑定替换。
- 若副本丢失或摘要不符，保留本地库、同步配置和现有副本，先从备份恢复匹配的副本。不要直接删除同步配置或丢弃本地数据。旧版未保存副本和摘要的未完成启用无法据此还原差异。
- 若无法恢复（例如本地库属于旧绑定、服务器又是新的空基线），可在确认本地数据已备份后执行 `aipmc sync disable --abort-pending`：只清除 pending 标记与快照副本、停止捕获，不动本地数据；之后再决定重新 `sync enable` 还是 `sync bind`。旧版仅保存 `pending_snapshot_id`、没有 SHA 的 pending 标记同样可直接 abort（普通 `sync disable` 会拒绝并提示改用 `--abort-pending`）。
- 本地库已有同步历史（cursor>0 或存在冲突）而服务器没有基线时，`sync enable` 会在上传前直接拒绝并提示改用 `sync bind`，不再先上传快照后卡在 pending。

### 服务器实例绑定（server_id / instance_generation）

- 首次 `sync enable` / `sync bind` 会把服务器报告的 `server_id` 和 `instance_generation` 写入 `.pmai/sync.json`；之后每个请求携带 `X-Aipmc-Expected-Server-Id` / `X-Aipmc-Expected-Instance-Generation`。
- 服务器（`aipmc-server`）对设备凭据请求比对当前实例身份，不符返回 **409 `instance_mismatch`**；客户端也会在 `status` / `enable` / `bind` / `audit` 核对响应里的身份。
- 同址换服、从旧备份恢复、`admin rotate-instance` 等导致身份变化时，`sync status` 会把 `rebind_required` 置真并给出原因；`push`/`pull` 收到 409 `instance_mismatch` 时 worker 视同 `ErrRebindRequired` 停止重试（不再退避空转），核对服务器后执行 `aipmc sync bind --project-id <id> --yes` 重新固定。
- 设备凭据默认只授予 `sync.exchange`；新设备加入/重绑需要管理员显式签发 `sync.baseline`（用完可 `device revoke` 或换发凭据）。

## 4.1 完整加密备份通道

共享同步只覆盖 23 张共享表；本机私有表（原始会话总结 `session_summaries`、`inject_log`、`events` 等）不会上传。设备损坏/换机需要整库恢复时使用独立的加密备份通道（`aipmc backup create|list|restore|delete`，需要 `backup.manage` 动作，客户端上传前加密，服务端只存密文，永不作为 bind/bootstrap 输入）：详见 [`docs/BACKUP.md`](BACKUP.md)。

## 5. 其他设备接入

```sh
aipmc sync bind --server http://127.0.0.1:8787 --project-id <主设备 project_id>
```

- `<主设备 project_id>` 从主设备 `aipmc sync status` 的 `config.project_id` 获取，或查
  `~/.aipmc/projects.json` 中对应路径的 `project_id`。
- 本机无数据：直接下载并校验 baseline（sha256 + integrity_check + schema v10–v17 + cursor）后安装。
- 安装后自动 `EnsureSchema` 升级到 v17、归并迁移 commits/links，并 `InitLocal` 重建
  revisions（不依赖下载基线的本地 revisions 是否涵盖新注册表）。
- 重绑保留：旧库共享表中在捕获关闭（`sync disable`）期间产生的本地编辑没有 outbox 记录；
  rebind 会用旧 `revisions.base_json` 对比旧行识别这些编辑并走同样的合并/冲突重放，不会
  被新基线静默覆盖；本地未改而远端已推进（或远端已删除）的行保持远端结果。
- 本机有数据：先报 `ConfirmError`（本地 vs 基线计数）且不改任何文件；加 `--yes` 才继续：
  - 默认**软丢弃**：`pmai.db`（含 `-wal/-shm`）改名归档为 `pmai.db.discarded-<ts>`；
  - `--yes --discard-local` 才硬删。
- 安装前先写同目录 `*.bind-staging-*` 校验，再换入；失败不会丢本地库。
- 绑定 `~/.aipmc/projects.json` 的 project_id 为主设备 id；保留 `.pmai/config.json`。

## 6. 后台同步与命令

`aipmc serve` 在 `.pmai/sync.json` enabled 且有 token 时自动启停 worker：
- push 排空：200 ops/批；pull 追平：50 行/批 + 10ms pause（见 SPIKE-ATTRIBUTION）；
- 失败指数退避（≤5×poll interval，±20% jitter）。
- `aipmc daemon` 启动时解锁凭据库（`--profile` / `AIPMC_CREDENTIALS_PROFILE`；密码来自
  `AIPMC_MASTER_PASSWORD_FD` / `AIPMC_MASTER_PASSWORD` / 终端输入）。无交互且无密码来源时
  会直接报错，避免全部同步/心跳请求 401。

```sh
aipmc sync status                 # 本地 + 远端状态（不显示 token）
aipmc sync audit                  # 逐行核对共享内容，输出 JSON
aipmc sync disable                # 停止捕获（保留数据与 outbox）
aipmc sync disable --abort-pending  # 取消无法完成的 pending enable（保留本地数据，清 pending 标记/副本）
aipmc sync conflicts              # 列出未解决冲突（fields_json 为冲突字段）
aipmc sync resolve <id> --keep-local
aipmc sync resolve <id> --accept-remote
aipmc sync resolve <id> --select title=remote,status=local
aipmc sync resolve <id> --discard-local   # 仅 err-* 毒丸
```

### 只读对账

对已绑定的 v17 项目执行 `aipmc sync audit`。设备需要该项目的 `sync.exchange` 和 `sync.baseline` 权限。
命令只发送 GET 请求，将基线下载到私有临时目录，校验摘要、项目和基线代次，再按序读取全部后续变更。
本机数据库以只读模式打开（`file:` URI + `mode=ro`，并设置 `PRAGMA query_only`；缺失库不会创建，只读目录不写维护锁文件）。对账不会推送编辑、写入业务数据、迁移数据库或调整游标。

| 退出码 | 含义 | 建议操作 |
|---|---|---|
| 0 | 23 张共享表内容一致，游标追平，本机捕获启用，待推送、冲突和暂存远端变更均为空 | 保留报告作为本次验收记录 |
| 2 | 对账完成，存在内容差异、进度差异、捕获已停用或未处理记录 | 先查 `sync status` 和 `sync conflicts`，待正常同步结束后复查 |
| 1 | 无法得出可靠结论，例如未绑定、权限不足、服务器实例身份不符、增量缺失或对账期间远端有写入 | 核对错误提示，选择写入较少的时段重试 |

`tables` 逐表给出两端行数。`local_only` 和 `remote_only` 按共享键统计单端独有的行，`different` 统计同键内容不同的行。
`local_enabled` 表示本机捕获是否处于启用状态；捕获停用（`sync disable`）时即使内容一致也返回不匹配。
同一张表即使两端行数相同，也可能存在以上三类差异。对账不会自动修复，不要仅凭退出码 2 执行覆盖式绑定。

`local_session_coverage` 单独列出本机有效讨论会话数、有非空总结的会话数、总结总行数、带原始复盘的行数和找不到对应讨论的总结行数。
统计时排除空会话 ID 和 `unknown`。本机原始复盘独立统计，这组指标不参与 `match` 判定。
JSON 报告不包含正文、会话 ID、原始复盘、凭据或逐行摘要。对账会消耗一次基线和后续变更的下载流量，内存占用随共享键数量增长。
普通退出时会清理临时基线。

### 共享会话总结

绑定并启用同步后，在本地终端检查预览。预览和列表逐行输出 JSON，包含会话 ID、来源、总结原文和创建时间。正文可能含有敏感信息，发布前请检查。服务端和其他有权限的设备能读取已发布内容。

```bash
aipmc sync summaries publish --session-id ID
aipmc sync summaries publish --session-id ID --yes
aipmc sync summaries list
aipmc sync summaries list --session-id ID
aipmc sync summaries withdraw --session-id ID --yes
```

- 批量回填先用 `aipmc sync summaries publish --all` 预览。加 `--yes` 将执行时符合条件的记录加入同步队列。批量操作跳过已有共享副本、已有版本或待发操作的会话，包含本机仍保有撤回记录的会话。
- 本机后续修订需再次按 ID 发布。冲突期间跳过该会话，用 `sync conflicts` 和 `sync resolve` 处理。原始复盘 JSON、意图、实体引用和评分不复制。
- 撤回删除共享副本，服务端当前状态、历史与基线中的共享副本会被清除（v17 起为硬删除）；已创建的完整加密备份不会追溯修改，本机原始复盘仍保留。列表读取本机共享副本，跨设备生效需等待同步完成。用 `sync audit` 核对结果。

### 暂停同步后升级到 v14

暂停期间升级不会上传数据。对原服务器、原项目重新运行 `sync enable --yes` 时，
客户端会检查基线序号、代次和服务端进度。检查通过后保留原游标、待发操作和冲突，
并为 v14 新增的八张共享表中没有版本记录且尚未排队的本地行生成待发操作。
下次同步时，同键内容有差异的记录按正常冲突流程处理。

若服务端基线已改变或进度落后，恢复会停止。请先核对服务器和本地备份。
已被早期 v14 客户端写入版本记录的行不会自动重发，需另行核对。

## 7. 冲突语义

- `discussion_log` / `links`：LWW + 冲突留档（`keep_local` 重定基重推；`accept_remote` 应用远端）。
- `tasks`：字段级三方合并（共同祖先 = `_aipmc_sync_revisions.base_json`）：
  - 仅一侧改动 → 取改动侧；两侧同值 → 合并；两侧不同值 → 字段冲突；
  - `updated_at` 取较新、`created_at` 取较早非空；
  - 自动合并后校验 `title` 非空 / `priority∈{P0,P1,P2}` / `status` 非空，不合规转字段冲突；
  - `field_select` 必须对**每个冲突字段**显式选 `local` 或 `remote`。
- `task_notes`：更新不捕获（append-only），DELETE 按 LWW 传播（硬删除）；插入无字段冲突。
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

- schema 版本两端必须一致（当前 **v17**）；不一致时 push 返回 `schema_mismatch`。
  升级时请将服务端与所有设备一起升级到同一 schema 版本（v17 起共享表删除全部同步，
  其中硬删除表会在服务端清除正文；见 §14）。
  旧设备完成升级后首次 `sync enable/status` 会触发本地迁移与服务端 registry/基线迁移。
- 本机 `aipmc` 二进制升级（重建 `dist/aipmc` + 重启 serve/MCP + 首次 schema 迁移 +
  回滚）的固定步骤见 **§10**；迁移前会自动备份旧库。
- 升级自旧 baseline（M2a/M2b 的 v10–v12）：服务端 `EnsureRegistryTables` 自动从
  `baseline.db` 回填新表 revisions/current；M3 还会原地迁移旧 baseline 的 commits
  canonical id / `commit_tasks` / 引用与 link id，并重写服务端 links 状态键、刷新
  `baseline.json` 的 sha256/size。客户端 `EnsureSchema` 补齐 sync 触发器并补种
  tasks/task_notes/commits/commit_tasks revisions（版本取本地 `.pmai/sync.json` 的
  `baseline_seq`，缺省 1）。
  `AIPMC_REAL_E2E=1` 的 `TestRealServerUpgradeBackfillE2E` / `TestRealServerV12BaselineMigrationE2E` /
  `TestRealServerCommitsSyncE2E` / `TestRealServerRebaselineE2E` 覆盖新旧路径（v12 baseline 上触发
  commit canonical 化、commit_tasks/links 迁移、sidecar digest 刷新，并验证新设备 Bind 成功）。
- 首次 `sync enable` 前 outbox 必须为空。已启用项目重复执行时会核对原项目与基线，保留待推送记录。首次绑定和重新绑定会先获取项目同步锁与数据库独占维护锁，
  持有至本地配置保存完毕。新版客户端的每条 SQLite 物理连接从打开前到关闭后持有共享锁。
  连接池关闭后，已借出的连接仍会阻止替换。Web 绑定遇到占用时返回 HTTP 409。
- 绑定前请停止该项目的 daemon、serve、agent 和 MCP 进程，关闭 SQLite 编辑器。
  旧版客户端和直接访问 SQLite 的外部程序不遵守维护锁，可能在空闲检查通过后写入已归档的库。
  请使用真实数据库路径，避免文件别名。不要删除正在使用的锁文件。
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

## 11. rebaseline / epoch / rebind 与 changes 保留期

### 11.1 何时用、做什么

`_aipmc_server_changes` 只增不减；安全的清理方式是把当前状态压成新一代 clean
baseline（**rebaseline**）：`baseline_seq = 旧 head_seq`、`baseline_epoch + 1`、
清空旧 `changes`、全部存活行 revisions/current 重置到新 `baseline_seq`、新 `baseline.db`
重写（含 `_aipmc_sync_revisions`/cursor/`_aipmc_snapshot_meta`）并刷新 sidecar digest。
**rebaseline 会强制所有旧 epoch 设备（含已追平设备）rebind**。

```sh
# 主设备/管理员执行（无 --yes 只打印预览）
aipmc-server sync rebaseline --server http://127.0.0.1:8787 --token '<管理员 token>' --project-id prj_... --yes
```

推荐流程：
1. 各设备先 `aipmc sync status` 确认本地 `outbox` 为 0（未推变更会在 rebind 时重放，
   但先同步更省事）。
2. 服务端执行 rebaseline（先预览：`baseline_seq/head_seq/baseline_epoch/changes_count`）。
3. **先停掉该设备上的 `aipmc serve` 与各 `aipmc agent ...`/MCP 进程**（见 §8 说明），
   再执行 `aipmc sync bind --yes`（`--project-id/--server/--token` 缺省取本机
   `.pmai/sync.json` 与 `ResolveToken`，无需重复传参）：旧库归档为
   `pmai.db.discarded-<ts>`，新基线装入，同时保留/重放本地数据（见 11.3）。
4. 重启 `aipmc serve` 后 `aipmc sync status` 应无 `rebind_required`，`sync` 恢复。

rebaseline 崩溃恢复：staging + `rebaseline.pending.json` 标记 + `Store.Open → RecoverRebaseline`
自动收敛（提交前崩=清理回滚；提交后崩=完成换文件/写 sidecar）；`GET /sync/baseline`
也会先触发恢复。仅支持单进程 `aipmc-server serve`（多进程共享 data-dir 不在支持面）。

### 11.2 基线代次协议

- `POST /sync/push` body 增 `baseline_epoch`；`GET /sync/pull` query 增 `epoch`。
- 服务端校验：`effective = 传入值（0 视为 1）`；`effective != server.baseline_epoch` →
  **409** `{"error":"baseline_epoch_mismatch","baseline_seq":N,"baseline_epoch":E,"client_epoch":C}`
  （在任何 op/change 生效前拒绝）。响应 `PushResult`/`PullResult` 回传 `baseline_epoch`。
- 0→1 归一化两端对称：缺少 `baseline_epoch` 时按 1 处理。schema 版本仍需一致。
- `POST /api/v1/projects/{pid}/sync/rebaseline` body `{"confirm":true}` → 200
  `{baseline_seq, head_seq, baseline_epoch, changes_cleared, counts, sha256, size_bytes}`；
  缺 `confirm` → 400 `confirm_required`；无 baseline → 409 `baseline_required`。
- `GET /sync/baseline` 增响应头 `X-Baseline-Epoch`；客户端 `Bind` 校验下载 epoch 与
  status 一致（不一致返回可重试错误，不会装错代基线）。

### 11.3 客户端行为

- worker 收到 epoch 失配或 409 `instance_mismatch` → 返回 `ErrRebindRequired`（文案含
  `stop AIPMC and run: aipmc sync bind --project-id <pid> --yes`），**停止重试**（阻塞至
  进程退出）；本地捕获不关，编辑继续进 outbox。
- `aipmc sync status` 增顶层字段：`remote_check`（四态：`not_checked` / `error` /
  `rebind_required` / `ok`；`not_checked` 时附 `remote_check_reason`：`token_missing` /
  `credential_locked` / `legacy_plaintext_ignored` / `not_configured`）与 `rebind_required`；
  **`rebind_required=false` 只有在 `remote_check=ok` 时才表示已确认不需重绑**；为 true 时附
  `rebind_reason`（`server baseline_epoch X != local Y`、`server instance changed ...` 或
  `local cursor N behind server baseline_seq M`）
  与 `rebind_hint`；`remote` 块含 `changes_count/changes_bytes/changes_warn/changes_warn_rows`。
- `.pmai/sync.json` 中的旧明文 token 不再用于认证：`sync bind` 在仅剩 legacy 明文 token 时会
  直接报错并提示 `aipmc sync token set`，不会静默以空 token 继续。
- `aipmc sync enable` 的 ownBaseline/AlreadyReady 判定也要求 epoch 一致（失配报错指向 bind）。
- **rebind 本地数据保留**（仅 `cfg` 匹配同 server/project、且 epoch 失配/服务器身份变化
  时启用；首次 bind 仍按 §5 确认丢弃；`--discard-local` 显式硬删、不保留）：
  - 整表保留本机的 `events, inject_log, agent_profiles, agent_status, audit_log, session_summaries`。
    v14 的 8 张共享表、v15 共享总结表、v16 的 8 张记忆/关系表与 v17 的删除语义按新基线和本机待推变更合并。
  - 捕获关闭期间的共享表本地编辑（无 outbox）按旧 `revisions.base_json` 识别并重放（计入
    `rebind.local_edits_preserved`），不会被新基线静默覆盖；本地未改的远端变化/远端删除
    保持远端结果。
  - 同步表 local-only 行保留：短/空/非法 hash 的 `commits` 及引用它们的 `commit_tasks`。
  - 未推 outbox 重放（按新基线 `N = baseline_seq`）：
    - `discussion_log`/`task_notes`（更新/新增按行；DELETE 同样按删除重放）：按远端是否存在——远端无行 → 拷本地行 +
      outbox `insert base=0`（离线新行后改 metadata 合并成 update 也走这）；远端有行：
      `task_notes` 丢弃；`discussion_log` 本地≠远端 → 拷本地行 + `update base=N`。
    - `tasks`/`commits`/`commit_tasks`（field3）：远端无行 → 拷行 + `insert base=0`；
      远端有行：本地 delete 且远端未变 → 应用删除 + `delete base=N`；本地=远端 → 丢弃；
      远端=祖先（远端未变）→ 本地胜 `update base=N`；否则三方合并（`field3MergeTable` +
      `validateMergedRow`）→ 干净则应用 merged + `update base=N`，有冲突 → 冲突记录。
    - `links`（lww）：两端都改不同 → 冲突记录。
  - 冲突记录复用现有形状：`id=conf-<op_id>`、outbox `base_version=N`、revision base_json=旧祖先
    （`field3` 供 `resolve --select` 重算）；`aipmc sync conflicts` / `sync resolve
    --keep-local|--accept-remote|--select ...` 原样可用。
  - `txn_id`：整组无冲突则保留原 `txn_id` 与组内顺序；组内任一 key 冲突 → 该组其余 op
    拆平 `txn_id=''`。
  - 结束后重建 FTS 索引；`aipmc sync bind` 输出的 `rebind` 块给出
    `non_synced_tables/local_only_rows/replayed_ops/inserted/updated/deleted/merged/local_wins/conflicts/dropped`。
- **rebind 保留/重放失败时的恢复**：`applyRebindPreservation` 失败会让 Bind 报错退出（旧库已
  归档为 `pmai.db.discarded-<ts>`，错误信息含路径；新基线已装入但 `sync.json` 尚未写新
  epoch）。此时不要直接重复 `sync bind`（会以新库为 old 再归档一次，不能自动找回首次归档里
  的本地数据）：先停进程，从 `.discarded-<ts>` 取回本地数据，或把它放回
  `.pmai/data/pmai.db`（连同旧的 `sync.json`）后再重试。
- 大 txn 组：客户端 `PushOnce` 会把超过服务端上限（>1000 ops / >8MiB body）的
  `txn_id` 组按 rowid 顺序拆成 `<txn>~1`、`<txn>~2` … 子组分别推送（每组仍原子），
  单次请求再按整组前缀裁剪到上限内；否则整组会永久 413 把 outbox 卡死。
- 服务端 push 校验（2026-12-29 审核补强）：`capture=full` payload 的列集合必须与注册表
  完全一致（缺列/多列 → 该 op `error`，M2-DESIGN §8）；`record_key` 分量必须全是字符串且与
  payload PK 字符串一致（`capture=key` 同样校验 PK）；`delete` 要求该 key 在服务端有
  revision（不存在 → `error: delete of unknown key`；客户端在发送前会丢弃 `base_version=0`
  的 delete——本地新建后未推送即删除，服务端无行可删——并在收到该 error 时静默收敛，
  不会落 `err-` 毒丸）；`commits` 的 record_key 必须是
  canonical id。冲突响应 `current_version=0`（服务端没有该 key，例如旧库补种 revision 的
  行）时，客户端不再落不可解的 version-0 冲突，而是把 outbox 重定到 base 0 自动重推
  （delete 则直接完成）；`commit_tasks` 因父 commit 不存在被拒时，客户端会自动把本地
  commit 插入（base 0）排在关系之前重试。
- 服务端 changes 保留期：**不自动删除**；`aipmc-server serve --changes-warn-rows N`（默认
  50000，0 关）超阈值记日志（限频）并在 status 报 `changes_warn=true`；
  `changes_count = head_seq - baseline_seq`；`changes_bytes` 仅 status 现算。
  真正 GC 只走显式 rebaseline。

### 11.4 测试

- `syncsvc`：`TestPushPullEpochGuard` / `TestPullWithEpochLocks` /
  `TestChangesStatsAndWarn` / `TestRebaselineBuildsCleanBaseline` /
  `TestRebaselineKeepsLocalOnlyRows` / `TestRebaselineRecoverCrashes` /
  `TestOpenRecoversPendingRebaseline`。
- `server`：`TestSyncRebaselineEndpoint` / `TestSyncEpochGuardHTTP` /
  `TestSyncBaselineRecoversPendingMarker`。
- `sync`：`TestPushPullSendEpoch` / `TestWorkerStopsOnRebindRequired` /
  `TestOldServerOmittedEpochNoFalseRebind` / `TestSyncStatusRebindRequired` /
  `TestEnableRejectsEpochMismatch` / `TestBindRebindPreservesNonSyncedAndLocalOnly` /
  `TestRebindReplayAppendOnly` / `TestRebindReplayField3` / `TestRebindReplayLinksLWW` /
  `TestRebindReplayTxnID` / `TestRealServerRebaselineE2E`（`AIPMC_REAL_E2E=1`）。
- `db`：`TestMigrateSyncSeedsFromSyncJSONBaseline`。

## 12. 跨端业务约束：done-gate 重跑与 commit 关联镜像

### 12.1 done-gate 跨端语义（2026-12-29 补强，task-20261229-111925-aca634）

- **本地写入口径收紧**：`store.verifiedCountSQL` 使用 `db.VerifiedCommitWhere` 谓词（与同步
  过滤条件相同，但哈希过滤文本目前在 `db/commit_gate.go`、`sync/engine.go`、`syncsvc/registry.go`
  三处各自维护，修改时需三处同步）：
  只有 `committed/merged` + `approved/auto` + `passed/auto` 且 `commit_hash` 为**完整 40/64
  位小写 hex** 的 commit 才算 verified。空 hash 无法溯源；短/非 hex hash 永不同步——它们
  以前能让本地任务变 done 并把 `status=done` 同步到对端（对端没有任何 commit 证据）。
- **拉取追平后重跑**：`SyncOnce` 在 pull loop 结束后，对本轮被远端改动触及的任务（`tasks`
  行、`commit_tasks` 行、`commits` 行关联的 task_id）重跑 done-gate；仍是 `status=done`
  但无 verified 同步 commit 的任务计入 `WorkerStats.DoneGateViolations` 并写
  `[DONE-GATE] cross-device violation` 日志（只标记，不阻断同步、不改写任务行）。
- **字段合并回落冲突**：push 自动三方合并、`resolve --select`（field_select）与 rebind 的
  field3 重放合并都会检查：若合并结果把非 done 的本地任务变成 `done` 且本地没有 verified
  同步 commit，则把 `status` 当作（合成）字段冲突——`--select` 必须对 `status` 显式选
  `local`（保持 todo）或 `remote`（明确人工接受 done），不再静默接受。
- **可观测口径**：`store.getTask` 的 `closure.can_mark_done` 与 `verified_approved_commit_count`
  已改用同一 `verifiedCountSQL` 谓词（approved/auto、passed/auto、完整 40/64 小写 hex）。
- 说明：合法的多设备流程下（A 用 full-hash commit 过 gate → 推 commit/commit_tasks →
  标 done），对端追平后一定满足 gate；重跑捕获的是遗留/异常数据（历史 done 无证据、旧版
  短 hash 产生的 done、异常客户端）。

### 12.2 commit_tasks 变更后重算 commits.task_id 镜像

- `commit_tasks` 是权威关系；`commits.task_id` 是兼容镜像/展示列。同步应用任何
  `commit_tasks` 变更（insert/update/delete）后，接收端按 `ORDER BY created_at, task_id`
  重算该 commit 的 `task_id`（无关系时为 NULL）。否则 `commitTaskIDs` / `ListCommitsByTask`
  在关系行全删后会回退到旧镜像，把已删关系“复活”。
- **commit 删除级联（写入口硬前置）**：当前没有对外 commit 删除入口；将来任何新增的删除
  入口必须在同一事务里先删 `commit_tasks` 再删 `commits`（静态不变量
  `store.TestWriteInvariants` 已锁：含 `DELETE FROM commits`——正则匹配带 `main.` 前缀/引号/
  空白变体的写法——的非测试文件必须同时含 `DELETE FROM commit_tasks`；该静态检查不校验
  语句顺序/同事务，新增入口仍需人工复核），并重新计算引用。
- **update vs 远端删除冲突**：`current_version>0` 且 `remote_json=nil` 视为远端已删除；
  `sync resolve <id> --accept-remote` 会删除本地行并把 revision 标为 deleted。

## 13. 共享基线边界与数据分类（R0-C）

- **共享基线包含第 1 节列出的 23 张共享表的业务数据**。提交仅包含完整 40/64 位小写十六进制哈希及对应的任务关联。
  客户端 `CreateSnapshot` 导出时清空其他业务表（包括原始复盘与注入日志），
  保留空 schema；FTS 索引清空（虚表/触发器保留）；未知用户表删除；`secure_delete + VACUUM`
  去除空闲页残留；主设备本地库不被修改。
- 服务端 `Bootstrap` 会再裁剪一次（旧客户端上传未过滤快照也不会把设备本地行带进基线），
  `EnsureRegistryTablesReport` 打开项目时裁剪已有旧基线并刷新 `baseline.json` 摘要。
- `aipmc sync stats` 输出只读结构/规模报告（行数、字节、列宽、max/P95/P99、近 7/30 天行数、
  discussion_log 按 source/role 统计，不含正文），用于 R5 大记录/回填决策。
- 全量数据分类（shared/local/derived/secret/internal）见 `docs/DATA-CLASSIFICATION.md`，
  首次真实库统计见 `docs/DATA-STATS-2026-12-29.json`。


## 14. 删除与保留策略（schema v17）

原则：**删除必须同步到服务器；真删除（清除正文）还是软删除（保留版本历史）按数据类型选择。**

| 类型 | 表 | 语义 |
|---|---|---|
| 软删除（保留历史） | `tasks` `links` `commits` `commit_tasks` `decisions` `bugs` `plans` `roadmap` `visions` `principles` `ideas` `verification_log` `threads` `thread_items` `canon` `canon_items` `doc_records` `graph_edges` | 本地删除后经 outbox 推送 `delete`；服务端写 payload-less tombstone（revisions/current/changes），`_aipmc_server_history` 保留基线/历史版本行用于审计与恢复；rebaseline 后从基线移除，但历史仍保留 |
| 硬删除（清除正文） | `discussion_log` `task_notes` `shared_session_summaries` `idea_comments` `daily_notes` | 本地删除后经 outbox 推送 `delete`；服务端在同一事务内：写 delete tombstone、把该 key 在 `_aipmc_server_changes` 的所有旧 insert/update 行改写为 payload-less delete（保持 seq 连续，供离线设备收敛与 audit）、删除 `_aipmc_server_history` 中该 key 的全部行、把 `_aipmc_server_current` 置为 deleted/payload NULL，并记录 `_aipmc_server_purges`。`baseline.db` 清理为惰性批量：在下次提供基线（下载/bind）或 `rebaseline` 前，于项目级锁下合并清理所有待清理 key 及 `_aipmc_sync_revisions.base_json`，`secure_delete + VACUUM` 去除空闲页并刷新 `baseline.json` 摘要；不在基线中的 key 跳过整库拷贝/VACUUM；WAL 尽量 `wal_checkpoint(TRUNCATE)`。待清理项落盘在 `_aipmc_server_purges`，崩溃/失败后下次基线服务/重试；`rebaseline` 重建基线时同样 `secure_delete + VACUUM` 并清空待清理项 |
| 本地派生清理 | 同上表 | 拉取/推送接受删除后、以及 `store.DeleteTask/Plan/Bug/Thread` 本地删除后，best-effort 清理 `fts5_index`（discussion/plan/bug/decision/idea/roadmap/principle/thread/vision）、重建 task/commit 搜索队列（`task_notes` 删除触发 task 索引全量刷新）、删除 `pmai_vectors.db` 中对应 discussion 向量；`sync bind` 重建 FTS 并清理孤立向量。派生清理失败不会阻塞删除/同步 |

时机与边界：

- 时间点：删除在原事务内由触发器写入 outbox；下次 `sync` push 即增量传播（不需要 rebaseline）；服务端状态/历史/payload 清理与删除 op **同一事务**完成；基线文件清理延迟到下次提供基线（下载/bind）或 rebaseline 前批量执行（不阻塞其他项目的同步；无法完成时保留 durable marker 重试，且基线服务/重建失败会以错误暴露，避免“已删除仍被下发”）。
- 软/硬区别：软删除仅在服务端保留版本历史，不保留当前行；硬删除后服务端只保留 key + 版本/删除时间 tombstone（用于离线设备收敛与 seq 审计），不再保留任何正文（changes/history/current/baseline）；历史备份文件（完整加密备份通道）不会被追溯修改，需管理员按保留期自行 `backup delete`。
- 硬删除表在升级到 v17 之前已发生的本地删除无法追溯（当时没有 DELETE 触发器/outbox）。
- 客户端本地库为 WAL 模式：硬删除会同步 tombstone 并清理 FTS/搜索队列/向量，但 SQLite 本地数据库文件空闲页与 WAL 旧帧不保证即时物理清零（可能在被复用/checkpoint 前短暂残留）。上传快照与服务端基线另行 `secure_delete + VACUUM`；对本地介质的强物理擦除要求请依赖全盘加密，或在离线维护时执行 `VACUUM`/重建。
- `delete` 仍需该 key 在服务端有 revision；本地新建后未推送即删除会收敛为无操作。
