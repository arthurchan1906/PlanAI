package sync

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	pmdb "aipmc/db"
)

// Full backup channel (design §6): a complete, client-side-encrypted copy of
// the whole project database (including device-local tables that never enter
// shared sync). The server stores only ciphertext + non-sensitive metadata;
// backups are completely separate from shared baselines, seeds and snapshots
// and can never be used as sync bootstrap input.

const (
	// BackupFormat is the non-sensitive envelope/protocol identifier.
	BackupFormat = "aipm-backup-v1"
	// BackupMagic starts every encrypted backup envelope. The server rejects
	// uploads without it, so a plaintext SQLite file cannot be stored.
	BackupMagic = "AIPMBK1\n"
	// BackupTokenKey is the encrypted credential-store entry for a dedicated
	// backup.manage maintenance token (kept separate from the sync token).
	BackupTokenKey = "aipmc-backup"

	backupChunkSize    = 1 << 20
	backupDefaultIter  = 200000
	backupSaltSize     = 16
	backupNoncePrefix  = 8
	backupHeaderSize   = len(BackupMagic) + 4 + 4 + backupSaltSize + backupNoncePrefix
	backupMinIter      = 10000
	backupMaxIter      = 10_000_000
	backupMinChunkSize = 4096
	backupMaxChunkSize = 8 << 20
	backupGCMNonceSize = 12
	backupGCMOverhead  = 16
)

// BackupMeta is the non-sensitive metadata sent with an encrypted backup.
type BackupMeta struct {
	Format        string `json:"format"`
	ProjectID     string `json:"project_id,omitempty"`
	SchemaVersion int    `json:"schema_version"`
	DeviceID      string `json:"device_id,omitempty"`
	AppVersion    string `json:"app_version,omitempty"`
	CreatedAt     string `json:"created_at,omitempty"`
	SizeBytes     int64  `json:"size_bytes,omitempty"`
	SHA256        string `json:"sha256,omitempty"`
}

// BackupRecord is the server-stored metadata for one encrypted backup.
type BackupRecord struct {
	BackupID      string `json:"backup_id"`
	ProjectID     string `json:"project_id"`
	Format        string `json:"format"`
	SchemaVersion int    `json:"schema_version"`
	DeviceID      string `json:"device_id,omitempty"`
	AppVersion    string `json:"app_version,omitempty"`
	CreatedAt     string `json:"created_at"`
	StoredAt      string `json:"stored_at"`
	SizeBytes     int64  `json:"size_bytes"`
	SHA256        string `json:"sha256"`
}

// CreateFullBackupSnapshot writes a transactionally consistent VACUUM INTO
// copy of the entire database (all tables, including local/private rows and
// sync state) to outPath. It returns the snapshot's PRAGMA user_version.
func CreateFullBackupSnapshot(dbPath, outPath string) (int, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return 0, fmt.Errorf("source database: %w", err)
	}
	if _, err := os.Stat(outPath); err == nil {
		return 0, fmt.Errorf("backup snapshot output already exists: %s", outPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	if err := pmdb.CheckNotInMaintenance(dbPath); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		return 0, err
	}
	src, err := pmdb.OpenProjectSQL(dbPath, "?_pragma=busy_timeout(15000)")
	if err != nil {
		return 0, err
	}
	defer src.Close()
	if _, err := src.Exec("VACUUM INTO ?", outPath); err != nil {
		return 0, fmt.Errorf("vacuum into backup snapshot: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(outPath)
		}
	}()
	if err := os.Chmod(outPath, 0o600); err != nil {
		return 0, err
	}
	version, err := VerifyRestoredBackupDB(outPath)
	if err != nil {
		return 0, fmt.Errorf("verify full backup snapshot: %w", err)
	}
	ok = true
	return version, nil
}

