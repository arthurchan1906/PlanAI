# AIPM 全面深度审核（对照全新从 0 设计与新需求）

2026-12-31 · 只读审核，不修改代码。

- 审核基线：`aipmc` HEAD `ff1e5e2`（`goal/r1-r6-managed-server`；审核期间 codex 提交了 daemon 心跳取消修复），`aipmc-server` HEAD `5c8a1be`。两仓都未 push；工作树有未跟踪的 docs/experiments。
- 参考：`docs/superpowers/specs/2026-12-31-greenfield-design-audit.md`、`docs/superpowers/specs/2026-12-29-aipm-managed-server-design.md`。
- 方法：四路并行只读代码审核（客户端数据/写入/同步/会话；客户端身份/模型/代理/采集/本机 API/前端；服务端；文档/测试/发布/运维）+ 主审对高优先级条目逐条读码复核。除注明"需运行验证"外均为代码阅读确认；未做浏览器、真实网络、真实供应商、真实旧库破坏性实验。
- 标签：**[读码核实]** 主审已复核关键路径；**[子审计]** 子审计读码结论（主审抽查，未逐条运行）；**[需运行]** 依赖运行时/浏览器/环境确认。

## 0. 结论摘要

这次审核发现的问题多数不是"某行代码写错"，而是旧单机前提与新托管/多设备/长期知识前提冲突的具体落点。共约 **28 项 P1（高风险）**、**30+ 项 P2（中）**、**10 项 P3（低）**，按主题归纳：

1. **本地信任与配置安全**：管理/模型 UI 保存会丢掉 R4 的 `route/auth` 或清空 `extra_env`/全局设置；本地 Web 存在存储型 XSS；未注册模型回退 legacy 上游；Vision/摘要等调用点绕过统一路由；Agent 启动把解密密钥放进子进程环境；本机 CORS 对所有 loopback 端口开放读接口。
2. **写入路径分裂与派生不一致**：MCP `aipm_update_task` 绕过 done-gate 且写 cwd；大量 store 写函数无显式项目；更新不刷新 FTS；删除不级联；session graph_edges 由设备本地数据推导却全量同步；摘要会被空结果覆盖且每轮刷新时间造成发布脏。
3. **同步/多设备生命周期**：旧客户端遇到新表/新列整批拉取硬失败、游标停住；daemon 永久缓存 epoch/generation、不参与维护租约、rebind 后不恢复；rebind 吞掉 key-capture 行编辑；跨时区无时区时间参与排序/合并；恢复备份不校验项目身份和同步状态。
4. **服务端授权与运维边界**：静态全局 token 全权且跳过实例绑定；admin history 泄露任意表原始 payload；current-chunk 绕过 `sync.baseline` 授权；chunk 缓存返回已删除/旧 payload；撤销设备不中断活跃网关流；5m/10m 超时卡住大文件与长流；OpenAdmin 无锁迁移；服务端数据目录把主密钥与 DB 放在一起。
5. **发布/运维与文档**：部署二进制滞后于 HEAD；release.yml GOARCH 漏设/缺 arm64/无校验和；admin web 产物手工复制、契约版本未校验、无浏览器测试；dist 资产被 gitignore 但被 embed；CI 不跑当前分支/服务端/跨仓契约；文档与代码多处矛盾。

### 对照"旧假设"的归类

| 过期前提 | 本次命中的主要条目 |
|---|---|
| 本地 Web/本机进程可信 | A1 XSS、A8 CORS、A7 Agent 密钥、A10 同步明文/重定向、S1 静态 token |
| 只有一个写入口，业务副作用在 Go 函数里 | B3、B4、B11、B12、B16、B17、B1 |
| 配置/模型只有一台机器一套 | A2、A3、A5、A6、B9、B10 |
| 单一时钟/时区 | B9、以及 admin 排序/游标、日报分桶 |
| 项目=路径/cwd | B4、B10、A8 Codex 路径猜测、A10 代理 cwd、P2 符号链接别名 |
| schema=协议、所有端同版本 | B2、B19、S12、O4 |
| 历史无限长、恢复=换文件 | B8、O9、S12、S15 |
| 原始工具日志只在本机 | O8、B10、A7 |
| 派生数据只是缓存、最终值就是记忆 | B1、B11、B13、B16 |
| 测试环境=单机单时区 fake server | O4、O5、O6 |

---

## 1. P1 高风险（上生产前或立即处理）

### A. 本地安全、配置与信任（客户端）

**A1. 本地 Web 存储型 XSS（P1，[读码核实]）**
- `frontend/src/views/DiscussionsView.jsx:6,320` 用 `rehypeRaw` 渲染讨论 Markdown；`frontend/src/components/MermaidRenderer.jsx:7-11,105` 用 `securityLevel: "loose"` + `dangerouslySetInnerHTML` 注入 Mermaid SVG；`CodeBlock.jsx:84` 同样可触达。
- 讨论/文档内容来自同步的 Agent 输出或粘贴文本；一旦执行即可同源调用本机 `/pmai/*`（改配置、启动 Agent、解锁凭据、同步控制、读所有项目）。
- 修复：`rehype-sanitize` 白名单、默认禁原始 HTML；Mermaid `securityLevel: "strict"` 或 DOMPurify；页面加 CSP。

**A2. 保存模型 UI 会静默丢掉 `route`/`auth`（P1，[读码核实]）**
- `api/config.go:233-243` 只重建 `Provider/ModelOpenAI/ModelAnthropic/ModelResponses`；`frontend/src/components/ModelRegistryEditor.jsx:56-69` 的白名单同样只有这 4 个字段。
- 任意一次模型编辑/保存都会把 `local/none`、`gateway/device_session` 等显式配置降级为旧凭据路由，后续请求可能按可用 key 回退，直接推翻 R4 修复。
- 修复：API/表单完整 round-trip `route/auth`（或按 id 合并、拒收缺字段）；加 POST→GET 保留断言。

