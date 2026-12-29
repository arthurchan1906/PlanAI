package sync

// Q2 数据库替换竞态实验（task-20261229-172813-3bf2af / R1 开工第一步）。
//
// 设计讨论（disc-20261229-172204-ce9514 Q2）指出 ensureDBIdleForReplace 是
// “探测 → 关闭 → 归档/替换”：探测通过后到 rename 前，新打开的连接不受约束；
// Unix 上旧连接可能持有旧 inode 的 fd，rename 后按路径写 -wal/-shm 可能落到
// 新库上；Windows 上 rename 遇到打开句柄会失败（反而安全）。
//
// 本文件是实验卡点，不是产品代码：默认跳过，只有设置 AIPMC_Q2_EXPERIMENT=1
// 才运行（避免影响日常 go test ./...）。所有“另一进程”都由测试二进制的
// 子进程重新执行自己来模拟，barrier 通过 stdin/stdout 管道同步。
//
// 运行：AIPMC_Q2_EXPERIMENT=1 go test -count=1 -v -run 'TestQ2' ./sync

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const q2Env = "AIPMC_Q2_HELPER"
const q2ArgsEnv = "AIPMC_Q2_ARGS"

type q2Args struct {
	Mode       string `json:"mode"`
	DBPath     string `json:"db_path"`
	Staging    string `json:"staging,omitempty"`
	Archived   string `json:"archived,omitempty"`
	HolderMode string `json:"holder_mode,omitempty"`
}

type q2Result struct {
	Phase string `json:"phase"`
	OK    bool   `json:"ok"`
	Err   string `json:"err,omitempty"`
	Note  string `json:"note,omitempty"`
}

func q2Emit(res q2Result) {
	b, _ := json.Marshal(res)
	fmt.Println("Q2RESULT:" + string(b))
}

// TestQ2HelperProcess 是子进程入口；普通测试运行下直接跳过。
func TestQ2HelperProcess(t *testing.T) {
	mode := os.Getenv(q2Env)
	if mode == "" {
		t.Skip("helper process only")
	}
	var a q2Args
	if err := json.Unmarshal([]byte(os.Getenv(q2ArgsEnv)), &a); err != nil {
		q2Emit(q2Result{Phase: "parse", Err: err.Error()})
		os.Exit(2)
	}
	ctx := t.Context()

	switch mode {
	case "probe":
		err := ensureDBIdleForReplace(a.DBPath)
		res := q2Result{Phase: "probe", OK: err == nil}
		if err != nil {
			res.Err = err.Error()
		}
		q2Emit(res)

	case "hold":
		// 模拟长连接 MCP / 其他进程常驻连接：按 HolderMode 建立不同状态后
		// 阻塞等待父进程关闭 stdin。
		db, err := sql.Open("sqlite", a.DBPath+"?_pragma=busy_timeout(15000)")
		if err != nil {
			q2Emit(q2Result{Phase: "hold-open", Err: err.Error()})
			os.Exit(2)
		}
		conn, err := db.Conn(ctx)
		if err != nil {
			q2Emit(q2Result{Phase: "hold-conn", Err: err.Error()})
			os.Exit(2)
		}
		var rows *sql.Rows
		switch a.HolderMode {
		case "idle":
			var v string
			if err := conn.QueryRowContext(ctx, "SELECT v FROM t LIMIT 1").Scan(&v); err != nil {
				q2Emit(q2Result{Phase: "hold-idle", Err: err.Error()})
				os.Exit(2)
			}
		case "readtx":
			if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
				q2Emit(q2Result{Phase: "hold-readtx", Err: err.Error()})
				os.Exit(2)
			}
			rows, err = conn.QueryContext(ctx, "SELECT v FROM t")
			if err != nil || !rows.Next() {
				q2Emit(q2Result{Phase: "hold-readtx-select", Err: fmt.Sprintf("%v", err)})
				os.Exit(2)
			}
		case "writetx":
			if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
				q2Emit(q2Result{Phase: "hold-writetx", Err: err.Error()})
				os.Exit(2)
			}
		case "writewal":
			if _, err := conn.ExecContext(ctx, "INSERT INTO t(v) VALUES('held-write')"); err != nil {
				q2Emit(q2Result{Phase: "hold-writewal", Err: err.Error()})
				os.Exit(2)
			}
		default:
			q2Emit(q2Result{Phase: "hold-mode", Err: "unknown holder mode " + a.HolderMode})
			os.Exit(2)
		}
		q2Emit(q2Result{Phase: "hold-ready", OK: true, Note: a.HolderMode})
		// barrier：父进程关闭 stdin 后退出。
		io.Copy(io.Discard, os.Stdin)
		if rows != nil {
			rows.Close()
		}
		if a.HolderMode == "readtx" || a.HolderMode == "writetx" {
			conn.ExecContext(ctx, "ROLLBACK")
		}
		conn.Close()
		db.Close()

	case "replace":
		// 复刻 Bind 的替换序列：probe → barrier → archive(db/wal/shm) →
		// rename(staging → db)。probe 与替换之间不再检查。
		err := ensureDBIdleForReplace(a.DBPath)
		res := q2Result{Phase: "probe", OK: err == nil}
		if err != nil {
			res.Err = err.Error()
			q2Emit(res)
			os.Exit(0)
		}
		q2Emit(res)
		fmt.Println("Q2READY")
		rd := bufio.NewReader(os.Stdin)
		if _, err := rd.ReadString('\n'); err != nil {
			q2Emit(q2Result{Phase: "barrier", Err: err.Error()})
			os.Exit(2)
		}
		if err := os.Rename(a.DBPath, a.Archived); err != nil {
			q2Emit(q2Result{Phase: "rename-db", Err: err.Error()})
			os.Exit(0)
		}
		for _, suf := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(a.DBPath + suf); err == nil {
				if err := os.Rename(a.DBPath+suf, a.Archived+suf); err != nil {
					_ = os.Rename(a.Archived, a.DBPath)
					q2Emit(q2Result{Phase: "rename-" + suf, Err: err.Error()})
					os.Exit(0)
				}
			}
		}
		if err := os.Rename(a.Staging, a.DBPath); err != nil {
			_ = os.Rename(a.Archived, a.DBPath)
			q2Emit(q2Result{Phase: "rename-staging", Err: err.Error()})
			os.Exit(0)
		}
		q2Emit(q2Result{Phase: "replace", OK: true})
	}
	os.Exit(0)
}

