package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestValid(t *testing.T) {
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
			ID       string `json:"id"`
			Route    string `json:"route"`
			Section  string `json:"section"`
			Audience string `json:"audience"`
		} `json:"pages"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || m.Entrypoint != "web-search-proxy" {
		t.Fatalf("unexpected manifest header: %+v", m)
	}
	if len(m.Pages) != 1 || m.Pages[0].ID != "mytoken-web-search:search" || m.Pages[0].Route != "search" {
		t.Fatalf("unexpected pages: %+v", m.Pages)
	}
}

func TestMultiProviderParsingRotationAndCooldownFailover(t *testing.T) {
	var (
		mu             sync.Mutex
		tavilyKeysSeen []string
		braveKeysSeen  []string
		searxCalls     int
		failKey1With429 bool
		failKey2With401 bool
		failBraveWith429 bool
	)

	tavilySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req struct {
			APIKey     string `json:"api_key"`
			Query      string `json:"query"`
			MaxResults int    `json:"max_results"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		mu.Lock()
		tavilyKeysSeen = append(tavilyKeysSeen, req.APIKey)
		f1 := failKey1With429
		f2 := failKey2With401
		mu.Unlock()

		if req.APIKey == "tvly-key-1" && f1 {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limited"}`))
			return
		}
		if req.APIKey == "tvly-key-2" && f2 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{
					"title":          "Tavily Result via " + req.APIKey,
					"url":            "https://example.com/tavily",
					"content":        "Snippet for " + req.Query,
					"score":          0.95,
					"published_date": "2026-12-10",
				},
			},
		})
	}))
	defer tavilySrv.Close()

	braveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/res/v1/web/search" || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		tok := r.Header.Get("X-Subscription-Token")
		mu.Lock()
		braveKeysSeen = append(braveKeysSeen, tok)
		fb := failBraveWith429
		mu.Unlock()

		if fb {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"brave quota exceeded"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"web": map[string]any{
				"results": []map[string]any{
					{
						"title":       "Brave Result for " + r.URL.Query().Get("q"),
						"url":         "https://example.com/brave",
						"description": "Brave snippet text",
						"page_age":    "2026-12-11T10:00:00",
					},
				},
			},
		})
	}))
	defer braveSrv.Close()

	searxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" || r.URL.Query().Get("format") != "json" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		searxCalls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{
					"title":   "SearXNG Fallback Result",
					"url":     "https://example.com/searxng",
					"content": "SearXNG aggregated snippet for " + r.URL.Query().Get("q"),
					"engine":  "duckduckgo",
				},
			},
		})
	}))
	defer searxSrv.Close()

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	plugin := NewWebSearchPlugin()
	plugin.nowFn = func() time.Time { return now }

	// Point Tavily and Brave to httptest servers for real HTTP parsing & rotation testing.
	h := plugintest.NewHarness(t, plugin.Handler(),
		plugintest.WithPermissions("http.route", "net.http_outbound", "kv.storage", "ui.slot"),
		plugintest.WithConfig(map[string]any{
			"default_provider": "tavily",
			"searxng_url":      searxSrv.URL,
			"max_results":      5,
		}),
	)

	plugin.mu.Lock()
	for i := range plugin.state.Providers {
		switch plugin.state.Providers[i].Name {
		case ProviderTavily:
			plugin.state.Providers[i].BaseURL = tavilySrv.URL
		case ProviderBrave:
			plugin.state.Providers[i].BaseURL = braveSrv.URL
		case ProviderExa:
			plugin.state.Providers[i].Enabled = false
		}
	}
	plugin.mu.Unlock()

	ctx := context.Background()

	// Add 2 Tavily keys + 1 Brave key via UI events.
	for _, k := range []struct{ prov, label, key string }{
		{ProviderTavily, "t-1", "tvly-key-1"},
		{ProviderTavily, "t-2", "tvly-key-2"},
		{ProviderBrave, "b-1", "brave-key-1"},
	} {
		resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
			PluginID: PluginID,
			ActionID: "add_key",
			FormValues: map[string]any{
				"key_provider": k.prov,
				"key_label":    k.label,
				"key_secret":   k.key,
			},
		})
		if err != nil || resp.Toast == nil || resp.Toast.Tone != sdui.ToneSuccess {
			t.Fatalf("add_key %s failed: err=%v resp=%+v", k.label, err, resp)
		}
	}

	httpSearch := func(q, prov string) SearchResponse {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"query": q, "provider": prov, "max_results": 3})
		resp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{
			Method: http.MethodPost,
			Path:   "/search",
			Body:   body,
		})
		if err != nil || resp.Status != http.StatusOK {
			t.Fatalf("POST /search failed: err=%v status=%d body=%s", err, resp.Status, string(resp.Body))
		}
		var out SearchResponse
		if err := json.Unmarshal(resp.Body, &out); err != nil {
			t.Fatalf("decode search response: %v", err)
		}
		return out
	}

	// 1. Round-robin key rotation across tvly-key-1 -> tvly-key-2 -> tvly-key-1.
	r1 := httpSearch("golang 1.27", "")
	r2 := httpSearch("mcp protocol", "")
	if r1.Provider != ProviderTavily || r1.KeyLabel != "t-1" {
		t.Fatalf("expected first call on tavily/t-1, got %+v", r1)
	}
	if r2.Provider != ProviderTavily || r2.KeyLabel != "t-2" {
		t.Fatalf("expected second call rotated to tavily/t-2, got %+v", r2)
	}

	// 2. Trigger 429 on tvly-key-1 -> transparently rotates to tvly-key-2 in the SAME request & puts t-1 in cooldown!
	mu.Lock()
	failKey1With429 = true
	mu.Unlock()

	r3 := httpSearch("rate limit rotation", "")
	if r3.Provider != ProviderTavily || r3.KeyLabel != "t-2" || len(r3.Results) != 1 {
		t.Fatalf("expected automatic rotation to tavily/t-2 on 429, got %+v", r3)
	}

	// Verify t-1 is now cooling down and skipped on subsequent calls.
	r4 := httpSearch("skip cooling key", "")
	if r4.Provider != ProviderTavily || r4.KeyLabel != "t-2" {
		t.Fatalf("expected cooling key t-1 skipped, got %+v", r4)
	}

	// 3. Trigger 401 on tvly-key-2 -> Tavily exhausted, automatically fails over to Brave!
	mu.Lock()
	failKey2With401 = true
	mu.Unlock()

	r5 := httpSearch("failover to brave", "")
	if r5.Provider != ProviderBrave || r5.KeyLabel != "b-1" || len(r5.Results) != 1 || !strings.Contains(r5.Results[0].Title, "Brave Result") {
		t.Fatalf("expected failover to Brave, got %+v", r5)
	}

	// 4. Trigger 429 on Brave -> automatically fails over to SearXNG!
	mu.Lock()
	failBraveWith429 = true
	mu.Unlock()

	r6 := httpSearch("failover to searxng", "")
	if r6.Provider != ProviderSearXNG || len(r6.Results) != 1 || r6.Results[0].Title != "SearXNG Fallback Result" {
		t.Fatalf("expected failover to SearXNG, got %+v", r6)
	}

	// Verify real counters & cooldown displayed on SDUI page.
	view, err := h.RenderUIView(ctx, sidecar.ViewRequest{Kind: "page", Route: "search"})
	if err != nil || view.Root == nil {
		t.Fatalf("RenderUIView failed: err=%v view=%+v", err, view)
	}
	if findNodeByID(view.Root, "ws-keys-table") == nil {
		t.Fatal("expected keys DataTable in SDUI page")
	}

	mu.Lock()
	if len(tavilyKeysSeen) < 4 || len(braveKeysSeen) < 2 || searxCalls != 1 {
		t.Fatalf("unexpected call counts: tavily=%v brave=%v searx=%d", tavilyKeysSeen, braveKeysSeen, searxCalls)
	}
	mu.Unlock()
}