**A3. 部分 `POST /pmai/config` 会清空无关全局设置（P1，[读码核实]）**
- `api/config.go:120-149` 对 `proxy_model/proxy_log_dir/anthropic_url` 无条件赋 `u.Str(body[...])`，`extra_env` 缺失时直接 `gcfg.ExtraEnv = nil`；`SettingsView.jsx` 保存 AI 配置或模型注册表时只发局部字段。
- 结果：改一次 AI 模型或保存模型就把 `extra_env`（含 `cred://` 引用）、代理模型、上游 URL 清掉。
- 修复：PATCH 语义（仅更新 body 中出现的键，显式 null 才清空）；补局部保存保留其他字段的测试。

**A4. 未注册模型静默回退 legacy 全局上游（P1，[读码核实]）**
- `proxy/upstream.go:101-119`：`resolveVirtualRoute` 在 router 活跃时若 `Resolve` 返回 `(nil,nil)` 就返回 legacy 上游；`proxy/proxy.go:486-525`、`anthropic_passthrough.go:30-44`、`responses_passthrough.go:33-52` 同路径。
- 模型名拼错、改名或 Agent 发来新模型 id 时，请求被发到旧全局上游并带原占位头，而不是 fail-closed；与"不得回落另一路线"冲突。
- 修复：registry 活跃时未知模型返回明确 4xx；legacy 上游只允许显式 legacy 开关/路由。

**A5. Gateway 绑定是全局单份，不按项目校验（P1，[读码核实]）**
- `proxy/router.go:198-241` 从单一 `~/.aipmc/gateway.json` 取 `ProjectID` 发 `X-Aipmc-Project-Id`；没有当前项目匹配或 consent 检查。
- 设备有两个托管项目（或 A 托管 + B 本地）时，项目 B 的请求会以 A 的身份/配额/保留策略发到服务器。
- 修复：绑定按项目（project_id+server_id+generation+凭据引用）；无匹配绑定/授权时拒绝 gateway 路由。

**A6. Vision / Summarizer / 其它 AI 调用点绕过统一 resolver（P1，[读码核实]）**
- `vision/vision.go:32,177-279,404-416`：`pickBestRoute` 自己按凭据库/环境 key 挑路由，`route=gateway` 也被直连 provider URL，`local/none` 可能附加 env key、允许非回环/重定向，使用通用 HTTP client；无 usage。
- `app/app.go:34-90`：`ReloadAI`/`SummarizerFor` 读项目 `ai_endpoint` 与明文 `ai_api_key`，无 key 时 `summarizerKeyFromCredentialStore` 随便取该模型第一个有 key 的 provider，不校验 route/auth/endpoint；补全/嵌入/内部 chat 同理。
- 修复：所有 AI 调用点统一走 resolver；local 用回环/禁重定向客户端；缺凭据 fail-closed；usage 带 project/run/source。

**A7. Agent 启动把解密后的长期密钥写进环境与临时 spec（P1，[读码核实]）**
- `api/agent.go:94-104` 对 `rt.ExtraEnv` 逐个 `ResolveEnvValue`（解密 `cred://`）并传入子进程环境；`launchInTerminal` 把 cwd/argv/env 写到 `/tmp/aipmc-launch-*`（0600，10 分钟后或 helper 读取才删）。
- 任意 Agent/工具/子 shell 都能拿到长期 provider/设备凭据；失败启动会在 /tmp 留解密密钥。
- 修复：长期凭据不下发给 Agent，改本机 Broker/短期会话凭据；spec 用管道/fd 传递并立即删除。

**A8. Codex 捕获在 sessionmap 未命中时从请求文本猜项目（P1，[读码核实]）**
- `proxy/adapt_codex.go:43-58`：`sessionmap.Lookup` 失败后回退 `requestProjectRoots(body)`（扫描整个 prompt/transcript 的绝对路径并寻找 `.pmai`），`emit_codex.go:228-236` 把 assistant 输出写入该猜测项目。
- 在 A 项目会话里提到 B 项目路径会被写进 B 的库；副作用还包括对 prompt 中路径做 `os.Stat`；sessionmap TTL 24h 让该回退更常触发。
- 修复：写入只用持久化 session/run→project 映射；未命中时 spool 标未知或跳过，禁止由正文路径决定写库目标。

**A9. Gateway 反代到 worker 保留原 Host，会被 worker 的 Host/port 校验 403（P1，[读码核实，需双 worker 运行复现]）**
- `gateway/handler.go:62-71` 用 `httputil.NewSingleHostReverseProxy`（Go 默认保留入站 `Host`）；`web/server.go:260-269` 的 `AllowsHostHeader` 要求 Host 端口等于 worker 的 `BindPort`；`main.go:1076` 为每个 worker 用各自 `webPort` 构造 `web.Server`。
- 浏览器经主 serve（如 8720）带 `X-AIPM-Project: B` 访问 → 转发到 worker（如 8721）但 Host 仍是 `127.0.0.1:8720` → worker 403。
- 修复：用 `ReverseProxy.Rewrite` 设置 `Out.Host = target.Host`；补两个真实 serve 进程的跨项目 E2E。

**A10. 同步 API 允许明文 HTTP + 同步客户端跟随重定向（P1，[读码核实]）**
- `api/sync.go:238-243,323-325` 接收 `server_url` 只查前缀，非回环 `http://` 可保存并发送 token/全库数据；`sync/client.go:123-132` 的 HTTP client 未设 `CheckRedirect`，Go 会在 3xx 后保留非敏感自定义头（实例 pin、项目头、请求 id）和 body 转发到新地址（只剥离 Authorization）。
- 修复：非回环强制 `https://`（回环显式开发标志）；`CheckRedirect` 拒绝或同源重校验。

### B. 客户端数据、写入、同步、会话

