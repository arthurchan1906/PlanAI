package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"aipmc/u"
)

// TokenUsageRecord captures token consumption for a single LLM API call.
type TokenUsageRecord struct {
	Time                string `json:"time"`
	Agent               string `json:"agent"`
	Model               string `json:"model"`
	PromptTokens        int    `json:"prompt_tokens"`
	CompletionTokens    int    `json:"completion_tokens"`
	CacheReported       bool   `json:"cache_reported"`
	CacheHitTokens      int    `json:"cache_hit_tokens"`
	CacheCreationTokens int    `json:"cache_creation_tokens"`
}

// In-memory ring buffer — same pattern as captureLog in inspect.go.
var (
	tokenUsageMu  sync.Mutex
	tokenUsageLog []TokenUsageRecord
	maxTokenUsage = 5000
	tokenUsageAgg TokenUsageAggregate
)

// TokenUsageAggregate holds running totals.
type TokenUsageAggregate struct {
	CacheReportedCalls       int `json:"cache_reported_calls"`
	CacheReportedInput       int `json:"cache_reported_input_tokens"`
	TotalPromptTokens        int `json:"total_prompt_tokens"`
	TotalCompletionTokens    int `json:"total_completion_tokens"`
	TotalCacheHitTokens      int `json:"total_cache_hit_tokens"`
	TotalCacheCreationTokens int `json:"total_cache_creation_tokens"`
	TotalCalls               int `json:"total_calls"`
}

// RecordTokenUsage appends a token usage record to the in-memory ring buffer.
func RecordTokenUsage(r TokenUsageRecord) {
	if r.PromptTokens == 0 && r.CompletionTokens == 0 {
		return
	}

	tokenUsageMu.Lock()
	defer tokenUsageMu.Unlock()

	r.Time = time.Now().Format("15:04:05.000")
	tokenUsageLog = append(tokenUsageLog, r)
	if len(tokenUsageLog) > maxTokenUsage {
		tokenUsageLog = tokenUsageLog[len(tokenUsageLog)-maxTokenUsage:]
	}

	tokenUsageAgg.TotalPromptTokens += r.PromptTokens
	tokenUsageAgg.TotalCompletionTokens += r.CompletionTokens
	tokenUsageAgg.TotalCacheHitTokens += r.CacheHitTokens
	tokenUsageAgg.TotalCacheCreationTokens += r.CacheCreationTokens
	if r.CacheReported {
		tokenUsageAgg.CacheReportedCalls++
		tokenUsageAgg.CacheReportedInput += r.PromptTokens
	}
	tokenUsageAgg.TotalCalls++
}

// TokenUsageSnapshot returns a copy of all buffered records + aggregate.
func TokenUsageSnapshot() ([]TokenUsageRecord, TokenUsageAggregate) {
	tokenUsageMu.Lock()
	defer tokenUsageMu.Unlock()

	entries := make([]TokenUsageRecord, len(tokenUsageLog))
	copy(entries, tokenUsageLog)
	agg := tokenUsageAgg
	return entries, agg
}

