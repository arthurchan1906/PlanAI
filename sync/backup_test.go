package sync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	pmdb "aipmc/db"
)

func TestResolveBackupTokenSeparateFromSync(t *testing.T) {
	prev := pmdb.GetCredentialStore()
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{
		syncCredentialKey: "sync-tok", BackupTokenKey: "bk-tok",
	}})
	cfg := Config{}
	if got := ResolveBackupToken(cfg); got != "bk-tok" {
		t.Fatalf("ResolveBackupToken = %q, want bk-tok", got)
	}
	if got := ResolveToken(cfg); got != "sync-tok" {
		t.Fatalf("ResolveToken = %q, want sync-tok (sync token must stay separate)", got)
	}
	// Without a dedicated backup token, fall back to the sync token (works
	// only when that device was granted backup.manage).
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{syncCredentialKey: "sync-tok"}})
	if got := ResolveBackupToken(cfg); got != "sync-tok" {
		t.Fatalf("fallback ResolveBackupToken = %q", got)
	}
}

func TestVerifyRestoredBackupRejectsNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "newer.db")
	d, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("PRAGMA user_version = " + fmt.Sprint(pmdb.SCHEMA_VERSION+1)); err != nil {
		d.Close()
		t.Fatal(err)
	}
	d.Close()
	if _, err := VerifyRestoredBackupDB(path); err == nil {
		t.Fatal("newer schema backup accepted")
	}
}

