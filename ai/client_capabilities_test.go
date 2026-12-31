package ai

import "testing"

func TestClientBackendCapabilities(t *testing.T) {
	chat := &Backend{Endpoint: "http://127.0.0.1:1/chat/completions"}
	embedding := &Backend{Endpoint: "http://127.0.0.1:1/embeddings"}
	cases := []struct {
		name      string
		chat      *Backend
		embedding *Backend
		wantChat  bool
		wantEmbed bool
	}{
		{name: "none", wantChat: false, wantEmbed: false},
		{name: "chat-only", chat: chat, wantChat: true, wantEmbed: false},
		{name: "embedding-only", embedding: embedding, wantChat: false, wantEmbed: true},
		{name: "both", chat: chat, embedding: embedding, wantChat: true, wantEmbed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClientWithBackends(tc.chat, tc.embedding)
			if c.Enabled() != tc.wantChat {
				t.Fatalf("Enabled() = %v, want %v", c.Enabled(), tc.wantChat)
			}
			if c.EmbeddingEnabled() != tc.wantEmbed {
				t.Fatalf("EmbeddingEnabled() = %v, want %v", c.EmbeddingEnabled(), tc.wantEmbed)
			}
		})
	}
}