**B1. 摘要可被空结果覆盖，且 `created_at` 每轮刷新导致发布候选永远脏（P1，[读码核实]）**
- `session/run.go:115-165`：仅当 `opts.Summarizer != nil` 才查旧摘要；项目未配 AI（正常离线/本机场景）或生成失败得 `summary=""`，随后 `UpsertSessionSummaryFor` 无条件 `ON CONFLICT DO UPDATE SET summary=excluded.summary,...` 清空旧摘要。`eval/feedback_backfill.go:133-138` 也用只含前几个字段的结构 upsert 清空 summary/review/intent。
- `store/session.go:42-55` 每次写入 `created_at=excluded.created_at`；`sync/summaries.go:9-17` 用 `s.created_at<>h.created_at` 判断变更，每轮 review 都会把未变摘要标脏并刷新共享摘要时间；共享摘要是可覆盖单行，无版本/输入引用/模型。
- 修复：upsert 按提供字段合并（空 summary 拒绝覆盖）；created_at 仅插入时写、另设 updated_at；摘要改为带 input_refs/model/version 的 artifacts。

**B2. 旧客户端遇到新表/新列整批拉取硬失败并无限重试（P1，[读码核实]）**
- `sync/engine.go:1262-1266` 未知表直接 `pull: unknown synced table` 回滚游标；`applyChange`（1332-1361）要求 payload 列数等于本地表列且每列存在，多/少一列即整批失败。`RunWorker` 重试同一页永远不过。
- 新版本服务端一旦加表/列，所有未升级设备同步被卡死，没有 `upgrade_required`/gap 状态。与 §5.3 兼容窗口、§4.7 history_gap 冲突。
- 修复：协议带表/列清单协商；未知变更返回明确升级要求/隔离并暴露缺口，不无限重试。

**B3. `aipm_update_task` 绕过 done-gate 且写 cwd 项目（P1，[读码核实]）**
- `mcp/mcp.go:1247-1271` 传 `allowWithoutCommit=true` 且 projectPath `""`；`store/store.go:307-330` 的 `UpdateTaskFields` 白名单允许 status 也不校验 done-gate。同进程的 `aipm_update_task_status` 却有门禁；多设备 recheck 只能事后记违规。
- 修复：MCP 不得绕过 done-gate；status 统一走带门禁路径；显式 project 参数/主体范围。

**B4. 大量 store 写函数仍无显式项目、走 cwd（P1，[读码核实]）**
- 列表：`store/store.go:307,433,449,1531,1548,1747,1818,1832,2035,2116,2143,2170,2290,2382,2584,2646,2796,2955,3048,3176,3195,3275,3302,3907,3920,3933,4124,4169,4229`；`store/discussion.go:532,743,1517`；`store/audit.go:11,26`；`store/task_evidence.go:19,52,74,91` 均用 `pmdb.Open()`/`OpenProject("")`。
- daemon/serve/多项目/手机场景下，MCP/CLI 从任意 cwd 调用会写错项目库且无授权范围。
- 修复：共享写必须显式 project_id/主体范围，去掉 cwd 回退；逐点审计。

**B5. Daemon/serve 持锁终身、不参与维护协议；enable/disable 无 owner 锁（P1，[读码核实]）**
- `sync/lifecycle.go:65,303-308,339-344` 的 enable/disable/abort 只取 `enable.lock`；daemon 与 serve worker 持 `daemon.lock` 终生（`daemon.go:341-380`，`main.go:1172-1176`），`Bind`（`lifecycle.go:657-661`）除非停进程否则失败。
- 维护租约只保护新连接；daemon 常驻连接不感知维护标记/drain/重开；enable/disable 可与进行中的同步周期竞争。与 R3"维护时独占并可恢复"冲突。
- 修复：daemon/serve 观察 maintenance、drain 后关连接/重开并重读配置；enable/disable 取 owner 锁或通知 owner。

**B6. Daemon 永久缓存 epoch/generation/配置；rebind 后 worker 死掉但心跳仍报旧值（P1，[读码核实]）**
- `daemon/daemon.go:362-401,459-481` 启动时快照 `BaselineEpoch/ServerURL` 并只取一次 `instanceGen`；`sync/worker.go:176-183` 在 `ErrRebindRequired` 后调用 OnError 并阻塞到 ctx 取消，不再恢复；scan 对已存在 root 不重读配置；reportLoop 继续用旧 epoch/generation 上报（codex 刚提交的 ff1e5e2 只取消心跳上下文，未修此语义）。
- 修复：每周期重读配置/身份；rebind 后等配置 epoch 变化再新建 Engine/client；心跳用当前配置。

**B7. Rebind/暂停窗口丢弃 key-capture 行编辑（P1，[读码核实]）**
- `sync/rebind.go:447-493,658-670` 对 `capture=="key"`（discussion_log/task_notes）明确不做 update 对账（注释承认"updates cannot be distinguished"）；`DisableSync` 写了 `pmai_paused_key_hash`，`reconcilePausedLocalSync` 只用它处理 full capture，Bind/rebind 不读，且该表不在 `rebindNonSyncedTables`；`reconcileEnable` 只特判 discussion_log 的 metadata/session_id，不含 task_notes/content。
- 修复：rebind 复用 paused hash 快照，或报告 key-capture 差异由用户选择，不得静默覆盖。

**B8. 备份恢复不校验目标项目身份与同步状态（P1，[读码核实]）**
- `backup_cmd.go:301-393,534-640`：`--force` 直接替换 `.pmai/data/pmai.db` 并归档旧 sidecar；不读 `.pmai/sync.json`、`_aipmc_sync_state`/epoch/cursor/outbox、不拒 schema 高于当前二进制；`sync/backup.go:124-149` 的 `VerifyRestoredBackupDB` 只查 integrity 和 `user_version > 0`。
- 可把项目 A 备份装进 B，或把旧绑定库恢复后带旧 cursor/revision/outbox 继续同步，导致旧数据复活/重复/错位；设计 §11 要求强制 rebind/新 epoch。
- 修复：恢复时校验项目绑定/身份、拒绝高版本、强制清同步状态或要求显式 rebind；补测试。

