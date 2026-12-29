package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical identifier declared in manifest.json.
	PluginID = "mytoken-playground"

	// ViewMode identifiers for the Playground segmented control.
	ModeSingle = "single"
	ModeArena  = "arena"
	ModeIR     = "ir"

	// Exact Chinese labels for the Meso Segmented view switcher.
	LabelModeSingle = "单模型对话"
	LabelModeArena  = "模型对比竞技场"
	LabelModeIR     = "IR 报文透视"

	DefaultGatewayBaseURL = "http://127.0.0.1:3333"
	DefaultModelA         = "claude-sonnet-4-6"
	DefaultModelB         = "gpt-5.4"
	DefaultTemperature    = 0.7

	// KV storage coordinates for session history & connection credentials.
	kvCollectionSessions = "playground_sessions"
	kvKeyActiveSession   = "active"
	kvKeyCredentials     = "credentials"

	modelsSourceDefault = "default"
	modelsSourceConfig  = "config"
	modelsSourceLive    = "live"

	maxPersistedTurns  = 40
	maxDisplayedTurns  = 12
	maxResponseBytes   = 4 << 20
	defaultHTTPTimeout = 90 * time.Second
	modelsFetchTimeout = 10 * time.Second
	autoSyncTimeout    = 3 * time.Second
)

var defaultAvailableModels = []string{
	"claude-sonnet-4-6",
	"gpt-5.4",
	"gemini-2.5-pro",
	"deepseek-reasoner",
	"qwen-max",
}

var quickPromptPresets = map[string]struct {
	Label  string
	Prompt string
}{
	"quick_prompt_1": {
		Label:  "连通性测试",
		Prompt: "你好！请用两句话简要介绍你自己，并说明你最擅长的任务类型。",
	},
	"quick_prompt_2": {
		Label:  "代码生成测试",
		Prompt: "请用 Go 编写一个简洁、并发安全的泛型内存缓存（支持 Get/Set/Delete），附上简短说明。",
	},
	"quick_prompt_3": {
		Label:  "逻辑推理测试",
		Prompt: "一个水池单开进水管 4 小时注满，单开出水管 6 小时排空。同时打开进水和出水管，需要多少小时注满？请简明写出推导过程。",
	},
}

