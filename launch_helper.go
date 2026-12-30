package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// launchSpec is written by the agent launcher (api/agent.go) to a 0600 temp
// file and consumed by the hidden `aipmc __run <spec>` entry point. A terminal
// window only runs `<aipmc> __run <specfile>`, so environment values (which may
// contain decrypted credentials), working directory and argv never appear in
// shell/AppleScript/batch command text, process listings or shell history.
type launchSpec struct {
	Dir  string   `json:"dir"`
	Args []string `json:"args"`
	Env  []string `json:"env"`
}

// runLaunchHelper implements `aipmc __run <specfile>`.
func runLaunchHelper(args []string) int {
	if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
		fmt.Fprintln(os.Stderr, "aipmc __run: usage: aipmc __run <specfile>")
		return 2
	}
	specPath := args[0]
	raw, err := os.ReadFile(specPath)
	cleanupLaunchSpec(specPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aipmc __run: read spec: %v\n", err)
		return 1
	}
	var spec launchSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		fmt.Fprintf(os.Stderr, "aipmc __run: parse spec: %v\n", err)
		return 1
	}
	if len(spec.Args) == 0 || strings.TrimSpace(spec.Args[0]) == "" {
		fmt.Fprintln(os.Stderr, "aipmc __run: missing command")
		return 1
	}
	cmd := exec.Command(spec.Args[0], spec.Args[1:]...)
	cmd.Dir = spec.Dir
	if len(spec.Env) > 0 {
		cmd.Env = spec.Env
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "aipmc __run: %v\n", err)
		return 1
	}
	return 0
}

// cleanupLaunchSpec removes the spec file (and its temp directory) only when
// it lives in the launcher's own temp directory pattern, so an accidental
// `aipmc __run` on an arbitrary path never deletes unrelated files.
func cleanupLaunchSpec(path string) {
	dir := filepath.Dir(path)
	if strings.HasPrefix(filepath.Base(dir), "aipmc-launch-") {
		_ = os.Remove(path)
		_ = os.Remove(dir)
	}
}
