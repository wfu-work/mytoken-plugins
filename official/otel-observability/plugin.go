package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID        = "mytoken-otel-observability"
	kvCollection    = "otel_state"
	kvConfigKey     = "config"
	maxRecentTraces = 50
	maxPayloadChars = 4096
	exportQueueCap  = 256
)

var (
	reAPIKey = regexp.MustCompile(`\b(sk-[A-Za-z0-9_\-]{12,}|AKIA[0-9A-Z]{16}|ghp_[A-Za-z0-9]{20,})\b`)
	reBearer = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-]{12,}`)
	reEmail  = regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`)
	rePhone  = regexp.MustCompile(`\b1[3-9]\d{9}\b`)
)

// Config stores user-configurable observability settings.
type Config struct {
	Enabled           bool    `json:"enabled"`
	ServiceName       string  `json:"service_name"`
	SampleRate        float64 `json:"sample_rate"`
	CapturePayloads   bool    `json:"capture_payloads"`
	RedactPII         bool    `json:"redact_pii"`
	OTLPEnabled       bool    `json:"otlp_enabled"`
	OTLPEndpoint      string  `json:"otlp_endpoint"`
	OTLPAuthHeader    string  `json:"otlp_auth_header"`
	LangfuseEnabled   bool    `json:"langfuse_enabled"`
	LangfuseHost      string  `json:"langfuse_host"`
	LangfusePublicKey string  `json:"langfuse_public_key"`
	LangfuseSecretKey string  `json:"langfuse_secret_key"`
}

func defaultConfig() Config {
	return Config{
		Enabled:         true,
		ServiceName:     "mytoken",
		SampleRate:      1.0,
		CapturePayloads: false,
		RedactPII:       true,
		LangfuseHost:    "https://cloud.langfuse.com",
	}
}

// TraceRecord captures a finalized LLM request span for UI display and async export.
type TraceRecord struct {
	TraceID         string    `json:"trace_id"`
	SpanID          string    `json:"span_id"`
	RequestID       string    `json:"request_id"`
	Model           string    `json:"model"`
	Platform        string    `json:"platform"`
	Protocol        string    `json:"protocol"`
	GroupID         string    `json:"group_id"`
	ConversionMode  string    `json:"conversion_mode"`
	StatusCode      int       `json:"status_code"`
	ErrorMessage    string    `json:"error_message,omitempty"`
	StartTime       time.Time `json:"start_time"`
	EndTime         time.Time `json:"end_time"`
	TTFTMs          int64     `json:"ttft_ms"`
	DurationMs      int64     `json:"duration_ms"`
	InputTokens     int64     `json:"input_tokens"`
	OutputTokens    int64     `json:"output_tokens"`
	CacheReadTokens int64     `json:"cache_read_tokens"`
	ReasoningTokens int64     `json:"reasoning_tokens"`
	CostMicros      int64     `json:"cost_micros"`
	PromptPreview   string    `json:"prompt_preview,omitempty"`
	ResponsePreview string    `json:"response_preview,omitempty"`
	OTLPStatus      string    `json:"otlp_status,omitempty"`
	LangfuseStatus  string    `json:"langfuse_status,omitempty"`
}

type inFlightSpan struct {
	TraceID       string
	SpanID        string
	StartTime     time.Time
	Model         string
	Protocol      string
	GroupID       string
	PromptPreview string
	ResponseBuf   strings.Builder
}

type reqMetricKey struct {
	Model    string
	Platform string
	Status   string
}

type tokenMetricKey struct {
	Model string
	Type  string
}

// OtelPlugin implements GatewayHook, EventHook, HTTPHandler, and UIHandler.
type OtelPlugin struct {
	mu          sync.RWMutex
	cfg         Config
	loaded      bool
	inFlight    map[string]*inFlightSpan
	recent      []TraceRecord
	totalTraces int64

	// Prometheus metrics
	reqCounts      map[reqMetricKey]int64
	tokenCounts    map[tokenMetricKey]int64
	costUSDByModel map[string]float64
	ttftSumMs      map[string]float64
	ttftCount      map[string]int64
	durSumMs       map[string]float64
	durCount       map[string]int64

	// Export statistics
	otlpOK       int64
	otlpErr      int64
	langfuseOK   int64
	langfuseErr  int64
	droppedCount int64
	lastExportAt time.Time
	lastError    string

	// Async non-blocking exporter
	exportCh   chan TraceRecord
	stopCh     chan struct{}
	closeOnce  sync.Once
	wg         sync.WaitGroup
	httpClient *http.Client
}

// NewOtelPlugin constructs the observability bridge and starts its async export worker.
func NewOtelPlugin() *OtelPlugin {
	p := &OtelPlugin{
		cfg:            defaultConfig(),
		inFlight:       make(map[string]*inFlightSpan),
		reqCounts:      make(map[reqMetricKey]int64),
		tokenCounts:    make(map[tokenMetricKey]int64),
		costUSDByModel: make(map[string]float64),
		ttftSumMs:      make(map[string]float64),
		ttftCount:      make(map[string]int64),
		durSumMs:       make(map[string]float64),
		durCount:       make(map[string]int64),
		exportCh:       make(chan TraceRecord, exportQueueCap),
		stopCh:         make(chan struct{}),
		httpClient:     &http.Client{Timeout: 6 * time.Second},
	}
	p.wg.Add(1)
	go p.exportLoop()
	return p
}

// Close stops the background exporter goroutine gracefully.
func (p *OtelPlugin) Close() {
	p.closeOnce.Do(func() {
		close(p.stopCh)
		p.wg.Wait()
	})
}

// Handler wires the sidecar SDK handler table.
func (p *OtelPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Hook:           p,
		HTTP:           p,
		UI:             p,
		OnGatewayEvent: p.EvaluateEvent,
		OnInit: func(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
			p.ensureLoaded(ctx, host)
			p.applyBootstrapConfig(cfg)
			return nil
		},
		OnHealth: func(context.Context) error { return nil },
	}
}

