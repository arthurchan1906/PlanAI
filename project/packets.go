package project

import (
	"fmt"
	"strings"

	"aipmc/ai"
	"aipmc/analyze"
	"aipmc/store"
	"aipmc/u"
)

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// StatusSnapshot returns high-level project counts for dashboard/API.
func StatusSnapshot() map[string]any {
	tasks, err := store.ListTasks("", "")
	u.LogIgnore("PACKETS", err)
	bugs, err := store.ListBugs("open", "", "", 0, 0)
	u.LogIgnore("PACKETS", err)
	inProgress := 0
	for _, t := range tasks {
		if t.Status == "in_progress" {
			inProgress++
		}
	}
	return map[string]any{
		"total_tasks":       len(tasks),
		"in_progress_tasks": inProgress,
		"open_bugs":         len(bugs),
	}
}

// InboxSummary returns new ideas awaiting review.
func InboxSummary() map[string]any {
	ideas, err := store.ListIdeas("new")
	u.LogIgnore("PACKETS", err)
	return map[string]any{
		"new_ideas": len(ideas),
		"ideas":     ideas[:minInt(10, len(ideas))],
	}
}

// NextActionPacket suggests the next CLI action for an agent.
func NextActionPacket() map[string]any {
	work, _, err := store.ReadCurrentWork("")
	return nextActionPacket(work, err)
}

func nextActionPacket(work *store.CurrentWork, err error) map[string]any {
	if err != nil {
		u.LogIgnore("PACKETS", err)
		return map[string]any{"next_action": map[string]any{
			"type": "needs_review", "reason": "请检查 .pmai/current-work.json 中的当前工作记录。",
		}}
	}
	if work != nil && len(work.SourceReview) != 0 {
		action := map[string]any{
			"type": "needs_review", "reason": "工作卡的来源需要复核。",
			"source_review": work.SourceReview, "waiting": work.Waiting,
		}
		if work.Next != nil {
			action["id"] = work.Next.TaskID
			action["action"] = work.Next.Action
			action["write_back"] = work.Next.WriteBack
		}
		return map[string]any{"next_action": action}
	}
	if work != nil && work.Next == nil {
		if len(work.Waiting) != 0 {
			return map[string]any{"next_action": map[string]any{
				"type": "waiting", "reason": "当前工作正在等待条件满足。", "waiting": work.Waiting,
			}}
		}
		// A focus-only card still leaves selection to the ordinary queue.
		work = nil
	}
	tasks, err := store.ListTasks("", "")
	u.LogIgnore("PACKETS", err)
	plans, err := store.ListPlans("", "active")
	u.LogIgnore("PACKETS", err)
	activePlan := make(map[string]bool, len(plans))
	for _, plan := range plans {
		activePlan[u.Str(plan["id"])] = true
	}
	reviewReason := "工作卡引用的下一步任务不存在。"
	for _, t := range tasks {
		if work != nil && work.Next.TaskID != t.ID {
			continue
		}
		if t.Status != "in_progress" && t.Status != "todo" {
			reviewReason = "当前任务状态为 " + t.Status + "，请核对是否仍可推进。"
			continue
		}
		if !activePlan[t.PlanID] {
			reviewReason = "当前任务所属计划尚未处于 active 状态。"
			continue
		}
		blocked, err := store.HasUnresolvedTaskDependencies(t.ID)
		if err != nil {
			u.LogIgnore("PACKETS", err)
			reviewReason = "当前任务的依赖无法核对。"
			continue
		}
		if blocked {
			reviewReason = "当前任务仍有未完成的依赖。"
			continue
		}
		action := map[string]any{
			"type":    "task",
			"id":      t.ID,
			"title":   t.Title,
			"status":  t.Status,
			"plan_id": t.PlanID,
			"reason":  "活跃计划内可推进，未发现未完成的显式依赖。",
			"command": fmt.Sprintf("aipmc task show --id %s", t.ID),
		}
		if work != nil {
			action["action"] = work.Next.Action
			action["reason"] = work.Next.Reason
			action["evidence"] = work.Next.Evidence
			action["write_back"] = work.Next.WriteBack
		}
		return map[string]any{"next_action": action}
	}
	if work != nil {
		return map[string]any{"next_action": map[string]any{
			"type": "needs_review", "reason": reviewReason, "id": work.Next.TaskID,
			"write_back": work.Next.WriteBack, "waiting": work.Waiting,
		}}
	}
	return map[string]any{
		"next_action": map[string]any{
			"command": "aipmc plan list",
			"reason":  "活跃计划里没有可推进的任务。请查看计划状态和任务依赖。",
		},
	}
}

