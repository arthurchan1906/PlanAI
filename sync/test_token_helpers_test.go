package sync

import (
	"testing"

	pmdb "aipmc/db"
)

// setTestSyncToken installs a token into the in-memory credential store for
// the duration of the test. Environment-token overrides are not supported.
func setTestSyncToken(t *testing.T, token string) {
	t.Helper()
	prev := pmdb.GetCredentialStore()
	t.Cleanup(func() { pmdb.SetCredentialStore(prev) })
	if token == "" {
		pmdb.SetCredentialStore(nil)
		return
	}
	pmdb.SetCredentialStore(&pmdb.CredentialStore{Keys: map[string]string{syncCredentialKey: token}})
}
