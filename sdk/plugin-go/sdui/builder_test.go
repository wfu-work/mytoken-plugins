package sdui_test

import (
	"encoding/json"
	"testing"

	"mytoken.dev/sdk/plugin-go/sdui"
)

func TestFluentMesoSDUIBuilderRoundTrip(t *testing.T) {
	root := sdui.MesoCard("Provider Quota",
		sdui.Column(
			sdui.Row(
				sdui.KpiMetric("Balance", "$48.20", "Auto-synced", sdui.ToneSuccess),
				sdui.StatusPill("Healthy", sdui.ToneSuccess),
			),
			sdui.KeyValueRow("Account", "team@example.com"),
			sdui.Chart("line", "24h Spend", []map[string]any{{"t": "00:00", "v": 1.2}}),
			sdui.Markdown("**Quota resets** at 00:00 UTC."),
			sdui.SettingRow("Auto-refresh", "Poll every 5m", sdui.Switch("auto_refresh", true)),
			sdui.Segmented("window", []string{"1h", "24h", "7d"}, "24h"),
			sdui.DataTable(
				[]sdui.TableColumnSpec{{ID: "model", TitleZh: "模型", TitleEn: "Model", Renderer: "meta:model"}},
				[]map[string]any{{"model": "claude-sonnet-4-6"}},
			),
			sdui.QRCode("https://pay.example.com/qr/123", "Scan to pay"),
			sdui.Button("Refresh Now", "refresh_quota", sdui.ToneAccent).WithID("btn-refresh"),
		),
	).WithID("quota-root")

	resp := sdui.Response(&root).
		WithToast("Loaded quota", sdui.ToneSuccess).
		WithRefresh("providers")

	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("json.Marshal UIResponse: %v", err)
	}
	var decoded sdui.UIResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal UIResponse: %v", err)
	}
	if decoded.Root == nil || decoded.Root.ID != "quota-root" || decoded.Root.Kind != sdui.NodeMesoCard {
		t.Fatalf("unexpected decoded root: %+v", decoded.Root)
	}
	if decoded.Toast == nil || decoded.Toast.Text != "Loaded quota" || len(decoded.RefreshHost) != 1 {
		t.Fatalf("unexpected decoded response metadata: %+v", decoded)
	}

	colPatch := sdui.TableInsertColumnPatch("p-col", "v1:table:usage_logs", "model", sdui.TableColumnSpec{
		ID: "mod", TitleZh: "审核", TitleEn: "Moderation", Width: 84, Renderer: "slot:mod_badge",
	})
	navPatch := sdui.NavHidePatch("p-nav", "teams")
	themePatch := sdui.ThemeOverridePatch("p-theme", sdui.ThemeOverride{
		AppName:     "Acme AI Hub",
		AccentLight: "#2563EB",
		AccentDark:  "#60A5FA",
	})
	if colPatch.Op != sdui.PatchInsertColumn || navPatch.Op != sdui.PatchHideNavItem || themePatch.Op != sdui.PatchOverrideTheme {
		t.Fatalf("unexpected patch ops: %v %v %v", colPatch.Op, navPatch.Op, themePatch.Op)
	}
}
