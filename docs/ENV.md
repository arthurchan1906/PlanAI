# 环境变量参考

统计口径：仓库生产代码（`aipmc` 客户端 + `aipmc-server`）实际读取/设置、且属于本项目设计的变量；`HOME`、`WSL_DISTRO_NAME`、`CODEX_HOME`、Windows `ProgramFiles`/`LocalAppData` 等系统或第三方约定变量不计入。

- **仍在使用：14 个**（日常 8 + 可选覆盖 6）。
- **已移除：24 个**（token 5 + 本次清理的冗余/调试变量 19）。

## 日常会用（8 个）

| 变量 | 作用 | 说明 |
|------|------|------|
| `AIPMC_CREDENTIALS_PROFILE` | 选择凭据库 profile | 默认 `default`；`serve`/`daemon` 也可用 `--profile` |
| `AIPMC_MASTER_PASSWORD_FD` | 从继承的 fd 读取主密码 | 非交互自动化首选；Web 启动的 proxy 子进程即用此方式 |
| `AIPMC_MASTER_PASSWORD` | 主密码环境变量 | 脚本/systemd 兜底；交互运行会提示输入，不建议长期使用 |
| `PMAI_HOME` | 指定数据目录（env 模式） | 不指定时按当前目录向上查找 `.pmai` |
| `AIPMC_LOG=off` | 关闭共享日志文件 | 仅排查/跑测试时用 |
| `AIPMC_SERVER_DATA` | 服务端数据目录默认值 | 等价于 `--data-dir` |
| `AIPMC_SERVER_MASTER_KEY` | 加密服务端供应商密钥 | 仅 `aipmc-server secrets set` 需要；不上传、不落盘明文 |
| `AIPMC_SERVER_TRUSTED_PROXIES` | 反向代理信任列表默认值 | 等价于 `--trusted-proxies`；仅反代部署需要 |

## 可选覆盖（6 个）

| 变量 | 作用 | 备注 |
|------|------|------|
| `AIPMC_SYNC_SERVER` | `sync enable/bind --server` 默认值 | 通常直接写在 `.pmai/sync.json` 或用 `--server` |
| `AIPMC_DEVICE_ID` | 覆盖设备 ID | 默认持久化在 `~/.aipmc/device_id`；客户端与服务端共用 |
| `AIPMC_WSL_HOST` | 指定 WSL 访问 Windows 宿主的地址 | 仅 WSL2 网络场景；`auto`/`off` 可控制探测 |
| `AIPMC_WSL_HOST_FALLBACK` | `0`/`off` 关闭 WSL 宿主回退 | 仅 WSL2 网络场景 |
| `AIPMC_WINDOWS_MCP` | Windows-MCP 可执行文件路径 | 仅 Windows/WSL Codex 桌面工具 |
| `PMAI_FEEDBACK_BASE_URL` | 反馈上报地址 | 仅私有部署/测试 |

## 已移除的环境变量（24 个）

### token（5 个，不再通过环境变量传递）

| 变量 | 现在的方式 |
|------|-----------|
| `AIPMC_SYNC_TOKEN` | `aipmc sync token set` 加密存入凭据库 `aipmc-sync`；单次命令可显式 `--token` |
| `AIPMC_PROXY_TOKEN` | 固定使用 0600 文件 `~/.aipmc/proxy.token` |
| `AIPMC_SERVER_TOKEN` / `AIPMC_SERVER_TOKENS` | `aipmc-server serve --token ...`（可重复/逗号分隔） |
| `AIPMC_SERVER_TOKENS_FILE` | `aipmc-server serve --tokens-file FILE` |

### 目录别名（2 个）

`PLANAI_HOME`、`PROJECT_OS_HOME` 已删除，统一使用 `PMAI_HOME`。

### 配置文件覆盖（10 个）

| 已移除变量 | 改用 |
|-----------|------|
| `PROXY_PORT` / `PROXY_BIND_ADDR` / `UPSTREAM_URL` / `UPSTREAM_MODEL` / `ANTHROPIC_URL` | 修改 `~/.aipmc/config.json`（或 Web 设置）：`proxy_port`、`proxy_bind_addr`、`upstream_url`、`proxy_model`、`anthropic_url` |
| `AI_ENDPOINT` / `AI_EMBEDDING_ENDPOINT` / `AI_MODEL` / `AI_CHAT_MODEL` / `AI_API_KEY` | 修改项目 `.pmai/config.json`：`ai_endpoint`、`ai_embedding_endpoint`、`ai_model`、`ai_chat_model`、`ai_api_key`；模型 key 也可放在模型注册表 + 加密凭据库，由 `ReloadAI`/`SummarizerFor` 自动解析 |

### 调试 / 实验开关（7 个）

| 已移除变量 | 现状 |
|-----------|------|
| `AIPMC_INJECT` | 上下文注入始终开启，不再提供关闭开关 |
| `AIPMC_DEDUP` | 讨论去重始终开启 |
| `AIPMC_DEEPSEEK_PREFIX` | DeepSeek prefix 优化始终按模型名启用 |
| `AIPMC_CAPTURE_DIR` | 删除调试落盘功能（捕获仍在内存环形缓冲与代理检查页） |
| `AIPMC_DIAGNOSTIC_WEB` | 改用 CLI 参数 `--diagnostic-web` |
| `AIPM_DEBUG_HOOK` | 删除 hook 调试日志开关；错误仍写 stderr/诊断日志 |
| `AIPMC_FORCE_WSL` | 删除；WSL 检测只看 `WSL_DISTRO_NAME` 与内核版本（测试用内部 hook） |

> `u/env.go` 的敏感环境变量脱敏名单仍保留旧 token/AI key 变量名：代码不读取、不生效，仅用于防止用户 shell 里遗留的旧变量传给子进程/Agent。

## 使用建议

- 正常使用只需要记住：`PMAI_HOME`（可选）、`AIPMC_CREDENTIALS_PROFILE`（可选）、`AIPMC_MASTER_PASSWORD_FD`/`AIPMC_MASTER_PASSWORD`（自动化解锁）、`AIPMC_LOG=off`（可选），以及服务端部署的 `AIPMC_SERVER_DATA`、`AIPMC_SERVER_MASTER_KEY`、`AIPMC_SERVER_TRUSTED_PROXIES`。
- 其余配置请使用 Web 设置、`~/.aipmc/config.json`、`.pmai/config.json`、CLI 参数或加密凭据库，不再新增「环境变量压过配置文件」的覆盖机制。
- 新增环境变量须同步更新本表，并说明为何不能用配置文件/CLI 参数替代。
