# Sync Rebaseline / Epoch + Changes 保留期 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 为 AIPMC 数据库同步实现显式 rebaseline（新一代 clean baseline + epoch+1 + 清旧 changes + 崩溃恢复）、`baseline_epoch` 协议护栏与客户端 rebind 检测/停手/本地数据保留重放、changes 保留期只告警，并修掉 `migrateSync` 的 `baseline_seq==1` 硬编码。

**Architecture:** 服务端 `syncsvc.Store` 增加 rebaseline（staging 构建新 baseline.db → marker → state.db 单事务 → 原子换入 → sidecar → 删 marker，`Open` 自动恢复）、epoch 校验（`PushWithEpoch`/`PullWithEpoch`，0→1 归一化）与 changes 统计告警；HTTP 层加 `/sync/rebaseline`、409 `baseline_epoch_mismatch`、下载 `X-Baseline-Epoch` 与 `--changes-warn-rows`。客户端 `sync` 包把 epoch 带进 push/pull，失配返回 `ErrRebindRequired` 让 worker 停手、`sync status` 显示 `rebind_required`；`Bind` 在 rebind 场景通过 `ATTACH` 旧归档库保留非同步表/local-only 行并重放 outbox（复用 `field3MergeTable` 与现有 `sync resolve` 冲突流程）。

**Tech Stack:** Go（aipmc 与 aipmc-server 两个 module）、`modernc.org/sqlite`、`net/http`、`httptest`；无新依赖。

**Spec:** `../aipmc-server/M3-REBASELINE-DESIGN.md`

## Global Constraints

- **SchemaVersion 保持 13**：`aipmc/sync.SchemaVersion` 与 `aipmc-server/syncsvc.SchemaVersion` 都不变；不新增表/列到同步注册表。
- **epoch 归一化两端对称**：`NormalizeEpoch(e) = 1 if e == 0 else e`；服务端请求、服务端响应（`PushResult`/`PullResult.BaselineEpoch`）、客户端本地 cfg 与响应比较全部用它。
- **单进程服务端**：`aipmc-server serve` 唯一支持形态；`syncsvc.lockFor(path)` 的 `Store.mu` 为全进程按路径互斥。`Store.Status()`/`PushWithEpoch`/`PullWithEpoch`/`Rebaseline`/`RecoverRebaseline` 都持 `s.mu`；内部已持锁处改用 `statusLocked()`（不得套锁）。`Handler.syncMu` 覆盖 `syncBootstrap`、`syncRebaseline`、`syncStatus` 的 meta+sidecar 读取、`syncBaseline` 的「读 sidecar + open 文件」。
- **changes 只告警**：服务端无任何自动删除 changes 的路径；`serve --changes-warn-rows` 默认 `50000`、`0` 关闭；`changes_count = head_seq - baseline_seq`（O(1) 不变量）。
- **rebind 保留重放仅在 rebind 场景**：`本地 DB 存在 && cfg.ProjectID == opts.ProjectID && sameServerURL(cfg.ServerURL, opts.ServerURL) && cfg.BaselineEpoch > 0 && NormalizeEpoch(cfg.BaselineEpoch) != NormalizeEpoch(st.BaselineEpoch)`；`--discard-local`（`HardDiscard`）跳过保留重放（现有硬删语义）。
- **非同步表保留清单（本机权威整体覆盖）**：`canon, canon_items, visions, roadmap, plans, principles, decisions, ideas, idea_comments, doc_records, daily_notes, bugs, events, threads, thread_items, inject_log, verification_log, agent_profiles, agent_status, audit_log, graph_edges, session_summaries`。不复制 `_aipmc_*`、FTS/队列表。
- **TDD**：每个任务先写失败测试再实现；结束跑 `gofmt`、`go vet`、相关包测试。Go 测试命令统一带 `GOCACHE=/tmp/gocache-aipmc`，`-count=1`。aipmc 仓库命令在 `/Users/dazsec/workspace/aipmc` 执行；aipmc-server 仓库命令在 `/Users/dazsec/workspace/aipmc-server` 执行。
- **提交**：每任务一次本地 commit，**不 push**；commit message 末尾加 `Co-Authored-By: Claude Code <noreply@anthropic.com>`。
- 文档用中文，与 `M2-DESIGN.md`/`docs/SYNC.md` 风格一致。

## Review Focus

1. **rebaseline 与并发请求的竞态**（push/pull/status/baseline 下载撞上 step 4–7 的中间态）——期望：旧 epoch 一律 409、下载绝不装错代 baseline、status 不出现新 meta+旧 sidecar 的撕裂。测试钉在 Task 1（epoch 在锁内校验）、Task 4/5（状态事务/恢复）、Task 6（syncMu 与 `X-Baseline-Epoch`）。
2. **新客户端连旧 v13 服务端**（响应/Status 不带 epoch → 解码为 0）——期望：归一化为 1，不误报 `rebind_required`/不误停 worker。测试钉在 Task 8（`TestOldServerOmittedEpochNoFalseRebind`）。
3. **离线新行先 insert 再 update（合并后最新 op=update）而远端没有该行**——期望：按「远端是否存在」分类，拷本地行 + outbox insert base=0，不丢行。测试钉在 Task 13（`TestRebindReplayAppendOnly`）。
4. **txn 组（commit + commit_tasks）在重放时部分冲突**——期望：组内任一 key 冲突则其余拆平 `txn_id=''`，全非冲突则保留 txn_id 与组内顺序（commit 先于 relation）。测试钉在 Task 13（`TestRebindReplayTxnID`）。
5. **rebaseline 中途崩溃（marker/staging/state 组合）或 baseline 摘要不符**——期望：`Open`/`RecoverRebaseline` 幂等收敛或显式报错，绝不带病服务。测试钉在 Task 5（`TestRebaselineRecoverCrashes`）。

---

### Task 1: syncsvc epoch 护栏与加锁

**Files:**
- Create: `../aipmc-server/syncsvc/epoch.go`
- Modify: `../aipmc-server/syncsvc/store.go`（`Status` 加锁 + `statusLocked`；`Push`/`Pull` 委托；结果加 `BaselineEpoch`）
- Test: `../aipmc-server/syncsvc/epoch_test.go`（新）

**Interfaces:**
- Consumes: `Store`, `Status`, `PushResult`, `PullResult`, `ErrBaselineRequired`（现有）。
- Produces:
  - `func NormalizeEpoch(e int64) int64`
  - `type EpochMismatchError struct { ClientEpoch, ServerEpoch, BaselineSeq int64 }`；`Error() string`
  - `func (s *Store) PushWithEpoch(epoch int64, ops []Op) (PushResult, error)`
  - `func (s *Store) PullWithEpoch(epoch int64, since int64, limit int) (PullResult, error)`
  - `func (s *Store) statusLocked() (Status, error)`（unexported；`Status()` 加 `s.mu` 后调用它）
  - `PushResult`/`PullResult` 增 `BaselineEpoch int64 \`json:"baseline_epoch"\``

- [ ] **Step 1: 写失败测试**

`syncsvc/epoch_test.go`（沿用 `makeSnapshotDB(t)`、`strp`）：

```go
func TestPushPullEpochGuard(t *testing.T) {
    st, _ := Open(filepath.Join(t.TempDir(), "sync.db"))
    defer st.Close()
    if _, err := st.Bootstrap(makeSnapshotDB(t)); err != nil { t.Fatal(err) }
    // 缺省/0 → 归一化为 1，与 epoch=1 基线一致 → 成功且响应回传 epoch=1
    r, err := st.Push([]Op{{OpID: "op1", Table: "discussion_log", Key: `["d3"]`, Op: "insert", BaseVersion: 0, Payload: strp(`{"id":"d3","content":"x"}`)}})
    if err != nil || r.BaselineEpoch != 1 || r.Results[0].Status != "accepted" { t.Fatalf("push: %+v %v", r, err) }
    // epoch=2 → *EpochMismatchError 且零副作用
    r2, err := st.PushWithEpoch(2, []Op{{OpID: "op2", Table: "discussion_log", Key: `["d4"]`, Op: "insert", BaseVersion: 0, Payload: strp(`{"id":"d4","content":"y"}`)}})
    var em *EpochMismatchError
    if !errors.As(err, &em) || em.ClientEpoch != 2 || em.ServerEpoch != 1 || em.BaselineSeq != 1 { t.Fatalf("push epoch err: %v", err) }
    if r2.HeadSeq != 0 && len(r2.Results) > 0 { t.Fatalf("epoch mismatch must not apply: %+v", r2) }
    p, err := st.PullWithEpoch(2, 1, 10)
    if !errors.As(err, &em) || len(p.Changes) != 0 { t.Fatalf("pull epoch err: %+v %v", p, err) }
    // 正确 epoch 的 pull 返回 BaselineEpoch
    p2, err := st.PullWithEpoch(1, 1, 10)
    if err != nil || p2.BaselineEpoch != 1 || len(p2.Changes) != 1 { t.Fatalf("pull ok: %+v %v", p2, err) }
    if s, _ := st.Status(); s.HeadSeq != 2 { t.Fatalf("head after rejected push = %d, want 2", s.HeadSeq) }
}

func TestNormalizeEpoch(t *testing.T) {
    if NormalizeEpoch(0) != 1 || NormalizeEpoch(1) != 1 || NormalizeEpoch(3) != 3 { t.Fatal("normalize") }
}

func TestPullWithEpochLocks(t *testing.T) {
    st, _ := Open(filepath.Join(t.TempDir(), "sync.db"))
    defer st.Close()
    if _, err := st.Bootstrap(makeSnapshotDB(t)); err != nil { t.Fatal(err) }
    st.mu.Lock() // 模拟 rebaseline 等长操作持锁
    done := make(chan error, 1)
    go func() { _, err := st.PullWithEpoch(1, 1, 10); done <- err }()
    select {
    case <-done: t.Fatal("PullWithEpoch must block while Store.mu is held")
    case <-time.After(50 * time.Millisecond):
    }
    st.mu.Unlock()
    select {
    case err := <-done: if err != nil { t.Fatalf("pull after unlock: %v", err) }
    case <-time.After(time.Second): t.Fatal("PullWithEpoch did not finish after unlock")
    }
}
```

- [ ] **Step 2: 跑测试确认失败**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./syncsvc/ -run 'TestPushPullEpochGuard|TestNormalizeEpoch' -count=1`
Expected: 编译失败（`NormalizeEpoch`/`EpochMismatchError`/`PushWithEpoch` 未定义）。

- [ ] **Step 3: 实现**

`epoch.go` 中定义 `NormalizeEpoch`、`EpochMismatchError`（`Error()` 文案含 `baseline_epoch_mismatch` 种子串，如 `"baseline epoch mismatch: client %d server %d (baseline_seq=%d)"`），及：
- `checkEpochLocked(epoch int64, st Status) error`：`eff := NormalizeEpoch(epoch); if eff != NormalizeEpoch(st.BaselineEpoch) { return &EpochMismatchError{ClientEpoch: eff, ServerEpoch: st.BaselineEpoch, BaselineSeq: st.BaselineSeq} }`。

`store.go` 改动：
- `Status()`：`s.mu.Lock(); defer s.mu.Unlock(); return s.statusLocked()`，原函数体改名 `statusLocked()`。把已持锁处的 `s.Status()` 调用改为 `s.statusLocked()`（**Bootstrap、Push、Pull**；`EnsureRegistryTablesReport` 在加锁前调用可保留 `s.Status()`）。
- `Push(ops)` → `return s.PushWithEpoch(0, ops)`；新 `PushWithEpoch` 持 `s.mu`：先 `st, err := s.statusLocked()`；`!st.HasBaseline → ErrBaselineRequired`；`checkEpochLocked`；原 `Push` 其余逻辑抽为 `pushLocked(st, ops)`；返回 `res.BaselineEpoch = st.BaselineEpoch`。
- `Pull(since, limit)` → `return s.PullWithEpoch(0, since, limit)`；新 `PullWithEpoch` 持 `s.mu`：`st := statusLocked()`；先 `!HasBaseline → ErrBaselineRequired`，再 `checkEpochLocked`，再 `since < st.BaselineSeq → ErrBaselineRequired`；其余原 `Pull` 逻辑（查询 changes、分页）在锁内，结果填 `BaselineEpoch: st.BaselineEpoch`。

- [ ] **Step 4: 跑测试确认通过**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./syncsvc/ -count=1`
Expected: PASS（含既有测试；若既有测试因 `Status` 加锁死锁会在此暴露，逐一改内部调用点为 `statusLocked()`）。

