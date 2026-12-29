package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

func collectStreamEvents(t *testing.T, fn func(*sidecar.StreamEmitter) error) []sidecar.IREvent {
	t.Helper()
	var buf bytes.Buffer
	srv := sidecar.NewServer(bytes.NewReader(nil), &buf, sidecar.Handler{})
	_ = srv
	// Capture notifications by driving InvokeStream through a tiny JSON-RPC stream emitter via server stdout.
	pr, pw := io.Pipe()
	var events []sidecar.IREvent
	done := make(chan struct{})
	go func() {
		defer close(done)
		dec := json.NewDecoder(pr)
		for {
			var msg struct {
				Method string `json:"method"`
				Params struct {
					Event sidecar.IREvent `json:"event"`
				} `json:"params"`
			}
			if err := dec.Decode(&msg); err != nil {
				return
			}
			if msg.Method == "stream_event" {
				events = append(events, msg.Params.Event)
			}
		}
	}()

	// Invoke via real sidecar Serve with provider.invoke_stream request!
	reqLine, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "provider.invoke_stream",
		"params":  map[string]any{"stream_id": "s1"},
	})
	_ = reqLine
	_ = pw.Close()
	<-done
	return events
}

func runProviderInvoke(t *testing.T, p *EnterpriseCloudPlugin, req sidecar.ProviderInvokeRequest) []sidecar.IREvent {
	t.Helper()
	rpcReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "provider.invoke_stream",
		"params": map[string]any{
			"stream_id": "test-stream-1",
			"request":   req,
		},
	})
	var out bytes.Buffer
	srv := sidecar.NewServer(bytes.NewReader(append(rpcReq, '\n')), &out, p.Handler())
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("sidecar Run: %v", err)
	}
	var events []sidecar.IREvent
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var frame struct {
			Method string `json:"method"`
			Params struct {
				Event sidecar.IREvent `json:"event"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(line), &frame) == nil && frame.Method == "stream_event" {
			events = append(events, frame.Params.Event)
		}
	}
	return events
}

func TestManifestValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var mf struct {
		ID        string   `json:"id"`
		NameZh    string   `json:"name_zh"`
		Platforms []string `json:"platforms"`
	}
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if mf.ID != PluginID || mf.NameZh == "" || len(mf.Platforms) != 2 {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
}

func TestAzureOpenAIDeploymentMappingAndEntraID(t *testing.T) {
	var gotPath, gotQuery, gotAuth string
	azureSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"entra-tok-123","expires_in":3600}`))
			return
		}
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hello Azure\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":4}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer azureSrv.Close()

	p := NewEnterpriseCloudPlugin()
	p.cfg.AzureDeploymentMap["gpt-4o"] = "prod-gpt4o-deploy"

	events := runProviderInvoke(t, p, sidecar.ProviderInvokeRequest{
		ProviderID: "p-az",
		Platform:   "azure_openai",
		BaseURL:    azureSrv.URL,
		Credentials: map[string]any{
			"tenant_id":     "t1",
			"client_id":     "c1",
			"client_secret": "s1",
			"token_url":     azureSrv.URL + "/oauth/token",
		},
		Request: sidecar.IRRequest{
			Model:  "gpt-4o",
			Stream: true,
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "hi"}}},
			},
		},
	})

	if gotPath != "/openai/deployments/prod-gpt4o-deploy/chat/completions" {
		t.Fatalf("unexpected azure path %q", gotPath)
	}
	if !strings.Contains(gotQuery, "api-version=2024-10-21") {
		t.Fatalf("missing api-version in query %q", gotQuery)
	}
	if gotAuth != "Bearer entra-tok-123" {
		t.Fatalf("expected Entra ID Bearer token, got %q", gotAuth)
	}
	var gotText string
	var gotPartEnd bool
	for _, ev := range events {
		if ev.Kind == sidecar.EventPartDelta {
			gotText += ev.DeltaText
		}
		if ev.Kind == sidecar.EventPartEnd && ev.Part != nil && ev.Part.Text == "Hello Azure" {
			gotPartEnd = true
		}
	}
	if gotText != "Hello Azure" || !gotPartEnd {
		t.Fatalf("unexpected Azure IR events: text=%q partEnd=%v events=%+v", gotText, gotPartEnd, events)
	}
}

