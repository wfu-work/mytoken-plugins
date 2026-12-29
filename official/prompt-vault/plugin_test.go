package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var mf struct {
		ID      string `json:"id"`
		NameZh  string `json:"name_zh"`
		Runtime string `json:"runtime"`
	}
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if mf.ID != PluginID || mf.NameZh == "" || mf.Runtime != "sidecar" {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
}

func TestVirtualModelExpansionABSplitTelemetryAndPromote(t *testing.T) {
	ctx := context.Background()
	p := NewPromptVaultPlugin()
	p.loaded = true

	// 1. Explicit pinned version prompt/code-review@v2 -> rewrites model + injects system + sampling.
	dec, err := p.Evaluate(ctx, sidecar.HookOnRequest, &sidecar.IRRequest{
		Model: "prompt/code-review@v2",
		Messages: []sidecar.IRMessage{
			{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "func main() {}"}}},
		},
	}, map[string]any{"request_id": "req-pv-1"})
	if err != nil || !dec.Allow || dec.MutatedReq == nil {
		t.Fatalf("expected mutated req, got dec=%+v err=%v", dec, err)
	}
	if dec.MutatedReq.Model != "claude-sonnet-4-6" {
		t.Fatalf("expected rewritten model claude-sonnet-4-6, got %q", dec.MutatedReq.Model)
	}
	if len(dec.MutatedReq.System) == 0 || !strings.Contains(dec.MutatedReq.System[0].Text, "principal architect") {
		t.Fatalf("expected v2 system prompt prepended, got %+v", dec.MutatedReq.System)
	}
	if dec.Meta["prompt_version"] != "v2" {
		t.Fatalf("unexpected meta: %+v", dec.Meta)
	}

	// 2. Post-settle aggregates real telemetry into v2.
	_, err = p.Evaluate(ctx, sidecar.HookPostSettle, nil, map[string]any{
		"request_id":        "req-pv-1",
		"status_code":       200,
		"ttft_ms":           int64(140),
		"total_duration_ms": int64(520),
		"input_tokens":      int64(100),
		"output_tokens":     int64(80),
		"cost_micros":       int64(900),
	})
	if err != nil {
		t.Fatalf("HookPostSettle failed: %v", err)
	}
	v2 := p.state.Templates["code-review"].Versions[1]
	if v2.Requests != 1 || v2.TotalTTFTMs != 140 || v2.TotalCostMicros != 900 {
		t.Fatalf("expected v2 telemetry recorded, got %+v", v2)
	}

	// 3. Weighted A/B split distributes across v1 and v2 over 20 distinct request IDs.
	counts := map[string]int{}
	for i := 0; i < 20; i++ {
		d, _ := p.Evaluate(ctx, sidecar.HookOnRequest, &sidecar.IRRequest{Model: "prompt/code-review"}, map[string]any{
			"request_id": "ab-session-" + string(rune('a'+i)),
		})
		counts[d.Meta["prompt_version"].(string)]++
	}
	if counts["v1"] == 0 || counts["v2"] == 0 {
		t.Fatalf("expected traffic split across v1 and v2, got %+v", counts)
	}

	// 4. Promote v2 to 100% -> every request must resolve to v2.
	if err := p.PromoteVersion(ctx, nil, "code-review@v2"); err != nil {
		t.Fatalf("PromoteVersion failed: %v", err)
	}
	for i := 0; i < 10; i++ {
		d, _ := p.Evaluate(ctx, sidecar.HookOnRequest, &sidecar.IRRequest{Model: "prompt/code-review"}, map[string]any{
			"request_id": "after-promote-" + string(rune('a'+i)),
		})
		if d.Meta["prompt_version"] != "v2" {
			t.Fatalf("expected 100%% v2 after promotion, got %v", d.Meta["prompt_version"])
		}
	}
}
