package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical manifest identifier for the UI customization plugin.
	PluginID = "mytoken-branding"

	// PresetPersonalMinimal declutters team/advanced sidebar items for personal workstation usage.
	PresetPersonalMinimal = "personal_minimal"
	// PresetCustomBrand applies custom brand identity, accent colors, logo SVG, and sidebar rules.
	PresetCustomBrand = "custom_brand"
	// PresetStandard keeps all default sidebar navigation items visible.
	PresetStandard = "standard"

	// RefreshUIManifest instructs the host UI to re-fetch the aggregated UIManifestBundle.
	RefreshUIManifest = "ui_manifest"

	kvCollection = "branding"
	kvKeyConfig  = "config"

	defaultAppName     = "myToken"
	defaultAccentLight = "#007AFF"
	defaultAccentDark  = "#5289F7"

	// legacyDemoLogoSVG identifies the old placeholder hexagon SVG from v1.0.0 for clean migration.
	legacyDemoLogoSVG = `<svg viewBox="0 0 24 24" fill="none" xmlns="http://www.w3.org/2000/svg"><polygon points="12,2 21,7 21,17 12,22 3,17 3,7" stroke="currentColor" stroke-width="1.8"/><circle cx="12" cy="12" r="3" fill="currentColor"/></svg>`
)

type colorThemePreset struct {
	ID      string
	LabelZh string
	LabelEn string
	Light   string
	Dark    string
}

var colorThemePresets = []colorThemePreset{
	{ID: "blue", LabelZh: "经典蓝（默认）", LabelEn: "Classic Blue (Default)", Light: "#007AFF", Dark: "#5289F7"},
	{ID: "indigo", LabelZh: "极光靛蓝", LabelEn: "Aurora Indigo", Light: "#4F46E5", Dark: "#818CF8"},
	{ID: "purple", LabelZh: "星云紫", LabelEn: "Nebula Purple", Light: "#7C3AED", Dark: "#A78BFA"},
	{ID: "teal", LabelZh: "翡翠青绿", LabelEn: "Emerald Teal", Light: "#0D9488", Dark: "#2DD4BF"},
	{ID: "green", LabelZh: "森林绿", LabelEn: "Forest Green", Light: "#16A34A", Dark: "#4ADE80"},
	{ID: "amber", LabelZh: "琥珀金", LabelEn: "Warm Amber", Light: "#D97706", Dark: "#FBBF24"},
	{ID: "rose", LabelZh: "珊瑚玫红", LabelEn: "Coral Rose", Light: "#E11D48", Dark: "#FB7185"},
}

type logoStylePreset struct {
	ID      string
	LabelZh string
	LabelEn string
	SVG     string
}

var logoStylePresets = []logoStylePreset{
	{
		ID:      "default",
		LabelZh: "默认棱镜（词渡）",
		LabelEn: "Default Prism (myToken)",
		SVG:     "",
	},
	{
		ID:      "hexagon",
		LabelZh: "极简六边节点",
		LabelEn: "Minimal Hexagon",
		SVG:     `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none"><rect x="1.5" y="1.5" width="21" height="21" rx="6" fill="#2563EB"/><polygon points="12,5.2 17.8,8.6 17.8,15.4 12,18.8 6.2,15.4 6.2,8.6" stroke="#FFFFFF" stroke-width="1.6" stroke-linejoin="round"/><circle cx="12" cy="12" r="2.4" fill="#FFFFFF"/></svg>`,
	},
	{
		ID:      "spark",
		LabelZh: "星火路由",
		LabelEn: "Quantum Spark",
		SVG:     `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none"><rect x="1.5" y="1.5" width="21" height="21" rx="6" fill="#0F766E"/><path d="M12 4.8L14.1 9.9L19.2 12L14.1 14.1L12 19.2L9.9 14.1L4.8 12L9.9 9.9L12 4.8Z" fill="#FFFFFF"/></svg>`,
	},
	{
		ID:      "shield",
		LabelZh: "网关护盾",
		LabelEn: "Gateway Shield",
		SVG:     `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none"><rect x="1.5" y="1.5" width="21" height="21" rx="6" fill="#4F46E5"/><path d="M12 5.4L6.8 7.6V11.8C6.8 15.1 9.0 17.6 12 18.8C15.0 17.6 17.2 15.1 17.2 11.8V7.6L12 5.4Z" stroke="#FFFFFF" stroke-width="1.65" stroke-linejoin="round"/><path d="M9.6 12.1L11.2 13.7L14.7 10.2" stroke="#FFFFFF" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round"/></svg>`,
	},
}

// BrandingConfig persists brand identity, theme tokens, and sidebar navigation rules in KV.
type BrandingConfig struct {
	BrandEnabled     *bool  `json:"brand_enabled,omitempty"`
	Preset           string `json:"preset"`
	AppName          string `json:"app_name"`
	ColorTheme       string `json:"color_theme,omitempty"`
	AccentLight      string `json:"accent_light"`
	AccentDark       string `json:"accent_dark"`
	LogoStyle        string `json:"logo_style,omitempty"`
	LogoSVG          string `json:"logo_svg"`
	FooterText       string `json:"footer_text"`
	HideTopology     bool   `json:"hide_topology"`
	HideModels       bool   `json:"hide_models"`
	HideScheduler    bool   `json:"hide_scheduler"`
	HideProxies      bool   `json:"hide_proxies"`
	HideUsers        bool   `json:"hide_users"`
	HideTeams        bool   `json:"hide_teams,omitempty"` // legacy alias migrated to HideUsers
	RenameDashboard  bool   `json:"rename_dashboard"`
	DashboardLabelZh string `json:"dashboard_label_zh"`
	DashboardLabelEn string `json:"dashboard_label_en"`
	RenameTopology   bool   `json:"rename_topology"`
	TopologyLabelZh  string `json:"topology_label_zh"`
	TopologyLabelEn  string `json:"topology_label_en"`
	RenameModels     bool   `json:"rename_models"`
	ModelsLabelZh    string `json:"models_label_zh"`
	ModelsLabelEn    string `json:"models_label_en"`
}

// BrandingPlugin implements zero-code UI customization & sidebar patching via Meso SDUI.
type BrandingPlugin struct {
	mu     sync.RWMutex
	cfg    BrandingConfig
	loaded bool
}

// NewBrandingPlugin constructs a BrandingPlugin defaulting to myToken-native values.
func NewBrandingPlugin() *BrandingPlugin {
	return &BrandingPlugin{
		cfg: defaultBrandingConfig(),
	}
}

func boolPtr(v bool) *bool { return &v }

func defaultBrandingConfig() BrandingConfig {
	return BrandingConfig{
		BrandEnabled:     boolPtr(false),
		Preset:           PresetPersonalMinimal,
		AppName:          defaultAppName,
		ColorTheme:       "blue",
		AccentLight:      defaultAccentLight,
		AccentDark:       defaultAccentDark,
		LogoStyle:        "default",
		LogoSVG:          "",
		FooterText:       "",
		HideTopology:     false,
		HideModels:       false,
		HideScheduler:    false,
		HideProxies:      false,
		HideUsers:        true,
		RenameDashboard:  false,
		DashboardLabelZh: "用量概览",
		DashboardLabelEn: "Usage Overview",
		RenameTopology:   false,
		TopologyLabelZh:  "网关拓扑",
		TopologyLabelEn:  "Gateway Topology",
		RenameModels:     false,
		ModelsLabelZh:    "模型目录",
		ModelsLabelEn:    "Model Catalog",
	}
}

