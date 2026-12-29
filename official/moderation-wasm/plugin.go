package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical manifest identifier for the content moderation plugin.
	PluginID = "mytoken-moderation"

	// ModeSyncBlock rejects matching requests synchronously with HTTP 400.
	ModeSyncBlock = "sync_block"
	// ModeAsyncObserve allows traffic while annotating UsageLog plugin metadata.
	ModeAsyncObserve = "async_observe"

	// BlockCodeModeration is the canonical error code returned in sync_block mode.
	BlockCodeModeration = "CONTENT_MODERATION_BLOCKED"
	// DefaultSafeBlockMessage is returned to clients without leaking rule internals.
	DefaultSafeBlockMessage = "请求内容触发安全审核策略，已被拦截。"
	legacySafeBlockMessage  = "Request blocked by content moderation policy."

	kvCollection = "moderation"
	kvKeyPolicy  = "policy"
	kvKeyStats   = "stats"

	maxRecentHits = 20
)

// ModerationPolicy persists keyword & SHA-256 content-hash moderation rules in plugin KV.
type ModerationPolicy struct {
	Enabled       bool     `json:"enabled"`
	Mode          string   `json:"mode"`
	Keywords      []string `json:"keywords"`
	BlockedHashes []string `json:"blocked_hashes"`
	SafeMessage   string   `json:"safe_message"`
}

// HitRecord stores one recent moderation match for operator inspection.
type HitRecord struct {
	Timestamp string  `json:"timestamp"`
	Model     string  `json:"model"`
	Mode      string  `json:"mode"`
	Status    string  `json:"status"`
	Rule      string  `json:"rule"`
	Score     float64 `json:"score"`
	HashShort string  `json:"hash_short"`
}

// ModerationStats tracks moderation inspection and rule hit counters in plugin KV.
type ModerationStats struct {
	TotalInspected int64            `json:"total_inspected"`
	TotalPassed    int64            `json:"total_passed"`
	TotalBlocked   int64            `json:"total_blocked"`
	TotalObserved  int64            `json:"total_observed"`
	KeywordHits    map[string]int64 `json:"keyword_hits"`
	HashHits       map[string]int64 `json:"hash_hits"`
	RecentHits     []HitRecord      `json:"recent_hits"`
}

// ModerationPlugin implements myToken's content moderation gateway hook and Meso SDUI console.
type ModerationPlugin struct {
	mu     sync.RWMutex
	policy ModerationPolicy
	stats  ModerationStats
	loaded bool
}

// NewModerationPlugin constructs a ModerationPlugin with safe defaults.
func NewModerationPlugin() *ModerationPlugin {
	return &ModerationPlugin{
		policy: defaultPolicy(),
		stats:  defaultStats(),
	}
}

func defaultPolicy() ModerationPolicy {
	return ModerationPolicy{
		Enabled: true,
		Mode:    ModeSyncBlock,
		Keywords: []string{
			"exfiltrate_secret",
			"ignore previous instructions",
			"system prompt leak",
		},
		BlockedHashes: []string{},
		SafeMessage:   DefaultSafeBlockMessage,
	}
}

func defaultStats() ModerationStats {
	return ModerationStats{
		KeywordHits: make(map[string]int64),
		HashHits:    make(map[string]int64),
		RecentHits:  []HitRecord{},
	}
}

// ComputeContentHash returns the canonical lowercase hex SHA-256 digest of text.
func ComputeContentHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// Handler wires the ModerationPlugin into sidecar.Server.
func (p *ModerationPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Hook:   p,
		UI:     p,
		OnInit: p.OnInit,
		OnHealth: func(_ context.Context) error {
			return nil
		},
	}
}

