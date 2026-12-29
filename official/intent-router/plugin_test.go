package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
		Name         string   `json:"name"`
		NameZh       string   `json:"name_zh"`
		NameEn       string   `json:"name_en"`
		Version      string   `json:"version"`
		Runtime      string   `json:"runtime"`
		Entrypoint   string   `json:"entrypoint"`
		Permissions  []string `json:"permissions"`
		ConfigSchema []struct {
			Key        string `json:"key"`
			Type       string `json:"type"`
			Secret     bool   `json:"secret"`
			DefaultVal any    `json:"default_val"`
		} `json:"config_schema"`
		Pages []struct {
			ID       string `json:"id"`
			Route    string `json:"route"`
			TitleZh  string `json:"title_zh"`
			Priority int    `json:"priority"`
		} `json:"pages"`
		Slots []struct {
			SlotID  string `json:"slot_id"`
			TitleZh string `json:"title_zh"`
			TitleEn string `json:"title_en"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || m.Entrypoint != "intent-router" {
		t.Fatalf("unexpected manifest identity: %+v", m)
	}
	if len(m.ConfigSchema) != 6 {
		t.Fatalf("expected 6 config_schema entries, got %d", len(m.ConfigSchema))
	}
	var foundEnabledFalse, foundSecretKey bool
	for _, f := range m.ConfigSchema {
		if f.Key == "enabled" && f.DefaultVal == false {
			foundEnabledFalse = true
		}
		if f.Key == "classifier_api_key" && f.Secret {
			foundSecretKey = true
		}
	}
	if !foundEnabledFalse || !foundSecretKey {
		t.Fatalf("expected opt-in enabled=false and secret classifier_api_key, got %+v", m.ConfigSchema)
	}
	if len(m.Pages) != 1 || m.Pages[0].ID != "mytoken-intent-router:traces" || m.Pages[0].Route != "traces" || m.Pages[0].Priority != 24 {
		t.Fatalf("unexpected pages declaration: %+v", m.Pages)
	}
	if len(m.Slots) != 1 || m.Slots[0].SlotID != "scheduler.diag.extra" {
		t.Fatalf("unexpected slots declaration: %+v", m.Slots)
	}
}

func TestRuleBasedClassification(t *testing.T) {
	cases := []struct {
		name     string
		input    ClassifyInput
		want     string
	}{
		{
			name: "coding_with_code_block_and_refactor",
			input: ClassifyInput{
				Prompt: "Please refactor this Go function to eliminate the race condition:\n```go\nfunc inc(m map[string]int) { m[\"a\"]++ }\n```",
			},
			want: IntentCodingComplex,
		},
		{
			name: "coding_with_stack_trace_and_tools",
			input: ClassifyInput{
				Prompt:   "Got panic: runtime error: invalid memory address or nil pointer dereference in goroutine 14",
				HasTools: true,
			},
			want: IntentCodingComplex,
		},
		{
			name: "reasoning_math_proof",
			input: ClassifyInput{
				Prompt: "Prove by induction that the sum of the first n odd integers equals n^2 and derive the time complexity.",
			},
			want: IntentReasoning,
		},
		{
			name: "quick_qa_short_factual",
			input: ClassifyInput{
				Prompt: "What is the capital of Japan?",
			},
			want: IntentQuickQA,
		},
		{
			name: "translation_zh_en",
			input: ClassifyInput{
				Prompt: "请把下面这段产品简介翻译成自然的英文：我们提供高可用多模型路由网关。",
			},
			want: IntentTranslation,
		},
		{
			name: "summarization_tldr",
			input: ClassifyInput{
				Prompt: "Please summarize the key takeaways from this meeting transcript into bullet points.",
			},
			want: IntentSummarization,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ClassifyByRules(tc.input)
			if res.Intent != tc.want {
				t.Fatalf("ClassifyByRules(%q): got %q (reason=%s), want %q", tc.input.Prompt, res.Intent, res.Reason, tc.want)
			}
			if res.Method != MethodRules {
				t.Fatalf("expected method=%q, got %q", MethodRules, res.Method)
			}
		})
	}
}

