package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID            = "mytoken-model-benchmark"
	kvCollection        = "benchmark_state"
	kvStoreKey          = "store"
	defaultOpenRouterURL = "https://openrouter.ai/api/v1/models"
	defaultLiteLLMURL    = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"

	fingerprintPrompt = `Respond ONLY with a single raw JSON object (no markdown, no explanation) matching this exact schema: {"sum": <integer equal to 37*101+4>, "reverse": "<the exact reverse of string myToken>", "ok": true}`
)

// BenchTarget defines an upstream channel endpoint and model to benchmark.
type BenchTarget struct {
	ID         string `json:"id"`
	ProviderID string `json:"provider_id,omitempty"`
	Name       string `json:"name"`
	Protocol   string `json:"protocol"` // openai_chat | anthropic_messages
	BaseURL    string `json:"base_url"`
	APIKey     string `json:"api_key"`
	Model      string `json:"model"`
	Enabled    bool   `json:"enabled"`
}

// BenchResult records one benchmark + anti-downgrade fingerprint probe run.
type BenchResult struct {
	TargetID         string    `json:"target_id"`
	TargetName       string    `json:"target_name"`
	Model            string    `json:"model"`
	ReportedModel    string    `json:"reported_model,omitempty"`
	OK               bool      `json:"ok"`
	StatusCode       int       `json:"status_code"`
	TTFTMs           int64     `json:"ttft_ms"`
	TotalMs          int64     `json:"total_ms"`
	OutputTokens     int64     `json:"output_tokens"`
	TokensPerSec     float64   `json:"tokens_per_sec"`
	IntegrityScore   int       `json:"integrity_score"` // 0..100
	IntegrityVerdict string    `json:"integrity_verdict"` // PASS | SUSPECT | FAIL
	IntegrityReason  string    `json:"integrity_reason"`
	Error            string    `json:"error,omitempty"`
	CheckedAt        time.Time `json:"checked_at"`
}

// TargetStats tracks rolling availability and latency averages per target.
type TargetStats struct {
	Runs          int64       `json:"runs"`
	Successes     int64       `json:"successes"`
	AvgTTFTMs     float64     `json:"avg_ttft_ms"`
	AvgTPS        float64     `json:"avg_tps"`
	LastResult    BenchResult `json:"last_result"`
}

// PriceDiffItem compares a model's local baseline price against an upstream public catalog.
type PriceDiffItem struct {
	Model          string  `json:"model"`
	LocalInput1M   float64 `json:"local_input_1m"`
	LocalOutput1M  float64 `json:"local_output_1m"`
	RemoteInput1M  float64 `json:"remote_input_1m"`
	RemoteOutput1M float64 `json:"remote_output_1m"`
	Status         string  `json:"status"` // MATCH | CHANGED | NEW
	DeltaPct       float64 `json:"delta_pct"`
}

// BenchmarkState is persisted in plugin KV storage.
type BenchmarkState struct {
	PricingSource   string                 `json:"pricing_source"` // openrouter | litellm
	PricingURL      string                 `json:"pricing_url"`
	TimeoutSeconds  int                    `json:"timeout_seconds"`
	Targets         []BenchTarget          `json:"targets"`
	Stats           map[string]TargetStats `json:"stats"`
	PriceDiffs      []PriceDiffItem        `json:"price_diffs,omitempty"`
	LastPriceSyncAt *time.Time             `json:"last_price_sync_at,omitempty"`
	PelicanBatches  []PelicanBatch         `json:"pelican_batches,omitempty"`
}

// Reference local baseline pricing (USD / 1M tokens) matching myToken defaults.
var baselinePricesPer1M = map[string][2]float64{
	"gpt-4o":              {2.50, 10.00},
	"gpt-4o-mini":         {0.15, 0.60},
	"o3":                  {2.00, 8.00},
	"o3-mini":             {1.10, 4.40},
	"claude-sonnet-4-6":   {3.00, 15.00},
	"claude-opus-4-6":     {15.00, 75.00},
	"claude-haiku-4-5":    {1.00, 5.00},
	"gemini-2.5-pro":      {1.25, 10.00},
	"gemini-2.5-flash":    {0.15, 0.60},
	"deepseek-chat":       {0.27, 1.10},
	"deepseek-reasoner":   {0.55, 2.19},
	"qwen-plus":           {0.40, 1.20},
	"qwen-max":            {1.60, 6.40},
}

func defaultBenchState() BenchmarkState {
	return BenchmarkState{
		PricingSource:  "openrouter",
		TimeoutSeconds: 25,
		Stats:          make(map[string]TargetStats),
	}
}

// BenchmarkPlugin implements CronHandler and UIHandler.
type BenchmarkPlugin struct {
	mu         sync.RWMutex
	state      BenchmarkState
	loaded     bool
	httpClient *http.Client
	nowFn      func() time.Time
}

// NewBenchmarkPlugin constructs a new BenchmarkPlugin.
func NewBenchmarkPlugin() *BenchmarkPlugin {
	return &BenchmarkPlugin{
		state:      defaultBenchState(),
		httpClient: &http.Client{Timeout: 30 * time.Second},
		nowFn:      time.Now,
	}
}