func TestVertexAIRSA256JWTGeminiAndClaude(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))

	var tokenHits int
	var gotGeminiPath, gotClaudePath string
	var gotAnthropicVer string

	vxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenHits++
			raw, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(raw), "jwt-bearer") {
				http.Error(w, "missing jwt-bearer", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"gcp-access-xyz","expires_in":3600}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer gcp-access-xyz" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if strings.Contains(r.URL.Path, "publishers/google") {
			gotGeminiPath = r.URL.Path
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"candidates":[{"content":{"parts":[{"text":"Hello Vertex Gemini"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5}}` + "\n\n"))
			return
		}
		if strings.Contains(r.URL.Path, "publishers/anthropic") {
			gotClaudePath = r.URL.Path
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotAnthropicVer, _ = body["anthropic_version"].(string)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msg_1","content":[{"type":"text","text":"Hello Vertex Claude"}],"stop_reason":"end_turn","usage":{"input_tokens":14,"output_tokens":6}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer vxSrv.Close()

	saJSON, _ := json.Marshal(map[string]string{
		"type":         "service_account",
		"project_id":   "demo-gcp-proj",
		"client_email": "mytoken@demo-gcp-proj.iam.gserviceaccount.com",
		"private_key":  pemKey,
		"token_uri":    vxSrv.URL + "/token",
	})

	p := NewEnterpriseCloudPlugin()

	// 1. Gemini streaming on Vertex AI
	gmEvents := runProviderInvoke(t, p, sidecar.ProviderInvokeRequest{
		ProviderID: "p-vx",
		Platform:   "vertex_ai",
		BaseURL:    vxSrv.URL,
		Credentials: map[string]any{
			"service_account_json": string(saJSON),
			"location":             "us-central1",
		},
		Request: sidecar.IRRequest{
			Model:  "gemini-2.5-pro",
			Stream: true,
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "ping"}}},
			},
		},
	})
	if !strings.Contains(gotGeminiPath, "/projects/demo-gcp-proj/locations/us-central1/publishers/google/models/gemini-2.5-pro:streamGenerateContent") {
		t.Fatalf("unexpected Vertex Gemini path: %q", gotGeminiPath)
	}
	var gmText string
	for _, ev := range gmEvents {
		if ev.Kind == sidecar.EventPartDelta {
			gmText += ev.DeltaText
		}
	}
	if gmText != "Hello Vertex Gemini" {
		t.Fatalf("unexpected Vertex Gemini text: %q", gmText)
	}

	// 2. Claude non-streaming on Vertex AI (must reuse cached GCP OAuth token!)
	clEvents := runProviderInvoke(t, p, sidecar.ProviderInvokeRequest{
		ProviderID: "p-vx",
		Platform:   "vertex_ai",
		BaseURL:    vxSrv.URL,
		Credentials: map[string]any{
			"service_account_json": string(saJSON),
			"location":             "us-east5",
		},
		Request: sidecar.IRRequest{
			Model:  "claude-sonnet-4-6",
			Stream: false,
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "ping"}}},
			},
		},
	})
	if !strings.Contains(gotClaudePath, "/projects/demo-gcp-proj/locations/us-east5/publishers/anthropic/models/claude-sonnet-4-6:rawPredict") {
		t.Fatalf("unexpected Vertex Claude path: %q", gotClaudePath)
	}
	if gotAnthropicVer != "vertex-2023-10-16" {
		t.Fatalf("expected anthropic_version vertex-2023-10-16, got %q", gotAnthropicVer)
	}
	if tokenHits != 1 {
		t.Fatalf("expected cached GCP OAuth token (1 mint call), got %d", tokenHits)
	}
	var clText string
	for _, ev := range clEvents {
		if ev.Kind == sidecar.EventPartDelta {
			clText += ev.DeltaText
		}
	}
	if clText != "Hello Vertex Claude" {
		t.Fatalf("unexpected Vertex Claude text: %q", clText)
	}
}