func (p *OtelPlugin) applyBootstrapConfig(raw map[string]any) {
	if len(raw) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := raw["enabled"].(bool); ok {
		p.cfg.Enabled = v
	}
	if v, ok := raw["otlp_endpoint"].(string); ok && strings.TrimSpace(v) != "" && p.cfg.OTLPEndpoint == "" {
		p.cfg.OTLPEndpoint = strings.TrimSpace(v)
	}
	if v, ok := raw["langfuse_host"].(string); ok && strings.TrimSpace(v) != "" && p.cfg.LangfuseHost == "" {
		p.cfg.LangfuseHost = strings.TrimSpace(v)
	}
	if v, ok := raw["sample_rate"].(string); ok {
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			p.cfg.SampleRate = clampSampleRate(f)
		}
	}
}

func (p *OtelPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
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
	if raw, _, found, err := host.KVGet(ctx, kvCollection, kvConfigKey); err == nil && found && len(raw) > 0 {
		var saved Config
		if json.Unmarshal(raw, &saved) == nil {
			saved.SampleRate = clampSampleRate(saved.SampleRate)
			if strings.TrimSpace(saved.ServiceName) == "" {
				saved.ServiceName = "mytoken"
			}
			if strings.TrimSpace(saved.LangfuseHost) == "" {
				saved.LangfuseHost = "https://cloud.langfuse.com"
			}
			p.cfg = saved
		}
	}
}

func (p *OtelPlugin) persistConfig(ctx context.Context, host *sidecar.HostClient) error {
	if host == nil {
		return nil
	}
	p.mu.RLock()
	cfg := p.cfg
	p.mu.RUnlock()
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvConfigKey, raw, nil, 0)
	return err
}

// Evaluate implements sidecar.GatewayHook for on_request and post_settle.
func (p *OtelPlugin) Evaluate(ctx context.Context, stage sidecar.HookStage, req *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))

	p.mu.RLock()
	cfg := p.cfg
	p.mu.RUnlock()
	if !cfg.Enabled {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	reqID := metaString(meta, "request_id")
	if reqID == "" {
		reqID = randHex(8)
	}

	switch stage {
	case sidecar.HookOnRequest:
		if !shouldSample(reqID, cfg.SampleRate) {
			return &sidecar.HookDecision{Allow: true}, nil
		}
		traceID := randHex(16)
		spanID := randHex(8)
		model := ""
		if req != nil {
			model = strings.TrimSpace(req.Model)
		}
		if model == "" {
			model = metaString(meta, "requested_model")
		}
		promptPreview := ""
		if cfg.CapturePayloads && req != nil {
			promptPreview = extractPromptPreview(req, cfg.RedactPII)
		}
		p.mu.Lock()
		// Guard against leaked in-flight entries if a client aborts before post_settle.
		if len(p.inFlight) > 2048 {
			cutoff := time.Now().Add(-15 * time.Minute)
			for k, v := range p.inFlight {
				if v.StartTime.Before(cutoff) {
					delete(p.inFlight, k)
				}
			}
		}
		p.inFlight[reqID] = &inFlightSpan{
			TraceID:       traceID,
			SpanID:        spanID,
			StartTime:     time.Now().UTC(),
			Model:         model,
			Protocol:      metaString(meta, "client_protocol"),
			GroupID:       metaString(meta, "group_id"),
			PromptPreview: promptPreview,
		}
		p.mu.Unlock()
		return &sidecar.HookDecision{
			Allow: true,
			Meta: map[string]any{
				"otel_trace_id": traceID,
				"otel_span_id":  spanID,
			},
		}, nil

	case sidecar.HookPostSettle:
		p.recordSettledRequest(reqID, req, meta, cfg)
		return &sidecar.HookDecision{Allow: true}, nil
	}

	return &sidecar.HookDecision{Allow: true}, nil
}

