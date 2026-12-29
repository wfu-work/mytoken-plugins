package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPelicanBatchConcurrentAuditAndQuotaHeader(t *testing.T) {
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-codex-primary-used-percent", "35.5")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "gpt-4o",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "<svg width=\"100\" height=\"100\"><circle cx=\"50\" cy=\"50\" r=\"20\"/></svg> Two concentric wheels."}},
			},
			"usage": map[string]any{"completion_tokens": 42},
		})
	}))
	defer goodSrv.Close()

	swapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "gpt-4o-mini-2024-07-18",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "here is a pelican"}},
			},
			"usage": map[string]any{"completion_tokens": 5},
		})
	}))
	defer swapSrv.Close()

	p := NewBenchmarkPlugin()
	p.loaded = true
	p.state.Targets = []BenchTarget{
		{ID: "t1", Name: "Official", Protocol: "openai_chat", BaseURL: goodSrv.URL, APIKey: "sk-1", Model: "gpt-4o", Enabled: true},
		{ID: "t2", Name: "SuspectRelay", Protocol: "openai_chat", BaseURL: swapSrv.URL, APIKey: "sk-2", Model: "gpt-4o", Enabled: true},
	}

	batch := p.RunPelicanBatch(context.Background(), nil, "", 2)
	if len(batch.Items) != 2 {
		t.Fatalf("expected 2 pelican items, got %d", len(batch.Items))
	}
	if !batch.Items[0].OK || !batch.Items[0].HasSVG || batch.Items[0].Quota == nil || *batch.Items[0].Quota.AfterRemainingPct != 64.5 {
		t.Fatalf("unexpected good item: %+v", batch.Items[0])
	}
	if batch.Items[1].OK || !batch.Items[1].ModelMismatch {
		t.Fatalf("expected suspect relay model swap to fail with ModelMismatch=true, got %+v", batch.Items[1])
	}
}
