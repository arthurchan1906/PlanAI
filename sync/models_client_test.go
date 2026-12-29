package sync

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientModelsFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/device/v1/models" || r.Header.Get("Authorization") != "Bearer devtok" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(ModelCatalog{
			CatalogVersion: "sha256:abc",
			Models:         []ServerModel{{ID: "m1", DisplayName: "Model 1", Capabilities: []string{"chat"}}},
		})
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "devtok")
	cat, err := c.Models(context.Background())
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if cat.CatalogVersion != "sha256:abc" || len(cat.Models) != 1 || cat.Models[0].ID != "m1" {
		t.Fatalf("catalog = %+v", cat)
	}
}