func isBrandEnabled(cfg BrandingConfig) bool {
	if cfg.BrandEnabled != nil {
		return *cfg.BrandEnabled
	}
	return normalizePreset(cfg.Preset) == PresetCustomBrand
}

func hasCustomBrandFields(cfg BrandingConfig) bool {
	name := strings.TrimSpace(cfg.AppName)
	if name != "" && name != defaultAppName {
		return true
	}
	if s := strings.TrimSpace(cfg.AccentLight); s != "" && !strings.EqualFold(s, defaultAccentLight) {
		return true
	}
	if s := strings.TrimSpace(cfg.AccentDark); s != "" && !strings.EqualFold(s, defaultAccentDark) {
		return true
	}
	if strings.TrimSpace(cfg.FooterText) != "" {
		return true
	}
	if strings.TrimSpace(cfg.LogoSVG) != "" {
		return true
	}
	return false
}

// Handler wires the BrandingPlugin into sidecar.Server.
func (p *BrandingPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		UI:     p,
		OnInit: p.OnInit,
		OnHealth: func(_ context.Context) error {
			return nil
		},
	}
}

// OnInit applies initial config overrides and hydrates persisted settings from KV.
func (p *BrandingPlugin) OnInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	bc := defaultBrandingConfig()
	if cfg != nil {
		if preset := normalizePreset(asString(cfg["preset"])); preset != "" {
			bc.Preset = preset
			if preset == PresetCustomBrand {
				bc.BrandEnabled = boolPtr(true)
			}
		}
		if v, ok := cfg["brand_enabled"].(bool); ok {
			bc.BrandEnabled = boolPtr(v)
		}
		if s := strings.TrimSpace(asString(cfg["app_name"])); s != "" && s != "Acme AI Hub" {
			bc.AppName = s
		}
		if norm, ok := normalizeHexColor(asString(cfg["accent_light"])); ok && !strings.EqualFold(norm, "#2563EB") {
			bc.AccentLight = norm
		}
		if norm, ok := normalizeHexColor(asString(cfg["accent_dark"])); ok && !strings.EqualFold(norm, "#60A5FA") {
			bc.AccentDark = norm
		}
		if s := strings.TrimSpace(asString(cfg["logo_svg"])); s != "" && s != legacyDemoLogoSVG && isSafeSVG(s) {
			bc.LogoSVG = s
		}
		if s, ok := cfg["footer_text"].(string); ok {
			trimmed := strings.TrimSpace(s)
			if trimmed != "Powered by Acme AI Hub" {
				bc.FooterText = trimmed
			}
		}
		if v, ok := cfg["hide_users"].(bool); ok {
			bc.HideUsers = v
		} else if v, ok := cfg["hide_teams"].(bool); ok {
			bc.HideUsers = v
		}
		if v, ok := cfg["hide_proxies"].(bool); ok {
			bc.HideProxies = v
		}
		if v, ok := cfg["hide_scheduler"].(bool); ok {
			bc.HideScheduler = v
		}
		if v, ok := cfg["hide_topology"].(bool); ok {
			bc.HideTopology = v
		}
		if v, ok := cfg["hide_models"].(bool); ok {
			bc.HideModels = v
		}
		if v, ok := cfg["rename_dashboard"].(bool); ok {
			bc.RenameDashboard = v
		}
		if v, ok := cfg["rename_topology"].(bool); ok {
			bc.RenameTopology = v
		}
		if v, ok := cfg["rename_models"].(bool); ok {
			bc.RenameModels = v
		}
		bc.ColorTheme = detectColorThemeID(bc.AccentLight, bc.AccentDark)
		bc.LogoStyle = detectLogoStyleID(bc.LogoSVG)
	}
	p.cfg = bc
	p.mu.Unlock()

	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// GetPatches dynamically generates v1:theme:brand and v1:nav:sidebar UIPatches from persisted KV state.
func (p *BrandingPlugin) GetPatches(ctx context.Context) ([]sdui.UIPatch, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	return buildPatchesForConfig(p.snapshotConfig()), nil
}

func buildPatchesForConfig(cfg BrandingConfig) []sdui.UIPatch {
	var patches []sdui.UIPatch

	if isBrandEnabled(cfg) {
		themePatch := sdui.ThemeOverridePatch("brand-theme-override", sdui.ThemeOverride{
			AppName:     firstNonEmpty(strings.TrimSpace(cfg.AppName), defaultAppName),
			LogoSVG:     strings.TrimSpace(cfg.LogoSVG),
			AccentLight: firstNonEmpty(strings.TrimSpace(cfg.AccentLight), defaultAccentLight),
			AccentDark:  firstNonEmpty(strings.TrimSpace(cfg.AccentDark), defaultAccentDark),
			FooterText:  strings.TrimSpace(cfg.FooterText),
		})
		themePatch.PluginID = PluginID
		themePatch.Priority = 10
		themePatch.Description = "应用自定义站点名称、强调色、品牌图标与页脚文案"
		patches = append(patches, themePatch)
	}

	if cfg.HideUsers {
		hp := sdui.NavHidePatch("brand-hide-users", "users")
		hp.PluginID = PluginID
		hp.Priority = 20
		hp.Description = "隐藏侧栏「用户与钱包」菜单"
		patches = append(patches, hp)
	}
	if cfg.HideProxies {
		hp := sdui.NavHidePatch("brand-hide-proxies", "proxies")
		hp.PluginID = PluginID
		hp.Priority = 22
		hp.Description = "隐藏侧栏「代理与传输」菜单"
		patches = append(patches, hp)
	}
	if cfg.HideScheduler {
		hp := sdui.NavHidePatch("brand-hide-scheduler", "scheduler")
		hp.PluginID = PluginID
		hp.Priority = 24
		hp.Description = "隐藏侧栏「调度诊断」菜单"
		patches = append(patches, hp)
	}
	if cfg.HideTopology {
		hp := sdui.NavHidePatch("brand-hide-topology", "topology")
		hp.PluginID = PluginID
		hp.Priority = 26
		hp.Description = "隐藏侧栏「路由拓扑」菜单"
		patches = append(patches, hp)
	}
	if cfg.HideModels {
		hp := sdui.NavHidePatch("brand-hide-models", "models")
		hp.PluginID = PluginID
		hp.Priority = 28
		hp.Description = "隐藏侧栏「模型广场」菜单"
		patches = append(patches, hp)
	}

	if cfg.RenameDashboard {
		zh := firstNonEmpty(strings.TrimSpace(cfg.DashboardLabelZh), "用量概览")
		en := firstNonEmpty(strings.TrimSpace(cfg.DashboardLabelEn), "Usage Overview")
		rp := sdui.NavRenamePatch("brand-rename-dashboard", "dashboard", zh, en)
		rp.PluginID = PluginID
		rp.Priority = 30
		rp.Description = "自定义侧栏「仪表盘」菜单名称"
		patches = append(patches, rp)
	}
	if cfg.RenameTopology && !cfg.HideTopology {
		zh := firstNonEmpty(strings.TrimSpace(cfg.TopologyLabelZh), "网关拓扑")
		en := firstNonEmpty(strings.TrimSpace(cfg.TopologyLabelEn), "Gateway Topology")
		rp := sdui.NavRenamePatch("brand-rename-topology", "topology", zh, en)
		rp.PluginID = PluginID
		rp.Priority = 32
		rp.Description = "自定义侧栏「路由拓扑」菜单名称"
		patches = append(patches, rp)
	}
	if cfg.RenameModels && !cfg.HideModels {
		zh := firstNonEmpty(strings.TrimSpace(cfg.ModelsLabelZh), "模型目录")
		en := firstNonEmpty(strings.TrimSpace(cfg.ModelsLabelEn), "Model Catalog")
		rp := sdui.NavRenamePatch("brand-rename-models", "models", zh, en)
		rp.PluginID = PluginID
		rp.Priority = 34
		rp.Description = "自定义侧栏「模型广场」菜单名称"
		patches = append(patches, rp)
	}

	return patches
}

