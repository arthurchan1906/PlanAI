package main

import (
	"testing"

	syncpkg "aipmc/sync"
)

func TestResolveBindFlags(t *testing.T) {
	cfg := syncpkg.Config{ServerURL: "http://cfg", ProjectID: "prj_cfg", Token: "tok_cfg"}
	// 全空 → 用 cfg 三者
	s, tok, p := resolveBindFlags(cfg, "", "", "")
	if s != "http://cfg" || tok != "tok_cfg" || p != "prj_cfg" {
		t.Fatalf("got %q %q %q", s, tok, p)
	}
	// 显式 flag 优先
	s, tok, p = resolveBindFlags(cfg, "http://flag", "tok_flag", "prj_flag")
	if s != "http://flag" || tok != "tok_flag" || p != "prj_flag" {
		t.Fatalf("got %q %q %q", s, tok, p)
	}
	// env token 优先于 cfg.Token（ResolveToken 语义）
	t.Setenv("AIPMC_SYNC_TOKEN", "tok_env")
	_, tok, _ = resolveBindFlags(cfg, "", "", "")
	if tok != "tok_env" {
		t.Fatalf("token = %q", tok)
	}
}
