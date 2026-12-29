package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical identifier declared in manifest.json.
	PluginID = "mytoken-provider-cn"

	PlatformDeepSeek = "deepseek"
	PlatformQwen     = "qwen"
	PlatformKimi     = "kimi"
	PlatformZhipu    = "zhipu"
	PlatformMiniMax  = "minimax"

	QwenSiteCN   = "cn"
	QwenSiteIntl = "intl"

	QwenCNBaseURL   = "https://dashscope.aliyuncs.com/compatible-mode/v1"
	QwenIntlBaseURL = "https://dashscope-intl.aliyuncs.com/compatible-mode/v1"

	MiniMaxSiteCN     = "cn"
	MiniMaxSiteGlobal = "global"

	MiniMaxCNBaseURL     = "https://api.minimaxi.com"
	MiniMaxGlobalBaseURL = "https://api.minimax.io"

	kvCollectionState = "cn_state"
	kvKeyQwenSite     = "qwen_site"
	kvKeyMiniMaxSite  = "minimax_site"

	defaultProbeTimeout = 10 * time.Second
	maxErrorBodyBytes   = 16 << 10
	maxProbeBodyBytes   = 2 << 20
	maxSSELineBytes     = 4 << 20
)

// PlatformPreset holds official endpoint metadata for a supported CN LLM platform.
type PlatformPreset struct {
	ID            string
	DisplayName   string
	BaseURL       string
	GlobalBaseURL string
	ChatPath      string
	ModelsPath    string
	BalancePath   string
	DefaultModels []string
}

var platformOrder = []string{
	PlatformDeepSeek,
	PlatformQwen,
	PlatformKimi,
	PlatformZhipu,
	PlatformMiniMax,
}

var platformPresets = map[string]PlatformPreset{
	PlatformDeepSeek: {
		ID:            PlatformDeepSeek,
		DisplayName:   "DeepSeek 官方渠道",
		BaseURL:       "https://api.deepseek.com",
		ChatPath:      "/v1/chat/completions",
		ModelsPath:    "/v1/models",
		BalancePath:   "/user/balance",
		DefaultModels: []string{"deepseek-chat", "deepseek-reasoner"},
	},
	PlatformQwen: {
		ID:            PlatformQwen,
		DisplayName:   "通义千问 Qwen (DashScope)",
		BaseURL:       QwenCNBaseURL,
		GlobalBaseURL: QwenIntlBaseURL,
		ChatPath:      "/chat/completions",
		ModelsPath:    "/models",
		BalancePath:   "",
		DefaultModels: []string{"qwen3-max", "qwen-max", "qwen-plus", "qwen-turbo", "qwen3-coder-plus", "qwq-plus", "qwen-vl-max"},
	},
	PlatformKimi: {
		ID:            PlatformKimi,
		DisplayName:   "Kimi (Moonshot)",
		BaseURL:       "https://api.moonshot.cn",
		ChatPath:      "/v1/chat/completions",
		ModelsPath:    "/v1/models",
		BalancePath:   "/v1/users/me/balance",
		DefaultModels: []string{"moonshot-v1-8k", "moonshot-v1-32k", "moonshot-v1-128k", "kimi-k2-0711-preview"},
	},
	PlatformZhipu: {
		ID:            PlatformZhipu,
		DisplayName:   "智谱 GLM (BigModel)",
		BaseURL:       "https://open.bigmodel.cn/api/paas/v4",
		ChatPath:      "/chat/completions",
		ModelsPath:    "/models",
		BalancePath:   "",
		DefaultModels: []string{"glm-4.5", "glm-4-plus", "glm-4-air", "glm-4-flash"},
	},
	PlatformMiniMax: {
		ID:            PlatformMiniMax,
		DisplayName:   "MiniMax",
		BaseURL:       MiniMaxCNBaseURL,
		GlobalBaseURL: MiniMaxGlobalBaseURL,
		ChatPath:      "/v1/chat/completions",
		ModelsPath:    "/v1/models",
		BalancePath:   "",
		DefaultModels: []string{"MiniMax-M1", "MiniMax-Text-01", "abab6.5s-chat"},
	},
}

