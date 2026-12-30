package sync

import (
	"strings"
	"testing"
)

func TestApplyChangeRejectsForgedOrPartialPayloads(t *testing.T) {
	d := newTestDB(t)
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	spec, ok := specFor("tasks")
	if !ok {
		t.Fatal("tasks spec missing")
	}
	// PK mismatch: payload id t-real but record key says t-other.
	if err := applyChange(tx, spec, Change{Table: "tasks", Key: `["t-other"]`, Op: "insert",
		Payload: strp(taskPayload("t-real", "T", "todo"))}); err == nil || !strings.Contains(err.Error(), "primary key") {
		t.Fatalf("pk mismatch err = %v, want primary key error", err)
	}
	// Partial payload (missing columns) must be rejected.
	partial := `{"id":"t1"}`
	if err := applyChange(tx, spec, Change{Table: "tasks", Key: `["t1"]`, Op: "insert", Payload: &partial}); err == nil || !strings.Contains(err.Error(), "columns") {
		t.Fatalf("partial payload err = %v, want column count error", err)
	}
	// Valid full payload applies.
	if err := applyChange(tx, spec, Change{Table: "tasks", Key: `["t1"]`, Op: "insert",
		Payload: strp(taskPayload("t1", "T1", "todo"))}); err != nil {
		t.Fatalf("valid apply: %v", err)
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM tasks WHERE id='t1'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("applied rows = %d %v", n, err)
	}
}