func q2RequireExperiment(t *testing.T) {
	t.Helper()
	if os.Getenv("AIPMC_Q2_EXPERIMENT") != "1" {
		t.Skip("Q2 并发实验：设置 AIPMC_Q2_EXPERIMENT=1 运行")
	}
}

func q2Start(t *testing.T, mode string, a q2Args) (*exec.Cmd, io.WriteCloser, *bufio.Scanner) {
	t.Helper()
	a.Mode = mode
	ab, _ := json.Marshal(a)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=TestQ2HelperProcess", "-test.v")
	cmd.Env = append(os.Environ(), q2Env+"="+mode, q2ArgsEnv+"="+string(ab))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, stdin, bufio.NewScanner(stdout)
}

// q2Next 读取下一个 Q2RESULT 或 Q2READY 标记。
func q2Next(t *testing.T, sc *bufio.Scanner) (kind string, res q2Result) {
	t.Helper()
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "Q2RESULT:") {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "Q2RESULT:")), &res); err != nil {
				t.Fatalf("bad helper json %q: %v", line, err)
			}
			return "result", res
		}
		if line == "Q2READY" {
			return "ready", q2Result{}
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("helper scan: %v", err)
	}
	t.Fatal("helper 提前退出，未输出结果标记")
	return "", q2Result{}
}

func q2Probe(t *testing.T, dbPath string) q2Result {
	t.Helper()
	cmd, stdin, sc := q2Start(t, "probe", q2Args{DBPath: dbPath})
	_, res := q2Next(t, sc)
	stdin.Close()
	cmd.Wait()
	return res
}

func q2SetUpDB(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "pmai.db")
	d, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(15000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`); err != nil {
		d.Close()
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO t(v) VALUES('baseline-row')`); err != nil {
		d.Close()
		t.Fatal(err)
	}
	if _, err := d.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		d.Close()
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

func q2WalSize(dbPath string) int64 {
	if fi, err := os.Stat(dbPath + "-wal"); err == nil {
		return fi.Size()
	}
	return -1
}

// q2StartHolder 启动一个持有打开连接的子进程，等到 hold-ready 返回。
func q2StartHolder(t *testing.T, dbPath, holderMode string) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	cmd, stdin, sc := q2Start(t, "hold", q2Args{DBPath: dbPath, HolderMode: holderMode})
	_, res := q2Next(t, sc)
	if !res.OK {
		t.Fatalf("holder %s 启动失败: phase=%s err=%s", holderMode, res.Phase, res.Err)
	}
	return cmd, stdin
}