**B9. 时间/时区模型贯穿查询、合并、排序与窗口（P1，[读码核实]）**
- `u/u.go:19` `NowISO` 为无时区本地时间；`store.CreateTask`（`store/store.go:190` 附近）`updated_at` 用仅有日期的 `u.Today()` 而 `created_at` 用 `NowISO`；`sync/fieldmerge.go:246-267` 的 `laterString/earlierNonEmpty` 直接字符串比较；`mcp/mcp.go:2611` 的 `since` 用本机本地时间；`store/discussion.go` 去重按 `created_at` 排序；服务端 `compareAdminTime` 遇到无时区串回退字典序；`daily_notes` 用 `u.Today()`；大量文件（baseline/behavior/metrics/snapshot/current_work/model_cmd）同样本地时区。
- 跨时区/跨设备时钟偏差会导致合并选错一侧、排序/游标错、`since` 窗口漏/多、日报分桶错。测试只跑单时区。
- 修复：存储统一 UTC RFC3339Nano/epoch，区分 occurred/recorded；比较用解析后的时间；工作区时区只用于日历展示/分组；补 TZ 矩阵测试。

### C. 服务端

**C1. 静态 token 仍是全权 root、跳过实例绑定、不可 rotate 撤销（P1，[读码核实]）**
- `server/http.go:196` 实例校验仅对 `!principal.static && device != nil`；`http.go:445` `requireProjectAction` 对 static 直接 true；`http.go:270-311,462-488` 静态 token 可 push/pull/rebaseline/snapshot/backups；`admin_cli.go:115-140` rotate-instance 只撤 devices/sessions。
- 与服务端设备分权/实例校验/旧全局授权退役冲突；静态 token 泄露等于全部项目 root。
- 修复：托管路由禁用静态 token（或缩到最小用途）；所有项目流强制实例校验；raw snapshot 退役；rotate 纳入静态凭据。

**C2. Admin history 端点返回任意表原始 payload（P1，[读码核实]）**
- `server/admin_api.go:446-477` + `server/admin_query.go:56-99` 按 table/key 返回 `_aipmc_server_history.payload_json`，无表/列白名单；`pushGroup` 对所有表存完整 payload（含 discussion_log.content、task_notes、notes、summary 等）。绕过 R2 "首版暂缓对话/备注正文"的约束；结合 A1 的 XSS 可直接拖库。
- 修复：按表/列白名单与能力开关返回；内容表明确拒绝或脱敏；游标分页。

**C3. `current-chunk` 只要求 `sync.exchange`，可读基线代 payload（P1/P2，[读码核实]）**
- `server/http.go:399-407` 仅 `requireProjectAction(..., "sync.exchange")`；`syncsvc/payload_version.go:123-150` `CurrentPayloadFull` 允许 `version == baseline_seq` 返回基线行（full/key 表均可，key 表从 baseline.db 读）。
- 未授予 `sync.baseline` 的设备可按已知 key 读取基线任意行，绕过基线下载审批边界。
- 修复：version ≤ baseline_seq 需要 `sync.baseline`；或仅对确实下发过 omitted 冲突的 (device,op) 提供。

**C4. Handler `chunkCache` 会返回过期/已删除 payload（P1，[读码核实]）**
- `server/chunk_http.go:124-169,224-256`：缓存键为 project+table+key+version+baseline mtime/size+epoch；命中直接返回，不检查 current/deleted/head_seq；`PurgeOnDelete` 删除后 baseline 未变，旧缓存仍把已删正文发回。
- 修复：缓存键/校验纳入 head/purge 状态或 push/delete 时清缓存；命中前校验版本仍有效。

**C5. 撤销设备/rotate 不取消在途网关流（P1/P2，[读码核实]）**
- `server/device.go:236-259`、`identity.go:209-236` 只更新 DB；`server/gateway.go:492-501,586-591` 流上下文独立，最长 30 分钟。被撤设备仍能收输出并消耗配额。
- 修复：按设备/principal 注册 cancel，撤销/轮换立即取消；流中周期复验。

**C6. 服务端全局超时与 2GiB 大文件/30 分钟流冲突（P1/P2，[读码核实]）**
- `main.go:208-215` `ReadTimeout:5m`、`WriteTimeout:10m`；快照/seed/备份上传上限 2GiB（`server/store.go:24` 等），网关流可跑 30m（`gateway.go:134-137`）。
- 2GiB 上传需 >6.8MB/s、下载需 >3.4MB/s，WAN/大库首次绑定或长流会被服务器截断；`http.Server` 超时是整请求级，不是空闲级。
- 修复：去掉全局 deadline，改用每路由 `ResponseController`/context 超时（传输长超时、JSON 短超时、流用空闲超时）。

**C7. `OpenAdmin` 绕过 data-dir 锁并可在 serve 运行时迁移 `server.db`；服务端无迁移前备份（P1，[读码核实]）**
- `server/device.go:75-96` `OpenAdmin` 不取 `.lock`，被 `device add/list/revoke`、`admin passwd`、`audit list`、`models/gateway/secrets` 使用；`admin.go:38-66` `migrateAdminSchema` 直接迁移无备份；`server/README` 还明确说明可与 serve 并发。`syncsvc/store.go` 的 state.db 无 `user_version`/降级拒绝。
- 新 CLI 二进制可能在旧 serve 运行时改表；生产升级失败无回滚点。
- 修复：CLI 管理操作走维护锁或只读/委托协议；迁移前强制快照；state.db 加版本与降级拒绝。

**C8. 本地部署把 master key、管理员密码、token 与 `server.db` 放在同一 0755 目录（P1，部署安全，[读码核实]）**
- `~/.aipmc-server/DEPLOY_NOTES.md:6-17`：`master.key`、`admin-password.txt`、`static.token`、device `.token` 均在 `~/.aipmc-server`；实查目录权限 `drwxr-xr-x`（`projects/` 才是 0700）；`server/identity.go:60` 只在创建时 `MkdirAll(0700)`，不收紧已有目录。
- 拿到 data-dir 副本即可解密 `provider_secrets`；违反设计"密钥/解锁材料与数据目录分开"。
- 修复：密钥/密码/token 移到独立 0700 位置或系统密钥库，数据目录 `chmod 700`，备份分渠道。

