package session

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestExtractSessionTextRetainsLateCorrection(t *testing.T) {
	got := extractSessionText([]map[string]any{
		{"role": "user", "content": "原始目标" + strings.Repeat("详细背景", 2000)},
		{"role": "user", "content": "最终纠正：仅处理磁盘名"},
	})
	if len(got) > maxExtractedBytes || !utf8.ValidString(got) || !strings.Contains(got, "原始目标") || !strings.Contains(got, "最终纠正：仅处理磁盘名") {
		t.Fatalf("invalid excerpt (%d bytes), tail %q", len(got), got[max(0, len(got)-90):])
	}
}
