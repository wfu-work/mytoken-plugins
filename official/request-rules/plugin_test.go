package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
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
			DefaultVal any    `json:"default_val"`
		} `json:"config_schema"`
		Pages []struct {
			ID        string `json:"id"`
			Route     string `json:"route"`
			TitleZh   string `json:"title_zh"`
			TitleEn   string `json:"title_en"`
			Section   string `json:"section"`
			Audience  string `json:"audience"`
			BadgeText string `json:"badge_text"`
			Priority  int    `json:"priority"`
		} `json:"pages"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || m.Entrypoint != "request-rules" {
		t.Fatalf("unexpected manifest identity: %+v", m)
	}
	if len(m.ConfigSchema) != 4 {
		t.Fatalf("expected 4 config_schema fields, got %d", len(m.ConfigSchema))
	}
	if len(m.Pages) != 1 || m.Pages[0].ID != "mytoken-request-rules:rules" || m.Pages[0].Route != "rules" || m.Pages[0].Priority != 22 {
		t.Fatalf("unexpected pages declaration: %+v", m.Pages)
	}
}

func TestParamOverrideSetDeleteDefault(t *testing.T) {
	ctx := context.Background()
	plug := NewRequestRulesPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "ui.slot"),
	)

	// 1. Add param_override rules via SDUI events (stored in KV collection "rules"):
	//    - set sampling.temperature = 0.2 for gpt-*
	//    - delete sampling.top_p for gpt-*
	//    - default sampling.max_tokens = 2048 for *
	//    - set extra.seed = 42 for gpt-*
	//    - default extra.user_tier = "pro" for *
	rulesToAdd := []map[string]any{
		{"id": "r-temp", "model_pattern": "gpt-*", "op": "set", "field": "sampling.temperature", "value": "0.2"},
		{"id": "r-top-p", "model_pattern": "gpt-*", "op": "delete", "field": "sampling.top_p"},
		{"id": "r-maxtok", "model_pattern": "*", "op": "default", "field": "sampling.max_tokens", "value": "2048"},
		{"id": "r-seed", "model_pattern": "gpt-*", "op": "set", "field": "extra.seed", "value": "42"},
		{"id": "r-tier", "model_pattern": "*", "op": "default", "field": "extra.user_tier", "value": `"pro"`},
		{"id": "r-drop-extra", "model_pattern": "gpt-*", "op": "delete", "field": "extra.debug_flag"},
	}
	for _, form := range rulesToAdd {
		resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
			PluginID:   PluginID,
			ViewID:     "page:rules",
			ActionID:   "add_param_rule",
			FormValues: form,
		})
		if err != nil || resp.Root == nil {
			t.Fatalf("add_param_rule %v failed: resp=%+v err=%v", form["id"], resp, err)
		}
	}

	// Matching model: gpt-4o (already has temperature=0.9, top_p=0.95, extra.debug_flag=true, extra.user_tier="enterprise").
	req := &sidecar.IRRequest{
		Origin:   "openai_chat_completions",
		Model:    "gpt-4o",
		Sampling: json.RawMessage(`{"temperature":0.9,"top_p":0.95}`),
		Extra:    json.RawMessage(`{"origin":"openai_chat_completions","members":{"debug_flag":true,"user_tier":"enterprise"}}`),
		Messages: []sidecar.IRMessage{
			{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Hello"}}},
		},
	}
	dec, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, req, nil)
	if err != nil {
		t.Fatalf("EvaluateHook gpt-4o: %v", err)
	}
	if !dec.Allow || dec.MutatedReq == nil {
		t.Fatalf("expected mutated allow decision, got %+v", dec)
	}

	var sampling map[string]any
	if err := json.Unmarshal(dec.MutatedReq.Sampling, &sampling); err != nil {
		t.Fatalf("unmarshal sampling: %v (%s)", err, string(dec.MutatedReq.Sampling))
	}
	if sampling["temperature"] != 0.2 {
		t.Fatalf("expected temperature=0.2, got %#v", sampling["temperature"])
	}
	if _, exists := sampling["top_p"]; exists {
		t.Fatalf("expected top_p deleted, got %#v", sampling)
	}
	if sampling["max_tokens"] != float64(2048) {
		t.Fatalf("expected default max_tokens=2048, got %#v", sampling["max_tokens"])
	}

	if seedRaw, ok := GetExtraMember(dec.MutatedReq.Extra, "seed"); !ok || string(seedRaw) != "42" {
		t.Fatalf("expected extra.seed=42, got ok=%v raw=%s (full=%s)", ok, string(seedRaw), string(dec.MutatedReq.Extra))
	}
	if tierRaw, ok := GetExtraMember(dec.MutatedReq.Extra, "user_tier"); !ok || string(tierRaw) != `"enterprise"` {
		t.Fatalf("expected default extra.user_tier preserved as enterprise, got ok=%v raw=%s", ok, string(tierRaw))
	}
	if _, ok := GetExtraMember(dec.MutatedReq.Extra, "debug_flag"); ok {
		t.Fatalf("expected extra.debug_flag deleted, got %s", string(dec.MutatedReq.Extra))
	}

	// Non-matching model (claude-sonnet-4-6) with existing max_tokens=512 should NOT apply gpt-* rules or overwrite max_tokens.
	reqClaude := &sidecar.IRRequest{
		Origin:   "anthropic_messages",
		Model:    "claude-sonnet-4-6",
		Sampling: json.RawMessage(`{"temperature":0.7,"top_p":0.9,"max_tokens":512}`),
		Messages: []sidecar.IRMessage{
			{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Hi"}}},
		},
	}
	decClaude, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, reqClaude, nil)
	if err != nil || !decClaude.Allow || decClaude.MutatedReq == nil {
		t.Fatalf("EvaluateHook claude: dec=%+v err=%v", decClaude, err)
	}
	var claudeSampling map[string]any
	_ = json.Unmarshal(decClaude.MutatedReq.Sampling, &claudeSampling)
	if claudeSampling["temperature"] != 0.7 || claudeSampling["top_p"] != 0.9 || claudeSampling["max_tokens"] != float64(512) {
		t.Fatalf("expected claude sampling untouched, got %#v", claudeSampling)
	}
	if tierRaw, ok := GetExtraMember(decClaude.MutatedReq.Extra, "user_tier"); !ok || string(tierRaw) != `"pro"` {
		t.Fatalf("expected default extra.user_tier='pro' applied on claude, got ok=%v raw=%s", ok, string(tierRaw))
	}
}

func TestSystemPromptInjectionGlobalAndPerModel(t *testing.T) {
	ctx := context.Background()
	plug := NewRequestRulesPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "ui.slot"),
		plugintest.WithConfig(map[string]any{
			"enabled":              true,
			"system_prompt_prefix": "GLOBAL PREFIX.",
			"system_prompt_suffix": "GLOBAL SUFFIX.",
		}),
	)

	// Add a per-model prefix rule for claude-*.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:rules",
		ActionID: "add_system_rule",
		FormValues: map[string]any{
			"id":                "sys-claude",
			"sys_model_pattern": "claude-*",
			"sys_position":      "prefix",
			"sys_text":          "CLAUDE SPECIFIC RULE.",
		},
	}); err != nil {
		t.Fatalf("add_system_rule: %v", err)
	}

	req := &sidecar.IRRequest{
		Model: "claude-sonnet-4-6",
		System: []sidecar.IRPart{
			{Kind: sidecar.PartText, Text: "USER SYSTEM."},
		},
		Messages: []sidecar.IRMessage{
			{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Help"}}},
		},
	}
	dec, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, req, nil)
	if err != nil || !dec.Allow || dec.MutatedReq == nil {
		t.Fatalf("EvaluateHook system_prompt: dec=%+v err=%v", dec, err)
	}
	if len(dec.MutatedReq.System) != 4 {
		t.Fatalf("expected 4 system parts, got %d: %+v", len(dec.MutatedReq.System), dec.MutatedReq.System)
	}
	gotTexts := []string{
		dec.MutatedReq.System[0].Text,
		dec.MutatedReq.System[1].Text,
		dec.MutatedReq.System[2].Text,
		dec.MutatedReq.System[3].Text,
	}
	want := []string{"GLOBAL PREFIX.", "CLAUDE SPECIFIC RULE.", "USER SYSTEM.", "GLOBAL SUFFIX."}
	for i := range want {
		if gotTexts[i] != want[i] {
			t.Fatalf("system[%d]: got %q, want %q (all=%v)", i, gotTexts[i], want[i], gotTexts)
		}
	}
}

func TestWordGuardBlockAndMaskRequestAndStream(t *testing.T) {
	ctx := context.Background()
	plug := NewRequestRulesPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "ui.slot"),
	)

	// Add one block rule and one mask rule via SDUI.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:rules",
		ActionID: "add_word_guard",
		FormValues: map[string]any{
			"id":        "wg-block-1",
			"wg_word":   "FORBIDDEN_TOKEN",
			"wg_action": "block",
		},
	}); err != nil {
		t.Fatalf("add block word_guard: %v", err)
	}
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:rules",
		ActionID: "add_word_guard",
		FormValues: map[string]any{
			"id":             "wg-mask-1",
			"wg_word":        "internal-secret",
			"wg_action":      "mask",
			"wg_replacement": "***",
		},
	}); err != nil {
		t.Fatalf("add mask word_guard: %v", err)
	}

	// 1. Request containing blocked word -> HTTP 400 WORD_GUARD_BLOCKED.
	reqBlock := &sidecar.IRRequest{
		Model: "gpt-4o",
		Messages: []sidecar.IRMessage{
			{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "please echo forbidden_token now"}}},
		},
	}
	decBlock, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, reqBlock, nil)
	if err != nil {
		t.Fatalf("EvaluateHook block: %v", err)
	}
	if decBlock.Allow || decBlock.BlockStatus != http.StatusBadRequest || decBlock.BlockCode != BlockCodeWordGuard {
		t.Fatalf("expected 400 WORD_GUARD_BLOCKED, got %+v", decBlock)
	}

	// 2. Request containing masked word -> allowed with masked text.
	reqMask := &sidecar.IRRequest{
		Model: "gpt-4o",
		Messages: []sidecar.IRMessage{
			{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Key is INTERNAL-SECRET in prod"}}},
		},
	}
	decMask, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, reqMask, nil)
	if err != nil || !decMask.Allow || decMask.MutatedReq == nil {
		t.Fatalf("expected masked request allow, got dec=%+v err=%v", decMask, err)
	}
	gotText := decMask.MutatedReq.Messages[0].Parts[0].Text
	if gotText != "Key is *** in prod" {
		t.Fatalf("expected masked text 'Key is *** in prod', got %q", gotText)
	}

	// 3. Streamed output delta with masked word -> MutatedEvent with replacement.
	evMask, err := h.EvaluateEvent(ctx, &sidecar.IREvent{
		Kind:      sidecar.EventPartDelta,
		PartKind:  sidecar.PartText,
		DeltaText: "Leaked Internal-Secret here",
	}, map[string]any{"request_id": "req-wg-1"})
	if err != nil || !evMask.Allow || evMask.MutatedEvent == nil {
		t.Fatalf("expected stream mask mutated event, got dec=%+v err=%v", evMask, err)
	}
	if evMask.MutatedEvent.DeltaText != "Leaked *** here" {
		t.Fatalf("expected 'Leaked *** here', got %q", evMask.MutatedEvent.DeltaText)
	}

	// 4. Streamed output delta with blocked word -> blocked.
	evBlock, err := h.EvaluateEvent(ctx, &sidecar.IREvent{
		Kind:      sidecar.EventPartDelta,
		PartKind:  sidecar.PartText,
		DeltaText: "output contains FORBIDDEN_TOKEN",
	}, map[string]any{"request_id": "req-wg-2"})
	if err != nil {
		t.Fatalf("EvaluateEvent block: %v", err)
	}
	if evBlock.Allow || evBlock.BlockCode != BlockCodeWordGuard {
		t.Fatalf("expected stream block, got %+v", evBlock)
	}
}

func TestThinkTagsSplitChunkStripAndToReasoning(t *testing.T) {
	ctx := context.Background()

	t.Run("strip_split_chunks", func(t *testing.T) {
		plug := NewRequestRulesPlugin()
		h := plugintest.NewHarness(t, plug.Handler(),
			plugintest.WithPermissions("gateway.hook", "kv.storage", "ui.slot"),
			plugintest.WithConfig(map[string]any{
				"enabled":    true,
				"think_mode": ThinkModeStrip,
			}),
		)

		chunks := []string{"<thi", "nk>secret", " thought</th", "ink>answer"}
		var emitted []string
		droppedCount := 0
		meta := map[string]any{"request_id": "stream-strip-1"}
		for _, ch := range chunks {
			dec, err := h.EvaluateEvent(ctx, &sidecar.IREvent{
				Kind:      sidecar.EventPartDelta,
				PartKind:  sidecar.PartText,
				DeltaText: ch,
			}, meta)
			if err != nil {
				t.Fatalf("EvaluateEvent(%q): %v", ch, err)
			}
			if !dec.Allow {
				t.Fatalf("expected allow, got %+v", dec)
			}
			if dec.DropEvent {
				droppedCount++
				continue
			}
			if dec.MutatedEvent != nil {
				emitted = append(emitted, dec.MutatedEvent.DeltaText)
			} else {
				emitted = append(emitted, ch)
			}
		}
		_, _ = h.EvaluateEvent(ctx, &sidecar.IREvent{Kind: sidecar.EventResponseEnd, Terminal: true}, meta)

		if droppedCount != 3 {
			t.Fatalf("expected first 3 chunks dropped via DropEvent, got %d", droppedCount)
		}
		if got := strings.Join(emitted, ""); got != "answer" {
			t.Fatalf("expected final stripped text 'answer', got %q", got)
		}
	})

	t.Run("to_reasoning_split_chunks_and_literal_lt", func(t *testing.T) {
		plug := NewRequestRulesPlugin()
		h := plugintest.NewHarness(t, plug.Handler(),
			plugintest.WithPermissions("gateway.hook", "kv.storage", "ui.slot"),
			plugintest.WithConfig(map[string]any{
				"enabled":    true,
				"think_mode": ThinkModeToReasoning,
			}),
		)

		chunks := []string{"<thi", "nk>secret", " thought</th", "ink>answer <", " 5"}
		var reasoningBuf, textBuf strings.Builder
		meta := map[string]any{"request_id": "stream-reason-1"}
		for _, ch := range chunks {
			dec, err := h.EvaluateEvent(ctx, &sidecar.IREvent{
				Kind:      sidecar.EventPartDelta,
				PartKind:  sidecar.PartText,
				DeltaText: ch,
			}, meta)
			if err != nil {
				t.Fatalf("EvaluateEvent(%q): %v", ch, err)
			}
			if dec.DropEvent {
				continue
			}
			ev := dec.MutatedEvent
			if ev == nil {
				ev = &sidecar.IREvent{PartKind: sidecar.PartText, DeltaText: ch}
			}
			switch ev.PartKind {
			case sidecar.PartReasoning:
				reasoningBuf.WriteString(ev.DeltaText)
			case sidecar.PartText:
				textBuf.WriteString(ev.DeltaText)
			default:
				t.Fatalf("unexpected part_kind %q", ev.PartKind)
			}
		}
		_, _ = h.EvaluateEvent(ctx, &sidecar.IREvent{Kind: sidecar.EventResponseEnd, Terminal: true}, meta)

		if got := reasoningBuf.String(); got != "secret thought" {
			t.Fatalf("expected reasoning 'secret thought', got %q", got)
		}
		if got := textBuf.String(); got != "answer < 5" {
			t.Fatalf("expected text 'answer < 5', got %q", got)
		}
	})
}

func TestSDUIRulesPageToggleDeleteAndCounters(t *testing.T) {
	ctx := context.Background()
	plug := NewRequestRulesPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "kv.storage", "ui.slot"),
	)

	// Add a param rule, verify it runs, then toggle it off, verify it stops running, then delete it.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:rules",
		ActionID: "add_param_rule",
		FormValues: map[string]any{
			"id":            "r-toggle",
			"model_pattern": "*",
			"op":            "set",
			"field":         "sampling.temperature",
			"value":         "0.1",
		},
	}); err != nil {
		t.Fatalf("add_param_rule: %v", err)
	}

	req := &sidecar.IRRequest{
		Model:    "gpt-4o",
		Messages: []sidecar.IRMessage{{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "test"}}}},
	}
	dec1, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, req, nil)
	if err != nil || dec1.MutatedReq == nil {
		t.Fatalf("expected rule active on first request, got dec=%+v err=%v", dec1, err)
	}

	// Toggle off.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:rules",
		ActionID: "toggle_param_rule:r-toggle",
	}); err != nil {
		t.Fatalf("toggle_param_rule: %v", err)
	}
	dec2, err := h.EvaluateHook(ctx, sidecar.HookOnRequest, req, nil)
	if err != nil || dec2.MutatedReq != nil {
		t.Fatalf("expected disabled rule not to mutate request, got dec=%+v err=%v", dec2, err)
	}

	// Switch think mode via SDUI.
	respThink, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:rules",
		ActionID:   "set_think_mode",
		FormValues: map[string]any{"think_mode": ThinkModeStrip},
	})
	if err != nil || respThink.Root == nil || respThink.Toast == nil {
		t.Fatalf("set_think_mode failed: resp=%+v err=%v", respThink, err)
	}

	// Render full page and verify real KV counters.
	view, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "page:rules",
		Kind:   "page",
		Route:  "rules",
	})
	if err != nil || view.Root == nil {
		t.Fatalf("RenderUIView failed: view=%+v err=%v", view, err)
	}
	reqKPI := findNodeByID(view.Root, "rr-kpi-requests")
	if reqKPI == nil || reqKPI.Props["value"] != "2" {
		t.Fatalf("expected rr-kpi-requests = 2, got %+v", reqKPI)
	}
	paramKPI := findNodeByID(view.Root, "rr-kpi-params")
	if paramKPI == nil || paramKPI.Props["value"] != "1" {
		t.Fatalf("expected rr-kpi-params = 1, got %+v", paramKPI)
	}

	// Delete param rule and confirm row is gone.
	delResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:rules",
		ActionID: "delete_param_rule:r-toggle",
	})
	if err != nil || delResp.Root == nil {
		t.Fatalf("delete_param_rule failed: resp=%+v err=%v", delResp, err)
	}
	if findNodeByID(delResp.Root, "rr-param-row-r-toggle") != nil {
		t.Fatal("expected deleted param rule row removed from SDUI tree")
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