// RenderView renders the "界面定制" plugin Settings tab in pure Meso SDUI.
func (p *BrandingPlugin) RenderView(ctx context.Context, _ sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	root := p.buildSettingsView()
	return sdui.Response(&root), nil
}

// HandleEvent persists UI customization changes via HostClient.KVPut and emits RefreshHost: ["ui_manifest"].
func (p *BrandingPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	action := strings.TrimSpace(ev.ActionID)
	switch action {
	case "toggle_brand_enabled":
		p.mu.Lock()
		next := p.cfg
		val := !isBrandEnabled(next)
		if v, ok := ev.FormValues["brand_enabled"].(bool); ok {
			val = v
		}
		next.BrandEnabled = boolPtr(val)
		if val {
			next.Preset = PresetCustomBrand
		} else {
			next.Preset = PresetPersonalMinimal
		}
		p.cfg = next
		p.mu.Unlock()
		if err := p.persistConfig(ctx, host, next); err != nil {
			return nil, err
		}
		root := p.buildSettingsView()
		msg := "已暂停品牌与主题覆写（已恢复默认外观）"
		if val {
			msg = "已启用品牌与主题覆写（站点名：" + firstNonEmpty(next.AppName, defaultAppName) + "）"
		}
		return sdui.Response(&root).
			WithToast(msg, sdui.ToneSuccess).
			WithRefresh(RefreshUIManifest), nil

	case "select_color_theme":
		themeID := strings.ToLower(strings.TrimSpace(asString(ev.FormValues["color_theme"])))
		p.mu.Lock()
		next := p.cfg
		if preset, ok := findColorThemePreset(themeID); ok {
			next.ColorTheme = preset.ID
			next.AccentLight = preset.Light
			next.AccentDark = preset.Dark
			if preset.ID != "blue" || isBrandEnabled(next) || hasCustomBrandFields(next) {
				next.BrandEnabled = boolPtr(true)
				next.Preset = PresetCustomBrand
			}
			p.cfg = next
			p.mu.Unlock()
			if err := p.persistConfig(ctx, host, next); err != nil {
				return nil, err
			}
			root := p.buildSettingsView()
			return sdui.Response(&root).
				WithToast("已切换强调色为「"+preset.LabelZh+"」（"+preset.Light+" / "+preset.Dark+"）", sdui.ToneSuccess).
				WithRefresh(RefreshUIManifest), nil
		}
		next.ColorTheme = "custom"
		p.cfg = next
		p.mu.Unlock()
		root := p.buildSettingsView()
		return sdui.Response(&root).
			WithToast("请在下方输入自定义 HEX 颜色并点击「保存并立即生效」", sdui.ToneNeutral), nil

	case "select_logo_style":
		styleID := strings.ToLower(strings.TrimSpace(asString(ev.FormValues["logo_style"])))
		p.mu.Lock()
		next := p.cfg
		if preset, ok := findLogoStylePreset(styleID); ok {
			next.LogoStyle = preset.ID
			next.LogoSVG = preset.SVG
			if preset.ID != "default" {
				next.BrandEnabled = boolPtr(true)
				next.Preset = PresetCustomBrand
			}
			p.cfg = next
			p.mu.Unlock()
			if err := p.persistConfig(ctx, host, next); err != nil {
				return nil, err
			}
			root := p.buildSettingsView()
			return sdui.Response(&root).
				WithToast("已切换品牌图标为「"+preset.LabelZh+"」", sdui.ToneSuccess).
				WithRefresh(RefreshUIManifest), nil
		}
		next.LogoStyle = "custom"
		p.cfg = next
		p.mu.Unlock()
		root := p.buildSettingsView()
		return sdui.Response(&root).
			WithToast("请在下方粘贴纯矢量 <svg> 源码后点击「保存并立即生效」", sdui.ToneNeutral), nil

	case "select_preset":
		preset := extractPresetFromForm(ev.FormValues)
		p.mu.Lock()
		next := p.cfg
		if preset != "" {
			next.Preset = preset
			next.BrandEnabled = boolPtr(preset == PresetCustomBrand)
		}
		p.cfg = next
		p.mu.Unlock()
		if err := p.persistConfig(ctx, host, next); err != nil {
			return nil, err
		}
		root := p.buildSettingsView()
		return sdui.Response(&root).
			WithToast("已切换为「"+presetShortName(next.Preset)+"」模式", sdui.ToneSuccess).
			WithRefresh(RefreshUIManifest), nil

	case "apply_personal_minimal":
		p.mu.Lock()
		next := p.cfg
		next.HideUsers = true
		next.HideProxies = true
		next.HideScheduler = true
		if !isBrandEnabled(next) {
			next.Preset = PresetPersonalMinimal
		}
		p.cfg = next
		p.mu.Unlock()
		if err := p.persistConfig(ctx, host, next); err != nil {
			return nil, err
		}
		root := p.buildSettingsView()
		return sdui.Response(&root).
			WithToast("已应用「个人极简」侧栏精简方案（隐藏用户、代理与调度菜单）", sdui.ToneSuccess).
			WithRefresh(RefreshUIManifest), nil

	case "apply_standard_full":
		p.mu.Lock()
		next := p.cfg
		next.HideUsers = false
		next.HideProxies = false
		next.HideScheduler = false
		next.HideTopology = false
		next.HideModels = false
		if !isBrandEnabled(next) {
			next.Preset = PresetStandard
		}
		p.cfg = next
		p.mu.Unlock()
		if err := p.persistConfig(ctx, host, next); err != nil {
			return nil, err
		}
		root := p.buildSettingsView()
		return sdui.Response(&root).
			WithToast("已恢复展示全部侧栏导航菜单", sdui.ToneSuccess).
			WithRefresh(RefreshUIManifest), nil

	case "apply_custom_brand", "save_branding":
		p.mu.RLock()
		prev := p.cfg
		p.mu.RUnlock()
		candidate := prev
		wasBrandEnabled := isBrandEnabled(prev)

		explicitBrandToggle, hasBrandToggle := ev.FormValues["brand_enabled"].(bool)
		if hasBrandToggle {
			candidate.BrandEnabled = boolPtr(explicitBrandToggle)
		}
		if action == "apply_custom_brand" {
			candidate.BrandEnabled = boolPtr(true)
			candidate.Preset = PresetCustomBrand
		} else if preset := extractPresetFromForm(ev.FormValues); preset != "" && !hasBrandToggle {
			candidate.Preset = preset
			if preset == PresetCustomBrand {
				candidate.BrandEnabled = boolPtr(true)
			}
		}

		if v, ok := ev.FormValues["app_name"].(string); ok {
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				trimmed = defaultAppName
			}
			candidate.AppName = trimmed
		}
		if v, ok := ev.FormValues["accent_light"].(string); ok {
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				candidate.AccentLight = defaultAccentLight
			} else {
				norm, valid := normalizeHexColor(trimmed)
				if !valid {
					root := p.buildSettingsView()
					return sdui.Response(&root).WithToast("浅色强调色格式无效，请使用 #RRGGBB 或 #RGB", sdui.ToneDanger), nil
				}
				candidate.AccentLight = norm
			}
		}
		if v, ok := ev.FormValues["accent_dark"].(string); ok {
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				candidate.AccentDark = defaultAccentDark
			} else {
				norm, valid := normalizeHexColor(trimmed)
				if !valid {
					root := p.buildSettingsView()
					return sdui.Response(&root).WithToast("深色强调色格式无效，请使用 #RRGGBB 或 #RGB", sdui.ToneDanger), nil
				}
				candidate.AccentDark = norm
			}
		}
		if v, ok := ev.FormValues["logo_svg"].(string); ok {
			clean := strings.TrimSpace(v)
			if clean != "" && !isSafeSVG(clean) {
				root := p.buildSettingsView()
				return sdui.Response(&root).WithToast("图标 SVG 无效或包含不安全脚本标签，已拒绝保存", sdui.ToneDanger), nil
			}
			candidate.LogoSVG = clean
		}
		if v, ok := ev.FormValues["footer_text"].(string); ok {
			candidate.FooterText = strings.TrimSpace(v)
		}
		if v, ok := ev.FormValues["hide_users"].(bool); ok {
			candidate.HideUsers = v
		} else if v, ok := ev.FormValues["hide_teams"].(bool); ok {
			candidate.HideUsers = v
		}
		if v, ok := ev.FormValues["hide_proxies"].(bool); ok {
			candidate.HideProxies = v
		}
		if v, ok := ev.FormValues["hide_scheduler"].(bool); ok {
			candidate.HideScheduler = v
		}
		if v, ok := ev.FormValues["hide_topology"].(bool); ok {
			candidate.HideTopology = v
		}
		if v, ok := ev.FormValues["hide_models"].(bool); ok {
			candidate.HideModels = v
		}
		if v, ok := ev.FormValues["rename_dashboard"].(bool); ok {
			candidate.RenameDashboard = v
		}
		if v, ok := ev.FormValues["dashboard_label_zh"].(string); ok {
			candidate.DashboardLabelZh = strings.TrimSpace(v)
		}
		if v, ok := ev.FormValues["dashboard_label_en"].(string); ok {
			candidate.DashboardLabelEn = strings.TrimSpace(v)
		}
		if v, ok := ev.FormValues["rename_topology"].(bool); ok {
			candidate.RenameTopology = v
		}
		if v, ok := ev.FormValues["topology_label_zh"].(string); ok {
			candidate.TopologyLabelZh = strings.TrimSpace(v)
		}
		if v, ok := ev.FormValues["topology_label_en"].(string); ok {
			candidate.TopologyLabelEn = strings.TrimSpace(v)
		}
		if v, ok := ev.FormValues["rename_models"].(bool); ok {
			candidate.RenameModels = v
		}
		if v, ok := ev.FormValues["models_label_zh"].(string); ok {
			candidate.ModelsLabelZh = strings.TrimSpace(v)
		}
		if v, ok := ev.FormValues["models_label_en"].(string); ok {
			candidate.ModelsLabelEn = strings.TrimSpace(v)
		}

		// Auto-enable brand override whenever the user customized brand fields and clicked Save,
		// unless they explicitly turned brand_enabled OFF from an enabled state.
		explicitlyTurnedOff := hasBrandToggle && !explicitBrandToggle && wasBrandEnabled
		if !explicitlyTurnedOff && !isBrandEnabled(candidate) && hasCustomBrandFields(candidate) {
			candidate.BrandEnabled = boolPtr(true)
		}
		if isBrandEnabled(candidate) {
			candidate.Preset = PresetCustomBrand
		} else if candidate.Preset == PresetCustomBrand {
			candidate.Preset = PresetPersonalMinimal
		}
		candidate.ColorTheme = detectColorThemeID(candidate.AccentLight, candidate.AccentDark)
		candidate.LogoStyle = detectLogoStyleID(candidate.LogoSVG)

		p.mu.Lock()
		p.cfg = candidate
		p.mu.Unlock()
		if err := p.persistConfig(ctx, host, candidate); err != nil {
			return nil, err
		}
		if host != nil {
			_ = host.Log(ctx, "info", fmt.Sprintf("saved branding enabled=%v app_name=%s light=%s dark=%s", isBrandEnabled(candidate), candidate.AppName, candidate.AccentLight, candidate.AccentDark))
		}
		root := p.buildSettingsView()
		toastMsg := "界面定制配置已保存并立即生效"
		if isBrandEnabled(candidate) {
			toastMsg = fmt.Sprintf("已保存并立即生效（站点名：%s）", firstNonEmpty(candidate.AppName, defaultAppName))
		}
		return sdui.Response(&root).
			WithToast(toastMsg, sdui.ToneSuccess).
			WithRefresh(RefreshUIManifest), nil

	case "toggle_hide_users", "toggle_hide_teams":
		return p.handleBoolToggle(ctx, host, ev, "hide_users", "hide_teams", func(c *BrandingConfig) *bool { return &c.HideUsers }, "「用户与钱包」菜单显示规则已更新")

	case "toggle_hide_proxies":
		return p.handleBoolToggle(ctx, host, ev, "hide_proxies", "", func(c *BrandingConfig) *bool { return &c.HideProxies }, "「代理与传输」菜单显示规则已更新")

	case "toggle_hide_scheduler":
		return p.handleBoolToggle(ctx, host, ev, "hide_scheduler", "", func(c *BrandingConfig) *bool { return &c.HideScheduler }, "「调度诊断」菜单显示规则已更新")

	case "toggle_hide_topology":
		return p.handleBoolToggle(ctx, host, ev, "hide_topology", "", func(c *BrandingConfig) *bool { return &c.HideTopology }, "「路由拓扑」菜单显示规则已更新")

	case "toggle_hide_models":
		return p.handleBoolToggle(ctx, host, ev, "hide_models", "", func(c *BrandingConfig) *bool { return &c.HideModels }, "「模型广场」菜单显示规则已更新")

	case "toggle_rename_dashboard":
		return p.handleBoolToggle(ctx, host, ev, "rename_dashboard", "", func(c *BrandingConfig) *bool { return &c.RenameDashboard }, "「仪表盘」命名规则已更新")

	case "toggle_rename_topology":
		return p.handleBoolToggle(ctx, host, ev, "rename_topology", "", func(c *BrandingConfig) *bool { return &c.RenameTopology }, "「路由拓扑」命名规则已更新")

	case "toggle_rename_models":
		return p.handleBoolToggle(ctx, host, ev, "rename_models", "", func(c *BrandingConfig) *bool { return &c.RenameModels }, "「模型广场」命名规则已更新")

	case "reset_branding":
		next := defaultBrandingConfig()
		p.mu.Lock()
		p.cfg = next
		p.mu.Unlock()
		if err := p.persistConfig(ctx, host, next); err != nil {
			return nil, err
		}
		root := p.buildSettingsView()
		return sdui.Response(&root).
			WithToast("已恢复词渡默认界面配置", sdui.ToneNeutral).
			WithRefresh(RefreshUIManifest), nil

	default:
		root := p.buildSettingsView()
		return sdui.Response(&root), nil
	}
}

