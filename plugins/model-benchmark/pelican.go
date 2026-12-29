package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	defaultPelicanPrompt      = "Generate a clean self-contained SVG (<svg ...>...</svg>) of a pelican riding a bicycle, followed by one concise sentence describing the wheel geometry."
	defaultPelicanConcurrency = 3
	maxPelicanConcurrency     = 10
	maxPelicanPreviewChars    = 1600
	maxPelicanHistoryBatches  = 10
)

// PelicanQuotaDelta captures before/after remaining quota percentage observed
// during a single Pelican probe item (when upstream exposes quota headers).
type PelicanQuotaDelta struct {
	BeforeRemainingPct *float64 `json:"before_remaining_pct,omitempty"`
	AfterRemainingPct  *float64 `json:"after_remaining_pct,omitempty"`
	ConsumedPct        *float64 `json:"consumed_pct,omitempty"`
	HeaderSource       string   `json:"header_source,omitempty"`
}

// PelicanItem records the isolated result for one channel/account target in a Pelican batch.
type PelicanItem struct {
	TargetID      string             `json:"target_id"`
	TargetName    string             `json:"target_name"`
	RequestModel  string             `json:"request_model"`
	ReportedModel string             `json:"reported_model,omitempty"`
	ModelMismatch bool               `json:"model_mismatch,omitempty"`
	OK            bool               `json:"ok"`
	StatusCode    int                `json:"status_code"`
	LatencyMs     int64              `json:"latency_ms"`
	OutputTokens  int64              `json:"output_tokens"`
	HasSVG        bool               `json:"has_svg"`
	HasHTML       bool               `json:"has_html"`
	ReplyPreview  string             `json:"reply_preview,omitempty"`
	Quota         *PelicanQuotaDelta `json:"quota,omitempty"`
	Error         string             `json:"error,omitempty"`
	CheckedAt     time.Time          `json:"checked_at"`
}

// PelicanBatch groups one user-triggered concurrent intelligence & quota-delta audit run.
type PelicanBatch struct {
	ID          string        `json:"id"`
	Prompt      string        `json:"prompt"`
	Concurrency int           `json:"concurrency"`
	CreatedAt   time.Time     `json:"created_at"`
	FinishedAt  time.Time     `json:"finished_at"`
	Items       []PelicanItem `json:"items"`
}

// RunPelicanBatch executes a concurrent, target-isolated Pelican probe across all
// enabled BenchTargets with bounded concurrency, verifying reported model identity,
// SVG/HTML generation quality, and any quota header delta.
func (p *BenchmarkPlugin) RunPelicanBatch(ctx context.Context, host *sidecar.HostClient, prompt string, concurrency int) PelicanBatch {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		prompt = defaultPelicanPrompt
	}
	if concurrency < 1 {
		concurrency = defaultPelicanConcurrency
	}
	if concurrency > maxPelicanConcurrency {
		concurrency = maxPelicanConcurrency
	}

	p.mu.RLock()
	var targets []BenchTarget
	for _, t := range p.state.Targets {
		if t.Enabled {
			targets = append(targets, t)
		}
	}
	timeoutSec := p.state.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = 25
	}
	p.mu.RUnlock()

	now := p.nowFn()
	batch := PelicanBatch{
		ID:          fmt.Sprintf("pel-%d", now.UnixNano()),
		Prompt:      prompt,
		Concurrency: concurrency,
		CreatedAt:   now,
		Items:       make([]PelicanItem, len(targets)),
	}
	if len(targets) == 0 {
		batch.FinishedAt = p.nowFn()
		return batch
	}

	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i, tgt := range targets {
		wg.Add(1)
		go func(idx int, target BenchTarget) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				batch.Items[idx] = PelicanItem{
					TargetID:     target.ID,
					TargetName:   target.Name,
					RequestModel: target.Model,
					Error:        ctx.Err().Error(),
					CheckedAt:    p.nowFn(),
				}
				return
			}
			batch.Items[idx] = p.runSinglePelicanItem(ctx, target, prompt, time.Duration(timeoutSec)*time.Second)
		}(i, tgt)
	}
	wg.Wait()
	batch.FinishedAt = p.nowFn()

	p.mu.Lock()
	p.state.PelicanBatches = append([]PelicanBatch{batch}, p.state.PelicanBatches...)
	if len(p.state.PelicanBatches) > maxPelicanHistoryBatches {
		p.state.PelicanBatches = p.state.PelicanBatches[:maxPelicanHistoryBatches]
	}
	p.mu.Unlock()
	_ = p.persistState(ctx, host)
	return batch
}

