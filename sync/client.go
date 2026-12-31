// Package sync implements the AIPMC M2a client-side incremental sync engine:
// pushing local outbox rows and pulling/applying remote changes.
package sync

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// RemoteStatus mirrors GET /sync/status on aipmc-server.
type RemoteStatus struct {
	BaselineSeq        int64  `json:"baseline_seq"`
	HeadSeq            int64  `json:"head_seq"`
	BaselineEpoch      int64  `json:"baseline_epoch"`
	SchemaVersion      int    `json:"schema_version"`
	HasBaseline        bool   `json:"has_baseline"`
	BaselineSnapshotID string `json:"baseline_snapshot_id,omitempty"`
	BaselineDeviceID   string `json:"baseline_device_id,omitempty"`
	ChangesCount       int64  `json:"changes_count"`
	ChangesBytes       int64  `json:"changes_bytes"`
	ChangesWarn        bool   `json:"changes_warn"`
	ChangesWarnRows    int64  `json:"changes_warn_rows"`
	// Server identity reported by the status endpoint (empty on legacy servers).
	ServerID           string `json:"server_id,omitempty"`
	InstanceGeneration int64  `json:"instance_generation,omitempty"`
}

// Op is one outbox operation sent to /sync/push.
type Op struct {
	OpID        string  `json:"op_id"`
	Table       string  `json:"table"`
	Key         string  `json:"key"`
	Op          string  `json:"op"`
	BaseVersion int64   `json:"base_version"`
	Payload     *string `json:"payload,omitempty"`
	TxnID       string  `json:"txn_id,omitempty"`
}

// OpResult is the per-op outcome returned by /sync/push.
type OpResult struct {
	OpID           string  `json:"op_id"`
	Status         string  `json:"status"` // accepted|duplicate|conflict|error|blocked
	Seq            int64   `json:"seq"`
	Version        int64   `json:"current_version"`
	CurrentPayload *string `json:"current_payload"`
	// PayloadOmitted: the conflict payload was too large to inline; fetch it
	// via /sync/current-chunk (table/key/version).
	PayloadOmitted bool   `json:"current_payload_omitted"`
	Error          string `json:"error"`
	Reason         string `json:"reason"`
}

// PushResult is the response of /sync/push.
type PushResult struct {
	Results       []OpResult `json:"results"`
	HeadSeq       int64      `json:"head_seq"`
	BaselineSeq   int64      `json:"baseline_seq"`
	BaselineEpoch int64      `json:"baseline_epoch"`
}

// Change is one entry of the server change log.
type Change struct {
	Seq        int64   `json:"seq"`
	OpID       string  `json:"op_id"`
	Table      string  `json:"table"`
	Key        string  `json:"key"`
	Op         string  `json:"op"`
	Payload    *string `json:"payload"`
	TxnID      string  `json:"txn_id"`
	ChunkTotal int     `json:"chunk_total,omitempty"`
}

// PullResult is the response of /sync/pull.
type PullResult struct {
	Changes       []Change `json:"changes"`
	NextSeq       int64    `json:"next_seq"`
	HasMore       bool     `json:"has_more"`
	HeadSeq       int64    `json:"head_seq"`
	BaselineSeq   int64    `json:"baseline_seq"`
	BaselineEpoch int64    `json:"baseline_epoch"`
}

// Client is the HTTP client for the sync endpoints on aipmc-server.
type Client struct {
	BaseURL string
	Token   string
	// TokenFn, when set, supplies the bearer token for each request. Long-lived
	// workers set this so a rotated token (aipmc sync token set / web update /
	// credential unlock) takes effect without restarting the worker.
	TokenFn func() string
	HTTP    *http.Client
	// ExpectFn, when set, supplies the pinned (server_id, instance_generation)
	// on every request (dynamic clients re-read it from sync.json so a
	// re-bind takes effect without recreating the worker).
	ExpectFn         func() (string, int64)
	expectedServerID string
	expectedGen      int64
}

func NewClient(baseURL, token string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Token: token, HTTP: newSyncHTTPClient()}
}

// newSyncHTTPClient bounds connection setup and response-header wait, but not
// the total request duration: baseline/backup transfers and large chunked
// pushes can legitimately stream for minutes on a slow link or a large DB.
// Per-call context deadlines and response size caps are applied by the
// individual client methods.
func newSyncHTTPClient() *http.Client {
	tr, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		tr = &http.Transport{}
	} else {
		tr = tr.Clone()
	}
	tr.ResponseHeaderTimeout = 120 * time.Second
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return errors.New("sync server redirects are not allowed")
		},
	}
}

var defaultSyncHTTPClient = newSyncHTTPClient()

