package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical manifest identifier for Request & Stream Rules.
	PluginID = "mytoken-request-rules"

	// BlockCodeWordGuard is returned when a word_guard "block" rule matches.
	BlockCodeWordGuard = "WORD_GUARD_BLOCKED"

	kvCollectionRules    = "rules"
	kvKeyPolicy          = "policy"
	kvKeyParamOverrides  = "param_overrides"
	kvKeyStats           = "stats"
	maxRecentRuleHits    = 30
)

// RuleHitRecord logs one real rule execution event for operator observability.
type RuleHitRecord struct {
	Timestamp string `json:"timestamp"`
	Stage     string `json:"stage"`
	Model     string `json:"model"`
	Category  string `json:"category"` // "param_override" | "system_prompt" | "word_guard" | "think_tags"
	Detail    string `json:"detail"`
}

// RulesStats tracks real rule hit counts persisted in plugin KV.
type RulesStats struct {
	RequestsProcessed     int64            `json:"requests_processed"`
	ParamOverridesApplied int64            `json:"param_overrides_applied"`
	SystemPromptsInjected int64            `json:"system_prompts_injected"`
	WordGuardBlocked      int64            `json:"word_guard_blocked"`
	WordGuardMasked       int64            `json:"word_guard_masked"`
	ThinkChunksStripped   int64            `json:"think_chunks_stripped"`
	ThinkChunksConverted  int64            `json:"think_chunks_converted"`
	RuleHits              map[string]int64 `json:"rule_hits"`
	RecentHits            []RuleHitRecord  `json:"recent_hits"`
}

// RequestRulesPlugin implements lightweight gateway request/stream rewrite hooks and Meso SDUI.
type RequestRulesPlugin struct {
	mu         sync.RWMutex
	policy     RulesPolicy
	paramRules []ParamOverrideRule
	stats      RulesStats
	loaded     bool
	seq        atomic.Int64
	think      *ThinkStreamTracker
}

// NewRequestRulesPlugin constructs a RequestRulesPlugin with clean defaults (no fake rules/hits).
func NewRequestRulesPlugin() *RequestRulesPlugin {
	return &RequestRulesPlugin{
		policy:     defaultRulesPolicy(),
		paramRules: []ParamOverrideRule{},
		stats:      defaultRulesStats(),
		think:      NewThinkStreamTracker(),
	}
}

func defaultRulesPolicy() RulesPolicy {
	return RulesPolicy{
		Enabled:           true,
		ThinkMode:         ThinkModeOff,
		SystemPromptRules: []SystemPromptRule{},
		WordGuardRules:    []WordGuardRule{},
	}
}

func defaultRulesStats() RulesStats {
	return RulesStats{
		RuleHits:   make(map[string]int64),
		RecentHits: []RuleHitRecord{},
	}
}