func (p *BenchmarkPlugin) runSinglePelicanItem(ctx context.Context, tgt BenchTarget, prompt string, timeout time.Duration) PelicanItem {
	item := PelicanItem{
		TargetID:     tgt.ID,
		TargetName:   tgt.Name,
		RequestModel: tgt.Model,
		CheckedAt:    p.nowFn(),
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	base := strings.TrimRight(strings.TrimSpace(tgt.BaseURL), "/")
	proto := strings.ToLower(strings.TrimSpace(tgt.Protocol))
	var endpoint string
	var payload []byte
	var err error
	if proto == "anthropic_messages" {
		if strings.HasSuffix(base, "/v1") {
			endpoint = base + "/messages"
		} else {
			endpoint = base + "/v1/messages"
		}
		payload, err = json.Marshal(map[string]any{
			"model":      tgt.Model,
			"max_tokens": 1024,
			"stream":     false,
			"messages":   []map[string]any{{"role": "user", "content": prompt}},
		})
	} else {
		if strings.HasSuffix(base, "/v1") {
			endpoint = base + "/chat/completions"
		} else {
			endpoint = base + "/v1/chat/completions"
		}
		payload, err = json.Marshal(map[string]any{
			"model":      tgt.Model,
			"max_tokens": 1024,
			"stream":     false,
			"messages":   []map[string]any{{"role": "user", "content": prompt}},
		})
	}
	if err != nil {
		item.Error = err.Error()
		return item
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		item.Error = err.Error()
		return item
	}
	req.Header.Set("Content-Type", "application/json")
	if proto == "anthropic_messages" {
		req.Header.Set("anthropic-version", "2023-06-01")
		if strings.TrimSpace(tgt.APIKey) != "" {
			req.Header.Set("x-api-key", strings.TrimSpace(tgt.APIKey))
		}
	} else if strings.TrimSpace(tgt.APIKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(tgt.APIKey))
	}

	start := time.Now()
	resp, err := p.httpClient.Do(req)
	if err != nil {
		item.LatencyMs = time.Since(start).Milliseconds()
		item.Error = err.Error()
		return item
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	item.LatencyMs = maxInt64(1, time.Since(start).Milliseconds())
	item.StatusCode = resp.StatusCode
	item.Quota = extractPelicanQuotaHeader(resp.Header)

	if resp.StatusCode >= 400 {
		item.Error = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		if len(item.Error) > 200 {
			item.Error = item.Error[:200]
		}
		return item
	}

	reportedModel, replyText, outTokens := parsePelicanResponse(body, proto)
	item.ReportedModel = reportedModel
	item.ModelMismatch = reportedModel != "" && suspiciousModelSwap(tgt.Model, reportedModel)
	item.OutputTokens = outTokens
	lowerReply := strings.ToLower(replyText)
	item.HasSVG = strings.Contains(lowerReply, "<svg") && strings.Contains(lowerReply, "</svg>")
	item.HasHTML = item.HasSVG || strings.Contains(lowerReply, "<html") || strings.Contains(lowerReply, "<canvas")
	if len(replyText) > maxPelicanPreviewChars {
		item.ReplyPreview = replyText[:maxPelicanPreviewChars]
	} else {
		item.ReplyPreview = replyText
	}
	item.OK = !item.ModelMismatch && strings.TrimSpace(replyText) != ""
	if item.ModelMismatch {
		item.Error = fmt.Sprintf("model mismatch: requested %q, reported %q", tgt.Model, reportedModel)
	}
	return item
}

func parsePelicanResponse(body []byte, proto string) (model string, text string, outTokens int64) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", strings.TrimSpace(string(body)), 0
	}
	model, _ = doc["model"].(string)
	if usage, ok := doc["usage"].(map[string]any); ok {
		for _, k := range []string{"completion_tokens", "output_tokens"} {
			if n, ok := usage[k].(float64); ok && n > 0 {
				outTokens = int64(n)
				break
			}
		}
	}
	if proto == "anthropic_messages" {
		var sb strings.Builder
		if arr, ok := doc["content"].([]any); ok {
			for _, raw := range arr {
				if blk, ok := raw.(map[string]any); ok {
					if t, ok := blk["text"].(string); ok {
						sb.WriteString(t)
					}
				}
			}
		}
		return model, sb.String(), outTokens
	}
	if choices, ok := doc["choices"].([]any); ok && len(choices) > 0 {
		if ch, ok := choices[0].(map[string]any); ok {
			if msg, ok := ch["message"].(map[string]any); ok {
				if s, ok := msg["content"].(string); ok {
					text = s
				}
			}
		}
	}
	return model, text, outTokens
}