- [ ] **Step 5: Commit**

```bash
cd ../aipmc-server && git add syncsvc/epoch.go syncsvc/epoch_test.go syncsvc/store.go && git commit -m "feat(syncsvc): baseline_epoch 协议护栏 + Store 读写加锁

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 2: syncsvc changes 统计与告警阈值

**Files:**
- Modify: `../aipmc-server/syncsvc/store.go`（`Status` 字段、`SetChangesWarnRows`、`statusLocked`/`pushLocked` 告警钩子）
- Test: `../aipmc-server/syncsvc/changes_test.go`（新）

**Interfaces:**
- Consumes: Task 1 的 `statusLocked`/`PushWithEpoch`。
- Produces:
  - `Status` 增字段：`ChangesCount int64 \`json:"changes_count"\``、`ChangesBytes int64 \`json:"changes_bytes"\``、`ChangesWarn bool \`json:"changes_warn"\``、`ChangesWarnRows int64 \`json:"changes_warn_rows"\``
  - `func (s *Store) SetChangesWarnRows(n int64)`（持 `s.mu` 写 `s.changesWarnRows`；`Store` 增私有字段 `changesWarnRows int64`）
  - `func (s *Store) maybeWarnChangesLocked(count int64)`（unexported；限频 map `changesWarnLast sync.Map` path→int64 unix 秒，间隔 ≥3600s 才 `log.Printf`）

- [ ] **Step 1: 写失败测试**

```go
func TestChangesStatsAndWarn(t *testing.T) {
    st, _ := Open(filepath.Join(t.TempDir(), "sync.db"))
    defer st.Close()
    if _, err := st.Bootstrap(makeSnapshotDB(t)); err != nil { t.Fatal(err) }
    st.SetChangesWarnRows(2)
    st.Push([]Op{{OpID: "o1", Table: "discussion_log", Key: `["d3"]`, Op: "insert", BaseVersion: 0, Payload: strp(`{"id":"d3","content":"abc"}`)}})
    s, _ := st.Status()
    var cnt int64
    st.db.QueryRow("SELECT COUNT(*) FROM _aipmc_server_changes").Scan(&cnt)
    if s.ChangesCount != 1 || s.ChangesCount != cnt || s.ChangesBytes <= 0 || s.ChangesWarn || s.ChangesWarnRows != 2 { t.Fatalf("status: %+v (count=%d)", s, cnt) }
    st.Push([]Op{{OpID: "o2", Table: "discussion_log", Key: `["d4"]`, Op: "insert", BaseVersion: 0, Payload: strp(`{"id":"d4","content":"def"}`)}})
    s, _ = st.Status()
    if s.ChangesCount != 2 || !s.ChangesWarn { t.Fatalf("warn threshold: %+v", s) }
    // 不变量：head_seq - baseline_seq == COUNT(*)
    if s.HeadSeq-s.BaselineSeq != cnt+1 { t.Fatalf("invariant: %+v", s) }
}
```

- [ ] **Step 2: 跑测试确认失败**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./syncsvc/ -run TestChangesStatsAndWarn -count=1`
Expected: 编译失败（字段/方法未定义）。

- [ ] **Step 3: 实现**

- `Status` 增字段；`statusLocked()` 在 `HasBaseline` 时：`st.ChangesCount = st.HeadSeq - st.BaselineSeq`；`st.ChangesBytes` 用 `SELECT COALESCE(SUM(LENGTH(payload_json)),0) FROM _aipmc_server_changes`；`st.ChangesWarnRows = s.changesWarnRows`；`st.ChangesWarn = s.changesWarnRows > 0 && st.ChangesCount >= s.changesWarnRows`；若 `ChangesWarn` → `s.maybeWarnChangesLocked(st.ChangesCount)`。
- `SetChangesWarnRows`：`s.mu.Lock(); s.changesWarnRows = n; s.mu.Unlock()`。
- `maybeWarnChangesLocked`：`now := time.Now().Unix(); if last, ok := changesWarnLast.Load(s.path); ok && now-last.(int64) < 3600 { return }`；`changesWarnLast.Store(s.path, now)`；`log.Printf("aipmc-server: changes log for %s has %d rows (threshold %d); compact via `aipmc-server sync rebaseline --project-id <pid> --yes`", s.path, count, s.changesWarnRows)`。
- `PushWithEpoch` 成功提交后：`newCount := res.HeadSeq - st.BaselineSeq; if s.changesWarnRows > 0 && newCount >= s.changesWarnRows { s.maybeWarnChangesLocked(newCount) }`（不要为此扫表）。

- [ ] **Step 4: 跑测试确认通过**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./syncsvc/ -count=1`
Expected: PASS。

- [ ] **Step 5: Commit**

