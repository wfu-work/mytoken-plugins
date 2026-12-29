package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID        = "mytoken-media-studio"
	kvCollection    = "media_studio_state"
	kvStoreKey      = "store"
	maxGalleryItems = 60
)

// MediaConfig stores per-modality upstream endpoints, keys, and default models.
type MediaConfig struct {
	DefaultBaseURL     string `json:"default_base_url"`
	DefaultAPIKey      string `json:"default_api_key"`
	ImageBaseURL       string `json:"image_base_url"`
	ImageAPIKey        string `json:"image_api_key"`
	ImageDefaultModel  string `json:"image_default_model"`
	AudioBaseURL       string `json:"audio_base_url"`
	AudioAPIKey        string `json:"audio_api_key"`
	TTSDefaultModel    string `json:"tts_default_model"`
	TTSDefaultVoice    string `json:"tts_default_voice"`
	ASRDefaultModel    string `json:"asr_default_model"`
	EmbedBaseURL       string `json:"embed_base_url"`
	EmbedAPIKey        string `json:"embed_api_key"`
	EmbedDefaultModel  string `json:"embed_default_model"`
	RerankBaseURL      string `json:"rerank_base_url"`
	RerankAPIKey       string `json:"rerank_api_key"`
	RerankDefaultModel string `json:"rerank_default_model"`
}

// MediaJob records one multimodal generation/synthesis/embedding/rerank operation in the gallery.
type MediaJob struct {
	ID            string    `json:"id"`
	Kind          string    `json:"kind"` // image | tts | asr | embedding | rerank
	Model         string    `json:"model"`
	InputSummary  string    `json:"input_summary"`
	OutputSummary string    `json:"output_summary"`
	OutputURL     string    `json:"output_url,omitempty"`
	StatusCode    int       `json:"status_code"`
	DurationMs    int64     `json:"duration_ms"`
	CreatedAt     time.Time `json:"created_at"`
}

// MediaState holds persisted configuration, counters, and recent gallery items.
type MediaState struct {
	Config       MediaConfig `json:"config"`
	ImageCalls   int64       `json:"image_calls"`
	AudioCalls   int64       `json:"audio_calls"`
	EmbedCalls   int64       `json:"embed_calls"`
	RerankCalls  int64       `json:"rerank_calls"`
	Gallery      []MediaJob  `json:"gallery"`
}

func defaultMediaState() MediaState {
	return MediaState{
		Config: MediaConfig{
			DefaultBaseURL:     "https://api.openai.com/v1",
			ImageDefaultModel:  "gpt-image-1",
			TTSDefaultModel:    "gpt-4o-mini-tts",
			TTSDefaultVoice:    "alloy",
			ASRDefaultModel:    "whisper-1",
			EmbedDefaultModel:  "text-embedding-3-small",
			RerankDefaultModel: "BAAI/bge-reranker-v2-m3",
		},
	}
}

// MediaStudioPlugin implements HTTPHandler and UIHandler for multimodal AI endpoints.
type MediaStudioPlugin struct {
	mu         sync.RWMutex
	state      MediaState
	loaded     bool
	httpClient *http.Client
	nowFn      func() time.Time
}

// NewMediaStudioPlugin constructs a new MediaStudioPlugin.
func NewMediaStudioPlugin() *MediaStudioPlugin {
	return &MediaStudioPlugin{
		state:      defaultMediaState(),
		httpClient: &http.Client{Timeout: 120 * time.Second},
		nowFn:      time.Now,
	}
}

// Handler wires the Sidecar SDK capabilities.
func (p *MediaStudioPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		HTTP: p,
		UI:   p,
		OnInit: func(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
			p.ensureLoaded(ctx, host)
			p.applyBootstrapConfig(cfg)
			return nil
		},
		OnHealth: func(context.Context) error { return nil },
	}
}