// ModelReply captures a single model invocation's output, timing, usage, and raw/IR payloads.
type ModelReply struct {
	Model            string `json:"model"`
	Content          string `json:"content"`
	Reasoning        string `json:"reasoning,omitempty"`
	TTFTMs           int64  `json:"ttft_ms"`
	LatencyMs        int64  `json:"latency_ms"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	TotalTokens      int64  `json:"total_tokens"`
	FinishReason     string `json:"finish_reason,omitempty"`
	StatusCode       int    `json:"status_code"`
	Streaming        bool   `json:"streaming,omitempty"`
	Error            string `json:"error,omitempty"`
	RawRequestJSON   string `json:"raw_request_json,omitempty"`
	RawResponseJSON  string `json:"raw_response_json,omitempty"`
	IRRequestJSON    string `json:"ir_request_json,omitempty"`
	IREventsJSON     string `json:"ir_events_json,omitempty"`
}

// ChatTurn records one user prompt and either one (single mode) or two (Arena mode) replies.
type ChatTurn struct {
	TurnID    string      `json:"turn_id"`
	Mode      string      `json:"mode"`
	Prompt    string      `json:"prompt"`
	ReplyA    *ModelReply `json:"reply_a,omitempty"`
	ReplyB    *ModelReply `json:"reply_b,omitempty"`
	CreatedAt time.Time   `json:"created_at"`
}

// IRInspection holds the latest request/response wire JSON alongside canonical IR conversions.
type IRInspection struct {
	TurnID                  string    `json:"turn_id"`
	Mode                    string    `json:"mode"`
	Endpoint                string    `json:"endpoint"`
	ModelA                  string    `json:"model_a"`
	ModelB                  string    `json:"model_b,omitempty"`
	CanonicalIRRequestAJSON string    `json:"canonical_ir_request_a_json"`
	WireRequestAJSON        string    `json:"wire_request_a_json"`
	WireResponseAJSON       string    `json:"wire_response_a_json"`
	CanonicalIREventsAJSON  string    `json:"canonical_ir_events_a_json"`
	WireRequestBJSON        string    `json:"wire_request_b_json,omitempty"`
	WireResponseBJSON       string    `json:"wire_response_b_json,omitempty"`
	CanonicalIREventsBJSON  string    `json:"canonical_ir_events_b_json,omitempty"`
	CapturedAt              time.Time `json:"captured_at"`
}

// SessionState is persisted in plugin KV under playground_sessions/active (APIKey is stored separately).
type SessionState struct {
	SessionID        string        `json:"session_id"`
	Mode             string        `json:"mode"`
	GatewayBaseURL   string        `json:"gateway_base_url"`
	AvailableModels  []string      `json:"available_models"`
	ModelsSource     string        `json:"models_source,omitempty"`
	ModelsSyncedAt   string        `json:"models_synced_at,omitempty"`
	ModelsSyncErr    string        `json:"models_sync_err,omitempty"`
	ModelA           string        `json:"model_a"`
	ModelB           string        `json:"model_b"`
	SystemPrompt      string        `json:"system_prompt,omitempty"`
	Temperature       float64       `json:"temperature"`
	MaxTokens         int           `json:"max_tokens,omitempty"`
	HistoryWindow     int           `json:"history_window,omitempty"`
	StatelessMode     bool          `json:"stateless_mode,omitempty"`
	NewestFirst       bool          `json:"newest_first,omitempty"`
	HideReasoning     bool          `json:"hide_reasoning,omitempty"`
	StreamEnabled     bool          `json:"stream_enabled"`
	PrefsInitialized  bool          `json:"prefs_initialized,omitempty"`
	PrefsV2Init       bool          `json:"prefs_v2_init,omitempty"`
	SettingsExpanded  bool          `json:"settings_expanded"`
	Turns             []ChatTurn    `json:"turns"`
	LastInspection    *IRInspection `json:"last_inspection,omitempty"`
	UpdatedAt         time.Time     `json:"updated_at"`
}

type storedCredentials struct {
	APIKey string `json:"api_key,omitempty"`
}

// PlaygroundPlugin implements myToken's interactive multi-model Playground, Model Arena,
// and IR Conversion Inspector strictly in Meso SDUI.
type PlaygroundPlugin struct {
	httpClient     *http.Client
	nowFn          func() time.Time
	turnSeq        atomic.Int64
	asyncStreaming bool

	mu               sync.RWMutex
	state            SessionState
	apiKey           string
	loaded           bool
	lastAutoSyncTime time.Time
	exportMode       string // "" | "markdown" | "curl"

	genMu     sync.Mutex
	genCancel context.CancelFunc
	genTurnID string
}

// NewPlaygroundPlugin creates a PlaygroundPlugin with default models and local gateway settings.
func NewPlaygroundPlugin() *PlaygroundPlugin {
	return &PlaygroundPlugin{
		httpClient: &http.Client{Timeout: defaultHTTPTimeout},
		nowFn:      func() time.Time { return time.Now().UTC() },
		state:      defaultSessionState(),
	}
}

// WithAsyncStreaming enables instant optimistic send responses and real-time SSE streaming
// via HostClient.EmitUIDelta (enabled in the sidecar entrypoint).
func (p *PlaygroundPlugin) WithAsyncStreaming(enabled bool) *PlaygroundPlugin {
	p.asyncStreaming = enabled
	return p
}

func defaultSessionState() SessionState {
	models := append([]string(nil), defaultAvailableModels...)
	return SessionState{
		SessionID:        "default",
		Mode:             ModeSingle,
		GatewayBaseURL:   DefaultGatewayBaseURL,
		AvailableModels:  models,
		ModelsSource:     modelsSourceDefault,
		ModelA:           DefaultModelA,
		ModelB:           DefaultModelB,
		Temperature:      DefaultTemperature,
		NewestFirst:      true,
		StreamEnabled:    true,
		PrefsInitialized: true,
		PrefsV2Init:      true,
		SettingsExpanded: true,
		Turns:            []ChatTurn{},
	}
}

// Handler wires the PlaygroundPlugin into sidecar.Server.
func (p *PlaygroundPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		UI:     p,
		OnInit: p.OnInit,
		OnHealth: func(_ context.Context) error {
			return nil
		},
	}
}

// OnInit applies configured defaults (base URL, API key, model list) and hydrates KV session state.
func (p *PlaygroundPlugin) OnInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	st := defaultSessionState()
	apiKey := ""
	if cfg != nil {
		if gw := normalizeBaseURL(asString(cfg["gateway_base_url"])); gw != "" {
			st.GatewayBaseURL = gw
		}
		if k := strings.TrimSpace(asString(cfg["api_key"])); k != "" {
			apiKey = k
			st.SettingsExpanded = false
		}
		if models := parseModelList(cfg["available_models"]); len(models) > 0 {
			st.AvailableModels = models
			st.ModelsSource = modelsSourceConfig
		}
		if ma := strings.TrimSpace(asString(cfg["default_model_a"])); ma != "" {
			st.ModelA = ma
			st.AvailableModels = ensureModelInList(st.AvailableModels, ma)
		}
		if mb := strings.TrimSpace(asString(cfg["default_model_b"])); mb != "" {
			st.ModelB = mb
			st.AvailableModels = ensureModelInList(st.AvailableModels, mb)
		}
		if sys := strings.TrimSpace(asString(cfg["system_prompt"])); sys != "" {
			st.SystemPrompt = sys
		}
	}
	p.state = st
	p.apiKey = apiKey
	p.loaded = false
	p.lastAutoSyncTime = time.Time{}
	p.mu.Unlock()

	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// GetPatches returns no host UI patches (Playground registers a dedicated sidebar page).
func (p *PlaygroundPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return []sdui.UIPatch{}, nil
}

// RenderView renders the /ext/mytoken-playground/chat page in pure Meso SDUI.
func (p *PlaygroundPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	if req.Params != nil {
		if m := resolveMode(req.Params["mode"]); m != "" {
			p.mu.Lock()
			p.state.Mode = m
			st := cloneState(p.state)
			p.mu.Unlock()
			_ = p.persistState(ctx, host, st)
		}
	}

	// If an API key is configured, perform a fast best-effort /v1/models refresh on initial open
	// or when the user clicks "刷新视图" after >15s so the model list stays in sync with the key.
	p.mu.Lock()
	nowWall := time.Now()
	shouldAutoSync := strings.TrimSpace(p.apiKey) != "" &&
		(p.lastAutoSyncTime.IsZero() || nowWall.Sub(p.lastAutoSyncTime) > 15*time.Second)
	if shouldAutoSync {
		p.lastAutoSyncTime = nowWall
	}
	baseURL := p.state.GatewayBaseURL
	apiKey := p.apiKey
	p.mu.Unlock()

	if shouldAutoSync {
		syncCtx, cancel := context.WithTimeout(ctx, autoSyncTimeout)
		_, _ = p.syncModelsFromGateway(syncCtx, host, baseURL, apiKey, false)
		cancel()
	}

	root := p.buildChatPage()
	return sdui.Response(&root), nil
}

// HandleEvent processes mode switching, live model refresh, gateway config, prompt execution, and session reset.
func (p *PlaygroundPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	action := strings.TrimSpace(ev.ActionID)
	switch {
	case action == "switch_mode":
		nextMode := extractModeFromForm(ev.FormValues)
		p.mu.Lock()
		if nextMode != "" {
			p.state.Mode = nextMode
		}
		keyChanged := p.applyOptionalFormFieldsLocked(ev.FormValues)
		p.state.UpdatedAt = p.nowFn()
		st := cloneState(p.state)
		apiKey := p.apiKey
		p.mu.Unlock()
		if keyChanged {
			_ = p.persistCredentials(ctx, host, apiKey)
		}
		if err := p.persistState(ctx, host, st); err != nil {
			return nil, err
		}
		root := p.buildChatPage()
		return sdui.Response(&root).WithToast("已切换至 "+modeLabel(st.Mode), sdui.ToneNeutral), nil

	case action == "toggle_settings":
		p.mu.Lock()
		keyChanged := p.applyOptionalFormFieldsLocked(ev.FormValues)
		p.state.SettingsExpanded = !p.state.SettingsExpanded
		p.state.UpdatedAt = p.nowFn()
		st := cloneState(p.state)
		apiKey := p.apiKey
		p.mu.Unlock()
		if keyChanged {
			_ = p.persistCredentials(ctx, host, apiKey)
		}
		_ = p.persistState(ctx, host, st)
		root := p.buildChatPage()
		return sdui.Response(&root), nil

	case action == "toggle_stream":
		p.mu.Lock()
		keyChanged := p.applyOptionalFormFieldsLocked(ev.FormValues)
		if _, ok := ev.FormValues["stream_enabled"].(bool); !ok {
			p.state.StreamEnabled = !p.state.StreamEnabled
		}
		p.state.UpdatedAt = p.nowFn()
		st := cloneState(p.state)
		apiKey := p.apiKey
		p.mu.Unlock()
		if keyChanged {
			_ = p.persistCredentials(ctx, host, apiKey)
		}
		_ = p.persistState(ctx, host, st)
		root := p.buildChatPage()
		if st.StreamEnabled {
			return sdui.Response(&root).WithToast("已开启 SSE 流式传输（实时测量首字 TTFT）", sdui.ToneSuccess), nil
		}
		return sdui.Response(&root).WithToast("已切换为非流式完整响应", sdui.ToneNeutral), nil

	case action == "select_models":
		p.mu.Lock()
		keyChanged := p.applyOptionalFormFieldsLocked(ev.FormValues)
		p.state.UpdatedAt = p.nowFn()
		st := cloneState(p.state)
		apiKey := p.apiKey
		p.mu.Unlock()
		if keyChanged {
			_ = p.persistCredentials(ctx, host, apiKey)
		}
		if err := p.persistState(ctx, host, st); err != nil {
			return nil, err
		}
		root := p.buildChatPage()
		msg := fmt.Sprintf("已选择模型：%s", st.ModelA)
		if st.Mode == ModeArena || st.Mode == ModeIR {
			msg = fmt.Sprintf("已更新模型配置：%s / %s", st.ModelA, st.ModelB)
		}
		return sdui.Response(&root).WithToast(msg, sdui.ToneSuccess), nil

	case action == "swap_models":
		p.mu.Lock()
		keyChanged := p.applyOptionalFormFieldsLocked(ev.FormValues)
		p.state.ModelA, p.state.ModelB = p.state.ModelB, p.state.ModelA
		p.state.UpdatedAt = p.nowFn()
		st := cloneState(p.state)
		apiKey := p.apiKey
		p.mu.Unlock()
		if keyChanged {
			_ = p.persistCredentials(ctx, host, apiKey)
		}
		if err := p.persistState(ctx, host, st); err != nil {
			return nil, err
		}
		root := p.buildChatPage()
		return sdui.Response(&root).WithToast(fmt.Sprintf("已互换对比模型：%s ↔ %s", st.ModelA, st.ModelB), sdui.ToneNeutral), nil

	case action == "refresh_models":
		p.mu.Lock()
		keyChanged := p.applyOptionalFormFieldsLocked(ev.FormValues)
		baseURL := p.state.GatewayBaseURL
		apiKey := p.apiKey
		p.mu.Unlock()
		if keyChanged {
			_ = p.persistCredentials(ctx, host, apiKey)
		}
		if strings.TrimSpace(apiKey) == "" {
			p.mu.Lock()
			p.state.SettingsExpanded = true
			p.state.ModelsSyncErr = "请先填写网关 API Key 后再刷新模型列表"
			st := cloneState(p.state)
			p.mu.Unlock()
			_ = p.persistState(ctx, host, st)
			root := p.buildChatPage()
			return sdui.Response(&root).WithToast("请先填写 API Key 再刷新模型列表", sdui.ToneWarning), nil
		}
		models, err := p.syncModelsFromGateway(ctx, host, baseURL, apiKey, true)
		root := p.buildChatPage()
		if err != nil {
			return sdui.Response(&root).WithToast("拉取模型失败："+err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast(fmt.Sprintf("已刷新 %d 个该 Key 可用模型", len(models)), sdui.ToneSuccess), nil

	case action == "save_config":
		p.mu.Lock()
		p.applyOptionalFormFieldsLocked(ev.FormValues)
		p.state.UpdatedAt = p.nowFn()
		baseURL := p.state.GatewayBaseURL
		apiKey := p.apiKey
		st := cloneState(p.state)
		p.mu.Unlock()

		_ = p.persistCredentials(ctx, host, apiKey)
		if err := p.persistState(ctx, host, st); err != nil {
			return nil, err
		}
		if host != nil {
			_ = host.Log(ctx, "info", fmt.Sprintf("updated playground gateway=%s model_a=%s model_b=%s", st.GatewayBaseURL, st.ModelA, st.ModelB))
		}

		// Automatically refresh /v1/models whenever an API key is provided so models stay in sync with the key.
		if strings.TrimSpace(apiKey) != "" {
			models, err := p.syncModelsFromGateway(ctx, host, baseURL, apiKey, true)
			if err != nil {
				root := p.buildChatPage()
				return sdui.Response(&root).WithToast("连接已保存，但拉取模型失败："+err.Error(), sdui.ToneWarning), nil
			}
			p.mu.Lock()
			p.state.SettingsExpanded = false
			updated := cloneState(p.state)
			p.mu.Unlock()
			_ = p.persistState(ctx, host, updated)
			root := p.buildChatPage()
			return sdui.Response(&root).WithToast(fmt.Sprintf("已保存连接并同步 %d 个可用模型", len(models)), sdui.ToneSuccess), nil
		}

		root := p.buildChatPage()
		return sdui.Response(&root).WithToast("已保存连接参数，填写 API Key 后可实时拉取可用模型", sdui.ToneSuccess), nil

	case action == "send_prompt" || strings.HasPrefix(action, "quick_prompt_"):
		prompt := strings.TrimSpace(asString(ev.FormValues["prompt"]))
		if preset, ok := quickPromptPresets[action]; ok {
			prompt = preset.Prompt
		}
		if prompt == "" {
			root := p.buildChatPage()
			return sdui.Response(&root).WithToast("请输入提示词后再发送", sdui.ToneWarning), nil
		}
		return p.dispatchPromptTurn(ctx, host, ev.FormValues, prompt, false)

	case action == "retry_last_turn":
		if p.isGenerating() {
			root := p.buildChatPage()
			return sdui.Response(&root).WithToast("当前正在生成回复，请先停止后再重试", sdui.ToneWarning), nil
		}
		p.mu.Lock()
		if len(p.state.Turns) == 0 {
			p.mu.Unlock()
			root := p.buildChatPage()
			return sdui.Response(&root).WithToast("暂无可重试的历史对话", sdui.ToneWarning), nil
		}
		lastPrompt := p.state.Turns[len(p.state.Turns)-1].Prompt
		p.state.Turns = append([]ChatTurn(nil), p.state.Turns[:len(p.state.Turns)-1]...)
		p.mu.Unlock()
		return p.dispatchPromptTurn(ctx, host, ev.FormValues, lastPrompt, true)

	case action == "undo_last_turn":
		p.cancelActiveGeneration()
		p.mu.Lock()
		if len(p.state.Turns) == 0 {
			p.mu.Unlock()
			root := p.buildChatPage()
			return sdui.Response(&root).WithToast("当前会话已为空", sdui.ToneNeutral), nil
		}
		removedIdx := len(p.state.Turns)
		p.state.Turns = append([]ChatTurn(nil), p.state.Turns[:len(p.state.Turns)-1]...)
		if len(p.state.Turns) == 0 {
			p.state.LastInspection = nil
		}
		p.state.UpdatedAt = p.nowFn()
		st := cloneState(p.state)
		p.mu.Unlock()
		_ = p.persistState(ctx, host, st)
		root := p.buildChatPage()
		return sdui.Response(&root).WithToast(fmt.Sprintf("已撤销第 %d 轮对话", removedIdx), sdui.ToneNeutral), nil

	case action == "toggle_stateless":
		p.mu.Lock()
		keyChanged := p.applyOptionalFormFieldsLocked(ev.FormValues)
		p.state.StatelessMode = !p.state.StatelessMode
		p.state.UpdatedAt = p.nowFn()
		st := cloneState(p.state)
		apiKey := p.apiKey
		p.mu.Unlock()
		if keyChanged {
			_ = p.persistCredentials(ctx, host, apiKey)
		}
		_ = p.persistState(ctx, host, st)
		root := p.buildChatPage()
		if st.StatelessMode {
			return sdui.Response(&root).WithToast("已切换为「单轮无状态」模式（不携带历史消息，适合反复调 Prompt）", sdui.ToneAccent), nil
		}
		return sdui.Response(&root).WithToast("已切换为「多轮上下文」模式（自动携带历史对话）", sdui.ToneSuccess), nil

	case action == "toggle_sort_order":
		p.mu.Lock()
		p.state.NewestFirst = !p.state.NewestFirst
		p.state.UpdatedAt = p.nowFn()
		st := cloneState(p.state)
		p.mu.Unlock()
		_ = p.persistState(ctx, host, st)
		root := p.buildChatPage()
		if st.NewestFirst {
			return sdui.Response(&root).WithToast("已切换为「最新回合置顶」（无需向下滚动即可看最新回复）", sdui.ToneNeutral), nil
		}
		return sdui.Response(&root).WithToast("已切换为「时间正序浏览」", sdui.ToneNeutral), nil

	case action == "toggle_reasoning":
		p.mu.Lock()
		p.state.HideReasoning = !p.state.HideReasoning
		p.state.UpdatedAt = p.nowFn()
		st := cloneState(p.state)
		p.mu.Unlock()
		_ = p.persistState(ctx, host, st)
		root := p.buildChatPage()
		if st.HideReasoning {
			return sdui.Response(&root).WithToast("已折叠思考过程（仅展示最终回复）", sdui.ToneNeutral), nil
		}
		return sdui.Response(&root).WithToast("已展开思考过程", sdui.ToneNeutral), nil

	case action == "export_markdown":
		p.mu.Lock()
		if p.exportMode == "markdown" {
			p.exportMode = ""
		} else {
			p.exportMode = "markdown"
		}
		p.mu.Unlock()
		root := p.buildChatPage()
		return sdui.Response(&root), nil

	case action == "export_curl":
		p.mu.Lock()
		keyChanged := p.applyOptionalFormFieldsLocked(ev.FormValues)
		apiKey := p.apiKey
		if p.exportMode == "curl" {
			p.exportMode = ""
		} else {
			p.exportMode = "curl"
		}
		p.mu.Unlock()
		if keyChanged {
			_ = p.persistCredentials(ctx, host, apiKey)
		}
		root := p.buildChatPage()
		return sdui.Response(&root), nil

	case action == "close_export":
		p.mu.Lock()
		p.exportMode = ""
		p.mu.Unlock()
		root := p.buildChatPage()
		return sdui.Response(&root), nil

	case action == "adopt_model_a", action == "adopt_model_b":
		p.mu.Lock()
		if action == "adopt_model_b" && strings.TrimSpace(p.state.ModelB) != "" {
			p.state.ModelA = p.state.ModelB
		}
		p.state.Mode = ModeSingle
		p.state.UpdatedAt = p.nowFn()
		st := cloneState(p.state)
		p.mu.Unlock()
		_ = p.persistState(ctx, host, st)
		root := p.buildChatPage()
		return sdui.Response(&root).WithToast("已切换至单模型模式继续对话："+st.ModelA, sdui.ToneSuccess), nil

	case action == "stop_generation":
		turnID := p.cancelActiveGeneration()
		if turnID != "" {
			p.mu.Lock()
			for i := range p.state.Turns {
				if p.state.Turns[i].TurnID != turnID {
					continue
				}
				for _, r := range []*ModelReply{p.state.Turns[i].ReplyA, p.state.Turns[i].ReplyB} {
					if r != nil && r.Streaming {
						r.Streaming = false
						if strings.TrimSpace(r.Content) == "" && r.Error == "" {
							r.FinishReason = "cancelled"
							r.Content = "_(已手动停止生成)_"
						}
					}
				}
			}
			p.state.UpdatedAt = p.nowFn()
			st := cloneState(p.state)
			p.mu.Unlock()
			_ = p.persistState(ctx, host, st)
		}
		root := p.buildChatPage()
		return sdui.Response(&root).WithToast("已停止当前生成", sdui.ToneNeutral), nil

	case action == "clear_session":
		p.cancelActiveGeneration()
		p.mu.Lock()
		p.state.Turns = []ChatTurn{}
		p.state.LastInspection = nil
		p.exportMode = ""
		p.state.UpdatedAt = p.nowFn()
		st := cloneState(p.state)
		p.mu.Unlock()

		if err := p.persistState(ctx, host, st); err != nil {
			return nil, err
		}
		if host != nil {
			_ = host.Log(ctx, "info", "cleared playground conversation history")
		}
		root := p.buildChatPage()
		return sdui.Response(&root).WithToast("已清空对话会话", sdui.ToneNeutral), nil

	default:
		root := p.buildChatPage()
		return sdui.Response(&root).WithToast("未知操作: "+action, sdui.ToneWarning), nil
	}
}

func (p *PlaygroundPlugin) dispatchPromptTurn(
	ctx context.Context,
	host *sidecar.HostClient,
	formValues map[string]any,
	prompt string,
	isRetry bool,
) (*sdui.UIResponse, error) {
	if p.isGenerating() {
		root := p.buildChatPage()
		return sdui.Response(&root).WithToast("当前正在生成回复，请稍候或点击「停止生成」", sdui.ToneWarning), nil
	}

	p.mu.Lock()
	if nextMode := extractModeFromForm(formValues); nextMode != "" {
		p.state.Mode = nextMode
	}
	keyChanged := p.applyOptionalFormFieldsLocked(formValues)
	st := cloneState(p.state)
	apiKey := p.apiKey
	p.mu.Unlock()
	if keyChanged {
		_ = p.persistCredentials(ctx, host, apiKey)
	}

	runMode := st.Mode
	if runMode == ModeIR {
		if st.LastInspection != nil && st.LastInspection.Mode == ModeArena {
			runMode = ModeArena
		} else {
			runMode = ModeSingle
		}
	}

	if p.asyncStreaming && host != nil {
		now := p.nowFn()
		turnID := fmt.Sprintf("turn-%d", p.turnSeq.Add(1))
		pendingTurn := ChatTurn{
			TurnID:    turnID,
			Mode:      runMode,
			Prompt:    prompt,
			ReplyA:    &ModelReply{Model: st.ModelA, Streaming: true},
			CreatedAt: now,
		}
		if runMode == ModeArena {
			pendingTurn.ReplyB = &ModelReply{Model: st.ModelB, Streaming: true}
		}

		genCtx, cancel := context.WithTimeout(context.Background(), defaultHTTPTimeout)
		p.genMu.Lock()
		p.genCancel = cancel
		p.genTurnID = turnID
		p.genMu.Unlock()

		p.mu.Lock()
		p.state.Turns = append(p.state.Turns, pendingTurn)
		if len(p.state.Turns) > maxPersistedTurns {
			p.state.Turns = append([]ChatTurn(nil), p.state.Turns[len(p.state.Turns)-maxPersistedTurns:]...)
		}
		p.state.UpdatedAt = now
		p.mu.Unlock()

		go p.runAsyncTurn(genCtx, cancel, host, st, apiKey, runMode, turnID, prompt)

		root := p.buildChatPage()
		if isRetry {
			return sdui.Response(&root).WithToast("正在重新生成上一轮回复…", sdui.ToneAccent), nil
		}
		return sdui.Response(&root), nil
	}

	turn, inspection := p.executeTurn(ctx, st, apiKey, runMode, prompt, nil)

	p.mu.Lock()
	p.state.Turns = append(p.state.Turns, turn)
	if len(p.state.Turns) > maxPersistedTurns {
		p.state.Turns = append([]ChatTurn(nil), p.state.Turns[len(p.state.Turns)-maxPersistedTurns:]...)
	}
	p.state.LastInspection = inspection
	p.state.UpdatedAt = p.nowFn()
	updated := cloneState(p.state)
	p.mu.Unlock()

	if err := p.persistState(ctx, host, updated); err != nil {
		return nil, err
	}
	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("playground turn=%s mode=%s model_a=%s model_b=%s", turn.TurnID, turn.Mode, st.ModelA, st.ModelB))
	}

	root := p.buildChatPage()
	toastText, toastTone := summarizeTurnToast(turn)
	return sdui.Response(&root).WithToast(toastText, toastTone), nil
}

// syncModelsFromGateway queries GET /v1/models with apiKey and replaces AvailableModels with the live list.
func (p *PlaygroundPlugin) syncModelsFromGateway(
	ctx context.Context,
	host *sidecar.HostClient,
	baseURL string,
	apiKey string,
	explicit bool,
) ([]string, error) {
	models, err := p.fetchGatewayModels(ctx, baseURL, apiKey)
	if err != nil {
		if explicit {
			p.mu.Lock()
			p.state.ModelsSyncErr = err.Error()
			p.state.SettingsExpanded = true
			p.state.UpdatedAt = p.nowFn()
			st := cloneState(p.state)
			p.mu.Unlock()
			_ = p.persistState(ctx, host, st)
		}
		return nil, err
	}

	p.mu.Lock()
	p.state.AvailableModels = models
	p.state.ModelsSource = modelsSourceLive
	p.state.ModelsSyncedAt = time.Now().Local().Format("15:04:05")
	p.state.ModelsSyncErr = ""
	if !containsString(models, p.state.ModelA) {
		p.state.ModelA = models[0]
	}
	if !containsString(models, p.state.ModelB) || (len(models) > 1 && p.state.ModelB == p.state.ModelA) {
		p.state.ModelB = pickDistinctModel(models, p.state.ModelA)
	}
	p.state.UpdatedAt = p.nowFn()
	st := cloneState(p.state)
	p.mu.Unlock()

	_ = p.persistState(ctx, host, st)
	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("synced %d live models from %s", len(models), modelsEndpoint(baseURL)))
	}
	return models, nil
}

func (p *PlaygroundPlugin) fetchGatewayModels(ctx context.Context, baseURL, apiKey string) ([]string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, modelsFetchTimeout)
	defer cancel()

	endpoint := modelsEndpoint(baseURL)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("构造请求失败: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	if k := strings.TrimSpace(apiKey); k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法连接网关 %s (%v)", endpoint, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, fmt.Errorf("读取模型列表响应失败: %v", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("%s", extractErrorMessage(resp.StatusCode, body))
	}

	models := decodeModelsPayload(body)
	if len(models) == 0 {
		return nil, fmt.Errorf("当前 API Key 暂无可用模型，请先在上游提供商探测模型或检查分组绑定")
	}
	return models, nil
}

func decodeModelsPayload(raw []byte) []string {
	var openAIResp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"models"`
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		id = strings.TrimPrefix(id, "models/")
		if id == "" {
			return
		}
		if _, exists := seen[id]; exists {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}

	if err := json.Unmarshal(raw, &openAIResp); err == nil {
		for _, item := range openAIResp.Data {
			add(item.ID)
		}
		for _, item := range openAIResp.Models {
			if item.ID != "" {
				add(item.ID)
			} else {
				add(item.Name)
			}
		}
	}
	if len(out) == 0 {
		var strList []string
		if err := json.Unmarshal(raw, &strList); err == nil {
			for _, id := range strList {
				add(id)
			}
		}
	}
	sort.Strings(out)
	return out
}

