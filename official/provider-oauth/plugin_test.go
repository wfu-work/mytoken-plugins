package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestPlatformsSlotsAndTablePatch(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var m struct {
		ID        string         `json:"id"`
		Runtime   string         `json:"runtime"`
		Platforms []string       `json:"platforms"`
		Slots     []any          `json:"slots"`
		Patches   []sdui.UIPatch `json:"patches"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" {
		t.Fatalf("unexpected manifest header: %+v", m)
	}
	wantPlats := map[string]bool{
		PlatformAnthropicOAuth:   false,
		PlatformOpenAICodexOAuth: false,
		PlatformGeminiOAuth:      false,
		PlatformAntigravityOAuth: false,
	}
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
		t.Fatalf("expected 3 slots, got %d", len(m.Slots))
	}
	if len(m.Patches) != 1 || m.Patches[0].Target != "v1:table:providers" || m.Patches[0].Op != sdui.PatchInsertColumn || m.Patches[0].Column == nil || m.Patches[0].Column.TitleZh != "窗口余量" {
		t.Fatalf("unexpected manifest patches: %+v", m.Patches)
	}
}

func TestOAuthTokenRefreshKVCacheAndStreamingAnthropic(t *testing.T) {
	var (
		refreshCalls atomic.Int32
		mu           sync.Mutex
		seenAuths    []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			refreshCalls.Add(1)
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "rt-initial-secret" {
				http.Error(w, "invalid refresh grant", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"at-fresh-999","refresh_token":"rt-rotated-999","token_type":"Bearer","expires_in":79200}`))

		case "/v1/messages":
			mu.Lock()
			seenAuths = append(seenAuths, r.Header.Get("Authorization"))
			mu.Unlock()
			if r.Header.Get("Authorization") != "Bearer at-fresh-999" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			frames := []string{
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_oauth_1\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":14,\"cache_read_input_tokens\":6}}}\n\n",
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello \"}}\n\n",
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Claude OAuth!\"}}\n\n",
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":7}}\n\n",
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			}
			for _, f := range frames {
				_, _ = w.Write([]byte(f))
				if flusher != nil {
					flusher.Flush()
				}
			}

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	h := plugintest.NewHarness(t, NewPlugin().Handler(), plugintest.WithPermissions("kv.storage"))
	ctx := context.Background()

	// Seed expired access_token -> must automatically refresh once and persist into KV.
	expiredAt := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
	req := sidecar.ProviderInvokeRequest{
		ProviderID: "prov-claude-oauth",
		Platform:   PlatformAnthropicOAuth,
		BaseURL:    srv.URL,
		Credentials: map[string]any{
			"access_token":  "at-expired",
			"refresh_token": "rt-initial-secret",
			"expires_at":    expiredAt,
			"token_url":     srv.URL + "/oauth/token",
		},
		Request: sidecar.IRRequest{
			Model:  "claude-sonnet-4-6",
			Stream: true,
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Hello"}}},
			},
		},
	}

	events, err := h.InvokeStream(ctx, req)
	if err != nil {
		t.Fatalf("first InvokeStream failed: %v", err)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected 1 OAuth refresh call, got %d", refreshCalls.Load())
	}

	var text strings.Builder
	var gotUsage *sidecar.IRUsage
	var gotEnd bool
	for _, ev := range events {
		if ev.Kind == sidecar.EventPartDelta && ev.PartKind == sidecar.PartText {
			text.WriteString(ev.DeltaText)
		}
		if ev.Kind == sidecar.EventUsage {
			gotUsage = ev.Usage
		}
		if ev.Kind == sidecar.EventResponseEnd {
			gotEnd = true
		}
	}
	if text.String() != "Hello Claude OAuth!" || !gotEnd {
		t.Fatalf("unexpected stream output text=%q gotEnd=%v", text.String(), gotEnd)
	}
	if gotUsage == nil || gotUsage.Input != 14 || gotUsage.CacheRead != 6 || gotUsage.Output != 7 {
		t.Fatalf("unexpected usage: %+v", gotUsage)
	}

	// Second call with the same stale input creds must reuse the KV-cached fresh token without refreshing again!
	events2, err := h.InvokeStream(ctx, req)
	if err != nil || len(events2) == 0 {
		t.Fatalf("second InvokeStream failed: err=%v len=%d", err, len(events2))
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected KV-cached token reuse (still 1 refresh call), got %d", refreshCalls.Load())
	}
}

