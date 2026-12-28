package sync

import (
	"context"
	"strings"
	"testing"
)

const linkKeyJSON = `["task","t1","rel","idea","i1"]`

func linkPayload(note string) string {
	return `{"id":"link-1","source_type":"task","source_id":"t1","relation":"rel","target_type":"idea","target_id":"i1","note":"` + note + `","created_at":"2026-12-28T00:00:00Z"}`
}

// setupLinkConflict prepares a device whose update to link-1 conflicts with
// remote version 5 and returns the single conflict ID.
func setupLinkConflict(t *testing.T, f *fakeServer) (*Engine, string) {
	t.Helper()
	d := newTestDB(t)
	execT(t, d, `INSERT INTO links (id, source_type, source_id, relation, target_type, target_id, note, created_at) VALUES ('link-1','task','t1','rel','idea','i1','n1','2026-12-28T00:00:00Z')`)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	f.seed("links", linkKeyJSON, strp(linkPayload("n1")))
	f.mu.Lock()
	f.head = 5
	f.revs["links|"+linkKeyJSON] = 5
	f.cur["links|"+linkKeyJSON] = strp(linkPayload("remote"))
	f.mu.Unlock()
	execT(t, d, `UPDATE links SET note='local' WHERE id='link-1'`)
	eng := newTestEngine(d, f)
	sum, err := eng.PushOnce(context.Background(), 0)
	if err != nil || sum.Conflict != 1 {
		t.Fatalf("conflict push: %+v %v", sum, err)
	}
	list, err := ListConflicts(d)
	if err != nil || len(list) != 1 {
		t.Fatalf("conflicts: %+v %v", list, err)
	}
	if !strings.HasPrefix(list[0].ID, "conf-") || list[0].RemoteVersion != 5 {
		t.Fatalf("conflict row: %+v", list[0])
	}
	return eng, list[0].ID
}

func TestResolveKeepLocalRebasesAndWins(t *testing.T) {
	ctx := context.Background()
	f := newFakeServer()
	eng, id := setupLinkConflict(t, f)
	if err := ResolveConflict(eng.DB, id, ResolveKeepLocal); err != nil {
		t.Fatalf("ResolveKeepLocal: %v", err)
	}
	if list, _ := ListConflicts(eng.DB); len(list) != 0 {
		t.Fatalf("conflicts after resolve: %+v", list)
	}
	var base int64
	if err := eng.DB.QueryRow("SELECT base_version FROM _aipmc_sync_outbox").Scan(&base); err != nil || base != 5 {
		t.Fatalf("outbox base_version after keep_local = %d %v, want 5", base, err)
	}
	var revVersion int64
	if err := eng.DB.QueryRow("SELECT version FROM _aipmc_sync_revisions WHERE table_name='links' AND record_key=?", linkKeyJSON).Scan(&revVersion); err != nil || revVersion != 5 {
		t.Fatalf("revision version after keep_local = %d %v, want 5", revVersion, err)
	}
	// Next push succeeds and server holds the local value at seq 6.
	sum, err := eng.PushOnce(ctx, 0)
	if err != nil || sum.Accepted != 1 {
		t.Fatalf("push after keep_local: %+v %v", sum, err)
	}
	if got := *f.cur["links|"+linkKeyJSON]; !strings.Contains(got, `"note":"local"`) {
		t.Fatalf("server payload after keep_local = %s", got)
	}
	if n := len(f.chg); n != 1 || f.chg[0].Seq != 6 {
		t.Fatalf("server log after keep_local: %+v", f.chg)
	}
}