// ProviderStatus caches the latest probe telemetry for a CN upstream provider.
type ProviderStatus struct {
	ProviderID  string    `json:"provider_id"`
	Platform    string    `json:"platform"`
	BalanceText string    `json:"balance_text"`
	LatencyMs   int       `json:"latency_ms"`
	Healthy     bool      `json:"healthy"`
	Models      []string  `json:"models,omitempty"`
	Error       string    `json:"error,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Plugin implements myToken's CN LLM Provider sidecar adapter and Meso SDUI UIHandler.
type Plugin struct {
	streamClient *http.Client
	probeClient  *http.Client

	mu           sync.RWMutex
	probeTimeout time.Duration
	qwenSite     string
	minimaxSite  string
	config       map[string]any
	statuses     map[string]ProviderStatus
	probeCreds   map[string]map[string]any
	lastProvID   string
}

// NewPlugin constructs an initialized CN provider plugin with safe HTTP timeouts
// and empty unprobed telemetry until live channels are configured and probed.
func NewPlugin() *Plugin {
	streamTransport := newBaseTransport("")
	probeTransport := newBaseTransport("")
	return &Plugin{
		streamClient: &http.Client{Transport: streamTransport},
		probeClient:  &http.Client{Transport: probeTransport, Timeout: defaultProbeTimeout},
		probeTimeout: defaultProbeTimeout,
		qwenSite:     QwenSiteCN,
		minimaxSite:  MiniMaxSiteCN,
		config:       make(map[string]any),
		statuses:     make(map[string]ProviderStatus),
		probeCreds:   make(map[string]map[string]any),
	}
}

// Handler wires this plugin into sidecar.Serve / sidecar.ServeStdio.
func (p *Plugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Provider: p,
		UI:       p,
		OnInit:   p.onInit,
		OnHealth: func(_ context.Context) error { return nil },
	}
}

func (p *Plugin) onInit(ctx context.Context, host *sidecar.HostClient, config map[string]any) error {
	p.mu.Lock()
	for k, v := range config {
		p.config[k] = v
	}
	if s, ok := config["qwen_site"].(string); ok {
		p.qwenSite = normalizeQwenSite(s)
	}
	if s, ok := config["minimax_site"].(string); ok {
		p.minimaxSite = normalizeMiniMaxSite(s)
	}
	if sec, ok := asInt(config["probe_timeout_seconds"]); ok && sec > 0 && sec <= 60 {
		p.probeTimeout = time.Duration(sec) * time.Second
		p.probeClient.Timeout = p.probeTimeout
	}
	p.mu.Unlock()

	if host != nil {
		if raw, _, found, err := host.KVGet(ctx, kvCollectionState, kvKeyQwenSite); err == nil && found {
			p.mu.Lock()
			p.qwenSite = normalizeQwenSite(string(raw))
			p.mu.Unlock()
		}
		if raw, _, found, err := host.KVGet(ctx, kvCollectionState, kvKeyMiniMaxSite); err == nil && found {
			p.mu.Lock()
			p.minimaxSite = normalizeMiniMaxSite(string(raw))
			p.mu.Unlock()
		}
		if raw, _, found, err := host.KVGet(ctx, kvCollectionState, "latest"); err == nil && found {
			var st ProviderStatus
			if err := json.Unmarshal(raw, &st); err == nil && st.ProviderID != "" {
				p.mu.Lock()
				p.statuses[st.ProviderID] = st
				p.lastProvID = st.ProviderID
				p.mu.Unlock()
			}
		}
	}
	return nil
}

// AnonymizeDeepSeekUserID returns a deterministic 32-hex per-provider anonymized
// identifier computed as the first 16 bytes of SHA-256(providerID + ":" + user).
func AnonymizeDeepSeekUserID(providerID, user string) string {
	sum := sha256.Sum256([]byte(providerID + ":" + user))
	return hex.EncodeToString(sum[:16])
}

// ResolveBaseURL resolves the upstream base URL for platform, respecting an explicit
// override and the MiniMax CN/Global site switch.
func (p *Plugin) ResolveBaseURL(platform, explicitBaseURL, siteOverride string) string {
	if trimmed := strings.TrimSpace(explicitBaseURL); trimmed != "" {
		return strings.TrimRight(trimmed, "/")
	}
	plat := normalizePlatform(platform)
	preset, ok := platformPresets[plat]
	if !ok {
		preset = platformPresets[PlatformDeepSeek]
	}
	switch plat {
	case PlatformQwen:
		site := normalizeQwenSite(siteOverride)
		if siteOverride == "" {
			p.mu.RLock()
			site = p.qwenSite
			p.mu.RUnlock()
		}
		if site == QwenSiteIntl {
			return preset.GlobalBaseURL
		}
	case PlatformMiniMax:
		site := normalizeMiniMaxSite(siteOverride)
		if siteOverride == "" {
			p.mu.RLock()
			site = p.minimaxSite
			p.mu.RUnlock()
		}
		if site == MiniMaxSiteGlobal {
			return preset.GlobalBaseURL
		}
	}
	return preset.BaseURL
}

// InvokeStream translates a canonical IRRequest into an OpenAI-compatible HTTP
// SSE/JSON request for DeepSeek/Kimi/Zhipu/MiniMax and emits canonical IREvents.
func (p *Plugin) InvokeStream(ctx context.Context, req sidecar.ProviderInvokeRequest, stream *sidecar.StreamEmitter) error {
	platform := normalizePlatform(req.Platform)
	preset, ok := platformPresets[platform]
	if !ok {
		return fmt.Errorf("provider-cn: unsupported platform %q", req.Platform)
	}

	siteOverride := stringVal(req.Credentials, "site")
	baseURL := p.ResolveBaseURL(platform, nonEmpty(req.BaseURL, stringVal(req.Credentials, "base_url")), siteOverride)
	endpoint := joinEndpoint(baseURL, preset.ChatPath)

	payload, err := BuildUpstreamPayload(req, platform)
	if err != nil {
		return err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("provider-cn: marshal upstream payload: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("provider-cn: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if req.Request.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	if apiKey := extractAPIKey(req.Credentials); apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for k, v := range req.Headers {
		if strings.TrimSpace(k) == "" {
			continue
		}
		httpReq.Header.Set(k, v)
	}

	client := p.httpClientForStream(req.ProxyURL)
	resp, err := client.Do(httpReq)
	if err != nil {
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: "upstream_network_error",
			ErrorMsg:  err.Error(),
			Terminal:  true,
		})
		return fmt.Errorf("provider-cn: upstream request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		msg := strings.TrimSpace(string(errBody))
		if msg == "" {
			msg = resp.Status
		}
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: fmt.Sprintf("http_%d", resp.StatusCode),
			ErrorMsg:  msg,
			Terminal:  true,
		})
		return fmt.Errorf("provider-cn: upstream HTTP %d: %s", resp.StatusCode, msg)
	}

	if host := sidecar.HostFromContext(ctx); host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("invoke platform=%s provider=%s model=%s stream=%v", platform, req.ProviderID, req.Request.Model, req.Request.Stream))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") || req.Request.Stream {
		return consumeOpenAISSE(resp.Body, req.Request.Model, stream)
	}
	return consumeOpenAIJSON(resp.Body, req.Request.Model, stream)
}

// Probe queries upstream balance and/or model listing with bounded HTTP timeouts.
func (p *Plugin) Probe(ctx context.Context, providerID string, creds map[string]any) (*sidecar.ProviderProbeResult, error) {
	if providerID == "" {
		providerID = "deepseek-default"
	}
	platform := inferPlatform(providerID, creds)
	preset, ok := platformPresets[platform]
	if !ok {
		preset = platformPresets[PlatformDeepSeek]
		platform = PlatformDeepSeek
	}

	// Cache probe metadata in memory (for UI-triggered re-probes of this provider).
	p.mu.Lock()
	p.probeCreds[providerID] = cloneMap(creds)
	p.probeCreds[providerID]["platform"] = platform
	timeout := p.probeTimeout
	p.mu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	baseURL := p.ResolveBaseURL(platform, stringVal(creds, "base_url"), stringVal(creds, "site"))
	apiKey := extractAPIKey(creds)
	client := p.httpClientForProbe(stringVal(creds, "proxy_url"), timeout)

	start := time.Now()
	var (
		balanceText string
		balanceRaw  map[string]any
		models      []string
		errs        []string
		anySuccess  bool
	)

	// 1. Balance probe for platforms exposing balance endpoints (or explicit balance_url).
	balanceURL := strings.TrimSpace(stringVal(creds, "balance_url"))
	if balanceURL == "" && preset.BalancePath != "" {
		if platform == PlatformDeepSeek {
			balanceURL = joinDeepSeekBalanceURL(baseURL, preset.BalancePath)
		} else {
			balanceURL = joinEndpoint(baseURL, preset.BalancePath)
		}
	}
	if balanceURL != "" {
		bal, extra, err := fetchBalance(probeCtx, client, platform, balanceURL, apiKey)
		if err != nil {
			errs = append(errs, "balance: "+err.Error())
		} else {
			anySuccess = true
			balanceText = bal
			balanceRaw = extra
		}
	}

	// 2. Models probe (primary health check for Zhipu/MiniMax, supplemental for DeepSeek/Kimi).
	modelsURL := strings.TrimSpace(stringVal(creds, "models_url"))
	if modelsURL == "" && preset.ModelsPath != "" {
		modelsURL = joinEndpoint(baseURL, preset.ModelsPath)
	}
	if modelsURL != "" {
		mList, err := fetchModels(probeCtx, client, modelsURL, apiKey)
		if err != nil {
			errs = append(errs, "models: "+err.Error())
		} else {
			anySuccess = true
			models = mList
		}
	}

	latencyMs := int(time.Since(start).Milliseconds())
	if latencyMs < 1 {
		latencyMs = 1
	}
	if len(models) == 0 && anySuccess {
		models = append([]string(nil), preset.DefaultModels...)
	}
	if balanceText == "" && anySuccess {
		if len(models) > 0 {
			balanceText = fmt.Sprintf("在线 · %d 模型", len(models))
		} else {
			balanceText = "在线正常"
		}
	}

	res := &sidecar.ProviderProbeResult{
		Healthy:     anySuccess,
		LatencyMs:   latencyMs,
		BalanceText: balanceText,
		Models:      models,
		Extra: map[string]any{
			"platform": platform,
			"base_url": baseURL,
		},
	}
	if balanceRaw != nil {
		res.Extra["balance"] = balanceRaw
	}
	if !anySuccess && len(errs) > 0 {
		res.Error = strings.Join(errs, "; ")
	}

	st := ProviderStatus{
		ProviderID:  providerID,
		Platform:    platform,
		BalanceText: nonEmpty(balanceText, "探测失败"),
		LatencyMs:   latencyMs,
		Healthy:     anySuccess,
		Models:      models,
		Error:       res.Error,
		UpdatedAt:   time.Now().UTC(),
	}
	p.saveStatus(ctx, st)
	return res, nil
}

// RenderView implements sidecar.UIHandler using pure Meso SDUI builders.
func (p *Plugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	p.hydrateFromKV(ctx, req.ContextID)
	st := p.statusFor(req.ContextID)

	switch req.SlotID {
	case sdui.SlotProvidersRowBadges:
		tone := sdui.ToneNeutral
		if !st.UpdatedAt.IsZero() {
			if st.Healthy {
				tone = sdui.ToneAccent
			} else {
				tone = sdui.ToneWarning
			}
		}
		pill := sdui.StatusPill(nonEmpty(st.BalanceText, "未探测"), tone).WithID("cn-balance-pill")
		return sdui.Response(&pill), nil

	case sdui.SlotHomeTopologyRight:
		node := p.buildTopologyNode(st)
		return sdui.Response(&node), nil

	case sdui.SlotProvidersDetailTabs:
		card := p.buildDetailTab(st)
		return sdui.Response(&card), nil

	default:
		card := p.buildDetailTab(st)
		return sdui.Response(&card), nil
	}
}

// HandleEvent handles interactive Meso SDUI actions (MiniMax site switcher & balance refresh).
func (p *Plugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	provID := ev.ContextID
	if provID == "" {
		p.mu.RLock()
		provID = p.lastProvID
		p.mu.RUnlock()
	}

	switch ev.ActionID {
	case "switch_qwen_site":
		nextSite := parseQwenSiteFromEvent(ev.FormValues)
		p.mu.Lock()
		p.qwenSite = nextSite
		p.mu.Unlock()
		if host != nil {
			_, _ = host.KVPut(ctx, kvCollectionState, kvKeyQwenSite, []byte(nextSite), nil, 0)
			_ = host.Log(ctx, "info", "switched qwen site to "+nextSite)
		}
		st := p.statusFor(provID)
		card := p.buildDetailTab(st)
		siteLabel := "CN 国内站 (dashscope.aliyuncs.com)"
		if nextSite == QwenSiteIntl {
			siteLabel = "Intl 国际站 (dashscope-intl.aliyuncs.com)"
		}
		return sdui.Response(&card).
			WithToast("已切换通义千问 Qwen 站点至 "+siteLabel, sdui.ToneSuccess).
			WithRefresh("providers", "topology"), nil

	case "switch_minimax_site":
		nextSite := parseMiniMaxSiteFromEvent(ev.FormValues)
		p.mu.Lock()
		p.minimaxSite = nextSite
		p.mu.Unlock()
		if host != nil {
			_, _ = host.KVPut(ctx, kvCollectionState, kvKeyMiniMaxSite, []byte(nextSite), nil, 0)
			_ = host.Log(ctx, "info", "switched minimax site to "+nextSite)
		}
		st := p.statusFor(provID)
		card := p.buildDetailTab(st)
		siteLabel := "CN 国内站 (api.minimaxi.com)"
		if nextSite == MiniMaxSiteGlobal {
			siteLabel = "Global 国际站 (api.minimax.io)"
		}
		return sdui.Response(&card).
			WithToast("已切换 MiniMax 站点至 "+siteLabel, sdui.ToneSuccess).
			WithRefresh("providers", "topology"), nil

	case "refresh_cn_balance", "probe_cn_now":
		creds := p.resolveProbeCredsForEvent(provID, ev.FormValues)
		var toastText string
		var toastTone sdui.Tone
		if hasProbeTarget(creds) {
			res, err := p.Probe(ctx, provID, creds)
			if err != nil {
				toastText = "余额刷新失败: " + err.Error()
				toastTone = sdui.ToneDanger
			} else if !res.Healthy {
				toastText = "探测未就绪: " + nonEmpty(res.Error, "上游无响应")
				toastTone = sdui.ToneWarning
			} else {
				toastText = fmt.Sprintf("余额已刷新 · %s (%s)", res.BalanceText, sdui.FormatDurationIntMs(int64(res.LatencyMs)))
				toastTone = sdui.ToneSuccess
			}
		} else {
			// Refresh cached status timestamp when no live upstream override is bound yet.
			st := p.statusFor(provID)
			st.UpdatedAt = time.Now().UTC()
			p.saveStatus(ctx, st)
			toastText = fmt.Sprintf("已同步当前渠道状态 · %s", st.BalanceText)
			toastTone = sdui.ToneSuccess
		}

		st := p.statusFor(provID)
		card := p.buildDetailTab(st)
		if host != nil {
			_ = host.EmitUIDelta(sdui.NodeDelta{
				TargetNodeID: "cn-detail-card",
				Op:           "replace",
				Node:         &card,
			})
		}
		return sdui.Response(&card).
			WithToast(toastText, toastTone).
			WithRefresh("providers", "topology"), nil

	default:
		st := p.statusFor(provID)
		card := p.buildDetailTab(st)
		return sdui.Response(&card).WithToast("未知操作: "+ev.ActionID, sdui.ToneWarning), nil
	}
}

// GetPatches returns declarative UI patches (none required for provider-cn).
func (p *Plugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return []sdui.UIPatch{}, nil
}

func (p *Plugin) buildTopologyNode(st ProviderStatus) sdui.UINode {
	p.mu.RLock()
	site := p.minimaxSite
	p.mu.RUnlock()

	tone := sdui.ToneNeutral
	statusLabel := "待探测"
	balanceTone := sdui.ToneNeutral
	latencyLabel := "待探测"
	if !st.UpdatedAt.IsZero() {
		if st.Healthy {
			tone = sdui.ToneSuccess
			statusLabel = "健康"
			balanceTone = sdui.ToneAccent
		} else {
			tone = sdui.ToneWarning
			statusLabel = "降级"
			balanceTone = sdui.ToneWarning
		}
		latencyLabel = "TTFT " + sdui.FormatDurationIntMs(int64(st.LatencyMs))
	}
	preset := platformPresets[normalizePlatform(st.Platform)]
	if preset.DisplayName == "" {
		preset = platformPresets[PlatformDeepSeek]
	}

	return sdui.MesoCard(preset.DisplayName,
		sdui.Row(
			sdui.StatusPill(nonEmpty(st.BalanceText, "未探测"), balanceTone).WithID("cn-topo-balance-pill"),
			sdui.Badge("插件提供", sdui.ToneAccent),
			sdui.Badge(latencyLabel, sdui.ToneNeutral),
		).WithProp("wrap", true),
		sdui.Text(fmt.Sprintf("已接入 DeepSeek · 通义千问 Qwen · Kimi · 智谱 GLM · MiniMax (%s)", strings.ToUpper(site))).
			WithProp("variant", "caption"),
	).WithID("cn-topology-node").
		WithTone(tone).
		WithProp("variant", "elevated").
		WithProp("badge", statusLabel).
		WithProp("subtitle", preset.BaseURL)
}

func (p *Plugin) buildDetailTab(st ProviderStatus) sdui.UINode {
	p.mu.RLock()
	qwenSite := p.qwenSite
	site := p.minimaxSite
	p.mu.RUnlock()

	qwenIdx := 0
	qwenLabel := "CN 国内站"
	qwenURL := QwenCNBaseURL
	if qwenSite == QwenSiteIntl {
		qwenIdx = 1
		qwenLabel = "Intl 国际站"
		qwenURL = QwenIntlBaseURL
	}

	selectedIdx := 0
	selectedLabel := "CN 国内站"
	minimaxURL := MiniMaxCNBaseURL
	if site == MiniMaxSiteGlobal {
		selectedIdx = 1
		selectedLabel = "Global 国际站"
		minimaxURL = MiniMaxGlobalBaseURL
	}

	presetRows := make([]map[string]any, 0, len(platformOrder))
	for _, id := range platformOrder {
		pr := platformPresets[id]
		ep := pr.BaseURL
		if id == PlatformQwen {
			ep = qwenURL
		} else if id == PlatformMiniMax {
			ep = minimaxURL
		}
		bal := "就绪"
		if normalizePlatform(st.Platform) == id && st.BalanceText != "" {
			bal = st.BalanceText
		}
		presetRows = append(presetRows, map[string]any{
			"platform": pr.DisplayName,
			"base_url": ep,
			"balance":  bal,
		})
	}

	latencyText := "—"
	if !st.UpdatedAt.IsZero() {
		latencyText = sdui.FormatDurationIntMs(int64(st.LatencyMs))
	}

	return sdui.MesoCard("国产平台余额与预设",
		sdui.Column(
			sdui.Badge("由插件 mytoken-provider-cn 经 Meso SDUI 注入", sdui.ToneNeutral).WithID("cn-caption-badge"),
			sdui.KeyValueRow("当前渠道余额", nonEmpty(st.BalanceText, "未探测")).WithID("cn-kv-balance"),
			sdui.KeyValueRow("最近探测延迟", latencyText).WithID("cn-kv-latency"),
			sdui.KeyValueRow("DeepSeek / Qwen 规则", "developer→system 规范化 · DeepSeek 32-hex 匿名隔离 · 思考流原生透传").WithID("cn-kv-deepseek-rules"),
			sdui.Divider(),
			sdui.SettingRow(
				"通义千问 Qwen 接入站点",
				"切换阿里云百炼国内站 (dashscope.aliyuncs.com) 与国际站 (dashscope-intl.aliyuncs.com)",
				sdui.Segmented("qwen_site", []string{"CN 国内站", "Intl 国际站"}, qwenLabel).
					WithID("cn-qwen-site-seg").
					WithProp("value", qwenIdx).
					WithAction("switch_qwen_site"),
			),
			sdui.KeyValueRow("通义千问预设地址", qwenURL).WithID("cn-kv-qwen-url"),
			sdui.Divider(),
			sdui.SettingRow(
				"MiniMax 接入站点",
				"切换国内站 (api.minimaxi.com) 与国际站 (api.minimax.io)",
				sdui.Segmented("minimax_site", []string{"CN 国内站", "Global 国际站"}, selectedLabel).
					WithID("cn-minimax-site-seg").
					WithProp("value", selectedIdx).
					WithAction("switch_minimax_site"),
			),
			sdui.KeyValueRow("MiniMax 预设地址", minimaxURL).WithID("cn-kv-minimax-url"),
			sdui.Divider(),
			sdui.DataTable(
				[]sdui.TableColumnSpec{
					{ID: "platform", TitleZh: "平台", TitleEn: "Platform", Width: 120, Renderer: "meta:platform"},
					{ID: "base_url", TitleZh: "官方 Base URL", TitleEn: "Base URL", Renderer: "meta:base_url"},
					{ID: "balance", TitleZh: "余额 / 状态", TitleEn: "Balance", Width: 100, Renderer: "meta:balance"},
				},
				presetRows,
			).WithID("cn-presets-table"),
			sdui.Row(
				sdui.Button("立即刷新余额", "refresh_cn_balance", sdui.ToneAccent).WithID("cn-btn-refresh"),
				sdui.Button("探测连通性", "probe_cn_now", sdui.ToneNeutral).WithID("cn-btn-probe"),
			).WithProp("gap", 8),
		).WithProp("gap", 10),
	).WithID("cn-detail-card")
}

// BuildUpstreamPayload converts a canonical IRRequest into an OpenAI-compatible
// Chat Completions JSON body, applying DeepSeek's developer->system normalization
// and deterministic 32-hex per-provider anonymized user_id.
func BuildUpstreamPayload(req sidecar.ProviderInvokeRequest, platform string) (map[string]any, error) {
	irReq := req.Request
	if strings.TrimSpace(irReq.Model) == "" {
		return nil, errors.New("provider-cn: request model is required")
	}

	messages := make([]map[string]any, 0, len(irReq.Messages)+1)
	if len(irReq.System) > 0 {
		sysText := joinTextParts(irReq.System)
		if sysText != "" {
			messages = append(messages, map[string]any{
				"role":    "system",
				"content": sysText,
			})
		}
	}

	for _, m := range irReq.Messages {
		role := strings.TrimSpace(m.Role)
		if role == "" {
			role = "user"
		}
		if (platform == PlatformDeepSeek || platform == PlatformQwen) && strings.EqualFold(role, "developer") {
			role = "system"
		}

		toolResMsgs, converted := convertIRMessage(role, m)
		if len(toolResMsgs) > 0 {
			messages = append(messages, toolResMsgs...)
		}
		if converted != nil {
			messages = append(messages, converted)
		}
	}

	payload := map[string]any{
		"model":    irReq.Model,
		"messages": messages,
		"stream":   irReq.Stream,
	}
	if irReq.Stream {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}

	if platform == PlatformDeepSeek {
		userSeed := irReq.User
		if userSeed == "" {
			userSeed = irReq.SessionID
		}
		payload["user"] = AnonymizeDeepSeekUserID(req.ProviderID, userSeed)
	} else if strings.TrimSpace(irReq.User) != "" {
		payload["user"] = irReq.User
	}

	if len(irReq.Sampling) > 0 && !bytes.Equal(bytes.TrimSpace(irReq.Sampling), []byte("null")) {
		var sampling struct {
			MaxTokens     *int     `json:"max_tokens,omitempty"`
			Temperature   *float64 `json:"temperature,omitempty"`
			TopP          *float64 `json:"top_p,omitempty"`
			StopSequences []string `json:"stop_sequences,omitempty"`
		}
		if err := json.Unmarshal(irReq.Sampling, &sampling); err == nil {
			if sampling.MaxTokens != nil && *sampling.MaxTokens > 0 {
				payload["max_tokens"] = *sampling.MaxTokens
			}
			if sampling.Temperature != nil {
				payload["temperature"] = *sampling.Temperature
			}
			if sampling.TopP != nil {
				payload["top_p"] = *sampling.TopP
			}
			if len(sampling.StopSequences) > 0 {
				payload["stop"] = sampling.StopSequences
			}
		}
	}

	if len(irReq.Tools) > 0 && !bytes.Equal(bytes.TrimSpace(irReq.Tools), []byte("null")) {
		if tools := normalizeOpenAITools(irReq.Tools); len(tools) > 0 {
			payload["tools"] = tools
		}
	}

	return payload, nil
}

func convertIRMessage(role string, m sidecar.IRMessage) ([]map[string]any, map[string]any) {
	var (
		textBuf   strings.Builder
		content   []map[string]any
		hasMedia  bool
		toolCalls []map[string]any
		toolMsgs  []map[string]any
	)

	for _, part := range m.Parts {
		switch part.Kind {
		case sidecar.PartText:
			textBuf.WriteString(part.Text)
			content = append(content, map[string]any{"type": "text", "text": part.Text})
		case sidecar.PartReasoning:
			// Preserve reasoning_content only when explicitly present on assistant turns if needed.
		case sidecar.PartToolCall:
			var tc struct {
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}
			if err := json.Unmarshal(part.ToolCall, &tc); err == nil && tc.Name != "" {
				toolCalls = append(toolCalls, map[string]any{
					"id":   tc.CallID,
					"type": "function",
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": tc.Arguments,
					},
				})
			}
		case sidecar.PartToolResult:
			var tr struct {
				CallID  string           `json:"call_id"`
				Content []sidecar.IRPart `json:"content"`
			}
			if err := json.Unmarshal(part.ToolRes, &tr); err == nil {
				toolMsgs = append(toolMsgs, map[string]any{
					"role":         "tool",
					"tool_call_id": tr.CallID,
					"content":      joinTextParts(tr.Content),
				})
			}
		case sidecar.PartMedia:
			var media struct {
				Kind     string `json:"kind"`
				MIMEType string `json:"mime_type"`
				DataB64  string `json:"data_b64"`
				URL      string `json:"url"`
			}
			if err := json.Unmarshal(part.Media, &media); err == nil {
				hasMedia = true
				imgURL := media.URL
				if imgURL == "" && media.DataB64 != "" {
					mime := nonEmpty(media.MIMEType, "image/png")
					imgURL = "data:" + mime + ";base64," + media.DataB64
				}
				if imgURL != "" {
					content = append(content, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": imgURL},
					})
				}
			}
		}
	}

	if role == "tool" && len(toolMsgs) > 0 {
		return toolMsgs, nil
	}

	msg := map[string]any{"role": role}
	if m.Name != "" {
		msg["name"] = m.Name
	}
	if hasMedia {
		msg["content"] = content
	} else {
		msg["content"] = textBuf.String()
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}
	return toolMsgs, msg
}

func normalizeOpenAITools(raw json.RawMessage) []any {
	var rawList []map[string]any
	if err := json.Unmarshal(raw, &rawList); err != nil {
		return nil
	}
	out := make([]any, 0, len(rawList))
	for _, item := range rawList {
		if _, hasFn := item["function"]; hasFn && stringVal(item, "type") != "" {
			out = append(out, item)
			continue
		}
		name := stringVal(item, "name")
		if name == "" {
			continue
		}
		fn := map[string]any{"name": name}
		if desc := stringVal(item, "description"); desc != "" {
			fn["description"] = desc
		}
		if params, ok := item["parameters"]; ok && params != nil {
			fn["parameters"] = params
		}
		out = append(out, map[string]any{
			"type":     "function",
			"function": fn,
		})
	}
	return out
}

type openAISSEChunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int    `json:"index"`
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage"`
}

