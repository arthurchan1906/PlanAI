package db

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCanonicalCommitIDVectors(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 40)
	var key string
	if err := d.QueryRow("SELECT json_array(?)", hash).Scan(&key); err != nil {
		t.Fatal(err)
	}
	if key != `["`+hash+`"]` {
		t.Fatalf("record key = %q", key)
	}
	if got, want := CanonicalCommitID(key), "commit-9501b2e105d86031"; got != want {
		t.Fatalf("CanonicalCommitID(%s) = %s, want %s", key, got, want)
	}
	if got, want := CanonicalCommitID(`["`+strings.Repeat("b", 64)+`"]`), "commit-bd8aff2bc7e7d945"; got != want {
		t.Fatalf("SHA-256 vector = %s, want %s", got, want)
	}
}

func TestMigrateCommitCanonicalIDsRewritesAllReferences(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 40)
	canonical := "commit-9501b2e105d86031"
	mustExecT(t, d, `INSERT INTO tasks (id, title, status, priority, phase, acceptance_json, related_docs_json, related_decisions_json, last_note, updated_at, created_at)
 VALUES ('task-1','T1','todo','P1','p','[]','[]','[]','','2026-01-01','2026-01-01'),
        ('task-2','T2','todo','P1','p','[]','[]','[]','','2026-01-02','2026-01-02')`)
	mustExecT(t, d, `INSERT INTO commits (id, title, summary, evidence_summary, review_notes, branch, commit_hash, task_id, decision_id, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES ('commit-old1','older','','','','main',?,'task-1','','committed','failed','rejected','[]','2026-01-01','2026-01-01'),
        ('commit-old2','newer','','','','main',?,'task-2','','committed','passed','approved','["a.go"]','2026-01-02','2026-01-02')`, hash, hash)
	mustExecT(t, d, `INSERT INTO commit_tasks (commit_id, task_id, created_at) VALUES ('commit-old1','task-1','2026-01-01')`)
	mustExecT(t, d, `INSERT INTO bugs (id, title, description, severity, status, commit_id, created_at, updated_at)
 VALUES ('bug-1','b','d','major','open','commit-old1','2026-01-01','2026-01-01')`)
	mustExecT(t, d, `INSERT INTO events (id, type, entity_type, entity_id, summary, created_at)
 VALUES ('evt-1','commit_orphan','commit','commit-old1','s','2026-01-01')`)
	mustExecT(t, d, `INSERT INTO threads (id, title, created_at, updated_at) VALUES ('th-1','t','2026-01-01','2026-01-01')`)
	mustExecT(t, d, `INSERT INTO thread_items (thread_id, entity_type, entity_id, added_at) VALUES ('th-1','commit','commit-old1','2026-01-01')`)
	mustExecT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at)
 VALUES ('link-old','commit','commit-old1','fixes','bug','bug-1','n','2026-01-01')`)
	mustExecT(t, d, `INSERT INTO graph_edges (id, source_type, source_id, edge_type, target_type, target_id, weight, evidence_json, created_at)
 VALUES ('ge-1','session','s-1','file_touch','commit','commit-old1',1.0,'{}','2026-01-01')`)
	mustExecT(t, d, `INSERT INTO session_summaries (session_id, source, review_json, summary, intent, entity_refs, quality_score, created_at)
 VALUES ('sess-1','codex','{}','s','i','["commit-old1",{"type":"commit","id":"commit-old2"}]',0,'2026-01-01')`)
	// Capture enabled: migration must suppress outbox generation.
	mustExecT(t, d, `UPDATE _aipmc_sync_state SET enabled=1 WHERE id=1`)

	stats, err := MigrateCommitCanonicalIDs(d, "")
	if err != nil {
		t.Fatalf("MigrateCommitCanonicalIDs: %v", err)
	}
	if stats.Renamed != 2 || stats.Merged != 1 || stats.Unresolved != 0 {
		t.Fatalf("stats = %+v", stats)
	}
	if _, err := MigrateLinkCanonicalIDs(d); err != nil {
		t.Fatalf("MigrateLinkCanonicalIDs: %v", err)
	}

	var n int
	if err := d.QueryRow("SELECT COUNT(*) FROM commits").Scan(&n); err != nil || n != 1 {
		t.Fatalf("commits count = %d %v, want 1", n, err)
	}
	var title, review, testStatus, files string
	if err := d.QueryRow(`SELECT title, review_status, test_status, files_json FROM commits WHERE id=?`, canonical).
		Scan(&title, &review, &testStatus, &files); err != nil {
		t.Fatal(err)
	}
	// Duplicate rows disagree on review/test (approved/passed vs
	// rejected/failed). Contradictory verdicts must not collapse to a
	// pass-like value during migration: safe-fail wins.
	if title != "newer" || review != "rejected" || testStatus != "failed" || files != `["a.go"]` {
		t.Fatalf("merged row = %q/%q/%q/%q", title, review, testStatus, files)
	}
	if err := d.QueryRow("SELECT COUNT(*) FROM commit_tasks WHERE commit_id=?", canonical).Scan(&n); err != nil || n != 2 {
		t.Fatalf("commit_tasks count = %d %v, want 2", n, err)
	}
	assertSame := func(q string, want string) {
		t.Helper()
		var got string
		if err := d.QueryRow(q).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %q %v, want %q", q, got, err, want)
		}
	}
	assertSame("SELECT commit_id FROM bugs WHERE id='bug-1'", canonical)
	assertSame("SELECT entity_id FROM events WHERE id='evt-1'", canonical)
	assertSame("SELECT entity_id FROM thread_items WHERE thread_id='th-1'", canonical)
	assertSame("SELECT target_id FROM graph_edges WHERE source_type='session' AND source_id='s-1'", canonical)
	var geKey, geID string
	if err := d.QueryRow("SELECT json_array(source_type,source_id,edge_type,target_type,target_id), id FROM graph_edges WHERE source_type='session' AND source_id='s-1'").Scan(&geKey, &geID); err != nil {
		t.Fatal(err)
	}
	if geID != CanonicalGraphEdgeID(geKey) {
		t.Fatalf("graph edge id = %q, want canonical %q", geID, CanonicalGraphEdgeID(geKey))
	}
	assertSame("SELECT source_id FROM links WHERE source_type='commit'", canonical)
	var linkKey, linkID string
	if err := d.QueryRow("SELECT json_array(source_type,source_id,relation,target_type,target_id), id FROM links WHERE source_type='commit'").Scan(&linkKey, &linkID); err != nil {
		t.Fatal(err)
	}
	if linkID != CanonicalLinkID(linkKey) {
		t.Fatalf("link id = %q, want %q", linkID, CanonicalLinkID(linkKey))
	}
	var refs string
	if err := d.QueryRow("SELECT entity_refs FROM session_summaries WHERE session_id='sess-1'").Scan(&refs); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(refs, "commit-old") || !strings.Contains(refs, canonical) {
		t.Fatalf("entity_refs = %s", refs)
	}
	if err := d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox").Scan(&n); err != nil || n != 0 {
		t.Fatalf("migration produced %d outbox rows (err=%v)", n, err)
	}
	if err := d.QueryRow("SELECT remote FROM _aipmc_sync_state WHERE id=1").Scan(&n); err != nil || n != 0 {
		t.Fatalf("remote = %d %v, want 0", n, err)
	}
	// Idempotent second run.
	stats, err = MigrateCommitCanonicalIDs(d, "")
	if err != nil || stats.Renamed != 0 || stats.Merged != 0 || stats.Tasks != 0 {
		t.Fatalf("second migration = %+v %v", stats, err)
	}
}

func TestMigrateCommitCanonicalIDSNormalizesGitShortHash(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	repo := t.TempDir()
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+repo,
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-q", "-m", "seed")
	full := run("rev-parse", "HEAD")
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	mustExecT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES ('commit-short','short','main',?,'committed','not_run','pending','[]','2026-01-01','2026-01-01')`, full[:7])
	stats, err := MigrateCommitCanonicalIDs(d, repo)
	if err != nil || stats.Renamed != 1 || stats.Unresolved != 0 {
		t.Fatalf("migration = %+v %v", stats, err)
	}
	key, err := CommitRecordKey(d, full)
	if err != nil {
		t.Fatal(err)
	}
	var gotHash, gotID string
	if err := d.QueryRow("SELECT id, commit_hash FROM commits").Scan(&gotID, &gotHash); err != nil {
		t.Fatal(err)
	}
	if gotID != CanonicalCommitID(key) || gotHash != full {
		t.Fatalf("row = (%s, %s), want (%s, %s)", gotID, gotHash, CanonicalCommitID(key), full)
	}
}

