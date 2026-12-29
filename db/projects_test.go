package db

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AIPMC_LOG", "off")
	return home
}

// TestSaveProjectPartialUpdatePreservesExistingFields 锁定合并语义：
// api/config.go 写回 projects.json 时不带 last_opened_at，不能用零值覆盖已有记录。
func TestSaveProjectPartialUpdatePreservesExistingFields(t *testing.T) {
	home := isolateHome(t)
	proj := filepath.Join(home, "projA")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	if err := SaveProject(ProjectEntry{
		Path:         proj,
		Name:         "projA",
		WebPort:      8720,
		ProxyPort:    19530,
		LastOpenedAt: "2026-12-15T01:02:03Z",
	}); err != nil {
		t.Fatal(err)
	}
	// 类似 api/config.go：只更新 web_port，Name/LastOpenedAt 留空。
	if err := SaveProject(ProjectEntry{Path: proj, WebPort: 8721}); err != nil {
		t.Fatal(err)
	}
	got := LoadProjects()[proj]
	if got.WebPort != 8721 {
		t.Fatalf("WebPort = %d, want 8721", got.WebPort)
	}
	if got.Name != "projA" {
		t.Fatalf("Name = %q, want projA (empty field must not overwrite)", got.Name)
	}
	if got.LastOpenedAt != "2026-12-15T01:02:03Z" {
		t.Fatalf("LastOpenedAt = %q, want preserved", got.LastOpenedAt)
	}
	if got.ProxyPort != 19530 {
		t.Fatalf("ProxyPort = %d, want preserved 19530", got.ProxyPort)
	}
}

func TestEnsureProjectIDStableAndPreserved(t *testing.T) {
	home := isolateHome(t)
	proj := filepath.Join(home, "projA")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	id1, err := EnsureProjectID(proj)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(id1, "prj_") || len(id1) != len("prj_")+16 {
		t.Fatalf("unexpected project id %q", id1)
	}
	id2, err := EnsureProjectID(proj)
	if err != nil || id2 != id1 {
		t.Fatalf("project id not stable: %q vs %q (%v)", id1, id2, err)
	}
	// Partial updates (api/config.go style) must not wipe project_id.
	if err := SaveProject(ProjectEntry{Path: proj, WebPort: 9001}); err != nil {
		t.Fatal(err)
	}
	got := LoadProjects()[proj]
	if got.ProjectID != id1 {
		t.Fatalf("SaveProject wiped project_id: %q", got.ProjectID)
	}
	if got.WebPort != 9001 {
		t.Fatalf("WebPort = %d, want 9001", got.WebPort)
	}
	other, err := EnsureProjectID(filepath.Join(home, "projB"))
	if err != nil || other == id1 {
		t.Fatalf("different project reused project id: %q (%v)", other, err)
	}
}

func TestSaveProjectAutoAssignsProjectID(t *testing.T) {
	home := isolateHome(t)
	proj := filepath.Join(home, "projAuto")
	if err := SaveProject(ProjectEntry{Path: proj, Name: "projAuto", WebPort: 8720}); err != nil {
		t.Fatal(err)
	}
	first := LoadProjects()[proj].ProjectID
	if !strings.HasPrefix(first, "prj_") || len(first) != len("prj_")+16 {
		t.Fatalf("SaveProject did not auto-assign project_id: %q", first)
	}
	if err := SaveProject(ProjectEntry{Path: proj, WebPort: 8721}); err != nil {
		t.Fatal(err)
	}
	if got := LoadProjects()[proj].ProjectID; got != first {
		t.Fatalf("project_id changed on partial save: %q -> %q", first, got)
	}
}

