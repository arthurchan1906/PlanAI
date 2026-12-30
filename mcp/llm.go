package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	pmdb "aipmc/db"
	"aipmc/u"
)

// Use the web process so the call uses the active, unlocked credential profile.
func handleCallLLM(args map[string]interface{}) mcpToolResult {
	fail := func(message string) mcpToolResult {
		return mcpToolResult{IsError: true, Content: []mcpContent{{Type: "text", Text: message}}}
	}
	prompt, _ := args["prompt"].(string)
	if len(args) != 1 || strings.TrimSpace(prompt) == "" {
		return fail("expected a single non-empty string field named prompt")
	}
	port := pmdb.LoadConfig().WebPort
	if dir, err := pmdb.RuntimeDir(); err == nil {
		if entry := pmdb.LoadProjects()[filepath.Dir(dir)]; entry.WebPort > 0 {
			port = entry.WebPort
		}
	}
	if port == 0 {
		port = 8720
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/pmai/llm", port)
	payload, _ := json.Marshal(map[string]string{"prompt": prompt})
	client := u.NewModelHTTPClient(11 * time.Minute)
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Post(url, "application/json", bytes.NewReader(payload))
	if err != nil {
		return fail(fmt.Sprintf("AIPM Web request failed: %v", err))
	}
	defer resp.Body.Close()
	var body struct {
		Response *string `json:"response"`
		Error    string  `json:"error"`
	}
	err = json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != http.StatusOK {
		return fail(strings.TrimSpace(fmt.Sprintf("AIPM Web HTTP %d %s", resp.StatusCode, body.Error)))
	}
	if err != nil || body.Response == nil {
		return fail("invalid response from AIPM Web /pmai/llm")
	}
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: *body.Response}}}
}