func (p *BrandingPlugin) handleBoolToggle(
	ctx context.Context,
	host *sidecar.HostClient,
	ev sdui.UIEvent,
	formKey, legacyKey string,
	field func(*BrandingConfig) *bool,
	toastMsg string,
) (*sdui.UIResponse, error) {
	p.mu.Lock()
	next := p.cfg
	ptr := field(&next)
	if v, ok := ev.FormValues[formKey].(bool); ok {
		*ptr = v
	} else if legacyKey != "" {
		if v, ok := ev.FormValues[legacyKey].(bool); ok {
			*ptr = v
		} else {
			*ptr = !*ptr
		}
	} else {
		*ptr = !*ptr
	}
	p.cfg = next
	p.mu.Unlock()
	if err := p.persistConfig(ctx, host, next); err != nil {
		return nil, err
	}
	root := p.buildSettingsView()
	return sdui.Response(&root).
		WithToast(toastMsg, sdui.ToneSuccess).
		WithRefresh(RefreshUIManifest), nil
}

func (p *BrandingPlugin) buildSettingsView() sdui.UINode {
	cfg := p.snapshotConfig()
	brandOn := isBrandEnabled(cfg)
	activePatches := buildPatchesForConfig(cfg)

	colorThemeID := detectColorThemeID(cfg.AccentLight, cfg.AccentDark)
	logoStyleID := detectLogoStyleID(cfg.LogoSVG)

	// Card 1: Quick Scenarios & Live Brand Overview
	brandPill := sdui.StatusPill("默认词渡品牌", sdui.ToneNeutral).
		WithProp("label_zh", "默认词渡品牌").
		WithProp("label_en", "Default myToken Brand").
		WithID("brand-mode-pill")
	if brandOn {
		brandPill = sdui.StatusPill("品牌覆写已生效", sdui.ToneSuccess).
			WithProp("label_zh", "品牌覆写已生效").
			WithProp("label_en", "Custom Brand Active").
			WithID("brand-mode-pill")
	}

	effectiveName := defaultAppName
	effectiveColors := defaultAccentLight + " / " + defaultAccentDark
	effectiveFooter := "未设置"
	if brandOn {
		effectiveName = firstNonEmpty(strings.TrimSpace(cfg.AppName), defaultAppName)
		effectiveColors = fmt.Sprintf("%s / %s", firstNonEmpty(cfg.AccentLight, defaultAccentLight), firstNonEmpty(cfg.AccentDark, defaultAccentDark))
		if strings.TrimSpace(cfg.FooterText) != "" {
			effectiveFooter = strings.TrimSpace(cfg.FooterText)
		}
	}

	presetCard := sdui.MesoCard("当前生效状态与快捷方案",
		sdui.Row(
			brandPill,
			sdui.Badge(fmt.Sprintf("%d 条生效规则", len(activePatches)), sdui.ToneAccent).
				WithProp("label_zh", fmt.Sprintf("%d 条生效规则", len(activePatches))).
				WithProp("label_en", fmt.Sprintf("%d active rules", len(activePatches))).
				WithID("brand-patch-count-badge"),
			sdui.Spacer(0),
			sdui.Button("个人极简侧栏", "apply_personal_minimal", sdui.ToneNeutral).
				WithProp("label_zh", "个人极简侧栏").
				WithProp("label_en", "Minimal Sidebar").
				WithID("brand-minimal-btn"),
			sdui.Button("显示全部菜单", "apply_standard_full", sdui.ToneNeutral).
				WithProp("label_zh", "显示全部菜单").
				WithProp("label_en", "Show All Menus").
				WithID("brand-show-all-btn"),
		).WithProp("wrap", true),
		sdui.Divider(),
		sdui.KeyValueRow("生效站点标题", effectiveName).
			WithProp("label_zh", "生效站点标题").
			WithProp("label_en", "Active App Title"),
		sdui.KeyValueRow("强调色（浅色 / 深色）", effectiveColors).
			WithProp("label_zh", "强调色（浅色 / 深色）").
			WithProp("label_en", "Accent (Light / Dark)"),
		sdui.KeyValueRow("页脚文案", effectiveFooter).
			WithProp("label_zh", "页脚文案").
			WithProp("label_en", "Footer Caption"),
	).WithID("brand-preset-card").
		WithProp("title_zh", "当前生效状态与快捷方案").
		WithProp("title_en", "Active Status & Quick Presets").
		WithProp("subtitle_zh", "修改下方任意品牌配置并点击「保存并立即生效」后，窗口标题、侧栏、登录页、关于页与菜单栏将实时同步更新。").
		WithProp("subtitle_en", "Saved changes immediately sync across window title, browser tab, sidebar, menu bar, login screen, and About page.")

	// Card 2: Brand Identity & Theme Accent Palette
	colorOptions := make([]map[string]any, 0, len(colorThemePresets)+1)
	for _, ct := range colorThemePresets {
		colorOptions = append(colorOptions, map[string]any{
			"value":    ct.ID,
			"label":    ct.LabelZh,
			"label_zh": ct.LabelZh,
			"label_en": ct.LabelEn,
		})
	}
	colorOptions = append(colorOptions, map[string]any{
		"value":    "custom",
		"label":    "自定义 HEX",
		"label_zh": "自定义 HEX",
		"label_en": "Custom HEX",
	})

	logoOptions := make([]map[string]any, 0, len(logoStylePresets)+1)
	for _, ls := range logoStylePresets {
		logoOptions = append(logoOptions, map[string]any{
			"value":    ls.ID,
			"label":    ls.LabelZh,
			"label_zh": ls.LabelZh,
			"label_en": ls.LabelEn,
		})
	}
	logoOptions = append(logoOptions, map[string]any{
		"value":    "custom",
		"label":    "自定义 SVG 源码",
		"label_zh": "自定义 SVG 源码",
		"label_en": "Custom SVG Markup",
	})

	themeCard := sdui.MesoCard("品牌与主题配色",
		biSettingRow(
			"启用品牌与主题覆写", "Enable Brand & Theme Override",
			"修改下方站点名或配色保存时会自动开启；关闭则暂用词渡原生外观并保留草稿", "Auto-enables when saving custom brand values; toggle off to pause override",
			sdui.Switch("brand_enabled", brandOn).WithAction("toggle_brand_enabled").WithID("brand-enabled-sw"),
		),
		sdui.Divider(),
		biSettingRow(
			"站点名称", "App / Site Name",
			"实时替换窗口标题、浏览器标签、菜单栏、侧栏顶部、登录页、拓扑中心与关于页", "Replaces window title, browser tab, menu bar, sidebar, login, topology hub & About",
			sdui.Input("app_name", "myToken", cfg.AppName).
				WithProp("placeholder_zh", "例如：TokenApi").
				WithProp("placeholder_en", "e.g. TokenApi").
				WithProp("width", 220).
				WithAction("save_branding").
				WithID("brand-app-name-input"),
		),
		sdui.Divider(),
		biSettingRow(
			"主题强调色预设", "Accent Palette Preset",
			"一键切换精心调校的浅色/深色主色调，并实时应用至全站按钮与高亮态", "Pick a curated light/dark accent pair applied immediately across the UI",
			sdui.UINode{
				ID:       "brand-color-theme-select",
				Kind:     sdui.NodeSelect,
				BindKey:  "color_theme",
				ActionID: "select_color_theme",
				Props: map[string]any{
					"options":  colorOptions,
					"value":    colorThemeID,
					"selected": colorThemeID,
				},
			},
		),
		sdui.Divider(),
		biSettingRow(
			"浅色主题强调色", "Light Mode Accent",
			"浅色模式按钮与高亮色，HEX 格式（如 #007AFF）", "Light theme accent in HEX format (e.g. #007AFF)",
			sdui.Input("accent_light", defaultAccentLight, cfg.AccentLight).
				WithProp("width", 140).
				WithAction("save_branding").
				WithID("brand-accent-light-input"),
		),
		sdui.Divider(),
		biSettingRow(
			"深色主题强调色", "Dark Mode Accent",
			"深色模式按钮与高亮色，HEX 格式（如 #5289F7）", "Dark theme accent in HEX format (e.g. #5289F7)",
			sdui.Input("accent_dark", defaultAccentDark, cfg.AccentDark).
				WithProp("width", 140).
				WithAction("save_branding").
				WithID("brand-accent-dark-input"),
		),
		sdui.Divider(),
		biSettingRow(
			"页脚文案", "Footer Caption",
			"展示于侧栏底部、登录页底部与「关于」页，留空则隐藏", "Shown in sidebar footer, login screen, and About page; leave blank to hide",
			sdui.Input("footer_text", "例如：TokenApi 内部 AI 网关", cfg.FooterText).
				WithProp("placeholder_zh", "例如：TokenApi 内部 AI 网关").
				WithProp("placeholder_en", "e.g. Internal AI Gateway").
				WithProp("width", 240).
				WithAction("save_branding").
				WithID("brand-footer-input"),
		),
		sdui.Divider(),
		biSettingRow(
			"品牌图标样式", "Brand Icon Preset",
			"快速选择内置矢量图标，或选「自定义 SVG 源码」粘贴自有图标", "Choose a built-in vector mark or paste custom SVG markup below",
			sdui.UINode{
				ID:       "brand-logo-style-select",
				Kind:     sdui.NodeSelect,
				BindKey:  "logo_style",
				ActionID: "select_logo_style",
				Props: map[string]any{
					"options":  logoOptions,
					"value":    logoStyleID,
					"selected": logoStyleID,
				},
			},
		),
		sdui.Divider(),
		biSettingRow(
			"自定义品牌图标 (SVG)", "Custom Brand Logo (SVG)",
			"留空沿用默认棱镜图标；仅允许纯矢量 <svg> 源码（自动拦截脚本标签）", "Leave blank for default prism icon; pure <svg> vector markup only",
			sdui.Input("logo_svg", "留空使用默认图标，或粘贴 <svg viewBox=\"0 0 24 24\">...</svg>", cfg.LogoSVG).
				WithProp("placeholder_zh", "留空使用默认图标，或粘贴 <svg viewBox=\"0 0 24 24\">...</svg>").
				WithProp("placeholder_en", "Leave empty for default icon, or paste <svg viewBox=\"0 0 24 24\">...</svg>").
				WithProp("multiline", true).
				WithProp("width", 260).
				WithProp("height", 74).
				WithID("brand-logo-svg-input"),
		),
	).WithID("brand-theme-card").
		WithProp("title_zh", "品牌与主题配色").
		WithProp("title_en", "Brand Identity & Accent Palette")

	// Card 3: Sidebar Navigation Customization
	navCard := sdui.MesoCard("侧栏导航定制",
		biSettingRow(
			"隐藏「用户与钱包」菜单", "Hide Users & Wallet",
			"单人本机使用时隐藏多用户与钱包管理入口（立即生效）", "Hide multi-user & wallet menu for solo local use",
			sdui.Switch("hide_users", cfg.HideUsers).WithAction("toggle_hide_users").WithID("brand-hide-users-sw"),
		),
		sdui.Divider(),
		biSettingRow(
			"隐藏「代理与传输」菜单", "Hide Proxies & Transport",
			"直连上游无需出站代理或 TLS 指纹伪装时可隐藏", "Hide outbound proxy & TLS fingerprint page",
			sdui.Switch("hide_proxies", cfg.HideProxies).WithAction("toggle_hide_proxies").WithID("brand-hide-proxies-sw"),
		),
		sdui.Divider(),
		biSettingRow(
			"隐藏「调度诊断」菜单", "Hide Scheduler Diagnostics",
			"不需要交互式评分模拟时可精简该导航项", "Hide interactive scheduler scoring simulator",
			sdui.Switch("hide_scheduler", cfg.HideScheduler).WithAction("toggle_hide_scheduler").WithID("brand-hide-scheduler-sw"),
		),
		sdui.Divider(),
		biSettingRow(
			"隐藏「路由拓扑」菜单", "Hide Route Topology",
			"如更偏好直接看仪表盘与模型，可隐藏实时拓扑画布入口", "Hide live topology canvas nav item",
			sdui.Switch("hide_topology", cfg.HideTopology).WithAction("toggle_hide_topology").WithID("brand-hide-topology-sw"),
		),
		sdui.Divider(),
		biSettingRow(
			"隐藏「模型广场」菜单", "Hide Model Plaza",
			"精简侧栏时可隐藏模型目录与价格表入口", "Hide model directory & pricing catalog nav item",
			sdui.Switch("hide_models", cfg.HideModels).WithAction("toggle_hide_models").WithID("brand-hide-models-sw"),
		),
		sdui.Divider(),
		biSettingRow(
			"自定义「仪表盘」名称", "Rename Dashboard",
			"开启后将侧栏与页头「仪表盘」替换为下方自定义标题", "Replace sidebar & titlebar label for Dashboard",
			sdui.Switch("rename_dashboard", cfg.RenameDashboard).WithAction("toggle_rename_dashboard").WithID("brand-rename-dash-sw"),
		),
		sdui.Divider(),
		biSettingRow(
			"仪表盘中 / 英文名称", "Dashboard Label (ZH / EN)",
			"开启上方开关后生效，点击底部保存按钮更新", "Applied when toggle above is enabled",
			sdui.Row(
				sdui.Input("dashboard_label_zh", "用量概览", cfg.DashboardLabelZh).WithProp("width", 126).WithID("brand-dash-zh-input"),
				sdui.Input("dashboard_label_en", "Usage Overview", cfg.DashboardLabelEn).WithProp("width", 140).WithID("brand-dash-en-input"),
			).WithProp("gap", 6),
		),
		sdui.Divider(),
		biSettingRow(
			"自定义「路由拓扑」名称", "Rename Route Topology",
			"开启后将侧栏「路由拓扑」替换为下方自定义标题", "Replace sidebar & titlebar label for Route Topology",
			sdui.Switch("rename_topology", cfg.RenameTopology).WithAction("toggle_rename_topology").WithID("brand-rename-topo-sw"),
		),
		sdui.Divider(),
		biSettingRow(
			"路由拓扑中 / 英文名称", "Topology Label (ZH / EN)",
			"开启上方开关后生效，点击底部保存按钮更新", "Applied when toggle above is enabled",
			sdui.Row(
				sdui.Input("topology_label_zh", "网关拓扑", cfg.TopologyLabelZh).WithProp("width", 126).WithID("brand-topo-zh-input"),
				sdui.Input("topology_label_en", "Gateway Topology", cfg.TopologyLabelEn).WithProp("width", 140).WithID("brand-topo-en-input"),
			).WithProp("gap", 6),
		),
		sdui.Divider(),
		biSettingRow(
			"自定义「模型广场」名称", "Rename Model Plaza",
			"开启后将侧栏「模型广场」替换为下方自定义标题", "Replace sidebar & titlebar label for Model Plaza",
			sdui.Switch("rename_models", cfg.RenameModels).WithAction("toggle_rename_models").WithID("brand-rename-models-sw"),
		),
		sdui.Divider(),
		biSettingRow(
			"模型广场中 / 英文名称", "Models Label (ZH / EN)",
			"开启上方开关后生效，点击底部保存按钮更新", "Applied when toggle above is enabled",
			sdui.Row(
				sdui.Input("models_label_zh", "模型目录", cfg.ModelsLabelZh).WithProp("width", 126).WithID("brand-models-zh-input"),
				sdui.Input("models_label_en", "Model Catalog", cfg.ModelsLabelEn).WithProp("width", 140).WithID("brand-models-en-input"),
			).WithProp("gap", 6),
		),
	).WithID("brand-nav-card").
		WithProp("title_zh", "侧栏导航定制").
		WithProp("title_en", "Sidebar Navigation Customization")

	// Card 4: Active Rules Preview & Primary Actions
	cols := []sdui.TableColumnSpec{
		{ID: "scope", TitleZh: "作用范围", TitleEn: "Scope", Width: 96, Renderer: "text"},
		{ID: "op", TitleZh: "操作类型", TitleEn: "Action", Width: 96, Renderer: "text"},
		{ID: "detail", TitleZh: "生效效果说明", TitleEn: "Effect", Renderer: "text"},
	}
	rows := make([]map[string]any, 0, len(activePatches))
	for _, pt := range activePatches {
		rows = append(rows, map[string]any{
			"scope":  scopeLabel(pt.Target),
			"op":     opLabel(pt.Op),
			"detail": describePatch(pt),
		})
	}
	var previewBody sdui.UINode
	if len(rows) > 0 {
		previewBody = sdui.DataTable(cols, rows).WithID("brand-patches-table")
	} else {
		previewBody = sdui.Text("当前无生效的界面覆写规则，界面保持词渡原生默认状态。").
			WithProp("text_zh", "当前无生效的界面覆写规则，界面保持词渡原生默认状态。").
			WithProp("text_en", "No active UI customization rules; default myToken appearance is active.").
			WithProp("muted", true).
			WithID("brand-patches-empty")
	}

	previewCard := sdui.MesoCard("当前生效的界面规则",
		previewBody,
		sdui.Divider(),
		sdui.Row(
			sdui.Button("恢复默认", "reset_branding", sdui.ToneDanger).
				WithProp("label_zh", "恢复默认").
				WithProp("label_en", "Reset Defaults").
				WithID("brand-reset-btn"),
			sdui.Spacer(0),
			sdui.Button("保存并立即生效", "save_branding", sdui.ToneAccent).
				WithProp("label_zh", "保存并立即生效").
				WithProp("label_en", "Save & Apply Now").
				WithID("brand-save-btn"),
		),
	).WithID("brand-preview-card").
		WithProp("title_zh", "当前生效的界面规则").
		WithProp("title_en", "Active Customization Rules")

	return sdui.Column(
		presetCard,
		themeCard,
		navCard,
		previewCard,
	).WithID("brand-settings-root").WithProp("gap", 12)
}