func (p *MediaStudioPlugin) applyBootstrapConfig(raw map[string]any) {
	if len(raw) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := raw["default_base_url"].(string); ok && strings.TrimSpace(s) != "" && p.state.Config.DefaultBaseURL == "https://api.openai.com/v1" {
		p.state.Config.DefaultBaseURL = strings.TrimSpace(s)
	}
	if s, ok := raw["image_default_model"].(string); ok && strings.TrimSpace(s) != "" {
		p.state.Config.ImageDefaultModel = strings.TrimSpace(s)
	}
	if s, ok := raw["tts_default_voice"].(string); ok && strings.TrimSpace(s) != "" {
		p.state.Config.TTSDefaultVoice = strings.TrimSpace(s)
	}
}

func (p *MediaStudioPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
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
		var saved MediaState
		if json.Unmarshal(raw, &saved) == nil {
			if saved.Config.DefaultBaseURL == "" {
				saved.Config.DefaultBaseURL = "https://api.openai.com/v1"
			}
			if saved.Config.ImageDefaultModel == "" {
				saved.Config.ImageDefaultModel = "gpt-image-1"
			}
			if saved.Config.TTSDefaultModel == "" {
				saved.Config.TTSDefaultModel = "gpt-4o-mini-tts"
			}
			if saved.Config.TTSDefaultVoice == "" {
				saved.Config.TTSDefaultVoice = "alloy"
			}
			if saved.Config.EmbedDefaultModel == "" {
				saved.Config.EmbedDefaultModel = "text-embedding-3-small"
			}
			if saved.Config.RerankDefaultModel == "" {
				saved.Config.RerankDefaultModel = "BAAI/bge-reranker-v2-m3"
			}
			p.state = saved
		}
	}
}

