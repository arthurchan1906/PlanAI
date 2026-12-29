package proxy

import (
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

// Native Messages reports uncached input, reads and writes separately.
// Responses includes cache hits in input_tokens. Prefer the final reported value of each field, so
// merge fields across events without adding successive message_delta totals.
func nativeUsage(body string, anthropic bool) UnifiedUsage {
	var result UnifiedUsage
	parse := func(data string) {
		if !strings.Contains(data, `"usage"`) {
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
				result.PromptTokens = *v.Input
			}
			if v.Output != nil {
				result.CompletionTokens = *v.Output
			}
			if v.Created != nil {
				result.CacheCreationTokens = *v.Created
			}
			if n, ok := v.cached(); ok {
				result.CacheReported = true
				result.CacheHitTokens = n
			}
		}
	}
	body = strings.TrimSpace(body)
	if strings.HasPrefix(body, "{") {
		parse(body)
	} else {
		for line := range strings.SplitSeq(body, "\n") {
			if data, ok := strings.CutPrefix(line, "data:"); ok {
				parse(strings.TrimSpace(data))
			}
		}
	}
	if anthropic {
		result.PromptTokens += result.CacheHitTokens + result.CacheCreationTokens
	}
	return result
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