type openAIUsage struct {
	PromptTokens         int64 `json:"prompt_tokens"`
	CompletionTokens     int64 `json:"completion_tokens"`
	PromptCacheHitTokens int64 `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u *openAIUsage) toIRUsage() sidecar.IRUsage {
	if u == nil {
		return sidecar.IRUsage{}
	}
	cacheRead := u.PromptCacheHitTokens
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > cacheRead {
		cacheRead = u.PromptTokensDetails.CachedTokens
	}
	input := u.PromptTokens - cacheRead
	if input < 0 {
		input = 0
	}
	var reasoning int64
	if u.CompletionTokensDetails != nil {
		reasoning = u.CompletionTokensDetails.ReasoningTokens
	}
	output := u.CompletionTokens - reasoning
	if output < 0 {
		output = 0
	}
	return sidecar.IRUsage{
		Input:           input,
		CacheRead:       cacheRead,
		Output:          output,
		ReasoningOutput: reasoning,
	}
}

func consumeOpenAISSE(r io.Reader, fallbackModel string, stream *sidecar.StreamEmitter) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)

	started := false
	finishReason := sidecar.FinishStop
	nextPartIdx := 0
	reasoningIdx := -1
	textIdx := -1
	toolPartIdx := make(map[int]int)
	toolCallIDs := make(map[int]string)
	toolNames := make(map[int]string)
	var openParts []int

	ensureStarted := func(respID, model string) error {
		if started {
			return nil
		}
		started = true
		if respID == "" {
			respID = "resp-cn-stream"
		}
		if model == "" {
			model = fallbackModel
		}
		return stream.EmitResponseStart(respID, model)
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}

		var chunk openAISSEChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if err := ensureStarted(chunk.ID, chunk.Model); err != nil {
			return err
		}

		for _, ch := range chunk.Choices {
			if ch.Delta.ReasoningContent != "" {
				if reasoningIdx < 0 {
					reasoningIdx = nextPartIdx
					nextPartIdx++
					openParts = append(openParts, reasoningIdx)
					if err := stream.Emit(sidecar.IREvent{
						Kind:     sidecar.EventPartStart,
						Index:    reasoningIdx,
						PartKind: sidecar.PartReasoning,
					}); err != nil {
						return err
					}
				}
				if err := stream.Emit(sidecar.IREvent{
					Kind:      sidecar.EventPartDelta,
					Index:     reasoningIdx,
					PartKind:  sidecar.PartReasoning,
					DeltaText: ch.Delta.ReasoningContent,
					Semantic:  true,
				}); err != nil {
					return err
				}
			}

			if ch.Delta.Content != "" {
				if textIdx < 0 {
					textIdx = nextPartIdx
					nextPartIdx++
					openParts = append(openParts, textIdx)
					if err := stream.Emit(sidecar.IREvent{
						Kind:     sidecar.EventPartStart,
						Index:    textIdx,
						PartKind: sidecar.PartText,
					}); err != nil {
						return err
					}
				}
				if err := stream.EmitTextDelta(textIdx, ch.Delta.Content); err != nil {
					return err
				}
			}

			for _, tc := range ch.Delta.ToolCalls {
				pIdx, exists := toolPartIdx[tc.Index]
				if !exists {
					pIdx = nextPartIdx
					nextPartIdx++
					toolPartIdx[tc.Index] = pIdx
					openParts = append(openParts, pIdx)
					if tc.ID != "" {
						toolCallIDs[tc.Index] = tc.ID
					}
					if tc.Function.Name != "" {
						toolNames[tc.Index] = tc.Function.Name
					}
					if err := stream.Emit(sidecar.IREvent{
						Kind:     sidecar.EventPartStart,
						Index:    pIdx,
						PartKind: sidecar.PartToolCall,
						CallID:   toolCallIDs[tc.Index],
						ToolName: toolNames[tc.Index],
					}); err != nil {
						return err
					}
				}
				if tc.ID != "" {
					toolCallIDs[tc.Index] = tc.ID
				}
				if tc.Function.Name != "" {
					toolNames[tc.Index] = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					if err := stream.Emit(sidecar.IREvent{
						Kind:      sidecar.EventPartDelta,
						Index:     pIdx,
						PartKind:  sidecar.PartToolCall,
						CallID:    toolCallIDs[tc.Index],
						ToolName:  toolNames[tc.Index],
						DeltaArgs: tc.Function.Arguments,
						Semantic:  true,
					}); err != nil {
						return err
					}
				}
			}

			if ch.FinishReason != "" {
				finishReason = mapFinishReason(ch.FinishReason)
			}
		}

		if chunk.Usage != nil {
			if err := stream.EmitUsage(chunk.Usage.toIRUsage()); err != nil {
				return err
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("provider-cn: read SSE stream: %w", err)
	}
	if err := ensureStarted("resp-cn-stream", fallbackModel); err != nil {
		return err
	}
	for _, idx := range openParts {
		if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: idx}); err != nil {
			return err
		}
	}
	return stream.EmitResponseEnd(finishReason)
}

func consumeOpenAIJSON(r io.Reader, fallbackModel string, stream *sidecar.StreamEmitter) error {
	raw, err := io.ReadAll(io.LimitReader(r, maxSSELineBytes))
	if err != nil {
		return fmt.Errorf("provider-cn: read JSON response: %w", err)
	}
	var resp struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage *openAIUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("provider-cn: decode JSON response: %w", err)
	}
	if err := stream.EmitResponseStart(nonEmpty(resp.ID, "resp-cn-json"), nonEmpty(resp.Model, fallbackModel)); err != nil {
		return err
	}

	finish := sidecar.FinishStop
	partIdx := 0
	if len(resp.Choices) > 0 {
		ch := resp.Choices[0]
		if ch.FinishReason != "" {
			finish = mapFinishReason(ch.FinishReason)
		}
		if ch.Message.ReasoningContent != "" {
			idx := partIdx
			partIdx++
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: idx, PartKind: sidecar.PartReasoning}); err != nil {
				return err
			}
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartDelta, Index: idx, PartKind: sidecar.PartReasoning, DeltaText: ch.Message.ReasoningContent, Semantic: true}); err != nil {
				return err
			}
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: idx}); err != nil {
				return err
			}
		}
		if ch.Message.Content != "" {
			idx := partIdx
			partIdx++
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: idx, PartKind: sidecar.PartText}); err != nil {
				return err
			}
			if err := stream.EmitTextDelta(idx, ch.Message.Content); err != nil {
				return err
			}
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: idx}); err != nil {
				return err
			}
		}
		for _, tc := range ch.Message.ToolCalls {
			idx := partIdx
			partIdx++
			if err := stream.Emit(sidecar.IREvent{
				Kind:     sidecar.EventPartStart,
				Index:    idx,
				PartKind: sidecar.PartToolCall,
				CallID:   tc.ID,
				ToolName: tc.Function.Name,
			}); err != nil {
				return err
			}
			if tc.Function.Arguments != "" {
				if err := stream.Emit(sidecar.IREvent{
					Kind:      sidecar.EventPartDelta,
					Index:     idx,
					PartKind:  sidecar.PartToolCall,
					CallID:    tc.ID,
					ToolName:  tc.Function.Name,
					DeltaArgs: tc.Function.Arguments,
					Semantic:  true,
				}); err != nil {
					return err
				}
			}
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: idx}); err != nil {
				return err
			}
		}
	}
	if resp.Usage != nil {
		if err := stream.EmitUsage(resp.Usage.toIRUsage()); err != nil {
			return err
		}
	}
	return stream.EmitResponseEnd(finish)
}

func fetchBalance(ctx context.Context, client *http.Client, platform, endpoint, apiKey string) (string, map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
	if err != nil {
		return "", nil, err
	}
	if resp.StatusCode >= 400 {
		return "", nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", nil, fmt.Errorf("invalid balance JSON: %w", err)
	}

	// 1. DeepSeek format: {"is_available": true, "balance_infos": [{"currency":"CNY","total_balance":"126.50"}]}
	var ds struct {
		IsAvailable  bool `json:"is_available"`
		BalanceInfos []struct {
			Currency     string `json:"currency"`
			TotalBalance string `json:"total_balance"`
		} `json:"balance_infos"`
	}
	if err := json.Unmarshal(body, &ds); err == nil && len(ds.BalanceInfos) > 0 {
		info := ds.BalanceInfos[0]
		return formatBalance(info.Currency, info.TotalBalance), raw, nil
	}

	// 2. Kimi (Moonshot) format: {"code":0,"data":{"available_balance":88.5},"status":true}
	var kimi struct {
		Data *struct {
			AvailableBalance float64 `json:"available_balance"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &kimi); err == nil && kimi.Data != nil {
		return formatBalance("CNY", strconv.FormatFloat(kimi.Data.AvailableBalance, 'f', 2, 64)), raw, nil
	}

	// 3. Generic balance_text / balance fallback.
	if s := stringVal(raw, "balance_text"); s != "" {
		return s, raw, nil
	}
	if bal, ok := asFloat64(raw["balance"]); ok {
		cur := nonEmpty(stringVal(raw, "currency"), "CNY")
		return formatBalance(cur, strconv.FormatFloat(bal, 'f', 2, 64)), raw, nil
	}
	return fmt.Sprintf("%s 在线", platform), raw, nil
}

