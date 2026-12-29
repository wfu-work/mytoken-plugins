package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestValidJSONAndPlatforms(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var m struct {
		ID          string   `json:"id"`
		Runtime     string   `json:"runtime"`
		Entrypoint  string   `json:"entrypoint"`
		Platforms   []string `json:"platforms"`
		Permissions []string `json:"permissions"`
		Slots       []struct {
			SlotID  string `json:"slot_id"`
			TitleZh string `json:"title_zh"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || m.Entrypoint == "" {
		t.Fatalf("unexpected manifest header: %+v", m)
	}
	wantPlats := map[string]bool{"deepseek": false, "qwen": false, "kimi": false, "zhipu": false, "minimax": false}
	for _, p := range m.Platforms {
		if _, ok := wantPlats[p]; ok {
			wantPlats[p] = true
		}
	}
	for p, seen := range wantPlats {
		if !seen {
			t.Fatalf("manifest missing platform %q", p)
		}
	}
	if len(m.Slots) != 3 {
		t.Fatalf("expected 3 declared slots, got %d", len(m.Slots))
	}
}

func TestDeepSeekAnonymizeAndDeveloperNormalizationSSE(t *testing.T) {
	var (
		mu             sync.Mutex
		capturedAuth   string
		capturedBody   map[string]any
		capturedPath   string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		capturedAuth = r.Header.Get("Authorization")
		capturedPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		chunks := []string{
			`{"id":"chatcmpl-ds-1","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"reasoning_content":"Thinking..."}}]}`,
			`{"id":"chatcmpl-ds-1","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"content":"Hello "}}]}`,
			`{"id":"chatcmpl-ds-1","model":"deepseek-reasoner","choices":[{"index":0,"delta":{"content":"DeepSeek!"},"finish_reason":"stop"}]}`,
			`{"id":"chatcmpl-ds-1","model":"deepseek-reasoner","choices":[],"usage":{"prompt_tokens":20,"prompt_cache_hit_tokens":5,"completion_tokens":12,"completion_tokens_details":{"reasoning_tokens":4}}}`,
		}
		for _, c := range chunks {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	h := plugintest.NewHarness(t, NewPlugin().Handler(), plugintest.WithPermissions("kv.storage"))
	events, err := h.InvokeStream(context.Background(), sidecar.ProviderInvokeRequest{
		ProviderID:  "prov-ds-01",
		Platform:    PlatformDeepSeek,
		BaseURL:     upstream.URL,
		Credentials: map[string]any{"api_key": "sk-ds-secret"},
		Request: sidecar.IRRequest{
			Origin: "openai_chat_completions",
			Model:  "deepseek-reasoner",
			Stream: true,
			User:   "alice@example.com",
			Messages: []sidecar.IRMessage{
				{Role: "developer", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Follow strict JSON."}}},
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Hi"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("InvokeStream failed: %v", err)
	}

	// Verify DeepSeek request transformation rules.
	mu.Lock()
	defer mu.Unlock()
	if capturedAuth != "Bearer sk-ds-secret" {
		t.Fatalf("unexpected Authorization header: %q", capturedAuth)
	}
	if capturedPath != "/v1/chat/completions" {
		t.Fatalf("unexpected upstream path: %q", capturedPath)
	}

	wantUser := AnonymizeDeepSeekUserID("prov-ds-01", "alice@example.com")
	gotUser, _ := capturedBody["user"].(string)
	if len(gotUser) != 32 || gotUser != wantUser {
		t.Fatalf("expected deterministic 32-hex anonymized user_id %q, got %q", wantUser, gotUser)
	}
	if gotUser == AnonymizeDeepSeekUserID("prov-ds-02", "alice@example.com") {
		t.Fatal("anonymized user_id must differ across distinct provider IDs")
	}

	msgs, _ := capturedBody["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	firstMsg, _ := msgs[0].(map[string]any)
	if firstMsg["role"] != "system" {
		t.Fatalf("expected developer role normalized to system, got %v", firstMsg["role"])
	}

	// Verify canonical IREvent emission sequence.
	var (
		gotStart     bool
		gotEnd       bool
		gotUsage     *sidecar.IRUsage
		reasoningBuf strings.Builder
		textBuf      strings.Builder
	)
	for _, ev := range events {
		switch ev.Kind {
		case sidecar.EventResponseStart:
			gotStart = true
		case sidecar.EventPartDelta:
			if ev.PartKind == sidecar.PartReasoning {
				reasoningBuf.WriteString(ev.DeltaText)
			}
			if ev.PartKind == sidecar.PartText {
				textBuf.WriteString(ev.DeltaText)
			}
		case sidecar.EventUsage:
			gotUsage = ev.Usage
		case sidecar.EventResponseEnd:
			gotEnd = true
			if ev.Finish != sidecar.FinishStop || !ev.Terminal {
				t.Fatalf("unexpected response_end: %+v", ev)
			}
		}
	}
	if !gotStart || !gotEnd {
		t.Fatalf("missing start/end events: start=%v end=%v events=%+v", gotStart, gotEnd, events)
	}
	if reasoningBuf.String() != "Thinking..." {
		t.Fatalf("unexpected reasoning text: %q", reasoningBuf.String())
	}
	if textBuf.String() != "Hello DeepSeek!" {
		t.Fatalf("unexpected assistant text: %q", textBuf.String())
	}
	if gotUsage == nil || gotUsage.Input != 15 || gotUsage.CacheRead != 5 || gotUsage.Output != 8 || gotUsage.ReasoningOutput != 4 {
		t.Fatalf("unexpected disjoint IRUsage: %+v", gotUsage)
	}
}

func TestProbeBalanceAndSDUISlotsAndEvents(t *testing.T) {
	probeCalls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user/balance":
			probeCalls++
			if probeCalls == 1 {
				_, _ = w.Write([]byte(`{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"126.50"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"188.25"}]}`))
			}
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-chat"},{"id":"deepseek-reasoner"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	h := plugintest.NewHarness(t, NewPlugin().Handler(), plugintest.WithPermissions("kv.storage"))
	ctx := context.Background()

	// 0. Before any live Probe, badges & detail tab must show honest "未探测" (no synthetic fake balance).
	initialBadge, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID:    "slot:providers.row.badges",
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersRowBadges,
		ContextID: "prov-ds-live",
	})
	if err != nil || initialBadge.Root == nil || initialBadge.Root.Props["label"] != "未探测" {
		t.Fatalf("expected unprobed balance pill label=未探测 before probe, got resp=%+v err=%v", initialBadge, err)
	}

	// 1. Live Probe populates balance and models.
	probeRes, err := h.Probe(ctx, "prov-ds-live", map[string]any{
		"platform": PlatformDeepSeek,
		"base_url": upstream.URL,
		"api_key":  "sk-ds-probe",
	})
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if !probeRes.Healthy || probeRes.BalanceText != "余额 ¥126.5" || len(probeRes.Models) != 2 {
		t.Fatalf("unexpected probe result: %+v", probeRes)
	}

	// 2. Render providers.row.badges slot -> live balance pill.
	badgeResp, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID:    "slot:providers.row.badges",
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersRowBadges,
		ContextID: "prov-ds-live",
	})
	if err != nil || badgeResp.Root == nil {
		t.Fatalf("RenderUIView badges failed: resp=%+v err=%v", badgeResp, err)
	}
	if badgeResp.Root.Kind != sdui.NodeStatusPill || badgeResp.Root.Props["label"] != "余额 ¥126.5" {
		t.Fatalf("unexpected balance pill node: %+v", badgeResp.Root)
	}

	// 3. Render home.topology.right_nodes slot -> CN platform topology card.
	topoResp, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID:    "slot:home.topology.right_nodes",
		Kind:      "slot",
		SlotID:    sdui.SlotHomeTopologyRight,
		ContextID: "prov-ds-live",
	})
	if err != nil || topoResp.Root == nil || topoResp.Root.Kind != sdui.NodeMesoCard {
		t.Fatalf("RenderUIView topology failed: resp=%+v err=%v", topoResp, err)
	}

	// 4. Render providers.detail.tabs slot -> "国产平台余额与预设".
	tabResp, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID:    "slot:providers.detail.tabs",
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersDetailTabs,
		ContextID: "prov-ds-live",
	})
	if err != nil || tabResp.Root == nil || tabResp.Root.Props["title"] != "国产平台余额与预设" {
		t.Fatalf("RenderUIView detail tab failed: resp=%+v err=%v", tabResp, err)
	}

	// 5. Switch MiniMax site CN -> Global via HandleUIEvent and verify KV persistence.
	switchResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "slot:providers.detail.tabs",
		ActionID:   "switch_minimax_site",
		ContextID:  "prov-ds-live",
		FormValues: map[string]any{"minimax_site": 1},
	})
	if err != nil || switchResp.Root == nil || switchResp.Toast == nil {
		t.Fatalf("switch_minimax_site failed: resp=%+v err=%v", switchResp, err)
	}
	if !strings.Contains(switchResp.Toast.Text, "api.minimax.io") {
		t.Fatalf("expected Global MiniMax toast, got %q", switchResp.Toast.Text)
	}
	if !nodeTreeContainsValue(switchResp.Root, MiniMaxGlobalBaseURL) {
		t.Fatalf("expected updated SDUI tree to contain %q", MiniMaxGlobalBaseURL)
	}

	// 6. Trigger refresh_cn_balance event -> invokes live probe and updates balance to ¥188.25 + toast.
	refreshResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:  PluginID,
		ViewID:    "slot:providers.detail.tabs",
		ActionID:  "refresh_cn_balance",
		ContextID: "prov-ds-live",
	})
	if err != nil || refreshResp.Root == nil || refreshResp.Toast == nil {
		t.Fatalf("refresh_cn_balance failed: resp=%+v err=%v", refreshResp, err)
	}
	if !strings.Contains(refreshResp.Toast.Text, "余额 ¥188.25") {
		t.Fatalf("expected refreshed balance toast, got %q", refreshResp.Toast.Text)
	}
	if !nodeTreeContainsValue(refreshResp.Root, "余额 ¥188.25") {
		t.Fatalf("expected refreshed SDUI tree to contain updated balance")
	}
	if len(h.UIDeltas()) == 0 {
		t.Fatal("expected incremental UI delta notification on balance refresh")
	}
}