// Handler wires RequestRulesPlugin into sidecar.Server.
func (p *RequestRulesPlugin) Handler() sidecar.Handler {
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

// OnInit applies host config defaults and hydrates persisted KV rules and stats.
func (p *RequestRulesPlugin) OnInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	pol := defaultRulesPolicy()
	if cfg != nil {
		if v, ok := cfg["enabled"].(bool); ok {
			pol.Enabled = v
		}
		if mode := normalizeThinkMode(asString(cfg["think_mode"])); mode != "" {
			pol.ThinkMode = mode
		}
		if pre := asString(cfg["system_prompt_prefix"]); pre != "" {
			pol.SystemPromptPrefix = pre
		}
		if suf := asString(cfg["system_prompt_suffix"]); suf != "" {
			pol.SystemPromptSuffix = suf
		}
	}
	p.policy = pol
	p.paramRules = []ParamOverrideRule{}
	p.stats = defaultRulesStats()
	p.loaded = false
	p.mu.Unlock()

	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// Evaluate applies word_guard, param_override, and system_prompt rules at on_ir_request.
func (p *RequestRulesPlugin) Evaluate(ctx context.Context, stage sidecar.HookStage, req *sidecar.IRRequest, _ map[string]any) (*sidecar.HookDecision, error) {
	if stage != sidecar.HookOnRequest || req == nil {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	pol, paramRules := p.snapshotConfig()
	if !pol.Enabled {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	mut := cloneIRRequest(req)
	changed := false
	metaOut := map[string]any{}

	// 1. Apply word_guard on incoming request messages/system.
	wgRes := ApplyWordGuardToRequest(mut, pol.WordGuardRules)
	if wgRes.Blocked {
		p.recordStat(ctx, host, func(st *RulesStats) {
			st.RequestsProcessed++
			st.WordGuardBlocked++
			if wgRes.BlockedRule != "" {
				st.RuleHits[wgRes.BlockedRule]++
			}
			appendHit(st, RuleHitRecord{
				Timestamp: time.Now().UTC().Format(time.RFC3339),
				Stage:     string(sidecar.HookOnRequest),
				Model:     req.Model,
				Category:  "word_guard",
				Detail:    "blocked:" + wgRes.BlockedWord,
			})
		})
		if host != nil {
			_ = host.Log(ctx, "warn", fmt.Sprintf("word_guard blocked request model=%s word=%s", req.Model, wgRes.BlockedWord))
		}
		return &sidecar.HookDecision{
			Allow:       false,
			BlockStatus: http.StatusBadRequest,
			BlockCode:   BlockCodeWordGuard,
			BlockMsg:    "请求内容触发敏感词守卫规则，已被拦截。",
			Meta: map[string]any{
				"word_guard_action": "block",
				"word_guard_word":   wgRes.BlockedWord,
			},
		}, nil
	}
	if wgRes.Masked {
		changed = true
		metaOut["word_guard_action"] = "mask"
		metaOut["word_guard_masked_count"] = len(wgRes.MaskedWords)
	}

	// 2. Apply conditional param_override rules.
	paramChanged, appliedParamIDs := ApplyParamOverrides(mut, paramRules)
	if paramChanged {
		changed = true
		metaOut["param_overrides_applied"] = len(appliedParamIDs)
	}

	// 3. Apply global and per-model system_prompt injection.
	sysChanged, appliedSysIDs := ApplySystemPrompts(mut, pol)
	if sysChanged {
		changed = true
		metaOut["system_prompt_injected"] = len(appliedSysIDs)
	}

	p.recordStat(ctx, host, func(st *RulesStats) {
		st.RequestsProcessed++
		if wgRes.Masked {
			st.WordGuardMasked++
			for _, id := range wgRes.MaskedRuleID {
				if id != "" {
					st.RuleHits[id]++
				}
			}
			appendHit(st, RuleHitRecord{
				Timestamp: time.Now().UTC().Format(time.RFC3339),
				Stage:     string(sidecar.HookOnRequest),
				Model:     req.Model,
				Category:  "word_guard",
				Detail:    "masked:" + strings.Join(wgRes.MaskedWords, ","),
			})
		}
		if paramChanged {
			st.ParamOverridesApplied += int64(len(appliedParamIDs))
			for _, id := range appliedParamIDs {
				if id != "" {
					st.RuleHits[id]++
				}
			}
			appendHit(st, RuleHitRecord{
				Timestamp: time.Now().UTC().Format(time.RFC3339),
				Stage:     string(sidecar.HookOnRequest),
				Model:     req.Model,
				Category:  "param_override",
				Detail:    fmt.Sprintf("applied %d rule(s)", len(appliedParamIDs)),
			})
		}
		if sysChanged {
			st.SystemPromptsInjected++
			for _, id := range appliedSysIDs {
				if id != "" {
					st.RuleHits[id]++
				}
			}
			appendHit(st, RuleHitRecord{
				Timestamp: time.Now().UTC().Format(time.RFC3339),
				Stage:     string(sidecar.HookOnRequest),
				Model:     req.Model,
				Category:  "system_prompt",
				Detail:    fmt.Sprintf("injected %d block(s)", len(appliedSysIDs)),
			})
		}
	})

	dec := &sidecar.HookDecision{Allow: true}
	if changed {
		dec.MutatedReq = mut
	}
	if len(metaOut) > 0 {
		dec.Meta = metaOut
	}
	return dec, nil
}

// EvaluateEvent handles streaming IREvent frames for <think> tag rewriting and output word_guard.
func (p *RequestRulesPlugin) EvaluateEvent(ctx context.Context, ev *sidecar.IREvent, meta map[string]any) (*sidecar.HookDecision, error) {
	if ev == nil {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	streamKey := streamKeyFromEvent(ev, meta)
	if ev.Kind == sidecar.EventResponseEnd || ev.Kind == sidecar.EventError {
		p.think.Reset(streamKey)
		return &sidecar.HookDecision{Allow: true}, nil
	}

	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	pol, _ := p.snapshotConfig()
	if !pol.Enabled {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	switch ev.Kind {
	case sidecar.EventPartDelta:
		return p.evaluateDeltaEvent(ctx, host, streamKey, pol, ev)
	case sidecar.EventPartEnd:
		return p.evaluatePartEndEvent(ctx, host, streamKey, pol, ev)
	default:
		return &sidecar.HookDecision{Allow: true}, nil
	}
}

func (p *RequestRulesPlugin) evaluateDeltaEvent(
	ctx context.Context,
	host *sidecar.HostClient,
	streamKey string,
	pol RulesPolicy,
	ev *sidecar.IREvent,
) (*sidecar.HookDecision, error) {
	mut := *ev
	changed := false
	metaOut := map[string]any{}

	// 1. Streaming <think>...</think> state machine (only for text parts).
	isTextPart := mut.PartKind == "" || mut.PartKind == sidecar.PartText
	if pol.ThinkMode != ThinkModeOff && isTextPart {
		seg, emit, transformed := p.think.ProcessDelta(streamKey, pol.ThinkMode, mut.DeltaText)
		if !emit {
			if transformed {
				p.recordStat(ctx, host, func(st *RulesStats) {
					if pol.ThinkMode == ThinkModeStrip {
						st.ThinkChunksStripped++
					} else {
						st.ThinkChunksConverted++
					}
				})
			}
			return &sidecar.HookDecision{
				Allow:     true,
				DropEvent: true,
				Meta:      map[string]any{"think_mode": pol.ThinkMode},
			}, nil
		}
		if transformed {
			mut.PartKind = seg.kind
			mut.DeltaText = seg.text
			changed = true
			metaOut["think_mode"] = pol.ThinkMode
			p.recordStat(ctx, host, func(st *RulesStats) {
				if pol.ThinkMode == ThinkModeStrip {
					st.ThinkChunksStripped++
				} else {
					st.ThinkChunksConverted++
				}
			})
		}
	}

	// 2. Output word_guard on emitted delta text.
	if mut.DeltaText != "" && len(pol.WordGuardRules) > 0 {
		nextText, wgRes := ApplyWordGuardToText(mut.DeltaText, pol.WordGuardRules)
		if wgRes.Blocked {
			p.think.Reset(streamKey)
			p.recordStat(ctx, host, func(st *RulesStats) {
				st.WordGuardBlocked++
				if wgRes.BlockedRule != "" {
					st.RuleHits[wgRes.BlockedRule]++
				}
				appendHit(st, RuleHitRecord{
					Timestamp: time.Now().UTC().Format(time.RFC3339),
					Stage:     string(sidecar.HookOnEvent),
					Model:     ev.Model,
					Category:  "word_guard",
					Detail:    "stream_blocked:" + wgRes.BlockedWord,
				})
			})
			return &sidecar.HookDecision{
				Allow:       false,
				BlockStatus: http.StatusBadRequest,
				BlockCode:   BlockCodeWordGuard,
				BlockMsg:    "输出内容触发敏感词守卫规则，响应已中止。",
				Meta: map[string]any{
					"word_guard_action": "block",
					"word_guard_word":   wgRes.BlockedWord,
				},
			}, nil
		}
		if wgRes.Masked {
			mut.DeltaText = nextText
			changed = true
			metaOut["word_guard_action"] = "mask"
			p.recordStat(ctx, host, func(st *RulesStats) {
				st.WordGuardMasked++
				for _, id := range wgRes.MaskedRuleID {
					if id != "" {
						st.RuleHits[id]++
					}
				}
				appendHit(st, RuleHitRecord{
					Timestamp: time.Now().UTC().Format(time.RFC3339),
					Stage:     string(sidecar.HookOnEvent),
					Model:     ev.Model,
					Category:  "word_guard",
					Detail:    "stream_masked:" + strings.Join(wgRes.MaskedWords, ","),
				})
			})
		}
	}

	dec := &sidecar.HookDecision{Allow: true}
	if changed {
		dec.MutatedEvent = &mut
	}
	if len(metaOut) > 0 {
		dec.Meta = metaOut
	}
	return dec, nil
}

func (p *RequestRulesPlugin) evaluatePartEndEvent(
	ctx context.Context,
	host *sidecar.HostClient,
	streamKey string,
	pol RulesPolicy,
	ev *sidecar.IREvent,
) (*sidecar.HookDecision, error) {
	if pol.ThinkMode != ThinkModeOff {
		_ = p.think.FlushPending(streamKey, pol.ThinkMode)
	}
	if ev.Part == nil {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	mut := *ev
	partCopy := cloneIRPart(*ev.Part)
	mut.Part = &partCopy
	changed := false

	if pol.ThinkMode == ThinkModeStrip && partCopy.Kind == sidecar.PartText && partCopy.Text != "" {
		stripped := StripThinkTagsStatic(partCopy.Text)
		if stripped != partCopy.Text {
			partCopy.Text = stripped
			changed = true
		}
	}

	if len(pol.WordGuardRules) > 0 {
		if partCopy.Text != "" {
			nextText, wgRes := ApplyWordGuardToText(partCopy.Text, pol.WordGuardRules)
			if wgRes.Blocked {
				p.recordStat(ctx, host, func(st *RulesStats) {
					st.WordGuardBlocked++
					if wgRes.BlockedRule != "" {
						st.RuleHits[wgRes.BlockedRule]++
					}
				})
				return &sidecar.HookDecision{
					Allow:       false,
					BlockStatus: http.StatusBadRequest,
					BlockCode:   BlockCodeWordGuard,
					BlockMsg:    "输出内容触发敏感词守卫规则，响应已中止。",
					Meta: map[string]any{
						"word_guard_action": "block",
						"word_guard_word":   wgRes.BlockedWord,
					},
				}, nil
			}
			if wgRes.Masked {
				partCopy.Text = nextText
				changed = true
			}
		}
		if partCopy.Reasoning != "" {
			nextReason, wgRes := ApplyWordGuardToText(partCopy.Reasoning, pol.WordGuardRules)
			if wgRes.Blocked {
				return &sidecar.HookDecision{
					Allow:       false,
					BlockStatus: http.StatusBadRequest,
					BlockCode:   BlockCodeWordGuard,
					BlockMsg:    "输出内容触发敏感词守卫规则，响应已中止。",
					Meta: map[string]any{
						"word_guard_action": "block",
						"word_guard_word":   wgRes.BlockedWord,
					},
				}, nil
			}
			if wgRes.Masked {
				partCopy.Reasoning = nextReason
				changed = true
			}
		}
	}

	if !changed {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	return &sidecar.HookDecision{Allow: true, MutatedEvent: &mut}, nil
}

// GetPatches declares no host patches (this plugin provides its own governance SDUI page).
func (p *RequestRulesPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return []sdui.UIPatch{}, nil
}

// RenderView renders the Meso SDUI console page at /ext/mytoken-request-rules/rules.
func (p *RequestRulesPlugin) RenderView(ctx context.Context, _ sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	root := p.buildRulesPage()
	return sdui.Response(&root), nil
}

// HandleEvent handles SDUI interactions to configure rules, toggle/delete entries, and reset stats.
func (p *RequestRulesPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	action := strings.TrimSpace(ev.ActionID)
	switch {
	case action == "toggle_enabled":
		p.mu.Lock()
		if v, ok := ev.FormValues["enabled"].(bool); ok {
			p.policy.Enabled = v
		} else {
			p.policy.Enabled = !p.policy.Enabled
		}
		enabled := p.policy.Enabled
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		if enabled {
			return sdui.Response(&root).WithToast("请求规则引擎已启用", sdui.ToneSuccess), nil
		}
		return sdui.Response(&root).WithToast("请求规则引擎已暂停", sdui.ToneWarning), nil

	case action == "set_think_mode":
		nextMode := extractThinkModeFromForm(ev.FormValues)
		if nextMode == "" {
			root := p.buildRulesPage()
			return sdui.Response(&root).WithToast("无效的 <think> 处理模式", sdui.ToneWarning), nil
		}
		p.mu.Lock()
		p.policy.ThinkMode = nextMode
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("<think> 处理模式已更新为 "+thinkModeLabel(nextMode), sdui.ToneSuccess), nil

	case action == "save_config":
		p.mu.Lock()
		if v, ok := ev.FormValues["enabled"].(bool); ok {
			p.policy.Enabled = v
		}
		if m := extractThinkModeFromForm(ev.FormValues); m != "" {
			p.policy.ThinkMode = m
		}
		if _, ok := ev.FormValues["system_prompt_prefix"]; ok {
			p.policy.SystemPromptPrefix = asString(ev.FormValues["system_prompt_prefix"])
		}
		if _, ok := ev.FormValues["system_prompt_suffix"]; ok {
			p.policy.SystemPromptSuffix = asString(ev.FormValues["system_prompt_suffix"])
		}
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("基础规则配置已保存", sdui.ToneSuccess), nil

	case action == "add_param_rule":
		modelPattern := strings.TrimSpace(firstNonEmpty(asString(ev.FormValues["model_pattern"]), "*"))
		op := normalizeParamOp(firstNonEmpty(asString(ev.FormValues["op"]), ParamOpSet))
		field := strings.TrimSpace(asString(ev.FormValues["field"]))
		if op == "" || (!strings.HasPrefix(field, "sampling.") && !strings.HasPrefix(field, "extra.")) {
			root := p.buildRulesPage()
			return sdui.Response(&root).WithToast("字段需以 sampling. 或 extra. 开头，且操作需为 set/delete/default", sdui.ToneWarning), nil
		}
		var val any
		if op != ParamOpDelete {
			rawVal := ev.FormValues["value"]
			if rawVal == nil || strings.TrimSpace(fmt.Sprint(rawVal)) == "" {
				root := p.buildRulesPage()
				return sdui.Response(&root).WithToast("set/default 规则需要填写参数值", sdui.ToneWarning), nil
			}
			val = coerceParamValue(field, rawVal)
		}
		ruleID := strings.TrimSpace(asString(ev.FormValues["id"]))
		if ruleID == "" {
			ruleID = p.nextRuleID("param")
		}
		rule := ParamOverrideRule{
			ID:           ruleID,
			Enabled:      true,
			ModelPattern: modelPattern,
			Op:           op,
			Field:        field,
			Value:        val,
		}
		p.mu.Lock()
		p.paramRules = append(p.paramRules, rule)
		rules := cloneParamRules(p.paramRules)
		p.mu.Unlock()
		if err := p.persistParamRules(ctx, host, rules); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast(fmt.Sprintf("已添加参数规则 %s (%s %s)", rule.ModelPattern, rule.Op, rule.Field), sdui.ToneSuccess), nil

	case action == "toggle_param_rule" || strings.HasPrefix(action, "toggle_param_rule:"):
		targetID := strings.TrimPrefix(action, "toggle_param_rule:")
		if action == "toggle_param_rule" {
			targetID = firstNonEmpty(asString(ev.FormValues["id"]), ev.ContextID)
		}
		targetID = strings.TrimSpace(targetID)
		var toggledTo bool
		found := false
		p.mu.Lock()
		for i := range p.paramRules {
			if p.paramRules[i].ID == targetID {
				p.paramRules[i].Enabled = !p.paramRules[i].Enabled
				toggledTo = p.paramRules[i].Enabled
				found = true
				break
			}
		}
		rules := cloneParamRules(p.paramRules)
		p.mu.Unlock()
		if !found {
			root := p.buildRulesPage()
			return sdui.Response(&root).WithToast("未找到参数规则: "+targetID, sdui.ToneWarning), nil
		}
		if err := p.persistParamRules(ctx, host, rules); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		if toggledTo {
			return sdui.Response(&root).WithToast("已启用参数规则 "+targetID, sdui.ToneSuccess), nil
		}
		return sdui.Response(&root).WithToast("已禁用参数规则 "+targetID, sdui.ToneNeutral), nil

	case action == "delete_param_rule" || strings.HasPrefix(action, "delete_param_rule:"):
		targetID := strings.TrimPrefix(action, "delete_param_rule:")
		if action == "delete_param_rule" {
			targetID = firstNonEmpty(asString(ev.FormValues["id"]), ev.ContextID)
		}
		targetID = strings.TrimSpace(targetID)
		p.mu.Lock()
		p.paramRules = slices.DeleteFunc(p.paramRules, func(r ParamOverrideRule) bool { return r.ID == targetID })
		rules := cloneParamRules(p.paramRules)
		p.mu.Unlock()
		if err := p.persistParamRules(ctx, host, rules); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("已删除参数规则 "+targetID, sdui.ToneNeutral), nil

	case action == "add_system_rule":
		text := strings.TrimSpace(asString(ev.FormValues["sys_text"]))
		if text == "" {
			root := p.buildRulesPage()
			return sdui.Response(&root).WithToast("请输入要注入的系统提示词内容", sdui.ToneWarning), nil
		}
		rule := SystemPromptRule{
			ID:           firstNonEmpty(strings.TrimSpace(asString(ev.FormValues["id"])), p.nextRuleID("sys")),
			Enabled:      true,
			ModelPattern: strings.TrimSpace(firstNonEmpty(asString(ev.FormValues["sys_model_pattern"]), "*")),
			Position:     normalizeSystemPos(asString(ev.FormValues["sys_position"])),
			Text:         text,
		}
		p.mu.Lock()
		p.policy.SystemPromptRules = append(p.policy.SystemPromptRules, rule)
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("已添加按模型系统提示词规则", sdui.ToneSuccess), nil

	case action == "toggle_system_rule" || strings.HasPrefix(action, "toggle_system_rule:"):
		targetID := strings.TrimSpace(strings.TrimPrefix(action, "toggle_system_rule:"))
		if action == "toggle_system_rule" {
			targetID = firstNonEmpty(asString(ev.FormValues["id"]), ev.ContextID)
		}
		p.mu.Lock()
		for i := range p.policy.SystemPromptRules {
			if p.policy.SystemPromptRules[i].ID == targetID {
				p.policy.SystemPromptRules[i].Enabled = !p.policy.SystemPromptRules[i].Enabled
				break
			}
		}
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("已切换系统提示词规则状态", sdui.ToneSuccess), nil

	case action == "delete_system_rule" || strings.HasPrefix(action, "delete_system_rule:"):
		targetID := strings.TrimSpace(strings.TrimPrefix(action, "delete_system_rule:"))
		if action == "delete_system_rule" {
			targetID = firstNonEmpty(asString(ev.FormValues["id"]), ev.ContextID)
		}
		p.mu.Lock()
		p.policy.SystemPromptRules = slices.DeleteFunc(p.policy.SystemPromptRules, func(r SystemPromptRule) bool { return r.ID == targetID })
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("已删除系统提示词规则", sdui.ToneNeutral), nil

	case action == "add_word_guard":
		word := strings.TrimSpace(firstNonEmpty(asString(ev.FormValues["wg_word"]), asString(ev.FormValues["word"])))
		if word == "" {
			root := p.buildRulesPage()
			return sdui.Response(&root).WithToast("请输入敏感词内容", sdui.ToneWarning), nil
		}
		act := normalizeWordAction(firstNonEmpty(asString(ev.FormValues["wg_action"]), asString(ev.FormValues["action"]), WordActionMask))
		if act == "" {
			act = WordActionMask
		}
		repl := firstNonEmpty(asString(ev.FormValues["wg_replacement"]), asString(ev.FormValues["replacement"]))
		if act == WordActionMask && repl == "" {
			repl = DefaultWordReplacement
		}
		rule := WordGuardRule{
			ID:          firstNonEmpty(strings.TrimSpace(asString(ev.FormValues["id"])), p.nextRuleID("wg")),
			Enabled:     true,
			Word:        word,
			Action:      act,
			Replacement: repl,
		}
		p.mu.Lock()
		p.policy.WordGuardRules = append(p.policy.WordGuardRules, rule)
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("已添加敏感词守卫规则: "+word, sdui.ToneSuccess), nil

	case action == "toggle_word_guard" || strings.HasPrefix(action, "toggle_word_guard:"):
		targetID := strings.TrimSpace(strings.TrimPrefix(action, "toggle_word_guard:"))
		if action == "toggle_word_guard" {
			targetID = firstNonEmpty(asString(ev.FormValues["id"]), ev.ContextID)
		}
		p.mu.Lock()
		for i := range p.policy.WordGuardRules {
			if p.policy.WordGuardRules[i].ID == targetID {
				p.policy.WordGuardRules[i].Enabled = !p.policy.WordGuardRules[i].Enabled
				break
			}
		}
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("已切换敏感词规则状态", sdui.ToneSuccess), nil

	case action == "delete_word_guard" || strings.HasPrefix(action, "delete_word_guard:"):
		targetID := strings.TrimSpace(strings.TrimPrefix(action, "delete_word_guard:"))
		if action == "delete_word_guard" {
			targetID = firstNonEmpty(asString(ev.FormValues["id"]), ev.ContextID)
		}
		p.mu.Lock()
		p.policy.WordGuardRules = slices.DeleteFunc(p.policy.WordGuardRules, func(r WordGuardRule) bool { return r.ID == targetID })
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("已删除敏感词规则", sdui.ToneNeutral), nil

	case action == "reset_stats":
		p.mu.Lock()
		p.stats = defaultRulesStats()
		st := cloneStats(p.stats)
		p.mu.Unlock()
		if err := p.persistStats(ctx, host, st); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("规则命中计数已重置", sdui.ToneNeutral), nil

	default:
		root := p.buildRulesPage()
		return sdui.Response(&root), nil
	}
}

func (p *RequestRulesPlugin) buildRulesPage() sdui.UINode {
	pol, paramRules := p.snapshotConfig()
	st := p.snapshotStats()

	thinkIdx := 0
	switch pol.ThinkMode {
	case ThinkModeStrip:
		thinkIdx = 1
	case ThinkModeToReasoning:
		thinkIdx = 2
	}

	kpiGrid := sdui.Grid(4,
		sdui.KpiMetric("已处理请求", strconv.FormatInt(st.RequestsProcessed, 10), "on_ir_request 实时执行", sdui.ToneNeutral).WithID("rr-kpi-requests"),
		sdui.KpiMetric("参数改写命中", strconv.FormatInt(st.ParamOverridesApplied, 10), fmt.Sprintf("生效规则 %d 条", countEnabledParams(paramRules)), sdui.ToneAccent).WithID("rr-kpi-params"),
		sdui.KpiMetric("敏感词拦截 / 替换", fmt.Sprintf("%d / %d", st.WordGuardBlocked, st.WordGuardMasked), fmt.Sprintf("守卫规则 %d 条", len(pol.WordGuardRules)), toneForBlocks(st.WordGuardBlocked)).WithID("rr-kpi-wordguard"),
		sdui.KpiMetric("<think> 分块处理", strconv.FormatInt(st.ThinkChunksStripped+st.ThinkChunksConverted, 10), "当前模式: "+thinkModeLabel(pol.ThinkMode), sdui.ToneSuccess).WithID("rr-kpi-think"),
	).WithID("rr-kpi-grid")

	statusLabel := "已启用"
	statusTone := sdui.ToneSuccess
	if !pol.Enabled {
		statusLabel = "已暂停"
		statusTone = sdui.ToneWarning
	}

	policyCard := sdui.MesoCard("基础改写与思考标签策略",
		sdui.SettingRow("启用请求与流式规则引擎", "对网关请求执行参数覆写、系统提示词注入、敏感词守卫与 <think> 流式处理",
			sdui.Switch("enabled", pol.Enabled).WithAction("toggle_enabled").WithID("rr-enable-switch"),
		),
		sdui.Divider(),
		sdui.SettingRow("<think> 思考标签处理模式", "支持跨分片流式剥离 (strip) 或转为 canonical reasoning 事件 (to_reasoning)",
			sdui.Segmented("think_mode", []string{"关闭 (off)", "剥离 (strip)", "转为推理 (to_reasoning)"}, thinkModeLabel(pol.ThinkMode)).
				WithProp("value", thinkIdx).
				WithAction("set_think_mode").
				WithID("rr-think-mode-segmented"),
		),
		sdui.Divider(),
		sdui.SettingRow("全局系统提示词前缀", "自动前置到所有匹配请求的 System 块之前",
			sdui.Input("system_prompt_prefix", "可选：全局系统提示词前缀...", pol.SystemPromptPrefix).WithProp("width", 340).WithID("rr-sys-prefix-input"),
		),
		sdui.Divider(),
		sdui.SettingRow("全局系统提示词后缀", "自动追加到所有匹配请求的 System 块之后",
			sdui.Input("system_prompt_suffix", "可选：全局系统提示词后缀...", pol.SystemPromptSuffix).WithProp("width", 340).WithID("rr-sys-suffix-input"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.StatusPill(statusLabel, statusTone),
			sdui.Spacer(0),
			sdui.Button("重置命中计数", "reset_stats", sdui.ToneNeutral).WithID("rr-reset-stats-btn"),
			sdui.Button("保存基础配置", "save_config", sdui.ToneAccent).WithID("rr-save-config-btn"),
		),
	).WithID("rr-policy-card").WithTone(statusTone)

	paramChildren := []sdui.UINode{
		sdui.Row(
			sdui.Input("model_pattern", "模型匹配 (如 * 或 gpt-*)", "*").WithID("rr-param-model-input"),
			sdui.Select("op", []string{ParamOpSet, ParamOpDelete, ParamOpDefault}, ParamOpSet).WithID("rr-param-op-select"),
			sdui.Input("field", "sampling.temperature / extra.seed", "").WithID("rr-param-field-input"),
			sdui.Input("value", "值 (delete 留空)", "").WithID("rr-param-value-input"),
			sdui.Button("添加规则", "add_param_rule", sdui.ToneAccent).WithID("rr-add-param-btn"),
		),
	}
	if len(paramRules) == 0 {
		paramChildren = append(paramChildren, sdui.Text("当前未配置 param_override 参数覆写规则。").WithProp("muted", true))
	} else {
		for _, r := range paramRules {
			hits := st.RuleHits[r.ID]
			toggleLabel := "禁用"
			stateTone := sdui.ToneSuccess
			stateText := "启用"
			if !r.Enabled {
				toggleLabel = "启用"
				stateTone = sdui.ToneNeutral
				stateText = "停用"
			}
			desc := fmt.Sprintf("[%s] %s %s = %s", r.ModelPattern, r.Op, r.Field, formatParamValue(r.Value))
			if r.Op == ParamOpDelete {
				desc = fmt.Sprintf("[%s] delete %s", r.ModelPattern, r.Field)
			}
			paramChildren = append(paramChildren, sdui.Row(
				sdui.Badge(stateText, stateTone),
				sdui.Text(desc).WithProp("variant", "mono"),
				sdui.Spacer(0),
				sdui.Badge(fmt.Sprintf("命中 %d", hits), toneForHits(hits)),
				sdui.Button(toggleLabel, "toggle_param_rule:"+r.ID, sdui.ToneNeutral),
				sdui.Button("删除", "delete_param_rule:"+r.ID, sdui.ToneDanger),
			).WithID("rr-param-row-"+r.ID))
		}
	}
	paramCard := sdui.MesoCard("请求参数覆写规则 (param_override)", paramChildren...).WithID("rr-param-rules-card")

	sysChildren := []sdui.UINode{
		sdui.Row(
			sdui.Input("sys_model_pattern", "模型匹配 (如 claude-*)", "*").WithID("rr-sys-model-input"),
			sdui.Select("sys_position", []string{SystemPosPrefix, SystemPosSuffix}, SystemPosPrefix).WithID("rr-sys-pos-select"),
			sdui.Input("sys_text", "按模型注入的系统提示词...", "").WithID("rr-sys-text-input"),
			sdui.Button("添加提示词规则", "add_system_rule", sdui.ToneAccent).WithID("rr-add-sys-btn"),
		),
	}
	if len(pol.SystemPromptRules) == 0 {
		sysChildren = append(sysChildren, sdui.Text("当前未配置按模型系统提示词规则。").WithProp("muted", true))
	} else {
		for _, r := range pol.SystemPromptRules {
			hits := st.RuleHits[r.ID]
			toggleLabel := "禁用"
			if !r.Enabled {
				toggleLabel = "启用"
			}
			sysChildren = append(sysChildren, sdui.Row(
				sdui.Badge(r.Position, sdui.ToneAccent),
				sdui.Text(fmt.Sprintf("[%s] %s", r.ModelPattern, truncateRunes(r.Text, 64))).WithProp("variant", "mono"),
				sdui.Spacer(0),
				sdui.Badge(fmt.Sprintf("命中 %d", hits), toneForHits(hits)),
				sdui.Button(toggleLabel, "toggle_system_rule:"+r.ID, sdui.ToneNeutral),
				sdui.Button("删除", "delete_system_rule:"+r.ID, sdui.ToneDanger),
			).WithID("rr-sys-row-"+r.ID))
		}
	}
	sysCard := sdui.MesoCard("按模型系统提示词注入 (system_prompt)", sysChildren...).WithID("rr-sysprompt-card")

	wgChildren := []sdui.UINode{
		sdui.Row(
			sdui.Input("wg_word", "输入敏感词...", "").WithID("rr-wg-word-input"),
			sdui.Select("wg_action", []string{WordActionBlock, WordActionMask}, WordActionMask).WithID("rr-wg-action-select"),
			sdui.Input("wg_replacement", "替换词 (默认 [REDACTED])", DefaultWordReplacement).WithID("rr-wg-repl-input"),
			sdui.Button("添加守卫词", "add_word_guard", sdui.ToneAccent).WithID("rr-add-wg-btn"),
		),
	}
	if len(pol.WordGuardRules) == 0 {
		wgChildren = append(wgChildren, sdui.Text("当前未配置敏感词守卫规则。").WithProp("muted", true))
	} else {
		for _, r := range pol.WordGuardRules {
			hits := st.RuleHits[r.ID]
			actTone := sdui.ToneWarning
			if r.Action == WordActionBlock {
				actTone = sdui.ToneDanger
			}
			toggleLabel := "禁用"
			if !r.Enabled {
				toggleLabel = "启用"
			}
			label := r.Word
			if r.Action == WordActionMask {
				label = fmt.Sprintf("%s -> %s", r.Word, firstNonEmpty(r.Replacement, DefaultWordReplacement))
			}
			wgChildren = append(wgChildren, sdui.Row(
				sdui.Badge(r.Action, actTone),
				sdui.Text(label).WithProp("variant", "mono"),
				sdui.Spacer(0),
				sdui.Badge(fmt.Sprintf("命中 %d", hits), toneForHits(hits)),
				sdui.Button(toggleLabel, "toggle_word_guard:"+r.ID, sdui.ToneNeutral),
				sdui.Button("删除", "delete_word_guard:"+r.ID, sdui.ToneDanger),
			).WithID("rr-wg-row-"+r.ID))
		}
	}
	wgCard := sdui.MesoCard("敏感词守卫 (word_guard)", wgChildren...).WithID("rr-wordguard-card")

	hitCols := []sdui.TableColumnSpec{
		{ID: "timestamp", TitleZh: "时间", TitleEn: "Time", Width: 155, Renderer: "text"},
		{ID: "stage", TitleZh: "阶段", TitleEn: "Stage", Width: 110, Renderer: "text"},
		{ID: "model", TitleZh: "模型", TitleEn: "Model", Width: 130, Renderer: "text"},
		{ID: "category", TitleZh: "规则类型", TitleEn: "Category", Width: 120, Renderer: "text"},
		{ID: "detail", TitleZh: "执行详情", TitleEn: "Detail", Renderer: "text"},
	}
	hitRows := make([]map[string]any, 0, len(st.RecentHits))
	for _, rec := range st.RecentHits {
		hitRows = append(hitRows, map[string]any{
			"timestamp": rec.Timestamp,
			"stage":     rec.Stage,
			"model":     firstNonEmpty(rec.Model, "—"),
			"category":  rec.Category,
			"detail":    rec.Detail,
		})
	}
	hitsCard := sdui.MesoCard("最近规则执行记录",
		sdui.DataTable(hitCols, hitRows).WithID("rr-hits-table"),
	).WithID("rr-hits-card")

	return sdui.Column(
		kpiGrid,
		policyCard,
		paramCard,
		sysCard,
		wgCard,
		hitsCard,
	).WithID("rr-rules-root").WithProp("gap", 12)
}

func (p *RequestRulesPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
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

func (p *RequestRulesPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollectionRules, kvKeyPolicy); err == nil && found && len(raw) > 0 {
		var pol RulesPolicy
		if json.Unmarshal(raw, &pol) == nil {
			if normalizeThinkMode(pol.ThinkMode) == "" {
				pol.ThinkMode = ThinkModeOff
			}
			if pol.SystemPromptRules == nil {
				pol.SystemPromptRules = []SystemPromptRule{}
			}
			if pol.WordGuardRules == nil {
				pol.WordGuardRules = []WordGuardRule{}
			}
			p.mu.Lock()
			p.policy = pol
			p.mu.Unlock()
		}
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollectionRules, kvKeyParamOverrides); err == nil && found && len(raw) > 0 {
		var rules []ParamOverrideRule
		if json.Unmarshal(raw, &rules) == nil {
			p.mu.Lock()
			p.paramRules = rules
			p.mu.Unlock()
		}
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollectionRules, kvKeyStats); err == nil && found && len(raw) > 0 {
		var st RulesStats
		if json.Unmarshal(raw, &st) == nil {
			if st.RuleHits == nil {
				st.RuleHits = make(map[string]int64)
			}
			if st.RecentHits == nil {
				st.RecentHits = []RuleHitRecord{}
			}
			p.mu.Lock()
			p.stats = st
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.loaded = true
	p.mu.Unlock()
}

func (p *RequestRulesPlugin) persistPolicy(ctx context.Context, host *sidecar.HostClient, pol RulesPolicy) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(pol)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionRules, kvKeyPolicy, b, nil, 0)
	return err
}

func (p *RequestRulesPlugin) persistParamRules(ctx context.Context, host *sidecar.HostClient, rules []ParamOverrideRule) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(rules)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionRules, kvKeyParamOverrides, b, nil, 0)
	return err
}

func (p *RequestRulesPlugin) persistStats(ctx context.Context, host *sidecar.HostClient, st RulesStats) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionRules, kvKeyStats, b, nil, 0)
	return err
}

func (p *RequestRulesPlugin) recordStat(ctx context.Context, host *sidecar.HostClient, fn func(*RulesStats)) {
	p.mu.Lock()
	if p.stats.RuleHits == nil {
		p.stats.RuleHits = make(map[string]int64)
	}
	fn(&p.stats)
	st := cloneStats(p.stats)
	p.mu.Unlock()

	if host != nil {
		_ = p.persistStats(ctx, host, st)
	}
}

func (p *RequestRulesPlugin) snapshotConfig() (RulesPolicy, []ParamOverrideRule) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return clonePolicy(p.policy), cloneParamRules(p.paramRules)
}

func (p *RequestRulesPlugin) snapshotStats() RulesStats {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return cloneStats(p.stats)
}

func (p *RequestRulesPlugin) nextRuleID(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UTC().UnixMilli(), p.seq.Add(1))
}

func clonePolicy(pol RulesPolicy) RulesPolicy {
	cp := pol
	cp.SystemPromptRules = append([]SystemPromptRule(nil), pol.SystemPromptRules...)
	cp.WordGuardRules = append([]WordGuardRule(nil), pol.WordGuardRules...)
	return cp
}

func cloneParamRules(rules []ParamOverrideRule) []ParamOverrideRule {
	return append([]ParamOverrideRule(nil), rules...)
}

func cloneStats(st RulesStats) RulesStats {
	cp := st
	cp.RuleHits = make(map[string]int64, len(st.RuleHits))
	for k, v := range st.RuleHits {
		cp.RuleHits[k] = v
	}
	cp.RecentHits = append([]RuleHitRecord(nil), st.RecentHits...)
	return cp
}

func appendHit(st *RulesStats, rec RuleHitRecord) {
	st.RecentHits = append([]RuleHitRecord{rec}, st.RecentHits...)
	if len(st.RecentHits) > maxRecentRuleHits {
		st.RecentHits = st.RecentHits[:maxRecentRuleHits]
	}
}

func streamKeyFromEvent(ev *sidecar.IREvent, meta map[string]any) string {
	if meta != nil {
		if id := strings.TrimSpace(asString(meta["request_id"])); id != "" {
			return id
		}
		if id := strings.TrimSpace(asString(meta["stream_id"])); id != "" {
			return id
		}
	}
	if ev != nil && strings.TrimSpace(ev.ResponseID) != "" {
		return strings.TrimSpace(ev.ResponseID)
	}
	return "default"
}

func extractThinkModeFromForm(vals map[string]any) string {
	if vals == nil {
		return ""
	}
	for _, key := range []string{"think_mode_label", "think_mode"} {
		if m := normalizeThinkMode(asString(vals[key])); m != "" {
			return m
		}
	}
	switch v := vals["think_mode"].(type) {
	case int:
		return thinkModeFromIndex(v)
	case float64:
		return thinkModeFromIndex(int(v))
	}
	return ""
}

func thinkModeFromIndex(idx int) string {
	switch idx {
	case 0:
		return ThinkModeOff
	case 1:
		return ThinkModeStrip
	case 2:
		return ThinkModeToReasoning
	default:
		return ""
	}
}

func thinkModeLabel(mode string) string {
	switch normalizeThinkMode(mode) {
	case ThinkModeStrip:
		return "剥离 (strip)"
	case ThinkModeToReasoning:
		return "转为推理 (to_reasoning)"
	default:
		return "关闭 (off)"
	}
}

func countEnabledParams(rules []ParamOverrideRule) int {
	n := 0
	for _, r := range rules {
		if r.Enabled {
			n++
		}
	}
	return n
}

func toneForHits(hits int64) sdui.Tone {
	if hits > 0 {
		return sdui.ToneAccent
	}
	return sdui.ToneNeutral
}

func toneForBlocks(blocks int64) sdui.Tone {
	if blocks > 0 {
		return sdui.ToneDanger
	}
	return sdui.ToneNeutral
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