func (p *PlaygroundPlugin) isGenerating() bool {
	p.genMu.Lock()
	defer p.genMu.Unlock()
	return p.genCancel != nil
}

func (p *PlaygroundPlugin) cancelActiveGeneration() string {
	p.genMu.Lock()
	cancel := p.genCancel
	turnID := p.genTurnID
	p.genCancel = nil
	p.genTurnID = ""
	p.genMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return turnID
}

func (p *PlaygroundPlugin) runAsyncTurn(
	ctx context.Context,
	cancel context.CancelFunc,
	host *sidecar.HostClient,
	historyState SessionState,
	apiKey string,
	runMode string,
	turnID string,
	prompt string,
) {
	defer func() {
		cancel()
		p.genMu.Lock()
		if p.genTurnID == turnID {
			p.genCancel = nil
			p.genTurnID = ""
		}
		p.genMu.Unlock()
	}()

	emitLive := func() {
		if host == nil {
			return
		}
		st, key := p.snapshotAll()
		hasKey := strings.TrimSpace(key) != ""
		liveRegion := p.buildLiveRegion(st, hasKey)
		_ = host.EmitUIDelta(sdui.NodeDelta{
			TargetNodeID: "pg-live-region",
			Op:           "replace",
			Node:         &liveRegion,
		})
	}

	onProgress := func(isPrimary bool, partial ModelReply) {
		p.mu.Lock()
		updated := false
		for i := len(p.state.Turns) - 1; i >= 0; i-- {
			if p.state.Turns[i].TurnID == turnID {
				cp := partial
				cp.Streaming = true
				if isPrimary {
					p.state.Turns[i].ReplyA = &cp
				} else {
					p.state.Turns[i].ReplyB = &cp
				}
				updated = true
				break
			}
		}
		p.mu.Unlock()
		if updated {
			emitLive()
		}
	}

	turn, inspection := p.executeTurnWithID(ctx, turnID, historyState, apiKey, runMode, prompt, onProgress)

	p.mu.Lock()
	found := false
	for i := len(p.state.Turns) - 1; i >= 0; i-- {
		if p.state.Turns[i].TurnID == turnID {
			if ctx.Err() == context.Canceled {
				// Preserve any partial streamed content when cancelled by user.
				for _, pair := range []struct {
					dst **ModelReply
					src *ModelReply
				}{
					{&p.state.Turns[i].ReplyA, turn.ReplyA},
					{&p.state.Turns[i].ReplyB, turn.ReplyB},
				} {
					if *pair.dst != nil {
						(*pair.dst).Streaming = false
						if strings.TrimSpace((*pair.dst).Content) == "" && (*pair.dst).Error == "" {
							(*pair.dst).FinishReason = "cancelled"
							(*pair.dst).Content = "_(已手动停止生成)_"
						}
					}
				}
			} else {
				p.state.Turns[i] = turn
			}
			found = true
			break
		}
	}
	if found {
		p.state.LastInspection = inspection
		p.state.UpdatedAt = p.nowFn()
	}
	st := cloneState(p.state)
	p.mu.Unlock()

	saveCtx, saveCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer saveCancel()
	if found {
		_ = p.persistState(saveCtx, host, st)
	}
	if host != nil {
		if found {
			_ = host.Log(saveCtx, "info", fmt.Sprintf("playground async turn=%s mode=%s model_a=%s model_b=%s", turn.TurnID, turn.Mode, historyState.ModelA, historyState.ModelB))
		}
		finalSt, finalKey := p.snapshotAll()
		hasKey := strings.TrimSpace(finalKey) != ""

		// Emit final completion deltas BEFORE clearing active generation flag so listeners
		// polling isGenerating() observe every final ui_delta already written.
		liveRegion := p.buildLiveRegion(finalSt, hasKey)
		composerActions := p.buildComposerActions(finalSt, false)
		turnPill := buildTurnCountPill(finalSt, false)

		_ = host.EmitUIDelta(sdui.NodeDelta{
			TargetNodeID: "pg-live-region",
			Op:           "replace",
			Node:         &liveRegion,
		})
		_ = host.EmitUIDelta(sdui.NodeDelta{
			TargetNodeID: "pg-composer-actions",
			Op:           "replace",
			Node:         &composerActions,
		})
		_ = host.EmitUIDelta(sdui.NodeDelta{
			TargetNodeID: "pg-turn-count-pill",
			Op:           "replace",
			Node:         &turnPill,
		})
	}

	p.genMu.Lock()
	if p.genTurnID == turnID {
		p.genCancel = nil
		p.genTurnID = ""
	}
	p.genMu.Unlock()
}

func (p *PlaygroundPlugin) executeTurn(ctx context.Context, st SessionState, apiKey, runMode, prompt string, onProgress func(isPrimary bool, partial ModelReply)) (ChatTurn, *IRInspection) {
	turnID := fmt.Sprintf("turn-%d", p.turnSeq.Add(1))
	return p.executeTurnWithID(ctx, turnID, st, apiKey, runMode, prompt, onProgress)
}