func TestWebFetchHTMLExtractionAndSSRFGuard(t *testing.T) {
	// 1. Strict SSRF rejection tests against real default WebFetcher.
	strictFetcher := NewWebFetcher()
	blockedURLs := []string{
		"http://127.0.0.1:8080/secret",
		"http://localhost:3333/api/v1/keys",
		"http://10.0.0.1/internal",
		"http://172.16.5.4/admin",
		"http://192.168.1.1/router",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]:8080/",
		"http://[::ffff:127.0.0.1]/",
		"http://[::ffff:169.254.169.254]/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"file:///etc/passwd",
		"gopher://127.0.0.1:6379/_INFO",
		"ftp://example.com/file",
		"http://user:pass@example.com/",
	}
	for _, u := range blockedURLs {
		_, err := strictFetcher.Fetch(context.Background(), u, MaxFetchOutputBytes)
		if !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("expected ErrSSRFBlocked for %q, got %v", u, err)
		}
	}

	// 2. HTML extraction & 32 KB bounding test against local httptest server using test-only fetcher mode.
	bigParagraph := strings.Repeat("可读中文内容与ReadableText。", 2500) // > 60 KB
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!DOCTYPE html>
<html>
<head>
  <title>myToken &amp; Docs</title>
  <style>body { color: red; } .hidden { display: none; }</style>
  <script>
    // don't break parser with < or ' inside script!
    if (1 < 2 && 3 > 1) { console.log("SECRET_SCRIPT_PAYLOAD"); }
  </script>
