// Package gateway routes web API requests to the selected project context.
//
// One aipmc serve process acts as the single UI entry point. Requests carrying
// X-AIPM-Project for another registered project are forwarded to that project's
// own serve worker (auto-spawned on demand with its process cwd set to the
// project root). This keeps every existing cwd-based store/analyze/chat path
// working unchanged while letting the web UI switch full project context.
package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	pmdb "aipmc/db"
)

const (
	defaultWebPort         = 8720
	maxPortScan            = 200
	defaultWaitReady       = 10 * time.Second
	healthProbeTimeout     = 800 * time.Millisecond
	workerHealthAttempts   = 3
	workerHealthRetryDelay = 100 * time.Millisecond
)

// ProjectInfo is one entry in GET /pmai/projects.
type ProjectInfo struct {
	Path         string `json:"path"`
	Name         string `json:"name"`
	WebPort      int    `json:"web_port"`
	ProxyPort    int    `json:"proxy_port"`
	LastOpenedAt string `json:"last_opened_at"`
	Running      bool   `json:"running"`
	Current      bool   `json:"current"`
}

// ManagerConfig holds gateway hooks. Zero callbacks are replaced with
// production defaults by NewManager; tests inject fakes.
type ManagerConfig struct {
	SelfPath  string
	Health    func(port int) string
	PortFree  func(port int) bool
	Spawn     func(path string, port int) (io.Closer, error)
	WaitReady time.Duration
}

type ensureCall struct {
	done chan struct{}
	port int
	err  error
}

// Manager owns auto-spawned per-project serve workers.
type Manager struct {
	cfg ManagerConfig

	mu          sync.Mutex
	workers     map[string]io.Closer
	workerPorts map[string]int
	inflight    map[string]*ensureCall

	portMu   sync.Mutex
	reserved map[int]bool
}

// NewManager creates a Manager, filling production defaults for nil hooks.
func NewManager(cfg ManagerConfig) *Manager {
	if cfg.Health == nil {
		cfg.Health = ProbeHealth
	}
	if cfg.PortFree == nil {
		cfg.PortFree = PortFree
	}
	if cfg.Spawn == nil {
		cfg.Spawn = SpawnServe
	}
	if cfg.WaitReady <= 0 {
		cfg.WaitReady = defaultWaitReady
	}
	return &Manager{
		cfg:         cfg,
		workers:     map[string]io.Closer{},
		workerPorts: map[string]int{},
		inflight:    map[string]*ensureCall{},
		reserved:    map[int]bool{},
	}
}

// Health returns the project path reported by the serve on port ("" if none).
func (m *Manager) Health(port int) string {
	if m.cfg.Health == nil {
		return ""
	}
	return m.cfg.Health(port)
}

// Ensure returns a healthy worker port for projectPath, reusing an existing
// serve on its registered port or spawning a worker serve as needed.
func (m *Manager) Ensure(projectPath string) (int, error) {
	key := cleanPath(projectPath)
	if key == "" {
		return 0, fmt.Errorf("empty project path")
	}
	m.mu.Lock()
	if call, ok := m.inflight[key]; ok {
		m.mu.Unlock()
		<-call.done
		return call.port, call.err
	}
	call := &ensureCall{done: make(chan struct{})}
	m.inflight[key] = call
	m.mu.Unlock()

	port, err := m.ensure(key)

	m.mu.Lock()
	call.port, call.err = port, err
	delete(m.inflight, key)
	close(call.done)
	m.mu.Unlock()
	return port, err
}