func TestBackupEncryptDecryptRoundTrip(t *testing.T) {
	dir := t.TempDir()
	plainPath := filepath.Join(dir, "plain.db")
	// >2 chunks to exercise chunk framing across boundaries.
	plain := bytes.Repeat([]byte("AIPM-backup-private-data-0123456789\n"), 60_000)
	if err := os.WriteFile(plainPath, plain, 0o600); err != nil {
		t.Fatal(err)
	}
	encPath := filepath.Join(dir, "backup.aipmbk")
	size, sum, err := EncryptBackupFile(plainPath, encPath, "correct horse battery staple")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	ciphertext, err := os.ReadFile(encPath)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(ciphertext)) != size {
		t.Fatalf("size = %d, file len = %d", size, len(ciphertext))
	}
	h := sha256.Sum256(ciphertext)
	if hex.EncodeToString(h[:]) != sum {
		t.Fatalf("sha mismatch")
	}
	if !bytes.HasPrefix(ciphertext, []byte(BackupMagic)) {
		t.Fatalf("ciphertext missing magic: %q", ciphertext[:8])
	}
	if bytes.Contains(ciphertext, []byte("private-data")) {
		t.Fatal("plaintext leaked into ciphertext")
	}

	outPath := filepath.Join(dir, "decrypted.db")
	if err := DecryptBackupFile(encPath, outPath, "correct horse battery staple"); err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("decrypted content mismatch (%d vs %d)", len(got), len(plain))
	}

	// Wrong passphrase fails and leaves no partial output.
	badOut := filepath.Join(dir, "bad.db")
	if err := DecryptBackupFile(encPath, badOut, "wrong passphrase"); err == nil {
		t.Fatal("decrypt with wrong passphrase succeeded")
	}
	if _, err := os.Stat(badOut); !os.IsNotExist(err) {
		t.Fatalf("partial decrypted output left behind: %v", err)
	}

	// Tampering with a ciphertext byte must fail authentication.
	tampered := filepath.Join(dir, "tampered.aipmbk")
	cp := append([]byte(nil), ciphertext...)
	cp[len(cp)-1] ^= 0xff
	if err := os.WriteFile(tampered, cp, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := DecryptBackupFile(tampered, filepath.Join(dir, "t2.db"), "correct horse battery staple"); err == nil {
		t.Fatal("tampered backup decrypted")
	}
	// Wrong magic is rejected before KDF.
	notEnc := filepath.Join(dir, "plain.aipmbk")
	if err := os.WriteFile(notEnc, []byte("SQLite format 3\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := DecryptBackupFile(notEnc, filepath.Join(dir, "t3.db"), "correct horse battery staple"); err == nil {
		t.Fatal("non-envelope decrypted")
	}
}

func TestCreateFullBackupSnapshotIncludesPrivateTables(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "pmai.db")
	d, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE private_notes (id TEXT PRIMARY KEY, body TEXT)`,
		`INSERT INTO private_notes VALUES ('n1','local only secret')`,
		`CREATE TABLE tasks (id TEXT PRIMARY KEY, title TEXT)`,
		`INSERT INTO tasks VALUES ('t1','shared task')`,
		`PRAGMA user_version = 17`,
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	d.Close()

	snapPath := filepath.Join(dir, "full.db")
	ver, err := CreateFullBackupSnapshot(dbPath, snapPath)
	if err != nil {
		t.Fatalf("CreateFullBackupSnapshot: %v", err)
	}
	if ver != 17 {
		t.Fatalf("schema version = %d, want 17", ver)
	}
	snapDB, err := sql.Open("sqlite", snapPath)
	if err != nil {
		t.Fatal(err)
	}
	var body string
	if err := snapDB.QueryRow(`SELECT body FROM private_notes WHERE id='n1'`).Scan(&body); err != nil || body != "local only secret" {
		t.Fatalf("private row missing from full snapshot: %q %v", body, err)
	}
	snapDB.Close()

	// Full encrypt → decrypt → verify path preserves the private row.
	enc := filepath.Join(dir, "full.aipmbk")
	if _, _, err := EncryptBackupFile(snapPath, enc, "recovery-pass-123"); err != nil {
		t.Fatal(err)
	}
	dec := filepath.Join(dir, "restored.db")
	if err := DecryptBackupFile(enc, dec, "recovery-pass-123"); err != nil {
		t.Fatal(err)
	}
	if v, err := VerifyRestoredBackupDB(dec); err != nil || v != 17 {
		t.Fatalf("VerifyRestoredBackupDB = %d %v", v, err)
	}
	rd, err := sql.Open("sqlite", dec)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	if err := rd.QueryRow(`SELECT body FROM private_notes WHERE id='n1'`).Scan(&body); err != nil || body != "local only secret" {
		t.Fatalf("restored private row = %q %v", body, err)
	}
}

func TestBackupClientMethods(t *testing.T) {
	var gotMeta BackupMeta
	var stored []byte
	storedID := "bkp_0123456789abcdef01234567"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer bk-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/device/v1/projects/prj_a/backups":
			mr, err := r.MultipartReader()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			for {
				part, err := mr.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				switch part.FormName() {
				case "meta":
					b, _ := io.ReadAll(part)
					_ = json.Unmarshal(b, &gotMeta)
				case "file":
					stored, _ = io.ReadAll(part)
				}
				part.Close()
			}
			sum := sha256.Sum256(stored)
			rec := BackupRecord{
				BackupID: storedID, ProjectID: "prj_a", Format: gotMeta.Format, SchemaVersion: gotMeta.SchemaVersion,
				DeviceID: "dev_bk", CreatedAt: gotMeta.CreatedAt, StoredAt: gotMeta.CreatedAt,
				SizeBytes: int64(len(stored)), SHA256: hex.EncodeToString(sum[:]),
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(rec)
		case r.Method == http.MethodGet && r.URL.Path == "/device/v1/projects/prj_a/backups":
			_ = json.NewEncoder(w).Encode(map[string]any{"backups": []BackupRecord{{BackupID: storedID, ProjectID: "prj_a", SizeBytes: int64(len(stored))}}})
		case r.Method == http.MethodGet && r.URL.Path == "/device/v1/projects/prj_a/backups/"+storedID:
			sum := sha256.Sum256(stored)
			w.Header().Set("X-Backup-ID", storedID)
			w.Header().Set("X-Backup-SHA256", hex.EncodeToString(sum[:]))
			_, _ = w.Write(stored)
		case r.Method == http.MethodGet && r.URL.Path == "/device/v1/projects/prj_a/backups/bkp_badsha":
			w.Header().Set("X-Backup-ID", "bkp_badsha")
			w.Header().Set("X-Backup-SHA256", "0000000000000000000000000000000000000000000000000000000000000000")
			_, _ = w.Write(stored)
		case r.Method == http.MethodDelete && r.URL.Path == "/device/v1/projects/prj_a/backups/"+storedID:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/device/v1/projects/prj_a/backups/bkp_missing":
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "bk-token")

	dir := t.TempDir()
	encPath := filepath.Join(dir, "backup.aipmbk")
	if err := os.WriteFile(encPath, append([]byte(BackupMagic), []byte("cipher")...), 0o600); err != nil {
		t.Fatal(err)
	}
	meta := BackupMeta{Format: BackupFormat, ProjectID: "prj_a", SchemaVersion: 17, CreatedAt: "2026-12-30T10:00:00Z", DeviceID: "dev_local", AppVersion: "test"}
	rec, err := c.UploadBackup(context.Background(), "prj_a", meta, encPath)
	if err != nil {
		t.Fatalf("UploadBackup: %v", err)
	}
	if rec.BackupID != storedID || rec.SHA256 == "" || rec.SizeBytes != int64(len(stored)) {
		t.Fatalf("upload record = %+v", rec)
	}
	if gotMeta.Format != BackupFormat || gotMeta.SchemaVersion != 17 || gotMeta.ProjectID != "prj_a" {
		t.Fatalf("uploaded meta = %+v", gotMeta)
	}

	list, err := c.ListBackups(context.Background(), "prj_a")
	if err != nil || len(list) != 1 || list[0].BackupID != storedID {
		t.Fatalf("ListBackups = %+v %v", list, err)
	}

	dlPath := filepath.Join(dir, "download.aipmbk")
	sum, size, err := c.DownloadBackup(context.Background(), "prj_a", storedID, dlPath)
	if err != nil {
		t.Fatalf("DownloadBackup: %v", err)
	}
	wantSum := sha256.Sum256(stored)
	if sum != hex.EncodeToString(wantSum[:]) || size != int64(len(stored)) {
		t.Fatalf("download sum/size = %s/%d", sum, size)
	}
	got, _ := os.ReadFile(dlPath)
	if !bytes.Equal(got, stored) {
		t.Fatal("downloaded bytes mismatch")
	}
	// Corrupted download header fails verification and removes the file.
	badPath := filepath.Join(dir, "bad.aipmbk")
	if _, _, err := c.DownloadBackup(context.Background(), "prj_a", "bkp_badsha", badPath); err == nil {
		t.Fatal("download with bad sha succeeded")
	}
	if _, err := os.Stat(badPath); !os.IsNotExist(err) {
		t.Fatalf("bad download left file behind: %v", err)
	}
	if err := c.DeleteBackup(context.Background(), "prj_a", storedID); err != nil {
		t.Fatalf("DeleteBackup: %v", err)
	}
}