func (p *MediaStudioPlugin) persistState(ctx context.Context, host *sidecar.HostClient) error {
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

func (p *MediaStudioPlugin) resolveModalityUpstream(kind string) (baseURL, apiKey string) {
	p.mu.RLock()
	cfg := p.state.Config
	p.mu.RUnlock()
	switch kind {
	case "image":
		return firstNonEmpty(cfg.ImageBaseURL, cfg.DefaultBaseURL), firstNonEmpty(cfg.ImageAPIKey, cfg.DefaultAPIKey)
	case "tts", "asr":
		return firstNonEmpty(cfg.AudioBaseURL, cfg.DefaultBaseURL), firstNonEmpty(cfg.AudioAPIKey, cfg.DefaultAPIKey)
	case "embedding":
		return firstNonEmpty(cfg.EmbedBaseURL, cfg.DefaultBaseURL), firstNonEmpty(cfg.EmbedAPIKey, cfg.DefaultAPIKey)
	case "rerank":
		return firstNonEmpty(cfg.RerankBaseURL, cfg.DefaultBaseURL), firstNonEmpty(cfg.RerankAPIKey, cfg.DefaultAPIKey)
	default:
		return cfg.DefaultBaseURL, cfg.DefaultAPIKey
	}
}

func (p *MediaStudioPlugin) recordJob(ctx context.Context, host *sidecar.HostClient, job MediaJob) {
	p.mu.Lock()
	switch job.Kind {
	case "image":
		p.state.ImageCalls++
	case "tts", "asr":
		p.state.AudioCalls++
	case "embedding":
		p.state.EmbedCalls++
	case "rerank":
		p.state.RerankCalls++
	}
	p.state.Gallery = append([]MediaJob{job}, p.state.Gallery...)
	if len(p.state.Gallery) > maxGalleryItems {
		p.state.Gallery = p.state.Gallery[:maxGalleryItems]
	}
	p.mu.Unlock()
	_ = p.persistState(ctx, host)
}

// HandleHTTP exposes unified OpenAI/Cohere-compatible multimodal routes under /api/v1/plugins/mytoken-media-studio/http/*.
func (p *MediaStudioPlugin) HandleHTTP(ctx context.Context, req sidecar.HTTPRequest) (*sidecar.HTTPResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	cleanPath := strings.TrimRight(strings.TrimSpace(req.Path), "/")
	if cleanPath == "" {
		cleanPath = "/"
	}

	switch cleanPath {
	case "/", "/health":
		p.mu.RLock()
		snap := map[string]any{
			"service":      PluginID,
			"image_calls":  p.state.ImageCalls,
			"audio_calls":  p.state.AudioCalls,
			"embed_calls":  p.state.EmbedCalls,
			"rerank_calls": p.state.RerankCalls,
			"gallery_size": len(p.state.Gallery),
			"routes": []string{
				"POST /v1/images/generations",
				"POST /v1/audio/speech",
				"POST /v1/audio/transcriptions",
				"POST /v1/embeddings",
				"POST /v1/rerank",
			},
		}
		p.mu.RUnlock()
		return jsonResp(http.StatusOK, snap), nil

	case "/gallery":
		p.mu.RLock()
		items := append([]MediaJob(nil), p.state.Gallery...)
		p.mu.RUnlock()
		return jsonResp(http.StatusOK, map[string]any{"count": len(items), "items": items}), nil

	case "/v1/images/generations", "/images/generations":
		return p.proxyJSONModality(ctx, host, req, "image", "/images/generations"), nil

	case "/v1/audio/speech", "/audio/speech":
		return p.proxyJSONModality(ctx, host, req, "tts", "/audio/speech"), nil

	case "/v1/audio/transcriptions", "/audio/transcriptions":
		return p.proxyRawModality(ctx, host, req, "asr", "/audio/transcriptions"), nil

	case "/v1/embeddings", "/embeddings":
		return p.proxyJSONModality(ctx, host, req, "embedding", "/embeddings"), nil

	case "/v1/rerank", "/rerank":
		return p.proxyJSONModality(ctx, host, req, "rerank", "/rerank"), nil

	default:
		return jsonResp(http.StatusNotFound, map[string]any{
			"error": "unknown media route; supported: /v1/images/generations, /v1/audio/speech, /v1/audio/transcriptions, /v1/embeddings, /v1/rerank, /gallery, /health",
		}), nil
	}
}

func (p *MediaStudioPlugin) proxyJSONModality(ctx context.Context, host *sidecar.HostClient, req sidecar.HTTPRequest, kind, suffix string) *sidecar.HTTPResponse {
	if req.Method != http.MethodPost {
		return jsonResp(http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
	}
	baseURL, apiKey := p.resolveModalityUpstream(kind)
	if baseURL == "" {
		return jsonResp(http.StatusServiceUnavailable, map[string]any{"error": "upstream base URL is not configured for " + kind})
	}

	var payload map[string]any
	if err := json.Unmarshal(req.Body, &payload); err != nil {
		return jsonResp(http.StatusBadRequest, map[string]any{"error": "invalid JSON request body"})
	}

	p.mu.RLock()
	cfg := p.state.Config
	p.mu.RUnlock()

	model := strVal(payload["model"])
	if model == "" {
		switch kind {
		case "image":
			model = cfg.ImageDefaultModel
		case "tts":
			model = cfg.TTSDefaultModel
		case "embedding":
			model = cfg.EmbedDefaultModel
		case "rerank":
			model = cfg.RerankDefaultModel
		}
		if model != "" {
			payload["model"] = model
		}
	}
	if kind == "tts" && strVal(payload["voice"]) == "" && cfg.TTSDefaultVoice != "" {
		payload["voice"] = cfg.TTSDefaultVoice
	}

	outBody, _ := json.Marshal(payload)
	targetURL := joinUpstreamPath(baseURL, suffix)
	start := p.nowFn()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(outBody))
	if err != nil {
		return jsonResp(http.StatusBadGateway, map[string]any{"error": err.Error()})
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if auth := headerCI(req.Headers, "Authorization"); auth != "" && apiKey == "" {
		httpReq.Header.Set("Authorization", auth)
	} else if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return jsonResp(http.StatusBadGateway, map[string]any{"error": "upstream request failed: " + err.Error()})
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 24<<20))
	if err != nil {
		return jsonResp(http.StatusBadGateway, map[string]any{"error": "read upstream response: " + err.Error()})
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		if kind == "tts" {
			ct = "audio/mpeg"
		} else {
			ct = "application/json"
		}
	}

	job := MediaJob{
		ID:           fmt.Sprintf("med-%d", start.UnixNano()),
		Kind:         kind,
		Model:        model,
		InputSummary: summarizeInput(kind, payload),
		StatusCode:   resp.StatusCode,
		DurationMs:   p.nowFn().Sub(start).Milliseconds(),
		CreatedAt:    start.UTC(),
	}
	job.OutputSummary, job.OutputURL = summarizeOutput(kind, resp.StatusCode, ct, respBytes)
	p.recordJob(ctx, host, job)

	return &sidecar.HTTPResponse{
		Status:  resp.StatusCode,
		Headers: map[string]string{"Content-Type": ct},
		Body:    respBytes,
	}
}