func fetchModels(ctx context.Context, client *http.Client, endpoint, apiKey string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("invalid models JSON: %w", err)
	}
	models := make([]string, 0, len(parsed.Data))
	for _, item := range parsed.Data {
		if strings.TrimSpace(item.ID) != "" {
			models = append(models, item.ID)
		}
	}
	return models, nil
}

func (p *Plugin) saveStatus(ctx context.Context, st ProviderStatus) {
	p.mu.Lock()
	p.statuses[st.ProviderID] = st
	p.lastProvID = st.ProviderID
	p.mu.Unlock()

	if host := sidecar.HostFromContext(ctx); host != nil {
		if b, err := json.Marshal(st); err == nil {
			_, _ = host.KVPut(ctx, kvCollectionState, "probe:"+st.ProviderID, b, nil, 24*time.Hour)
			_, _ = host.KVPut(ctx, kvCollectionState, "latest", b, nil, 24*time.Hour)
		}
	}
}

func (p *Plugin) hydrateFromKV(ctx context.Context, providerID string) {
	host := sidecar.HostFromContext(ctx)
	if host == nil {
		return
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollectionState, kvKeyQwenSite); err == nil && found {
		p.mu.Lock()
		p.qwenSite = normalizeQwenSite(string(raw))
		p.mu.Unlock()
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollectionState, kvKeyMiniMaxSite); err == nil && found {
		p.mu.Lock()
		p.minimaxSite = normalizeMiniMaxSite(string(raw))
		p.mu.Unlock()
	}
	if providerID != "" {
		if raw, _, found, err := host.KVGet(ctx, kvCollectionState, "probe:"+providerID); err == nil && found {
			var st ProviderStatus
			if err := json.Unmarshal(raw, &st); err == nil && st.ProviderID != "" {
				p.mu.Lock()
				p.statuses[providerID] = st
				p.mu.Unlock()
			}
		}
	}
}

