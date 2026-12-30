package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	syncpkg "aipmc/sync"
)

type fakeBackupServer struct {
	t       *testing.T
	metas   map[string]syncpkg.BackupMeta
	blobs   map[string][]byte
	list    []syncpkg.BackupRecord
	nextID  string
	uploads int
}

func newFakeBackupServer(t *testing.T) (*fakeBackupServer, *httptest.Server) {
	f := &fakeBackupServer{t: t, metas: map[string]syncpkg.BackupMeta{}, blobs: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeBackupServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer bk-token" {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	const base = "/device/v1/projects/prj_a/backups"
	switch {
	case r.Method == http.MethodPost && r.URL.Path == base:
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var meta syncpkg.BackupMeta
		var blob []byte
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(part)
			part.Close()
			switch part.FormName() {
			case "meta":
				_ = json.Unmarshal(data, &meta)
			case "file":
				blob = data
			}
		}
		if !bytes.HasPrefix(blob, []byte(syncpkg.BackupMagic)) {
			http.Error(w, `{"error":"not an encrypted aipm backup envelope"}`, http.StatusBadRequest)
			return
		}
		f.uploads++
		id := f.nextID
		if id == "" {
			id = "bkp_aaaaaaaaaaaaaaaaaaaaaaaa"
		}
		sum := sha256.Sum256(blob)
		rec := syncpkg.BackupRecord{
			BackupID: id, ProjectID: "prj_a", Format: meta.Format, SchemaVersion: meta.SchemaVersion,
			DeviceID: "dev_fake", AppVersion: meta.AppVersion, CreatedAt: meta.CreatedAt, StoredAt: meta.CreatedAt,
			SizeBytes: int64(len(blob)), SHA256: hex.EncodeToString(sum[:]),
		}
		f.metas[id] = meta
		f.blobs[id] = blob
		f.list = append([]syncpkg.BackupRecord{rec}, f.list...)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(rec)
	case r.Method == http.MethodGet && r.URL.Path == base:
		_ = json.NewEncoder(w).Encode(map[string]any{"project_id": "prj_a", "backups": f.list})
	case strings.HasPrefix(r.URL.Path, base+"/"):
		id := strings.TrimPrefix(r.URL.Path, base+"/")
		blob, ok := f.blobs[id]
		if !ok {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		if r.Method == http.MethodDelete {
			delete(f.blobs, id)
			delete(f.metas, id)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			return
		}
		sum := sha256.Sum256(blob)
		w.Header().Set("X-Backup-ID", id)
		w.Header().Set("X-Backup-SHA256", hex.EncodeToString(sum[:]))
		_, _ = w.Write(blob)
	default:
		http.NotFound(w, r)
	}
}

func runBackupCommandQuiet(t *testing.T, args []string) int {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code := backupCommand(args)
	_ = w.Close()
	os.Stdout = old
	_, _ = io.Copy(io.Discard, r)
	_ = r.Close()
	return code
}

func TestBackupCLICreateListRestoreDelete(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "project", "pmai.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	d, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE private_notes (id TEXT PRIMARY KEY, body TEXT)`,
		`INSERT INTO private_notes VALUES ('n1','private backup payload')`,
		`CREATE TABLE tasks (id TEXT PRIMARY KEY, title TEXT)`,
		`INSERT INTO tasks VALUES ('t1','task from backup')`,
		`PRAGMA user_version = 17`,
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	d.Close()

	passFile := filepath.Join(dir, "pass.txt")
	if err := os.WriteFile(passFile, []byte("recovery-pass-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, srv := newFakeBackupServer(t)
	common := []string{"--server", srv.URL, "--project-id", "prj_a", "--token", "bk-token"}

	createArgs := append([]string{"create", "--db", dbPath, "--passphrase-file", passFile}, common...)
	if code := runBackupCommandQuiet(t, createArgs); code != 0 {
		t.Fatalf("backup create exit=%d", code)
	}
	if f.uploads != 1 || len(f.blobs) != 1 {
		t.Fatalf("uploads=%d blobs=%d", f.uploads, len(f.blobs))
	}
	var id string
	for k := range f.blobs {
		id = k
	}
	meta := f.metas[id]
	if meta.Format != syncpkg.BackupFormat || meta.ProjectID != "prj_a" || meta.SchemaVersion != 17 || meta.SHA256 == "" {
		t.Fatalf("uploaded meta = %+v", meta)
	}
	blob := f.blobs[id]
	if bytes.Contains(blob, []byte("private backup payload")) {
		t.Fatal("plaintext private data leaked into uploaded backup")
	}

	// list
	if code := runBackupCommandQuiet(t, append([]string{"list"}, common...)); code != 0 {
		t.Fatalf("backup list exit=%d", code)
	}

	// restore into an existing directory -> <dir>/pmai.db
	restoreDir := filepath.Join(dir, "restore-out")
	if err := os.MkdirAll(restoreDir, 0o700); err != nil {
		t.Fatal(err)
	}
	restoreArgs := append([]string{"restore", "--backup-id", id, "--to", restoreDir, "--passphrase-file", passFile}, common...)
	if code := runBackupCommandQuiet(t, restoreArgs); code != 0 {
		t.Fatalf("backup restore exit=%d", code)
	}
	dest := filepath.Join(restoreDir, "pmai.db")
	rd, err := sql.Open("sqlite", dest)
	if err != nil {
		t.Fatal(err)
	}
	var body, title string
	if err := rd.QueryRow(`SELECT body FROM private_notes WHERE id='n1'`).Scan(&body); err != nil || body != "private backup payload" {
		t.Fatalf("restored private row = %q %v", body, err)
	}
	if err := rd.QueryRow(`SELECT title FROM tasks WHERE id='t1'`).Scan(&title); err != nil || title != "task from backup" {
		t.Fatalf("restored task = %q %v", title, err)
	}
	var ver int
	if err := rd.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != 17 {
		t.Fatalf("restored schema = %d %v", ver, err)
	}
	rd.Close()
	if fi, err := os.Stat(dest); err != nil || (fi.Mode().Perm() != 0o600 && os.PathSeparator == '/') {
		t.Fatalf("restored file perms = %v %v", fi, err)
	}

	// Existing destination is refused without --force.
	if code := runBackupCommandQuiet(t, restoreArgs); code == 0 {
		t.Fatal("restore over existing destination without --force succeeded")
	}
	// Wrong passphrase fails and leaves destination untouched.
	badPass := filepath.Join(dir, "badpass.txt")
	_ = os.WriteFile(badPass, []byte("wrong-passphrase\n"), 0o600)
	badOut := filepath.Join(dir, "bad-out.db")
	if code := runBackupCommandQuiet(t, append([]string{"restore", "--backup-id", id, "--to", badOut, "--passphrase-file", badPass}, common...)); code == 0 {
		t.Fatal("restore with wrong passphrase succeeded")
	}
	if _, err := os.Stat(badOut); !os.IsNotExist(err) {
		t.Fatalf("failed restore left output behind: %v", err)
	}
	// --force archives the previous DB and replaces it.
	forceArgs := append([]string{"restore", "--backup-id", id, "--to", restoreDir, "--force", "--passphrase-file", passFile}, common...)
	if code := runBackupCommandQuiet(t, forceArgs); code != 0 {
		t.Fatalf("forced restore exit=%d", code)
	}
	matches, _ := filepath.Glob(dest + ".before-restore-*")
	if len(matches) == 0 {
		t.Fatal("forced restore did not archive previous destination")
	}

	// delete requires --yes.
	if code := runBackupCommandQuiet(t, append([]string{"delete", "--backup-id", id}, common...)); code == 0 {
		t.Fatal("delete without --yes succeeded")
	}
	if code := runBackupCommandQuiet(t, append([]string{"delete", "--backup-id", id, "--yes"}, common...)); code != 0 {
		t.Fatalf("delete exit=%d", code)
	}
	if len(f.blobs) != 0 {
		t.Fatalf("backup not deleted on fake server: %v", f.blobs)
	}
}