func TestOAuthProbeSDUIMockup02EventsAndPatches(t *testing.T) {
	var probeHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/oauth/usage":
			hit := probeHits.Add(1)
			if hit == 1 {
				_, _ = w.Write([]byte(`{
					"window_used_pct": 34,
					"remaining_usd": 48.20,
					"balance_text": "余额 $48.20",
					"models": ["claude-sonnet-4-6", "claude-opus-4-6"],
					"series_6h": [
						{"t":"12:00","v":18},{"t":"14:00","v":36},{"t":"16:00","v":22},{"t":"18:00","v":34}
					]
				}`))
			} else {
				_, _ = w.Write([]byte(`{
					"window_used_pct": 41,
					"remaining_usd": 44.80,
					"balance_text": "余额 $44.80",
					"models": ["claude-sonnet-4-6", "claude-opus-4-6"],
					"series_6h": [
						{"t":"12:00","v":20},{"t":"14:00","v":36},{"t":"16:00","v":28},{"t":"18:00","v":41}
					]
				}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	h := plugintest.NewHarness(t, NewPlugin().Handler(), plugintest.WithPermissions("kv.storage"))
	ctx := context.Background()
	provID := "prov-claude-main"

	// 1. Live Probe populates quota & persists to KV.
	probeRes, err := h.Probe(ctx, provID, map[string]any{
		"platform":     PlatformAnthropicOAuth,
		"access_token": "at-valid",
		"expires_at":   time.Now().UTC().Add(22 * time.Hour).Format(time.RFC3339),
		"quota_url":    srv.URL + "/api/oauth/usage",
	})
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if !probeRes.Healthy || probeRes.BalanceText != "余额 $48.20" || probeRes.WindowUsedPct != 34 {
		t.Fatalf("unexpected probe result: %+v", probeRes)
	}

	// 2. Render providers.row.badges -> crisp blue balance & 5h window pill.
	badgesResp, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID:    "slot:providers.row.badges",
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersRowBadges,
		ContextID: provID,
	})
	if err != nil || badgesResp.Root == nil {
		t.Fatalf("RenderUIView badges failed: %+v err=%v", badgesResp, err)
	}
	if !nodeContainsText(badgesResp.Root, "余额 $48.20") || !nodeContainsText(badgesResp.Root, "5h 窗口 34%") {
		t.Fatalf("expected balance & window pill in row badges, got: %+v", badgesResp.Root)
	}

	// 3. Render providers.row.actions -> "测速" button.
	actionsResp, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID:    "slot:providers.row.actions",
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersRowActions,
		ContextID: provID,
	})
	if err != nil || actionsResp.Root == nil || actionsResp.Root.Kind != sdui.NodeButton || actionsResp.Root.Props["label"] != "测速" {
		t.Fatalf("unexpected row actions node: %+v err=%v", actionsResp, err)
	}

	// 4. Render providers.detail.tabs -> Mockup 02 "额度监控" Meso SDUI tab.
	tabResp, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID:    "slot:providers.detail.tabs",
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersDetailTabs,
		ContextID: provID,
	})
	if err != nil || tabResp.Root == nil {
		t.Fatalf("RenderUIView detail tab failed: %+v err=%v", tabResp, err)
	}
	for _, want := range []string{
		"额度监控",
		"由插件 mytoken-provider-oauth 经 Meso SDUI 注入",
		"5 小时窗口用量",
		"34%",
		"剩余额度",
		"$48.20",
		"自动续期状态",
		"低额度自动切换至备用渠道",
		"立即刷新用量",
		"导出诊断",
	} {
		if !nodeContainsText(tabResp.Root, want) {
			t.Fatalf("Quota Monitor tab missing expected Mockup 02 text %q", want)
		}
	}
	if !nodeHasKind(tabResp.Root, sdui.NodeChart) || !nodeHasKind(tabResp.Root, sdui.NodeSwitch) || !nodeHasKind(tabResp.Root, sdui.NodeKeyValueRow) {
		t.Fatalf("Quota Monitor tab missing required Meso primitives (Chart/Switch/KeyValueRow)")
	}

	// 5. Toggle "低额度自动切换至备用渠道" switch -> persisted to KV!
	toggleResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "slot:providers.detail.tabs",
		ActionID:   "toggle_auto_failover",
		ContextID:  provID,
		FormValues: map[string]any{"auto_failover": false},
	})
	if err != nil || toggleResp.Root == nil || toggleResp.Toast == nil {
		t.Fatalf("toggle_auto_failover failed: %+v err=%v", toggleResp, err)
	}
	if !strings.Contains(toggleResp.Toast.Text, "已关闭") {
		t.Fatalf("expected disabled failover toast, got %q", toggleResp.Toast.Text)
	}
	reRender, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID:    "slot:providers.detail.tabs",
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersDetailTabs,
		ContextID: provID,
	})
	if err != nil || !switchCheckedEquals(reRender.Root, "auto_failover", false) {
		t.Fatalf("expected persisted auto_failover=false on re-render")
	}

	// 6. Click "立即刷新用量" -> triggers live probe -> updates balance to $44.80 and emits UI delta!
	refreshResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:  PluginID,
		ViewID:    "slot:providers.detail.tabs",
		ActionID:  "refresh_quota",
		ContextID: provID,
	})
	if err != nil || refreshResp.Root == nil || refreshResp.Toast == nil {
		t.Fatalf("refresh_quota failed: %+v err=%v", refreshResp, err)
	}
	if !strings.Contains(refreshResp.Toast.Text, "$44.80") || !nodeContainsText(refreshResp.Root, "$44.80") || !nodeContainsText(refreshResp.Root, "41%") {
		t.Fatalf("expected updated quota ($44.80 / 41%%) after refresh, toast=%q", refreshResp.Toast.Text)
	}
	if len(h.UIDeltas()) == 0 {
		t.Fatal("expected emitted NodeDelta after refresh_quota")
	}

	// 7. Click "导出诊断" -> returns redacted diagnostics without leaking tokens.
	diagResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:  PluginID,
		ViewID:    "slot:providers.detail.tabs",
		ActionID:  "export_diagnostics",
		ContextID: provID,
	})
	if err != nil || diagResp.Toast == nil || !strings.Contains(diagResp.Toast.Text, "脱敏") {
		t.Fatalf("export_diagnostics failed: %+v err=%v", diagResp, err)
	}
	if nodeContainsText(diagResp.Root, "at-valid") {
		t.Fatal("diagnostic export must never leak raw OAuth access tokens")
	}

	// 8. Verify v1:table:providers insert_column patch ("窗口余量").
	patches, err := h.GetUIPatches(ctx)
	if err != nil || len(patches) != 1 {
		t.Fatalf("GetUIPatches failed: len=%d err=%v", len(patches), err)
	}
	p := patches[0]
	if p.Target != "v1:table:providers" || p.Op != sdui.PatchInsertColumn || p.Column == nil || p.Column.TitleZh != "窗口余量" {
		t.Fatalf("unexpected UIPatch: %+v", p)
	}

	// 9. Verify Cron task execution.
	if err := h.RunCron(ctx, "refresh_oauth_quotas"); err != nil {
		t.Fatalf("RunCron failed: %v", err)
	}
	if probeHits.Load() < 3 {
		t.Fatalf("expected cron to trigger live probe (hits=%d)", probeHits.Load())
	}
}

func TestOpenAICodexAndAntigravityStreaming(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"codex-1\",\"model\":\"gpt-5.3-codex\",\"choices\":[{\"delta\":{\"content\":\"Codex ready\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"codex-1\",\"model\":\"gpt-5.3-codex\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	h := plugintest.NewHarness(t, NewPlugin().Handler(), plugintest.WithPermissions("kv.storage"))
	events, err := h.InvokeStream(context.Background(), sidecar.ProviderInvokeRequest{
		ProviderID:  "prov-codex-pool",
		Platform:    PlatformOpenAICodexOAuth,
		BaseURL:     srv.URL,
		Credentials: map[string]any{"access_token": "at-codex", "expires_in": 3600},
		Request: sidecar.IRRequest{
			Model:  "gpt-5.3-codex",
			Stream: true,
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "status"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("OpenAI Codex InvokeStream failed: %v", err)
	}
	var out strings.Builder
	for _, ev := range events {
		if ev.Kind == sidecar.EventPartDelta {
			out.WriteString(ev.DeltaText)
		}
	}
	if out.String() != "Codex ready" {
		t.Fatalf("unexpected codex stream output: %q", out.String())
	}
}

func TestOAuth401RetryWithRefreshAndSpeedtestAction(t *testing.T) {
	var (
		refreshes atomic.Int32
		msgCalls  atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			refreshes.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"at-retried","refresh_token":"rt-retried","expires_in":3600}`))
		case "/v1/messages":
			msgCalls.Add(1)
			if r.Header.Get("Authorization") != "Bearer at-retried" {
				http.Error(w, "token revoked", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msg-retry-ok","model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"text","text":"Recovered!"}],"usage":{"input_tokens":5,"output_tokens":2}}`))
		case "/api/oauth/usage":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"window_used_pct":19,"remaining_usd":62.50}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	h := plugintest.NewHarness(t, NewPlugin().Handler(), plugintest.WithPermissions("kv.storage"))
	ctx := context.Background()

	events, err := h.InvokeStream(ctx, sidecar.ProviderInvokeRequest{
		ProviderID: "prov-retry-test",
		Platform:   PlatformAnthropicOAuth,
		BaseURL:    srv.URL,
		Credentials: map[string]any{
			"access_token":  "at-revoked-but-unexpired",
			"refresh_token": "rt-valid",
			"expires_at":    time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339),
			"token_url":     srv.URL + "/oauth/token",
		},
		Request: sidecar.IRRequest{
			Model:  "claude-sonnet-4-6",
			Stream: false,
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "ping"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("InvokeStream 401 retry failed: %v", err)
	}
	if refreshes.Load() != 1 || msgCalls.Load() != 2 {
		t.Fatalf("expected 1 forced refresh and 2 message calls, got refreshes=%d calls=%d", refreshes.Load(), msgCalls.Load())
	}
	var text strings.Builder
	for _, ev := range events {
		if ev.Kind == sidecar.EventPartDelta {
			text.WriteString(ev.DeltaText)
		}
	}
	if text.String() != "Recovered!" {
		t.Fatalf("expected 'Recovered!', got %q", text.String())
	}

	// Test "测速" row action (speedtest_provider) directly via HandleUIEvent.
	speedResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:  PluginID,
		ViewID:    "slot:providers.row.actions",
		ActionID:  "speedtest_provider",
		ContextID: "prov-retry-test",
		FormValues: map[string]any{
			"platform":     PlatformAnthropicOAuth,
			"quota_url":    srv.URL + "/api/oauth/usage",
			"access_token": "at-retried",
		},
	})
	if err != nil || speedResp.Toast == nil || !strings.Contains(speedResp.Toast.Text, "测速完成") || !strings.Contains(speedResp.Toast.Text, "$62.50") {
		t.Fatalf("unexpected speedtest response: %+v err=%v", speedResp, err)
	}
}

func nodeContainsText(n *sdui.UINode, target string) bool {
	if n == nil {
		return false
	}
	for _, v := range n.Props {
		if strings.Contains(fmt.Sprint(v), target) {
			return true
		}
	}
	for i := range n.Children {
		if nodeContainsText(&n.Children[i], target) {
			return true
		}
	}
	return false
}

func nodeHasKind(n *sdui.UINode, kind sdui.NodeKind) bool {
	if n == nil {
		return false
	}
	if n.Kind == kind {
		return true
	}
	for i := range n.Children {
		if nodeHasKind(&n.Children[i], kind) {
			return true
		}
	}
	return false
}

func switchCheckedEquals(n *sdui.UINode, bindKey string, want bool) bool {
	if n == nil {
		return false
	}
	if n.Kind == sdui.NodeSwitch && n.BindKey == bindKey {
		got, _ := n.Props["checked"].(bool)
		return got == want
	}
	for i := range n.Children {
		if switchCheckedEquals(&n.Children[i], bindKey, want) {
			return true
		}
	}
	return false
}

func makeFakeOpenAIJWT(t *testing.T, email, accountID, planType string, exp time.Time) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims := map[string]any{
		"email": email,
		"exp":   exp.Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": accountID,
			"chatgpt_plan_type":  planType,
		},
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal jwt claims: %v", err)
	}
	return hdr + "." + base64.RawURLEncoding.EncodeToString(raw) + ".sig"
}

func TestCodexResponsesDirectProtocolHeadersToolsReasoningAndUsage(t *testing.T) {
	var (
		seenPath      string
		seenAccountID string
		seenOrigin    string
		seenBody      map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenAccountID = r.Header.Get("ChatGPT-Account-Id")
		seenOrigin = r.Header.Get("originator")
		_ = json.NewDecoder(r.Body).Decode(&seenBody)

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("x-codex-primary-used-percent", "18.5")
		w.Header().Set("x-codex-secondary-used-percent", "9.0")
		frames := []string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_codex_99\",\"model\":\"gpt-5.4\"}}\n\n",
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"rs_1\",\"type\":\"reasoning\"}}\n\n",
			"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"item_id\":\"rs_1\",\"output_index\":0,\"delta\":\"Checking weather tool\"}\n\n",
			"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"rs_1\"}}\n\n",
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"id\":\"msg_1\",\"type\":\"message\"}}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":1,\"delta\":\"Let me check \"}\n\n",
			"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"id\":\"msg_1\"}}\n\n",
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":2,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_w1\",\"name\":\"get_weather\"}}\n\n",
			"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"output_index\":2,\"delta\":\"{\\\"city\\\":\\\"Tokyo\\\"}\"}\n\n",
			"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":2,\"item\":{\"id\":\"fc_1\"}}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_codex_99\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"usage\":{\"input_tokens\":120,\"output_tokens\":45,\"input_tokens_details\":{\"cached_tokens\":30},\"output_tokens_details\":{\"reasoning_tokens\":15}}}}\n\n",
		}
		for _, f := range frames {
			_, _ = w.Write([]byte(f))
		}
	}))
	defer srv.Close()

	jwtTok := makeFakeOpenAIJWT(t, "alice@example.com", "acct-uuid-9876", "pro", time.Now().UTC().Add(2*time.Hour))
	h := plugintest.NewHarness(t, NewPlugin().Handler(), plugintest.WithPermissions("kv.storage"))
	events, err := h.InvokeStream(context.Background(), sidecar.ProviderInvokeRequest{
		ProviderID: "prov-codex-direct",
		Platform:   PlatformOpenAICodexOAuth,
		BaseURL:    srv.URL,
		Credentials: map[string]any{
			"access_token": jwtTok,
		},
		Request: sidecar.IRRequest{
			Model:     "gpt-5.4",
			Stream:    true,
			SessionID: "sess-sticky-1",
			System:    []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Be concise."}},
			Reasoning: json.RawMessage(`{"effort":"high"}`),
			Tools:     json.RawMessage(`{"tools":[{"name":"get_weather","description":"Lookup weather","parameters":{"type":"object"}}]}`),
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Weather in Tokyo?"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("Codex Responses InvokeStream failed: %v", err)
	}
	if seenPath != "/responses" || seenAccountID != "acct-uuid-9876" || seenOrigin != DefaultCodexOriginator {
		t.Fatalf("unexpected Codex wire headers/path: path=%q acct=%q originator=%q", seenPath, seenAccountID, seenOrigin)
	}
	if seenBody["store"] != false || seenBody["stream"] != true || seenBody["instructions"] != "Be concise." {
		t.Fatalf("unexpected Codex Responses body: %+v", seenBody)
	}

	var reasoning, text, args string
	var gotUsage *sidecar.IRUsage
	var finish sidecar.FinishReason
	for _, ev := range events {
		switch ev.Kind {
		case sidecar.EventPartDelta:
			if ev.PartKind == sidecar.PartReasoning {
				reasoning += ev.DeltaText
			} else if ev.PartKind == sidecar.PartText {
				text += ev.DeltaText
			} else if ev.PartKind == sidecar.PartToolCall {
				args += ev.DeltaArgs
			}
		case sidecar.EventUsage:
			gotUsage = ev.Usage
		case sidecar.EventResponseEnd:
			finish = ev.Finish
		}
	}
	if reasoning != "Checking weather tool" || text != "Let me check " || args != `{"city":"Tokyo"}` || finish != sidecar.FinishToolCalls {
		t.Fatalf("unexpected decoded stream: reasoning=%q text=%q args=%q finish=%q", reasoning, text, args, finish)
	}
	if gotUsage == nil || gotUsage.Input != 90 || gotUsage.CacheRead != 30 || gotUsage.Output != 30 || gotUsage.ReasoningOutput != 15 {
		t.Fatalf("unexpected disjoint IRUsage: %+v", gotUsage)
	}
}

func TestEncryptedOAuthPoolMultiAccountSelectionAnd429Failover(t *testing.T) {
	var seenAccounts []string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/responses":
			acctHdr := r.Header.Get("ChatGPT-Account-Id")
			mu.Lock()
			seenAccounts = append(seenAccounts, acctHdr)
			mu.Unlock()
			if acctHdr == "acct-1" {
				w.Header().Set("x-codex-primary-used-percent", "100")
				w.Header().Set("Retry-After", "120")
				http.Error(w, "usage_limit_reached", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("x-codex-primary-used-percent", "28.5")
			w.Header().Set("x-codex-secondary-used-percent", "14.0")
			_, _ = fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_pool_ok\",\"model\":\"gpt-5.4\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"output_index\":0,\"delta\":\"Served by Account 2\"}\n\n")
			_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_pool_ok\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n")
		case "/wham/usage":
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("ChatGPT-Account-Id") == "acct-1" {
				_, _ = w.Write([]byte(`{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":12.0,"reset_after_seconds":3600},"secondary_window":{"used_percent":20.0,"reset_after_seconds":86400}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":28.5,"reset_after_seconds":5400},"secondary_window":{"used_percent":14.0,"reset_after_seconds":172800}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug := NewPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage"),
		plugintest.WithConfig(map[string]any{"pool_encryption_key": "super-secret-vault-key-123"}),
	)
	ctx := context.Background()

	// Verify AES-256-GCM seal round-trip & zero plaintext leakage.
	key, vaultBacked := plug.ensurePoolCipherKey(ctx, nil)
	if !vaultBacked || len(key) != 32 {
		t.Fatalf("expected vault-backed 32-byte key, got vault=%v len=%d", vaultBacked, len(key))
	}
	sealed, err := encryptAccountSecrets(key, accountSecretPayload{AccessToken: "at-secret-xyz", RefreshToken: "rt-secret-xyz"})
	if err != nil || !strings.HasPrefix(sealed, "v1:") || strings.Contains(sealed, "rt-secret-xyz") {
		t.Fatalf("unexpected sealed secret blob: %q err=%v", sealed, err)
	}
	unsealed, err := decryptAccountSecrets(key, sealed)
	if err != nil || unsealed.AccessToken != "at-secret-xyz" || unsealed.RefreshToken != "rt-secret-xyz" {
		t.Fatalf("decryptAccountSecrets failed: %+v err=%v", unsealed, err)
	}

	// Seed 2 OpenAI accounts into the pool via batch import UI event.
	tok1 := makeFakeOpenAIJWT(t, "one@example.com", "acct-1", "plus", time.Now().UTC().Add(3*time.Hour))
	tok2 := makeFakeOpenAIJWT(t, "two@example.com", "acct-2", "pro", time.Now().UTC().Add(3*time.Hour))
	batchPayload, _ := json.Marshal([]map[string]any{
		{"label": "Account-1", "access_token": tok1, "refresh_token": "rt-secret-one", "base_url": srv.URL, "quota_url": srv.URL + "/wham/usage", "weight": 20},
		{"label": "Account-2", "access_token": tok2, "refresh_token": "rt-secret-two", "base_url": srv.URL, "quota_url": srv.URL + "/wham/usage", "weight": 10},
	})

	impResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_submit_import",
		FormValues: map[string]any{
			"imp_payload": string(batchPayload),
			"imp_tag":     "default",
		},
	})
	if err != nil || impResp.Toast == nil || !strings.Contains(impResp.Toast.Text, "新增 2 个") {
		t.Fatalf("batch import failed: resp=%+v err=%v", impResp, err)
	}

	// Verify serialized PoolAccount never leaks plaintext tokens.
	accts := plug.listPoolAccounts(ctx, nil, PlatformOpenAICodexOAuth, "default")
	rawJSON, _ := json.Marshal(accts)
	if strings.Contains(string(rawJSON), "rt-secret-one") || strings.Contains(string(rawJSON), tok1) {
		t.Fatalf("serialized PoolAccount must never emit plaintext tokens")
	}

	// Invoke in pool mode (no manual access_token in Credentials!):
	// Account 1 (higher weight) is tried first, gets 429, and plugin transparently fails over to Account 2!
	events, err := h.InvokeStream(ctx, sidecar.ProviderInvokeRequest{
		ProviderID:  "prov-openai-pool",
		Platform:    PlatformOpenAICodexOAuth,
		Credentials: map[string]any{"pool_tag": "default"},
		Request: sidecar.IRRequest{
			Model:     "gpt-5.4",
			Stream:    true,
			SessionID: "sess-failover-1",
			Messages:  []sidecar.IRMessage{{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "hi"}}}},
		},
	})
	if err != nil {
		t.Fatalf("pool InvokeStream failover failed: %v", err)
	}
	var out string
	for _, ev := range events {
		if ev.Kind == sidecar.EventPartDelta {
			out += ev.DeltaText
		}
	}
	if out != "Served by Account 2" {
		t.Fatalf("expected Account 2 failover text, got %q", out)
	}
	if len(seenAccounts) != 2 || seenAccounts[0] != "acct-1" || seenAccounts[1] != "acct-2" {
		t.Fatalf("expected failover order [acct-1, acct-2], got %v", seenAccounts)
	}

	// Verify Pool-aware Probe aggregates both accounts via /wham/usage.
	probeRes, err := h.Probe(ctx, "prov-openai-pool", map[string]any{"platform": PlatformOpenAICodexOAuth, "pool_tag": "default"})
	if err != nil || !probeRes.Healthy || !strings.Contains(probeRes.BalanceText, "2/2") {
		t.Fatalf("unexpected pool probe result: %+v err=%v", probeRes, err)
	}
}