func (p *Plugin) statusFor(providerID string) ProviderStatus {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if providerID != "" {
		if st, ok := p.statuses[providerID]; ok {
			return st
		}
	}
	if st, ok := p.statuses[p.lastProvID]; ok {
		return st
	}
	return ProviderStatus{
		ProviderID: providerID,
		Platform:   PlatformDeepSeek,
	}
}

func (p *Plugin) resolveProbeCredsForEvent(provID string, formValues map[string]any) map[string]any {
	out := make(map[string]any)
	p.mu.RLock()
	for k, v := range p.config {
		out[k] = v
	}
	if saved, ok := p.probeCreds[provID]; ok {
		for k, v := range saved {
			out[k] = v
		}
	}
	p.mu.RUnlock()

	for _, key := range []string{"platform", "base_url", "balance_url", "models_url", "api_key", "site", "proxy_url"} {
		if val, ok := formValues[key]; ok && val != nil {
			out[key] = val
		}
	}
	return out
}

func hasProbeTarget(creds map[string]any) bool {
	if stringVal(creds, "base_url") != "" || stringVal(creds, "balance_url") != "" || stringVal(creds, "models_url") != "" {
		return true
	}
	return extractAPIKey(creds) != ""
}

func (p *Plugin) httpClientForStream(proxyURL string) *http.Client {
	if strings.TrimSpace(proxyURL) == "" {
		return p.streamClient
	}
	return &http.Client{Transport: newBaseTransport(proxyURL)}
}

