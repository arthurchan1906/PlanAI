package main

import "testing"

func TestValidateGatewayServerURL(t *testing.T) {
	ok := []string{
		"http://127.0.0.1:8787",
		"http://localhost:8787/",
		"http://[::1]:8787",
		"https://server.example:8443",
		"https://10.0.0.5:8787",
	}
	for _, u := range ok {
		if _, err := validateGatewayServerURL(u); err != nil {
			t.Errorf("%q rejected: %v", u, err)
		}
	}
	bad := []string{
		"",
		"http://server.example:8787",
		"http://192.168.1.10:8787",
		"ftp://x",
		"not-a-url",
	}
	for _, u := range bad {
		if _, err := validateGatewayServerURL(u); err == nil {
			t.Errorf("%q accepted, want error", u)
		}
	}
}
