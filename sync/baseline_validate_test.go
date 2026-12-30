package sync

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func newCanonicalBaselineDB(t *testing.T) *sql.DB {
	t.Helper()
	d, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "base.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err := pmdb.EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestValidateBaselineSchemaAcceptsCanonicalDB(t *testing.T) {
	d := newCanonicalBaselineDB(t)
	if err := validateBaselineSchema(d, SchemaVersion); err != nil {
		t.Fatalf("canonical schema rejected: %v", err)
	}
}

func TestValidateBaselineSchemaRejectsSchemaSmuggling(t *testing.T) {
	cases := []struct {
		name string
		ddl  string
		want string
	}{
		{"view", `CREATE VIEW evil_view AS SELECT 1`, "unexpected view"},
		{"trigger", `CREATE TRIGGER evil_trigger AFTER INSERT ON tasks BEGIN SELECT 1; END`, "unexpected trigger"},
		{"virtual", `CREATE VIRTUAL TABLE evil_vtab USING fts5(x)`, "unexpected"},
		{"table", `CREATE TABLE evil_table (id TEXT)`, "unexpected table"},
		{"column", `ALTER TABLE tasks ADD COLUMN evil_col TEXT`, "column"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newCanonicalBaselineDB(t)
			if _, err := d.Exec(tc.ddl); err != nil {
				t.Fatal(err)
			}
			err := validateBaselineSchema(d, SchemaVersion)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestValidateBaselineSchemaRejectsTamperedTriggerDefinition(t *testing.T) {
	d := newCanonicalBaselineDB(t)
	if _, err := d.Exec(`DROP TRIGGER sync_tasks_insert`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`CREATE TRIGGER sync_tasks_insert AFTER INSERT ON tasks BEGIN SELECT 1; END`); err != nil {
		t.Fatal(err)
	}
	if err := validateBaselineSchema(d, SchemaVersion); err == nil || !strings.Contains(err.Error(), "definition") {
		t.Fatalf("err = %v, want definition mismatch", err)
	}
}

func TestValidateBaselineSchemaRejectsFilteredAndDerivedRows(t *testing.T) {
	clearQueues := func(d *sql.DB) {
		for _, tb := range []string{"commit_search_pending", "task_search_pending", "_aipmc_fts_queue"} {
			if _, err := d.Exec("DELETE FROM " + tb); err != nil {
				t.Fatal(err)
			}
		}
	}
	d := newCanonicalBaselineDB(t)
	// Short-hash commit is outside the shared sync filter.
	if _, err := d.Exec(`INSERT INTO commits (id, title, branch, commit_hash, task_id, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES ('c-short','short','main','abc','','committed','auto','auto','[]','2026-01-01','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	clearQueues(d)
	if err := validateBaselineSchema(d, SchemaVersion); err == nil || !strings.Contains(err.Error(), "filter") {
		t.Fatalf("err = %v, want row filter violation", err)
	}
	d2 := newCanonicalBaselineDB(t)
	if _, err := d2.Exec(`INSERT INTO discussion_log (id, session_id, role, source, content, created_at, embedding_json, metadata, thread_id)
 VALUES ('d1','s1','user','claude-code','hi','2026-01-01','[0.1,0.2]','','')`); err != nil {
		t.Fatal(err)
	}
	clearQueues(d2)
	if err := validateBaselineSchema(d2, SchemaVersion); err == nil || !strings.Contains(err.Error(), "embedding_json") {
		t.Fatalf("err = %v, want derived embedding rejection", err)
	}
}

func TestValidateBaselineSchemaRejectsLegacyUserVersionTricks(t *testing.T) {
	// Forged old user_version must not let an altered trigger slip through.
	d := newCanonicalBaselineDB(t)
	if _, err := d.Exec(`DROP TRIGGER sync_tasks_insert`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`CREATE TRIGGER sync_tasks_insert AFTER INSERT ON tasks BEGIN SELECT 1; END`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`PRAGMA user_version = 10`); err != nil {
		t.Fatal(err)
	}
	if err := validateBaselineSchema(d, 10); err == nil || !strings.Contains(err.Error(), "definition") {
		t.Fatalf("err = %v, want trigger definition mismatch even for old version", err)
	}
}

func TestValidateBaselineSchemaRejectsHiddenAndConstraintSmuggling(t *testing.T) {
	// A generated/hidden column on a table must be rejected (table_xinfo sees
	// it even though table_info does not).
	d := newCanonicalBaselineDB(t)
	if _, err := d.Exec(`ALTER TABLE tasks ADD COLUMN evil_gen TEXT GENERATED ALWAYS AS (title) VIRTUAL`); err != nil {
		t.Fatal(err)
	}
	if err := validateBaselineSchema(d, SchemaVersion); err == nil {
		t.Fatal("generated column accepted")
	}

	// A CHECK constraint added to a plain table must be rejected on both strict
	// and forged old user_version paths.
	for _, ver := range []int{SchemaVersion, 10} {
		d := newCanonicalBaselineDB(t)
		if _, err := d.Exec(`DROP TABLE tasks`); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`CREATE TABLE tasks (id TEXT PRIMARY KEY, title TEXT NOT NULL, status TEXT NOT NULL, priority TEXT NOT NULL, phase TEXT NOT NULL, acceptance_json TEXT NOT NULL, related_docs_json TEXT NOT NULL, related_decisions_json TEXT NOT NULL, last_note TEXT NOT NULL, updated_at TEXT NOT NULL, roadmap_id TEXT, plan_id TEXT, created_at TEXT NOT NULL DEFAULT '', CHECK (status <> 'evil'))`); err != nil {
			t.Fatal(err)
		}
		err := validateBaselineSchema(d, ver)
		if err == nil || !strings.Contains(err.Error(), "constraint") {
			t.Fatalf("version %d: err = %v, want constraint mismatch", ver, err)
		}
	}
}

func TestValidateBaselineSchemaRejectsExtraIndexAndLegacyDefault(t *testing.T) {
	// An extra explicit index is schema smuggling (writes may start failing).
	d := newCanonicalBaselineDB(t)
	if _, err := d.Exec(`CREATE UNIQUE INDEX evil_idx ON tasks(title)`); err != nil {
		t.Fatal(err)
	}
	if err := validateBaselineSchema(d, SchemaVersion); err == nil || !strings.Contains(err.Error(), "unexpected index") {
		t.Fatalf("err = %v, want unexpected index rejection", err)
	}
	// Legacy user_version must not bypass default-value tampering.
	d2 := newCanonicalBaselineDB(t)
	if _, err := d2.Exec(`DROP TABLE tasks`); err != nil {
		t.Fatal(err)
	}
	if _, err := d2.Exec(`CREATE TABLE tasks (id TEXT PRIMARY KEY, title TEXT NOT NULL, status TEXT NOT NULL, priority TEXT NOT NULL, phase TEXT NOT NULL, acceptance_json TEXT NOT NULL, related_docs_json TEXT NOT NULL, related_decisions_json TEXT NOT NULL, last_note TEXT NOT NULL, updated_at TEXT NOT NULL, roadmap_id TEXT, plan_id TEXT, created_at TEXT NOT NULL DEFAULT 'EVIL')`); err != nil {
		t.Fatal(err)
	}
	if err := validateBaselineSchema(d2, 10); err == nil || !strings.Contains(err.Error(), "column") {
		t.Fatalf("err = %v, want default-value mismatch", err)
	}
	// A foreign-key action changed (ON DELETE CASCADE) must be detected.
	d3 := newCanonicalBaselineDB(t)
	if _, err := d3.Exec(`DROP TABLE bugs`); err != nil {
		t.Fatal(err)
	}
	if _, err := d3.Exec(`CREATE TABLE bugs (id TEXT PRIMARY KEY, title TEXT NOT NULL, description TEXT NOT NULL, severity TEXT NOT NULL, status TEXT NOT NULL, commit_id TEXT, task_id TEXT, error TEXT NOT NULL DEFAULT '', files TEXT NOT NULL DEFAULT '', root_cause TEXT NOT NULL DEFAULT '', fix TEXT NOT NULL DEFAULT '', tags TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL, FOREIGN KEY(commit_id) REFERENCES commits(id) ON DELETE CASCADE, FOREIGN KEY(task_id) REFERENCES tasks(id))`); err != nil {
		t.Fatal(err)
	}
	if err := validateBaselineSchema(d3, SchemaVersion); err == nil || !strings.Contains(err.Error(), "constraint") {
		t.Fatalf("err = %v, want FK action constraint mismatch", err)
	}
}

func TestValidateBaselineSchemaRejectsLocalAndFTSRows(t *testing.T) {
	d := newCanonicalBaselineDB(t)
	if _, err := d.Exec(`INSERT INTO session_summaries (session_id, summary, created_at) VALUES ('s-local','SECRET','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if err := validateBaselineSchema(d, 10); err == nil || !strings.Contains(err.Error(), "local table") {
		t.Fatalf("err = %v, want local table row rejection", err)
	}
	d2 := newCanonicalBaselineDB(t)
	if _, err := d2.Exec(`INSERT INTO fts5_index(content, entity_type, entity_id, title) VALUES ('leak','task','t1','t')`); err != nil {
		t.Fatal(err)
	}
	if err := validateBaselineSchema(d2, SchemaVersion); err == nil || !strings.Contains(err.Error(), "fts5_index") {
		t.Fatalf("err = %v, want fts row rejection", err)
	}
}
