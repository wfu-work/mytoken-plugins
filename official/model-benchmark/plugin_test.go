package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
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

func TestStreamingBenchmarkAndAntiDowngradeDetection(t *testing.T) {
	// 1. Honest flagship server returning exact fingerprint JSON in SSE stream.
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(`data: {"model":"gpt-4o-2024-11-20","choices":[{"delta":{"content":"{\"sum\": 3741, "}}]}` + "\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(15 * time.Millisecond)
		_, _ = w.Write([]byte(`data: {"model":"gpt-4o-2024-11-20","choices":[{"delta":{"content":"\"reverse\": \"nekoTym\", \"ok\": true}"}}],"usage":{"completion_tokens":18}}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer goodSrv.Close()

	// 2. Downgraded relay silently substituting gpt-3.5-turbo and failing arithmetic.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"gpt-3.5-turbo","choices":[{"message":{"content":"{\"sum\": 3700, \"reverse\": \"myToken\", \"ok\": true}"}}],"usage":{"completion_tokens":16}}`))
	}))
	defer badSrv.Close()

	p := NewBenchmarkPlugin()
	p.loaded = true

	resGood := p.RunTargetBenchmark(context.Background(), BenchTarget{
		ID:       "t-good",
		Name:     "Official",
		Protocol: "openai_chat",
		BaseURL:  goodSrv.URL,
		Model:    "gpt-4o",
		Enabled:  true,
	})
	if !resGood.OK || resGood.IntegrityVerdict != "PASS" || resGood.IntegrityScore != 100 || resGood.TokensPerSec <= 0 {
		t.Fatalf("expected honest channel PASS 100, got %+v", resGood)
	}

	resBad := p.RunTargetBenchmark(context.Background(), BenchTarget{
		ID:       "t-bad",
		Name:     "ShadyRelay",
		Protocol: "openai_chat",
		BaseURL:  badSrv.URL,
		Model:    "gpt-4o",
		Enabled:  true,
	})
	if !resBad.OK || resBad.IntegrityVerdict != "FAIL" || resBad.IntegrityScore >= 50 {
		t.Fatalf("expected downgraded relay FAIL (<50), got %+v", resBad)
	}
}

func TestPublicPricingSyncOpenRouterAndLiteLLM(t *testing.T) {
	orSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": [
				{"id": "openai/gpt-4o", "pricing": {"prompt": "0.0000020", "completion": "0.0000080"}},
				{"id": "openai/gpt-4o-mini", "pricing": {"prompt": "0.00000015", "completion": "0.0000006"}},
				{"id": "x-ai/grok-4", "pricing": {"prompt": "0.000003", "completion": "0.000015"}}
			]
		}`))
	}))
	defer orSrv.Close()

	p := NewBenchmarkPlugin()
	p.loaded = true

	diffs, err := p.SyncPricingCatalog(context.Background(), nil, "openrouter", orSrv.URL)
	if err != nil {
		t.Fatalf("SyncPricingCatalog openrouter: %v", err)
	}
	found := map[string]PriceDiffItem{}
	for _, d := range diffs {
		found[d.Model] = d
	}
	if found["gpt-4o"].Status != "CHANGED" || found["gpt-4o"].RemoteInput1M != 2.0 {
		t.Fatalf("expected gpt-4o CHANGED to $2.00/1M, got %+v", found["gpt-4o"])
	}
	if found["gpt-4o-mini"].Status != "MATCH" {
		t.Fatalf("expected gpt-4o-mini MATCH, got %+v", found["gpt-4o-mini"])
	}
	if found["grok-4"].Status != "NEW" {
		t.Fatalf("expected grok-4 NEW, got %+v", found["grok-4"])
	}
}

func TestBenchmarkRowBadgeHidesUnmeasuredAndMatchesProviderID(t *testing.T) {
	p := NewBenchmarkPlugin()
	p.loaded = true
	p.state.Targets = []BenchTarget{
		{ID: "tgt-1", ProviderID: "prov_grok_1", Name: "grok", Model: "grok-4.5", Enabled: true},
	}
	p.state.Stats["tgt-1"] = TargetStats{
		Runs:      2,
		Successes: 2,
		AvgTTFTMs: 320,
		AvgTPS:    68,
		LastResult: BenchResult{
			TargetID:         "tgt-1",
			TargetName:       "grok",
			OK:               true,
			IntegrityVerdict: "PASS",
		},
	}

	// Global context or unbenchmarked provider returns empty row container (no noisy 未测速 badge).
	for _, ctxID := range []string{"", "prov_unmeasured"} {
		resp, err := p.RenderView(context.Background(), sidecar.ViewRequest{
			SlotID:    sdui.SlotProvidersRowBadges,
			ContextID: ctxID,
		})
		if err != nil || resp == nil || resp.Root == nil {
			t.Fatalf("RenderView(%q): resp=%+v err=%v", ctxID, resp, err)
		}
		if resp.Root.Kind != sdui.NodeRow || len(resp.Root.Children) != 0 {
			t.Fatalf("expected empty NodeRow for unmeasured context %q, got %+v", ctxID, resp.Root)
		}
	}

	// Matched by ProviderID returns speed + integrity badge.
	resp, err := p.RenderView(context.Background(), sidecar.ViewRequest{
		SlotID:    sdui.SlotProvidersRowBadges,
		ContextID: "prov_grok_1",
	})
	if err != nil || resp == nil || resp.Root == nil {
		t.Fatalf("RenderView matched provider: resp=%+v err=%v", resp, err)
	}
	if resp.Root.Kind != sdui.NodeStatusPill {
		t.Fatalf("expected NodeStatusPill for matched provider, got %+v", resp.Root)
	}
	if lbl, _ := resp.Root.Props["label"].(string); lbl != "320ms · 68t/s · PASS" {
		t.Fatalf("unexpected benchmark badge label %q", lbl)
	}
}