func q2StopHolder(cmd *exec.Cmd, stdin io.WriteCloser) {
	stdin.Close()
	cmd.Wait()
}

// TestQ2IdleAndTransactionProbes 验证现有 SQLite 独占探测实际能挡住什么：
//   - T1 idle 打开连接（长连接 MCP / 只读连接池）
//   - T2 活跃只读事务
//   - T3 活跃写事务（尚未写 WAL）
//   - T4 非空 WAL（进程仍持有连接 / 崩溃残留）
func TestQ2IdleAndTransactionProbes(t *testing.T) {
	q2RequireExperiment(t)

	for _, holder := range []string{"none", "idle", "readtx", "writetx", "writewal"} {
		t.Run(holder, func(t *testing.T) {
			dbPath := q2SetUpDB(t, t.TempDir())
			var cmd *exec.Cmd
			var stdin io.WriteCloser
			if holder != "none" {
				// holder 打开后若把 WAL 留成非空（writewal），先看真实状态。
				cmd, stdin = q2StartHolder(t, dbPath, holder)
			}
			walBefore := q2WalSize(dbPath)
			res := q2Probe(t, dbPath)
			t.Logf("Q2 REPORT T-probe holder=%s wal_before=%d probe_ok=%v probe_err=%q", holder, walBefore, res.OK, res.Err)
			// 再测“替换阶段”的 rename 是否能挡住：仅探测通过时才有意义。
			if res.OK {
				// 探测通过后，对持有打开的库直接尝试归档 rename（等价于 Bind
				// 在 ensureDBIdleForReplace 之后的第一步），观察是否失败。
				archived := dbPath + ".discarded"
				err := os.Rename(dbPath, archived)
				t.Logf("Q2 REPORT T-probe holder=%s rename_after_probe_ok=%v rename_err=%q", holder, err == nil, fmt.Sprint(err))
				if err == nil {
					_ = os.Rename(archived, dbPath)
				}
			}
			if holder != "none" {
				q2StopHolder(cmd, stdin)
			}
		})
	}
}

