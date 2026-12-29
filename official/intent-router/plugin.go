package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical manifest identifier for the AI Intent Router plugin.
	PluginID = "mytoken-intent-router"

	// SlotSchedulerDiagExtra is the host scheduler diagnostics slot for intent routing traces.
	SlotSchedulerDiagExtra sdui.SlotID = "scheduler.diag.extra"

	kvCollectionIntent = "intent_router"
	kvKeyConfig        = "config"
	kvKeyRoutes        = "routes"
	kvKeyTraces        = "traces"

	MaxTraceEntries = 100
	maxDedupReqIDs  = 256
)

// RouterConfig persists intent router trigger and classifier settings.
type RouterConfig struct {
	Enabled          bool   `json:"enabled"`
	TriggerModel     string `json:"trigger_model"`
	ClassifierURL    string `json:"classifier_url"`
	ClassifierModel  string `json:"classifier_model"`
	ClassifierAPIKey string `json:"classifier_api_key,omitempty"`
	TimeoutMs        int    `json:"timeout_ms"`
}

// DecisionTrace records one real intent routing decision in the bounded ring buffer.
type DecisionTrace struct {
	Timestamp     string `json:"timestamp"`
	RequestID     string `json:"request_id,omitempty"`
	SourceModel   string `json:"source_model"`
	Intent        string `json:"intent"`
	TargetModel   string `json:"target_model"`
	Method        string `json:"method"` // "llm" | "rules"
	LatencyMs     int64  `json:"latency_ms"`
	Reason        string `json:"reason"`
	PromptPreview string `json:"prompt_preview"`
}

// TraceStore persists real intent routing telemetry and bounded traces in plugin KV.
type TraceStore struct {
	TotalRouted    int64            `json:"total_routed"`
	LLMRouted      int64            `json:"llm_routed"`
	RulesRouted    int64            `json:"rules_routed"`
	TotalLatencyMs int64            `json:"total_latency_ms"`
	IntentCounts   map[string]int64 `json:"intent_counts"`
	Traces         []DecisionTrace  `json:"traces"`
}

type liveTestResult struct {
	Prompt      string
	Intent      string
	TargetModel string
	Method      string
	LatencyMs   int64
	Reason      string
}

// IntentRouterPlugin implements myToken's AI intent routing hook and Meso SDUI console/slot.
type IntentRouterPlugin struct {
	mu         sync.RWMutex
	cfg        RouterConfig
	routes     map[string]string
	store      TraceStore
	loaded     bool
	lastTest   *liveTestResult
	httpClient *http.Client

	dedupMu    sync.Mutex
	seenReqIDs map[string]struct{}
	seenOrder  []string
}

// NewIntentRouterPlugin constructs an IntentRouterPlugin with opt-in disabled default and zero fake traces.
func NewIntentRouterPlugin() *IntentRouterPlugin {
	return &IntentRouterPlugin{
		cfg:        defaultRouterConfig(),
		routes:     defaultIntentRoutes(),
		store:      defaultTraceStore(),
		httpClient: &http.Client{},
		seenReqIDs: make(map[string]struct{}),
	}
}

func defaultRouterConfig() RouterConfig {
	return RouterConfig{
		Enabled:         false,
		TriggerModel:    DefaultTriggerModel,
		ClassifierModel: DefaultClassifierModel,
		TimeoutMs:       DefaultTimeoutMs,
	}
}

func defaultIntentRoutes() map[string]string {
	return map[string]string{
		IntentCodingComplex: "claude-sonnet-4-6",
		IntentReasoning:     "o3",
		IntentQuickQA:       "gpt-4o-mini",
		IntentTranslation:   "gpt-4o-mini",
		IntentSummarization: "claude-haiku-4-5",
		IntentFallback:      "gpt-4o",
	}
}

func defaultTraceStore() TraceStore {
	return TraceStore{
		IntentCounts: make(map[string]int64),
		Traces:       []DecisionTrace{},
	}
}

