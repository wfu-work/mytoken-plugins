package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical manifest identifier for the local privacy masking plugin.
	PluginID = "mytoken-privacy-masking"

	// BlockCodePrivacyBlocked is returned when action=="block" rejects a request containing secrets or PII.
	BlockCodePrivacyBlocked = "PRIVACY_POLICY_BLOCKED"
	// DefaultBlockMessage is a generic client-facing message that never exposes detected values.
	DefaultBlockMessage = "请求包含敏感凭证或个人隐私信息，已被本地隐私脱敏策略拦截。"

	kvAuditCollection  = "audit"
	kvPolicyCollection = "config"
	kvKeyPolicy        = "policy"
	kvKeyAuditStats    = "stats"
	kvKeyAuditRecent   = "recent"

	maxAuditRecords = 50
)

const sampleLiveTesterInput = "请帮我检查部署脚本：API_KEY=sk-demo1234567890abcdef，联系邮箱 alice@acme.io（测试邮箱 dev@example.com 应忽略），手机号 13812345678。"

// AuditRecord stores strictly non-sensitive metadata for one audited request in KV.
// Raw secret values are NEVER persisted.
type AuditRecord struct {
	RequestID  string         `json:"request_id"`
	Timestamp  string         `json:"timestamp"`
	Model      string         `json:"model,omitempty"`
	Action     string         `json:"action"` // "masked" | "warned" | "blocked"
	TotalCount int            `json:"total_count"`
	Items      []RedactedItem `json:"items"`
}

// AuditStats aggregates non-sensitive masking counters persisted in KV (collection: "audit").
type AuditStats struct {
	TotalProtectedRequests int64            `json:"total_protected_requests"`
	TotalMaskedItems       int64            `json:"total_masked_items"`
	TotalWarnedRequests    int64            `json:"total_warned_requests"`
	TotalBlockedRequests   int64            `json:"total_blocked_requests"`
	KindCounts             map[string]int64 `json:"kind_counts"`
}

// LiveTesterState holds ephemeral in-memory output for the SDUI "试一试" interactive tester.
// Tester runs NEVER persist to KV audit or pollute production vault mappings.
type LiveTesterState struct {
	Input     string
	Masked    string
	Restored  string
	Items     []RedactedItem
	HasResult bool
}

// PrivacyMaskingPlugin implements myToken's bidirectional local privacy masking sidecar plugin.
type PrivacyMaskingPlugin struct {
	engine *Engine
	stream *StreamUnmasker

	mu      sync.RWMutex
	policy  MaskPolicy
	stats   AuditStats
	records []AuditRecord
	tester  LiveTesterState
	loaded  bool
}

var (
	_ sidecar.GatewayHook = (*PrivacyMaskingPlugin)(nil)
	_ sidecar.EventHook   = (*PrivacyMaskingPlugin)(nil)
	_ sidecar.UIHandler   = (*PrivacyMaskingPlugin)(nil)
)

// NewPrivacyMaskingPlugin constructs a PrivacyMaskingPlugin with a fresh ephemeral in-memory salt.
func NewPrivacyMaskingPlugin() *PrivacyMaskingPlugin {
	eng := NewEngine(DefaultVaultCapacity)
	return &PrivacyMaskingPlugin{
		engine:  eng,
		stream:  NewStreamUnmasker(eng),
		policy:  DefaultPolicy(),
		stats:   defaultAuditStats(),
		records: []AuditRecord{},
	}
}

func defaultAuditStats() AuditStats {
	return AuditStats{
		KindCounts: make(map[string]int64),
	}
}

// Handler wires the plugin into sidecar.Server and plugintest.Harness.
func (p *PrivacyMaskingPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Hook:           p,
		UI:             p,
		OnGatewayEvent: p.EvaluateEvent,
		OnInit:         p.OnInit,
		OnHealth: func(_ context.Context) error {
			return nil
		},
	}
}

// OnInit applies initial host configuration and hydrates persisted KV policy and audit metadata.
func (p *PrivacyMaskingPlugin) OnInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	pol := DefaultPolicy()
	if cfg != nil {
		if v, ok := cfg["enabled"].(bool); ok {
			pol.Enabled = v
		}
		if act := normalizeAction(asString(cfg["action"])); act != "" {
			pol.Action = act
		}
		if v, ok := cfg["mask_secrets"].(bool); ok {
			pol.MaskSecrets = v
		}
		if v, ok := cfg["mask_pii"].(bool); ok {
			pol.MaskPII = v
		}
		if words := parseWordListAny(cfg["custom_words"]); len(words) > 0 {
			pol.CustomWords = words
		}
		if allow := parseWordListAny(cfg["allowlist"]); len(allow) > 0 {
			pol.Allowlist = allow
		}
	}

	p.mu.Lock()
	p.policy = pol
	p.stats = defaultAuditStats()
	p.records = []AuditRecord{}
	p.mu.Unlock()

	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// Evaluate intercepts on_ir_request to mask, warn, or block secrets & PII before leaving the host.
