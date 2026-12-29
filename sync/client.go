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
	Error          string  `json:"error"`
	Reason         string  `json:"reason"`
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
}

func NewClient(baseURL, token string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Token: token, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// NewDynamicClient builds a Client whose bearer token is re-resolved from the
// project's sync config / AIPMC_SYNC_TOKEN / unlocked credential store on
// every request, so token rotation needs no worker restart.
func NewDynamicClient(serverURL, projectRoot string) *Client {
	c := NewClient(serverURL, "")
	c.TokenFn = func() string {
		cfg, err := LoadConfig(projectRoot)
		if err != nil {
			return ""
		}
		return ResolveToken(cfg)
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
	return http.DefaultClient
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	return c.doContentType(ctx, method, path, body, "application/json")
}

func (c *Client) doContentType(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.bearerToken())
	if body != nil && contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return c.httpClient().Do(req)
}

// APIError is a non-2xx response from aipmc-server.
type APIError struct {
	StatusCode    int
	Message       string
	BaselineSeq   int64
	BaselineEpoch int64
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
		Error         string `json:"error"`
		BaselineSeq   int64  `json:"baseline_seq"`
		BaselineEpoch int64  `json:"baseline_epoch"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return &APIError{StatusCode: resp.StatusCode, Message: e.Error, BaselineSeq: e.BaselineSeq, BaselineEpoch: e.BaselineEpoch}
	}
	return &APIError{StatusCode: resp.StatusCode}
}

func (c *Client) Status(ctx context.Context, projectID string) (RemoteStatus, error) {
	var st RemoteStatus
	resp, err := c.do(ctx, http.MethodGet, "/api/v1/projects/"+url.PathEscape(projectID)+"/sync/status", nil)
	if err != nil {
		return st, err
	}
	if resp.StatusCode != http.StatusOK {
		return st, apiError(resp)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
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
	resp, err := c.postJSON(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/sync/push", body)
	if err != nil {
		return res, err
	}
	if resp.StatusCode != http.StatusOK {
		return res, apiError(resp)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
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
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return res, err
	}
	if resp.StatusCode != http.StatusOK {
		return res, apiError(resp)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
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
			fw, err := mw.CreateFormFile("file", meta.SnapshotID+".db")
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
		"/api/v1/projects/"+url.PathEscape(projectID)+"/snapshots", pr, mw.FormDataContentType())
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusCreated {
		return apiError(resp)
	}
	_ = resp.Body.Close()
	return nil
}

// Bootstrap asks the server to turn an uploaded snapshot into the baseline.
func (c *Client) Bootstrap(ctx context.Context, projectID, snapshotID string) (BootstrapResult, error) {
	var res BootstrapResult
	body, err := json.Marshal(map[string]string{"snapshot_id": snapshotID})
	if err != nil {
		return res, err
	}
	resp, err := c.do(ctx, http.MethodPost,
		"/api/v1/projects/"+url.PathEscape(projectID)+"/sync/bootstrap", bytes.NewReader(body))
	if err != nil {
		return res, err
	}
	if resp.StatusCode != http.StatusCreated {
		return res, apiError(resp)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return res, err
	}
	return res, nil
}

// DownloadBaseline streams the clean baseline snapshot to destPath and
// verifies it against X-Snapshot-SHA256.
func (c *Client) DownloadBaseline(ctx context.Context, projectID, destPath string) (string, int64, error) {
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
	_, copyErr := io.Copy(io.MultiWriter(f, h), resp.Body)
	syncErr := f.Sync()
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return "", 0, copyErr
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
