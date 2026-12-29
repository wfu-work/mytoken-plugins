package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID = "mytoken-provider-local-llm"

	PlatformOllama   = "ollama"
	PlatformLMStudio = "lmstudio"
	PlatformVLLM     = "vllm"
	PlatformMLX      = "mlx"

	defaultOllamaURL   = "http://127.0.0.1:11434"
	defaultLMStudioURL = "http://127.0.0.1:1234"
	defaultVLLMURL     = "http://127.0.0.1:8000"
	defaultMLXURL      = "http://127.0.0.1:8080"

	kvCollection = "local_llm"
	kvKeyConfig  = "config"
)

// LocalConfig stores user-configured endpoints for local/LAN open-source runtimes.
type LocalConfig struct {
	OllamaURL   string `json:"ollama_url"`
	LMStudioURL string `json:"lmstudio_url"`
	VLLMURL     string `json:"vllm_url"`
	MLXURL      string `json:"mlx_url"`
	KeepAlive   string `json:"keep_alive"`
}

// LocalModelInfo describes a discovered local model and its live VRAM residency.
type LocalModelInfo struct {
	Runtime      string    `json:"runtime"`
	Endpoint     string    `json:"endpoint"`
	Name         string    `json:"name"`
	ParamSize    string    `json:"param_size,omitempty"`
	Quantization string    `json:"quantization,omitempty"`
	SizeBytes    int64     `json:"size_bytes,omitempty"`
	VRAMBytes    int64     `json:"vram_bytes,omitempty"`
	Hot          bool      `json:"hot"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
}

// RuntimeStatus summarizes the health and discovered models of one local inference engine.
type RuntimeStatus struct {
	Runtime   string           `json:"runtime"`
	Label     string           `json:"label"`
	Endpoint  string           `json:"endpoint"`
	Online    bool             `json:"online"`
	LatencyMs int              `json:"latency_ms"`
	Models    []LocalModelInfo `json:"models,omitempty"`
	HotCount  int              `json:"hot_count"`
	VRAMBytes int64            `json:"vram_bytes"`
	Error     string           `json:"error,omitempty"`
	CheckedAt time.Time        `json:"checked_at"`
}

// LocalLLMPlugin implements ProviderAdapter, UIHandler, and CronHandler for local inference engines.
type LocalLLMPlugin struct {
	probeClient  *http.Client
	streamClient *http.Client

	mu        sync.RWMutex
	cfg       LocalConfig
	loaded    bool
	statuses  map[string]RuntimeStatus
	targetMod string
}

// NewLocalLLMPlugin constructs a LocalLLMPlugin with sensible loopback defaults.
func NewLocalLLMPlugin() *LocalLLMPlugin {
	return &LocalLLMPlugin{
		probeClient:  &http.Client{Timeout: 3 * time.Second},
		streamClient: &http.Client{},
		cfg:          defaultLocalConfig(),
		statuses:     make(map[string]RuntimeStatus),
	}
}

func defaultLocalConfig() LocalConfig {
	return LocalConfig{
		OllamaURL:   defaultOllamaURL,
		LMStudioURL: defaultLMStudioURL,
		VLLMURL:     defaultVLLMURL,
		MLXURL:      defaultMLXURL,
		KeepAlive:   "15m",
	}
}

// Handler wires LocalLLMPlugin into sidecar.Server.
func (p *LocalLLMPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Provider: p,
		UI:       p,
		Cron:     p,
		OnInit:   p.onInit,
		OnHealth: func(_ context.Context) error { return nil },
	}
}

func (p *LocalLLMPlugin) onInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	lc := defaultLocalConfig()
	if cfg != nil {
		if s := strings.TrimSpace(asString(cfg["ollama_url"])); s != "" {
			lc.OllamaURL = strings.TrimRight(s, "/")
		}
		if s := strings.TrimSpace(asString(cfg["lmstudio_url"])); s != "" {
			lc.LMStudioURL = strings.TrimRight(s, "/")
		}
		if s := strings.TrimSpace(asString(cfg["vllm_url"])); s != "" {
			lc.VLLMURL = strings.TrimRight(s, "/")
		}
		if s := strings.TrimSpace(asString(cfg["mlx_url"])); s != "" {
			lc.MLXURL = strings.TrimRight(s, "/")
		}
		if s := strings.TrimSpace(asString(cfg["keep_alive"])); s != "" {
			lc.KeepAlive = s
		}
	}
	p.cfg = lc
	p.mu.Unlock()
	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// RunCron periodically refreshes local runtime discovery and VRAM residency.
func (p *LocalLLMPlugin) RunCron(ctx context.Context, _ string) error {
	p.DiscoverAll(ctx)
	return nil
}

// DiscoverAll concurrently probes Ollama, LM Studio, vLLM, and MLX endpoints.
func (p *LocalLLMPlugin) DiscoverAll(ctx context.Context) map[string]RuntimeStatus {
	cfg := p.snapshotConfig()
	targets := []struct {
		rt, label, endpoint string
	}{
		{PlatformOllama, "Ollama", cfg.OllamaURL},
		{PlatformLMStudio, "LM Studio", cfg.LMStudioURL},
		{PlatformVLLM, "vLLM / SGLang", cfg.VLLMURL},
		{PlatformMLX, "MLX / llama.cpp", cfg.MLXURL},
	}

	var wg sync.WaitGroup
	results := make(map[string]RuntimeStatus, len(targets))
	var resMu sync.Mutex
	for _, t := range targets {
		if strings.TrimSpace(t.endpoint) == "" {
			continue
		}
		wg.Add(1)
		go func(rt, label, ep string) {
			defer wg.Done()
			st := p.probeRuntime(ctx, rt, label, ep)
			resMu.Lock()
			results[rt] = st
			resMu.Unlock()
		}(t.rt, t.label, t.endpoint)
	}
	wg.Wait()

	p.mu.Lock()
	for k, v := range results {
		p.statuses[k] = v
	}
	p.mu.Unlock()
	return results
}

func (p *LocalLLMPlugin) probeRuntime(ctx context.Context, runtimeName, label, endpoint string) RuntimeStatus {
	ep := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	start := time.Now()
	st := RuntimeStatus{
		Runtime:   runtimeName,
		Label:     label,
		Endpoint:  ep,
		CheckedAt: time.Now().UTC(),
	}
	if ep == "" {
		st.Error = "endpoint not configured"
		return st
	}

	if runtimeName == PlatformOllama {
		models, hotMap, err := p.probeOllama(ctx, ep)
		st.LatencyMs = int(time.Since(start).Milliseconds())
		if err != nil {
			st.Error = err.Error()
			return st
		}
		st.Online = true
		for i := range models {
			if hm, ok := hotMap[models[i].Name]; ok {
				models[i].Hot = true
				models[i].VRAMBytes = hm.VRAMBytes
				models[i].ExpiresAt = hm.ExpiresAt
				st.HotCount++
				st.VRAMBytes += hm.VRAMBytes
			}
		}
		// Include any hot model not present in /api/tags (e.g., temporary digest)
		seen := make(map[string]bool, len(models))
		for _, m := range models {
			seen[m.Name] = true
		}
		for name, hm := range hotMap {
			if !seen[name] {
				models = append(models, hm)
				st.HotCount++
				st.VRAMBytes += hm.VRAMBytes
			}
		}
		sort.Slice(models, func(i, j int) bool {
			if models[i].Hot != models[j].Hot {
				return models[i].Hot
			}
			return models[i].Name < models[j].Name
		})
		st.Models = models
		return st
	}

	// OpenAI-compatible /v1/models discovery for LM Studio, vLLM, MLX, llama.cpp
	models, err := p.probeOpenAICompat(ctx, runtimeName, ep)
	st.LatencyMs = int(time.Since(start).Milliseconds())
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.Online = true
	st.Models = models
	return st
}

func (p *LocalLLMPlugin) probeOllama(ctx context.Context, ep string) ([]LocalModelInfo, map[string]LocalModelInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep+"/api/tags", nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := p.probeClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var tagsResp struct {
		Models []struct {
			Name    string `json:"name"`
			Size    int64  `json:"size"`
			Details struct {
				ParameterSize     string `json:"parameter_size"`
				QuantizationLevel string `json:"quantization_level"`
			} `json:"details"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&tagsResp); err != nil {
		return nil, nil, err
	}

	out := make([]LocalModelInfo, 0, len(tagsResp.Models))
	for _, m := range tagsResp.Models {
		if strings.TrimSpace(m.Name) == "" {
			continue
		}
		out = append(out, LocalModelInfo{
			Runtime:      PlatformOllama,
			Endpoint:     ep,
			Name:         m.Name,
			ParamSize:    m.Details.ParameterSize,
			Quantization: m.Details.QuantizationLevel,
			SizeBytes:    m.Size,
		})
	}

	hotMap := make(map[string]LocalModelInfo)
	psReq, err := http.NewRequestWithContext(ctx, http.MethodGet, ep+"/api/ps", nil)
	if err == nil {
		if psResp, psErr := p.probeClient.Do(psReq); psErr == nil {
			defer psResp.Body.Close()
			if psResp.StatusCode < 300 {
				var psData struct {
					Models []struct {
						Name      string    `json:"name"`
						Size      int64     `json:"size"`
						SizeVRAM  int64     `json:"size_vram"`
						ExpiresAt time.Time `json:"expires_at"`
						Details   struct {
							ParameterSize     string `json:"parameter_size"`
							QuantizationLevel string `json:"quantization_level"`
						} `json:"details"`
					} `json:"models"`
				}
				if json.NewDecoder(io.LimitReader(psResp.Body, 2<<20)).Decode(&psData) == nil {
					for _, hm := range psData.Models {
						vram := hm.SizeVRAM
						if vram == 0 {
							vram = hm.Size
						}
						hotMap[hm.Name] = LocalModelInfo{
							Runtime:      PlatformOllama,
							Endpoint:     ep,
							Name:         hm.Name,
							ParamSize:    hm.Details.ParameterSize,
							Quantization: hm.Details.QuantizationLevel,
							SizeBytes:    hm.Size,
							VRAMBytes:    vram,
							Hot:          true,
							ExpiresAt:    hm.ExpiresAt,
						}
					}
				}
			}
		}
	}
	return out, hotMap, nil
}

