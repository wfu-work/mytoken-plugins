package main

import (
	"context"
	"encoding/json"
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

func TestManifestValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var m struct {
		ID        string   `json:"id"`
		Runtime   string   `json:"runtime"`
		Platforms []string `json:"platforms"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || len(m.Platforms) != 4 {
		t.Fatalf("unexpected manifest: %+v", m)
	}
}

func TestOllamaDiscoveryVRAMWarmupUnloadAndStream(t *testing.T) {
	var (
		mu          sync.Mutex
		hotLoaded   = true
		lastKeepAlv any
	)
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models":[{"name":"qwen3:8b","size":5200000000,"details":{"parameter_size":"8B","quantization_level":"Q4_K_M"}},{"name":"deepseek-r1:14b","size":9000000000,"details":{"parameter_size":"14B","quantization_level":"Q4_K_M"}}]}`))
		case "/api/ps":
			mu.Lock()
			hot := hotLoaded
			mu.Unlock()
			if hot {
				_, _ = w.Write([]byte(`{"models":[{"name":"qwen3:8b","size":5200000000,"size_vram":5046586572}]}`))
			} else {
				_, _ = w.Write([]byte(`{"models":[]}`))
			}
		case "/api/generate":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			lastKeepAlv = req["keep_alive"]
			if v, ok := req["keep_alive"].(float64); ok && v == 0 {
				hotLoaded = false
			} else {
				hotLoaded = true
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`{"done":true}`))
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"本地推理\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"你好，来自本地 Ollama\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":6}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ollamaSrv.Close()

	plug := NewLocalLLMPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("provider.adapter", "kv.storage", "net.http_outbound", "ui.slot", "task.cron"),
	)
	ctx := context.Background()

	// 1. Save Ollama endpoint and scan -> detects 2 models, 1 hot in VRAM.
	resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ActionID: "save_endpoints",
		FormValues: map[string]any{
			"ollama_url":   ollamaSrv.URL,
			"lmstudio_url": "",
			"vllm_url":     "",
			"mlx_url":      "",
		},
	})
	if err != nil || resp.Root == nil || resp.Toast == nil || resp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("save_endpoints failed: resp=%+v err=%v", resp, err)
	}

	probeRes, err := h.Probe(ctx, "prov-ollama", map[string]any{
		"platform": PlatformOllama,
		"base_url": ollamaSrv.URL,
	})
	if err != nil || !probeRes.Healthy || len(probeRes.Models) != 2 || !strings.Contains(probeRes.BalanceText, "热加载 1") {
		t.Fatalf("unexpected probe result: %+v err=%v", probeRes, err)
	}

	// 2. Unload model -> frees VRAM (keep_alive=0).
	unloadResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "unload_model",
		FormValues: map[string]any{"target_model": "qwen3:8b"},
	})
	if err != nil || unloadResp.Toast == nil || unloadResp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("unload_model failed: resp=%+v err=%v", unloadResp, err)
	}
	mu.Lock()
	gotKA := lastKeepAlv
	mu.Unlock()
	if gotKA != float64(0) {
		t.Fatalf("expected keep_alive=0 on unload, got %v", gotKA)
	}

	// 3. Stream invocation over local OpenAI-compatible endpoint.
	events, err := h.InvokeStream(ctx, sidecar.ProviderInvokeRequest{
		ProviderID: "prov-ollama",
		Platform:   PlatformOllama,
		BaseURL:    ollamaSrv.URL,
		Request: sidecar.IRRequest{
			Model:  "qwen3:8b",
			Stream: true,
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "hi"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("InvokeStream failed: %v", err)
	}
	var thinking, text string
	for _, ev := range events {
		if ev.Kind == sidecar.EventPartDelta {
			if ev.PartKind == sidecar.PartReasoning {
				thinking += ev.DeltaText
			} else if ev.PartKind == sidecar.PartText {
				text += ev.DeltaText
			}
		}
	}
	if thinking != "本地推理" || text != "你好，来自本地 Ollama" {
		t.Fatalf("unexpected local stream output: thinking=%q text=%q", thinking, text)
	}
}