### D. 上线/运维/产品

**D1. 原始工具记录未脱敏 + 无同意/范围流程（P1 产品/隐私，[读码核实]）**
- `docs/DATA-CLASSIFICATION.md` 明确"正文不自动脱敏"，`discussion_log.content/metadata`（工具输入/输出，metadata 占 91.51% 字节）整行同步；hook 原样保存 `tool_input/tool_response/command/stdout/stderr`，无敏感值清洗；无"管理员批准范围 + 本机确认"记录流程（全仓 grep 无 consent/scope）。
- 一旦正式同步真实项目，密钥、Token、内网信息会进入服务器明文 baseline/备份与所有设备。与设计 §14 冲突。
- 修复：上线前确定范围确认/知情记录；采集与历史迁移做敏感值扫描/替换与状态标记；管理端展示脱敏/截断；密钥永不落共享表。

---

## 2. P2 中风险（上线后尽快，部分影响上线验收）

### 客户端
**B10. 同步 metadata 写入设备绝对路径（P2，[读码核实/子审计]）**：`store/store.go:1810` 把 `projectPath` 写入 `verification_log.project`（同步表）；hook metadata（`hook/hook_claude.go:92-245`）保留绝对 `file_path`；`vision/vision.go:535-543` 把图片绝对路径写进 discussion 文本。跨设备路径不同并泄露本地目录布局。改为 project_id/相对路径/本地列。
**B11. 更新不刷新实体 FTS；删除不级联（P2，[读码核实]）**：`store/store.go:1543,1743,2031,2112,2286,2378,2951,3191` 的 `SyncFTS5Entity` 只在 Create；Update* 不更新（单设备也会搜旧值）；`DeleteLink` 只删 links，留下 `graph_edges`（2560-2592）；`DeleteTask/Plan/Bug` 不删 task_notes/commit_tasks/links/thread_items（3907-3943）。统一写管道/事务级联。
**B12. Update* 静默丢弃未支持字段、跳过枚举校验；UpsertDaily 绕过 writeTx（P2，[读码核实]）**：`MapKeyToColumn` 未知键 `continue` 且只要有一项成功就返回成功（store.go 多行）；`UpsertDaily`（2796-2870）自己开 cwd 连接/BEGIN IMMEDIATE，不设 `txn_id`、不支持 projectPath，整块 JSON 覆盖导致多设备字段冲突。白名单+校验+统一 tx；daily 改元素级合并或行级存储。
**B13. Sync audit 把本地 `embedding_json` 纳入哈希导致永久误报；vectors 库游离维护/备份（P2，[读码核实]）**：`sync/audit.go:222-240` 未清 derived 列，任何有向量的设备 `Match=false`；`db/db.go:532-555` `pmai_vectors.db` 用裸 `sql.Open`，不经 maintenance/不备份/无 GC，`deleteVectorID` 路径拼接特殊字符会坏。修：audit 清 derived 列；vectors 走 connector/maintenance，明确为可重建缓存并加清理。
**B14. Schema 修复只查触发器名，不查定义；search 迁移被 version 门控（P2，[读码核实]）**：`db/db.go:415-530` 只校验 requiredSyncTriggers 名称；搜索触发器/表不在 required 列表，`migrateTaskSearch/CommitSearch` 只在 v<8/9 跑；未来修 `discussion_log` 触发器 OF 列或 `task_notes` update 触发器不会到达已有 v17 库。触发器需显式 drop/recreate + SQL 比对，搜索表/触发器纳入幂等修复。
**B15. 讨论去重/锁/spool 的隐患（P2，[读码核实]）**：`store/discussion.go:414-441` 只与最后一条 assistant 内容比较、ORDER 仅 created_at（1 秒粒度无 tie-break），并发/同文不同事件被误丢或漏去重；`withDiscussionLogLock`（379-397）O_EXCL 文件等 1.5s 拿不到就无锁执行，崩溃留死锁文件；spool（144-163,221-250）在 cwd runtime cache、0644、无 fsync、跨项目混放、10k 上限后丢弃。改为 flock per-DB + source_event_id 幂等 + 项目本地 spool 0600/fsync/显式错误。
**B16. `graph_edges` 同步表由设备本地派生（P2，[读码核实]）**：`session/graph.go:21-82` 用本地 IDF（LIMIT 200 commits）、7 天窗、`getKnownProjectRoots()` 缓存计算 weight/evidence，`graph_edges` 却全量同步；两设备产生同一 canonical id 不同内容→field3 冲突/权重漂移，绝对路径进入 evidence。应留作本地派生或服务端统一重算，路径按目标项目归一。
**B17. `ResolveKeepLocal` 跳过 done-gate/验证与 remote-deleted 处理（P2，[子审计]）**：`sync/resolve.go:152-187` 直接 rebase outbox/revision 清冲突；`ResolveConflictSelect`（410-425）才有 `doneGateConflict`/`validateMergedRowWithBase`；`remoteDeleted` 时 `base=nil` 推 update 撞墓碑。统一校验路径。
**B18. Outbox/conflicts 缺索引，push 扫描全表（P2，[读码核实]）**：`db/db.go:851-856` 只有 PK；`sync/engine.go:1623-1686` 用相关 `NOT EXISTS` 与全量 `txn_id<>''` 扫描。大积压（数万行）每次 push O(N×M)。加 `(table_name, record_key)`/`txn_id` 索引与按组查询。
**B19. Seed manifest 摘要硬编码 + 404 回退 legacy snapshot + 注册表多份重复（P2，[读码核实]）**：`sync/seed.go:14-27,79-90` 固定 `sharedV17Digest`，manifest 404 时回退 UploadSnapshot/Bootstrap（与"禁止悄然退回完整复制"冲突）；`db/sync_resume.go:33-57`、`sync/engine.go:63-88`、`db/db.go:424-465`、服务端 registry 各自维护表清单。单一来源+生成摘要+拒绝降级。
**B20. `SaveConfig` 仍持久化明文 `ai_api_key`；未知字段静默丢弃（P2/P3，[读码核实]）**：`db/db.go:2107-2163`。迁移到凭据库，白名单读取，拒绝未知字段。
**B21. 本地 CORS 对所有 loopback 源开放读接口，`/pmai/config` 返回 `extra_env`（P2，[读码核实]）**：`web/server.go:311-325` 任意 loopback Origin 得到 ACAO；`api/config.go:18-49` 返回 `extra_env`（未判定敏感键的值明文）；其他本地网页/工具可跨域读项目数据/配置。收紧同源或实际 UI 源，配置只返回 key 名与是否设置。
**B22. 代理功能缺口（P2，[读码核实]）**：`proxy/context_inject.go:146-165,226-229,1151-1185` 注入/会话板固定在 proxy 进程 cwd；`proxy/passthrough_headers.go:43-49` legacy 路径仍 `Header.Clone()`（Cookie 等外发），响应头未过滤；`proxy/token_usage.go` 用量无 project/run/request_id/source，0 token 直接丢弃，gateway/direct 可能双计；`vision.go`/`proxy/proxy.go:535-540,808` 流无 idle timeout、Vision 图片无上限、count_tokens/embeddings 路径 404（需确认客户端是否调用）；`api/config.go:274-276` 保存模型不调用 Validate、`NewModelRouter` 仅告警；`sync/client`/`api/sync` 明文 HTTP 已列 A10；`u/env.go` 敏感环境名漏 `_TOKEN`，`api/csrf.go:33-48` 保留 httptest synthetic-host 生产捷径。
**B23. 日志/权限（P3）**：`api/config.go:421,440` 记录 key 前 8 位；worker 日志 0644 于 0755 日志目录；PID 0644；本地 API 响应缺 `Cache-Control: no-store`/`Vary: X-AIPM-Project`（`web/server.go:311-325`）。
**B24. 路径/网关身份（P2，[子审计]）**：`db/db.go:2578-2734`、`gateway/gateway.go:423-437` 路径仅 `Abs+Clean`，无 EvalSymlinks/SameFile/父子重叠拒绝，符号链接注册可用两个别名并发写同一库；`gateway/gateway.go:165-208,387-408` 复用端口时仅凭匿名 `/health` JSON 自报 path，可被本地占端口进程冒名接收含凭据解锁/配置/Agent 启动的流量。
**B25. 前端与本地契约（P2）**：`frontend/src/admin/main.jsx` 未发送 CSRF 头/版本前提交/AbortController/no-store，不校验服务器 `contract_version`；`server/admin_query.go:20-21`、`admin_http.go:183` 返回契约版本但前端未读。

