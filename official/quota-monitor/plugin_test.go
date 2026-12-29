package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestIntegrity(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var mf struct {
		ID          string   `json:"id"`
		NameZh      string   `json:"name_zh"`
		NameEn      string   `json:"name_en"`
		Entrypoint  string   `json:"entrypoint"`
		Permissions []string `json:"permissions"`
		Pages       []struct {
			ID    string `json:"id"`
			Route string `json:"route"`
		} `json:"pages"`
		Slots []struct {
			SlotID string `json:"slot_id"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if mf.ID != PluginID || mf.Entrypoint != "quota-monitor" || mf.NameZh == "" || mf.NameEn == "" {
		t.Fatalf("unexpected manifest header: %+v", mf)
	}
	if len(mf.Pages) != 1 || mf.Pages[0].Route != "overview" {
		t.Fatalf("expected 1 overview page, got %+v", mf.Pages)
	}
	if len(mf.Slots) != 3 {
		t.Fatalf("expected 3 host slots, got %+v", mf.Slots)
	}
}

func TestMultiPlatformBalanceAndQuotaProbes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/deepseek/user/balance":
			_, _ = w.Write([]byte(`{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"48.50","granted_balance":"10.00","topped_up_balance":"38.50"}]}`))
		case "/moonshot/v1/users/me/balance":
			_, _ = w.Write([]byte(`{"data":{"available_balance":125.75,"voucher_balance":25.00,"cash_balance":100.75}}`))
		case "/openrouter/api/v1/credits":
			_, _ = w.Write([]byte(`{"data":{"total_credits":100.0,"total_usage":32.5}}`))
		case "/openrouter/api/v1/auth/key":
			_, _ = w.Write([]byte(`{"data":{"usage":32.5,"usage_daily":1.2,"usage_weekly":8.4,"usage_monthly":22.0}}`))
		case "/siliconflow/v1/user/info":
			_, _ = w.Write([]byte(`{"data":{"balance":"12.00","chargeBalance":"88.00","totalBalance":"100.00"}}`))
		case "/relay/v1/dashboard/billing/subscription":
			_, _ = w.Write([]byte(`{"hard_limit_usd":50.0}`))
		case "/relay/v1/dashboard/billing/usage":
			_, _ = w.Write([]byte(`{"total_usage":1250}`)) // $12.50 in cents
		case "/relay/api/user/self":
			if r.Header.Get("New-Api-User") != "42" {
				http.Error(w, "missing New-Api-User", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"quota":7500000,"used_quota":2500000,"group":"vip"}}`))
		case "/claude/api/oauth/usage":
			_, _ = w.Write([]byte(`{"five_hour":{"utilization":0.175,"resets_at":"2026-12-13T05:00:00Z"},"seven_day":{"utilization":0.946,"resets_at":"2026-12-18T00:00:00Z"}}`))
		case "/codex/wham/usage":
			_, _ = w.Write([]byte(`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":24.5,"reset_after_seconds":7200},"secondary_window":{"used_percent":61.0,"reset_after_seconds":259200}}}`))
		case "/cloudcode/v1internal:loadCodeAssist":
			_, _ = w.Write([]byte(`{"currentTier":{"name":"Google AI Ultra · 20x"},"gemini_5h_pct":17.5,"gemini_7d_pct":94.6,"claude_5h_pct":1.0,"claude_7d_pct":6.9}`))
		case "/openai/v1/organization/costs":
			_, _ = w.Write([]byte(`{"data":[{"results":[{"amount":{"value":14.25}},{"amount":{"value":5.75}}]}]}`))
		case "/custom/balance":
			_, _ = w.Write([]byte(`{"status":"ok","wallet":{"remaining_units":2500000,"limit_units":10000000}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug := NewQuotaMonitorPlugin()
	ctx := context.Background()

	// 1. DeepSeek
	ds, err := plug.probeAccount(ctx, MonitoredAccount{Platform: "deepseek", EndpointURL: srv.URL + "/deepseek/user/balance", APIKey: "sk-ds"})
	if err != nil || ds.Balance == nil || ds.Balance.Available != 48.50 || ds.Balance.Currency != "CNY" || ds.Balance.Granted != 10.0 {
		t.Fatalf("DeepSeek probe failed: res=%+v err=%v", ds, err)
	}

	// 2. Moonshot Kimi
	km, err := plug.probeAccount(ctx, MonitoredAccount{Platform: "moonshot", EndpointURL: srv.URL + "/moonshot/v1/users/me/balance", APIKey: "sk-km"})
	if err != nil || km.Balance == nil || km.Balance.Available != 125.75 || km.Balance.ToppedUp != 100.75 {
		t.Fatalf("Moonshot probe failed: res=%+v err=%v", km, err)
	}

	// 3. OpenRouter (credits + key daily/weekly/monthly enrichment)
	or, err := plug.probeAccount(ctx, MonitoredAccount{Platform: "openrouter", EndpointURL: srv.URL + "/openrouter/api/v1/credits", APIKey: "sk-or"})
	if err != nil || or.Balance == nil || or.Balance.Available != 67.5 || or.Balance.DailyUsedUSD != 1.2 || or.Balance.WeeklyUsedUSD != 8.4 {
		t.Fatalf("OpenRouter probe failed: res=%+v err=%v", or, err)
	}

	// 4. SiliconFlow
	sf, err := plug.probeAccount(ctx, MonitoredAccount{Platform: "siliconflow", EndpointURL: srv.URL + "/siliconflow/v1/user/info", APIKey: "sk-sf"})
	if err != nil || sf.Balance == nil || sf.Balance.Available != 100.0 || sf.Balance.Granted != 12.0 {
		t.Fatalf("SiliconFlow probe failed: res=%+v err=%v", sf, err)
	}

	// 5a. New API / One API (API Key billing endpoints)
	na, err := plug.probeAccount(ctx, MonitoredAccount{Platform: "newapi", EndpointURL: srv.URL + "/relay", APIKey: "sk-relay"})
	if err != nil || na.Balance == nil || na.Balance.Total != 50.0 || na.Balance.Used != 12.5 || na.Balance.Available != 37.5 {
		t.Fatalf("NewAPI billing probe failed: res=%+v err=%v", na, err)
	}

	// 5b. New API (/api/user/self with New-Api-User header)
	ns, err := plug.probeAccount(ctx, MonitoredAccount{
		Platform: "newapi", EndpointURL: srv.URL + "/relay", APIKey: "tok-self",
		ExtraHeaderName: "New-Api-User", ExtraHeaderVal: "42",
	})
	if err != nil || ns.Balance == nil || ns.Balance.Available != 15.0 || ns.Balance.Used != 5.0 || ns.PlanBadge != "vip" {
		t.Fatalf("NewAPI self probe failed: res=%+v err=%v", ns, err)
	}

	// 6. Claude OAuth
	cl, err := plug.probeAccount(ctx, MonitoredAccount{Platform: "claude_oauth", EndpointURL: srv.URL + "/claude/api/oauth/usage", APIKey: "oauth-cl"})
	if err != nil || len(cl.WindowUpdates) != 2 || cl.WindowUpdates[0].UsedPct != 17.5 || cl.WindowUpdates[1].UsedPct != 94.6 {
		t.Fatalf("Claude OAuth probe failed: res=%+v err=%v", cl, err)
	}

	// 7. Codex OAuth
	cx, err := plug.probeAccount(ctx, MonitoredAccount{Platform: "codex_oauth", EndpointURL: srv.URL + "/codex/wham/usage", APIKey: "oauth-cx"})
	if err != nil || len(cx.WindowUpdates) != 2 || cx.WindowUpdates[0].UsedPct != 24.5 || cx.PlanBadge != "ChatGPT Pro" {
		t.Fatalf("Codex OAuth probe failed: res=%+v err=%v", cx, err)
	}

	// 8. Antigravity / Cloud Code Assist
	ag, err := plug.probeAccount(ctx, MonitoredAccount{Platform: "antigravity", EndpointURL: srv.URL + "/cloudcode/v1internal:loadCodeAssist", APIKey: "oauth-ag"})
	if err != nil || len(ag.WindowUpdates) != 4 || ag.PlanBadge != "Google AI Ultra · 20x" {
		t.Fatalf("Antigravity probe failed: res=%+v err=%v", ag, err)
	}

	// 9. OpenAI Organization Costs
	oa, err := plug.probeAccount(ctx, MonitoredAccount{Platform: "openai_api", EndpointURL: srv.URL + "/openai/v1/organization/costs", APIKey: "sk-admin"})
	if err != nil || oa.Balance == nil || oa.Balance.MonthlyUsedUSD != 20.0 {
		t.Fatalf("OpenAI costs probe failed: res=%+v err=%v", oa, err)
	}

	// 10. Custom HTTP JSONPath with scale factor
	cu, err := plug.probeAccount(ctx, MonitoredAccount{
		Platform: "custom_http", EndpointURL: srv.URL + "/custom/balance", APIKey: "sk-cust",
		JSONPathAvail: "wallet.remaining_units", JSONPathTotal: "wallet.limit_units", ValueScale: 0.000002, Currency: "USD",
	})
	if err != nil || cu.Balance == nil || cu.Balance.Available != 5.0 || cu.Balance.Total != 20.0 || cu.Balance.Used != 15.0 {
		t.Fatalf("Custom HTTP probe failed: res=%+v bal=%+v err=%v", cu, cu.Balance, err)
	}
}

func TestGatewayHooksReservationActualPassiveHeadersAndGuard(t *testing.T) {
	baseNow := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	curNow := baseNow

	plug := NewQuotaMonitorPlugin()
	plug.nowFn = func() time.Time { return curNow }

	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "gateway.hook", "net.http_outbound", "task.cron", "http.route", "ui.slot"),
	)
	ctx := context.Background()

	// Seed an Antigravity Ultra 20x account with GuardEnabled at 95%.
	spec := findPlatformSpec("antigravity")
	acct := MonitoredAccount{
		ID:              "acct-ultra",
		Name:            "Antigravity Ultra",
		Platform:        "antigravity",
		Category:        CatSubscription,
		PlanBadge:       "Google AI Ultra · 20x",
		ProviderIDMatch: "prov-agy",
		PlatformMatch:   "antigravity_cli",
		Enabled:         true,
		GuardEnabled:    true,
		GuardPct:        95,
		Windows:         spec.BuildWindows(baseNow),
		CreatedAt:       baseNow,
		UpdatedAt:       baseNow,
	}
	plug.mu.Lock()
	plug.loaded = true
	plug.accounts = []MonitoredAccount{acct}
	plug.mu.Unlock()

	// 1. HookPreRoute creates an in-flight 预占 (reserved) lease for gemini bucket only!
	dec, err := h.EvaluateHook(ctx, sidecar.HookPreRoute, &sidecar.IRRequest{
		Model:    "gemini-2.5-pro",
		Messages: []sidecar.IRMessage{{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: strings.Repeat("hello ", 400)}}}},
	}, map[string]any{
		"request_id":      "req-1",
		"provider_id":     "prov-agy",
		"platform":        "antigravity_cli",
		"requested_model": "gemini-2.5-pro",
	})
	if err != nil || !dec.Allow {
		t.Fatalf("HookPreRoute failed: dec=%+v err=%v", dec, err)
	}
	plug.mu.RLock()
	rTokGem, _ := plug.reservedForLocked("acct-ultra", "5h_gemini")
	rTokCla, _ := plug.reservedForLocked("acct-ultra", "5h_claude_gpt")
	plug.mu.RUnlock()
	if rTokGem <= 0 || rTokCla != 0 {
		t.Fatalf("expected reserved tokens only in gemini bucket, got gem=%d claude=%d", rTokGem, rTokCla)
	}

	// 2. HookPostSettle releases 预占, settles 实占 tokens & USD, and captures passive rate-limit headers!
	_, err = h.EvaluateHook(ctx, sidecar.HookPostSettle, nil, map[string]any{
		"request_id":       "req-1",
		"provider_id":      "prov-agy",
		"platform":         "antigravity_cli",
		"requested_model":  "gemini-2.5-pro",
		"input_tokens":     int64(100000),
		"output_tokens":    int64(25000),
		"cost_micros":      int64(12_500_000), // $12.50
		"status_code":      200,
		"upstream_quota_headers": map[string]any{
			"anthropic-ratelimit-unified-5h-utilization": "0.18",
			"anthropic-ratelimit-unified-5h-reset":       baseNow.Add(3 * time.Hour).Format(time.RFC3339),
		},
	})
	if err != nil {
		t.Fatalf("HookPostSettle failed: %v", err)
	}
	plug.mu.RLock()
	rAfter, _ := plug.reservedForLocked("acct-ultra", "5h_gemini")
	w5h := plug.accounts[0].Windows[0]
	plug.mu.RUnlock()
	if rAfter != 0 {
		t.Fatalf("expected reservation released on HookPostSettle, got %d", rAfter)
	}
	if w5h.UsedTokens != 125000 || w5h.UsedUSD != 12.5 {
		t.Fatalf("expected settled actual usage 125000 / $12.50, got %+v", w5h)
	}

	// 3. Push Gemini 7d window to 96% -> HookPreRoute guard blocks with 429 quota_guard_exceeded!
	plug.mu.Lock()
	high := 96.0
	plug.accounts[0].Windows[1].RemoteUsedPct = &high
	plug.mu.Unlock()
	blk, err := h.EvaluateHook(ctx, sidecar.HookPreRoute, &sidecar.IRRequest{Model: "gemini-2.5-pro"}, map[string]any{
		"request_id":      "req-2",
		"provider_id":     "prov-agy",
		"requested_model": "gemini-2.5-pro",
	})
	if err != nil || blk.Allow || blk.BlockStatus != http.StatusTooManyRequests || blk.BlockCode != "quota_guard_exceeded" {
		t.Fatalf("expected 429 quota_guard_exceeded, got dec=%+v err=%v", blk, err)
	}

	// 4. Claude bucket is still healthy -> Claude request passes cleanly!
	okCl, err := h.EvaluateHook(ctx, sidecar.HookPreRoute, &sidecar.IRRequest{Model: "claude-sonnet-4-6"}, map[string]any{
		"request_id":      "req-3",
		"provider_id":     "prov-agy",
		"requested_model": "claude-sonnet-4-6",
	})
	if err != nil || !okCl.Allow {
		t.Fatalf("expected claude bucket allowed while gemini bucket is at 96%%, got dec=%+v err=%v", okCl, err)
	}

	// 5. Rolling window auto-reset after 6 hours clears 5h window counters.
	curNow = baseNow.Add(6 * time.Hour)
	resp, err := h.RenderUIView(ctx, sidecar.ViewRequest{Kind: "page", Route: "overview"})
	if err != nil || resp == nil || resp.Root == nil {
		t.Fatalf("RenderView overview failed: %v", err)
	}
	plug.mu.RLock()
	reset5h := plug.accounts[0].Windows[0]
	plug.mu.RUnlock()
	if reset5h.UsedTokens != 0 || reset5h.UsedUSD != 0 {
		t.Fatalf("expected 5h window reset after 6h, got %+v", reset5h)
	}

	// 6. Verify all 3 host slots render valid SDUI trees.
	for _, slotID := range []sdui.SlotID{sdui.SlotHomeBentoCards, sdui.SlotProvidersRowBadges, sdui.SlotDesktopMenuBarQuickRows} {
		sr, sErr := h.RenderUIView(ctx, sidecar.ViewRequest{Kind: "slot", SlotID: slotID, ContextID: "prov-agy"})
		if sErr != nil || sr == nil || sr.Root == nil {
			t.Fatalf("slot %s failed: resp=%+v err=%v", slotID, sr, sErr)
		}
	}

	// 7. Interactive SDUI add, filter, reset, delete + HTTP /summary.
	addResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		ActionID: "quick_add:local_budget",
	})
	if err != nil || addResp == nil || addResp.Root == nil {
		t.Fatalf("quick_add failed: %v", err)
	}
	saveResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		ActionID: "save_account",
		FormValues: map[string]any{
			"draft_platform": "local_budget",
			"draft_name":     "OpenAI 预算",
			"draft_limit_5h": "50",
			"draft_limit_7d": "300",
		},
	})
	if err != nil || saveResp == nil || saveResp.Toast == nil {
		t.Fatalf("save_account failed: resp=%+v err=%v", saveResp, err)
	}
	if len(plug.accounts) != 2 {
		t.Fatalf("expected 2 accounts after save_account, got %d", len(plug.accounts))
	}

	httpResp, err := plug.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodGet, Path: "/summary"})
	if err != nil || httpResp.Status != http.StatusOK || !strings.Contains(string(httpResp.Body), "OpenAI 预算") {
		t.Fatalf("GET /summary failed: resp=%+v err=%v", httpResp, err)
	}
}

func TestAgyCLIZeroLoginProbeMultiPoolProto3ExhaustedAndSWR(t *testing.T) {
	baseNow := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	curNow := baseNow

	plug := NewQuotaMonitorPlugin()
	plug.nowFn = func() time.Time { return curNow }

	var execCalls atomic.Int32
	var failNext atomic.Bool
	plug.agyExecFn = func(_ context.Context, _ string, _ string) ([]byte, error) {
		execCalls.Add(1)
		if failNext.Load() {
			return nil, errors.New("agy temporary offline")
		}
		// Mirrors real `agy -p "/usage" --output-format json` including:
		// - Gemini 5h & weekly (85% used when only 20% time elapsed -> pace warning!)
		// - Gemini 4 Argon weekly with Proto3 omitted remaining_fraction + future reset_time -> 100% used!
		// - Gemini 4 Carbon 5h with disabled:true -> 100% used!
		// - Claude & GPT weekly (7% used) & untouched 5h (remaining_fraction:1, no reset_time)
		return []byte(`{
			"conversation_id": "",
			"status": "SUCCESS",
			"duration_seconds": 0,
			"num_turns": 0,
			"command": {
				"name": "usage",
				"data": {
					"groups": [
						{
							"name": "Gemini Models",
							"description": "Models within this group: Gemini 4 Neon, Gemini 4 Hydrogen",
							"buckets": [
								{"id": "gemini-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 0.90, "reset_time": "2026-12-19T01:00:00Z"},
								{"id": "gemini-5h", "name": "Five Hour Limit Remaining", "window": "5h", "remaining_fraction": 0.15, "reset_time": "2026-12-13T05:00:00Z"}
							]
						},
						{
							"name": "Gemini 4 Argon",
							"buckets": [
								{"id": "argon-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "reset_time": "2026-12-18T12:00:00Z"}
							]
						},
						{
							"name": "Gemini 4 Carbon",
							"buckets": [
								{"id": "carbon-5h", "name": "Five Hour Limit Remaining", "window": "5h", "disabled": true, "reset_time": "2026-12-13T04:00:00Z"}
							]
						},
						{
							"name": "Claude and GPT models",
							"description": "Separate from Gemini models: Claude Opus 5.5, Claude Sonnet 5.5",
							"buckets": [
								{"id": "3p-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 0.93, "reset_time": "2026-12-19T08:00:00Z"},
								{"id": "3p-5h", "name": "Five Hour Limit Remaining", "window": "5h", "remaining_fraction": 1}
							]
						}
					]
				}
			}
		}`), nil
	}

	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "gateway.hook", "task.cron", "http.route", "ui.slot"),
	)
	ctx := context.Background()

	// 1. One-click zero-login Antigravity local CLI onboarding
	resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{ActionID: "quick_add_agy_local"})
	if err != nil || resp == nil || resp.Toast == nil || resp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("quick_add_agy_local failed: resp=%+v err=%v", resp, err)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("expected 1 CLI exec call, got %d", execCalls.Load())
	}

	plug.mu.RLock()
	if len(plug.accounts) != 1 {
		plug.mu.RUnlock()
		t.Fatalf("expected 1 monitored account, got %d", len(plug.accounts))
	}
	acct := plug.accounts[0]
	plug.mu.RUnlock()

	if !acct.CLIMode || acct.ProbeSource != "agy_cli" || len(acct.Windows) != 6 {
		t.Fatalf("unexpected CLI account state: cli=%v src=%q wins=%d", acct.CLIMode, acct.ProbeSource, len(acct.Windows))
	}

	byID := map[string]WindowBucket{}
	for _, w := range acct.Windows {
		byID[w.ID] = w
	}
	// Check Gemini 5h: 85% used, 4h remaining out of 5h -> 20% elapsed pace
	if g5 := byID["5h_gemini"]; g5.RemoteUsedPct == nil || *g5.RemoteUsedPct != 85.0 || windowPacePct(g5, baseNow) != 20.0 {
		t.Fatalf("unexpected 5h_gemini bucket: %+v pace=%.1f", g5, windowPacePct(g5, baseNow))
	}
	// Check Proto3 zero-value exhaustion on Argon weekly
	if aw := byID["7d_argon"]; aw.RemoteUsedPct == nil || *aw.RemoteUsedPct != 100.0 {
		t.Fatalf("expected Proto3 omitted remaining_fraction -> 100%% used on 7d_argon, got %+v", aw)
	}
	// Check disabled:true exhaustion on Carbon 5h
	if c5 := byID["5h_carbon"]; c5.RemoteUsedPct == nil || *c5.RemoteUsedPct != 100.0 {
		t.Fatalf("expected disabled:true -> 100%% used on 5h_carbon, got %+v", c5)
	}
	// Check untouched Claude 5h (remaining_fraction:1 without reset_time)
	if cl5 := byID["5h_claude_gpt"]; !cl5.Untouched || cl5.RemoteUsedPct == nil || *cl5.RemoteUsedPct != 0 || windowPacePct(cl5, baseNow) != -1 {
		t.Fatalf("expected untouched 5h_claude_gpt bucket, got %+v", cl5)
	}
	// Check Claude weekly (not swallowed by Gemini even though description mentions "Separate from Gemini")
	if cl7 := byID["7d_claude_gpt"]; cl7.RemoteUsedPct == nil || *cl7.RemoteUsedPct != 7.0 {
		t.Fatalf("expected 7.0%% used on 7d_claude_gpt, got %+v", cl7)
	}

	// Verify rendered SDUI contains Pace Marker prop, fast-burn warning, and untouched state
	rawUI, _ := json.Marshal(resp.Root)
	uiStr := string(rawUI)
	for _, needle := range []string{`"pace_pct":20`, "消耗偏快", "满额待机", "agy CLI 免登录"} {
		if !strings.Contains(uiStr, needle) {
			t.Fatalf("expected %q in rendered SDUI, got: %s", needle, uiStr)
		}
	}

	// 2. Verify PlatformMatch matches BOTH "agy_cli" and "antigravity_cli"
	if !accountMatchesRequest(acct, "", "agy_cli", "gemini-4-neon") {
		t.Fatalf("expected account to match platform agy_cli")
	}
	if !accountMatchesRequest(acct, "", "antigravity_cli", "claude-opus-5-5") {
		t.Fatalf("expected account to match platform antigravity_cli")
	}

	// 3. SWR 5-minute TTL: cron run after 2 minutes MUST NOT re-invoke CLI
	curNow = baseNow.Add(2 * time.Minute)
	if err := h.RunCron(ctx, "refresh_all_quotas"); err != nil {
		t.Fatalf("RunCron within TTL failed: %v", err)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("expected SWR TTL to suppress CLI spawn within 5m, got %d calls", execCalls.Load())
	}

	// 4. After 6 minutes, cron refreshes and on error preserves stale windows (stale-while-error)
	curNow = baseNow.Add(6 * time.Minute)
	failNext.Store(true)
	if err := h.RunCron(ctx, "refresh_all_quotas"); err != nil {
		t.Fatalf("RunCron after TTL failed: %v", err)
	}
	if execCalls.Load() != 2 {
		t.Fatalf("expected 2nd CLI call after 5m TTL, got %d", execCalls.Load())
	}
	plug.mu.RLock()
	afterErr := plug.accounts[0]
	plug.mu.RUnlock()
	if afterErr.LastProbeOK || len(afterErr.Windows) != 6 || afterErr.Windows[0].RemoteUsedPct == nil {
		t.Fatalf("expected stale windows preserved on CLI error, got ok=%v wins=%d", afterErr.LastProbeOK, len(afterErr.Windows))
	}
	staleView, err := h.RenderUIView(ctx, sidecar.ViewRequest{Kind: "page", Route: "overview"})
	if err != nil || staleView == nil || staleView.Root == nil {
		t.Fatalf("RenderUIView after error failed: %v", err)
	}
	rawStale, _ := json.Marshal(staleView.Root)
	if !strings.Contains(string(rawStale), "缓存于 6 分钟前") {
		t.Fatalf("expected stale cache age notice in UI, got: %s", string(rawStale))
	}
}

func TestCodexCLIZeroLoginAppServerMultiBucketCreditsAuthAndSWR(t *testing.T) {
	baseNow := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	curNow := baseNow

	plug := NewQuotaMonitorPlugin()
	plug.nowFn = func() time.Time { return curNow }

	var execCalls atomic.Int32
	var mode atomic.Int32 // 0=ok multi-bucket, 1=unauth, 2=apiKey
	reset5h := baseNow.Add(3 * time.Hour).Unix()     // 2h elapsed of 5h -> 40% pace
	reset7d := baseNow.Add(5 * 24 * time.Hour).Unix()

	plug.codexExecFn = func(_ context.Context, _, _ string) (json.RawMessage, json.RawMessage, string, error) {
		execCalls.Add(1)
		switch mode.Load() {
		case 1:
			return json.RawMessage(`{"account":null,"requiresOpenaiAuth":false}`), nil, "codex account authentication required to read rate limits", nil
		case 2:
			return json.RawMessage(`{"account":{"type":"apiKey"}}`), nil, "rate limits unavailable for api key", nil
		default:
			acct := json.RawMessage(`{"account":{"type":"chatgpt","email":"dev@example.com","planType":"pro"}}`)
			limits, _ := json.Marshal(map[string]any{
				"rateLimitsByLimitId": map[string]any{
					"codex": map[string]any{
						"limitId":   "codex",
						"limitName": "Codex",
						"planType":  "pro",
						"primary":   map[string]any{"usedPercent": 72, "windowDurationMins": 300, "resetsAt": reset5h},
						"secondary": map[string]any{"usedPercent": 35, "windowDurationMins": 10080, "resetsAt": reset7d},
						"credits":   map[string]any{"hasCredits": true, "unlimited": false, "balance": "18.50"},
					},
					"spark": map[string]any{
						"limitId":         "spark",
						"limitName":       "Codex Spark",
						"normalModelSlug": "gpt-5.3-codex-spark",
						"primary":         map[string]any{"usedPercent": 0, "windowDurationMins": 300},
						"secondary":       map[string]any{"usedPercent": 15, "windowDurationMins": 10080, "resetsAt": reset7d},
					},
				},
			})
			return acct, limits, "", nil
		}
	}

	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "gateway.hook", "task.cron", "http.route", "ui.slot"),
	)
	ctx := context.Background()

	// 1. One-click zero-login Codex CLI onboarding
	resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{ActionID: "quick_add_codex_local"})
	if err != nil || resp == nil || resp.Toast == nil || resp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("quick_add_codex_local failed: resp=%+v err=%v", resp, err)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("expected 1 Codex CLI call, got %d", execCalls.Load())
	}

	plug.mu.RLock()
	if len(plug.accounts) != 1 {
		plug.mu.RUnlock()
		t.Fatalf("expected 1 monitored account, got %d", len(plug.accounts))
	}
	acct := plug.accounts[0]
	plug.mu.RUnlock()

	if !acct.CLIMode || acct.ProbeSource != "codex_cli" || acct.PlanBadge != "ChatGPT Pro" {
		t.Fatalf("unexpected Codex CLI account: cli=%v src=%q badge=%q", acct.CLIMode, acct.ProbeSource, acct.PlanBadge)
	}
	if acct.Balance == nil || acct.Balance.Available != 18.50 {
		t.Fatalf("expected $18.50 Credits balance, got %+v", acct.Balance)
	}
	if len(acct.Windows) != 4 {
		t.Fatalf("expected 4 windows across codex + spark pools, got %d: %+v", len(acct.Windows), acct.Windows)
	}
	if acct.Windows[0].ID != "5h_primary" || *acct.Windows[0].RemoteUsedPct != 72.0 || windowPacePct(acct.Windows[0], baseNow) != 40.0 {
		t.Fatalf("unexpected 5h_primary window: %+v pace=%.1f", acct.Windows[0], windowPacePct(acct.Windows[0], baseNow))
	}
	if acct.Windows[2].ID != "5h_spark" || !acct.Windows[2].Untouched {
		t.Fatalf("expected untouched 5h_spark window, got %+v", acct.Windows[2])
	}

	// Verify rendered SDUI contains Pace Marker, fast-burn hint (72% vs 40% pace), Codex CLI badge, and source footer
	rawUI, _ := json.Marshal(resp.Root)
	for _, needle := range []string{`"pace_pct":40`, "消耗偏快", "Codex CLI 免登录", "官方 codex app-server", "满额待机"} {
		if !strings.Contains(string(rawUI), needle) {
			t.Fatalf("expected %q in rendered Codex UI, got: %s", needle, string(rawUI))
		}
	}

	// PlatformMatch supports both codex_cli and openai_codex_cli
	if !accountMatchesRequest(acct, "", "codex_cli", "gpt-5.4") || !accountMatchesRequest(acct, "", "openai_codex_cli", "gpt-5.3-codex") {
		t.Fatalf("expected account to match codex_cli and openai_codex_cli")
	}

	// 2. SWR 5m TTL suppresses background cron refresh within 3m
	curNow = baseNow.Add(3 * time.Minute)
	if err := h.RunCron(ctx, "refresh_all_quotas"); err != nil {
		t.Fatalf("RunCron within TTL failed: %v", err)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("expected SWR TTL to suppress Codex CLI spawn within 5m, got %d calls", execCalls.Load())
	}

	// 3. Actionable Chinese errors for unauthenticated & apiKey logins
	mode.Store(1)
	if _, err := plug.probeCodexCLIQuota(ctx, acct); err == nil || !strings.Contains(err.Error(), "codex login") {
		t.Fatalf("expected actionable codex login error, got %v", err)
	}
	mode.Store(2)
	if _, err := plug.probeCodexCLIQuota(ctx, acct); err == nil || !strings.Contains(err.Error(), "API Key") {
		t.Fatalf("expected actionable API Key login guidance, got %v", err)
	}
}

func TestClaudeCLIZeroLoginAuthStatuslineBridgeAndHTTPPush(t *testing.T) {
	baseNow := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	reset5h := baseNow.Add(3 * time.Hour).Unix()     // 2h elapsed of 5h -> 40% pace
	reset7d := baseNow.Add(5 * 24 * time.Hour).Unix()
	expiredTs := baseNow.Add(-10 * time.Minute).Unix()

	// 1. Test real installClaudeStatuslineBridge preserving existing settings & chaining existing statusLine
	tmpDir := t.TempDir()
	origSettings := `{"permissions":{"allow":["Read"]},"statusLine":{"type":"command","command":"echo custom-prev"}}`
	if err := os.WriteFile(filepath.Join(tmpDir, "settings.json"), []byte(origSettings), 0o644); err != nil {
		t.Fatalf("write seed settings.json: %v", err)
	}
	settingsPath, err := installClaudeStatuslineBridge(tmpDir)
	if err != nil {
		t.Fatalf("installClaudeStatuslineBridge failed: %v", err)
	}
	updatedRaw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read updated settings.json: %v", err)
	}
	if !strings.Contains(string(updatedRaw), `"Read"`) || !strings.Contains(string(updatedRaw), claudeStatuslineScriptName) {
		t.Fatalf("settings.json should preserve permissions and point to bridge script, got:\n%s", string(updatedRaw))
	}

	// Execute the generated bash bridge script with real official statusLine stdin JSON!
	scriptPath := filepath.Join(tmpDir, claudeStatuslineScriptName)
	sampleJSON, _ := json.Marshal(map[string]any{
		"model": map[string]any{"display_name": "Claude Sonnet"},
		"cost":  map[string]any{"total_cost_usd": 1.42},
		"rate_limits": map[string]any{
			"five_hour": map[string]any{"used_percentage": 62.0, "resets_at": reset5h},
			"seven_day": map[string]any{"used_percentage": 28.5, "resets_at": reset7d},
		},
	})
	cmd := exec.Command("bash", scriptPath)
	cmd.Stdin = strings.NewReader(string(sampleJSON))
	outBytes, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("execute generated statusLine bridge failed: %v\nout=%s", err, string(outBytes))
	}
	if !strings.Contains(string(outBytes), "custom-prev") {
		t.Fatalf("expected bridge to chain previous statusLine command, got %q", string(outBytes))
	}

	// Verify real snapshot file parses cleanly
	snapUpdates, _, ok := readClaudeStatuslineSnapshotFile(tmpDir, baseNow)
	if !ok || len(snapUpdates) != 2 || snapUpdates[0].UsedPct != 62.0 || snapUpdates[1].UsedPct != 28.5 {
		t.Fatalf("unexpected snapshot parse result: ok=%v updates=%+v", ok, snapUpdates)
	}

	// 2. Test QuotaMonitorPlugin quick_add_claude_local + auth status + snapshot + Pace Marker
	plug := NewQuotaMonitorPlugin()
	plug.nowFn = func() time.Time { return baseNow }
	var authMode atomic.Int32 // 0=max_20x, 1=loggedOut, 2=api_key
	plug.claudeAuthFn = func(_ context.Context, _, _ string) ([]byte, error) {
		switch authMode.Load() {
		case 1:
			return []byte(`{"loggedIn":false}`), nil
		case 2:
			return []byte(`{"loggedIn":true,"authMethod":"api_key"}`), nil
		default:
			return []byte(`{"loggedIn":true,"authMethod":"claude.ai","subscriptionType":"max_20x","email":"dev@example.com"}`), nil
		}
	}
	plug.claudeSnapReadFn = func(_ string, now time.Time) ([]windowProbeUpdate, time.Time, bool) {
		return readClaudeStatuslineSnapshotFile(tmpDir, now)
	}

	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "gateway.hook", "task.cron", "http.route", "ui.slot"),
	)
	ctx := context.Background()

	resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{ActionID: "quick_add_claude_local"})
	if err != nil || resp == nil || resp.Toast == nil || resp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("quick_add_claude_local failed: resp=%+v err=%v", resp, err)
	}

	plug.mu.RLock()
	if len(plug.accounts) != 1 {
		plug.mu.RUnlock()
		t.Fatalf("expected 1 claude account, got %d", len(plug.accounts))
	}
	acct := plug.accounts[0]
	plug.mu.RUnlock()

	if !acct.CLIMode || acct.PlanBadge != "Claude Max · 20x" || acct.ProbeSource != "claude_statusline" {
		t.Fatalf("unexpected Claude CLI account state: cli=%v badge=%q src=%q", acct.CLIMode, acct.PlanBadge, acct.ProbeSource)
	}
	if *acct.Windows[0].RemoteUsedPct != 62.0 || windowPacePct(acct.Windows[0], baseNow) != 40.0 {
		t.Fatalf("unexpected 5h_all window: %+v", acct.Windows[0])
	}

	rawUI, _ := json.Marshal(resp.Root)
	for _, needle := range []string{`"pace_pct":40`, "消耗偏快", "Claude CLI 免登录", "安装 statusLine 桥接", "官方 Claude statusLine"} {
		if !strings.Contains(string(rawUI), needle) {
			t.Fatalf("expected %q in Claude SDUI card, got: %s", needle, string(rawUI))
		}
	}

	// 3. Test POST /claude-statusline HTTP receiver (updates 5h & skips expired 7d window)
	pushBody, _ := json.Marshal(map[string]any{
		"rate_limits": map[string]any{
			"five_hour": map[string]any{"used_percentage": 78.5, "resets_at": reset5h},
			"seven_day": map[string]any{"used_percentage": 99.0, "resets_at": expiredTs}, // expired -> dropped
		},
	})
	httpResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/claude-statusline",
		Body:   pushBody,
	})
	if err != nil || httpResp.Status != http.StatusOK || !strings.Contains(string(httpResp.Body), `"updated_windows":1`) {
		t.Fatalf("POST /claude-statusline failed: resp=%+v err=%v", httpResp, err)
	}
	plug.mu.RLock()
	got5h := *plug.accounts[0].Windows[0].RemoteUsedPct
	got7d := *plug.accounts[0].Windows[1].RemoteUsedPct
	plug.mu.RUnlock()
	if got5h != 78.5 || got7d != 28.5 {
		t.Fatalf("expected 5h updated to 78.5 and expired 7d ignored (still 28.5), got 5h=%.1f 7d=%.1f", got5h, got7d)
	}

	// 4. Test actionable errors when no snapshot exists & auth is loggedOut / api_key
	plug.claudeSnapReadFn = func(_ string, _ time.Time) ([]windowProbeUpdate, time.Time, bool) {
		return nil, time.Time{}, false
	}
	authMode.Store(1)
	if _, err := plug.probeClaudeCLIQuota(ctx, acct); err == nil || !strings.Contains(err.Error(), "claude auth login") {
		t.Fatalf("expected claude auth login guidance, got %v", err)
	}
	authMode.Store(2)
	if _, err := plug.probeClaudeCLIQuota(ctx, acct); err == nil || !strings.Contains(err.Error(), "API Key") {
		t.Fatalf("expected API Key guidance, got %v", err)
	}
}

func TestProviderSyncAndProbeHTTPEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/relay/v1/dashboard/billing/subscription":
			_, _ = w.Write([]byte(`{"hard_limit_usd":50.0}`))
		case "/relay/v1/dashboard/billing/usage":
			_, _ = w.Write([]byte(`{"total_usage":1250}`)) // $12.50 used -> $37.50 available
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug := NewQuotaMonitorPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "gateway.hook", "net.http_outbound", "task.cron", "http.route", "ui.slot"),
	)
	ctx := context.Background()

	// Seed a manual account to verify synced provider deletion never touches manual entries.
	plug.accounts = append(plug.accounts, MonitoredAccount{
		ID: "manual-1", Name: "手工账号", Platform: "local_budget", Category: CatLocalBudget, Enabled: true,
	})

	// 1. POST /sync-provider with New API relay BaseURL containing trailing /v1 -> auto-strips /v1 and probes live balance.
	syncBody, _ := json.Marshal(map[string]any{
		"provider_id":       "prov-fish",
		"name":              "fish",
		"provider_platform": "openai",
		"platform":          "newapi",
		"enabled":           true,
		"base_url":          srv.URL + "/relay/v1",
		"api_key":           "sk-fish-test",
		"guard_enabled":     true,
		"guard_pct":         92,
	})
	resp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/sync-provider",
		Body:   syncBody,
	})
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("POST /sync-provider failed: resp=%+v err=%v", resp, err)
	}
	if !strings.Contains(string(resp.Body), "37.50") {
		t.Fatalf("expected live probed balance $37.50 in sync response, got %s", string(resp.Body))
	}

	// Verify rendered overview page shows "联动上游渠道" badge for synced account.
	page, err := h.RenderUIView(ctx, sidecar.ViewRequest{Kind: "page", Route: "overview"})
	if err != nil || page == nil || page.Root == nil {
		t.Fatalf("RenderUIView failed: %v", err)
	}
	rawPage, _ := json.Marshal(page.Root)
	if !strings.Contains(string(rawPage), "联动上游渠道") || !strings.Contains(string(rawPage), "fish") {
		t.Fatalf("expected synced provider badge and name in overview page")
	}

	// 2. POST /probe-provider returns updated balance summary cleanly.
	probeResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/probe-provider",
		Body:   syncBody,
	})
	if err != nil || probeResp.Status != http.StatusOK || !strings.Contains(string(probeResp.Body), "37.50") {
		t.Fatalf("POST /probe-provider failed: resp=%+v err=%v", probeResp, err)
	}

	// 3. POST /sync-provider with enabled:false removes synced account while preserving manual account.
	disableBody, _ := json.Marshal(map[string]any{
		"provider_id": "prov-fish",
		"enabled":     false,
	})
	disResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/sync-provider",
		Body:   disableBody,
	})
	if err != nil || disResp.Status != http.StatusOK || !strings.Contains(string(disResp.Body), `"removed":true`) {
		t.Fatalf("POST /sync-provider disable failed: resp=%+v err=%v", disResp, err)
	}
	if len(plug.accounts) != 1 || plug.accounts[0].ID != "manual-1" {
		t.Fatalf("expected only manual account remaining, got %+v", plug.accounts)
	}

	// 4. POST /test-provider dry-run: New API fallback to /api/usage/token when billing/subscription is 404!
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/usage/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":true,"data":{"name":"fish-key","total_granted":25000000,"total_used":5000000,"total_available":20000000}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fallbackSrv.Close()

	dryOKBody, _ := json.Marshal(map[string]any{
		"name":     "fish",
		"platform": "newapi",
		"base_url": fallbackSrv.URL + "/v1",
		"api_key":  "sk-fish-token",
	})
	dryOKResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/test-provider",
		Body:   dryOKBody,
	})
	if err != nil || dryOKResp.Status != http.StatusOK {
		t.Fatalf("POST /test-provider fallback failed: resp=%+v err=%v", dryOKResp, err)
	}
	var dryOK struct {
		OK            bool     `json:"ok"`
		ResolvedURL   string   `json:"resolved_url"`
		AttemptedURLs []string `json:"attempted_urls"`
		BalanceText   string   `json:"balance_text"`
	}
	if err := json.Unmarshal(dryOKResp.Body, &dryOK); err != nil || !dryOK.OK || !strings.Contains(dryOK.ResolvedURL, "/api/usage/token") || !strings.Contains(dryOK.BalanceText, "40.00") {
		t.Fatalf("expected /api/usage/token fallback $40.00, got %+v raw=%s", dryOK, string(dryOKResp.Body))
	}
	// Dry-run must NOT mutate persisted accounts!
	if len(plug.accounts) != 1 {
		t.Fatalf("dry-run /test-provider must not persist accounts, got %d", len(plug.accounts))
	}

	// 5. POST /test-provider when ALL 4 relay endpoints return 404 -> returns attempted_urls + actionable hint!
	all404Srv := httptest.NewServer(http.NotFoundHandler())
	defer all404Srv.Close()
	dryFailBody, _ := json.Marshal(map[string]any{
		"name":     "closed-relay",
		"platform": "newapi",
		"base_url": all404Srv.URL + "/v1",
		"api_key":  "sk-404",
	})
	dryFailResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/test-provider",
		Body:   dryFailBody,
	})
	if err != nil || dryFailResp.Status != http.StatusOK {
		t.Fatalf("POST /test-provider all-404 failed: resp=%+v err=%v", dryFailResp, err)
	}
	var dryFail struct {
		OK            bool     `json:"ok"`
		AttemptedURLs []string `json:"attempted_urls"`
		Hint          string   `json:"hint"`
	}
	if err := json.Unmarshal(dryFailResp.Body, &dryFail); err != nil || dryFail.OK || len(dryFail.AttemptedURLs) != 6 || !strings.Contains(dryFail.Hint, "New-Api-User") {
		t.Fatalf("expected 6 attempted URLs and actionable New-Api-User hint, got %+v raw=%s", dryFail, string(dryFailResp.Body))
	}

	// 6. Sub2API /v1/usage (planName + remaining + daily/weekly/monthly subscription limits)
	sub2APISrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/usage":
			if r.Header.Get("Authorization") != "Bearer sk-sub2" || r.Header.Get("x-api-key") != "sk-sub2" {
				http.Error(w, "missing sub2api auth", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"isValid": true,
				"planName": "Sub2API Pro",
				"remaining": 45.50,
				"unit": "USD",
				"subscription": {
					"daily_usage_usd": 2.10,
					"daily_limit_usd": 10.00,
					"weekly_usage_usd": 15.40,
					"weekly_limit_usd": 50.00,
					"monthly_usage_usd": 54.50,
					"monthly_limit_usd": 100.00
				}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer sub2APISrv.Close()

	s2aBody, _ := json.Marshal(map[string]any{
		"name":     "fish-sub2api",
		"platform": "newapi",
		"base_url": sub2APISrv.URL + "/v1",
		"api_key":  "sk-sub2",
	})
	s2aResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/test-provider",
		Body:   s2aBody,
	})
	if err != nil || s2aResp.Status != http.StatusOK {
		t.Fatalf("Sub2API /v1/usage test-provider failed: resp=%+v err=%v", s2aResp, err)
	}
	var s2aRes struct {
		OK            bool    `json:"ok"`
		ResolvedURL   string  `json:"resolved_url"`
		PlanBadge     string  `json:"plan_badge"`
		BalanceText   string  `json:"balance_text"`
		WindowUsedPct float64 `json:"window_used_pct"`
	}
	if err := json.Unmarshal(s2aResp.Body, &s2aRes); err != nil || !s2aRes.OK || !strings.Contains(s2aRes.ResolvedURL, "/v1/usage") || s2aRes.PlanBadge != "Sub2API Pro" || !strings.Contains(s2aRes.BalanceText, "45.50") || s2aRes.WindowUsedPct < 54.0 {
		t.Fatalf("unexpected Sub2API /v1/usage result: %+v raw=%s", s2aRes, string(s2aResp.Body))
	}

	// 7. Sub2API /backend-api/wham/usage compatibility endpoint (sub2api + rate_limit)
	whamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"rate_limit": {
					"primary_window": {"used_percent": 60, "limit_window_seconds": 86400, "reset_at": 1798000000}
				},
				"sub2api": {
					"daily_limit_usd": 30,
					"daily_used_usd": 18,
					"daily_remaining_usd": 12,
					"wallet_balance_usd": 5.25,
					"reset_at": 1798000000
				}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer whamSrv.Close()

	whamBody, _ := json.Marshal(map[string]any{
		"name":     "fish-wham",
		"platform": "newapi",
		"base_url": whamSrv.URL + "/v1",
		"api_key":  "sk-wham",
	})
	whamResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/test-provider",
		Body:   whamBody,
	})
	if err != nil || whamResp.Status != http.StatusOK {
		t.Fatalf("Sub2API wham test-provider failed: resp=%+v err=%v", whamResp, err)
	}
	var whamRes struct {
		OK            bool    `json:"ok"`
		ResolvedURL   string  `json:"resolved_url"`
		BalanceText   string  `json:"balance_text"`
		WindowUsedPct float64 `json:"window_used_pct"`
	}
	if err := json.Unmarshal(whamResp.Body, &whamRes); err != nil || !whamRes.OK || !strings.Contains(whamRes.ResolvedURL, "/backend-api/wham/usage") || !strings.Contains(whamRes.BalanceText, "5.25") || whamRes.WindowUsedPct != 60 {
		t.Fatalf("unexpected Sub2API wham result: %+v raw=%s", whamRes, string(whamResp.Body))
	}

	// 8. /summary exposes warn_pct, danger_pct, reserved_by_window and POST /refresh?account_id= refreshes single account
	sumResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodGet, Path: "/summary"})
	if err != nil || sumResp.Status != http.StatusOK {
		t.Fatalf("GET /summary failed: resp=%+v err=%v", sumResp, err)
	}
	var sumPayload struct {
		OK        bool    `json:"ok"`
		WarnPct   float64 `json:"warn_pct"`
		DangerPct float64 `json:"danger_pct"`
	}
	if err := json.Unmarshal(sumResp.Body, &sumPayload); err != nil || !sumPayload.OK || sumPayload.WarnPct <= 0 || sumPayload.DangerPct <= 0 {
		t.Fatalf("unexpected /summary thresholds payload: %s", string(sumResp.Body))
	}

	// 9. pairWindowBuckets pairs 5h + Weekly per GroupTag into 2-per-row rows
	paired := pairWindowBuckets([]WindowBucket{
		{ID: "5h_gem", GroupTag: "gemini"},
		{ID: "7d_gem", GroupTag: "gemini"},
		{ID: "5h_cl", GroupTag: "claude_gpt"},
		{ID: "7d_cl", GroupTag: "claude_gpt"},
	})
	if len(paired) != 2 || len(paired[0]) != 2 || len(paired[1]) != 2 || paired[0][1].ID != "7d_gem" || paired[1][0].ID != "5h_cl" {
		t.Fatalf("unexpected pairWindowBuckets result: %+v", paired)
	}
}

func TestDeleteManualQuotaAccountsPersistsToKV(t *testing.T) {
	plug := NewQuotaMonitorPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "gateway.hook", "net.http_outbound", "task.cron", "http.route", "ui.slot"),
	)
	ctx := context.Background()

	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	plug.nowFn = func() time.Time { return now }
	plug.agyExecFn = func(_ context.Context, _, _ string) ([]byte, error) {
		return nil, errors.New("offline")
	}
	plug.codexExecFn = func(_ context.Context, _, _ string) (json.RawMessage, json.RawMessage, string, error) {
		return nil, nil, "", errors.New("offline")
	}

	// Seed 2 manual local CLI cards + 1 provider-synced card.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{ActionID: "quick_add_agy_local"}); err != nil {
		t.Fatalf("quick_add_agy_local: %v", err)
	}
	now = now.Add(time.Second)
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{ActionID: "quick_add_codex_local"}); err != nil {
		t.Fatalf("quick_add_codex_local: %v", err)
	}
	syncBody, _ := json.Marshal(map[string]any{
		"provider_id": "prov_fish",
		"name":        "fish",
		"platform":    "newapi",
		"enabled":     true,
		"base_url":    "https://fishe.work/v1",
		"api_key":     "sk-fish",
	})
	if _, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodPost, Path: "/sync-provider", Body: syncBody}); err != nil {
		t.Fatalf("sync-provider: %v", err)
	}

	if len(plug.accounts) != 3 {
		t.Fatalf("expected 3 seeded accounts, got %d", len(plug.accounts))
	}
	agyID := plug.accounts[0].ID
	codexID := plug.accounts[1].ID

	// Open editor for agyID, verify editor includes "删除此账号", then delete both manual accounts.
	edResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{ActionID: "edit_acct:" + agyID})
	if err != nil || edResp == nil || edResp.Root == nil {
		t.Fatalf("edit_acct agy failed: resp=%+v err=%v", edResp, err)
	}
	edJSON, _ := json.Marshal(edResp.Root)
	for _, want := range []string{"qm-ed-del-" + agyID, "删除此账号", "手动添加", "qm-del-" + codexID} {
		if !strings.Contains(string(edJSON), want) {
			t.Fatalf("expected %q in rendered quota-monitor UI tree", want)
		}
	}

	// Delete both manual accounts via delete_acct:<id>; editor for agyID must also close cleanly.
	del1, err := h.HandleUIEvent(ctx, sdui.UIEvent{ActionID: "delete_acct:" + agyID})
	if err != nil || del1 == nil || del1.Root == nil || del1.Toast == nil || del1.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("delete_acct agy failed: resp=%+v err=%v", del1, err)
	}
	if plug.editorOpen || plug.editingID != "" {
		t.Fatalf("expected editor closed after deleting editing account, got open=%v id=%q", plug.editorOpen, plug.editingID)
	}
	del2, err := h.HandleUIEvent(ctx, sdui.UIEvent{ActionID: "delete_acct:" + codexID})
	if err != nil || del2 == nil || del2.Root == nil || del2.Toast == nil || del2.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("delete_acct codex failed: resp=%+v err=%v", del2, err)
	}
	if len(plug.accounts) != 1 || plug.accounts[0].Name != "fish" {
		t.Fatalf("expected only fish remaining after deleting manual accounts, got %+v", plug.accounts)
	}

	// Verify /summary reflects only the remaining synced account.
	sumResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodGet, Path: "/summary"})
	if err != nil || sumResp.Status != http.StatusOK || strings.Contains(string(sumResp.Body), agyID) || strings.Contains(string(sumResp.Body), codexID) || !strings.Contains(string(sumResp.Body), "fish") {
		t.Fatalf("expected deleted manual accounts absent from /summary, got: %s", string(sumResp.Body))
	}
}
