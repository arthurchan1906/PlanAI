// Package db provides database connection, schema management, and config.
package db

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"aipmc/u"

	"modernc.org/sqlite"
)

// ── Path resolution ───────────────────────────────────────────────────

// SCHEMA_VERSION is the persistent schema version marker stored in
// SQLite's PRAGMA user_version. Every time the schema or migrations
// change, bump this — connections with user_version >= this skip the
// (expensive, write-lock-acquiring) EnsureSchema DDL entirely.
const SCHEMA_VERSION = 17

// schemaUpToDate reports whether the database at d already has the
// current schema version, so we can skip the DDL pass on hot paths.
func schemaUpToDate(d *sql.DB) (bool, error) {
	v, err := schemaVersion(d)
	if err != nil {
		return false, err
	}
	return v >= SCHEMA_VERSION, nil
}

// schemaVersion reads the persistent schema marker (PRAGMA user_version).
func schemaVersion(d *sql.DB) (int, error) {
	var v int
	if err := d.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

// SchemaVersionOf returns the DB's persistent schema marker (PRAGMA
// user_version). Exported for diagnostics such as `aipmc doctor`.
func SchemaVersionOf(d *sql.DB) (int, error) { return schemaVersion(d) }

// FindPath locates the main database file.
func FindPath() (string, error) {
	if dir := os.Getenv("PMAI_HOME"); dir != "" {
		return filepath.Join(dir, "data", "pmai.db"), nil
	}
	cwd, _ := os.Getwd()
	for dir := cwd; dir != "/" && dir != "."; {
		pmaiDir := filepath.Join(dir, ".pmai")
		if info, err := os.Stat(pmaiDir); err == nil && info.IsDir() {
			return filepath.Join(pmaiDir, "data", "pmai.db"), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return filepath.Join(cwd, ".pmai", "data", "pmai.db"), nil
}

// ProjectRoot 从库路径推导项目根（M1a 对账，8/26 C2 单点统一——proxy 日志 project=
// 与 eval 过滤基准同源 FindPath 结果）：
// <proj>/.pmai/data/pmai.db → <proj>（Dir² 停在 <proj>/.pmai，Base==.pmai 取父）；
// <PMAI_HOME>/data/pmai.db（env 模式，无 .pmai 层）→ <PMAI_HOME>。
// 注：pmai.db 在 data/ 子目录，Dir² 推导会少一层停在 .pmai（8/26 实测错值根因）。
func ProjectRoot(dbPath string) string {
	dir := filepath.Dir(filepath.Dir(dbPath))
	if filepath.Base(dir) == ".pmai" {
		return filepath.Dir(dir)
	}
	return dir
}

// ProjectDBPath returns the database path for an explicit project root.
// It checks the standard <root>/.pmai/data/pmai.db layout first, then the
// env-mode layout where the project root itself is PMAI_HOME and the database
// lives at <root>/data/pmai.db.
func ProjectDBPath(projectRoot string) string {
	if projectRoot == "" {
		if p, err := FindPath(); err == nil {
			return p
		}
		return ""
	}
	standard := filepath.Join(projectRoot, ".pmai", "data", "pmai.db")
	if _, err := os.Stat(standard); err == nil {
		return standard
	}
	if absRoot, err := filepath.Abs(projectRoot); err == nil {
		if dir := os.Getenv("PMAI_HOME"); dir != "" {
			if absDir, aerr := filepath.Abs(dir); aerr == nil && absDir == absRoot {
				return filepath.Join(dir, "data", "pmai.db")
			}
		}
	}
	envLayout := filepath.Join(projectRoot, "data", "pmai.db")
	if _, err := os.Stat(envLayout); err == nil {
		return envLayout
	}
	return standard
}

// RuntimeDir locates the .pmai directory.
func RuntimeDir() (string, error) {
	if dir := os.Getenv("PMAI_HOME"); dir != "" {
		return dir, nil
	}
	cwd, _ := os.Getwd()
	for dir := cwd; dir != "/" && dir != "."; {
		pmaiDir := filepath.Join(dir, ".pmai")
		if info, err := os.Stat(pmaiDir); err == nil && info.IsDir() {
			return pmaiDir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return filepath.Join(cwd, ".pmai"), nil
}

// OpenPath opens a specific database file using the standard pragmas and
// schema guard/upgrade. Unlike OpenProject it does not assume the file lives
// at <project>/.pmai/data/pmai.db (e.g. PMAI_HOME=<dir> env mode, where the
// file is <PMAI_HOME>/data/pmai.db).
func OpenPath(dbPath string) (*sql.DB, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("PMAI database not found: %s — run aipmc init first", dbPath)
	}
	return openAt(dbPath)
}

// OpenProject opens the database for a specific project path,
// falling back to cwd-based resolution when projectPath is empty.
func OpenProject(projectPath string) (*sql.DB, error) {
	if projectPath != "" {
		dbPath := ProjectDBPath(projectPath)
		if _, err := os.Stat(dbPath); os.IsNotExist(err) {
			return nil, fmt.Errorf("PMAI database not found: %s — run aipmc init first", dbPath)
		}
		return openAt(dbPath)
	}
	return Open()
}

// ── Shared（进程内连接复用，D 线决策 A 方案，2026-08-27）────────────
// 高频热路径（inject_log 写、file_assoc 读 edges）此前每次调用 Open/Close，
// 每请求重复 sql.Open+Ping+EnsureSchemaIfNeeded 抖动。Shared 按 dbPath
// 进程内缓存连接，database/sql 自带连接池，进程生命周期内复用。单例不
// 解决跨进程写竞争（决策 B retry 为主，A 仅降本）。按 dbPath 缓存天然满足
// 测试隔离（不同 TempDir → 不同连接）。

var (
	sharedMu  sync.Mutex
	sharedDBs = map[string]*sql.DB{}
)

// Shared returns a process-wide cached connection for the cwd project.
func Shared() (*sql.DB, error) {
	dbPath, err := FindPath()
	if err != nil {
		return nil, err
	}
	return sharedAt(dbPath)
}

// SharedProject returns a process-wide cached connection for a specific
// project path; empty projectPath falls back to Shared.
func SharedProject(projectPath string) (*sql.DB, error) {
	if projectPath == "" {
		return Shared()
	}
	dbPath := ProjectDBPath(projectPath)
	return sharedAt(dbPath)
}

func sharedAt(dbPath string) (*sql.DB, error) {
	// Claude 8/27 16:01 审核：SharedProject 此前缺 not-exist 检查——sqlite
	// 的 sql.Open 对不存在路径惰性创建，Ping 成功会静默建空库，错误被掩盖。
	// 与 Open/OpenProject 的 Stat 检查对齐：路径不存在返回明确错误。
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("PMAI database not found: %s — run aipmc init first", dbPath)
	}
	// Maintenance protocol: cached connections must also honor the marker/lock
	// (every call re-checks; during maintenance the cache entry is evicted and
	// the caller gets a MaintenanceError instead of a stale connection).
	if err := CheckNotInMaintenance(dbPath); err != nil {
		invalidateSharedPath(dbPath)
		return nil, err
	}
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if d, ok := sharedDBs[dbPath]; ok {
		return d, nil
	}
	d, err := openAt(dbPath)
	if err != nil {
		return nil, err
	}
	sharedDBs[dbPath] = d
	return d, nil
}

// invalidateSharedPath closes and removes a cached Shared connection for
// dbPath. Used when maintenance begins or is detected.
func invalidateSharedPath(dbPath string) {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if d, ok := sharedDBs[dbPath]; ok {
		delete(sharedDBs, dbPath)
		_ = d.Close()
	}
}

// ResetSharedForTest clears cached connections (test-only helper).
func ResetSharedForTest() {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	for _, d := range sharedDBs {
		d.Close()
	}
	sharedDBs = map[string]*sql.DB{}
}

// openAt opens a connection at the given dbPath with schema check.
func openAt(dbPath string) (*sql.DB, error) {
	d, err := OpenProjectSQL(dbPath, projectOptions)
	if err != nil {
		return nil, err
	}
	return prepareProjectDB(d, dbPath)
}

// Open opens only the maintenance target. Other goroutines in this process
// still need a shared lock and cannot enter during replacement.
func (m *MaintenanceLock) Open() (*sql.DB, error) {
	d := sql.OpenDB(&projectConnector{path: m.dbPath, dsn: m.dbPath + projectOptions, owner: m})
	return prepareProjectDB(d, m.dbPath)
}

func prepareProjectDB(d *sql.DB, dbPath string) (*sql.DB, error) {
	if err := d.Ping(); err != nil {
		d.Close()
		return nil, err
	}
	if err := ensureSchemaIfNeeded(d, ProjectRoot(dbPath)); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// ── Open / Bootstrap ──────────────────────────────────────────────────

// Open opens the main SQLite database.
func Open() (*sql.DB, error) {
	dbPath, err := FindPath()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("PMAI database not found: %s — run aipmc init first", dbPath)
	}
	return openAt(dbPath)
}

// ── inject_log（HARNESS_ROADMAP §1.3：注入点捕获 v1）──────────────

// InjectLogEntry 记录一次「实际注入」的请求（8/18 修订：same_content/no_summary
// 跳过不写表，对照组从日志侧重建；char_limit 裁剪的请求已实际注入，写表且
// Suppressed=1，供提取器按 reason 分层）。
type InjectLogEntry struct {
	ID           string // u.Slug("inj")，调用方生成
	Agent        string // codex-cli / claude-code / gemini-cli / cursor / opencode
	SessionID    string
	ReqID        string // r<pid>-<seq>，与日志一致
	TS           string // ISO8601，与 created_at 同格式
	Hash         string // fullHash 前 8 位
	Source       string // '' 正常注入 / guidelines_only
	SegmentsJSON string // 实际注入的 segments（提取器重建「注入了什么」的唯一来源）
	Chars        int    // 注入块字节数
	Suppressed   int    // 1 = 本次请求有内容被 cap 裁剪（对应 :153）
	Project      string // 请求归因项目（C0/C2 schema v5，8/27；writeInjectLog 已按请求归因）
}

// InsertInjectLog appends one inject_log row. Write failure must not break the
// injection hot path — callers log the error and continue.
func InsertInjectLog(e InjectLogEntry) error {
	// A 方案（8/27）：高频热路径改用进程内共享连接，去掉每请求 Open/Close。
	// 库语义（Claude 8/27 16:01 审核澄清）：inject_log 为单库多项目——
	// 统一写 cwd 推导库（Open() 同语义），e.Project 记录 C0 按请求归因的项目，
	// 消费方（eval/attribution M1a）从单库读取后按 project 列过滤。若改为按
	// e.Project 写对应项目库，消费方需改多库读，破坏既有口径；本函数不改库选择。
	d, err := Shared()
	if err != nil {
		return err
	}
	return RetryBusy(func() error {
		_, err := d.Exec(`INSERT INTO inject_log (id, agent, session_id, req_id, ts, hash, source, segments_json, chars, suppressed, project) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.ID, e.Agent, e.SessionID, e.ReqID, e.TS, e.Hash, e.Source, e.SegmentsJSON, e.Chars, e.Suppressed, e.Project)
		return err
	})
}

// Extended SQLite result codes keep the primary code in the low byte.
// Check it before falling back to text for callers that lost the driver type.
func IsBusy(err error) bool {
	if err == nil {
		return false
	}
	var e *sqlite.Error
	if errors.As(err, &e) {
		return e.Code()&0xff == 5
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "database is locked")
}

// RetryBusy 对 SQLITE_BUSY 做 3 次指数退避重试（100/200/400ms）。用途说明（8/25 排查，
// task-20260818-144508-9f7931）：注入热路径每请求写 inject_log，多进程并发写 WAL 时锁竞争
// 会产生 write_err（实测 8/18-8/24 共 24 行 database is locked；"261" 是 SQLite 扩展错误码
// SQLITE_BUSY_RECOVERY(5|1<<8=261)，不是次数——8/17 审计误读）。busy_timeout(15000) 已覆盖
// 普通锁等待（>15s 的锁重试无效，属于根因范畴）；重试主要针对 BUSY_RECOVERY（busy handler
// 不处理该错误码，需调用方重试）。写失败保持 fail-open（调用方 log-and-continue）。
// 与 store.retryOnBusy 同构，统一收敛在此（store 侧委托本函数，避免双份实现）。
func RetryBusy(fn func() error) error {
	var err error
	for i := 0; i < 3; i++ {
		err = fn()
		if err == nil {
			return nil
		}
		if !IsBusy(err) {
			return err
		}
		time.Sleep(time.Duration(1<<uint(i)) * 100 * time.Millisecond)
	}
	return fmt.Errorf("still busy after 3 retries: %w", err)
}

// SchemaTooNewError 表示库的 schema 版本高于本二进制支持的版本——即该库
// 已被更新版本的 aipmc 迁移过。反馈 #48：旧二进制此前会静默继续，然后在
// 某次 SELECT/Scan 上抛出「sql: expected 14 destination arguments in Scan,
// not 13」这种和业务毫无关系的错位报错；现在在打开库时就报可读错误。
type SchemaTooNewError struct {
	DBVersion     int
	BinaryVersion int
}

func (e *SchemaTooNewError) Error() string {
	return fmt.Sprintf(
		"数据库 schema 为 v%d，当前 aipmc 二进制只支持到 v%d：该库已被更新版本的 aipmc 迁移过。\n"+
			"请升级 aipmc（并重启 MCP server）后重试——继续用旧二进制会出现「sql: expected N destination arguments in Scan」类错位报错，而工具报的字段/行数也会失真。",
		e.DBVersion, e.BinaryVersion)
}

// EnsureSchemaIfNeeded runs the schema DDL only when the database is not
// already at the current SCHEMA_VERSION. On hot paths (every Open, the
// discussion-log write connection) this is a single cheap PRAGMA read
// instead of 50+ DDL statements that each take a SQLite write lock — which
// is what caused multi-agent write-lock storms (bug-20260805-134225-4f214f)
// and made discussion spooling degrade to minutes under contention
// (bug-20260826-164859-0643c5). Return a failed version check so callers can
// retry or spool without writing under an unknown schema.
func EnsureSchemaIfNeeded(d *sql.DB) error {
	return ensureSchemaIfNeeded(d, "")
}

func ensureSchemaIfNeeded(d *sql.DB, repoRoot string) error {
	v, err := schemaVersion(d)
	if err != nil {
		return fmt.Errorf("read database schema version: %w", err)
	}
	if v > SCHEMA_VERSION {
		// 库比二进制新：这里必须硬失败并给出可读指引（反馈 #48），
		// 不能走上面的「读不到就放行」兜底。
		err := &SchemaTooNewError{DBVersion: v, BinaryVersion: SCHEMA_VERSION}
		// 部分 CLI 调用方用 `_` 丢掉了 error（如 dispatchBug list 会打印
		// "bugs": null）——日志保证这件事不会被静默吞掉，至少 stderr 出声。
		u.LogShared("SCHEMA", "%v", err)
		return err
	}
	if v >= SCHEMA_VERSION {
		repair, err := syncSchemaNeedsRepair(d)
		if err != nil {
			return fmt.Errorf("check sync schema: %w", err)
		}
		if !repair {
			return nil
		}
		// A v10 baseline restored from another device may be missing some
		// sync tables (e.g. _aipmc_fts_queue): repair idempotently instead of
		// trusting user_version alone.
		return ensureSchema(d, repoRoot)
	}
	return ensureSchema(d, repoRoot)
}

var requiredSyncTables = []string{
	"_aipmc_sync_state", "_aipmc_sync_revisions", "_aipmc_sync_outbox",
	"_aipmc_sync_shadow", "_aipmc_sync_conflicts", "_aipmc_fts_queue",
	"commit_tasks", "shared_session_summaries",
}

// requiredSyncTriggers are the capture triggers migrateSync installs. A DB
// that has the tables but lost a trigger silently stops capturing, so the
// repair check includes them.
var requiredSyncTriggers = []string{
	"sync_discussion_log_insert", "sync_discussion_log_update", "sync_discussion_log_delete",
	"sync_links_insert", "sync_links_update", "sync_links_delete",
	"sync_tasks_insert", "sync_tasks_update", "sync_tasks_delete",
	"sync_task_notes_insert", "sync_task_notes_delete",
	"sync_commits_insert", "sync_commits_update", "sync_commits_delete",
	"sync_commit_tasks_insert", "sync_commit_tasks_update", "sync_commit_tasks_delete",
	"sync_decisions_insert", "sync_decisions_update", "sync_decisions_delete",
	"sync_bugs_insert", "sync_bugs_update", "sync_bugs_delete",
	"sync_plans_insert", "sync_plans_update", "sync_plans_delete",
	"sync_roadmap_insert", "sync_roadmap_update", "sync_roadmap_delete",
	"sync_visions_insert", "sync_visions_update", "sync_visions_delete",
	"sync_principles_insert", "sync_principles_update", "sync_principles_delete",
	"sync_ideas_insert", "sync_ideas_update", "sync_ideas_delete",
	"sync_verification_log_insert", "sync_verification_log_update", "sync_verification_log_delete",
	"sync_shared_session_summaries_insert", "sync_shared_session_summaries_update", "sync_shared_session_summaries_delete",
	"sync_idea_comments_insert", "sync_idea_comments_update", "sync_idea_comments_delete",
	"sync_daily_notes_insert", "sync_daily_notes_update", "sync_daily_notes_delete",
	"sync_threads_insert", "sync_threads_update", "sync_threads_delete",
	"sync_thread_items_insert", "sync_thread_items_update", "sync_thread_items_delete",
	"sync_canon_insert", "sync_canon_update", "sync_canon_delete",
	"sync_canon_items_insert", "sync_canon_items_update", "sync_canon_items_delete",
	"sync_doc_records_insert", "sync_doc_records_update", "sync_doc_records_delete",
	"sync_graph_edges_insert", "sync_graph_edges_update", "sync_graph_edges_delete",
}

// v16SyncTriggerSpecs defines the capture triggers for the v16+ shared memory
// tables (idea_comments / daily_notes / threads / thread_items / canon /
// canon_items / doc_records / graph_edges). Column lists MUST match the server
// Registry Columns exactly (full-capture payload validation). v17 enables
// delete capture for canon along with discussion_log/task_notes.
var v16SyncTriggerSpecs = []syncTriggerSpec{
	{table: "idea_comments", pk: []string{"id"}, allowDelete: true, cols: []string{"id", "idea_id", "author_type", "author_name", "kind", "content", "created_at"}},
	{table: "daily_notes", pk: []string{"note_date"}, allowDelete: true, cols: []string{"note_date", "completed_json", "problems_json", "risks_json", "next_json", "updated_at"}},
	{table: "threads", pk: []string{"id"}, allowDelete: true, cols: []string{"id", "title", "summary", "status", "source", "created_at", "updated_at"}},
	{table: "thread_items", pk: []string{"thread_id", "entity_type", "entity_id"}, allowDelete: true, cols: []string{"thread_id", "entity_type", "entity_id", "added_at", "note"}},
	{table: "canon", pk: []string{"id"}, allowDelete: true, cols: []string{"id", "updated_at", "product_goal", "engineering_focus", "architecture"}},
	{table: "canon_items", pk: []string{"item_type", "position"}, allowDelete: true, cols: []string{"item_type", "position", "value"}},
	{table: "doc_records", pk: []string{"path"}, allowDelete: true, cols: []string{"path", "type", "status", "layer", "source_of_truth", "last_reviewed", "superseded_by"}},
	{table: "graph_edges", pk: []string{"id"}, allowDelete: true, cols: []string{"id", "source_type", "source_id", "edge_type", "target_type", "target_id", "weight", "evidence_json", "created_at"}},
}

type syncTriggerSpec struct {
	table       string
	pk          []string
	cols        []string
	allowDelete bool
}

func buildSyncTriggerSQL(s syncTriggerSpec) []string {
	key := func(prefix string) string {
		parts := make([]string, len(s.pk))
		for i, c := range s.pk {
			parts[i] = prefix + "." + c
		}
		return "json_array(" + strings.Join(parts, ", ") + ")"
	}
	payload := func(prefix string) string {
		pairs := make([]string, len(s.cols))
		for i, c := range s.cols {
			pairs[i] = "'" + c + "', " + prefix + "." + c
		}
		return "json_object(" + strings.Join(pairs, ", ") + ")"
	}
	when := "WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)"
	body := func(op, prefix, payloadVal string) string {
		k := key(prefix)
		return `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), '` + s.table + `', ` + k + `, '` + op + `',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='` + s.table + `' AND record_key=` + k + `), 0),
    ` + payloadVal + `,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));`
	}
	out := []string{
		"CREATE TRIGGER IF NOT EXISTS sync_" + s.table + "_insert AFTER INSERT ON " + s.table + "\n" + when + "\nBEGIN\n  " + body("insert", "new", payload("new")) + "\nEND",
		"CREATE TRIGGER IF NOT EXISTS sync_" + s.table + "_update AFTER UPDATE ON " + s.table + "\n" + when + "\nBEGIN\n  " + body("update", "new", payload("new")) + "\nEND",
	}
	if s.allowDelete {
		out = append(out, "CREATE TRIGGER IF NOT EXISTS sync_"+s.table+"_delete AFTER DELETE ON "+s.table+"\n"+when+"\nBEGIN\n  "+body("delete", "old", "NULL")+"\nEND")
	}
	return out
}

// syncSchemaNeedsRepair reports whether a v10 database that has a
// discussion_log table is missing some of the M2a sync tables. Databases
// without discussion_log (e.g. an empty DB stamped with the current version)
// are left alone so the hot-path DDL skip stays intact.
func syncSchemaNeedsRepair(d *sql.DB) (bool, error) {
	var hasDiscussion, syncCount, triggerCount int
	tableList := "'" + strings.Join(requiredSyncTables, "','") + "'"
	triggerList := "'" + strings.Join(requiredSyncTriggers, "','") + "'"
	inClause := "'discussion_log'," + tableList + "," + triggerList
	err := d.QueryRow(`SELECT
  COALESCE(SUM(CASE WHEN type='table' AND name='discussion_log' THEN 1 ELSE 0 END),0),
  COALESCE(SUM(CASE WHEN type='table' AND name IN (`+tableList+`) THEN 1 ELSE 0 END),0),
  COALESCE(SUM(CASE WHEN type='trigger' AND name IN (`+triggerList+`) THEN 1 ELSE 0 END),0)
 FROM sqlite_master WHERE name IN (`+inClause+`)`).Scan(&hasDiscussion, &syncCount, &triggerCount)
	if err != nil {
		return false, err
	}
	if hasDiscussion == 0 {
		return false, nil
	}
	return syncCount < len(requiredSyncTables) || triggerCount < len(requiredSyncTriggers), nil
}

// OpenVectors opens the separate embeddings database.
func OpenVectors() (*sql.DB, error) {
	dir, err := RuntimeDir()
	if err != nil {
		return nil, err
	}
	dbPath := filepath.Join(dir, "data", "pmai_vectors.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		return nil, err
	}
	d, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(15000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	if err := d.Ping(); err != nil {
		d.Close()
		return nil, err
	}
	// vectors is a separate database; skip its DDL on hot paths too.
	upToDate, err := schemaUpToDate(d)
	if err != nil {
		d.Close()
		return nil, err
	}
	if !upToDate {
		if _, err := d.Exec("CREATE TABLE IF NOT EXISTS vectors (id TEXT PRIMARY KEY, embedding_json TEXT NOT NULL)"); err != nil {
			d.Close()
			return nil, err
		}
		if _, err := d.Exec(fmt.Sprintf("PRAGMA user_version = %d", SCHEMA_VERSION)); err != nil {
			d.Close()
			return nil, err
		}
	}
	return d, nil
}

// Bootstrap creates a new database at the default path.
func Bootstrap() (string, error) {
	dbPath, err := FindPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		return "", err
	}
	d, err := OpenProjectSQL(dbPath, projectOptions)
	if err != nil {
		return "", err
	}
	defer d.Close()
	// Bootstrap is an explicit init command — always run full DDL.
	if err := ensureSchema(d, ProjectRoot(dbPath)); err != nil {
		return "", err
	}
	return dbPath, nil
}

// ── Schema ─────────────────────────────────────────────────────────────

// EnsureSchema creates tables and runs migrations.
func EnsureSchema(d *sql.DB) error {
	return ensureSchema(d, "")
}

func ensureSchema(d *sql.DB, repoRoot string) error {
	// Never downgrade a database created by a newer binary (Bootstrap calls
	// ensureSchema directly, bypassing ensureSchemaIfNeeded's guard).
	if v, verr := schemaVersion(d); verr != nil {
		return fmt.Errorf("read schema version: %w", verr)
	} else if v > SCHEMA_VERSION {
		return &SchemaTooNewError{DBVersion: v, BinaryVersion: SCHEMA_VERSION}
	}
	// 2026-12-29 事故回顾：替换 dist/aipmc 后，一个仍在运行的 hook 用新二进制
	// 打开旧库，触发了 v9→v13 一次性迁移。当时靠人工提前备份才安全；现在把
	// 「迁移前自动 VACUUM INTO 备份」做进打开路径，任何一次 schema 变更前都先
	// 留一份可回滚快照（备份失败则中止迁移，fail-closed）。
	if err := backupBeforeSchemaChange(d); err != nil {
		return fmt.Errorf("schema pre-migration backup: %w", err)
	}
	for _, stmt := range schemaStatements {
		if _, err := d.Exec(stmt); err != nil {
			return fmt.Errorf("schema: %w\nSQL: %s", err, stmt)
		}
	}
	if err := migrate(d); err != nil {
		return err
	}
	if err := migrateTaskSearch(d); err != nil {
		return fmt.Errorf("migration task search: %w", err)
	}
	if err := migrateCommitSearch(d); err != nil {
		return fmt.Errorf("migration commit search: %w", err)
	}
	if _, err := MigrateCommitCanonicalIDs(d, repoRoot); err != nil {
		return fmt.Errorf("migration commit ids: %w", err)
	}
	// Canonicalize graph edge ids BEFORE migrateSync/enqueueV16History so the
	// history rows queued for v16 use the canonical deterministic ids.
	if renamed, err := MigrateGraphEdgeCanonicalIDs(d); err != nil {
		return fmt.Errorf("migration graph edge ids: %w", err)
	} else if renamed > 0 {
		u.LogShared("SYNC", "graph edge canonical id migration renamed %d rows", renamed)
	}
	if err := migrateSync(d, repoRoot); err != nil {
		return fmt.Errorf("migration sync: %w", err)
	}
	if deduped, err := migrateLinkCanonicalIDs(d); err != nil {
		return fmt.Errorf("migration link ids: %w", err)
	} else if deduped > 0 {
		u.LogShared("SYNC", "link canonical id migration merged %d duplicate rows", deduped)
	}
	// Mark the schema as current so subsequent connections skip the DDL
	// pass entirely (PRAGMA user_version is persistent per database file).
	if _, err := d.Exec(fmt.Sprintf("PRAGMA user_version = %d", SCHEMA_VERSION)); err != nil {
		return fmt.Errorf("set schema version: %w", err)
	}
	return nil
}

// ── 迁移前自动备份（2026-12-29）──────────────────────────────────────

// preMigrationBackupPrefix prefixes automatic pre-schema-change snapshots.
const preMigrationBackupPrefix = "pmai-pre-migrate-"

// MigrationBackupDir returns the directory used for automatic pre-migration
// backups of the database at dbPath:
//
//	<proj>/.pmai/data/pmai.db → <proj>/.pmai/backups
//	<PMAI_HOME>/data/pmai.db   → <PMAI_HOME>/backups
//	<dir>/pmai.db              → <dir>/backups  (tests / ad-hoc paths)
func MigrationBackupDir(dbPath string) string {
	dir := filepath.Dir(dbPath)
	if filepath.Base(dir) == "data" {
		return filepath.Join(filepath.Dir(dir), "backups")
	}
	return filepath.Join(dir, "backups")
}

// mainDBFilePath resolves the main database file via PRAGMA database_list.
// Returns "" for in-memory / temporary databases (no file to back up).
func mainDBFilePath(d *sql.DB) string {
	rows, err := d.Query("PRAGMA database_list")
	if err != nil {
		return ""
	}
	defer rows.Close()
	var mainPath string
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			return ""
		}
		if name == "main" {
			mainPath = file
			break
		}
	}
	if mainPath == "" || mainPath == ":memory:" || strings.HasPrefix(mainPath, "file:") {
		return ""
	}
	return mainPath
}

// validPreMigrationBackup reports whether path is a healthy SQLite snapshot
// taken from schema version `from`. Reuse decisions must never trust a file
// purely by name: a 0-byte or corrupt leftover would otherwise bypass the
// fail-closed guarantee (Claude 11:31 review).
func validPreMigrationBackup(path string, from int) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() <= 0 {
		return false
	}
	bd, err := sql.Open("sqlite", ReadOnlySQLiteDSN(path, ""))
	if err != nil {
		return false
	}
	defer bd.Close()
	var check string
	if err := bd.QueryRow("PRAGMA quick_check").Scan(&check); err != nil || check != "ok" {
		return false
	}
	var v int
	if err := bd.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != from {
		return false
	}
	return true
}

// findValidPreMigrationBackup returns the first healthy backup matching the
// glob pattern whose user_version equals `from`, or "".
func findValidPreMigrationBackup(pattern string, from int) string {
	matches, _ := filepath.Glob(pattern)
	sort.Strings(matches)
	for _, m := range matches {
		if validPreMigrationBackup(m, from) {
			return m
		}
	}
	return ""
}

// backupBeforeSchemaChange writes a consistent VACUUM INTO snapshot of the
// main database before EnsureSchema mutates it. No-op for fresh (no user
// tables) and in-memory databases. Reuses a *validated* existing backup for
// the same from→to version pair so a retried migration never overwrites the
// original pre-migration snapshot with a half-migrated state.
func backupBeforeSchemaChange(d *sql.DB) error {
	from, err := schemaVersion(d)
	if err != nil {
		return fmt.Errorf("read schema version before backup: %w", err)
	}
	if from >= SCHEMA_VERSION {
		// Not a version upgrade: only snapshot when the idempotent sync-table
		// repair path is actually about to run (missing tables), not on every
		// EnsureSchema call against an already-current DB.
		repair, rerr := syncSchemaNeedsRepair(d)
		if rerr != nil {
			return fmt.Errorf("check sync schema state before backup: %w", rerr)
		}
		if !repair {
			return nil
		}
	}
	dbPath := mainDBFilePath(d)
	if dbPath == "" {
		return nil // in-memory / temp DB
	}
	var tables int
	if err := d.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`).Scan(&tables); err != nil {
		return fmt.Errorf("count user tables before backup: %w", err)
	}
	if tables == 0 {
		return nil // brand-new DB: nothing to lose
	}
	dir := MigrationBackupDir(dbPath)
	pattern := filepath.Join(dir, fmt.Sprintf("%sv%d-to-v%d-*.db", preMigrationBackupPrefix, from, SCHEMA_VERSION))
	if matches, _ := filepath.Glob(pattern); len(matches) > 0 {
		if valid := findValidPreMigrationBackup(pattern, from); valid != "" {
			u.LogShared("SCHEMA", "reuse pre-migration backup %s (v%d→v%d)", valid, from, SCHEMA_VERSION)
			return nil
		}
		// Name-matched but unusable leftovers (0-byte, corrupt, wrong version)
		// must never satisfy the backup requirement: fall through and make a
		// fresh validated backup.
		u.LogShared("SCHEMA", "ignore invalid pre-migration backup(s) matching %s", pattern)
		fmt.Fprintf(os.Stderr, "⚠️  发现损坏或版本不符的迁移前备份（%s），将重新备份\n", pattern)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create backup dir %s: %w", dir, err)
	}
	final := filepath.Join(dir, fmt.Sprintf("%sv%d-to-v%d-%s.db",
		preMigrationBackupPrefix, from, SCHEMA_VERSION, time.Now().Format("20060102-150405")))
	tmp := final + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	if _, err := d.Exec("VACUUM INTO ?", tmp); err != nil {
		_ = os.Remove(tmp)
		// 并发进程（如 serve + hook 同时首次打开旧库）可能已创建同版本备份；
		// 只有校验通过才复用，否则 fail-closed 中止迁移。
		if valid := findValidPreMigrationBackup(pattern, from); valid != "" {
			u.LogShared("SCHEMA", "reuse concurrent pre-migration backup %s (v%d→v%d)", valid, from, SCHEMA_VERSION)
			return nil
		}
		return fmt.Errorf("backup failed (%s): %w — aborting schema migration to protect data", final, err)
	}
	if !validPreMigrationBackup(tmp, from) {
		_ = os.Remove(tmp)
		return fmt.Errorf("backup validation failed (%s): not a healthy v%d snapshot — aborting schema migration", tmp, from)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		// Not fatal: the snapshot content is what matters for rollback.
		u.LogShared("SCHEMA", "chmod pre-migration backup %s: %v", tmp, err)
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		if valid := findValidPreMigrationBackup(pattern, from); valid != "" {
			u.LogShared("SCHEMA", "reuse concurrent pre-migration backup %s (v%d→v%d)", valid, from, SCHEMA_VERSION)
			return nil
		}
		return fmt.Errorf("finalize backup %s: %w", final, err)
	}
	u.LogShared("SCHEMA", "pre-migration backup written %s (schema v%d→v%d)", final, from, SCHEMA_VERSION)
	fmt.Fprintf(os.Stderr, "⚠️  schema v%d→v%d 迁移前已自动备份数据库到 %s\n", from, SCHEMA_VERSION, final)
	return nil
}

var schemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS canon (id INTEGER PRIMARY KEY CHECK (id = 1), updated_at TEXT NOT NULL, product_goal TEXT NOT NULL, engineering_focus TEXT NOT NULL, architecture TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS canon_items (item_type TEXT NOT NULL, position INTEGER NOT NULL, value TEXT NOT NULL, PRIMARY KEY (item_type, position))`,
	`CREATE TABLE IF NOT EXISTS visions (id TEXT PRIMARY KEY, title TEXT NOT NULL, summary TEXT NOT NULL, status TEXT NOT NULL, horizon TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS roadmap (id TEXT PRIMARY KEY, vision_id TEXT, title TEXT NOT NULL, target_date TEXT NOT NULL, status TEXT NOT NULL, priority TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, FOREIGN KEY(vision_id) REFERENCES visions(id))`,
	`CREATE TABLE IF NOT EXISTS plans (id TEXT PRIMARY KEY, roadmap_id TEXT, vision_id TEXT, title TEXT NOT NULL, goal TEXT NOT NULL, status TEXT NOT NULL, priority TEXT NOT NULL, scope_json TEXT NOT NULL, risks_json TEXT NOT NULL, assumptions_json TEXT NOT NULL, task_ids_json TEXT NOT NULL, source TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, FOREIGN KEY(roadmap_id) REFERENCES roadmap(id), FOREIGN KEY(vision_id) REFERENCES visions(id))`,
	`CREATE TABLE IF NOT EXISTS tasks (id TEXT PRIMARY KEY, title TEXT NOT NULL, status TEXT NOT NULL, priority TEXT NOT NULL, phase TEXT NOT NULL, acceptance_json TEXT NOT NULL, related_docs_json TEXT NOT NULL, related_decisions_json TEXT NOT NULL, last_note TEXT NOT NULL, updated_at TEXT NOT NULL, roadmap_id TEXT, plan_id TEXT, created_at TEXT NOT NULL DEFAULT '')`,
	`CREATE TABLE IF NOT EXISTS principles (id TEXT PRIMARY KEY, title TEXT NOT NULL, summary TEXT NOT NULL, kind TEXT NOT NULL, status TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS decisions (id TEXT PRIMARY KEY, title TEXT NOT NULL, date TEXT NOT NULL, status TEXT NOT NULL, background TEXT NOT NULL, decision_text TEXT NOT NULL, impact_json TEXT NOT NULL, alternatives_json TEXT NOT NULL, related_tasks_json TEXT NOT NULL, updates_canon INTEGER NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS ideas (id TEXT PRIMARY KEY, title TEXT NOT NULL, summary TEXT NOT NULL, impact TEXT NOT NULL, source TEXT NOT NULL, status TEXT NOT NULL, canon_conflict INTEGER NOT NULL DEFAULT 0, current_summary TEXT NOT NULL DEFAULT '', main_question TEXT NOT NULL DEFAULT '', recommended_next_action TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS idea_comments (id TEXT PRIMARY KEY, idea_id TEXT NOT NULL, author_type TEXT NOT NULL, author_name TEXT NOT NULL, kind TEXT NOT NULL, content TEXT NOT NULL, created_at TEXT NOT NULL, FOREIGN KEY(idea_id) REFERENCES ideas(id))`,
	`CREATE TABLE IF NOT EXISTS links (id TEXT PRIMARY KEY, source_type TEXT NOT NULL, source_id TEXT NOT NULL, relation TEXT NOT NULL, target_type TEXT NOT NULL, target_id TEXT NOT NULL, note TEXT NOT NULL, created_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS doc_records (path TEXT PRIMARY KEY, type TEXT NOT NULL, status TEXT NOT NULL, layer TEXT NOT NULL, source_of_truth INTEGER NOT NULL DEFAULT 0, last_reviewed TEXT NOT NULL, superseded_by TEXT)`,
	`CREATE TABLE IF NOT EXISTS daily_notes (note_date TEXT PRIMARY KEY, completed_json TEXT NOT NULL, problems_json TEXT NOT NULL, risks_json TEXT NOT NULL, next_json TEXT NOT NULL, updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS commits (id TEXT PRIMARY KEY, title TEXT NOT NULL, summary TEXT NOT NULL DEFAULT '', evidence_summary TEXT NOT NULL DEFAULT '', review_notes TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL, commit_hash TEXT NOT NULL, task_id TEXT, decision_id TEXT, status TEXT NOT NULL, test_status TEXT NOT NULL, review_status TEXT NOT NULL, files_json TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS commit_tasks (commit_id TEXT NOT NULL, task_id TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT '', PRIMARY KEY(commit_id, task_id))`,
	`CREATE INDEX IF NOT EXISTS idx_commit_tasks_task ON commit_tasks(task_id)`,
	`CREATE TABLE IF NOT EXISTS bugs (id TEXT PRIMARY KEY, title TEXT NOT NULL, description TEXT NOT NULL, severity TEXT NOT NULL, status TEXT NOT NULL, commit_id TEXT, task_id TEXT, error TEXT NOT NULL DEFAULT '', files TEXT NOT NULL DEFAULT '', root_cause TEXT NOT NULL DEFAULT '', fix TEXT NOT NULL DEFAULT '', tags TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL, FOREIGN KEY(commit_id) REFERENCES commits(id), FOREIGN KEY(task_id) REFERENCES tasks(id))`,
	`CREATE TABLE IF NOT EXISTS task_notes (id TEXT PRIMARY KEY, task_id TEXT NOT NULL, content TEXT NOT NULL, mode TEXT NOT NULL, created_at TEXT NOT NULL, FOREIGN KEY(task_id) REFERENCES tasks(id))`,
	`CREATE TABLE IF NOT EXISTS events (id TEXT PRIMARY KEY, type TEXT NOT NULL, entity_type TEXT NOT NULL, entity_id TEXT NOT NULL, summary TEXT NOT NULL, created_at TEXT NOT NULL, consumed_by_agent INTEGER NOT NULL DEFAULT 0, processed_by_agent INTEGER NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS threads (id TEXT PRIMARY KEY, title TEXT NOT NULL, summary TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'active', source TEXT NOT NULL DEFAULT 'manual', created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS thread_items (thread_id TEXT NOT NULL, entity_type TEXT NOT NULL, entity_id TEXT NOT NULL, added_at TEXT NOT NULL, note TEXT NOT NULL DEFAULT '', PRIMARY KEY (thread_id, entity_type, entity_id), FOREIGN KEY(thread_id) REFERENCES threads(id))`,
	`CREATE TABLE IF NOT EXISTS inject_log (id TEXT PRIMARY KEY, agent TEXT NOT NULL, session_id TEXT NOT NULL, req_id TEXT NOT NULL, ts TEXT NOT NULL, hash TEXT NOT NULL, source TEXT NOT NULL DEFAULT '', segments_json TEXT NOT NULL DEFAULT '{}', chars INTEGER NOT NULL DEFAULT 0, suppressed INTEGER NOT NULL DEFAULT 0, project TEXT NOT NULL DEFAULT '')`,
	`CREATE TABLE IF NOT EXISTS verification_log (id TEXT PRIMARY KEY, scene TEXT NOT NULL, device TEXT NOT NULL DEFAULT '', ksn TEXT NOT NULL DEFAULT '', result TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '', project TEXT NOT NULL DEFAULT '', task_id TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, FOREIGN KEY(task_id) REFERENCES tasks(id))`,
	`CREATE TABLE IF NOT EXISTS agent_profiles (id TEXT PRIMARY KEY, name TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'coder', capabilities TEXT NOT NULL DEFAULT '[]', status TEXT NOT NULL DEFAULT 'active', created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS agent_status (session_id TEXT PRIMARY KEY, source TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL, explicit INTEGER NOT NULL DEFAULT 0)`,

	`CREATE TABLE IF NOT EXISTS audit_log (id TEXT PRIMARY KEY, actor_type TEXT NOT NULL, actor_id TEXT NOT NULL, action TEXT NOT NULL, entity_type TEXT NOT NULL, entity_id TEXT NOT NULL, summary TEXT NOT NULL, detail_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS graph_edges (id TEXT PRIMARY KEY, source_type TEXT NOT NULL, source_id TEXT NOT NULL, edge_type TEXT NOT NULL, target_type TEXT NOT NULL, target_id TEXT NOT NULL, weight REAL NOT NULL DEFAULT 1.0, evidence_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_graph_edges_unique ON graph_edges(source_type, source_id, edge_type, target_type, target_id)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_links_unique ON links(source_type, source_id, relation, target_type, target_id)`,
	// M2a local sync tables (M2-DESIGN.md). Capture is opt-in: triggers fire
	// only when _aipmc_sync_state.enabled=1 and remote=0.
	`CREATE TABLE IF NOT EXISTS shared_session_summaries (session_id TEXT PRIMARY KEY NOT NULL, source TEXT NOT NULL, summary TEXT NOT NULL, created_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS _aipmc_sync_state (id INTEGER PRIMARY KEY CHECK(id=1), cursor INTEGER NOT NULL DEFAULT 0, remote INTEGER NOT NULL DEFAULT 0, txn_id TEXT NOT NULL DEFAULT '', enabled INTEGER NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS _aipmc_sync_revisions (table_name TEXT NOT NULL, record_key TEXT NOT NULL, version INTEGER NOT NULL, deleted INTEGER NOT NULL DEFAULT 0, base_json TEXT, PRIMARY KEY(table_name, record_key))`,
	`CREATE TABLE IF NOT EXISTS _aipmc_sync_outbox (op_id TEXT PRIMARY KEY, table_name TEXT NOT NULL, record_key TEXT NOT NULL, op TEXT NOT NULL, base_version INTEGER NOT NULL, payload_json TEXT, txn_id TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS _aipmc_sync_shadow (table_name TEXT NOT NULL, record_key TEXT NOT NULL, seq INTEGER, payload_json TEXT, deleted INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(table_name, record_key))`,
	`CREATE TABLE IF NOT EXISTS _aipmc_sync_conflicts (id TEXT PRIMARY KEY, table_name TEXT, record_key TEXT, op_id TEXT, base_version INTEGER, local_json TEXT, remote_json TEXT, remote_version INTEGER, fields_json TEXT, created_at TEXT)`,
	`CREATE TABLE IF NOT EXISTS _aipmc_fts_queue (id INTEGER PRIMARY KEY AUTOINCREMENT, entity_type TEXT NOT NULL, entity_id TEXT NOT NULL, op TEXT NOT NULL, created_at TEXT NOT NULL)`,
}

func migrate(d *sql.DB) error {
	type migration struct {
		table  string
		column string
		sql    string
	}
	migrations := []migration{
		{"events", "processed_by_agent", "ALTER TABLE events ADD COLUMN processed_by_agent INTEGER NOT NULL DEFAULT 0"},
		{"tasks", "roadmap_id", "ALTER TABLE tasks ADD COLUMN roadmap_id TEXT"},
		{"tasks", "plan_id", "ALTER TABLE tasks ADD COLUMN plan_id TEXT"},
		{"tasks", "created_at", "ALTER TABLE tasks ADD COLUMN created_at TEXT NOT NULL DEFAULT ''"},
		{"ideas", "current_summary", "ALTER TABLE ideas ADD COLUMN current_summary TEXT NOT NULL DEFAULT ''"},
		{"ideas", "main_question", "ALTER TABLE ideas ADD COLUMN main_question TEXT NOT NULL DEFAULT ''"},
		{"ideas", "recommended_next_action", "ALTER TABLE ideas ADD COLUMN recommended_next_action TEXT NOT NULL DEFAULT ''"},
		{"ideas", "updated_at", "ALTER TABLE ideas ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''"},
		{"ideas", "impact", "ALTER TABLE ideas ADD COLUMN impact TEXT NOT NULL DEFAULT ''"},
		{"ideas", "source", "ALTER TABLE ideas ADD COLUMN source TEXT NOT NULL DEFAULT ''"},
		{"ideas", "status", "ALTER TABLE ideas ADD COLUMN status TEXT NOT NULL DEFAULT ''"},
		{"ideas", "canon_conflict", "ALTER TABLE ideas ADD COLUMN canon_conflict INTEGER NOT NULL DEFAULT 0"},
		{"commits", "evidence_summary", "ALTER TABLE commits ADD COLUMN evidence_summary TEXT NOT NULL DEFAULT ''"},
		{"commits", "review_notes", "ALTER TABLE commits ADD COLUMN review_notes TEXT NOT NULL DEFAULT ''"},
		{"commits", "summary", "ALTER TABLE commits ADD COLUMN summary TEXT NOT NULL DEFAULT ''"},
		{"bugs", "error", "ALTER TABLE bugs ADD COLUMN error TEXT NOT NULL DEFAULT ''"},
		{"bugs", "files", "ALTER TABLE bugs ADD COLUMN files TEXT NOT NULL DEFAULT ''"},
		{"bugs", "root_cause", "ALTER TABLE bugs ADD COLUMN root_cause TEXT NOT NULL DEFAULT ''"},
		{"bugs", "fix", "ALTER TABLE bugs ADD COLUMN fix TEXT NOT NULL DEFAULT ''"},
		{"bugs", "tags", "ALTER TABLE bugs ADD COLUMN tags TEXT NOT NULL DEFAULT ''"},
		{"bugs", "task_id", "ALTER TABLE bugs ADD COLUMN task_id TEXT"},
		{"bugs", "commit_id", "ALTER TABLE bugs ADD COLUMN commit_id TEXT"},
		{"bugs", "updated_at", "ALTER TABLE bugs ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''"},
		{"decisions", "title", "ALTER TABLE decisions ADD COLUMN title TEXT NOT NULL DEFAULT ''"},
		{"decisions", "date", "ALTER TABLE decisions ADD COLUMN date TEXT NOT NULL DEFAULT ''"},
		{"decisions", "status", "ALTER TABLE decisions ADD COLUMN status TEXT NOT NULL DEFAULT ''"},
		{"decisions", "background", "ALTER TABLE decisions ADD COLUMN background TEXT NOT NULL DEFAULT ''"},
		{"decisions", "decision_text", "ALTER TABLE decisions ADD COLUMN decision_text TEXT NOT NULL DEFAULT ''"},
		{"decisions", "impact_json", "ALTER TABLE decisions ADD COLUMN impact_json TEXT NOT NULL DEFAULT '[]'"},
		{"decisions", "alternatives_json", "ALTER TABLE decisions ADD COLUMN alternatives_json TEXT NOT NULL DEFAULT '[]'"},
		{"decisions", "related_tasks_json", "ALTER TABLE decisions ADD COLUMN related_tasks_json TEXT NOT NULL DEFAULT '[]'"},
		{"decisions", "updates_canon", "ALTER TABLE decisions ADD COLUMN updates_canon INTEGER NOT NULL DEFAULT 0"},
		{"plans", "roadmap_id", "ALTER TABLE plans ADD COLUMN roadmap_id TEXT"},
		{"plans", "vision_id", "ALTER TABLE plans ADD COLUMN vision_id TEXT"},
		{"plans", "title", "ALTER TABLE plans ADD COLUMN title TEXT NOT NULL DEFAULT ''"},
		{"plans", "goal", "ALTER TABLE plans ADD COLUMN goal TEXT NOT NULL DEFAULT ''"},
		{"plans", "status", "ALTER TABLE plans ADD COLUMN status TEXT NOT NULL DEFAULT ''"},
		{"plans", "priority", "ALTER TABLE plans ADD COLUMN priority TEXT NOT NULL DEFAULT ''"},
		{"plans", "scope_json", "ALTER TABLE plans ADD COLUMN scope_json TEXT NOT NULL DEFAULT '[]'"},
		{"plans", "risks_json", "ALTER TABLE plans ADD COLUMN risks_json TEXT NOT NULL DEFAULT '[]'"},
		{"plans", "assumptions_json", "ALTER TABLE plans ADD COLUMN assumptions_json TEXT NOT NULL DEFAULT '[]'"},
		{"plans", "task_ids_json", "ALTER TABLE plans ADD COLUMN task_ids_json TEXT NOT NULL DEFAULT '[]'"},
		{"plans", "source", "ALTER TABLE plans ADD COLUMN source TEXT NOT NULL DEFAULT ''"},
		{"plans", "created_at", "ALTER TABLE plans ADD COLUMN created_at TEXT NOT NULL DEFAULT ''"},
		{"plans", "updated_at", "ALTER TABLE plans ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''"},
		{"roadmap", "vision_id", "ALTER TABLE roadmap ADD COLUMN vision_id TEXT"},
		{"roadmap", "title", "ALTER TABLE roadmap ADD COLUMN title TEXT NOT NULL DEFAULT ''"},
		{"roadmap", "target_date", "ALTER TABLE roadmap ADD COLUMN target_date TEXT NOT NULL DEFAULT ''"},
		{"roadmap", "status", "ALTER TABLE roadmap ADD COLUMN status TEXT NOT NULL DEFAULT ''"},
		{"roadmap", "priority", "ALTER TABLE roadmap ADD COLUMN priority TEXT NOT NULL DEFAULT ''"},
		{"roadmap", "created_at", "ALTER TABLE roadmap ADD COLUMN created_at TEXT NOT NULL DEFAULT ''"},
		{"roadmap", "updated_at", "ALTER TABLE roadmap ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''"},
		{"visions", "title", "ALTER TABLE visions ADD COLUMN title TEXT NOT NULL DEFAULT ''"},
		{"visions", "summary", "ALTER TABLE visions ADD COLUMN summary TEXT NOT NULL DEFAULT ''"},
		{"visions", "status", "ALTER TABLE visions ADD COLUMN status TEXT NOT NULL DEFAULT ''"},
		{"visions", "horizon", "ALTER TABLE visions ADD COLUMN horizon TEXT NOT NULL DEFAULT ''"},
		{"visions", "created_at", "ALTER TABLE visions ADD COLUMN created_at TEXT NOT NULL DEFAULT ''"},
		{"visions", "updated_at", "ALTER TABLE visions ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''"},
		{"principles", "title", "ALTER TABLE principles ADD COLUMN title TEXT NOT NULL DEFAULT ''"},
		{"principles", "summary", "ALTER TABLE principles ADD COLUMN summary TEXT NOT NULL DEFAULT ''"},
		{"principles", "kind", "ALTER TABLE principles ADD COLUMN kind TEXT NOT NULL DEFAULT ''"},
		{"principles", "status", "ALTER TABLE principles ADD COLUMN status TEXT NOT NULL DEFAULT ''"},
		{"principles", "created_at", "ALTER TABLE principles ADD COLUMN created_at TEXT NOT NULL DEFAULT ''"},
		{"principles", "updated_at", "ALTER TABLE principles ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''"},
		{"verification_log", "scene", "ALTER TABLE verification_log ADD COLUMN scene TEXT NOT NULL DEFAULT ''"},
		{"verification_log", "device", "ALTER TABLE verification_log ADD COLUMN device TEXT NOT NULL DEFAULT ''"},
		{"verification_log", "ksn", "ALTER TABLE verification_log ADD COLUMN ksn TEXT NOT NULL DEFAULT ''"},
		{"verification_log", "result", "ALTER TABLE verification_log ADD COLUMN result TEXT NOT NULL DEFAULT ''"},
		{"verification_log", "detail", "ALTER TABLE verification_log ADD COLUMN detail TEXT NOT NULL DEFAULT ''"},
		{"verification_log", "session_id", "ALTER TABLE verification_log ADD COLUMN session_id TEXT NOT NULL DEFAULT ''"},
		{"verification_log", "project", "ALTER TABLE verification_log ADD COLUMN project TEXT NOT NULL DEFAULT ''"},
		{"verification_log", "task_id", "ALTER TABLE verification_log ADD COLUMN task_id TEXT"},
		{"verification_log", "created_at", "ALTER TABLE verification_log ADD COLUMN created_at TEXT NOT NULL DEFAULT ''"},
		{"verification_log", "updated_at", "ALTER TABLE verification_log ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''"},
		{"inject_log", "project", "ALTER TABLE inject_log ADD COLUMN project TEXT NOT NULL DEFAULT ''"},
	}
	for _, m := range migrations {
		if ColumnExists(d, m.table, m.column) {
			continue
		}
		if _, err := d.Exec(m.sql); err != nil {
			if !strings.Contains(err.Error(), "duplicate column") {
				return fmt.Errorf("migration %s.%s: %w", m.table, m.column, err)
			}
		}
	}
	if _, err := d.Exec(`UPDATE ideas SET current_summary = CASE WHEN current_summary = '' THEN summary ELSE current_summary END, updated_at = CASE WHEN updated_at = '' THEN created_at ELSE updated_at END`); err != nil {
		return fmt.Errorf("migration ideas backfill: %w", err)
	}

	if !tableOrVTableExists(d, "audit_log") {
		if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS audit_log (id TEXT PRIMARY KEY, actor_type TEXT NOT NULL, actor_id TEXT NOT NULL, action TEXT NOT NULL, entity_type TEXT NOT NULL, entity_id TEXT NOT NULL, summary TEXT NOT NULL, detail_json TEXT NOT NULL DEFAULT '{}', created_at TEXT NOT NULL)`); err != nil {
			return fmt.Errorf("migration audit_log: %w", err)
		}
	}
	// 建表必须先于 ALTER：全新库若先 ALTER 后 CREATE，ALTER 因表不存在
	// 失败且错误被吞（8/10 T1 压测发现 discussion_log 缺 metadata 列）。
	for _, spec := range []struct{ table, sql string }{
		{"discussion_log", `CREATE TABLE IF NOT EXISTS discussion_log (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, role TEXT NOT NULL, source TEXT NOT NULL DEFAULT '', content TEXT NOT NULL, created_at TEXT NOT NULL, embedding_json TEXT DEFAULT '', metadata TEXT DEFAULT '', thread_id TEXT DEFAULT '')`},
		{"verification_log", `CREATE TABLE IF NOT EXISTS verification_log (id TEXT PRIMARY KEY, scene TEXT NOT NULL, device TEXT NOT NULL DEFAULT '', ksn TEXT NOT NULL DEFAULT '', result TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '', project TEXT NOT NULL DEFAULT '', task_id TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, FOREIGN KEY(task_id) REFERENCES tasks(id))`},
	} {
		if !tableOrVTableExists(d, spec.table) {
			if _, err := d.Exec(spec.sql); err != nil {
				return fmt.Errorf("migration %s: %w", spec.table, err)
			}
		}
	}
	if !ColumnExists(d, "discussion_log", "embedding_json") {
		if _, err := d.Exec("ALTER TABLE discussion_log ADD COLUMN embedding_json TEXT DEFAULT ''"); err != nil {
			return fmt.Errorf("migration discussion_log.embedding_json: %w", err)
		}
	}
	if !ColumnExists(d, "discussion_log", "metadata") {
		if _, err := d.Exec("ALTER TABLE discussion_log ADD COLUMN metadata TEXT DEFAULT ''"); err != nil {
			return fmt.Errorf("migration discussion_log.metadata: %w", err)
		}
	}
	if !ColumnExists(d, "discussion_log", "thread_id") {
		if _, err := d.Exec("ALTER TABLE discussion_log ADD COLUMN thread_id TEXT DEFAULT ''"); err != nil {
			return fmt.Errorf("migration discussion_log.thread_id: %w", err)
		}
	}
	if !ColumnExists(d, "discussion_log", "source") {
		if _, err := d.Exec("ALTER TABLE discussion_log ADD COLUMN source TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("migration discussion_log.source: %w", err)
		}
	}
	// B3 (2026-08-17): 时间窗/会话过滤索引 — created_at 排序与 session_id 过滤
	// 是 read_discussions/search_discussions 的常用路径，无索引时按 created_at
	// DESC 全表排序（#24 大表慢查询同源）。建表之后创建（migrate 内）。
	if _, err := d.Exec("CREATE INDEX IF NOT EXISTS idx_discussion_log_created_at ON discussion_log(created_at)"); err != nil {
		return fmt.Errorf("migration discussion_log.created_at index: %w", err)
	}
	if _, err := d.Exec("CREATE INDEX IF NOT EXISTS idx_discussion_log_session ON discussion_log(session_id)"); err != nil {
		return fmt.Errorf("migration discussion_log.session_id index: %w", err)
	}
	if !tableOrVTableExists(d, "agent_profiles") {
		if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS agent_profiles (id TEXT PRIMARY KEY, name TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'coder', capabilities TEXT NOT NULL DEFAULT '[]', status TEXT NOT NULL DEFAULT 'active', created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`); err != nil {
			return fmt.Errorf("migration agent_profiles: %w", err)
		}
	}
	if !tableOrVTableExists(d, "fts5_index") {
		if err := RebuildFTS5Index(d); err != nil {
			u.LogShared("FTS5", "open search index err=%v", err)
		}
	}
	if !tableOrVTableExists(d, "session_summaries") {
		if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS session_summaries (
			session_id TEXT PRIMARY KEY,
			source TEXT NOT NULL DEFAULT '',
			review_json TEXT NOT NULL DEFAULT '{}',
			summary TEXT NOT NULL DEFAULT '',
			intent TEXT NOT NULL DEFAULT '',
			entity_refs TEXT NOT NULL DEFAULT '[]',
			quality_score INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL
		)`); err != nil {
			return fmt.Errorf("migration session_summaries: %w", err)
		}
	}
	// Older versions mirrored discussion_log into fts5_index; drop those rows
	// while migrating so upgraded databases don't keep the dead index copy.
	if err := CleanupLegacyDiscussionSearch(d); err != nil {
		u.LogShared("FTS5", "legacy discussion cleanup err=%v", err)
	}
	return nil
}

func tableOrVTableExists(d *sql.DB, name string) bool {
	var count int
	d.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name = ?", name).Scan(&count)
	return count > 0
}

// ColumnExists checks if a column exists in a table.
func ColumnExists(d *sql.DB, table, column string) bool {
	rows, err := d.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk)
		if name == column {
			return true
		}
	}
	return false
}

// migrateSync installs the M2a local sync triggers (opt-in: they only fire
// when _aipmc_sync_state.enabled=1 and remote=0). See M2-DESIGN.md.
// syncBaselineSeqFromConfig reads baseline_seq from <repoRoot>/.pmai/sync.json.
// Missing file / parse error / non-positive value / empty repoRoot → 1.
func syncBaselineSeqFromConfig(repoRoot string) int64 {
	if repoRoot == "" {
		return 1
	}
	b, err := os.ReadFile(filepath.Join(repoRoot, ".pmai", "sync.json"))
	if err != nil {
		return 1
	}
	var cfg struct {
		BaselineSeq int64 `json:"baseline_seq"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil || cfg.BaselineSeq <= 0 {
		return 1
	}
	return cfg.BaselineSeq
}

func migrateSync(d *sql.DB, repoRoot string) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO _aipmc_sync_state (id, cursor, remote, txn_id, enabled) VALUES (1, 0, 0, '', 0)`); err != nil {
		return fmt.Errorf("sync state init: %w", err)
	}
	stmts := []string{
		`CREATE TRIGGER IF NOT EXISTS sync_discussion_log_insert AFTER INSERT ON discussion_log
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'discussion_log', json_array(new.id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='discussion_log' AND record_key=json_array(new.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_discussion_log_update AFTER UPDATE OF metadata, session_id ON discussion_log
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'discussion_log', json_array(new.id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='discussion_log' AND record_key=json_array(new.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_discussion_log_delete AFTER DELETE ON discussion_log
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'discussion_log', json_array(old.id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='discussion_log' AND record_key=json_array(old.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_links_insert AFTER INSERT ON links
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'links',
    json_array(new.source_type, new.source_id, new.relation, new.target_type, new.target_id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='links' AND record_key=json_array(new.source_type, new.source_id, new.relation, new.target_type, new.target_id)), 0),
    json_object('id', new.id, 'source_type', new.source_type, 'source_id', new.source_id, 'relation', new.relation, 'target_type', new.target_type, 'target_id', new.target_id, 'note', new.note, 'created_at', new.created_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_links_update AFTER UPDATE ON links
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'links',
    json_array(new.source_type, new.source_id, new.relation, new.target_type, new.target_id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='links' AND record_key=json_array(new.source_type, new.source_id, new.relation, new.target_type, new.target_id)), 0),
    json_object('id', new.id, 'source_type', new.source_type, 'source_id', new.source_id, 'relation', new.relation, 'target_type', new.target_type, 'target_id', new.target_id, 'note', new.note, 'created_at', new.created_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_links_delete AFTER DELETE ON links
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'links',
    json_array(old.source_type, old.source_id, old.relation, old.target_type, old.target_id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='links' AND record_key=json_array(old.source_type, old.source_id, old.relation, old.target_type, old.target_id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		// M2b: tasks (capture=full, field-level three-way merge). Every task
		// column is snapshotted so remote apply/merge can compare full rows.
		`CREATE TRIGGER IF NOT EXISTS sync_tasks_insert AFTER INSERT ON tasks
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'tasks', json_array(new.id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='tasks' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'status', new.status, 'priority', new.priority, 'phase', new.phase,
      'acceptance_json', new.acceptance_json, 'related_docs_json', new.related_docs_json,
      'related_decisions_json', new.related_decisions_json, 'last_note', new.last_note,
      'updated_at', new.updated_at, 'roadmap_id', new.roadmap_id, 'plan_id', new.plan_id, 'created_at', new.created_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_tasks_update AFTER UPDATE ON tasks
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'tasks', json_array(new.id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='tasks' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'status', new.status, 'priority', new.priority, 'phase', new.phase,
      'acceptance_json', new.acceptance_json, 'related_docs_json', new.related_docs_json,
      'related_decisions_json', new.related_decisions_json, 'last_note', new.last_note,
      'updated_at', new.updated_at, 'roadmap_id', new.roadmap_id, 'plan_id', new.plan_id, 'created_at', new.created_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_tasks_delete AFTER DELETE ON tasks
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'tasks', json_array(old.id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='tasks' AND record_key=json_array(old.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		// v12 (M2b): task_notes is append-only for updates. Capture is key-based
		// like discussion_log: the row JSON is frozen at push time. v17 adds
		// DELETE propagation (hard-delete/purge on the server for the content).
		`CREATE TRIGGER IF NOT EXISTS sync_task_notes_insert AFTER INSERT ON task_notes
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'task_notes', json_array(new.id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='task_notes' AND record_key=json_array(new.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_task_notes_delete AFTER DELETE ON task_notes
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'task_notes', json_array(old.id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='task_notes' AND record_key=json_array(old.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		// v13 (M3): commits are semantic-keyed by canonical id
		// commit-<sha256(json_array(commit_hash))[:16]>. Only rows carrying a
		// normalized full 40/64-char SHA enter sync; legacy empty/short hashes
		// stay local-only.
		`CREATE TRIGGER IF NOT EXISTS sync_commits_insert AFTER INSERT ON commits
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
  AND length(new.commit_hash) IN (40,64) AND new.commit_hash NOT GLOB '*[^0-9a-f]*'
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'commits', json_array(new.id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='commits' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'summary', new.summary, 'evidence_summary', new.evidence_summary,
      'review_notes', new.review_notes, 'branch', new.branch, 'commit_hash', new.commit_hash, 'task_id', new.task_id,
      'decision_id', new.decision_id, 'status', new.status, 'test_status', new.test_status,
      'review_status', new.review_status, 'files_json', new.files_json,
      'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_commits_update AFTER UPDATE ON commits
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
  AND length(new.commit_hash) IN (40,64) AND new.commit_hash NOT GLOB '*[^0-9a-f]*'
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'commits', json_array(new.id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='commits' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'summary', new.summary, 'evidence_summary', new.evidence_summary,
      'review_notes', new.review_notes, 'branch', new.branch, 'commit_hash', new.commit_hash, 'task_id', new.task_id,
      'decision_id', new.decision_id, 'status', new.status, 'test_status', new.test_status,
      'review_status', new.review_status, 'files_json', new.files_json,
      'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_commits_delete AFTER DELETE ON commits
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
  AND length(old.commit_hash) IN (40,64) AND old.commit_hash NOT GLOB '*[^0-9a-f]*'
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'commits', json_array(old.id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='commits' AND record_key=json_array(old.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_commit_tasks_insert AFTER INSERT ON commit_tasks
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
  AND EXISTS (SELECT 1 FROM commits c WHERE c.id=new.commit_id
    AND length(c.commit_hash) IN (40,64) AND c.commit_hash NOT GLOB '*[^0-9a-f]*')
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'commit_tasks', json_array(new.commit_id, new.task_id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='commit_tasks' AND record_key=json_array(new.commit_id, new.task_id)), 0),
    json_object('commit_id', new.commit_id, 'task_id', new.task_id, 'created_at', new.created_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_commit_tasks_update AFTER UPDATE ON commit_tasks
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
  AND EXISTS (SELECT 1 FROM commits c WHERE c.id=new.commit_id
    AND length(c.commit_hash) IN (40,64) AND c.commit_hash NOT GLOB '*[^0-9a-f]*')
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'commit_tasks', json_array(new.commit_id, new.task_id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='commit_tasks' AND record_key=json_array(new.commit_id, new.task_id)), 0),
    json_object('commit_id', new.commit_id, 'task_id', new.task_id, 'created_at', new.created_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_commit_tasks_delete AFTER DELETE ON commit_tasks
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
  AND EXISTS (SELECT 1 FROM commits c WHERE c.id=old.commit_id
    AND length(c.commit_hash) IN (40,64) AND c.commit_hash NOT GLOB '*[^0-9a-f]*')
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'commit_tasks', json_array(old.commit_id, old.task_id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='commit_tasks' AND record_key=json_array(old.commit_id, old.task_id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_decisions_insert AFTER INSERT ON decisions
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'decisions', json_array(new.id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='decisions' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'date', new.date, 'status', new.status, 'background', new.background, 'decision_text', new.decision_text, 'impact_json', new.impact_json, 'alternatives_json', new.alternatives_json, 'related_tasks_json', new.related_tasks_json, 'updates_canon', new.updates_canon),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_decisions_update AFTER UPDATE ON decisions
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'decisions', json_array(new.id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='decisions' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'date', new.date, 'status', new.status, 'background', new.background, 'decision_text', new.decision_text, 'impact_json', new.impact_json, 'alternatives_json', new.alternatives_json, 'related_tasks_json', new.related_tasks_json, 'updates_canon', new.updates_canon),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_decisions_delete AFTER DELETE ON decisions
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'decisions', json_array(old.id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='decisions' AND record_key=json_array(old.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_bugs_insert AFTER INSERT ON bugs
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'bugs', json_array(new.id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='bugs' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'description', new.description, 'severity', new.severity, 'status', new.status, 'commit_id', new.commit_id, 'task_id', new.task_id, 'error', new.error, 'files', new.files, 'root_cause', new.root_cause, 'fix', new.fix, 'tags', new.tags, 'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_bugs_update AFTER UPDATE ON bugs
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'bugs', json_array(new.id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='bugs' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'description', new.description, 'severity', new.severity, 'status', new.status, 'commit_id', new.commit_id, 'task_id', new.task_id, 'error', new.error, 'files', new.files, 'root_cause', new.root_cause, 'fix', new.fix, 'tags', new.tags, 'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_bugs_delete AFTER DELETE ON bugs
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'bugs', json_array(old.id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='bugs' AND record_key=json_array(old.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_visions_insert AFTER INSERT ON visions
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'visions', json_array(new.id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='visions' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'summary', new.summary, 'status', new.status, 'horizon', new.horizon, 'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_visions_update AFTER UPDATE ON visions
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'visions', json_array(new.id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='visions' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'summary', new.summary, 'status', new.status, 'horizon', new.horizon, 'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_visions_delete AFTER DELETE ON visions
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'visions', json_array(old.id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='visions' AND record_key=json_array(old.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_roadmap_insert AFTER INSERT ON roadmap
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'roadmap', json_array(new.id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='roadmap' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'vision_id', new.vision_id, 'title', new.title, 'target_date', new.target_date, 'status', new.status, 'priority', new.priority, 'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_roadmap_update AFTER UPDATE ON roadmap
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'roadmap', json_array(new.id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='roadmap' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'vision_id', new.vision_id, 'title', new.title, 'target_date', new.target_date, 'status', new.status, 'priority', new.priority, 'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_roadmap_delete AFTER DELETE ON roadmap
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'roadmap', json_array(old.id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='roadmap' AND record_key=json_array(old.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_plans_insert AFTER INSERT ON plans
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'plans', json_array(new.id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='plans' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'roadmap_id', new.roadmap_id, 'vision_id', new.vision_id, 'title', new.title, 'goal', new.goal, 'status', new.status, 'priority', new.priority, 'scope_json', new.scope_json, 'risks_json', new.risks_json, 'assumptions_json', new.assumptions_json, 'task_ids_json', new.task_ids_json, 'source', new.source, 'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_plans_update AFTER UPDATE ON plans
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'plans', json_array(new.id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='plans' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'roadmap_id', new.roadmap_id, 'vision_id', new.vision_id, 'title', new.title, 'goal', new.goal, 'status', new.status, 'priority', new.priority, 'scope_json', new.scope_json, 'risks_json', new.risks_json, 'assumptions_json', new.assumptions_json, 'task_ids_json', new.task_ids_json, 'source', new.source, 'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_plans_delete AFTER DELETE ON plans
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'plans', json_array(old.id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='plans' AND record_key=json_array(old.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_principles_insert AFTER INSERT ON principles
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'principles', json_array(new.id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='principles' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'summary', new.summary, 'kind', new.kind, 'status', new.status, 'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_principles_update AFTER UPDATE ON principles
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'principles', json_array(new.id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='principles' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'summary', new.summary, 'kind', new.kind, 'status', new.status, 'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_principles_delete AFTER DELETE ON principles
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'principles', json_array(old.id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='principles' AND record_key=json_array(old.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_ideas_insert AFTER INSERT ON ideas
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'ideas', json_array(new.id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='ideas' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'summary', new.summary, 'impact', new.impact, 'source', new.source, 'status', new.status, 'canon_conflict', new.canon_conflict, 'current_summary', new.current_summary, 'main_question', new.main_question, 'recommended_next_action', new.recommended_next_action, 'updated_at', new.updated_at, 'created_at', new.created_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_ideas_update AFTER UPDATE ON ideas
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'ideas', json_array(new.id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='ideas' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'title', new.title, 'summary', new.summary, 'impact', new.impact, 'source', new.source, 'status', new.status, 'canon_conflict', new.canon_conflict, 'current_summary', new.current_summary, 'main_question', new.main_question, 'recommended_next_action', new.recommended_next_action, 'updated_at', new.updated_at, 'created_at', new.created_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_ideas_delete AFTER DELETE ON ideas
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'ideas', json_array(old.id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='ideas' AND record_key=json_array(old.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_verification_log_insert AFTER INSERT ON verification_log
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'verification_log', json_array(new.id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='verification_log' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'scene', new.scene, 'device', new.device, 'ksn', new.ksn, 'result', new.result, 'detail', new.detail, 'session_id', new.session_id, 'project', new.project, 'task_id', new.task_id, 'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_verification_log_update AFTER UPDATE ON verification_log
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'verification_log', json_array(new.id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='verification_log' AND record_key=json_array(new.id)), 0),
    json_object('id', new.id, 'scene', new.scene, 'device', new.device, 'ksn', new.ksn, 'result', new.result, 'detail', new.detail, 'session_id', new.session_id, 'project', new.project, 'task_id', new.task_id, 'created_at', new.created_at, 'updated_at', new.updated_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_verification_log_delete AFTER DELETE ON verification_log
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'verification_log', json_array(old.id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='verification_log' AND record_key=json_array(old.id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_shared_session_summaries_insert AFTER INSERT ON shared_session_summaries
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'shared_session_summaries', json_array(new.session_id), 'insert',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='shared_session_summaries' AND record_key=json_array(new.session_id)), 0),
    json_object('session_id', new.session_id, 'source', new.source, 'summary', new.summary, 'created_at', new.created_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_shared_session_summaries_update AFTER UPDATE ON shared_session_summaries
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'shared_session_summaries', json_array(new.session_id), 'update',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='shared_session_summaries' AND record_key=json_array(new.session_id)), 0),
    json_object('session_id', new.session_id, 'source', new.source, 'summary', new.summary, 'created_at', new.created_at),
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
		`CREATE TRIGGER IF NOT EXISTS sync_shared_session_summaries_delete AFTER DELETE ON shared_session_summaries
WHEN EXISTS (SELECT 1 FROM _aipmc_sync_state WHERE id=1 AND remote=0 AND enabled=1)
BEGIN
  INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
  VALUES (lower(hex(randomblob(16))), 'shared_session_summaries', json_array(old.session_id), 'delete',
    COALESCE((SELECT version FROM _aipmc_sync_revisions WHERE table_name='shared_session_summaries' AND record_key=json_array(old.session_id)), 0),
    NULL,
    COALESCE((SELECT txn_id FROM _aipmc_sync_state WHERE id=1), ''),
    strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END`,
	}
	for _, s := range v16SyncTriggerSpecs {
		stmts = append(stmts, buildSyncTriggerSQL(s)...)
	}
	for _, q := range stmts {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("sync trigger: %w", err)
		}
	}
	// Baseline version for seeds: read from the local .pmai/sync.json
	// (default 1 for pre-rebaseline devices). After a rebaseline
	// (baseline_seq>1) the seed must match the server-side backfill version.
	baseSeq := syncBaselineSeqFromConfig(repoRoot)
	// v11 (M2b): an existing synced database (cursor>0) may predate the tasks
	// registry; seed tasks revisions at the local baseline version with
	// base_json = row JSON so post-upgrade edits share the same base as the
	// server-side EnsureRegistryTables backfill.
	if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json)
  SELECT 'tasks', json_array(id), ?, 0,
         json_object('id', id, 'title', title, 'status', status, 'priority', priority, 'phase', phase,
           'acceptance_json', acceptance_json, 'related_docs_json', related_docs_json,
           'related_decisions_json', related_decisions_json, 'last_note', last_note,
           'updated_at', updated_at, 'roadmap_id', roadmap_id, 'plan_id', plan_id, 'created_at', created_at)
  FROM tasks
  WHERE COALESCE((SELECT cursor FROM _aipmc_sync_state WHERE id=1), 0) > 0
    AND NOT EXISTS (SELECT 1 FROM _aipmc_sync_revisions r
      WHERE r.table_name='tasks' AND r.record_key=json_array(tasks.id))
  ON CONFLICT(table_name, record_key) DO NOTHING`, baseSeq); err != nil {
		return fmt.Errorf("sync tasks baseline revisions: %w", err)
	}
	// v12 (M2b): same backfill for append-only task_notes.
	if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json)
  SELECT 'task_notes', json_array(id), ?, 0, NULL
  FROM task_notes
  WHERE COALESCE((SELECT cursor FROM _aipmc_sync_state WHERE id=1), 0) > 0
    AND NOT EXISTS (SELECT 1 FROM _aipmc_sync_revisions r
      WHERE r.table_name='task_notes' AND r.record_key=json_array(task_notes.id))
  ON CONFLICT(table_name, record_key) DO NOTHING`, baseSeq); err != nil {
		return fmt.Errorf("sync task_notes baseline revisions: %w", err)
	}
	// v13 (M3): seed commits/commit_tasks for existing synced databases. Rows
	// without a normalized full SHA are intentionally local-only (their
	// triggers do not fire and selectRowKeys filters them out).
	if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json)
  SELECT 'commits', json_array(id), ?, 0,
         json_object('id', id, 'title', title, 'summary', summary, 'evidence_summary', evidence_summary,
           'review_notes', review_notes, 'branch', branch, 'commit_hash', commit_hash, 'task_id', task_id,
           'decision_id', decision_id, 'status', status, 'test_status', test_status,
           'review_status', review_status, 'files_json', files_json,
           'created_at', created_at, 'updated_at', updated_at)
  FROM commits
  WHERE COALESCE((SELECT cursor FROM _aipmc_sync_state WHERE id=1), 0) > 0
    AND length(commit_hash) IN (40,64) AND commit_hash NOT GLOB '*[^0-9a-f]*'
    AND NOT EXISTS (SELECT 1 FROM _aipmc_sync_revisions r
      WHERE r.table_name='commits' AND r.record_key=json_array(commits.id))
  ON CONFLICT(table_name, record_key) DO NOTHING`, baseSeq); err != nil {
		return fmt.Errorf("sync commits baseline revisions: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json)
  SELECT 'commit_tasks', json_array(ct.commit_id, ct.task_id), ?, 0,
         json_object('commit_id', ct.commit_id, 'task_id', ct.task_id, 'created_at', ct.created_at)
  FROM commit_tasks ct
  JOIN commits c ON c.id = ct.commit_id
  WHERE COALESCE((SELECT cursor FROM _aipmc_sync_state WHERE id=1), 0) > 0
    AND length(c.commit_hash) IN (40,64) AND c.commit_hash NOT GLOB '*[^0-9a-f]*'
    AND NOT EXISTS (SELECT 1 FROM _aipmc_sync_revisions r
      WHERE r.table_name='commit_tasks' AND r.record_key=json_array(ct.commit_id, ct.task_id))
  ON CONFLICT(table_name, record_key) DO NOTHING`, baseSeq); err != nil {
		return fmt.Errorf("sync commit_tasks baseline revisions: %w", err)
	}
	// Before v14 these tables were private and absent from filtered
	// baselines. Never invent a remote version for an unconfirmed row.
	// Downloaded baselines have capture disabled and are seeded by InitLocal.
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 14 {
		if err := enqueueV14History(tx); err != nil {
			return err
		}
	}
	if version < 16 {
		if err := enqueueV16History(tx); err != nil {
			return fmt.Errorf("enqueue v16 history: %w", err)
		}
	}
	return tx.Commit()
}

// ResumeSyncCapture reactivates a verified existing binding without
// resetting its cursor, revisions, conflicts or pending operations. Rows
// created while capture was off have no revision, including pre-v14 history.
func ResumeSyncCapture(d *sql.DB, cursor int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec("UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1 AND cursor=? AND cursor>0 AND remote=0", cursor)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("sync state changed during resume")
	}
	if err := reconcilePausedLocalSync(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// enqueueV14History uses base zero so a pre-existing server row follows
// normal conflict handling. Keep retries safe if migration stops before
// user_version is written. Only identifiers from this fixed list enter SQL.
func enqueueV14History(tx *sql.Tx) error {
	var active bool
	if err := tx.QueryRow("SELECT enabled=1 AND cursor>0 FROM _aipmc_sync_state WHERE id=1").Scan(&active); err != nil {
		return err
	}
	if !active {
		return nil
	}
	for _, spec := range []struct{ table, payload string }{
		{"decisions", `json_object('id', id, 'title', title, 'date', date, 'status', status, 'background', background,
           'decision_text', decision_text, 'impact_json', impact_json, 'alternatives_json', alternatives_json,
           'related_tasks_json', related_tasks_json, 'updates_canon', updates_canon)`},
		{"bugs", `json_object('id', id, 'title', title, 'description', description, 'severity', severity,
           'status', status, 'commit_id', commit_id, 'task_id', task_id, 'error', error, 'files', files,
           'root_cause', root_cause, 'fix', fix, 'tags', tags, 'created_at', created_at, 'updated_at', updated_at)`},
		{"visions", `json_object('id', id, 'title', title, 'summary', summary, 'status', status, 'horizon', horizon, 'created_at', created_at, 'updated_at', updated_at)`},
		{"roadmap", `json_object('id', id, 'vision_id', vision_id, 'title', title, 'target_date', target_date, 'status', status, 'priority', priority, 'created_at', created_at, 'updated_at', updated_at)`},
		{"plans", `json_object('id', id, 'roadmap_id', roadmap_id, 'vision_id', vision_id, 'title', title, 'goal', goal, 'status', status, 'priority', priority, 'scope_json', scope_json, 'risks_json', risks_json, 'assumptions_json', assumptions_json, 'task_ids_json', task_ids_json, 'source', source, 'created_at', created_at, 'updated_at', updated_at)`},
		{"principles", `json_object('id', id, 'title', title, 'summary', summary, 'kind', kind, 'status', status, 'created_at', created_at, 'updated_at', updated_at)`},
		{"ideas", `json_object('id', id, 'title', title, 'summary', summary, 'impact', impact, 'source', source, 'status', status, 'canon_conflict', canon_conflict, 'current_summary', current_summary, 'main_question', main_question, 'recommended_next_action', recommended_next_action, 'updated_at', updated_at, 'created_at', created_at)`},
		{"verification_log", `json_object('id', id, 'scene', scene, 'device', device, 'ksn', ksn, 'result', result, 'detail', detail, 'session_id', session_id, 'project', project, 'task_id', task_id, 'created_at', created_at, 'updated_at', updated_at)`},
	} {
		_, err := tx.Exec(`INSERT INTO _aipmc_sync_outbox
            (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
            SELECT lower(hex(randomblob(16))), ?1, json_array(src.id), 'insert', 0, `+spec.payload+`, '', strftime('%Y-%m-%dT%H:%M:%SZ','now')
            FROM `+spec.table+` AS src
            WHERE NOT EXISTS (SELECT 1 FROM _aipmc_sync_revisions WHERE table_name=?1 AND record_key=json_array(src.id))
              AND NOT EXISTS (SELECT 1 FROM _aipmc_sync_outbox WHERE table_name=?1 AND record_key=json_array(src.id))`, spec.table)
		if err != nil {
			return fmt.Errorf("queue legacy %s: %w", spec.table, err)
		}
	}
	return nil
}

// enqueueV16History queues pre-existing rows of the v16 shared memory tables
// (idea_comments / daily_notes / threads / thread_items / canon / canon_items
// / doc_records) as base-0 inserts so they reach the server after a schema
// upgrade or a paused/resumed binding. Idempotent: rows that already have a
// revision or a pending outbox op are skipped. Only identifiers from this
// fixed list enter SQL.
func enqueueV16History(tx *sql.Tx) error {
	var active bool
	if err := tx.QueryRow("SELECT enabled=1 AND cursor>0 FROM _aipmc_sync_state WHERE id=1").Scan(&active); err != nil {
		return err
	}
	if !active {
		return nil
	}
	for _, spec := range []struct{ table, key, payload string }{
		{"idea_comments", "json_array(src.id)", `json_object('id', id, 'idea_id', idea_id, 'author_type', author_type, 'author_name', author_name, 'kind', kind, 'content', content, 'created_at', created_at)`},
		{"daily_notes", "json_array(src.note_date)", `json_object('note_date', note_date, 'completed_json', completed_json, 'problems_json', problems_json, 'risks_json', risks_json, 'next_json', next_json, 'updated_at', updated_at)`},
		{"threads", "json_array(src.id)", `json_object('id', id, 'title', title, 'summary', summary, 'status', status, 'source', source, 'created_at', created_at, 'updated_at', updated_at)`},
		{"thread_items", "json_array(src.thread_id, src.entity_type, src.entity_id)", `json_object('thread_id', thread_id, 'entity_type', entity_type, 'entity_id', entity_id, 'added_at', added_at, 'note', note)`},
		{"canon", "json_array(src.id)", `json_object('id', id, 'updated_at', updated_at, 'product_goal', product_goal, 'engineering_focus', engineering_focus, 'architecture', architecture)`},
		{"canon_items", "json_array(src.item_type, src.position)", `json_object('item_type', item_type, 'position', position, 'value', value)`},
		{"doc_records", "json_array(src.path)", `json_object('path', path, 'type', type, 'status', status, 'layer', layer, 'source_of_truth', source_of_truth, 'last_reviewed', last_reviewed, 'superseded_by', superseded_by)`},
		{"graph_edges", "json_array(src.id)", `json_object('id', id, 'source_type', source_type, 'source_id', source_id, 'edge_type', edge_type, 'target_type', target_type, 'target_id', target_id, 'weight', weight, 'evidence_json', evidence_json, 'created_at', created_at)`},
	} {
		_, err := tx.Exec(`INSERT INTO _aipmc_sync_outbox
            (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
            SELECT lower(hex(randomblob(16))), ?1, `+spec.key+`, 'insert', 0, `+spec.payload+`, '', strftime('%Y-%m-%dT%H:%M:%SZ','now')
            FROM `+spec.table+` AS src
            WHERE NOT EXISTS (SELECT 1 FROM _aipmc_sync_revisions WHERE table_name=?1 AND record_key=`+spec.key+`)
              AND NOT EXISTS (SELECT 1 FROM _aipmc_sync_outbox WHERE table_name=?1 AND record_key=`+spec.key+`)`, spec.table)
		if err != nil {
			return fmt.Errorf("queue v16 %s: %w", spec.table, err)
		}
	}
	return nil
}

// CanonicalLinkID returns the deterministic links.id for a semantic record key
// (the exact text produced by SQLite json_array(source_type, source_id,
// relation, target_type, target_id)):
//
//	"link-" + hex(sha256(recordKey))[:16]
//
// Canonical ids keep the same semantic link identical across devices
// (M2-DESIGN §7).
func CanonicalLinkID(recordKey string) string {
	sum := sha256.Sum256([]byte(recordKey))
	return "link-" + hex.EncodeToString(sum[:8])
}

// CanonicalGraphEdgeID returns the deterministic graph_edges.id for a semantic
// edge key (the exact text produced by SQLite json_array(source_type,
// source_id, edge_type, target_type, target_id)):
//
//	"gedge-" + hex(sha256(recordKey))[:16]
//
// Deterministic ids make independently derived edges converge on the same
// record key across devices so graph_edges can be shared via sync instead of
// colliding on idx_graph_edges_unique with different random ids.
func CanonicalGraphEdgeID(recordKey string) string {
	sum := sha256.Sum256([]byte(recordKey))
	return "gedge-" + hex.EncodeToString(sum[:8])
}

// MigrateGraphEdgeCanonicalIDs rewrites legacy random graph_edges.id values to
// their canonical deterministic ids. Idempotent with a read-only fast path;
// capture is suppressed (remote=1, restored in the same transaction) so the
// rewrite itself generates no outbox ops.
func MigrateGraphEdgeCanonicalIDs(d *sql.DB) (int, error) {
	rows, err := d.Query(`SELECT id, json_array(source_type, source_id, edge_type, target_type, target_id) FROM graph_edges`)
	if err != nil {
		return 0, err
	}
	type fix struct{ oldID, newID string }
	var fixes []fix
	for rows.Next() {
		var id, key string
		if err := rows.Scan(&id, &key); err != nil {
			rows.Close()
			return 0, err
		}
		if want := CanonicalGraphEdgeID(key); want != id {
			fixes = append(fixes, fix{oldID: id, newID: want})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	if len(fixes) == 0 {
		return 0, nil
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	prevRemote := 0
	if rerr := tx.QueryRow("SELECT remote FROM _aipmc_sync_state WHERE id=1").Scan(&prevRemote); rerr != nil && !errors.Is(rerr, sql.ErrNoRows) {
		return 0, rerr
	}
	if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=1 WHERE id=1"); err != nil {
		return 0, err
	}
	// Two-phase rename avoids transient PK collisions if one row's old id
	// already equals another row's canonical id.
	for i, f := range fixes {
		if _, err := tx.Exec("UPDATE graph_edges SET id=? WHERE id=?", fmt.Sprintf("__edgemig__%d", i), f.oldID); err != nil {
			return 0, err
		}
	}
	for i, f := range fixes {
		if _, err := tx.Exec("UPDATE graph_edges SET id=? WHERE id=?", f.newID, fmt.Sprintf("__edgemig__%d", i)); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=? WHERE id=1", prevRemote); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(fixes), nil
}

// MigrateLinkCanonicalIDs rewrites legacy random links.id values to their
// canonical ids (M2-DESIGN §7) and returns the number of duplicate semantic
// rows collapsed (0 when idx_links_unique already guarantees uniqueness). It
// is idempotent with a read-only fast path, so calling it on every
// `sync enable` is cheap. Capture is suppressed for the rewrite (remote=1,
// restored in the same transaction) so no outbox ops are generated.
func MigrateLinkCanonicalIDs(d *sql.DB) (int, error) {
	need, err := linksNeedCanonicalMigration(d)
	if err != nil {
		return 0, err
	}
	if !need {
		return 0, nil
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	prevRemote := 0
	err = tx.QueryRow("SELECT remote FROM _aipmc_sync_state WHERE id=1").Scan(&prevRemote)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=1 WHERE id=1"); err != nil {
		return 0, err
	}
	// Defensive dedupe for pre-idx_links_unique databases: keep the newest row
	// per semantic 5-tuple. A no-op when the unique index exists.
	res, err := tx.Exec(`DELETE FROM links WHERE rowid IN (
  SELECT l.rowid FROM links l
  WHERE EXISTS (
    SELECT 1 FROM links n
    WHERE n.source_type=l.source_type AND n.source_id=l.source_id AND n.relation=l.relation
      AND n.target_type=l.target_type AND n.target_id=l.target_id
      AND (n.created_at > l.created_at OR (n.created_at = l.created_at AND n.rowid > l.rowid))
  )
)`)
	if err != nil {
		return 0, err
	}
	deduped := 0
	if n, nerr := res.RowsAffected(); nerr == nil {
		deduped = int(n)
	}
	rows, err := tx.Query(`SELECT rowid, id, json_array(source_type, source_id, relation, target_type, target_id) FROM links`)
	if err != nil {
		return 0, err
	}
	type linkFix struct {
		rowid int64
		old   string
		id    string
	}
	var fixes []linkFix
	for rows.Next() {
		var rowid int64
		var id, key string
		if err := rows.Scan(&rowid, &id, &key); err != nil {
			rows.Close()
			return 0, err
		}
		if want := CanonicalLinkID(key); want != id {
			fixes = append(fixes, linkFix{rowid: rowid, old: id, id: want})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	if len(fixes) > 0 {
		// Keep graph_edges evidence in sync: CreateLink dual-writes
		// {"via":"link_entities","link_id":<links.id>} (Claude 17:14 #3).
		for _, f := range fixes {
			if _, err := tx.Exec(`UPDATE graph_edges SET evidence_json = json_set(evidence_json, '$.link_id', ?)
 WHERE json_valid(evidence_json) AND json_extract(evidence_json, '$.link_id') = ?`, f.id, f.old); err != nil {
				return 0, err
			}
		}
		// Two-phase rename avoids transient PK collisions when one row's old
		// random id equals another row's canonical id.
		for _, f := range fixes {
			if _, err := tx.Exec("UPDATE links SET id=? WHERE rowid=?", fmt.Sprintf("__linkmig__%d", f.rowid), f.rowid); err != nil {
				return 0, err
			}
		}
		for _, f := range fixes {
			if _, err := tx.Exec("UPDATE links SET id=? WHERE rowid=?", f.id, f.rowid); err != nil {
				return 0, err
			}
		}
	}
	if _, err := tx.Exec("UPDATE _aipmc_sync_state SET remote=? WHERE id=1", prevRemote); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deduped, nil
}

func migrateLinkCanonicalIDs(d *sql.DB) (int, error) { return MigrateLinkCanonicalIDs(d) }

// linksNeedCanonicalMigration reports whether any links.id differs from its
// canonical value. Read-only; lets callers skip a write transaction.
func linksNeedCanonicalMigration(d *sql.DB) (bool, error) {
	rows, err := d.Query(`SELECT id, json_array(source_type, source_id, relation, target_type, target_id) FROM links`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, key string
		if err := rows.Scan(&id, &key); err != nil {
			return false, err
		}
		if CanonicalLinkID(key) != id {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ── FTS5 helpers ──────────────────────────────────────────────────────

const insertTaskSearchRows = `INSERT INTO fts5_index(content, entity_type, entity_id, title)
	SELECT title || ' ' || COALESCE(plan_id, '') || ' ' || last_note || ' ' || COALESCE((
		SELECT group_concat(DISTINCT content) FROM task_notes
		WHERE task_id = tasks.id AND mode <> 'system' AND instr(tasks.last_note, content) = 0
	), ''), 'task', id, title FROM tasks`

func migrateTaskSearch(d *sql.DB) error {
	version, err := schemaVersion(d)
	if err != nil || version >= 8 {
		return err
	}
	if err := RetryBusy(func() error {
		tx, err := d.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		const queueNewTask = `INSERT OR IGNORE INTO task_search_pending(task_id) VALUES (new.id);`
		for _, stmt := range []string{
			`CREATE INDEX IF NOT EXISTS idx_task_notes_task_created_at ON task_notes(task_id, created_at, id)`,
			`CREATE TABLE IF NOT EXISTS task_search_pending (task_id TEXT PRIMARY KEY)`,
			`DROP TRIGGER IF EXISTS search_tasks_insert`,
			`DROP TRIGGER IF EXISTS search_tasks_update`,
			`DROP TRIGGER IF EXISTS search_tasks_delete`,
			`CREATE TRIGGER search_tasks_insert AFTER INSERT ON tasks BEGIN ` + queueNewTask + ` END`,
			`CREATE TRIGGER search_tasks_update AFTER UPDATE OF title, plan_id, last_note ON tasks
			WHEN old.title IS NOT new.title OR old.plan_id IS NOT new.plan_id OR old.last_note IS NOT new.last_note
			BEGIN ` + queueNewTask + ` END`,
			`CREATE TRIGGER search_tasks_delete AFTER DELETE ON tasks BEGIN
			INSERT OR IGNORE INTO task_search_pending(task_id) VALUES (old.id); END`,
			`INSERT OR IGNORE INTO task_search_pending(task_id) VALUES ('')`,
		} {
			if _, err := tx.Exec(stmt); err != nil {
				return err
			}
		}
		return tx.Commit()
	}); err != nil {
		return err
	}
	if err := SyncPendingTaskSearch(d); err != nil {
		if repairErr := RebuildFTS5Index(d); repairErr != nil {
			u.LogShared("FTS5", "task backfill pending err=%v repair_err=%v", err, repairErr)
		}
	}
	return nil
}

// SyncPendingTaskSearch indexes canonical task data and consumes its queue in
// one transaction. A failed index write leaves both tasks and the queue intact.
// The empty ID requests a complete task backfill after a schema upgrade.
func SyncPendingTaskSearch(d *sql.DB) error {
	return syncPendingSearch(d, "task", "task_search_pending", "task_id", insertTaskSearchRows)
}

// SyncFTS5Entity inserts or updates an entity in the FTS5 index.
func SyncFTS5Entity(d *sql.DB, entityType, entityID, title, content string) error {
	_, err := d.Exec("INSERT OR REPLACE INTO fts5_index (content, entity_type, entity_id, title) VALUES (?, ?, ?, ?)",
		content, entityType, entityID, title)
	return err
}

// DeleteFTS5Entity removes an entity from the FTS5 index.
func DeleteFTS5Entity(d *sql.DB, entityType, entityID string) error {
	_, err := d.Exec("DELETE FROM fts5_index WHERE entity_type = ? AND entity_id = ?", entityType, entityID)
	return err
}

// ── Config ────────────────────────────────────────────────────────────

// AgentOverride mirrors the key fields of agent profiles for per-project overrides.
// Empty fields are not applied — the global value is kept.
type AgentOverride struct {
	Model           string            `json:"model,omitempty"`
	EffortLevel     string            `json:"effort_level,omitempty"`
	SubAgentModel   string            `json:"sub_agent_model,omitempty"`
	OpusModel       string            `json:"opus_model,omitempty"`
	SonnetModel     string            `json:"sonnet_model,omitempty"`
	HaikuModel      string            `json:"haiku_model,omitempty"`
	SmallFastModel  string            `json:"small_fast_model,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
	ExtraEnv        map[string]string `json:"extra_env,omitempty"`
}

// AgentRuntime is the resolved agent configuration after merging global profile + project overrides.
type AgentRuntime struct {
	Model           string
	EffortLevel     string
	SubAgentModel   string
	OpusModel       string
	SonnetModel     string
	HaikuModel      string
	SmallFastModel  string
	ReasoningEffort string
	ExtraEnv        map[string]string
}

// Config holds runtime configuration.
type Config struct {
	WebHost             string                   `json:"web_host"`
	WebPort             int                      `json:"web_port"`
	AIEndpoint          string                   `json:"ai_endpoint,omitempty"`
	AIEmbeddingEndpoint string                   `json:"ai_embedding_endpoint,omitempty"`
	AIModel             string                   `json:"ai_model,omitempty"`
	AIChatModel         string                   `json:"ai_chat_model,omitempty"`
	AIApiKey            string                   `json:"ai_api_key,omitempty"`
	Model               string                   `json:"model,omitempty"`           // per-project default virtual model
	AgentOverrides      map[string]AgentOverride `json:"agent_overrides,omitempty"` // per-project per-agent overrides
}

// LoadConfig reads config from config.json for the current project (cwd or
// PMAI_HOME).
func LoadConfig() Config {
	return LoadConfigFor("")
}

// LoadConfigFor reads a specific project's .pmai/config.json without changing
// the process cwd. An empty projectPath resolves via RuntimeDir (PMAI_HOME /
// upward .pmai lookup), preserving LoadConfig's pre-existing semantics. Used
// by the pipeline to give each project its own AI model.
func LoadConfigFor(projectPath string) Config {
	cfg := Config{WebHost: "127.0.0.1", WebPort: 8720}
	var configPath string
	if projectPath == "" {
		if dir, err := RuntimeDir(); err == nil {
			configPath = filepath.Join(dir, "config.json")
		}
	} else {
		configPath = filepath.Join(projectPath, ".pmai", "config.json")
	}
	if configPath == "" {
		return cfg
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return cfg
	}
	var raw map[string]any
	if json.Unmarshal(data, &raw) == nil {
		if h, ok := raw["web_host"].(string); ok {
			cfg.WebHost = h
		}
		if p, ok := raw["web_port"].(float64); ok {
			cfg.WebPort = int(p)
		}
		if cfg.AIEndpoint == "" {
			if v, ok := raw["ai_endpoint"].(string); ok {
				cfg.AIEndpoint = v
			}
		}
		if cfg.AIEmbeddingEndpoint == "" {
			if v, ok := raw["ai_embedding_endpoint"].(string); ok {
				cfg.AIEmbeddingEndpoint = v
			}
		}
		if cfg.AIModel == "" {
			if v, ok := raw["ai_model"].(string); ok {
				cfg.AIModel = v
			}
		}
		if cfg.AIChatModel == "" {
			if v, ok := raw["ai_chat_model"].(string); ok {
				cfg.AIChatModel = v
			}
		}
		if cfg.AIApiKey == "" {
			if v, ok := raw["ai_api_key"].(string); ok {
				cfg.AIApiKey = v
			}
		}
	}
	return cfg
}

// writePrivateFile writes a config/credential-adjacent file with 0600
// permissions (also tightening pre-existing files created with 0644).
func writePrivateFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// SaveConfig writes config to config.json.
func SaveConfig(cfg Config) error {
	dir, err := RuntimeDir()
	if err != nil {
		os.MkdirAll(dir, 0755)
		dir, _ = RuntimeDir()
	}
	return writePrivateFile(filepath.Join(dir, "config.json"), u.MustMarshal(cfg))
}

// ClaudeProfile stores Claude Code–specific launch configuration.
type ClaudeProfile struct {
	Model          string            `json:"model"`            // → ANTHROPIC_MODEL
	SubAgentModel  string            `json:"sub_agent_model"`  // → CLAUDE_CODE_SUBAGENT_MODEL
	OpusModel      string            `json:"opus_model"`       // → ANTHROPIC_DEFAULT_OPUS_MODEL
	SonnetModel    string            `json:"sonnet_model"`     // → ANTHROPIC_DEFAULT_SONNET_MODEL
	HaikuModel     string            `json:"haiku_model"`      // → ANTHROPIC_DEFAULT_HAIKU_MODEL
	SmallFastModel string            `json:"small_fast_model"` // → ANTHROPIC_SMALL_FAST_MODEL
	EffortLevel    string            `json:"effort_level"`     // → CLAUDE_CODE_EFFORT_LEVEL
	ExtraEnv       map[string]string `json:"extra_env,omitempty"`
}

// CodexProfile stores Codex CLI–specific launch configuration.
type CodexProfile struct {
	Model           string            `json:"model"`            // → proxy.config.toml model
	ReasoningEffort string            `json:"reasoning_effort"` // → proxy.config.toml model_reasoning_effort
	ExtraEnv        map[string]string `json:"extra_env,omitempty"`
}

// GeminiProfile stores Gemini CLI–specific launch configuration.
type GeminiProfile struct {
	ExtraEnv map[string]string `json:"extra_env,omitempty"`
}

// OpenCodeProfile stores OpenCode–specific launch configuration.
type OpenCodeProfile struct {
	Models   []string          `json:"models"`
	ExtraEnv map[string]string `json:"extra_env,omitempty"`
}

// GlobalConfig holds proxy configuration stored at ~/.aipmc/config.json.
type GlobalConfig struct {
	ProxyPort     int               `json:"proxy_port"`
	ProxyBindAddr string            `json:"proxy_bind_addr,omitempty"`
	UpstreamURL   string            `json:"upstream_url"`
	ProxyModel    string            `json:"proxy_model"` // deprecated: use per-agent profiles
	ProxyLogDir   string            `json:"proxy_log_dir"`
	AnthropicURL  string            `json:"anthropic_url"`
	ExtraEnv      map[string]string `json:"extra_env,omitempty"` // deprecated: use per-agent profiles

	// DefaultModel is the fallback virtual model used when no per-agent model is configured.
	DefaultModel string `json:"default_model,omitempty"`

	// VisionModel is the user-selected default model for aipmc_vision image
	// analysis (configured via the web UI). Empty = auto selection.
	VisionModel string `json:"vision_model,omitempty"`

	Claude   ClaudeProfile   `json:"claude"`
	Codex    CodexProfile    `json:"codex"`
	Gemini   GeminiProfile   `json:"gemini"`
	OpenCode OpenCodeProfile `json:"opencode"`
}

func globalConfigPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".aipmc", "config.json")
}

// SyncOpencodeModels writes the given model list into opencode.json's
// provider.aipm.models section, preserving all other keys (MCP, $schema, etc.).
// If models is empty, the aipm provider entry is left untouched.
func SyncOpencodeModels(projectRoot string, models []string) error {
	if projectRoot == "" {
		return nil
	}
	configPath := filepath.Join(projectRoot, "opencode.json")

	cfg := map[string]any{}
	if data, err := os.ReadFile(configPath); err != nil {
		// No existing opencode.json — nothing to sync into
		return nil
	} else if err := json.Unmarshal(data, &cfg); err != nil {
		return nil
	}

	provRaw, _ := cfg["provider"]
	prov, _ := provRaw.(map[string]any)
	if prov == nil {
		prov = map[string]any{}
	}

	aipmRaw, _ := prov["aipm"]
	aipm, _ := aipmRaw.(map[string]any)
	if aipm == nil {
		aipm = map[string]any{}
	}

	// Always ensure the provider has the required opencode fields
	aipm["name"] = "AIPMC Proxy"
	aipm["npm"] = "@ai-sdk/openai-compatible"

	proxyPort := LoadGlobalConfig().ProxyPort
	proxyBaseURL := fmt.Sprintf("http://localhost:%d/v1", proxyPort)
	if optsRaw, ok := aipm["options"]; ok {
		if opts, ok := optsRaw.(map[string]any); ok {
			opts["baseURL"] = proxyBaseURL
		}
	} else {
		aipm["options"] = map[string]any{"baseURL": proxyBaseURL}
	}

	if len(models) == 0 {
		delete(aipm, "models")
	} else {
		m := map[string]any{}
		for _, name := range models {
			m[name] = map[string]any{"name": name}
		}
		aipm["models"] = m
	}
	prov["aipm"] = aipm
	cfg["provider"] = prov

	data, _ := json.MarshalIndent(cfg, "", "  ")
	return os.WriteFile(configPath, data, 0644)
}

// LoadGlobalConfig reads ~/.aipmc/config.json with env var overrides.
func LoadGlobalConfig() GlobalConfig {
	cfg := GlobalConfig{
		ProxyPort:   19530,
		UpstreamURL: "http://localhost:8080/v1",
	}
	// Overlay file config.
	data, err := os.ReadFile(globalConfigPath())
	if err == nil {
		json.Unmarshal(data, &cfg)
	}
	return cfg
}

// EffectiveAgentModel returns the model for an agent, falling back from
// agent profile → DefaultModel → deprecated global ProxyModel → empty string.
func (g GlobalConfig) EffectiveAgentModel(agent string) string {
	var profileModel string
	switch agent {
	case "claude", "claude-code":
		profileModel = g.Claude.Model
	case "codex", "openai-codex":
		profileModel = g.Codex.Model
	case "opencode", "oc":
		if len(g.OpenCode.Models) > 0 {
			profileModel = g.OpenCode.Models[0]
		}
	}
	if profileModel != "" {
		return profileModel
	}
	if g.DefaultModel != "" {
		return g.DefaultModel
	}
	return g.ProxyModel
}

// EffectiveEnv returns the merged env vars for an agent. Global ExtraEnv
// provides defaults; the agent's own ExtraEnv takes precedence.
func (g GlobalConfig) EffectiveEnv(agent string) map[string]string {
	out := map[string]string{}
	for k, v := range g.ExtraEnv {
		out[k] = v
	}
	var agentEnv map[string]string
	switch agent {
	case "claude", "claude-code":
		agentEnv = g.Claude.ExtraEnv
	case "codex", "openai-codex":
		agentEnv = g.Codex.ExtraEnv
	case "gemini", "gemini-cli":
		agentEnv = g.Gemini.ExtraEnv
	case "opencode", "oc":
		agentEnv = g.OpenCode.ExtraEnv
	}
	for k, v := range agentEnv {
		out[k] = v
	}
	return out
}

// SensitiveEnvRefPrefix marks an ExtraEnv value that lives in the encrypted
// credential store instead of plaintext ~/.aipmc/config.json.
const SensitiveEnvRefPrefix = "cred://"

// IsSensitiveEnvKey reports whether an ExtraEnv key name looks like it holds a
// secret (API key / token / password / …).
func IsSensitiveEnvKey(k string) bool {
	u := strings.ToUpper(strings.TrimSpace(k))
	if u == "" {
		return false
	}
	for _, needle := range []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "AUTH"} {
		if strings.Contains(u, needle) {
			return true
		}
	}
	return false
}

func sensitiveEnvEntry(scope, key string) string { return "env:" + scope + ":" + key }

// ResolveEnvValue resolves an ExtraEnv value for launching an agent:
// "cred://env:<scope>:<key>" references are looked up in the unlocked
// credential store (empty when locked); plain values pass through unchanged.
func ResolveEnvValue(v string) string {
	if !strings.HasPrefix(v, SensitiveEnvRefPrefix) {
		return v
	}
	name := strings.TrimPrefix(v, SensitiveEnvRefPrefix)
	if cs := GetCredentialStore(); cs != nil {
		return cs.Get(name)
	}
	return ""
}

// protectSensitiveExtraEnv moves plaintext sensitive ExtraEnv values into the
// unlocked credential store and rewrites them to "cred://env:<scope>:<key>"
// references. Returns an error when a plaintext secret is present but the
// credential store is locked.
func protectSensitiveExtraEnv(cfg *GlobalConfig) (bool, error) {
	type scopeEnv struct {
		scope string
		env   *map[string]string
	}
	scopes := []scopeEnv{
		{"global", &cfg.ExtraEnv},
		{"claude", &cfg.Claude.ExtraEnv},
		{"codex", &cfg.Codex.ExtraEnv},
		{"gemini", &cfg.Gemini.ExtraEnv},
		{"opencode", &cfg.OpenCode.ExtraEnv},
	}
	var cs *CredentialStore
	changed := false
	for _, se := range scopes {
		if se.env == nil || *se.env == nil {
			continue
		}
		for k, v := range *se.env {
			if !IsSensitiveEnvKey(k) || v == "" || strings.HasPrefix(v, SensitiveEnvRefPrefix) {
				continue
			}
			if cs == nil {
				cs = GetCredentialStore()
				if cs == nil || len(cs.SessionPassword()) == 0 {
					return false, fmt.Errorf("extra_env %s 含敏感值：请先解锁凭据库（Settings / AIPMC_MASTER_PASSWORD）后再保存，敏感值会加密存入凭据库", k)
				}
			}
			name := sensitiveEnvEntry(se.scope, k)
			cs.Set(name, v)
			(*se.env)[k] = SensitiveEnvRefPrefix + name
			changed = true
		}
	}
	if changed && cs != nil {
		if err := cs.SaveToFile(); err != nil {
			return false, fmt.Errorf("save credential store: %w", err)
		}
	}
	return changed, nil
}

// MigrateSensitiveExtraEnv migrates plaintext sensitive ExtraEnv values from
// ~/.aipmc/config.json into the unlocked credential store. Best-effort: no-op
// when the store is locked or nothing needs migration.
func MigrateSensitiveExtraEnv() bool {
	cs := GetCredentialStore()
	if cs == nil || len(cs.SessionPassword()) == 0 {
		return false
	}
	data, err := os.ReadFile(globalConfigPath())
	if err != nil {
		return false
	}
	var gcfg GlobalConfig
	if err := json.Unmarshal(data, &gcfg); err != nil {
		return false
	}
	changed, err := protectSensitiveExtraEnv(&gcfg)
	if err != nil || !changed {
		return false
	}
	return writePrivateFile(globalConfigPath(), u.MustMarshal(gcfg)) == nil
}

// SaveGlobalConfig writes ~/.aipmc/config.json (0600). Sensitive ExtraEnv
// values are moved into the unlocked credential store first; saving fails when
// such a value would otherwise be written in plaintext.
func SaveGlobalConfig(cfg GlobalConfig) error {
	if _, err := protectSensitiveExtraEnv(&cfg); err != nil {
		return err
	}
	path := globalConfigPath()
	os.MkdirAll(filepath.Dir(path), 0755)
	return writePrivateFile(path, u.MustMarshal(cfg))
}

// ResolveAgentConfig merges the global agent profile with per-project overrides.
// Priority chain: project agent_overrides → agent profile → DefaultModel → error.
// Empty override fields are not applied — the global value is kept.
// All model-name fields should be filled with virtual model names.
func ResolveAgentConfig(agentType string, global GlobalConfig, project Config) (AgentRuntime, error) {
	rt := AgentRuntime{
		ExtraEnv: map[string]string{},
	}

	// Determine base profile from global config
	switch agentType {
	case "claude", "claude-code":
		rt.Model = global.Claude.Model
		rt.EffortLevel = global.Claude.EffortLevel
		rt.SubAgentModel = global.Claude.SubAgentModel
		rt.OpusModel = global.Claude.OpusModel
		rt.SonnetModel = global.Claude.SonnetModel
		rt.HaikuModel = global.Claude.HaikuModel
		rt.SmallFastModel = global.Claude.SmallFastModel
		for k, v := range global.Claude.ExtraEnv {
			rt.ExtraEnv[k] = v
		}
	case "codex", "openai-codex":
		rt.Model = global.Codex.Model
		rt.ReasoningEffort = global.Codex.ReasoningEffort
		for k, v := range global.Codex.ExtraEnv {
			rt.ExtraEnv[k] = v
		}
	case "gemini", "gemini-cli":
		for k, v := range global.Gemini.ExtraEnv {
			rt.ExtraEnv[k] = v
		}
	case "opencode", "oc":
		if len(global.OpenCode.Models) > 0 {
			rt.Model = global.OpenCode.Models[0]
		}
		for k, v := range global.OpenCode.ExtraEnv {
			rt.ExtraEnv[k] = v
		}
	default:
		rt.Model = global.ProxyModel
	}

	// Merge global ExtraEnv as base
	for k, v := range global.ExtraEnv {
		if _, ok := rt.ExtraEnv[k]; !ok {
			rt.ExtraEnv[k] = v
		}
	}

	// Apply project-level overrides (non-empty only)
	if ov, ok := project.AgentOverrides[agentType]; ok {
		if ov.Model != "" {
			rt.Model = ov.Model
		}
		if ov.EffortLevel != "" {
			rt.EffortLevel = ov.EffortLevel
		}
		if ov.SubAgentModel != "" {
			rt.SubAgentModel = ov.SubAgentModel
		}
		if ov.OpusModel != "" {
			rt.OpusModel = ov.OpusModel
		}
		if ov.SonnetModel != "" {
			rt.SonnetModel = ov.SonnetModel
		}
		if ov.HaikuModel != "" {
			rt.HaikuModel = ov.HaikuModel
		}
		if ov.SmallFastModel != "" {
			rt.SmallFastModel = ov.SmallFastModel
		}
		if ov.ReasoningEffort != "" {
			rt.ReasoningEffort = ov.ReasoningEffort
		}
		for k, v := range ov.ExtraEnv {
			rt.ExtraEnv[k] = v
		}
	}

	// Fallback chain for model (highest to lowest priority):
	//   agent_overrides → agent profile → project.model → DefaultModel → ProxyModel
	if rt.Model == "" {
		rt.Model = project.Model
	}
	if rt.Model == "" {
		rt.Model = global.DefaultModel
	}
	if rt.Model == "" {
		rt.Model = global.ProxyModel
	}

	// Model is not strictly required for OpenCode and Gemini
	if rt.Model == "" && (agentType == "claude" || agentType == "claude-code" || agentType == "codex" || agentType == "openai-codex") {
		return rt, fmt.Errorf("no model configured for agent %s", agentType)
	}

	return rt, nil
}

// ProjectEntry records a registered project in ~/.aipmc/projects.json.
type ProjectEntry struct {
	Path string `json:"path"`
	Name string `json:"name"`
	// ProjectID is the stable identity decoupled from the local path (M1a).
	// Generated lazily by EnsureProjectID; never derived from the path.
	ProjectID    string `json:"project_id,omitempty"`
	WebPort      int    `json:"web_port"`
	ProxyPort    int    `json:"proxy_port"`
	LastOpenedAt string `json:"last_opened_at"`
}

func projectsPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".aipmc", "projects.json")
}

// LoadProjects reads the project registry from ~/.aipmc/projects.json.
func LoadProjects() map[string]ProjectEntry {
	data, err := os.ReadFile(projectsPath())
	if err != nil {
		return map[string]ProjectEntry{}
	}
	var projects map[string]ProjectEntry
	if json.Unmarshal(data, &projects) != nil {
		return map[string]ProjectEntry{}
	}
	if projects == nil {
		projects = map[string]ProjectEntry{}
	}
	return projects
}

// withProjectsLock serialises read-modify-write of the shared project registry
// across processes (primary serve + auto-spawned project workers) using an
// OS-level advisory file lock (flock on Unix, LockFileEx on Windows). The lock
// is released automatically if a process crashes, and waiting blocks instead
// of timing out on a leftover lock file.
var projectsFileMu sync.Mutex

func withProjectsLock(fn func() error) error {
	// Windows LockFileEx locks are process-scoped for same-process handles on
	// some path combinations; serialize goroutines in-process too so
	// concurrent SaveProject calls cannot race the temp-file rename.
	projectsFileMu.Lock()
	defer projectsFileMu.Unlock()
	path := projectsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	lock, err := acquireRegistryLock(path + ".lock")
	if err != nil {
		return err
	}
	defer lock.release()
	return fn()
}

// writeProjectsFile replaces projects.json atomically so readers never observe
// a partially written registry.
func writeProjectsFile(projects map[string]ProjectEntry) error {
	path := projectsPath()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "projects-*.json.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(u.MustMarshal(projects)); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0644); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := replaceRegistryFile(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

func sortedProjects(raw map[string]ProjectEntry, dropMissing bool) []ProjectEntry {
	list := make([]ProjectEntry, 0, len(raw))
	for path, e := range raw {
		if dropMissing {
			if _, err := os.Stat(path); os.IsNotExist(err) {
				continue
			}
		}
		list = append(list, e)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].LastOpenedAt > list[j].LastOpenedAt
	})
	return list
}

// LoadCleanProjects reads the registry and removes entries whose paths no longer
// exist on disk. Returns projects sorted by last_opened_at descending.
// If the registry lock is unavailable (unexpected filesystem error), it falls
// back to a read-only view instead of returning an empty list — callers like
// the web project switcher must not mistake an I/O problem for an empty
// registry.
func LoadCleanProjects() []ProjectEntry {
	var list []ProjectEntry
	err := withProjectsLock(func() error {
		raw := LoadProjects()
		dirty := false
		for path := range raw {
			if _, err := os.Stat(path); os.IsNotExist(err) {
				delete(raw, path)
				dirty = true
			}
		}
		list = sortedProjects(raw, false)
		if dirty {
			m := map[string]ProjectEntry{}
			for _, e := range list {
				m[e.Path] = e
			}
			if err := writeProjectsFile(m); err != nil {
				u.LogShared("PROJECTS", "clean write err=%v", err)
			}
		}
		return nil
	})
	if err != nil {
		u.LogShared("PROJECTS", "registry lock err=%v; read-only fallback", err)
		list = sortedProjects(LoadProjects(), true)
	}
	if list == nil {
		list = []ProjectEntry{}
	}
	return list
}

// SaveProject registers a project in ~/.aipmc/projects.json. Fields left empty
// on a partial update (notably LastOpenedAt from api/config.go) preserve the
// existing entry's values instead of wiping them.
func SaveProject(entry ProjectEntry) error {
	return withProjectsLock(func() error {
		projects := LoadProjects()
		if prev, ok := projects[entry.Path]; ok {
			if entry.Name == "" {
				entry.Name = prev.Name
			}
			if entry.WebPort == 0 {
				entry.WebPort = prev.WebPort
			}
			if entry.ProxyPort == 0 {
				entry.ProxyPort = prev.ProxyPort
			}
			if entry.LastOpenedAt == "" {
				entry.LastOpenedAt = prev.LastOpenedAt
			}
			if entry.ProjectID == "" {
				entry.ProjectID = prev.ProjectID
			}
		}
		if entry.ProjectID == "" {
			entry.ProjectID = newProjectID()
		}
		projects[entry.Path] = entry
		return writeProjectsFile(projects)
	})
}

// EnsureProjectID returns the stable project_id for projectPath, generating
// and persisting one in ~/.aipmc/projects.json on first use (prj_ + 16 hex).
// The ID is independent of the local path so a project can later be rebound
// to the same identity after moving directories.
func EnsureProjectID(projectPath string) (string, error) {
	if projectPath == "" {
		return "", errors.New("project path is required")
	}
	abs, err := filepath.Abs(projectPath)
	if err != nil {
		return "", err
	}
	var id string
	err = withProjectsLock(func() error {
		projects := LoadProjects()
		entry, ok := projects[abs]
		if !ok {
			entry = ProjectEntry{Path: abs, Name: filepath.Base(abs)}
		}
		if entry.ProjectID == "" {
			entry.ProjectID = newProjectID()
			projects[abs] = entry
			if err := writeProjectsFile(projects); err != nil {
				return err
			}
		}
		id = entry.ProjectID
		return nil
	})
	return id, err
}

func newProjectID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	return "prj_" + hex.EncodeToString(b[:])
}

// BackfillProjectIDs assigns project_id to legacy registry entries that
// predate M1a. It returns the number of entries updated.
func BackfillProjectIDs() (int, error) {
	changed := 0
	err := withProjectsLock(func() error {
		projects := LoadProjects()
		for k, e := range projects {
			if e.ProjectID != "" {
				continue
			}
			e.ProjectID = newProjectID()
			projects[k] = e
			changed++
		}
		if changed == 0 {
			return nil
		}
		return writeProjectsFile(projects)
	})
	return changed, err
}

// SetProjectID binds projectPath to an explicit project_id (used by `aipmc
// sync bind` when this device adopts a master device's baseline).
func SetProjectID(projectPath, projectID string) error {
	if strings.TrimSpace(projectID) == "" {
		return errors.New("project_id is required")
	}
	abs, err := filepath.Abs(projectPath)
	if err != nil {
		return err
	}
	return withProjectsLock(func() error {
		projects := LoadProjects()
		entry, ok := projects[abs]
		if !ok {
			entry = ProjectEntry{Path: abs, Name: filepath.Base(abs)}
		}
		entry.ProjectID = projectID
		projects[abs] = entry
		return writeProjectsFile(projects)
	})
}