func (m *Manager) ensure(key string) (int, error) {
	entry, ok := findEntry(key)
	if !ok {
		return 0, fmt.Errorf("项目未注册: %s", key)
	}
	if st, err := os.Stat(key); err != nil || !st.IsDir() {
		return 0, fmt.Errorf("项目目录不可用: %s", key)
	}

	// 1. Reuse a previously spawned worker if still healthy.
	m.mu.Lock()
	closer, tracked := m.workers[key]
	trackedPort := m.workerPorts[key]
	m.mu.Unlock()
	if tracked {
		if trackedPort > 0 && m.workerHealthy(key, trackedPort, closer) {
			return trackedPort, nil
		}
		m.mu.Lock()
		if m.workers[key] == closer {
			delete(m.workers, key)
			delete(m.workerPorts, key)
		}
		m.mu.Unlock()
		if closer != nil {
			closer.Close()
		}
		if trackedPort > 0 {
			m.releasePort(trackedPort)
		}
	}

	// 2. Reuse an externally started serve registered on its web_port.
	if entry.WebPort > 0 && samePath(m.cfg.Health(entry.WebPort), key) {
		return entry.WebPort, nil
	}

	// 3. Pick a free port, starting from the registered one (or 8720).
	port := m.allocatePort(entry.WebPort)
	if port == 0 {
		return 0, fmt.Errorf("无法为项目 %s 分配 Web 端口", key)
	}

	spawnPath := entry.Path
	if cleanPath(spawnPath) == "" {
		spawnPath = key
	}
	closer, err := m.cfg.Spawn(spawnPath, port)
	if err != nil {
		m.releasePort(port)
		return 0, fmt.Errorf("启动项目 worker 失败: %w", err)
	}

	// 4. Wait until the worker's /health reports this exact project path.
	deadline := time.Now().Add(m.cfg.WaitReady)
	for {
		if samePath(m.cfg.Health(port), key) {
			upd := entry
			if upd.Path == "" {
				upd.Path = key
			}
			upd.WebPort = port
			upd.LastOpenedAt = time.Now().UTC().Format(time.RFC3339)
			if err := pmdb.SaveProject(upd); err != nil {
				if closer != nil {
					closer.Close()
				}
				m.releasePort(port)
				return 0, fmt.Errorf("更新项目注册表失败: %w", err)
			}
			m.mu.Lock()
			m.workers[key] = closer
			m.workerPorts[key] = port
			m.mu.Unlock()
			return port, nil
		}
		if time.Now().After(deadline) {
			if closer != nil {
				closer.Close()
			}
			m.releasePort(port)
			return 0, fmt.Errorf("项目 worker 未在 %s 内就绪（端口 %d）", m.cfg.WaitReady, port)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// workerHealthy checks a tracked worker before reusing it. A worker whose
// process has exited (Done closed) is reclaimed immediately; an unresponsive
// health endpoint is retried several times before being declared dead, so a
// transient busy period does not kill in-flight work.
func (m *Manager) workerHealthy(key string, port int, closer io.Closer) bool {
	if exited(closer) {
		return false
	}
	for i := 0; i < workerHealthAttempts; i++ {
		if samePath(m.cfg.Health(port), key) {
			return true
		}
		if exited(closer) {
			return false
		}
		if i < workerHealthAttempts-1 {
			time.Sleep(workerHealthRetryDelay)
		}
	}
	return false
}

type exitNotifier interface {
	Done() <-chan struct{}
}

func exited(closer io.Closer) bool {
	n, ok := closer.(exitNotifier)
	if !ok || n == nil {
		return false
	}
	select {
	case <-n.Done():
		return true
	default:
		return false
	}
}

func (m *Manager) allocatePort(start int) int {
	if start <= 0 {
		start = defaultWebPort
	}
	m.portMu.Lock()
	defer m.portMu.Unlock()
	for i := 0; i < maxPortScan; i++ {
		port := start + i
		if port > 65535 {
			break
		}
		if m.reserved[port] {
			continue
		}
		if !m.cfg.PortFree(port) {
			continue
		}
		m.reserved[port] = true
		return port
	}
	return 0
}

func (m *Manager) releasePort(port int) {
	m.portMu.Lock()
	delete(m.reserved, port)
	m.portMu.Unlock()
}

// Close stops all workers spawned by this manager.
func (m *Manager) Close() {
	m.mu.Lock()
	closers := make([]io.Closer, 0, len(m.workers))
	for _, c := range m.workers {
		if c != nil {
			closers = append(closers, c)
		}
	}
	m.workers = map[string]io.Closer{}
	m.workerPorts = map[string]int{}
	m.mu.Unlock()
	for _, c := range closers {
		c.Close()
	}
	m.portMu.Lock()
	m.reserved = map[int]bool{}
	m.portMu.Unlock()
}

func findEntry(projectPath string) (pmdb.ProjectEntry, bool) {
	key := cleanPath(projectPath)
	if key == "" {
		return pmdb.ProjectEntry{}, false
	}
	for p, e := range pmdb.LoadProjects() {
		if !samePath(p, key) {
			continue
		}
		if e.Path == "" {
			e.Path = p
		}
		return e, true
	}
	return pmdb.ProjectEntry{}, false
}

// ListProjects reads the registry and annotates each entry with current/running
// state. The current serve project is always included even if unregistered.
func ListProjects(selfPath string, health func(int) string) []ProjectInfo {
	entries := pmdb.LoadCleanProjects()
	selfClean := cleanPath(selfPath)
	if selfClean != "" {
		found := false
		for _, e := range entries {
			if samePath(e.Path, selfClean) {
				found = true
				break
			}
		}
		if !found {
			entries = append(entries, pmdb.ProjectEntry{
				Path: selfClean,
				Name: filepath.Base(selfClean),
			})
		}
	}
	out := make([]ProjectInfo, len(entries))
	var wg sync.WaitGroup
	for i, e := range entries {
		wg.Add(1)
		go func(i int, e pmdb.ProjectEntry) {
			defer wg.Done()
			hp := ""
			if health != nil && e.WebPort > 0 {
				hp = cleanPath(health(e.WebPort))
			}
			current := samePath(e.Path, selfClean)
			entryPath := cleanPath(e.Path)
			if entryPath == "" {
				entryPath = e.Path
			}
			name := e.Name
			if name == "" {
				name = filepath.Base(entryPath)
			}
			out[i] = ProjectInfo{
				Path:         entryPath,
				Name:         name,
				WebPort:      e.WebPort,
				ProxyPort:    e.ProxyPort,
				LastOpenedAt: e.LastOpenedAt,
				Running:      current || samePath(hp, e.Path),
				Current:      current,
			}
		}(i, e)
	}
	wg.Wait()
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Current != out[j].Current {
			return out[i].Current
		}
		return false
	})
	return out
}

// ProbeHealth queries a serve instance's /health and returns the reported
// project path, or "" when nothing healthy is listening.
func ProbeHealth(port int) string {
	if port <= 0 {
		return ""
	}
	client := &http.Client{Timeout: healthProbeTimeout}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var body struct {
		Status string `json:"status"`
		Path   string `json:"path"`
	}
	if json.NewDecoder(resp.Body).Decode(&body) != nil || body.Status != "ok" || body.Path == "" {
		return ""
	}
	return cleanPath(body.Path)
}

// PortFree reports whether 127.0.0.1:port can currently be bound.
func PortFree(port int) bool {
	if port <= 0 || port > 65535 {
		return false
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

func cleanPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return filepath.Clean(p)
}

func samePath(a, b string) bool {
	ca, cb := cleanPath(a), cleanPath(b)
	return ca != "" && ca == cb
}
