package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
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
		Platforms    []string `json:"platforms"`
		AllowedHosts []string `json:"allowed_hosts"`
		ConfigSchema []struct {
			Key        string `json:"key"`
			DefaultVal any    `json:"default_val"`
		} `json:"config_schema"`
		Slots []struct {
			SlotID  string `json:"slot_id"`
			TitleZh string `json:"title_zh"`
			TitleEn string `json:"title_en"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || m.Entrypoint != "provider-bedrock" || m.Version == "" {
		t.Fatalf("unexpected manifest identity: %+v", m)
	}
	if len(m.Platforms) != 1 || m.Platforms[0] != "bedrock" {
		t.Fatalf("unexpected platforms: %+v", m.Platforms)
	}
	if len(m.AllowedHosts) != 1 || m.AllowedHosts[0] != "*.amazonaws.com" {
		t.Fatalf("unexpected allowed_hosts: %+v", m.AllowedHosts)
	}
	wantPerms := map[string]bool{
		"provider.adapter":  false,
		"net.http_outbound": false,
		"kv.storage":        false,
		"ui.slot":           false,
	}
	for _, p := range m.Permissions {
		if _, ok := wantPerms[p]; ok {
			wantPerms[p] = true
		}
	}
	for p, ok := range wantPerms {
		if !ok {
			t.Fatalf("manifest missing permission %q", p)
		}
	}
	if len(m.ConfigSchema) != 2 || m.ConfigSchema[0].Key != "default_region" || m.ConfigSchema[0].DefaultVal != "us-east-1" {
		t.Fatalf("unexpected config_schema: %+v", m.ConfigSchema)
	}
	if len(m.Slots) != 1 || m.Slots[0].SlotID != string(sdui.SlotProvidersDetailTabs) {
		t.Fatalf("unexpected slots: %+v", m.Slots)
	}
}

func TestSigV4SignerAWSVectorAndBedrockFewTwiceSTS(t *testing.T) {
	// 1. Official AWS SigV4 GET Object test vector (S3, Few=false, Twice=false).
	s3Req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatalf("new s3 request: %v", err)
	}
	s3Req.Header.Set("Range", "bytes=0-9")
	s3Signer := SigV4Signer{
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		Region:          "us-east-1",
		Service:         "s3",
		Few:             false,
		Twice:           false,
	}
	vecTime := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	if err := s3Signer.Sign(s3Req, emptySHA256Hex, vecTime); err != nil {
		t.Fatalf("s3 Sign: %v", err)
	}
	wantAuth := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := s3Req.Header.Get("Authorization"); got != wantAuth {
		t.Fatalf("AWS vector mismatch:\n got: %s\nwant: %s", got, wantAuth)
	}

	// 2. Bedrock Twice=true path double-encoding for ':' in model IDs and '/' in ARNs.
	modelURL, err := buildBedrockModelURL("https://bedrock-runtime.us-east-1.amazonaws.com", "anthropic.claude-3-5-sonnet-20241022-v2:0", "converse-stream")
	if err != nil {
		t.Fatalf("buildBedrockModelURL: %v", err)
	}
	if got := canonicalSigV4URI(modelURL, true); got != "/model/anthropic.claude-3-5-sonnet-20241022-v2%253A0/converse-stream" {
		t.Fatalf("canonicalSigV4URI(Twice=true) = %q", got)
	}
	arnURL, err := buildBedrockModelURL("https://bedrock-runtime.us-east-1.amazonaws.com", "arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude", "converse")
	if err != nil {
		t.Fatalf("buildBedrockModelURL ARN: %v", err)
	}
	if got := canonicalSigV4URI(arnURL, true); !strings.Contains(got, "%253A") || !strings.Contains(got, "%252F") {
		t.Fatalf("expected double-encoded colon and slash in ARN URI, got %q", got)
	}

	// 3. Few=true + STS SessionToken ignores non-AWS headers and signs only host + x-amz-*.
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"messages":[{"role":"user","content":[{"text":"ping"}]}]}`)
	payloadHash := SHA256Hex(body)
	signer := SigV4Signer{
		AccessKeyID:     "AKIAEXAMPLEKEY",
		SecretAccessKey: "test-secret-access-key",
		SessionToken:    "IQoJb3JpZ2luX2VjE-sts-token",
		Region:          "us-east-1",
		Service:         PlatformBedrock,
		Few:             true,
		Twice:           true,
	}
	req1, _ := http.NewRequest(http.MethodPost, modelURL.String(), bytes.NewReader(body))
	req1.URL.Path, req1.URL.RawPath = modelURL.Path, modelURL.RawPath
	req1.Header.Set("User-Agent", "agent-1")
	req2, _ := http.NewRequest(http.MethodPost, modelURL.String(), bytes.NewReader(body))
	req2.URL.Path, req2.URL.RawPath = modelURL.Path, modelURL.RawPath
	req2.Header.Set("User-Agent", "agent-2-mutated")

	if err := signer.Sign(req1, payloadHash, now); err != nil {
		t.Fatalf("bedrock Sign req1: %v", err)
	}
	if err := signer.Sign(req2, payloadHash, now); err != nil {
		t.Fatalf("bedrock Sign req2: %v", err)
	}
	if req1.Header.Get("X-Amz-Date") != "20261212T120000Z" {
		t.Fatalf("unexpected X-Amz-Date: %q", req1.Header.Get("X-Amz-Date"))
	}
	if req1.Header.Get("X-Amz-Security-Token") != signer.SessionToken {
		t.Fatalf("unexpected X-Amz-Security-Token: %q", req1.Header.Get("X-Amz-Security-Token"))
	}
	auth1 := req1.Header.Get("Authorization")
	if !strings.Contains(auth1, "SignedHeaders=host;x-amz-date;x-amz-security-token,") {
		t.Fatalf("unexpected SignedHeaders for Few=true: %s", auth1)
	}
	if auth1 != req2.Header.Get("Authorization") {
		t.Fatalf("Few=true signature must ignore User-Agent mutation:\n1: %s\n2: %s", auth1, req2.Header.Get("Authorization"))
	}
}

