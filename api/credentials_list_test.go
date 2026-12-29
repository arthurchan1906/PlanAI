package api

import (
	"encoding/json"
	"strings"
	"testing"

	pmdb "aipmc/db"
)

// The credentials list API must never return key material or fragments, for
// any key length.
func TestCredentialKeyListNeverEchoesKeyMaterial(t *testing.T) {
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{
		"short": "abc",
		"long":  "sk-1234567890abcdefghij",
	}})
	t.Cleanup(pmdb.Lock)

	out := credentialKeyList()
	if len(out) != 2 || !out["short"] || !out["long"] {
		t.Fatalf("credentialKeyList = %v", out)
	}
	raw, _ := json.Marshal(out)
	for _, frag := range []string{"abc", "sk-", "123456", "defghij"} {
		if strings.Contains(string(raw), frag) {
			t.Fatalf("credentialKeyList leaked %q: %s", frag, raw)
		}
	}
}
