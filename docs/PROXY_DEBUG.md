# Proxy 调试经验总结

记录 myproxy 整合进 aipmc 过程中发现的所有 bug、修复方案和各 Agent 配置方法。

---

## 一、修复的 Bug

### 1. `parametersJsonSchema` 字段名不匹配

**现象**：Gemini CLI 工具调用全部失败，`params must have required property 'file_path'`。

**根因**：Gemini CLI SDK 发送 `"parametersJsonSchema"` 字段，proxy 的 `GeminiFuncDecl` 期望 `"parameters"`。反序列化时 `Parameters` 为 `nil`，模型收不到 schema，只能返回空参数 `{}`。

**修复**：`proxy/proxy.go` 中 `GeminiFuncDecl.Parameters` 的 JSON tag 改为 `json:"parametersJsonSchema"`。

---

### 2. `max_tokens: null` 导致 llama.cpp 400 错误

**现象**：Codex 不走 proxy profile 时，每次请求 `tokens=0`，实际是上游返回 400。

**根因**：Codex 不设置 `max_output_tokens`，proxy 透传 `null` 给 llama.cpp。llama.cpp 拒绝 `max_tokens: null`，返回 `"type must be number, but is null"`。

**修复**：`proxy/responses.go` 在 `responsesToChat()` 中，如果 `MaxOutputTokens` 为 nil，默认设为 4096。`proxy/proxy.go` Gemini 翻译同理。

---

### 3. `/v1/models` 返回格式不兼容 Codex

**现象**：`codex -p proxy` 启动时报 `failed to decode models response: missing field 'slug'`。

**根因**：Codex 的 `ModelInfo` 结构要求 `slug` 字段（required）。llama.cpp 返回标准 OpenAI 格式 `{object: "list", data: [{id, object, owned_by}]}`，没有 `slug`。主 config 能工作是因为有缓存，profile 是全新 provider 无缓存。

**修复**：`proxy/proxy.go` 中 `handlePassthrough` 对 `/v1/models` 做拦截，将 llama.cpp 格式转换为 Codex 兼容格式：

```json
{
  "data": [...],        // OpenAI 标准（Cursor 用）
  "models": [{           // Codex 格式
    "slug": "qwen3.5-9b",
    "display_name": "qwen3.5-9b",
    "shell_type": "local",
    "visibility": "list",
    "supported_in_api": true,
    "truncation_policy": {"mode": "tokens", "limit": 131072},
    "supports_parallel_tool_calls": true,
    "web_search_tool_type": "text"
  }]
}
```

---

### 4. `modelIDToSlug` 生成规则

llama.cpp 的模型路径如 `/Users/dazsec/llms/Qwen3.5-9B-Q4_K_M.gguf` → 取文件名去 `.gguf` → 取前两段 → 转小写 = `qwen3.5-9b`。

---

### 5. Qwen 模型 thinking 模式

**现象**：4B 和 9B 模型默认开启 thinking mode，消耗全部 token 在推理上，不输出正文。`content` 为空，`reasoning_content` 有内容。

**修复**：启动 llama-server 时加 `--reasoning off`：

```bash
llama-server -m model.gguf --port 8080 --host 127.0.0.1 --reasoning off
```

> WSL/跨机访问：把 `--host 127.0.0.1` 改为 `--host 0.0.0.0`，并在 Windows 防火墙放行该端口。WSL 内的 aipmc 会自动回退到宿主网关，详见 [WSL.md](WSL.md)。

日志确认：`init: chat template, thinking = 0`。

---

### 6. 旧 Session 历史污染

**现象**：Codex 多次 `(turn stopped)` 后重试，每次请求都带 28+ 条历史消息（含之前失败的工具调用），模型 0 输出。

**修复**：非 proxy bug。开新 session 即可解决。

---

## 二、各 Agent 接入配置

### Claude Code

```bash
export ANTHROPIC_BASE_URL=http://localhost:19530
export ANTHROPIC_AUTH_TOKEN=local
export ANTHROPIC_MODEL=gpt-4o
claude
```

注意：
- `BASE_URL` 不带 `/v1` 后缀，Claude Code 自动拼接
- `AUTH_TOKEN` 而非 `API_KEY`（第三方 provider）
- `ANTHROPIC_MODEL` 必须设，否则白名单拒绝

---

### Gemini CLI

```bash
# ~/.gemini/settings.json
{"security": {"auth": {"selectedType": "gemini-api-key"}}}

# 环境变量
export GOOGLE_GEMINI_BASE_URL=http://localhost:19530
export GEMINI_API_KEY=local
gemini -m "gpt-4o"
```

