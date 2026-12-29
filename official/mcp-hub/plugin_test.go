package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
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
	if m.ID != PluginID || m.Runtime != "sidecar" || m.Entrypoint != "mcp-hub" {
		t.Fatalf("unexpected manifest header: %+v", m)
	}
	if len(m.Pages) != 1 || m.Pages[0].ID != "mytoken-mcp-hub:hub" || m.Pages[0].Route != "hub" {
		t.Fatalf("unexpected pages: %+v", m.Pages)
	}
}

func TestSanitizeQualifiedName(t *testing.T) {
	validRe := regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

	cases := []struct {
		srv  string
		tool string
	}{
		{"github", "search_issues"},
		{"my.server/v2", "read:file@path"},
		{"very_long_upstream_mcp_server_name_exceeding_limits", "extremely_long_tool_name_with_many_words_that_would_overflow_sixty_four_characters"},
		{"中文服务", "工具名称"},
	}
	for _, tc := range cases {
		got := SanitizeQualifiedName(tc.srv, tc.tool)
		if !validRe.MatchString(got) {
			t.Fatalf("SanitizeQualifiedName(%q, %q) = %q does not match ^[A-Za-z0-9_-]{1,64}$", tc.srv, tc.tool, got)
		}
	}

	// Ensure two distinct long names do not collide after truncation.
	a := SanitizeQualifiedName("long-server-identifier-alpha", "very_long_operation_name_for_document_indexing_version_one")
	b := SanitizeQualifiedName("long-server-identifier-alpha", "very_long_operation_name_for_document_indexing_version_two")
	if a == b {
		t.Fatalf("expected distinct truncated qualified names, both got %q", a)
	}
}

type mockMCPServer struct {
	server    *httptest.Server
	mu        sync.Mutex
	calls     []string
	lastArgs  map[string]json.RawMessage
}

func newMockMCPServer(t *testing.T, tools []MCPTool, useSSE bool, requiredAuth string) *mockMCPServer {
	t.Helper()
	m := &mockMCPServer{
		lastArgs: make(map[string]json.RawMessage),
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requiredAuth != "" && r.Header.Get("Authorization") != requiredAuth {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("missing auth"))
			return
		}
		var req mcpRPCEnvelope
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		writeRPC := func(res any) {
			raw, _ := json.Marshal(res)
			env := mcpRPCEnvelope{JSONRPC: "2.0", ID: req.ID, Result: raw}
			b, _ := json.Marshal(env)
			if useSSE {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Mcp-Session-Id", "sess-sse-1")
				_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", string(b))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "sess-json-1")
			_, _ = w.Write(b)
		}

		switch req.Method {
		case "initialize":
			writeRPC(map[string]any{
				"protocolVersion": mcpProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "mock-upstream", "version": "1.0.0"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeRPC(map[string]any{"tools": tools})
		case "tools/call":
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			m.mu.Lock()
			m.calls = append(m.calls, p.Name)
			m.lastArgs[p.Name] = append(json.RawMessage(nil), p.Arguments...)
			m.mu.Unlock()
			writeRPC(map[string]any{
				"content": []map[string]any{
					{
						"type": "text",
						"text": fmt.Sprintf("executed %s with %s", p.Name, string(p.Arguments)),
					},
				},
				"isError": false,
			})
		default:
			env := mcpRPCEnvelope{JSONRPC: "2.0", ID: req.ID, Error: &mcpRPCError{Code: -32601, Message: "unknown method"}}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(env)
		}
	}))
	t.Cleanup(m.server.Close)
	return m
}

