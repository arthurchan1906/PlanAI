package main

import (
	"os"
	"testing"
)

func TestReadPasswordFromPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_, _ = w.WriteString("s3cret-pass\n")
		_ = w.Close()
	}()
	got, err := readPasswordFrom(r)
	_ = r.Close()
	if err != nil || got != "s3cret-pass" {
		t.Fatalf("readPasswordFrom = %q, %v", got, err)
	}
}

func TestReadPasswordFromFDRejectsBadFD(t *testing.T) {
	if _, err := readPasswordFromFD("2"); err == nil {
		t.Fatal("fd 2 should be rejected")
	}
	if _, err := readPasswordFromFD("abc"); err == nil {
		t.Fatal("non-numeric fd should be rejected")
	}
}