func (p *LocalLLMPlugin) probeOpenAICompat(ctx context.Context, runtimeName, ep string) ([]LocalModelInfo, error) {
	url := ep + "/v1/models"
	if strings.HasSuffix(ep, "/v1") {
		url = ep + "/models"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.probeClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		return nil, err
	}
	out := make([]LocalModelInfo, 0, len(body.Data))
	for _, m := range body.Data {
		if strings.TrimSpace(m.ID) == "" {
			continue
		}
		out = append(out, LocalModelInfo{
			Runtime:  runtimeName,
			Endpoint: ep,
			Name:     m.ID,
			Hot:      true, // loaded server model in LM Studio / vLLM / MLX
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// WarmupOrUnloadOllama sends POST /api/generate with keep_alive="15m" (warmup) or 0 (unload VRAM).
func (p *LocalLLMPlugin) WarmupOrUnloadOllama(ctx context.Context, model string, unload bool) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return errors.New("model name is required")
	}
	cfg := p.snapshotConfig()
	ep := strings.TrimRight(strings.TrimSpace(cfg.OllamaURL), "/")
	if ep == "" {
		return errors.New("ollama endpoint is not configured")
	}
	payload := map[string]any{
		"model":  model,
		"prompt": "",
		"stream": false,
	}
	if unload {
		payload["keep_alive"] = 0
	} else {
		ka := strings.TrimSpace(cfg.KeepAlive)
		if ka == "" {
			ka = "15m"
		}
		payload["keep_alive"] = ka
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep+"/api/generate", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 45 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("ollama HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

// Probe implements sidecar.ProviderAdapter.Probe.
func (p *LocalLLMPlugin) Probe(ctx context.Context, providerID string, creds map[string]any) (*sidecar.ProviderProbeResult, error) {
	rt := normalizeRuntime(asString(creds["platform"]), providerID, asString(creds["base_url"]))
	ep := strings.TrimRight(strings.TrimSpace(asString(creds["base_url"])), "/")
	if ep == "" {
		ep = p.endpointForRuntime(rt)
	}
	st := p.probeRuntime(ctx, rt, runtimeDisplayLabel(rt), ep)
	p.mu.Lock()
	p.statuses[rt] = st
	p.mu.Unlock()

	if !st.Online {
		return &sidecar.ProviderProbeResult{
			Healthy:   false,
			LatencyMs: st.LatencyMs,
			Error:     st.Error,
		}, nil
	}
	names := make([]string, 0, len(st.Models))
	for _, m := range st.Models {
		names = append(names, m.Name)
	}
	bal := fmt.Sprintf("本地就绪 · %d 模型", len(names))
	if st.VRAMBytes > 0 {
		bal = fmt.Sprintf("热加载 %d · %s", st.HotCount, formatBytes(st.VRAMBytes))
	}
	return &sidecar.ProviderProbeResult{
		Healthy:     true,
		LatencyMs:   st.LatencyMs,
		BalanceText: bal,
		Models:      names,
		Extra: map[string]any{
			"runtime":    rt,
			"hot_count":  st.HotCount,
			"vram_bytes": st.VRAMBytes,
		},
	}, nil
}

// InvokeStream forwards canonical IR requests to a local OpenAI-compatible runtime with zero cost.
func (p *LocalLLMPlugin) InvokeStream(ctx context.Context, req sidecar.ProviderInvokeRequest, stream *sidecar.StreamEmitter) error {
	rt := normalizeRuntime(req.Platform, req.ProviderID, req.BaseURL)
	baseURL := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	if baseURL == "" {
		baseURL = p.endpointForRuntime(rt)
	}
	if baseURL == "" {
		return fmt.Errorf("provider-local-llm: empty base_url for runtime %q", rt)
	}
	chatURL := baseURL + "/v1/chat/completions"
	if strings.HasSuffix(baseURL, "/v1") {
		chatURL = baseURL + "/chat/completions"
	}

	payload := buildOpenAIChatPayload(req.Request)
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL, bytes.NewReader(rawBody))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey := strings.TrimSpace(asString(req.Credentials["api_key"])); apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for k, v := range req.Headers {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			httpReq.Header.Set(k, v)
		}
	}

	resp, err := p.streamClient.Do(httpReq)
	if err != nil {
		_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventError, ErrorCode: "local_unreachable", ErrorMsg: err.Error(), Terminal: true})
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		errRaw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		msg := fmt.Sprintf("local runtime HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errRaw)))
		_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventError, ErrorCode: fmt.Sprintf("http_%d", resp.StatusCode), ErrorMsg: msg, Terminal: true})
		return errors.New(msg)
	}

	if req.Request.Stream && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return consumeOpenAISSE(resp.Body, req.Request.Model, stream)
	}
	return consumeOpenAIJSON(resp.Body, req.Request.Model, stream)
}