// Handler wires the Sidecar SDK capabilities.
func (p *BenchmarkPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Cron: p,
		UI:   p,
		OnInit: func(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
			p.ensureLoaded(ctx, host)
			p.applyBootstrapConfig(cfg)
			return nil
		},
		OnHealth: func(context.Context) error { return nil },
	}
}

func (p *BenchmarkPlugin) applyBootstrapConfig(raw map[string]any) {
	if len(raw) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := raw["pricing_source"].(string); ok && strings.TrimSpace(s) != "" {
		p.state.PricingSource = strings.ToLower(strings.TrimSpace(s))
	}
	if n, ok := asInt(raw["timeout_seconds"]); ok && n >= 5 && n <= 120 {
		p.state.TimeoutSeconds = n
	}
}

func (p *BenchmarkPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	p.mu.RLock()
	if p.loaded {
		p.mu.RUnlock()
		return
	}
	p.mu.RUnlock()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loaded {
		return
	}
	p.loaded = true
	if host == nil {
		return
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollection, kvStoreKey); err == nil && found && len(raw) > 0 {
		var saved BenchmarkState
		if json.Unmarshal(raw, &saved) == nil {
			if saved.Stats == nil {
				saved.Stats = make(map[string]TargetStats)
			}
			if saved.TimeoutSeconds <= 0 {
				saved.TimeoutSeconds = 25
			}
			if saved.PricingSource == "" {
				saved.PricingSource = "openrouter"
			}
			p.state = saved
		}
	}
}

func (p *BenchmarkPlugin) persistState(ctx context.Context, host *sidecar.HostClient) error {
	if host == nil {
		return nil
	}
	p.mu.RLock()
	raw, err := json.Marshal(p.state)
	p.mu.RUnlock()
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvStoreKey, raw, nil, 0)
	return err
}

// RunCron executes scheduled periodic benchmark sweeps.
func (p *BenchmarkPlugin) RunCron(ctx context.Context, taskName string) error {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	if taskName == "benchmark_sweep" {
		p.RunAllBenchmarks(ctx, host)
	}
	return nil
}

// RunAllBenchmarks sweeps all enabled targets concurrently and records rolling stats.
func (p *BenchmarkPlugin) RunAllBenchmarks(ctx context.Context, host *sidecar.HostClient) []BenchResult {
	p.mu.RLock()
	targets := append([]BenchTarget(nil), p.state.Targets...)
	timeoutSec := p.state.TimeoutSeconds
	p.mu.RUnlock()
	if timeoutSec <= 0 {
		timeoutSec = 25
	}

	var (
		wg      sync.WaitGroup
		resMu   sync.Mutex
		results []BenchResult
	)
	for _, tgt := range targets {
		if !tgt.Enabled {
			continue
		}
		wg.Add(1)
		go func(t BenchTarget) {
			defer wg.Done()
			tCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
			res := p.RunTargetBenchmark(tCtx, t)
			cancel()
			p.recordTargetResult(res)
			resMu.Lock()
			results = append(results, res)
			resMu.Unlock()
		}(tgt)
	}
	wg.Wait()
	_ = p.persistState(ctx, host)
	return results
}

func (p *BenchmarkPlugin) recordTargetResult(res BenchResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state.Stats == nil {
		p.state.Stats = make(map[string]TargetStats)
	}
	st := p.state.Stats[res.TargetID]
	st.Runs++
	if res.OK {
		st.Successes++
		n := float64(st.Successes)
		st.AvgTTFTMs = st.AvgTTFTMs + (float64(res.TTFTMs)-st.AvgTTFTMs)/n
		st.AvgTPS = st.AvgTPS + (res.TokensPerSec-st.AvgTPS)/n
	}
	st.LastResult = res
	p.state.Stats[res.TargetID] = st
}