// VerifyRestoredBackupDB opens a decrypted backup database read-only and
// checks SQLite integrity plus the schema version marker.
func VerifyRestoredBackupDB(path string) (int, error) {
	if fi, err := os.Stat(path); err != nil {
		return 0, err
	} else if fi.Size() == 0 {
		return 0, errors.New("backup database is empty")
	}
	d, err := sql.Open("sqlite", pmdb.ReadOnlySQLiteDSN(path, "?_pragma=busy_timeout(5000)"))
	if err != nil {
		return 0, err
	}
	defer d.Close()
	var check string
	if err := d.QueryRow("PRAGMA integrity_check").Scan(&check); err != nil {
		return 0, err
	}
	if check != "ok" {
		return 0, fmt.Errorf("backup database integrity_check failed: %s", check)
	}
	var version int
	if err := d.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return 0, err
	}
	if version <= 0 {
		return 0, errors.New("backup database has no schema version")
	}
	if version > pmdb.SCHEMA_VERSION {
		return 0, fmt.Errorf("backup schema v%d is newer than this client supports (v%d)", version, pmdb.SCHEMA_VERSION)
	}
	return version, nil
}

// backupHeader builds the authenticated envelope header:
//
//	[0:8]   magic "AIPMBK1\n"
//	[8:12]  PBKDF2 iterations (uint32 BE)
//	[12:16] plaintext chunk size (uint32 BE)
//	[16:32] PBKDF2 salt
//	[32:40] GCM nonce prefix (8 bytes; per-chunk nonce = prefix || counter)
func backupHeader(iter, chunkSize uint32, salt, prefix []byte) []byte {
	h := make([]byte, 0, backupHeaderSize)
	h = append(h, BackupMagic...)
	var four [4]byte
	binary.BigEndian.PutUint32(four[:], iter)
	h = append(h, four[:]...)
	binary.BigEndian.PutUint32(four[:], chunkSize)
	h = append(h, four[:]...)
	h = append(h, salt...)
	h = append(h, prefix...)
	return h
}

