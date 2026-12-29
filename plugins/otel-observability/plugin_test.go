package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var mf struct {
		ID          string   `json:"id"`
		NameZh      string   `json:"name_zh"`
		Runtime     string   `json:"runtime"`
		Entrypoint  string   `json:"entrypoint"`
		Permissions []string `json:"permissions"`
	}
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if mf.ID != PluginID || mf.Runtime != "sidecar" || mf.Entrypoint != "otel-observability" || mf.NameZh == "" {
		t.Fatalf("unexpected manifest metadata: %+v", mf)
	}
}

func TestPrometheusMetricsAndAsyncOTLPLangfuseExportWithPIIRedaction(t *testing.T) {
	var (
		mu             sync.Mutex
		otlpBody       string
		otlpAuth       string
		langfuseBody   string
		langfuseAuth   string
		otlpHits       int
		langfuseHits   int
	)

	otlpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/traces" {
			t.Errorf("unexpected OTLP path %q", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		otlpHits++
		otlpBody = string(raw)
		otlpAuth = r.Header.Get("Authorization")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer otlpSrv.Close()

	lfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/public/ingestion" {
			t.Errorf("unexpected Langfuse path %q", r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		langfuseHits++
		langfuseBody = string(raw)
		langfuseAuth = r.Header.Get("Authorization")
		mu.Unlock()
		w.WriteHeader(http.StatusMultiStatus)
	}))
	defer lfSrv.Close()

	p := NewOtelPlugin()
	defer p.Close()

	// Configure both sinks + payload capture + PII redaction.
	p.mu.Lock()
	p.loaded = true
	p.cfg.Enabled = true
	p.cfg.SampleRate = 1.0
	p.cfg.CapturePayloads = true
	p.cfg.RedactPII = true
	p.cfg.OTLPEnabled = true
	p.cfg.OTLPEndpoint = otlpSrv.URL
	p.cfg.OTLPAuthHeader = "Bearer otlp-secret-token"
	p.cfg.LangfuseEnabled = true
	p.cfg.LangfuseHost = lfSrv.URL
	p.cfg.LangfusePublicKey = "pk-lf-test"
	p.cfg.LangfuseSecretKey = "sk-lf-test"
	p.mu.Unlock()

	ctx := context.Background()
	req := &sidecar.IRRequest{
		Model: "gpt-4o",
		Messages: []sidecar.IRMessage{
			{
				Role:  "user",
				Parts: []sidecar.IRPart{{Kind: sidecar.PartText, Text: "Contact alice@example.com with sk-1234567890abcdef123456"}},
			},
		},
	}

	// 1. on_request
	dec, err := p.Evaluate(ctx, sidecar.HookOnRequest, req, map[string]any{
		"request_id":      "req-otel-1",
		"client_protocol": "openai_chat",
		"group_id":        "grp-prod",
	})
	if err != nil || !dec.Allow {
		t.Fatalf("HookOnRequest failed: dec=%+v err=%v", dec, err)
	}

	// 2. on_event
	_, err = p.EvaluateEvent(ctx, &sidecar.IREvent{
		Kind:      sidecar.EventPartDelta,
		PartKind:  sidecar.PartText,
		DeltaText: "Sure, phone 13812345678 received.",
	}, map[string]any{"request_id": "req-otel-1"})
	if err != nil {
		t.Fatalf("EvaluateEvent failed: %v", err)
	}

	// 3. post_settle
	_, err = p.Evaluate(ctx, sidecar.HookPostSettle, req, map[string]any{
		"request_id":        "req-otel-1",
		"platform":          "openai",
		"client_protocol":   "openai_chat",
		"upstream_model":    "gpt-4o",
		"status_code":       200,
		"input_tokens":      int64(120),
		"output_tokens":     int64(64),
		"cache_read_tokens": int64(32),
		"cost_micros":       int64(1500),
		"ttft_ms":           int64(85),
		"total_duration_ms": int64(420),
	})
	if err != nil {
		t.Fatalf("HookPostSettle failed: %v", err)
	}

	// 4. Verify synchronous export of captured trace directly (deterministic, no race).
	p.mu.RLock()
	if len(p.recent) == 0 {
		p.mu.RUnlock()
		t.Fatal("expected recent trace captured")
	}
	rec := p.recent[0]
	p.mu.RUnlock()
	if err := p.ExportSpanSync(ctx, rec); err != nil {
		t.Fatalf("ExportSpanSync failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if otlpHits == 0 || langfuseHits == 0 {
		t.Fatalf("expected OTLP (%d) and Langfuse (%d) to receive traces", otlpHits, langfuseHits)
	}
	if otlpAuth != "Bearer otlp-secret-token" {
		t.Fatalf("unexpected OTLP auth header %q", otlpAuth)
	}
	wantBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("pk-lf-test:sk-lf-test"))
	if langfuseAuth != wantBasic {
		t.Fatalf("unexpected Langfuse auth header %q, want %q", langfuseAuth, wantBasic)
	}
	if strings.Contains(otlpBody, "alice@example.com") || strings.Contains(otlpBody, "sk-1234567890") || strings.Contains(otlpBody, "13812345678") {
		t.Fatalf("PII leaked into OTLP payload: %s", otlpBody)
	}
	if !strings.Contains(otlpBody, "[REDACTED_EMAIL]") || !strings.Contains(otlpBody, "[REDACTED_KEY]") || !strings.Contains(otlpBody, "[REDACTED_PHONE]") {
		t.Fatalf("expected redaction markers in OTLP payload: %s", otlpBody)
	}
	if !strings.Contains(langfuseBody, "trace-create") || !strings.Contains(langfuseBody, "generation-create") {
		t.Fatalf("expected Langfuse trace-create + generation-create batch: %s", langfuseBody)
	}

	// 5. Verify Prometheus /metrics HTTP endpoint.
	resp, err := p.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodGet, Path: "/metrics"})
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("HandleHTTP /metrics failed: resp=%+v err=%v", resp, err)
	}
	prom := string(resp.Body)
	for _, want := range []string{
		`mytoken_requests_total{model="gpt-4o",platform="openai",status="200"} 1`,
		`mytoken_tokens_total{model="gpt-4o",type="input"} 120`,
		`mytoken_tokens_total{model="gpt-4o",type="output"} 64`,
		`mytoken_cost_usd_total{model="gpt-4o"} 0.001500`,
		`mytoken_ttft_ms_sum{model="gpt-4o"} 85.00`,
	} {
		if !strings.Contains(prom, want) {
			t.Fatalf("Prometheus output missing %q:\n%s", want, prom)
		}
	}
}