// RunTargetBenchmark measures real streaming TTFT, tok/s throughput, and runs the anti-downgrade probe.
func (p *BenchmarkPlugin) RunTargetBenchmark(ctx context.Context, tgt BenchTarget) BenchResult {
	start := p.nowFn()
	res := BenchResult{
		TargetID:   tgt.ID,
		TargetName: tgt.Name,
		Model:      tgt.Model,
		CheckedAt:  start.UTC(),
	}

	base := strings.TrimRight(strings.TrimSpace(tgt.BaseURL), "/")
	if base == "" {
		res.Error = "missing base_url"
		res.IntegrityVerdict = "FAIL"
		res.IntegrityReason = res.Error
		return res
	}

	proto := strings.ToLower(strings.TrimSpace(tgt.Protocol))
	if proto == "" {
		proto = "openai_chat"
	}

	var (
		endpoint string
		bodyRaw  []byte
		headers  = map[string]string{"Content-Type": "application/json"}
	)
	if proto == "anthropic_messages" {
		if strings.HasSuffix(base, "/v1/messages") {
			endpoint = base
		} else if strings.HasSuffix(base, "/v1") {
			endpoint = base + "/messages"
		} else {
			endpoint = base + "/v1/messages"
		}
		bodyRaw, _ = json.Marshal(map[string]any{
			"model":       tgt.Model,
			"max_tokens":  160,
			"temperature": 0,
			"stream":      true,
			"messages": []map[string]any{
				{"role": "user", "content": fingerprintPrompt},
			},
		})
		headers["anthropic-version"] = "2023-06-01"
		if tgt.APIKey != "" {
			headers["x-api-key"] = tgt.APIKey
		}
	} else {
		if strings.HasSuffix(base, "/chat/completions") {
			endpoint = base
		} else if strings.HasSuffix(base, "/v1") {
			endpoint = base + "/chat/completions"
		} else {
			endpoint = base + "/v1/chat/completions"
		}
		bodyRaw, _ = json.Marshal(map[string]any{
			"model":          tgt.Model,
			"max_tokens":     160,
			"temperature":    0,
			"stream":         true,
			"stream_options": map[string]any{"include_usage": true},
			"messages": []map[string]any{
				{"role": "user", "content": fingerprintPrompt},
			},
		})
		if tgt.APIKey != "" {
			headers["Authorization"] = "Bearer " + tgt.APIKey
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyRaw))
	if err != nil {
		res.Error = err.Error()
		res.IntegrityVerdict = "FAIL"
		res.IntegrityReason = err.Error()
		return res
	}
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		res.TotalMs = p.nowFn().Sub(start).Milliseconds()
		res.Error = err.Error()
		res.IntegrityVerdict = "FAIL"
		res.IntegrityReason = "请求失败: " + err.Error()
		return res
	}
	defer resp.Body.Close()

	res.StatusCode = resp.StatusCode
	if resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		res.TotalMs = p.nowFn().Sub(start).Milliseconds()
		res.Error = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawErr)))
		res.IntegrityVerdict = "FAIL"
		res.IntegrityReason = res.Error
		return res
	}

	var (
		textBuf       strings.Builder
		firstTokenAt  time.Time
		reportedModel string
		outTokens     int64
	)

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64*1024), 2<<20)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "" || data == "[DONE]" {
				continue
			}
			if proto == "anthropic_messages" {
				var ev struct {
					Type    string `json:"type"`
					Message *struct {
						Model string `json:"model"`
					} `json:"message"`
					Delta *struct {
						Text string `json:"text"`
					} `json:"delta"`
					Usage *struct {
						OutputTokens int64 `json:"output_tokens"`
					} `json:"usage"`
				}
				if json.Unmarshal([]byte(data), &ev) == nil {
					if ev.Message != nil && ev.Message.Model != "" {
						reportedModel = ev.Message.Model
					}
					if ev.Delta != nil && ev.Delta.Text != "" {
						if firstTokenAt.IsZero() {
							firstTokenAt = p.nowFn()
						}
						textBuf.WriteString(ev.Delta.Text)
					}
					if ev.Usage != nil && ev.Usage.OutputTokens > 0 {
						outTokens = ev.Usage.OutputTokens
					}
				}
			} else {
				var chunk struct {
					Model   string `json:"model"`
					Choices []struct {
						Delta struct {
							Content string `json:"content"`
						} `json:"delta"`
					} `json:"choices"`
					Usage *struct {
						CompletionTokens int64 `json:"completion_tokens"`
					} `json:"usage"`
				}
				if json.Unmarshal([]byte(data), &chunk) == nil {
					if chunk.Model != "" {
						reportedModel = chunk.Model
					}
					for _, ch := range chunk.Choices {
						if ch.Delta.Content != "" {
							if firstTokenAt.IsZero() {
								firstTokenAt = p.nowFn()
							}
							textBuf.WriteString(ch.Delta.Content)
						}
					}
					if chunk.Usage != nil && chunk.Usage.CompletionTokens > 0 {
						outTokens = chunk.Usage.CompletionTokens
					}
				}
			}
		}
	} else {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		firstTokenAt = p.nowFn()
		if proto == "anthropic_messages" {
			var body struct {
				Model   string `json:"model"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				Usage *struct {
					OutputTokens int64 `json:"output_tokens"`
				} `json:"usage"`
			}
			if json.Unmarshal(raw, &body) == nil {
				reportedModel = body.Model
				for _, c := range body.Content {
					textBuf.WriteString(c.Text)
				}
				if body.Usage != nil {
					outTokens = body.Usage.OutputTokens
				}
			}
		} else {
			var body struct {
				Model   string `json:"model"`
				Choices []struct {
					Message struct {
						Content string `json:"content"`
					} `json:"message"`
				} `json:"choices"`
				Usage *struct {
					CompletionTokens int64 `json:"completion_tokens"`
				} `json:"usage"`
			}
			if json.Unmarshal(raw, &body) == nil {
				reportedModel = body.Model
				if len(body.Choices) > 0 {
					textBuf.WriteString(body.Choices[0].Message.Content)
				}
				if body.Usage != nil {
					outTokens = body.Usage.CompletionTokens
				}
			}
		}
	}

	end := p.nowFn()
	if firstTokenAt.IsZero() {
		firstTokenAt = end
	}
	res.OK = true
	res.ReportedModel = reportedModel
	res.TTFTMs = maxInt64(1, firstTokenAt.Sub(start).Milliseconds())
	res.TotalMs = maxInt64(1, end.Sub(start).Milliseconds())

	outputText := strings.TrimSpace(textBuf.String())
	if outTokens <= 0 && outputText != "" {
		outTokens = maxInt64(1, int64(math.Ceil(float64(len([]rune(outputText)))/3.5)))
	}
	res.OutputTokens = outTokens
	genDur := end.Sub(firstTokenAt).Seconds()
	if genDur < 0.005 {
		genDur = end.Sub(start).Seconds()
	}
	if genDur > 0 && outTokens > 0 {
		res.TokensPerSec = math.Round((float64(outTokens)/genDur)*10) / 10
	}

	score, verdict, reason := EvaluateFingerprint(tgt.Model, reportedModel, outputText)
	res.IntegrityScore = score
	res.IntegrityVerdict = verdict
	res.IntegrityReason = reason
	return res
}

// EvaluateFingerprint scores model output integrity to detect silent downgrade / relay substitution.
func EvaluateFingerprint(requestedModel, reportedModel, rawOutput string) (score int, verdict string, reason string) {
	cleaned := extractJSONBlock(rawOutput)
	var parsed struct {
		Sum     int    `json:"sum"`
		Reverse string `json:"reverse"`
		OK      bool   `json:"ok"`
	}
	var notes []string
	if err := json.Unmarshal([]byte(cleaned), &parsed); err == nil {
		score += 30
		if parsed.Sum == 3741 {
			score += 35
		} else {
			notes = append(notes, fmt.Sprintf("算术校验偏差(got %d≠3741)", parsed.Sum))
		}
		if parsed.Reverse == "nekoTym" {
			score += 25
		} else {
			notes = append(notes, fmt.Sprintf("字符反转偏差(got %q)", parsed.Reverse))
		}
		if parsed.OK {
			score += 10
		} else {
			notes = append(notes, "ok字段非true")
		}
	} else {
		notes = append(notes, "未按指令输出严格JSON")
	}

	// Detect obvious model-family substitution reported by upstream relay.
	if suspiciousModelSwap(requestedModel, reportedModel) {
		score -= 40
		if score < 0 {
			score = 0
		}
		notes = append(notes, fmt.Sprintf("疑似模型替换(请求 %s → 返回 %s)", requestedModel, reportedModel))
	}

	switch {
	case score >= 85:
		verdict = "PASS"
		if len(notes) == 0 {
			reason = "结构化推理与模型标识全部吻合"
		} else {
			reason = strings.Join(notes, "；")
		}
	case score >= 50:
		verdict = "SUSPECT"
		reason = strings.Join(notes, "；")
	default:
		verdict = "FAIL"
		reason = strings.Join(notes, "；")
	}
	return score, verdict, reason
}

func suspiciousModelSwap(requested, reported string) bool {
	req := strings.ToLower(strings.TrimSpace(requested))
	rep := strings.ToLower(strings.TrimSpace(reported))
	if req == "" || rep == "" {
		return false
	}
	// Strip vendor prefixes like "openai/" or "anthropic/".
	if _, after, ok := strings.Cut(req, "/"); ok {
		req = after
	}
	if _, after, ok := strings.Cut(rep, "/"); ok {
		rep = after
	}
	if req == rep {
		return false
	}
	// Check flagship-to-lightweight downgrade BEFORE prefix matching so
	// e.g. "gpt-4o" -> "gpt-4o-mini-2024-07-18" or "gpt-5" -> "gpt-5-nano" is caught.
	isLightweight := func(s string) bool {
		return strings.Contains(s, "mini") || strings.Contains(s, "nano") || strings.Contains(s, "haiku") || strings.Contains(s, "flash") || strings.Contains(s, "3.5")
	}
	if !isLightweight(req) && isLightweight(rep) {
		return true
	}
	if strings.HasPrefix(rep, req) || strings.HasPrefix(req, rep) || strings.Contains(rep, req) || strings.Contains(req, rep) {
		return false
	}
	// Flag clear cross-family downgrade.
	families := []string{"claude", "gpt-4o", "gpt-5", "gpt-3.5", "gemini", "deepseek", "qwen", "llama"}
	reqFam, repFam := "", ""
	for _, f := range families {
		if reqFam == "" && strings.Contains(req, f) {
			reqFam = f
		}
		if repFam == "" && strings.Contains(rep, f) {
			repFam = f
		}
	}
	if reqFam != "" && repFam != "" && reqFam != repFam {
		return true
	}
	return false
}

func extractJSONBlock(s string) string {
	s = strings.TrimSpace(s)
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

// SyncPricingCatalog fetches OpenRouter or LiteLLM pricing JSON and computes diffs against baseline rates.
func (p *BenchmarkPlugin) SyncPricingCatalog(ctx context.Context, host *sidecar.HostClient, source, customURL string) ([]PriceDiffItem, error) {
	source = strings.ToLower(strings.TrimSpace(source))
	if source == "" {
		source = "openrouter"
	}
	fetchURL := strings.TrimSpace(customURL)
	if fetchURL == "" {
		if source == "litellm" {
			fetchURL = defaultLiteLLMURL
		} else {
			fetchURL = defaultOpenRouterURL
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, fetchURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("pricing catalog HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}

	remotePrices, err := parsePublicPricing(source, raw)
	if err != nil {
		return nil, err
	}
	if len(remotePrices) == 0 {
		return nil, errors.New("未从上游价格源解析到有效模型费率")
	}

	diffs := computePriceDiffs(baselinePricesPer1M, remotePrices)
	now := p.nowFn().UTC()
	p.mu.Lock()
	p.state.PricingSource = source
	p.state.PricingURL = strings.TrimSpace(customURL)
	p.state.PriceDiffs = diffs
	p.state.LastPriceSyncAt = &now
	p.mu.Unlock()
	_ = p.persistState(ctx, host)
	return diffs, nil
}

func parsePublicPricing(source string, raw []byte) (map[string][2]float64, error) {
	out := make(map[string][2]float64)
	if source == "litellm" {
		var m map[string]struct {
			InputCostPerToken  float64 `json:"input_cost_per_token"`
			OutputCostPerToken float64 `json:"output_cost_per_token"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("parse litellm JSON: %w", err)
		}
		for id, entry := range m {
			if entry.InputCostPerToken <= 0 && entry.OutputCostPerToken <= 0 {
				continue
			}
			norm := normalizeModelKey(id)
			out[norm] = [2]float64{
				roundPrice(entry.InputCostPerToken * 1_000_000),
				roundPrice(entry.OutputCostPerToken * 1_000_000),
			}
		}
		return out, nil
	}

	// OpenRouter schema: {"data":[{"id":"openai/gpt-4o","pricing":{"prompt":"0.0000025","completion":"0.00001"}}]}
	var or struct {
		Data []struct {
			ID      string `json:"id"`
			Pricing struct {
				Prompt     string `json:"prompt"`
				Completion string `json:"completion"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &or); err != nil {
		return nil, fmt.Errorf("parse openrouter JSON: %w", err)
	}
	for _, item := range or.Data {
		inTok, err1 := strconv.ParseFloat(strings.TrimSpace(item.Pricing.Prompt), 64)
		outTok, err2 := strconv.ParseFloat(strings.TrimSpace(item.Pricing.Completion), 64)
		if (err1 != nil && err2 != nil) || (inTok <= 0 && outTok <= 0) {
			continue
		}
		norm := normalizeModelKey(item.ID)
		out[norm] = [2]float64{
			roundPrice(inTok * 1_000_000),
			roundPrice(outTok * 1_000_000),
		}
	}
	return out, nil
}

func computePriceDiffs(baseline, remote map[string][2]float64) []PriceDiffItem {
	var diffs []PriceDiffItem
	seen := make(map[string]bool)

	for model, base := range baseline {
		if rem, ok := remote[model]; ok {
			seen[model] = true
			status := "MATCH"
			var deltaPct float64
			if math.Abs(base[0]-rem[0]) > 0.005 || math.Abs(base[1]-rem[1]) > 0.005 {
				status = "CHANGED"
				if base[0] > 0 {
					deltaPct = math.Round(((rem[0]-base[0])/base[0])*1000) / 10
				}
			}
			diffs = append(diffs, PriceDiffItem{
				Model:          model,
				LocalInput1M:   base[0],
				LocalOutput1M:  base[1],
				RemoteInput1M:  rem[0],
				RemoteOutput1M: rem[1],
				Status:         status,
				DeltaPct:       deltaPct,
			})
		}
	}
	// Also include up to 15 newly discovered remote models for reference.
	var extraKeys []string
	for model := range remote {
		if !seen[model] {
			extraKeys = append(extraKeys, model)
		}
	}
	sort.Strings(extraKeys)
	for i, model := range extraKeys {
		if i >= 15 {
			break
		}
		rem := remote[model]
		diffs = append(diffs, PriceDiffItem{
			Model:          model,
			RemoteInput1M:  rem[0],
			RemoteOutput1M: rem[1],
			Status:         "NEW",
		})
	}
	sort.Slice(diffs, func(i, j int) bool {
		order := map[string]int{"CHANGED": 0, "NEW": 1, "MATCH": 2}
		if order[diffs[i].Status] != order[diffs[j].Status] {
			return order[diffs[i].Status] < order[diffs[j].Status]
		}
		return diffs[i].Model < diffs[j].Model
	})
	return diffs
}

func normalizeModelKey(id string) string {
	s := strings.ToLower(strings.TrimSpace(id))
	if _, after, ok := strings.Cut(s, "/"); ok {
		s = after
	}
	return s
}

func roundPrice(v float64) float64 {
	return math.Round(v*10000) / 10000
}

// ============================================================================
// Meso SDUI Views & UI Patches
// ============================================================================

func (p *BenchmarkPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))

	if req.SlotID == sdui.SlotProvidersRowBadges {
		ctxID := strings.TrimSpace(req.ContextID)
		if ctxID == "" {
			// Global manifest slot render without a specific provider context:
			// return an empty container so unbenchmarked cards stay clean.
			empty := sdui.Row().WithID("bench-row-empty")
			return sdui.Response(&empty), nil
		}
		p.mu.RLock()
		st, ok := p.state.Stats[ctxID]
		if !ok {
			for _, tgt := range p.state.Targets {
				if strings.EqualFold(strings.TrimSpace(tgt.ProviderID), ctxID) ||
					strings.EqualFold(strings.TrimSpace(tgt.Name), ctxID) {
					if cand, found := p.state.Stats[tgt.ID]; found && cand.Runs > 0 {
						st = cand
						ok = true
						break
					}
				}
			}
		}
		if !ok {
			for _, cand := range p.state.Stats {
				if strings.EqualFold(strings.TrimSpace(cand.LastResult.TargetName), ctxID) {
					st = cand
					ok = true
					break
				}
			}
		}
		p.mu.RUnlock()
		if !ok || st.Runs == 0 {
			empty := sdui.Row().WithID("bench-row-empty")
			return sdui.Response(&empty), nil
		}
		tone := sdui.ToneSuccess
		if st.LastResult.IntegrityVerdict == "SUSPECT" {
			tone = sdui.ToneWarning
		} else if st.LastResult.IntegrityVerdict == "FAIL" || !st.LastResult.OK {
			tone = sdui.ToneDanger
		}
		label := fmt.Sprintf("%.0fms · %.0ft/s · %s", st.AvgTTFTMs, st.AvgTPS, st.LastResult.IntegrityVerdict)
		pill := sdui.StatusPill(label, tone).WithID("bench-row-badge")
		return sdui.Response(&pill), nil
	}

	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *BenchmarkPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch strings.TrimSpace(ev.ActionID) {
	case "add_target":
		name := strVal(ev.FormValues["target_name"])
		baseURL := strVal(ev.FormValues["target_url"])
		model := strVal(ev.FormValues["target_model"])
		apiKey := strVal(ev.FormValues["target_key"])
		proto := strVal(ev.FormValues["target_protocol"])
		if proto == "" {
			proto = "openai_chat"
		}
		if name == "" || baseURL == "" || model == "" {
			root := p.buildPage()
			return sdui.Response(&root).WithToast("请完整填写渠道名称、Base URL 与测试模型", sdui.ToneWarning), nil
		}
		tgt := BenchTarget{
			ID:         fmt.Sprintf("tgt-%d", p.nowFn().UnixNano()),
			ProviderID: strVal(ev.FormValues["target_provider_id"]),
			Name:       name,
			Protocol:   proto,
			BaseURL:    baseURL,
			APIKey:     apiKey,
			Model:      model,
			Enabled:    true,
		}
		p.mu.Lock()
		p.state.Targets = append(p.state.Targets, tgt)
		p.mu.Unlock()
		_ = p.persistState(ctx, host)
		root := p.buildPage()
		return sdui.Response(&root).WithToast("已添加测速目标："+name+" ("+model+")", sdui.ToneSuccess), nil

	case "run_all_benchmarks":
		p.mu.RLock()
		count := len(p.state.Targets)
		p.mu.RUnlock()
		if count == 0 {
			root := p.buildPage()
			return sdui.Response(&root).WithToast("请先添加至少一个测速渠道目标", sdui.ToneWarning), nil
		}
		results := p.RunAllBenchmarks(ctx, host)
		passCount := 0
		for _, r := range results {
			if r.OK && r.IntegrityVerdict == "PASS" {
				passCount++
			}
		}
		root := p.buildPage()
		return sdui.Response(&root).WithToast(
			fmt.Sprintf("已完成 %d 个渠道测速与防掺水探针（%d 个 PASS）", len(results), passCount),
			sdui.ToneSuccess,
		), nil

	case "sync_pricing":
		source := strVal(ev.FormValues["pricing_source"])
		customURL := strVal(ev.FormValues["pricing_url"])
		diffs, err := p.SyncPricingCatalog(ctx, host, source, customURL)
		root := p.buildPage()
		if err != nil {
			return sdui.Response(&root).WithToast("拉取公开价格库失败："+err.Error(), sdui.ToneDanger), nil
		}
		changed := 0
		for _, d := range diffs {
			if d.Status == "CHANGED" {
				changed++
			}
		}
		return sdui.Response(&root).WithToast(
			fmt.Sprintf("价格同步完成：比对 %d 个模型，发现 %d 项费率变动", len(diffs), changed),
			sdui.ToneSuccess,
		), nil

	case "run_pelican_batch":
		p.mu.RLock()
		count := len(p.state.Targets)
		p.mu.RUnlock()
		if count == 0 {
			root := p.buildPage()
			return sdui.Response(&root).WithToast("请先添加至少一个测速渠道目标", sdui.ToneWarning), nil
		}
		prompt := strVal(ev.FormValues["pelican_prompt"])
		conc, _ := strconv.Atoi(strings.TrimSpace(strVal(ev.FormValues["pelican_concurrency"])))
		batch := p.RunPelicanBatch(ctx, host, prompt, conc)
		okCnt, svgCnt, mismatchCnt := 0, 0, 0
		for _, it := range batch.Items {
			if it.OK {
				okCnt++
			}
			if it.HasSVG {
				svgCnt++
			}
			if it.ModelMismatch {
				mismatchCnt++
			}
		}
		tone := sdui.ToneSuccess
		if mismatchCnt > 0 || okCnt < len(batch.Items) {
			tone = sdui.ToneWarning
		}
		root := p.buildPage()
		return sdui.Response(&root).WithToast(
			fmt.Sprintf("批量测智完成：%d/%d 通过，%d 个含有效 SVG，%d 个模型异常", okCnt, len(batch.Items), svgCnt, mismatchCnt),
			tone,
		), nil

	case "clear_results":
		p.mu.Lock()
		p.state.Stats = make(map[string]TargetStats)
		p.mu.Unlock()
		_ = p.persistState(ctx, host)
		root := p.buildPage()
		return sdui.Response(&root).WithToast("已重置测速统计记录", sdui.ToneNeutral), nil
	}

	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *BenchmarkPlugin) GetPatches(context.Context) ([]sdui.UIPatch, error) {
	return []sdui.UIPatch{
		sdui.TableInsertColumnPatch(
			"bench-provider-col",
			"v1:table:providers",
			"status",
			sdui.TableColumnSpec{
				ID:       "bench_score",
				TitleZh:  "测速 / 评级",
				TitleEn:  "Bench",
				Width:    120,
				Renderer: "slot:providers.row.badges",
			},
		),
	}, nil
}

func (p *BenchmarkPlugin) buildPage() sdui.UINode {
	p.mu.RLock()
	st := p.state
	targets := append([]BenchTarget(nil), st.Targets...)
	stats := make(map[string]TargetStats, len(st.Stats))
	for k, v := range st.Stats {
		stats[k] = v
	}
	diffs := append([]PriceDiffItem(nil), st.PriceDiffs...)
	pelicanBatches := append([]PelicanBatch(nil), st.PelicanBatches...)
	p.mu.RUnlock()

	var ttftSum, tpsSum float64
	var measured, passCount, changedPrices int
	for _, s := range stats {
		if s.Successes > 0 {
			measured++
			ttftSum += s.AvgTTFTMs
			tpsSum += s.AvgTPS
		}
		if s.LastResult.IntegrityVerdict == "PASS" {
			passCount++
		}
	}
	avgTTFT, avgTPS := 0.0, 0.0
	if measured > 0 {
		avgTTFT = ttftSum / float64(measured)
		avgTPS = tpsSum / float64(measured)
	}
	for _, d := range diffs {
		if d.Status == "CHANGED" {
			changedPrices++
		}
	}

	kpis := sdui.Grid(4,
		sdui.KpiMetric("已监控渠道目标", fmt.Sprintf("%d", len(targets)), "每 30 分钟自动定时巡检", sdui.ToneAccent),
		sdui.KpiMetric("平均首字 / 吞吐", fmt.Sprintf("%.0fms · %.1ft/s", avgTTFT, avgTPS), "真实流式首 Token 计时", sdui.ToneSuccess),
		sdui.KpiMetric("防掺水通过数", fmt.Sprintf("%d / %d", passCount, len(stats)), "结构化推理 + 模型签名校验", sdui.ToneWarning),
		sdui.KpiMetric("价格库差异项", fmt.Sprintf("%d", changedPrices), "支持 OpenRouter / LiteLLM", sdui.ToneNeutral),
	).WithID("bench-kpi-grid")

	addCard := sdui.MesoCard("添加测速与防掺水探针目标",
		sdui.SettingRow("渠道名称与协议", "支持 OpenAI Chat 与 Anthropic Messages 流式探针",
			sdui.Row(
				sdui.Input("target_name", "如：中转站 A", "").WithProp("width", 160).WithID("bm-name"),
				sdui.Select("target_protocol", []string{"openai_chat", "anthropic_messages"}, "openai_chat").WithID("bm-proto"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("接口 Base URL 与模型 ID", "例如 https://api.openai.com/v1 与 gpt-4o",
			sdui.Row(
				sdui.Input("target_url", "https://api.example.com/v1", "").WithProp("width", 240).WithID("bm-url"),
				sdui.Input("target_model", "gpt-4o / claude-sonnet-4-6", "").WithProp("width", 170).WithID("bm-model"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("API Key（本地加密 KV 保存）", "仅用于发送确定性 160-token 轻量测速请求",
			sdui.SecretInput("target_key", "sk-...").WithProp("width", 260).WithID("bm-key"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Button("重置统计", "clear_results", sdui.ToneNeutral).WithID("bm-clear-btn"),
			sdui.Spacer(0),
			sdui.Button("添加目标", "add_target", sdui.ToneNeutral).WithID("bm-add-btn"),
			sdui.Button("立即全量测速与防掺水", "run_all_benchmarks", sdui.ToneAccent).WithID("bm-run-btn"),
		).WithProp("gap", 8),
	).WithID("bench-add-card")

	resCols := []sdui.TableColumnSpec{
		{ID: "name", TitleZh: "渠道", TitleEn: "Target", Width: 130, Renderer: "text"},
		{ID: "model", TitleZh: "模型", TitleEn: "Model", Width: 150, Renderer: "text"},
		{ID: "speed", TitleZh: "TTFT / 吞吐", TitleEn: "TTFT / TPS", Width: 145, Renderer: "text"},
		{ID: "avail", TitleZh: "可用率", TitleEn: "Avail", Width: 80, Renderer: "text"},
		{ID: "integrity", TitleZh: "防掺水评级与诊断", TitleEn: "Integrity", Renderer: "text"},
	}
	resRows := make([]map[string]any, 0, len(targets))
	for _, t := range targets {
		s, has := stats[t.ID]
		speed := "待测速"
		avail := "—"
		integrity := "尚未运行探针"
		if has && s.Runs > 0 {
			pct := float64(s.Successes) * 100.0 / float64(s.Runs)
			avail = fmt.Sprintf("%.0f%% (%d/%d)", pct, s.Successes, s.Runs)
			if s.LastResult.OK {
				speed = fmt.Sprintf("%dms · %.1f tok/s", s.LastResult.TTFTMs, s.LastResult.TokensPerSec)
			} else {
				speed = fmt.Sprintf("失败 (HTTP %d)", s.LastResult.StatusCode)
			}
			integrity = fmt.Sprintf("[%s %d分] %s", s.LastResult.IntegrityVerdict, s.LastResult.IntegrityScore, s.LastResult.IntegrityReason)
		}
		resRows = append(resRows, map[string]any{
			"name":      t.Name,
			"model":     t.Model,
			"speed":     speed,
			"avail":     avail,
			"integrity": integrity,
		})
	}
	var resTable sdui.UINode
	if len(resRows) > 0 {
		resTable = sdui.DataTable(resCols, resRows).WithID("bench-results-table")
	} else {
		resTable = sdui.Text("尚未配置测速目标；在上方添加一个上游渠道即可实测 TTFT、吞吐与防掺水评分。").WithProp("muted", true)
	}
	resCard := sdui.MesoCard("实时测速与防掺水看板", resTable).WithID("bench-results-card")

	priceCols := []sdui.TableColumnSpec{
		{ID: "model", TitleZh: "模型", TitleEn: "Model", Width: 180, Renderer: "text"},
		{ID: "local", TitleZh: "本地基线 ($/1M)", TitleEn: "Local", Width: 140, Renderer: "text"},
		{ID: "remote", TitleZh: "上游最新 ($/1M)", TitleEn: "Upstream", Width: 140, Renderer: "text"},
		{ID: "status", TitleZh: "比对结果", TitleEn: "Diff", Renderer: "text"},
	}
	priceRows := make([]map[string]any, 0, len(diffs))
	for _, d := range diffs {
		localStr := "—"
		if d.LocalInput1M > 0 || d.LocalOutput1M > 0 {
			localStr = fmt.Sprintf("$%.2f / $%.2f", d.LocalInput1M, d.LocalOutput1M)
		}
		remoteStr := fmt.Sprintf("$%.2f / $%.2f", d.RemoteInput1M, d.RemoteOutput1M)
		statusStr := d.Status
		if d.Status == "CHANGED" {
			statusStr = fmt.Sprintf("费率变动 (%+.1f%%)", d.DeltaPct)
		} else if d.Status == "MATCH" {
			statusStr = "与基线一致"
		} else if d.Status == "NEW" {
			statusStr = "上游新增模型"
		}
		priceRows = append(priceRows, map[string]any{
			"model":  d.Model,
			"local":  localStr,
			"remote": remoteStr,
			"status": statusStr,
		})
	}
	var priceTable sdui.UINode
	if len(priceRows) > 0 {
		priceTable = sdui.DataTable(priceCols, priceRows).WithID("bench-price-table")
	} else {
		priceTable = sdui.Text("点击「拉取并比对公开价格库」即可对比 OpenRouter / LiteLLM 最新官方定价差异。").WithProp("muted", true)
	}
	priceCard := sdui.MesoCard("公开价格表同步与差异比对",
		sdui.SettingRow("价格数据源与自定义镜像地址", "支持 OpenRouter /api/v1/models 或 LiteLLM 官方 JSON",
			sdui.Row(
				sdui.Select("pricing_source", []string{"openrouter", "litellm"}, st.PricingSource).WithID("bm-price-src"),
				sdui.Input("pricing_url", "留空使用默认官方地址", st.PricingURL).WithProp("width", 220).WithID("bm-price-url"),
				sdui.Button("拉取并比对公开价格库", "sync_pricing", sdui.ToneAccent).WithID("bm-price-sync-btn"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		priceTable,
	).WithID("bench-price-card")

	pelicanCard := p.buildPelicanCard(pelicanBatches)

	return sdui.Column(kpis, addCard, resCard, pelicanCard, priceCard).WithID("model-benchmark-root").WithProp("gap", 12)
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	default:
		return 0, false
	}
}
