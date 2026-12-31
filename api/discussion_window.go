package api

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const defaultDiscussionSearchDays = 30

// discussionSearchSince resolves the /pmai/discussions time window.
//
//   - since=all (or days=all)   → no lower bound (explicit full history)
//   - since=<timestamp string>  → that lower bound verbatim
//   - days=N (1..3650)          → now minus N days
//   - neither                   → now minus 30 days (same default as MCP
//     keyword search, so the web list does not silently full-scan history)
func discussionSearchSince(since, days string, now time.Time) (string, error) {
	since = strings.TrimSpace(since)
	days = strings.TrimSpace(days)
	if strings.EqualFold(since, "all") || strings.EqualFold(days, "all") {
		return "", nil
	}
	if since != "" {
		return since, nil
	}
	n := defaultDiscussionSearchDays
	if days != "" {
		v, err := strconv.Atoi(days)
		if err != nil || v < 1 || v > 3650 {
			return "", fmt.Errorf("invalid days %q: want 1..3650 or all", days)
		}
		n = v
	}
	return now.AddDate(0, 0, -n).Format("2006-01-02T15:04:05"), nil
}
