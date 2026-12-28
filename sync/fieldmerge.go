package sync

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// field3Merge performs the column-level three-way merge for a field3 table
// (M2-DESIGN §6.2):
//   - base is the common ancestor row (revisions.base_json);
//   - local is the pending local row snapshot (outbox payload);
//   - remote is the server's current row.
//
// Per column: same value → merge; only one side changed → take the changed
// side; both changed to different values → field conflict. Metadata columns
// are not conflict sources: updated_at takes the later timestamp, created_at
// prefers a non-empty value (then the earlier timestamp).
//
// It returns the merged full-row JSON object (all columns) and the sorted list
// of conflicting columns (empty when the merge is automatic).
func field3Merge(base, local, remote map[string]any, cols []string) (string, []string, error) {
	merged := make(map[string]any, len(cols))
	var conflicts []string
	for _, c := range cols {
		b, l, r := base[c], local[c], remote[c]
		switch {
		case reflect.DeepEqual(l, r):
			merged[c] = l
		case reflect.DeepEqual(l, b):
			merged[c] = r // only remote changed
		case reflect.DeepEqual(r, b):
			merged[c] = l // only local changed
		case c == "updated_at":
			merged[c] = laterString(l, r)
		case c == "created_at":
			merged[c] = earlierNonEmpty(l, r)
		default:
			conflicts = append(conflicts, c)
			merged[c] = l
		}
	}
	sort.Strings(conflicts)
	out, err := json.Marshal(merged)
	if err != nil {
		return "", nil, fmt.Errorf("field3 merge encode: %w", err)
	}
	return string(out), conflicts, nil
}

// validateMergedRow re-checks lightweight business constraints on an
// automatically merged row (Claude 17:05 #5). Violations are reported as
// field conflicts so the user resolves them explicitly instead of silently
// accepting bad data. Note: the done-gate cannot be re-run during merge
// because commits are not synced in M2; a merged status=done always comes from
// one side's own explicit edit.
func validateMergedRow(table string, merged map[string]any) []string {
	var bad []string
	if table != "tasks" {
		return nil
	}
	if strings.TrimSpace(asString(merged["title"])) == "" {
		bad = append(bad, "title")
	}
	switch asString(merged["priority"]) {
	case "P0", "P1", "P2":
	default:
		bad = append(bad, "priority")
	}
	if strings.TrimSpace(asString(merged["status"])) == "" {
		bad = append(bad, "status")
	}
	sort.Strings(bad)
	return bad
}

func parseJSONObject(s string) (map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf("parse row json: %w", err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// laterString returns the later of two ISO-8601 timestamps (or the non-empty
// one when only one side has a value).
func laterString(a, b any) any {
	as, bs := asString(a), asString(b)
	if as == "" {
		return bs
	}
	if bs == "" || as >= bs {
		return as
	}
	return bs
}

// earlierNonEmpty prefers a non-empty value, then the earlier timestamp.
func earlierNonEmpty(a, b any) any {
	as, bs := asString(a), asString(b)
	if as == "" {
		return bs
	}
	if bs == "" || as <= bs {
		return as
	}
	return bs
}
