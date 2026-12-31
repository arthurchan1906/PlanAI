package api

import (
	"testing"

	pmdb "aipmc/db"
)

// TestBuildAgentCmd_DirUsesProjectPath verifies the launched agent's working
// directory comes from the web server's project path, not the process cwd.
func TestBuildAgentCmd_DirUsesProjectPath(t *testing.T) {
	rt := pmdb.AgentRuntime{
		Model:           "deepseek-v4-pro",
		ReasoningEffort: "medium",
		ExtraEnv:        map[string]string{"FOO": "bar"},
	}
	proxyURL := "http://127.0.0.1:19530"
	projectDir := "/tmp/proj-under-test"

	for _, agent := range []string{"claude", "claude-code", "codex", "openai-codex", "gemini", "gemini-cli", "opencode"} {
		cmd, _, err := buildAgentCmd(agent, proxyURL, rt, projectDir)
		if err != nil {
			t.Fatalf("%s: buildAgentCmd error: %v", agent, err)
		}
		if cmd.Dir != projectDir {
			t.Errorf("%s: cmd.Dir = %q, want %q", agent, cmd.Dir, projectDir)
		}
	}
}

// Agent processes must not inherit long-term provider/device credentials from
// ExtraEnv. They should authenticate through the local proxy instead.
func TestAgentLaunchEnvSkipsSensitiveValues(t *testing.T) {
	out := agentSafeEnvOverrides(map[string]string{
		"SAFE_FLAG":         "1",
		"OPENAI_API_KEY":    "sk-secret",
		"MY_TOKEN":          "cred://env:global:MY_TOKEN",
		"CUSTOM_CREDENTIAL": "cred://opaque",
	})
	got := map[string]bool{}
	for _, item := range out {
		got[item] = true
	}
	if !got["SAFE_FLAG=1"] {
		t.Fatalf("safe env missing: %v", out)
	}
	for _, forbidden := range []string{
		"OPENAI_API_KEY=sk-secret",
		"MY_TOKEN=cred://env:global:MY_TOKEN",
		"CUSTOM_CREDENTIAL=cred://opaque",
	} {
		if got[forbidden] {
			t.Fatalf("sensitive env leaked to agent: %v", out)
		}
	}
	if len(out) != 1 {
		t.Fatalf("safe env output = %v, want only SAFE_FLAG", out)
	}
}

// TestBuildAgentCmd_EmptyProjectDir falls back is caller's job — the helper
// must not panic and still set Dir when a value is provided.
func TestBuildAgentCmd_NoPanic(t *testing.T) {
	rt := pmdb.AgentRuntime{Model: "m", ReasoningEffort: "low"}
	for _, agent := range []string{"claude", "codex", "gemini", "opencode"} {
		if _, _, err := buildAgentCmd(agent, "http://127.0.0.1:19530", rt, ""); err != nil {
			t.Fatalf("%s: unexpected error: %v", agent, err)
		}
	}
}
