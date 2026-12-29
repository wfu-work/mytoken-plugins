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
		ID          string   `json:"id"`
		Runtime     string   `json:"runtime"`
		Entrypoint  string   `json:"entrypoint"`
		Permissions []string `json:"permissions"`
		Pages       []struct {
			ID      string `json:"id"`
			Route   string `json:"route"`
			TitleZh string `json:"title_zh"`
			TitleEn string `json:"title_en"`
		} `json:"pages"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || m.Entrypoint == "" {
		t.Fatalf("unexpected manifest identity: %+v", m)
	}
	if len(m.Pages) != 1 || m.Pages[0].Route != "chat" || m.Pages[0].TitleZh != "对话调试台" {
		t.Fatalf("unexpected page declaration: %+v", m.Pages)
	}
	hasPerm := map[string]bool{}
	for _, p := range m.Permissions {
		hasPerm[p] = true
	}
	for _, reqPerm := range []string{"kv.storage", "net.http_outbound", "ui.slot"} {
		if !hasPerm[reqPerm] {
			t.Fatalf("manifest missing required permission %q", reqPerm)
		}
	}
}

func TestSingleModelTurnAndConversationHistory(t *testing.T) {
	ctx := context.Background()

	var (
		mu       sync.Mutex
		requests []openAIChatRequest
		authHdrs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req openAIChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, req)
		authHdrs = append(authHdrs, r.Header.Get("Authorization"))
		turnNum := len(requests)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    fmt.Sprintf("chatcmpl-single-%d", turnNum),
			"model": req.Model,
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": fmt.Sprintf("Echo #%d from **%s**: %s", turnNum, req.Model, req.Messages[len(req.Messages)-1].Content),
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     15 * turnNum,
				"completion_tokens": 22,
				"total_tokens":      15*turnNum + 22,
			},
		})
	}))
	defer srv.Close()

	plug := NewPlaygroundPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "net.http_outbound", "ui.slot"),
		plugintest.WithConfig(map[string]any{
			"gateway_base_url": srv.URL,
			"api_key":          "mt_sk_playground_secret",
			"default_model_a":  "claude-sonnet-4-6",
			"default_model_b":  "gpt-5.4",
		}),
	)

	// Initial render verifies Meso SDUI primitives (Segmented, Select, Input, Send/Clear buttons).
	initial, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "page:chat",
		Kind:   "page",
		Route:  "chat",
	})
	if err != nil || initial.Root == nil {
		t.Fatalf("initial RenderUIView failed: resp=%+v err=%v", initial, err)
	}
	seg := findNodeByID(initial.Root, "pg-mode-segmented")
	if seg == nil || seg.Kind != sdui.NodeSegmented {
		t.Fatalf("expected Segmented control, got %+v", seg)
	}
	opts, _ := seg.Props["options"].([]any)
	if len(opts) != 3 || opts[0] != LabelModeSingle || opts[1] != LabelModeArena || opts[2] != LabelModeIR {
		t.Fatalf("unexpected Segmented options: %+v", seg.Props["options"])
	}
	if selA := findNodeByID(initial.Root, "pg-select-model-a"); selA == nil || selA.Kind != sdui.NodeSelect {
		t.Fatalf("expected model A Select picker, got %+v", selA)
	}
	if sendBtn := findNodeByID(initial.Root, "pg-send-btn"); sendBtn == nil || sendBtn.Props["label"] != "发送" {
		t.Fatalf("expected 发送 button, got %+v", sendBtn)
	}
	if clearBtn := findNodeByID(initial.Root, "pg-clear-btn"); clearBtn == nil || clearBtn.Props["label"] != "清空会话" {
		t.Fatalf("expected 清空会话 button, got %+v", clearBtn)
	}

	// Turn 1 in single-model mode.
	resp1, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:chat",
		ActionID:   "send_prompt",
		FormValues: map[string]any{"prompt": "Explain myToken IR"},
	})
	if err != nil || resp1.Root == nil {
		t.Fatalf("send_prompt turn 1 failed: resp=%+v err=%v", resp1, err)
	}
	md1 := findNodeByKind(resp1.Root, sdui.NodeMarkdown)
	if md1 == nil {
		t.Fatal("expected Markdown reply node after turn 1")
	}
	if content, _ := md1.Props["content"].(string); !strings.Contains(content, "Echo #1 from **claude-sonnet-4-6**: Explain myToken IR") {
		t.Fatalf("unexpected reply 1 markdown: %q", content)
	}
	if pill := findNodeContainingText(resp1.Root, sdui.NodeStatusPill, "TTFT "); pill == nil {
		t.Fatal("expected TTFT StatusPill in reply card")
	}
	if pill := findNodeContainingText(resp1.Root, sdui.NodeStatusPill, "Tokens 15+22=37"); pill == nil {
		t.Fatal("expected token count StatusPill in reply card")
	}

	// Turn 2 verifies multi-turn conversation history is sent to /v1/chat/completions.
	resp2, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:chat",
		ActionID:   "send_prompt",
		FormValues: map[string]any{"prompt": "Give a short example"},
	})
	if err != nil || resp2.Root == nil {
		t.Fatalf("send_prompt turn 2 failed: resp=%+v err=%v", resp2, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("expected 2 gateway requests, got %d", len(requests))
	}
	if authHdrs[0] != "Bearer mt_sk_playground_secret" {
		t.Fatalf("expected Bearer auth header, got %q", authHdrs[0])
	}
	if len(requests[1].Messages) != 3 {
		t.Fatalf("expected 3 messages on turn 2 (user, assistant, user), got %d: %+v", len(requests[1].Messages), requests[1].Messages)
	}
	if requests[1].Messages[0].Role != "user" || requests[1].Messages[1].Role != "assistant" || requests[1].Messages[2].Content != "Give a short example" {
		t.Fatalf("unexpected conversation history: %+v", requests[1].Messages)
	}
}

func TestArenaParallelTwoModelCompare(t *testing.T) {
	ctx := context.Background()

	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		bothArrived = make(chan struct{})
		arrivedCnt  atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIChatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)

		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		if arrivedCnt.Add(1) == 2 {
			close(bothArrived)
		}
		select {
		case <-bothArrived:
		case <-time.After(150 * time.Millisecond):
		}
		defer inFlight.Add(-1)

		if req.Model == "gpt-5.4" {
			time.Sleep(15 * time.Millisecond)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "arena-" + req.Model,
			"model": req.Model,
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": fmt.Sprintf("Arena answer by **%s**", req.Model),
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     18,
				"completion_tokens": 30,
				"total_tokens":      48,
			},
		})
	}))
	defer srv.Close()

	plug := NewPlaygroundPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "net.http_outbound", "ui.slot"),
		plugintest.WithConfig(map[string]any{
			"gateway_base_url": srv.URL,
			"default_model_a":  "claude-sonnet-4-6",
			"default_model_b":  "gpt-5.4",
		}),
	)

	// Switch to Arena mode via Segmented index 1.
	swResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:chat",
		ActionID:   "switch_mode",
		FormValues: map[string]any{"playground_mode": 1},
	})
	if err != nil || swResp.Root == nil {
		t.Fatalf("switch_mode to Arena failed: %v", err)
	}
	if selB := findNodeByID(swResp.Root, "pg-select-model-b"); selB == nil {
		t.Fatal("expected model B Select picker in Arena mode")
	}

	// Send Arena prompt and verify parallel execution + SplitPane side-by-side Markdown cards.
	arenaResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:chat",
		ActionID:   "send_prompt",
		FormValues: map[string]any{"prompt": "Compare Go and Rust concurrency"},
	})
	if err != nil || arenaResp.Root == nil {
		t.Fatalf("Arena send_prompt failed: %v", err)
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected 2 parallel upstream calls in Arena mode, max in-flight was %d", maxInFlight.Load())
	}

	split := findNodeByID(arenaResp.Root, "pg-arena-split")
	if split == nil || split.Kind != sdui.NodeSplitPane || len(split.Children) != 2 {
		t.Fatalf("expected SplitPane with 2 children in Arena mode, got %+v", split)
	}
	leftMd := findNodeByKind(&split.Children[0], sdui.NodeMarkdown)
	rightMd := findNodeByKind(&split.Children[1], sdui.NodeMarkdown)
	if leftMd == nil || rightMd == nil {
		t.Fatalf("expected Markdown nodes in both SplitPane sides: left=%+v right=%+v", leftMd, rightMd)
	}
	if txt, _ := leftMd.Props["content"].(string); !strings.Contains(txt, "claude-sonnet-4-6") {
		t.Fatalf("unexpected left Arena markdown: %q", txt)
	}
	if txt, _ := rightMd.Props["content"].(string); !strings.Contains(txt, "gpt-5.4") {
		t.Fatalf("unexpected right Arena markdown: %q", txt)
	}
	if findNodeContainingText(&split.Children[0], sdui.NodeStatusPill, "Tokens 18+30=48") == nil {
		t.Fatal("missing token StatusPill on Arena left card")
	}
	if findNodeContainingText(&split.Children[1], sdui.NodeStatusPill, "Tokens 18+30=48") == nil {
		t.Fatal("missing token StatusPill on Arena right card")
	}

	// Switch to IR Inspector view and verify raw request/response & canonical IR CodeEditors for both A and B.
	irResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:chat",
		ActionID:   "switch_mode",
		FormValues: map[string]any{"playground_mode_label": LabelModeIR},
	})
	if err != nil || irResp.Root == nil {
		t.Fatalf("switch_mode to IR failed: %v", err)
	}

	for _, id := range []string{
		"pg-ir-request-editor",
		"pg-wire-request-editor",
		"pg-wire-response-editor",
		"pg-ir-events-editor",
		"pg-wire-request-b-editor",
		"pg-wire-response-b-editor",
	} {
		ed := findNodeByID(irResp.Root, id)
		if ed == nil || ed.Kind != sdui.NodeCodeEditor {
			t.Fatalf("expected CodeEditor %q in IR inspector view, got %+v", id, ed)
		}
		val, _ := ed.Props["value"].(string)
		if !json.Valid([]byte(val)) {
			t.Fatalf("expected valid JSON in %q, got:\n%s", id, val)
		}
	}

	irReqEd := findNodeByID(irResp.Root, "pg-ir-request-editor")
	if v, _ := irReqEd.Props["value"].(string); !strings.Contains(v, `"origin": "openai_chat"`) || !strings.Contains(v, "Compare Go and Rust concurrency") {
		t.Fatalf("unexpected canonical IRRequest JSON:\n%s", v)
	}
	irEvEd := findNodeByID(irResp.Root, "pg-ir-events-editor")
	if v, _ := irEvEd.Props["value"].(string); !strings.Contains(v, `"response_start"`) || !strings.Contains(v, `"response_end"`) {
		t.Fatalf("unexpected canonical IREvent frames JSON:\n%s", v)
	}
}

func TestKVSessionPersistenceAndClear(t *testing.T) {
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIChatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-kv",
			"model": req.Model,
			"choices": []map[string]any{
				{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "Persisted reply"},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 7, "total_tokens": 12},
		})
	}))
	defer srv.Close()

	plug := NewPlaygroundPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "net.http_outbound", "ui.slot"),
		plugintest.WithConfig(map[string]any{"gateway_base_url": srv.URL}),
	)

	// Select custom models and send a prompt.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:chat",
		ActionID: "select_models",
		FormValues: map[string]any{
			"model_a": "gemini-2.5-pro",
			"model_b": "deepseek-reasoner",
		},
	}); err != nil {
		t.Fatalf("select_models failed: %v", err)
	}

	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:chat",
		ActionID:   "send_prompt",
		FormValues: map[string]any{"prompt": "Persist this turn"},
	}); err != nil {
		t.Fatalf("send_prompt failed: %v", err)
	}

	// Simulate in-memory cache wipe (as if sidecar restarted) and force KV hydration on RenderView.
	plug.mu.Lock()
	plug.state = defaultSessionState()
	plug.loaded = false
	plug.mu.Unlock()

	rehydrated, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "page:chat",
		Kind:   "page",
		Route:  "chat",
	})
	if err != nil || rehydrated.Root == nil {
		t.Fatalf("rehydrated RenderUIView failed: %v", err)
	}
	selA := findNodeByID(rehydrated.Root, "pg-select-model-a")
	if selA == nil || selA.Props["selected"] != "gemini-2.5-pro" {
		t.Fatalf("expected persisted model_a=gemini-2.5-pro after KV reload, got %+v", selA)
	}
	if pill := findNodeByID(rehydrated.Root, "pg-turn-count-pill"); pill == nil || pill.Props["label"] != "1 轮会话" {
		t.Fatalf("expected 1 persisted turn after KV reload, got %+v", pill)
	}
	if md := findNodeByKind(rehydrated.Root, sdui.NodeMarkdown); md == nil || md.Props["content"] != "Persisted reply" {
		t.Fatalf("expected persisted reply markdown after KV reload, got %+v", md)
	}

	// Clear session and verify persisted cleared state survives another cache wipe.
	cleared, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:chat",
		ActionID: "clear_session",
	})
	if err != nil || cleared.Root == nil {
		t.Fatalf("clear_session failed: %v", err)
	}
	if findNodeByID(cleared.Root, "pg-single-empty-card") == nil {
		t.Fatal("expected empty state card after clear_session")
	}

	plug.mu.Lock()
	plug.state = defaultSessionState()
	plug.loaded = false
	plug.mu.Unlock()

	afterClearReload, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "page:chat",
		Kind:   "page",
		Route:  "chat",
	})
	if err != nil || afterClearReload.Root == nil {
		t.Fatalf("reload after clear failed: %v", err)
	}
	if pill := findNodeByID(afterClearReload.Root, "pg-turn-count-pill"); pill == nil || pill.Props["label"] != "0 轮会话" {
		t.Fatalf("expected 0 turns persisted after clear_session, got %+v", pill)
	}
	// Model selection should remain preserved even after clearing chat history.
	if selA2 := findNodeByID(afterClearReload.Root, "pg-select-model-a"); selA2 == nil || selA2.Props["selected"] != "gemini-2.5-pro" {
		t.Fatalf("expected selected model preserved after clear_session, got %+v", selA2)
	}
}

func TestSSEResponseAndUpstreamErrors(t *testing.T) {
	ctx := context.Background()

	var failNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNext.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"sse-1\",\"model\":\"claude-sonnet-4-6\",\"choices\":[{\"delta\":{\"content\":\"Hello \"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"sse-1\",\"model\":\"claude-sonnet-4-6\",\"choices\":[{\"delta\":{\"content\":\"Stream!\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":3,\"total_tokens\":7}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	plug := NewPlaygroundPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "net.http_outbound", "ui.slot"),
		plugintest.WithConfig(map[string]any{"gateway_base_url": srv.URL}),
	)

	sseResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:chat",
		ActionID:   "send_prompt",
		FormValues: map[string]any{"prompt": "stream test"},
	})
	if err != nil || sseResp.Root == nil {
		t.Fatalf("SSE send_prompt failed: %v", err)
	}
	if md := findNodeByKind(sseResp.Root, sdui.NodeMarkdown); md == nil || md.Props["content"] != "Hello Stream!" {
		t.Fatalf("expected assembled SSE content 'Hello Stream!', got %+v", md)
	}

	failNext.Store(true)
	errResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:chat",
		ActionID:   "send_prompt",
		FormValues: map[string]any{"prompt": "trigger 429"},
	})
	if err != nil || errResp.Root == nil {
		t.Fatalf("expected graceful SDUI error card on HTTP 429, got err=%v", err)
	}
	if errResp.Toast == nil || errResp.Toast.Tone != sdui.ToneDanger {
		t.Fatalf("expected Danger toast on HTTP 429, got %+v", errResp.Toast)
	}
	if pill := findNodeContainingText(errResp.Root, sdui.NodeStatusPill, "错误"); pill == nil || pill.Tone != sdui.ToneDanger {
		t.Fatalf("expected Danger status pill on failed turn, got %+v", pill)
	}
}

func TestDynamicModelsFetchByAPIKeyAndSwap(t *testing.T) {
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer mt_sk_key_alpha":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "gpt-6-astra", "object": "model"},
					{"id": "gemini-4-neon-high", "object": "model"},
					{"id": "claude-opus-5-5-high", "object": "model"},
				},
			})
		case "Bearer mt_sk_key_beta":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "deepseek-v4", "object": "model"},
				},
			})
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"message": "invalid api key"},
			})
		}
	}))
	defer srv.Close()

	plug := NewPlaygroundPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "net.http_outbound", "ui.slot"),
		plugintest.WithConfig(map[string]any{
			"gateway_base_url": srv.URL,
		}),
	)

	// 1. save_config with key_alpha fetches live models and replaces hardcoded defaults.
	saveResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:chat",
		ActionID: "save_config",
		FormValues: map[string]any{
			"gateway_base_url": srv.URL + "/v1",
			"api_key":          "mt_sk_key_alpha",
		},
	})
	if err != nil || saveResp.Root == nil {
		t.Fatalf("save_config failed: resp=%+v err=%v", saveResp, err)
	}
	if saveResp.Toast == nil || saveResp.Toast.Tone != sdui.ToneSuccess || !strings.Contains(saveResp.Toast.Text, "3 个可用模型") {
		t.Fatalf("expected success toast with 3 live models, got %+v", saveResp.Toast)
	}
	selA := findNodeByID(saveResp.Root, "pg-select-model-a")
	if selA == nil {
		t.Fatal("missing pg-select-model-a")
	}
	optsA, _ := selA.Props["options"].([]any)
	if len(optsA) != 3 || optsA[0] != "claude-opus-5-5-high" || optsA[1] != "gemini-4-neon-high" || optsA[2] != "gpt-6-astra" {
		t.Fatalf("expected sorted live models from key_alpha, got %#v", selA.Props["options"])
	}
	if selA.Props["value"] != "claude-opus-5-5-high" {
		t.Fatalf("expected model_a auto-selected from live list, got %#v", selA.Props["value"])
	}

	// 2. Swap models in Arena mode swaps ModelA and ModelB.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:chat",
		ActionID:   "switch_mode",
		FormValues: map[string]any{"playground_mode": 1},
	}); err != nil {
		t.Fatalf("switch_mode arena: %v", err)
	}
	swapResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:chat",
		ActionID: "swap_models",
	})
	if err != nil || swapResp.Root == nil {
		t.Fatalf("swap_models failed: %v", err)
	}
	if gotA := findNodeByID(swapResp.Root, "pg-select-model-a").Props["value"]; gotA != "gemini-4-neon-high" {
		t.Fatalf("expected model_a swapped to gemini-4-neon-high, got %#v", gotA)
	}

	// 3. refresh_models with key_beta replaces list with key_beta's model set.
	betaResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:chat",
		ActionID: "refresh_models",
		FormValues: map[string]any{
			"api_key": "mt_sk_key_beta",
		},
	})
	if err != nil || betaResp.Root == nil {
		t.Fatalf("refresh_models beta failed: %v", err)
	}
	selBeta := findNodeByID(betaResp.Root, "pg-select-model-a")
	optsBeta, _ := selBeta.Props["options"].([]any)
	if len(optsBeta) != 1 || optsBeta[0] != "deepseek-v4" || selBeta.Props["value"] != "deepseek-v4" {
		t.Fatalf("expected live key_beta model deepseek-v4, got opts=%#v val=%#v", optsBeta, selBeta.Props["value"])
	}

	// 4. Invalid key returns clear error toast and status pill.
	badResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:chat",
		ActionID: "refresh_models",
		FormValues: map[string]any{
			"api_key": "mt_sk_invalid",
		},
	})
	if err != nil || badResp.Root == nil {
		t.Fatalf("refresh_models invalid failed: %v", err)
	}
	if badResp.Toast == nil || badResp.Toast.Tone != sdui.ToneDanger || !strings.Contains(badResp.Toast.Text, "HTTP 401") {
		t.Fatalf("expected HTTP 401 danger toast, got %+v", badResp.Toast)
	}
	if pill := findNodeByID(badResp.Root, "pg-models-status-pill"); pill == nil || pill.Tone != sdui.ToneDanger {
		t.Fatalf("expected danger status pill on sync error, got %+v", pill)
	}
}

func TestAsyncStreamingSendAndLiveUIDeltas(t *testing.T) {
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`data: {"id":"sse-live-1","model":"claude-opus-5-5-high","choices":[{"delta":{"content":"你好，"}}]}`,
			`data: {"id":"sse-live-1","model":"claude-opus-5-5-high","choices":[{"delta":{"content":"我是实时流式回复！"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":12,"total_tokens":20}}`,
			`data: [DONE]`,
		}
		for i, ch := range chunks {
			if i == 0 {
				time.Sleep(110 * time.Millisecond)
			} else {
				time.Sleep(110 * time.Millisecond)
			}
			_, _ = fmt.Fprintf(w, "%s\n\n", ch)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	plug := NewPlaygroundPlugin().WithAsyncStreaming(true)
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "net.http_outbound", "ui.slot"),
		plugintest.WithConfig(map[string]any{
			"gateway_base_url": srv.URL,
			"default_model_a":  "claude-opus-5-5-high",
		}),
	)

	start := time.Now()
	resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:chat",
		ActionID:   "send_prompt",
		FormValues: map[string]any{"prompt": "你是谁？"},
	})
	elapsed := time.Since(start)
	if err != nil || resp.Root == nil {
		t.Fatalf("async send_prompt failed: resp=%+v err=%v", resp, err)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("expected instant optimistic response (<100ms), took %v", elapsed)
	}
	if findNodeContainingText(resp.Root, sdui.NodeStatusPill, "生成中...") == nil {
		t.Fatal("expected immediate 生成中... pill in optimistic reply card")
	}
	if findNodeByID(resp.Root, "pg-stop-btn") == nil {
		t.Fatal("expected 停止生成 button while streaming")
	}

	// Wait for background SSE streaming goroutine to finish and push live ui_deltas.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && plug.isGenerating() {
		time.Sleep(15 * time.Millisecond)
	}
	if plug.isGenerating() {
		t.Fatal("background streaming generation did not finish within timeout")
	}

	deltas := h.UIDeltas()
	if len(deltas) < 3 {
		t.Fatalf("expected live streaming + completion ui_delta notifications, got %d", len(deltas))
	}
	foundFinalContent := false
	foundRestoredSend := false
	for _, d := range deltas {
		if d.TargetNodeID == "pg-live-region" && d.Node != nil {
			if md := findNodeByKind(d.Node, sdui.NodeMarkdown); md != nil {
				if txt, _ := md.Props["content"].(string); strings.Contains(txt, "我是实时流式回复！") && !strings.Contains(txt, "▌") {
					foundFinalContent = true
				}
			}
		}
		if d.TargetNodeID == "pg-composer-actions" && d.Node != nil {
			if findNodeByID(d.Node, "pg-send-btn") != nil {
				foundRestoredSend = true
			}
		}
	}
	if !foundFinalContent {
		t.Fatal("expected final streamed markdown content pushed via pg-live-region ui_delta")
	}
	if !foundRestoredSend {
		t.Fatal("expected pg-send-btn restored via pg-composer-actions ui_delta upon completion")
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

func findNodeByKind(n *sdui.UINode, kind sdui.NodeKind) *sdui.UINode {
	if n == nil {
		return nil
	}
	if n.Kind == kind {
		return n
	}
	for i := range n.Children {
		if found := findNodeByKind(&n.Children[i], kind); found != nil {
			return found
		}
	}
	return nil
}

func findNodeContainingText(n *sdui.UINode, kind sdui.NodeKind, substr string) *sdui.UINode {
	if n == nil {
		return nil
	}
	if n.Kind == kind {
		for _, k := range []string{"label", "text", "content", "value"} {
			if s, ok := n.Props[k].(string); ok && strings.Contains(s, substr) {
				return n
			}
		}
	}
	for i := range n.Children {
		if found := findNodeContainingText(&n.Children[i], kind, substr); found != nil {
			return found
		}
	}
	return nil
}

func TestPlaygroundV04BoundedScrollTopClearRetryUndoStatelessAndExport(t *testing.T) {
	var seenMsgCounts []int
	var seenMaxTokens []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages  []map[string]any `json:"messages"`
			MaxTokens int              `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		seenMsgCounts = append(seenMsgCounts, len(req.Messages))
		seenMaxTokens = append(seenMaxTokens, req.MaxTokens)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","model":"gpt-5.4","choices":[{"index":0,"message":{"role":"assistant","content":"Final Answer","reasoning_content":"Deep hidden thoughts"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	defer srv.Close()

	p := NewPlaygroundPlugin()
	p.loaded = true
	p.state.GatewayBaseURL = srv.URL
	p.state.StreamEnabled = false
	p.state.MaxTokens = 512
	p.apiKey = "mt_sk_secret_value"

	ctx := context.Background()

	// 1. Send 2 turns and verify bounded NodeScroll + NewestFirst + top-bar Clear button.
	_, err := p.HandleEvent(ctx, sdui.UIEvent{ActionID: "send_prompt", FormValues: map[string]any{"prompt": "First question"}})
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	resp2, err := p.HandleEvent(ctx, sdui.UIEvent{ActionID: "send_prompt", FormValues: map[string]any{"prompt": "Second question"}})
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	hdr := findNodeByID(resp2.Root, "pg-header-row")
	if hdr == nil || findNodeByID(hdr, "pg-clear-btn") == nil {
		t.Fatal("expected pg-clear-btn prominently inside top pg-header-row")
	}
	hist := findNodeByID(resp2.Root, "pg-single-history")
	if hist == nil || hist.Kind != sdui.NodeScroll {
		t.Fatalf("expected pg-single-history to be NodeScroll, got %+v", hist)
	}
	if len(hist.Children) != 2 || hist.Children[0].Props["title"] != "回合 #2" {
		t.Fatalf("expected newest turn (#2) first when NewestFirst=true, got %+v", hist.Children[0].Props["title"])
	}
	if seenMaxTokens[0] != 512 {
		t.Fatalf("expected max_tokens=512 forwarded, got %v", seenMaxTokens)
	}
	if seenMsgCounts[0] != 1 || seenMsgCounts[1] != 3 {
		t.Fatalf("expected stateful message counts [1, 3], got %v", seenMsgCounts)
	}

	// 2. Toggle sort order -> chronological (#1 first).
	respChrono, _ := p.HandleEvent(ctx, sdui.UIEvent{ActionID: "toggle_sort_order"})
	histChrono := findNodeByID(respChrono.Root, "pg-single-history")
	if histChrono.Children[0].Props["title"] != "回合 #1" {
		t.Fatalf("expected chronological turn (#1) first after toggle, got %+v", histChrono.Children[0].Props["title"])
	}

	// 3. Toggle reasoning hidden -> reasoning block must be folded.
	respFold, _ := p.HandleEvent(ctx, sdui.UIEvent{ActionID: "toggle_reasoning"})
	if findNodeContainingText(respFold.Root, sdui.NodeMarkdown, "Deep hidden thoughts") != nil {
		t.Fatal("expected reasoning text hidden when HideReasoning=true")
	}
	if findNodeContainingText(respFold.Root, sdui.NodeStatusPill, "思考已折叠") == nil {
		t.Fatal("expected folded reasoning status pill")
	}

	// 4. Stateless mode sends only current prompt (1 message instead of 5).
	_, _ = p.HandleEvent(ctx, sdui.UIEvent{ActionID: "toggle_stateless"})
	_, _ = p.HandleEvent(ctx, sdui.UIEvent{ActionID: "send_prompt", FormValues: map[string]any{"prompt": "Stateless probe"}})
	if seenMsgCounts[len(seenMsgCounts)-1] != 1 {
		t.Fatalf("expected stateless request to send 1 message, got %v", seenMsgCounts)
	}

	// 5. Retry last turn keeps turn count at 3 and re-sends "Stateless probe".
	_, _ = p.HandleEvent(ctx, sdui.UIEvent{ActionID: "retry_last_turn"})
	if len(p.state.Turns) != 3 || p.state.Turns[2].Prompt != "Stateless probe" {
		t.Fatalf("unexpected turns after retry: len=%d", len(p.state.Turns))
	}

	// 6. Undo last turn drops turn count from 3 to 2.
	_, _ = p.HandleEvent(ctx, sdui.UIEvent{ActionID: "undo_last_turn"})
	if len(p.state.Turns) != 2 {
		t.Fatalf("expected 2 turns after undo, got %d", len(p.state.Turns))
	}

	// 7. Export cURL & Markdown render copyable editor drawer without leaking API key.
	respCurl, _ := p.HandleEvent(ctx, sdui.UIEvent{ActionID: "export_curl"})
	drawer := findNodeByID(respCurl.Root, "pg-export-drawer")
	ed := findNodeByKind(drawer, sdui.NodeCodeEditor)
	if ed == nil || !strings.Contains(asString(ed.Props["code"]), "$MYTOKEN_API_KEY") || strings.Contains(asString(ed.Props["code"]), "mt_sk_secret_value") {
		t.Fatalf("unexpected cURL export editor: %+v", ed)
	}
	respMD, _ := p.HandleEvent(ctx, sdui.UIEvent{ActionID: "export_markdown"})
	mdDrawer := findNodeByID(respMD.Root, "pg-export-drawer")
	mdEd := findNodeByKind(mdDrawer, sdui.NodeCodeEditor)
	if mdEd == nil || !strings.Contains(asString(mdEd.Props["code"]), "First question") {
		t.Fatalf("unexpected Markdown export editor: %+v", mdEd)
	}
}
