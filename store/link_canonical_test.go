package store

import (
	"path/filepath"
	"testing"

	pmdb "aipmc/db"
)

func TestCreateLinkUsesCanonicalID(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PMAI_HOME", filepath.Join(root, ".pmai"))
	if _, err := pmdb.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	link, err := CreateLink(root, "discussion", "sess-1", "relates_to", "doc", "docs/x.md", "note")
	if err != nil {
		t.Fatalf("CreateLink: %v", err)
	}
	want := pmdb.CanonicalLinkID(`["discussion","sess-1","relates_to","doc","docs/x.md"]`)
	if got := link["id"]; got != want {
		t.Fatalf("CreateLink id = %v, want %s", got, want)
	}
	// Re-creating the same semantic link is ignored (unique 5-tuple) and keeps
	// the canonical id.
	again, err := CreateLink(root, "discussion", "sess-1", "relates_to", "doc", "docs/x.md", "note-2")
	if err != nil {
		t.Fatalf("second CreateLink: %v", err)
	}
	if got := again["id"]; got != want {
		t.Fatalf("second CreateLink id = %v, want %s", got, want)
	}

	// A legacy row (random id, not yet migrated) with the same semantic key:
	// CreateLink must return the id actually stored, not the computed one.
	db, err := pmdb.OpenProject(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link_legacy','discussion','sess-2','relates_to','doc','docs/y.md','n','2026-12-28T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	legacy, err := CreateLink(root, "discussion", "sess-2", "relates_to", "doc", "docs/y.md", "n2")
	if err != nil {
		t.Fatalf("CreateLink on legacy row: %v", err)
	}
	if got := legacy["id"]; got != "link_legacy" {
		t.Fatalf("CreateLink on legacy row id = %v, want link_legacy", got)
	}
}