### 服务端
**C9. 语义校验只到形状/类型层（P2，[读码核实]）**：`syncsvc/store.go:1340-1377,1481-1523` 不校验 task status 枚举、done-gate、bugs/commits/decisions 枚举、commit_tasks.task_id、bugs/links/tasks 引用的存在性；仅 admin 在线编辑拦 done。离线/坏设备可写入违反领域不变量的行。抽共享领域校验器复用于 push/online/seed/rebaseline。
**C10. Online edit 无乐观并发、actor 硬编码 admin（P2，[读码核实]）**：`server/admin_api.go:84-156` PATCH 只收 status，无 If-Match/expected_version；`syncsvc/online.go` 总用当前版本覆盖；`Actor:"admin"`，`requireAdminSession` 的 username 未传；审计无法归属具体管理员。加入版本前置条件与真实主体。
**C11. 服务端请求路径性能/锁（P2，[读码核实]）**：`server/sync.go:49-106,155-203` 每次 openSync 都 `EnsureRegistryTablesReport`→`scrubBaselineNonSharedFile`（打开 baseline RW、探表/FTS、23 次 registry 查询，可能 VACUUM），并持全局 `h.syncMu`；`syncStatus` 还扫全 changes 字节；`server/store.go:242-351` SaveSnapshot 持 `Store.mu` 做整个上传/哈希/integrity_check；`admin_api.go:196-201` 项目列表逐项目全量加载 tasks/commits/commit_tasks 无 SQL limit、串行 2s/项目。分别加"已清洗"标记/按项目锁、分阶段/流式、聚合计数/有界并发。
**C12. Seed/bootstrap 授权/幂等/配额缺失（P2，[子审计]）**：`server/seeds.go:258-453` 只要求 op_id 非空，无设备/项目绑定、一次性、重放同一结果；bootstrap 无 op_id；重试返回 409；`project.json` 未注册也能上传 2GiB seed；7 天年龄淘汰无配额；legacy snapshot 路径仍接受。加 op 预留表+幂等结果+配额+项目存在校验。
**C13. 实例绑定是客户端自愿的，无 clone fence（P2，[读码核实]）**：`server/http.go:196-212` 只在客户端带头时比较；`identity.go:127-236` 复制 data-dir/恢复旧备份并保留 identity 不会改变 generation；旧客户端或漏头请求静默继续，两台同身份克隆可各自接受同 seq 的冲突写。强制设备项目路由的期望身份，服务端记录绑定，写时校验克隆栅栏。
**C14. 数据目录/配额/保留（P2，[读码核实]）**：`server/seeds.go:191-208` 只按 7 天清 seeds；`server/backups.go` 备份无保留；`syncsvc/chunk.go:20-28` 64MiB payload × current/history/baseline 放大；同步无按项目/设备配额；`server/identity.go:57-123` 路径重叠检查大小写敏感（macOS/Windows `.PMAI` 绕过）且未拒绝 `~/.aipmc` 客户端根。加配额/保留/GC、大小写折叠与客户端根拒绝。
**C15. 审计缺口（P2，[读码核实]）**：`server/audit.go:14-27` 忽略写错误、锁外检查 adminDB；`syncsvc/store.go:1060-1089` 的 `_aipmc_server_history` 记了 actor 但 rebaseline/seed/bootstrap/delete/model config/invoke 不入 audit；purge 重写 changes 删除 payload，原 delete actor/op 丢失；`adminProjectHistory` 可读但无删除审计。所有状态/配置变动走带主体的统一审计。
**C16. Gateway/限额/维护授权/备份信封（P2/P3，[读码核实/子审计]）**：`gateway.go:332-351,438-460` 配额预检非预留、并发 8 默认 max_tokens 0 不限可超额；内存限速重启清零；`server/device.go:19-35` `sync.rebaseline`/`backup.manage` 永久授权无二次认证/过期；`backups.go:399-412,474-502` 备份文件只查 8 字节魔数不验信封结构、下载不复验 digest；`gateway.go:44-91` 校验 trim 后写回未 trim 原值（`cfg.Models` range 副本）+ 不检查尾部 JSON；`syncsvc/manifest.go` 缺 purge_on_delete/key 表 payload 列。分别修。
**C17. 敏感响应缓存头/admin Web 头（P2/P3）**：`server/http.go:644-673`、`server/sync.go:447-466` 文件/同步/网关响应无 `Cache-Control: no-store`；`server/adminweb.go:16-26` 仅 nosniff，无 CSP/X-Frame-Options/Referrer-Policy/缓存策略（index.html 与 hashed assets 共用无缓存头）。
**C18. 旧 v17 列子集基线被接受（P2，[子审计]）**：`syncsvc/schema.go:206-263`、`store.go:405-407,622-626`、`rebaseline.go:260` 对 `user_version=17` 的基线也 `exact=false` 接受缺列；`admin_online_test.go:31-36` 夹具即子集；新设备 bind 会拿到缺 canonical 列的 v17 库。规范化时 ALTER 补齐或标 legacy 拒绝。
**C19. Bootstrap/Rebaseline 清理顺序留下本地行空闲页 + fts queue 未清（P2，[子审计]）**：`syncsvc/store.go:412-462`、`rebaseline.go:406-414`、`baseline_scrub.go:110,166-170` scrub 先 VACUUM，随后 Bootstrap 无 secure_delete 删 outbox/shadow/conflicts/重写 revisions、rebaseline 不清 `_aipmc_fts_queue`；已被删除的本地 payload 可能残留在要分发给新设备的 baseline 空闲页。最终 secure_delete+VACUUM，清理全部 `_aipmc_*` 本地表。
**C20. 服务端迁移记账薄（P2，[子审计]）**：`server/admin.go:38-64,66-162` migrateAdminSchema 一次 create-if-not-exists 后直接盖章 v8，无按版本 ALTER 步骤；`syncsvc/store.go:133-203` state.db 无 user_version/降级拒绝。加逐步迁移与版本拒绝；配合 C7 备份。