func TestPresetsForAllFourPlatforms(t *testing.T) {
	p := NewPlugin()
	cases := []struct {
		platform string
		site     string
		wantURL  string
	}{
		{PlatformDeepSeek, "", "https://api.deepseek.com"},
		{PlatformKimi, "", "https://api.moonshot.cn"},
		{PlatformZhipu, "", "https://open.bigmodel.cn/api/paas/v4"},
		{PlatformMiniMax, MiniMaxSiteCN, "https://api.minimaxi.com"},
		{PlatformMiniMax, MiniMaxSiteGlobal, "https://api.minimax.io"},
	}
	for _, tc := range cases {
		got := p.ResolveBaseURL(tc.platform, "", tc.site)
		if got != tc.wantURL {
			t.Fatalf("ResolveBaseURL(%q, %q) = %q, want %q", tc.platform, tc.site, got, tc.wantURL)
		}
	}
}

func TestKimiBalanceAndNonStreamingJSON(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/users/me/balance":
			_, _ = w.Write([]byte(`{"code":0,"data":{"available_balance":88.40},"status":true}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"moonshot-v1-32k"}]}`))
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"id":"kimi-1","model":"moonshot-v1-32k","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Kimi OK"}}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	h := plugintest.NewHarness(t, NewPlugin().Handler(), plugintest.WithPermissions("kv.storage"))
	ctx := context.Background()

	res, err := h.Probe(ctx, "prov-kimi", map[string]any{
		"platform": PlatformKimi,
		"base_url": upstream.URL,
		"api_key":  "sk-kimi",
	})
	if err != nil || !res.Healthy || res.BalanceText != "余额 ¥88.4" {
		t.Fatalf("unexpected Kimi probe result: %+v err=%v", res, err)
	}

	events, err := h.InvokeStream(ctx, sidecar.ProviderInvokeRequest{
		ProviderID:  "prov-kimi",
		Platform:    PlatformKimi,
		BaseURL:     upstream.URL,
		Credentials: map[string]any{"api_key": "sk-kimi"},
		Request: sidecar.IRRequest{
			Model:  "moonshot-v1-32k",
			Stream: false,
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "ping"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("Kimi non-streaming InvokeStream failed: %v", err)
	}
	var out strings.Builder
	for _, ev := range events {
		if ev.Kind == sidecar.EventPartDelta {
			out.WriteString(ev.DeltaText)
		}
	}
	if out.String() != "Kimi OK" {
		t.Fatalf("expected 'Kimi OK', got %q", out.String())
	}
}

func TestZhipuProbeAndUpstreamErrorEvent(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"glm-4.5"},{"id":"glm-4-plus"}]}`))
		case "/chat/completions":
			http.Error(w, `{"error":"rate_limit_exceeded"}`, http.StatusTooManyRequests)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	h := plugintest.NewHarness(t, NewPlugin().Handler(), plugintest.WithPermissions("kv.storage"))
	ctx := context.Background()

	res, err := h.Probe(ctx, "prov-zhipu", map[string]any{
		"platform": PlatformZhipu,
		"base_url": upstream.URL,
		"api_key":  "sk-zhipu",
	})
	if err != nil || !res.Healthy || len(res.Models) != 2 {
		t.Fatalf("unexpected Zhipu probe result: %+v err=%v", res, err)
	}

	events, err := h.InvokeStream(ctx, sidecar.ProviderInvokeRequest{
		ProviderID:  "prov-zhipu",
		Platform:    PlatformZhipu,
		BaseURL:     upstream.URL,
		Credentials: map[string]any{"api_key": "sk-zhipu"},
		Request: sidecar.IRRequest{
			Model:  "glm-4.5",
			Stream: true,
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "test"}}},
			},
		},
	})
	if err == nil {
		t.Fatal("expected error on HTTP 429 response")
	}
	foundErrEvent := false
	for _, ev := range events {
		if ev.Kind == sidecar.EventError && ev.ErrorCode == "http_429" && ev.Terminal {
			foundErrEvent = true
		}
	}
	if !foundErrEvent {
		t.Fatalf("expected terminal EventError(http_429), got events=%+v", events)
	}
}

func TestQwenDashScopeProbeStreamAndSiteSwitch(t *testing.T) {
	var (
		mu           sync.Mutex
		capturedBody map[string]any
		capturedPath string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen3-max"},{"id":"qwen-plus"},{"id":"qwq-plus"}]}`))
		case "/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			capturedBody = body
			capturedPath = r.URL.Path
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"思考中\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"你好，通义千问\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":8}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	plug := NewPlugin()
	h := plugintest.NewHarness(t, plug.Handler(), plugintest.WithPermissions("kv.storage"))
	ctx := context.Background()

	// 1. Default & site-switched DashScope endpoints
	if got := plug.ResolveBaseURL("dashscope", "", ""); got != QwenCNBaseURL {
		t.Fatalf("default Qwen BaseURL = %q, want %q", got, QwenCNBaseURL)
	}
	swResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "switch_qwen_site",
		FormValues: map[string]any{"qwen_site": 1},
	})
	if err != nil || swResp.Root == nil || !nodeTreeContainsValue(swResp.Root, QwenIntlBaseURL) {
		t.Fatalf("switch_qwen_site failed: resp=%+v err=%v", swResp, err)
	}
	if got := plug.ResolveBaseURL("qwen", "", ""); got != QwenIntlBaseURL {
		t.Fatalf("after switch Qwen BaseURL = %q, want %q", got, QwenIntlBaseURL)
	}

	// 2. Probe discovers Qwen models
	res, err := h.Probe(ctx, "prov-qwen-dashscope", map[string]any{
		"platform": PlatformQwen,
		"base_url": upstream.URL,
		"api_key":  "sk-dashscope-test",
	})
	if err != nil || !res.Healthy || len(res.Models) != 3 {
		t.Fatalf("unexpected Qwen probe result: %+v err=%v", res, err)
	}

	// 3. Stream normalizes developer->system and emits reasoning + text + usage
	events, err := h.InvokeStream(ctx, sidecar.ProviderInvokeRequest{
		ProviderID:  "prov-qwen-dashscope",
		Platform:    "aliyun",
		BaseURL:     upstream.URL,
		Credentials: map[string]any{"api_key": "sk-dashscope-test"},
		Request: sidecar.IRRequest{
			Model:  "qwen3-max",
			Stream: true,
			Messages: []sidecar.IRMessage{
				{Role: "developer", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "be concise"}}},
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "hi"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("Qwen InvokeStream failed: %v", err)
	}

	mu.Lock()
	gotPath := capturedPath
	msgs, _ := capturedBody["messages"].([]any)
	mu.Unlock()
	if gotPath != "/chat/completions" {
		t.Fatalf("expected /chat/completions, got %q", gotPath)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	if m0, _ := msgs[0].(map[string]any); m0["role"] != "system" {
		t.Fatalf("expected developer role normalized to system for Qwen, got %v", m0["role"])
	}

	var gotThinking, gotText string
	var gotUsage bool
	for _, ev := range events {
		switch ev.Kind {
		case sidecar.EventPartDelta:
			if ev.PartKind == sidecar.PartReasoning {
				gotThinking += ev.DeltaText
			}
			if ev.PartKind == sidecar.PartText {
				gotText += ev.DeltaText
			}
		case sidecar.EventUsage:
			if ev.Usage != nil && ev.Usage.Input == 12 && ev.Usage.Output == 8 {
				gotUsage = true
			}
		}
	}
	if gotThinking != "思考中" || gotText != "你好，通义千问" || !gotUsage {
		t.Fatalf("unexpected Qwen stream events: thinking=%q text=%q usage=%v", gotThinking, gotText, gotUsage)
	}
}

func nodeTreeContainsValue(n *sdui.UINode, target string) bool {
	if n == nil {
		return false
	}
	for _, v := range n.Props {
		if strings.Contains(fmt.Sprint(v), target) {
			return true
		}
	}
	for i := range n.Children {
		if nodeTreeContainsValue(&n.Children[i], target) {
			return true
		}
	}
	return false
}
