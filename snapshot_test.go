package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// deltaMark 必须按数值比较而非字符串——"9.1%" 与 "42.4%" 字符串比较会误判
// （"9" > "4"），这是修复过的真实缺陷。
func TestSnapshotDeltaMarkNumericCompare(t *testing.T) {
	cases := []struct {
		before, after float64
		upGood        bool
		want          string
	}{
		{0.091, 0.424, true, "✅ 改善"}, // 9.1% → 42.4%，字符串比较会误判为恶化
		{0.424, 0.091, true, "❌ 恶化"},
		{7, 1, false, "✅ 改善"}, // action_items 越小越好
		{0.391566, 0.391566, true, "⚪ 未变"},
	}
	for _, c := range cases {
		if got := deltaMark(c.before, c.after, c.upGood); got != c.want {
			t.Errorf("deltaMark(%v,%v,upGood=%v) = %q, want %q", c.before, c.after, c.upGood, got, c.want)
		}
	}
}

func TestSnapshotP95(t *testing.T) {
	if got := p95([]float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20}); got != 19 {
		t.Errorf("p95(1..20) = %v, want 19", got)
	}
	if got := p95(nil); got != 0 {
		t.Errorf("p95(nil) = %v, want 0", got)
	}
}

func TestParseSnapshotTime(t *testing.T) {
	if _, err := parseSnapshotTime("2026-08-27T00:00:00"); err != nil {
		t.Errorf("ISO 时间解析失败: %v", err)
	}
	if _, err := parseSnapshotTime("2026-08-27"); err != nil {
		t.Errorf("日期解析失败: %v", err)
	}
	if _, err := parseSnapshotTime("垃圾输入"); err == nil {
		t.Error("非法输入应报错")
	}
}

// consumptionTotalRate 空 map / 零 token 不应除零。
func TestSnapshotConsumptionTotalRateZero(t *testing.T) {
	if got := consumptionTotalRate(&snapshotDoc{}); got != 0 {
		t.Errorf("空快照 consumptionTotalRate = %v, want 0", got)
	}
}

func TestSnapshotCacheExcludesUnknown(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".aipmc", "logs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	lines := `[2026-12-16 11:21:45] [LLM] agent=codex in_tok=100 out_tok=3 cache_hit=90
[2026-12-16 11:21:46] [LLM] agent=codex in_tok=200 out_tok=3
[2026-12-16 11:21:47] [LLM] agent=codex in_tok=50 out_tok=3 cache_hit=0
[2026-12-16 11:21:48] [LLM] agent=claude in_tok=150 out_tok=3
`
	if err := os.WriteFile(filepath.Join(dir, "aipmc.log"), []byte(lines), 0600); err != nil {
		t.Fatal(err)
	}
	got, coverage := snapshotConsumption(time.Time{}, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	if coverage != .5 || got["codex"].CacheHitRate != .6 || got["codex"].InTok != 350 || *got["claude"].CacheInput != 0 {
		t.Fatalf("%v coverage=%f", got, coverage)
	}
}
