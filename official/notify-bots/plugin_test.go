package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var m struct {
		ID      string `json:"id"`
		Runtime string `json:"runtime"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" {
		t.Fatalf("unexpected manifest: %+v", m)
	}
}

func TestFeishuSignBudgetAlertAndDailyDigest(t *testing.T) {
	var (
		mu       sync.Mutex
		received []map[string]any
		gotCh    = make(chan struct{}, 8)
	)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		received = append(received, payload)
		mu.Unlock()
		select {
		case gotCh <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer webhook.Close()

	plug := NewNotifyBotsPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "usage.read", "notify.send", "task.cron", "net.http_outbound", "kv.storage", "ui.slot"),
	)
	ctx := context.Background()

	// 1. Configure signed Feishu bot and send test message.
	testResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ActionID: "send_test_message",
		FormValues: map[string]any{
			"enabled":               true,
			"channel_type":          ChannelFeishu,
			"webhook_url":           webhook.URL,
			"signing_secret":        "my-secret-key",
			"alert_on_budget":       true,
			"budget_alert_pct":      80,
			"alert_on_error_burst":  true,
			"error_burst_threshold": 2,
			"daily_digest_enabled":  true,
			"cooldown_seconds":      60,
		},
	})
	if err != nil || testResp.Toast == nil || testResp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("send_test_message failed: resp=%+v err=%v", testResp, err)
	}
	<-gotCh

	mu.Lock()
	first := received[0]
	mu.Unlock()
	if first["msg_type"] != "interactive" || first["sign"] == "" || first["timestamp"] == "" {
		t.Fatalf("expected signed Feishu interactive card, got %+v", first)
	}

	// 2. Simulate post_settle crossing 85% of daily budget -> triggers budget alert!
	_, err = h.EvaluateHook(ctx, sidecar.HookPostSettle, nil, map[string]any{
		"request_id":          "req-1",
		"requested_model":     "claude-sonnet-4-5",
		"cost_micros":         int64(8_500_000),
		"daily_budget_micros": int64(10_000_000),
		"status_code":         200,
		"input_tokens":        int64(1200),
		"output_tokens":       int64(400),
	})
	if err != nil {
		t.Fatalf("EvaluateHook post_settle: %v", err)
	}
	select {
	case <-gotCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected budget threshold alert delivered to webhook")
	}

	// 3. Cron daily_cost_digest sends summary report.
	if err := h.RunCron(ctx, "daily_cost_digest"); err != nil {
		t.Fatalf("RunCron daily_cost_digest: %v", err)
	}
	select {
	case <-gotCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected daily_cost_digest sent to webhook")
	}

	mu.Lock()
	total := len(received)
	mu.Unlock()
	if total < 3 {
		t.Fatalf("expected >=3 webhook deliveries (test + budget + digest), got %d", total)
	}
}