func TestLLMClassifierSuccessAndTimeoutFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("real_llm_classifier_success", func(t *testing.T) {
		var gotAuth, gotInternalHdr, gotModel string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotInternalHdr = r.Header.Get("X-MyToken-Intent-Classifier")
			var body struct {
				Model    string `json:"model"`
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			gotModel = body.Model
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"reasoning"}}]}`))
		}))
		defer srv.Close()

		plug := NewIntentRouterPlugin()
		h := plugintest.NewHarness(t, plug.Handler(),
			plugintest.WithPermissions("gateway.hook", "net.http_outbound", "kv.storage", "ui.slot"),
			plugintest.WithConfig(map[string]any{
				"enabled":            true,
				"trigger_model":      "auto/intent",
				"classifier_url":     srv.URL,
				"classifier_model":   "gpt-4o-mini",
				"classifier_api_key": "sk-test-classifier",
				"timeout_ms":         1500,
			}),
		)

		req := &sidecar.IRRequest{
			Model: "auto/intent",
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Compare consensus protocols."}}},
			},
		}
		dec, err := h.EvaluateHook(ctx, sidecar.HookPreRoute, req, map[string]any{"request_id": "req-llm-1"})
		if err != nil {
			t.Fatalf("EvaluateHook llm: %v", err)
		}
		if !dec.Allow || dec.MutatedReq == nil {
			t.Fatalf("expected allow + mutated req, got %+v", dec)
		}
		if dec.MutatedReq.Model != "o3" {
			t.Fatalf("expected rewritten model 'o3' for reasoning, got %q", dec.MutatedReq.Model)
		}
		if dec.Meta["intent"] != IntentReasoning || dec.Meta["intent_target_model"] != "o3" || dec.Meta["intent_method"] != MethodLLM {
			t.Fatalf("unexpected llm decision meta: %+v", dec.Meta)
		}
		if gotAuth != "Bearer sk-test-classifier" || gotInternalHdr != "1" || gotModel != "gpt-4o-mini" {
			t.Fatalf("unexpected upstream classifier request: auth=%q hdr=%q model=%q", gotAuth, gotInternalHdr, gotModel)
		}
	})

	t.Run("llm_timeout_falls_back_to_rules", func(t *testing.T) {
		var hits atomic.Int32
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			select {
			case <-r.Context().Done():
				return
			case <-time.After(800 * time.Millisecond):
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"quick_qa"}}]}`))
			}
		}))
		defer slowSrv.Close()

		plug := NewIntentRouterPlugin()
		h := plugintest.NewHarness(t, plug.Handler(),
			plugintest.WithPermissions("gateway.hook", "net.http_outbound", "kv.storage", "ui.slot"),
			plugintest.WithConfig(map[string]any{
				"enabled":          true,
				"trigger_model":    "auto/intent",
				"classifier_url":   slowSrv.URL + "/v1/chat/completions",
				"classifier_model": "gpt-4o-mini",
				"timeout_ms":       80,
			}),
		)

		req := &sidecar.IRRequest{
			Model: "auto/intent",
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Translate hello world to Chinese"}}},
			},
		}
		dec, err := h.EvaluateHook(ctx, sidecar.HookPreRoute, req, map[string]any{"request_id": "req-timeout-1"})
		if err != nil {
			t.Fatalf("EvaluateHook timeout fallback: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 LLM attempt before timeout, got %d", hits.Load())
		}
		if !dec.Allow || dec.MutatedReq == nil {
			t.Fatalf("expected safe fallback allow+mutated, got %+v", dec)
		}
		if dec.Meta["intent"] != IntentTranslation || dec.Meta["intent_method"] != MethodRules {
			t.Fatalf("expected rules fallback to translation, got meta=%+v", dec.Meta)
		}
		if dec.MutatedReq.Model != "gpt-4o-mini" {
			t.Fatalf("expected target gpt-4o-mini for translation, got %q", dec.MutatedReq.Model)
		}
	})
}