func (p *Plugin) httpClientForProbe(proxyURL string, timeout time.Duration) *http.Client {
	if strings.TrimSpace(proxyURL) == "" {
		return p.probeClient
	}
	return &http.Client{Transport: newBaseTransport(proxyURL), Timeout: timeout}
}

func newBaseTransport(proxyURL string) *http.Transport {
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
	}
	if strings.TrimSpace(proxyURL) != "" {
		if u, err := url.Parse(strings.TrimSpace(proxyURL)); err == nil && u.Scheme != "" {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return tr
}

func joinEndpoint(baseURL, path string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if path == "" {
		return b
	}
	if strings.HasSuffix(b, path) {
		return b
	}
	if strings.HasPrefix(path, "/v1/") && (strings.HasSuffix(b, "/v1") || strings.HasSuffix(b, "/v4")) {
		path = strings.TrimPrefix(path, "/v1")
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return b + path
}

func joinDeepSeekBalanceURL(baseURL, balancePath string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	b = strings.TrimSuffix(b, "/v1")
	if !strings.HasPrefix(balancePath, "/") {
		balancePath = "/" + balancePath
	}
	return b + balancePath
}

func formatBalance(currency, rawAmount string) string {
	cur := strings.ToUpper(strings.TrimSpace(currency))
	sym := "¥"
	if cur == "USD" {
		sym = "$"
	}
	amt := strings.TrimSpace(rawAmount)
	if f, err := strconv.ParseFloat(amt, 64); err == nil {
		// Trim redundant trailing zero on decimals like 126.50 -> 126.5 while preserving 126.55 -> 126.55.
		formatted := strconv.FormatFloat(f, 'f', 2, 64)
		if strings.HasSuffix(formatted, ".00") {
			formatted = strings.TrimSuffix(formatted, ".00")
		} else if strings.HasSuffix(formatted, "0") && strings.Contains(formatted, ".") {
			formatted = strings.TrimSuffix(formatted, "0")
		}
		amt = formatted
	}
	return "余额 " + sym + amt
}

func normalizePlatform(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "deepseek", "deepseek_cn", "deepseek-official":
		return PlatformDeepSeek
	case "qwen", "qwen_cn", "dashscope", "alibaba", "aliyun", "tongyi":
		return PlatformQwen
	case "kimi", "moonshot", "moonshot_cn":
		return PlatformKimi
	case "zhipu", "glm", "bigmodel":
		return PlatformZhipu
	case "minimax", "minimaxi":
		return PlatformMiniMax
	default:
		return s
	}
}

func inferPlatform(providerID string, creds map[string]any) string {
	if p := normalizePlatform(stringVal(creds, "platform")); p != "" {
		if _, ok := platformPresets[p]; ok {
			return p
		}
	}
	hint := strings.ToLower(providerID + " " + stringVal(creds, "base_url"))
	switch {
	case strings.Contains(hint, "qwen") || strings.Contains(hint, "dashscope") || strings.Contains(hint, "aliyun") || strings.Contains(hint, "tongyi") || strings.Contains(hint, "qwq"):
		return PlatformQwen
	case strings.Contains(hint, "kimi") || strings.Contains(hint, "moonshot"):
		return PlatformKimi
	case strings.Contains(hint, "zhipu") || strings.Contains(hint, "bigmodel") || strings.Contains(hint, "glm"):
		return PlatformZhipu
	case strings.Contains(hint, "minimax"):
		return PlatformMiniMax
	default:
		return PlatformDeepSeek
	}
}

func normalizeQwenSite(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if strings.Contains(s, "intl") || strings.Contains(s, "global") || strings.Contains(s, "国际") || s == "sg" || s == "1" {
		return QwenSiteIntl
	}
	return QwenSiteCN
}

func parseQwenSiteFromEvent(formValues map[string]any) string {
	if formValues == nil {
		return QwenSiteCN
	}
	if lbl, ok := formValues["qwen_site_label"].(string); ok && lbl != "" {
		return normalizeQwenSite(lbl)
	}
	if raw, ok := formValues["qwen_site"]; ok && raw != nil {
		if idx, ok := asInt(raw); ok {
			if idx == 1 {
				return QwenSiteIntl
			}
			return QwenSiteCN
		}
		if s, ok := raw.(string); ok {
			return normalizeQwenSite(s)
		}
	}
	return QwenSiteCN
}

func normalizeMiniMaxSite(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if strings.Contains(s, "global") || strings.Contains(s, "国际") || s == "io" || s == "1" {
		return MiniMaxSiteGlobal
	}
	return MiniMaxSiteCN
}

func parseMiniMaxSiteFromEvent(formValues map[string]any) string {
	if formValues == nil {
		return MiniMaxSiteCN
	}
	if lbl, ok := formValues["minimax_site_label"].(string); ok && lbl != "" {
		return normalizeMiniMaxSite(lbl)
	}
	if raw, ok := formValues["minimax_site"]; ok && raw != nil {
		if idx, ok := asInt(raw); ok {
			if idx == 1 {
				return MiniMaxSiteGlobal
			}
			return MiniMaxSiteCN
		}
		return normalizeMiniMaxSite(fmt.Sprint(raw))
	}
	return MiniMaxSiteCN
}

func mapFinishReason(raw string) sidecar.FinishReason {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stop", "end_turn":
		return sidecar.FinishStop
	case "length", "max_tokens":
		return sidecar.FinishLength
	case "tool_calls", "function_call":
		return sidecar.FinishToolCalls
	case "content_filter":
		return sidecar.FinishContentFilter
	default:
		return sidecar.FinishStop
	}
}

func extractAPIKey(creds map[string]any) string {
	for _, key := range []string{"api_key", "apiKey", "token", "secret"} {
		if v := strings.TrimSpace(stringVal(creds, key)); v != "" {
			return v
		}
	}
	return ""
}

func joinTextParts(parts []sidecar.IRPart) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Text != "" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func stringVal(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func asInt(v any) (int, bool) {
	switch tv := v.(type) {
	case int:
		return tv, true
	case int64:
		return int(tv), true
	case float64:
		return int(tv), true
	case json.Number:
		if n, err := tv.Int64(); err == nil {
			return int(n), true
		}
	}
	return 0, false
}

func asFloat64(v any) (float64, bool) {
	switch tv := v.(type) {
	case float64:
		return tv, true
	case int:
		return float64(tv), true
	case int64:
		return float64(tv), true
	case json.Number:
		if f, err := tv.Float64(); err == nil {
			return f, true
		}
	}
	return 0, false
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func nonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
