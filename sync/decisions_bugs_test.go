package sync

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

func TestDecisionsBugsSyncTriggers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "proj")
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE _aipmc_sync_state SET enabled=1, remote=0, cursor=1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO decisions (id, title, date, status, background, decision_text, impact_json, alternatives_json, related_tasks_json, updates_canon)
		VALUES ('dec1','Use sync','2026-12-29','accepted','bg','decide','[]','[]','[]',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO bugs (id, title, description, severity, status, commit_id, task_id, error, files, root_cause, fix, tags, created_at, updated_at)
		VALUES ('bug1','Bug','desc','major','open',NULL,NULL,'err','f.go','rc','fix','tag','2026-12-29','2026-12-29')`); err != nil {
		t.Fatal(err)
	}
	checkOutbox := func(table, op string) string {
		t.Helper()
		var payload sql.NullString
		if err := db.QueryRow(`SELECT payload_json FROM _aipmc_sync_outbox WHERE table_name=? AND op=? ORDER BY rowid DESC LIMIT 1`, table, op).Scan(&payload); err != nil {
			t.Fatalf("outbox %s/%s: %v", table, op, err)
		}
		if !payload.Valid {
			t.Fatalf("outbox %s/%s payload null", table, op)
		}
		return payload.String
	}
	dp := checkOutbox("decisions", "insert")
	if !strings.Contains(dp, `"decision_text":"decide"`) || !strings.Contains(dp, `"updates_canon":1`) {
		t.Fatalf("decision payload = %s", dp)
	}
	bp := checkOutbox("bugs", "insert")
	if !strings.Contains(bp, `"root_cause":"rc"`) || !strings.Contains(bp, `"commit_id":null`) {
		t.Fatalf("bug payload = %s", bp)
	}
	if _, err := db.Exec(`UPDATE decisions SET status='superseded' WHERE id='dec1'`); err != nil {
		t.Fatal(err)
	}
	if up := checkOutbox("decisions", "update"); !strings.Contains(up, `"status":"superseded"`) {
		t.Fatalf("decision update payload = %s", up)
	}
	if _, err := db.Exec(`DELETE FROM bugs WHERE id='bug1'`); err != nil {
		t.Fatal(err)
	}
	var delPayload sql.NullString
	if err := db.QueryRow(`SELECT payload_json FROM _aipmc_sync_outbox WHERE table_name='bugs' AND op='delete' ORDER BY rowid DESC LIMIT 1`).Scan(&delPayload); err != nil {
		t.Fatalf("bugs delete outbox: %v", err)
	}
	if delPayload.Valid {
		t.Fatalf("delete payload should be NULL, got %q", delPayload.String)
	}
}

var _ = os.ErrNotExist
