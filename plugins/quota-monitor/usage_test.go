package main

import (
	"context"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestUsageIncludesReasoningOnce(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	plug := NewQuotaMonitorPlugin()
	plug.nowFn = func() time.Time { return now }
	plug.loaded = true
	plug.accounts = []MonitoredAccount{{ID: "acct", Name: "test", Platform: "antigravity", Category: CatSubscription, ProviderIDMatch: "prov", PlatformMatch: "antigravity_cli", Enabled: true, Windows: findPlatformSpec("antigravity").BuildWindows(now), CreatedAt: now, UpdatedAt: now}}
	h := plugintest.NewHarness(t, plug.Handler(), plugintest.WithPermissions("kv.storage", "gateway.hook"))
	for range 2 {
		_, err := h.EvaluateHook(context.Background(), sidecar.HookPostSettle, nil, map[string]any{
			"request_id": "review", "provider_id": "prov", "platform": "antigravity_cli", "requested_model": "gemini-2.5-pro",
			"input_tokens": int64(100), "output_tokens": int64(50), "reasoning_tokens": int64(20), "cost_micros": int64(450), "status_code": 200,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	plug.mu.RLock()
	defer plug.mu.RUnlock()
	if got := plug.accounts[0].Windows[0].UsedTokens; got != 150 {
		t.Fatalf("quota = %d, want 150 (reasoning is included in output)", got)
	}
}

func TestDelayedUsageDoesNotConsumeNextWindow(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	p := NewQuotaMonitorPlugin()
	p.loaded = true
	p.nowFn = func() time.Time { return now }
	windows := findPlatformSpec("antigravity").BuildWindows(now)
	windows[0].DurationHours = 1
	windows[0].ResetAt = now.Add(time.Minute)
	p.accounts = []MonitoredAccount{{ID: "q", Enabled: true, ProviderIDMatch: "p", Windows: windows}}
	for i, ts := range []time.Time{now.Add(-2 * time.Hour), now} {
		meta := map[string]any{"request_id": ts.String(), "provider_id": "p", "requested_model": "gemini-2.5-pro", "created_at": ts.Format(time.RFC3339Nano), "total_tokens": int64(160), "input_tokens": int64(100), "output_tokens": int64(50), "cache_read_tokens": int64(10), "reasoning_tokens": int64(20)}
		if _, err := p.Evaluate(t.Context(), sidecar.HookPostSettle, nil, meta); err != nil {
			t.Fatal(err)
		}
		if got := p.accounts[0].Windows[0].UsedTokens; got != int64(160*i) {
			t.Fatalf("window has %d after event %d", got, i)
		}
	}
}