func biSettingRow(titleZh, titleEn, subZh, subEn string, control sdui.UINode) sdui.UINode {
	return sdui.SettingRow(titleZh, subZh, control).
		WithProp("title_zh", titleZh).
		WithProp("title_en", titleEn).
		WithProp("subtitle_zh", subZh).
		WithProp("subtitle_en", subEn)
}

func (p *BrandingPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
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

func (p *BrandingPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollection, kvKeyConfig); err == nil && found && len(raw) > 0 {
		var bc BrandingConfig
		if err := json.Unmarshal(raw, &bc); err == nil {
			if normalizePreset(bc.Preset) == "" {
				bc.Preset = PresetPersonalMinimal
			}
			// Seamlessly migrate legacy v1.0.0 demo defaults to myToken-native values.
			if strings.TrimSpace(bc.AppName) == "" || strings.TrimSpace(bc.AppName) == "Acme AI Hub" {
				bc.AppName = defaultAppName
			}
			if norm, ok := normalizeHexColor(bc.AccentLight); !ok || strings.EqualFold(norm, "#2563EB") {
				bc.AccentLight = defaultAccentLight
			} else {
				bc.AccentLight = norm
			}
			if norm, ok := normalizeHexColor(bc.AccentDark); !ok || strings.EqualFold(norm, "#60A5FA") {
				bc.AccentDark = defaultAccentDark
			} else {
				bc.AccentDark = norm
			}
			if strings.TrimSpace(bc.FooterText) == "Powered by Acme AI Hub" {
				bc.FooterText = ""
			}
			if strings.TrimSpace(bc.LogoSVG) == legacyDemoLogoSVG {
				bc.LogoSVG = ""
			}
			if bc.BrandEnabled == nil {
				bc.BrandEnabled = boolPtr(normalizePreset(bc.Preset) == PresetCustomBrand)
			}
			if bc.HideTeams && !bc.HideUsers {
				bc.HideUsers = true
				bc.HideTeams = false
			}
			if strings.TrimSpace(bc.DashboardLabelZh) == "" {
				bc.DashboardLabelZh = "用量概览"
			}
			if strings.TrimSpace(bc.DashboardLabelEn) == "" {
				bc.DashboardLabelEn = "Usage Overview"
			}
			if strings.TrimSpace(bc.TopologyLabelZh) == "" {
				bc.TopologyLabelZh = "网关拓扑"
			}
			if strings.TrimSpace(bc.TopologyLabelEn) == "" {
				bc.TopologyLabelEn = "Gateway Topology"
			}
			if strings.TrimSpace(bc.ModelsLabelZh) == "" {
				bc.ModelsLabelZh = "模型目录"
			}
			if strings.TrimSpace(bc.ModelsLabelEn) == "" {
				bc.ModelsLabelEn = "Model Catalog"
			}
			bc.ColorTheme = detectColorThemeID(bc.AccentLight, bc.AccentDark)
			bc.LogoStyle = detectLogoStyleID(bc.LogoSVG)
			p.mu.Lock()
			p.cfg = bc
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.loaded = true
	p.mu.Unlock()
}

func (p *BrandingPlugin) persistConfig(ctx context.Context, host *sidecar.HostClient, cfg BrandingConfig) error {
	if host == nil {
		return nil
	}
	cfg.HideTeams = false
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvKeyConfig, b, nil, 0)
	return err
}

func (p *BrandingPlugin) snapshotConfig() BrandingConfig {
	p.mu.RLock()
	defer p.mu.RUnlock()
	cp := p.cfg
	if cp.BrandEnabled != nil {
		v := *cp.BrandEnabled
		cp.BrandEnabled = &v
	}
	return cp
}

func findColorThemePreset(id string) (colorThemePreset, bool) {
	for _, ct := range colorThemePresets {
		if strings.EqualFold(ct.ID, id) {
			return ct, true
		}
	}
	return colorThemePreset{}, false
}

func detectColorThemeID(light, dark string) string {
	for _, ct := range colorThemePresets {
		if strings.EqualFold(strings.TrimSpace(light), ct.Light) && strings.EqualFold(strings.TrimSpace(dark), ct.Dark) {
			return ct.ID
		}
	}
	return "custom"
}

func findLogoStylePreset(id string) (logoStylePreset, bool) {
	for _, ls := range logoStylePresets {
		if strings.EqualFold(ls.ID, id) {
			return ls, true
		}
	}
	return logoStylePreset{}, false
}

func detectLogoStyleID(svg string) string {
	clean := strings.TrimSpace(svg)
	for _, ls := range logoStylePresets {
		if clean == ls.SVG {
			return ls.ID
		}
	}
	return "custom"
}

func scopeLabel(target string) string {
	switch target {
	case "v1:theme:brand":
		return "品牌主题"
	case "v1:nav:sidebar":
		return "侧栏导航"
	default:
		return target
	}
}

func opLabel(op sdui.PatchOp) string {
	switch op {
	case sdui.PatchOverrideTheme:
		return "覆写品牌"
	case sdui.PatchHideNavItem:
		return "隐藏菜单"
	case sdui.PatchRenameNavItem:
		return "重命名菜单"
	default:
		return string(op)
	}
}

func navItemChineseName(id string) string {
	switch id {
	case "users":
		return "用户与钱包"
	case "proxies":
		return "代理与传输"
	case "scheduler":
		return "调度诊断"
	case "topology":
		return "路由拓扑"
	case "models":
		return "模型广场"
	case "dashboard":
		return "仪表盘"
	default:
		return id
	}
}

func describePatch(pt sdui.UIPatch) string {
	switch pt.Op {
	case sdui.PatchOverrideTheme:
		if pt.Theme != nil {
			name := firstNonEmpty(pt.Theme.AppName, defaultAppName)
			parts := []string{fmt.Sprintf("站点名「%s」", name)}
			parts = append(parts, fmt.Sprintf("浅色 %s · 深色 %s", pt.Theme.AccentLight, pt.Theme.AccentDark))
			if strings.TrimSpace(pt.Theme.FooterText) != "" {
				parts = append(parts, "页脚「"+strings.TrimSpace(pt.Theme.FooterText)+"」")
			}
			if strings.TrimSpace(pt.Theme.LogoSVG) != "" {
				parts = append(parts, "自定义图标")
			}
			return strings.Join(parts, " · ")
		}
	case sdui.PatchHideNavItem:
		return fmt.Sprintf("隐藏侧栏菜单「%s」", navItemChineseName(pt.ItemID))
	case sdui.PatchRenameNavItem:
		return fmt.Sprintf("将「%s」重命名为「%s」", navItemChineseName(pt.ItemID), pt.LabelZh)
	}
	return pt.Description
}

func presetShortName(preset string) string {
	switch normalizePreset(preset) {
	case PresetCustomBrand:
		return "品牌定制"
	case PresetStandard:
		return "标准完整"
	default:
		return "个人极简"
	}
}

func normalizePreset(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case PresetPersonalMinimal, "个人极简":
		return PresetPersonalMinimal
	case PresetCustomBrand, "品牌定制", "自定义白标":
		return PresetCustomBrand
	case PresetStandard, "标准完整":
		return PresetStandard
	default:
		return ""
	}
}