func TestOpenAIPKCEBrowserLoginAndConsolePageActions(t *testing.T) {
	jwtAccess := makeFakeOpenAIJWT(t, "pkce@example.com", "acct-pkce-77", "pro", time.Now().UTC().Add(4*time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			_ = r.ParseForm()
			if r.FormValue("grant_type") != "authorization_code" || r.FormValue("code") != "auth-code-xyz" || r.FormValue("code_verifier") == "" {
				http.Error(w, "invalid pkce exchange", http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"rt-pkce-fresh","id_token":%q,"expires_in":3600}`, jwtAccess, jwtAccess)
		case "/wham/usage":
			_, _ = w.Write([]byte(`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":16.0,"reset_after_seconds":3600},"secondary_window":{"used_percent":8.5,"reset_after_seconds":86400}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug := NewPlugin()
	defer plug.stopPKCESession()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage"),
		plugintest.WithConfig(map[string]any{
			"openai_oauth_authorize_url": srv.URL + "/oauth/authorize",
			"openai_oauth_token_url":     srv.URL + "/oauth/token",
			"openai_oauth_quota_url":     srv.URL + "/wham/usage",
			"oauth_callback_port":        19455,
		}),
	)
	ctx := context.Background()

	// 1. Start PKCE login -> must render ExternalLink node with code_challenge_method=S256.
	startResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_start_pkce",
	})
	if err != nil || startResp.Root == nil || !nodeHasKind(startResp.Root, sdui.NodeExternalLink) {
		t.Fatalf("expected ExternalLink in PKCE start response: %+v err=%v", startResp, err)
	}
	plug.mu.RLock()
	sess := plug.pkceSession
	plug.mu.RUnlock()
	if sess == nil || !strings.Contains(sess.AuthorizeURL, "code_challenge_method=S256") {
		t.Fatalf("unexpected PKCE session: %+v", sess)
	}

	// 2. Complete PKCE via pasted callback URL (remote/Docker fallback flow).
	cbURL := fmt.Sprintf("http://localhost:19455/auth/callback?code=auth-code-xyz&state=%s", url.QueryEscape(sess.State))
	doneResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "mytoken-provider-oauth:pool",
		ActionID:   "pool_complete_pkce_url",
		FormValues: map[string]any{"pkce_callback_url": cbURL},
	})
	if err != nil || doneResp.Toast == nil || !strings.Contains(doneResp.Toast.Text, "pkce@example.com") {
		t.Fatalf("PKCE callback completion failed: resp=%+v err=%v", doneResp, err)
	}

	// 3. Render full OAuth Pool console page -> must show account card with dual-segment QuotaProgress bars!
	pageResp, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "mytoken-provider-oauth:pool",
		Kind:   "page",
	})
	if err != nil || pageResp.Root == nil {
		t.Fatalf("RenderUIView pool page failed: %v", err)
	}
	if !nodeContainsText(pageResp.Root, "pkce@example.com") || !nodeContainsText(pageResp.Root, "ChatGPT Pro") || !nodeHasKind(pageResp.Root, sdui.NodeProgress) {
		t.Fatalf("expected PKCE account card with ChatGPT Pro badge & QuotaProgress bars")
	}

	// 4. Switch scheduling strategy via Segmented integer index.
	stratResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "mytoken-provider-oauth:pool",
		ActionID:   "pool_set_strategy",
		FormValues: map[string]any{"pool_strategy": 1},
	})
	if err != nil || stratResp.Toast == nil || !strings.Contains(stratResp.Toast.Text, "最低 5h 占用优先") {
		t.Fatalf("strategy switch failed: %+v err=%v", stratResp, err)
	}
}