func TestInvokeStreamConverseEventStreamTextReasoningToolsAndUsage(t *testing.T) {
	var (
		mu             sync.Mutex
		capturedURI    string
		capturedAuth   string
		capturedDate   string
		capturedToken  string
		capturedBody   map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		capturedURI = r.RequestURI
		capturedAuth = r.Header.Get("Authorization")
		capturedDate = r.Header.Get("X-Amz-Date")
		capturedToken = r.Header.Get("X-Amz-Security-Token")
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		frames := [][]byte{
			encodeEventStreamFrame(map[string]string{":message-type": "event", ":event-type": "messageStart"}, []byte(`{"role":"assistant"}`)),
			encodeEventStreamFrame(map[string]string{":message-type": "event", ":event-type": "contentBlockDelta"}, []byte(`{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"Checking weather tool..."}}}`)),
			encodeEventStreamFrame(map[string]string{":message-type": "event", ":event-type": "contentBlockStop"}, []byte(`{"contentBlockIndex":0}`)),
			encodeEventStreamFrame(map[string]string{":message-type": "event", ":event-type": "contentBlockDelta"}, []byte(`{"contentBlockIndex":1,"delta":{"text":"Let me look "}}`)),
			encodeEventStreamFrame(map[string]string{":message-type": "event", ":event-type": "contentBlockDelta"}, []byte(`{"contentBlockIndex":1,"delta":{"text":"that up."}}`)),
			encodeEventStreamFrame(map[string]string{":message-type": "event", ":event-type": "contentBlockStop"}, []byte(`{"contentBlockIndex":1}`)),
			encodeEventStreamFrame(map[string]string{":message-type": "event", ":event-type": "contentBlockStart"}, []byte(`{"contentBlockIndex":2,"start":{"toolUse":{"toolUseId":"tooluse_abc123","name":"get_weather"}}}`)),
			encodeEventStreamFrame(map[string]string{":message-type": "event", ":event-type": "contentBlockDelta"}, []byte(`{"contentBlockIndex":2,"delta":{"toolUse":{"input":"{\"city\":"}}}`)),
			encodeEventStreamFrame(map[string]string{":message-type": "event", ":event-type": "contentBlockDelta"}, []byte(`{"contentBlockIndex":2,"delta":{"toolUse":{"input":"\"Tokyo\"}"}}}`)),
			encodeEventStreamFrame(map[string]string{":message-type": "event", ":event-type": "contentBlockStop"}, []byte(`{"contentBlockIndex":2}`)),
			encodeEventStreamFrame(map[string]string{":message-type": "event", ":event-type": "messageStop"}, []byte(`{"stopReason":"tool_use"}`)),
			encodeEventStreamFrame(map[string]string{":message-type": "event", ":event-type": "metadata"}, []byte(`{"usage":{"inputTokens":120,"outputTokens":45,"cacheReadInputTokens":30,"cacheWriteInputTokens":15}}`)),
		}
		for _, f := range frames {
			_, _ = w.Write(f)
		}
	}))
	defer srv.Close()

	h := plugintest.NewHarness(t, NewPlugin().Handler(), plugintest.WithPermissions("kv.storage"))
	events, err := h.InvokeStream(context.Background(), sidecar.ProviderInvokeRequest{
		ProviderID: "prov-bedrock-sts",
		Platform:   PlatformBedrock,
		BaseURL:    srv.URL,
		Credentials: map[string]any{
			"aws_access_key_id":     "ASIAEXAMPLEKEY",
			"aws_secret_access_key": "super-secret-bedrock-key",
			"aws_session_token":     "FwoGZXIvYXdzE-temp-sts",
			"aws_region":            "us-west-2",
		},
		Request: sidecar.IRRequest{
			Origin: "openai_chat_completions",
			Model:  "anthropic.claude-3-5-sonnet-20241022-v2:0",
			Stream: true,
			System: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "You are a helpful assistant."}},
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "What is the weather in Tokyo?"}}},
			},
			Sampling: json.RawMessage(`{"max_tokens":512,"temperature":0.2}`),
			Tools: json.RawMessage(`[{"type":"function","function":{"name":"get_weather","description":"Get weather by city","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]`),
		},
	})
	if err != nil {
		t.Fatalf("InvokeStream failed: %v", err)
	}

	// Verify signed HTTP headers and Converse wire payload.
	mu.Lock()
	defer mu.Unlock()
	if !strings.HasPrefix(capturedAuth, "AWS4-HMAC-SHA256 Credential=ASIAEXAMPLEKEY/") ||
		!strings.Contains(capturedAuth, "/us-west-2/bedrock/aws4_request, SignedHeaders=host;x-amz-date;x-amz-security-token, Signature=") {
		t.Fatalf("unexpected Authorization header: %q", capturedAuth)
	}
	if len(capturedDate) != 16 || !strings.HasSuffix(capturedDate, "Z") {
		t.Fatalf("unexpected X-Amz-Date: %q", capturedDate)
	}
	if capturedToken != "FwoGZXIvYXdzE-temp-sts" {
		t.Fatalf("unexpected X-Amz-Security-Token: %q", capturedToken)
	}
	if capturedURI != "/model/anthropic.claude-3-5-sonnet-20241022-v2%3A0/converse-stream" {
		t.Fatalf("unexpected request URI: %q", capturedURI)
	}
	if _, ok := capturedBody["toolConfig"]; !ok {
		t.Fatalf("expected toolConfig in Converse request body: %+v", capturedBody)
	}
	if _, ok := capturedBody["system"]; !ok {
		t.Fatalf("expected system in Converse request body: %+v", capturedBody)
	}

	// Verify emitted canonical IREvents.
	var (
		gotStart     bool
		gotEnd       bool
		finishReason sidecar.FinishReason
		gotUsage     *sidecar.IRUsage
		reasoningBuf strings.Builder
		textBuf      strings.Builder
		toolArgsBuf  strings.Builder
		toolCallID   string
		toolName     string
	)
	for _, ev := range events {
		switch ev.Kind {
		case sidecar.EventResponseStart:
			gotStart = true
		case sidecar.EventPartStart:
			if ev.PartKind == sidecar.PartToolCall {
				toolCallID = ev.CallID
				toolName = ev.ToolName
			}
		case sidecar.EventPartDelta:
			switch ev.PartKind {
			case sidecar.PartReasoning:
				reasoningBuf.WriteString(ev.DeltaText)
			case sidecar.PartText:
				textBuf.WriteString(ev.DeltaText)
			case sidecar.PartToolCall:
				toolArgsBuf.WriteString(ev.DeltaArgs)
			}
		case sidecar.EventUsage:
			gotUsage = ev.Usage
		case sidecar.EventResponseEnd:
			gotEnd = true
			finishReason = ev.Finish
			if !ev.Terminal {
				t.Fatal("EventResponseEnd must be Terminal=true")
			}
		}
	}

	if !gotStart || !gotEnd {
		t.Fatalf("missing start/end events: start=%v end=%v", gotStart, gotEnd)
	}
	if reasoningBuf.String() != "Checking weather tool..." {
		t.Fatalf("reasoning mismatch: %q", reasoningBuf.String())
	}
	if textBuf.String() != "Let me look that up." {
		t.Fatalf("text mismatch: %q", textBuf.String())
	}
	if toolCallID != "tooluse_abc123" || toolName != "get_weather" || toolArgsBuf.String() != `{"city":"Tokyo"}` {
		t.Fatalf("tool call mismatch: id=%q name=%q args=%q", toolCallID, toolName, toolArgsBuf.String())
	}
	if finishReason != sidecar.FinishToolCalls {
		t.Fatalf("expected FinishToolCalls, got %q", finishReason)
	}
	if gotUsage == nil || gotUsage.Input != 120 || gotUsage.Output != 45 || gotUsage.CacheRead != 30 || gotUsage.CacheWrite5m != 15 {
		t.Fatalf("unexpected usage: %+v", gotUsage)
	}
}

