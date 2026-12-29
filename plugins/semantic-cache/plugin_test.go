package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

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
		ID      string         `json:"id"`
		Runtime string         `json:"runtime"`
		Patches []sdui.UIPatch `json:"patches"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || len(m.Patches) != 1 {
		t.Fatalf("unexpected manifest: %+v", m)
	}
}

func TestL1ExactAndL2SemanticShortCircuitCache(t *testing.T) {
	plug := NewSemanticCachePlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "net.http_outbound", "ui.slot", "ui.patch"),
	)
	ctx := context.Background()

	req1 := &sidecar.IRRequest{
		Model: "claude-sonnet-4-5",
		Messages: []sidecar.IRMessage{
			{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "解释一下 Go 语言中的 channel 并发机制和最佳实践"}}},
		},
	}

	// 1. First request misses cache and captures streamed response.
	dec1, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, req1, map[string]any{
		"request_id":   "req-100",
		"mapped_model": "claude-sonnet-4-5",
	})
	if err != nil || !dec1.Allow || len(dec1.ShortCircuitEvents) != 0 {
		t.Fatalf("expected cache miss on first request, got dec=%+v err=%v", dec1, err)
	}
	_, _ = plug.EvaluateEvent(ctx, &sidecar.IREvent{
		Kind:      sidecar.EventPartDelta,
		PartKind:  sidecar.PartText,
		DeltaText: "Go channel 是用于 goroutine 之间通信的并发管道。",
	}, map[string]any{"request_id": "req-100"})
	_, _ = plug.EvaluateEvent(ctx, &sidecar.IREvent{
		Kind:  sidecar.EventUsage,
		Usage: &sidecar.IRUsage{Input: 24, Output: 18},
	}, map[string]any{"request_id": "req-100"})
	_, _ = h.EvaluateHook(ctx, sidecar.HookPostSettle, nil, map[string]any{
		"request_id":  "req-100",
		"status_code": 200,
		"cost_micros": int64(5000),
	})

	// 2. Identical prompt hits L1 exact cache with ShortCircuitEvents!
	dec2, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, req1, map[string]any{
		"request_id":   "req-101",
		"mapped_model": "claude-sonnet-4-5",
	})
	if err != nil || !dec2.Allow || len(dec2.ShortCircuitEvents) == 0 {
		t.Fatalf("expected L1 ShortCircuitEvents hit, got dec=%+v err=%v", dec2, err)
	}
	if dec2.Meta["cache_tier"] != "L1 精确" {
		t.Fatalf("expected cache_tier=L1 精确, got %v", dec2.Meta["cache_tier"])
	}

	// 3. Slightly paraphrased prompt hits L2 semantic cache (threshold lowered to 0.75 via UI config).
	_, err = h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ActionID: "save_cache_config",
		FormValues: map[string]any{
			"enabled":              true,
			"semantic_enabled":     true,
			"similarity_threshold": "0.75",
			"ttl_seconds":          3600,
			"max_entries":          200,
		},
	})
	if err != nil {
		t.Fatalf("save_cache_config: %v", err)
	}

	reqParaphrase := &sidecar.IRRequest{
		Model: "claude-sonnet-4-5",
		Messages: []sidecar.IRMessage{
			{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "请解释一下 Go 语言中的 channel 并发机制和最佳实践吧"}}},
		},
	}
	dec3, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, reqParaphrase, map[string]any{
		"request_id":   "req-102",
		"mapped_model": "claude-sonnet-4-5",
	})
	if err != nil || !dec3.Allow || len(dec3.ShortCircuitEvents) == 0 {
		t.Fatalf("expected L2 semantic hit, got dec=%+v err=%v", dec3, err)
	}
	if !strings.HasPrefix(asString(dec3.Meta["cache_tier"]), "L2 ") {
		t.Fatalf("expected L2 semantic tier, got %v", dec3.Meta["cache_tier"])
	}

	// 4. High temperature request bypasses cache cleanly.
	reqHighTemp := &sidecar.IRRequest{
		Model:    "claude-sonnet-4-5",
		Sampling: json.RawMessage(`{"temperature": 0.9}`),
		Messages: req1.Messages,
	}
	dec4, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, reqHighTemp, map[string]any{
		"request_id":   "req-103",
		"mapped_model": "claude-sonnet-4-5",
	})
	if err != nil || len(dec4.ShortCircuitEvents) != 0 || dec4.Meta["cache_tier"] != "跳过" {
		t.Fatalf("expected high-temp request to bypass cache, got dec=%+v err=%v", dec4, err)
	}
}
