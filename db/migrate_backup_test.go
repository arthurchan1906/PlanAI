package db

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 迁移前自动备份：旧库升级前必须有可回滚的完整快照，且重试不覆盖原始快照。
func TestPreMigrationBackupCreatedAndReused(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "pmai.db")
	d, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 先建全量 v13 结构（空库不产生备份），再模拟旧版本库 + 真实数据。
	if err := EnsureSchema(d); err != nil {
		t.Fatalf("EnsureSchema fresh: %v", err)
	}
	mustExecT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at)
		VALUES ('l1','task','t1','relates_to','bug','b1','keep-me','2026-12-29')`)
	mustExecT(t, d, `PRAGMA user_version = 9`)

	if err := EnsureSchemaIfNeeded(d); err != nil {
		t.Fatalf("v9 upgrade: %v", err)
	}

	backups, err := filepath.Glob(filepath.Join(dir, "backups", "pmai-pre-migrate-v9-to-v*.db"))
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 1 {
		t.Fatalf("want 1 pre-migration backup, got %d: %v", len(backups), backups)
	}

	// 备份内容：仍是 v9，且数据完好。
	bd, err := sql.Open("sqlite", backups[0])
	if err != nil {
		t.Fatal(err)
	}
	defer bd.Close()
	var v int
	if err := bd.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != 9 {
		t.Fatalf("backup user_version = %d (%v), want 9", v, err)
	}
	var note string
	if err := bd.QueryRow("SELECT note FROM links WHERE id='l1'").Scan(&note); err != nil || note != "keep-me" {
		t.Fatalf("backup row = %q (%v), want keep-me", note, err)
	}

	// 主库已升到当前版本。
	if err := d.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != SCHEMA_VERSION {
		t.Fatalf("upgraded user_version = %d (%v), want %d", v, err, SCHEMA_VERSION)
	}

	// 再次检查/升级不产生第二份备份（保留第一次的原始快照）。
	if err := EnsureSchemaIfNeeded(d); err != nil {
		t.Fatalf("second EnsureSchemaIfNeeded: %v", err)
	}
	if again, _ := filepath.Glob(filepath.Join(dir, "backups", "pmai-pre-migrate-v9-to-v*.db")); len(again) != 1 {
		t.Fatalf("second run created duplicate backups: %v", again)
	}
}

// 全新空库不需要备份。
func TestNoPreMigrationBackupForFreshDB(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "pmai.db")
	d, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := EnsureSchema(d); err != nil {
		t.Fatalf("EnsureSchema fresh: %v", err)
	}
	if backups, _ := filepath.Glob(filepath.Join(dir, "backups", "*")); len(backups) != 0 {
		t.Fatalf("fresh DB should not create backups, got %v", backups)
	}
}

// 内存库没有文件可备份，不能因为备份逻辑而失败。
func TestInMemoryDBMigrationSkipsBackup(t *testing.T) {
	d, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	mustExecT(t, d, `CREATE TABLE probe (id INTEGER PRIMARY KEY)`)
	mustExecT(t, d, `PRAGMA user_version = 9`)
	if err := EnsureSchemaIfNeeded(d); err != nil {
		t.Fatalf("in-memory upgrade: %v", err)
	}
	var v int
	if err := d.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != SCHEMA_VERSION {
		t.Fatalf("version = %d (%v), want %d", v, err, SCHEMA_VERSION)
	}
}

// 备份写不出来时必须中止迁移（fail-closed），旧库保持原样。
func TestPreMigrationBackupFailureAbortsMigration(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "pmai.db")
	d, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := EnsureSchema(d); err != nil {
		t.Fatalf("EnsureSchema fresh: %v", err)
	}
	mustExecT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at)
		VALUES ('l1','task','t1','relates_to','bug','b1','keep-me','2026-12-29')`)
	mustExecT(t, d, `PRAGMA user_version = 9`)
	// 用普通文件占住 backups 路径，让 MkdirAll 失败。
	if err := os.WriteFile(filepath.Join(dir, "backups"), []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = EnsureSchemaIfNeeded(d)
	if err == nil {
		t.Fatal("expected backup failure to abort migration")
	}
	if !strings.Contains(err.Error(), "backup") {
		t.Fatalf("error should mention backup, got: %v", err)
	}
	var v int
	if err := d.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != 9 {
		t.Fatalf("user_version = %d (%v), want 9 (migration must not run)", v, err)
	}
}

// MigrationBackupDir 路径推导：项目 .pmai/data → .pmai/backups；PMAI_HOME/data → PMAI_HOME/backups；
// 其他 ad-hoc 路径 → 同目录 backups。
func TestMigrationBackupDir(t *testing.T) {
	cases := []struct{ db, want string }{
		{"/proj/.pmai/data/pmai.db", "/proj/.pmai/backups"},
		{"/home/u/.pmai-home/data/pmai.db", "/home/u/.pmai-home/backups"},
		{"/tmp/x/pmai.db", "/tmp/x/backups"},
	}
	for _, c := range cases {
		if got := MigrationBackupDir(c.db); got != c.want {
			t.Errorf("MigrationBackupDir(%q) = %q, want %q", c.db, got, c.want)
		}
	}
}