func (p *PlaygroundPlugin) executeTurnWithID(ctx context.Context, turnID string, st SessionState, apiKey, runMode, prompt string, onProgress func(isPrimary bool, partial ModelReply)) (ChatTurn, *IRInspection) {
	now := p.nowFn()
	endpoint := chatCompletionsEndpoint(st.GatewayBaseURL)

	turn := ChatTurn{
		TurnID:    turnID,
		Mode:      runMode,
		Prompt:    prompt,
		CreatedAt: now,
	}

	wrapProgress := func(isPrimary bool) func(ModelReply) {
		if onProgress == nil {
			return nil
		}
		return func(partial ModelReply) {
			onProgress(isPrimary, partial)
		}
	}

	if runMode == ModeArena {
		var (
			replyA ModelReply
			replyB ModelReply
			wg     sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			replyA = p.invokeModel(ctx, endpoint, apiKey, st, st.ModelA, true, prompt, wrapProgress(true))
		}()
		go func() {
			defer wg.Done()
			replyB = p.invokeModel(ctx, endpoint, apiKey, st, st.ModelB, false, prompt, wrapProgress(false))
		}()
		wg.Wait()
		turn.ReplyA = &replyA
		turn.ReplyB = &replyB
	} else {
		replyA := p.invokeModel(ctx, endpoint, apiKey, st, st.ModelA, true, prompt, wrapProgress(true))
		turn.ReplyA = &replyA
	}

	insp := &IRInspection{
		TurnID:     turnID,
		Mode:       runMode,
		Endpoint:   endpoint,
		ModelA:     st.ModelA,
		CapturedAt: now,
	}
	if turn.ReplyA != nil {
		insp.CanonicalIRRequestAJSON = turn.ReplyA.IRRequestJSON
		insp.WireRequestAJSON = turn.ReplyA.RawRequestJSON
		insp.WireResponseAJSON = turn.ReplyA.RawResponseJSON
		insp.CanonicalIREventsAJSON = turn.ReplyA.IREventsJSON
	}
	if turn.ReplyB != nil {
		insp.ModelB = st.ModelB
		insp.WireRequestBJSON = turn.ReplyB.RawRequestJSON
		insp.WireResponseBJSON = turn.ReplyB.RawResponseJSON
		insp.CanonicalIREventsBJSON = turn.ReplyB.IREventsJSON
	}
	return turn, insp
}

type openAIChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIChatRequest struct {
	Model       string              `json:"model"`
	Messages    []openAIChatMessage `json:"messages"`
	Temperature *float64            `json:"temperature,omitempty"`
	MaxTokens   *int                `json:"max_tokens,omitempty"`
	Stream      bool                `json:"stream"`
}

type openAIChatResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content,omitempty"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
		TotalTokens      int64 `json:"total_tokens"`
	} `json:"usage,omitempty"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error,omitempty"`
}

func (p *PlaygroundPlugin) invokeModel(
	ctx context.Context,
	endpoint string,
	apiKey string,
	st SessionState,
	model string,
	isPrimary bool,
	prompt string,
	onProgress func(ModelReply),
) ModelReply {
	msgs := buildConversationMessages(st, isPrimary, prompt)
	temp := clampTemperature(st.Temperature)
	wireReq := openAIChatRequest{
		Model:       model,
		Messages:    msgs,
		Temperature: &temp,
		Stream:      st.StreamEnabled,
	}
	if st.MaxTokens > 0 {
		mt := st.MaxTokens
		wireReq.MaxTokens = &mt
	}
	wireReqBytes, _ := json.MarshalIndent(wireReq, "", "  ")
	irReq := buildCanonicalIRRequest(st, model, msgs)
	irReqBytes, _ := json.MarshalIndent(irReq, "", "  ")

	reply := ModelReply{
		Model:          model,
		RawRequestJSON: string(wireReqBytes),
		IRRequestJSON:  string(irReqBytes),
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(wireReqBytes))
	if err != nil {
		reply.Error = fmt.Sprintf("构造请求失败: %v", err)
		reply.FinishReason = string(sidecar.FinishError)
		reply.IREventsJSON = marshalIREventsJSON(buildErrorIREvents(model, "request_build_error", reply.Error))
		return reply
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if strings.TrimSpace(apiKey) != "" {
		httpReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}

	start := time.Now()
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		reply.LatencyMs = maxInt64(1, time.Since(start).Milliseconds())
		reply.TTFTMs = reply.LatencyMs
		reply.Error = fmt.Sprintf("请求失败: %v", err)
		reply.FinishReason = string(sidecar.FinishError)
		reply.IREventsJSON = marshalIREventsJSON(buildErrorIREvents(model, "network_error", reply.Error))
		return reply
	}
	defer resp.Body.Close()

	reply.StatusCode = resp.StatusCode
	ct := strings.ToLower(resp.Header.Get("Content-Type"))

	if strings.Contains(ct, "text/event-stream") && resp.StatusCode < 400 {
		p.readSSEReply(resp.Body, start, &reply, onProgress)
	} else {
		ttftMeasured := false
		var buf bytes.Buffer
		tmp := make([]byte, 4096)
		limited := io.LimitReader(resp.Body, maxResponseBytes)
		for {
			n, rErr := limited.Read(tmp)
			if n > 0 {
				if !ttftMeasured {
					reply.TTFTMs = maxInt64(1, time.Since(start).Milliseconds())
					ttftMeasured = true
				}
				buf.Write(tmp[:n])
			}
			if rErr == io.EOF {
				break
			}
			if rErr != nil {
				reply.Error = fmt.Sprintf("读取响应失败: %v", rErr)
				break
			}
		}
		reply.LatencyMs = maxInt64(1, time.Since(start).Milliseconds())
		if !ttftMeasured {
			reply.TTFTMs = reply.LatencyMs
		}
		rawBytes := buf.Bytes()
		reply.RawResponseJSON = prettyJSONOrRaw(rawBytes)

		if resp.StatusCode >= 400 {
			reply.Error = extractErrorMessage(resp.StatusCode, rawBytes)
			reply.FinishReason = string(sidecar.FinishError)
			reply.IREventsJSON = marshalIREventsJSON(buildErrorIREvents(model, fmt.Sprintf("http_%d", resp.StatusCode), reply.Error))
			return reply
		}

		var parsed openAIChatResponse
		if err := json.Unmarshal(rawBytes, &parsed); err != nil {
			reply.Error = fmt.Sprintf("解析响应失败: %v", err)
			reply.FinishReason = string(sidecar.FinishError)
			reply.IREventsJSON = marshalIREventsJSON(buildErrorIREvents(model, "decode_error", reply.Error))
			return reply
		}
		if parsed.Error != nil && parsed.Error.Message != "" {
			reply.Error = parsed.Error.Message
			reply.FinishReason = string(sidecar.FinishError)
			reply.IREventsJSON = marshalIREventsJSON(buildErrorIREvents(model, "upstream_error", reply.Error))
			return reply
		}
		if parsed.Model != "" {
			reply.Model = parsed.Model
		}
		if len(parsed.Choices) > 0 {
			ch := parsed.Choices[0]
			reply.Content = ch.Message.Content
			reply.Reasoning = strings.TrimSpace(ch.Message.ReasoningContent)
			if reply.Reasoning != "" && strings.TrimSpace(reply.Content) == "" {
				reply.Content = reply.Reasoning
				reply.Reasoning = ""
			}
			reply.FinishReason = normalizeFinishReason(ch.FinishReason)
		} else {
			reply.FinishReason = string(sidecar.FinishStop)
		}
		if parsed.Usage != nil {
			reply.PromptTokens = parsed.Usage.PromptTokens
			reply.CompletionTokens = parsed.Usage.CompletionTokens
			reply.TotalTokens = parsed.Usage.TotalTokens
			if reply.TotalTokens == 0 {
				reply.TotalTokens = reply.PromptTokens + reply.CompletionTokens
			}
		}
		reply.IREventsJSON = marshalIREventsJSON(buildSuccessIREvents(parsed.ID, reply))
	}

	return reply
}

