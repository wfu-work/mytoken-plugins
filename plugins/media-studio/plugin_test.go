package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

func TestMultimodalRoutesImagesAudioEmbeddingsAndRerank(t *testing.T) {
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/images/generations":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"created":1,"data":[{"url":"https://img.example.com/prism.png"}]}`))
		case "/v1/audio/speech":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("ID3-MOCK-MP3-AUDIO"))
		case "/v1/embeddings":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[0.1,0.2,0.3]}]}`))
		case "/v1/rerank":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[{"index":1,"relevance_score":0.97}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	p := NewMediaStudioPlugin()
	p.loaded = true
	p.state.Config.DefaultBaseURL = upstream.URL + "/v1"
	p.state.Config.DefaultAPIKey = "sk-media-secret"

	ctx := context.Background()

	// 1. Image generation
	imgResp, err := p.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/v1/images/generations",
		Body:   []byte(`{"prompt":"glass prism icon"}`),
	})
	if err != nil || imgResp.Status != http.StatusOK || !strings.Contains(string(imgResp.Body), "prism.png") {
		t.Fatalf("image generation failed: status=%d body=%s err=%v", imgResp.Status, string(imgResp.Body), err)
	}
	if gotAuth != "Bearer sk-media-secret" {
		t.Fatalf("expected Bearer auth header, got %q", gotAuth)
	}

	// 2. Audio TTS
	ttsResp, err := p.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/v1/audio/speech",
		Body:   []byte(`{"input":"hello myToken"}`),
	})
	if err != nil || ttsResp.Status != http.StatusOK || ttsResp.Headers["Content-Type"] != "audio/mpeg" || string(ttsResp.Body) != "ID3-MOCK-MP3-AUDIO" {
		t.Fatalf("TTS failed: status=%d headers=%v body=%s", ttsResp.Status, ttsResp.Headers, string(ttsResp.Body))
	}

	// 3. Embeddings
	embResp, err := p.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/v1/embeddings",
		Body:   []byte(`{"input":"semantic vector"}`),
	})
	if err != nil || embResp.Status != http.StatusOK || !strings.Contains(string(embResp.Body), "0.3") {
		t.Fatalf("embeddings failed: status=%d body=%s", embResp.Status, string(embResp.Body))
	}

	// 4. Rerank
	rrResp, err := p.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/v1/rerank",
		Body:   []byte(`{"query":"go gateway","documents":["doc a","doc b"]}`),
	})
	if err != nil || rrResp.Status != http.StatusOK || !strings.Contains(string(rrResp.Body), "0.97") {
		t.Fatalf("rerank failed: status=%d body=%s", rrResp.Status, string(rrResp.Body))
	}

	// 5. Verify gallery captured all 4 jobs.
	galResp, _ := p.HandleHTTP(ctx, sidecar.HTTPRequest{Method: http.MethodGet, Path: "/gallery"})
	if !strings.Contains(string(galResp.Body), `"count":4`) {
		t.Fatalf("expected 4 gallery items, got %s", string(galResp.Body))
	}
}