</head>
<body>
  <!-- hidden html comment -->
  <h1>Welcome to myToken</h1>
  <p>Clean &amp; fast proxy.</p>
  <div>` + bigParagraph + `</div>
</body>
</html>`))
	}))
	defer pageSrv.Close()

	// Strict default fetcher MUST reject httptest loopback server!
	if _, err := strictFetcher.Fetch(context.Background(), pageSrv.URL, 0); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected strict fetcher to reject httptest loopback URL, got %v", err)
	}

	// Test HTML extraction & 32 KB UTF-8 cap via Fetch.
	testFetcher := NewWebFetcher()
	testFetcher.allowPrivateForTest = true
	res, err := testFetcher.Fetch(context.Background(), pageSrv.URL, 0)
	if err != nil {
		t.Fatalf("Fetch failed: %v", err)
	}
	if res.Title != "myToken & Docs" {
		t.Fatalf("expected title 'myToken & Docs', got %q", res.Title)
	}
	if strings.Contains(res.Text, "SECRET_SCRIPT_PAYLOAD") || strings.Contains(res.Text, "display: none") || strings.Contains(res.Text, "hidden html comment") {
		t.Fatalf("expected script/style/comment stripped, got: %.300s", res.Text)
	}
	if !strings.Contains(res.Text, "Welcome to myToken") || !strings.Contains(res.Text, "Clean & fast proxy.") {
		t.Fatalf("expected readable body text, got: %.300s", res.Text)
	}
	if !res.Truncated || res.Bytes > MaxFetchOutputBytes || len(res.Text) > MaxFetchOutputBytes {
		t.Fatalf("expected output truncated to <= %d bytes, got truncated=%v bytes=%d", MaxFetchOutputBytes, res.Truncated, res.Bytes)
	}
}

func TestMCPEndpointToolsListAndCall(t *testing.T) {
	searxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"title": "MCP Doc", "url": "https://modelcontextprotocol.io", "content": "Official MCP spec"},
			},
		})
	}))
	defer searxSrv.Close()

	plugin := NewWebSearchPlugin()
	h := plugintest.NewHarness(t, plugin.Handler(),
		plugintest.WithPermissions("http.route", "net.http_outbound", "kv.storage", "ui.slot"),
		plugintest.WithConfig(map[string]any{
			"default_provider": "searxng",
			"searxng_url":      searxSrv.URL,
			"max_results":      5,
		}),
	)

	ctx := context.Background()
	callMCP := func(method string, params any) mcpEnvelope {
		t.Helper()
		var rawParams json.RawMessage
		if params != nil {
			b, _ := json.Marshal(params)
			rawParams = b
		}
		reqBody, _ := json.Marshal(mcpEnvelope{
			JSONRPC: "2.0",
			ID:      json.RawMessage(`1`),
			Method:  method,
			Params:  rawParams,
		})
		resp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{
			Method: http.MethodPost,
			Path:   "/mcp",
			Body:   reqBody,
		})
		if err != nil || resp.Status != http.StatusOK {
			t.Fatalf("POST /mcp %s failed: err=%v status=%d body=%s", method, err, resp.Status, string(resp.Body))
		}
		var out mcpEnvelope
		if err := json.Unmarshal(resp.Body, &out); err != nil {
			t.Fatalf("unmarshal mcp response: %v", err)
		}
		return out
	}

	// 1. initialize
	initEnv := callMCP("initialize", map[string]any{"protocolVersion": mcpProtocolVersion})
	if initEnv.Error != nil {
		t.Fatalf("mcp initialize error: %+v", initEnv.Error)
	}

	// 2. tools/list returns web_search and web_fetch.
	listEnv := callMCP("tools/list", nil)
	if listEnv.Error != nil {
		t.Fatalf("mcp tools/list error: %+v", listEnv.Error)
	}
	var listRes struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(listEnv.Result, &listRes)
	if len(listRes.Tools) != 2 || listRes.Tools[0].Name != "web_search" || listRes.Tools[1].Name != "web_fetch" {
		t.Fatalf("expected [web_search, web_fetch], got %+v", listRes.Tools)
	}

	// 3. tools/call web_search
	searchEnv := callMCP("tools/call", map[string]any{
		"name":      "web_search",
		"arguments": map[string]any{"query": "model context protocol"},
	})
	if searchEnv.Error != nil {
		t.Fatalf("mcp web_search error: %+v", searchEnv.Error)
	}
	var searchCall struct {
		IsError           bool           `json:"isError"`
		StructuredContent SearchResponse `json:"structuredContent"`
	}
	if err := json.Unmarshal(searchEnv.Result, &searchCall); err != nil {
		t.Fatalf("unmarshal mcp web_search result: %v", err)
	}
	if searchCall.IsError || searchCall.StructuredContent.Provider != ProviderSearXNG || len(searchCall.StructuredContent.Results) != 1 {
		t.Fatalf("unexpected mcp web_search call result: %+v", searchCall)
	}

	// 4. tools/call web_fetch on private IP -> returns isError: true with SSRF refusal!
	fetchEnv := callMCP("tools/call", map[string]any{
		"name":      "web_fetch",
		"arguments": map[string]any{"url": "http://169.254.169.254/latest/meta-data/"},
	})
	if fetchEnv.Error != nil {
		t.Fatalf("unexpected jsonrpc error on mcp web_fetch SSRF block: %+v", fetchEnv.Error)
	}
	var fetchCall struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	_ = json.Unmarshal(fetchEnv.Result, &fetchCall)
	if !fetchCall.IsError || len(fetchCall.Content) == 0 || !strings.Contains(fetchCall.Content[0].Text, "SSRF") {
		t.Fatalf("expected SSRF refusal with isError=true, got %+v", fetchCall)
	}

	// 5. HTTP POST /fetch on private IP -> returns 403 Forbidden!
	httpFetchResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/fetch",
		Body:   []byte(`{"url":"http://10.0.0.5/internal"}`),
	})
	if err != nil || httpFetchResp.Status != http.StatusForbidden {
		t.Fatalf("expected HTTP 403 Forbidden on SSRF /fetch, got err=%v status=%d body=%s", err, httpFetchResp.Status, string(httpFetchResp.Body))
	}
}

func findNodeByID(root *sdui.UINode, id string) *sdui.UINode {
	if root == nil {
		return nil
	}
	if root.ID == id {
		return root
	}
	for i := range root.Children {
		if found := findNodeByID(&root.Children[i], id); found != nil {
			return found
		}
	}
	return nil
}