```bash
cd ../aipmc-server && git add syncsvc/store.go syncsvc/changes_test.go && git commit -m "feat(syncsvc): changes 计数/字节统计与阈值告警

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 3: syncsvc BaselineRecord sidecar helper + server 类型别名

**Files:**
- Create: `../aipmc-server/syncsvc/baseline_record.go`
- Modify: `../aipmc-server/server/sync.go`（删除本地 `baselineRecord` 结构体，改为类型别名）
- Test: `../aipmc-server/syncsvc/baseline_record_test.go`（新）

**Interfaces:**
- Produces:
  - `type BaselineRecord struct { SnapshotID string \`json:"snapshot_id"\`; DeviceID string \`json:"device_id,omitempty"\`; ProjectID string \`json:"project_id"\`; SchemaVersion int \`json:"schema_version"\`; CursorSeq int64 \`json:"cursor_seq"\`; SHA256 string \`json:"sha256"\`; SizeBytes int64 \`json:"size_bytes"\`; ModTimeUnix int64 \`json:"mod_time_unix,omitempty"\`; BaselineSeq int64 \`json:"baseline_seq"\`; BaselineEpoch int64 \`json:"baseline_epoch"\`; Counts map[string]int \`json:"counts,omitempty"\` }`（字段/JSON tag 与现 `server.baselineRecord` **逐字一致**）
  - `func BaselineRecordPath(dir string) string` → `filepath.Join(dir, "baseline.json")`
  - `func ReadBaselineRecord(dir string) (BaselineRecord, error)`（文件不存在返回零值 + nil；JSON 解析错返回 error）
  - `func WriteBaselineRecord(dir string, rec BaselineRecord) error`（`MkdirAll(dir,0o700)`；temp 文件 0600 写 JSON + rename 原子替换）

- [ ] **Step 1: 写失败测试**

```go
func TestBaselineRecordRoundTrip(t *testing.T) {
    dir := t.TempDir()
    rec := BaselineRecord{SnapshotID: "snap_x", ProjectID: "p", DeviceID: "d", SchemaVersion: 13, CursorSeq: 5, SHA256: "abc", SizeBytes: 10, BaselineSeq: 5, BaselineEpoch: 2, Counts: map[string]int{"tasks": 1}}
    if err := WriteBaselineRecord(dir, rec); err != nil { t.Fatal(err) }
    got, err := ReadBaselineRecord(dir)
    if err != nil || got.SnapshotID != "snap_x" || got.BaselineEpoch != 2 || got.Counts["tasks"] != 1 { t.Fatalf("got %+v %v", got, err) }
    fi, _ := os.Stat(BaselineRecordPath(dir))
    if fi.Mode().Perm() != 0o600 { t.Fatalf("mode %o", fi.Mode().Perm()) }
    if z, err := ReadBaselineRecord(t.TempDir()); err != nil || z.SnapshotID != "" { t.Fatalf("missing: %+v %v", z, err) }
}
```

- [ ] **Step 2: 跑测试确认失败**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./syncsvc/ -run TestBaselineRecordRoundTrip -count=1`
Expected: 编译失败。

- [ ] **Step 3: 实现**

- 新增 `syncsvc/baseline_record.go` 如上签名（JSON 用 `json.MarshalIndent` + 尾换行，与 server 现状一致）。
- `server/sync.go`：删除 `type baselineRecord struct {...}`，改 `type baselineRecord = syncsvc.BaselineRecord`；`refreshBaselineDigestIfStale`/`deriveBaselineRecord`/`syncStatus`/`syncBaseline` 字段访问不变。

- [ ] **Step 4: 跑测试确认通过**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./syncsvc/ ./server/ -count=1`
Expected: PASS。

- [ ] **Step 5: Commit**

```bash
cd ../aipmc-server && git add syncsvc/baseline_record.go syncsvc/baseline_record_test.go server/sync.go && git commit -m "refactor(syncsvc): BaselineRecord sidecar helper 移入 syncsvc

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 4: syncsvc Rebaseline 核心（正常路径）

**Files:**
- Create: `../aipmc-server/syncsvc/rebaseline.go`
- Test: `../aipmc-server/syncsvc/rebaseline_test.go`（新）

**Interfaces:**
- Consumes: Task 1 `statusLocked`/`Status`；Task 3 `BaselineRecord`/`ReadBaselineRecord`/`WriteBaselineRecord`；现有 `Registry`、`tableColumns`、`quoteIdent`/`quoteLit`、`snapshot.NewID`/`snapshot.Digest`/`snapshot.ReadMeta`、`readSnapshotRows` 风格。
- Produces:
  - `type RebaselineResult struct { BaselineSeq int64 \`json:"baseline_seq"\`; HeadSeq int64 \`json:"head_seq"\`; BaselineEpoch int64 \`json:"baseline_epoch"\`; ChangesCleared int64 \`json:"changes_cleared"\`; Counts map[string]int \`json:"counts"\`; SHA256 string \`json:"sha256"\`; SizeBytes int64 \`json:"size_bytes"\` }`
  - `type rebaselineMarker struct { OldBaselineSeq int64 \`json:"old_baseline_seq"\`; OldBaselineEpoch int64 \`json:"old_baseline_epoch"\`; NewBaselineSeq int64 \`json:"new_baseline_seq"\`; NewBaselineEpoch int64 \`json:"new_baseline_epoch"\`; StagingPath string \`json:"staging_path"\`; Record BaselineRecord \`json:"record"\` }`
  - `func (s *Store) Rebaseline() (RebaselineResult, error)`
  - unexported helpers（Task 5 测试直接调用）：
    - `func (s *Store) rebaselineDir() string` → `filepath.Dir(s.path)`
    - `func (s *Store) rebaselineStagingPath() string` → `s.baselinePath + ".rebaseline.tmp"`
    - `func (s *Store) rebaselineMarkerPath() string` → `filepath.Join(s.rebaselineDir(), "rebaseline.pending.json")`
    - `func (s *Store) prepareRebaselineLocked(st Status) (rebaselineMarker, error)`：构建 staging + 写 marker
    - `func (s *Store) applyRebaselineStateLocked(m rebaselineMarker) (changesCleared int64, err error)`：state.db 单事务
    - `func (s *Store) finalizeRebaselineLocked(m rebaselineMarker) (RebaselineResult, error)`：replace baseline.db + 写 sidecar + 删 marker（Task 5 的恢复也会复用其中「换文件+写 sidecar」逻辑，可拆 `finishRebaselineFilesLocked(m) error`）
    - `func replaceFile(src, dst string) error`（rename；Windows `runtime.GOOS=="windows"` 目标存在时先 remove 再 rename）
    - `func writeJSONAtomic0600(path string, v any) error`

**rebaseline 步骤（实现要点，按序）**：

1. `s.mu.Lock(); defer Unlock`；`st, err := s.statusLocked()`；`!st.HasBaseline → ErrBaselineRequired`。
2. `prepareRebaselineLocked(st)`：
   - `newSeq := st.HeadSeq; newEpoch := st.BaselineEpoch + 1`。
   - 读旧 sidecar `old, _ := ReadBaselineRecord(s.rebaselineDir())`；若 `old.SnapshotID == ""` 用 `snapshot.ReadMeta(s.baselinePath)` 补 `ProjectID/DeviceID/SchemaVersion/CursorSeq`。
   - 删除旧 staging，`copyFileExact(s.baselinePath, staging)`（普通 io.Copy + Sync + 0600）。
   - `sdb, _ := sql.Open("sqlite", staging+"?_pragma=busy_timeout(15000)")`；`sdb.Exec("ATTACH DATABASE ? AS oldbase", s.baselinePath)`。
   - `tx, _ := sdb.Begin()`。对每个 `spec` in `Registry`：
     - 从 `s.db` 读 `SELECT record_key, version, deleted, payload_json FROM _aipmc_server_current WHERE table_name=? ORDER BY record_key`。
     - `deleted=1` → `DELETE FROM main."<t>" WHERE json_array(pk1,...) = ?`（key 文本）。
     - `deleted=0` → 解析 payload（`payload_json` 非空用；否则 `version > st.BaselineSeq` 查 `s.db` `SELECT payload_json FROM _aipmc_server_changes WHERE seq=?`；否则 `SELECT json_object(col1,...,colN) FROM oldbase."<t>" WHERE json_array(pk..)=?`，cols 取自 staging `tableColumns(sdb, spec.Name)`）。payload 仍为空 → error。
       - 先 `DELETE ... WHERE json_array(pk..)=?` 再 `INSERT INTO main."<t>" ("c1",...) VALUES (json_extract(?,'$."c1"'),...)`；把 `(key, payload)` 记入 `live[spec.Name]` 列表，`counts[spec.Name]++`。
     - 未被 `current` 触及的 staging 行（local-only，如空/短 hash commit）不动。
   - 重写 `_aipmc_sync_revisions`：`DELETE FROM _aipmc_sync_revisions`；对每个 `live` 行插 `(table, key, newSeq, 0, base_json)`，`base_json = payload` 当 `spec.Capture=="full"` 否则 NULL。
   - 清 `_aipmc_sync_outbox/_shadow/_conflicts`。
   - `_aipmc_sync_state`：若列无 `enabled` 先 `ALTER TABLE _aipmc_sync_state ADD COLUMN enabled INTEGER NOT NULL DEFAULT 0`；`INSERT INTO _aipmc_sync_state (id, cursor, remote, txn_id, enabled) VALUES (1, ?, 0, '', 0) ON CONFLICT(id) DO UPDATE SET cursor=excluded.cursor, remote=0, txn_id='', enabled=0`。
   - `_aipmc_snapshot_meta`：`CREATE TABLE IF NOT EXISTS ... (key TEXT PRIMARY KEY, value TEXT NOT NULL)`；`DELETE FROM`；插 `snapshot_id=snapshot.NewID("snap")`、`project_id`、`device_id`、`schema_version=<staging PRAGMA user_version>`、`cursor_seq=newSeq`、`pending_outbox_count=0`、`created_at=<RFC3339 UTC>`。
   - `PRAGMA quick_check` 必须 `ok`（tx 内 `tx.QueryRow("PRAGMA quick_check")`）；`tx.Commit()`；`sdb.Close()`。
   - `sha, size := snapshot.Digest(staging)`；stat staging 取 `ModTime().UnixNano()`。
   - 新 record：`old` 拷贝后改 `SnapshotID`（与 meta 一致）、`CursorSeq=newSeq`、`SHA256=sha`、`SizeBytes=size`、`ModTimeUnix`、`BaselineSeq=newSeq`、`BaselineEpoch=newEpoch`、`SchemaVersion=stagingVersion`、`Counts=counts`；保留 `ProjectID/DeviceID`。
   - `m := rebaselineMarker{OldBaselineSeq: st.BaselineSeq, OldBaselineEpoch: st.BaselineEpoch, NewBaselineSeq: newSeq, NewBaselineEpoch: newEpoch, StagingPath: staging, Record: rec}`；`writeJSONAtomic0600(s.rebaselineMarkerPath(), m)`；返回 `m`。
3. `applyRebaselineStateLocked(m)`：`tx := s.db.Begin()`；`SELECT COUNT(*) FROM _aipmc_server_changes` → `cleared`；`UPDATE _aipmc_server_meta SET baseline_seq=?, baseline_epoch=? WHERE id=1`（head_seq 不变，等于 newSeq）；`DELETE FROM _aipmc_server_changes`；`DELETE FROM _aipmc_server_revisions`；`DELETE FROM _aipmc_server_current`；遍历 `live`（可在 marker.Record 不放 live，重读 `_aipmc_server_current` 行？**注意**：`applyState` 在改动 current 前需先读出 live 行/ payload——建议在 `prepare` 后把 `liveRows` 暂存为 Store 临时字段或从 staging 重建？最稳：`applyRebaselineStateLocked` 在删除前用同一解析规则（current.payload → changes → old baseline 已不可用？基线文件新旧尚未换，旧 baseline 仍在 → 可复用 `s.currentPayload(tx, spec, key, version, m.OldBaselineSeq)`）**按 `_aipmc_server_current` 逐行**重新解析 payload，再删再插：revisions `(table,key,newSeq,0)`、current `(table,key,newSeq,0, payload if full else NULL)`；跳过 `deleted=1`。`tx.Commit()`；返回 cleared。
4. `finalizeRebaselineLocked(m)`：`replaceFile(m.StagingPath, s.baselinePath)`；`WriteBaselineRecord(s.rebaselineDir(), m.Record)`；`os.Remove(s.rebaselineMarkerPath())`；返回 `RebaselineResult{BaselineSeq: m.NewBaselineSeq, HeadSeq: m.NewBaselineSeq, BaselineEpoch: m.NewBaselineEpoch, ChangesCleared: cleared, Counts: m.Record.Counts, SHA256: m.Record.SHA256, SizeBytes: m.Record.SizeBytes}`。
5. `Rebaseline()` 组合：lock → `st := statusLocked()` → `prepare` → `applyState` → `finalize`。

- [ ] **Step 1: 写失败测试**

`rebaseline_test.go`：`TestRebaselineBuildsCleanBaseline`
- 用 `makeSnapshotDB(t)`（discussion_log d1/d2 + links）+ `Open` + `Bootstrap`；
- Push：discussion_log 更新 d1（payload `{"id":"d1","session_id":"s1","role":"user","source":"claude-code","content":"v2","metadata":"{}","created_at":"..."}`）、插入 d3；links 更新（note n2）、新增语义行、删除一行（同表另一 key：先插入再删或直接用一条 link 删除——用 makeSnapshotDB 的 link 直接 `update` 再 `delete`（两步 seq））。
- 调 `res, err := st.Rebaseline()`：
  - `res.BaselineSeq == 旧 head`（=bootstrap 1 + 5 次 accepted = 6）、`res.BaselineEpoch == 2`、`res.ChangesCleared == 5`；`counts["discussion_log"]==3`、`links` 为存活数。
  - `st.Status()`：`BaselineSeq==HeadSeq==6`、`BaselineEpoch==2`；`SELECT COUNT(*) FROM _aipmc_server_changes`==0；`revisions`/`current` 无 deleted=1 行、所有 version==6；被删 link 在 current/revisions 中不存在。
  - 打开新 `baseline.db`：discussion_log 有 d1(content=v2)/d2/旧行回退内容正确（d2 由 oldbase 回退恢复）；links 的删除行不存在、更新行 note==n2；`_aipmc_sync_state` cursor==6/enabled==0、outbox/shadow/conflicts 0；`_aipmc_sync_revisions` 每存活行 version==6、discussion_log base_json NULL、links base_json 非空；`_aipmc_snapshot_meta` cursor_seq=="6" 且 snapshot_id 非空。
  - `ReadBaselineRecord(dir)` 的 `SHA256`/`SizeBytes` 与 `snapshot.Digest(baseline.db)` 一致、`BaselineSeq==6`、`BaselineEpoch==2`；marker 文件不存在。
- 再补 `TestRebaselineRequiresBaseline`：未 bootstrap 调 `Rebaseline()` → `errors.Is(err, ErrBaselineRequired)`。

- [ ] **Step 2: 跑测试确认失败**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./syncsvc/ -run 'TestRebaseline' -count=1`
Expected: 编译失败 / FAIL（未实现）。

- [ ] **Step 3: 实现**（按上方步骤 1–5；注意 `statusLocked`/`currentPayload` 复用避免套锁）

- [ ] **Step 4: 跑测试确认通过**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./syncsvc/ -count=1`
Expected: PASS。

- [ ] **Step 5: Commit**

```bash
cd ../aipmc-server && git add syncsvc/rebaseline.go syncsvc/rebaseline_test.go && git commit -m "feat(syncsvc): 显式 Rebaseline（staging 构建 + state 事务 + sidecar + marker）

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 5: 崩溃恢复（Open 自动恢复）与恢复测试

**Files:**
- Modify: `../aipmc-server/syncsvc/rebaseline.go`（`recoverRebaselineLocked`/`RecoverRebaseline`/`finish` 复用）
- Modify: `../aipmc-server/syncsvc/store.go`（`Open` 末尾调用 `st.RecoverRebaseline()`）
- Test: `../aipmc-server/syncsvc/rebaseline_recover_test.go`（新）

**Interfaces:**
- Produces:
  - `func (s *Store) RecoverRebaseline() error`（持 `s.mu` 调 `recoverRebaselineLocked`）
  - `func (s *Store) recoverRebaselineLocked() error`
  - `Open(path)`：构造 Store 后 `if err := st.RecoverRebaseline(); err != nil { db.Close(); return nil, err }`
- Consumes: Task 4 的 `prepareRebaselineLocked`/`applyRebaselineStateLocked`/`finalizeRebaselineLocked`/marker。

**恢复规则**（`recoverRebaselineLocked`）：
1. 读 marker 文件；`os.ErrNotExist` → nil。
2. `st, _ := s.statusLocked()`；`!HasBaseline` → 返回 error（unexpected）。
3. `st.BaselineSeq == m.NewBaselineSeq && st.BaselineEpoch == m.NewBaselineEpoch`（state 已提交）：
   - 若 staging 文件存在 → `replaceFile(m.StagingPath, s.baselinePath)`；
   - `sha, _, _ := snapshot.Digest(s.baselinePath)`，`sha != m.Record.SHA256` → 返回 error 包含 `"rebaseline recovery digest mismatch"`；
   - `WriteBaselineRecord(s.rebaselineDir(), m.Record)`；`os.Remove(marker)`；nil。
4. `st.BaselineSeq == m.OldBaselineSeq && st.BaselineEpoch == m.OldBaselineEpoch`（state 未提交）→ `os.Remove(staging)`（忽略不存在）+ `os.Remove(marker)`；nil。
5. 其他组合 → error 含 old/new seq/epoch 与当前状态。

- [ ] **Step 1: 写失败测试**

```go
func TestRebaselineRecoverCrashes(t *testing.T) {
    // 场景 A：marker+staging 写完、state 未提交（step 4 前崩）→ 回滚清理
    //   直接调 st.prepareRebaselineLocked(stStatus)，然后 st.RecoverRebaseline()
    //   断言 staging 与 marker 删除、baseline.json/SHA 仍为旧值、status 仍 epoch 1。
    // 场景 B：state 已提交、baseline 未换（step 5 前崩）
    //   prepare → applyRebaselineStateLocked(m) → RecoverRebaseline()
    //   断言 baseline.db 变为新（含新 d3 行）、baseline.json 新 sha/epoch 2、marker 删除、baseline 文件 sha == record.SHA256。
    // 场景 C：baseline 已换、sidecar 未写（step 6 前崩）
    //   prepare → applyState → replaceFile(m.StagingPath, st.baselinePath) → RecoverRebaseline()
    //   断言 baseline.json 被写出且 epoch 2/sha 匹配、marker 删除。
    // 场景 D：state 已提交但 baseline 文件被破坏 → RecoverRebaseline 返回 error 含 "digest mismatch"。
}
```

（三个场景共用同一个 `newRebaselinedStore(t)` 帮助函数：makeSnapshotDB → Open → Bootstrap → Push 1 条 → 取 `st.statusLocked()` 调 `prepareRebaselineLocked`。）

- [ ] **Step 2: 跑测试确认失败**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./syncsvc/ -run TestRebaselineRecoverCrashes -count=1`
Expected: FAIL（`RecoverRebaseline`/`recoverRebaselineLocked` 未实现）。

- [ ] **Step 3: 实现**（按恢复规则；`Rebaseline()` 开头也调 `recoverRebaselineLocked()`；`Open` 末尾调 `RecoverRebaseline()`）

- [ ] **Step 4: 跑测试确认通过**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./syncsvc/ -count=1`
Expected: PASS（含 Task 4 既有测试）。

- [ ] **Step 5: Commit**

```bash
cd ../aipmc-server && git add syncsvc/rebaseline.go syncsvc/rebaseline_recover_test.go syncsvc/store.go && git commit -m "feat(syncsvc): rebaseline pending marker 崩溃恢复（Open 自动收敛）

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 6: server HTTP layer（rebaseline 端点 / epoch 409 / syncMu / X-Baseline-Epoch / warn 配置）

**Files:**
- Modify: `../aipmc-server/server/http.go`（路由 + `syncRebaseline` + Handler 字段 `changesWarnRows`/`SetChangesWarnRows`）
- Modify: `../aipmc-server/server/sync.go`（`SyncStatusResponse`、`syncStatus`/`syncBaseline` 加 `syncMu`、`syncPull` epoch、`syncPush` epoch + 409 映射、`syncBaseline` 先 openSync 恢复 + `X-Baseline-Epoch`）
- Test: `../aipmc-server/server/rebaseline_http_test.go`（新；沿用 `newTestHandler`/`makeSyncSnapshot`/`uploadRequest`/`serve`/`decodeMap`/`authed`）

**Interfaces:**
- Consumes: Task 1–5（`PushWithEpoch`/`PullWithEpoch`/`EpochMismatchError`/`Rebaseline`/`SetChangesWarnRows`/`Open` 自动恢复）；Task 3 `BaselineRecord`。
- Produces:
  - `type SyncStatusResponse struct { syncsvc.Status; BaselineSnapshotID string \`json:"baseline_snapshot_id,omitempty"\`; BaselineDeviceID string \`json:"baseline_device_id,omitempty"\` }`（`server` 包导出；客户端 Task 7 解码复用）
  - `func (h *Handler) SetChangesWarnRows(n int64)`
  - 路由 `POST /api/v1/projects/{pid}/sync/rebaseline`
  - `GET /sync/baseline` 新响应头 `X-Baseline-Epoch`
  - 409 JSON：`{"error":"baseline_epoch_mismatch","baseline_seq":N,"baseline_epoch":E,"client_epoch":C}`

**实现要点**：
- `http.go`：`Handler` 加 `changesWarnRows int64`；`openSync` 打开 svc 后 `svc.SetChangesWarnRows(h.changesWarnRows)`；路由 `case "rebaseline":` 仅 POST → `h.syncRebaseline`。
- `syncRebaseline`：校验 projectID；`json.NewDecoder(io.LimitReader(r.Body, 1<<20))` 解 `struct{ Confirm bool \`json:"confirm"\` }`；`!Confirm` → 400 `confirm_required`；`h.syncMu.Lock(); defer Unlock`；`openSync`；`svc.Rebaseline()`；`ErrBaselineRequired` → `h.syncError(w, err)`；其他 error → `h.syncError`（500 default）；200 `writeJSON(w, 200, res)`。
- `syncStatus`：`h.syncMu.Lock()` 包住 `openSync` + `svc.Status()` + 读 sidecar（构造完 resp 后 Unlock 再 `writeJSON`）；响应改用 `SyncStatusResponse`。
- `syncBaseline`（当前不调 openSync）：`h.syncMu.Lock()` 后先 `svc, err := h.openSync(projectID)`（触发 Store.Open → RecoverRebaseline）并 `defer svc.Close()`；再读/derive sidecar、`os.Open(path)`；设置 `X-Baseline-Epoch: strconv.FormatInt(brec.BaselineEpoch, 10)`；Unlock 后 `io.Copy` 流出。
- `syncPush`：请求结构加 `BaselineEpoch int64 \`json:"baseline_epoch"\``；`res, err := svc.PushWithEpoch(req.BaselineEpoch, req.Ops)`。
- `syncPull`：解析 query `epoch`（缺省 0；非整数 → 400 `invalid epoch`）；`svc.PullWithEpoch(epoch, since, limit)`。
- `syncError` 增分支：`var em *syncsvc.EpochMismatchError; if errors.As(err, &em) { writeJSON(w, http.StatusConflict, map[string]any{"error":"baseline_epoch_mismatch","baseline_seq":em.BaselineSeq,"baseline_epoch":em.ServerEpoch,"client_epoch":em.ClientEpoch}); return }`。
- `bootstrap` 的 409 等不变。

- [ ] **Step 1: 写失败测试**

`rebaseline_http_test.go`（参照 `TestSyncEndpoints` 的注册/快照上传/ bootstrap 流程）：

```go
func TestSyncRebaselineEndpoint(t *testing.T) {
    h, _ := newTestHandler(t)
    // register prj_r + upload makeSyncSnapshot + POST bootstrap → 201
    // POST rebaseline body `{}` → 400 confirm_required
    // POST rebaseline body `{"confirm":true}` → 200；decodeMap: baseline_epoch==2, baseline_seq>1, changes_cleared==0
    // GET status → baseline_epoch 2; GET baseline → header X-Baseline-Epoch=="2"、X-Snapshot-SHA256 与 body sha 匹配
    // push epoch=1 → 409 error=="baseline_epoch_mismatch"; pull epoch=1 → 409;
    // push epoch=2 一条合法 insert → 200 accepted; pull epoch=2 → 200 拿到该 change
}
func TestSyncEpochGuardHTTP(t *testing.T) {
    // bootstrap 后（epoch 1）：push 不带 baseline_epoch → 200（归一化 1）；pull 不带 epoch → 200
    // push baseline_epoch=2 → 409 baseline_epoch_mismatch
}
func TestSyncBaselineRecoversPendingMarker(t *testing.T) {
    // bootstrap → 直接用 syncsvc.Open(state.db) 做 prepare+applyState（留 staging+marker, state 新 baseline 未换）
    // GET /sync/baseline（经 Handler）→ 返回新 baseline 且 X-Baseline-Epoch==2、marker 已清（证明 syncBaseline 触发恢复）
}
```

- [ ] **Step 2: 跑测试确认失败**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./server/ -run 'TestSync' -count=1`
Expected: FAIL（415/404/缺字段）。

- [ ] **Step 3: 实现**（按实现要点）

- [ ] **Step 4: 跑测试确认通过**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./server/ ./syncsvc/ -count=1`
Expected: PASS（含既有 `TestSyncEndpoints` 等）。

- [ ] **Step 5: Commit**

```bash
cd ../aipmc-server && git add server/http.go server/sync.go server/rebaseline_http_test.go && git commit -m "feat(server): /sync/rebaseline 端点 + baseline_epoch 409 + 下载 epoch 头 + syncMu 一致性

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 7: aipmc-server CLI `sync rebaseline` + client 方法 + `--changes-warn-rows`

**Files:**
- Modify: `../aipmc-server/client/client.go`（`SyncStatus`、`Rebaseline`）
- Modify: `../aipmc-server/main.go`（usage、`sync` 子命令、`--changes-warn-rows` flag）
- Test: `../aipmc-server/client/client_test.go`（加用例）、`../aipmc-server/main_test.go`（加用例）

**Interfaces:**
- Consumes: `server.SyncStatusResponse`（Task 6）、`syncsvc.RebaselineResult`（Task 4）。
- Produces:
  - `func (c *Client) SyncStatus(ctx context.Context, projectID string) (server.SyncStatusResponse, error)`（GET `/sync/status`）
  - `func (c *Client) Rebaseline(ctx context.Context, projectID string) (syncsvc.RebaselineResult, error)`（POST body `{"confirm":true}`；非 200 → `apiError`）
  - `runSync(args []string) error` → `rebaseline`；`runSyncRebaseline(args []string) error`
  - `serve` flag：`changesWarnRows := fs.Int64("changes-warn-rows", 50000, "...")`；`h.SetChangesWarnRows(*changesWarnRows)`（`runServe` 在 `NewHandler` 后调用）

**实现要点**：
- `usage()` 增加行：`aipmc-server sync rebaseline --server URL --token TOKEN --project-id ID [--yes]`；`run()` 加 `case "sync": return runSync(args[1:])`。
- `runSyncRebaseline`：flags `--server`（默认 `http://127.0.0.1:8787`）、`--token`（默认 `AIPMC_SERVER_TOKEN`）、`--project-id`、`--yes`、`--device-id`（不需要，沿用其他命令不强制）。`cl := client.New(url, tok)`；`st, err := cl.SyncStatus(ctx, pid)`；打印预览 JSON（`baseline_seq/head_seq/baseline_epoch/changes_count/changes_warn`）；`if !*yes { return errors.New("rebaseline requires --yes (preview printed above)") }`；`res, err := cl.Rebaseline(ctx, pid)`；`printJSON(res)`。

- [ ] **Step 1: 写失败测试**

`client/client_test.go` 增：

```go
func TestClientSyncStatusAndRebaseline(t *testing.T) {
    // httptest server: GET .../sync/status → JSON {baseline_seq:1,head_seq:3,baseline_epoch:1,schema_version:13,has_baseline:true,changes_count:2}
    // POST .../sync/rebaseline: 断言 body 含 "confirm":true；返回 200 {baseline_seq:3,head_seq:3,baseline_epoch:2,changes_cleared:2,counts:{"links":1}}
    // 断言解码字段；再用 400 {"error":"confirm_required"} 断言 apiError 文本包含 confirm_required
}
```

`main_test.go` 增：`TestRunSyncRebaselineRequiresYes`（httptest 服务 `/sync/status`，调用 `runSyncRebaseline([]string{"--server", ts.URL, "--token", "t", "--project-id", "p"})` → 返回 error 含 `--yes`；再加 `--yes` 且服务实现 `/sync/rebaseline` → 成功并打印 JSON）。

- [ ] **Step 2: 跑测试确认失败**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./client/ . -run 'TestClientSyncStatusAndRebaseline|TestRunSyncRebaselineRequiresYes' -count=1`
Expected: 编译失败。

- [ ] **Step 3: 实现**（按接口；`client.go` 需 import `aipmc-server/syncsvc`）

- [ ] **Step 4: 跑测试确认通过**

Run: `cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./client/ . -count=1`
Expected: PASS。

- [ ] **Step 5: Commit**

```bash
cd ../aipmc-server && git add client/client.go client/client_test.go main.go main_test.go && git commit -m "feat(server): aipmc-server sync rebaseline CLI + changes-warn-rows flag

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 8: 客户端同步协议 epoch（Client/Engine/Worker 停手）

**Files:**
- Create: `sync/epoch.go`（`NormalizeEpoch`、`ErrRebindRequired`、`RebindRequiredError`）
- Modify: `sync/client.go`（`APIError` 字段、`Push`/`Pull` 签名与请求、`PushResult`/`PullResult` 字段、`RemoteStatus` changes 字段）
- Modify: `sync/engine.go`（`Engine.BaselineEpoch`、`PushOnce`/`PullOnce`）
- Modify: `sync/worker.go`（`WorkerOptions.BaselineEpoch`、`SyncOnce`、`RunWorker` 停手）
- Modify: `main.go`（`startSyncWorker` 传 `BaselineEpoch: cfg.BaselineEpoch`）
- Modify: `sync/engine_test.go`（fakeServer 支持 epoch 字段与校验）
- Test: `sync/epoch_test.go`（新）

**Interfaces:**
- Consumes: 服务端 Task 6 的 409 JSON 与 `baseline_epoch` 响应字段。
- Produces:
  - `func NormalizeEpoch(e int64) int64`
  - `var ErrRebindRequired = errors.New("rebind required")`
  - `type RebindRequiredError struct { ProjectID string; LocalEpoch, RemoteEpoch, RemoteBaselineSeq int64 }`；`Error()` 文案形如 `server baseline changed (epoch %d -> %d, baseline_seq=%d): local device is stale; stop AIPMC and run: aipmc sync bind --project-id %s --yes`；`Unwrap() error { return ErrRebindRequired }`
  - `RemoteStatus` 增 `ChangesCount int64 \`json:"changes_count"\``、`ChangesBytes int64 \`json:"changes_bytes"\``、`ChangesWarn bool \`json:"changes_warn"\``、`ChangesWarnRows int64 \`json:"changes_warn_rows"\``
  - `APIError` 增 `BaselineSeq int64`、`BaselineEpoch int64`
  - `PushResult`/`PullResult` 增 `BaselineEpoch int64 \`json:"baseline_epoch"\``
  - `Client.Push(ctx context.Context, projectID string, schemaVersion int, epoch int64, ops []Op) (PushResult, error)`
  - `Client.Pull(ctx context.Context, projectID string, since int64, limit int, epoch int64) (PullResult, error)`
  - `Engine` 增 `BaselineEpoch int64`
  - `WorkerOptions` 增 `BaselineEpoch int64`
  - unexported：`func epochMismatchFromErr(err error) (remoteSeq, remoteEpoch int64, ok bool)`、`func rebindErr(projectID string, localEpoch, remoteEpoch, remoteSeq int64) *RebindRequiredError`

**实现要点**：
- `client.go`：`apiError` 解码 `{Error string; BaselineSeq int64 \`json:"baseline_seq"\`; BaselineEpoch int64 \`json:"baseline_epoch"\`}` 填 `APIError`；`Push` body 加 `"baseline_epoch": epoch`（其他字段不变）；`Pull` 查询串追加 `&epoch=%d`。
- `epoch.go`：`epochMismatchFromErr`：`var ae *APIError; errors.As(err,&ae)` 且 `ae.Message == "baseline_epoch_mismatch"` → `(ae.BaselineSeq, ae.BaselineEpoch, true)`。
- `engine.go`：
  - `PushOnce`：`res, err := e.Client.Push(ctx, e.ProjectID, SchemaVersion, e.BaselineEpoch, ops)`；`if err != nil { if seq, ep, ok := epochMismatchFromErr(err); ok { return sum, rebindErr(e.ProjectID, NormalizeEpoch(e.BaselineEpoch), NormalizeEpoch(ep), seq) }; return sum, err }`；成功后 `if res.BaselineEpoch != 0 && NormalizeEpoch(res.BaselineEpoch) != NormalizeEpoch(e.BaselineEpoch) { return sum, rebindErr(...) }`。
  - `PullOnce`：`res, err := e.Client.Pull(ctx, e.ProjectID, cursor, limit, e.BaselineEpoch)`；错误处理同上；成功后同响应 epoch 校验。
- `worker.go`：`SyncOnce` 构造 `eng := &Engine{DB: opts.DB, ProjectID: opts.ProjectID, Client: opts.Client, BaselineEpoch: opts.BaselineEpoch}`；`RunWorker` 在 `if err != nil` 分支最前：`if errors.Is(err, ErrRebindRequired) { if opts.OnError != nil { opts.OnError(err) }; <-ctx.Done(); return ctx.Err() }`。
- `engine_test.go` `fakeServer`：增 `epoch int64`（`newFakeServer` 置 1，`newFreshFakeServer` 置 0 → status 返回 1）、`lastPushEpoch, lastPullEpoch int64`、`omitEpoch bool`。`status` 返回 `BaselineEpoch: f.effectiveEpoch()`（0→1）；`push` 解码 `BaselineEpoch` 存入 `lastPushEpoch`；若 `!f.omitEpoch && NormalizeEpoch(req.BaselineEpoch) != f.effectiveEpoch()` → 409 `writeJSONTest(map{"error":"baseline_epoch_mismatch","baseline_seq":f.baseline,"baseline_epoch":f.epoch})`；响应 `PushResult{..., BaselineEpoch: f.effectiveEpoch()}`（`omitEpoch` 时不填 → 0）；`pull` 解析 `epoch` 存 `lastPullEpoch` 同样校验，响应加 `BaselineEpoch`。

- [ ] **Step 1: 写失败测试**

`sync/epoch_test.go`：

```go
func TestPushPullSendEpoch(t *testing.T) {
    // newFakeServer + newTestDB + InitLocal(1) + 插入 1 条 discussion_log + links
    // SyncOnce(WorkerOptions{..., BaselineEpoch: 1})
    // 断言 f.lastPushEpoch==1、f.lastPullEpoch==1 且成功
}
func TestWorkerStopsOnRebindRequired(t *testing.T) {
    // fakeServer epoch=2；DB 开 capture（InitLocal(1)+插入一条待推）
    // OnError 计数 + RunWorker(interval=1ms, BaselineEpoch=1) 在 goroutine 跑
    // 等 ~50ms：OnError 被调 1 次、error 含 "aipmc sync bind --project-id prj_test --yes"
    // 等待期间再等 50ms：OnError 仍为 1（不重试）；cancel → RunWorker 返回 ctx.Err()/nil
}
func TestOldServerOmittedEpochNoFalseRebind(t *testing.T) {
    // f.omitEpoch=true（响应不带 epoch、不校验请求 epoch）→ SyncOnce(BaselineEpoch:1) 成功无错
    // 直接调用 epochMismatchFromErr 对 *APIError{Message:"baseline_epoch_mismatch",...} 返回 ok
}
```

- [ ] **Step 2: 跑测试确认失败**

Run: `GOCACHE=/tmp/gocache-aipmc go test ./sync/ -run 'TestPushPullSendEpoch|TestWorkerStopsOnRebindRequired|TestOldServerOmittedEpochNoFalseRebind' -count=1`
Expected: 编译失败。

- [ ] **Step 3: 实现**（按实现要点；同步更新 fakeServer 与任何受签名影响的测试）

- [ ] **Step 4: 跑测试确认通过**

Run: `GOCACHE=/tmp/gocache-aipmc go test ./sync/ -count=1`
Expected: PASS（含既有 worker/engine 测试；fakeServer 默认 epoch=1 与 `BaselineEpoch` 零值归一化兼容）。

- [ ] **Step 5: Commit**

```bash
git add sync/epoch.go sync/epoch_test.go sync/client.go sync/engine.go sync/worker.go sync/engine_test.go main.go && git commit -m "feat(sync): push/pull 携带 baseline_epoch + 失配返回 ErrRebindRequired，worker 停手

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 9: `sync status` rebind_required + EnableSync epoch 校验

**Files:**
- Modify: `sync/lifecycle.go`（`LocalStatus` 字段、`Status()` 计算、`EnableSync` epoch 判定）
- Modify: `sync_cmd.go`（status 输出增 `rebind_required` / 原因 / 提示）
- Test: `sync/rebind_detect_test.go`（新）

**Interfaces:**
- Consumes: Task 8 的 `NormalizeEpoch`/`RemoteStatus`；Task 7? 无。
- Produces:
  - `LocalStatus` 增 `RebindRequired bool \`json:"rebind_required,omitempty"\``、`RebindReason string \`json:"rebind_reason,omitempty"\``、`RebindHint string \`json:"rebind_hint,omitempty"\``
  - `func (ls *LocalStatus) computeRebind()`（unexported helper 可选）

**实现要点**：
- `Status()` 远端返回后：`if cfg.Enabled && out.Remote != nil { le := NormalizeEpoch(cfg.BaselineEpoch); re := NormalizeEpoch(out.Remote.BaselineEpoch); if re != le { out.RebindRequired = true; out.RebindReason = fmt.Sprintf("server baseline_epoch %d != local %d", re, le) } else if st.Cursor < out.Remote.BaselineSeq { out.RebindRequired = true; out.RebindReason = fmt.Sprintf("local cursor %d behind server baseline_seq %d", st.Cursor, out.Remote.BaselineSeq) }; if out.RebindRequired { out.RebindHint = fmt.Sprintf("stop AIPMC and run: aipmc sync bind --project-id %s --yes", cfg.ProjectID) } }`。
- `EnableSync`：`ownBaseline := sameProject && cfg.BaselineSeq > 0 && cfg.BaselineSeq == st.BaselineSeq && NormalizeEpoch(cfg.BaselineEpoch) == NormalizeEpoch(st.BaselineEpoch)`；`AlreadyReady` 条件加 `&& NormalizeEpoch(cfg.BaselineEpoch) == NormalizeEpoch(st.BaselineEpoch)`；其余报错文案不变（仍指向 `sync bind`）。
- `sync_cmd.go` status：输出 map 增加 `"rebind_required": st.RebindRequired`；若 `st.RebindRequired` 再写 `"rebind_reason"`、`"rebind_hint"`。

- [ ] **Step 1: 写失败测试**

```go
func TestSyncStatusRebindRequired(t *testing.T) {
    // 同 TestEnableSyncIdempotent 套路：fakeServer(epoch=1) + EnableSync 成功
    // f.epoch = 2（模拟 rebaseline，fake status 返回 epoch 2）
    // st, err := Status(ctx, db, root) → st.RebindRequired==true、st.RebindReason 含 "baseline_epoch"、st.RebindHint 含 "aipmc sync bind --project-id prj_test --yes"
    // 恢复 f.epoch = 1 → RebindRequired==false
}
func TestEnableRejectsEpochMismatch(t *testing.T) {
    // EnableSync(epoch 1) 成功 → f.epoch=2 → 再调 EnableSync（同 cfg，Enabled=true）
    // 期望返回 error，包含 "sync bind"（不能静默 AlreadyReady，即使 baseline_seq 数值未变：可让 fake head==baseline==1 覆盖该情形）
}
```

- [ ] **Step 2: 跑测试确认失败**

Run: `GOCACHE=/tmp/gocache-aipmc go test ./sync/ -run 'TestSyncStatusRebindRequired|TestEnableRejectsEpochMismatch' -count=1`
Expected: FAIL（字段不存在/Enable 返回 nil）。

- [ ] **Step 3: 实现**

- [ ] **Step 4: 跑测试确认通过**

Run: `GOCACHE=/tmp/gocache-aipmc go test ./sync/ -count=1 && go build ./...`
Expected: PASS / build ok。

- [ ] **Step 5: Commit**

```bash
git add sync/lifecycle.go sync_cmd.go sync/rebind_detect_test.go && git commit -m "feat(sync): sync status rebind_required + Enable/bind epoch 判定

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 10: `aipmc sync bind` 缺省参数从 `.pmai/sync.json` 取

**Files:**
- Modify: `sync_cmd.go`（bind 分支 + 新 helper `resolveBindFlags`）
- Test: `sync_cmd_test.go`（新）

**Interfaces:**
- Produces: `func resolveBindFlags(cfg syncpkg.Config, serverURL, token, projectID string) (string, string, string)`
  - 空 `serverURL` → `cfg.ServerURL`；空 `projectID` → `cfg.ProjectID`；空 `token` → `syncpkg.ResolveToken(cfg)`（内部已按 env → cfg.Token → 凭据库）；显式非空 flag/env 优先。

**实现要点**：
- bind 分支：解析 flags 后 `cfg, _ := syncpkg.LoadConfig(projectRoot)`；`server, token, pid := resolveBindFlags(cfg, *serverURL, *token, *projectID)`；替换原 `if *projectID == ""` 报错与 `CredentialToken()` 回退；`--project-id` 空且 cfg 也无 → 仍报 `sync bind: --project-id is required`。
- 注意 flag 默认值 `--server` 仍取 `os.Getenv("AIPMC_SYNC_SERVER")`、`--token` 仍取 `os.Getenv("AIPMC_SYNC_TOKEN")`（env 视为显式）。

- [ ] **Step 1: 写失败测试**

`sync_cmd_test.go`：

```go
func TestResolveBindFlags(t *testing.T) {
    cfg := syncpkg.Config{ServerURL: "http://cfg", ProjectID: "prj_cfg", Token: "tok_cfg"}
    // 全空 → 用 cfg 三者
    s, tok, p := resolveBindFlags(cfg, "", "", "")
    if s != "http://cfg" || tok != "tok_cfg" || p != "prj_cfg" { t.Fatalf("got %q %q %q", s, tok, p) }
    // 显式 flag 优先
    s, tok, p = resolveBindFlags(cfg, "http://flag", "tok_flag", "prj_flag")
    if s != "http://flag" || tok != "tok_flag" || p != "prj_flag" { t.Fatalf("got %q %q %q", s, tok, p) }
    // env token 优先于 cfg.Token（ResolveToken 语义）
    t.Setenv("AIPMC_SYNC_TOKEN", "tok_env")
    _, tok, _ = resolveBindFlags(cfg, "", "", "")
    if tok != "tok_env" { t.Fatalf("token = %q", tok) }
}
```

- [ ] **Step 2: 跑测试确认失败**

Run: `GOCACHE=/tmp/gocache-aipmc go test . -run TestResolveBindFlags -count=1`
Expected: 编译失败（未定义）。

- [ ] **Step 3: 实现**

- [ ] **Step 4: 跑测试确认通过**

Run: `GOCACHE=/tmp/gocache-aipmc go test . -run TestResolveBindFlags -count=1 && go build ./...`
Expected: PASS / build ok。

- [ ] **Step 5: Commit**

```bash
git add sync_cmd.go sync_cmd_test.go && git commit -m "feat(cli): sync bind 缺省 project/server/token 取本地 sync.json

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 11: `db.migrateSync` 的 baseline_seq 种子修复

**Files:**
- Modify: `db/db.go`（`migrateSync(d, repoRoot)`；读 `.pmai/sync.json`；4 处 seed `1` → 参数；更新注释）
- Modify: `db/sync_schema_test.go`（调用点签名 + 新测试）

**Interfaces:**
- Produces: `func migrateSync(d *sql.DB, repoRoot string) error`（unexported；`ensureSchema` 传 `repoRoot`）；`func syncBaselineSeqFromConfig(repoRoot string) int64`（读 `<repoRoot>/.pmai/sync.json` 的 `baseline_seq`；缺失/解析失败/≤0/`repoRoot==""` → 1）

**实现要点**：
- `ensureSchema` 调用 `migrateSync(d, repoRoot)`；`db/sync_schema_test.go` 两处 `migrateSync(d)` 改 `migrateSync(d, "")`。
- 4 条 seed INSERT（tasks / task_notes / commits / commit_tasks）把字面量 `1` 改 `?` 并传 `baseSeq`；v11/v12/v13 注释里 “Assumes M2's baseline_seq==1…” 改为“基线版本取自本地 `.pmai/sync.json`（缺省 1）”。

- [ ] **Step 1: 写失败测试**

`db/sync_schema_test.go` 增：

```go
func TestMigrateSyncSeedsFromSyncJSONBaseline(t *testing.T) {
    d := openDBT(t)
    if err := EnsureSchema(d); err != nil { t.Fatal(err) }
    // 准备一条 tasks 与一条完整 hash commit + commit_tasks 行（同既有 seed 测试的写法）
    // ...
    mustExecT(t, d, `UPDATE _aipmc_sync_state SET cursor=1 WHERE id=1`)
    root := t.TempDir()
    if err := os.MkdirAll(filepath.Join(root, ".pmai"), 0o755); err != nil { t.Fatal(err) }
    if err := os.WriteFile(filepath.Join(root, ".pmai", "sync.json"), []byte(`{"baseline_seq": 5}`), 0o600); err != nil { t.Fatal(err) }
    if err := migrateSync(d, root); err != nil { t.Fatal(err) }
    var version int64
    if err := d.QueryRow(`SELECT version FROM _aipmc_sync_revisions WHERE table_name='tasks' AND record_key='["t1"]'`).Scan(&version); err != nil || version != 5 { t.Fatalf("tasks seed version = %d %v, want 5", version, err) }
    // 再跑一次 migrateSync(d, "")：已存在不覆盖，仍为 5
}
```

- [ ] **Step 2: 跑测试确认失败**

Run: `GOCACHE=/tmp/gocache-aipmc go test ./db/ -run TestMigrateSyncSeedsFromSyncJSONBaseline -count=1`
Expected: 编译失败（签名未变/行为为 1）。

- [ ] **Step 3: 实现**

- [ ] **Step 4: 跑测试确认通过**

Run: `GOCACHE=/tmp/gocache-aipmc go test ./db/ -count=1`
Expected: PASS（含既有 `TestMigrateSyncSeedsExistingTasksAtBaseline`）。

- [ ] **Step 5: Commit**

```bash
git add db/db.go db/sync_schema_test.go && git commit -m "fix(db): migrateSync 种子版本改读 sync.json baseline_seq（去掉 baseline_seq==1 假设）

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 12: 客户端 Bind rebind 检测 + 下载 epoch 校验 + 非同步表/local-only 保留

**Files:**
- Create: `sync/rebind.go`（`RebindSummary`、`rebindNonSyncedTables`、`isRebindScenario`、`applyRebindPreservation` 第一步）
- Modify: `sync/lifecycle.go`（`Bind`；`BindResult` 增 `Rebind *RebindSummary \`json:"rebind,omitempty"\``）
- Modify: `sync/client.go`（`DownloadBaseline` 返回 `(sha string, epoch int64, err error)`，读响应头 `X-Baseline-Epoch`）
- Test: `sync/rebind_test.go`（新）、`sync/engine_test.go`（fakeServer baseline 响应头加 `X-Baseline-Epoch`）

**Interfaces:**
- Consumes: Task 8 `NormalizeEpoch`；Task 9 `LocalStatus`；Task 3–7 服务端新头（fake server 也补）。
- Produces:
  - `type RebindSummary struct { NonSyncedTables []string \`json:"non_synced_tables,omitempty"\`; LocalOnlyRows int \`json:"local_only_rows"\`; ReplayedOps int \`json:"replayed_ops"\`; Inserted int \`json:"inserted"\`; Updated int \`json:"updated"\`; Deleted int \`json:"deleted"\`; Merged int \`json:"merged"\`; LocalWins int \`json:"local_wins"\`; Conflicts int \`json:"conflicts"\`; Dropped int \`json:"dropped"\` }`
  - `var rebindNonSyncedTables = []string{...}`（Global Constraints 清单）
  - `func isRebindScenario(cfg Config, st RemoteStatus, localExists bool) bool`
  - `func applyRebindPreservation(db *sql.DB, oldDBPath string, projectRoot string, baselineSeq int64) (RebindSummary, error)`（Task 12 先做非同步表 + local-only + FTS 重建；Task 13 补 outbox 重放）
  - `Client.DownloadBaseline(ctx, projectID, destPath) (string, int64, error)`（新签名）

**Bind 改动（按序）**：
1. 下载基线后：`_, dlEpoch, err := client.DownloadBaseline(...)`；若 `NormalizeEpoch(dlEpoch) != NormalizeEpoch(st.BaselineEpoch)` → `return res, fmt.Errorf("baseline epoch changed during download (got %d, status %d); retry `aipmc sync bind`", dlEpoch, st.BaselineEpoch)`。
2. 在确认/归档前取 `cfg, err := LoadConfig(opts.ProjectRoot)`；算 `localExists := statErr == nil`；`rebind := isRebindScenario(cfg, st, localExists)`。
3. 若 `rebind && !opts.HardDiscard`：在 swap 之前把旧库升级到当前 schema：`olddb, err := pmdb.OpenProject(opts.ProjectRoot); if err != nil { return res, err }; olddb.Close()`。
4. 现有 swap/归档逻辑不变（`res.ArchivedTo` 记录归档路径）。
5. `InitLocal(updb, st.BaselineSeq)` 之后：若 `rebind && !opts.HardDiscard`：`sum, err := applyRebindPreservation(updb, res.ArchivedTo, opts.ProjectRoot, st.BaselineSeq)`；错误要包含归档路径提示；`res.Rebind = &sum`。
6. 现有写 cfg（含 `BaselineEpoch = st.BaselineEpoch`）不变。

**applyRebindPreservation（Task 12 部分）**：
- `conn, err := db.Conn(ctx)`；`conn.ExecContext(ctx, "ATTACH DATABASE ? AS old", oldDBPath)`；`defer conn.ExecContext(ctx, "DETACH DATABASE old")`。**必须用单个 `*sql.Conn`**（ATTACH 是连接级的）。
- `tx, _ := conn.BeginTx(ctx, nil)`；同一 tx 内做下面所有写。
- 非同步表：对 `rebindNonSyncedTables` 中每表，若 main 与 old 都存在（查 `sqlite_master`）：校验列集合一致（`PRAGMA table_info` 同名同序，否则 error）；`DELETE FROM main."<t>"`；`INSERT INTO main."<t>" SELECT * FROM old."<t>"`；`sum.NonSyncedTables = append(..., t)`（仅当 old 行数 > 0 也可；按表存在记录即可）。
- local-only 行：
  - `INSERT OR REPLACE INTO main.commits SELECT * FROM old.commits WHERE NOT (length(commit_hash) IN (40,64) AND commit_hash NOT GLOB '*[^0-9a-f]*')`，`RowsAffected` 累加 `sum.LocalOnlyRows`。
  - `INSERT OR REPLACE INTO main.commit_tasks SELECT * FROM old.commit_tasks ct WHERE NOT EXISTS (SELECT 1 FROM old.commits c WHERE c.id=ct.commit_id AND length(c.commit_hash) IN (40,64) AND c.commit_hash NOT GLOB '*[^0-9a-f]*')`，累加 `sum.LocalOnlyRows`。
- `tx.Commit()`。
- `pmdb.RebuildFTS5Index(db)`。
- 返回 summary。

fakeServer：`baseline` case 响应头加 `X-Baseline-Epoch`（`strconv.FormatInt(f.effectiveEpoch(), 10)`）；新增 `downloadEpochOverride int64`（非 0 时 header 用它，测 mismatch）。

- [ ] **Step 1: 写失败测试**

`sync/rebind_test.go`：

```go
func TestIsRebindScenario(t *testing.T) {
    cfg := Config{ProjectID: "p", ServerURL: "http://s", BaselineEpoch: 1}
    st := RemoteStatus{BaselineEpoch: 2, HasBaseline: true}
    if !isRebindScenario(cfg, st, true) { t.Fatal("want rebind") }
    if isRebindScenario(cfg, RemoteStatus{BaselineEpoch: 1}, true) { t.Fatal("same epoch") }
    if isRebindScenario(cfg, st, false) { t.Fatal("no local db") }
    if isRebindScenario(Config{ProjectID: "other", ServerURL: "http://s", BaselineEpoch: 1}, st, true) { t.Fatal("other project") }
    if isRebindScenario(Config{ProjectID: "p", ServerURL: "http://s", BaselineEpoch: 0}, st, true) { t.Fatal("never synced") }
}
func TestBindRebindPreservesNonSyncedAndLocalOnly(t *testing.T) {
    // fakeServer(epoch=1) + EnableSync 建 A 项目（baseline 1 行 discussion_log/link）
    // A 本地写入：INSERT bugs(...), decisions(...)（非同步表）；INSERT commits 一行短 hash 'abc123'（不经 store，直接 SQL）
    // 模拟 rebaseline：f.epoch = 2; f.baseline = f.head
    // Bind(AllowDiscard: true, 同 project/server/device) → 成功
    // 断言：新 DB 中 bugs/decisions 行还在；commits 短 hash 行还在；res.Rebind != nil 且 LocalOnlyRows >= 1、NonSyncedTables 含 "bugs"；
    //      LoadConfig(root).BaselineEpoch == 2；归档文件存在（res.ArchivedTo）。
}
func TestBindRejectsBaselineEpochMismatch(t *testing.T) {
    // 同上前置；f.downloadEpochOverride = 99 → Bind 返回 error 含 "retry"
}
```

（`sync/rebind_test.go` 里的旧/新库 fixture 后续 Task 13 复用；提前把 helper 名定为 `newRebindFixture(t) (oldPath, root string)` 可留到 Task 13 写，本任务测 `Bind` 层即可。）

- [ ] **Step 2: 跑测试确认失败**

Run: `GOCACHE=/tmp/gocache-aipmc go test ./sync/ -run 'TestIsRebindScenario|TestBindRebindPreservesNonSyncedAndLocalOnly|TestBindRejectsBaselineEpochMismatch' -count=1`
Expected: 编译失败/FAIL。

- [ ] **Step 3: 实现**（按上述；注意 `DownloadBaseline` 新签名要同步改 `lifecycle.go` 调用点与任何测试调用点——`grep -rn "DownloadBaseline(" sync/`）

- [ ] **Step 4: 跑测试确认通过**

Run: `GOCACHE=/tmp/gocache-aipmc go test ./sync/ -count=1`
Expected: PASS。

- [ ] **Step 5: Commit**

```bash
git add sync/rebind.go sync/rebind_test.go sync/lifecycle.go sync/client.go sync/engine_test.go && git commit -m "feat(sync): Bind rebind 检测 + 下载 epoch 校验 + 非同步表/local-only 保留

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 13: 客户端 Bind outbox 重放（append-only / field3 / lww / 冲突 / txn_id）

**Files:**
- Modify: `sync/rebind.go`（追加重放实现；模块内辅助函数也放这里）
- Test: `sync/rebind_replay_test.go`（新）

**Interfaces:**
- Consumes: Task 12 `applyRebindPreservation`/`RebindSummary`；现有 `specFor`、`field3MergeTable`、`validateMergedRow`、`parseJSONObject`、`jsonPayloadsEqual`、`applyChange`、`keySQL`、`tableColumns`、`rowJSONByKey` 风格、`quoteIdent`、`boolInt`、`u.NowISO()`、`NewID`。
- Produces（unexported helpers，供测试直接调用）：
  - `func rebindRowJSONTx(tx *sql.Tx, schema string, spec tableSpec, key string) (*string, error)`（`SELECT json_object(cols...) FROM "<schema>"."<table>" WHERE json_array(pk...)=?`）
  - `func rebindPlanReplay(...)`（结构由实现定，可不导出；测试只走 `applyRebindPreservation` 黑盒）

**重放算法（实现要点，逐字对应设计 §5.3）**：
1. 读旧 outbox：`SELECT r.rowid, op_id, table_name, record_key, op, base_version, payload_json, txn_id FROM old._aipmc_sync_outbox ORDER BY rowid`；按 `(table,key)` 合并取**最后一行**（latest），并记录 first-seen 顺序 `order []keyRef` 与该 key 合并组内任意非空 `txn_id`（latest 优先，否则任取）。
2. 读旧 revisions：`SELECT table_name, record_key, base_json FROM old._aipmc_sync_revisions` → `ancestor[table|key] *string`。
3. 逐 key（按 `order`）：
   - `spec, ok := specFor(table)`；`!ok` → `Dropped++`，continue。
   - `remote := rebindRowJSONTx(tx, "main", spec, key)`；`local := rebindRowJSONTx(tx, "old", spec, key)`；`anc := ancestor[...]`。
   - **capture=="key"（append-only）**：
     - `local == nil` → dropped++，continue。
     - `remote == nil` → `applyChange(tx, spec, Change{Table: table, Key: key, Op: "update", Payload: local})`；入队 outbox `insert` base 0 payload NULL；`Inserted++`。
     - `remote != nil`：
       - `table == "task_notes"` → dropped++（或直接不计数？计入 `Dropped`）。
       - 否则（discussion_log）：`jsonPayloadsEqual(*local, *remote)` → dropped++；否则 `applyChange` local 行 + 入队 `update` base=baselineSeq payload NULL；`Updated++`。
   - **capture=="full"**：
     - `op := latest.op`；`isDelete := op == "delete" || local == nil`。
     - `remote == nil`：`isDelete` → dropped++；否则 `applyChange(local)` + 入队 `insert` base 0 payload=*local；`Inserted++`。
     - `remote != nil`：
       - `isDelete`：`anc != nil && jsonPayloadsEqual(*remote, *anc)` → `applyChange(delete)`；revision `(table,key)` upsert `version=baselineSeq, deleted=1, base_json=NULL`；入队 `delete` base=baselineSeq payload NULL；`Deleted++`；否则 → `enqueueConflict`（见下，local 为 nil 的 delete 冲突，工作行保留 remote）。
       - 非 delete：
         - `jsonPayloadsEqual(*local, *remote)` → dropped++。
         - `anc != nil && jsonPayloadsEqual(*remote, *anc)` → 本地胜：`applyChange(local)` + 入队 `update` base=baselineSeq payload=*local；`LocalWins++`。
         - 否则：若 `spec.conflict == "field3"`：`baseMap`（anc 非空则 `parseJSONObject(*anc)`，否则空 map）；`localMap`/`remoteMap` 解析；`cols := tableColumns(tx, spec.name)`；`merged, fields, err := field3MergeTable(table, baseMap, localMap, remoteMap, cols)`；若 `len(fields)==0` 再对 `mergedMap` 跑 `validateMergedRow(table, mergedMap)`（有违例 → 把违例字段并入 fields）。`len(fields)==0` → `applyChange(update, merged)` + 入队 `update` base=baselineSeq payload=merged；`Merged++`。否则 → `enqueueConflict(local, remote, fields, txnID)`。
         - `spec.conflict != "field3"`（links lww）：→ `enqueueConflict(local, remote, nil, txnID)`。
         - `enqueueConflict`：`applyChange(local)` 使工作行=local；新 `opID := NewID("op")`；入队 outbox `update` base=baselineSeq payload=*local `txn_id`（暂存，见步骤 4) `op_id=opID`；插 `_aipmc_sync_conflicts`：`id="conf-"+opID, table_name, record_key, op_id=opID, base_version=baselineSeq, local_json=local, remote_json=remote, remote_version=baselineSeq, fields_json=json.Marshal(fields) 或 "", created_at=u.NowISO()`；更新 revision：`INSERT ... (table,key,version,deleted,base_json) VALUES (?,?,?,0,anc) ON CONFLICT DO UPDATE SET version=excluded.version, deleted=0, base_json=excluded.base_json`（`anc` 为 nil 时写 NULL）；`Conflicts++`。
         - 注意：Task 12 的 `InitLocal` 已为 remote 存活行写了 `version=baselineSeq, base_json=remote`；上面的 conflict 更新用 `anc` 覆盖 base_json（`ResolveConflictSelect` 需要祖先）；非冲突分支无需改 revision（保持 baselineSeq/remote 正确）。
4. **txn_id 处理**：先按 key 记录 `replayed` 结果（含其原 `txn_id` 与是否 conflict）。对原 `txn_id` 分组（non-empty）：若该 txn 任一 key 的结果是 conflict（`Conflict++`/冲突入队）→ 所有该 txn 的入队行 `txn_id=''`；否则保留原 `txn_id`。入队行按步骤 3 的 `order` 顺序执行 INSERT（保证组内相对顺序）。
5. `RebindSummary.ReplayedOps = Inserted+Updated+Deleted+Merged+LocalWins+Conflicts`（按入队行数计数，即 `len(enqueued)` 更直接）。
6. 提交 tx、DETACH、`RebuildFTS5Index` 不变（Task 12 已接入）。

- [ ] **Step 1: 写失败测试**

`sync/rebind_replay_test.go`，先建共用夹具 helper：

```go
// newReplayDBs 在 t.TempDir() 建两库：
//   main（新基线）：pmdb.Bootstrap()->OpenProject；初始化 _aipmc_sync_state(enabled=1,cursor=N) 等由 InitLocal 完成；
//   直接写入基线行，例如 tasks t1/t2、links 一行、discussion_log d1、task_notes n1、commits（本地短 hash 行 + 全 hash 行）
//   old：另一个 pmdb 库（原生 sqlite 文件，建同 schema 通过 pmdb.Bootstrap+OpenProject 后用不同 PMAI_HOME）写入：
//   _aipmc_sync_revisions(base_json=祖先) + _aipmc_sync_outbox 行
// 返回 (mainDB, oldPath)
```

测试用例与断言：
- `TestRebindReplayAppendOnly`：
  - old outbox 两行同 key `["d9"]`（insert 后 update，最新 op=update）；main 无 d9、old 有 d9 行 → 断言 main 有 d9 行；`_aipmc_sync_outbox` 恰 1 行 `op='insert' AND base_version=0 AND table_name='discussion_log'`。
  - task_notes `["n1"]`（main 已有）有 outbox insert → 被丢弃（无新 outbox 行；main n1 仍是基线值）。
  - discussion_log `["d1"]`（main 已有、old 改 metadata）outbox update → main d1 行更新为 local；outbox 1 行 `op='update' AND base_version=N AND payload_json IS NULL`。
- `TestRebindReplayField3`：
  - tasks `["t1"]` main 有 base（ancestor 同 remote）、old 改 title → outbox update base=N payload 含新 title；main t1.title 更新。
  - tasks `["t2"]` 两端都改不同字段（old 改 title；main 基线 title 不变但假设 ancestor 不同——构造 ancestor 与 remote 不同：remote 已改 status，anc 旧 status，local 改 title）→ 自动合并：main 行 title=local/status=remote；outbox 1 行 base=N payload=merged。
  - tasks `["t3"]` 两端都改同字段不同值 → 冲突：`_aipmc_sync_conflicts` 1 行（id 前缀 `conf-`、fields_json 含该字段、remote_version=N）；outbox 1 行 base=N；调用 `ResolveConflictSelect(db, id, map[string]string{field: "local"})` 成功 → 冲突清空、outbox payload 变 local、base=N。
  - tasks `["t4"]` 本地 delete，ancestor==remote → main t4 行删除、outbox delete base=N、revision deleted=1；tasks `["t5"]` 本地 delete 但 remote!=ancestor → 冲突记录 1 行（local_json NULL）。
  - 远端无该行（tasks `["t6"]` outbox insert）→ main 插入 t6、outbox insert base=0 payload 非空。
- `TestRebindReplayLinksLWW`：links 两端改不同 note → 冲突记录；`ResolveConflict(db, id, ResolveAcceptRemote)` 后冲突消失、outbox 清空、main 行为 remote。
- `TestRebindReplayTxnID`：
  - 两 key 同 txn_id（如 commits 全 hash + commit_tasks）：old outbox 两行同 `txn_id="tx1"`，远端均无 → 新 outbox 两行 `txn_id="tx1"`，且按原 relative 顺序（commit 行 rowid 小在 commit_tasks 前）。
  - 再将 commit_tasks 那 key 设为冲突（main 已有该 relation 且 remote!=anc）→ 重放后：非冲突行 `txn_id=''`、冲突行 `txn_id=''`。
- `TestRebindSummary`：对一次混合夹具断言 `sum.ReplayedOps`、`Inserted/Updated/Deleted/Merged/LocalWins/Conflicts/Dropped` 非零计数与预期一致。

- [ ] **Step 2: 跑测试确认失败**

Run: `GOCACHE=/tmp/gocache-aipmc go test ./sync/ -run 'TestRebindReplay|TestRebindSummary' -count=1`
Expected: FAIL（outbox 重放未实现，outbox/conflicts 断言为 0）。

- [ ] **Step 3: 实现**（按重放算法；注意 `applyChange` 需要 `spec`，`tableColumns(tx, ...)` 读取 main 表列）

- [ ] **Step 4: 跑测试确认通过**

Run: `GOCACHE=/tmp/gocache-aipmc go test ./sync/ -count=1 && go vet ./sync/`
Expected: PASS / vet 干净。

- [ ] **Step 5: Commit**

```bash
git add sync/rebind.go sync/rebind_replay_test.go && git commit -m "feat(sync): rebind 时 pending outbox 按表类重放（field3 合并 / lww 冲突 / txn 组）

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 14: 真实服务端 E2E `TestRealServerRebaselineE2E`

**Files:**
- Modify: `sync/e2e_real_test.go`（新增测试 + 小 helper `postRebaseline(t, baseURL, token, projectID)` 用 `http.Post` 带 Bearer 发 `{"confirm":true}`，非 200 fatal）
- Test: 同上

**Interfaces:**
- Consumes: 全部前序任务；现有 `startRealServer`/`waitForHealth`/`assertState`/`assertRow`/`assertCount`/`execT`。
- Produces: 无（测试）。

**场景（按设计 §8）**：
1. `AIPMC_REAL_E2E != "1"` 或 `testing.Short()` → skip；`baseURL, _ := startRealServer(t)`；`token="e2e-token-20261228"`、projectID `prj_rebaseline`。
2. A（`PMAI_HOME=rootA/.pmai`，`pmdb.Bootstrap`）写 2 条 task + 1 条 bug（非同步表）；`EnableSync`（device_id `dev_a`）。
3. B `Bind` 空本机（device_id `dev_b`）。
4. A 用 `store.CreateCommit` 建全 hash commit + 关联 task-1；B 建一条 task（走 store 或 SQL 触发器）——分别 `SyncOnce`（`WorkerOptions{Pause:2ms}`）同步几轮，让 `head_seq > baseline_seq`。
5. `postRebaseline(t, baseURL, token, projectID)`：断言响应 `baseline_epoch==2`、`baseline_seq==旧 head_seq`（先 GET status 记录 oldHead）。
6. 旧 epoch 设备：A/B `SyncOnce`（`BaselineEpoch: 1` 从 `LoadConfig(root).BaselineEpoch` 取）→ `errors.Is(err, ErrRebindRequired)`；`Status(ctx, db, root)` → `RebindRequired==true`、hint 含 `aipmc sync bind --project-id prj_rebaseline --yes`。
7. B 制造 rebind 前本地数据（关 worker/不 sync）：
   - 本地未推 outbox：`INSERT INTO tasks(...)`（触发生成 outbox，或 `store` 路径写 task）；
   - 本地 short hash commit：`INSERT INTO commits(id,...,commit_hash='deadbeef',...)`（空/短 hash 不触发 outbox）；
   - 本地 `INSERT INTO bugs(...)`。
8. B `Bind(ctx, BindOptions{... AllowDiscard:true})`（rebind）：断言成功、`res.Rebind != nil`、`res.Rebind.LocalOnlyRows>=1`、`res.Rebind.NonSyncedTables` 含 `"bugs"`、`res.Rebind.ReplayedOps>=1`；`LoadConfig(rootB).BaselineEpoch==2`；新库有本地 bug、short-hash commit、本地 task 行。
9. B `SyncOnce`（`BaselineEpoch:2`）推送重放 op → 成功；A 也 `Bind --yes` rebind 后 `SyncOnce`（epoch 2）→ 拉取收敛；断言 A 看到 B 的 task/relation（用 count 断言）。
10. 新设备 C：`Bind` 空本机（device `dev_c`）→ `LoadConfig` 的 `BaselineSeq==newSeq`、`BaselineEpoch==2`；`SyncOnce` 成功；DB 中能看到上述数据。
11. 断言下载 baseline SHA 校验（Bind 内部已做）；`GET /sync/status` 的 `changes_count` 与 `head_seq-baseline_seq` 一致（small helper 可选）。

- [ ] **Step 1: 写测试**

按场景写成 `TestRealServerRebaselineE2E`（结构照 `TestRealServerCommitsSyncE2E`：`home := t.TempDir(); t.Setenv("HOME", home)`，每个设备用独立 `PMAI_HOME` 子目录；注意测试结束 `db.Close()`）。

- [ ] **Step 2: 跑测试确认失败**

Run: `AIPMC_REAL_E2E=1 GOCACHE=/tmp/gocache-aipmc go test ./sync/ -run TestRealServerRebaselineE2E -count=1 -v`
Expected: 在场景 5/6 失败（端点/epoch 未实现前；实现完成后此步应只用于确认 TDD 红灯——若前序任务都已落地，测试首跑即过也可接受，但不得跳过场景断言）。

- [ ] **Step 3: 修复暴露的问题**（若失败点属于前序任务实现缺口，回到对应任务补测试+实现，而不是在 E2E 里绕过）

- [ ] **Step 4: 跑测试确认通过**

Run: `AIPMC_REAL_E2E=1 GOCACHE=/tmp/gocache-aipmc go test ./sync/ -run TestRealServerRebaselineE2E -count=1 -v`
Expected: PASS。

- [ ] **Step 5: Commit**

```bash
git add sync/e2e_real_test.go && git commit -m "test(sync): 真实服务端 rebaseline/epoch/rebind 端到端 E2E

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```

---

### Task 15: 文档更新与全量回归

**Files:**
- Modify: `docs/SYNC.md`（新增 §11 rebaseline/epoch/rebind/保留期；更新 §7/§8 相关表述）
- Modify: `../aipmc-server/M2-DESIGN.md`（§8 保留期/rebaseline 改为已实现；§11；§10.5 baseline_seq 注记）
- Modify: `../aipmc-server/M2B-COMMITS-DESIGN.md`（§7 已知限制移除 rebaseline/baseline_seq==1 条目）
- Modify: `../aipmc-server/M3-REBASELINE-DESIGN.md`（状态改「已实现」+ 落地 commit 列表）

**Interfaces:** 无代码接口。

**要点**：
- `docs/SYNC.md` 增：
  - rebaseline 用法：`aipmc-server sync rebaseline --server URL --token TOKEN --project-id ID [--yes]`（无 `--yes` 预览；会强制所有旧 epoch 设备 rebind；操作流程：设备侧确认 outbox 空 → rebaseline → 各设备 `aipmc sync bind --yes`（已归档保留重放））。
  - 协议：push body `baseline_epoch` / pull `epoch`；409 `baseline_epoch_mismatch`；响应 `baseline_epoch`；0→1 归一化；schema 仍 v13；旧客户端在 rebaseline 后报错需升级 rebind。
  - 客户端：`sync status` 的 `rebind_required`/`rebind_reason`/`rebind_hint`；worker 在失配后停手；`sync bind --yes` 的 rebind 保留语义（非同步表、local-only 行、outbox 重放/冲突）与 `--discard-local` 差异；`bind` 缺省取 `sync.json`。
  - changes 保留期：只告警、`--changes-warn-rows`（默认 50000，0 关）、status 的 `changes_count/changes_bytes/changes_warn/changes_warn_rows`；GC 仅显式 rebaseline。
  - 回滚/恢复：rebaseline 崩溃由 `openSync` 自动收敛（`rebaseline.pending.json`）。
  - 部署约束：仅支持单进程 `aipmc-server serve`（多进程共享 data-dir 不在支持面）。
- `M2-DESIGN.md`：§8「保留期 / rebaseline」段改为已实现并指到 `M3-REBASELINE-DESIGN.md`；§11 M3 行;§10.5 的 “假设 M2 baseline_seq==1” 注记改为“已改读 `.pmai/sync.json` 并加 epoch 护栏（见 M3-REBASELINE-DESIGN §6）”。
- `M2B-COMMITS-DESIGN.md` §7 已知限制把 rebaseline/epoch 未实现那条替换为指向新设计。
- `M3-REBASELINE-DESIGN.md` 顶部状态行改「已批准并实现（2026-12-29）」并列出实现 commit 号。

- [ ] **Step 1: 改文档**（按要点）
- [ ] **Step 2: 全量回归**

Run（aipmc 仓）：`GOCACHE=/tmp/gocache-aipmc ./scripts/regression.sh`
Expected: 全绿。
Run（aipmc-server 仓）：`cd ../aipmc-server && GOCACHE=/tmp/gocache-aipmc go test ./... -count=1`
Expected: 全绿。
Run（真实 E2E）：`AIPMC_REAL_E2E=1 AIPMC_SYNC_DRILL_DB=/tmp/m1a-drill/m2src.db GOCACHE=/tmp/gocache-aipmc ./scripts/regression.sh`
Expected: 全绿（若 `/tmp/m1a-drill/m2src.db` 不存在，按 `docs/SYNC.md` 说明跳过并记录）。

- [ ] **Step 3: Commit**

```bash
git add docs/SYNC.md && git commit -m "docs(sync): rebaseline/epoch/rebind 与 changes 保留期告警

Co-Authored-By: Claude Code <noreply@anthropic.com>"
cd ../aipmc-server && git add M2-DESIGN.md M2B-COMMITS-DESIGN.md M3-REBASELINE-DESIGN.md && git commit -m "docs: 标记 rebaseline/epoch 与保留期已实现

Co-Authored-By: Claude Code <noreply@anthropic.com>"
```
