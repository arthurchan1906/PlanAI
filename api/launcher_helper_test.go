package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteLaunchSpecPermissionsAndContent(t *testing.T) {
	specPath, err := writeLaunchSpec(t.TempDir(),
		[]string{"claude", "--print"},
		[]string{`TOKEN=a"; touch /tmp/pwned; echo "`, "PATH=/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(specPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("spec perms = %o, want 600", fi.Mode().Perm())
	}
	di, err := os.Stat(filepath.Dir(specPath))
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("spec dir perms = %o, want 700", di.Mode().Perm())
	}
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	var spec launchSpecJSON
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	if len(spec.Args) != 2 || spec.Args[0] != "claude" || len(spec.Env) != 2 ||
		spec.Env[0] != `TOKEN=a"; touch /tmp/pwned; echo "` {
		t.Fatalf("spec = %+v", spec)
	}
}

func TestLaunchQuotingHelpers(t *testing.T) {
	if got := shellQuote("a'b"); got != `'a'\''b'` {
		t.Fatalf("shellQuote = %q", got)
	}
	if got := appleScriptQuote("a\"b\\c\nd"); got != `a\"b\\cd` {
		t.Fatalf("appleScriptQuote = %q", got)
	}
	if got := batchEscape("50%"); got != "50%%" {
		t.Fatalf("batchEscape = %q", got)
	}
	if got := batchSafeTitle("claude code; rm -rf /"); strings.ContainsAny(got, "; /") {
		t.Fatalf("batchSafeTitle = %q", got)
	}
}

func TestValidateExtraEnv(t *testing.T) {
	if err := validateExtraEnv(map[string]string{"FOO_BAR": "ok"}); err != nil {
		t.Fatalf("valid env rejected: %v", err)
	}
	if err := validateExtraEnv(map[string]string{"BAD;KEY": "v"}); err == nil {
		t.Fatal("bad key accepted")
	}
	if err := validateExtraEnv(map[string]string{"FOO": "line1\nline2"}); err == nil {
		t.Fatal("newline value accepted")
	}
}
