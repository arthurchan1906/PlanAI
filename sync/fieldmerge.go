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
	return field3MergeTable("", base, local, remote, cols)
}

func field3MergeTable(table string, base, local, remote map[string]any, cols []string) (string, []string, error) {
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
		default:
			// Both sides changed this column to different values.
			if table == "commits" {
				switch c {
				case "review_status":
					if contradictoryReviewStatus(l, r) {
						// approved vs rejected is a real disagreement that must
						// not auto-resolve to "approved" (would bypass the
						// review/done gate); surface it as a field conflict.
						conflicts = append(conflicts, c)
						merged[c] = l
					} else {
						merged[c] = strictestReviewStatus(l, r)
					}
					continue
				case "test_status":
					if contradictoryTestStatus(l, r) {
						conflicts = append(conflicts, c)
						merged[c] = l
					} else {
						merged[c] = strictestTestStatus(l, r)
					}
					continue
				case "task_id":
					// commits.task_id is legacy display-only metadata now that
					// commit_tasks is authoritative; both-changed must not block
					// sync. Prefer a non-empty value deterministically.
					if asString(l) == "" {
						merged[c] = r
					} else {
						merged[c] = l
					}
					continue
				}
			}
			switch c {
			case "updated_at":
				merged[c] = laterString(l, r)
			case "created_at":
				merged[c] = earlierNonEmpty(l, r)
			default:
				conflicts = append(conflicts, c)
				merged[c] = l
			}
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
// accepting bad data. Note: the done-gate is not re-run during merge (commit
// links/review state can arrive in a different change); a merged status=done
// still comes from one side's explicit edit.
func validateMergedRow(table string, merged map[string]any) []string {
	return validateMergedRowWithBase(table, merged, nil)
}

// validateMergedRowWithBase is validateMergedRow with the common-ancestor row
// available. A task whose priority already had a legacy non-P0/P1/P2 value in
// the base row may keep that value unchanged (so unrelated conflicts remain
// resolvable); introducing a new invalid priority is still rejected.
func validateMergedRowWithBase(table string, merged, base map[string]any) []string {
	var bad []string
	if table == "commits" {
		if strings.TrimSpace(asString(merged["id"])) == "" {
			bad = append(bad, "id")
		}
		h := asString(merged["commit_hash"])
		if len(h) != 40 && len(h) != 64 {
			bad = append(bad, "commit_hash")
		} else {
			for i := 0; i < len(h); i++ {
				if !((h[i] >= '0' && h[i] <= '9') || (h[i] >= 'a' && h[i] <= 'f')) {
					bad = append(bad, "commit_hash")
					break
				}
			}
		}
		sort.Strings(bad)
		return bad
	}
	if table != "tasks" {
		return nil
	}
	if strings.TrimSpace(asString(merged["title"])) == "" {
		bad = append(bad, "title")
	}
	pri := asString(merged["priority"])
	switch pri {
	case "P0", "P1", "P2":
	default:
		legacyUnchanged := false
		if base != nil {
			if bv, ok := base["priority"]; ok && asString(bv) == pri {
				legacyUnchanged = true
			}
		}
		if !legacyUnchanged {
			bad = append(bad, "priority")
		}
	}
	if strings.TrimSpace(asString(merged["status"])) == "" {
		bad = append(bad, "status")
	}
	sort.Strings(bad)
	return bad
}

func strictestReviewStatus(a, b any) any {
	if commitReviewRank(asString(b)) > commitReviewRank(asString(a)) {
		return b
	}
	return a
}

// contradictoryReviewStatus reports whether two review outcomes directly
// contradict each other (approved vs rejected). Such a pair must become a
// manual conflict instead of auto-picking the pass-like value.
func contradictoryReviewStatus(a, b any) bool {
	sa, sb := strings.ToLower(strings.TrimSpace(asString(a))), strings.ToLower(strings.TrimSpace(asString(b)))
	return (sa == "approved" && sb == "rejected") || (sa == "rejected" && sb == "approved")
}

// contradictoryTestStatus reports whether two test outcomes directly
// contradict each other (passed vs failed).
func contradictoryTestStatus(a, b any) bool {
	sa, sb := strings.ToLower(strings.TrimSpace(asString(a))), strings.ToLower(strings.TrimSpace(asString(b)))
	return (sa == "passed" && sb == "failed") || (sa == "failed" && sb == "passed")
}

func strictestTestStatus(a, b any) any {
	if commitTestRank(asString(b)) > commitTestRank(asString(a)) {
		return b
	}
	return a
}

func commitReviewRank(s string) int {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "approved":
		return 4
	case "pending":
		return 3
	case "rejected":
		return 2
	case "auto":
		// Hook default. It is eligible for done-gate only when no explicit
		// pending/rejected review exists; both-changed merges prefer explicit
		// review states over auto.
		return 1
	default:
		return 0
	}
}

func commitTestRank(s string) int {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "passed":
		return 3
	case "failed":
		return 2
	case "auto":
		return 1
	default:
		return 0
	}
}

func jsonPayloadsEqual(a, b string) bool {
	var av, bv any
	if json.Unmarshal([]byte(a), &av) != nil || json.Unmarshal([]byte(b), &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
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