func extractPelicanQuotaHeader(h http.Header) *PelicanQuotaDelta {
	if h == nil {
		return nil
	}
	parseRemaining := func(name string, invertUsed bool) (float64, bool) {
		raw := strings.TrimSpace(h.Get(name))
		if raw == "" {
			return 0, false
		}
		v, err := strconv.ParseFloat(strings.TrimSuffix(raw, "%"), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		if invertUsed {
			if v <= 1.0 && !strings.HasSuffix(raw, "%") {
				v *= 100.0
			}
			v = 100.0 - v
		}
		if v < 0 {
			v = 0
		}
		if v > 100 {
			v = 100
		}
		return math.Round(v*100) / 100, true
	}
	if rem, ok := parseRemaining("x-codex-primary-used-percent", true); ok {
		return &PelicanQuotaDelta{AfterRemainingPct: &rem, HeaderSource: "x-codex-primary-used-percent"}
	}
	if rem, ok := parseRemaining("anthropic-ratelimit-unified-5h-utilization", true); ok {
		return &PelicanQuotaDelta{AfterRemainingPct: &rem, HeaderSource: "anthropic-ratelimit-unified-5h"}
	}
	return nil
}

func (p *BenchmarkPlugin) buildPelicanCard(batches []PelicanBatch) sdui.UINode {
	var rows []sdui.UINode
	rows = append(rows,
		sdui.Text("并发向所有已启用渠道/号池目标发送同一高区分度测试题（默认 SVG 骑车鹈鹕），自动核对真实返回 `model` 是否掺水降级、SVG 产出完整度及响应头剩余配额。").
			WithProp("muted", true),
		sdui.Row(
			sdui.Input("pelican_prompt", defaultPelicanPrompt, "").WithProp("label", "自定义测智提示词（留空使用默认 SVG 鹈鹕题）").WithProp("grow", true),
			sdui.Input("pelican_concurrency", "3", "3").WithProp("label", "并发度 (1-10)").WithProp("width", 110),
			sdui.Button("🦩 发起批量测智", "run_pelican_batch", sdui.ToneAccent).WithID("bm-pelican-run"),
		).WithProp("gap", 8).WithProp("align", "end"),
	)
	if len(batches) > 0 {
		latest := batches[0]
		cols := []sdui.TableColumnSpec{
			{ID: "target", TitleZh: "渠道", TitleEn: "Target", Width: 130, Renderer: "text"},
			{ID: "model", TitleZh: "请求 → 回传模型", TitleEn: "Models", Width: 190, Renderer: "text"},
			{ID: "quality", TitleZh: "SVG/输出质检", TitleEn: "Artifact", Width: 130, Renderer: "text"},
			{ID: "latency", TitleZh: "耗时 / 配额", TitleEn: "Latency / Quota", Renderer: "text"},
		}
		tblRows := make([]map[string]any, 0, len(latest.Items))
		for _, it := range latest.Items {
			modelPair := it.RequestModel
			if it.ReportedModel != "" {
				modelPair += " → " + it.ReportedModel
			}
			if it.ModelMismatch {
				modelPair += " ⚠ 疑似降级"
			}
			qual := "失败"
			if it.OK {
				if it.HasSVG {
					qual = fmt.Sprintf("PASS · 含 SVG (%d tok)", it.OutputTokens)
				} else {
					qual = fmt.Sprintf("PASS · 文本 (%d tok)", it.OutputTokens)
				}
			} else if it.Error != "" {
				qual = "FAIL: " + it.Error
			}
			latStr := fmt.Sprintf("%dms", it.LatencyMs)
			if it.Quota != nil && it.Quota.AfterRemainingPct != nil {
				latStr += fmt.Sprintf(" · 剩 %.1f%%", *it.Quota.AfterRemainingPct)
			}
			tblRows = append(tblRows, map[string]any{
				"target":  it.TargetName,
				"model":   modelPair,
				"quality": qual,
				"latency": latStr,
			})
		}
		rows = append(rows, sdui.Divider(), sdui.DataTable(cols, tblRows).WithID("bm-pelican-table"))
	}
	return sdui.MesoCard("🦩 批量「鹈鹕测智」与防掺水对比（Pelican Batch Audit）", sdui.Column(rows...).WithProp("gap", 8)).
		WithID("bench-pelican-card")
}