// EvaluateEvent implements sidecar.EventHook to capture streamed text previews when enabled.
func (p *OtelPlugin) EvaluateEvent(ctx context.Context, ev *sidecar.IREvent, meta map[string]any) (*sidecar.HookDecision, error) {
	if ev == nil {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	p.mu.RLock()
	enabled := p.cfg.Enabled
	capture := p.cfg.CapturePayloads
	p.mu.RUnlock()
	if !enabled || !capture {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	if ev.Kind == sidecar.EventPartDelta && ev.DeltaText != "" {
		reqID := metaString(meta, "request_id")
		if reqID != "" {
			p.mu.Lock()
			if span, ok := p.inFlight[reqID]; ok && span.ResponseBuf.Len() < maxPayloadChars {
				rem := maxPayloadChars - span.ResponseBuf.Len()
				text := ev.DeltaText
				if len(text) > rem {
					text = text[:rem]
				}
				span.ResponseBuf.WriteString(text)
			}
			p.mu.Unlock()
		}
	}
	return &sidecar.HookDecision{Allow: true}, nil
}

func (p *OtelPlugin) recordSettledRequest(reqID string, req *sidecar.IRRequest, meta map[string]any, cfg Config) {
	now := time.Now().UTC()

	p.mu.Lock()
	span, hadSpan := p.inFlight[reqID]
	if hadSpan {
		delete(p.inFlight, reqID)
	}
	p.mu.Unlock()

	if !hadSpan && !shouldSample(reqID, cfg.SampleRate) {
		return
	}

	rec := TraceRecord{
		RequestID:       reqID,
		EndTime:         now,
		Model:           firstNonEmpty(metaString(meta, "upstream_model"), metaString(meta, "mapped_model"), metaString(meta, "requested_model")),
		Platform:        firstNonEmpty(metaString(meta, "platform"), "unknown"),
		Protocol:        firstNonEmpty(metaString(meta, "client_protocol"), "openai_chat"),
		GroupID:         metaString(meta, "group_id"),
		ConversionMode:  metaString(meta, "conversion_mode"),
		StatusCode:      int(metaInt64(meta, "status_code")),
		ErrorMessage:    metaString(meta, "error_message"),
		TTFTMs:          metaInt64(meta, "ttft_ms"),
		DurationMs:      metaInt64(meta, "total_duration_ms"),
		InputTokens:     metaInt64(meta, "input_tokens"),
		OutputTokens:    metaInt64(meta, "output_tokens"),
		CacheReadTokens: metaInt64(meta, "cache_read_tokens"),
		ReasoningTokens: metaInt64(meta, "reasoning_tokens"),
		CostMicros:      metaInt64(meta, "cost_micros"),
	}
	if rec.Model == "" && req != nil {
		rec.Model = strings.TrimSpace(req.Model)
	}
	if rec.Model == "" {
		rec.Model = "unknown"
	}
	if rec.StatusCode == 0 {
		rec.StatusCode = 200
	}

	if hadSpan {
		rec.TraceID = span.TraceID
		rec.SpanID = span.SpanID
		rec.StartTime = span.StartTime
		if rec.Model == "unknown" && span.Model != "" {
			rec.Model = span.Model
		}
		if rec.Protocol == "" {
			rec.Protocol = span.Protocol
		}
		if rec.GroupID == "" {
			rec.GroupID = span.GroupID
		}
		if rec.DurationMs <= 0 {
			rec.DurationMs = now.Sub(span.StartTime).Milliseconds()
		}
		if cfg.CapturePayloads {
			rec.PromptPreview = span.PromptPreview
			respText := span.ResponseBuf.String()
			if cfg.RedactPII {
				respText = RedactSensitiveText(respText)
			}
			rec.ResponsePreview = truncateUTF8(respText, maxPayloadChars)
		}
	} else {
		rec.TraceID = randHex(16)
		rec.SpanID = randHex(8)
		if rec.DurationMs > 0 {
			rec.StartTime = now.Add(-time.Duration(rec.DurationMs) * time.Millisecond)
		} else {
			rec.StartTime = now
		}
	}

	if cfg.OTLPEnabled && strings.TrimSpace(cfg.OTLPEndpoint) != "" {
		rec.OTLPStatus = "queued"
	}
	if cfg.LangfuseEnabled && strings.TrimSpace(cfg.LangfusePublicKey) != "" && strings.TrimSpace(cfg.LangfuseSecretKey) != "" {
		rec.LangfuseStatus = "queued"
	}

	p.mu.Lock()
	p.totalTraces++
	statusClass := fmt.Sprintf("%d", rec.StatusCode)
	p.reqCounts[reqMetricKey{Model: rec.Model, Platform: rec.Platform, Status: statusClass}]++
	if rec.InputTokens > 0 {
		p.tokenCounts[tokenMetricKey{Model: rec.Model, Type: "input"}] += rec.InputTokens
	}
	if rec.OutputTokens > 0 {
		p.tokenCounts[tokenMetricKey{Model: rec.Model, Type: "output"}] += rec.OutputTokens
	}
	if rec.CacheReadTokens > 0 {
		p.tokenCounts[tokenMetricKey{Model: rec.Model, Type: "cache_read"}] += rec.CacheReadTokens
	}
	if rec.ReasoningTokens > 0 {
		p.tokenCounts[tokenMetricKey{Model: rec.Model, Type: "reasoning"}] += rec.ReasoningTokens
	}
	if rec.CostMicros > 0 {
		p.costUSDByModel[rec.Model] += float64(rec.CostMicros) / 1_000_000.0
	}
	if rec.TTFTMs > 0 {
		p.ttftSumMs[rec.Model] += float64(rec.TTFTMs)
		p.ttftCount[rec.Model]++
	}
	if rec.DurationMs >= 0 {
		p.durSumMs[rec.Model] += float64(rec.DurationMs)
		p.durCount[rec.Model]++
	}

	p.recent = append([]TraceRecord{rec}, p.recent...)
	if len(p.recent) > maxRecentTraces {
		p.recent = p.recent[:maxRecentTraces]
	}
	p.mu.Unlock()

	if rec.OTLPStatus == "queued" || rec.LangfuseStatus == "queued" {
		select {
		case p.exportCh <- rec:
		default:
			p.mu.Lock()
			p.droppedCount++
			p.mu.Unlock()
		}
	}
}

func (p *OtelPlugin) exportLoop() {
	defer p.wg.Done()
	for {
		select {
		case <-p.stopCh:
			return
		case rec := <-p.exportCh:
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			_ = p.ExportSpanSync(ctx, rec)
			cancel()
		}
	}
}

// ExportSpanSync exports a single TraceRecord to all enabled sinks (OTLP and/or Langfuse).
func (p *OtelPlugin) ExportSpanSync(ctx context.Context, rec TraceRecord) error {
	p.mu.RLock()
	cfg := p.cfg
	p.mu.RUnlock()

	var errs []string
	if cfg.OTLPEnabled && strings.TrimSpace(cfg.OTLPEndpoint) != "" {
		if err := p.exportOTLP(ctx, cfg, rec); err != nil {
			p.recordExportResult(rec.TraceID, "otlp", false, err.Error())
			errs = append(errs, "OTLP: "+err.Error())
		} else {
			p.recordExportResult(rec.TraceID, "otlp", true, "")
		}
	}
	if cfg.LangfuseEnabled && strings.TrimSpace(cfg.LangfuseHost) != "" && strings.TrimSpace(cfg.LangfusePublicKey) != "" && strings.TrimSpace(cfg.LangfuseSecretKey) != "" {
		if err := p.exportLangfuse(ctx, cfg, rec); err != nil {
			p.recordExportResult(rec.TraceID, "langfuse", false, err.Error())
			errs = append(errs, "Langfuse: "+err.Error())
		} else {
			p.recordExportResult(rec.TraceID, "langfuse", true, "")
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func (p *OtelPlugin) recordExportResult(traceID, sink string, ok bool, errMsg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastExportAt = time.Now().UTC()
	status := "ok"
	if !ok {
		status = "err"
		p.lastError = fmt.Sprintf("[%s] %s", sink, errMsg)
	}
	switch sink {
	case "otlp":
		if ok {
			p.otlpOK++
		} else {
			p.otlpErr++
		}
	case "langfuse":
		if ok {
			p.langfuseOK++
		} else {
			p.langfuseErr++
		}
	}
	for i := range p.recent {
		if p.recent[i].TraceID == traceID {
			if sink == "otlp" {
				p.recent[i].OTLPStatus = status
			} else if sink == "langfuse" {
				p.recent[i].LangfuseStatus = status
			}
			break
		}
	}
}

func (p *OtelPlugin) exportOTLP(ctx context.Context, cfg Config, rec TraceRecord) error {
	endpoint := strings.TrimSpace(cfg.OTLPEndpoint)
	if !strings.HasSuffix(endpoint, "/v1/traces") && !strings.HasSuffix(endpoint, "/traces") {
		endpoint = strings.TrimRight(endpoint, "/") + "/v1/traces"
	}

	serviceName := strings.TrimSpace(cfg.ServiceName)
	if serviceName == "" {
		serviceName = "mytoken"
	}

	attrs := []map[string]any{
		otlpStringAttr("gen_ai.system", rec.Platform),
		otlpStringAttr("gen_ai.request.model", rec.Model),
		otlpStringAttr("mytoken.protocol", rec.Protocol),
		otlpIntAttr("gen_ai.usage.input_tokens", rec.InputTokens),
		otlpIntAttr("gen_ai.usage.output_tokens", rec.OutputTokens),
		otlpIntAttr("gen_ai.usage.cache_read_tokens", rec.CacheReadTokens),
		otlpIntAttr("gen_ai.usage.reasoning_tokens", rec.ReasoningTokens),
		otlpDoubleAttr("mytoken.cost_usd", float64(rec.CostMicros)/1_000_000.0),
		otlpIntAttr("mytoken.ttft_ms", rec.TTFTMs),
		otlpIntAttr("http.response.status_code", int64(rec.StatusCode)),
	}
	if rec.GroupID != "" {
		attrs = append(attrs, otlpStringAttr("mytoken.group_id", rec.GroupID))
	}
	if rec.ConversionMode != "" {
		attrs = append(attrs, otlpStringAttr("mytoken.conversion_mode", rec.ConversionMode))
	}
	if rec.PromptPreview != "" {
		attrs = append(attrs, otlpStringAttr("gen_ai.prompt", rec.PromptPreview))
	}
	if rec.ResponsePreview != "" {
		attrs = append(attrs, otlpStringAttr("gen_ai.completion", rec.ResponsePreview))
	}

	statusCode := 1 // STATUS_CODE_OK
	if rec.StatusCode >= 400 || rec.ErrorMessage != "" {
		statusCode = 2 // STATUS_CODE_ERROR
	}

	payload := map[string]any{
		"resourceSpans": []map[string]any{
			{
				"resource": map[string]any{
					"attributes": []map[string]any{
						otlpStringAttr("service.name", serviceName),
						otlpStringAttr("telemetry.sdk.name", PluginID),
					},
				},
				"scopeSpans": []map[string]any{
					{
						"scope": map[string]any{
							"name":    PluginID,
							"version": "1.0.0",
						},
						"spans": []map[string]any{
							{
								"traceId":           rec.TraceID,
								"spanId":            rec.SpanID,
								"name":              "llm.chat " + rec.Model,
								"kind":              3, // SPAN_KIND_CLIENT
								"startTimeUnixNano": strconv.FormatInt(rec.StartTime.UnixNano(), 10),
								"endTimeUnixNano":   strconv.FormatInt(rec.EndTime.UnixNano(), 10),
								"attributes":        attrs,
								"status": map[string]any{
									"code":    statusCode,
									"message": rec.ErrorMessage,
								},
							},
						},
					},
				},
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if auth := strings.TrimSpace(cfg.OTLPAuthHeader); auth != "" {
		if k, v, hasColon := strings.Cut(auth, ":"); hasColon && !strings.Contains(strings.TrimSpace(k), " ") {
			httpReq.Header.Set(strings.TrimSpace(k), strings.TrimSpace(v))
		} else {
			httpReq.Header.Set("Authorization", auth)
		}
	}

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawErr)))
	}
	return nil
}

func (p *OtelPlugin) exportLangfuse(ctx context.Context, cfg Config, rec TraceRecord) error {
	host := strings.TrimRight(strings.TrimSpace(cfg.LangfuseHost), "/")
	endpoint := host + "/api/public/ingestion"

	nowISO := rec.EndTime.UTC().Format(time.RFC3339Nano)
	startISO := rec.StartTime.UTC().Format(time.RFC3339Nano)
	level := "DEFAULT"
	if rec.StatusCode >= 400 || rec.ErrorMessage != "" {
		level = "ERROR"
	}

	meta := map[string]any{
		"platform":        rec.Platform,
		"protocol":        rec.Protocol,
		"group_id":        rec.GroupID,
		"conversion_mode": rec.ConversionMode,
		"status_code":     rec.StatusCode,
		"ttft_ms":         rec.TTFTMs,
		"duration_ms":     rec.DurationMs,
		"cost_usd":        float64(rec.CostMicros) / 1_000_000.0,
	}

	genBody := map[string]any{
		"id":        rec.SpanID,
		"traceId":   rec.TraceID,
		"name":      "mytoken:" + rec.Model,
		"model":     rec.Model,
		"startTime": startISO,
		"endTime":   nowISO,
		"level":     level,
		"usage": map[string]any{
			"input":  rec.InputTokens,
			"output": rec.OutputTokens,
			"total":  rec.InputTokens + rec.OutputTokens,
			"unit":   "TOKENS",
		},
		"metadata": meta,
	}
	if rec.PromptPreview != "" {
		genBody["input"] = rec.PromptPreview
	}
	if rec.ResponsePreview != "" {
		genBody["output"] = rec.ResponsePreview
	}
	if rec.ErrorMessage != "" {
		genBody["statusMessage"] = rec.ErrorMessage
	}

	payload := map[string]any{
		"batch": []map[string]any{
			{
				"id":        "evt-tr-" + rec.TraceID,
				"timestamp": nowISO,
				"type":      "trace-create",
				"body": map[string]any{
					"id":        rec.TraceID,
					"timestamp": startISO,
					"name":      "mytoken.gateway",
					"tags":      []string{"mytoken", rec.Platform},
					"metadata":  meta,
				},
			},
			{
				"id":        "evt-gen-" + rec.SpanID,
				"timestamp": nowISO,
				"type":      "generation-create",
				"body":      genBody,
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	basic := base64.StdEncoding.EncodeToString([]byte(strings.TrimSpace(cfg.LangfusePublicKey) + ":" + strings.TrimSpace(cfg.LangfuseSecretKey)))
	httpReq.Header.Set("Authorization", "Basic "+basic)

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawErr)))
	}
	return nil
}

// HandleHTTP exposes Prometheus /metrics and JSON /health under /api/v1/plugins/mytoken-otel-observability/http/*.
func (p *OtelPlugin) HandleHTTP(ctx context.Context, req sidecar.HTTPRequest) (*sidecar.HTTPResponse, error) {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))

	cleanPath := strings.TrimRight(strings.TrimSpace(req.Path), "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead && req.Method != "" {
		return &sidecar.HTTPResponse{
			Status:  http.StatusMethodNotAllowed,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    []byte(`{"error":"method not allowed; use GET /metrics or GET /health"}`),
		}, nil
	}

	switch cleanPath {
	case "/", "/metrics":
		text := p.RenderPrometheusMetrics()
		return &sidecar.HTTPResponse{
			Status: http.StatusOK,
			Headers: map[string]string{
				"Content-Type":  "text/plain; version=0.0.4; charset=utf-8",
				"Cache-Control": "no-store",
			},
			Body: []byte(text),
		}, nil

	case "/health":
		p.mu.RLock()
		snap := map[string]any{
			"service":      PluginID,
			"enabled":      p.cfg.Enabled,
			"total_traces": p.totalTraces,
			"queue_depth":  len(p.exportCh),
			"otlp_ok":      p.otlpOK,
			"otlp_err":     p.otlpErr,
			"langfuse_ok":  p.langfuseOK,
			"langfuse_err": p.langfuseErr,
			"dropped":      p.droppedCount,
		}
		p.mu.RUnlock()
		raw, _ := json.Marshal(snap)
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    raw,
		}, nil

	default:
		return &sidecar.HTTPResponse{
			Status:  http.StatusNotFound,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    []byte(`{"error":"route not found; use GET /metrics or GET /health"}`),
		}, nil
	}
}

