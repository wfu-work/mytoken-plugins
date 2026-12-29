package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID     = "mytoken-prompt-vault"
	kvCollection = "prompt_vault_state"
	kvStoreKey   = "store"
)

// PromptVersion represents one immutable/editable variant inside a prompt template.
type PromptVersion struct {
	Version         string    `json:"version"`
	TargetModel     string    `json:"target_model"`
	SystemPrompt    string    `json:"system_prompt"`
	Weight          int       `json:"weight"` // 0..100 for weighted A/B split
	Temperature     *float64  `json:"temperature,omitempty"`
	MaxOutputTokens int       `json:"max_output_tokens,omitempty"`
	Requests        int64     `json:"requests"`
	Errors          int64     `json:"errors"`
	TotalTTFTMs     int64     `json:"total_ttft_ms"`
	TotalDurationMs int64     `json:"total_duration_ms"`
	TotalInputTok   int64     `json:"total_input_tokens"`
	TotalOutputTok  int64     `json:"total_output_tokens"`
	TotalCostMicros int64     `json:"total_cost_micros"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// PromptTemplate groups versions under a virtual model slug (invoked as prompt/<slug>).
type PromptTemplate struct {
	Slug        string          `json:"slug"`
	Description string          `json:"description,omitempty"`
	Versions    []PromptVersion `json:"versions"`
}

// VaultState is persisted in plugin KV storage.
type VaultState struct {
	Enabled         bool                      `json:"enabled"`
	VirtualPrefix   string                    `json:"virtual_prefix"`
	Templates       map[string]PromptTemplate `json:"templates"`
	TotalExpansions int64                     `json:"total_expansions"`
}

func defaultVaultState() VaultState {
	now := time.Now().UTC()
	tLow := 0.2
	return VaultState{
		Enabled:       true,
		VirtualPrefix: "prompt/",
		Templates: map[string]PromptTemplate{
			"code-review": {
				Slug:        "code-review",
				Description: "示例 A/B 模板：对比精简与结构化代码评审提示词",
				Versions: []PromptVersion{
					{
						Version:      "v1",
						TargetModel:  "gpt-4o",
						SystemPrompt: "You are a senior software engineer. Review the provided code concisely for bugs, race conditions, and security issues.",
						Weight:       50,
						Temperature:  &tLow,
						UpdatedAt:    now,
					},
					{
						Version:      "v2",
						TargetModel:  "claude-sonnet-4-6",
						SystemPrompt: "You are a principal architect. Audit the code and output findings grouped strictly by [Critical], [Logic], and [Performance] with minimal patch suggestions.",
						Weight:       50,
						Temperature:  &tLow,
						UpdatedAt:    now,
					},
				},
			},
		},
	}
}

type activeArm struct {
	Slug      string
	Version   string
	StartedAt time.Time
}

// PromptVaultPlugin implements GatewayHook and UIHandler.
type PromptVaultPlugin struct {
	mu       sync.RWMutex
	state    VaultState
	loaded   bool
	inFlight map[string]activeArm
	rrSeq    uint64
	nowFn    func() time.Time
}

// NewPromptVaultPlugin constructs a new PromptVaultPlugin.
func NewPromptVaultPlugin() *PromptVaultPlugin {
	return &PromptVaultPlugin{
		state:    defaultVaultState(),
		inFlight: make(map[string]activeArm),
		nowFn:    time.Now,
	}
}

// Handler wires the Sidecar SDK capabilities.
func (p *PromptVaultPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Hook: p,
		UI:   p,
		OnInit: func(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
			p.ensureLoaded(ctx, host)
			p.applyBootstrapConfig(cfg)
			return nil
		},
		OnHealth: func(context.Context) error { return nil },
	}
}

func (p *PromptVaultPlugin) applyBootstrapConfig(raw map[string]any) {
	if len(raw) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if b, ok := raw["enabled"].(bool); ok {
		p.state.Enabled = b
	}
	if s, ok := raw["virtual_prefix"].(string); ok && strings.TrimSpace(s) != "" {
		p.state.VirtualPrefix = strings.TrimSpace(s)
	}
}

func (p *PromptVaultPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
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
		var saved VaultState
		if json.Unmarshal(raw, &saved) == nil {
			if saved.Templates == nil {
				saved.Templates = make(map[string]PromptTemplate)
			}
			if strings.TrimSpace(saved.VirtualPrefix) == "" {
				saved.VirtualPrefix = "prompt/"
			}
			p.state = saved
		}
	}
}

func (p *PromptVaultPlugin) persistState(ctx context.Context, host *sidecar.HostClient) error {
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

// PublishVersion creates or updates a version within a prompt template.
func (p *PromptVaultPlugin) PublishVersion(ctx context.Context, host *sidecar.HostClient, slug, version, targetModel, systemPrompt string, weight int, temp *float64, maxTokens int) error {
	slug = sanitizeSlug(slug)
	version = strings.TrimSpace(version)
	targetModel = strings.TrimSpace(targetModel)
	systemPrompt = strings.TrimSpace(systemPrompt)
	if slug == "" || version == "" || targetModel == "" || systemPrompt == "" {
		return errors.New("模板标识、版本号、目标底层模型与系统提示词均不能为空")
	}
	if weight < 0 {
		weight = 0
	}
	if weight > 100 {
		weight = 100
	}
	now := p.nowFn().UTC()

	p.mu.Lock()
	if p.state.Templates == nil {
		p.state.Templates = make(map[string]PromptTemplate)
	}
	tpl := p.state.Templates[slug]
	tpl.Slug = slug
	updated := false
	for i := range tpl.Versions {
		if strings.EqualFold(tpl.Versions[i].Version, version) {
			tpl.Versions[i].TargetModel = targetModel
			tpl.Versions[i].SystemPrompt = systemPrompt
			tpl.Versions[i].Weight = weight
			tpl.Versions[i].Temperature = temp
			tpl.Versions[i].MaxOutputTokens = maxTokens
			tpl.Versions[i].UpdatedAt = now
			updated = true
			break
		}
	}
	if !updated {
		tpl.Versions = append(tpl.Versions, PromptVersion{
			Version:         version,
			TargetModel:     targetModel,
			SystemPrompt:    systemPrompt,
			Weight:          weight,
			Temperature:     temp,
			MaxOutputTokens: maxTokens,
			UpdatedAt:       now,
		})
	}
	p.state.Templates[slug] = tpl
	p.mu.Unlock()
	return p.persistState(ctx, host)
}

// PromoteVersion rolls out a specific slug@version to 100% traffic and sets siblings to 0%.
func (p *PromptVaultPlugin) PromoteVersion(ctx context.Context, host *sidecar.HostClient, spec string) error {
	slug, ver, ok := strings.Cut(strings.TrimSpace(spec), "@")
	slug = strings.TrimPrefix(sanitizeSlug(slug), "prompt/")
	ver = strings.TrimSpace(ver)
	if !ok || slug == "" || ver == "" {
		return errors.New("格式错误，请输入如 code-review@v2")
	}
	p.mu.Lock()
	tpl, exists := p.state.Templates[slug]
	if !exists {
		p.mu.Unlock()
		return fmt.Errorf("未找到 Prompt 模板 %s", slug)
	}
	found := false
	for i := range tpl.Versions {
		if strings.EqualFold(tpl.Versions[i].Version, ver) {
			tpl.Versions[i].Weight = 100
			found = true
		} else {
			tpl.Versions[i].Weight = 0
		}
	}
	if !found {
		p.mu.Unlock()
		return fmt.Errorf("模板 %s 中不存在版本 %s", slug, ver)
	}
	p.state.Templates[slug] = tpl
	p.mu.Unlock()
	return p.persistState(ctx, host)
}

// Evaluate implements sidecar.GatewayHook for virtual model expansion (on_request) and A/B telemetry (post_settle).
func (p *PromptVaultPlugin) Evaluate(ctx context.Context, stage sidecar.HookStage, req *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch stage {
	case sidecar.HookOnRequest:
		if req == nil {
			return &sidecar.HookDecision{Allow: true}, nil
		}
		return p.handleOnRequest(req, meta), nil

	case sidecar.HookPostSettle:
		p.handlePostSettle(ctx, host, meta)
		return &sidecar.HookDecision{Allow: true}, nil
	}
	return &sidecar.HookDecision{Allow: true}, nil
}

func (p *PromptVaultPlugin) handleOnRequest(req *sidecar.IRRequest, meta map[string]any) *sidecar.HookDecision {
	p.mu.Lock()
	if !p.state.Enabled {
		p.mu.Unlock()
		return &sidecar.HookDecision{Allow: true}
	}
	prefix := p.state.VirtualPrefix
	if prefix == "" {
		prefix = "prompt/"
	}
	rawModel := strings.TrimSpace(req.Model)
	if !strings.HasPrefix(strings.ToLower(rawModel), strings.ToLower(prefix)) {
		p.mu.Unlock()
		return &sidecar.HookDecision{Allow: true}
	}

	rest := rawModel[len(prefix):]
	slug, pinnedVer, hasPin := strings.Cut(rest, "@")
	slug = sanitizeSlug(slug)
	pinnedVer = strings.TrimSpace(pinnedVer)

	tpl, ok := p.state.Templates[slug]
	if !ok || len(tpl.Versions) == 0 {
		p.mu.Unlock()
		return &sidecar.HookDecision{
			Allow:       false,
			BlockStatus: 404,
			BlockCode:   "prompt_template_not_found",
			BlockMsg:    fmt.Sprintf("Prompt Vault template %q not found", slug),
		}
	}

	var chosen *PromptVersion
	if hasPin && pinnedVer != "" {
		for i := range tpl.Versions {
			if strings.EqualFold(tpl.Versions[i].Version, pinnedVer) {
				cp := tpl.Versions[i]
				chosen = &cp
				break
			}
		}
		if chosen == nil {
			p.mu.Unlock()
			return &sidecar.HookDecision{
				Allow:       false,
				BlockStatus: 404,
				BlockCode:   "prompt_version_not_found",
				BlockMsg:    fmt.Sprintf("Prompt Vault version %q@%q not found", slug, pinnedVer),
			}
		}
	} else {
		seed := firstNonEmpty(req.SessionID, metaStr(meta, "request_id"))
		p.rrSeq++
		chosen = selectWeightedVersion(tpl.Versions, seed, p.rrSeq)
	}

	p.state.TotalExpansions++
	reqID := metaStr(meta, "request_id")
	if reqID != "" {
		if len(p.inFlight) > 2048 {
			cutoff := p.nowFn().Add(-15 * time.Minute)
			for k, v := range p.inFlight {
				if v.StartedAt.Before(cutoff) {
					delete(p.inFlight, k)
				}
			}
		}
		p.inFlight[reqID] = activeArm{Slug: slug, Version: chosen.Version, StartedAt: p.nowFn()}
	}
	p.mu.Unlock()

	mut := *req
	mut.Model = chosen.TargetModel
	mut.System = make([]sidecar.IRPart, 0, len(req.System)+1)
	mut.System = append(mut.System, sidecar.IRPart{Kind: sidecar.PartText, Text: chosen.SystemPrompt})
	mut.System = append(mut.System, req.System...)
	mut.Sampling = mergeSamplingOverrides(req.Sampling, chosen.Temperature, chosen.MaxOutputTokens)

	return &sidecar.HookDecision{
		Allow:      true,
		MutatedReq: &mut,
		Meta: map[string]any{
			"prompt_slug":         slug,
			"prompt_version":      chosen.Version,
			"prompt_target_model": chosen.TargetModel,
		},
	}
}

func (p *PromptVaultPlugin) handlePostSettle(ctx context.Context, host *sidecar.HostClient, meta map[string]any) {
	reqID := metaStr(meta, "request_id")
	p.mu.Lock()
	arm, ok := p.inFlight[reqID]
	if ok {
		delete(p.inFlight, reqID)
	}
	if !ok {
		p.mu.Unlock()
		return
	}

	tpl, exists := p.state.Templates[arm.Slug]
	if !exists {
		p.mu.Unlock()
		return
	}
	status := metaInt64(meta, "status_code")
	for i := range tpl.Versions {
		if tpl.Versions[i].Version == arm.Version {
			tpl.Versions[i].Requests++
			if status >= 400 {
				tpl.Versions[i].Errors++
			}
			tpl.Versions[i].TotalTTFTMs += metaInt64(meta, "ttft_ms")
			tpl.Versions[i].TotalDurationMs += metaInt64(meta, "total_duration_ms")
			tpl.Versions[i].TotalInputTok += metaInt64(meta, "input_tokens")
			tpl.Versions[i].TotalOutputTok += metaInt64(meta, "output_tokens")
			tpl.Versions[i].TotalCostMicros += metaInt64(meta, "cost_micros")
			break
		}
	}
	p.state.Templates[arm.Slug] = tpl
	p.mu.Unlock()
	_ = p.persistState(ctx, host)
}

func selectWeightedVersion(versions []PromptVersion, seed string, seq uint64) *PromptVersion {
	totalWeight := 0
	for _, v := range versions {
		if v.Weight > 0 {
			totalWeight += v.Weight
		}
	}
	if totalWeight <= 0 {
		cp := versions[len(versions)-1]
		return &cp
	}
	var bucket int
	if seed != "" {
		h := fnv.New32a()
		_, _ = h.Write([]byte(seed))
		bucket = int(h.Sum32() % uint32(totalWeight))
	} else {
		bucket = int(seq % uint64(totalWeight))
	}
	acc := 0
	for i := range versions {
		if versions[i].Weight <= 0 {
			continue
		}
		acc += versions[i].Weight
		if bucket < acc {
			cp := versions[i]
			return &cp
		}
	}
	cp := versions[0]
	return &cp
}

func mergeSamplingOverrides(raw json.RawMessage, temp *float64, maxTok int) json.RawMessage {
	if temp == nil && maxTok <= 0 {
		return raw
	}
	m := map[string]any{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &m)
	}
	if temp != nil {
		m["temperature"] = *temp
	}
	if maxTok > 0 {
		m["max_output_tokens"] = maxTok
	}
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

// ============================================================================
// Meso SDUI Views
// ============================================================================

func (p *PromptVaultPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))
	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *PromptVaultPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch strings.TrimSpace(ev.ActionID) {
	case "save_vault_settings":
		p.mu.Lock()
		if b, ok := ev.FormValues["enabled"].(bool); ok {
			p.state.Enabled = b
		}
		if s := strVal(ev.FormValues["virtual_prefix"]); s != "" {
			p.state.VirtualPrefix = s
		}
		p.mu.Unlock()
		_ = p.persistState(ctx, host)
		root := p.buildPage()
		return sdui.Response(&root).WithToast("Prompt 版本库全局设置已保存", sdui.ToneSuccess), nil

	case "publish_version":
		slug := strVal(ev.FormValues["slug"])
		ver := strVal(ev.FormValues["version"])
		model := strVal(ev.FormValues["target_model"])
		sysPrompt := strVal(ev.FormValues["system_prompt"])
		weight, okW := asInt(ev.FormValues["weight"])
		if !okW {
			weight = 50
		}
		var tempPtr *float64
		if f, okT := asFloat(ev.FormValues["temperature"]); okT && f >= 0 && f <= 2 {
			tempPtr = &f
		}
		maxTok, _ := asInt(ev.FormValues["max_output_tokens"])
		err := p.PublishVersion(ctx, host, slug, ver, model, sysPrompt, weight, tempPtr, maxTok)
		root := p.buildPage()
		if err != nil {
			return sdui.Response(&root).WithToast("发布失败："+err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast(
			fmt.Sprintf("已发布 %s%s@%s → %s (权重 %d%%)", p.state.VirtualPrefix, sanitizeSlug(slug), ver, model, weight),
			sdui.ToneSuccess,
		), nil

	case "promote_version":
		spec := strVal(ev.FormValues["promote_spec"])
		err := p.PromoteVersion(ctx, host, spec)
		root := p.buildPage()
		if err != nil {
			return sdui.Response(&root).WithToast(err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast("已将 "+spec+" 切流至 100% 全量生效", sdui.ToneSuccess), nil

	case "reset_metrics":
		p.mu.Lock()
		for slug, tpl := range p.state.Templates {
			for i := range tpl.Versions {
				tpl.Versions[i].Requests = 0
				tpl.Versions[i].Errors = 0
				tpl.Versions[i].TotalTTFTMs = 0
				tpl.Versions[i].TotalDurationMs = 0
				tpl.Versions[i].TotalInputTok = 0
				tpl.Versions[i].TotalOutputTok = 0
				tpl.Versions[i].TotalCostMicros = 0
			}
			p.state.Templates[slug] = tpl
		}
		p.mu.Unlock()
		_ = p.persistState(ctx, host)
		root := p.buildPage()
		return sdui.Response(&root).WithToast("已清零所有 A/B 实验遥测指标", sdui.ToneNeutral), nil
	}

	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *PromptVaultPlugin) GetPatches(context.Context) ([]sdui.UIPatch, error) { return nil, nil }

func (p *PromptVaultPlugin) buildPage() sdui.UINode {
	p.mu.RLock()
	st := p.state
	slugs := make([]string, 0, len(st.Templates))
	totalVersions := 0
	activeAB := 0
	for slug, tpl := range st.Templates {
		slugs = append(slugs, slug)
		totalVersions += len(tpl.Versions)
		activeArms := 0
		for _, v := range tpl.Versions {
			if v.Weight > 0 {
				activeArms++
			}
		}
		if activeArms >= 2 {
			activeAB++
		}
	}
	sort.Strings(slugs)
	p.mu.RUnlock()

	kpis := sdui.Grid(4,
		sdui.KpiMetric("Prompt 模板数", fmt.Sprintf("%d", len(slugs)), "调用格式 "+st.VirtualPrefix+"<slug>[@vN]", sdui.ToneAccent),
		sdui.KpiMetric("版本总数", fmt.Sprintf("%d", totalVersions), "支持多版本并存与秒级回滚", sdui.ToneNeutral),
		sdui.KpiMetric("进行中 A/B 实验", fmt.Sprintf("%d", activeAB), "按会话哈希或权重平滑切流", sdui.ToneWarning),
		sdui.KpiMetric("累计虚拟模型展开", fmt.Sprintf("%d", st.TotalExpansions), "自动替换模型并注入 System", sdui.ToneSuccess),
	).WithID("pv-kpi-grid")

	publishCard := sdui.MesoCard("发布 / 更新 Prompt 版本与 A/B 权重",
		sdui.SettingRow("启用虚拟模型展开与前缀", "请求 model 以此前缀开头时自动路由至对应 Prompt 版本",
			sdui.Row(
				sdui.Switch("enabled", st.Enabled).WithID("pv-enabled-sw"),
				sdui.Input("virtual_prefix", "prompt/", st.VirtualPrefix).WithProp("width", 120).WithID("pv-prefix-in"),
				sdui.Button("保存全局设置", "save_vault_settings", sdui.ToneNeutral).WithID("pv-save-global"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("模板标识 (slug) · 版本号 · 底层模型", "例如 slug=code-review, version=v3, target_model=claude-sonnet-4-6",
			sdui.Row(
				sdui.Input("slug", "code-review", "").WithProp("width", 150).WithID("pv-slug"),
				sdui.Input("version", "v1 / v2", "v1").WithProp("width", 86).WithID("pv-ver"),
				sdui.Input("target_model", "claude-sonnet-4-6", "claude-sonnet-4-6").WithProp("width", 180).WithID("pv-model"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("A/B 权重 (0–100) · Temperature · Max Tokens", "同模板下多个版本按权重比例切流；权重=0 为暂停/归档",
			sdui.Row(
				sdui.Input("weight", "50", "50").WithProp("width", 80).WithID("pv-weight"),
				sdui.Input("temperature", "0.2", "0.2").WithProp("width", 80).WithID("pv-temp"),
				sdui.Input("max_output_tokens", "可选", "").WithProp("width", 96).WithID("pv-maxtok"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("系统提示词内容 (System Prompt)", "自动前置注入到请求 System 区块，客户端无需重复下发",
			sdui.Input("system_prompt", "输入该版本的系统提示词模板…", "").WithProp("width", 360).WithID("pv-sysprompt"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Input("promote_spec", "一键全量切流（如 code-review@v2）", "").WithProp("width", 230).WithID("pv-promote-in"),
			sdui.Button("全量切流 100%", "promote_version", sdui.ToneNeutral).WithID("pv-promote-btn"),
			sdui.Button("清零指标", "reset_metrics", sdui.ToneNeutral).WithID("pv-reset-btn"),
			sdui.Spacer(0),
			sdui.Button("发布 / 更新版本", "publish_version", sdui.ToneAccent).WithID("pv-pub-btn"),
		).WithProp("gap", 8),
	).WithID("pv-publish-card")

	cols := []sdui.TableColumnSpec{
		{ID: "virtual", TitleZh: "虚拟调用名", TitleEn: "Virtual Model", Width: 185, Renderer: "text"},
		{ID: "weight", TitleZh: "权重", TitleEn: "Weight", Width: 72, Renderer: "text"},
		{ID: "target", TitleZh: "底层模型", TitleEn: "Target Model", Width: 155, Renderer: "text"},
		{ID: "perf", TitleZh: "请求 / TTFT / 均出 Token", TitleEn: "A/B Telemetry", Width: 200, Renderer: "text"},
		{ID: "cost", TitleZh: "累计费用", TitleEn: "Cost", Renderer: "text"},
	}
	var rows []map[string]any
	p.mu.RLock()
	for _, slug := range slugs {
		tpl := st.Templates[slug]
		for _, v := range tpl.Versions {
			avgTTFT := int64(0)
			avgOut := int64(0)
			if v.Requests > 0 {
				avgTTFT = v.TotalTTFTMs / v.Requests
				avgOut = v.TotalOutputTok / v.Requests
			}
			rows = append(rows, map[string]any{
				"virtual": fmt.Sprintf("%s%s@%s", st.VirtualPrefix, slug, v.Version),
				"weight":  fmt.Sprintf("%d%%", v.Weight),
				"target":  v.TargetModel,
				"perf":    fmt.Sprintf("%d次 (%d错) · %dms · %d tok", v.Requests, v.Errors, avgTTFT, avgOut),
				"cost":    fmt.Sprintf("$%.5f", float64(v.TotalCostMicros)/1e6),
			})
		}
	}
	p.mu.RUnlock()

	var tableNode sdui.UINode
	if len(rows) > 0 {
		tableNode = sdui.DataTable(cols, rows).WithID("pv-table")
	} else {
		tableNode = sdui.Text("尚未发布 Prompt 模板。").WithProp("muted", true)
	}
	tableCard := sdui.MesoCard("Prompt 版本列表与实时 A/B 指标对比", tableNode).WithID("pv-table-card")

	return sdui.Column(kpis, publishCard, tableCard).WithID("prompt-vault-root").WithProp("gap", 12)
}

func sanitizeSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func metaStr(meta map[string]any, key string) string {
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

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	default:
		return 0, false
	}
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	default:
		return 0, false
	}
}
