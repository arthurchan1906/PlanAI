package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"aipmc/cli"
	pmdb "aipmc/db"
	"aipmc/store"
)

// dispatchMetrics implements `aipmc metrics` — a read-only, point-in-time
// check of EVALUATION.md targets. No JSON snapshots, no time series, no diff:
// v1 is just "how do we stand right now against the documented targets".
// DB-class metrics reflect the current project (cwd .pmai); log-class metrics
// cover the global proxy log (~/.aipmc/logs/aipmc.log) which has no project
// field yet (documented limitation, v2 adds it). 8/14 起日志按 20MB 自动归档
// （保留 7 份），log-class 指标只扫当前文件；历史窗口请用 aipmc.log.* 归档复核。
func dispatchMetrics(args *cli.Args) {
	window := args.Str("window", "") // optional: "24h" for log-class metrics only
	// commit 三件套窗口：默认只看修复后数据（StoreGitCommit 97ce814 起），
	// 避免历史污染（ED 547 空 hash、aipmc 历史孤儿）淹没告警信号。
	// --since all 看全表（存量状态）；--since 2026-08-01 自定义窗口。
	since := args.Str("since", "2026-08-07T14:00:00")
	// F1/F4/E5 DB 类窗口（W3 8/13）：--since 仅作用于验收/诊断/行为类行（D2 events、
	// H2 rel_path、E5 update_status 显式率），
	// 其他 DB 行保持全表=机制健康现状——不静默改变已有指标语义。
	dbSince := ""
	var dbSinceArgs []any
	if since != "" && since != "all" {
		dbSince = " AND created_at >= ?"
		dbSinceArgs = []any{since}
	}
	// --window 生效于日志类指标：解析为截止时间，扫描时跳过更早的行。
	// DB 类指标仅 F1/F4 支持窗口回算（见上），其余行始终为当前全表值。
	// 8/28：日志类 --since——用户显式传绝对时间（且未给 --window）时，把 since
	// 作为日志扫描下界，实现「从重启时刻起算」的精确窗口（E 线 8/29 复测前置）。
	var cutoff time.Time
	var hasCutoff bool
	if window != "" {
		d, err := time.ParseDuration(window)
		if err != nil {
			fmt.Printf("⚠ 无效 --window %q（示例: 24h、72h）— 忽略窗口\n", window)
		} else {
			cutoff = time.Now().Add(-d)
			hasCutoff = true
		}
	} else if args.Get("since") != "" && since != "all" {
		if t, ok := parseAbsoluteSince(since); ok {
			cutoff = t
			hasCutoff = true
		} else {
			fmt.Printf("⚠ --since %q 无法解析为绝对时间，日志窗口不生效（示例: 2026-08-28T13:01:00）\n", since)
		}
	}
	// --baseline: M0 捕获层完整性对账（独立命令，不走常规指标清单）。
	if args.Bool("baseline") {
		runBaseline(args)
		return
	}
	// --behavior: B11 三维度行为基线（历史检索意识/计划性/盲试检测）一次性报告。
	if args.Bool("behavior") {
		runBehaviorBaseline(args)
		return
	}
	fmt.Println("AIPM 评估指标 — 目标值来自 docs/EVALUATION.md")
	fmt.Println("DB 类指标: 当前项目 point-in-time；日志类指标: ~/.aipmc/logs/aipmc.log（serve 行带 project= 标签，proxy/hook 行无；已按 20MB 归档，只扫当前文件）")
	fmt.Printf("窗口: since=%s（--since all 看全表；F1/F4/E5 验收/诊断/行为行随窗口，其余 DB 行保持全表=机制健康现状）\n", since)
	if hasCutoff && window != "" {
		fmt.Printf("日志窗口: %s（截止 %s）\n", window, cutoff.Format("2006-01-02 15:04:05"))
	} else if hasCutoff {
		fmt.Printf("日志窗口: 从 %s 起（绝对 since）\n", cutoff.Format("2006-01-02 15:04:05"))
	}
	fmt.Println()

	// ── DB class (current project) ──
	db, err := pmdb.Open()
	if err == nil {
		total, withL2, err := summaryCoverageStats(db)
		if err != nil {
			fmt.Printf("⚠ summary_coverage 查询失败: %v\n", err)
		}
		nested, mdBlock, err := l2NestedStats(db)
		if err != nil {
			fmt.Printf("⚠ l2_nested 查询失败: %v\n", err)
		}
		ev, err := collectEventStats(db, since)
		if err != nil {
			fmt.Printf("⚠ event 统计查询失败: %v\n", err)
			ev = &eventStats{}
		}
		// H2 metadata 健康（8/10 T2）：空串（对话消息本应空）与非法 JSON 分开统计；
		// valid_rate 分母排除空串——口径固定，防止与 tool role 缺失混为一谈。
		var dlTotal, dlValid, dlEmpty, dlInvalid int
		db.QueryRow("SELECT COUNT(*), COALESCE(SUM(CASE WHEN metadata!='' AND json_valid(metadata) THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN metadata='' THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN metadata!='' AND json_valid(metadata)=0 THEN 1 ELSE 0 END),0) FROM discussion_log").Scan(&dlTotal, &dlValid, &dlEmpty, &dlInvalid)
		// H2 rel_path 覆盖率（T3b+T4 闭环验收锚点，M1 8/13 修正口径）：
		// filetools = 结构化文件操作（claude type∈edit/new_file/read/write；
		// codex tool_name∈apply_patch/Write/Read），锚点 claude≥90%；
		// bash = 高置信模式才写 rel_path（git add/cat/wc/find...），锚点=参考
		// （决策 19 接受漏检）。分母若含 bash 则 90% 物理不可达（ED bash 48%）。
		var (
			ftClaudeTotal, ftClaudeHit, ftCodexTotal, ftCodexHit int
			bsClaudeTotal, bsClaudeHit, bsCodexTotal, bsCodexHit int
		)
		// H2 窗口（W3）：rel_path 验收随 --since（部署后数据），避免存量稀释假象。
		// F4 口径（W3 配套，8/13）：filetools 分母只计「项目内文件操作」——项目外路径
		// （/tmp、~/.claude/plans、其他项目）ToRelPath 按设计返回空，永远不可能有 rel_path，
		// 计入分母会虚假稀释 90% 锚点（ED 实测缺失 5/50 全为项目外）。bash 行保持原口径（参考）。
		dbPath, _ := pmdb.FindPath()
		projRoot := ""
		if strings.HasSuffix(dbPath, string(filepath.Separator)+".pmai"+string(filepath.Separator)+"data"+string(filepath.Separator)+"pmai.db") {
			projRoot = filepath.Dir(filepath.Dir(filepath.Dir(dbPath)))
		}
		ftCond := ""
		var ftArgs []any
		if projRoot != "" {
			ftCond = " AND (instr(json_extract(metadata,'$.file_path'), ? || '/') = 1 OR json_extract(metadata,'$.file_path') = ?)"
			ftArgs = []any{projRoot, projRoot}
		}
		h2Cond := " WHERE metadata != '' AND json_valid(metadata)"
		var h2Args []any
		if dbSince != "" {
			h2Cond += dbSince
			h2Args = dbSinceArgs
		}
		// 占位符顺序：SELECT 内 filetools 4 组条件（每组 2 个 ?）先于 WHERE 的 ?。
		ftArgs4 := append(append(append(append([]any{}, ftArgs...), ftArgs...), ftArgs...), ftArgs...)
		h2QueryArgs := append(ftArgs4, h2Args...)
		h2SQL := fmt.Sprintf(`SELECT
			COALESCE(SUM(CASE WHEN source='claude-code' AND json_extract(metadata,'$.type') IN ('edit','new_file','read','write')%s THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN source='claude-code' AND json_extract(metadata,'$.type') IN ('edit','new_file','read','write')%s AND (json_extract(metadata,'$.rel_path') != '' OR EXISTS (SELECT 1 FROM json_each(metadata,'$.rel_paths'))) THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN source='codex-cli' AND json_extract(metadata,'$.tool_name') IN ('apply_patch','Write','Read')%s THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN source='codex-cli' AND json_extract(metadata,'$.tool_name') IN ('apply_patch','Write','Read')%s AND (json_extract(metadata,'$.rel_path') != '' OR EXISTS (SELECT 1 FROM json_each(metadata,'$.rel_paths'))) THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN source='claude-code' AND json_extract(metadata,'$.type')='bash' THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN source='claude-code' AND json_extract(metadata,'$.type')='bash' AND json_extract(metadata,'$.rel_path') != '' THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN source='codex-cli' AND json_extract(metadata,'$.tool_name')='Bash' THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN source='codex-cli' AND json_extract(metadata,'$.tool_name')='Bash' AND json_extract(metadata,'$.rel_path') != '' THEN 1 ELSE 0 END),0)
			FROM discussion_log`, ftCond, ftCond, ftCond, ftCond) + h2Cond
		db.QueryRow(h2SQL, h2QueryArgs...).
			Scan(&ftClaudeTotal, &ftClaudeHit, &ftCodexTotal, &ftCodexHit,
				&bsClaudeTotal, &bsClaudeHit, &bsCodexTotal, &bsCodexHit)
		var cTotal, cOrphan, cHashOk, cHashDupRows, cMultiTaskGroups int
		// M3: one commits row per commit_hash, so any duplicate-hash group is a
		// genuine hash_uniqueness violation (should be 0 after canonical
		// migration). Multi-task references live in commit_tasks as a legitimate
		// many-to-many relation and are counted separately without warning.
		const dupRowsSQL = "SELECT COALESCE(SUM(1),0) FROM commits c WHERE c.commit_hash IS NOT NULL AND c.commit_hash != '' %s AND EXISTS (SELECT 1 FROM commits c2 WHERE c2.commit_hash=c.commit_hash AND c2.id<>c.id)"
		const multiTaskSQL = "SELECT COUNT(*) FROM (SELECT c.id FROM commits c JOIN commit_tasks ct ON ct.commit_id=c.id WHERE c.commit_hash IS NOT NULL AND c.commit_hash != '' %s GROUP BY c.id HAVING COUNT(*) > 1)"
		if since != "" && since != "all" {
			db.QueryRow(`SELECT COUNT(*),
 COALESCE(SUM(CASE WHEN NOT EXISTS (SELECT 1 FROM commit_tasks ct WHERE ct.commit_id=commits.id) THEN 1 ELSE 0 END),0),
 COALESCE(SUM(CASE WHEN commit_hash IS NOT NULL AND commit_hash != '' THEN 1 ELSE 0 END),0)
 FROM commits WHERE created_at >= ?`, since).Scan(&cTotal, &cOrphan, &cHashOk)
			db.QueryRow(fmt.Sprintf(dupRowsSQL, "AND c.created_at >= ?"), since).Scan(&cHashDupRows)
			db.QueryRow(fmt.Sprintf(multiTaskSQL, "AND c.created_at >= ?"), since).Scan(&cMultiTaskGroups)
		} else {
			db.QueryRow(`SELECT COUNT(*),
 COALESCE(SUM(CASE WHEN NOT EXISTS (SELECT 1 FROM commit_tasks ct WHERE ct.commit_id=commits.id) THEN 1 ELSE 0 END),0),
 COALESCE(SUM(CASE WHEN commit_hash IS NOT NULL AND commit_hash != '' THEN 1 ELSE 0 END),0)
 FROM commits`).Scan(&cTotal, &cOrphan, &cHashOk)
			db.QueryRow(fmt.Sprintf(dupRowsSQL, "")).Scan(&cHashDupRows)
			db.QueryRow(fmt.Sprintf(multiTaskSQL, "")).Scan(&cMultiTaskGroups)
		}
		// D3 workflow_score：启发式规则分（100 起扣，非 AI 质量评估）— 覆盖率标注分母。
		var wfTotal, wfScored, wfSum int
		db.QueryRow("SELECT COUNT(*), COALESCE(SUM(CASE WHEN quality_score > 0 THEN 1 ELSE 0 END),0) FROM session_summaries").Scan(&wfTotal, &wfScored)
		db.QueryRow("SELECT COALESCE(SUM(quality_score),0) FROM session_summaries WHERE quality_score > 0").Scan(&wfSum)
		// D4 task_completion_rate：done / 活跃任务（不含 deleted）。
		var taskDone, taskTotal int
		db.QueryRow("SELECT COALESCE(SUM(CASE WHEN status='done' THEN 1 ELSE 0 END),0), COUNT(*) FROM tasks WHERE status IN ('done','todo','in_progress','blocked','paused')").Scan(&taskDone, &taskTotal)
		// workflow_score 按 agent（启发式规则分，非 AI 质量评估）
		wfByAgent := map[string][2]int{}
		if wfRows, err := db.Query("SELECT COALESCE(source,''), quality_score FROM session_summaries WHERE quality_score > 0"); err == nil {
			for wfRows.Next() {
				var src string
				var sc int
				if err := wfRows.Scan(&src, &sc); err == nil {
					v := wfByAgent[src]
					v[0] += sc
					v[1]++
					wfByAgent[src] = v
				}
			}
			wfRows.Close()
		}
		db.Close()

		fmt.Println("── [DB 当前项目] ──")
		l2 := 0.0
		if total > 0 {
			l2 = float64(withL2) / float64(total)
		}
		dup := 0.0
		if ev.total > 0 {
			dup = 1.0 - float64(ev.unique)/float64(ev.total)
		}
		// B1 改名 summary_coverage（8/27 口径统一，8/26 讨论总结动作 2）：
		// 原名 l2_coverage 与「L2 确认器」（P1b LLM 判定器）共用「L2」造成
		// 命名歧义（40.1% vs 52.8% 打架一部分源于此）。本指标实为 session_summaries
		// 摘要覆盖率（理解层产物覆盖），非 EVAL L2 语义覆盖——改名消歧。
		printRow("B1  summary_coverage", pct(l2)+fmt.Sprintf(" (%d/%d sessions)", withL2, total), "≥85%", l2 >= 0.85)
		printRow("B2  l2_nested_goal", fmt.Sprint(nested), "=0", nested == 0)
		printRow("B2  l2_md_block", fmt.Sprint(mdBlock), "=0", mdBlock == 0)
		printRow("B6  event_dup_rate", pct(dup), "<10%", dup < 0.10)
		printRow("D2  event_processed_rate(可行动)", pct(ev.actionRate)+fmt.Sprintf(" (%d/%d)", ev.actionProc, ev.action), "≥40%", ev.actionRate >= 0.40)
		fmt.Printf("F1  事件→动作漏斗: 免处理=%d 可行动=%d 已处理=%d (%.1f%%)\n", ev.free, ev.action, ev.actionProc, ev.actionRate*100)
		if len(ev.actionDist) > 0 {
			fmt.Printf("     可行动处理分布: %s\n", strings.Join(ev.actionDist, " · "))
		}
		wfAvg := 0.0
		if wfScored > 0 {
			wfAvg = float64(wfSum) / float64(wfScored)
		}
		taskRate := 0.0
		if taskTotal > 0 {
			taskRate = float64(taskDone) / float64(taskTotal)
		}
		printRow("E6  workflow_score", fmt.Sprintf("%.1f (覆盖 %d/%d)", wfAvg, wfScored, wfTotal), "≥60", wfAvg >= 60)
		// 按 agent 拆分：反映工作流规范性差异（MCP 绕过/hook 缺失/SQL 直查扣分），非 AI 质量。
		if len(wfByAgent) > 0 {
			agents := make([]string, 0, len(wfByAgent))
			for a := range wfByAgent {
				agents = append(agents, a)
			}
			sort.Slice(agents, func(i, j int) bool {
				return float64(wfByAgent[agents[i]][0])/float64(wfByAgent[agents[i]][1]) > float64(wfByAgent[agents[j]][0])/float64(wfByAgent[agents[j]][1])
			})
			fmt.Print("E6  workflow_score 按agent:")
			for _, a := range agents {
				v := wfByAgent[a]
				if a == "" {
					a = "unknown"
				}
				fmt.Printf(" %s=%.1f(n=%d)", a, float64(v[0])/float64(v[1]), v[1])
			}
			fmt.Println()
		}
		printRow("E7  task_completion_rate", pct(taskRate)+" ("+fmt.Sprint(taskDone)+"/"+fmt.Sprint(taskTotal)+")", ">80%", taskRate > 0.80)
		// commit 三件套：任一标红 = 采集管道异常（任务关联 / 来源可追踪 / 去重正确性）。
		orphanRate, hashTrace, hashDup := 0.0, 0.0, 0.0
		if cTotal > 0 {
			orphanRate = float64(cOrphan) / float64(cTotal)
			hashTrace = float64(cHashOk) / float64(cTotal)
		}
		if cHashOk > 0 {
			hashDup = float64(cHashDupRows) / float64(cHashOk)
		}
		fmt.Println("P0  commit 三件套（采集管道完整性）")
		printRow("     orphan_rate", pct(orphanRate)+" ("+fmt.Sprint(cOrphan)+"/"+fmt.Sprint(cTotal)+")", "<10%", orphanRate < 0.10)
		printRow("     hash_traceability", pct(hashTrace)+" ("+fmt.Sprint(cHashOk)+"/"+fmt.Sprint(cTotal)+")", ">90%", hashTrace > 0.90)
		printRow("     hash_uniqueness", pct(hashDup)+" ("+fmt.Sprint(cHashDupRows)+"行/"+fmt.Sprint(cHashOk)+")", "=0", hashDup == 0)
		fmt.Printf("      hash 多task引用: %d 组（同 commit 多 task 关联，合法 relates_to，不告警）\n", cMultiTaskGroups)
		// H2 metadata 健康（8/10 T2）：valid_rate 分母排除空串（对话消息本应空）；
		// invalid = 非空但非合法 JSON，必须为 0。
		dlNonEmpty := dlTotal - dlEmpty
		dlValidRate := 0.0
		if dlNonEmpty > 0 {
			dlValidRate = float64(dlValid) / float64(dlNonEmpty)
		}
		printRow("H2  metadata_health", fmt.Sprintf("valid=%s (%d/%d) empty=%d invalid=%d", pct(dlValidRate), dlValid, dlNonEmpty, dlEmpty, dlInvalid), "valid≥99.5% invalid=0", dlInvalid == 0 && dlValidRate >= 0.995)
		ftClaudeRate, ftCodexRate := 0.0, 0.0
		if ftClaudeTotal > 0 {
			ftClaudeRate = float64(ftClaudeHit) / float64(ftClaudeTotal)
		}
		if ftCodexTotal > 0 {
			ftCodexRate = float64(ftCodexHit) / float64(ftCodexTotal)
		}
		printRow("H2  rel_path_coverage(filetools)", fmt.Sprintf("claude=%s (%d/%d) codex=%s (%d/%d)", pct(ftClaudeRate), ftClaudeHit, ftClaudeTotal, pct(ftCodexRate), ftCodexHit, ftCodexTotal), "claude≥90% codex按决策19", ftClaudeTotal == 0 || ftClaudeRate >= 0.90)
		bsClaudeRate, bsCodexRate := 0.0, 0.0
		if bsClaudeTotal > 0 {
			bsClaudeRate = float64(bsClaudeHit) / float64(bsClaudeTotal)
		}
		if bsCodexTotal > 0 {
			bsCodexRate = float64(bsCodexHit) / float64(bsCodexTotal)
		}
		printRow("H2  rel_path_coverage(bash)", fmt.Sprintf("claude=%s (%d/%d) codex=%s (%d/%d)", pct(bsClaudeRate), bsClaudeHit, bsClaudeTotal, pct(bsCodexRate), bsCodexHit, bsCodexTotal), "参考（高置信才写）", true)
		fmt.Println()
	} else {
		fmt.Printf("⚠ 当前项目无 pmai.db（%v）— 跳过 DB 类指标\n\n", err)
	}

	// ── Behavior baseline (B12): surface the 3-dimension + peer-awareness behavior
	// metrics into the regular metrics panel. Follows --since (default since→now) and,
	// if given, --until to align with the --behavior one-shot window; the label always
	// shows the exact bound (e.g. since→now) so it can't be conflated with a bounded
	// --behavior run (Claude 4th-wave review).
	fmt.Println("── [行为基线 B12] ──")
	bhSince := ""
	if since != "" && since != "all" {
		bhSince = since
	}
	bhUntil := args.Str("until", "")
	if brep, err := behaviorReport(bhSince, bhUntil); err == nil {
		printBehaviorPanel(brep, windowLabel(bhSince, bhUntil))
	} else {
		fmt.Printf("  行为基线不可用: %v\n", err)
	}
	fmt.Println()

	// ── Log class (global proxy log) ──
	logPath := filepath.Join(os.Getenv("HOME"), ".aipmc", "logs", "aipmc.log")
	f, err := os.Open(logPath)
	if err != nil {
		fmt.Printf("⚠ 无法读取日志 %s: %v\n", logPath, err)
		return
	}
	defer f.Close()

	type llm struct {
		calls, inTok, outTok, cacheInput, cacheHit, cacheCreate, injectedY, injectedN int
		latSum                                                                        float64
		latMax                                                                        float64
	}
	byAgent := map[string]*llm{}
	var agentHookErr, postCommitErr, faOK, faErr int
	var injOK, injGuidelines, injSame, injNoSum int
	// C3 专用计数（口径见 suppressedRate）：分母只含实际注入，且限定 8/18 语义修订后。
	var c3Injections, c3SupChar, c3PreEra int
	var latestItems, latestTotal int
	latestAt := ""
	haveLatest := false
	var mcpTotal, mcpErr int
	mcpByTool := map[string]int{}
	mcpByAgent := map[string]int{}
	mcpErrReason := map[string]int{}
	var pipeL3, pipeReconDone, pipeReconErr, reviewErr int
	var dgTotal, dgPass, dgReject int
	dgReason := map[string]int{}
	oldFmtLines := 0

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	llmLines := 0
	for sc.Scan() {
		line := sc.Text()
		if hasCutoff {
			ts, hasDate, ok := parseLogTimestamp(line)
			if !ok || !hasDate {
				if ok {
					// 旧格式 [HH:MM:SS] 无日期，无法定位到具体日期，窗口下保守跳过。
					oldFmtLines++
				}
				continue
			}
			if ts.Before(cutoff) {
				continue
			}
		}
		switch {
		case strings.Contains(line, "[LLM]"):
			llmLines++
			fields := parseKVFields(line)
			agName := fields["agent"]
			if agName == "" || fields["in_tok"] == "" || fields["out_tok"] == "" {
				continue
			}
			ag := byAgent[agName]
			if ag == nil {
				ag = &llm{}
				byAgent[agName] = ag
			}
			ag.calls++
			ag.inTok += atoi(fields["in_tok"])
			ag.outTok += atoi(fields["out_tok"])
			// 字段名兼容：anthropic 路径打 cache_hit=/cache_create=，
			// responses 路径打 n_hit=/n_create=——统一归一化，字段名变更不破坏指标。
			if v := fields["cache_hit"]; v != "" {
				ag.cacheHit += atoi(v)
				ag.cacheInput += atoi(fields["in_tok"])
			} else if v := fields["n_hit"]; v != "" {
				ag.cacheHit += atoi(v)
				ag.cacheInput += atoi(fields["in_tok"])
			}
			if v := fields["cache_create"]; v != "" {
				ag.cacheCreate += atoi(v)
			} else if v := fields["n_create"]; v != "" {
				ag.cacheCreate += atoi(v)
			}
			if fields["injected"] == "Y" {
				ag.injectedY++
			} else {
				ag.injectedN++
			}
			if v := fields["lat"]; v != "" {
				lat := atof(strings.TrimSuffix(v, "s"))
				ag.latSum += lat
				if lat > ag.latMax {
					ag.latMax = lat
				}
			}
		case strings.Contains(line, "[HOOK]"):
			if strings.Contains(line, "hook=post-commit") {
				if strings.Contains(line, "status=ERR") {
					postCommitErr++
				}
			} else if strings.Contains(line, "json_parse_err") || strings.Contains(line, "panic") || strings.Contains(line, "FAILED") {
				agentHookErr++
			}
		case strings.Contains(line, "file_assoc"):
			if strings.Contains(line, "body_parse=err") {
				faErr++
			} else if strings.Contains(line, "file_assoc files=") {
				faOK++
			}
		case strings.Contains(line, "[INJECT] skip"):
			if strings.Contains(line, "reason=same_content") {
				injSame++
			} else if strings.Contains(line, "reason=no_summary_data") {
				injNoSum++
			}
		case strings.Contains(line, "[INJECT] inject "):
			// 仅 guidelines_only 行带 "inject " 前缀（source=guidelines_only）。
			injGuidelines++
			if inC3Era(line) {
				c3Injections++
			}
		case strings.Contains(line, "[INJECT] agent="):
			// 正常注入行：agent=... goals=...（无 "inject " 前缀）。
			injOK++
			if inC3Era(line) {
				c3Injections++
			}
		case strings.Contains(line, "suppressed="):
			if strings.Contains(line, "reason=char_limit") {
				// C3 只统计 8/18 起的行：更早的旧实现把未注入请求（same_content/
				// cooldown）的抑制也计入，与现口径同池会虚高（8/14 归档实测 >100%）。
				if inC3Era(line) {
					c3SupChar++
				} else {
					c3PreEra++
				}
			}
		case strings.Contains(line, "[MCP-ERR]"):
			// 错误已由 [MCP] status=ERR 计数（避免双计），此处统计 reason 分类分布
			// （8/12 起 recordMCPError 输出 reason=business_reject|idempotent|system_fault）。
			mcpErrReason[parseField(line, "reason=")]++
		case strings.Contains(line, "[MCP]"):
			fields := parseKVFields(line)
			if tool := fields["tool"]; tool != "" {
				mcpTotal++
				mcpByTool[tool]++
				if fields["status"] == "ERR" {
					mcpErr++
				}
				if src := fields["src"]; src != "" && src != "-" {
					// 决策 43：历史旧行 src=codex-mcp-client（8/7 归一化前）并入 codex-cli，
					// 避免按 agent 统计分裂。
					if strings.EqualFold(src, "codex-mcp-client") {
						src = "codex-cli"
					}
					mcpByAgent[src]++
				}
			}
		case strings.Contains(line, "[PIPELINE]"):
			if strings.Contains(line, "L3 session=") {
				pipeL3++
			} else if strings.Contains(line, "reconcile done") {
				pipeReconDone++
			} else if strings.Contains(line, "reconcile error") {
				pipeReconErr++
			} else if strings.Contains(line, "review error") {
				reviewErr++
			}
		case strings.Contains(line, "[DONE-GATE]"):
			dgTotal++
			if strings.Contains(line, " pass ") {
				dgPass++
			} else if strings.Contains(line, " reject ") {
				dgReject++
				if r := parseField(line, "reason="); r != "" {
					dgReason[r]++
				}
			}
		case strings.Contains(line, "emerge_events total="):
			haveLatest = true
			latestTotal = parseFieldInt(line, "total=")
			latestItems = parseFieldInt(line, "items=")
			if len(line) >= 2 && line[0] == '[' {
				if end := strings.Index(line, "]"); end > 0 {
					latestAt = line[1:end]
				}
			}
		}
	}

	fmt.Println("── [日志全局] ──")
	if hasCutoff && oldFmtLines > 0 {
		fmt.Printf("  ⚠ 跳过旧格式（无日期）日志 %d 条 — --window 只对 8/12 起带日期行生效\n", oldFmtLines)
	}
	inj := 0
	injTot := 0
	for _, a := range byAgent {
		inj += a.injectedY
		injTot += a.injectedY + a.injectedN
	}
	injRate := 0.0
	if injTot > 0 {
		injRate = float64(inj) / float64(injTot)
	}
	faRate := 0.0
	if faOK+faErr > 0 {
		faRate = float64(faOK) / float64(faOK+faErr)
	}
	supRate := suppressedRate(c3SupChar, c3Injections)
	// B8: agent hook 调用总量不可测（无成功埋点），仅能统计错误计数。
	printRow("B8  hook_error(agent)", fmt.Sprint(agentHookErr)+" 次", "计数", agentHookErr == 0)
	printRow("B8  hook_error(post-commit)", fmt.Sprint(postCommitErr)+" 次", "计数", postCommitErr == 0)
	// C1 双口径：inject_rate=实际注入请求占比（same_content 去重跳过是设计行为，
	// 非失败）；inject_coverage=有数据可注时的覆盖（注入 + 去重 / 排除 no_summary）。
	printRow("C1  inject_rate", pct(injRate), "参考", true)
	covRate, _ := injectCoverage(injOK, injGuidelines, injSame, injNoSum)
	printRow("C1  inject_coverage", pct(covRate)+fmt.Sprintf(" (注入%d+去重%d)", injOK+injGuidelines, injSame), "≥80%", covRate >= 0.80)
	printRow("C2  file_parse_ok_rate", pct(faRate), "≥90%", faRate >= 0.90)
	c3Val := fmt.Sprintf("%d/%d", c3SupChar, c3Injections) + " 次"
	if c3PreEra > 0 {
		c3Val += fmt.Sprintf("(忽略8/18前%d行)", c3PreEra)
	}
	printRow("C3  suppressed(char_limit)", c3Val, "<30%", supRate < 0.30)
	aiVal, aiOk := "无日志", false
	if haveLatest {
		aiVal = fmt.Sprintf("%d/%d", latestItems, latestTotal)
		if latestAt != "" {
			aiVal += " @" + latestAt
		}
		aiOk = latestItems <= 10
	}
	printRow("C3  action_items(最新emerge)", aiVal, "≤10", aiOk)
	// MCP 指标：结构化 [MCP] 日志（tool=/status=），总量不依赖 src=（serve 重启前旧行无 src）。
	mcpRate := 0.0
	if mcpTotal > 0 {
		mcpRate = 1.0 - float64(mcpErr)/float64(mcpTotal)
	}
	printRow("E5  mcp_success_rate", pct(mcpRate), "≥95%", mcpRate >= 0.95)
	printRow("E5  mcp_calls", fmt.Sprint(mcpTotal)+" 次", "参考", true)
	if len(mcpErrReason) > 0 {
		rs := make([]string, 0, len(mcpErrReason))
		for r, n := range mcpErrReason {
			if r == "" {
				r = "unknown"
			}
			rs = append(rs, fmt.Sprintf("%s=%d", r, n))
		}
		sort.Strings(rs)
		printRow("E5  mcp_err_reason", strings.Join(rs, " "), "参考", true)
	}
	readN, writeN := 0, 0
	for tool, n := range mcpByTool {
		if isWriteTool(tool) {
			writeN += n
		} else {
			readN += n
		}
	}
	printRow("E5  mcp_read/write", fmt.Sprintf("%d/%d", readN, writeN), "参考", true)
	if len(mcpByTool) > 0 {
		type toolCount struct {
			tool string
			n    int
		}
		tools := make([]toolCount, 0, len(mcpByTool))
		for tool, n := range mcpByTool {
			tools = append(tools, toolCount{tool, n})
		}
		sort.Slice(tools, func(i, j int) bool { return tools[i].n > tools[j].n })
		fmt.Printf("E5  mcp 工具分布 Top%d:", min(len(tools), 8))
		for i, tc := range tools {
			if i >= 8 {
				break
			}
			fmt.Printf(" %s=%d", tc.tool, tc.n)
		}
		fmt.Println()
	}
	if len(mcpByAgent) > 0 {
		agents := make([]string, 0, len(mcpByAgent))
		for a := range mcpByAgent {
			agents = append(agents, a)
		}
		sort.Slice(agents, func(i, j int) bool { return mcpByAgent[agents[i]] > mcpByAgent[agents[j]] })
		fmt.Print("E5  mcp 按agent:")
		for _, a := range agents {
			fmt.Printf(" %s=%d", a, mcpByAgent[a])
		}
		fmt.Println()
	}
	// 协作感知（L1）：update_status 显式声明采纳率 — B0.5 重定义（8/27 口径统一，
	// Claude 审核背书）：分子=窗口内显式声明 session（explicit=1），分母=窗口活跃
	// session（users>0，同 ListActiveSessions 宇宙）。旧行级口径（explicit 行/全部
	// agent_status 行，如 2/158）被陈旧注册 session 稀释，低估采纳也夸大"从不声明"。
	// 已知边界：8/24 上午 7 次 [MCP] update_status 调用未落 explicit 库（观测缺口，
	// 记入 M 线度量口径注意点），分子暂只计已落库的显式声明。
	rate := "无数据"
	if expS, actS, err := store.CountExplicitStatusRate("", since); err == nil && actS > 0 {
		rate = fmt.Sprintf("%d/%d (%.1f%%)", expS, actS, float64(expS)/float64(actS)*100)
	}
	printRow("E5  update_status 显式率(窗口)", rate, "参考", true)
	// 好探针：skill 强制动作遵守率（口径 = 会话内至少调用一次 get_briefing，
	// 非"编码之前"的顺序服从率——那是 B 实验的时间戳细活）。get_briefing 是 skill
	// 强制第一步（"❌ 在 aipm_get_briefing 之前开始写代码"）。
	// 对比 E5 update_status：靠提示词哀求，agent 听话不调用 → 测不出（坏探针教材版）。
	// ⚠ 人群纯度：skill 只装 .claude/skills/pmai.md（writeSkillFile），仅 claude 收到；
	// codex/opencode/gemini/cursor 未收到指令，合并率被稀释（50/163≈30.7% 是稀释值，
	// claude 实际 42.6%）。此值为与北星（D1 自发率）不同维度的"强制动作执行率"，
	// 仅作对照参考值，NOT 北星指标。默认窗口（--since 8/07）数字会不同。
	briefingRate := "无数据"
	if bS, aS, err := store.CountBriefingCompliance("", since); err == nil && aS > 0 {
		briefingRate = fmt.Sprintf("%d/%d (%.1f%%)", bS, aS, float64(bS)/float64(aS)*100)
	}
	printRow("E5b get_briefing 执行率(好探针)", briefingRate, "参考", true)
	// E5b 按 agent：真正收到 skill 指令的人群（claude）与未收到的人群分列，避免
	// "没收到指令的 agent"稀释合规率——merged 30.7% 是被稀释值，claude 42.6% 才是
	// 收到指令人群的真实合规（codex 34.3% 是自发率，非本 skill 强制）。
	if bySrc, err := store.CountBriefingBySource("", since); err == nil {
		keys := make([]string, 0, len(bySrc))
		for k := range bySrc {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, src := range keys {
			st := bySrc[src]
			fmt.Printf("%-28s %s=%d/%d\n", "E5b  按agent", src, st.Briefing, st.Active)
		}
	}
	// E8 pipeline 健康度：L3 session 处理量 = 运行频率参考；reconcile 成功率为健康主指标。
	reconTotal := pipeReconDone + pipeReconErr
	reconRate := 0.0
	if reconTotal > 0 {
		reconRate = float64(pipeReconDone) / float64(reconTotal)
	}
	printRow("E8  pipeline_health", fmt.Sprintf("L3=%d recon=%d err=%d (%.1f%%)", pipeL3, reconTotal, pipeReconErr, reconRate*100), "成功率≥98%", reconRate >= 0.98)
	printRow("E8  review_error", fmt.Sprint(reviewErr)+" 次", "计数", reviewErr == 0)
	// E9 done-gate：pass/reject 分布（reject 埋点 8/7 补，历史日志仅 pass）。
	dgReasons := ""
	if len(dgReason) > 0 {
		rs := make([]string, 0, len(dgReason))
		for r, n := range dgReason {
			rs = append(rs, fmt.Sprintf("%s=%d", r, n))
		}
		sort.Strings(rs)
		dgReasons = " [" + strings.Join(rs, " ") + "]"
	}
	printRow("E9  done_gate", fmt.Sprintf("pass=%d reject=%d%s", dgPass, dgReject, dgReasons), "参考", dgReject == 0)
	// E3 成本效率：cache_hit/in_tok — 上游自动 prefix cache 利用率（8/7 实测
	// 43 亿 / 46.6 亿 ≈ 92%）。cache_create 上游不返回恒 0，hit/(hit+create)
	// 恒 100% 无信号（观测缺口见 EVALUATION E3）。
	var tCacheHit, tInTokAll int
	for _, a := range byAgent {
		tCacheHit += a.cacheHit
		tInTokAll += a.cacheInput
	}
	cacheHitRate := 0.0
	cacheText := "未上报"
	if tInTokAll > 0 {
		cacheHitRate = float64(tCacheHit) / float64(tInTokAll)
		cacheText = pct(cacheHitRate) + " (" + comma(tCacheHit) + "/" + comma(tInTokAll) + " tok)"
	}
	printRow("E3  cache_hit_rate", cacheText, "≥90%", cacheHitRate >= 0.90)
	fmt.Println()

	// Self-check: if there were [LLM] lines but nothing parsed, the log format
	// changed (e.g. new field inserted) and metrics would silently read zero.
	if llmLines > 100 && len(byAgent) == 0 {
		fmt.Printf("⚠ 自检: 日志有 %d 条 [LLM] 行但解析为 0 — 日志格式可能已变化，请检查 key=value 解析\n", llmLines)
	}

	fmt.Println("── [消耗参考] ──")
	fmt.Printf("%-8s %7s %12s %12s %10s %10s\n", "agent", "calls", "in_tok", "out_tok", "avg_lat", "cache_rate")
	var tCalls, tIn, tOut int
	var tLat float64
	for _, ag := range []string{"claude", "codex", "cursor", "opencode"} {
		a := byAgent[ag]
		if a == nil || a.calls == 0 {
			continue
		}
		cr := "—"
		if a.cacheInput > 0 {
			cr = pct(float64(a.cacheHit) / float64(a.cacheInput))
		}
		avg := a.latSum / float64(a.calls)
		fmt.Printf("%-8s %7d %12s %12s %8.1fs %10s\n", ag, a.calls, comma(a.inTok), comma(a.outTok), avg, cr)
		tCalls += a.calls
		tIn += a.inTok
		tOut += a.outTok
		tLat += a.latSum
	}
	if tCalls > 0 {
		fmt.Printf("%-8s %7d %12s %12s %8.1fs\n", "totals", tCalls, comma(tIn), comma(tOut), tLat/float64(tCalls))
	}
}

// isWriteTool classifies aipm MCP tools into write (state-changing) vs read.
func isWriteTool(tool string) bool {
	for _, p := range []string{"record_", "create_", "update_", "link_", "add_to_thread", "mark_", "submit_feedback", "append_"} {
		if strings.Contains(tool, p) {
			return true
		}
	}
	return false
}

// parseKVFields extracts key=value tokens from a log line (after the [TAG]
// marker) into a map. Order-independent, so inserting a new field (e.g.
// project=) does not break parsing.
func parseKVFields(line string) map[string]string {
	out := map[string]string{}
	idx := strings.Index(line, "]")
	if idx < 0 {
		return out
	}
	for _, tok := range strings.Fields(line[idx+1:]) {
		eq := strings.Index(tok, "=")
		if eq <= 0 {
			continue
		}
		// 首见优先：行内参数回显可能重复同一 key（如 `[MCP] ... src=codex-mcp-client | src=-`），
		// 来源字段先出现，参数回显在后——后者不应覆盖前者。
		if _, seen := out[tok[:eq]]; !seen {
			out[tok[:eq]] = tok[eq+1:]
		}
	}
	return out
}

func printRow(name, val, target string, ok bool) {
	mark := "❌"
	if ok {
		mark = "✅"
	}
	fmt.Printf("%-28s %-12s 目标 %-8s %s\n", name, val, target, mark)
}

func pct(v float64) string { return fmt.Sprintf("%.1f%%", v*100) }

// c3EraStartDay 是 C3 suppressed 语义的修订日：自 8/18 起，`suppressed=N
// reason=char_limit` 只在请求**实际注入**后产出（见 proxy/context_inject.go
// shouldInject 之后的计数）。更早的旧实现把未注入请求（same_content/cooldown）
// 的抑制一并计入，实测 8/12-8/14 段 suppressed(3303) > 注入(2236)，与现口径
// 不可同池比较，故 C3 统计区间自此日起。
//
// 注：`aipmc metrics` 当前只扫当前日志文件（os.Open(logPath)，轮转归档不读），
// 实际落在 9/2 之后，故本界限在 CLI 路径上暂不触发——保留它是为了防止扫描范围
// 一旦放宽到归档（metrics/mcp_baseline.py 的 load_calls 已按 aipmc.log* glob）
// 时 C3 静默 >100%，同时把该口径显式写进代码而非注释。
const c3EraStartDay = "2026-08-18"

// inC3Era reports whether a log line is dated on/after the C3 semantics revision.
// 无日期行（旧格式 [HH:MM:SS]）返回 false——它们无法定位到具体日期。
func inC3Era(line string) bool {
	ts, hasDate, ok := parseLogTimestamp(line)
	if !ok || !hasDate {
		return false
	}
	return dayOnly(ts.Format("2006-01-02")) >= c3EraStartDay
}

// suppressedRate 计算 C3 suppressed(char_limit)：分子 = 被 cap 裁剪的注入数，
// 分母 = **实际注入数**（注入 + guidelines_only）。
// 旧实现分母误用「注入 + same_content 去重跳过」：去重请求按设计不产出 suppressed
// 行，只能进分母不能进分子，把「每次注入都被 800 字符硬裁剪」稀释成 27.7% 达标
// （见 bug-20260922-102406-70f863）。对照 C1：coverage 关心「请求是否被服务」，
// 故把去重计入分母是对的；C3 关心「注入内容是否被裁剪」，裁剪只可能发生在实际
// 注入上，故分母不含去重。
func suppressedRate(c3SupChar, c3Injections int) float64 {
	if c3Injections <= 0 {
		return 0
	}
	return float64(c3SupChar) / float64(c3Injections)
}

// injectCoverage 计算 C1 inject_coverage（HARNESS M1，8/18 修正）：
// 分子 = 注入 + 去重（same_content）；分母 = 注入 + 去重 + guidelines_only，
// **排除 no_summary_data**（无数据可注的请求不稀释覆盖率，与 C1 注释一致）。
// 返回 (rate, denom)，denom=0 时 rate=0（口径可复现，供 S4 fixture 核验）。
func injectCoverage(injOK, injGuidelines, injSame, injNoSum int) (float64, int) {
	denom := injOK + injGuidelines + injSame
	if denom <= 0 {
		return 0, 0
	}
	return float64(injOK+injGuidelines+injSame) / float64(denom), denom
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func atof(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func comma(n int) string {
	s := strconv.Itoa(n)
	if len(s) <= 6 {
		return s
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func parseFieldInt(line, field string) int {
	idx := strings.Index(line, field)
	if idx < 0 {
		return 0
	}
	rest := line[idx+len(field):]
	end := strings.IndexAny(rest, " \t")
	if end < 0 {
		end = len(rest)
	}
	return atoi(rest[:end])
}

func parseField(line, field string) string {
	idx := strings.Index(line, field)
	if idx < 0 {
		return ""
	}
	rest := line[idx+len(field):]
	end := strings.IndexAny(rest, " \t")
	if end < 0 {
		end = len(rest)
	}
	return rest[:end]
}

// parseLogTimestamp extracts the leading "[...]" timestamp from a log line.
// 8/12 起 LogShared 输出 [2006-01-02 15:04:05]；历史行只有 [15:04:05]（无日期）。
// 返回解析后的时间、是否含日期、是否解析成功。无日期旧行 ok=true 但 hasDate=false，
// 供 --window 保守跳过（旧行无法定位日期）。
func parseLogTimestamp(line string) (t time.Time, hasDate, ok bool) {
	if len(line) < 2 || line[0] != '[' {
		return time.Time{}, false, false
	}
	end := strings.Index(line, "]")
	if end < 0 {
		return time.Time{}, false, false
	}
	s := line[1:end]
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.Local); err == nil {
		return t, true, true
	}
	if t, err := time.ParseInLocation("15:04:05", s, time.Local); err == nil {
		return t, false, true
	}
	return time.Time{}, false, false
}

// parseAbsoluteSince 把 --since 值解析为本地绝对时间。日志类 --since（8/28）用它
// 作为日志扫描下界；兼容 RFC3339、ISO-T、空格、纯日期等输入（与 DB 端字符串比较
// 解耦——日志行时间是 time.Local，故此处也用 Local 以正确比较）。
func parseAbsoluteSince(s string) (time.Time, bool) {
	layouts := []string{
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, l := range layouts {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
