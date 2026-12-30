package proxy

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// =============================================================================
// Request/response capture 鈥?in-memory ring buffer for web inspector
// =============================================================================

// captureEntry holds a single captured proxy exchange (request + response).
// Data lives only in memory; never persisted to database.
type captureEntry struct {
	Dedup    dedupStats `json:"dedup"`
	ID       string     `json:"id"`
	Time     string     `json:"time"`
	Agent    string     `json:"agent"`
	Method   string     `json:"method"`
	Path     string     `json:"path"`
	Model    string     `json:"model"`
	Status   int        `json:"status"`
	Duration string     `json:"duration"`
	ReqSize  int        `json:"req_size"`
	RespSize int        `json:"resp_size"`

	// Full request
	ReqHeaders map[string]string `json:"req_headers"`
	ReqBody    string            `json:"req_body"`
	ReqUnified string            `json:"req_unified,omitempty"` // UnifiedReq JSON

	// Full response
	RespHeaders map[string]string `json:"resp_headers,omitempty"`
	RespBody    string            `json:"resp_body"`             // raw response text
	RespEvents  string            `json:"resp_events,omitempty"` // SSE events as JSON array

	// Token usage (populated after response completes)
	PromptTokens        int  `json:"prompt_tokens"`
	CompletionTokens    int  `json:"completion_tokens"`
	CacheReported       bool `json:"cache_reported"`
	CacheHitTokens      int  `json:"cache_hit_tokens"`
	CacheCreationTokens int  `json:"cache_creation_tokens"`
}

var (
	captureMu  sync.Mutex
	captureLog []captureEntry
	maxCapture = 200
	captureSeq int
)

// startCapture begins a new capture entry, returning its ID.
// Call finishCapture when the response completes.
func startCapture(agent, method, path, model string, reqBody []byte, reqHeaders map[string]string, unifiedReq *UnifiedReq, stats dedupStats) string {
	captureMu.Lock()
	defer captureMu.Unlock()

	captureSeq++
	id := fmt.Sprintf("cap_%d", captureSeq)

	reqUnified := ""
	if unifiedReq != nil {
		b, _ := json.Marshal(unifiedReq)
		reqUnified = string(b)
	}

	entry := captureEntry{
		Dedup:      stats,
		ID:         id,
		Time:       time.Now().Format("15:04:05.000"),
		Agent:      agent,
		Method:     method,
		Path:       path,
		Model:      model,
		ReqSize:    len(reqBody),
		ReqHeaders: reqHeaders,
		ReqBody:    truncateCapture(string(reqBody), captureMaxBodyBytes),
		ReqUnified: truncateCapture(reqUnified, captureMaxBodyBytes),
	}
	captureLog = append(captureLog, entry)
	trimCaptureLocked()
	return id
}

// trimCaptureLocked enforces the entry-count and total-byte caps of the
// in-memory inspector ring by dropping the oldest entries first.
func trimCaptureLocked() {
	total := 0
	for i := range captureLog {
		total += captureEntryBytes(captureLog[i])
	}
	drop := 0
	for len(captureLog)-drop > maxCapture || (total > captureMaxTotalBytes && drop < len(captureLog)) {
		total -= captureEntryBytes(captureLog[drop])
		drop++
	}
	if drop > 0 {
		captureLog = append([]captureEntry(nil), captureLog[drop:]...)
	}
}

// Update the counters together so polling cannot see a partial result.
func setCaptureUsage(id string, rec TokenUsageRecord) {
	captureMu.Lock()
	defer captureMu.Unlock()
	for i := range captureLog {
		c := &captureLog[i]
		if c.ID != id {
			continue
		}
		c.PromptTokens = rec.PromptTokens
		c.CompletionTokens = rec.CompletionTokens
		c.CacheHitTokens = rec.CacheHitTokens
		c.CacheCreationTokens = rec.CacheCreationTokens
		c.CacheReported = rec.CacheReported
		return
	}
}