func TestSub2APIImportExportRoundTripAndSelectiveConsole(t *testing.T) {
	plug := NewPlugin()
	fixedNow := time.Date(2026, 12, 13, 9, 30, 0, 0, time.UTC)
	plug.nowFn = func() time.Time { return fixedNow }

	h := plugintest.NewHarness(t, plug.Handler(), plugintest.WithPermissions("kv.storage"))
	ctx := context.Background()

	// 1. Open import drawer and simulate picking a local Sub2API v1 export file (as JSON-RPC []any map slice!).
	sub2apiJSON := `{
  "type": "sub2api-data",
  "version": 1,
  "exported_at": "2026-12-13T08:00:00Z",
  "proxies": [
    {
      "proxy_key": "socks5|127.0.0.1|7890|u1|p1",
      "name": "local-socks5",
      "protocol": "socks5",
      "host": "127.0.0.1",
      "port": 7890,
      "username": "u1",
      "password": "p1",
      "status": "active"
    }
  ],
  "accounts": [
    {
      "name": "Alice Pro",
      "notes": "pool_tag:pro",
      "platform": "openai",
      "type": "oauth",
      "status": "active",
      "priority": 20,
      "credentials": {
        "access_token": "at_alice_1",
        "refresh_token": "rt_alice_1",
        "id_token": "id_alice_1",
        "chatgpt_account_id": "acct-alice-1",
        "expires_at": "2026-12-20T09:30:00Z",
        "client_id": "app_custom_cid"
      },
      "extra": {
        "email": "alice@example.com",
        "plan_type": "pro",
        "mytoken_weight": 35
      },
      "proxy_key": "socks5|127.0.0.1|7890|u1|p1"
    },
    {
      "name": "Bob Disabled",
      "platform": "openai",
      "type": "oauth",
      "status": "disabled",
      "credentials": {
        "access_token": "at_bob_1",
        "refresh_token": "rt_bob_1",
        "chatgpt_account_id": "acct-bob-1",
        "expires_at": 1797845400
      },
      "extra": {
        "email": "bob@example.com",
        "plan_type": "plus"
      }
    },
    {
      "name": "Static API Key Ignored",
      "platform": "openai",
      "type": "apikey",
      "status": "active",
      "credentials": {
        "api_key": "sk-proj-not-oauth"
      }
    }
  ]
}`

	_, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_toggle_import",
	})
	if err != nil {
		t.Fatalf("open import drawer: %v", err)
	}

	previewResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_import_files_changed",
		FormValues: map[string]any{
			"imp_tag":    "team-a",
			"imp_weight": "15",
			"imp_files": []any{
				map[string]any{
					"name":    "sub2api-backup.json",
					"content": sub2apiJSON,
					"size":    len(sub2apiJSON),
				},
			},
		},
	})
	if err != nil || previewResp.Root == nil {
		t.Fatalf("pool_import_files_changed failed: resp=%+v err=%v", previewResp, err)
	}
	for _, want := range []string{"Sub2API 格式 (sub2api-data v1)", "预计导入 2 个 OAuth 账号", "含 1 个代理配置", "1 项将跳过"} {
		if !nodeContainsText(previewResp.Root, want) {
			t.Fatalf("expected preview text %q in import drawer", want)
		}
	}

	// 2. Confirm import (combining loaded file + extra pasted Codex auth.json).
	extraCodex := `{"tokens":{"access_token":"at_charlie","refresh_token":"rt_charlie","account_id":"acct-charlie-3"}}`
	submitResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_submit_import",
		FormValues: map[string]any{
			"imp_tag":     "team-a",
			"imp_weight":  "15",
			"imp_payload": extraCodex,
		},
	})
	if err != nil || submitResp.Toast == nil || !strings.Contains(submitResp.Toast.Text, "新增 3 个") {
		t.Fatalf("pool_submit_import unexpected result: resp=%+v err=%v", submitResp, err)
	}

	accts := plug.listPoolAccounts(ctx, nil, "", "")
	if len(accts) != 3 {
		t.Fatalf("expected 3 imported accounts, got %d", len(accts))
	}
	byAcctID := make(map[string]PoolAccount, len(accts))
	for _, a := range accts {
		byAcctID[a.AccountID] = a
	}
	alice := byAcctID["acct-alice-1"]
	if alice.Label != "Alice Pro" || alice.Email != "alice@example.com" || alice.PoolTag != "pro" || alice.Weight != 35 || !alice.Enabled {
		t.Fatalf("unexpected Alice fields: %+v", alice)
	}
	if alice.ProxyURL != "socks5://u1:p1@127.0.0.1:7890" {
		t.Fatalf("expected Alice proxy resolved from Sub2API proxies[], got %q", alice.ProxyURL)
	}
	if alice.ClientID != "app_custom_cid" || alice.ExpiresAt.Format(time.RFC3339) != "2026-12-20T09:30:00Z" {
		t.Fatalf("unexpected Alice credentials metadata: client_id=%q exp=%v", alice.ClientID, alice.ExpiresAt)
	}
	bob := byAcctID["acct-bob-1"]
	if bob.Enabled {
		t.Fatalf("expected Bob status=disabled preserved as Enabled=false")
	}
	if bob.ExpiresAt.Unix() != 1797845400 {
		t.Fatalf("expected Bob unix expires_at=1797845400, got %d", bob.ExpiresAt.Unix())
	}

	// 3. Enter Export mode, select healthy accounts (Alice + Charlie, excluding disabled Bob).
	expOpen, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_toggle_export",
	})
	if err != nil || expOpen.Root == nil || !nodeContainsText(expOpen.Root, "导出号池账号") {
		t.Fatalf("expected export panel rendered: %+v err=%v", expOpen, err)
	}
	selHealthy, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_export_select_healthy",
	})
	if err != nil || !nodeContainsText(selHealthy.Root, "已选 2 / 3 个账号") {
		t.Fatalf("expected 2 healthy accounts selected, resp=%+v err=%v", selHealthy, err)
	}

	// Deselect Charlie manually -> only Alice remains selected.
	charlie := byAcctID["acct-charlie-3"]
	selOne, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_toggle_select:" + charlie.ID,
	})
	if err != nil || !nodeContainsText(selOne.Root, "已选 1 / 3 个账号") {
		t.Fatalf("expected 1 account selected after manual deselect, resp=%+v err=%v", selOne, err)
	}

	// 4. Download export in Sub2API v1 format and verify schema + lossless round-trip!
	dlResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_export_download",
	})
	if err != nil || dlResp.Download == nil {
		t.Fatalf("expected UIResponse.Download for Sub2API export: resp=%+v err=%v", dlResp, err)
	}
	if !strings.HasPrefix(dlResp.Download.Filename, "sub2api-oauth-pool-") || !dlResp.Download.Sensitive {
		t.Fatalf("unexpected Download metadata: %+v", dlResp.Download)
	}
	var exported Sub2APIDataEnvelope
	if err := json.Unmarshal([]byte(dlResp.Download.Content), &exported); err != nil {
		t.Fatalf("unmarshal exported Sub2API JSON: %v", err)
	}
	if exported.Type != "sub2api-data" || exported.Version != 1 || len(exported.Accounts) != 1 || len(exported.Proxies) != 1 {
		t.Fatalf("unexpected Sub2API export envelope: %+v", exported)
	}
	if exported.Accounts[0].Platform != "openai" || exported.Accounts[0].Type != "oauth" || exported.Accounts[0].ProxyKey != "socks5|127.0.0.1|7890|u1|p1" {
		t.Fatalf("unexpected Sub2API exported account: %+v", exported.Accounts[0])
	}

	// Round-trip into a fresh Plugin instance!
	plug2 := NewPlugin()
	add2, upd2, errs2 := plug2.importCodexAuthPayload(ctx, nil, dlResp.Download.Content, "", "default", "", 10)
	if add2 != 1 || upd2 != 0 || len(errs2) != 0 {
		t.Fatalf("round-trip import failed: add=%d upd=%d errs=%v", add2, upd2, errs2)
	}
	rtAccts := plug2.listPoolAccounts(ctx, nil, "", "")
	if len(rtAccts) != 1 || rtAccts[0].ProxyURL != alice.ProxyURL || rtAccts[0].Weight != 35 || rtAccts[0].PoolTag != "pro" || rtAccts[0].RefreshToken != "rt_alice_1" {
		t.Fatalf("round-trip fidelity mismatch: got %+v want %+v", rtAccts, alice)
	}

	// 5. Switch export format to generic JSON array with proxies disabled and copy to clipboard!
	_, _ = h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "mytoken-provider-oauth:pool",
		ActionID:   "pool_export_set_format",
		FormValues: map[string]any{"exp_format": 1},
	})
	_, _ = h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "mytoken-provider-oauth:pool",
		ActionID:   "pool_export_toggle_proxies",
		FormValues: map[string]any{"exp_include_proxies": false},
	})
	copyResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_export_copy",
	})
	if err != nil || copyResp.CopyText == "" {
		t.Fatalf("expected CopyText for generic JSON export: resp=%+v err=%v", copyResp, err)
	}
	var genItems []genericExportAccount
	if err := json.Unmarshal([]byte(copyResp.CopyText), &genItems); err != nil || len(genItems) != 1 {
		t.Fatalf("expected 1 generic export item, err=%v got=%s", err, copyResp.CopyText)
	}
	if genItems[0].ProxyURL != "" || genItems[0].Tokens.RefreshToken != "rt_alice_1" {
		t.Fatalf("expected proxy stripped & tokens preserved in generic export: %+v", genItems[0])
	}
}