注意：
- settings.json 里 `selectedType` 优先级高于环境变量，必须改为 `"gemini-api-key"`
- 默认的 `"oauth-personal"` 会触发浏览器 OAuth 弹窗

---

### Codex CLI

`-c` 参数不可靠（TOML 值解析用 `_x_ = {raw}` hack，URL 格式会失败）。

`--oss` 不可用（强制验证 provider 存在）。

**推荐方式**：`-p` profile

```toml
# ~/.codex/proxy.config.toml
model = "gpt-4o"
model_provider = "custom"

[model_providers.custom]
name = "Local Proxy"
base_url = "http://127.0.0.1:19530/v1"
env_key_instructions = "local proxy - no key needed"
```

```bash
codex -p proxy                       # 交互模式
codex -p proxy exec "prompt"         # 非交互模式
```

注意：
- 主 `~/.codex/config.toml` 不碰
- `-m` 参数只设 model 名不切 provider

---

### DeepSeek 与 Codex 的上下文窗口

执行 `aipmc models sync-codex` 可单独刷新 `~/.codex/proxy.config.toml`，再用 `codex -p proxy` 新建会话。Web 和 `aipmc models switch` 切换 Codex 模型时也会刷新配置。已打开的会话不会自动更新窗口。

选中 `deepseek-flash`、`deepseek-v4-flash`、`deepseek-v4-flash-vision-exp` 或 `deepseek-v4-pro` 时，代理配置引用 `~/.codex/aipmc.models.json`。这些模型声明 1,048,576 token，按 95% 计算可用约 996,147 token。自动压缩沿用 Codex 默认策略。工具输出的单次截断上限为 10,000 token，和会话窗口分别计算。

若数值仍偏小，检查自定义 `model_catalog_json`、`model_context_window` 和 `model_auto_compact_token_limit`。同步命令会保留这些用户设置。通过代理聊天指令切换上游后也可用同步命令刷新客户端配置。

### Alpha Search 和 MCP 工具按需加载

