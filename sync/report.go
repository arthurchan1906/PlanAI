package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

// ServerIdentity mirrors GET /device/v1/identity on aipmc-server.
type ServerIdentity struct {
	ProtocolVersion    int    `json:"protocol_version"`
	ServerID           string `json:"server_id"`
	InstanceGeneration int64  `json:"instance_generation"`
}

// Identity fetches the server's stable identity (used by daemon heartbeat
// reports and future pairing/instance checks).
func (c *Client) Identity(ctx context.Context) (ServerIdentity, error) {
	var id ServerIdentity
	ctx, cancel := withSyncTimeout(ctx, syncJSONTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodGet, "/device/v1/identity", nil)
	if err != nil {
		return id, err
	}
	if resp.StatusCode != http.StatusOK {
		return id, apiError(resp)
	}
	defer resp.Body.Close()
	if err := decodeJSONBounded(resp.Body, syncSmallResponseLimit, &id); err != nil {
		return id, err
	}
	return id, nil
}

// DeviceReport is the advisory heartbeat payload for
// POST /api/v1/projects/{id}/sync/report. The server stamps received_at.
type DeviceReport struct {
	InstanceGeneration int64  `json:"instance_generation"`
	BaselineEpoch      int64  `json:"baseline_epoch"`
	Cursor             int64  `json:"cursor"`
	OutboxCount        int64  `json:"outbox_count"`
	ConflictCount      int64  `json:"conflict_count"`
	LastSuccessAt      string `json:"last_success_at"`
	ErrorClass         string `json:"error_class"`
	ClientVersion      string `json:"client_version"`
}

// Report submits a project heartbeat to aipmc-server and returns the server
// receive time.
func (c *Client) Report(ctx context.Context, projectID string, rep DeviceReport) (string, error) {
	body, err := json.Marshal(rep)
	if err != nil {
		return "", err
	}
	ctx, cancel := withSyncTimeout(ctx, syncJSONTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodPost, "/api/v1/projects/"+url.PathEscape(projectID)+"/sync/report", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", apiError(resp)
	}
	defer resp.Body.Close()
	var out struct {
		OK         bool   `json:"ok"`
		ReceivedAt string `json:"received_at"`
	}
	if err := decodeJSONBounded(resp.Body, syncSmallResponseLimit, &out); err != nil {
		return "", err
	}
	return out.ReceivedAt, nil
}

// ServerModel mirrors one non-sensitive entry from GET /device/v1/models.
type ServerModel struct {
	ID            string   `json:"id"`
	DisplayName   string   `json:"display_name,omitempty"`
	Capabilities  []string `json:"capabilities,omitempty"`
	ContextWindow int      `json:"context_window,omitempty"`
	VisibleTo     []string `json:"visible_to,omitempty"`
	Priority      int      `json:"priority,omitempty"`
}

// ModelCatalog mirrors GET /device/v1/models on aipmc-server.
type ModelCatalog struct {
	CatalogVersion string        `json:"catalog_version"`
	Models         []ServerModel `json:"models"`
}

// Models fetches the server-issued model catalog authorized for this device.
func (c *Client) Models(ctx context.Context) (ModelCatalog, error) {
	var cat ModelCatalog
	ctx, cancel := withSyncTimeout(ctx, syncJSONTimeout)
	defer cancel()
	resp, err := c.do(ctx, http.MethodGet, "/device/v1/models", nil)
	if err != nil {
		return cat, err
	}
	if resp.StatusCode != http.StatusOK {
		return cat, apiError(resp)
	}
	defer resp.Body.Close()
	if err := decodeJSONBounded(resp.Body, syncSmallResponseLimit, &cat); err != nil {
		return cat, err
	}
	return cat, nil
}

// InvokeModel sends an OpenAI-compatible request through the server-managed
// model gateway (POST /device/v1/models/{id}/invoke). Caller owns the returned
// response body (may be SSE stream).
func (c *Client) InvokeModel(ctx context.Context, projectID, modelID string, body []byte, requestID, agent string) (*http.Response, error) {
	if err := ValidateServerURL(c.BaseURL); err != nil {
		return nil, fmt.Errorf("sync server URL: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+"/device/v1/models/"+url.PathEscape(modelID)+"/invoke", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.bearerToken())
	c.setExpectedInstanceHeaders(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Aipmc-Project-Id", projectID)
	if requestID != "" {
		req.Header.Set("X-Request-Id", requestID)
	}
	if agent != "" {
		req.Header.Set("X-Aipmc-Agent", agent)
	}
	return c.httpClient().Do(req)
}