func TestRequestRewriteAntiRecursionAndTraceRingBuffer(t *testing.T) {
	ctx := context.Background()
	plug := NewIntentRouterPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "net.http_outbound", "kv.storage", "ui.slot"),
		plugintest.WithConfig(map[string]any{
			"enabled":          true,
			"trigger_model":    "*",
			"classifier_model": "gpt-4o-mini",
		}),
	)

	// 1. Recursive loop guard A: meta["intent_classifier_internal"] = true -> skipped!
	decInternal, err := h.EvaluateHook(ctx, sidecar.HookPreRoute, &sidecar.IRRequest{
		Model:    "gpt-4o",
		Messages: []sidecar.IRMessage{{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Refactor ```go\nfunc a(){}\n```"}}}},
	}, map[string]any{"intent_classifier_internal": true})
	if err != nil || !decInternal.Allow || decInternal.MutatedReq != nil {
		t.Fatalf("expected internal classifier request skipped, got dec=%+v err=%v", decInternal, err)
	}

	// 2. Recursive loop guard B: trigger_model == "*" and req.Model == classifier_model -> skipped!
	decClassifierModel, err := h.EvaluateHook(ctx, sidecar.HookPreRoute, &sidecar.IRRequest{
		Model:    "gpt-4o-mini",
		Messages: []sidecar.IRMessage{{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Refactor ```go\nfunc a(){}\n```"}}}},
	}, nil)
	if err != nil || !decClassifierModel.Allow || decClassifierModel.MutatedReq != nil {
		t.Fatalf("expected classifier_model skipped under wildcard trigger, got dec=%+v err=%v", decClassifierModel, err)
	}

	// 3. HookPreRoute followed by HookOnRequest with same request_id -> routed and traced ONCE.
	req := &sidecar.IRRequest{
		Model: "auto/intent",
		Messages: []sidecar.IRMessage{
			{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Debug panic: nil pointer in ```go\nfunc main(){}\n```"}}},
		},
	}
	decPre, err := h.EvaluateHook(ctx, sidecar.HookPreRoute, req, map[string]any{"request_id": "req-dedup-1"})
	if err != nil || decPre.MutatedReq == nil || decPre.MutatedReq.Model != "claude-sonnet-4-6" {
		t.Fatalf("expected pre_route rewrite to claude-sonnet-4-6, got dec=%+v err=%v", decPre, err)
	}
	decReq, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, decPre.MutatedReq, map[string]any{"request_id": "req-dedup-1"})
	if err != nil || decReq.MutatedReq != nil {
		t.Fatalf("expected on_ir_request with same request_id deduplicated, got dec=%+v err=%v", decReq, err)
	}

	// 4. Verify bounded ring buffer cap (MaxTraceEntries = 100).
	for i := 0; i < 105; i++ {
		_, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, &sidecar.IRRequest{
			Model: "custom-model",
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: fmt.Sprintf("What is number %d?", i)}}},
			},
		}, map[string]any{"request_id": fmt.Sprintf("ring-%d", i)})
		if err != nil {
			t.Fatalf("ring iteration %d: %v", i, err)
		}
	}

	view, err := h.RenderUIView(ctx, sidecar.ViewRequest{ViewID: "page:traces", Kind: "page", Route: "traces"})
	if err != nil || view.Root == nil {
		t.Fatalf("RenderUIView traces: view=%+v err=%v", view, err)
	}
	kpiTotal := findNodeByID(view.Root, "ir-kpi-total")
	if kpiTotal == nil || kpiTotal.Props["value"] != "106" {
		t.Fatalf("expected total routed KPI = 106, got %+v", kpiTotal)
	}
	table := findNodeByID(view.Root, "ir-traces-table")
	if table == nil {
		t.Fatal("expected ir-traces-table in page")
	}
	rows, _ := table.Props["rows"].([]any)
	if len(rows) != MaxTraceEntries {
		t.Fatalf("expected ring buffer capped at %d traces, got %d", MaxTraceEntries, len(rows))
	}
}