func TestInvokeNonStreamingConverseJSONWithIAMCreds(t *testing.T) {
	var (
		capturedURI   string
		capturedAuth  string
		capturedToken string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedURI = r.RequestURI
		capturedAuth = r.Header.Get("Authorization")
		capturedToken = r.Header.Get("X-Amz-Security-Token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"output": {
				"message": {
					"role": "assistant",
					"content": [
						{"text": "Hello from Bedrock Converse!"},
						{"toolUse": {"toolUseId": "tu_99", "name": "ping", "input": {"host": "example.com"}}}
					]
				}
			},
			"stopReason": "end_turn",
			"usage": {"inputTokens": 42, "outputTokens": 18}
		}`))
	}))
	defer srv.Close()

	h := plugintest.NewHarness(t, NewPlugin().Handler(), plugintest.WithPermissions("kv.storage"))
	events, err := h.InvokeStream(context.Background(), sidecar.ProviderInvokeRequest{
		ProviderID: "prov-bedrock-iam",
		Platform:   PlatformBedrock,
		BaseURL:    srv.URL,
		Credentials: map[string]any{
			"aws_access_key_id":     "AKIAIAMKEY1234",
			"aws_secret_access_key": "iam-secret-value",
			"aws_region":            "eu-central-1",
		},
		Request: sidecar.IRRequest{
			Origin: "anthropic_messages",
			Model:  "amazon.nova-pro-v1:0",
			Stream: false,
			Messages: []sidecar.IRMessage{
				{Role: "user", Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Hi"}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("non-streaming InvokeStream failed: %v", err)
	}
	if capturedURI != "/model/amazon.nova-pro-v1%3A0/converse" {
		t.Fatalf("unexpected URI: %q", capturedURI)
	}
	if !strings.Contains(capturedAuth, "/eu-central-1/bedrock/aws4_request, SignedHeaders=host;x-amz-date, Signature=") {
		t.Fatalf("unexpected IAM Authorization header: %q", capturedAuth)
	}
	if capturedToken != "" {
		t.Fatalf("expected no X-Amz-Security-Token for long-term IAM creds, got %q", capturedToken)
	}

	var gotText, gotToolArgs string
	var gotUsage *sidecar.IRUsage
	for _, ev := range events {
		if ev.Kind == sidecar.EventPartDelta && ev.PartKind == sidecar.PartText {
			gotText += ev.DeltaText
		}
		if ev.Kind == sidecar.EventPartDelta && ev.PartKind == sidecar.PartToolCall {
			gotToolArgs += ev.DeltaArgs
		}
		if ev.Kind == sidecar.EventUsage {
			gotUsage = ev.Usage
		}
	}
	if gotText != "Hello from Bedrock Converse!" || gotToolArgs != `{"host": "example.com"}` {
		t.Fatalf("unexpected non-streaming output: text=%q tool=%q", gotText, gotToolArgs)
	}
	if gotUsage == nil || gotUsage.Input != 42 || gotUsage.Output != 18 {
		t.Fatalf("unexpected non-streaming usage: %+v", gotUsage)
	}
}

func TestProbeFoundationModelsRedactionAndSDUITab(t *testing.T) {
	var (
		mu            sync.Mutex
		probeAuth     string
		probeDate     string
		probeToken    string
		probePath     string
		failWithError bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		probeAuth = r.Header.Get("Authorization")
		probeDate = r.Header.Get("X-Amz-Date")
		probeToken = r.Header.Get("X-Amz-Security-Token")
		probePath = r.URL.Path
		shouldFail := failWithError
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if shouldFail {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"AccessDenied for secret=my-top-secret-key token=my-temp-sts-token"}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"modelSummaries": [
				{"modelId": "anthropic.claude-3-5-sonnet-20241022-v2:0", "modelName": "Claude 3.5 Sonnet v2"},
				{"modelId": "amazon.nova-pro-v1:0", "modelName": "Amazon Nova Pro"},
				{"modelId": "anthropic.claude-3-5-sonnet-20241022-v2:0", "modelName": "Duplicate"}
			]
		}`))
	}))
	defer srv.Close()

	h := plugintest.NewHarness(t, NewPlugin().Handler(),
		plugintest.WithPermissions("kv.storage", "net.http_outbound", "ui.slot"),
		plugintest.WithConfig(map[string]any{"default_region": "ap-northeast-1"}),
	)

	// 1. Before any Probe, SDUI tab reports honest unprobed state (zero fake data!).
	beforeView, err := h.RenderUIView(context.Background(), sidecar.ViewRequest{
		ViewID:    "slot:providers.detail.tabs",
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersDetailTabs,
		ContextID: "prov-bedrock-01",
	})
	if err != nil || beforeView.Root == nil {
		t.Fatalf("RenderUIView before probe: %v", err)
	}
	if pill := findNodeByID(beforeView.Root, "bedrock-status-pill"); pill == nil || pill.Props["label"] != "尚未探测" {
		t.Fatalf("expected honest unprobed pill 尚未探测, got %+v", pill)
	}
	if reg := findNodeByID(beforeView.Root, "bedrock-kv-region"); reg == nil || reg.Props["value"] != "ap-northeast-1" {
		t.Fatalf("expected configured default_region ap-northeast-1, got %+v", reg)
	}

	// 2. Run signed Probe against mock /foundation-models endpoint.
	res, err := h.Probe(context.Background(), "prov-bedrock-01", map[string]any{
		"aws_access_key_id":     "ASIAPROBEKEY",
		"aws_secret_access_key": "my-top-secret-key",
		"aws_session_token":     "my-temp-sts-token",
		"aws_region":            "us-east-1",
		"base_url":              srv.URL,
	})
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if !res.Healthy || res.LatencyMs < 1 || len(res.Models) != 2 {
		t.Fatalf("unexpected Probe result: %+v", res)
	}
	if res.Models[0] != "anthropic.claude-3-5-sonnet-20241022-v2:0" || res.Models[1] != "amazon.nova-pro-v1:0" {
		t.Fatalf("unexpected discovered models: %+v", res.Models)
	}

	mu.Lock()
	if probePath != "/foundation-models" {
		t.Fatalf("expected /foundation-models, got %q", probePath)
	}
	if !strings.HasPrefix(probeAuth, "AWS4-HMAC-SHA256 Credential=ASIAPROBEKEY/") ||
		!strings.Contains(probeAuth, "/us-east-1/bedrock/aws4_request, SignedHeaders=host;x-amz-date;x-amz-security-token, Signature=") {
		t.Fatalf("unexpected Probe Authorization header: %q", probeAuth)
	}
	if probeDate == "" || probeToken != "my-temp-sts-token" {
		t.Fatalf("missing X-Amz-Date (%q) or X-Amz-Security-Token (%q)", probeDate, probeToken)
	}
	mu.Unlock()

	// 3. Render SDUI detail tab after Probe: shows real healthy status, STS auth mode, and 2 discovered models!
	afterView, err := h.RenderUIView(context.Background(), sidecar.ViewRequest{
		ViewID:    "slot:providers.detail.tabs",
		Kind:      "slot",
		SlotID:    sdui.SlotProvidersDetailTabs,
		ContextID: "prov-bedrock-01",
	})
	if err != nil || afterView.Root == nil {
		t.Fatalf("RenderUIView after probe: %v", err)
	}
	if pill := findNodeByID(afterView.Root, "bedrock-status-pill"); pill == nil || pill.Props["label"] != "健康" {
		t.Fatalf("expected healthy pill after probe, got %+v", pill)
	}
	if authKV := findNodeByID(afterView.Root, "bedrock-kv-auth-mode"); authKV == nil || authKV.Props["value"] != AuthModeSTS {
		t.Fatalf("expected STS auth mode, got %+v", authKV)
	}
	if tbl := findNodeByID(afterView.Root, "bedrock-models-table"); tbl == nil {
		t.Fatal("expected bedrock-models-table rendered with discovered models")
	}

	// 4. Verify Probe redacts AWS secret key and session token from upstream errors!
	mu.Lock()
	failWithError = true
	mu.Unlock()
	errRes, err := h.Probe(context.Background(), "prov-bedrock-01", map[string]any{
		"aws_access_key_id":     "ASIAPROBEKEY",
		"aws_secret_access_key": "my-top-secret-key",
		"aws_session_token":     "my-temp-sts-token",
		"aws_region":            "us-east-1",
		"base_url":              srv.URL,
	})
	if err != nil {
		t.Fatalf("Probe error case returned RPC error instead of unhealthy ProbeResult: %v", err)
	}
	if errRes.Healthy || errRes.Error == "" {
		t.Fatalf("expected unhealthy result with error, got %+v", errRes)
	}
	if strings.Contains(errRes.Error, "my-top-secret-key") || strings.Contains(errRes.Error, "my-temp-sts-token") {
		t.Fatalf("Probe error leaked AWS secrets: %q", errRes.Error)
	}
	if !strings.Contains(errRes.Error, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in error: %q", errRes.Error)
	}

	// 5. Update default region via SDUI event.
	cfgResp, err := h.HandleUIEvent(context.Background(), sdui.UIEvent{
		PluginID:  PluginID,
		ViewID:    "slot:providers.detail.tabs",
		ActionID:  "save_bedrock_config",
		ContextID: "prov-bedrock-new",
		FormValues: map[string]any{
			"default_region": "eu-west-1",
		},
	})
	if err != nil || cfgResp.Root == nil {
		t.Fatalf("save_bedrock_config failed: %v", err)
	}
	if reg := findNodeByID(cfgResp.Root, "bedrock-kv-region"); reg == nil || reg.Props["value"] != "eu-west-1" {
		t.Fatalf("expected updated region eu-west-1, got %+v", reg)
	}
}