func (p *MediaStudioPlugin) proxyRawModality(ctx context.Context, host *sidecar.HostClient, req sidecar.HTTPRequest, kind, suffix string) *sidecar.HTTPResponse {
	if req.Method != http.MethodPost {
		return jsonResp(http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
	}
	baseURL, apiKey := p.resolveModalityUpstream(kind)
	if baseURL == "" {
		return jsonResp(http.StatusServiceUnavailable, map[string]any{"error": "upstream base URL is not configured for " + kind})
	}
	targetURL := joinUpstreamPath(baseURL, suffix)
	start := p.nowFn()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(req.Body))
	if err != nil {
		return jsonResp(http.StatusBadGateway, map[string]any{"error": err.Error()})
	}
	if ct := headerCI(req.Headers, "Content-Type"); ct != "" {
		httpReq.Header.Set("Content-Type", ct)
	}
	if auth := headerCI(req.Headers, "Authorization"); auth != "" && apiKey == "" {
		httpReq.Header.Set("Authorization", auth)
	} else if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return jsonResp(http.StatusBadGateway, map[string]any{"error": "upstream request failed: " + err.Error()})
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	ct := firstNonEmpty(resp.Header.Get("Content-Type"), "application/json")

	p.mu.RLock()
	asrModel := p.state.Config.ASRDefaultModel
	p.mu.RUnlock()
	outSummary, _ := summarizeOutput(kind, resp.StatusCode, ct, respBytes)
	p.recordJob(ctx, host, MediaJob{
		ID:            fmt.Sprintf("med-%d", start.UnixNano()),
		Kind:          kind,
		Model:         asrModel,
		InputSummary:  fmt.Sprintf("音频上传 (%d bytes)", len(req.Body)),
		OutputSummary: outSummary,
		StatusCode:    resp.StatusCode,
		DurationMs:    p.nowFn().Sub(start).Milliseconds(),
		CreatedAt:     start.UTC(),
	})

	return &sidecar.HTTPResponse{
		Status:  resp.StatusCode,
		Headers: map[string]string{"Content-Type": ct},
		Body:    respBytes,
	}
}

// ============================================================================
// Meso SDUI Studio & Gallery Page
// ============================================================================