// Handler wires IntentRouterPlugin into sidecar.Server.
func (p *IntentRouterPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Hook:   p,
		UI:     p,
		OnInit: p.OnInit,
		OnHealth: func(_ context.Context) error {
			return nil
		},
	}
}

// OnInit applies host config settings and hydrates persisted KV routes and traces.
func (p *IntentRouterPlugin) OnInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	next := defaultRouterConfig()
	if cfg != nil {
		if v, ok := cfg["enabled"].(bool); ok {
			next.Enabled = v
		}
		if s := strings.TrimSpace(asString(cfg["trigger_model"])); s != "" {
			next.TriggerModel = s
		}
		if s := strings.TrimSpace(asString(cfg["classifier_url"])); s != "" {
			next.ClassifierURL = s
		}
		if s := strings.TrimSpace(asString(cfg["classifier_model"])); s != "" {
			next.ClassifierModel = s
		}
		if s := strings.TrimSpace(asString(cfg["classifier_api_key"])); s != "" {
			next.ClassifierAPIKey = s
		}
		if ms := asInt(cfg["timeout_ms"]); ms > 0 {
			next.TimeoutMs = ms
		}
	}
	p.cfg = next
	p.routes = defaultIntentRoutes()
	p.store = defaultTraceStore()
	p.loaded = false
	p.mu.Unlock()

	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// Evaluate intercepts pre_route and on_ir_request stages to classify intent and rewrite MutatedReq.Model.