func TestPoolGroupManagementHostProxyDropdownAndFilter(t *testing.T) {
	plug := NewPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "net.http_outbound"),
		plugintest.WithProxies(
			sidecar.ProxyDescriptor{
				ID:        "px-tokyo",
				Name:      "东京住宅 SOCKS5",
				Scheme:    "socks5h",
				Host:      "10.24.0.12",
				Port:      1080,
				Username:  "u1",
				Healthy:   true,
				LatencyMs: 42,
				URL:       "socks5h://u1:secret@10.24.0.12:1080",
			},
		),
	)
	ctx := context.Background()

	// 1. Open Group Manager drawer and create a "pro" group with default host proxy px-tokyo.
	openGrp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_toggle_groups",
	})
	if err != nil || openGrp.Root == nil || !nodeContainsText(openGrp.Root, "号池分组管理") {
		t.Fatalf("open group drawer failed: resp=%+v err=%v", openGrp, err)
	}
	saveGrp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_save_group",
		FormValues: map[string]any{
			"grp_tag":       "pro",
			"grp_name":      "Pro 主力池",
			"grp_desc":      "主力高并发账号",
			"grp_tone":      "accent",
			"grp_proxy_sel": "proxy:px-tokyo",
		},
	})
	if err != nil || saveGrp.Toast == nil || !strings.Contains(saveGrp.Toast.Text, "Pro 主力池") {
		t.Fatalf("save group failed: resp=%+v err=%v", saveGrp, err)
	}

	// 2. Open Import Drawer -> select "pro" group -> auto-inherits default host proxy px-tokyo!
	_, _ = h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_toggle_import",
	})
	grpSwitch, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "mytoken-provider-oauth:pool",
		ActionID:   "pool_import_group_changed",
		FormValues: map[string]any{"imp_tag": "pro"},
	})
	if err != nil || grpSwitch.Toast == nil || !strings.Contains(grpSwitch.Toast.Text, "已自动带出分组") {
		t.Fatalf("expected auto default proxy toast on group switch, got resp=%+v err=%v", grpSwitch, err)
	}

	// Submit import into "pro" group -> binds ProxyID="px-tokyo" without persisting plaintext proxy password!
	_, err = h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_submit_import",
		FormValues: map[string]any{
			"imp_tag":       "pro",
			"imp_proxy_sel": "proxy:px-tokyo",
			"imp_payload":   `{"tokens":{"access_token":"at_pro_1","refresh_token":"rt_pro_1","account_id":"acct-pro-1"}}`,
		},
	})
	if err != nil {
		t.Fatalf("submit import into pro group: %v", err)
	}

	accts := plug.listPoolAccounts(ctx, nil, "", "")
	if len(accts) != 1 || accts[0].PoolTag != "pro" || accts[0].ProxyID != "px-tokyo" || accts[0].ProxyURL != "" {
		t.Fatalf("expected imported account bound to pro + ProxyID=px-tokyo, got %+v", accts)
	}

	// Render page -> must display group filter bar, friendly group name "池: Pro 主力池", and host proxy badge "代理: 东京住宅 SOCKS5"!
	page, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "mytoken-provider-oauth:pool",
		Kind:   "page",
	})
	if err != nil || page.Root == nil {
		t.Fatalf("render pool page: %v", err)
	}
	for _, want := range []string{"按分组筛选", "池: Pro 主力池", "代理: 东京住宅 SOCKS5", "分组管理 (2)"} {
		if !nodeContainsText(page.Root, want) {
			t.Fatalf("expected %q rendered on OAuth pool page", want)
		}
	}

	// 3. Export bound account in Sub2API format -> ProxyID resolves live URL into proxies[] + proxy_key!
	_, _ = h.HandleUIEvent(ctx, sdui.UIEvent{PluginID: PluginID, ViewID: "mytoken-provider-oauth:pool", ActionID: "pool_toggle_export"})
	_, _ = h.HandleUIEvent(ctx, sdui.UIEvent{PluginID: PluginID, ViewID: "mytoken-provider-oauth:pool", ActionID: "pool_export_select_all"})
	expResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{PluginID: PluginID, ViewID: "mytoken-provider-oauth:pool", ActionID: "pool_export_download"})
	if err != nil || expResp.Download == nil {
		t.Fatalf("export bound account failed: resp=%+v err=%v", expResp, err)
	}
	var env Sub2APIDataEnvelope
	if err := json.Unmarshal([]byte(expResp.Download.Content), &env); err != nil {
		t.Fatalf("unmarshal exported Sub2API JSON: %v", err)
	}
	if len(env.Proxies) != 1 || env.Proxies[0].Host != "10.24.0.12" || env.Proxies[0].Password != "secret" || env.Accounts[0].ProxyKey == "" {
		t.Fatalf("expected ProxyID resolved into Sub2API proxies[] on export, got %+v", env)
	}

	// 4. Deleting "pro" group safely reassigns its account back to "default"!
	delResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_delete_group:pro",
	})
	if err != nil || delResp.Toast == nil || !strings.Contains(delResp.Toast.Text, "已安全归入默认分组") {
		t.Fatalf("delete group should reassign accounts to default: resp=%+v err=%v", delResp, err)
	}
	after := plug.listPoolAccounts(ctx, nil, "", "")
	if len(after) != 1 || after[0].PoolTag != "default" {
		t.Fatalf("expected account reassigned to default group, got %+v", after)
	}

	// 5. Navigating to Proxies & Transport works via pool_nav_proxies.
	navResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_nav_proxies",
	})
	if err != nil || navResp.NavigateTo != "/proxies" {
		t.Fatalf("expected NavigateTo=/proxies, got resp=%+v err=%v", navResp, err)
	}

	// 6. Verify OIDC picture claim extraction into AvatarURL and MesoCard avatar props.
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claimsRaw, err := json.Marshal(map[string]any{
		"email":   "avatar.user@gmail.com",
		"picture": "https://lh3.googleusercontent.com/a/example-photo",
	})
	if err != nil {
		t.Fatalf("marshal avatar jwt claims: %v", err)
	}
	idTok := hdr + "." + base64.RawURLEncoding.EncodeToString(claimsRaw) + ".sig"
	meta := parseOpenAIJWTMeta(idTok, "")
	if meta.AvatarURL != "https://lh3.googleusercontent.com/a/example-photo" {
		t.Fatalf("expected AvatarURL extracted from id_token picture claim, got %q", meta.AvatarURL)
	}
	card := buildPoolAccountCard(PoolAccount{
		ID:        "acct-avatar",
		Label:     "avatar.user@gmail.com",
		Email:     "avatar.user@gmail.com",
		AccountID: "4de41111222273b0",
		AvatarURL: meta.AvatarURL,
		Enabled:   true,
	}, PoolGroup{Tag: "default", Name: "默认分组"}, nil, time.Now().UTC(), false, false)
	if got, _ := card.Props["avatar_url"].(string); got != meta.AvatarURL {
		t.Fatalf("expected card avatar_url=%q, got %q", meta.AvatarURL, got)
	}
	if got, _ := card.Props["avatar_text"].(string); got != "avatar.user@gmail.com" {
		t.Fatalf("expected card avatar_text=%q, got %q", "avatar.user@gmail.com", got)
	}
}