func TestSDUIRoutesEditorLiveTestAndSlotRendering(t *testing.T) {
	ctx := context.Background()
	plug := NewIntentRouterPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "net.http_outbound", "kv.storage", "ui.slot"),
	)

	// Disabled by default (opt-in) -> should not rewrite requests yet.
	decOff, err := h.EvaluateHook(ctx, sidecar.HookPreRoute, &sidecar.IRRequest{
		Model:    "auto/intent",
		Messages: []sidecar.IRMessage{{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "What is Go?"}}}},
	}, nil)
	if err != nil || decOff.MutatedReq != nil {
		t.Fatalf("expected opt-in disabled router not to rewrite, got dec=%+v err=%v", decOff, err)
	}

	// Enable via SDUI and customize coding_complex route target to claude-opus-4-6.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:traces",
		ActionID:   "toggle_enabled",
		FormValues: map[string]any{"enabled": true},
	}); err != nil {
		t.Fatalf("toggle_enabled: %v", err)
	}
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:traces",
		ActionID: "save_routes",
		FormValues: map[string]any{
			"route_coding_complex": "claude-opus-4-6",
		},
	}); err != nil {
		t.Fatalf("save_routes: %v", err)
	}

	// Interactive "分类测试" (Live Intent Classifier Test) via SDUI.
	testResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:traces",
		ActionID: "test_classify",
		FormValues: map[string]any{
			"test_prompt": "Implement a concurrent worker pool in Go:\n```go\npackage main\n```",
		},
	})
	if err != nil || testResp.Root == nil || testResp.Toast == nil {
		t.Fatalf("test_classify failed: resp=%+v err=%v", testResp, err)
	}
	if !strings.Contains(testResp.Toast.Text, IntentCodingComplex) || !strings.Contains(testResp.Toast.Text, "claude-opus-4-6") {
		t.Fatalf("unexpected test_classify toast: %q", testResp.Toast.Text)
	}
	if findNodeByID(testResp.Root, "ir-test-result") == nil {
		t.Fatal("expected ir-test-result node after test_classify")
	}

	// Execute one real request so slot shows a real trace.
	decLive, err := h.EvaluateHook(ctx, sidecar.HookPreRoute, &sidecar.IRRequest{
		Model: "auto/intent",
		Messages: []sidecar.IRMessage{
			{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Implement a concurrent worker pool in Go:\n```go\npackage main\n```"}}},
		},
	}, map[string]any{"request_id": "slot-req-1"})
	if err != nil || decLive.MutatedReq == nil || decLive.MutatedReq.Model != "claude-opus-4-6" {
		t.Fatalf("expected custom route target claude-opus-4-6, got dec=%+v err=%v", decLive, err)
	}

	// Render scheduler.diag.extra slot and verify trace table.
	slotView, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "slot:scheduler.diag.extra",
		Kind:   "slot",
		SlotID: SlotSchedulerDiagExtra,
	})
	if err != nil || slotView.Root == nil {
		t.Fatalf("RenderUIView slot failed: view=%+v err=%v", slotView, err)
	}
	if slotView.Root.ID != "ir-slot-card" {
		t.Fatalf("expected root id ir-slot-card, got %q", slotView.Root.ID)
	}
	slotTable := findNodeByID(slotView.Root, "ir-slot-traces-table")
	if slotTable == nil {
		t.Fatal("expected ir-slot-traces-table inside scheduler.diag.extra slot")
	}
	slotRows, _ := slotTable.Props["rows"].([]any)
	if len(slotRows) != 1 {
		t.Fatalf("expected 1 real trace row in slot, got %d", len(slotRows))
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