func (p *IntentRouterPlugin) Evaluate(ctx context.Context, stage sidecar.HookStage, req *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	if stage != sidecar.HookPreRoute && stage != sidecar.HookOnRequest {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	if req == nil {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	// Recursion guard 1: explicit internal classifier marker in meta.
	if meta != nil && isTruthy(meta["intent_classifier_internal"]) {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	cfg, routes := p.snapshotConfigAndRoutes()
	if !cfg.Enabled {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	trigger := strings.TrimSpace(cfg.TriggerModel)
	if trigger == "" {
		trigger = DefaultTriggerModel
	}

	// Recursion guard 2: never intercept requests targeting classifier_model when trigger_model == "*".
	if trigger == "*" && strings.TrimSpace(cfg.ClassifierModel) != "" &&
		strings.EqualFold(strings.TrimSpace(req.Model), strings.TrimSpace(cfg.ClassifierModel)) {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	if !MatchModelPattern(trigger, req.Model) {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	// Avoid duplicate routing when gateway calls both HookPreRoute and HookOnRequest for the same request_id.
	reqID := ""
	if meta != nil {
		reqID = strings.TrimSpace(asString(meta["request_id"]))
	}
	if reqID != "" && p.alreadyRouted(reqID) {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	input := ExtractClassifyInput(req)
	res := Classify(ctx, p.httpClient, ClassifierConfig{
		URL:       cfg.ClassifierURL,
		Model:     cfg.ClassifierModel,
		APIKey:    cfg.ClassifierAPIKey,
		TimeoutMs: cfg.TimeoutMs,
	}, input)

	target := resolveTargetModel(routes, res.Intent)
	if target == "" {
		target = req.Model
	}

	if reqID != "" {
		p.markRouted(reqID)
	}

	mut := cloneIRRequest(req)
	mut.Model = target

	trace := DecisionTrace{
		Timestamp:     time.Now().UTC().Format(time.RFC3339),
		RequestID:     reqID,
		SourceModel:   req.Model,
		Intent:        res.Intent,
		TargetModel:   target,
		Method:        res.Method,
		LatencyMs:     res.LatencyMs,
		Reason:        res.Reason,
		PromptPreview: truncateRunes(strings.ReplaceAll(input.Prompt, "\n", " "), 80),
	}
	p.appendTrace(ctx, host, trace)

	if host != nil {
		if res.FallbackFromLLM {
			_ = host.Log(ctx, "warn", fmt.Sprintf("intent-router llm fallback to rules intent=%s target=%s reason=%s", res.Intent, target, res.Reason))
		} else {
			_ = host.Log(ctx, "info", fmt.Sprintf("intent-router routed %s -> %s intent=%s method=%s latency=%dms", req.Model, target, res.Intent, res.Method, res.LatencyMs))
		}
	}

	return &sidecar.HookDecision{
		Allow:      true,
		MutatedReq: mut,
		Meta: map[string]any{
			"intent":              res.Intent,
			"intent_target_model": target,
			"intent_method":       res.Method,
			"intent_source_model": req.Model,
			"intent_latency_ms":   res.LatencyMs,
		},
	}, nil
}

// GetPatches declares no host UI patches (this plugin uses a dedicated page and scheduler.diag.extra slot).
func (p *IntentRouterPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return []sdui.UIPatch{}, nil
}

// RenderView renders either the full /ext/mytoken-intent-router/traces page or the scheduler.diag.extra slot.
func (p *IntentRouterPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	if req.Kind == "slot" || req.SlotID == SlotSchedulerDiagExtra || req.ViewID == "slot:"+string(SlotSchedulerDiagExtra) {
		root := p.buildDiagSlot()
		return sdui.Response(&root), nil
	}

	root := p.buildTracesPage()
	return sdui.Response(&root), nil
}

// HandleEvent processes SDUI configuration saves, route edits, live classifier tests, and trace clearing.
func (p *IntentRouterPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	action := strings.TrimSpace(ev.ActionID)
	switch action {
	case "toggle_enabled":
		p.mu.Lock()
		if v, ok := ev.FormValues["enabled"].(bool); ok {
			p.cfg.Enabled = v
		} else {
			p.cfg.Enabled = !p.cfg.Enabled
		}
		enabled := p.cfg.Enabled
		cfg := p.cfg
		p.mu.Unlock()
		if err := p.persistConfig(ctx, host, cfg); err != nil {
			return nil, err
		}
		root := p.buildTracesPage()
		if enabled {
			return sdui.Response(&root).WithToast("AI 意图智能路由已启用", sdui.ToneSuccess), nil
		}
		return sdui.Response(&root).WithToast("AI 意图智能路由已关闭", sdui.ToneWarning), nil

	case "save_config":
		p.mu.Lock()
		if v, ok := ev.FormValues["enabled"].(bool); ok {
			p.cfg.Enabled = v
		}
		if s := strings.TrimSpace(asString(ev.FormValues["trigger_model"])); s != "" {
			p.cfg.TriggerModel = s
		}
		if _, exists := ev.FormValues["classifier_url"]; exists {
			p.cfg.ClassifierURL = strings.TrimSpace(asString(ev.FormValues["classifier_url"]))
		}
		if s := strings.TrimSpace(asString(ev.FormValues["classifier_model"])); s != "" {
			p.cfg.ClassifierModel = s
		}
		if key := strings.TrimSpace(asString(ev.FormValues["classifier_api_key"])); key != "" {
			p.cfg.ClassifierAPIKey = key
		}
		if ms := asInt(ev.FormValues["timeout_ms"]); ms > 0 {
			p.cfg.TimeoutMs = ms
		}
		cfg := p.cfg
		p.mu.Unlock()
		if err := p.persistConfig(ctx, host, cfg); err != nil {
			return nil, err
		}
		root := p.buildTracesPage()
		return sdui.Response(&root).WithToast("意图路由基础配置已保存", sdui.ToneSuccess), nil

	case "save_routes":
		p.mu.Lock()
		if p.routes == nil {
			p.routes = defaultIntentRoutes()
		}
		for _, intent := range canonicalIntents {
			if raw, exists := ev.FormValues["route_"+intent]; exists {
				p.routes[intent] = strings.TrimSpace(asString(raw))
			} else if raw, exists := ev.FormValues[intent]; exists {
				p.routes[intent] = strings.TrimSpace(asString(raw))
			}
		}
		routes := cloneStringMap(p.routes)
		p.mu.Unlock()
		if err := p.persistRoutes(ctx, host, routes); err != nil {
			return nil, err
		}
		root := p.buildTracesPage()
		return sdui.Response(&root).WithToast("意图目标模型映射已保存", sdui.ToneSuccess), nil

	case "test_classify":
		prompt := strings.TrimSpace(firstNonEmpty(
			asString(ev.FormValues["test_prompt"]),
			asString(ev.FormValues["prompt"]),
		))
		if prompt == "" {
			root := p.buildTracesPage()
			return sdui.Response(&root).WithToast("请输入待测试的用户提示词", sdui.ToneWarning), nil
		}
		cfg, routes := p.snapshotConfigAndRoutes()
		res := Classify(ctx, p.httpClient, ClassifierConfig{
			URL:       cfg.ClassifierURL,
			Model:     cfg.ClassifierModel,
			APIKey:    cfg.ClassifierAPIKey,
			TimeoutMs: cfg.TimeoutMs,
		}, ClassifyInput{Prompt: prompt, MessageCount: 1, TotalChars: len([]rune(prompt))})
		target := resolveTargetModel(routes, res.Intent)

		p.mu.Lock()
		p.lastTest = &liveTestResult{
			Prompt:      prompt,
			Intent:      res.Intent,
			TargetModel: target,
			Method:      res.Method,
			LatencyMs:   res.LatencyMs,
			Reason:      res.Reason,
		}
		p.mu.Unlock()

		root := p.buildTracesPage()
		return sdui.Response(&root).WithToast(
			fmt.Sprintf("分类结果: %s -> %s (%s, %s)", res.Intent, firstNonEmpty(target, "—"), res.Method, sdui.FormatDurationIntMs(res.LatencyMs)),
			sdui.ToneSuccess,
		), nil

	case "clear_traces":
		p.mu.Lock()
		p.store = defaultTraceStore()
		st := cloneTraceStore(p.store)
		p.mu.Unlock()
		if err := p.persistTraces(ctx, host, st); err != nil {
			return nil, err
		}
		root := p.buildTracesPage()
		return sdui.Response(&root).WithToast("路由决策轨迹已清空", sdui.ToneNeutral), nil

	default:
		root := p.buildTracesPage()
		return sdui.Response(&root), nil
	}
}

func (p *IntentRouterPlugin) buildTracesPage() sdui.UINode {
	cfg, routes := p.snapshotConfigAndRoutes()
	st := p.snapshotTraceStore()

	p.mu.RLock()
	var testRes *liveTestResult
	if p.lastTest != nil {
		cp := *p.lastTest
		testRes = &cp
	}
	p.mu.RUnlock()

	avgLatency := "0ms"
	if st.TotalRouted > 0 {
		avgLatency = sdui.FormatDurationMs(float64(st.TotalLatencyMs) / float64(st.TotalRouted))
	}

	modeLabel := "规则快路径 (rules)"
	if strings.TrimSpace(cfg.ClassifierURL) != "" {
		modeLabel = "LLM 分类器 + 规则兜底"
	}

	kpiGrid := sdui.Grid(4,
		sdui.KpiMetric("累计意图路由", strconv.FormatInt(st.TotalRouted, 10), "实时请求模型改写次数", sdui.ToneAccent).WithID("ir-kpi-total"),
		sdui.KpiMetric("LLM / 规则分类", fmt.Sprintf("%d / %d", st.LLMRouted, st.RulesRouted), modeLabel, sdui.ToneSuccess).WithID("ir-kpi-method"),
		sdui.KpiMetric("触发模型", firstNonEmpty(cfg.TriggerModel, DefaultTriggerModel), "匹配后自动路由至目标模型", sdui.ToneNeutral).WithID("ir-kpi-trigger"),
		sdui.KpiMetric("平均分类耗时", avgLatency, fmt.Sprintf("超时上限 %s", sdui.FormatDurationIntMs(int64(cfg.TimeoutMs))), sdui.ToneNeutral).WithID("ir-kpi-latency"),
	).WithID("ir-kpi-grid")

	statusText := "已关闭 (Opt-in)"
	statusTone := sdui.ToneNeutral
	if cfg.Enabled {
		statusText = "运行中"
		statusTone = sdui.ToneSuccess
	}

	configCard := sdui.MesoCard("分类器与触发配置",
		sdui.SettingRow("启用意图智能路由", "默认关闭；开启后仅拦截匹配触发模型的请求，自动跳过分类器自身请求",
			sdui.Switch("enabled", cfg.Enabled).WithAction("toggle_enabled").WithID("ir-enable-switch"),
		),
		sdui.Divider(),
		sdui.SettingRow("触发路由模型", "仅当请求 model 匹配此虚拟模型（如 auto/intent）或 '*' 时触发分类改写",
			sdui.Input("trigger_model", DefaultTriggerModel, cfg.TriggerModel).WithProp("width", 260).WithID("ir-trigger-model-input"),
		),
		sdui.Divider(),
		sdui.SettingRow("LLM 分类器接口地址", "留空启用零延迟确定性规则分类；填写 OpenAI 兼容地址则优先调用 LLM 分类器",
			sdui.Input("classifier_url", "可选：https://api.openai.com/v1/chat/completions", cfg.ClassifierURL).WithProp("width", 360).WithID("ir-classifier-url-input"),
		),
		sdui.Divider(),
		sdui.SettingRow("分类器模型与超时 (ms)", "用于 LLM 分类的轻量模型及超时降级阈值",
			sdui.Row(
				sdui.Input("classifier_model", DefaultClassifierModel, cfg.ClassifierModel).WithProp("width", 180).WithID("ir-classifier-model-input"),
				sdui.Input("timeout_ms", "2500", strconv.Itoa(cfg.TimeoutMs)).WithProp("width", 90).WithID("ir-timeout-input"),
			),
		),
		sdui.Divider(),
		sdui.SettingRow("分类器 API Key", "调用外部 LLM 分类器时附带的 Bearer 密钥（留空保持已保存值）",
			sdui.SecretInput("classifier_api_key", "sk-... (可选)").WithProp("width", 280).WithID("ir-classifier-key-input"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.StatusPill(statusText, statusTone),
			sdui.Spacer(0),
			sdui.Button("清空决策轨迹", "clear_traces", sdui.ToneNeutral).WithID("ir-clear-traces-btn"),
			sdui.Button("保存配置", "save_config", sdui.ToneAccent).WithID("ir-save-config-btn"),
		),
	).WithID("ir-config-card").WithTone(statusTone)

	routeChildren := make([]sdui.UINode, 0, len(canonicalIntents)*2+1)
	for i, intent := range canonicalIntents {
		title, sub := intentMetaLabel(intent)
		hits := st.IntentCounts[intent]
		routeChildren = append(routeChildren, sdui.SettingRow(
			fmt.Sprintf("%s (%s)", title, intent),
			sub,
			sdui.Row(
				sdui.Badge(fmt.Sprintf("命中 %d", hits), toneForCount(hits)),
				sdui.Input("route_"+intent, "目标模型 ID...", routes[intent]).WithProp("width", 220).WithID("ir-route-input-"+intent),
			),
		))
		if i < len(canonicalIntents)-1 {
			routeChildren = append(routeChildren, sdui.Divider())
		}
	}
	routeChildren = append(routeChildren, sdui.Divider(), sdui.Row(
		sdui.Spacer(0),
		sdui.Button("保存路由映射", "save_routes", sdui.ToneAccent).WithID("ir-save-routes-btn"),
	))
	routesCard := sdui.MesoCard("意图目标模型映射", routeChildren...).WithID("ir-routes-card")

	testChildren := []sdui.UINode{
		sdui.Row(
			sdui.Input("test_prompt", "输入用户提示词，实时测试意图分类与目标模型路由...", lastTestPrompt(testRes)).WithAction("test_classify").WithID("ir-test-prompt-input"),
			sdui.Button("分类测试", "test_classify", sdui.ToneAccent).WithID("ir-test-classify-btn"),
		),
	}
	if testRes != nil {
		testChildren = append(testChildren,
			sdui.Divider(),
			sdui.Row(
				sdui.Badge("意图: "+testRes.Intent, sdui.ToneAccent),
				sdui.Badge("目标模型: "+firstNonEmpty(testRes.TargetModel, "—"), sdui.ToneSuccess),
				sdui.Badge("方式: "+testRes.Method, sdui.ToneNeutral),
				sdui.Badge(sdui.FormatDurationIntMs(testRes.LatencyMs), sdui.ToneNeutral),
			).WithID("ir-test-result"),
			sdui.KeyValueRow("分类依据", testRes.Reason).WithID("ir-test-reason"),
		)
	}
	testCard := sdui.MesoCard("分类测试", testChildren...).WithID("ir-test-card")

	traceCols := []sdui.TableColumnSpec{
		{ID: "timestamp", TitleZh: "时间", TitleEn: "Time", Width: 155, Renderer: "text"},
		{ID: "source_model", TitleZh: "来源模型", TitleEn: "Source", Width: 110, Renderer: "text"},
		{ID: "intent", TitleZh: "识别意图", TitleEn: "Intent", Width: 120, Renderer: "text"},
		{ID: "target_model", TitleZh: "路由目标", TitleEn: "Target Model", Width: 140, Renderer: "text"},
		{ID: "method", TitleZh: "分类器", TitleEn: "Method", Width: 72, Renderer: "text"},
		{ID: "latency_ms", TitleZh: "耗时", TitleEn: "Latency", Width: 68, Renderer: "text"},
		{ID: "prompt_preview", TitleZh: "提示词摘要", TitleEn: "Prompt Preview", Renderer: "text"},
		{ID: "reason", TitleZh: "决策依据", TitleEn: "Reason", Width: 160, Renderer: "text"},
	}
	traceRows := make([]map[string]any, 0, len(st.Traces))
	for _, tr := range st.Traces {
		traceRows = append(traceRows, map[string]any{
			"timestamp":      tr.Timestamp,
			"source_model":   firstNonEmpty(tr.SourceModel, "—"),
			"intent":         tr.Intent,
			"target_model":   tr.TargetModel,
			"method":         tr.Method,
			"latency_ms":     sdui.FormatDurationIntMs(tr.LatencyMs),
			"prompt_preview": firstNonEmpty(tr.PromptPreview, "—"),
			"reason":         tr.Reason,
		})
	}
	tracesCard := sdui.MesoCard("最近路由决策轨迹 (最多保留 100 条)",
		sdui.DataTable(traceCols, traceRows).WithID("ir-traces-table"),
	).WithID("ir-traces-card")

	return sdui.Column(
		kpiGrid,
		configCard,
		routesCard,
		testCard,
		tracesCard,
	).WithID("ir-traces-root").WithProp("gap", 12)
}

func (p *IntentRouterPlugin) buildDiagSlot() sdui.UINode {
	cfg, _ := p.snapshotConfigAndRoutes()
	st := p.snapshotTraceStore()

	pillLabel := "未启用"
	pillTone := sdui.ToneNeutral
	if cfg.Enabled {
		pillLabel = "已启用"
		pillTone = sdui.ToneSuccess
	}

	header := sdui.Row(
		sdui.StatusPill(pillLabel, pillTone),
		sdui.Badge("触发: "+firstNonEmpty(cfg.TriggerModel, DefaultTriggerModel), sdui.ToneAccent),
		sdui.Badge(fmt.Sprintf("已路由 %d 次", st.TotalRouted), sdui.ToneNeutral),
	)

	children := []sdui.UINode{header}
	if len(st.Traces) == 0 {
		children = append(children, sdui.Text("暂无意图路由决策轨迹。").WithProp("muted", true))
	} else {
		limit := len(st.Traces)
		if limit > 10 {
			limit = 10
		}
		cols := []sdui.TableColumnSpec{
			{ID: "timestamp", TitleZh: "时间", TitleEn: "Time", Width: 150, Renderer: "text"},
			{ID: "intent", TitleZh: "意图", TitleEn: "Intent", Width: 120, Renderer: "text"},
			{ID: "target_model", TitleZh: "目标模型", TitleEn: "Target Model", Width: 140, Renderer: "text"},
			{ID: "method", TitleZh: "方式", TitleEn: "Method", Width: 68, Renderer: "text"},
			{ID: "latency_ms", TitleZh: "耗时", TitleEn: "Latency", Width: 64, Renderer: "text"},
		}
		rows := make([]map[string]any, 0, limit)
		for _, tr := range st.Traces[:limit] {
			rows = append(rows, map[string]any{
				"timestamp":    tr.Timestamp,
				"intent":       tr.Intent,
				"target_model": tr.TargetModel,
				"method":       tr.Method,
				"latency_ms":   sdui.FormatDurationIntMs(tr.LatencyMs),
			})
		}
		children = append(children, sdui.DataTable(cols, rows).WithID("ir-slot-traces-table"))
	}

	return sdui.MesoCard("意图路由决策轨迹", children...).WithID("ir-slot-card")
}

func (p *IntentRouterPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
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

func (p *IntentRouterPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollectionIntent, kvKeyConfig); err == nil && found && len(raw) > 0 {
		var cfg RouterConfig
		if json.Unmarshal(raw, &cfg) == nil {
			if strings.TrimSpace(cfg.TriggerModel) == "" {
				cfg.TriggerModel = DefaultTriggerModel
			}
			if strings.TrimSpace(cfg.ClassifierModel) == "" {
				cfg.ClassifierModel = DefaultClassifierModel
			}
			if cfg.TimeoutMs <= 0 {
				cfg.TimeoutMs = DefaultTimeoutMs
			}
			p.mu.Lock()
			p.cfg = cfg
			p.mu.Unlock()
		}
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollectionIntent, kvKeyRoutes); err == nil && found && len(raw) > 0 {
		var routes map[string]string
		if json.Unmarshal(raw, &routes) == nil {
			merged := defaultIntentRoutes()
			for k, v := range routes {
				merged[k] = v
			}
			p.mu.Lock()
			p.routes = merged
			p.mu.Unlock()
		}
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollectionIntent, kvKeyTraces); err == nil && found && len(raw) > 0 {
		var st TraceStore
		if json.Unmarshal(raw, &st) == nil {
			if st.IntentCounts == nil {
				st.IntentCounts = make(map[string]int64)
			}
			if st.Traces == nil {
				st.Traces = []DecisionTrace{}
			}
			if len(st.Traces) > MaxTraceEntries {
				st.Traces = st.Traces[:MaxTraceEntries]
			}
			p.mu.Lock()
			p.store = st
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.loaded = true
	p.mu.Unlock()
}

func (p *IntentRouterPlugin) persistConfig(ctx context.Context, host *sidecar.HostClient, cfg RouterConfig) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionIntent, kvKeyConfig, b, nil, 0)
	return err
}

func (p *IntentRouterPlugin) persistRoutes(ctx context.Context, host *sidecar.HostClient, routes map[string]string) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(routes)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionIntent, kvKeyRoutes, b, nil, 0)
	return err
}

func (p *IntentRouterPlugin) persistTraces(ctx context.Context, host *sidecar.HostClient, st TraceStore) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionIntent, kvKeyTraces, b, nil, 0)
	return err
}

func (p *IntentRouterPlugin) appendTrace(ctx context.Context, host *sidecar.HostClient, trace DecisionTrace) {
	p.mu.Lock()
	if p.store.IntentCounts == nil {
		p.store.IntentCounts = make(map[string]int64)
	}
	p.store.TotalRouted++
	if trace.Method == MethodLLM {
		p.store.LLMRouted++
	} else {
		p.store.RulesRouted++
	}
	p.store.TotalLatencyMs += trace.LatencyMs
	p.store.IntentCounts[trace.Intent]++
	p.store.Traces = append([]DecisionTrace{trace}, p.store.Traces...)
	if len(p.store.Traces) > MaxTraceEntries {
		p.store.Traces = p.store.Traces[:MaxTraceEntries]
	}
	st := cloneTraceStore(p.store)
	p.mu.Unlock()

	if host != nil {
		_ = p.persistTraces(ctx, host, st)
	}
}

func (p *IntentRouterPlugin) alreadyRouted(reqID string) bool {
	p.dedupMu.Lock()
	defer p.dedupMu.Unlock()
	_, ok := p.seenReqIDs[reqID]
	return ok
}

func (p *IntentRouterPlugin) markRouted(reqID string) {
	p.dedupMu.Lock()
	defer p.dedupMu.Unlock()
	if _, exists := p.seenReqIDs[reqID]; exists {
		return
	}
	p.seenReqIDs[reqID] = struct{}{}
	p.seenOrder = append(p.seenOrder, reqID)
	if len(p.seenOrder) > maxDedupReqIDs {
		oldest := p.seenOrder[0]
		p.seenOrder = p.seenOrder[1:]
		delete(p.seenReqIDs, oldest)
	}
}

func (p *IntentRouterPlugin) snapshotConfigAndRoutes() (RouterConfig, map[string]string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg, cloneStringMap(p.routes)
}

func (p *IntentRouterPlugin) snapshotTraceStore() TraceStore {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return cloneTraceStore(p.store)
}

func resolveTargetModel(routes map[string]string, intent string) string {
	if target := strings.TrimSpace(routes[intent]); target != "" {
		return target
	}
	return strings.TrimSpace(routes[IntentFallback])
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneTraceStore(st TraceStore) TraceStore {
	cp := st
	cp.IntentCounts = make(map[string]int64, len(st.IntentCounts))
	for k, v := range st.IntentCounts {
		cp.IntentCounts[k] = v
	}
	cp.Traces = append([]DecisionTrace(nil), st.Traces...)
	return cp
}

func cloneIRRequest(req *sidecar.IRRequest) *sidecar.IRRequest {
	if req == nil {
		return nil
	}
	cp := *req
	if len(req.System) > 0 {
		cp.System = append([]sidecar.IRPart(nil), req.System...)
	}
	if len(req.Messages) > 0 {
		cp.Messages = make([]sidecar.IRMessage, len(req.Messages))
		for i, m := range req.Messages {
			mc := m
			mc.Parts = append([]sidecar.IRPart(nil), m.Parts...)
			cp.Messages[i] = mc
		}
	}
	if len(req.Tools) > 0 {
		cp.Tools = append(json.RawMessage(nil), req.Tools...)
	}
	if len(req.Reasoning) > 0 {
		cp.Reasoning = append(json.RawMessage(nil), req.Reasoning...)
	}
	if len(req.Sampling) > 0 {
		cp.Sampling = append(json.RawMessage(nil), req.Sampling...)
	}
	if len(req.Extra) > 0 {
		cp.Extra = append(json.RawMessage(nil), req.Extra...)
	}
	return &cp
}

func intentMetaLabel(intent string) (title, subtitle string) {
	switch intent {
	case IntentCodingComplex:
		return "复杂编码", "代码块、报错堆栈、工具调用、重构与系统实现"
	case IntentReasoning:
		return "架构与推理", "数学推导、复杂度证明、架构权衡与深度分析"
	case IntentQuickQA:
		return "简单问答", "简短常识问答与轻量日常对话"
	case IntentTranslation:
		return "语言翻译", "多语种翻译与本地化改写"
	case IntentSummarization:
		return "摘要总结", "长文提炼、会议纪要与要点归纳"
	default:
		return "兜底路由", "当目标意图未配置模型时的默认兜底模型"
	}
}

func lastTestPrompt(res *liveTestResult) string {
	if res == nil {
		return ""
	}
	return res.Prompt
}

func toneForCount(n int64) sdui.Tone {
	if n > 0 {
		return sdui.ToneAccent
	}
	return sdui.ToneNeutral
}

func isTruthy(v any) bool {
	switch tv := v.(type) {
	case bool:
		return tv
	case string:
		s := strings.ToLower(strings.TrimSpace(tv))
		return s == "true" || s == "1" || s == "yes"
	case int:
		return tv != 0
	case int64:
		return tv != 0
	case float64:
		return tv != 0
	default:
		return false
	}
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

func asInt(v any) int {
	switch tv := v.(type) {
	case int:
		return tv
	case int64:
		return int(tv)
	case float64:
		return int(tv)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(tv))
		return n
	default:
		return 0
	}
}
