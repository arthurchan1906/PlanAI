package sync

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

// discussion_log.embedding_json is a device-local derived column and must not
// enter the shared baseline.
func TestSnapshotScrubClearsDerivedEmbeddingJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	pmai := filepath.Join(home, "proj", ".pmai")
	t.Setenv("PMAI_HOME", pmai)
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	db, err := pmdb.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO discussion_log (id, session_id, role, source, content, created_at, embedding_json, metadata, thread_id)
 VALUES ('disc-emb','s1','user','claude-code','hello','2026-01-01T00:00:00Z','[0.1,0.2]','{}','')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	out := filepath.Join(t.TempDir(), "snap.db")
	if _, err := CreateSnapshot(filepath.Join(pmai, "data", "pmai.db"), out, "prj_emb", "dev_emb"); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	sdb, err := sql.Open("sqlite", pmdb.ReadOnlySQLiteDSN(out, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	var emb string
	if err := sdb.QueryRow(`SELECT embedding_json FROM discussion_log WHERE id='disc-emb'`).Scan(&emb); err != nil {
		t.Fatal(err)
	}
	if emb != "" {
		t.Fatalf("embedding_json = %q, want empty in shared baseline", emb)
	}
}

// Push payload construction must emit an empty embedding_json, never the
// local vector.
func TestRowJSONByKeyBlanksEmbeddingJSON(t *testing.T) {
	d := newTestDB(t)
	if _, err := d.Exec(`INSERT INTO discussion_log (id, session_id, role, source, content, created_at, embedding_json, metadata, thread_id)
 VALUES ('disc-e','s1','user','claude-code','hi','2026-01-01T00:00:00Z','[0.9,0.1]','{}','')`); err != nil {
		t.Fatal(err)
	}
	spec, _ := specFor("discussion_log")
	p, err := rowJSONByKey(d, spec, `["disc-e"]`)
	if err != nil || p == nil {
		t.Fatalf("rowJSONByKey = %v %v", p, err)
	}
	if !strings.Contains(*p, `"embedding_json":""`) || strings.Contains(*p, "0.9") {
		t.Fatalf("payload leaked derived embedding: %s", *p)
	}
}