// Preserve explicit zeros: absence of a cache field does not mean a miss.
type wireUsage struct {
	Input   *int `json:"input_tokens"`
	Output  *int `json:"output_tokens"`
	Created *int `json:"cache_creation_input_tokens"`
	Read    *int `json:"cache_read_input_tokens"`
	Hit     *int `json:"prompt_cache_hit_tokens"`
	Details struct {
		Cached *int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	PromptDetails struct {
		Cached *int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (w wireUsage) cached() (int, bool) {
	for _, n := range []*int{w.Details.Cached, w.Hit, w.PromptDetails.Cached, w.Read} {
		if n != nil {
			return *n, true
		}
	}
	return 0, false
}

// nativeUsageAcc incrementally accumulates token usage from JSON or SSE lines,
// so long streamed responses keep their final usage even when the display
// capture buffer is truncated.
type nativeUsageAcc struct {
	res       UnifiedUsage
	anthropic bool
}

func (a *nativeUsageAcc) feedJSON(data string) {
	data = strings.TrimSpace(data)
	if data == "" || !strings.Contains(data, `"usage"`) {
		return
	}
	var event struct {
		Usage   *wireUsage `json:"usage"`
		Message struct {
			Usage *wireUsage `json:"usage"`
		} `json:"message"`
		Response struct {
			Usage *wireUsage `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal([]byte(data), &event) != nil {
		return
	}
	for _, v := range []*wireUsage{event.Message.Usage, event.Response.Usage, event.Usage} {
		if v == nil {
			continue
		}
		if v.Input != nil {
			a.res.PromptTokens = *v.Input
		}
		if v.Output != nil {
			a.res.CompletionTokens = *v.Output
		}
		if v.Created != nil {
			a.res.CacheCreationTokens = *v.Created
		}
		if n, ok := v.cached(); ok {
			a.res.CacheReported = true
			a.res.CacheHitTokens = n
		}
	}
}

// feedLine consumes one SSE / JSON line.
func (a *nativeUsageAcc) feedLine(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	if data, ok := strings.CutPrefix(line, "data:"); ok {
		a.feedJSON(strings.TrimSpace(data))
		return
	}
	a.feedJSON(line)
}

func (a *nativeUsageAcc) result() UnifiedUsage {
	res := a.res
	if a.anthropic {
		res.PromptTokens += res.CacheHitTokens + res.CacheCreationTokens
	}
	return res
}

// sseLineFeed splits streamed bytes into lines (bounded per-line buffer) and
// feeds them to a nativeUsageAcc while the stream is relayed.
type sseLineFeed struct {
	acc  nativeUsageAcc
	buf  []byte
	over bool
}

const sseFeedMaxLine = 4 << 20

func newSSELineFeed(anthropic bool) *sseLineFeed {
	return &sseLineFeed{acc: nativeUsageAcc{anthropic: anthropic}}
}

func (f *sseLineFeed) write(p []byte) {
	for len(p) > 0 {
		nl := bytes.IndexByte(p, '\n')
		var seg []byte
		if nl >= 0 {
			seg, p = p[:nl], p[nl+1:]
		} else {
			seg, p = p, nil
		}
		if !f.over {
			if len(f.buf)+len(seg) > sseFeedMaxLine {
				f.over = true
				f.buf = f.buf[:0]
			} else {
				f.buf = append(f.buf, seg...)
			}
		}
		if nl >= 0 {
			if !f.over {
				f.acc.feedLine(string(f.buf))
			}
			f.buf = f.buf[:0]
			f.over = false
		}
	}
}

func (f *sseLineFeed) result() UnifiedUsage {
	if !f.over && len(f.buf) > 0 {
		f.acc.feedLine(string(f.buf))
		f.buf = f.buf[:0]
	}
	return f.acc.result()
}

// Native Messages reports uncached input, reads and writes separately.
// Responses includes cache hits in input_tokens. Prefer the final reported value of each field, so
// merge fields across events without adding successive message_delta totals.
func nativeUsage(body string, anthropic bool) UnifiedUsage {
	acc := nativeUsageAcc{anthropic: anthropic}
	body = strings.TrimSpace(body)
	if strings.HasPrefix(body, "{") {
		acc.feedJSON(body)
		return acc.result()
	}
	for line := range strings.SplitSeq(body, "\n") {
		acc.feedLine(line)
	}
	return acc.result()
}

func (o *OpenAIUsage) UnmarshalJSON(b []byte) error {
	var v struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
		Total      int `json:"total_tokens"`
		wireUsage
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*o = OpenAIUsage{PromptTokens: v.Prompt, CompletionTokens: v.Completion, TotalTokens: v.Total}
	o.CacheHitTokens, o.CacheReported = v.cached()
	return nil
}

func (o *OpenAIUsage) unifiedUsage() UnifiedUsage {
	if o == nil {
		return UnifiedUsage{}
	}
	return UnifiedUsage{PromptTokens: o.PromptTokens, CompletionTokens: o.CompletionTokens, TotalTokens: o.PromptTokens + o.CompletionTokens, CacheHitTokens: o.CacheHitTokens, CacheReported: o.CacheReported}
}

// All proxy protocols publish the same counters to capture, tokens and logs.
func recordUsage(r *http.Request, capID, agent, sessionID, model string, start time.Time, v UnifiedUsage) {
	known := v.CacheReported && v.PromptTokens > 0 && v.CacheHitTokens >= 0 && v.CacheHitTokens <= v.PromptTokens
	rec := TokenUsageRecord{Agent: agent, Model: model, PromptTokens: v.PromptTokens, CompletionTokens: v.CompletionTokens, CacheCreationTokens: v.CacheCreationTokens, CacheReported: known}
	extra := ""
	if known {
		rec.CacheHitTokens = v.CacheHitTokens
		extra = fmt.Sprintf(" cache_hit=%d cache_create=%d", v.CacheHitTokens, v.CacheCreationTokens)
	}
	RecordTokenUsage(rec)
	recordHourly(rec)
	setCaptureUsage(capID, rec)
	u.LogShared("LLM", "agent=%s session=%s model=%s in_tok=%d out_tok=%d%s injected=%s lat=%.1fs", agent, sessionID, model, v.PromptTokens, v.CompletionTokens, extra, injectedFlag(r), time.Since(start).Seconds())
}