// Bounds for sync HTTP calls: JSON APIs get a total timeout and response size
// cap; large file transfers get a generous streaming timeout and must match
// the server-reported size header (or an absolute cap when absent).
const (
	syncJSONTimeout        = 2 * time.Minute
	syncDownloadTimeout    = 30 * time.Minute
	syncSmallResponseLimit = 4 << 20
	syncPullResponseLimit  = 64 << 20
	// Push responses inline only small conflict payloads (server caps inline
	// bytes at 1 MiB and omits larger ones); 16 MiB leaves ample headroom for
	// 1000 op results while bounding response memory.
	syncPushResponseLimit  = 16 << 20
	syncChunkResponseLimit = 4 << 20
	// chunked pull reassembly bounds
	syncPullChunkTotalMax = 4096
	syncPullChunkBytesMax = 128 << 20
	// Absolute download cap (aligned with the server upload range; headers
	// from the server are untrusted hints and can never raise this limit).
	syncDownloadMaxBytes = int64(4) << 30
)

func withSyncTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}

// decodeJSONBounded decodes JSON from r with a hard size limit; oversized
// responses return an error instead of being silently truncated or buffered
// without bound. Empty bodies return io.EOF (decoder-compatible).
func decodeJSONBounded(r io.Reader, limit int64, v any) error {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > limit {
		return fmt.Errorf("server response exceeds %d bytes", limit)
	}
	if len(raw) == 0 {
		return io.EOF
	}
	return json.NewDecoder(bytes.NewReader(raw)).Decode(v)
}

// parseSizeHeader parses an optional decimal size header, returning (limit,
// true, nil) when valid.
func parseSizeHeader(header string) (int64, bool, error) {
	if strings.TrimSpace(header) == "" {
		return 0, false, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(header), 10, 64)
	if err != nil || n < 0 {
		return 0, false, fmt.Errorf("invalid size header %q", header)
	}
	return n, true, nil
}

// downloadSizeLimit resolves the byte cap for a file download. The server's
// size header and Content-Length are untrusted hints: they can never exceed
// the absolute client maximum and must agree when both are present.
func downloadSizeLimit(sizeHeader string, contentLength int64) (int64, bool, error) {
	limit := syncDownloadMaxBytes
	have := false
	if n, ok, err := parseSizeHeader(sizeHeader); err != nil {
		return 0, false, err
	} else if ok {
		if n > syncDownloadMaxBytes {
			return 0, false, fmt.Errorf("declared download size %d exceeds client maximum %d", n, syncDownloadMaxBytes)
		}
		if contentLength >= 0 && contentLength != n {
			return 0, false, fmt.Errorf("size header %d disagrees with Content-Length %d", n, contentLength)
		}
		limit, have = n, true
	}
	if !have && contentLength >= 0 {
		if contentLength > syncDownloadMaxBytes {
			return 0, false, fmt.Errorf("Content-Length %d exceeds client maximum %d", contentLength, syncDownloadMaxBytes)
		}
		limit, have = contentLength, true
	}
	return limit, have, nil
}

// SetExpectedInstance pins the server identity this client asserts on every
// request. Empty values send no expectation header.
func (c *Client) SetExpectedInstance(serverID string, generation int64) {
	c.expectedServerID = strings.TrimSpace(serverID)
	c.expectedGen = generation
}

func (c *Client) expectedInstance() (string, int64) {
	if c.ExpectFn != nil {
		if sid, gen := c.ExpectFn(); sid != "" || gen > 0 {
			return sid, gen
		}
	}
	return c.expectedServerID, c.expectedGen
}

// NewDynamicClient builds a Client whose bearer token is re-resolved from the
// unlocked encrypted credential store on every request, so token rotation
// needs no worker restart. The pinned server identity is re-read the same way.
func NewDynamicClient(serverURL, projectRoot string) *Client {
	c := NewClient(serverURL, "")
	c.TokenFn = func() string {
		cfg, err := LoadConfig(projectRoot)
		if err != nil {
			return ""
		}
		return ResolveToken(cfg)
	}
	c.ExpectFn = func() (string, int64) {
		cfg, err := LoadConfig(projectRoot)
		if err != nil {
			return "", 0
		}
		return cfg.ServerID, cfg.InstanceGeneration
	}
	return c
}

func (c *Client) bearerToken() string {
	if c.TokenFn != nil {
		if t := strings.TrimSpace(c.TokenFn()); t != "" {
			return t
		}
	}
	return strings.TrimSpace(c.Token)
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultSyncHTTPClient
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	return c.doContentType(ctx, method, path, body, "application/json")
}