// RenderPrometheusMetrics produces Prometheus text exposition format (0.0.4).
func (p *OtelPlugin) RenderPrometheusMetrics() string {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var b strings.Builder

	b.WriteString("# HELP mytoken_requests_total Total settled LLM gateway requests.\n")
	b.WriteString("# TYPE mytoken_requests_total counter\n")
	reqKeys := make([]reqMetricKey, 0, len(p.reqCounts))
	for k := range p.reqCounts {
		reqKeys = append(reqKeys, k)
	}
	sort.Slice(reqKeys, func(i, j int) bool {
		if reqKeys[i].Model != reqKeys[j].Model {
			return reqKeys[i].Model < reqKeys[j].Model
		}
		if reqKeys[i].Platform != reqKeys[j].Platform {
			return reqKeys[i].Platform < reqKeys[j].Platform
		}
		return reqKeys[i].Status < reqKeys[j].Status
	})
	for _, k := range reqKeys {
		fmt.Fprintf(&b, "mytoken_requests_total{model=\"%s\",platform=\"%s\",status=\"%s\"} %d\n",
			promEscape(k.Model), promEscape(k.Platform), promEscape(k.Status), p.reqCounts[k])
	}

	b.WriteString("# HELP mytoken_tokens_total Total tokens processed by model and token type.\n")
	b.WriteString("# TYPE mytoken_tokens_total counter\n")
	tokKeys := make([]tokenMetricKey, 0, len(p.tokenCounts))
	for k := range p.tokenCounts {
		tokKeys = append(tokKeys, k)
	}
	sort.Slice(tokKeys, func(i, j int) bool {
		if tokKeys[i].Model != tokKeys[j].Model {
			return tokKeys[i].Model < tokKeys[j].Model
		}
		return tokKeys[i].Type < tokKeys[j].Type
	})
	for _, k := range tokKeys {
		fmt.Fprintf(&b, "mytoken_tokens_total{model=\"%s\",type=\"%s\"} %d\n",
			promEscape(k.Model), promEscape(k.Type), p.tokenCounts[k])
	}

	b.WriteString("# HELP mytoken_cost_usd_total Cumulative settled USD cost by model.\n")
	b.WriteString("# TYPE mytoken_cost_usd_total counter\n")
	costModels := sortedMapKeysFloat(p.costUSDByModel)
	for _, m := range costModels {
		fmt.Fprintf(&b, "mytoken_cost_usd_total{model=\"%s\"} %.6f\n", promEscape(m), p.costUSDByModel[m])
	}

	b.WriteString("# HELP mytoken_ttft_ms_sum Sum of time-to-first-token in milliseconds by model.\n")
	b.WriteString("# TYPE mytoken_ttft_ms_sum counter\n")
	for _, m := range sortedMapKeysFloat(p.ttftSumMs) {
		fmt.Fprintf(&b, "mytoken_ttft_ms_sum{model=\"%s\"} %.2f\n", promEscape(m), p.ttftSumMs[m])
	}
	b.WriteString("# HELP mytoken_ttft_ms_count Count of TTFT observations by model.\n")
	b.WriteString("# TYPE mytoken_ttft_ms_count counter\n")
	for _, m := range sortedMapKeysInt(p.ttftCount) {
		fmt.Fprintf(&b, "mytoken_ttft_ms_count{model=\"%s\"} %d\n", promEscape(m), p.ttftCount[m])
	}

	b.WriteString("# HELP mytoken_duration_ms_sum Sum of total request latency in milliseconds by model.\n")
	b.WriteString("# TYPE mytoken_duration_ms_sum counter\n")
	for _, m := range sortedMapKeysFloat(p.durSumMs) {
		fmt.Fprintf(&b, "mytoken_duration_ms_sum{model=\"%s\"} %.2f\n", promEscape(m), p.durSumMs[m])
	}
	b.WriteString("# HELP mytoken_duration_ms_count Count of latency observations by model.\n")
	b.WriteString("# TYPE mytoken_duration_ms_count counter\n")
	for _, m := range sortedMapKeysInt(p.durCount) {
		fmt.Fprintf(&b, "mytoken_duration_ms_count{model=\"%s\"} %d\n", promEscape(m), p.durCount[m])
	}

	b.WriteString("# HELP mytoken_otel_exports_total Async trace export counters by sink and result.\n")
	b.WriteString("# TYPE mytoken_otel_exports_total counter\n")
	fmt.Fprintf(&b, "mytoken_otel_exports_total{sink=\"otlp\",result=\"ok\"} %d\n", p.otlpOK)
	fmt.Fprintf(&b, "mytoken_otel_exports_total{sink=\"otlp\",result=\"error\"} %d\n", p.otlpErr)
	fmt.Fprintf(&b, "mytoken_otel_exports_total{sink=\"langfuse\",result=\"ok\"} %d\n", p.langfuseOK)
	fmt.Fprintf(&b, "mytoken_otel_exports_total{sink=\"langfuse\",result=\"error\"} %d\n", p.langfuseErr)
	fmt.Fprintf(&b, "mytoken_otel_queue_dropped_total %d\n", p.droppedCount)

	return b.String()
}

