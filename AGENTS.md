# AIPM MCP — 会话入口（本仓库）

- 会话开始先调用 `aipm_get_briefing(level="summary")`；读完调用 `aipm_mark_consumed`。
- 查历史对话 / 其他 Agent 的意见：用 `aipm_read_discussions`（按 `source` + `cursor` 增量）
  或 `aipm_search_discussions`；**不要**直接读 `~/.codex/sessions`、`~/.claude/projects`
  或用 `sqlite3` 直查 `.pmai/data/pmai.db`。
- 查任务/决策/缺陷用 `aipm_search_context` / `aipm_list_decisions`；实质进展用
  `aipm_record_decision` / `aipm_record_bug` / `aipm_record_verification` 落账。