func TestBackfillProjectIDs(t *testing.T) {
	home := isolateHome(t)
	proj := filepath.Join(home, "legacy")
	legacy := map[string]map[string]any{
		proj: {"path": proj, "name": "legacy", "web_port": 8720, "proxy_port": 19530, "last_opened_at": ""},
	}
	b, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".aipmc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".aipmc", "projects.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	n, err := BackfillProjectIDs()
	if err != nil || n != 1 {
		t.Fatalf("backfill = %d, %v", n, err)
	}
	if id := LoadProjects()[proj].ProjectID; !strings.HasPrefix(id, "prj_") {
		t.Fatalf("legacy entry not backfilled: %q", id)
	}
	if n, err := BackfillProjectIDs(); err != nil || n != 0 {
		t.Fatalf("second backfill = %d, %v", n, err)
	}
}

func TestSetProjectIDExplicitBinding(t *testing.T) {
	home := isolateHome(t)
	proj := filepath.Join(home, "projBind")
	if err := SetProjectID(proj, "prj_master0000000001"); err != nil {
		t.Fatal(err)
	}
	if got := LoadProjects()[proj].ProjectID; got != "prj_master0000000001" {
		t.Fatalf("bound project_id = %q", got)
	}
	if err := SetProjectID(proj, "  "); err == nil {
		t.Fatal("blank project_id must be rejected")
	}
}

// TestSaveProjectConcurrentPreservesAllEntries 锁定跨进程文件锁 + 读改写：
// 多个 worker serve 并发启动注册时不能丢条目。
func TestSaveProjectConcurrentPreservesAllEntries(t *testing.T) {
	home := isolateHome(t)
	const n = 12
	var wg sync.WaitGroup
	paths := make([]string, n)
	for i := 0; i < n; i++ {
		p := filepath.Join(home, fmt.Sprintf("proj-%02d", i))
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
		paths[i] = p
		wg.Add(1)
		go func(i int, p string) {
			defer wg.Done()
			err := SaveProject(ProjectEntry{
				Path:         p,
				Name:         filepath.Base(p),
				WebPort:      8720 + i,
				LastOpenedAt: fmt.Sprintf("2026-12-15T00:00:%02dZ", i),
			})
			if err != nil {
				t.Errorf("SaveProject(%s): %v", p, err)
			}
		}(i, p)
	}
	wg.Wait()
	got := LoadProjects()
	if len(got) != n {
		t.Fatalf("registry has %d entries after concurrent saves, want %d", len(got), n)
	}
	for _, p := range paths {
		if _, ok := got[p]; !ok {
			t.Fatalf("entry %s lost", p)
		}
	}
}

// TestSaveProjectIgnoresLeftoverLockFile: 进程崩溃遗留的锁文件不应阻塞后续写入
// （系统级文件锁随进程退出自动释放）。
func TestSaveProjectIgnoresLeftoverLockFile(t *testing.T) {
	home := isolateHome(t)
	lock := filepath.Join(home, ".aipmc", "projects.json.lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte("999999\n"), 0644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(home, "projA")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- SaveProject(ProjectEntry{Path: proj, Name: "projA", WebPort: 8720})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("SaveProject returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SaveProject blocked on stale lock")
	}
	if _, ok := LoadProjects()[proj]; !ok {
		t.Fatal("entry not saved after stale lock recovery")
	}
}

// TestLoadCleanProjectsReadsEvenWhenLockUnavailable: 注册表锁不可用时不能返回
// 空列表（否则前端会把已选项目误判为已删除并切回主项目），应回退只读加载。
func TestLoadCleanProjectsReadsEvenWhenLockUnavailable(t *testing.T) {
	home := isolateHome(t)
	proj := filepath.Join(home, "proj")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	if err := SaveProject(ProjectEntry{Path: proj, Name: "proj", WebPort: 8720}); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(home, ".aipmc", "projects.json.lock")
	if err := os.Remove(lockPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Mkdir(lockPath, 0755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	list := LoadCleanProjects()
	if time.Since(start) > 2*time.Second {
		t.Fatalf("LoadCleanProjects blocked %s on unavailable lock", time.Since(start))
	}
	if len(list) != 1 || list[0].Path != proj {
		t.Fatalf("LoadCleanProjects = %+v, want entry for %s (read-only fallback)", list, proj)
	}
}
