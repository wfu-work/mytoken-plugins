package main

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestJSONValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var m struct {
		ID           string   `json:"id"`
		Runtime      string   `json:"runtime"`
		Entrypoint   string   `json:"entrypoint"`
		Permissions  []string `json:"permissions"`
		SettingsTabs []struct {
			ID      string `json:"id"`
			TitleZh string `json:"title_zh"`
		} `json:"settings_tabs"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || m.Entrypoint == "" {
		t.Fatalf("unexpected manifest identity: %+v", m)
	}
	for _, need := range []string{"kv.storage", "ui.slot", "ui.patch", "ui.theme"} {
		if !slices.Contains(m.Permissions, need) {
			t.Fatalf("manifest missing permission %q: %v", need, m.Permissions)
		}
	}
	if len(m.SettingsTabs) != 1 || m.SettingsTabs[0].TitleZh != "界面定制" {
		t.Fatalf("unexpected settings_tabs: %+v", m.SettingsTabs)
	}
}

func TestPersonalMinimalPresetPatches(t *testing.T) {
	ctx := context.Background()
	plug := NewBrandingPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "ui.slot", "ui.patch", "ui.theme"),
	)

	patches, err := h.GetUIPatches(ctx)
	if err != nil {
		t.Fatalf("GetUIPatches: %v", err)
	}
	var foundHideUsers, foundTheme bool
	for _, p := range patches {
		if p.Target == "v1:nav:sidebar" && p.Op == sdui.PatchHideNavItem && p.ItemID == "users" && p.Enabled {
			foundHideUsers = true
		}
		if p.Op == sdui.PatchOverrideTheme {
			foundTheme = true
		}
	}
	if !foundHideUsers {
		t.Fatalf("personal_minimal missing expected hide_users sidebar patch: patches=%+v", patches)
	}
	if foundTheme {
		t.Fatalf("personal_minimal should not emit override_theme patch: %+v", patches)
	}
}

func TestCustomBrandPersistenceAndRefreshHost(t *testing.T) {
	ctx := context.Background()
	plug := NewBrandingPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "ui.slot", "ui.patch", "ui.theme"),
	)

	// Render Settings tab view ("白标与界面定制").
	settingsView, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "page:settings/branding-whitelabel",
		Kind:   "settings",
		Route:  "settings/branding-whitelabel",
	})
	if err != nil || settingsView.Root == nil {
		t.Fatalf("RenderUIView settings failed: view=%+v err=%v", settingsView, err)
	}
	if findNodeByID(settingsView.Root, "brand-preset-card") == nil {
		t.Fatal("expected brand-preset-card in settings view")
	}

	// Save custom_brand config via UIEvent -> persists to KV and emits RefreshHost: ["ui_manifest"].
	customSVG := `<svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="8" fill="currentColor"/></svg>`
	resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "settings:branding-whitelabel",
		ActionID: "save_branding",
		FormValues: map[string]any{
			"preset":             PresetCustomBrand,
			"app_name":           "Nova Cloud AI",
			"accent_light":       "#0F766E",
			"accent_dark":        "#2DD4BF",
			"logo_svg":           customSVG,
			"footer_text":        "Nova Internal Gateway",
			"hide_users":         true,
			"hide_proxies":       true,
			"hide_scheduler":     true,
			"rename_dashboard":   true,
			"dashboard_label_zh": "总览大盘",
			"dashboard_label_en": "Overview",
		},
	})
	if err != nil || resp.Root == nil {
		t.Fatalf("save_branding failed: resp=%+v err=%v", resp, err)
	}
	if !slices.Equal(resp.RefreshHost, []string{"ui_manifest"}) {
		t.Fatalf("expected RefreshHost=[\"ui_manifest\"], got %v", resp.RefreshHost)
	}

	// Verify GetUIPatches reflects custom_brand theme override + sidebar patches.
	patches, err := h.GetUIPatches(ctx)
	if err != nil {
		t.Fatalf("GetUIPatches after custom_brand: %v", err)
	}
	var gotTheme *sdui.ThemeOverride
	var hidUsers, hidProxies, hidScheduler, renamedDash bool
	for _, pt := range patches {
		switch {
		case pt.Target == "v1:theme:brand" && pt.Op == sdui.PatchOverrideTheme && pt.Enabled:
			gotTheme = pt.Theme
		case pt.Target == "v1:nav:sidebar" && pt.Op == sdui.PatchHideNavItem && pt.ItemID == "users":
			hidUsers = true
		case pt.Target == "v1:nav:sidebar" && pt.Op == sdui.PatchHideNavItem && pt.ItemID == "proxies":
			hidProxies = true
		case pt.Target == "v1:nav:sidebar" && pt.Op == sdui.PatchHideNavItem && pt.ItemID == "scheduler":
			hidScheduler = true
		case pt.Target == "v1:nav:sidebar" && pt.Op == sdui.PatchRenameNavItem && pt.ItemID == "dashboard" && pt.LabelZh == "总览大盘":
			renamedDash = true
		}
	}
	if gotTheme == nil {
		t.Fatalf("expected v1:theme:brand override_theme patch, got %+v", patches)
	}
	if gotTheme.AppName != "Nova Cloud AI" || gotTheme.AccentLight != "#0F766E" || gotTheme.AccentDark != "#2DD4BF" || gotTheme.LogoSVG != customSVG || gotTheme.FooterText != "Nova Internal Gateway" {
		t.Fatalf("unexpected ThemeOverride: %+v", gotTheme)
	}
	if !hidUsers || !hidProxies || !hidScheduler || !renamedDash {
		t.Fatalf("missing sidebar patches: hidUsers=%v hidProxies=%v hidScheduler=%v renamedDash=%v", hidUsers, hidProxies, hidScheduler, renamedDash)
	}

	// Verify validation rejects invalid hex color & unsafe SVG without mutating saved KV config.
	badHexResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "save_branding",
		FormValues: map[string]any{"accent_light": "not-a-hex"},
	})
	if err != nil || badHexResp.Toast == nil || badHexResp.Toast.Tone != sdui.ToneDanger {
		t.Fatalf("expected danger toast for invalid hex, got resp=%+v err=%v", badHexResp, err)
	}
	badSVGResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "save_branding",
		FormValues: map[string]any{"logo_svg": "<svg><script>alert(1)</script></svg>"},
	})
	if err != nil || badSVGResp.Toast == nil || badSVGResp.Toast.Tone != sdui.ToneDanger {
		t.Fatalf("expected danger toast for unsafe SVG, got resp=%+v err=%v", badSVGResp, err)
	}

	// Toggle switch emits RefreshHost: ["ui_manifest"] and updates patches.
	togResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "toggle_hide_proxies",
		FormValues: map[string]any{"hide_proxies": false},
	})
	if err != nil || !slices.Equal(togResp.RefreshHost, []string{"ui_manifest"}) {
		t.Fatalf("toggle_hide_proxies expected RefreshHost=[\"ui_manifest\"], got resp=%+v err=%v", togResp, err)
	}
	patchesAfterToggle, err := h.GetUIPatches(ctx)
	if err != nil {
		t.Fatalf("GetUIPatches after toggle: %v", err)
	}
	for _, pt := range patchesAfterToggle {
		if pt.Op == sdui.PatchHideNavItem && pt.ItemID == "proxies" {
			t.Fatalf("expected proxies hide patch removed after toggling off: %+v", patchesAfterToggle)
		}
	}

	// Reset restores personal_minimal and emits RefreshHost: ["ui_manifest"].
	resetResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ActionID: "reset_branding",
	})
	if err != nil || !slices.Equal(resetResp.RefreshHost, []string{"ui_manifest"}) {
		t.Fatalf("reset_branding expected RefreshHost=[\"ui_manifest\"], got resp=%+v err=%v", resetResp, err)
	}
	patchesAfterReset, err := h.GetUIPatches(ctx)
	if err != nil {
		t.Fatalf("GetUIPatches after reset: %v", err)
	}
	for _, pt := range patchesAfterReset {
		if pt.Op == sdui.PatchOverrideTheme {
			t.Fatalf("expected no override_theme patch after reset to personal_minimal, got %+v", patchesAfterReset)
		}
	}
}

func TestSaveBrandingAutoEnablesAndColorLogoPresets(t *testing.T) {
	ctx := context.Background()
	plug := NewBrandingPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "ui.slot", "ui.patch", "ui.theme"),
	)

	// 1. User types a custom AppName without touching any mode switcher and clicks Save -> auto-enables brand override!
	resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ActionID: "save_branding",
		FormValues: map[string]any{
			"app_name":     "TokenApi",
			"accent_light": "0f766e", // missing '#' should auto-normalize to #0F766E
		},
	})
	if err != nil || resp.Toast == nil || resp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("save_branding auto-enable failed: resp=%+v err=%v", resp, err)
	}
	if !slices.Equal(resp.RefreshHost, []string{"ui_manifest"}) {
		t.Fatalf("expected ui_manifest refresh, got %v", resp.RefreshHost)
	}
	patches, err := h.GetUIPatches(ctx)
	if err != nil {
		t.Fatalf("GetUIPatches: %v", err)
	}
	var gotTheme *sdui.ThemeOverride
	for _, pt := range patches {
		if pt.Op == sdui.PatchOverrideTheme && pt.Theme != nil {
			gotTheme = pt.Theme
		}
	}
	if gotTheme == nil || gotTheme.AppName != "TokenApi" || gotTheme.AccentLight != "#0F766E" {
		t.Fatalf("expected auto-enabled ThemeOverride TokenApi / #0F766E, got %+v", gotTheme)
	}

	// 2. Selecting a color theme preset updates both Light & Dark accents immediately.
	colorResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "select_color_theme",
		FormValues: map[string]any{"color_theme": "purple"},
	})
	if err != nil || colorResp.Toast == nil || colorResp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("select_color_theme failed: resp=%+v err=%v", colorResp, err)
	}
	patches, _ = h.GetUIPatches(ctx)
	gotTheme = nil
	for _, pt := range patches {
		if pt.Op == sdui.PatchOverrideTheme && pt.Theme != nil {
			gotTheme = pt.Theme
		}
	}
	if gotTheme == nil || gotTheme.AccentLight != "#7C3AED" || gotTheme.AccentDark != "#A78BFA" {
		t.Fatalf("expected purple preset accents #7C3AED/#A78BFA, got %+v", gotTheme)
	}

	// 3. Selecting a logo preset updates LogoSVG immediately.
	logoResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "select_logo_style",
		FormValues: map[string]any{"logo_style": "spark"},
	})
	if err != nil || logoResp.Toast == nil || logoResp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("select_logo_style failed: resp=%+v err=%v", logoResp, err)
	}
	patches, _ = h.GetUIPatches(ctx)
	gotTheme = nil
	for _, pt := range patches {
		if pt.Op == sdui.PatchOverrideTheme && pt.Theme != nil {
			gotTheme = pt.Theme
		}
	}
	if gotTheme == nil || gotTheme.LogoSVG == "" {
		t.Fatalf("expected spark preset LogoSVG populated, got %+v", gotTheme)
	}

	// 4. Toggling brand_enabled OFF pauses override while preserving saved values; toggling ON restores them.
	_, err = h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "toggle_brand_enabled",
		FormValues: map[string]any{"brand_enabled": false},
	})
	if err != nil {
		t.Fatalf("toggle_brand_enabled off: %v", err)
	}
	patches, _ = h.GetUIPatches(ctx)
	for _, pt := range patches {
		if pt.Op == sdui.PatchOverrideTheme {
			t.Fatalf("expected no theme override when brand_enabled=false, got %+v", patches)
		}
	}
	_, err = h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "toggle_brand_enabled",
		FormValues: map[string]any{"brand_enabled": true},
	})
	if err != nil {
		t.Fatalf("toggle_brand_enabled on: %v", err)
	}
	patches, _ = h.GetUIPatches(ctx)
	gotTheme = nil
	for _, pt := range patches {
		if pt.Op == sdui.PatchOverrideTheme && pt.Theme != nil {
			gotTheme = pt.Theme
		}
	}
	if gotTheme == nil || gotTheme.AppName != "TokenApi" || gotTheme.AccentLight != "#7C3AED" {
		t.Fatalf("expected saved brand fields restored on re-enable, got %+v", gotTheme)
	}

	// 5. Extended nav rules: hide topology/models & apply_standard_full.
	_, _ = h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "toggle_hide_topology",
		FormValues: map[string]any{"hide_topology": true},
	})
	_, _ = h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "toggle_hide_models",
		FormValues: map[string]any{"hide_models": true},
	})
	patches, _ = h.GetUIPatches(ctx)
	var hidTopo, hidModels bool
	for _, pt := range patches {
		if pt.Op == sdui.PatchHideNavItem && pt.ItemID == "topology" {
			hidTopo = true
		}
		if pt.Op == sdui.PatchHideNavItem && pt.ItemID == "models" {
			hidModels = true
		}
	}
	if !hidTopo || !hidModels {
		t.Fatalf("expected hide patches for topology and models, got %+v", patches)
	}

	_, _ = h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ActionID: "apply_standard_full",
	})
	patches, _ = h.GetUIPatches(ctx)
	for _, pt := range patches {
		if pt.Op == sdui.PatchHideNavItem {
			t.Fatalf("expected all hide patches cleared by apply_standard_full, got %+v", patches)
		}
	}
}

func findNodeByID(n *sdui.UINode, id string) *sdui.UINode {
	if n == nil {
		return nil
	}
	if n.ID == id {
		return n
	}
	for i := range n.Children {
		if found := findNodeByID(&n.Children[i], id); found != nil {
			return found
		}
	}
	return nil
}
