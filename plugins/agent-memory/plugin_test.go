package main

import (
	"context"
	"encoding/json"
	"net/http"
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

func TestAutoExtractCrossClientInjectionAndMCPServer(t *testing.T) {
	ctx := context.Background()
	p := NewAgentMemoryPlugin()
	p.loaded = true

	// 1. Add a pinned coding preference via MCP tools/call (memory_add).
	addRPC, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "memory_add",
			"arguments": map[string]any{
				"scope":   "project",
				"content": "myToken uses Go 1.27 with CGO_ENABLED=0 and MyGo Meso UI.",
				"tags":    []string{"go", "mytoken"},
				"pinned":  true,
			},
		},
	})
	resp, err := p.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodPost, Path: "/mcp", Body: addRPC})
	if err != nil || resp.Status != http.StatusOK || !strings.Contains(string(resp.Body), "mem_") {
		t.Fatalf("MCP memory_add failed: status=%d body=%s err=%v", resp.Status, string(resp.Body), err)
	}

	// 2. Gateway HookOnRequest auto-extracts an explicit user preference AND injects relevant memories!
	req := &sidecar.IRRequest{
		Model: "claude-sonnet-4-6",
		Messages: []sidecar.IRMessage{
			{
				Role: "user",
				Parts: []sidecar.IRPart{{
					Kind: sidecar.PartText,
					Text: "记住：代码评审和注释统一使用简体中文。\n请帮我检查 myToken 的 Go 编译配置。",
				}},
			},
		},
	}
	dec, err := p.Evaluate(ctx, sidecar.HookOnRequest, req, map[string]any{"request_id": "r1"})
	if err != nil || !dec.Allow || dec.MutatedReq == nil {
		t.Fatalf("expected mutated request with injected memory, got dec=%+v err=%v", dec, err)
	}
	if len(dec.MutatedReq.System) == 0 || !strings.Contains(dec.MutatedReq.System[0].Text, memoryMarkerStart) || !strings.Contains(dec.MutatedReq.System[0].Text, "CGO_ENABLED=0") {
		t.Fatalf("expected injected memory block in System, got %+v", dec.MutatedReq.System)
	}
	if dec.Meta["memory_extracted"] != 1 {
		t.Fatalf("expected 1 auto-extracted memory, got meta=%+v", dec.Meta)
	}

	// 3. MCP memory_search retrieves the auto-extracted preference across clients.
	searchRPC, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "memory_search",
			"arguments": map[string]any{"query": "简体中文 代码评审", "top_k": 3},
		},
	})
	sResp, err := p.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodPost, Path: "/mcp", Body: searchRPC})
	if err != nil || !strings.Contains(string(sResp.Body), "简体中文") {
		t.Fatalf("MCP memory_search did not return auto-extracted preference: %s", string(sResp.Body))
	}
}