### 运维、测试、发布与文档
**O1. 部署产物与 HEAD 漂移、发布脚本缺陷（P2，[读码核实]）**：本机 `/Users/dazsec/workspace/aipmc/dist/aipmc`==`dist/aipmc-f808ba0-darwin-arm64`，而 HEAD 为 `ff1e5e2`；`~/.aipmc-server/bin/aipmc-server`==`dist/aipmc-server-22020fc`，而 HEAD 为 `5c8a1be`；`DEPLOY_NOTES` 对 live client 说法自相矛盾（f808ba0 vs e0e8a3a）；`build.sh -r` 输出无版本名；`.github/workflows/release.yml:24-50` 设置 GOOS 未设 GOARCH，资产名写 amd64，缺 darwin-arm64、无 checksum、只建客户端；`/healthz` 返回静态 `{"ok":true}` 无版本/DB/磁盘信息。统一版本注入/校验和/清理 dist/文档按实际校验和更新。
**O2. Admin Web 构建/契约手工、产物陈旧（P2，[读码核实]）**：`frontend/vite.admin.config.ts:5-12` 注释说发布脚本复制但不存在；`build.sh` 只建主前端；`server/adminweb.go` 嵌入上次手工复制的 `server/adminweb`（09:32 前后），而服务端 admin API 之后改过；`frontend/src/admin/main.jsx` 不读 `contract_version`，无构建脚本/契约 pin/测试；`adminweb_test.go:25` 只断言含 "AIPM Server"，`/admin/assets/` 只断言非 401；无浏览器/JS 测试（package.json 无 test）。加 build:admin+复制+digest/契约 CI+Playwright smoke。
**O3. `go:embed frontend/dist` 依赖被 gitignore 的资产（P2，[读码核实]）**：`.gitignore:26-29` 忽略 `frontend/dist/*` 除 index.html；`main.go:48` embed 整个目录；tracked index.html 引用被忽略的 `assets/index-*.js`；`build.sh -f` 或干净克隆会得到缺资产空白 UI（`.github/workflows/ci.yml:18-23` 注释自承）。发布必须构建前端或构建前检查资产存在/跟踪 manifest。
**O4. CI/跨仓契约缺位（P2，[读码核实]）**：client `.github/workflows/ci.yml` 只在 main/PR 跑 `go test ./...`，分支领先 30 commits 未 push；server 无 `.github`；`scripts/regression.sh` 双仓回归未接 CI；`sync/e2e_real_test.go` 需 `AIPMC_REAL_E2E=1`；Q2 `sync/q2_race_test.go` opt-in；shared-v1 digest 在两仓测试各写死（client `sync/seed_test.go:266-274` vs server `syncsvc/manifest_test.go:16-22`），漂移只在真实联调时暴露。加 server CI、跨仓 manifest digest 对比、回归/E2E job。
**O5. 运维就绪度不足（P2，[读码核实]）**：服务端日志只到 stderr，无 rotation；`DEPLOY_NOTES` 仍是 mock 上游（18080/e2e-mock）+ 旧二进制，无 systemd/守护/监控告警/磁盘/证书续期/备份迁移 runbook；`server/README.md:60` 说"网关计量尚未接入"与 59 行/代码矛盾，:44 说 device_reports 为 null 与实现矛盾；`docs/SYNC.md:325` 仍写 v9→v13；`frontend/README` 仍描述 ui/python web server；M3-REBASELINE-DESIGN 声称已部署；Q2 文档行 :78 仍写"待评审/提交"；崩溃遗留 WAL 无恢复命令（bind/restore 直接失败）。
**O6. Admin cookie `Secure` 与明文回环文档部署冲突（P2，[需运行/浏览器确认]）**：`server/admin_http.go:141-150` 无条件 `Secure: true`；默认/docs 部署是 `http://127.0.0.1:8787`；测试只手工塞 cookie、无浏览器 cookie jar 模拟。某些浏览器/环境下登录 200 后会话不生效。按设计走 TLS/本地证书或对明确回环条件化，并加浏览器测试。
**O7. 多时区/浏览器/端到端测试缺口（P2）**：测试固定单时区（CI UTC）、无 TZ 矩阵；无 admin Web 浏览器/JS 测试；真实双 serve worker、网关真实供应商、真实旧库恢复、保留裁剪后离线设备等场景无自动化。
**O8. 仓库卫生（P3，[读码核实]）**：152 个未跟踪条目（本审计文档、greenfield spec、experiments/* 等）；experiments 在根 Go 模块导致本地 `go test ./...` 与全新克隆/CI 不一致；`frontend/dist-admin` 未被 gitignore；`docs/SECURITYMAILQT` 等未跟踪。
**O9. 长期架构缺口（P1/P2，详见 greenfield 文档 §12-14）**：保留/GC/压缩存储未实现；工具记录未拆流/无稳定来源 ID/序号/脱敏状态；跨项目知识域/workspace 缺失；R6 管理端内容页与本地 Web 退役未开始；bigram 索引暂缓。

---

## 3. 读码后认为"做得好、应保留"的部分

- 服务端管理员认证：Argon2id（OWASP 参数/PHC/恒定时比对）、256-bit 会话哈希、空闲+绝对过期、登录轮换、Origin+SameSite=Strict+HttpOnly+Secure、可信代理右到左 XFF 限速、并发 Argon2 上限。
- 设备分权：token 只存 SHA-256、按项目+动作 403/404 分离、静态 token 仅快照/注册路径（但见 C1 需收敛）；备份/seed/bootstrap 动作分离。
- data-dir 独占锁、identity fail-closed（`.managed`+`ErrIdentityMissing`）、符号链接解析边界、原子 JSON 写、0600/0700 默认。
- seed/baseline 严格校验与 scrub 思路：canonical 列、行过滤、禁 view/virtual/FTS shadow、`_aipmc_*` 白名单、quick_check、剥离派生列；baseline 校验覆盖列/索引/触发器/约束；rebind 保留与冲突暂存设计。
- Rebaseline/purge：staging+marker+recover、sidecar digest 自愈、purge 前 secure_delete+VACUUM、精确版本冲突 payload、硬删重写 changes。
- Gateway：服务端独有 provider key、脱敏错误、请求/响应/SSE 上限、流式 usage 注入+缺失估算、服务端生成 request_id、限额与 schema v8 索引、协议仅 openai fail-closed。
- 客户端：`ModelRouter.Resolve` 的显式 route/auth 类别隔离（不与本次保存丢字段混淆）、local 路由禁重定向/系统代理/回环校验、gateway fail-closed；代理未知 `/v1/*` fail-closed、尺寸上限、SSE 捕获有界、capture 头遮盖；本地 Host/Origin 策略、CSRF/Fetch-Metadata；凭据库 Argon2id + `cred://` 引用、token 不明文落盘、config 0600、列表脱敏；snapshot_scrub+secure_delete+VACUUM；维护共享租约/崩溃清理/迁移前 VACUUM 备份。
- 测试中已有：outbox txn 分组、push 合并/限制、chunk 分片、omitted conflict 分块拉取、done-gate 跨设备 recheck、字段级合并与校验框架——方向正确，但需覆盖到所有写路径。

---

## 4. 建议处理顺序

1. **立即修（上线前阻断级，约 1–2 周）**
   - 本地安全：A1 XSS、A2/A3 配置保存丢失、A4 未知模型回落、A6 Vision/摘要 resolver 绕过、A7 Agent 密钥下发、A8 Codex 路径猜项目、A5 gateway 按项目绑定、A10 HTTP/重定向。
   - 数据/同步：B3 done-gate/cwd、B4 cwd 写入点、B1 摘要覆盖、B8 恢复同步校验、B2 旧客户端卡死、B5/B6/B7 daemon/维护/rebind 生命周期。
   - 服务端：C1 静态 token 收敛、C2 admin history 白名单、C3/C4 chunk 授权与缓存、C5 撤权取消流、C6 超时、C7 OpenAdmin/迁移备份、C8 密钥与数据分目录。
   - 隐私：D1 范围确认与脱敏策略定稿。
2. **上线后第一轮（P2）**：B9 UTC 时间迁移、B10/B16 路径与 graph_edges、B11/B12 写路径统一与校验、B13/B14 索引/触发器修复、B17–B19 冲突/outbox/seed、C9–C20 服务端加固、O1–O6 发布/CI/运维。
3. **架构阶段（greenfield 路线）**：journal/单一 projector、A/B/C/D 数据分层+blob、协议/版本解耦、本机 Broker/短期 Agent 凭据、跨项目知识域、保留/GC、R6 管理 Web 与本地退役。

> 说明：本报告为只读静态/读码审核，未运行真实双设备/跨时区/浏览器/真实 provider/大文件 E2E；标 [需运行] 的条目（尤其 A9 gateway Host、O6 cookie、C6 大文件）建议先写最小复现测试确认再动手修。
