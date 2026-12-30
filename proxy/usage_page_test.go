package proxy

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUsagePageUsesCurrentTokenGuidance(t *testing.T) {
	rec := httptest.NewRecorder()
	usagePage(rec, httptest.NewRequest("GET", "/proxy-usage", nil))
	body := rec.Body.String()
	if strings.Contains(body, "AIPMC_PROXY_TOKEN") {
		t.Fatal("usage page still references removed AIPMC_PROXY_TOKEN")
	}
	if !strings.Contains(body, "~/.aipmc/proxy.token") {
		t.Fatal("usage page does not document ~/.aipmc/proxy.token")
	}
	if !strings.Contains(body, "AIPMC_CREDENTIALS_PROFILE") || !strings.Contains(body, "--profile") {
		t.Fatal("usage page does not document current profile selection")
	}
}