func buildOpenAIChatPayload(irReq sidecar.IRRequest) map[string]any {
	msgs := make([]map[string]any, 0, len(irReq.Messages)+1)
	if len(irReq.System) > 0 {
		var sb strings.Builder
		for _, pt := range irReq.System {
			sb.WriteString(pt.Text)
		}
		if s := strings.TrimSpace(sb.String()); s != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": s})
		}
	}
	for _, m := range irReq.Messages {
		role := strings.TrimSpace(m.Role)
		if role == "" {
			role = "user"
		}
		if strings.EqualFold(role, "developer") {
			role = "system"
		}
		var sb strings.Builder
		for _, pt := range m.Parts {
			if pt.Kind == sidecar.PartText {
				sb.WriteString(pt.Text)
			}
		}
		msgs = append(msgs, map[string]any{"role": role, "content": sb.String()})
	}
	body := map[string]any{
		"model":    irReq.Model,
		"messages": msgs,
		"stream":   irReq.Stream,
	}
	if irReq.Stream {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	if len(irReq.Sampling) > 0 && !bytes.Equal(bytes.TrimSpace(irReq.Sampling), []byte("null")) {
		var s struct {
			MaxTokens   *int     `json:"max_tokens,omitempty"`
			Temperature *float64 `json:"temperature,omitempty"`
			TopP        *float64 `json:"top_p,omitempty"`
		}
		if json.Unmarshal(irReq.Sampling, &s) == nil {
			if s.MaxTokens != nil && *s.MaxTokens > 0 {
				body["max_tokens"] = *s.MaxTokens
			}
			if s.Temperature != nil {
				body["temperature"] = *s.Temperature
			}
			if s.TopP != nil {
				body["top_p"] = *s.TopP
			}
		}
	}
	return body
}