func (p *MediaStudioPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))
	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *MediaStudioPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch strings.TrimSpace(ev.ActionID) {
	case "save_media_config":
		p.mu.Lock()
		if s := strVal(ev.FormValues["default_base_url"]); s != "" {
			p.state.Config.DefaultBaseURL = s
		}
		if s := strVal(ev.FormValues["default_api_key"]); s != "" {
			p.state.Config.DefaultAPIKey = s
		}
		if _, exists := ev.FormValues["image_base_url"]; exists {
			p.state.Config.ImageBaseURL = strVal(ev.FormValues["image_base_url"])
		}
		if s := strVal(ev.FormValues["image_api_key"]); s != "" {
			p.state.Config.ImageAPIKey = s
		}
		if s := strVal(ev.FormValues["image_default_model"]); s != "" {
			p.state.Config.ImageDefaultModel = s
		}
		if _, exists := ev.FormValues["audio_base_url"]; exists {
			p.state.Config.AudioBaseURL = strVal(ev.FormValues["audio_base_url"])
		}
		if s := strVal(ev.FormValues["audio_api_key"]); s != "" {
			p.state.Config.AudioAPIKey = s
		}
		if s := strVal(ev.FormValues["tts_default_model"]); s != "" {
			p.state.Config.TTSDefaultModel = s
		}
		if s := strVal(ev.FormValues["tts_default_voice"]); s != "" {
			p.state.Config.TTSDefaultVoice = s
		}
		if _, exists := ev.FormValues["embed_base_url"]; exists {
			p.state.Config.EmbedBaseURL = strVal(ev.FormValues["embed_base_url"])
		}
		if s := strVal(ev.FormValues["embed_default_model"]); s != "" {
			p.state.Config.EmbedDefaultModel = s
		}
		if _, exists := ev.FormValues["rerank_base_url"]; exists {
			p.state.Config.RerankBaseURL = strVal(ev.FormValues["rerank_base_url"])
		}
		if s := strVal(ev.FormValues["rerank_default_model"]); s != "" {
			p.state.Config.RerankDefaultModel = s
		}
		p.mu.Unlock()
		_ = p.persistState(ctx, host)
		root := p.buildPage()
		return sdui.Response(&root).WithToast("多模态媒体路由配置已保存", sdui.ToneSuccess), nil

	case "quick_generate_image":
		prompt := strVal(ev.FormValues["studio_prompt"])
		if prompt == "" {
			root := p.buildPage()
			return sdui.Response(&root).WithToast("请输入图像提示词 Prompt", sdui.ToneWarning), nil
		}
		size := firstNonEmpty(strVal(ev.FormValues["studio_size"]), "1024x1024")
		reqRaw, _ := json.Marshal(map[string]any{"prompt": prompt, "size": size, "n": 1})
		resp := p.proxyJSONModality(ctx, host, sidecar.HTTPRequest{
			Method: http.MethodPost,
			Path:   "/v1/images/generations",
			Body:   reqRaw,
		}, "image", "/images/generations")
		root := p.buildPage()
		if resp.Status >= 300 {
			return sdui.Response(&root).WithToast(fmt.Sprintf("图像生成失败 (HTTP %d): %s", resp.Status, truncateRunes(string(resp.Body), 90)), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast("图像生成完成，已归档至下方媒体画廊", sdui.ToneSuccess), nil

	case "quick_tts_test":
		input := strVal(ev.FormValues["studio_tts_text"])
		if input == "" {
			root := p.buildPage()
			return sdui.Response(&root).WithToast("请输入要合成的语音文案", sdui.ToneWarning), nil
		}
		reqRaw, _ := json.Marshal(map[string]any{"input": input})
		resp := p.proxyJSONModality(ctx, host, sidecar.HTTPRequest{
			Method: http.MethodPost,
			Path:   "/v1/audio/speech",
			Body:   reqRaw,
		}, "tts", "/audio/speech")
		root := p.buildPage()
		if resp.Status >= 300 {
			return sdui.Response(&root).WithToast(fmt.Sprintf("语音合成失败 (HTTP %d)", resp.Status), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast(fmt.Sprintf("语音合成成功 (%d 字节音频)，已记录至画廊", len(resp.Body)), sdui.ToneSuccess), nil

	case "clear_gallery":
		p.mu.Lock()
		p.state.Gallery = nil
		p.mu.Unlock()
		_ = p.persistState(ctx, host)
		root := p.buildPage()
		return sdui.Response(&root).WithToast("已清空媒体历史画廊", sdui.ToneNeutral), nil
	}

	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *MediaStudioPlugin) GetPatches(context.Context) ([]sdui.UIPatch, error) { return nil, nil }

func (p *MediaStudioPlugin) buildPage() sdui.UINode {
	p.mu.RLock()
	st := p.state
	gallery := append([]MediaJob(nil), st.Gallery...)
	p.mu.RUnlock()

	kpis := sdui.Grid(4,
		sdui.KpiMetric("图像生成", fmt.Sprintf("%d", st.ImageCalls), st.Config.ImageDefaultModel, sdui.ToneAccent),
		sdui.KpiMetric("语音 TTS / ASR", fmt.Sprintf("%d", st.AudioCalls), "音色 "+st.Config.TTSDefaultVoice, sdui.ToneSuccess),
		sdui.KpiMetric("Embedding / Rerank", fmt.Sprintf("%d / %d", st.EmbedCalls, st.RerankCalls), st.Config.EmbedDefaultModel, sdui.ToneWarning),
		sdui.KpiMetric("画廊归档记录", fmt.Sprintf("%d", len(gallery)), "支持 5 条标准多模态路由", sdui.ToneNeutral),
	).WithID("media-kpi-grid")

	basePrefix := "/api/v1/plugins/" + PluginID + "/http"
	routesCard := sdui.MesoCard("统一多模态接入端点（OpenAI / Cohere 标准协议）",
		sdui.KeyValueRow("图像生成 (Images)", "POST "+basePrefix+"/v1/images/generations"),
		sdui.KeyValueRow("语音合成 (TTS)", "POST "+basePrefix+"/v1/audio/speech"),
		sdui.KeyValueRow("语音转写 (Whisper ASR)", "POST "+basePrefix+"/v1/audio/transcriptions"),
		sdui.KeyValueRow("向量嵌入 (Embeddings)", "POST "+basePrefix+"/v1/embeddings"),
		sdui.KeyValueRow("文档重排 (Rerank)", "POST "+basePrefix+"/v1/rerank"),
	).WithID("media-routes-card")

	keyHint := func(saved string) string {
		if saved != "" {
			return "已保存密钥（留空保持不变）"
		}
		return "sk-...（留空复用默认密钥）"
	}

	cfgCard := sdui.MesoCard("多模态上游分流配置",
		sdui.SettingRow("通用默认上游（兜底）", "未单独配置模态上游时统一转发至此 OpenAI 兼容网关",
			sdui.Row(
				sdui.Input("default_base_url", "https://api.openai.com/v1", st.Config.DefaultBaseURL).WithProp("width", 230).WithID("ms-def-url"),
				sdui.SecretInput("default_api_key", keyHint(st.Config.DefaultAPIKey)).WithProp("width", 180).WithID("ms-def-key"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("图像生成上游与默认模型", "支持 OpenAI / SiliconFlow Flux / DashScope",
			sdui.Row(
				sdui.Input("image_base_url", "可选专用 URL", st.Config.ImageBaseURL).WithProp("width", 200).WithID("ms-img-url"),
				sdui.Input("image_default_model", "gpt-image-1", st.Config.ImageDefaultModel).WithProp("width", 150).WithID("ms-img-model"),
				sdui.SecretInput("image_api_key", keyHint(st.Config.ImageAPIKey)).WithProp("width", 140).WithID("ms-img-key"),
			).WithProp("gap", 6),
		),
		sdui.Divider(),
		sdui.SettingRow("语音 TTS / ASR 上游与默认音色", "支持 alloy / echo / fable / nova / shimmer 等音色",
			sdui.Row(
				sdui.Input("audio_base_url", "可选专用 URL", st.Config.AudioBaseURL).WithProp("width", 180).WithID("ms-aud-url"),
				sdui.Input("tts_default_model", "gpt-4o-mini-tts", st.Config.TTSDefaultModel).WithProp("width", 140).WithID("ms-tts-model"),
				sdui.Input("tts_default_voice", "alloy", st.Config.TTSDefaultVoice).WithProp("width", 96).WithID("ms-tts-voice"),
				sdui.SecretInput("audio_api_key", keyHint(st.Config.AudioAPIKey)).WithProp("width", 130).WithID("ms-aud-key"),
			).WithProp("gap", 6),
		),
		sdui.Divider(),
		sdui.SettingRow("向量 Embedding 与重排 Rerank 上游", "支持本地 Ollama、SiliconFlow、Jina、Cohere 等",
			sdui.Row(
				sdui.Input("embed_base_url", "Embedding URL（可选）", st.Config.EmbedBaseURL).WithProp("width", 180).WithID("ms-emb-url"),
				sdui.Input("embed_default_model", "text-embedding-3-small", st.Config.EmbedDefaultModel).WithProp("width", 150).WithID("ms-emb-model"),
				sdui.Input("rerank_base_url", "Rerank URL（可选）", st.Config.RerankBaseURL).WithProp("width", 180).WithID("ms-rr-url"),
				sdui.Input("rerank_default_model", "BAAI/bge-reranker-v2-m3", st.Config.RerankDefaultModel).WithProp("width", 150).WithID("ms-rr-model"),
			).WithProp("gap", 6),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Spacer(0),
			sdui.Button("保存媒体路由配置", "save_media_config", sdui.ToneAccent).WithID("ms-save-btn"),
		),
	).WithID("media-cfg-card")

	studioCard := sdui.MesoCard("工坊快捷体验台",
		sdui.Row(
			sdui.Input("studio_prompt", "输入画面描述词（如：赛博朋克风格的玻璃棱镜徽标）", "").WithProp("width", 310).WithID("ms-try-prompt"),
			sdui.Select("studio_size", []string{"1024x1024", "1024x1536", "1536x1024"}, "1024x1024").WithID("ms-try-size"),
			sdui.Button("生成图像", "quick_generate_image", sdui.ToneAccent).WithID("ms-try-img-btn"),
		).WithProp("gap", 8),
		sdui.Divider(),
		sdui.Row(
			sdui.Input("studio_tts_text", "输入语音合成测试文本…", "").WithProp("width", 360).WithID("ms-try-tts"),
			sdui.Button("测试 TTS 语音合成", "quick_tts_test", sdui.ToneNeutral).WithID("ms-try-tts-btn"),
			sdui.Spacer(0),
			sdui.Button("清空画廊", "clear_gallery", sdui.ToneNeutral).WithID("ms-clear-gal"),
		).WithProp("gap", 8),
	).WithID("media-try-card")

	cols := []sdui.TableColumnSpec{
		{ID: "time", TitleZh: "时间", TitleEn: "Time", Width: 86, Renderer: "text"},
		{ID: "kind", TitleZh: "模态", TitleEn: "Kind", Width: 82, Renderer: "text"},
		{ID: "model", TitleZh: "模型", TitleEn: "Model", Width: 160, Renderer: "text"},
		{ID: "input", TitleZh: "输入摘要", TitleEn: "Input", Width: 210, Renderer: "text"},
		{ID: "output", TitleZh: "输出结果 / 延迟", TitleEn: "Output", Renderer: "text"},
	}
	rows := make([]map[string]any, 0, len(gallery))
	for _, g := range gallery {
		rows = append(rows, map[string]any{
			"time":   g.CreatedAt.Local().Format("15:04:05"),
			"kind":   strings.ToUpper(g.Kind),
			"model":  g.Model,
			"input":  g.InputSummary,
			"output": fmt.Sprintf("HTTP %d (%dms) · %s", g.StatusCode, g.DurationMs, g.OutputSummary),
		})
	}
	var galTable sdui.UINode
	if len(rows) > 0 {
		galTable = sdui.DataTable(cols, rows).WithID("media-gallery-table")
	} else {
		galTable = sdui.Text("暂无媒体调用记录；通过上方工坊或任意客户端调用多模态端点即可自动归档。").WithProp("muted", true)
	}
	galCard := sdui.MesoCard("媒体生成与调用画廊", galTable).WithID("media-gallery-card")

	return sdui.Column(kpis, routesCard, cfgCard, studioCard, galCard).WithID("media-studio-root").WithProp("gap", 12)
}

func summarizeInput(kind string, payload map[string]any) string {
	switch kind {
	case "image":
		return truncateRunes(strVal(payload["prompt"]), 48)
	case "tts":
		return fmt.Sprintf("[%s] %s", firstNonEmpty(strVal(payload["voice"]), "alloy"), truncateRunes(strVal(payload["input"]), 42))
	case "embedding":
		return truncateRunes(fmt.Sprint(payload["input"]), 48)
	case "rerank":
		q := truncateRunes(strVal(payload["query"]), 36)
		if docs, ok := payload["documents"].([]any); ok {
			return fmt.Sprintf("%s (%d docs)", q, len(docs))
		}
		return q
	default:
		return kind
	}
}

func summarizeOutput(kind string, status int, ct string, raw []byte) (summary, outURL string) {
	if status >= 300 {
		return truncateRunes(string(raw), 72), ""
	}
	switch kind {
	case "image":
		var out struct {
			Data []struct {
				URL     string `json:"url"`
				B64JSON string `json:"b64_json"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &out) == nil && len(out.Data) > 0 {
			if out.Data[0].URL != "" {
				return fmt.Sprintf("%d 张图 · %s", len(out.Data), truncateRunes(out.Data[0].URL, 48)), out.Data[0].URL
			}
			return fmt.Sprintf("%d 张图 (base64 %d KB)", len(out.Data), len(out.Data[0].B64JSON)/1024), ""
		}
		return fmt.Sprintf("%d bytes JSON", len(raw)), ""

	case "tts":
		return fmt.Sprintf("%s · %.1f KB 音频", ct, float64(len(raw))/1024.0), ""

	case "asr":
		var out struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &out) == nil && out.Text != "" {
			return truncateRunes(out.Text, 56), ""
		}
		return truncateRunes(string(raw), 56), ""

	case "embedding":
		var out struct {
			Data []struct {
				Embedding []float64 `json:"embedding"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &out) == nil && len(out.Data) > 0 {
			return fmt.Sprintf("%d 条向量 × %d 维", len(out.Data), len(out.Data[0].Embedding)), ""
		}
		return "OK", ""

	case "rerank":
		var out struct {
			Results []struct {
				Index          int     `json:"index"`
				RelevanceScore float64 `json:"relevance_score"`
			} `json:"results"`
		}
		if json.Unmarshal(raw, &out) == nil && len(out.Results) > 0 {
			return fmt.Sprintf("返回 %d 条重排 (Top1=%.3f)", len(out.Results), out.Results[0].RelevanceScore), ""
		}
		return "OK", ""

	default:
		return fmt.Sprintf("%d bytes", len(raw)), ""
	}
}

func joinUpstreamPath(base, suffix string) string {
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(b, suffix) {
		return b
	}
	return b + suffix
}

func headerCI(h map[string]string, target string) string {
	for k, v := range h {
		if strings.EqualFold(k, target) {
			return v
		}
	}
	return ""
}

func jsonResp(status int, payload any) *sidecar.HTTPResponse {
	raw, _ := json.Marshal(payload)
	return &sidecar.HTTPResponse{
		Status:  status,
		Headers: map[string]string{"Content-Type": "application/json"},
		Body:    raw,
	}
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func truncateRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "…"
}

var _ = errors.New
