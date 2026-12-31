package discussion

import (
	"testing"

	"aipmc/ai"
)

func TestEmbedAcceptsEmbeddingOnlyClient(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PMAI_HOME", home)
	t.Chdir(home)
	client := ai.NewClientWithBackends(nil, &ai.Backend{
		Endpoint: "http://127.0.0.1:1/embeddings", Model: "embed",
	})
	_, err := Embed(client, 1)
	if err == nil {
		t.Fatal("expected a missing-project-DB error")
	}
	if err.Error() == "AI not configured" {
		t.Fatalf("embedding-only client was rejected before DB access: %v", err)
	}
}