func (p *PrivacyMaskingPlugin) Evaluate(ctx context.Context, stage sidecar.HookStage, req *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	if stage != sidecar.HookOnRequest {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	pol := p.snapshotPolicy()
	if !pol.Enabled || req == nil {
		return &sidecar.HookDecision{
			Allow: true,
			Meta: map[string]any{
				"privacy_masked": 0,
				"privacy_action": "bypassed",
			},
		}, nil
	}

	mutate := pol.Action == ActionMask
	mutReq, items := p.processRequest(req, pol, mutate)
	if len(items) == 0 {
		return &sidecar.HookDecision{
			Allow: true,
			Meta: map[string]any{
				"privacy_masked": 0,
				"privacy_action": "clean",
			},
		}, nil
	}

	reqID := extractRequestID(meta, "")
	modelName := req.Model
	kindsSummary := summarizeKinds(items)

	switch pol.Action {
	case ActionBlock:
		p.recordAudit(ctx, host, reqID, modelName, "blocked", items)
		if host != nil {
			_ = host.Log(ctx, "warn", fmt.Sprintf("privacy-masking blocked req=%s model=%s count=%d kinds=%s", reqID, modelName, len(items), kindsSummary))
		}
		return &sidecar.HookDecision{
			Allow:       false,
			BlockStatus: http.StatusBadRequest,
			BlockCode:   BlockCodePrivacyBlocked,
			BlockMsg:    DefaultBlockMessage,
			Meta: map[string]any{
				"privacy_masked": len(items),
				"privacy_action": "blocked",
			},
		}, nil

	case ActionWarn:
		p.recordAudit(ctx, host, reqID, modelName, "warned", items)
		if host != nil {
			_ = host.Log(ctx, "warn", fmt.Sprintf("privacy-masking warned req=%s model=%s count=%d kinds=%s", reqID, modelName, len(items), kindsSummary))
		}
		return &sidecar.HookDecision{
			Allow: true,
			Meta: map[string]any{
				"privacy_masked": len(items),
				"privacy_action": "warned",
			},
		}, nil

	default:
		p.recordAudit(ctx, host, reqID, modelName, "masked", items)
		if host != nil {
			_ = host.Log(ctx, "info", fmt.Sprintf("privacy-masking masked req=%s model=%s count=%d kinds=%s", reqID, modelName, len(items), kindsSummary))
		}
		return &sidecar.HookDecision{
			Allow:      true,
			MutatedReq: mutReq,
			Meta: map[string]any{
				"privacy_masked": len(items),
				"privacy_action": "masked",
			},
		}, nil
	}
}

// EvaluateEvent intercepts on_ir_event (gateway.evaluate_event) to restore placeholders live
// across chunked streaming text, reasoning, tool-call DeltaArgs, and final Part payloads.
func (p *PrivacyMaskingPlugin) EvaluateEvent(ctx context.Context, ev *sidecar.IREvent, meta map[string]any) (*sidecar.HookDecision, error) {
	if ev == nil {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	reqID := extractRequestID(meta, ev.ResponseID)
	pol := p.snapshotPolicy()
	if !pol.Enabled || pol.Action != ActionMask {
		if ev.Kind == sidecar.EventResponseEnd || ev.Kind == sidecar.EventError {
			p.stream.FinishRequest(reqID)
		}
		return &sidecar.HookDecision{Allow: true}, nil
	}

	switch ev.Kind {
	case sidecar.EventPartDelta:
		mut := cloneIREvent(ev)
		changed := false

		if ev.DeltaText != "" {
			out := p.stream.FeedText(reqID, ev.Index, ev.DeltaText)
			if out != ev.DeltaText {
				mut.DeltaText = out
				changed = true
			}
		}
		if ev.DeltaArgs != "" {
			out := p.stream.FeedArgs(reqID, ev.Index, ev.DeltaArgs)
			if out != ev.DeltaArgs {
				mut.DeltaArgs = out
				changed = true
			}
		}
		if !changed {
			return &sidecar.HookDecision{Allow: true}, nil
		}
		return &sidecar.HookDecision{
			Allow:        true,
			MutatedEvent: mut,
		}, nil

	case sidecar.EventPartEnd:
		emittedText, flushedText, emittedArgs, flushedArgs := p.stream.FlushPart(reqID, ev.Index)
		mut := cloneIREvent(ev)
		changed := false

		if flushedText != "" {
			mut.DeltaText += flushedText
			changed = true
		}
		if flushedArgs != "" {
			mut.DeltaArgs += flushedArgs
			changed = true
		}

		if mut.Part != nil {
			pk := mut.Part.Kind
			if pk == "" {
				pk = mut.PartKind
			}

			if mut.Part.Text != "" || (pk == sidecar.PartText && flushedText != "") {
				if flushedText != "" && mut.Part.Text == emittedText {
					mut.Part.Text += flushedText
					changed = true
				} else if unmasked, ok := p.engine.UnmaskText(mut.Part.Text); ok {
					mut.Part.Text = unmasked
					changed = true
				}
			}
			if mut.Part.Reasoning != "" || (pk == sidecar.PartReasoning && flushedText != "") {
				if flushedText != "" && mut.Part.Reasoning == emittedText {
					mut.Part.Reasoning += flushedText
					changed = true
				} else if unmasked, ok := p.engine.UnmaskText(mut.Part.Reasoning); ok {
					mut.Part.Reasoning = unmasked
					changed = true
				}
			}
			if mut.Part.Refusal != "" || (pk == sidecar.PartRefusal && flushedText != "") {
				if flushedText != "" && mut.Part.Refusal == emittedText {
					mut.Part.Refusal += flushedText
					changed = true
				} else if unmasked, ok := p.engine.UnmaskText(mut.Part.Refusal); ok {
					mut.Part.Refusal = unmasked
					changed = true
				}
			}
			if len(mut.Part.ToolCall) > 0 {
				if updated, ok := p.unmaskPartToolCall(mut.Part.ToolCall, emittedArgs, flushedArgs); ok {
					mut.Part.ToolCall = updated
					changed = true
				}
			}
		}

		if !changed {
			return &sidecar.HookDecision{Allow: true}, nil
		}
		return &sidecar.HookDecision{
			Allow:        true,
			MutatedEvent: mut,
		}, nil

	case sidecar.EventResponseEnd, sidecar.EventError:
		flushedText, flushedArgs := p.stream.FinishRequest(reqID)
		if flushedText == "" && flushedArgs == "" {
			return &sidecar.HookDecision{Allow: true}, nil
		}
		mut := cloneIREvent(ev)
		if flushedText != "" {
			mut.DeltaText += flushedText
		}
		if flushedArgs != "" {
			mut.DeltaArgs += flushedArgs
		}
		return &sidecar.HookDecision{
			Allow:        true,
			MutatedEvent: mut,
		}, nil

	default:
		return &sidecar.HookDecision{Allow: true}, nil
	}
}

func (p *PrivacyMaskingPlugin) processRequest(req *sidecar.IRRequest, pol MaskPolicy, mutate bool) (*sidecar.IRRequest, []RedactedItem) {
	if req == nil {
		return nil, nil
	}
	var target *sidecar.IRRequest
	if mutate {
		target = cloneIRRequest(req)
	} else {
		target = req
	}

	var allItems []RedactedItem
	processParts := func(parts []sidecar.IRPart) {
		for i := range parts {
			pt := &parts[i]
			if pt.Text != "" {
				masked, items := p.engine.MaskText(pt.Text, pol, mutate)
				if len(items) > 0 {
					allItems = append(allItems, items...)
					if mutate {
						pt.Text = masked
					}
				}
			}
			if pt.Reasoning != "" {
				masked, items := p.engine.MaskText(pt.Reasoning, pol, mutate)
				if len(items) > 0 {
					allItems = append(allItems, items...)
					if mutate {
						pt.Reasoning = masked
					}
				}
			}
			if pt.Refusal != "" {
				masked, items := p.engine.MaskText(pt.Refusal, pol, mutate)
				if len(items) > 0 {
					allItems = append(allItems, items...)
					if mutate {
						pt.Refusal = masked
					}
				}
			}
			if len(pt.ToolCall) > 0 {
				masked, items := p.engine.MaskRawJSON(pt.ToolCall, pol, mutate, true)
				if len(items) > 0 {
					allItems = append(allItems, items...)
					if mutate {
						pt.ToolCall = masked
					}
				}
			}
			if len(pt.ToolRes) > 0 {
				masked, items := p.engine.MaskRawJSON(pt.ToolRes, pol, mutate, false)
				if len(items) > 0 {
					allItems = append(allItems, items...)
					if mutate {
						pt.ToolRes = masked
					}
				}
			}
		}
	}

	processParts(target.System)
	for i := range target.Messages {
		processParts(target.Messages[i].Parts)
	}

	if !mutate || len(allItems) == 0 {
		return nil, allItems
	}
	return target, allItems
}

func (p *PrivacyMaskingPlugin) unmaskPartToolCall(raw json.RawMessage, emittedArgs, flushedArgs string) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return raw, false
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil {
		if argsStr, ok := obj["arguments"].(string); ok {
			if flushedArgs != "" && argsStr == emittedArgs {
				obj["arguments"] = argsStr + flushedArgs
				if encoded, err := marshalNoEscapeHTML(obj); err == nil {
					return json.RawMessage(encoded), true
				}
			}
			if unmasked, changed := p.engine.UnmaskJSONString(argsStr); changed {
				obj["arguments"] = unmasked
				if encoded, err := marshalNoEscapeHTML(obj); err == nil {
					return json.RawMessage(encoded), true
				}
			}
			return raw, false
		}
	}
	return p.engine.UnmaskToolCallJSON(raw)
}

// GetPatches declares the Usage Logs table column showing per-request masked item counts.
func (p *PrivacyMaskingPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	colPatch := sdui.TableInsertColumnPatch(
		"privacy-usage-col",
		"v1:table:usage_logs",
		"status",
		sdui.TableColumnSpec{
			ID:       "privacy_masked",
			TitleZh:  "脱敏",
			TitleEn:  "Masked",
			Width:    84,
			Renderer: "meta:privacy_masked",
		},
	)
	colPatch.PluginID = PluginID
	colPatch.Priority = 12
	colPatch.Description = "Insert Privacy Masking masked item count column into Usage Logs table"
	return []sdui.UIPatch{colPatch}, nil
}

// RenderView renders either the Dashboard/Usage KPI slot or the /ext/mytoken-privacy-masking/audit page.
func (p *PrivacyMaskingPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	if req.Kind == "slot" || req.SlotID != "" {
		slotCard := p.buildStatsSlotCard()
		return sdui.Response(&slotCard), nil
	}
	root := p.buildAuditPage()
	return sdui.Response(&root), nil
}

// HandleEvent handles policy updates, live masking tester runs, and audit log clearing.
func (p *PrivacyMaskingPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	action := strings.TrimSpace(ev.ActionID)
	switch action {
	case "toggle_enabled":
		p.mu.Lock()
		if v, ok := ev.FormValues["privacy_enabled"].(bool); ok {
			p.policy.Enabled = v
		} else {
			p.policy.Enabled = !p.policy.Enabled
		}
		enabled := p.policy.Enabled
		pol := cloneMaskPolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildAuditPage()
		if enabled {
			return sdui.Response(&root).WithToast("本地双向隐私脱敏已启用（Fail-Closed）", sdui.ToneSuccess), nil
		}
		return sdui.Response(&root).WithToast("本地双向隐私脱敏已暂停", sdui.ToneWarning), nil

	case "toggle_secrets":
		p.mu.Lock()
		if v, ok := ev.FormValues["mask_secrets"].(bool); ok {
			p.policy.MaskSecrets = v
		} else {
			p.policy.MaskSecrets = !p.policy.MaskSecrets
		}
		pol := cloneMaskPolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildAuditPage()
		return sdui.Response(&root).WithToast("密钥与凭证脱敏开关已更新", sdui.ToneSuccess), nil

	case "toggle_pii":
		p.mu.Lock()
		if v, ok := ev.FormValues["mask_pii"].(bool); ok {
			p.policy.MaskPII = v
		} else {
			p.policy.MaskPII = !p.policy.MaskPII
		}
		pol := cloneMaskPolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildAuditPage()
		return sdui.Response(&root).WithToast("个人隐私 (PII) 脱敏开关已更新", sdui.ToneSuccess), nil

	case "set_action":
		nextAction := extractActionFromForm(ev.FormValues)
		if nextAction == "" {
			nextAction = ActionMask
		}
		p.mu.Lock()
		p.policy.Action = nextAction
		pol := cloneMaskPolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildAuditPage()
		return sdui.Response(&root).WithToast("处理模式已切换为「"+actionShortLabel(nextAction)+"」", sdui.ToneSuccess), nil

	case "save_policy":
		p.mu.Lock()
		if v, ok := ev.FormValues["privacy_enabled"].(bool); ok {
			p.policy.Enabled = v
		}
		if act := extractActionFromForm(ev.FormValues); act != "" {
			p.policy.Action = act
		}
		if v, ok := ev.FormValues["mask_secrets"].(bool); ok {
			p.policy.MaskSecrets = v
		}
		if v, ok := ev.FormValues["mask_pii"].(bool); ok {
			p.policy.MaskPII = v
		}
		if _, exists := ev.FormValues["custom_words"]; exists {
			p.policy.CustomWords = parseWordListAny(ev.FormValues["custom_words"])
		}
		if _, exists := ev.FormValues["allowlist"]; exists {
			p.policy.Allowlist = parseWordListAny(ev.FormValues["allowlist"])
		}
		pol := cloneMaskPolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildAuditPage()
		return sdui.Response(&root).WithToast("隐私脱敏策略已保存", sdui.ToneSuccess), nil

	case "test_mask", "test_sample":
		input := strings.TrimSpace(firstNonEmpty(
			asString(ev.FormValues["test_input"]),
			asString(ev.FormValues["input"]),
		))
		if action == "test_sample" {
			input = sampleLiveTesterInput
		}
		if input == "" {
			root := p.buildAuditPage()
			return sdui.Response(&root).WithToast("请输入要测试脱敏的文本内容", sdui.ToneWarning), nil
		}

		// Execute live test strictly in an isolated ephemeral engine; NEVER persist to audit or production vault.
		pol := p.snapshotPolicy()
		evalPol := pol
		evalPol.Enabled = true
		ephemeral := p.engine.CloneEphemeral()
		masked, items := ephemeral.MaskText(input, evalPol, true)
		restored, _ := ephemeral.UnmaskText(masked)

		p.mu.Lock()
		p.tester = LiveTesterState{
			Input:     input,
			Masked:    masked,
			Restored:  restored,
			Items:     items,
			HasResult: true,
		}
		p.mu.Unlock()

		root := p.buildAuditPage()
		if len(items) == 0 {
			return sdui.Response(&root).WithToast("未检测到需脱敏项（不会写入审计记录）", sdui.ToneNeutral), nil
		}
		return sdui.Response(&root).WithToast(fmt.Sprintf("试一试完成：识别 %d 项敏感信息并验证无损还原（未落盘）", len(items)), sdui.ToneSuccess), nil

	case "test_clear":
		p.mu.Lock()
		p.tester = LiveTesterState{}
		p.mu.Unlock()
		root := p.buildAuditPage()
		return sdui.Response(&root).WithToast("已清空测试结果", sdui.ToneNeutral), nil

	case "clear_audit":
		p.mu.Lock()
		p.stats = defaultAuditStats()
		p.records = []AuditRecord{}
		st := cloneAuditStats(p.stats)
		recs := cloneAuditRecords(p.records)
		p.mu.Unlock()
		if err := p.persistAudit(ctx, host, st, recs); err != nil {
			return nil, err
		}
		root := p.buildAuditPage()
		return sdui.Response(&root).WithToast("隐私脱敏审计记录已清空", sdui.ToneNeutral), nil

	default:
		root := p.buildAuditPage()
		return sdui.Response(&root), nil
	}
}

func (p *PrivacyMaskingPlugin) buildStatsSlotCard() sdui.UINode {
	pol := p.snapshotPolicy()
	st := p.snapshotStats()

	statusText := "Fail-Closed 已就绪"
	tone := sdui.ToneSuccess
	if !pol.Enabled {
		statusText = "已暂停"
		tone = sdui.ToneWarning
	}
	return sdui.MesoCard("隐私脱敏统计",
		sdui.Row(
			sdui.KpiMetric("已保护请求", fmt.Sprintf("%d", st.TotalProtectedRequests), "原值仅存内存 · 零外网权限", sdui.ToneAccent).WithID("pm-slot-kpi-protected"),
			sdui.KpiMetric("已脱敏项", fmt.Sprintf("%d", st.TotalMaskedItems), "模式："+actionShortLabel(pol.Action), tone).WithID("pm-slot-kpi-masked"),
		),
		sdui.Row(
			sdui.StatusPill(statusText, tone),
			sdui.Spacer(0),
			sdui.Badge("Fail-Closed 503", sdui.ToneAccent),
		),
	).WithID("pm-stats-slot-card").WithTone(tone)
}

func (p *PrivacyMaskingPlugin) buildAuditPage() sdui.UINode {
	pol := p.snapshotPolicy()
	st := p.snapshotStats()
	recs := p.snapshotRecords()
	tester := p.snapshotTester()

	actionIdx := 0
	actionTone := sdui.ToneSuccess
	switch pol.Action {
	case ActionWarn:
		actionIdx = 1
		actionTone = sdui.ToneWarning
	case ActionBlock:
		actionIdx = 2
		actionTone = sdui.ToneDanger
	}
	if !pol.Enabled {
		actionTone = sdui.ToneNeutral
	}

	failClosedSub := "异常时返回 HTTP 503 · 绝不泄露原文"
	failClosedVal := "已开启 (Fail-Closed)"
	failClosedTone := sdui.ToneSuccess
	if !pol.Enabled {
		failClosedVal = "策略已暂停"
		failClosedTone = sdui.ToneWarning
	}

	kpiGrid := sdui.Grid(4,
		sdui.KpiMetric("已保护请求", fmt.Sprintf("%d", st.TotalProtectedRequests),
			fmt.Sprintf("告警 %d · 拦截 %d", st.TotalWarnedRequests, st.TotalBlockedRequests), sdui.ToneAccent).WithID("pm-kpi-protected"),
		sdui.KpiMetric("已脱敏敏感项", fmt.Sprintf("%d", st.TotalMaskedItems),
			fmt.Sprintf("内存映射表 %d 条（永不落盘）", p.engine.VaultSize()), sdui.ToneSuccess).WithID("pm-kpi-masked"),
		sdui.KpiMetric("当前执行模式", actionShortLabel(pol.Action),
			"一致性占位符 · 保持 Prompt Cache", actionTone).WithID("pm-kpi-mode"),
		sdui.KpiMetric("安全边界状态", failClosedVal, failClosedSub, failClosedTone).WithID("pm-kpi-failclosed"),
	).WithID("pm-kpi-grid")

	policyCard := sdui.MesoCard("脱敏策略与快速控制",
		sdui.SettingRow("启用本地双向隐私脱敏", "请求离机前替换为确定性占位符，流式回复与工具调用中实时无损还原",
			sdui.Switch("privacy_enabled", pol.Enabled).WithAction("toggle_enabled").WithID("pm-enable-switch"),
		),
		sdui.Divider(),
		sdui.SettingRow("命中处理模式", "「双向脱敏」自动替换并流式还原；「仅告警」放行原文并记录审计；「拦截 (400)」拒绝发送",
			sdui.Segmented("privacy_action", []string{"双向脱敏", "仅告警", "拦截 (400)"}, actionShortLabel(pol.Action)).
				WithProp("value", actionIdx).
				WithAction("set_action").
				WithID("pm-action-segmented"),
		),
		sdui.Divider(),
		sdui.SettingRow("密钥与凭证检测", "OpenAI / Anthropic / myToken / Stripe / GitHub / AWS Key、PEM 私钥、JWT、数据库连接串、Bearer Token",
			sdui.Switch("mask_secrets", pol.MaskSecrets).WithAction("toggle_secrets").WithID("pm-secrets-switch"),
		),
		sdui.Divider(),
		sdui.SettingRow("个人隐私 (PII) 检测", "真实邮箱（排除 example.com/.test/.invalid）、中国手机号、Luhn 校验银行卡、GB 11643 校验 18 位身份证",
			sdui.Switch("mask_pii", pol.MaskPII).WithAction("toggle_pii").WithID("pm-pii-switch"),
		),
		sdui.Divider(),
		sdui.SettingRow("自定义敏感词", "逗号分隔，例如内部项目代号或专属凭证前缀",
			sdui.Input("custom_words", "例如：ProjectApollo, internal-secret", strings.Join(pol.CustomWords, ", ")).WithProp("width", 360).WithID("pm-custom-words-input"),
		),
		sdui.Divider(),
		sdui.SettingRow("白名单放行项", "逗号分隔，命中的精确值或邮箱绝不脱敏",
			sdui.Input("allowlist", "例如：support@acme.io, sk-public-demo-000000000000", strings.Join(pol.Allowlist, ", ")).WithProp("width", 360).WithID("pm-allowlist-input"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.StatusPill("Fail-Closed · 无外网权限 · 原值永不落盘", sdui.ToneSuccess),
			sdui.Spacer(0),
			sdui.Button("清空审计记录", "clear_audit", sdui.ToneNeutral).WithID("pm-clear-audit-btn"),
			sdui.Button("保存策略", "save_policy", sdui.ToneAccent).WithID("pm-save-policy-btn"),
		),
	).WithID("pm-policy-card").WithTone(actionTone).WithProp("badge", actionShortLabel(pol.Action))

	testerChildren := []sdui.UINode{
		sdui.Text("输入包含 API Key、邮箱、手机号、银行卡或身份证的测试文本，即时预览发往上游的脱敏文本与流式还原效果（仅在内存沙盒运行，绝不写入审计日志）。").WithProp("muted", true),
		sdui.Row(
			sdui.Input("test_input", "输入测试文本，例如：API_KEY=sk-1234567890abcdef, 邮箱 alice@acme.io ...", tester.Input).
				WithAction("test_mask").
				WithID("pm-tester-input"),
			sdui.Button("试一试", "test_mask", sdui.ToneAccent).WithID("pm-tester-run-btn"),
			sdui.Button("填入示例", "test_sample", sdui.ToneNeutral).WithID("pm-tester-sample-btn"),
			sdui.Button("清空", "test_clear", sdui.ToneNeutral).WithID("pm-tester-clear-btn"),
		),
	}
	if tester.HasResult {
		roundTripPill := sdui.StatusPill("无损还原校验通过（Restored == Input）", sdui.ToneSuccess).WithID("pm-tester-roundtrip-pill")
		if tester.Restored != tester.Input {
			roundTripPill = sdui.StatusPill("还原校验不一致", sdui.ToneDanger).WithID("pm-tester-roundtrip-pill")
		}
		testerChildren = append(testerChildren,
			sdui.Divider(),
			sdui.KeyValueRow("发送给上游（已脱敏）", tester.Masked).WithID("pm-tester-masked-output"),
			sdui.KeyValueRow("流式还原给客户端（原值）", tester.Restored).WithID("pm-tester-restored-output"),
			sdui.Row(
				roundTripPill,
				sdui.Spacer(0),
				sdui.Badge(fmt.Sprintf("命中 %d 项", len(tester.Items)), sdui.ToneAccent),
			),
		)

		itemCols := []sdui.TableColumnSpec{
			{ID: "kind", TitleZh: "敏感类型", TitleEn: "Kind", Width: 130, Renderer: "text"},
			{ID: "placeholder", TitleZh: "确定性占位符", TitleEn: "Placeholder", Width: 220, Renderer: "text"},
			{ID: "preview_prefix", TitleZh: "脱敏预览", TitleEn: "Preview", Width: 110, Renderer: "text"},
			{ID: "length", TitleZh: "原长度", TitleEn: "Length", Width: 80, Renderer: "text"},
		}
		itemRows := make([]map[string]any, 0, len(tester.Items))
		for _, it := range tester.Items {
			itemRows = append(itemRows, map[string]any{
				"kind":           it.Kind,
				"placeholder":    it.Placeholder,
				"preview_prefix": it.PreviewPrefix,
				"length":         fmt.Sprintf("%d", it.Length),
			})
		}
		testerChildren = append(testerChildren, sdui.DataTable(itemCols, itemRows).WithID("pm-tester-items-table"))
	}
	testerCard := sdui.MesoCard("试一试 (Live Masking Tester)", testerChildren...).WithID("pm-tester-card")

	auditCols := []sdui.TableColumnSpec{
		{ID: "timestamp", TitleZh: "时间", TitleEn: "Time", Width: 165, Renderer: "text"},
		{ID: "request_id", TitleZh: "请求 ID", TitleEn: "Request ID", Width: 130, Renderer: "text"},
		{ID: "model", TitleZh: "模型", TitleEn: "Model", Width: 130, Renderer: "text"},
		{ID: "action", TitleZh: "动作", TitleEn: "Action", Width: 84, Renderer: "text"},
		{ID: "count", TitleZh: "命中数", TitleEn: "Count", Width: 72, Renderer: "text"},
		{ID: "kinds", TitleZh: "敏感类型", TitleEn: "Kinds", Width: 160, Renderer: "text"},
		{ID: "previews", TitleZh: "脱敏预览（零原值）", TitleEn: "Redacted Previews", Renderer: "text"},
	}
	auditRows := make([]map[string]any, 0, len(recs))
	for _, rec := range recs {
		auditRows = append(auditRows, map[string]any{
			"timestamp":  rec.Timestamp,
			"request_id": firstNonEmpty(rec.RequestID, "—"),
			"model":      firstNonEmpty(rec.Model, "—"),
			"action":     auditActionLabel(rec.Action),
			"count":      fmt.Sprintf("%d", rec.TotalCount),
			"kinds":      summarizeKinds(rec.Items),
			"previews":   summarizePreviews(rec.Items),
		})
	}
	auditCard := sdui.MesoCard("最近脱敏审计记录（零原值落盘）",
		sdui.DataTable(auditCols, auditRows).WithID("pm-audit-table"),
	).WithID("pm-audit-card")

	return sdui.Column(
		kpiGrid,
		policyCard,
		testerCard,
		auditCard,
	).WithID("pm-audit-root").WithProp("gap", 12)
}

func (p *PrivacyMaskingPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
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

func (p *PrivacyMaskingPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	if raw, _, found, err := host.KVGet(ctx, kvPolicyCollection, kvKeyPolicy); err == nil && found && len(raw) > 0 {
		var pol MaskPolicy
		if err := json.Unmarshal(raw, &pol); err == nil {
			if normalizeAction(pol.Action) == "" {
				pol.Action = ActionMask
			} else {
				pol.Action = normalizeAction(pol.Action)
			}
			pol.CustomWords = normalizeWordList(pol.CustomWords)
			pol.Allowlist = normalizeWordList(pol.Allowlist)
			p.mu.Lock()
			p.policy = pol
			p.mu.Unlock()
		}
	}
	if raw, _, found, err := host.KVGet(ctx, kvAuditCollection, kvKeyAuditStats); err == nil && found && len(raw) > 0 {
		var st AuditStats
		if err := json.Unmarshal(raw, &st); err == nil {
			if st.KindCounts == nil {
				st.KindCounts = make(map[string]int64)
			}
			p.mu.Lock()
			p.stats = st
			p.mu.Unlock()
		}
	}
	if raw, _, found, err := host.KVGet(ctx, kvAuditCollection, kvKeyAuditRecent); err == nil && found && len(raw) > 0 {
		var recs []AuditRecord
		if err := json.Unmarshal(raw, &recs); err == nil {
			p.mu.Lock()
			p.records = recs
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.loaded = true
	p.mu.Unlock()
}

func (p *PrivacyMaskingPlugin) persistPolicy(ctx context.Context, host *sidecar.HostClient, pol MaskPolicy) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(pol)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvPolicyCollection, kvKeyPolicy, b, nil, 0)
	return err
}

func (p *PrivacyMaskingPlugin) persistAudit(ctx context.Context, host *sidecar.HostClient, st AuditStats, recs []AuditRecord) error {
	if host == nil {
		return nil
	}
	sb, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if _, err := host.KVPut(ctx, kvAuditCollection, kvKeyAuditStats, sb, nil, 0); err != nil {
		return err
	}
	rb, err := json.Marshal(recs)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvAuditCollection, kvKeyAuditRecent, rb, nil, 0)
	return err
}

func (p *PrivacyMaskingPlugin) recordAudit(ctx context.Context, host *sidecar.HostClient, reqID, model, action string, items []RedactedItem) {
	rec := AuditRecord{
		RequestID:  reqID,
		Timestamp:  time.Now().UTC().Format(time.RFC3339),
		Model:      model,
		Action:     action,
		TotalCount: len(items),
		Items:      append([]RedactedItem(nil), items...),
	}

	p.mu.Lock()
	p.stats.TotalProtectedRequests++
	switch action {
	case "masked":
		p.stats.TotalMaskedItems += int64(len(items))
	case "warned":
		p.stats.TotalWarnedRequests++
	case "blocked":
		p.stats.TotalBlockedRequests++
	}
	if p.stats.KindCounts == nil {
		p.stats.KindCounts = make(map[string]int64)
	}
	for _, it := range items {
		p.stats.KindCounts[it.Kind]++
	}
	p.records = append([]AuditRecord{rec}, p.records...)
	if len(p.records) > maxAuditRecords {
		p.records = p.records[:maxAuditRecords]
	}
	st := cloneAuditStats(p.stats)
	recs := cloneAuditRecords(p.records)
	p.mu.Unlock()

	if host != nil {
		_ = p.persistAudit(ctx, host, st, recs)
	}
}

func (p *PrivacyMaskingPlugin) snapshotPolicy() MaskPolicy {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return cloneMaskPolicy(p.policy)
}

func (p *PrivacyMaskingPlugin) snapshotStats() AuditStats {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return cloneAuditStats(p.stats)
}

func (p *PrivacyMaskingPlugin) snapshotRecords() []AuditRecord {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return cloneAuditRecords(p.records)
}

func (p *PrivacyMaskingPlugin) snapshotTester() LiveTesterState {
	p.mu.RLock()
	defer p.mu.RUnlock()
	cp := p.tester
	cp.Items = append([]RedactedItem(nil), p.tester.Items...)
	return cp
}

func cloneMaskPolicy(pol MaskPolicy) MaskPolicy {
	cp := pol
	cp.CustomWords = append([]string(nil), pol.CustomWords...)
	cp.Allowlist = append([]string(nil), pol.Allowlist...)
	return cp
}

func cloneAuditStats(st AuditStats) AuditStats {
	cp := st
	cp.KindCounts = make(map[string]int64, len(st.KindCounts))
	for k, v := range st.KindCounts {
		cp.KindCounts[k] = v
	}
	return cp
}

func cloneAuditRecords(recs []AuditRecord) []AuditRecord {
	out := make([]AuditRecord, len(recs))
	for i, r := range recs {
		cp := r
		cp.Items = append([]RedactedItem(nil), r.Items...)
		out[i] = cp
	}
	return out
}

func cloneIRRequest(req *sidecar.IRRequest) *sidecar.IRRequest {
	if req == nil {
		return nil
	}
	cp := *req
	if len(req.System) > 0 {
		cp.System = cloneIRParts(req.System)
	}
	if len(req.Messages) > 0 {
		cp.Messages = make([]sidecar.IRMessage, len(req.Messages))
		for i, m := range req.Messages {
			mc := m
			mc.Parts = cloneIRParts(m.Parts)
			cp.Messages[i] = mc
		}
	}
	if len(req.Tools) > 0 {
		cp.Tools = append([]byte(nil), req.Tools...)
	}
	if len(req.Reasoning) > 0 {
		cp.Reasoning = append([]byte(nil), req.Reasoning...)
	}
	if len(req.Sampling) > 0 {
		cp.Sampling = append([]byte(nil), req.Sampling...)
	}
	if len(req.Extra) > 0 {
		cp.Extra = append([]byte(nil), req.Extra...)
	}
	return &cp
}

func cloneIRParts(parts []sidecar.IRPart) []sidecar.IRPart {
	if len(parts) == 0 {
		return nil
	}
	out := make([]sidecar.IRPart, len(parts))
	for i, pt := range parts {
		cp := pt
		if len(pt.ToolCall) > 0 {
			cp.ToolCall = append([]byte(nil), pt.ToolCall...)
		}
		if len(pt.ToolRes) > 0 {
			cp.ToolRes = append([]byte(nil), pt.ToolRes...)
		}
		if len(pt.Media) > 0 {
			cp.Media = append([]byte(nil), pt.Media...)
		}
		if len(pt.Opaque) > 0 {
			cp.Opaque = append([]byte(nil), pt.Opaque...)
		}
		out[i] = cp
	}
	return out
}

func cloneIREvent(ev *sidecar.IREvent) *sidecar.IREvent {
	if ev == nil {
		return nil
	}
	cp := *ev
	if ev.Part != nil {
		cloned := cloneIRParts([]sidecar.IRPart{*ev.Part})[0]
		cp.Part = &cloned
	}
	if ev.Usage != nil {
		u := *ev.Usage
		cp.Usage = &u
	}
	return &cp
}

func extractRequestID(meta map[string]any, fallback string) string {
	if meta != nil {
		if id := strings.TrimSpace(asString(meta["request_id"])); id != "" {
			return id
		}
		if id := strings.TrimSpace(asString(meta["req_id"])); id != "" {
			return id
		}
	}
	if fb := strings.TrimSpace(fallback); fb != "" {
		return fb
	}
	return "default"
}

func normalizeAction(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case ActionMask, "双向脱敏", "脱敏":
		return ActionMask
	case ActionWarn, "仅告警", "告警":
		return ActionWarn
	case ActionBlock, "拦截 (400)", "拦截", "拒绝":
		return ActionBlock
	default:
		return ""
	}
}

func extractActionFromForm(fv map[string]any) string {
	if fv == nil {
		return ""
	}
	raw, ok := fv["privacy_action"]
	if !ok {
		raw = fv["action"]
	}
	switch v := raw.(type) {
	case string:
		return normalizeAction(v)
	case float64:
		switch int(v) {
		case 0:
			return ActionMask
		case 1:
			return ActionWarn
		case 2:
			return ActionBlock
		}
	case int:
		switch v {
		case 0:
			return ActionMask
		case 1:
			return ActionWarn
		case 2:
			return ActionBlock
		}
	}
	return ""
}

func actionShortLabel(action string) string {
	switch normalizeAction(action) {
	case ActionWarn:
		return "仅告警"
	case ActionBlock:
		return "拦截 (400)"
	default:
		return "双向脱敏"
	}
}

func auditActionLabel(action string) string {
	switch action {
	case "masked":
		return "已脱敏"
	case "warned":
		return "仅告警"
	case "blocked":
		return "已拦截"
	default:
		return action
	}
}

func parseWordListAny(v any) []string {
	switch val := v.(type) {
	case string:
		return parseWordList(val)
	case []string:
		return normalizeWordList(val)
	case []any:
		out := make([]string, 0, len(val))
		for _, elem := range val {
			if s := strings.TrimSpace(asString(elem)); s != "" {
				out = append(out, s)
			}
		}
		return normalizeWordList(out)
	default:
		return []string{}
	}
}

func parseWordList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	replaced := strings.NewReplacer("，", ",", "\n", ",", "\r", ",").Replace(raw)
	parts := strings.Split(replaced, ",")
	return normalizeWordList(parts)
}

func normalizeWordList(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, item := range in {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

func summarizeKinds(items []RedactedItem) string {
	if len(items) == 0 {
		return "—"
	}
	counts := make(map[string]int)
	for _, it := range items {
		counts[it.Kind]++
	}
	kinds := make([]string, 0, len(counts))
	for k := range counts {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	parts := make([]string, 0, len(kinds))
	for _, k := range kinds {
		if counts[k] > 1 {
			parts = append(parts, fmt.Sprintf("%s×%d", k, counts[k]))
		} else {
			parts = append(parts, k)
		}
	}
	return strings.Join(parts, ", ")
}

func summarizePreviews(items []RedactedItem) string {
	if len(items) == 0 {
		return "—"
	}
	limit := len(items)
	if limit > 3 {
		limit = 3
	}
	parts := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		parts = append(parts, fmt.Sprintf("%s→%s", items[i].PreviewPrefix, items[i].Placeholder))
	}
	if len(items) > limit {
		parts = append(parts, fmt.Sprintf("+%d项", len(items)-limit))
	}
	return strings.Join(parts, " · ")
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

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
