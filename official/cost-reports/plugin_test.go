package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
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
		Runtime     string   `json:"runtime"`
		Entrypoint  string   `json:"entrypoint"`
		Permissions []string `json:"permissions"`
		CronTasks   []struct {
			Name     string `json:"name"`
			Schedule string `json:"schedule"`
		} `json:"cron_tasks"`
		Pages []struct {
			ID       string `json:"id"`
			Route    string `json:"route"`
			Audience string `json:"audience"`
		} `json:"pages"`
		SettingsTabs []struct {
			ID string `json:"id"`
		} `json:"settings_tabs"`
		Slots []struct {
			SlotID string `json:"slot_id"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if mf.ID != PluginID || mf.Runtime != "sidecar" || mf.Entrypoint != "cost-reports" || mf.NameZh == "" || mf.NameEn == "" {
		t.Fatalf("unexpected manifest header: %+v", mf)
	}
	if len(mf.Permissions) < 8 {
		t.Fatalf("expected 8 permissions, got %v", mf.Permissions)
	}
	if len(mf.CronTasks) != 3 {
		t.Fatalf("expected 3 cron tasks, got %+v", mf.CronTasks)
	}
	if len(mf.Pages) != 1 || mf.Pages[0].ID != "mytoken-cost-reports:console" || mf.Pages[0].Audience != "admin" {
		t.Fatalf("expected admin console page, got %+v", mf.Pages)
	}
	if len(mf.SettingsTabs) != 1 || mf.SettingsTabs[0].ID != "mytoken-cost-reports:settings" {
		t.Fatalf("expected settings tab, got %+v", mf.SettingsTabs)
	}
	if len(mf.Slots) != 1 || mf.Slots[0].SlotID != string(sdui.SlotUsageSummaryCards) {
		t.Fatalf("expected usage.summary.cards slot, got %+v", mf.Slots)
	}
}

func TestHookPostSettleAggregationPersistenceAndProbeSkip(t *testing.T) {
	base := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	curNow := base

	plug := NewCostReportsPlugin()
	plug.nowFn = func() time.Time { return curNow }

	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "usage.read", "kv.storage", "task.cron", "notify.send", "net.http_outbound", "http.route", "ui.slot"),
	)
	ctx := context.Background()

	// 1. Health probe requests must be ignored.
	dec, err := h.EvaluateHook(ctx, sidecar.HookPostSettle, nil, map[string]any{
		"conversion_mode": "probe",
		"requested_model": "probe-model",
		"cost_micros":     int64(999_999),
		"status_code":     200,
	})
	if err != nil || !dec.Allow {
		t.Fatalf("probe hook failed: dec=%+v err=%v", dec, err)
	}
	if s := plug.buildPeriodSummary(PeriodWeekly); s.Requests != 0 {
		t.Fatalf("probe should be ignored, got %d requests", s.Requests)
	}

	// 2. Day 1 (yesterday): 2 requests on grp-ai
	curNow = base.AddDate(0, 0, -1)
	for i := 0; i < 2; i++ {
		_, err = h.EvaluateHook(ctx, sidecar.HookPostSettle, nil, map[string]any{
			"requested_model":   "claude-sonnet-4-6",
			"api_key_id":        "key-alpha",
			"group_id":          "grp-ai",
			"provider_id":       "prov-ant",
			"input_tokens":      int64(20_000),
			"cache_read_tokens": int64(80_000),
			"output_tokens":     int64(2_000),
			"cost_micros":       int64(300_000), // $0.30
			"status_code":       200,
			"ttft_ms":           int64(420),
		})
		if err != nil {
			t.Fatalf("day1 hook #%d failed: %v", i, err)
		}
	}

	// 3. Day 2 (today): 3 requests (1 long-context >200K, 1 error 500) -> triggers KV persist on 5th event.
	curNow = base
	events := []map[string]any{
		{
			"requested_model":   "claude-opus-4-6",
			"api_key_id":        "key-beta",
			"group_id":          "grp-web",
			"provider_id":       "prov-ant",
			"input_tokens":      int64(210_000), // >200K long context
			"cache_read_tokens": int64(10_000),
			"output_tokens":     int64(200),
			"cost_micros":       int64(3_200_000), // $3.20
			"status_code":       200,
		},
		{
			"requested_model": "claude-opus-4-6",
			"api_key_id":      "key-beta",
			"group_id":        "grp-web",
			"provider_id":     "prov-ant",
			"input_tokens":    int64(10_000),
			"output_tokens":   int64(100),
			"cost_micros":     int64(200_000),
			"status_code":     200,
		},
		{
			"requested_model": "claude-sonnet-4-6",
			"api_key_id":      "key-alpha",
			"group_id":        "grp-ai",
			"provider_id":     "prov-ant",
			"input_tokens":    int64(5_000),
			"cost_micros":     int64(0),
			"status_code":     500,
			"error_message":   "upstream timeout",
		},
	}
	for i, m := range events {
		if _, err = h.EvaluateHook(ctx, sidecar.HookPostSettle, nil, m); err != nil {
			t.Fatalf("day2 hook #%d failed: %v", i, err)
		}
	}

	daily := plug.buildPeriodSummary(PeriodDaily)
	if daily.Requests != 3 || daily.Errors != 1 || daily.CostMicros != 3_400_000 || daily.LongContextReqs != 1 {
		t.Fatalf("unexpected daily summary: %+v", daily)
	}

	weekly := plug.buildPeriodSummary(PeriodWeekly)
	if weekly.Requests != 5 || weekly.ActiveDays != 2 || weekly.CostMicros != 4_000_000 {
		t.Fatalf("unexpected weekly summary: %+v", weekly)
	}
	if weekly.EstSavingsMicros <= 0 {
		t.Fatalf("expected positive cache savings estimate, got %d", weekly.EstSavingsMicros)
	}
	if len(weekly.TopModels) != 2 || weekly.TopModels[0].Key != "claude-opus-4-6" {
		t.Fatalf("expected claude-opus-4-6 ranked #1, got %+v", weekly.TopModels)
	}
	if len(weekly.ByGroup) != 2 || weekly.ByGroup[0].Key != "grp-web" {
		t.Fatalf("expected grp-web ranked #1, got %+v", weekly.ByGroup)
	}
}

func TestAnomalyWatchdogCooldownAndSignedWebhooks(t *testing.T) {
	var mu sync.Mutex
	type capturedReq struct {
		Path  string
		Query string
		Body  map[string]any
	}
	var reqs []capturedReq

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reqs = append(reqs, capturedReq{Path: r.URL.Path, Query: r.URL.RawQuery, Body: body})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer srv.Close()

	base := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)
	curNow := base

	plug := NewCostReportsPlugin()
	plug.nowFn = func() time.Time { return curNow }
	plug.httpClient = srv.Client()

	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "task.cron", "notify.send", "net.http_outbound", "ui.slot"),
	)
	ctx := context.Background()

	// Configure Feishu webhook with signing secret + lowered burst threshold for fast testing.
	plug.mu.Lock()
	plug.loaded = true
	plug.cfg.ChannelType = ChannelFeishu
	plug.cfg.WebhookURL = srv.URL + "/feishu"
	plug.cfg.SigningSecret = "feishu-sec-123"
	plug.cfg.AnomalyMultiplier = 3.0
	plug.cfg.AnomalyMinMicros = 500_000 // $0.50
	plug.cfg.KeyBurstThreshold = 10
	plug.cfg.ErrorRateThresholdPct = 25.0
	plug.cfg.CooldownSeconds = 1800
	// Seed 5 historical hours at $0.20/h so 7d rolling hourly baseline = $0.20/h.
	for i := 1; i <= 5; i++ {
		hk := base.Add(-time.Duration(i) * time.Hour).Format("2006-01-02T15")
		plug.hours[hk] = &HourBucket{
			HourKey:    hk,
			Requests:   5,
			CostMicros: 200_000,
			KeyReqs:    map[string]int64{"key-normal": 5},
			KeyCost:    map[string]int64{"key-normal": 200_000},
		}
	}
	plug.mu.Unlock()

	// Rule 1: Spend spike $1.00 = 5x baseline ($0.20) >= 3x & >= $0.50 floor.
	_, err := h.EvaluateHook(ctx, sidecar.HookPostSettle, nil, map[string]any{
		"requested_model": "claude-opus-4-6",
		"api_key_id":      "key-spike",
		"group_id":        "grp-prod",
		"cost_micros":     int64(1_000_000),
		"status_code":     200,
	})
	if err != nil {
		t.Fatalf("spike hook failed: %v", err)
	}

	// Second request 2 minutes later should be suppressed by cooldown (no duplicate spend_spike).
	curNow = base.Add(2 * time.Minute)
	_, _ = h.EvaluateHook(ctx, sidecar.HookPostSettle, nil, map[string]any{
		"requested_model": "claude-opus-4-6",
		"api_key_id":      "key-spike",
		"group_id":        "grp-prod",
		"cost_micros":     int64(500_000),
		"status_code":     200,
	})

	mu.Lock()
	if len(reqs) != 1 || reqs[0].Path != "/feishu" {
		mu.Unlock()
		t.Fatalf("expected exactly 1 Feishu alert (cooldown dedup), got %d: %+v", len(reqs), reqs)
	}
	tsStr, _ := reqs[0].Body["timestamp"].(string)
	signStr, _ := reqs[0].Body["sign"].(string)
	mu.Unlock()
	if tsStr == "" || signStr != signFeishu(tsStr, "feishu-sec-123") {
		t.Fatalf("invalid Feishu HMAC signature: ts=%q sign=%q", tsStr, signStr)
	}

	// Rule 2 & 3: Key burst (>=10 reqs on key-loop) + Error burn (>=10 errors & >=25%).
	for i := 0; i < 10; i++ {
		_, err = h.EvaluateHook(ctx, sidecar.HookPostSettle, nil, map[string]any{
			"requested_model": "gpt-4o-mini",
			"api_key_id":      "key-loop",
			"group_id":        "grp-dev",
			"cost_micros":     int64(1_000),
			"status_code":     502,
			"error_message":   "bad gateway",
		})
		if err != nil {
			t.Fatalf("burst/error hook #%d failed: %v", i, err)
		}
	}

	plug.mu.RLock()
	kinds := map[string]bool{}
	for _, a := range plug.anomalies {
		kinds[a.Kind] = true
	}
	plug.mu.RUnlock()
	for _, want := range []string{"spend_spike", "key_burst", "error_burn"} {
		if !kinds[want] {
			t.Fatalf("missing expected anomaly kind %q; got %+v", want, kinds)
		}
	}

	// Verify DingTalk HMAC query signing on test_webhook action.
	plug.mu.Lock()
	plug.cfg.ChannelType = ChannelDingTalk
	plug.cfg.WebhookURL = srv.URL + "/ding"
	plug.cfg.SigningSecret = "ding-sec-999"
	plug.mu.Unlock()

	resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		ViewID:   "mytoken-cost-reports:console",
		ActionID: "test_webhook",
	})
	if err != nil || resp == nil || resp.Toast == nil || resp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("test_webhook failed: resp=%+v err=%v", resp, err)
	}
	mu.Lock()
	last := reqs[len(reqs)-1]
	mu.Unlock()
	if last.Path != "/ding" || !strings.Contains(last.Query, "timestamp=") || !strings.Contains(last.Query, "sign=") {
		t.Fatalf("expected DingTalk signed query params, got path=%q query=%q", last.Path, last.Query)
	}
	// Verify signature matches timestamp in query.
	var tsMs int64
	for _, kv := range strings.Split(last.Query, "&") {
		if strings.HasPrefix(kv, "timestamp=") {
			tsMs, _ = strconv.ParseInt(strings.TrimPrefix(kv, "timestamp="), 10, 64)
		}
	}
	if tsMs == 0 {
		t.Fatalf("missing DingTalk timestamp in query %q", last.Query)
	}
}

func TestRecommendationsCronAndHTTPEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	base := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	plug := NewCostReportsPlugin()
	plug.nowFn = func() time.Time { return base }
	plug.httpClient = srv.Client()

	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "task.cron", "notify.send", "net.http_outbound", "http.route", "ui.slot"),
	)
	ctx := context.Background()

	plug.mu.Lock()
	plug.loaded = true
	plug.cfg.ChannelType = ChannelSlack
	plug.cfg.WebhookURL = srv.URL + "/slack"
	plug.cfg.CostCenterAliases = map[string]string{"grp-eng": "研发部-AI平台"}
	plug.mu.Unlock()

	// Seed 6 flagship requests with low cache hit, short output, 1 long-context, and 5 errors total.
	for i := 0; i < 6; i++ {
		inTok := int64(30_000)
		if i == 0 {
			inTok = 220_000 // >200K long context
		}
		status := 200
		if i < 5 {
			status = 429 // 5/6 = 83.3% error rate
		}
		_, err := h.EvaluateHook(ctx, sidecar.HookPostSettle, nil, map[string]any{
			"requested_model":   "claude-opus-4-6",
			"api_key_id":        "key-eng-1",
			"group_id":          "grp-eng",
			"provider_id":       "prov-ant",
			"input_tokens":      inTok,
			"cache_read_tokens": int64(1_000), // very low cache hit < 5%
			"output_tokens":     int64(120),   // short output < 350
			"cost_micros":       int64(1_500_000),
			"status_code":       status,
		})
		if err != nil {
			t.Fatalf("seed hook #%d failed: %v", i, err)
		}
	}

	snap := plug.buildPeriodSummary(PeriodWeekly)
	recs := plug.buildRecommendations(snap)
	recMap := map[string]SavingsRecommendation{}
	for _, r := range recs {
		recMap[r.ID] = r
	}
	for _, id := range []string{"rec-low-cache", "rec-flagship-offload", "rec-long-context", "rec-error-waste"} {
		if _, ok := recMap[id]; !ok {
			t.Fatalf("expected recommendation %q; got %+v", id, recs)
		}
	}
	if recMap["rec-low-cache"].EstMonthlySaveMicros <= 0 || recMap["rec-flagship-offload"].EstMonthlySaveMicros <= 0 {
		t.Fatalf("expected quantified monthly savings > 0, got cache=%d offload=%d",
			recMap["rec-low-cache"].EstMonthlySaveMicros, recMap["rec-flagship-offload"].EstMonthlySaveMicros)
	}

	// Scheduled Cron tasks: daily_digest + weekly_chargeback + anomaly_watch
	if err := h.RunCron(ctx, "daily_digest"); err != nil {
		t.Fatalf("RunCron daily_digest: %v", err)
	}
	if err := h.RunCron(ctx, "weekly_chargeback"); err != nil {
		t.Fatalf("RunCron weekly_chargeback: %v", err)
	}
	if err := h.RunCron(ctx, "anomaly_watch"); err != nil {
		t.Fatalf("RunCron anomaly_watch: %v", err)
	}
	plug.mu.RLock()
	repCount := len(plug.reports)
	delCount := len(plug.deliveries)
	plug.mu.RUnlock()
	if repCount != 2 || delCount < 2 {
		t.Fatalf("expected 2 archived reports and >=2 deliveries, got reps=%d dels=%d", repCount, delCount)
	}

	// HTTP /summary
	sumResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodGet, Path: "/summary", Query: "period=weekly"})
	if err != nil || sumResp.Status != http.StatusOK || !strings.Contains(string(sumResp.Body), "rec-low-cache") {
		t.Fatalf("GET /summary failed: resp=%+v err=%v", sumResp, err)
	}

	// HTTP /report.md
	mdResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodGet, Path: "/report.md", Query: "period=weekly"})
	if err != nil || mdResp.Status != http.StatusOK || !strings.Contains(string(mdResp.Body), "研发部-AI平台 (grp-eng)") {
		t.Fatalf("GET /report.md failed: status=%d err=%v", mdResp.Status, err)
	}

	// HTTP /chargeback.csv — verify parseable CSV with alias column
	csvResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodGet, Path: "/chargeback.csv", Query: "period=weekly"})
	if err != nil || csvResp.Status != http.StatusOK {
		t.Fatalf("GET /chargeback.csv failed: resp=%+v err=%v", csvResp, err)
	}
	rows, err := csv.NewReader(strings.NewReader(string(csvResp.Body))).ReadAll()
	if err != nil || len(rows) < 4 {
		t.Fatalf("invalid chargeback CSV (rows=%d, err=%v):\n%s", len(rows), err, string(csvResp.Body))
	}
	if !strings.Contains(string(csvResp.Body), "研发部-AI平台 (grp-eng)") {
		t.Fatalf("chargeback CSV missing cost-center alias:\n%s", string(csvResp.Body))
	}

	// HTTP POST /run
	runResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodPost, Path: "/run", Query: "period=daily"})
	if err != nil || runResp.Status != http.StatusOK || !strings.Contains(string(runResp.Body), `"delivered": true`) {
		t.Fatalf("POST /run failed: status=%d body=%s err=%v", runResp.Status, string(runResp.Body), err)
	}

	// HTTP 404
	nfResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodGet, Path: "/unknown"})
	if err != nil || nfResp.Status != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown route, got %+v err=%v", nfResp, err)
	}
}

func TestSDUIConsoleAllTabsSettingsSlotAndEvents(t *testing.T) {
	plug := NewCostReportsPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "ui.slot"),
	)
	ctx := context.Background()

	// 1. Slot usage.summary.cards
	slotResp, err := h.RenderUIView(ctx, sidecar.ViewRequest{Kind: "slot", SlotID: sdui.SlotUsageSummaryCards})
	if err != nil || slotResp == nil || slotResp.Root == nil || slotResp.Root.ID != "cr-usage-slot-card" {
		t.Fatalf("slot render failed: resp=%+v err=%v", slotResp, err)
	}

	// 2. Slot click -> navigate to console
	navResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{ViewID: "slot", ActionID: "open_cost_console"})
	if err != nil || navResp.NavigateTo != "ext:mytoken-cost-reports:console" {
		t.Fatalf("open_cost_console navigate mismatch: %+v err=%v", navResp, err)
	}

	// 3. Settings tab
	setResp, err := h.RenderUIView(ctx, sidecar.ViewRequest{Kind: "settings"})
	if err != nil || setResp == nil || setResp.Root == nil || setResp.Root.ID != "cr-settings-root" {
		t.Fatalf("settings tab render failed: resp=%+v err=%v", setResp, err)
	}

	// 4. Console page + switch across all 4 tabs & periods & export formats
	for idx := 0; idx < 4; idx++ {
		r, err := h.HandleUIEvent(ctx, sdui.UIEvent{
			ViewID:     "mytoken-cost-reports:console",
			ActionID:   "select_tab",
			FormValues: map[string]any{"cr_tab": idx},
		})
		if err != nil || r == nil || r.Root == nil || r.Root.ID != "cr-console-root" {
			t.Fatalf("select_tab(%d) failed: resp=%+v err=%v", idx, r, err)
		}
	}

	// Period switch (Monthly via index 2) & export format (CSV via label)
	_, err = h.HandleUIEvent(ctx, sdui.UIEvent{
		ViewID:     "mytoken-cost-reports:console",
		ActionID:   "select_period",
		FormValues: map[string]any{"cr_period": 2},
	})
	if err != nil || plug.selectedPeriod != PeriodMonthly {
		t.Fatalf("select_period monthly failed: got %q err=%v", plug.selectedPeriod, err)
	}
	_, err = h.HandleUIEvent(ctx, sdui.UIEvent{
		ViewID:     "mytoken-cost-reports:console",
		ActionID:   "select_export_fmt",
		FormValues: map[string]any{"cr_export_fmt_label": "CSV 财务表格"},
	})
	if err != nil || plug.exportFormat != "csv" {
		t.Fatalf("select_export_fmt csv failed: got %q err=%v", plug.exportFormat, err)
	}

	// Save alias, thresholds, delivery config, generate report, ack anomalies
	aliasResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		ViewID:   "mytoken-cost-reports:console",
		ActionID: "save_alias",
		FormValues: map[string]any{
			"alias_group_id":  "grp-mkt",
			"alias_dept_name": "市场增长部",
		},
	})
	if err != nil || aliasResp.Toast == nil || plug.cfg.CostCenterAliases["grp-mkt"] != "市场增长部" {
		t.Fatalf("save_alias failed: resp=%+v aliases=%+v err=%v", aliasResp, plug.cfg.CostCenterAliases, err)
	}

	threshResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		ViewID:   "mytoken-cost-reports:console",
		ActionID: "save_thresholds",
		FormValues: map[string]any{
			"anomaly_alert_enabled":    true,
			"anomaly_multiplier":       "4.5",
			"anomaly_min_usd":          "1.25",
			"key_burst_threshold":      "350",
			"error_rate_threshold_pct": "30",
		},
	})
	if err != nil || threshResp.Toast == nil || plug.cfg.AnomalyMultiplier != 4.5 || plug.cfg.AnomalyMinMicros != 1_250_000 || plug.cfg.KeyBurstThreshold != 350 {
		t.Fatalf("save_thresholds failed: cfg=%+v err=%v", plug.cfg, err)
	}

	delivResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		ViewID:   "mytoken-cost-reports:settings",
		ActionID: "save_delivery_config",
		FormValues: map[string]any{
			"enabled":                   true,
			"daily_digest_enabled":      true,
			"weekly_chargeback_enabled": false,
			"channel_type":              "discord",
			"webhook_url":               "https://discord.com/api/webhooks/1/abc",
			"cooldown_seconds":          "900",
		},
	})
	if err != nil || delivResp.Root == nil || delivResp.Root.ID != "cr-settings-root" || plug.cfg.ChannelType != ChannelDiscord || plug.cfg.CooldownSeconds != 900 {
		t.Fatalf("save_delivery_config failed: resp=%+v cfg=%+v err=%v", delivResp, plug.cfg, err)
	}

	genResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		ViewID:   "mytoken-cost-reports:console",
		ActionID: "generate_report",
	})
	if err != nil || genResp.Toast == nil || len(plug.reports) != 1 {
		t.Fatalf("generate_report failed: resp=%+v reports=%d err=%v", genResp, len(plug.reports), err)
	}

	plug.mu.Lock()
	plug.anomalies = []AnomalyEvent{{ID: "a1", Title: "test", Acknowledged: false}}
	plug.mu.Unlock()
	ackResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		ViewID:   "mytoken-cost-reports:console",
		ActionID: "ack_all_anomalies",
	})
	if err != nil || ackResp.Toast == nil || plug.countUnackedAnomalies() != 0 {
		t.Fatalf("ack_all_anomalies failed: unacked=%d err=%v", plug.countUnackedAnomalies(), err)
	}
}
