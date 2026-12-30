package gateway

import (
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	pmdb "aipmc/db"
	"aipmc/u"
)

// workerExecutable is a test seam for SpawnServe.
var workerExecutable = os.Executable

// SpawnServe starts a worker `aipmc serve` process for projectPath bound to
// 127.0.0.1:port. The worker inherits the environment except PMAI_HOME-like
// variables (which would override its cwd-based project resolution), logs to
// ~/.aipmc/logs/serve-worker-<name>.log, and exits when the stdin pipe closes
// (parent exited).
func SpawnServe(projectPath string, port int) (io.Closer, error) {
	exe, err := workerExecutable()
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
	env, extraFiles, cleanupCreds := prepareWorkerCredentials(workerEnv(os.Environ()))
	cmd.Env = env
	cmd.ExtraFiles = extraFiles
	cmd.Stdout = lf
	cmd.Stderr = lf

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cleanupCreds()
		lf.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cleanupCreds()
		stdin.Close()
		lf.Close()
		return nil, err
	}
	cleanupCreds()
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

// prepareWorkerCredentials forwards the parent's already-unlocked master
// password to a gateway-spawned worker. Sensitive env vars are stripped by
// workerEnv, so on Unix the password is written over an inherited pipe (fd 3,
// read by the worker via AIPMC_MASTER_PASSWORD_FD) instead of being placed in
// cmd.Env. Windows does not support os/exec ExtraFiles, so it falls back to
// the env-var path used by api/proxy.go. The returned cleanup closes the
// parent's pipe read end and must be called after cmd.Start (or on error).
func prepareWorkerCredentials(env []string) ([]string, []*os.File, func()) {
	noop := func() {}
	store := pmdb.GetCredentialStore()
	if store == nil {
		return env, nil, noop
	}
	pw := store.SessionPassword()
	if len(pw) == 0 {
		return env, nil, noop
	}
	if profile := strings.TrimSpace(store.Profile); profile != "" && !envHasKey(env, "AIPMC_CREDENTIALS_PROFILE") {
		env = append(env, "AIPMC_CREDENTIALS_PROFILE="+profile)
	}
	if runtime.GOOS == "windows" {
		env = append(env, "AIPMC_MASTER_PASSWORD="+string(pw))
		for i := range pw {
			pw[i] = 0
		}
		return env, nil, noop
	}
	r, w, err := os.Pipe()
	if err != nil {
		for i := range pw {
			pw[i] = 0
		}
		return env, nil, noop
	}
	env = append(env, "AIPMC_MASTER_PASSWORD_FD=3")
	go func(pass []byte, w *os.File) {
		_, _ = w.Write(pass)
		for i := range pass {
			pass[i] = 0
		}
		_ = w.Close()
	}(pw, w)
	return env, []*os.File{r}, func() { _ = r.Close() }
}

func envHasKey(env []string, key string) bool {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

func workerEnv(env []string) []string {
	drop := map[string]bool{
		"PMAI_HOME": true,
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