// ContextPack assembles project context for agents and web UI.
func ContextPack() map[string]any {
	tasks, err := store.ListTasks("in_progress", "")
	u.LogIgnore("PACKETS", err)
	plans, err := store.ListPlans("", "active")
	u.LogIgnore("PACKETS", err)
	docs, err := store.ListDocRecords("", "")
	u.LogIgnore("PACKETS", err)

	sotDocs := []any{}
	for _, d := range docs {
		if sot, _ := d["source_of_truth"].(bool); sot {
			sotDocs = append(sotDocs, d)
		}
	}
	report := analyze.RunFullAnalysis()
	events, err := store.GetUnconsumedEvents()
	u.LogIgnore("PACKETS", err)
	alerts := pmAlerts(events)

	return map[string]any{
		"project": map[string]any{
			"source_of_truth_docs": sotDocs[:minInt(3, len(sotDocs))],
		},
		"mainline": map[string]any{
			"in_progress_tasks": tasks[:minInt(3, len(tasks))],
			"active_plans":      plans[:minInt(3, len(plans))],
		},
		"analysis": map[string]any{
			"summary":    report.Summary,
			"orphans":    report.Orphans,
			"duplicates": report.Duplicates,
			"at_risk":    report.Progress,
		},
		"pm_alerts": alerts,
	}
}

// AgentStartPacket is the payload for `aipmc start`.
func AgentStartPacket(client *ai.Client) map[string]any {
	work, _, workErr := store.ReadCurrentWork("")
	tasks, err := store.ListTasks("in_progress", "")
	u.LogIgnore("PACKETS", err)
	plans, err := store.ListPlans("", "active")
	u.LogIgnore("PACKETS", err)
	threads, err := store.ListThreads("active")
	u.LogIgnore("PACKETS", err)
	events, err := store.GetUnconsumedEvents()
	u.LogIgnore("PACKETS", err)
	briefing, eventIDs := analyze.BuildStartBriefing(client)
	// W2-P2（8/13）：start 通道同样展示 PM 最新变更事件——surfaced 记录不能漏掉
	// 这个更高频的通道。CLI 进程无 agent 归属，标 src=cli-start（统计上保守偏低）。
	if len(eventIDs) > 0 {
		u.LogShared("BRIEFING", "events=%d ids=[%s] src=cli-start", len(eventIDs), strings.Join(eventIDs, ","))
	}

	return map[string]any{
		"role":    "ai_start",
		"message": "Use this before coding. Reuse existing PMAI tasks/plans/decisions/docs before creating new ones.",
		"rules": []string{
			"Use the current task/doc context before coding.",
			"Before adding a task, plan, decision, or doc: aipmc search \"<topic>\".",
			"If related work already exists: prefer show, update, or task note instead of creating a new record.",
		},
		"current_focus": map[string]any{
			"in_progress_tasks": tasks[:minInt(3, len(tasks))],
			"active_plans":      plans[:minInt(3, len(plans))],
			"active_threads":    threads[:minInt(3, len(threads))],
		},
		"thread_suggestions": analyze.AnalyzeThreadSuggestions(),
		"briefing":           briefing,
		"handoff":            analyze.BuildAgentBriefingForWork(work, workErr),
		"next_action":        nextActionPacket(work, workErr)["next_action"],
		"pm_alerts":          pmAlerts(events),
		"recommended_flow": []map[string]any{
			{"when": "Before coding or creating anything new", "command": "aipmc start"},
			{"when": "If the current work topic is not obvious", "command": "aipmc search \"<topic>\""},
			{"when": "If matching work already exists", "command": "aipmc next"},
			{"when": "Only after reuse checks fail", "command": "aipmc task add ...  or  aipmc plan add ..."},
		},
	}
}

func pmAlerts(events []map[string]any) []map[string]any {
	alerts := []map[string]any{}
	for _, e := range events {
		alerts = append(alerts, map[string]any{
			"type":    e["type"],
			"summary": e["summary"],
			"entity":  e["entity_type"],
		})
	}
	return alerts
}
