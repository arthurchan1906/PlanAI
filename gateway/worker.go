package gateway

import (
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"aipmc/u"
)

// SpawnServe starts a worker `aipmc serve` process for projectPath bound to
// 127.0.0.1:port. The worker inherits the environment except PMAI_HOME-like
// variables (which would override its cwd-based project resolution), logs to
// ~/.aipmc/logs/serve-worker-<name>.log, and exits when the stdin pipe closes
// (parent exited).
func SpawnServe(projectPath string, port int) (io.Closer, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	home, _ := os.UserHomeDir()
	logDir := filepath.Join(home, ".aipmc", "logs")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return nil, err
	}
	logPath := filepath.Join(logDir, "serve-worker-"+workerLogName(projectPath)+".log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(exe, "serve", "--project", projectPath, "--web-port", strconv.Itoa(port), "--worker")
	cmd.Dir = projectPath
	cmd.Env = workerEnv(os.Environ())
	cmd.Stdout = lf
	cmd.Stderr = lf

	stdin, err := cmd.StdinPipe()
	if err != nil {
		lf.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		lf.Close()
		return nil, err
	}
	lf.Close()

	w := &workerProcess{cmd: cmd, stdin: stdin, done: make(chan struct{})}
	go func() {
		w.err = cmd.Wait()
		close(w.done)
	}()
	return w, nil
}

type workerProcess struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{}
	err   error

	closeOnce sync.Once
}

// Done is closed when the worker process exits.
func (w *workerProcess) Done() <-chan struct{} {
	return w.done
}

const workerCloseGraceTimeout = 3 * time.Second

// Close asks the worker to exit by closing its stdin pipe (the worker watches
// EOF), waits briefly for in-flight work to finish, and only then kills it.
func (w *workerProcess) Close() error {
	w.closeOnce.Do(func() {
		if w.stdin != nil {
			w.stdin.Close()
		}
		if w.done == nil {
			return
		}
		if w.cmd == nil || w.cmd.Process == nil {
			select {
			case <-w.done:
			case <-time.After(workerCloseGraceTimeout):
			}
			return
		}
		select {
		case <-w.done:
			return
		case <-time.After(workerCloseGraceTimeout):
		}
		_ = w.cmd.Process.Kill()
		select {
		case <-w.done:
		case <-time.After(2 * time.Second):
		}
	})
	return nil
}

func workerEnv(env []string) []string {
	drop := map[string]bool{
		"PMAI_HOME":       true,
		"PLANAI_HOME":     true,
		"PROJECT_OS_HOME": true,
	}
	filtered := u.StripSensitiveEnv(env)
	out := make([]string, 0, len(filtered))
	for _, kv := range filtered {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if drop[key] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func workerLogName(projectPath string) string {
	base := filepath.Base(projectPath)
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, base)
	if safe == "" {
		safe = "project"
	}
	h := fnv.New32a()
	fmt.Fprintf(h, "%s", projectPath)
	return fmt.Sprintf("%s-%08x", safe, h.Sum32())
}