// finishCapture completes a capture entry with response data.
func finishCapture(id string, status int, duration time.Duration, respHeaders map[string]string, respBody string, respEvents string) {
	captureMu.Lock()
	defer captureMu.Unlock()

	for i := range captureLog {
		if captureLog[i].ID == id {
			captureLog[i].Status = status
			captureLog[i].Duration = duration.Truncate(time.Millisecond).String()
			captureLog[i].RespSize = len(respBody)
			captureLog[i].RespHeaders = respHeaders
			captureLog[i].RespBody = truncateCapture(respBody, captureMaxBodyBytes)
			captureLog[i].RespEvents = truncateCapture(respEvents, captureMaxEventsBytes)
			trimCaptureLocked()
			return
		}
	}
}

// =============================================================================
// HTTP handlers
// =============================================================================

// handleCaptureList returns the list of captured exchanges (summary only,
// without full request/response bodies). If ?id=xxx is provided, returns
// the full detail for that capture instead.
func handleCaptureList(w http.ResponseWriter, r *http.Request) {
	if id := r.URL.Query().Get("id"); id != "" {
		handleCaptureDetail(w, r)
		return
	}
	captureMu.Lock()
	entries := make([]captureEntry, len(captureLog))
	copy(entries, captureLog)
	captureMu.Unlock()

	sort.Slice(entries, func(i, j int) bool { return entries[i].Time > entries[j].Time })

	// Pagination
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if perPage < 1 || perPage > 200 {
		perPage = 50
	}
	total := len(entries)
	totalPages := (total + perPage - 1) / perPage
	if totalPages < 1 {
		totalPages = 1
	}
	start := (page - 1) * perPage
	end := start + perPage
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}

	type summary struct {
		Dedup            dedupStats `json:"dedup"`
		ID               string     `json:"id"`
		Time             string     `json:"time"`
		Agent            string     `json:"agent"`
		Method           string     `json:"method"`
		Path             string     `json:"path"`
		Model            string     `json:"model"`
		Status           int        `json:"status"`
		Duration         string     `json:"duration"`
		ReqSize          int        `json:"req_size"`
		RespSize         int        `json:"resp_size"`
		PromptTokens     int        `json:"prompt_tokens"`
		CompletionTokens int        `json:"completion_tokens"`
		CacheReported    bool       `json:"cache_reported"`
		CacheHitTokens   int        `json:"cache_hit_tokens"`
	}
	var list []summary
	for _, e := range entries[start:end] {
		list = append(list, summary{
			Dedup: e.Dedup,
			ID:    e.ID, Time: e.Time, Agent: e.Agent, Method: e.Method,
			Path: e.Path, Model: e.Model, Status: e.Status,
			Duration: e.Duration, ReqSize: e.ReqSize, RespSize: e.RespSize,
			PromptTokens: e.PromptTokens, CompletionTokens: e.CompletionTokens,
			CacheHitTokens: e.CacheHitTokens, CacheReported: e.CacheReported,
		})
	}
	if list == nil {
		list = []summary{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"captures":      list,
		"dedup_enabled": true,
		"total":         total,
		"page":          page,
		"per_page":      perPage,
		"total_pages":   totalPages,
	})
}

// handleCaptureDetail returns the full request and response for a single capture.
func handleCaptureDetail(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}

	captureMu.Lock()
	var entry *captureEntry
	for i := range captureLog {
		if captureLog[i].ID == id {
			copy := captureLog[i]
			entry = &copy
			break
		}
	}
	captureMu.Unlock()

	if entry == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	writeJSON(w, http.StatusOK, entry)
}