func TestMigrateCommitCanonicalIDsRemapsSyncState(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("e", 40)
	var key string
	if err := d.QueryRow("SELECT json_array(?)", hash).Scan(&key); err != nil {
		t.Fatal(err)
	}
	cid := CanonicalCommitID(key)
	mustExecT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, task_id, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES ('commit-old','c','main',?,'task-1','committed','auto','auto','[]','2026-01-01','2026-01-01')`, hash)
	mustExecT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at)
 VALUES ('link-old','commit','commit-old','fixes','bug','bug-1','n','2026-01-01')`)
	oldLinkKey := `["commit","commit-old","fixes","bug","bug-1"]`
	oldPayload := `{"id":"link-old","source_type":"commit","source_id":"commit-old","relation":"fixes","target_type":"bug","target_id":"bug-1","note":"n","created_at":"2026-01-01"}`
	oldCommitPayload := `{"id":"commit-old","title":"c"}`
	mustExecT(t, d, `INSERT INTO _aipmc_sync_revisions (table_name, record_key, version, deleted, base_json) VALUES
 ('links', ?, 2, 0, ?), ('commits', '["commit-old"]', 1, 0, ?)`, oldLinkKey, oldPayload, oldCommitPayload)
	mustExecT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at) VALUES
 ('op-link','links', ?, 'update', 2, ?, '', '2026-01-01'),
 ('op-commit','commits', '["commit-old"]', 'update', 1, ?, '', '2026-01-01')`, oldLinkKey, oldPayload, oldCommitPayload)
	mustExecT(t, d, `INSERT INTO _aipmc_sync_shadow (table_name, record_key, seq, payload_json, deleted) VALUES
 ('links', ?, 3, ?, 0)`, oldLinkKey, oldPayload)

	if _, err := MigrateCommitCanonicalIDs(d, ""); err != nil {
		t.Fatal(err)
	}
	var nk string
	if err := d.QueryRow("SELECT json_array('commit', ?, 'fixes','bug','bug-1')", cid).Scan(&nk); err != nil {
		t.Fatal(err)
	}
	var revLinkKey, revLinkBase, revCommitKey, outLinkKey, outLinkPayload, outCommitKey, shadowKey string
	if err := d.QueryRow(`SELECT record_key, base_json FROM _aipmc_sync_revisions WHERE table_name='links'`).Scan(&revLinkKey, &revLinkBase); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT record_key FROM _aipmc_sync_revisions WHERE table_name='commits'`).Scan(&revCommitKey); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT record_key, payload_json FROM _aipmc_sync_outbox WHERE op_id='op-link'`).Scan(&outLinkKey, &outLinkPayload); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT record_key FROM _aipmc_sync_outbox WHERE op_id='op-commit'`).Scan(&outCommitKey); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT record_key FROM _aipmc_sync_shadow WHERE table_name='links'`).Scan(&shadowKey); err != nil {
		t.Fatal(err)
	}
	if revLinkKey != nk || outLinkKey != nk || shadowKey != nk {
		t.Fatalf("link keys: rev=%s out=%s shadow=%s want=%s", revLinkKey, outLinkKey, shadowKey, nk)
	}
	if revCommitKey != `["`+cid+`"]` || outCommitKey != `["`+cid+`"]` {
		t.Fatalf("commit keys: rev=%s out=%s want canonical", revCommitKey, outCommitKey)
	}
	if !strings.Contains(revLinkBase, cid) || !strings.Contains(outLinkPayload, cid) ||
		!strings.Contains(outLinkPayload, CanonicalLinkID(nk)) {
		t.Fatalf("payload not rewritten: base=%s out=%s", revLinkBase, outLinkPayload)
	}
}

func TestMergeCommitRowsIncludesCanonicalRowWhenNotLatest(t *testing.T) {
	canonical := "commit-9501b2e105d86031"
	rows := []commitMigrationRow{
		{ID: canonical, UpdatedAt: "2026-01-01", ReviewStatus: "approved", TestStatus: "passed"},
		{ID: "commit-legacy", UpdatedAt: "2026-01-02", ReviewStatus: "rejected", TestStatus: "failed", Title: "newest"},
	}
	m := mergeCommitRows(rows, canonical, strings.Repeat("a", 40), nil)
	// Contradictory duplicate rows (approved vs rejected, passed vs failed)
	// must not collapse to a pass-like verdict: safe-fail wins.
	if m.ID != canonical || m.Title != "newest" || m.ReviewStatus != "rejected" || m.TestStatus != "failed" {
		t.Fatalf("merged = %+v", m)
	}
}

func TestMigrateCommitCanonicalIDsStrictRanksPreferExplicitStates(t *testing.T) {
	d := openDBT(t)
	if err := EnsureSchema(d); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("9", 40)
	mustExecT(t, d, `INSERT INTO commits (id, title, branch, commit_hash, task_id, status, test_status, review_status, files_json, created_at, updated_at)
 VALUES ('commit-old1','latest hook','main',?,'','committed','auto','auto','[]','2026-01-01','2026-01-02'),
        ('commit-old2','explicit review','main',?,'','committed','failed','rejected','[]','2026-01-01','2026-01-01')`, hash, hash)
	if _, err := MigrateCommitCanonicalIDs(d, ""); err != nil {
		t.Fatal(err)
	}
	var review, testStatus string
	if err := d.QueryRow("SELECT review_status, test_status FROM commits").Scan(&review, &testStatus); err != nil {
		t.Fatal(err)
	}
	if review != "rejected" || testStatus != "failed" {
		t.Fatalf("merged statuses = %q/%q, want rejected/failed (explicit > auto)", review, testStatus)
	}
}