func consumeOpenAISSE(r io.Reader, model string, stream *sidecar.StreamEmitter) error {
	if err := stream.EmitResponseStart("local-"+fmt.Sprintf("%d", time.Now().UnixNano()), model); err != nil {
		return err
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	finish := sidecar.FinishStop

	var (
		openPartKind sidecar.IRPartKind
		openPartIdx  = -1
		nextPartIdx  = 0
		openBuf      strings.Builder
	)
	buildFinalPart := func(kind sidecar.IRPartKind, text string) *sidecar.IRPart {
		if kind == sidecar.PartReasoning {
			return &sidecar.IRPart{Kind: kind, Reasoning: text}
		}
		return &sidecar.IRPart{Kind: kind, Text: text}
	}
	closeOpenPart := func() {
		if openPartIdx >= 0 {
			_ = stream.Emit(sidecar.IREvent{
				Kind:     sidecar.EventPartEnd,
				Index:    openPartIdx,
				PartKind: openPartKind,
				Part:     buildFinalPart(openPartKind, openBuf.String()),
			})
			openPartIdx = -1
			openBuf.Reset()
		}
	}
	ensurePart := func(kind sidecar.IRPartKind) int {
		if openPartIdx >= 0 && openPartKind == kind {
			return openPartIdx
		}
		closeOpenPart()
		openPartIdx = nextPartIdx
		openPartKind = kind
		nextPartIdx++
		_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: openPartIdx, PartKind: kind})
		return openPartIdx
	}

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		for _, ch := range chunk.Choices {
			if ch.Delta.ReasoningContent != "" {
				idx := ensurePart(sidecar.PartReasoning)
				openBuf.WriteString(ch.Delta.ReasoningContent)
				_ = stream.Emit(sidecar.IREvent{
					Kind:      sidecar.EventPartDelta,
					Index:     idx,
					PartKind:  sidecar.PartReasoning,
					DeltaText: ch.Delta.ReasoningContent,
					Semantic:  true,
				})
			}
			if ch.Delta.Content != "" {
				idx := ensurePart(sidecar.PartText)
				openBuf.WriteString(ch.Delta.Content)
				_ = stream.EmitTextDelta(idx, ch.Delta.Content)
			}
			if ch.FinishReason == "length" {
				finish = sidecar.FinishLength
			}
		}
		if chunk.Usage != nil && (chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0) {
			closeOpenPart()
			_ = stream.EmitUsage(sidecar.IRUsage{
				Input:  chunk.Usage.PromptTokens,
				Output: chunk.Usage.CompletionTokens,
			})
		}
	}
	closeOpenPart()
	return stream.EmitResponseEnd(finish)
}