// TestQ2CrashLeftoverWAL 崩溃残留的非空 WAL（无任何打开连接）是否被拒绝。
func TestQ2CrashLeftoverWAL(t *testing.T) {
	q2RequireExperiment(t)
	dir := t.TempDir()
	dbPath := q2SetUpDB(t, filepath.Join(dir, "src"))
	// 保持一个连接写入，让 -wal 非空，再复制 db+wal 模拟断电后的目录。
	d, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(15000)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO t(v) VALUES('uncheckpointed')`); err != nil {
		t.Fatal(err)
	}
	crashDir := filepath.Join(dir, "crash")
	os.MkdirAll(crashDir, 0o755)
	crashDB := filepath.Join(crashDir, "pmai.db")
	for _, suf := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(dbPath + suf)
		if err != nil {
			if suf != "-shm" {
				t.Fatalf("copy fixture %s: %v", suf, err)
			}
			continue
		}
		os.WriteFile(crashDB+suf, b, 0o600)
	}
	d.Close()
	res := q2Probe(t, crashDB)
	t.Logf("Q2 REPORT T-crash-wal wal_size=%d probe_ok=%v probe_err=%q", q2WalSize(crashDB), res.OK, res.Err)
}

// TestQ2BarrierWindow 核心卡点：probe 通过 → 另一进程在窗口内打开并写入 →
// 替换进程继续 archive+rename → 观察数据落到哪里、新库是否被污染。
func TestQ2BarrierWindow(t *testing.T) {
	q2RequireExperiment(t)
	dir := t.TempDir()
	dbPath := q2SetUpDB(t, filepath.Join(dir, "proj"))
	staging := filepath.Join(dir, "baseline-staging.db")
	archived := filepath.Join(dir, "pmai.db.discarded")

	// staging 是“新基线”：同表结构，不同数据。
	sd, err := sql.Open("sqlite", staging+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	sd.Exec(`CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)`)
	sd.Exec(`INSERT INTO t(v) VALUES('new-baseline-row')`)
	sd.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	sd.Close()

	cmd, stdin, sc := q2Start(t, "replace", q2Args{DBPath: dbPath, Staging: staging, Archived: archived})
	kind, res := q2Next(t, sc)
	if kind != "result" || !res.OK {
		t.Fatalf("replace helper probe 未通过: %+v", res)
	}
	// 等到 probe 已通过（Q2READY），模拟“窗口内新打开连接的进程”。
	kind, _ = q2Next(t, sc)
	if kind != "ready" {
		t.Fatalf("expected Q2READY, got %s", kind)
	}

	// 窗口内新连接打开并写入（等价于新起的 MCP/CLI 进程拿到连接）。
	newConn, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(15000)")
	if err != nil {
		t.Fatal(err)
	}
	c, err := newConn.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(t.Context(), `INSERT INTO t(v) VALUES('written-in-window')`); err != nil {
		t.Logf("Q2 REPORT T-barrier window_write_err=%q", err.Error())
	} else {
		t.Logf("Q2 REPORT T-barrier window_write_ok=true")
	}

	// 放行替换进程。
	stdin.Write([]byte("GO\n"))
	_, finalRes := q2Next(t, sc)
	stdin.Close()
	cmd.Wait()

	// 替换后新连接继续写（观察是否会写进新库/新库 WAL）。
	afterErr := error(nil)
	_, afterErr = c.ExecContext(t.Context(), `INSERT INTO t(v) VALUES('written-after-replace')`)
	t.Logf("Q2 REPORT T-barrier replace_phase=%s replace_ok=%v replace_err=%q after_replace_write_ok=%v after_replace_write_err=%q",
		finalRes.Phase, finalRes.OK, finalRes.Err, afterErr == nil, fmt.Sprint(afterErr))
	c.Close()
	newConn.Close()

	dump := func(label, path string) string {
		d, err := sql.Open("sqlite", path+"?mode=ro")
		if err != nil {
			return label + ": open-err=" + err.Error()
		}
		defer d.Close()
		rows, err := d.Query(`SELECT v FROM t ORDER BY id`)
		if err != nil {
			return label + ": query-err=" + err.Error()
		}
		defer rows.Close()
		var vals []string
		for rows.Next() {
			var v string
			rows.Scan(&v)
			vals = append(vals, v)
		}
		var integrity string
		d.QueryRow(`PRAGMA integrity_check`).Scan(&integrity)
		return fmt.Sprintf("%s: rows=%v integrity=%s", label, vals, integrity)
	}
	t.Logf("Q2 REPORT T-barrier current_db %s", dump("current", dbPath))
	if _, err := os.Stat(archived); err == nil {
		t.Logf("Q2 REPORT T-barrier archived_db %s", dump("archived", archived))
		if walSize := q2WalSize(archived); walSize > 0 {
			t.Logf("Q2 REPORT T-barrier archived_wal_size=%d", walSize)
		}
	}
	if walSize := q2WalSize(dbPath); walSize > 0 {
		t.Logf("Q2 REPORT T-barrier current_wal_size=%d", walSize)
	}
	t.Logf("Q2 REPORT T-barrier staging_exists=%v", fileExists(staging))
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// TestQ2SymlinkPath 符号链接路径：经 alias 打开的连接是否会被 probe 发现，
// 以及 rename 能否挡住。Windows 无权限建符号链接时记录 SKIP。
func TestQ2SymlinkPath(t *testing.T) {
	q2RequireExperiment(t)
	dir := t.TempDir()
	dbPath := q2SetUpDB(t, filepath.Join(dir, "real"))
	link := filepath.Join(dir, "alias.db")
	if err := os.Symlink(dbPath, link); err != nil {
		t.Logf("Q2 REPORT T-symlink SKIP (create symlink failed: %v)", err)
		return
	}
	cmd, stdin := q2StartHolder(t, link, "idle")
	walBefore := q2WalSize(dbPath)
	resReal := q2Probe(t, dbPath)
	resLink := q2Probe(t, link)
	archived := dbPath + ".discarded"
	renameErr := os.Rename(dbPath, archived)
	t.Logf("Q2 REPORT T-symlink wal_before=%d probe_real_path_ok=%v err=%q probe_link_path_ok=%v err=%q rename_real_ok=%v rename_err=%q",
		walBefore, resReal.OK, resReal.Err, resLink.OK, resLink.Err, renameErr == nil, fmt.Sprint(renameErr))
	if renameErr == nil {
		_ = os.Rename(archived, dbPath)
	}
	q2StopHolder(cmd, stdin)
}