func TestPoolAccountStatusClassificationAndCardColors(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name       string
		acct       PoolAccount
		wantLabel  string
		wantTone   string
		wantDetail string
		wantAvail  bool
	}{
		{
			name: "healthy probed available",
			acct: PoolAccount{
				ID: "a1", Email: "ok@gmail.com", Enabled: true, Healthy: true,
				AccessToken: "at", RefreshToken: "rt", LastProbedAt: now.Add(-time.Minute),
			},
			wantLabel: "可用", wantTone: "success", wantDetail: "健康可用", wantAvail: true,
		},
		{
			name: "401 refresh error is unavailable even if Healthy was still true",
			acct: PoolAccount{
				ID: "a2", Email: "whusong4u@gmail.com", Enabled: true, Healthy: true,
				AccessToken: "at", RefreshToken: "rt",
				LastError: "provider-oauth: token refresh HTTP 401 unauthorized",
			},
			wantLabel: "不可用", wantTone: "danger", wantDetail: "认证失效", wantAvail: false,
		},
		{
			name: "disabled account has distinct disabled tone",
			acct: PoolAccount{
				ID: "a3", Email: "off@gmail.com", Enabled: false, Healthy: true,
				AccessToken: "at", RefreshToken: "rt",
			},
			wantLabel: "已禁用", wantTone: "disabled", wantDetail: "已停用调度", wantAvail: false,
		},
		{
			name: "cooling down account is unavailable",
			acct: PoolAccount{
				ID: "a4", Email: "cool@gmail.com", Enabled: true, Healthy: false,
				AccessToken: "at", RefreshToken: "rt", CooldownUntil: now.Add(5 * time.Minute),
			},
			wantLabel: "不可用", wantTone: "danger", wantDetail: "冷却中", wantAvail: false,
		},
		{
			name: "near limit quota warning",
			acct: PoolAccount{
				ID: "a5", Email: "warn@gmail.com", Enabled: true, Healthy: true,
				AccessToken: "at", RefreshToken: "rt", PrimaryUsedPct: 93, LastProbedAt: now,
			},
			wantLabel: "额度紧张", wantTone: "warning", wantDetail: "接近上限", wantAvail: true,
		},
	}

	seenTones := map[string]bool{}
	for _, tc := range cases {
		st := classifyPoolAccountStatus(tc.acct, now)
		if st.CardLabel != tc.wantLabel || st.CardTone != tc.wantTone || st.Available != tc.wantAvail {
			t.Fatalf("%s: got %+v, want label=%q tone=%q avail=%v", tc.name, st, tc.wantLabel, tc.wantTone, tc.wantAvail)
		}
		if !strings.Contains(st.DetailLabel, tc.wantDetail) {
			t.Fatalf("%s: expected detail containing %q, got %q", tc.name, tc.wantDetail, st.DetailLabel)
		}
		card := buildPoolAccountCard(tc.acct, PoolGroup{Tag: "default", Name: "默认分组"}, nil, now, false, false)
		if got, _ := card.Props["status_label"].(string); got != tc.wantLabel {
			t.Fatalf("%s: card status_label=%q, want %q", tc.name, got, tc.wantLabel)
		}
		if got, _ := card.Props["status_tone"].(string); got != tc.wantTone {
			t.Fatalf("%s: card status_tone=%q, want %q", tc.name, got, tc.wantTone)
		}
		seenTones[st.CardTone] = true
	}
	for _, tone := range []string{"success", "danger", "disabled", "warning"} {
		if !seenTones[tone] {
			t.Fatalf("expected distinct tone %q covered", tone)
		}
	}

	// Verify status filter chips filter rendered cards accurately on the redesigned 2-column grid.
	plug := NewPlugin()
	plug.nowFn = func() time.Time { return now }
	h := plugintest.NewHarness(t, plug.Handler(), plugintest.WithPermissions("kv.storage"))
	ctx := context.Background()
	for _, tc := range cases[:3] {
		if _, _, err := plug.upsertPoolAccount(ctx, nil, tc.acct); err != nil {
			t.Fatalf("upsert %s: %v", tc.name, err)
		}
	}
	disResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_filter_status:disabled",
	})
	if err != nil || disResp.Root == nil {
		t.Fatalf("filter disabled failed: %v", err)
	}
	if !nodeContainsText(disResp.Root, "off@gmail.com") || nodeContainsText(disResp.Root, "ok@gmail.com") {
		t.Fatalf("expected only disabled account off@gmail.com after status filter")
	}
	unavailResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "mytoken-provider-oauth:pool",
		ActionID: "pool_filter_status:unavailable",
	})
	if err != nil || unavailResp.Root == nil {
		t.Fatalf("filter unavailable failed: %v", err)
	}
	if !nodeContainsText(unavailResp.Root, "whusong4u@gmail.com") || nodeContainsText(unavailResp.Root, "off@gmail.com") {
		t.Fatalf("expected only unavailable account whusong4u@gmail.com after status filter")
	}
}