func backupChunkNonce(prefix []byte, counter uint32) []byte {
	nonce := make([]byte, backupGCMNonceSize)
	copy(nonce, prefix)
	binary.BigEndian.PutUint32(nonce[len(prefix):], counter)
	return nonce
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func newBackupGCM(passphrase string, salt []byte, iter uint32) (cipher.AEAD, error) {
	if len(passphrase) == 0 {
		return nil, errors.New("recovery passphrase is required")
	}
	key := pmdb.PBKDF2SHA256([]byte(passphrase), salt, int(iter), 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// EncryptBackupFile encrypts srcPath into dstPath using chunked AES-256-GCM
// with a PBKDF2-HMAC-SHA256 key derived from passphrase. It returns the
// ciphertext size and SHA-256.
func EncryptBackupFile(srcPath, dstPath, passphrase string) (int64, string, error) {
	if len(passphrase) == 0 {
		return 0, "", errors.New("recovery passphrase is required")
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return 0, "", err
	}
	defer src.Close()
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", err
	}
	ok := false
	defer func() {
		if dst != nil {
			_ = dst.Close()
		}
		if !ok {
			_ = os.Remove(dstPath)
		}
	}()

	salt := make([]byte, backupSaltSize)
	prefix := make([]byte, backupNoncePrefix)
	if _, err := rand.Read(salt); err != nil {
		return 0, "", err
	}
	if _, err := rand.Read(prefix); err != nil {
		return 0, "", err
	}
	gcm, err := newBackupGCM(passphrase, salt, backupDefaultIter)
	if err != nil {
		return 0, "", err
	}
	header := backupHeader(backupDefaultIter, backupChunkSize, salt, prefix)
	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(dst, h)}
	if _, err := cw.Write(header); err != nil {
		return 0, "", err
	}
	buf := make([]byte, backupChunkSize)
	var counter uint32
	for {
		n, rerr := io.ReadFull(src, buf)
		if n > 0 {
			nonce := backupChunkNonce(prefix, counter)
			ct := gcm.Seal(nil, nonce, buf[:n], header)
			var lenbuf [4]byte
			binary.BigEndian.PutUint32(lenbuf[:], uint32(len(ct)))
			if _, werr := cw.Write(lenbuf[:]); werr != nil {
				return 0, "", werr
			}
			if _, werr := cw.Write(ct); werr != nil {
				return 0, "", werr
			}
			counter++
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return 0, "", rerr
		}
	}
	if err := dst.Sync(); err != nil {
		return 0, "", err
	}
	if err := dst.Close(); err != nil {
		dst = nil
		return 0, "", err
	}
	dst = nil
	if err := os.Chmod(dstPath, 0o600); err != nil {
		return 0, "", err
	}
	ok = true
	return cw.n, hex.EncodeToString(h.Sum(nil)), nil
}

// DecryptBackupFile decrypts a backup envelope produced by EncryptBackupFile.
func DecryptBackupFile(srcPath, dstPath, passphrase string) error {
	if len(passphrase) == 0 {
		return errors.New("recovery passphrase is required")
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	header := make([]byte, backupHeaderSize)
	if _, err := io.ReadFull(src, header); err != nil {
		return fmt.Errorf("read backup header: %w", err)
	}
	if string(header[:len(BackupMagic)]) != BackupMagic {
		return errors.New("not an encrypted aipm backup envelope")
	}
	off := len(BackupMagic)
	iter := binary.BigEndian.Uint32(header[off : off+4])
	off += 4
	chunkSize := binary.BigEndian.Uint32(header[off : off+4])
	off += 4
	salt := header[off : off+backupSaltSize]
	off += backupSaltSize
	prefix := header[off : off+backupNoncePrefix]
	if iter < backupMinIter || iter > backupMaxIter {
		return fmt.Errorf("unsupported backup KDF iterations: %d", iter)
	}
	if chunkSize < backupMinChunkSize || chunkSize > backupMaxChunkSize {
		return fmt.Errorf("unsupported backup chunk size: %d", chunkSize)
	}
	gcm, err := newBackupGCM(passphrase, salt, iter)
	if err != nil {
		return err
	}
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if dst != nil {
			_ = dst.Close()
		}
		if !ok {
			_ = os.Remove(dstPath)
		}
	}()
	var counter uint32
	var lenbuf [4]byte
	maxCT := int64(chunkSize) + int64(gcm.Overhead())
	for {
		_, rerr := io.ReadFull(src, lenbuf[:])
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("read backup chunk header: %w", rerr)
		}
		ctLen := binary.BigEndian.Uint32(lenbuf[:])
		if int64(ctLen) <= int64(gcm.Overhead()) || int64(ctLen) > maxCT {
			return errors.New("corrupted backup chunk length")
		}
		ct := make([]byte, int(ctLen))
		if _, rerr := io.ReadFull(src, ct); rerr != nil {
			return fmt.Errorf("read backup chunk: %w", rerr)
		}
		nonce := backupChunkNonce(prefix, counter)
		pt, derr := gcm.Open(nil, nonce, ct, header)
		if derr != nil {
			return errors.New("decrypt backup failed: wrong recovery passphrase or corrupted file")
		}
		if _, werr := dst.Write(pt); werr != nil {
			return werr
		}
		counter++
	}
	if err := dst.Sync(); err != nil {
		return err
	}
	if err := dst.Close(); err != nil {
		dst = nil
		return err
	}
	dst = nil
	if err := os.Chmod(dstPath, 0o600); err != nil {
		return err
	}
	ok = true
	return nil
}

func backupProjectPath(projectID, suffix string) string {
	return "/device/v1/projects/" + url.PathEscape(projectID) + "/backups" + suffix
}

// ResolveBackupToken returns the backup-maintenance bearer token: the
// dedicated credential-store entry "aipmc-backup" when present, otherwise the
// normal sync token (which works only if that device was granted
// backup.manage). Environment token overrides are not supported.
func ResolveBackupToken(cfg Config) string {
	if cs := pmdb.GetCredentialStore(); cs != nil {
		if v := strings.TrimSpace(cs.Get(BackupTokenKey)); v != "" {
			return v
		}
	}
	return ResolveToken(cfg)
}

