package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"aipmc/api"
	"aipmc/u"
)

const macDesktopClient = "computer-use/Codex Computer Use.app/Contents/SharedSupport/SkyComputerUseClient.app/Contents/MacOS/SkyComputerUseClient"
const winDesktopTools = "Screenshot,Snapshot,Click,Type,Scroll,Move,Shortcut"

type desktopClient struct {
	path string
	args []string
}

func desktopPlatform(goos string, wsl bool) string {
	if goos == "linux" && wsl {
		return "wsl"
	}
	return goos
}

func findDesktopClient(platform, home, override string, lookup func(string) (string, error)) (desktopClient, error) {
	var args []string
	path := override
	switch platform {
	case "darwin":
		if path == "" {
			path = filepath.Join(home, macDesktopClient)
		}
		args = []string{"mcp"}
	case "windows", "wsl":
		if path == "" {
			path = "windows-mcp.exe"
		}
		args = []string{"serve", "--tools", winDesktopTools}
	default:
		return desktopClient{}, fmt.Errorf("Computer Use 需要 macOS、Windows 或 WSL 中的 Windows 互操作支持，当前平台为 %s", platform)
	}
	resolved, err := lookup(path)
	if err != nil {
		hint := "请更新官方 Computer Use 组件"
		if platform != "darwin" {
			hint = "请在 Windows 安装 Windows-MCP（uv tool install windows-mcp），并将 windows-mcp.exe 加入 PATH"
		}
		if platform == "wsl" {
			hint += "，或将 AIPMC_WINDOWS_MCP 指向 /mnt/c/.../windows-mcp.exe"
		}
		return desktopClient{}, fmt.Errorf("%s (%w)", hint, err)
	}
	return desktopClient{resolved, args}, nil
}

func (c desktopClient) options() []string {
	path, _ := json.Marshal(c.path)
	args, _ := json.Marshal(c.args)
	const key = "mcp_servers.computer-use."
	opts := []string{
		"-c", key + "command=" + string(path),
		"-c", key + "args=" + string(args),
		"-c", key + "enabled=true",
		"-c", key + "required=true",
		"-c", key + `default_tools_approval_mode="prompt"`,
	}
	if c.args[0] == "serve" {
		allow, _ := json.Marshal(strings.Split(winDesktopTools, ","))
		opts = append(opts, "-c", key+"enabled_tools="+string(allow))
	}
	return opts
}

// npm installs codex.cmd on Windows. Invoke its JS entry point directly
// so user prompts never pass through cmd.exe command parsing.
func codexCommand(platform string, lookup func(string) (string, error)) (string, []string, error) {
	if platform == "windows" {
		if exe, err := lookup("codex.exe"); err == nil {
			return exe, nil, nil
		}
		shim, err := lookup("codex.cmd")
		if err != nil {
			return "", nil, err
		}
		js := filepath.Join(filepath.Dir(shim), "node_modules", "@openai", "codex", "bin", "codex.js")
		if _, err := os.Stat(js); err != nil {
			return "", nil, err
		}
		node, err := lookup("node.exe")
		return node, []string{js}, err
	}
	exe, err := lookup("codex")
	return exe, nil, err
}

func runCodex(args []string) int {
	desktop, check := false, false
parse:
	for len(args) > 0 {
		switch args[0] {
		case "--help", "-h":
			fmt.Println("aipmc codex [--computer-use] [--check] [--] [Codex 参数...]\n--check 仅检查启动依赖，不启动 Codex 或修改配置。请另行运行 aipmc proxy。")
			return 0
		case "--computer-use":
			desktop = true
		case "--check":
			check = true
		case "--":
			args = args[1:]
			break parse
		default:
			break parse
		}
		args = args[1:]
	}
	platform := desktopPlatform(runtime.GOOS, runtime.GOOS == "linux" && u.IsWSL2())
	home, err := api.CodexHome()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	exe, prefix, err := codexCommand(platform, exec.LookPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "无法定位 Codex CLI:", err)
		return 1
	}
	argv := append(prefix, "-p", "proxy")
	if check {
		fmt.Printf("平台 %s\nCodex %s\n", platform, exe)
	}
	if desktop {
		var override string
		if platform == "windows" || platform == "wsl" {
			override = os.Getenv("AIPMC_WINDOWS_MCP")
		}
		client, err := findDesktopClient(platform, home, override, exec.LookPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if check {
			fmt.Println("Computer Use", client.path)
		}
		argv = append(argv, client.options()...)
	}
	profile := filepath.Join(home, "proxy.config.toml")
	_, err = os.Stat(profile)
	if check {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("代理配置", profile)
		return 0
	}
	if errors.Is(err, os.ErrNotExist) {
		err = api.SyncCodexProxyProfile()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "代理配置不可用:", err)
		return 1
	}
	if desktop {
		fmt.Fprintln(os.Stderr, "已请求启用 Computer Use。批准操作后，窗口内容和截图可能发送给模型供应商。")
	}
	cmd := exec.Command(exe, append(argv, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