func (p *PlaygroundPlugin) readSSEReply(body io.Reader, start time.Time, reply *ModelReply, onProgress func(ModelReply)) {
	scanner := bufio.NewScanner(io.LimitReader(body, maxResponseBytes))
	scanner.Buffer(make([]byte, 0, 64*1024), maxResponseBytes)

	var (
		contentBuf   strings.Builder
		reasoningBuf strings.Builder
		rawChunks    []json.RawMessage
		respID       string
		ttftSet      bool
		lastEmit     time.Time
	)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		rawChunks = append(rawChunks, json.RawMessage(payload))

		var chunk struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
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
				TotalTokens      int64 `json:"total_tokens"`
			} `json:"usage,omitempty"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error,omitempty"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if chunk.Error != nil && strings.TrimSpace(chunk.Error.Message) != "" {
			reply.Error = strings.TrimSpace(chunk.Error.Message)
		}
		if chunk.ID != "" && respID == "" {
			respID = chunk.ID
		}
		if chunk.Model != "" {
			reply.Model = chunk.Model
		}
		if len(chunk.Choices) > 0 {
			emittedDelta := false
			if rc := chunk.Choices[0].Delta.ReasoningContent; rc != "" {
				if !ttftSet {
					reply.TTFTMs = maxInt64(1, time.Since(start).Milliseconds())
					ttftSet = true
				}
				reasoningBuf.WriteString(rc)
				emittedDelta = true
			}
			if delta := chunk.Choices[0].Delta.Content; delta != "" {
				if !ttftSet {
					reply.TTFTMs = maxInt64(1, time.Since(start).Milliseconds())
					ttftSet = true
				}
				contentBuf.WriteString(delta)
				emittedDelta = true
			}
			if chunk.Choices[0].FinishReason != "" {
				reply.FinishReason = normalizeFinishReason(chunk.Choices[0].FinishReason)
			}
			if emittedDelta && onProgress != nil && (lastEmit.IsZero() || time.Since(lastEmit) >= 90*time.Millisecond) {
				lastEmit = time.Now()
				partial := *reply
				partial.Streaming = true
				partial.LatencyMs = maxInt64(1, time.Since(start).Milliseconds())
				partial.Content = contentBuf.String()
				partial.Reasoning = strings.TrimSpace(reasoningBuf.String())
				onProgress(partial)
			}
		}
		if chunk.Usage != nil {
			reply.PromptTokens = chunk.Usage.PromptTokens
			reply.CompletionTokens = chunk.Usage.CompletionTokens
			reply.TotalTokens = chunk.Usage.TotalTokens
			if reply.TotalTokens == 0 {
				reply.TotalTokens = reply.PromptTokens + reply.CompletionTokens
			}
		}
	}
	reply.LatencyMs = maxInt64(1, time.Since(start).Milliseconds())
	if !ttftSet {
		reply.TTFTMs = reply.LatencyMs
	}
	reply.Content = contentBuf.String()
	reply.Reasoning = strings.TrimSpace(reasoningBuf.String())
	if reply.Reasoning != "" && strings.TrimSpace(reply.Content) == "" {
		reply.Content = reply.Reasoning
		reply.Reasoning = ""
	}
	if reply.Error != "" {
		reply.FinishReason = string(sidecar.FinishError)
	} else if reply.FinishReason == "" {
		reply.FinishReason = string(sidecar.FinishStop)
	}
	if b, err := json.MarshalIndent(rawChunks, "", "  "); err == nil {
		reply.RawResponseJSON = string(b)
	}
	if reply.Error != "" {
		reply.IREventsJSON = marshalIREventsJSON(buildErrorIREvents(reply.Model, "stream_error", reply.Error))
		return
	}
	reply.IREventsJSON = marshalIREventsJSON(buildSuccessIREvents(respID, *reply))
}

// --- Pure Meso SDUI Tree Builders ---

func (p *PlaygroundPlugin) buildChatPage() sdui.UINode {
	st, apiKey := p.snapshotAll()
	p.mu.RLock()
	expMode := p.exportMode
	p.mu.RUnlock()

	labels := []string{LabelModeSingle, LabelModeArena, LabelModeIR}
	modeIdx := modeIndex(st.Mode)
	hasKey := strings.TrimSpace(apiKey) != ""
	showSettings := st.SettingsExpanded || !hasKey || st.ModelsSyncErr != ""

	syncLabel, syncTone := modelSyncBadge(st, hasKey)
	toggleSettingsLabel := "连接与参数 ▾"
	if showSettings {
		toggleSettingsLabel = "收起配置 ▴"
	}

	// Row 1: Mode switcher + compact live metrics pills + prominent top-bar Clear Session & Settings toggle.
	generating := p.isGenerating()
	headerNodes := []sdui.UINode{
		sdui.Segmented("playground_mode", labels, labels[modeIdx]).
			WithProp("value", modeIdx).
			WithAction("switch_mode").
			WithID("pg-mode-segmented"),
		sdui.Spacer(0),
		sdui.StatusPill(syncLabel, syncTone).WithID("pg-models-status-pill"),
		buildTurnCountPill(st, generating),
	}
	if metricsSummary := buildCompactMetricsSummary(st); metricsSummary != "" {
		headerNodes = append(headerNodes, sdui.StatusPill(metricsSummary, sdui.ToneSuccess).WithID("pg-compact-metrics-pill"))
	}
	headerNodes = append(headerNodes,
		sdui.Button("清空会话", "clear_session", sdui.ToneDanger).WithID("pg-clear-btn"),
		sdui.Button(toggleSettingsLabel, "toggle_settings", sdui.ToneNeutral).WithID("pg-toggle-settings-btn"),
	)
	headerRow := sdui.Row(headerNodes...).WithID("pg-header-row").WithProp("justify", "between").WithProp("wrap", true).WithProp("gap", 6)

	// Row 2: Model selectors + quick debug bar (Retry / Undo / Stateless / Sort Order / Reasoning / Export).
	var modelControlNode sdui.UINode
	if st.Mode == ModeArena || st.Mode == ModeIR {
		pickerGrid := sdui.Grid(2,
			sdui.Select("model_a", st.AvailableModels, st.ModelA).
				WithProp("value", st.ModelA).
				WithProp("label", "主模型 A").
				WithProp("full_width", true).
				WithProp("min_menu_width", 240).
				WithAction("select_models").
				WithID("pg-select-model-a"),
			sdui.Select("model_b", st.AvailableModels, st.ModelB).
				WithProp("value", st.ModelB).
				WithProp("label", "对比模型 B").
				WithProp("full_width", true).
				WithProp("min_menu_width", 240).
				WithAction("select_models").
				WithID("pg-select-model-b"),
		).WithID("pg-model-pickers-row")
		modelControlNode = sdui.Row(
			sdui.Column(pickerGrid).WithProp("grow", true),
			sdui.Button("互换 A/B", "swap_models", sdui.ToneNeutral).WithID("pg-swap-models-btn"),
			sdui.Button("刷新模型", "refresh_models", sdui.ToneNeutral).WithID("pg-refresh-models-btn"),
		).WithProp("gap", 6)
	} else {
		modelControlNode = sdui.Row(
			sdui.Select("model_a", st.AvailableModels, st.ModelA).
				WithProp("value", st.ModelA).
				WithProp("label", "主模型 A").
				WithProp("grow", true).
				WithProp("full_width", true).
				WithProp("min_menu_width", 260).
				WithAction("select_models").
				WithID("pg-select-model-a"),
			sdui.Button("刷新模型", "refresh_models", sdui.ToneNeutral).WithID("pg-refresh-models-btn"),
		).WithID("pg-model-pickers-row").WithProp("gap", 8)
	}

	ctxBtnLabel := "上下文：多轮"
	ctxBtnTone := sdui.ToneNeutral
	if st.StatelessMode {
		ctxBtnLabel = "上下文：单轮无状态"
		ctxBtnTone = sdui.ToneAccent
	}
	sortBtnLabel := "顺序：正序"
	if st.NewestFirst {
		sortBtnLabel = "顺序：最新置顶"
	}
	reasonBtnLabel := "思考：展开"
	if st.HideReasoning {
		reasonBtnLabel = "思考：已折叠"
	}

	quickDebugRow := sdui.Row(
		sdui.Button("重试上轮", "retry_last_turn", sdui.ToneNeutral).WithID("pg-retry-btn"),
		sdui.Button("撤销上轮", "undo_last_turn", sdui.ToneNeutral).WithID("pg-undo-btn"),
		sdui.Button(ctxBtnLabel, "toggle_stateless", ctxBtnTone).WithID("pg-stateless-btn"),
		sdui.Button(sortBtnLabel, "toggle_sort_order", sdui.ToneNeutral).WithID("pg-sort-btn"),
		sdui.Button(reasonBtnLabel, "toggle_reasoning", sdui.ToneNeutral).WithID("pg-reasoning-btn"),
		sdui.Spacer(0),
		sdui.Button("导出 Markdown", "export_markdown", sdui.ToneNeutral).WithID("pg-export-md-btn"),
		sdui.Button("复制 cURL", "export_curl", sdui.ToneNeutral).WithID("pg-export-curl-btn"),
	).WithID("pg-quick-debug-row").WithProp("wrap", true).WithProp("gap", 6)

	toolbarChildren := []sdui.UINode{
		headerRow,
		sdui.Divider(),
		modelControlNode,
		quickDebugRow,
	}

	// Collapsible Connection & Inference Parameters drawer.
	if showSettings {
		secretNode := sdui.SecretInput("api_key", "输入 mt_sk_... 密钥，保存后自动拉取可用模型").
			WithProp("label", "网关 API Key").
			WithProp("grow", true).
			WithID("pg-api-key-input")
		if apiKey != "" {
			secretNode = secretNode.WithProp("value", apiKey)
		}

		connGrid := sdui.Grid(2,
			sdui.Input("gateway_base_url", DefaultGatewayBaseURL, st.GatewayBaseURL).
				WithProp("label", "网关 Base URL").
				WithProp("grow", true).
				WithID("pg-gateway-url-input"),
			secretNode,
		).WithID("pg-endpoint-config-row")

		connHintNode := sdui.Text(modelSourceSummary(st, hasKey)).WithProp("muted", true).WithProp("size", 11.5)
		if st.ModelsSyncErr != "" {
			connHintNode = sdui.Text("模型拉取异常：" + st.ModelsSyncErr).WithTone(sdui.ToneDanger).WithProp("size", 11.5)
		}

		connActionRow := sdui.Row(
			sdui.Column(connHintNode).WithProp("grow", true),
			sdui.Button("刷新模型", "refresh_models", sdui.ToneNeutral).WithID("pg-conn-refresh-btn"),
			sdui.Button("保存并刷新模型", "save_config", sdui.ToneAccent).WithID("pg-save-config-btn"),
		).WithID("pg-endpoint-actions-row").WithProp("gap", 8)

		sysPromptNode := sdui.Input("system_prompt", "可选：为当前会话设定角色或输出规范，例如「请使用简洁中文回复」...", st.SystemPrompt).
			WithProp("label", "系统提示词 (System Prompt)").
			WithID("pg-system-prompt-input")

		maxTokStr := ""
		if st.MaxTokens > 0 {
			maxTokStr = strconv.Itoa(st.MaxTokens)
		}
		winStr := ""
		if st.HistoryWindow > 0 {
			winStr = strconv.Itoa(st.HistoryWindow)
		}

		paramsGrid := sdui.Grid(2,
			sliderNode("pg-temp-slider", "temperature", "采样温度 (Temperature)", 0.0, 2.0, 0.1, clampTemperature(st.Temperature)),
			sdui.SettingRow("流式传输 (SSE)", "实时流式接收并测量首字延迟 TTFT",
				sdui.Switch("stream_enabled", st.StreamEnabled).WithAction("toggle_stream").WithID("pg-stream-switch"),
			),
		).WithID("pg-params-grid")

		limitsGrid := sdui.Grid(2,
			sdui.Input("max_tokens", "0 或留空为模型默认上限（如 2048）", maxTokStr).
				WithProp("label", "最大输出 Token (max_tokens)").
				WithProp("grow", true).
				WithID("pg-max-tokens-input"),
			sdui.Input("history_window", "0 或留空为携带全部历史（如 6）", winStr).
				WithProp("label", "多轮保留窗口（最近 N 轮）").
				WithProp("grow", true).
				WithID("pg-history-window-input"),
		).WithID("pg-limits-grid")

		toolbarChildren = append(toolbarChildren,
			sdui.Divider(),
			connGrid,
			connActionRow,
			sdui.Divider(),
			sysPromptNode,
			paramsGrid,
			limitsGrid,
		)
	}

	toolbarCard := sdui.MesoCard("", toolbarChildren...).
		WithID("pg-toolbar-card")

	liveRegion := p.buildLiveRegion(st, hasKey)

	composerCard := sdui.MesoCard("",
		sdui.Input("prompt", "输入对话提示词（消息区独立滚动，输入框常驻本屏底部）...", "").
			WithProp("multiline", true).
			WithProp("height", 74).
			WithAction("send_prompt").
			WithID("pg-prompt-input"),
		p.buildComposerActions(st, generating),
	).WithID("pg-composer-card")

	pageNodes := []sdui.UINode{toolbarCard}
	if expMode != "" {
		pageNodes = append(pageNodes, buildExportDrawer(st, expMode))
	}
	pageNodes = append(pageNodes, liveRegion, composerCard)
	return sdui.Column(pageNodes...).WithID("pg-chat-root").WithProp("gap", 10)
}

func buildTurnCountPill(st SessionState, generating bool) sdui.UINode {
	lbl := fmt.Sprintf("%d 轮会话", len(st.Turns))
	if generating {
		lbl = fmt.Sprintf("%d 轮会话 · 生成中", len(st.Turns))
	}
	return sdui.StatusPill(lbl, sdui.ToneAccent).WithID("pg-turn-count-pill")
}

func buildCompactMetricsSummary(st SessionState) string {
	if len(st.Turns) == 0 {
		return ""
	}
	var totalTTFT, ttftSamples, totalTokens int64
	for _, t := range st.Turns {
		for _, r := range []*ModelReply{t.ReplyA, t.ReplyB} {
			if r == nil || r.Error != "" {
				continue
			}
			if r.TTFTMs > 0 {
				totalTTFT += r.TTFTMs
				ttftSamples++
			}
			totalTokens += r.TotalTokens
		}
	}
	parts := make([]string, 0, 2)
	if ttftSamples > 0 {
		parts = append(parts, "TTFT "+sdui.FormatDurationIntMs(totalTTFT/ttftSamples))
	}
	if totalTokens > 0 {
		parts = append(parts, fmt.Sprintf("%d tok", totalTokens))
	}
	return strings.Join(parts, " · ")
}

func buildExportDrawer(st SessionState, mode string) sdui.UINode {
	title := "导出会话 Markdown（支持 Cmd+A 全选复制）"
	lang := "md"
	content := renderSessionMarkdown(st)
	if mode == "curl" {
		title = "等价 cURL 调试命令（支持 Cmd+A 全选复制）"
		lang = "bash"
		content = renderPlaygroundCurl(st)
	}
	sum := sha256.Sum256([]byte(mode + "\x00" + content))
	edKey := "pg-export-ed-" + hex.EncodeToString(sum[:4])
	return sdui.MesoCard(title,
		sdui.Row(
			sdui.Badge("只读高亮代码框", sdui.ToneAccent),
			sdui.Spacer(0),
			sdui.Button("收起", "close_export", sdui.ToneNeutral).WithID("pg-export-close-btn"),
		),
		codeEditorNode(edKey, edKey, content, lang, 195),
	).WithID("pg-export-drawer").WithProp("variant", "elevated")
}

func renderSessionMarkdown(st SessionState) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# myToken Playground 对话记录 (%s)\n\n", st.ModelA)
	if strings.TrimSpace(st.SystemPrompt) != "" {
		fmt.Fprintf(&sb, "> **System Prompt**: %s\n\n", strings.TrimSpace(st.SystemPrompt))
	}
	if len(st.Turns) == 0 {
		sb.WriteString("_(当前会话暂无对话回合)_\n")
		return sb.String()
	}
	for i, t := range st.Turns {
		fmt.Fprintf(&sb, "## 回合 #%d (%s)\n\n**User:**\n\n%s\n\n", i+1, t.CreatedAt.Local().Format("15:04:05"), t.Prompt)
		if t.ReplyA != nil {
			fmt.Fprintf(&sb, "**%s** (TTFT %dms, %d tokens):\n\n%s\n\n", t.ReplyA.Model, t.ReplyA.TTFTMs, t.ReplyA.TotalTokens, t.ReplyA.Content)
		}
		if t.ReplyB != nil {
			fmt.Fprintf(&sb, "**%s** (TTFT %dms, %d tokens):\n\n%s\n\n", t.ReplyB.Model, t.ReplyB.TTFTMs, t.ReplyB.TotalTokens, t.ReplyB.Content)
		}
	}
	return sb.String()
}

func renderPlaygroundCurl(st SessionState) string {
	prompt := "你好，请介绍一下你自己"
	if len(st.Turns) > 0 {
		prompt = st.Turns[len(st.Turns)-1].Prompt
	}
	temp := clampTemperature(st.Temperature)
	msgs := make([]openAIChatMessage, 0, 2)
	if strings.TrimSpace(st.SystemPrompt) != "" {
		msgs = append(msgs, openAIChatMessage{Role: "system", Content: strings.TrimSpace(st.SystemPrompt)})
	}
	msgs = append(msgs, openAIChatMessage{Role: "user", Content: prompt})
	reqObj := openAIChatRequest{
		Model:       st.ModelA,
		Messages:    msgs,
		Temperature: &temp,
		Stream:      st.StreamEnabled,
	}
	if st.MaxTokens > 0 {
		mt := st.MaxTokens
		reqObj.MaxTokens = &mt
	}
	bodyBytes, _ := json.MarshalIndent(reqObj, "", "  ")
	return fmt.Sprintf("curl -X POST %q \\\n  -H \"Authorization: Bearer $MYTOKEN_API_KEY\" \\\n  -H \"Content-Type: application/json\" \\\n  -d '%s'",
		chatCompletionsEndpoint(st.GatewayBaseURL), string(bodyBytes))
}

func (p *PlaygroundPlugin) buildLiveRegion(st SessionState, hasKey bool) sdui.UINode {
	var bodyNode sdui.UINode
	switch st.Mode {
	case ModeArena:
		bodyNode = p.buildArenaView(st, hasKey)
	case ModeIR:
		bodyNode = p.buildIRInspectorView(st)
	default:
		bodyNode = p.buildSingleChatView(st, hasKey)
	}
	return sdui.Column(bodyNode).WithID("pg-live-region").WithProp("gap", 8)
}

func (p *PlaygroundPlugin) buildComposerActions(st SessionState, generating bool) sdui.UINode {
	if generating {
		return sdui.Row(
			sdui.Column(sdui.Text("模型正在生成回复，已实时连接流式输出...").WithTone(sdui.ToneAccent).WithProp("size", 11.5)).WithProp("grow", true),
			sdui.Button("停止生成", "stop_generation", sdui.ToneDanger).WithID("pg-stop-btn"),
		).WithID("pg-composer-actions").WithProp("gap", 8)
	}
	return sdui.Row(
		sdui.Column(sdui.Text(composerHint(st)).WithProp("muted", true).WithProp("size", 11.5)).WithProp("grow", true),
		sdui.Button("发送", "send_prompt", sdui.ToneAccent).WithID("pg-send-btn"),
	).WithID("pg-composer-actions").WithProp("gap", 8)
}

func (p *PlaygroundPlugin) buildSingleChatView(st SessionState, hasKey bool) sdui.UINode {
	if len(st.Turns) == 0 {
		emptyChildren := []sdui.UINode{}
		if !hasKey {
			emptyChildren = append(emptyChildren,
				sdui.Row(
					sdui.StatusPill("尚未配置 API Key", sdui.ToneWarning),
					sdui.Text("请先在上方填入网关 API Key 并点击「保存并刷新模型」，系统将自动拉取该密钥对应的实时模型列表。").WithProp("muted", true),
				).WithProp("wrap", true),
			)
		} else {
			emptyChildren = append(emptyChildren,
				sdui.Text(fmt.Sprintf("已就绪 · 当前主模型为 %s。点击下方快捷测试提示词，或在底部输入任意问题开始调试。", st.ModelA)).WithProp("muted", true),
			)
		}
		emptyChildren = append(emptyChildren,
			sdui.Divider(),
			sdui.Row(
				sdui.Text("快捷体验：").WithProp("muted", true).WithProp("size", 11.5),
				sdui.Button(quickPromptPresets["quick_prompt_1"].Label, "quick_prompt_1", sdui.ToneNeutral).WithID("pg-quick-1"),
				sdui.Button(quickPromptPresets["quick_prompt_2"].Label, "quick_prompt_2", sdui.ToneNeutral).WithID("pg-quick-2"),
				sdui.Button(quickPromptPresets["quick_prompt_3"].Label, "quick_prompt_3", sdui.ToneNeutral).WithID("pg-quick-3"),
			).WithProp("wrap", true),
		)
		return sdui.MesoCard("单模型对话", emptyChildren...).
			WithID("pg-single-empty-card").
			WithProp("badge", st.ModelA)
	}

	start := 0
	if len(st.Turns) > maxDisplayedTurns {
		start = len(st.Turns) - maxDisplayedTurns
	}

	indices := make([]int, 0, len(st.Turns)-start)
	if st.NewestFirst {
		for i := len(st.Turns) - 1; i >= start; i-- {
			indices = append(indices, i)
		}
	} else {
		for i := start; i < len(st.Turns); i++ {
			indices = append(indices, i)
		}
	}

	children := make([]sdui.UINode, 0, len(indices))
	for _, i := range indices {
		turn := st.Turns[i]
		turnChildren := []sdui.UINode{
			sdui.Row(
				sdui.Badge("我", sdui.ToneAccent),
				sdui.Column(sdui.Text(turn.Prompt)).WithProp("grow", true),
			).WithID("pg-turn-user-" + turn.TurnID).WithProp("align", "start"),
		}
		if turn.ReplyA != nil {
			turnChildren = append(turnChildren, buildReplyCard("pg-reply-a-"+turn.TurnID, "主模型回复", turn.ReplyA, false, st.HideReasoning))
		}
		turnBadge := turn.CreatedAt.Local().Format("15:04:05")
		if i == len(st.Turns)-1 {
			turnBadge = "最新 · " + turnBadge
		}
		children = append(children, sdui.MesoCard(
			fmt.Sprintf("回合 #%d", i+1),
			turnChildren...,
		).WithID("pg-turn-card-"+turn.TurnID).WithProp("badge", turnBadge))
	}

	// Independent bounded scroll container so long conversations NEVER push the composer off-screen.
	return sdui.UINode{
		ID:   "pg-single-history",
		Kind: sdui.NodeScroll,
		Props: map[string]any{
			"height":  430,
			"gap":     10,
			"padding": 2,
		},
		Children: children,
	}
}

func (p *PlaygroundPlugin) buildArenaView(st SessionState, hasKey bool) sdui.UINode {
	var latest *ChatTurn
	for i := len(st.Turns) - 1; i >= 0; i-- {
		if st.Turns[i].ReplyA != nil || st.Turns[i].ReplyB != nil {
			latest = &st.Turns[i]
			break
		}
	}

	if latest == nil {
		leftEmpty := sdui.MesoCard("模型 A · "+st.ModelA,
			sdui.StatusPill("待命", sdui.ToneAccent).WithID("pg-arena-a-status"),
			sdui.Markdown("_输入提示词后将与右侧模型并行发起请求，并实时对比 TTFT、总耗时、Token 消耗与回答质量。_"),
		).WithID("pg-arena-left-card")

		rightEmpty := sdui.MesoCard("模型 B · "+st.ModelB,
			sdui.StatusPill("待命", sdui.ToneNeutral).WithID("pg-arena-b-status"),
			sdui.Markdown("_右侧对比模型将在同一回合内并行调用，便于直观评估不同模型的输出风格与延迟差异。_"),
		).WithID("pg-arena-right-card")

		split := sdui.UINode{
			ID:      "pg-arena-split",
			Kind:    sdui.NodeSplitPane,
			BindKey: "arena_split_ratio",
			Props: map[string]any{
				"ratio":       50,
				"orientation": "horizontal",
				"height":      280,
			},
			Children: []sdui.UINode{leftEmpty, rightEmpty},
		}

		quickRow := sdui.Row(
			sdui.Text("一键发起双模型对比：").WithProp("muted", true).WithProp("size", 11.5),
			sdui.Button(quickPromptPresets["quick_prompt_1"].Label, "quick_prompt_1", sdui.ToneNeutral),
			sdui.Button(quickPromptPresets["quick_prompt_2"].Label, "quick_prompt_2", sdui.ToneNeutral),
			sdui.Button(quickPromptPresets["quick_prompt_3"].Label, "quick_prompt_3", sdui.ToneNeutral),
		).WithProp("wrap", true)

		if !hasKey {
			return sdui.Column(
				sdui.MesoCard("模型对比竞技场",
					sdui.Row(
						sdui.StatusPill("尚未配置 API Key", sdui.ToneWarning),
						sdui.Text("请先在上方填写 API Key 并刷新模型，再选择模型 A 与模型 B 进行并行对比。").WithProp("muted", true),
					).WithProp("wrap", true),
				),
				split,
			).WithID("pg-arena-container").WithProp("gap", 10)
		}
		return sdui.Column(split, sdui.MesoCard("", quickRow)).WithID("pg-arena-container").WithProp("gap", 10)
	}

	aFaster := latest.ReplyA != nil && latest.ReplyB != nil &&
		latest.ReplyA.Error == "" && latest.ReplyB.Error == "" &&
		latest.ReplyA.TTFTMs <= latest.ReplyB.TTFTMs
	bFaster := latest.ReplyA != nil && latest.ReplyB != nil &&
		latest.ReplyA.Error == "" && latest.ReplyB.Error == "" &&
		latest.ReplyB.TTFTMs < latest.ReplyA.TTFTMs

	leftPane := sdui.UINode{
		ID:   "pg-arena-left-scroll",
		Kind: sdui.NodeScroll,
		Props: map[string]any{
			"height":  370,
			"padding": 2,
		},
		Children: []sdui.UINode{buildReplyCard("pg-arena-left-card", "模型 A", latest.ReplyA, aFaster, st.HideReasoning)},
	}
	var rightCard sdui.UINode
	if latest.ReplyB != nil {
		rightCard = buildReplyCard("pg-arena-right-card", "模型 B", latest.ReplyB, bFaster, st.HideReasoning)
	} else {
		rightCard = sdui.MesoCard("模型 B · "+st.ModelB,
			sdui.StatusPill("未参与本回合", sdui.ToneNeutral),
			sdui.Markdown("_上一回合在单模型模式下运行；在竞技场模式下发送新提示词即可并行对比双模型。_"),
		).WithID("pg-arena-right-card")
	}
	rightPane := sdui.UINode{
		ID:   "pg-arena-right-scroll",
		Kind: sdui.NodeScroll,
		Props: map[string]any{
			"height":  370,
			"padding": 2,
		},
		Children: []sdui.UINode{rightCard},
	}

	split := sdui.UINode{
		ID:      "pg-arena-split",
		Kind:    sdui.NodeSplitPane,
		BindKey: "arena_split_ratio",
		Props: map[string]any{
			"ratio":       50,
			"orientation": "horizontal",
			"height":      380,
		},
		Children: []sdui.UINode{leftPane, rightPane},
	}

	promptBanner := sdui.MesoCard("当前对比提示词",
		sdui.Row(
			sdui.Column(sdui.Text(latest.Prompt)).WithProp("grow", true),
			sdui.Button("采纳 A 单聊", "adopt_model_a", sdui.ToneNeutral).WithID("pg-adopt-a-btn"),
			sdui.Button("采纳 B 单聊", "adopt_model_b", sdui.ToneNeutral).WithID("pg-adopt-b-btn"),
		).WithProp("gap", 8),
	).WithID("pg-arena-prompt-banner").WithProp("badge", latest.TurnID)

	return sdui.Column(promptBanner, split).WithID("pg-arena-container").WithProp("gap", 10)
}

func (p *PlaygroundPlugin) buildIRInspectorView(st SessionState) sdui.UINode {
	insp := st.LastInspection
	if insp == nil {
		return sdui.MesoCard("IR 报文透视",
			sdui.Text("暂无真实请求报文。请在单模型对话或竞技场中发送推理请求，此处将实时展示原始协议 JSON 与规范化 Canonical IR 事件帧。").WithProp("muted", true),
		).WithID("pg-ir-inspector-root")
	}

	metaCard := sdui.MesoCard("IR 转换元数据",
		sdui.KeyValueRow("回合 ID", insp.TurnID),
		sdui.KeyValueRow("调用模式", modeLabel(insp.Mode)),
		sdui.KeyValueRow("网关端点", insp.Endpoint),
		sdui.KeyValueRow("主模型 A", insp.ModelA),
	).WithID("pg-ir-meta-card").WithProp("badge", "IR v1")

	children := []sdui.UINode{
		metaCard,
		sdui.UINode{
			ID:   "pg-ir-req-split",
			Kind: sdui.NodeSplitPane,
			Props: map[string]any{
				"ratio":       50,
				"orientation": "horizontal",
				"height":      290,
			},
			Children: []sdui.UINode{
				sdui.MesoCard("规范化请求 · Canonical IRRequest (模型 A)",
					codeEditorNode("pg-ir-request-editor", "ir_request_a", insp.CanonicalIRRequestAJSON, "json", 220),
				),
				sdui.MesoCard("OpenAI 协议请求 JSON (模型 A)",
					codeEditorNode("pg-wire-request-editor", "wire_request_a", insp.WireRequestAJSON, "json", 220),
				),
			},
		},
		sdui.UINode{
			ID:   "pg-ir-resp-split",
			Kind: sdui.NodeSplitPane,
			Props: map[string]any{
				"ratio":       50,
				"orientation": "horizontal",
				"height":      290,
			},
			Children: []sdui.UINode{
				sdui.MesoCard("网关原始响应 JSON (模型 A)",
					codeEditorNode("pg-wire-response-editor", "wire_response_a", insp.WireResponseAJSON, "json", 220),
				),
				sdui.MesoCard("规范化事件帧 · Canonical IREvents (模型 A)",
					codeEditorNode("pg-ir-events-editor", "ir_events_a", insp.CanonicalIREventsAJSON, "json", 220),
				),
			},
		},
	}

	if insp.ModelB != "" && (insp.WireRequestBJSON != "" || insp.WireResponseBJSON != "") {
		children = append(children, sdui.UINode{
			ID:   "pg-ir-model-b-split",
			Kind: sdui.NodeSplitPane,
			Props: map[string]any{
				"ratio":       50,
				"orientation": "horizontal",
				"height":      270,
			},
			Children: []sdui.UINode{
				sdui.MesoCard("OpenAI 协议请求 JSON (模型 B · "+insp.ModelB+")",
					codeEditorNode("pg-wire-request-b-editor", "wire_request_b", insp.WireRequestBJSON, "json", 200),
				),
				sdui.MesoCard("网关原始响应 JSON (模型 B · "+insp.ModelB+")",
					codeEditorNode("pg-wire-response-b-editor", "wire_response_b", insp.WireResponseBJSON, "json", 200),
				),
			},
		})
	}

	return sdui.Column(children...).WithID("pg-ir-inspector-root").WithProp("gap", 10)
}

func buildReplyCard(id, prefix string, r *ModelReply, highlightFaster bool, hideReasoning bool) sdui.UINode {
	if r == nil {
		return sdui.MesoCard(prefix, sdui.Text("无响应数据").WithProp("muted", true)).WithID(id)
	}

	ttftTone := sdui.ToneAccent
	ttftLabel := "TTFT " + sdui.FormatDurationIntMs(r.TTFTMs)
	if highlightFaster {
		ttftTone = sdui.ToneSuccess
		ttftLabel = "⚡ TTFT " + sdui.FormatDurationIntMs(r.TTFTMs)
	}
	statusLabel := "完成"
	statusTone := sdui.ToneSuccess
	if r.Streaming {
		statusLabel = "生成中..."
		statusTone = sdui.ToneAccent
	} else if r.Error != "" {
		statusLabel = "错误"
		statusTone = sdui.ToneDanger
	} else if r.FinishReason == "cancelled" {
		statusLabel = "已停止"
		statusTone = sdui.ToneWarning
	} else if r.FinishReason != "" && r.FinishReason != string(sidecar.FinishStop) {
		statusLabel = r.FinishReason
		statusTone = sdui.ToneWarning
	}

	if r.Streaming && r.TTFTMs == 0 {
		ttftLabel = "等待首字..."
	}

	metricPills := []sdui.UINode{
		sdui.StatusPill(ttftLabel, ttftTone).WithID(id + "-ttft"),
		sdui.StatusPill(fmt.Sprintf("Tokens %d+%d=%d", r.PromptTokens, r.CompletionTokens, r.TotalTokens), sdui.ToneNeutral).WithID(id + "-tokens"),
		sdui.StatusPill(statusLabel, statusTone).WithID(id + "-status"),
	}
	reasonTrim := strings.TrimSpace(r.Reasoning)
	if hideReasoning && reasonTrim != "" {
		metricPills = append(metricPills, sdui.StatusPill(fmt.Sprintf("思考已折叠 (%d 字)", len([]rune(reasonTrim))), sdui.ToneNeutral))
	}
	metricsRow := sdui.Row(metricPills...).WithProp("wrap", true)

	mdContent := r.Content
	if r.Error != "" {
		mdContent = fmt.Sprintf("**调用失败**: `%s`", r.Error)
	} else if r.Streaming {
		if !hideReasoning && reasonTrim != "" && strings.TrimSpace(mdContent) != "" {
			mdContent = fmt.Sprintf("> **思考过程**\n>\n> %s\n\n---\n\n%s ▌",
				strings.ReplaceAll(reasonTrim, "\n", "\n> "),
				mdContent,
			)
		} else if strings.TrimSpace(mdContent) != "" {
			mdContent = mdContent + " ▌"
		} else if !hideReasoning && reasonTrim != "" {
			mdContent = fmt.Sprintf("> **正在思考...**\n>\n> %s ▌",
				strings.ReplaceAll(reasonTrim, "\n", "\n> "),
			)
		} else if hideReasoning && reasonTrim != "" {
			mdContent = fmt.Sprintf("_模型思考中（已折叠 %d 字）..._ ▌", len([]rune(reasonTrim)))
		} else {
			mdContent = "_正在连接网关并等待模型首字输出..._"
		}
	} else {
		if !hideReasoning && reasonTrim != "" {
			mdContent = fmt.Sprintf("> **思考过程**\n>\n> %s\n\n---\n\n%s",
				strings.ReplaceAll(reasonTrim, "\n", "\n> "),
				mdContent,
			)
		}
		if strings.TrimSpace(mdContent) == "" {
			mdContent = "_(空响应)_"
		}
	}

	badge := sdui.FormatDurationIntMs(r.LatencyMs)
	if r.Streaming && r.LatencyMs == 0 {
		badge = "请求中..."
	}
	card := sdui.MesoCard(fmt.Sprintf("%s · %s", prefix, r.Model),
		metricsRow,
		sdui.Markdown(mdContent).WithID(id+"-markdown"),
	).WithID(id).WithProp("badge", badge)
	if r.Streaming {
		card = card.WithTone(sdui.ToneAccent)
	} else if r.Error != "" {
		card = card.WithTone(sdui.ToneDanger)
	} else if highlightFaster {
		card = card.WithTone(sdui.ToneSuccess)
	}
	return card
}

func sliderNode(id, bindKey, label string, minVal, maxVal, step, value float64) sdui.UINode {
	return sdui.UINode{
		ID:      id,
		Kind:    sdui.NodeSlider,
		BindKey: bindKey,
		Props: map[string]any{
			"label": label,
			"min":   minVal,
			"max":   maxVal,
			"step":  step,
			"value": value,
		},
	}
}

func codeEditorNode(id, bindKey, code, language string, height float64) sdui.UINode {
	return sdui.UINode{
		ID:      id,
		Kind:    sdui.NodeCodeEditor,
		BindKey: bindKey,
		Props: map[string]any{
			"value":     code,
			"code":      code,
			"language":  language,
			"read_only": true,
			"height":    height,
		},
	}
}

// --- Canonical IR Helpers ---

func buildConversationMessages(st SessionState, isPrimary bool, prompt string) []openAIChatMessage {
	msgs := make([]openAIChatMessage, 0, len(st.Turns)*2+2)
	if strings.TrimSpace(st.SystemPrompt) != "" {
		msgs = append(msgs, openAIChatMessage{Role: "system", Content: strings.TrimSpace(st.SystemPrompt)})
	}
	if !st.StatelessMode {
		start := 0
		if st.HistoryWindow > 0 && len(st.Turns) > st.HistoryWindow {
			start = len(st.Turns) - st.HistoryWindow
		}
		for _, turn := range st.Turns[start:] {
			msgs = append(msgs, openAIChatMessage{Role: "user", Content: turn.Prompt})
			var rep *ModelReply
			if isPrimary {
				rep = turn.ReplyA
			} else {
				rep = turn.ReplyB
				if rep == nil {
					rep = turn.ReplyA
				}
			}
			if rep != nil && rep.Error == "" && rep.Content != "" {
				msgs = append(msgs, openAIChatMessage{Role: "assistant", Content: rep.Content})
			}
		}
	}
	msgs = append(msgs, openAIChatMessage{Role: "user", Content: prompt})
	return msgs
}

func buildCanonicalIRRequest(st SessionState, model string, msgs []openAIChatMessage) sidecar.IRRequest {
	irReq := sidecar.IRRequest{
		Origin:    "openai_chat",
		Model:     model,
		Stream:    st.StreamEnabled,
		SessionID: st.SessionID,
		Messages:  make([]sidecar.IRMessage, 0, len(msgs)),
	}
	for _, m := range msgs {
		if m.Role == "system" {
			irReq.System = append(irReq.System, sidecar.IRPart{Kind: sidecar.PartText, Text: m.Content})
			continue
		}
		irReq.Messages = append(irReq.Messages, sidecar.IRMessage{
			Role:  m.Role,
			Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: m.Content}},
		})
	}
	return irReq
}

func buildSuccessIREvents(responseID string, r ModelReply) []sidecar.IREvent {
	if responseID == "" {
		responseID = "resp-playground"
	}
	events := []sidecar.IREvent{
		{Kind: sidecar.EventResponseStart, ResponseID: responseID, Model: r.Model},
		{Kind: sidecar.EventPartStart, Index: 0, PartKind: sidecar.PartText},
		{Kind: sidecar.EventPartDelta, Index: 0, PartKind: sidecar.PartText, DeltaText: r.Content, Semantic: true},
		{Kind: sidecar.EventPartEnd, Index: 0, PartKind: sidecar.PartText, Part: &sidecar.IRPart{Kind: sidecar.PartText, Text: r.Content}},
		{Kind: sidecar.EventUsage, Usage: &sidecar.IRUsage{Input: r.PromptTokens, Output: r.CompletionTokens}},
		{Kind: sidecar.EventResponseEnd, Finish: sidecar.FinishReason(normalizeFinishReason(r.FinishReason)), Terminal: true},
	}
	return events
}

func buildErrorIREvents(model, code, msg string) []sidecar.IREvent {
	return []sidecar.IREvent{
		{Kind: sidecar.EventResponseStart, Model: model},
		{Kind: sidecar.EventError, ErrorCode: code, ErrorMsg: msg, Terminal: true},
	}
}

func marshalIREventsJSON(events []sidecar.IREvent) string {
	b, err := json.MarshalIndent(events, "", "  ")
	if err != nil {
		return "[]"
	}
	return string(b)
}

// --- KV Persistence & State Helpers ---

func (p *PlaygroundPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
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

func (p *PlaygroundPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollectionSessions, kvKeyActiveSession); err == nil && found && len(raw) > 0 {
		var saved SessionState
		if err := json.Unmarshal(raw, &saved); err == nil {
			p.mu.Lock()
			if normalizeBaseURL(saved.GatewayBaseURL) == "" {
				saved.GatewayBaseURL = p.state.GatewayBaseURL
			}
			if len(saved.AvailableModels) == 0 {
				saved.AvailableModels = append([]string(nil), p.state.AvailableModels...)
			}
			if saved.ModelsSource == "" {
				saved.ModelsSource = p.state.ModelsSource
			}
			if saved.ModelA == "" {
				saved.ModelA = p.state.ModelA
			}
			if saved.ModelB == "" {
				saved.ModelB = p.state.ModelB
			}
			if resolveMode(saved.Mode) == "" {
				saved.Mode = ModeSingle
			}
			if saved.SessionID == "" {
				saved.SessionID = "default"
			}
			// Upgrade legacy v0.1.0/v0.2.0 KV records that lacked temperature & stream defaults.
			if !saved.PrefsInitialized {
				if saved.Temperature <= 0 || saved.Temperature > 2.0 {
					saved.Temperature = DefaultTemperature
				}
				saved.StreamEnabled = true
				saved.PrefsInitialized = true
			} else if saved.Temperature < 0 || saved.Temperature > 2.0 {
				saved.Temperature = DefaultTemperature
			}
			if !saved.PrefsV2Init {
				saved.NewestFirst = true
				saved.PrefsV2Init = true
			}
			// Clear any stale in-flight streaming flags after an unexpected sidecar restart.
			for i := range saved.Turns {
				for _, r := range []*ModelReply{saved.Turns[i].ReplyA, saved.Turns[i].ReplyB} {
					if r != nil && r.Streaming {
						r.Streaming = false
						if strings.TrimSpace(r.Content) == "" && r.Error == "" {
							r.Error = "上次生成被中断"
						}
					}
				}
			}
			saved.AvailableModels = ensureModelInList(saved.AvailableModels, saved.ModelA)
			saved.AvailableModels = ensureModelInList(saved.AvailableModels, saved.ModelB)
			p.state = saved
			p.mu.Unlock()
		}
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollectionSessions, kvKeyCredentials); err == nil && found && len(raw) > 0 {
		var creds storedCredentials
		if err := json.Unmarshal(raw, &creds); err == nil && strings.TrimSpace(creds.APIKey) != "" {
			p.mu.Lock()
			if strings.TrimSpace(p.apiKey) == "" {
				p.apiKey = strings.TrimSpace(creds.APIKey)
			}
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.loaded = true
	p.mu.Unlock()
}

func (p *PlaygroundPlugin) persistState(ctx context.Context, host *sidecar.HostClient, st SessionState) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionSessions, kvKeyActiveSession, b, nil, 0)
	return err
}

func (p *PlaygroundPlugin) persistCredentials(ctx context.Context, host *sidecar.HostClient, apiKey string) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(storedCredentials{APIKey: strings.TrimSpace(apiKey)})
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionSessions, kvKeyCredentials, b, nil, 0)
	return err
}

func (p *PlaygroundPlugin) applyOptionalFormFieldsLocked(vals map[string]any) (keyChanged bool) {
	if vals == nil {
		return false
	}
	if gw := normalizeBaseURL(asString(vals["gateway_base_url"])); gw != "" {
		p.state.GatewayBaseURL = gw
	}
	if rawKey, exists := vals["api_key"]; exists {
		k := strings.TrimSpace(asString(rawKey))
		if k != p.apiKey {
			p.apiKey = k
			keyChanged = true
		}
	}
	if ma := strings.TrimSpace(asString(vals["model_a"])); ma != "" {
		p.state.ModelA = ma
		p.state.AvailableModels = ensureModelInList(p.state.AvailableModels, ma)
	}
	if mb := strings.TrimSpace(asString(vals["model_b"])); mb != "" {
		p.state.ModelB = mb
		p.state.AvailableModels = ensureModelInList(p.state.AvailableModels, mb)
	}
	if sys, exists := vals["system_prompt"]; exists {
		p.state.SystemPrompt = strings.TrimSpace(asString(sys))
	}
	if temp, ok := asFloat64(vals["temperature"]); ok {
		p.state.Temperature = clampTemperature(temp)
	}
	if st, ok := vals["stream_enabled"].(bool); ok {
		p.state.StreamEnabled = st
	}
	if rawMax, exists := vals["max_tokens"]; exists {
		if n, ok := asInt(rawMax); ok && n >= 0 {
			p.state.MaxTokens = n
		} else if strings.TrimSpace(asString(rawMax)) == "" {
			p.state.MaxTokens = 0
		}
	}
	if rawWin, exists := vals["history_window"]; exists {
		if n, ok := asInt(rawWin); ok && n >= 0 {
			p.state.HistoryWindow = n
		} else if strings.TrimSpace(asString(rawWin)) == "" {
			p.state.HistoryWindow = 0
		}
	}
	return keyChanged
}

func (p *PlaygroundPlugin) snapshotAll() (SessionState, string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return cloneState(p.state), p.apiKey
}

func cloneState(st SessionState) SessionState {
	cp := st
	cp.AvailableModels = append([]string(nil), st.AvailableModels...)
	cp.Turns = make([]ChatTurn, len(st.Turns))
	for i, t := range st.Turns {
		ct := t
		if t.ReplyA != nil {
			r := *t.ReplyA
			ct.ReplyA = &r
		}
		if t.ReplyB != nil {
			r := *t.ReplyB
			ct.ReplyB = &r
		}
		cp.Turns[i] = ct
	}
	if st.LastInspection != nil {
		insp := *st.LastInspection
		cp.LastInspection = &insp
	}
	return cp
}

// --- Pure Utility Helpers ---

func modelsEndpoint(baseURL string) string {
	base := normalizeBaseURL(baseURL)
	if base == "" {
		base = DefaultGatewayBaseURL
	}
	base = strings.TrimSuffix(base, "/chat/completions")
	if strings.HasSuffix(base, "/v1/models") {
		return base
	}
	if strings.HasSuffix(base, "/v1") {
		return base + "/models"
	}
	return base + "/v1/models"
}

func chatCompletionsEndpoint(baseURL string) string {
	base := normalizeBaseURL(baseURL)
	if base == "" {
		base = DefaultGatewayBaseURL
	}
	base = strings.TrimSuffix(base, "/models")
	if strings.HasSuffix(base, "/v1/chat/completions") {
		return base
	}
	if strings.HasSuffix(base, "/v1") {
		return base + "/chat/completions"
	}
	return base + "/v1/chat/completions"
}

func normalizeBaseURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func parseModelList(v any) []string {
	switch tv := v.(type) {
	case []string:
		var out []string
		for _, item := range tv {
			if s := strings.TrimSpace(item); s != "" {
				out = ensureModelInList(out, s)
			}
		}
		return out
	case []any:
		var out []string
		for _, item := range tv {
			if s := strings.TrimSpace(asString(item)); s != "" {
				out = ensureModelInList(out, s)
			}
		}
		return out
	case string:
		var out []string
		for _, part := range strings.Split(tv, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = ensureModelInList(out, s)
			}
		}
		return out
	}
	return nil
}

func ensureModelInList(list []string, model string) []string {
	m := strings.TrimSpace(model)
	if m == "" {
		return list
	}
	for _, existing := range list {
		if existing == m {
			return list
		}
	}
	return append(list, m)
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func pickDistinctModel(models []string, avoid string) string {
	for _, m := range models {
		if m != avoid {
			return m
		}
	}
	if len(models) > 0 {
		return models[0]
	}
	return avoid
}

func modelSyncBadge(st SessionState, hasKey bool) (string, sdui.Tone) {
	if st.ModelsSyncErr != "" {
		return "模型拉取失败", sdui.ToneDanger
	}
	if st.ModelsSource == modelsSourceLive {
		return fmt.Sprintf("已同步 %d 个模型", len(st.AvailableModels)), sdui.ToneSuccess
	}
	if !hasKey {
		return "待填写 Key", sdui.ToneWarning
	}
	return fmt.Sprintf("%d 个模型", len(st.AvailableModels)), sdui.ToneNeutral
}

func modelSourceSummary(st SessionState, hasKey bool) string {
	if st.ModelsSource == modelsSourceLive {
		ts := ""
		if st.ModelsSyncedAt != "" {
			ts = " · 更新于 " + st.ModelsSyncedAt
		}
		return fmt.Sprintf("已通过 %s 实时获取 %d 个可用模型%s", modelsEndpoint(st.GatewayBaseURL), len(st.AvailableModels), ts)
	}
	if !hasKey {
		return "请填写网关 API Key 并点击「保存并刷新模型」，系统将实时拉取该密钥对应的可用模型"
	}
	return fmt.Sprintf("点击「刷新模型」从 %s 拉取当前 API Key 的最新模型列表", modelsEndpoint(st.GatewayBaseURL))
}

func modeIndex(mode string) int {
	switch mode {
	case ModeArena:
		return 1
	case ModeIR:
		return 2
	default:
		return 0
	}
}

func modeLabel(mode string) string {
	switch mode {
	case ModeArena:
		return LabelModeArena
	case ModeIR:
		return LabelModeIR
	default:
		return LabelModeSingle
	}
}

func resolveMode(raw any) string {
	switch v := raw.(type) {
	case int:
		return modeFromIndex(v)
	case int64:
		return modeFromIndex(int(v))
	case float64:
		return modeFromIndex(int(v))
	case string:
		norm := strings.TrimSpace(v)
		switch strings.ToLower(norm) {
		case ModeSingle, "chat", "0":
			return ModeSingle
		case ModeArena, "compare", "1":
			return ModeArena
		case ModeIR, "inspector", "2":
			return ModeIR
		}
		switch norm {
		case LabelModeSingle:
			return ModeSingle
		case LabelModeArena:
			return ModeArena
		case LabelModeIR:
			return ModeIR
		}
	}
	return ""
}

func modeFromIndex(idx int) string {
	switch idx {
	case 0:
		return ModeSingle
	case 1:
		return ModeArena
	case 2:
		return ModeIR
	default:
		return ""
	}
}

func extractModeFromForm(vals map[string]any) string {
	if vals == nil {
		return ""
	}
	for _, key := range []string{"playground_mode_label", "playground_mode", "mode"} {
		if m := resolveMode(vals[key]); m != "" {
			return m
		}
	}
	return ""
}

func composerHint(st SessionState) string {
	streamTag := "非流式"
	if st.StreamEnabled {
		streamTag = "SSE 流式"
	}
	ctxTag := "多轮记忆"
	if st.StatelessMode {
		ctxTag = "单轮无状态"
	} else if st.HistoryWindow > 0 {
		ctxTag = fmt.Sprintf("近 %d 轮", st.HistoryWindow)
	}
	tempTag := fmt.Sprintf("Temp %.1f", clampTemperature(st.Temperature))
	if st.MaxTokens > 0 {
		tempTag += fmt.Sprintf(" · Max %d", st.MaxTokens)
	}
	switch st.Mode {
	case ModeArena:
		return fmt.Sprintf("竞技场 · %s vs %s · %s · %s · %s", st.ModelA, st.ModelB, ctxTag, tempTag, streamTag)
	case ModeIR:
		return fmt.Sprintf("IR 透视 · %s · %s · %s", st.ModelA, tempTag, streamTag)
	default:
		return fmt.Sprintf("单模型 · %s · %s · %s · %s", st.ModelA, ctxTag, tempTag, streamTag)
	}
}

func summarizeTurnToast(turn ChatTurn) (string, sdui.Tone) {
	if turn.Mode == ModeArena && turn.ReplyA != nil && turn.ReplyB != nil {
		if turn.ReplyA.Error != "" && turn.ReplyB.Error != "" {
			return "双模型对比请求均失败", sdui.ToneDanger
		}
		if turn.ReplyA.Error != "" || turn.ReplyB.Error != "" {
			return "竞技场对比完成（部分模型返回错误）", sdui.ToneWarning
		}
		return fmt.Sprintf("竞技场对比完成 · A %s / B %s", sdui.FormatDurationIntMs(turn.ReplyA.TTFTMs), sdui.FormatDurationIntMs(turn.ReplyB.TTFTMs)), sdui.ToneSuccess
	}
	if turn.ReplyA != nil && turn.ReplyA.Error != "" {
		return "模型调用失败: " + turn.ReplyA.Error, sdui.ToneDanger
	}
	if turn.ReplyA != nil {
		return fmt.Sprintf("回复完成 · TTFT %s · %d tokens", sdui.FormatDurationIntMs(turn.ReplyA.TTFTMs), turn.ReplyA.TotalTokens), sdui.ToneSuccess
	}
	return "已完成发送", sdui.ToneSuccess
}

func normalizeFinishReason(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "stop", "end_turn":
		return string(sidecar.FinishStop)
	case "length", "max_tokens":
		return string(sidecar.FinishLength)
	case "tool_calls", "function_call":
		return string(sidecar.FinishToolCalls)
	case "content_filter":
		return string(sidecar.FinishContentFilter)
	case "refusal":
		return string(sidecar.FinishRefusal)
	default:
		return raw
	}
}

func prettyJSONOrRaw(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var out bytes.Buffer
	if err := json.Indent(&out, trimmed, "", "  "); err == nil {
		return out.String()
	}
	return string(trimmed)
}

func extractErrorMessage(status int, raw []byte) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && strings.TrimSpace(parsed.Error.Message) != "" {
		return fmt.Sprintf("HTTP %d: %s", status, strings.TrimSpace(parsed.Error.Message))
	}
	txt := strings.TrimSpace(string(raw))
	if txt == "" {
		return fmt.Sprintf("HTTP %d", status)
	}
	return fmt.Sprintf("HTTP %d: %s", status, txt)
}

func clampTemperature(t float64) float64 {
	if math.IsNaN(t) || math.IsInf(t, 0) {
		return DefaultTemperature
	}
	if t < 0 {
		return 0
	}
	if t > 2.0 {
		return 2.0
	}
	return math.Round(t*10) / 10
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asFloat64(v any) (float64, bool) {
	switch tv := v.(type) {
	case float64:
		return tv, true
	case float32:
		return float64(tv), true
	case int:
		return float64(tv), true
	case int64:
		return float64(tv), true
	default:
		return 0, false
	}
}

func asInt(v any) (int, bool) {
	switch tv := v.(type) {
	case int:
		return tv, true
	case int64:
		return int(tv), true
	case float64:
		return int(tv), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(tv))
		return n, err == nil
	default:
		return 0, false
	}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