func TestResolveAcceptRemoteAppliesRemote(t *testing.T) {
	f := newFakeServer()
	eng, id := setupLinkConflict(t, f)
	if err := ResolveConflict(eng.DB, id, ResolveAcceptRemote); err != nil {
		t.Fatalf("ResolveAcceptRemote: %v", err)
	}
	var note string
	if err := eng.DB.QueryRow("SELECT note FROM links WHERE id='link-1'").Scan(&note); err != nil || note != "remote" {
		t.Fatalf("local note after accept_remote = %q %v", note, err)
	}
	var outbox, conflicts int
	eng.DB.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox").Scan(&outbox)
	eng.DB.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_conflicts").Scan(&conflicts)
	if outbox != 0 || conflicts != 0 {
		t.Fatalf("after accept_remote outbox=%d conflicts=%d", outbox, conflicts)
	}
	var revVersion int64
	var base string
	if err := eng.DB.QueryRow("SELECT version, base_json FROM _aipmc_sync_revisions WHERE table_name='links' AND record_key=?", linkKeyJSON).Scan(&revVersion, &base); err != nil || revVersion != 5 || !strings.Contains(base, `"note":"remote"`) {
		t.Fatalf("revision after accept_remote = %d %q %v", revVersion, base, err)
	}
	// A follow-up pull of the same server state is idempotent.
	if _, err := eng.PullOnce(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if err := eng.DB.QueryRow("SELECT note FROM links WHERE id='link-1'").Scan(&note); err != nil || note != "remote" {
		t.Fatalf("note after pull = %q %v", note, err)
	}
}

func TestResolveAcceptRemotePrefersNewerShadow(t *testing.T) {
	f := newFakeServer()
	eng, id := setupLinkConflict(t, f)
	// Another device writes seq 8 while this key is paused; the pull goes to
	// shadow instead of the working row.
	f.mu.Lock()
	f.head = 8
	f.revs["links|"+linkKeyJSON] = 8
	f.cur["links|"+linkKeyJSON] = strp(linkPayload("newer"))
	f.chg = append(f.chg, Change{Seq: 8, OpID: "remote-8", Table: "links", Key: linkKeyJSON,
		Op: "update", Payload: strp(linkPayload("newer"))})
	f.mu.Unlock()
	if _, err := eng.PullOnce(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if err := ResolveConflict(eng.DB, id, ResolveAcceptRemote); err != nil {
		t.Fatalf("ResolveAcceptRemote: %v", err)
	}
	var note string
	if err := eng.DB.QueryRow("SELECT note FROM links WHERE id='link-1'").Scan(&note); err != nil || note != "newer" {
		t.Fatalf("local note after accept_remote shadow = %q %v", note, err)
	}
	var shadow int
	eng.DB.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_shadow").Scan(&shadow)
	if shadow != 0 {
		t.Fatalf("shadow after resolve = %d", shadow)
	}
}

func TestResolveDiscardLocalClearsPoison(t *testing.T) {
	f := newFakeServer()
	d := newTestDB(t)
	if err := InitLocal(d, 1); err != nil {
		t.Fatal(err)
	}
	execT(t, d, `INSERT INTO _aipmc_sync_outbox (op_id, table_name, record_key, op, base_version, payload_json, txn_id, created_at)
 VALUES ('poison-1', 'widgets', '["t1"]', 'insert', 0, '{}', '', '2026-12-28T00:00:00Z')`)
	eng := newTestEngine(d, f)
	if sum, err := eng.PushOnce(context.Background(), 0); err != nil || sum.Errors != 1 {
		t.Fatalf("poison push: %+v %v", sum, err)
	}
	list, err := ListConflicts(d)
	if err != nil || len(list) != 1 || list[0].ID != "err-poison-1" {
		t.Fatalf("poison conflicts: %+v %v", list, err)
	}
	// keep_local is rejected for error markers.
	if err := ResolveConflict(d, "err-poison-1", ResolveKeepLocal); err == nil {
		t.Fatal("keep_local on err marker must fail")
	}
	if err := ResolveConflict(d, "err-poison-1", ResolveDiscardLocal); err != nil {
		t.Fatalf("discard_local: %v", err)
	}
	var outbox, conflicts int
	d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_outbox").Scan(&outbox)
	d.QueryRow("SELECT COUNT(*) FROM _aipmc_sync_conflicts").Scan(&conflicts)
	if outbox != 0 || conflicts != 0 {
		t.Fatalf("after discard_local outbox=%d conflicts=%d", outbox, conflicts)
	}
}

func TestResolveRejectsBadChoices(t *testing.T) {
	f := newFakeServer()
	eng, id := setupLinkConflict(t, f)
	if err := ResolveConflict(eng.DB, id, ResolveDiscardLocal); err == nil {
		t.Fatal("discard_local on a merge conflict must fail")
	}
	if err := ResolveConflict(eng.DB, id, "bogus"); err == nil {
		t.Fatal("unknown resolution must fail")
	}
	if err := ResolveConflict(eng.DB, "conf-missing", ResolveKeepLocal); err == nil {
		t.Fatal("missing conflict must fail")
	}
}
