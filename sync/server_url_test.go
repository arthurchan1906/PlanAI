package sync

import (
	"strings"
	"testing"
)

func TestValidateServerURLRequiresHTTPSOffLoopback(t *testing.T) {
	for _, raw := range []string{
		"https://aipm.example.com",
		"http://127.0.0.1:8787",
		"http://localhost:8787",
		"http://[::1]:8787",
	} {
		if err := ValidateServerURL(raw); err != nil {
			t.Errorf("ValidateServerURL(%q) = %v, want nil", raw, err)
		}
	}
	for _, raw := range []string{
		"",
		"aipm.example.com",
		"ftp://aipm.example.com",
		"http://aipm.example.com",
		"http://192.168.1.10:8787",
		"https://user:pass@aipm.example.com",
	} {
		if err := ValidateServerURL(raw); err == nil {
			t.Errorf("ValidateServerURL(%q) = nil, want error", raw)
		}
	}
	if err := ValidateServerURL("http://aipm.example.com"); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("remote http error = %v, want https guidance", err)
	}
}