// RenderView implements sidecar.UIHandler for Meso SDUI page rendering.
func (p *OtelPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))
	root := p.buildPage()
	return sdui.Response(&root), nil
}

// HandleEvent implements sidecar.UIHandler for UI actions.
func (p *OtelPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch strings.TrimSpace(ev.ActionID) {
	case "save_config":
		p.mu.Lock()
		if v, ok := boolVal(ev.FormValues["enabled"]); ok {
			p.cfg.Enabled = v
		}
		if s := strings.TrimSpace(strVal(ev.FormValues["service_name"])); s != "" {
			p.cfg.ServiceName = s
		}
		if s := strings.TrimSpace(strVal(ev.FormValues["sample_rate"])); s != "" {
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				p.cfg.SampleRate = clampSampleRate(f)
			}
		}
		if v, ok := boolVal(ev.FormValues["capture_payloads"]); ok {
			p.cfg.CapturePayloads = v
		}
		if v, ok := boolVal(ev.FormValues["redact_pii"]); ok {
			p.cfg.RedactPII = v
		}
		if v, ok := boolVal(ev.FormValues["otlp_enabled"]); ok {
			p.cfg.OTLPEnabled = v
		}
		if v, exists := ev.FormValues["otlp_endpoint"]; exists {
			p.cfg.OTLPEndpoint = strings.TrimSpace(strVal(v))
		}
		if v, exists := ev.FormValues["otlp_auth_header"]; exists {
			if s := strings.TrimSpace(strVal(v)); s != "" {
				p.cfg.OTLPAuthHeader = s
			}
		}
		if v, ok := boolVal(ev.FormValues["langfuse_enabled"]); ok {
			p.cfg.LangfuseEnabled = v
		}
		if v, exists := ev.FormValues["langfuse_host"]; exists {
			if s := strings.TrimSpace(strVal(v)); s != "" {
				p.cfg.LangfuseHost = s
			}
		}
		if v, exists := ev.FormValues["langfuse_public_key"]; exists {
			p.cfg.LangfusePublicKey = strings.TrimSpace(strVal(v))
		}
		if v, exists := ev.FormValues["langfuse_secret_key"]; exists {
			if s := strings.TrimSpace(strVal(v)); s != "" {
				p.cfg.LangfuseSecretKey = s
			}
		}
		p.mu.Unlock()

		if err := p.persistConfig(ctx, host); err != nil {
			root := p.buildPage()
			return sdui.Response(&root).WithToast("保存配置失败："+err.Error(), sdui.ToneDanger), nil
		}
		root := p.buildPage()
		return sdui.Response(&root).WithToast("可观测性配置已保存并立即生效", sdui.ToneSuccess), nil

	case "test_export":
		p.mu.RLock()
		cfg := p.cfg
		p.mu.RUnlock()
		if (!cfg.OTLPEnabled || strings.TrimSpace(cfg.OTLPEndpoint) == "") &&
			(!cfg.LangfuseEnabled || strings.TrimSpace(cfg.LangfusePublicKey) == "" || strings.TrimSpace(cfg.LangfuseSecretKey) == "") {
			root := p.buildPage()
			return sdui.Response(&root).WithToast("请先启用并填写至少一个导出目标（OTLP Endpoint 或 Langfuse 密钥）", sdui.ToneWarning), nil
		}
		now := time.Now().UTC()
		sample := TraceRecord{
			TraceID:         randHex(16),
			SpanID:          randHex(8),
			RequestID:       "test-" + randHex(4),
			Model:           "gpt-4o-mini",
			Platform:        "openai",
			Protocol:        "openai_chat",
			StatusCode:      200,
			StartTime:       now.Add(-180 * time.Millisecond),
			EndTime:         now,
			TTFTMs:          62,
			DurationMs:      180,
			InputTokens:     42,
			OutputTokens:    28,
			CostMicros:      24,
			PromptPreview:   "myToken observability connectivity test",
			ResponsePreview: "OK — trace bridge active",
		}
		p.mu.Lock()
		p.recent = append([]TraceRecord{sample}, p.recent...)
		if len(p.recent) > maxRecentTraces {
			p.recent = p.recent[:maxRecentTraces]
		}
		p.totalTraces++
		p.mu.Unlock()

		testCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		err := p.ExportSpanSync(testCtx, sample)
		cancel()
		root := p.buildPage()
		if err != nil {
			return sdui.Response(&root).WithToast("测试导出失败："+err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast("测试轨迹已成功推送至已启用的观测平台", sdui.ToneSuccess), nil

	case "clear_traces":
		p.mu.Lock()
		p.recent = nil
		p.lastError = ""
		p.mu.Unlock()
		root := p.buildPage()
		return sdui.Response(&root).WithToast("已清空本地最近轨迹列表（Prometheus 累计指标保持不变）", sdui.ToneNeutral), nil
	}

	root := p.buildPage()
	return sdui.Response(&root), nil
}

// GetPatches implements sidecar.UIHandler.
func (p *OtelPlugin) GetPatches(ctx context.Context) ([]sdui.UIPatch, error) {
	return nil, nil
}

func (p *OtelPlugin) buildPage() sdui.UINode {
	p.mu.RLock()
	cfg := p.cfg
	totalTraces := p.totalTraces
	otlpOK, otlpErr := p.otlpOK, p.otlpErr
	lfOK, lfErr := p.langfuseOK, p.langfuseErr
	dropped := p.droppedCount
	metricSeries := len(p.reqCounts) + len(p.tokenCounts)
	lastErr := p.lastError
	recent := append([]TraceRecord(nil), p.recent...)
	p.mu.RUnlock()

	otlpStatusText := "未启用"
	otlpTone := sdui.ToneNeutral
	if cfg.OTLPEnabled && strings.TrimSpace(cfg.OTLPEndpoint) != "" {
		otlpStatusText = fmt.Sprintf("%d / %d", otlpOK, otlpErr)
		if otlpErr > 0 {
			otlpTone = sdui.ToneWarning
		} else {
			otlpTone = sdui.ToneSuccess
		}
	}
	lfStatusText := "未启用"
	lfTone := sdui.ToneNeutral
	if cfg.LangfuseEnabled && strings.TrimSpace(cfg.LangfusePublicKey) != "" {
		lfStatusText = fmt.Sprintf("%d / %d", lfOK, lfErr)
		if lfErr > 0 {
			lfTone = sdui.ToneWarning
		} else {
			lfTone = sdui.ToneSuccess
		}
	}

	kpis := sdui.Grid(4,
		sdui.KpiMetric("已采集轨迹", fmt.Sprintf("%d", totalTraces), fmt.Sprintf("采样率 %.0f%% · 丢弃 %d", cfg.SampleRate*100, dropped), sdui.ToneAccent),
		sdui.KpiMetric("OTLP 导出 (成功/失败)", otlpStatusText, firstNonEmpty(cfg.OTLPEndpoint, "配置 OTLP/HTTP 地址后异步推送"), otlpTone),
		sdui.KpiMetric("Langfuse 上报 (成功/失败)", lfStatusText, firstNonEmpty(cfg.LangfuseHost, "支持云端或自建 Langfuse"), lfTone),
		sdui.KpiMetric("Prometheus 指标序列", fmt.Sprintf("%d", metricSeries), "GET /api/v1/plugins/"+PluginID+"/http/metrics", sdui.ToneSuccess),
	).WithID("otel-kpi-grid")

	promBanner := sdui.MesoCard("Prometheus 实时抓取端点",
		sdui.Text("可直接配置到 Prometheus scrape_configs，实时采集每模型请求量、Token 消耗、美元成本与 TTFT/总耗时：").WithProp("muted", true),
		sdui.Row(
			sdui.Badge("GET", sdui.ToneAccent),
			sdui.Text("/api/v1/plugins/"+PluginID+"/http/metrics").WithProp("mono", true),
		).WithProp("gap", 8),
	).WithID("otel-prom-card")

	captureCard := sdui.MesoCard("采集策略与隐私脱敏",
		sdui.SettingRow("启用可观测性采集", "关闭后停止记录轨迹与异步导出，对网关零开销",
			sdui.Switch("enabled", cfg.Enabled).WithID("otel-enabled-sw")),
		sdui.Divider(),
		sdui.SettingRow("服务标识 (service.name)", "写入 OTLP Resource Attributes 的服务名称",
			sdui.Input("service_name", "mytoken", cfg.ServiceName).WithProp("width", 180).WithID("otel-svc-name")),
		sdui.Divider(),
		sdui.SettingRow("轨迹采样率 (0.0 – 1.0)", "高流量场景可调低（如 0.20 表示采样 20% 轨迹）",
			sdui.Input("sample_rate", "1.00", fmt.Sprintf("%.2f", cfg.SampleRate)).WithProp("width", 100).WithID("otel-sample-rate")),
		sdui.Divider(),
		sdui.SettingRow("记录 Prompt / 响应正文预览", "默认关闭；开启后最多截取前 4KB 上报至 OTLP / Langfuse",
			sdui.Switch("capture_payloads", cfg.CapturePayloads).WithID("otel-capture-sw")),
		sdui.Divider(),
		sdui.SettingRow("自动脱敏 API Key / 邮箱 / 手机号", "上报前自动将 sk-***、Bearer Token、邮箱与手机号替换为掩码",
			sdui.Switch("redact_pii", cfg.RedactPII).WithID("otel-redact-sw")),
	).WithID("otel-capture-card")

	authPlaceholder := "可选：Bearer xxx 或 X-API-Key: xxx"
	if cfg.OTLPAuthHeader != "" {
		authPlaceholder = "已保存认证头（留空保持不变）"
	}
	otlpCard := sdui.MesoCard("OpenTelemetry OTLP/HTTP 导出",
		sdui.SettingRow("启用 OTLP/HTTP 导出", "兼容 Jaeger、Grafana Tempo、SigNoz、Datadog、Phoenix 等接收端",
			sdui.Switch("otlp_enabled", cfg.OTLPEnabled).WithID("otel-otlp-sw")),
		sdui.Divider(),
		sdui.SettingRow("OTLP Traces Endpoint", "自动补全 /v1/traces（如 http://127.0.0.1:4318/v1/traces）",
			sdui.Input("otlp_endpoint", "http://127.0.0.1:4318/v1/traces", cfg.OTLPEndpoint).WithProp("width", 280).WithID("otel-otlp-url")),
		sdui.Divider(),
		sdui.SettingRow("认证请求头", "支持 Bearer 令牌或自定义 Header: Value 格式",
			sdui.Input("otlp_auth_header", authPlaceholder, "").WithProp("width", 280).WithProp("password", true).WithID("otel-otlp-auth")),
	).WithID("otel-otlp-card")

	lfSecretPlaceholder := "sk-lf-..."
	if cfg.LangfuseSecretKey != "" {
		lfSecretPlaceholder = "已保存 Secret Key（留空保持不变）"
	}
	langfuseCard := sdui.MesoCard("Langfuse LLM 观测平台",
		sdui.SettingRow("启用 Langfuse 轨迹上报", "按 trace-create + generation-create 推送至 /api/public/ingestion",
			sdui.Switch("langfuse_enabled", cfg.LangfuseEnabled).WithID("otel-lf-sw")),
		sdui.Divider(),
		sdui.SettingRow("Langfuse Host", "支持官方云或内网自建实例地址",
			sdui.Input("langfuse_host", "https://cloud.langfuse.com", cfg.LangfuseHost).WithProp("width", 260).WithID("otel-lf-host")),
		sdui.Divider(),
		sdui.SettingRow("Public Key", "Langfuse 项目公钥（pk-lf-...）",
			sdui.Input("langfuse_public_key", "pk-lf-...", cfg.LangfusePublicKey).WithProp("width", 260).WithID("otel-lf-pk")),
		sdui.Divider(),
		sdui.SettingRow("Secret Key", "Langfuse 项目私钥（保存于本地 KV）",
			sdui.Input("langfuse_secret_key", lfSecretPlaceholder, "").WithProp("width", 260).WithProp("password", true).WithID("otel-lf-sk")),
		sdui.Divider(),
		sdui.Row(
			func() sdui.UINode {
				if lastErr != "" {
					return sdui.Badge("最近错误: "+truncateUTF8(lastErr, 72), sdui.ToneDanger)
				}
				return sdui.Badge("异步零阻塞队列就绪", sdui.ToneSuccess)
			}(),
			sdui.Spacer(0),
			sdui.Button("清空轨迹", "clear_traces", sdui.ToneNeutral).WithID("otel-clear-btn"),
			sdui.Button("发送测试轨迹", "test_export", sdui.ToneNeutral).WithID("otel-test-btn"),
			sdui.Button("保存配置", "save_config", sdui.ToneAccent).WithID("otel-save-btn"),
		).WithProp("gap", 8),
	).WithID("otel-langfuse-card")

	cols := []sdui.TableColumnSpec{
		{ID: "time", TitleZh: "时间", TitleEn: "Time", Width: 86, Renderer: "text"},
		{ID: "model", TitleZh: "模型 / 平台", TitleEn: "Model", Width: 200, Renderer: "text"},
		{ID: "latency", TitleZh: "延迟 (TTFT / 总计)", TitleEn: "Latency", Width: 155, Renderer: "text"},
		{ID: "tokens", TitleZh: "Tokens (入→出)", TitleEn: "Tokens", Width: 125, Renderer: "text"},
		{ID: "status", TitleZh: "状态 / 成本 / 导出", TitleEn: "Status", Renderer: "text"},
	}
	rows := make([]map[string]any, 0, len(recent))
	for _, r := range recent {
		exportBadge := "仅 Prometheus"
		parts := make([]string, 0, 2)
		if r.OTLPStatus != "" {
			parts = append(parts, "OTLP:"+r.OTLPStatus)
		}
		if r.LangfuseStatus != "" {
			parts = append(parts, "LF:"+r.LangfuseStatus)
		}
		if len(parts) > 0 {
			exportBadge = strings.Join(parts, " · ")
		}
		rows = append(rows, map[string]any{
			"time":    r.EndTime.Local().Format("15:04:05"),
			"model":   fmt.Sprintf("%s (%s)", r.Model, r.Platform),
			"latency": fmt.Sprintf("TTFT %dms / %dms", r.TTFTMs, r.DurationMs),
			"tokens":  fmt.Sprintf("%d → %d", r.InputTokens, r.OutputTokens),
			"status":  fmt.Sprintf("HTTP %d · $%.5f · %s", r.StatusCode, float64(r.CostMicros)/1_000_000.0, exportBadge),
		})
	}
	var tableNode sdui.UINode
	if len(rows) > 0 {
		tableNode = sdui.DataTable(cols, rows).WithID("otel-traces-table")
	} else {
		tableNode = sdui.Text("暂无采集轨迹；发起任意网关请求或点击上方「发送测试轨迹」即可实时查看。").WithProp("muted", true).WithID("otel-traces-empty")
	}
	tracesCard := sdui.MesoCard("最近采集轨迹", tableNode).WithID("otel-traces-card")

	return sdui.Column(kpis, promBanner, captureCard, otlpCard, langfuseCard, tracesCard).WithID("otel-observability-root").WithProp("gap", 12)
}

// RedactSensitiveText masks common credentials and PII patterns before external telemetry export.
func RedactSensitiveText(s string) string {
	if s == "" {
		return ""
	}
	s = reBearer.ReplaceAllString(s, "Bearer [REDACTED]")
	s = reAPIKey.ReplaceAllString(s, "[REDACTED_KEY]")
	s = reEmail.ReplaceAllString(s, "[REDACTED_EMAIL]")
	s = rePhone.ReplaceAllString(s, "[REDACTED_PHONE]")
	return s
}

func extractPromptPreview(req *sidecar.IRRequest, redact bool) string {
	if req == nil {
		return ""
	}
	var parts []string
	var sysBuf strings.Builder
	for _, sp := range req.System {
		if sp.Text != "" {
			sysBuf.WriteString(sp.Text)
		}
	}
	if s := strings.TrimSpace(sysBuf.String()); s != "" {
		parts = append(parts, "[system] "+s)
	}
	for _, m := range req.Messages {
		var txt strings.Builder
		for _, p := range m.Parts {
			if p.Text != "" {
				txt.WriteString(p.Text)
			}
		}
		if s := strings.TrimSpace(txt.String()); s != "" {
			parts = append(parts, "["+m.Role+"] "+s)
		}
	}
	joined := strings.Join(parts, "\n")
	if redact {
		joined = RedactSensitiveText(joined)
	}
	return truncateUTF8(joined, maxPayloadChars)
}

func shouldSample(reqID string, rate float64) bool {
	if rate >= 1.0 {
		return true
	}
	if rate <= 0.0 {
		return false
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(reqID))
	pct := float64(h.Sum32()%10000) / 10000.0
	return pct < rate
}

func clampSampleRate(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func randHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func otlpStringAttr(k, v string) map[string]any {
	return map[string]any{"key": k, "value": map[string]any{"stringValue": v}}
}

func otlpIntAttr(k string, v int64) map[string]any {
	return map[string]any{"key": k, "value": map[string]any{"intValue": strconv.FormatInt(v, 10)}}
}

func otlpDoubleAttr(k string, v float64) map[string]any {
	return map[string]any{"key": k, "value": map[string]any{"doubleValue": v}}
}

func promEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}

func sortedMapKeysFloat(m map[string]float64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedMapKeysInt(m map[string]int64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func metaString(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	v, ok := meta[key]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func metaInt64(meta map[string]any, key string) int64 {
	if meta == nil {
		return 0
	}
	switch v := meta[key].(type) {
	case int:
		return int64(v)
	case int64:
		return v
	case float64:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n
	default:
		return 0
	}
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func boolVal(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(x))
		return b, err == nil
	default:
		return false, false
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && (s[maxBytes]&0xC0) == 0x80 {
		maxBytes--
	}
	return s[:maxBytes] + "…"
}
