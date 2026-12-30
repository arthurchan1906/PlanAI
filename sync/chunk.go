package sync

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

const (
	// pushChunkThreshold: op payloads larger than this are uploaded through
	// the chunk endpoint (split into pushChunkSize fragments).
	pushChunkThreshold = 512 << 10
	pushChunkSize      = 256 << 10
)

// maxChunkedPayload mirrors the server's PushChunkMaxTotal (64 MiB). A row
// above this limit is rejected up front and paused as an err- conflict instead
// of being retried forever. Variable so tests can exercise the limit cheaply.
var maxChunkedPayload = 64 << 20

// PushChunkRequest is one fragment of a large op payload.
type PushChunkRequest struct {
	ChunkID     string
	Index       int
	Total       int
	Table       string
	Key         string
	Op          string
	BaseVersion int64
	TxnID       string
	Data        string // base64 raw payload bytes
}

// PushChunk uploads one chunk to /api/v1/projects/{id}/sync/chunk. The final
// chunk returns the normal PushResult for the reassembled op.
func (c *Client) PushChunk(ctx context.Context, projectID string, schemaVersion int, epoch int64, req PushChunkRequest) (PushResult, error) {
	var res PushResult
	body, err := json.Marshal(map[string]any{
		"schema_version": schemaVersion,
		"baseline_epoch": epoch,
		"chunk_id":       req.ChunkID,
		"index":          req.Index,
		"total":          req.Total,
		"table":          req.Table,
		"key":            req.Key,
		"op":             req.Op,
		"base_version":   req.BaseVersion,
		"txn_id":         req.TxnID,
		"data":           req.Data,
	})
	if err != nil {
		return res, err
	}
	ctx, cancel := withSyncTimeout(ctx, syncJSONTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodPost, "/api/v1/projects/"+url.PathEscape(projectID)+"/sync/chunk", bytes.NewReader(body))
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

// PullChunk downloads one chunk of a large change payload and returns the
// decoded bytes plus the server-reported chunk total.
func (c *Client) PullChunk(ctx context.Context, projectID string, seq int64, index int, epoch int64) ([]byte, int, error) {
	path := fmt.Sprintf("/api/v1/projects/%s/sync/chunk?seq=%d&index=%d&epoch=%d",
		url.PathEscape(projectID), seq, index, epoch)
	ctx, cancel := withSyncTimeout(ctx, syncJSONTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, apiError(resp)
	}
	defer resp.Body.Close()
	var out struct {
		Index int    `json:"index"`
		Total int    `json:"total"`
		Data  string `json:"data"`
	}
	if err := decodeJSONBounded(resp.Body, syncChunkResponseLimit, &out); err != nil {
		return nil, 0, err
	}
	raw, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return nil, 0, err
	}
	return raw, out.Total, nil
}

// CurrentChunk downloads one chunk of a conflict current payload that was
// omitted from a push response (current_payload_omitted).
func (c *Client) CurrentChunk(ctx context.Context, projectID, table, key string, version, epoch int64, index int) ([]byte, int, error) {
	path := fmt.Sprintf("/api/v1/projects/%s/sync/current-chunk?table=%s&key=%s&version=%d&epoch=%d&index=%d",
		url.PathEscape(projectID), url.QueryEscape(table), url.QueryEscape(key), version, epoch, index)
	ctx, cancel := withSyncTimeout(ctx, syncJSONTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, apiError(resp)
	}
	defer resp.Body.Close()
	var out struct {
		Index int    `json:"index"`
		Total int    `json:"total"`
		Data  string `json:"data"`
	}
	if err := decodeJSONBounded(resp.Body, syncChunkResponseLimit, &out); err != nil {
		return nil, 0, err
	}
	raw, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return nil, 0, err
	}
	return raw, out.Total, nil
}