func consumeOpenAIJSON(r io.Reader, model string, stream *sidecar.StreamEmitter) error {
	var body struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(io.LimitReader(r, 8<<20)).Decode(&body); err != nil {
		return err
	}
	respID := body.ID
	if respID == "" {
		respID = "local-" + fmt.Sprintf("%d", time.Now().UnixNano())
	}
	if body.Model != "" {
		model = body.Model
	}
	if err := stream.EmitResponseStart(respID, model); err != nil {
		return err
	}
	finish := sidecar.FinishStop
	if len(body.Choices) > 0 {
		msg := body.Choices[0].Message
		partIdx := 0
		if msg.ReasoningContent != "" {
			_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: partIdx, PartKind: sidecar.PartReasoning})
			_ = stream.Emit(sidecar.IREvent{
				Kind:      sidecar.EventPartDelta,
				Index:     partIdx,
				PartKind:  sidecar.PartReasoning,
				DeltaText: msg.ReasoningContent,
				Semantic:  true,
			})
			_ = stream.Emit(sidecar.IREvent{
				Kind:     sidecar.EventPartEnd,
				Index:    partIdx,
				PartKind: sidecar.PartReasoning,
				Part:     &sidecar.IRPart{Kind: sidecar.PartReasoning, Reasoning: msg.ReasoningContent},
			})
			partIdx++
		}
		if msg.Content != "" {
			_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: partIdx, PartKind: sidecar.PartText})
			_ = stream.EmitTextDelta(partIdx, msg.Content)
			_ = stream.Emit(sidecar.IREvent{
				Kind:     sidecar.EventPartEnd,
				Index:    partIdx,
				PartKind: sidecar.PartText,
				Part:     &sidecar.IRPart{Kind: sidecar.PartText, Text: msg.Content},
			})
		}
		if body.Choices[0].FinishReason == "length" {
			finish = sidecar.FinishLength
		}
	}
	if body.Usage != nil {
		_ = stream.EmitUsage(sidecar.IRUsage{
			Input:  body.Usage.PromptTokens,
			Output: body.Usage.CompletionTokens,
		})
	}
	return stream.EmitResponseEnd(finish)
}

// RenderView renders the Local LLMs management page and topology/provider slots in Meso SDUI.
func (p *LocalLLMPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch req.SlotID {
	case sdui.SlotProvidersRowBadges:
		st := p.aggregateSummary()
		lbl := "本地未扫描"
		tone := sdui.ToneNeutral
		if st.OnlineRuntimes > 0 {
			tone = sdui.ToneSuccess
			if st.TotalVRAMBytes > 0 {
				lbl = fmt.Sprintf("热加载 %d · %s", st.TotalHotModels, formatBytes(st.TotalVRAMBytes))
			} else {
				lbl = fmt.Sprintf("本地在线 · %d 模型", st.TotalModels)
			}
		}
		pill := sdui.StatusPill(lbl, tone).WithID("local-llm-badge")
		return sdui.Response(&pill), nil

	case sdui.SlotHomeTopologyRight:
		st := p.aggregateSummary()
		tone := sdui.ToneNeutral
		badge := "待扫描"
		if st.OnlineRuntimes > 0 {
			tone = sdui.ToneSuccess
			badge = fmt.Sprintf("%d 引擎在线", st.OnlineRuntimes)
		}
		vramLbl := "显存 0 B"
		if st.TotalVRAMBytes > 0 {
			vramLbl = "VRAM " + formatBytes(st.TotalVRAMBytes)
		}
		card := sdui.MesoCard("本地推理节点 (Local GPU)",
			sdui.Row(
				sdui.StatusPill(fmt.Sprintf("%d 个模型", st.TotalModels), sdui.ToneAccent),
				sdui.Badge(vramLbl, sdui.ToneNeutral),
				sdui.Badge("零费用", sdui.ToneSuccess),
			).WithProp("wrap", true),
			sdui.Text("Ollama · LM Studio · vLLM · MLX").WithProp("variant", "caption"),
		).WithID("local-llm-topo-card").
			WithTone(tone).
			WithProp("variant", "elevated").
			WithProp("badge", badge)
		return sdui.Response(&card), nil

	default:
		root := p.buildPageView()
		return sdui.Response(&root), nil
	}
}