func (c *Client) doContentType(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	if err := ValidateServerURL(c.BaseURL); err != nil {
		return nil, fmt.Errorf("sync server URL: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.bearerToken())
	c.setExpectedInstanceHeaders(req)
	if body != nil && contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return c.httpClient().Do(req)
}

// setExpectedInstanceHeaders attaches the pinned server identity to a request.
// Every request path (normal do, gzip postJSON, InvokeModel) must call this so
// the server-side instance check cannot be bypassed by large pushes.
func (c *Client) setExpectedInstanceHeaders(req *http.Request) {
	if sid, gen := c.expectedInstance(); sid != "" || gen > 0 {
		if sid != "" {
			req.Header.Set("X-Aipmc-Expected-Server-Id", sid)
		}
		if gen > 0 {
			req.Header.Set("X-Aipmc-Expected-Instance-Generation", strconv.FormatInt(gen, 10))
		}
	}
}

// APIError is a non-2xx response from aipmc-server.
type APIError struct {
	StatusCode    int
	Message       string
	BaselineSeq   int64
	BaselineEpoch int64
	// Set on 409 instance_mismatch responses.
	ServerID           string
	InstanceGeneration int64
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("aipmc-server: %s (HTTP %d)", e.Message, e.StatusCode)
	}
	return fmt.Sprintf("aipmc-server: HTTP %d", e.StatusCode)
}

func apiError(resp *http.Response) error {
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		Error              string `json:"error"`
		BaselineSeq        int64  `json:"baseline_seq"`
		BaselineEpoch      int64  `json:"baseline_epoch"`
		ServerID           string `json:"server_id"`
		InstanceGeneration int64  `json:"instance_generation"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return &APIError{StatusCode: resp.StatusCode, Message: e.Error, BaselineSeq: e.BaselineSeq, BaselineEpoch: e.BaselineEpoch,
			ServerID: e.ServerID, InstanceGeneration: e.InstanceGeneration}
	}
	return &APIError{StatusCode: resp.StatusCode}
}

func (c *Client) Status(ctx context.Context, projectID string) (RemoteStatus, error) {
	var st RemoteStatus
	ctx, cancel := withSyncTimeout(ctx, syncJSONTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodGet, "/api/v1/projects/"+url.PathEscape(projectID)+"/sync/status", nil)
	if err != nil {
		return st, err
	}
	if resp.StatusCode != http.StatusOK {
		return st, apiError(resp)
	}
	defer resp.Body.Close()
	if err := decodeJSONBounded(resp.Body, syncSmallResponseLimit, &st); err != nil {
		return st, err
	}
	return st, nil
}

// gzipRequestThreshold is the push body size above which the client sends
// Content-Encoding: gzip (text JSON with large discussion metadata usually
// compresses 5-10x; the server decompresses transparently and enforces its
// 8 MiB limit on the decompressed body).
const gzipRequestThreshold = 64 << 10

// postJSON sends a JSON body, gzip-compressing it when it is large.
func (c *Client) postJSON(ctx context.Context, path string, body []byte) (*http.Response, error) {
	if err := ValidateServerURL(c.BaseURL); err != nil {
		return nil, fmt.Errorf("sync server URL: %w", err)
	}
	if len(body) < gzipRequestThreshold {
		return c.do(ctx, http.MethodPost, path, bytes.NewReader(body))
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(body); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.bearerToken())
	c.setExpectedInstanceHeaders(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	return c.httpClient().Do(req)
}

func (c *Client) Push(ctx context.Context, projectID string, schemaVersion int, epoch int64, ops []Op) (PushResult, error) {
	var res PushResult
	body, err := json.Marshal(map[string]any{"schema_version": schemaVersion, "baseline_epoch": epoch, "ops": ops})
	if err != nil {
		return res, err
	}
	ctx, cancel := withSyncTimeout(ctx, syncJSONTimeout)
	defer cancel()
	resp, err := c.postJSON(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/sync/push", body)
	if err != nil {
		return res, err
	}
	if resp.StatusCode != http.StatusOK {
		return res, apiError(resp)
	}
	defer resp.Body.Close()
	if err := decodeJSONBounded(resp.Body, syncPushResponseLimit, &res); err != nil {
		return res, err
	}
	return res, nil
}

func (c *Client) Pull(ctx context.Context, projectID string, since int64, limit int, epoch int64) (PullResult, error) {
	var res PullResult
	path := fmt.Sprintf("/api/v1/projects/%s/sync/pull?since=%d&epoch=%d", url.PathEscape(projectID), since, epoch)
	if limit > 0 {
		path += fmt.Sprintf("&limit=%d", limit)
	}
	ctx, cancel := withSyncTimeout(ctx, syncJSONTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return res, err
	}
	if resp.StatusCode != http.StatusOK {
		return res, apiError(resp)
	}
	defer resp.Body.Close()
	if err := decodeJSONBounded(resp.Body, syncPullResponseLimit, &res); err != nil {
		return res, err
	}
	return res, nil
}

// RegisterProject registers project_id on the server (idempotent).
func (c *Client) RegisterProject(ctx context.Context, projectID, name string) error {
	body, err := json.Marshal(map[string]string{"project_id": projectID, "name": name})
	if err != nil {
		return err
	}
	ctx, cancel := withSyncTimeout(ctx, syncJSONTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodPost, "/api/v1/projects", bytes.NewReader(body))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return apiError(resp)
	}
	_ = resp.Body.Close()
	return nil
}

// BootstrapResult is the response of POST /sync/bootstrap.
type BootstrapResult struct {
	BaselineSeq   int64 `json:"baseline_seq"`
	BaselineEpoch int64 `json:"baseline_epoch"`
}

// UploadSnapshot streams a snapshot (meta part first, then file) to the server.
func (c *Client) UploadSnapshot(ctx context.Context, projectID string, meta SnapshotMeta, filePath string) error {
	return c.uploadDB(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/snapshots", meta, meta.SnapshotID, filePath, nil)
}

func (c *Client) uploadDB(ctx context.Context, endpoint string, meta any, snapshotID, filePath string, receipt any) error {
	ctx, cancel := withSyncTimeout(ctx, syncDownloadTimeout)
	defer cancel()
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	pr, pw := io.Pipe()
	defer pr.Close()
	mw := multipart.NewWriter(pw)
	go func() {
		err := func() error {
			b, err := json.Marshal(meta)
			if err != nil {
				return err
			}
			if err := mw.WriteField("meta", string(b)); err != nil {
				return err
			}
			fw, err := mw.CreateFormFile("file", snapshotID+".db")
			if err != nil {
				return err
			}
			if _, err := io.Copy(fw, f); err != nil {
				return err
			}
			return mw.Close()
		}()
		pw.CloseWithError(err)
	}()
	resp, err := c.doContentType(ctx, http.MethodPost,
		endpoint, pr, mw.FormDataContentType())
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusCreated {
		return apiError(resp)
	}
	defer resp.Body.Close()
	if receipt != nil {
		return decodeJSONBounded(resp.Body, syncSmallResponseLimit, receipt)
	}
	return nil
}

// Bootstrap asks the server to turn an uploaded snapshot into the baseline.
func (c *Client) Bootstrap(ctx context.Context, projectID, snapshotID string) (BootstrapResult, error) {
	return c.bootstrap(ctx, projectID, "snapshot_id", snapshotID)
}

func (c *Client) bootstrap(ctx context.Context, projectID, key, id string) (BootstrapResult, error) {
	var res BootstrapResult
	body, err := json.Marshal(map[string]string{key: id})
	if err != nil {
		return res, err
	}
	ctx, cancel := withSyncTimeout(ctx, syncJSONTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodPost,
		"/api/v1/projects/"+url.PathEscape(projectID)+"/sync/bootstrap", bytes.NewReader(body))
	if err != nil {
		return res, err
	}
	if resp.StatusCode != http.StatusCreated {
		return res, apiError(resp)
	}
	defer resp.Body.Close()
	if err := decodeJSONBounded(resp.Body, syncSmallResponseLimit, &res); err != nil {
		return res, err
	}
	return res, nil
}

// DownloadBaseline streams the clean baseline snapshot to destPath and
// verifies it against X-Snapshot-SHA256. The stream is bounded by
// X-Snapshot-Size when present (absolute cap otherwise) and has a total
// deadline so a hung/malicious server cannot fill the disk or block forever.
func (c *Client) DownloadBaseline(ctx context.Context, projectID, destPath string) (string, int64, error) {
	ctx, cancel := withSyncTimeout(ctx, syncDownloadTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodGet,
		"/api/v1/projects/"+url.PathEscape(projectID)+"/sync/baseline", nil)
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", 0, apiError(resp)
	}
	defer resp.Body.Close()
	expected := resp.Header.Get("X-Snapshot-SHA256")
	if expected == "" {
		return "", 0, errors.New("baseline response missing X-Snapshot-SHA256")
	}
	sizeLimit, haveSize, serr := downloadSizeLimit(resp.Header.Get("X-Snapshot-Size"), resp.ContentLength)
	if serr != nil {
		return "", 0, serr
	}
	var epoch int64
	if es := resp.Header.Get("X-Baseline-Epoch"); es != "" {
		if n, perr := strconv.ParseInt(es, 10, 64); perr == nil {
			epoch = n
		}
	}
	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, sizeLimit+1))
	syncErr := f.Sync()
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return "", 0, copyErr
	}
	if written > sizeLimit {
		_ = os.Remove(destPath)
		return "", 0, fmt.Errorf("baseline download exceeds expected size %d", sizeLimit)
	}
	if haveSize && written != sizeLimit {
		_ = os.Remove(destPath)
		return "", 0, fmt.Errorf("baseline download size mismatch: got %d want %d", written, sizeLimit)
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
		return "", 0, fmt.Errorf("baseline sha256 mismatch: got %s want %s", sum, expected)
	}
	return sum, epoch, nil
}