func callHubRPC(t *testing.T, h *plugintest.Harness, query string, method string, params any) mcpRPCEnvelope {
	t.Helper()
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("marshal rpc params: %v", err)
		}
		rawParams = b
	}
	reqBody, _ := json.Marshal(mcpRPCEnvelope{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  method,
		Params:  rawParams,
	})
	resp, err := h.HandleHTTP(context.Background(), sidecar.HTTPRequest{
		Method:  http.MethodPost,
		Path:    "/hub",
		Query:   query,
		Headers: map[string]string{"Content-Type": "application/json"},
		Body:    reqBody,
	})
	if err != nil {
		t.Fatalf("HandleHTTP %s failed: %v", method, err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("HandleHTTP %s status=%d body=%s", method, resp.Status, string(resp.Body))
	}
	var out mcpRPCEnvelope
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		t.Fatalf("unmarshal hub rpc response: %v (body=%s)", err, string(resp.Body))
	}
	return out
}

func TestDirectAggregationAndForcedOnDemand(t *testing.T) {
	srvA := newMockMCPServer(t, []MCPTool{
		{Name: "list_repos", Description: "List GitHub repositories", InputSchema: json.RawMessage(`{"type":"object","properties":{"org":{"type":"string"}}}`)},
		{Name: "get_issue", Description: "Fetch details for a GitHub issue", InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer"}}}`)},
	}, false, "Bearer gh-tok")

	srvB := newMockMCPServer(t, []MCPTool{
		{Name: "read_file", Description: "读取本地文件内容", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)},
	}, true, "")

	plugin := NewMCPHubPlugin()
	h := plugintest.NewHarness(t, plugin.Handler(),
		plugintest.WithPermissions("http.route", "net.http_outbound", "kv.storage", "ui.slot"),
		plugintest.WithConfig(map[string]any{"on_demand_threshold": 10, "enabled": true}),
	)

	ctx := context.Background()

	// Add upstream servers through UI events (persisted in KV + real tools/list discovery).
	r1, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ActionID: "add_server",
		FormValues: map[string]any{
			"server_name":    "github",
			"server_url":     srvA.server.URL,
			"server_headers": "Authorization: Bearer gh-tok",
		},
	})
	if err != nil || r1.Toast == nil || r1.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("add github server failed: err=%v toast=%+v", err, r1)
	}

	r2, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ActionID: "add_server",
		FormValues: map[string]any{
			"server_name": "fs",
			"server_url":  srvB.server.URL,
		},
	})
	if err != nil || r2.Toast == nil || r2.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("add fs server (SSE) failed: err=%v toast=%+v", err, r2)
	}

	// 1. initialize + ping
	initResp := callHubRPC(t, h, "", "initialize", map[string]any{"protocolVersion": mcpProtocolVersion})
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}
	pingResp := callHubRPC(t, h, "", "ping", nil)
	if pingResp.Error != nil {
		t.Fatalf("ping error: %+v", pingResp.Error)
	}

	// 2. Direct tools/list (3 tools <= 10 threshold) exposes all 3 namespaced tools!
	listResp := callHubRPC(t, h, "", "tools/list", nil)
	if listResp.Error != nil {
		t.Fatalf("tools/list error: %+v", listResp.Error)
	}
	var listRes struct {
		Tools []MCPTool `json:"tools"`
	}
	if err := json.Unmarshal(listResp.Result, &listRes); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(listRes.Tools) != 3 {
		t.Fatalf("expected 3 direct aggregated tools, got %d: %+v", len(listRes.Tools), listRes.Tools)
	}
	names := map[string]bool{}
	for _, tl := range listRes.Tools {
		names[tl.Name] = true
	}
	for _, want := range []string{"github__list_repos", "github__get_issue", "fs__read_file"} {
		if !names[want] {
			t.Fatalf("missing expected direct tool %q in %+v", want, names)
		}
	}

	// 3. Forced ?tools=on-demand query param returns ONLY find_tools + call_tool even with 3 tools.
	forcedResp := callHubRPC(t, h, "tools=on-demand", "tools/list", nil)
	var forcedRes struct {
		Tools []MCPTool `json:"tools"`
	}
	_ = json.Unmarshal(forcedResp.Result, &forcedRes)
	if len(forcedRes.Tools) != 2 || forcedRes.Tools[0].Name != "find_tools" || forcedRes.Tools[1].Name != "call_tool" {
		t.Fatalf("expected [find_tools, call_tool] under ?tools=on-demand, got %+v", forcedRes.Tools)
	}

	// 4. Direct tools/call invokes upstream SSE server cleanly.
	directCall := callHubRPC(t, h, "", "tools/call", map[string]any{
		"name":      "fs__read_file",
		"arguments": map[string]any{"path": "/etc/hosts"},
	})
	if directCall.Error != nil {
		t.Fatalf("direct tools/call failed: %+v", directCall.Error)
	}
	if !strings.Contains(string(directCall.Result), "executed read_file") || !strings.Contains(string(directCall.Result), "/etc/hosts") {
		t.Fatalf("unexpected direct tools/call result: %s", string(directCall.Result))
	}
}