// HandleEvent handles endpoint saving, discovery scans, and Ollama model warmup/unload actions.
func (p *LocalLLMPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch strings.TrimSpace(ev.ActionID) {
	case "save_endpoints":
		cfg := p.snapshotConfig()
		if v, ok := ev.FormValues["ollama_url"].(string); ok {
			cfg.OllamaURL = strings.TrimRight(strings.TrimSpace(v), "/")
		}
		if v, ok := ev.FormValues["lmstudio_url"].(string); ok {
			cfg.LMStudioURL = strings.TrimRight(strings.TrimSpace(v), "/")
		}
		if v, ok := ev.FormValues["vllm_url"].(string); ok {
			cfg.VLLMURL = strings.TrimRight(strings.TrimSpace(v), "/")
		}
		if v, ok := ev.FormValues["mlx_url"].(string); ok {
			cfg.MLXURL = strings.TrimRight(strings.TrimSpace(v), "/")
		}
		if v, ok := ev.FormValues["keep_alive"].(string); ok && strings.TrimSpace(v) != "" {
			cfg.KeepAlive = strings.TrimSpace(v)
		}
		p.mu.Lock()
		p.cfg = cfg
		p.mu.Unlock()
		if err := p.persistConfig(ctx, host, cfg); err != nil {
			return nil, err
		}
		p.DiscoverAll(ctx)
		root := p.buildPageView()
		return sdui.Response(&root).
			WithToast("本地推理端点已保存并完成刷新扫描", sdui.ToneSuccess).
			WithRefresh("topology", "providers"), nil

	case "scan_now":
		res := p.DiscoverAll(ctx)
		online := 0
		totalModels := 0
		for _, st := range res {
			if st.Online {
				online++
				totalModels += len(st.Models)
			}
		}
		root := p.buildPageView()
		msg := fmt.Sprintf("扫描完成：%d 个本地引擎在线，共发现 %d 个模型", online, totalModels)
		tone := sdui.ToneSuccess
		if online == 0 {
			msg = "未检测到在线的本地推理引擎，请确认 Ollama / LM Studio / vLLM 已启动"
			tone = sdui.ToneWarning
		}
		return sdui.Response(&root).
			WithToast(msg, tone).
			WithRefresh("topology", "providers"), nil

	case "warmup_model":
		model := strings.TrimSpace(asString(ev.FormValues["target_model"]))
		p.mu.Lock()
		p.targetMod = model
		p.mu.Unlock()
		if model == "" {
			root := p.buildPageView()
			return sdui.Response(&root).WithToast("请先填写要预热的 Ollama 模型名（如 qwen3:8b）", sdui.ToneWarning), nil
		}
		if err := p.WarmupOrUnloadOllama(ctx, model, false); err != nil {
			root := p.buildPageView()
			return sdui.Response(&root).WithToast("预热失败："+err.Error(), sdui.ToneDanger), nil
		}
		p.DiscoverAll(ctx)
		root := p.buildPageView()
		return sdui.Response(&root).
			WithToast("已将模型「"+model+"」预热加载至显存", sdui.ToneSuccess).
			WithRefresh("topology"), nil

	case "unload_model":
		model := strings.TrimSpace(asString(ev.FormValues["target_model"]))
		p.mu.Lock()
		p.targetMod = model
		p.mu.Unlock()
		if model == "" {
			root := p.buildPageView()
			return sdui.Response(&root).WithToast("请先填写要卸载的 Ollama 模型名", sdui.ToneWarning), nil
		}
		if err := p.WarmupOrUnloadOllama(ctx, model, true); err != nil {
			root := p.buildPageView()
			return sdui.Response(&root).WithToast("卸载失败："+err.Error(), sdui.ToneDanger), nil
		}
		p.DiscoverAll(ctx)
		root := p.buildPageView()
		return sdui.Response(&root).
			WithToast("已卸载模型「"+model+"」并释放显存", sdui.ToneSuccess).
			WithRefresh("topology"), nil

	default:
		root := p.buildPageView()
		return sdui.Response(&root), nil
	}
}

