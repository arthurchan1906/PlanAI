---
name: aipm-resume
description: Resume an AIPM project's existing work when the user says continue or 继续推进, asks what to do next, or hands off work from another Agent. Look up the current decision, source evidence, and task before continuing.
---

# 从 AIPM 接续项目

1. 用 `aipm_get_briefing(level="summary")` 获取当前任务、决定及工作备注。CLI 可用时，`aipmc start` 同时返回交接和可推进任务。
2. 打开相关的 `aipm_get_task`，核对生效决定、产物入口和未决问题。按话题查任务或决策用 `aipm_search_context`。按关键词查原话用 `aipm_search_discussions`，有消息 ID 时用 `aipm_read_discussions(id=…, full=true)`。
3. 根据用户最新要求和证据选出一个下一步。简报与项目文件不一致时，回读用户决定或项目指定的现行状态文件。已有任务和资料优先沿原入口接续。
4. 有实质进展时，按用户授权在原任务追加采用的证据、改变的判断、验证结果和写回路径。用户明确调整安排时，可用 `applies_to` 把确认的决定关联到任务或计划，用 `supersedes` 关联被替代的决定，用 `relates_to` 保留原话和产物入口。

检查一次即可。只有相关证据仍缺失时才扩大查询。
