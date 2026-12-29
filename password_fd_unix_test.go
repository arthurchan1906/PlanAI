//go:build !windows

package main

import (
	"os"
	"strconv"
	"syscall"
	"testing"
)

func TestReadPasswordFromFD(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	go func() {
		_, _ = w.WriteString("s3cret-pass\n")
		_ = w.Close()
	}()
	// readPasswordFromFD takes ownership of (and closes) the fd it reads, so
	// pass a dup of the pipe read end; r stays owned by this test.
	dupFD, err := syscall.Dup(int(r.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	got, err := readPasswordFromFD(strconv.Itoa(dupFD))
	if err != nil || got != "s3cret-pass" {
		t.Fatalf("readPasswordFromFD = %q, %v", got, err)
	}
}