运行 `aipmc models sync-codex`，启动新版 `aipmc proxy` 并新开 `aipmc codex` 会话。Flash 和 Pro 的代理配置会启用独立搜索。Codex 0.178.0 将此功能标为开发中，启动时可能提示警告。搜索与网页获取按成功请求单独收费，详见 [DeepSeek 官方集成说明](https://api-docs.deepseek.com/quick_start/agent_integrations/codex/)。要停用联网搜索，在代理配置首个表之前写入 `web_search = "disabled"` 并重新打开会话。

Codex 通过 `/v1/alpha/search` 提交查询、打开网页和页内查找。代理使用 Codex 当前模型的 Responses 路由和凭据，转到对应上游的 `/alpha/search`。请求可能包含对话上下文。代理不会给这个端点额外注入项目资料或记录请求正文。

Flash 客户端可通过 `tool_search` 发现需要的 MCP 工具。代理在 `tool_search_output` 中将命名空间展开成函数，在模型调用时还原，保留 Codex 的本地执行和审批机制。Pro 不启用延迟加载。参考 [DeepSeek 工具调用文档](https://api-docs.deepseek.com/guides/tool_calls/)。

### Claude Code 回答了上一轮问题

在一次工具调用结束时，Claude Code 可能把工具结果和新输入放进同一个 user 消息。新版代理先按当前 Claude 模型选择协议，原生 Anthropic 请求把项目背景放在顶层 system。走 Chat Completions 转换时先写入工具结果，再保留本轮用户文字。只有工具结果时，命令检测不再回读旧指令。可运行 `go test ./proxy -run 'TestClaude(Mixed|Native)Turn' -count=1` 验证。

### Computer Use 与 DeepSeek Flash

先在一个终端运行 `aipmc proxy`。在项目目录的另一个终端执行以下命令。

```shell
aipmc codex --computer-use --check
aipmc codex --computer-use
```

`--check` 只检查 Codex、桌面客户端和代理配置的路径，不启动服务或测试系统权限。若缺少代理配置，运行 `aipmc models sync-codex`。启动命令会在配置缺失时自动创建它，优先使用 `CODEX_HOME`。普通 `aipmc codex` 不额外加载桌面工具。旧的 macOS 脚本仍可调用同一入口。

- macOS 使用官方 `~/.codex/computer-use/Codex Computer Use.app` 中的 MCP 客户端。自定义 `CODEX_HOME` 时，组件也应位于该目录的 `computer-use` 下。
- Windows 使用第三方 [Windows-MCP](https://github.com/CursorTouch/Windows-MCP)。在 Windows 终端使用 `uv tool install windows-mcp` 安装支持 `serve --tools` 的版本，确保 `windows-mcp.exe` 在 PATH 中。也可以设置 `$env:AIPMC_WINDOWS_MCP = 'C:\Users\用户名\.local\bin\windows-mcp.exe'`。下载的 AIPM 程序若未改名，用 `.\aipmc-windows-amd64.exe` 替代命令中的 `aipmc`。
- WSL 使用 Linux 版 AIPM 和 Codex CLI，Windows 端安装 Windows-MCP。需启用 WSL 的 Windows 程序互操作。若 PATH 中找不到客户端，运行 `export AIPMC_WINDOWS_MCP='/mnt/c/Users/用户名/.local/bin/windows-mcp.exe'`。保持 Windows 桌面处于活动状态。

Windows 和 WSL 仅请求 Screenshot、Snapshot、Click、Type、Scroll、Move、Shortcut 七个工具。请在交互模式使用，默认逐次确认，`codex exec` 无法弹出审批。启动器不会自动安装组件或修改系统权限。

当 Codex 已经加载 Computer Use MCP 并通过 Responses 路由使用 Flash 时，AIPM 会把客户端声明的 `mcp__computer_use` 命名空间展开为普通函数，并在 JSON 或 SSE 响应中还原工具名和命名空间。只有当次请求声明的工具才会还原。此转换不会启动桌面服务，也不授予任何系统权限。

工具返回的截图和窗口文字会随下一轮请求发往模型供应商。包含该命名空间和函数结果的 Responses 透传请求会在代理检查页和可选请求抓包文件中省略正文。测试时请只打开允许模型看到的内容。

可运行 `go test ./proxy -run 'Test(ResponsesComputerUse|ComputerUse|DesktopCapture)'` 核对转换和抓包行为。这些测试使用模拟上游，无法判断桌面服务是否已获得 macOS 授权。

### Cursor

在 Settings → Models → OpenAI API 中设置：
- Base URL: `http://localhost:19530/v1`
- API Key: 任意值

直通模式，proxy 不翻译。

---

## 三、Session 恢复

各 Agent 的测试 session（hook 记录的讨论数据）清空方法：

- Gemini: 开新 session（`gemini --session-id new-uuid`）
- Codex: 开新 session（`codex -p proxy` 默认新 session）或 `codex delete <id>`
- Claude: 重启 `claude` 即新 session

---

## 四、日志位置

- proxy: `/tmp/aipmc-proxy.log`
- llama-server: stdout，`--reasoning off` 是否生效看 `init: chat template, thinking = 0`
- Gemini CLI hooks: `~/.gemini/tmp/aipmc/` 下 hook 输出
- Codex hooks: `~/.codex/hooks/` 下 hook 输出

### DeepSeek 上下文缓存

当路由后的模型名以 `deepseek-` 开头时，代理默认稳定工具列表中连续的普通函数顺序。内置工具和命名空间保留原位，含重复函数名或显式缓存边界的列表保持原顺序。

Codex 原生 Responses 请求会将 AIPM 项目上下文作为独立的 `system` 消息放在最后一条用户消息之前。项目资料更新时，之前的对话仍可作为公共前缀。新用户轮次会移动注入位置，因此上一轮的部分内容可能需要重新计算。字符串输入、缺少用户消息的常规请求沿用 `instructions` 注入。Claude 保留顶层 `system`。

用 `AIPMC_DEEPSEEK_PREFIX=0 aipmc proxy` 启动代理可关闭上述优化，便于对照。对比时固定模型和任务，查看代理页中已上报请求的缓存命中 token 数与输入 token 数之比。首次请求和切换策略后的请求可能需要重新建立缓存。

### 讨论增量读取与去重

首次调用 `aipm_read_discussions` 或 `aipm_search_discussions(last_n=...)` 后，保留文本头部的 `cursor`。后续轮询使用相同的项目、工具、筛选条件和上一次的游标，按时间读取新增记录。没有新记录时可沿用原游标。关键词搜索、整段会话和按 ID 展开全文不使用此提示。

代理默认在单次请求内折叠重复的讨论工具结果。相同 ID 的正文发生变化、按 ID 主动展开全文、用户直接引用讨论时均保留原文。只修改转发内容，不改讨论数据库。用 `AIPMC_DEDUP=0 aipmc proxy` 可关闭。

代理检查页按列表中的请求累计折叠条数和节省的字符数。同一段历史在多次请求中被折叠会多次计入。Token 按每两个字符约一个粗估，实际用量和缓存命中率以模型上报为准。