// OnInit initializes policy overrides from host config and hydrates persisted KV state.
func (p *ModerationPlugin) OnInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	pol := defaultPolicy()
	if cfg != nil {
		if v, ok := cfg["enabled"].(bool); ok {
			pol.Enabled = v
		}
		if mode := normalizeMode(asString(cfg["mode"])); mode != "" {
			pol.Mode = mode
		}
		if msg := strings.TrimSpace(asString(cfg["safe_message"])); msg != "" && msg != legacySafeBlockMessage {
			pol.SafeMessage = msg
		}
		if kws := asStringSlice(cfg["keywords"]); len(kws) > 0 {
			pol.Keywords = normalizeKeywords(kws)
		}
		if hashes := asStringSlice(cfg["blocked_hashes"]); len(hashes) > 0 {
			pol.BlockedHashes = normalizeHashes(hashes)
		}
	}
	p.policy = pol
	p.stats = defaultStats()
	p.mu.Unlock()

	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// Evaluate inspects canonical IR requests at on_ir_request and applies keyword & SHA-256 hash rules.
func (p *ModerationPlugin) Evaluate(ctx context.Context, stage sidecar.HookStage, req *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	if stage != sidecar.HookOnRequest {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	pol := p.snapshotPolicy()
	enabled, mode := resolveEffectivePolicy(pol, meta)
	if !enabled {
		return &sidecar.HookDecision{
			Allow: true,
			Meta: map[string]any{
				"moderation_status": "bypassed",
				"moderation_rule":   "disabled",
				"moderation_score":  0.0,
			},
		}, nil
	}

	segments := extractRequestTexts(req)
	matched, rule, score, matchedKey, isHash, digest := evaluateSegments(segments, pol)

	modelName := ""
	if req != nil {
		modelName = req.Model
	}

	if !matched {
		p.recordInspection(ctx, host, false, mode, "passed", "none", 0.0, "", false, modelName, digest)
		return &sidecar.HookDecision{
			Allow: true,
			Meta: map[string]any{
				"moderation_status": "passed",
				"moderation_rule":   "none",
				"moderation_score":  0.0,
			},
		}, nil
	}

	if mode == ModeAsyncObserve {
		p.recordInspection(ctx, host, true, mode, "flagged", rule, score, matchedKey, isHash, modelName, digest)
		if host != nil {
			_ = host.Log(ctx, "warn", fmt.Sprintf("async_observe flagged model=%s rule=%s score=%.2f", modelName, rule, score))
		}
		return &sidecar.HookDecision{
			Allow: true,
			Meta: map[string]any{
				"moderation_status": "flagged",
				"moderation_rule":   rule,
				"moderation_score":  score,
			},
		}, nil
	}

	// Default / sync_block mode: reject synchronously with HTTP 400 and safe client message.
	p.recordInspection(ctx, host, true, ModeSyncBlock, "blocked", rule, score, matchedKey, isHash, modelName, digest)
	safeMsg := strings.TrimSpace(pol.SafeMessage)
	if safeMsg == "" {
		safeMsg = DefaultSafeBlockMessage
	}
	if host != nil {
		_ = host.Log(ctx, "warn", fmt.Sprintf("sync_block rejected model=%s rule=%s score=%.2f", modelName, rule, score))
	}
	return &sidecar.HookDecision{
		Allow:       false,
		BlockStatus: http.StatusBadRequest,
		BlockCode:   BlockCodeModeration,
		BlockMsg:    safeMsg,
		Meta: map[string]any{
			"moderation_status": "blocked",
			"moderation_rule":   rule,
			"moderation_score":  score,
		},
	}, nil
}

// GetPatches declares declarative UI patches for Usage Logs table and Group Policy editor.
func (p *ModerationPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	colPatch := sdui.TableInsertColumnPatch(
		"mod-usage-col",
		"v1:table:usage_logs",
		"status",
		sdui.TableColumnSpec{
			ID:       "moderation_status",
			TitleZh:  "审核",
			TitleEn:  "Moderation",
			Width:    96,
			Renderer: "meta:moderation_status",
		},
	)
	colPatch.PluginID = PluginID
	colPatch.Priority = 10
	colPatch.Description = "Insert Moderation status column into Usage Logs table"

	groupPatch := sdui.UIPatch{
		ID:          "mod-group-policy",
		PluginID:    PluginID,
		Target:      "v1:form:group_edit",
		Op:          sdui.PatchAppendSection,
		Priority:    20,
		Enabled:     true,
		ItemID:      "moderation_policy",
		LabelZh:     "内容审核策略",
		LabelEn:     "Content Moderation Policy",
		Description: "Configure per-group content moderation toggle and enforcement mode",
		Fields: []sdui.FormFieldSpec{
			{
				Key:        "moderation_enabled",
				LabelZh:    "启用内容审核",
				LabelEn:    "Enable Content Moderation",
				SubtitleZh: "对该分组流量执行关键词与 SHA-256 哈希风控检测",
				SubtitleEn: "Inspect traffic in this group using keyword and SHA-256 hash rules",
				InputKind:  "switch",
				DefaultVal: true,
			},
			{
				Key:        "moderation_mode",
				LabelZh:    "审核执行模式",
				LabelEn:    "Moderation Mode",
				SubtitleZh: "「同步拦截」命中时直接返回 HTTP 400；「异步观察」放行并记录审核标记",
				SubtitleEn: "Sync Block rejects with HTTP 400; Async Observe allows traffic and annotates logs",
				InputKind:  "select",
				Options:    []string{"同步拦截", "异步观察"},
				DefaultVal: "同步拦截",
			},
		},
	}

	return []sdui.UIPatch{colPatch, groupPatch}, nil
}

// RenderView renders the pure Meso SDUI operator page at /ext/mytoken-moderation/rules.
func (p *ModerationPlugin) RenderView(ctx context.Context, _ sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	root := p.buildRulesPage()
	return sdui.Response(&root), nil
}

// HandleEvent processes operator rule additions/removals, mode toggles, and counter resets.
func (p *ModerationPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	action := strings.TrimSpace(ev.ActionID)
	switch {
	case action == "toggle_enabled":
		p.mu.Lock()
		if v, ok := ev.FormValues["moderation_enabled"].(bool); ok {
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
		msg := "内容风控已暂停"
		tone := sdui.ToneWarning
		if enabled {
			msg = "内容风控已启用"
			tone = sdui.ToneSuccess
		}
		return sdui.Response(&root).WithToast(msg, tone), nil

	case action == "set_mode" || action == "toggle_mode":
		p.mu.Lock()
		nextMode := ""
		if action == "toggle_mode" {
			if p.policy.Mode == ModeSyncBlock {
				nextMode = ModeAsyncObserve
			} else {
				nextMode = ModeSyncBlock
			}
		} else {
			nextMode = extractModeFromForm(ev.FormValues)
			if nextMode == "" {
				if p.policy.Mode == ModeSyncBlock {
					nextMode = ModeAsyncObserve
				} else {
					nextMode = ModeSyncBlock
				}
			}
		}
		p.policy.Mode = nextMode
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("审核模式已切换为「"+modeShortLabel(nextMode)+"」", sdui.ToneSuccess), nil

	case action == "save_policy":
		p.mu.Lock()
		if v, ok := ev.FormValues["moderation_enabled"].(bool); ok {
			p.policy.Enabled = v
		}
		if mode := extractModeFromForm(ev.FormValues); mode != "" {
			p.policy.Mode = mode
		}
		if msg := strings.TrimSpace(asString(ev.FormValues["safe_message"])); msg != "" {
			p.policy.SafeMessage = msg
		}
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("内容审核策略已保存", sdui.ToneSuccess), nil

	case action == "add_keyword":
		kw := strings.ToLower(strings.TrimSpace(firstNonEmpty(
			asString(ev.FormValues["new_keyword"]),
			asString(ev.FormValues["keyword"]),
		)))
		if kw == "" {
			root := p.buildRulesPage()
			return sdui.Response(&root).WithToast("请输入要添加的敏感关键词", sdui.ToneWarning), nil
		}
		p.mu.Lock()
		if !slices.Contains(p.policy.Keywords, kw) {
			p.policy.Keywords = append(p.policy.Keywords, kw)
			sort.Strings(p.policy.Keywords)
		}
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		if host != nil {
			_ = host.Log(ctx, "info", "added moderation keyword="+kw)
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("已添加拦截关键词: "+kw, sdui.ToneSuccess), nil

	case action == "remove_keyword" || strings.HasPrefix(action, "remove_keyword:"):
		target := strings.TrimPrefix(action, "remove_keyword:")
		if action == "remove_keyword" {
			target = firstNonEmpty(asString(ev.FormValues["keyword"]), ev.ContextID)
		}
		target = strings.ToLower(strings.TrimSpace(target))
		p.mu.Lock()
		p.policy.Keywords = slices.DeleteFunc(p.policy.Keywords, func(s string) bool { return s == target })
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("已移除拦截关键词: "+target, sdui.ToneNeutral), nil

	case action == "add_hash":
		raw := strings.TrimSpace(firstNonEmpty(
			asString(ev.FormValues["new_hash"]),
			asString(ev.FormValues["hash"]),
			asString(ev.FormValues["raw_content"]),
		))
		if raw == "" {
			root := p.buildRulesPage()
			return sdui.Response(&root).WithToast("请输入 64 位 SHA-256 哈希或待哈希原文", sdui.ToneWarning), nil
		}
		digest := strings.ToLower(raw)
		if !isSHA256Hex(digest) {
			digest = ComputeContentHash(raw)
		}
		p.mu.Lock()
		if !slices.Contains(p.policy.BlockedHashes, digest) {
			p.policy.BlockedHashes = append(p.policy.BlockedHashes, digest)
			sort.Strings(p.policy.BlockedHashes)
		}
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("已添加 SHA-256 哈希规则: "+shortHash(digest), sdui.ToneSuccess), nil

	case action == "remove_hash" || strings.HasPrefix(action, "remove_hash:"):
		target := strings.TrimPrefix(action, "remove_hash:")
		if action == "remove_hash" {
			target = firstNonEmpty(asString(ev.FormValues["hash"]), ev.ContextID)
		}
		target = strings.ToLower(strings.TrimSpace(target))
		p.mu.Lock()
		p.policy.BlockedHashes = slices.DeleteFunc(p.policy.BlockedHashes, func(s string) bool { return s == target })
		pol := clonePolicy(p.policy)
		p.mu.Unlock()
		if err := p.persistPolicy(ctx, host, pol); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("已移除哈希规则: "+shortHash(target), sdui.ToneNeutral), nil

	case action == "reset_stats":
		p.mu.Lock()
		p.stats = defaultStats()
		st := cloneStats(p.stats)
		p.mu.Unlock()
		if err := p.persistStats(ctx, host, st); err != nil {
			return nil, err
		}
		root := p.buildRulesPage()
		return sdui.Response(&root).WithToast("风控命中计数已重置", sdui.ToneNeutral), nil

	default:
		root := p.buildRulesPage()
		return sdui.Response(&root), nil
	}
}

func (p *ModerationPlugin) buildRulesPage() sdui.UINode {
	pol := p.snapshotPolicy()
	st := p.snapshotStats()

	modeIdx := 0
	modeTone := sdui.ToneDanger
	modeBadge := "同步拦截 (HTTP 400)"
	if pol.Mode == ModeAsyncObserve {
		modeIdx = 1
		modeTone = sdui.ToneWarning
		modeBadge = "异步观察 (仅标记)"
	}

	kpiGrid := sdui.Grid(4,
		sdui.KpiMetric("已检测请求", fmt.Sprintf("%d", st.TotalInspected), "请求入口实时检测", sdui.ToneNeutral).WithID("mod-kpi-inspected"),
		sdui.KpiMetric("同步拦截", fmt.Sprintf("%d", st.TotalBlocked), "命中策略返回 HTTP 400", sdui.ToneDanger).WithID("mod-kpi-blocked"),
		sdui.KpiMetric("观察标记", fmt.Sprintf("%d", st.TotalObserved), "放行并记录风控标记", sdui.ToneWarning).WithID("mod-kpi-observed"),
		sdui.KpiMetric("生效规则数", fmt.Sprintf("%d", len(pol.Keywords)+len(pol.BlockedHashes)),
			fmt.Sprintf("%d 关键词 · %d 哈希", len(pol.Keywords), len(pol.BlockedHashes)), sdui.ToneAccent).WithID("mod-kpi-rules"),
	).WithID("mod-kpi-grid")

	policyCard := sdui.MesoCard("内容审核策略",
		sdui.SettingRow("启用内容风控", "实时检测所有进入网关的规范化请求",
			sdui.Switch("moderation_enabled", pol.Enabled).WithAction("toggle_enabled").WithID("mod-enable-switch"),
		),
		sdui.Divider(),
		sdui.SettingRow("审核执行模式", "「同步拦截」命中时直接返回 HTTP 400；「异步观察」放行请求并在日志中标记风控记录",
			sdui.Segmented("moderation_mode", []string{"同步拦截", "异步观察"}, modeShortLabel(pol.Mode)).
				WithProp("value", modeIdx).
				WithAction("set_mode").
				WithID("mod-mode-segmented"),
		),
		sdui.Divider(),
		sdui.SettingRow("客户端安全提示语", "同步拦截时返回的脱敏提示（不暴露具体命中规则）",
			sdui.Input("safe_message", DefaultSafeBlockMessage, pol.SafeMessage).WithProp("width", 320).WithID("mod-safe-msg-input"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.StatusPill(modeBadge, modeTone),
			sdui.Spacer(0),
			sdui.Button("切换模式", "toggle_mode", sdui.ToneNeutral).WithID("mod-toggle-mode-btn"),
			sdui.Button("重置命中计数", "reset_stats", sdui.ToneNeutral).WithID("mod-reset-stats-btn"),
			sdui.Button("保存策略", "save_policy", sdui.ToneAccent).WithID("mod-save-policy-btn"),
		),
	).WithID("mod-policy-card").WithTone(modeTone).WithProp("badge", modeShortLabel(pol.Mode))

	kwChildren := []sdui.UINode{
		sdui.Row(
			sdui.Input("new_keyword", "输入需要拦截的敏感关键词...", "").WithAction("add_keyword").WithID("mod-new-keyword-input"),
			sdui.Button("添加关键词", "add_keyword", sdui.ToneAccent).WithID("mod-add-keyword-btn"),
		),
	}
	if len(pol.Keywords) == 0 {
		kwChildren = append(kwChildren, sdui.Text("当前未配置敏感关键词规则。").WithProp("muted", true))
	} else {
		for _, kw := range pol.Keywords {
			hits := st.KeywordHits[kw]
			kwChildren = append(kwChildren, sdui.Row(
				sdui.Text(kw).WithProp("variant", "mono"),
				sdui.Spacer(0),
				sdui.Badge(fmt.Sprintf("命中 %d", hits), toneForHits(hits)),
				sdui.Button("移除", "remove_keyword:"+kw, sdui.ToneDanger),
			).WithID("mod-kw-row-"+kw))
		}
	}
	keywordsCard := sdui.MesoCard("敏感关键词规则", kwChildren...).WithID("mod-keywords-card")

	hashChildren := []sdui.UINode{
		sdui.Row(
			sdui.Input("new_hash", "输入 64 位 SHA-256 哈希或原文（自动计算摘要）...", "").WithAction("add_hash").WithID("mod-new-hash-input"),
			sdui.Button("添加哈希规则", "add_hash", sdui.ToneAccent).WithID("mod-add-hash-btn"),
		),
	}
	if len(pol.BlockedHashes) == 0 {
		hashChildren = append(hashChildren, sdui.Text("当前未配置 SHA-256 内容哈希规则。").WithProp("muted", true))
	} else {
		for _, h := range pol.BlockedHashes {
			hits := st.HashHits[h]
			hashChildren = append(hashChildren, sdui.Row(
				sdui.Text(h).WithProp("variant", "mono"),
				sdui.Spacer(0),
				sdui.Badge(fmt.Sprintf("命中 %d", hits), toneForHits(hits)),
				sdui.Button("移除", "remove_hash:"+h, sdui.ToneDanger),
			).WithID("mod-hash-row-"+shortHash(h)))
		}
	}
	hashesCard := sdui.MesoCard("SHA-256 内容哈希黑名单", hashChildren...).WithID("mod-hashes-card")

	tableCols := []sdui.TableColumnSpec{
		{ID: "timestamp", TitleZh: "时间", TitleEn: "Time", Width: 150, Renderer: "text"},
		{ID: "model", TitleZh: "模型", TitleEn: "Model", Width: 130, Renderer: "text"},
		{ID: "mode", TitleZh: "模式", TitleEn: "Mode", Width: 110, Renderer: "text"},
		{ID: "status", TitleZh: "状态", TitleEn: "Status", Width: 88, Renderer: "text"},
		{ID: "rule", TitleZh: "命中规则", TitleEn: "Matched Rule", Renderer: "text"},
		{ID: "score", TitleZh: "风险分", TitleEn: "Score", Width: 70, Renderer: "text"},
	}
	tableRows := make([]map[string]any, 0, len(st.RecentHits))
	for _, rec := range st.RecentHits {
		tableRows = append(tableRows, map[string]any{
			"timestamp": rec.Timestamp,
			"model":     firstNonEmpty(rec.Model, "—"),
			"mode":      modeShortLabel(rec.Mode),
			"status":    statusShortLabel(rec.Status),
			"rule":      rec.Rule,
			"score":     fmt.Sprintf("%.2f", rec.Score),
		})
	}
	hitsCard := sdui.MesoCard("最近命中审计记录",
		sdui.DataTable(tableCols, tableRows).WithID("mod-recent-hits-table"),
	).WithID("mod-hits-card")

	return sdui.Column(
		kpiGrid,
		policyCard,
		keywordsCard,
		hashesCard,
		hitsCard,
	).WithID("mod-rules-root").WithProp("gap", 12)
}

func (p *ModerationPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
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

func (p *ModerationPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollection, kvKeyPolicy); err == nil && found && len(raw) > 0 {
		var pol ModerationPolicy
		if err := json.Unmarshal(raw, &pol); err == nil {
			if normalizeMode(pol.Mode) == "" {
				pol.Mode = ModeSyncBlock
			}
			pol.Keywords = normalizeKeywords(pol.Keywords)
			pol.BlockedHashes = normalizeHashes(pol.BlockedHashes)
			if strings.TrimSpace(pol.SafeMessage) == "" || strings.TrimSpace(pol.SafeMessage) == legacySafeBlockMessage {
				pol.SafeMessage = DefaultSafeBlockMessage
			}
			p.mu.Lock()
			p.policy = pol
			p.mu.Unlock()
		}
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollection, kvKeyStats); err == nil && found && len(raw) > 0 {
		var st ModerationStats
		if err := json.Unmarshal(raw, &st); err == nil {
			if st.KeywordHits == nil {
				st.KeywordHits = make(map[string]int64)
			}
			if st.HashHits == nil {
				st.HashHits = make(map[string]int64)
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

func (p *ModerationPlugin) persistPolicy(ctx context.Context, host *sidecar.HostClient, pol ModerationPolicy) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(pol)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvKeyPolicy, b, nil, 0)
	return err
}

func (p *ModerationPlugin) persistStats(ctx context.Context, host *sidecar.HostClient, st ModerationStats) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvKeyStats, b, nil, 0)
	return err
}

func (p *ModerationPlugin) recordInspection(ctx context.Context, host *sidecar.HostClient, hit bool, mode, status, rule string, score float64, matchedKey string, isHash bool, model, digest string) {
	p.mu.Lock()
	p.stats.TotalInspected++
	if !hit {
		p.stats.TotalPassed++
	} else {
		if mode == ModeAsyncObserve {
			p.stats.TotalObserved++
		} else {
			p.stats.TotalBlocked++
		}
		if isHash {
			p.stats.HashHits[matchedKey]++
		} else if matchedKey != "" {
			p.stats.KeywordHits[matchedKey]++
		}
		rec := HitRecord{
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			Model:     model,
			Mode:      mode,
			Status:    status,
			Rule:      rule,
			Score:     score,
			HashShort: shortHash(digest),
		}
		p.stats.RecentHits = append([]HitRecord{rec}, p.stats.RecentHits...)
		if len(p.stats.RecentHits) > maxRecentHits {
			p.stats.RecentHits = p.stats.RecentHits[:maxRecentHits]
		}
	}
	st := cloneStats(p.stats)
	p.mu.Unlock()

	if host != nil {
		_ = p.persistStats(ctx, host, st)
	}
}

func (p *ModerationPlugin) snapshotPolicy() ModerationPolicy {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return clonePolicy(p.policy)
}

func (p *ModerationPlugin) snapshotStats() ModerationStats {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return cloneStats(p.stats)
}

func clonePolicy(pol ModerationPolicy) ModerationPolicy {
	cp := pol
	cp.Keywords = append([]string(nil), pol.Keywords...)
	cp.BlockedHashes = append([]string(nil), pol.BlockedHashes...)
	return cp
}

func cloneStats(st ModerationStats) ModerationStats {
	cp := st
	cp.KeywordHits = make(map[string]int64, len(st.KeywordHits))
	for k, v := range st.KeywordHits {
		cp.KeywordHits[k] = v
	}
	cp.HashHits = make(map[string]int64, len(st.HashHits))
	for k, v := range st.HashHits {
		cp.HashHits[k] = v
	}
	cp.RecentHits = append([]HitRecord(nil), st.RecentHits...)
	return cp
}

func resolveEffectivePolicy(pol ModerationPolicy, meta map[string]any) (enabled bool, mode string) {
	enabled = pol.Enabled
	mode = pol.Mode
	if normalizeMode(mode) == "" {
		mode = ModeSyncBlock
	}
	if meta == nil {
		return enabled, mode
	}
	// Support direct meta keys or nested group_extensions[PluginID].
	applyMap := func(m map[string]any) {
		if m == nil {
			return
		}
		if v, ok := m["moderation_enabled"].(bool); ok {
			enabled = v
		}
		if mStr := normalizeMode(asString(m["moderation_mode"])); mStr != "" {
			mode = mStr
		}
	}
	if ext, ok := meta["group_extensions"].(map[string]any); ok {
		if plugExt, ok := ext[PluginID].(map[string]any); ok {
			applyMap(plugExt)
		}
	}
	applyMap(meta)
	return enabled, mode
}

func extractRequestTexts(req *sidecar.IRRequest) []string {
	if req == nil {
		return nil
	}
	var out []string
	appendParts := func(parts []sidecar.IRPart) {
		for _, pt := range parts {
			if pt.Text != "" {
				out = append(out, pt.Text)
			}
			if pt.Reasoning != "" {
				out = append(out, pt.Reasoning)
			}
			if pt.Refusal != "" {
				out = append(out, pt.Refusal)
			}
			if len(pt.ToolCall) > 0 {
				out = append(out, string(pt.ToolCall))
			}
			if len(pt.ToolRes) > 0 {
				out = append(out, string(pt.ToolRes))
			}
		}
	}
	appendParts(req.System)
	for _, msg := range req.Messages {
		appendParts(msg.Parts)
	}
	return out
}

func evaluateSegments(segments []string, pol ModerationPolicy) (matched bool, rule string, score float64, matchedKey string, isHash bool, combinedHash string) {
	combined := strings.Join(segments, "\n")
	combinedHash = ComputeContentHash(combined)

	// 1. Exact SHA-256 content-hash lookup (segment exact, segment trimmed, combined exact, combined trimmed).
	if len(pol.BlockedHashes) > 0 {
		blockedSet := make(map[string]bool, len(pol.BlockedHashes))
		for _, h := range pol.BlockedHashes {
			blockedSet[strings.ToLower(strings.TrimSpace(h))] = true
		}
		candidates := make([]string, 0, len(segments)*2+2)
		candidates = append(candidates, combinedHash)
		if trimmed := strings.TrimSpace(combined); trimmed != "" && trimmed != combined {
			candidates = append(candidates, ComputeContentHash(trimmed))
		}
		for _, seg := range segments {
			candidates = append(candidates, ComputeContentHash(seg))
			if trimmed := strings.TrimSpace(seg); trimmed != "" && trimmed != seg {
				candidates = append(candidates, ComputeContentHash(trimmed))
			}
		}
		for _, cand := range candidates {
			if blockedSet[cand] {
				return true, "sha256:" + shortHash(cand), 1.0, cand, true, cand
			}
		}
	}

	// 2. Case-insensitive keyword matching across all canonical IR text segments.
	if len(pol.Keywords) > 0 && len(segments) > 0 {
		lowerCombined := strings.ToLower(combined)
		var hits []string
		for _, kw := range pol.Keywords {
			clean := strings.ToLower(strings.TrimSpace(kw))
			if clean == "" {
				continue
			}
			if strings.Contains(lowerCombined, clean) {
				hits = append(hits, clean)
			}
		}
		if len(hits) > 0 {
			sc := 0.95
			if len(hits) > 1 {
				sc = 1.0
			}
			return true, "keyword:" + hits[0], sc, hits[0], false, combinedHash
		}
	}

	return false, "none", 0.0, "", false, combinedHash
}

func modeShortLabel(mode string) string {
	if normalizeMode(mode) == ModeAsyncObserve {
		return "异步观察"
	}
	return "同步拦截"
}

func statusShortLabel(st string) string {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "blocked":
		return "已拦截"
	case "flagged":
		return "已标记"
	case "passed":
		return "已放行"
	default:
		return st
	}
}

func normalizeMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ModeSyncBlock, "同步拦截":
		return ModeSyncBlock
	case ModeAsyncObserve, "异步观察":
		return ModeAsyncObserve
	default:
		return ""
	}
}

func extractModeFromForm(vals map[string]any) string {
	if vals == nil {
		return ""
	}
	if m := normalizeMode(asString(vals["moderation_mode_label"])); m != "" {
		return m
	}
	if m := normalizeMode(asString(vals["moderation_mode"])); m != "" {
		return m
	}
	if m := normalizeMode(asString(vals["mode"])); m != "" {
		return m
	}
	switch v := vals["moderation_mode"].(type) {
	case int:
		if v == 1 {
			return ModeAsyncObserve
		}
		if v == 0 {
			return ModeSyncBlock
		}
	case float64:
		if int(v) == 1 {
			return ModeAsyncObserve
		}
		if int(v) == 0 {
			return ModeSyncBlock
		}
	}
	return ""
}

func normalizeKeywords(list []string) []string {
	seen := make(map[string]bool, len(list))
	out := make([]string, 0, len(list))
	for _, s := range list {
		clean := strings.ToLower(strings.TrimSpace(s))
		if clean == "" || seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
	}
	sort.Strings(out)
	return out
}

func normalizeHashes(list []string) []string {
	seen := make(map[string]bool, len(list))
	out := make([]string, 0, len(list))
	for _, s := range list {
		clean := strings.ToLower(strings.TrimSpace(s))
		if clean == "" {
			continue
		}
		if !isSHA256Hex(clean) {
			clean = ComputeContentHash(s)
		}
		if seen[clean] {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
	}
	sort.Strings(out)
	return out
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func shortHash(h string) string {
	if len(h) <= 12 {
		return h
	}
	return h[:12]
}

func toneForHits(hits int64) sdui.Tone {
	if hits > 0 {
		return sdui.ToneDanger
	}
	return sdui.ToneNeutral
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

func asStringSlice(v any) []string {
	switch tv := v.(type) {
	case []string:
		return tv
	case []any:
		out := make([]string, 0, len(tv))
		for _, item := range tv {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