// UploadBackup streams an encrypted backup (meta part then ciphertext file)
// to POST /device/v1/projects/{id}/backups.
func (c *Client) UploadBackup(ctx context.Context, projectID string, meta BackupMeta, filePath string) (BackupRecord, error) {
	var rec BackupRecord
	if meta.Format == "" {
		meta.Format = BackupFormat
	}
	err := c.uploadDB(ctx, backupProjectPath(projectID, ""), meta, "backup", filePath, &rec)
	return rec, err
}

// ListBackups returns the non-sensitive metadata of the project's backups.
func (c *Client) ListBackups(ctx context.Context, projectID string) ([]BackupRecord, error) {
	resp, err := c.do(ctx, http.MethodGet, backupProjectPath(projectID, ""), nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiError(resp)
	}
	defer resp.Body.Close()
	var out struct {
		Backups []BackupRecord `json:"backups"`
	}
	if err := decodeLimitedJSON(resp.Body, 8<<20, &out); err != nil {
		return nil, err
	}
	if out.Backups == nil {
		out.Backups = []BackupRecord{}
	}
	return out.Backups, nil
}

// DownloadBackup streams the encrypted backup to destPath and verifies it
// against the X-Backup-SHA256 response header. The stream is bounded by
// X-Backup-Size when present (absolute cap otherwise) with a total deadline.
func (c *Client) DownloadBackup(ctx context.Context, projectID, backupID, destPath string) (string, int64, error) {
	ctx, cancel := withSyncTimeout(ctx, syncDownloadTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodGet, backupProjectPath(projectID, "/"+url.PathEscape(backupID)), nil)
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", 0, apiError(resp)
	}
	defer resp.Body.Close()
	expected := resp.Header.Get("X-Backup-SHA256")
	if expected == "" {
		return "", 0, errors.New("backup response missing X-Backup-SHA256")
	}
	if id := resp.Header.Get("X-Backup-ID"); id != "" && id != backupID {
		return "", 0, fmt.Errorf("backup id mismatch: requested %s got %s", backupID, id)
	}
	sizeLimit, haveSize, serr := downloadSizeLimit(resp.Header.Get("X-Backup-Size"), resp.ContentLength)
	if serr != nil {
		return "", 0, serr
	}
	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(f, h)}
	_, copyErr := io.Copy(cw, io.LimitReader(resp.Body, sizeLimit+1))
	syncErr := f.Sync()
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return "", 0, copyErr
	}
	if cw.n > sizeLimit {
		_ = os.Remove(destPath)
		return "", 0, fmt.Errorf("backup download exceeds expected size %d", sizeLimit)
	}
	if haveSize && cw.n != sizeLimit {
		_ = os.Remove(destPath)
		return "", 0, fmt.Errorf("backup download size mismatch: got %d want %d", cw.n, sizeLimit)
	}
	if syncErr != nil {
		_ = os.Remove(destPath)
		return "", 0, syncErr
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return "", 0, closeErr
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(sum, expected) {
		_ = os.Remove(destPath)
		return "", 0, fmt.Errorf("backup sha256 mismatch: got %s want %s", sum, expected)
	}
	return sum, cw.n, nil
}

// DeleteBackup removes one encrypted backup from the server.
func (c *Client) DeleteBackup(ctx context.Context, projectID, backupID string) error {
	resp, err := c.do(ctx, http.MethodDelete, backupProjectPath(projectID, "/"+url.PathEscape(backupID)), nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return apiError(resp)
	}
	_ = resp.Body.Close()
	return nil
}

// decodeLimitedJSON decodes JSON from r with a hard byte limit; oversized
// responses return an error instead of being silently truncated.
func decodeLimitedJSON(r io.Reader, limit int64, v any) error {
	return decodeJSONBounded(r, limit, v)
}
