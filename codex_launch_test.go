package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDesktopClientOptions(t *testing.T) {
	for _, tt := range []struct {
		os                 string
		wsl                bool
		override, expected string
	}{
		{"darwin", false, "", filepath.Join("mac home", macDesktopClient)},
		{"windows", false, "", "windows-mcp.exe"},
		{"windows", false, `C:\用户\My Tools\windows-mcp.exe`, `C:\用户\My Tools\windows-mcp.exe`},
		{"linux", true, "/mnt/c/My Tools/windows-mcp.exe", "/mnt/c/My Tools/windows-mcp.exe"},
		{"linux", true, "", "windows-mcp.exe"},
	} {
		platform := desktopPlatform(tt.os, tt.wsl)
		client, err := findDesktopClient(platform, "mac home", tt.override, func(s string) (string, error) { return s, nil })
		if err != nil || client.path != tt.expected {
			t.Fatal(tt, client, err)
		}
		opts := client.options()
		var command string
		if err := json.Unmarshal([]byte(strings.TrimPrefix(opts[1], "mcp_servers.computer-use.command=")), &command); err != nil || command != tt.expected {
			t.Fatal(opts, err)
		}
		all := strings.Join(opts, " ")
		if !strings.Contains(all, `default_tools_approval_mode="prompt"`) || !strings.Contains(all, "required=true") {
			t.Fatal(all)
		}
		if platform == "darwin" {
			if !reflect.DeepEqual(client.args, []string{"mcp"}) {
				t.Fatal(client)
			}
		} else if !reflect.DeepEqual(client.args, []string{"serve", "--tools", winDesktopTools}) || !strings.Contains(all, "enabled_tools=") || strings.Contains(all, "PowerShell") {
			t.Fatal(client, all)
		}
	}
}

func TestDesktopMissingDependency(t *testing.T) {
	for _, platform := range []string{"darwin", "windows", "wsl", "linux"} {
		_, err := findDesktopClient(platform, "home", "", func(string) (string, error) { return "", os.ErrNotExist })
		if err == nil {
			t.Fatal(platform)
		}
		if platform == "wsl" && !strings.Contains(err.Error(), "AIPMC_WINDOWS_MCP") {
			t.Fatal(err)
		}
	}
}

func TestWindowsCodexNPM(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "npm space")
	js := filepath.Join(dir, "node_modules", "@openai", "codex", "bin", "codex.js")
	if err := os.MkdirAll(filepath.Dir(js), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(js, nil, 0600); err != nil {
		t.Fatal(err)
	}
	lookup := func(name string) (string, error) {
		if name == "codex.exe" {
			return "", errors.New("npm only")
		}
		return filepath.Join(dir, name), nil
	}
	exe, args, err := codexCommand("windows", lookup)
	if err != nil || exe != filepath.Join(dir, "node.exe") || !reflect.DeepEqual(args, []string{js}) {
		t.Fatal(exe, args, err)
	}
}