// handleCaptureClear clears all captured entries.
func handleCaptureClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != "DELETE" && r.Method != "POST" {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	captureMu.Lock()
	captureLog = nil
	captureMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

const (
	inspectCookieName = "aipmc_proxy_inspect"
	inspectCookiePath = "/__proxy/"
)

// inspectCookieValue derives the cookie value from the shared local token so
// the raw management token never appears in Set-Cookie / browser storage.
func inspectCookieValue(token string) string {
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte("aipmc-proxy-inspect-session-v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

func validInspectCookieValue(got, token string) bool {
	want := inspectCookieValue(token)
	return len(got) == len(want) && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// InspectSessionCookie returns the short-lived HttpOnly cookie that lets the
// browser inspector page call /__proxy/* read/clear endpoints without the
// management token ever appearing in the URL, history or Referer. The cookie
// value is an HMAC derived from the shared local token; it is scoped to
// /__proxy/ and SameSite Strict, and cookie-authenticated requests get
// Origin/Referer checks.
func InspectSessionCookie() *http.Cookie {
	return &http.Cookie{
		Name:     inspectCookieName,
		Value:    inspectCookieValue(LocalToken()),
		Path:     inspectCookiePath,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   1800,
	}
}

func setInspectCookie(w http.ResponseWriter) {
	http.SetCookie(w, InspectSessionCookie())
}

func hostOnly(hostport string) string {
	hp := strings.TrimSpace(hostport)
	if h, _, err := net.SplitHostPort(hp); err == nil {
		hp = h
	}
	hp = strings.TrimPrefix(hp, "[")
	hp = strings.TrimSuffix(hp, "]")
	return strings.ToLower(strings.TrimSuffix(hp, "."))
}

func sameOriginHostport(r *http.Request, origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// inspectCookieAllowed blocks cross-site use of the inspect cookie (CSRF,
// cross-origin fetches) while allowing the normal browser flow: a top-level
// navigation from the web UI (same-site / no Sec-Fetch-Site) and same-origin
// fetches from the inspector page itself.
func inspectCookieAllowed(r *http.Request) bool {
	if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" {
		switch sfs {
		case "same-origin", "none":
		case "same-site":
			if !(r.Method == http.MethodGet && r.URL.Path == "/__proxy/inspect") {
				return false
			}
		default:
			return false
		}
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if !sameOriginHostport(r, origin) {
			return false
		}
	}
	if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" {
		u, err := url.Parse(ref)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return false
		}
		if hostOnly(u.Host) != hostOnly(r.Host) {
			return false
		}
	}
	return true
}

func inspectCSPNonce() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(b), nil
}

// handleInspectPage serves the inspector HTML page. The page carries no
// embedded token: it authenticates its fetches with the HttpOnly session
// cookie set here (and by /pmai/proxy-inspect) plus a strict nonce-based CSP.
func handleInspectPage(w http.ResponseWriter, r *http.Request) {
	nonce, err := inspectCSPNonce()
	if err != nil {
		http.Error(w, "failed to initialize inspector", http.StatusInternalServerError)
		return
	}
	setInspectCookie(w)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; script-src 'nonce-"+nonce+"'; style-src 'nonce-"+nonce+"'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	_, _ = w.Write([]byte(strings.ReplaceAll(inspectHTML, "__CSP_NONCE__", nonce)))
}

// =============================================================================
// Capture helpers for stream/non-stream handlers
// =============================================================================

// captureStreamResponse reads SSE events from a channel, accumulates them as
// JSON for the capture log, and returns the full response text. Storage is
// bounded (event count + total JSON bytes): after the limit, further events
// are still forwarded/processed by the caller but not retained for display.
type streamCapture struct {
	Events    []UnifiedStreamEvent
	RawJSON   strings.Builder
	MaxEvents int
	MaxBytes  int
	bytes     int
	truncated bool
}

func newStreamCapture() *streamCapture {
	return &streamCapture{MaxEvents: captureMaxStreamEvents, MaxBytes: captureMaxEventsBytes}
}

func (c *streamCapture) addEvent(event UnifiedStreamEvent) {
	if c.truncated {
		return
	}
	b, _ := json.Marshal(event)
	if (c.MaxEvents > 0 && len(c.Events) >= c.MaxEvents) || (c.MaxBytes > 0 && c.bytes+len(b) > c.MaxBytes) {
		c.truncated = true
		return
	}
	c.Events = append(c.Events, event)
	c.bytes += len(b)
	if c.RawJSON.Len() > 0 {
		c.RawJSON.WriteString(",\n")
	}
	c.RawJSON.Write(b)
}

func (c *streamCapture) eventsJSON() string {
	return "[" + c.RawJSON.String() + "]"
}

func (c *streamCapture) responseText() string {
	var sb strings.Builder
	for _, ev := range c.Events {
		if ev.Type == StreamText {
			sb.WriteString(ev.Delta)
		}
	}
	return sb.String()
}

// copyHeaders copies relevant request headers for capture.
func copyHeaders(r *http.Request) map[string]string {
	h := make(map[string]string)
	for k, vs := range r.Header {
		switch strings.ToLower(k) {
		case "authorization", "x-goog-api-key", "x-api-key", "cookie":
			h[k] = "***"
		default:
			h[k] = strings.Join(vs, ", ")
		}
	}
	return h
}

// readBody reads and returns the request body, replacing r.Body with a new reader.
func readBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	return body, nil
}

const inspectHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8"><meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Proxy Inspector</title>
<style nonce="__CSP_NONCE__">
*{box-sizing:border-box;margin:0;padding:0}
body{font-family:system-ui,monospace;background:#0d1117;color:#c9d1d9;padding:16px}
h1{font-size:18px;margin-bottom:12px;color:#58a6ff}
table{width:100%;border-collapse:collapse;font-size:13px}
th,td{padding:6px 10px;text-align:left;border-bottom:1px solid #21262d}
th{background:#161b22}
tr:hover{background:#161b22}
.s-ok{color:#3fb950}.s-err{color:#f85149}
.a-gemini{color:#58a6ff}.a-codex{color:#3fb950}.a-claude{color:#f0883e}.a-cursor{color:#bc8cff}.a-unknown{color:#8b949e}
.size{text-align:right;color:#8b949e}
.btn{padding:4px 12px;border:1px solid #30363d;border-radius:4px;cursor:pointer;font-size:12px;background:#21262d;color:#c9d1d9;margin-right:8px}
.btn:hover{background:#30363d}.btn-danger{color:#f85149;border-color:#f85149}
#hint{font-size:12px;color:#a4b1bf;margin-bottom:8px}
#pager{display:flex;align-items:center;gap:6px;margin-top:10px;font-size:12px;color:#8b949e}
#drawer{position:fixed;top:0;right:0;width:780px;height:100vh;background:#161b22;border-left:1px solid #30363d;z-index:100;transform:translateX(100%);transition:transform .25s;overflow-y:auto;padding:20px}
#drawer.open{transform:translateX(0)}
#mask{position:fixed;top:0;left:0;width:100%;height:100%;background:rgba(0,0,0,.5);z-index:99;display:none}
#mask.on{display:block}
#drawer h2{font-size:14px;margin-bottom:8px;color:#f0883e}
.tabs{display:flex;gap:8px;margin-bottom:12px;border-bottom:1px solid #21262d;padding-bottom:8px}
.tab{padding:4px 12px;border:1px solid #30363d;border-radius:4px;cursor:pointer;font-size:12px;background:#0d1117;color:#8b949e}
.tab.on{background:#1f6feb;color:#fff;border-color:#1f6feb}
.pane{display:none}.pane.on{display:block}
pre{background:#0d1117;border:1px solid #30363d;border-radius:4px;padding:12px;font-size:12px;white-space:pre-wrap;word-break:break-all;max-height:60vh;overflow:auto}
/* Messages tab */
.msg-item{border:1px solid #21262d;border-radius:4px;margin-bottom:4px;overflow:hidden}
.msg-header{display:flex;align-items:center;gap:8px;padding:6px 10px;cursor:pointer;font-size:12px;background:#0d1117}
.msg-header:hover{background:#161b22}
.msg-role{display:inline-block;padding:1px 6px;border-radius:3px;font-size:11px;font-weight:600;text-transform:uppercase;flex-shrink:0;min-width:60px;text-align:center}
.msg-role.user{background:#1f6feb22;color:#58a6ff;border:1px solid #1f6feb44}
.msg-role.assistant{background:#3fb95022;color:#3fb950;border:1px solid #3fb95044}
.msg-role.tool{background:#f0883e22;color:#f0883e;border:1px solid #f0883e44}
.msg-preview{color:#8b949e;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;flex:1;font-size:11px}
.msg-body{padding:10px;background:#0d1117;border-top:1px solid #21262d;font-size:12px;white-space:pre-wrap;word-break:break-word;font-family:ui-monospace,monospace;color:#c9d1d9;max-height:350px;overflow:auto;display:none}
.msg-body.open{display:block}
.msg-arrow{color:#484f58;font-size:10px;flex-shrink:0;transition:transform .15s}
.msg-arrow.open{transform:rotate(90deg)}
.msg-count{font-size:11px;color:#484f58;margin-bottom:6px}
.meta{display:flex;gap:12px;flex-wrap:wrap;margin-bottom:8px;font-size:12px;color:#8b949e}
#cache-summary{display:flex;flex-wrap:wrap;gap:10px;margin-bottom:14px}
.cache-card{padding:12px 16px;background:#161b22;border:1px solid #30363d;border-radius:8px;min-width:230px;flex:1}
.cache-card strong{font-size:21px;display:block;margin:4px 0;color:#79c0ff}
.cache-card small{color:#a4b1bf}
.hit{color:#79c0ff;font-variant-numeric:tabular-nums;white-space:nowrap}
.controls{display:flex;align-items:center;margin-bottom:12px}
.close{position:absolute;top:12px;right:16px;cursor:pointer;font-size:20px;color:#8b949e;background:none;border:none}
.close:hover{color:#f85149}
</style>
</head>
<body>
<h1>Proxy Inspector</h1>
<div class="controls">
  <button class="btn" id="btn-refresh" type="button">Refresh</button>
  <a class="btn" href="/proxy-usage" rel="noreferrer" target="_blank">Token Usage</a>
  <button class="btn btn-danger" id="btn-clear" type="button">Clear All</button>
</div>
<p id="hint">最近 200 条请求 · 仅按上报缓存数据的输入 Token 加权</p>
<div id="cache-summary"></div>
<table><thead><tr>
  <th>Time</th><th>Agent</th><th>Method</th><th>Model</th><th>St</th><th class="size">输入 / 输出</th><th class="size">命中 Token</th><th class="size">缓存命中率</th><th class="size">去重条数</th><th class="size">Req</th><th class="size">Resp</th><th></th>
</tr></thead><tbody id="list"></tbody></table>
<div id="pager"></div>
<div id="mask"></div>
<div id="drawer">
  <button class="close" id="btn-close" type="button">✕</button>
  <h2 id="dtitle"></h2>
  <div class="meta" id="dmeta"></div>
  <div class="tabs">
    <div class="tab on" data-tab="request">Request</div>
    <div class="tab" data-tab="unified">Unified</div>
    <div class="tab" data-tab="response">Response</div>
    <div class="tab" data-tab="events">SSE Events</div>
    <div class="tab" data-tab="messages">Messages</div>
  </div>
  <div class="pane on" id="preq"><pre></pre></div>
  <div class="pane" id="punified"><pre></pre></div>
  <div class="pane" id="presp"><pre></pre></div>
  <div class="pane" id="pevents"><pre></pre></div>
  <div class="pane" id="pmsg"><div id="msgcnt"></div><div id="msglist"></div></div>
</div>
<script nonce="__CSP_NONCE__">
let auto=setInterval(loadList,3000);
function sc(s){return s<400?'s-ok':'s-err'}
const AGENT_CLASSES={gemini:'a-gemini',codex:'a-codex',claude:'a-claude',cursor:'a-cursor'};
function ac(a){return Object.prototype.hasOwnProperty.call(AGENT_CLASSES,a)?AGENT_CLASSES[a]:'a-unknown'}
function fs(n){return n>1024?(n/1024).toFixed(1)+'KB':n+'B'}
function reported(c){return c.prompt_tokens>0 && (c.cache_reported===true || c.cache_hit_tokens>0)}
function rate(hit,total){return total>0?(100*hit/total).toFixed(2)+'%':'未上报'}
function cacheRate(c){return reported(c)?rate(c.cache_hit_tokens,c.prompt_tokens):c.status===0?'进行中':c.prompt_tokens>0?'未上报':'—'}
function counter(n){return Number(n||0).toLocaleString('en-US')}
function asText(v){if(v===undefined||v===null)return '';if(typeof v==='string')return v;try{return JSON.stringify(v)}catch(e){return String(v)}}
function el(tag,cls,text){const e=document.createElement(tag);if(cls)e.className=cls;if(text!==undefined)e.textContent=asText(text);return e}
function td(text,cls){return el('td',cls||'',text)}
function fetchOpts(extra){return Object.assign({cache:'no-store',credentials:'same-origin',headers:{'X-AIPMC-Inspect':'1'}},extra||{})}
function savings(d){
  return counter(d.chars)+' 字符 · 约 '+counter(Math.round(d.chars/2))+' Token';
}
function renderCache(rows,enabled){
  const root=document.getElementById('cache-summary');
  root.replaceChildren();
  for(const agent of ['全部','Claude','Codex']){
    const group=rows.filter(c=>c.prompt_tokens>0 && (agent==='全部'||c.agent===agent.toLowerCase()));
    const known=group.filter(reported);
    const input=known.reduce((n,c)=>n+c.prompt_tokens,0);
    const hit=known.reduce((n,c)=>n+c.cache_hit_tokens,0);
    const card=el('div','cache-card',agent+' · 缓存命中率');
    const value=el('strong','',group.length?rate(hit,input):'暂无数据');
    const detail=el('small','',(input?counter(hit)+' / '+counter(input)+' 输入 Token · ':'')+'已上报 '+known.length+' / '+group.length+' 次');
    card.append(value,detail);
    root.append(card);
  }
  const totals={blocks:0,chars:0};
  for(const row of rows){
    if(row.dedup){totals.blocks+=row.dedup.blocks;totals.chars+=row.dedup.chars}
  }
  const card=el('div','cache-card','讨论去重 · '+rows.length+' 次请求');
  card.title='按当前列表逐请求累计，同一历史可能重复计入。按每 2 个字符约 1 Token 粗估。';
  card.append(el('strong','',counter(totals.blocks)+' 条'),el('small','','节省 '+savings(totals)));
  root.append(card);
}
function tf(s){if(!s)return '(empty)';try{return JSON.stringify(JSON.parse(s),null,2)}catch(e){return String(s)}}
async function loadList(){
  const r=await fetch('/__proxy/capture?per_page=200',fetchOpts());
  if(!r.ok)return;
  const d=await r.json();
  const rows=d.captures||[];
  renderCache(rows,d.dedup_enabled);
  const tbody=document.getElementById('list');
  tbody.replaceChildren();
  for(const c of rows){
    const tr=el('tr');
    tr.append(
      td(c.time),
      td(c.agent,ac(c.agent)),
      td(c.method),
      td(c.model),
      td(c.status,sc(c.status)),
      td(c.prompt_tokens||c.completion_tokens?counter(c.prompt_tokens)+' / '+counter(c.completion_tokens):'—','size'),
      td(reported(c)?counter(c.cache_hit_tokens):'—','size'),
      td(cacheRate(c),'size hit'),
      td(c.dedup?.enabled?counter(c.dedup.blocks):'—','size'),
      td(fs(c.req_size),'size'),
      td(fs(c.resp_size),'size')
    );
    const act=td('');
    const btn=el('button','btn','View');
    btn.type='button';
    btn.addEventListener('click',()=>{loadDetail(c.id)});
    act.append(btn);
    tr.append(act);
    tbody.append(tr);
  }
}
async function loadDetail(id){
  const r=await fetch('/__proxy/capture?id='+encodeURIComponent(id),fetchOpts());
  if(!r.ok)return;
  const c=await r.json();
  document.getElementById('dtitle').textContent=c.method+' '+c.path;
  const meta=document.getElementById('dmeta');
  meta.replaceChildren();
  for(const text of [c.agent,c.time,'Model: '+c.model,c.duration,'Status: '+c.status]){
    meta.append(el('span','',text));
  }
  const stat=el('span');
  stat.textContent='缓存命中率 '+cacheRate(c)+(reported(c)?' · 命中 '+counter(c.cache_hit_tokens)+' · 未命中 '+counter(c.prompt_tokens-c.cache_hit_tokens):'');
  if(c.dedup?.enabled)stat.textContent+=' · 讨论去重 '+counter(c.dedup.blocks)+' 条 · 节省 '+savings(c.dedup);
  meta.append(stat);
  document.querySelector('#preq pre').textContent=tf(c.req_body);
  document.querySelector('#punified pre').textContent=tf(c.req_unified||'(not captured)');
  document.querySelector('#presp pre').textContent=tf(c.resp_body);
  document.querySelector('#pevents pre').textContent=tf(c.resp_events||'(not captured)');
  renderMessages(c);
  switchTab('request');
  openDrawer();
}
function switchTab(n){
  document.querySelectorAll('.tab').forEach(t=>t.classList.toggle('on',t.dataset.tab===n));
  document.querySelectorAll('.pane').forEach(p=>p.classList.remove('on'));
  var m={'request':'preq','unified':'punified','response':'presp','events':'pevents','messages':'pmsg'};
  const pane=document.getElementById(m[n]||'preq');
  if(pane)pane.classList.add('on');
}
function openDrawer(){document.getElementById('drawer').classList.add('open');document.getElementById('mask').classList.add('on')}
function closeDrawer(){document.getElementById('drawer').classList.remove('open');document.getElementById('mask').classList.remove('on')}
// -- Messages tab --
// Extract normalized {role, content, toolCallID, toolCalls} from unified or raw JSON.
function extractMessages(c){
  // 1) UnifiedRequest path (Gemini/Codex/non-passthrough Claude)
  if(c.req_unified){
    try{
      var u=JSON.parse(c.req_unified);
      var umsgs=u.Messages||u.messages;if(umsgs&&Array.isArray(umsgs)) return umsgs.map(function(m,i){
        return {role:m.Role||m.role||'?',content:m.Content||m.content||'',thinking:m.Thinking||'',toolCallID:m.ToolCallID||'',toolCalls:m.ToolCalls||null,idx:i+1};
      });
    }catch(e){}
  }
  // 2) Raw body fallback — support Anthropic / OpenAI / Gemini / Codex formats
  if(!c.req_body) return [];
  try{
    var raw=JSON.parse(c.req_body);
    // Anthropic passthrough / OpenAI chat-completions: top-level "messages"
    if(raw.messages&&Array.isArray(raw.messages)){
      return raw.messages.map(function(m,i){
        var content=m.content;
        if(Array.isArray(content)){
          // Anthropic content-block array: [{type:"text",text:"..."},{type:"tool_use",...}]
          content=content.map(function(b){if(b.type==="tool_result")return b.type+"("+(b.tool_use_id||"")+"): "+JSON.stringify(b.content);if(b.type==="tool_use")return b.type+"("+(b.name||"")+"): "+JSON.stringify(b.input||"");return b.text||(b.type+"("+(b.name||b.id||"")+")");}).join('\n');
        }
        return {role:m.role||'?',content:content||'',idx:i+1};
      });
    }
    // Gemini: "contents" array
    if(raw.contents&&Array.isArray(raw.contents)){
      return raw.contents.map(function(m,i){
        var text='';
        if(m.parts&&Array.isArray(m.parts)) text=m.parts.map(function(p){return p.text||'';}).join('\n');
        return {role:m.role||'?',content:text,idx:i+1};
      });
    }
    // Codex Responses API: "input" array
    if(raw.input&&Array.isArray(raw.input)){
      return raw.input.map(function(m,i){
        var role=m.role||'?';
        var content=m.content||'';
        if(m.type==="function_call"){role='assistant';content='call: '+m.name}else if(m.type==="function_call_output"){role='tool';content='result: '+String(m.output||'').slice(0,200)}
        else if(Array.isArray(content)) content=content.map(function(b){return b.text||'';}).join('\n');
        return {role:role,content:content,idx:i+1};
      });
    }
  }catch(e){}
  return [];
}
function messagePreview(m){
  var content=asText(m.content);
  var preview=content.replace(/\n/g,' ').replace(/\s+/g,' ').trim();
  if(preview.length>80) preview=preview.slice(0,80)+'…';
  if(!preview){
    var thinking=asText(m.thinking);
    if(thinking) preview='[thinking '+(thinking.length>60?thinking.slice(0,60)+'…':thinking)+']';
  }
  if(!preview&&Array.isArray(m.toolCalls)&&m.toolCalls.length){
    var tcs=m.toolCalls.map(function(t){return asText(t&&(t.Name||t.name))||'?';});
    preview='[call: '+tcs.join(',')+']';
  }
  if(!preview&&m.toolCallID) preview='[tool result: '+asText(m.toolCallID)+']';
  if(!preview) preview='(empty)';
  return preview;
}
function messageBody(m){
  var body=asText(m.content);
  if(m.thinking) body+='\n\n[thinking]\n'+asText(m.thinking);
  if(Array.isArray(m.toolCalls)&&m.toolCalls.length){
    body+='\n\n[tool calls]\n';
    for(const t of m.toolCalls){
      const name=asText(t&&(t.Name||t.name))||'?';
      const args=t&&(t.Arguments!==undefined?t.Arguments:t.arguments);
      body+=name+'('+asText(args)+')\n';
    }
  }
  if(m.toolCallID) body+='\n\n[tool_call_id]\n'+asText(m.toolCallID);
  return body;
}
function roleClass(role){
  const r=asText(role).toLowerCase();
  return (r==='user'||r==='assistant'||r==='tool'||r==='system')?'msg-role '+r:'msg-role';
}
function renderMessages(c){
  var msgs=extractMessages(c);
  var cnt=document.getElementById('msgcnt');
  var list=document.getElementById('msglist');
  list.replaceChildren();
  if(!msgs.length){cnt.textContent='(no messages)';return;}
  cnt.textContent=msgs.length+' messages';
  for(const m of msgs){
    const item=el('div','msg-item');
    const header=el('div','msg-header');
    const arrow=el('span','msg-arrow','▶');
    const role=asText(m.role||'?');
    const roleSpan=el('span',roleClass(role),'#'+m.idx+' '+role);
    const preview=el('span','msg-preview',messagePreview(m));
    header.append(arrow,roleSpan,preview);
    const body=el('div','msg-body',messageBody(m));
    header.addEventListener('click',()=>{body.classList.toggle('open');arrow.classList.toggle('open')});
    item.append(header,body);
    list.append(item);
  }
}
document.getElementById('btn-refresh').addEventListener('click',loadList);
document.getElementById('btn-clear').addEventListener('click',clearAll);
document.getElementById('btn-close').addEventListener('click',closeDrawer);
document.getElementById('mask').addEventListener('click',closeDrawer);
document.querySelectorAll('.tab').forEach(t=>t.addEventListener('click',()=>switchTab(t.dataset.tab)));
async function clearAll(){
  if(confirm('Clear?')){
    await fetch('/__proxy/capture/clear',fetchOpts({method:'POST'}));
    loadList();
  }
}
loadList();
</script>
</body>
</html>`

// =============================================================================