func extractPresetFromForm(vals map[string]any) string {
	if vals == nil {
		return ""
	}
	if p := normalizePreset(asString(vals["preset_label"])); p != "" {
		return p
	}
	if p := normalizePreset(asString(vals["preset"])); p != "" {
		return p
	}
	switch v := vals["preset"].(type) {
	case int:
		if v == 1 {
			return PresetCustomBrand
		}
		if v == 0 {
			return PresetPersonalMinimal
		}
	case float64:
		if int(v) == 1 {
			return PresetCustomBrand
		}
		if int(v) == 0 {
			return PresetPersonalMinimal
		}
	}
	return ""
}

func normalizeHexColor(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if !strings.HasPrefix(s, "#") {
		s = "#" + s
	}
	if !isValidHexColor(s) {
		return "", false
	}
	return strings.ToUpper(s), true
}

func isValidHexColor(s string) bool {
	if !strings.HasPrefix(s, "#") {
		return false
	}
	hexPart := s[1:]
	if len(hexPart) != 3 && len(hexPart) != 6 {
		return false
	}
	for _, r := range hexPart {
		isHex := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func isSafeSVG(raw string) bool {
	lower := strings.ToLower(raw)
	if !strings.Contains(lower, "<svg") || !strings.Contains(lower, "</svg>") {
		return false
	}
	for _, forbidden := range []string{"<script", "javascript:", "onload=", "onerror=", "onclick=", "<foreignobject"} {
		if strings.Contains(lower, forbidden) {
			return false
		}
	}
	return true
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