// encodeEventStreamFrame encodes a valid AWS binary EventStream message with IEEE CRC32 checksums.
func encodeEventStreamFrame(headers map[string]string, payload []byte) []byte {
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var hdrBuf bytes.Buffer
	for _, k := range keys {
		v := headers[k]
		hdrBuf.WriteByte(byte(len(k)))
		hdrBuf.WriteString(k)
		hdrBuf.WriteByte(7) // UTF-8 string value type
		var vLen [2]byte
		binary.BigEndian.PutUint16(vLen[:], uint16(len(v)))
		hdrBuf.Write(vLen[:])
		hdrBuf.WriteString(v)
	}

	headersBytes := hdrBuf.Bytes()
	totalLen := uint32(12 + len(headersBytes) + len(payload) + 4)

	var msg bytes.Buffer
	var prelude [12]byte
	binary.BigEndian.PutUint32(prelude[0:4], totalLen)
	binary.BigEndian.PutUint32(prelude[4:8], uint32(len(headersBytes)))
	binary.BigEndian.PutUint32(prelude[8:12], crc32.ChecksumIEEE(prelude[0:8]))

	msg.Write(prelude[:])
	msg.Write(headersBytes)
	msg.Write(payload)

	var msgCRC [4]byte
	binary.BigEndian.PutUint32(msgCRC[:], crc32.ChecksumIEEE(msg.Bytes()))
	msg.Write(msgCRC[:])
	return msg.Bytes()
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

// Compile-time check that *Plugin satisfies sidecar.ProviderAdapter and sidecar.UIHandler.
var (
	_ sidecar.ProviderAdapter = (*Plugin)(nil)
	_ sidecar.UIHandler       = (*Plugin)(nil)
	_                         = url.URL{}
)