type localSummary struct {
	OnlineRuntimes int
	TotalModels    int
	TotalHotModels int
	TotalVRAMBytes int64
}

func (p *LocalLLMPlugin) aggregateSummary() localSummary {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var s localSummary
	for _, st := range p.statuses {
		if st.Online {
			s.OnlineRuntimes++
		}
		s.TotalModels += len(st.Models)
		s.TotalHotModels += st.HotCount
		s.TotalVRAMBytes += st.VRAMBytes
	}
	return s
}

func (p *LocalLLMPlugin) buildPageView() sdui.UINode {
	cfg := p.snapshotConfig()
	sum := p.aggregateSummary()
	p.mu.RLock()
	targetMod := p.targetMod
	statuses := make([]RuntimeStatus, 0, len(p.statuses))
	for _, rt := range []string{PlatformOllama, PlatformLMStudio, PlatformVLLM, PlatformMLX} {
		if st, ok := p.statuses[rt]; ok {
			statuses = append(statuses, st)
		}
	}
	p.mu.RUnlock()

	kpiRow := sdui.Grid(4,
		sdui.KpiMetric("在线本地引擎", fmt.Sprintf("%d / 4", sum.OnlineRuntimes), "Ollama / LM Studio / vLLM / MLX", sdui.ToneAccent),
		sdui.KpiMetric("已发现模型", fmt.Sprintf("%d", sum.TotalModels), "本地可用推理模型数", sdui.ToneNeutral),
		sdui.KpiMetric("显存常驻热模型", fmt.Sprintf("%d", sum.TotalHotModels), "无需冷启动即刻响应", sdui.ToneSuccess),
		sdui.KpiMetric("Ollama 显存占用", formatBytes(sum.TotalVRAMBytes), "实时 /api/ps 采样", sdui.ToneWarning),
	).WithID("local-kpi-grid")

	cfgCard := sdui.MesoCard("本地与局域网推理端点",
		sdui.SettingRow("Ollama 地址", "支持 /api/tags 模型发现与 /api/ps 实时显存监控",
			sdui.Input("ollama_url", defaultOllamaURL, cfg.OllamaURL).WithProp("width", 240).WithID("local-ollama-url"),
		),
		sdui.Divider(),
		sdui.SettingRow("LM Studio 地址", "OpenAI 兼容本地服务（默认 1234 端口）",
			sdui.Input("lmstudio_url", defaultLMStudioURL, cfg.LMStudioURL).WithProp("width", 240).WithID("local-lmstudio-url"),
		),
		sdui.Divider(),
		sdui.SettingRow("vLLM / SGLang 地址", "高性能局域网 GPU 推理集群（默认 8000 端口）",
			sdui.Input("vllm_url", defaultVLLMURL, cfg.VLLMURL).WithProp("width", 240).WithID("local-vllm-url"),
		),
		sdui.Divider(),
		sdui.SettingRow("MLX / llama.cpp 地址", "Apple Silicon MLX Server 或 llama-server（默认 8080 端口）",
			sdui.Input("mlx_url", defaultMLXURL, cfg.MLXURL).WithProp("width", 240).WithID("local-mlx-url"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Button("立即扫描本机引擎", "scan_now", sdui.ToneNeutral).WithID("local-scan-btn"),
			sdui.Spacer(0),
			sdui.Button("保存端点并扫描", "save_endpoints", sdui.ToneAccent).WithID("local-save-btn"),
		),
	).WithID("local-config-card")

	vramCard := sdui.MesoCard("Ollama 显存预热与释放",
		sdui.SettingRow("目标模型名", "输入已拉取的 Ollama 模型名（例如 qwen3:8b、deepseek-r1:14b）",
			sdui.Input("target_model", "qwen3:8b", targetMod).WithProp("width", 220).WithID("local-target-model"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Text("预热加载可消除首次对话冷启动延迟；卸载可立即回收 Mac 统一内存 / GPU 显存。").WithProp("variant", "caption"),
			sdui.Spacer(0),
			sdui.Button("卸载释放显存", "unload_model", sdui.ToneDanger).WithID("local-unload-btn"),
			sdui.Button("预热加载至显存", "warmup_model", sdui.ToneAccent).WithID("local-warmup-btn"),
		).WithProp("wrap", true),
	).WithID("local-vram-card")

	cols := []sdui.TableColumnSpec{
		{ID: "runtime", TitleZh: "引擎", TitleEn: "Runtime", Width: 110, Renderer: "text"},
		{ID: "model", TitleZh: "模型名称", TitleEn: "Model", Renderer: "text"},
		{ID: "spec", TitleZh: "参数 / 量化", TitleEn: "Spec", Width: 120, Renderer: "text"},
		{ID: "vram", TitleZh: "显存状态", TitleEn: "VRAM", Width: 140, Renderer: "text"},
	}
	rows := make([]map[string]any, 0)
	for _, st := range statuses {
		for _, m := range st.Models {
			spec := strings.TrimSpace(strings.TrimSpace(m.ParamSize) + " " + strings.TrimSpace(m.Quantization))
			if spec == "" {
				if m.SizeBytes > 0 {
					spec = formatBytes(m.SizeBytes)
				} else {
					spec = "—"
				}
			}
			vram := "冷态（未加载）"
			if m.Hot {
				if m.VRAMBytes > 0 {
					vram = "热常驻 · " + formatBytes(m.VRAMBytes)
				} else {
					vram = "在线就绪"
				}
			}
			rows = append(rows, map[string]any{
				"runtime": st.Label,
				"model":   m.Name,
				"spec":    spec,
				"vram":    vram,
			})
		}
	}

	var tableNode sdui.UINode
	if len(rows) > 0 {
		tableNode = sdui.DataTable(cols, rows).WithID("local-models-table")
	} else {
		tableNode = sdui.Text("尚未扫描到本地模型，请点击上方「立即扫描本机引擎」探测运行中的 Ollama / LM Studio / vLLM / MLX。").
			WithProp("muted", true).WithID("local-models-empty")
	}

	modelsCard := sdui.MesoCard("已发现的本地模型清单", tableNode).WithID("local-models-card")

	return sdui.Column(kpiRow, cfgCard, vramCard, modelsCard).WithID("local-llm-root").WithProp("gap", 12)
}

func (p *LocalLLMPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return nil, nil
}

func (p *LocalLLMPlugin) endpointForRuntime(rt string) string {
	cfg := p.snapshotConfig()
	switch rt {
	case PlatformLMStudio:
		return cfg.LMStudioURL
	case PlatformVLLM:
		return cfg.VLLMURL
	case PlatformMLX:
		return cfg.MLXURL
	default:
		return cfg.OllamaURL
	}
}

func normalizeRuntime(platform, providerID, baseURL string) string {
	hint := strings.ToLower(strings.TrimSpace(platform + " " + providerID + " " + baseURL))
	switch {
	case strings.Contains(hint, "lmstudio") || strings.Contains(hint, ":1234"):
		return PlatformLMStudio
	case strings.Contains(hint, "vllm") || strings.Contains(hint, "sglang") || strings.Contains(hint, ":8000"):
		return PlatformVLLM
	case strings.Contains(hint, "mlx") || strings.Contains(hint, "llama.cpp") || strings.Contains(hint, ":8080"):
		return PlatformMLX
	default:
		return PlatformOllama
	}
}

func runtimeDisplayLabel(rt string) string {
	switch rt {
	case PlatformLMStudio:
		return "LM Studio"
	case PlatformVLLM:
		return "vLLM / SGLang"
	case PlatformMLX:
		return "MLX / llama.cpp"
	default:
		return "Ollama"
	}
}

func (p *LocalLLMPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	p.mu.RLock()
	already := p.loaded
	p.mu.RUnlock()
	if !already {
		p.hydrateFromKV(ctx, host)
	}
}

func (p *LocalLLMPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	if raw, _, found, err := host.KVGet(ctx, kvCollection, kvKeyConfig); err == nil && found && len(raw) > 0 {
		var lc LocalConfig
		if json.Unmarshal(raw, &lc) == nil {
			p.mu.Lock()
			p.cfg = lc
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.loaded = true
	p.mu.Unlock()
}

func (p *LocalLLMPlugin) persistConfig(ctx context.Context, host *sidecar.HostClient, cfg LocalConfig) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvKeyConfig, b, nil, 0)
	return err
}

func (p *LocalLLMPlugin) snapshotConfig() LocalConfig {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg
}

func formatBytes(b int64) string {
	if b <= 0 {
		return "0 B"
	}
	const gb = 1024 * 1024 * 1024
	const mb = 1024 * 1024
	if b >= gb {
		return fmt.Sprintf("%.1f GB", float64(b)/float64(gb))
	}
	if b >= mb {
		return fmt.Sprintf("%.0f MB", float64(b)/float64(mb))
	}
	return fmt.Sprintf("%d B", b)
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
