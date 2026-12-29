package u

import "strings"

// IsSensitiveEnvName reports whether an environment variable name is likely to
// hold a secret that must not be inherited by child processes (proxy, gateway
// workers, agents). Used by StripSensitiveEnv.
func IsSensitiveEnvName(name string) bool {
	u := strings.ToUpper(strings.TrimSpace(name))
	if u == "" {
		return false
	}
	switch u {
	case "AI_API_KEY", "AIPMC_MASTER_PASSWORD", "AIPMC_MASTER_PASSWORD_FD",
		"AIPMC_SYNC_TOKEN", "AIPMC_SERVER_TOKEN", "AIPMC_SERVER_TOKENS",
		"AIPMC_SERVER_TOKENS_FILE", "AIPMC_PROXY_TOKEN",
		"ANTHROPIC_AUTH_TOKEN", "OPENCODE_API_KEY":
		return true
	}
	for _, suf := range []string{"_API_KEY", "_SECRET", "_PASSWORD", "_PASSWD"} {
		if strings.HasSuffix(u, suf) {
			return true
		}
	}
	return false
}

// StripSensitiveEnv returns env without entries whose name looks sensitive.
func StripSensitiveEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if IsSensitiveEnvName(name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}