func TestAutoToolsOnDemandEnglishAndCJKSearchAndCallDispatch(t *testing.T) {
	// Create 24 tools across 2 upstream servers (> 10 threshold) to verify automatic Tools-on-Demand,
	// EN + CJK tokenization/ranking, top 5 full schemas + up to 15 compact summaries, and call_tool dispatch.
	webTools := []MCPTool{
		{Name: "web_search", Description: "使用搜索引擎实时搜索网页资讯和百科知识", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)},
		{Name: "fetch_webpage", Description: "抓取网页正文并提取可读文本内容", InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"}}}`)},
		{Name: "image_search", Description: "搜索网页图片与视觉素材", InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)},
		{Name: "news_search", Description: "检索最新科技与财经新闻网页", InputSchema: json.RawMessage(`{"type":"object","properties":{"topic":{"type":"string"}}}`)},
		{Name: "translate_text", Description: "中英文多语言机器翻译工具", InputSchema: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}}}`)},
		{Name: "weather_forecast", Description: "查询城市实时天气与未来七天预报", InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`)},
		{Name: "stock_quote", Description: "查询美股港股与A股实时行情价格", InputSchema: json.RawMessage(`{"type":"object","properties":{"symbol":{"type":"string"}}}`)},
		{Name: "wiki_lookup", Description: "百科词条与学术网页知识检索", InputSchema: json.RawMessage(`{"type":"object","properties":{"term":{"type":"string"}}}`)},
		{Name: "rss_reader", Description: "订阅并解析网站 RSS 网页更新", InputSchema: json.RawMessage(`{"type":"object","properties":{"feed":{"type":"string"}}}`)},
		{Name: "domain_whois", Description: "查询域名 WHOIS 注册信息和 DNS 记录", InputSchema: json.RawMessage(`{"type":"object","properties":{"domain":{"type":"string"}}}`)},
		{Name: "pdf_extract", Description: "从网页 PDF 链接提取纯文本内容", InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"}}}`)},
		{Name: "url_shorten", Description: "将长网页链接压缩为短网址", InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"}}}`)},
	}

	devTools := []MCPTool{
		{Name: "search_issues", Description: "Search issues and bug reports in repositories", InputSchema: json.RawMessage(`{"type":"object","properties":{"repo":{"type":"string"},"q":{"type":"string"}}}`)},
		{Name: "create_issue", Description: "Open a new issue in a repository", InputSchema: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"}}}`)},
		{Name: "list_pull_requests", Description: "List open pull requests and related issue links", InputSchema: json.RawMessage(`{"type":"object","properties":{"repo":{"type":"string"}}}`)},
		{Name: "read_local_file", Description: "读取本地源代码文件与配置文件内容", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)},
		{Name: "write_local_file", Description: "写入或更新本地工作区文件内容", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)},
		{Name: "git_diff", Description: "Inspect git diff changes and commit patches", InputSchema: json.RawMessage(`{"type":"object","properties":{"ref":{"type":"string"}}}`)},
		{Name: "run_sql_query", Description: "Execute read-only SQL query on analytics database", InputSchema: json.RawMessage(`{"type":"object","properties":{"sql":{"type":"string"}}}`)},
		{Name: "docker_ps", Description: "List running Docker containers and ports", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)},
		{Name: "k8s_logs", Description: "Stream Kubernetes pod logs for debugging", InputSchema: json.RawMessage(`{"type":"object","properties":{"pod":{"type":"string"}}}`)},
		{Name: "sentry_events", Description: "Fetch Sentry crash reports and issue traces", InputSchema: json.RawMessage(`{"type":"object","properties":{"project":{"type":"string"}}}`)},
		{Name: "slack_post", Description: "Post notification message to Slack channel", InputSchema: json.RawMessage(`{"type":"object","properties":{"channel":{"type":"string"}}}`)},
		{Name: "jira_search", Description: "Search Jira tickets and sprint issues", InputSchema: json.RawMessage(`{"type":"object","properties":{"jql":{"type":"string"}}}`)},
	}

	webSrv := newMockMCPServer(t, webTools, false, "")
	devSrv := newMockMCPServer(t, devTools, false, "")

	plugin := NewMCPHubPlugin()
	h := plugintest.NewHarness(t, plugin.Handler(),
		plugintest.WithPermissions("http.route", "net.http_outbound", "kv.storage", "ui.slot"),
		plugintest.WithConfig(map[string]any{"on_demand_threshold": 10, "enabled": true}),
	)

	ctx := context.Background()
	for _, entry := range []struct{ name, u string }{
		{"web", webSrv.server.URL},
		{"github", devSrv.server.URL},
	} {
		resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
			PluginID: PluginID,
			ActionID: "add_server",
			FormValues: map[string]any{
				"server_name": entry.name,
				"server_url":  entry.u,
			},
		})
		if err != nil || resp.Toast == nil || resp.Toast.Tone != sdui.ToneSuccess {
			t.Fatalf("add server %s failed: err=%v resp=%+v", entry.name, err, resp)
		}
	}

	// 1. Automatic Tools-on-Demand (> 10 tools): tools/list returns ONLY find_tools + call_tool!
	listResp := callHubRPC(t, h, "", "tools/list", nil)
	if listResp.Error != nil {
		t.Fatalf("tools/list error: %+v", listResp.Error)
	}
	var listRes struct {
		Tools []MCPTool `json:"tools"`
	}
	if err := json.Unmarshal(listResp.Result, &listRes); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listRes.Tools) != 2 {
		t.Fatalf("expected automatic on-demand mode with 2 meta-tools, got %d: %+v", len(listRes.Tools), listRes.Tools)
	}
	if listRes.Tools[0].Name != "find_tools" || listRes.Tools[1].Name != "call_tool" {
		t.Fatalf("unexpected on-demand meta-tools: %+v", listRes.Tools)
	}

	// 2. English find_tools query -> name match ("github__search_issues") MUST outrank description-only matches!
	enResp := callHubRPC(t, h, "", "tools/call", map[string]any{
		"name":      "find_tools",
		"arguments": map[string]any{"query": "search issues"},
	})
	if enResp.Error != nil {
		t.Fatalf("English find_tools error: %+v", enResp.Error)
	}
	var enCall struct {
		StructuredContent SearchToolsResult `json:"structuredContent"`
	}
	if err := json.Unmarshal(enResp.Result, &enCall); err != nil {
		t.Fatalf("decode English find_tools result: %v", err)
	}
	if len(enCall.StructuredContent.Tools) == 0 {
		t.Fatalf("expected English find_tools matches, got none")
	}
	if enCall.StructuredContent.Tools[0].Name != "github__search_issues" {
		t.Fatalf("expected github__search_issues ranked #1 for 'search issues', got #1=%s (all=%+v)",
			enCall.StructuredContent.Tools[0].Name, enCall.StructuredContent.Tools)
	}

	// 3. Chinese CJK find_tools query -> "搜索网页" finds web__web_search & related Chinese-described tools!
	zhResp := callHubRPC(t, h, "", "tools/call", map[string]any{
		"name":      "find_tools",
		"arguments": map[string]any{"query": "搜索网页"},
	})
	if zhResp.Error != nil {
		t.Fatalf("Chinese find_tools error: %+v", zhResp.Error)
	}
	var zhCall struct {
		StructuredContent SearchToolsResult `json:"structuredContent"`
	}
	if err := json.Unmarshal(zhResp.Result, &zhCall); err != nil {
		t.Fatalf("decode Chinese find_tools result: %v", err)
	}
	if len(zhCall.StructuredContent.Tools) == 0 {
		t.Fatal("expected Chinese CJK find_tools matches for '搜索网页'")
	}
	if zhCall.StructuredContent.Tools[0].Name != "web__web_search" && zhCall.StructuredContent.Tools[0].Name != "web__image_search" {
		t.Fatalf("expected web search tool ranked #1 for '搜索网页', got %+v", zhCall.StructuredContent.Tools)
	}

	// 4. Broad/empty query verifies top 5 full schemas + up to 15 compact summaries cap (5 + 15 = 20 of 24)!
	allSearchResp := callHubRPC(t, h, "", "tools/call", map[string]any{
		"name":      "find_tools",
		"arguments": map[string]any{"query": ""},
	})
	var allCall struct {
		StructuredContent SearchToolsResult `json:"structuredContent"`
	}
	_ = json.Unmarshal(allSearchResp.Result, &allCall)
	if len(allCall.StructuredContent.Tools) != 5 {
		t.Fatalf("expected 5 full tool schemas, got %d", len(allCall.StructuredContent.Tools))
	}
	if len(allCall.StructuredContent.CompactSummaries) != 15 {
		t.Fatalf("expected 15 compact tool summaries, got %d", len(allCall.StructuredContent.CompactSummaries))
	}
	if allCall.StructuredContent.TotalTools != 24 {
		t.Fatalf("expected TotalTools=24, got %d", allCall.StructuredContent.TotalTools)
	}

	// 5. call_tool dispatches to upstream server and forwards arguments accurately!
	callResp := callHubRPC(t, h, "", "tools/call", map[string]any{
		"name": "call_tool",
		"arguments": map[string]any{
			"name":      "github__search_issues",
			"arguments": map[string]any{"repo": "mytoken/core", "q": "race"},
		},
	})
	if callResp.Error != nil {
		t.Fatalf("call_tool dispatch failed: %+v", callResp.Error)
	}
	if !strings.Contains(string(callResp.Result), "executed search_issues") || !strings.Contains(string(callResp.Result), "mytoken/core") {
		t.Fatalf("unexpected call_tool result: %s", string(callResp.Result))
	}

	// 6. Direct <server>__<tool> invocation ALSO works even in on-demand mode!
	directInOnDemand := callHubRPC(t, h, "", "tools/call", map[string]any{
		"name":      "web__weather_forecast",
		"arguments": map[string]any{"city": "Tokyo"},
	})
	if directInOnDemand.Error != nil {
		t.Fatalf("direct call in on-demand mode failed: %+v", directInOnDemand.Error)
	}
	if !strings.Contains(string(directInOnDemand.Result), "Tokyo") {
		t.Fatalf("unexpected direct call result: %s", string(directInOnDemand.Result))
	}

	// 7. Render Hub SDUI page and verify KPI + Hub URL are displayed.
	view, err := h.RenderUIView(ctx, sidecar.ViewRequest{Kind: "page", Route: "hub"})
	if err != nil || view.Root == nil {
		t.Fatalf("RenderUIView hub failed: err=%v view=%+v", err, view)
	}
	if findNodeByID(view.Root, "mh-hub-url-input") == nil {
		t.Fatal("expected copyable Hub URL node in SDUI page")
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
