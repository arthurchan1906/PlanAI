# 完整加密备份通道（Full Backup）

设计 §6 的「完整备份」通道：把**整库**（含只留本机的私有表：原始 `session_summaries`、日报、`canon`、`doc_records`、`inject_log` 等）在客户端本地加密后上传到 `aipmc-server` 独立目录，用于设备损坏/丢失/重装后的灾难恢复。

它与共享同步完全分离：

| | 共享同步 / 基线（已实现） | 完整备份（本通道） |
|---|---|---|
| 内容 | 23 张共享表的共享行 | 整库 `VACUUM INTO` 快照（所有表） |
| 用途 | 多设备协作、新设备 `sync bind`、rebaseline | 整机/整库灾难恢复 |
| 加密 | 无（服务器可见共享内容） | **客户端上传前加密**；服务器只存密文 + 非敏感元数据 |
| 权限 | `sync.exchange` / `sync.baseline` 等 | 仅 `backup.manage`（默认设备令牌没有） |
| 存储 | `<data-dir>/projects/<pid>/sync/` | `<data-dir>/backups/<pid>/`（独立目录） |
| 能否作为 bind/bootstrap 输入 | 是（seed/基线） | **永不**；sync 流程完全不读取该目录 |

## 安全模型

- **加密**：客户端使用恢复口令经 PBKDF2-HMAC-SHA256（200,000 次迭代，16 字节随机 salt）派生 256-bit 密钥，对快照按 1 MiB 分块做 AES-256-GCM 认证加密（每块独立 nonce；文件头与 KDF 参数作为 AAD 绑定）。格式魔数 `AIPMBK1\n`。
- **恢复口令不在服务器**：只在创建/恢复时由操作者输入（隐藏输入或 `--passphrase-file`），不写入任何配置/环境变量/命令行参数。口令丢失则备份无法恢复。
- **服务器只收密文**：服务端在上传时校验信封魔数（非加密的明文 SQLite 会被拒绝）、密文大小与 SHA-256，不保存也不解析明文数据库；元数据只有 `backup_id/project_id/format/schema_version/device_id/app_version/created_at/stored_at/size_bytes/sha256`。
- **独立鉴权与审计**：备份端点要求 `backup.manage` 动作；普通同步设备令牌（默认只有 `sync.exchange`）列表/下载/上传/删除均返回 403。上传/下载/删除写入服务端审计日志。
- **隔离恢复**：`aipmc backup restore` 先下载到临时目录、在隔离目录解密并做 `PRAGMA integrity_check` + schema 校验，再安装到目标路径（默认拒绝覆盖；`--force` 会先把旧库及 `-wal/-shm` 归档为 `*.before-restore-<ts>`）。覆盖已存在的库前会获取该项目的 daemon/enable 同步锁与数据库 maintenance 锁，并拒绝仍有活跃连接/非空 WAL 的目标，防止替换运行中的库造成脑裂或损坏；`--to` 为任意普通路径时只加 maintenance 锁。恢复出的文件不会自动进入 sync bind/bootstrap，需由操作者决定是否停进程后替换。

## 准备：专用维护令牌

默认 `aipmc-server device add` 只授予 `sync.exchange`，无法访问完整备份。为备份单独创建一个只带 `backup.manage` 的设备（推荐，与日常同步令牌分开）：

```sh
aipmc-server device add --name backup-client --projects <project_id> --actions backup.manage
# 输出一次性 token；保存到加密凭据库（独立于 sync token 的 key）：
aipmc key set aipmc-backup <token>
```

也可每次显式 `--token <token>`；未设置 `aipmc-backup` 时会回退使用同步令牌（仅当该设备同时被授予 `backup.manage` 时可用）。服务端静态管理员 token 同样可调用备份端点。

## 使用

```sh
# 创建并上传加密的完整备份（交互输入恢复口令；自动化可用 --passphrase-file）
aipmc backup create --server https://sync.example.com --project-id prj_xxx

# 列出备份（非敏感元数据）
aipmc backup list --server https://sync.example.com --project-id prj_xxx

# 恢复到隔离目标（文件路径，或已存在/以 / 结尾的目录 → 写入 <dir>/pmai.db）
aipmc backup restore --backup-id bkp_xxx --to /tmp/restore-check/pmai.db
# 校验通过后如需替换已有库：加 --force（旧库归档为 *.before-restore-<ts>）

# 删除
aipmc backup delete --backup-id bkp_xxx --yes
```

- `--server` / `--project-id` 缺省时取当前项目 `.pmai/sync.json`；`--token` 缺省时取凭据库 `aipmc-backup`，再回退同步 token。凭据库已存在但当前进程未解锁时，交互终端会提示一次主密码（自动化可设 `AIPMC_MASTER_PASSWORD`）；非交互且未解锁会明确报凭据库已锁定，而不是误报缺少 `--token`。
- `backup create` 默认对当前项目库做快照；可用 `--db <path>` 指定其他 SQLite 文件。
- 自动化示例（恢复口令放 0600 临时文件）：

```sh
umask 077
printf '%s' '<恢复口令>' > /tmp/aipmc-pass.txt   # 不要把口令放进环境变量或 shell history
aipmc backup create --passphrase-file /tmp/aipmc-pass.txt
aipmc backup restore --backup-id bkp_xxx --to /tmp/restore/pmai.db --passphrase-file /tmp/aipmc-pass.txt
rm -f /tmp/aipmc-pass.txt
```

## 服务端接口

所有端点要求 `Authorization: Bearer <token>`，设备令牌需对路径中的项目拥有 `backup.manage` 动作：

| 方法与路径 | 作用 |
|---|---|
| `POST /device/v1/projects/{id}/backups` | multipart（`meta` JSON 在前，`file` 密文在后）上传；201 返回 `BackupRecord` |
| `GET /device/v1/projects/{id}/backups` | 列出该项目备份元数据 `{project_id, backups:[...]}` |
| `GET /device/v1/projects/{id}/backups/{backup_id}` | 下载密文（`X-Backup-ID` / `X-Backup-SHA256` 响应头） |
| `DELETE /device/v1/projects/{id}/backups/{backup_id}` | 删除密文与元数据 |

存储布局：`<data-dir>/backups/<project_id>/<backup_id>.aipmbackup`（0600）与 `<backup_id>.json`（0600）。

## 边界与限制

- 备份是整库快照，**包含**本机私有数据与同步内部表（`_aipmc_*`），不要上传到不可信服务器；服务器侧请保护 `data-dir` 与原件同等级别（密文本身已加密，但元数据/删除可用性仍需保护）。
- 恢复口令无法找回；没有口令时服务器密文不可读。
- 本通道不做自动保留期/清理，备份数量与容量由管理员通过 `list/delete` 管理。
- 备份是创建时的整库快照：共享同步里的硬删除（`discussion_log`/`task_notes`/`shared_session_summaries`/`idea_comments`/`daily_notes`）会清除服务端同步状态与基线，但**不会追溯修改已上传的备份密文**；如需彻底删除历史副本，请管理员按保留期 `aipmc backup delete`。其他设备在同步前创建的本地备份也可能仍含旧数据。
- `sync audit`、共享基线、`sync bind/bootstrap` 均不读取备份；备份也不参与冲突合并。
