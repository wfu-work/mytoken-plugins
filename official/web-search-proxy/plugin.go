package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical identifier declared in manifest.json.
	PluginID = "mytoken-web-search"

	mcpProtocolVersion = "2025-03-26"

	httpBaseRoute = "/api/v1/plugins/mytoken-web-search/http"

	kvCollection = "web_search_proxy"
	kvKeyState   = "state"

	defaultMaxResults  = 5
	defaultHTTPTimeout = 20 * time.Second
)

// SearchState persists provider order, base URLs, key rotation pools, and real counters in KV.
type SearchState struct {
	DefaultProvider string           `json:"default_provider"`
	SearXNGURL      string           `json:"searxng_url"`
	MaxResults      int              `json:"max_results"`
	Providers       []ProviderConfig `json:"providers"`
	TotalSearches   int64            `json:"total_searches"`
	TotalFetches    int64            `json:"total_fetches"`
}

// WebSearchPlugin aggregates Tavily, Brave, Exa, and SearXNG with multi-key rotation & failover,
// and exposes SSRF-safe web_search and web_fetch over both HTTP and Streamable HTTP MCP.
type WebSearchPlugin struct {
	httpClient *http.Client
	fetcher    *WebFetcher
	nowFn      func() time.Time
	idSeq      atomic.Int64
	sessionSeq atomic.Int64

	mu             sync.RWMutex
	state          SearchState
	lastTestQuery  string
	lastTestResult *SearchResponse
	lastTestError  string
	loaded         bool
}

// NewWebSearchPlugin creates a WebSearchPlugin with default providers and strict SSRF fetcher.
func NewWebSearchPlugin() *WebSearchPlugin {
	return &WebSearchPlugin{
		httpClient: &http.Client{Timeout: defaultHTTPTimeout},
		fetcher:    NewWebFetcher(),
		nowFn:      func() time.Time { return time.Now().UTC() },
		state:      defaultSearchState(),
	}
}

func defaultSearchState() SearchState {
	return SearchState{
		DefaultProvider: ProviderTavily,
		MaxResults:      defaultMaxResults,
		Providers:       defaultProviderConfigs(""),
	}
}

// Handler wires WebSearchPlugin into sidecar.Server.
func (p *WebSearchPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		HTTP:   p,
		UI:     p,
		OnInit: p.OnInit,
		OnHealth: func(_ context.Context) error {
			return nil
		},
	}
}

// OnInit applies manifest config defaults and hydrates persisted providers & keys from KV.
func (p *WebSearchPlugin) OnInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	st := defaultSearchState()
	if cfg != nil {
		if dp := normalizeProviderName(asString(cfg["default_provider"])); dp != "" {
			st.DefaultProvider = dp
		}
		if su := strings.TrimSpace(asString(cfg["searxng_url"])); su != "" {
			st.SearXNGURL = su
			for i := range st.Providers {
				if st.Providers[i].Name == ProviderSearXNG {
					st.Providers[i].BaseURL = su
					st.Providers[i].Enabled = true
				}
			}
		}
		if mr, ok := asInt(cfg["max_results"]); ok && mr >= 1 {
			st.MaxResults = min(mr, maxAllowedResults)
		}
	}
	p.state = st
	p.loaded = false
	p.mu.Unlock()

	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// --- Multi-Provider Search with Round-Robin Key Rotation & Failover ---

// Search executes a web search using round-robin multi-key rotation, 429/401 cooldowns,
// and automatic failover across enabled providers in user priority order.
func (p *WebSearchPlugin) Search(
	ctx context.Context,
	host *sidecar.HostClient,
	query string,
	preferredProvider string,
	maxResults int,
) (*SearchResponse, error) {
	p.ensureLoaded(ctx, host)

	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("search query is required")
	}

	p.mu.RLock()
	if maxResults <= 0 {
		maxResults = p.state.MaxResults
	}
	if maxResults <= 0 {
		maxResults = defaultMaxResults
	}
	if maxResults > maxAllowedResults {
		maxResults = maxAllowedResults
	}
	order := p.orderedCandidateProvidersLocked(preferredProvider)
	p.mu.RUnlock()

	if len(order) == 0 {
		return nil, errors.New("no enabled search providers configured")
	}

	var attemptErrors []string
	startAll := time.Now()

	for _, provName := range order {
		if providerRequiresKey(provName) {
			resp, errs := p.tryKeyedProvider(ctx, host, provName, query, maxResults, startAll)
			if resp != nil {
				return resp, nil
			}
			attemptErrors = append(attemptErrors, errs...)
		} else {
			resp, err := p.tryKeylessProvider(ctx, host, provName, query, maxResults, startAll)
			if resp != nil {
				return resp, nil
			}
			if err != nil {
				attemptErrors = append(attemptErrors, fmt.Sprintf("%s: %v", provName, err))
			}
		}
	}

	p.persistCurrentState(ctx, host)
	if len(attemptErrors) == 0 {
		return nil, errors.New("all enabled providers lack active/non-cooling API keys or endpoints")
	}
	return nil, fmt.Errorf("all search providers failed: %s", strings.Join(attemptErrors, "; "))
}

func (p *WebSearchPlugin) tryKeyedProvider(
	ctx context.Context,
	host *sidecar.HostClient,
	provName string,
	query string,
	maxResults int,
	startAll time.Time,
) (*SearchResponse, []string) {
	now := p.nowFn()
	var (
		provSnap   ProviderConfig
		candidates []APIKeyEntry
		errs       []string
	)

	// Pick eligible non-cooling keys starting at round-robin cursor and advance cursor cleanly.
	p.mu.Lock()
	idx := p.findProviderIndexLocked(provName)
	if idx < 0 || !p.state.Providers[idx].Enabled || len(p.state.Providers[idx].Keys) == 0 {
		p.mu.Unlock()
		return nil, []string{fmt.Sprintf("%s: no API keys configured", provName)}
	}
	prov := &p.state.Providers[idx]
	provSnap = cloneProvider(*prov)
	nKeys := len(prov.Keys)
	startIdx := prov.NextKeyIdx % nKeys
	if startIdx < 0 {
		startIdx = 0
	}
	selectedFirst := false
	for offset := 0; offset < nKeys; offset++ {
		kIdx := (startIdx + offset) % nKeys
		k := prov.Keys[kIdx]
		if !k.Enabled || strings.TrimSpace(k.Key) == "" {
			continue
		}
		if !k.CooldownUntil.IsZero() && now.Before(k.CooldownUntil) {
			continue
		}
		if !selectedFirst {
			// Advance round-robin pointer past the first chosen healthy key.
			prov.NextKeyIdx = (kIdx + 1) % nKeys
			selectedFirst = true
		}
		candidates = append(candidates, k)
	}
	p.mu.Unlock()

	if len(candidates) == 0 {
		return nil, []string{fmt.Sprintf("%s: all API keys are disabled or in cooldown", provName)}
	}

	for _, keyEnt := range candidates {
		items, err := executeProviderSearch(ctx, p.httpClient, provSnap, keyEnt.Key, query, maxResults)
		callNow := p.nowFn()
		if err == nil {
			p.recordKeySuccess(provName, keyEnt.ID, callNow)
			p.persistCurrentState(ctx, host)
			if host != nil {
				_ = host.Log(ctx, "info", fmt.Sprintf("web_search ok provider=%s key=%s results=%d", provName, keyEnt.Label, len(items)))
			}
			return &SearchResponse{
				Query:     query,
				Provider:  provName,
				KeyLabel:  keyEnt.Label,
				Results:   items,
				LatencyMs: max(int64(1), time.Since(startAll).Milliseconds()),
			}, nil
		}

		cd := cooldownForError(err)
		p.recordKeyFailure(provName, keyEnt.ID, callNow, cd, err.Error())
		errs = append(errs, fmt.Sprintf("%s[%s]: %v", provName, keyEnt.Label, err))
	}

	return nil, errs
}

func (p *WebSearchPlugin) tryKeylessProvider(
	ctx context.Context,
	host *sidecar.HostClient,
	provName string,
	query string,
	maxResults int,
	startAll time.Time,
) (*SearchResponse, error) {
	p.mu.RLock()
	idx := p.findProviderIndexLocked(provName)
	if idx < 0 || !p.state.Providers[idx].Enabled {
		p.mu.RUnlock()
		return nil, errors.New("provider disabled")
	}
	provSnap := cloneProvider(p.state.Providers[idx])
	p.mu.RUnlock()

	if strings.TrimSpace(provSnap.BaseURL) == "" {
		return nil, errors.New("base URL not configured")
	}

	apiKey := ""
	keyLabel := ""
	if len(provSnap.Keys) > 0 {
		for _, k := range provSnap.Keys {
			if k.Enabled && strings.TrimSpace(k.Key) != "" {
				apiKey = k.Key
				keyLabel = k.Label
				break
			}
		}
	}

	items, err := executeProviderSearch(ctx, p.httpClient, provSnap, apiKey, query, maxResults)
	if err != nil {
		p.mu.Lock()
		if i := p.findProviderIndexLocked(provName); i >= 0 {
			p.state.Providers[i].ErrorCount++
			p.state.Providers[i].LastError = err.Error()
		}
		p.mu.Unlock()
		return nil, err
	}

	p.mu.Lock()
	if i := p.findProviderIndexLocked(provName); i >= 0 {
		p.state.Providers[i].SuccessCount++
		p.state.Providers[i].LastError = ""
	}
	p.state.TotalSearches++
	p.mu.Unlock()
	p.persistCurrentState(ctx, host)

	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("web_search ok provider=%s results=%d", provName, len(items)))
	}
	return &SearchResponse{
		Query:     query,
		Provider:  provName,
		KeyLabel:  keyLabel,
		Results:   items,
		LatencyMs: max(int64(1), time.Since(startAll).Milliseconds()),
	}, nil
}

func (p *WebSearchPlugin) recordKeySuccess(provName, keyID string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.TotalSearches++
	idx := p.findProviderIndexLocked(provName)
	if idx < 0 {
		return
	}
	prov := &p.state.Providers[idx]
	prov.SuccessCount++
	prov.LastError = ""
	for i := range prov.Keys {
		if prov.Keys[i].ID == keyID {
			prov.Keys[i].SuccessCount++
			prov.Keys[i].LastUsedAt = now
			prov.Keys[i].LastError = ""
			prov.Keys[i].CooldownUntil = time.Time{}
			break
		}
	}
}

func (p *WebSearchPlugin) recordKeyFailure(provName, keyID string, now time.Time, cooldown time.Duration, errMsg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	idx := p.findProviderIndexLocked(provName)
	if idx < 0 {
		return
	}
	prov := &p.state.Providers[idx]
	prov.ErrorCount++
	prov.LastError = errMsg
	for i := range prov.Keys {
		if prov.Keys[i].ID == keyID {
			prov.Keys[i].ErrorCount++
			prov.Keys[i].LastUsedAt = now
			prov.Keys[i].LastError = errMsg
			if cooldown > 0 {
				prov.Keys[i].CooldownUntil = now.Add(cooldown)
			}
			break
		}
	}
}

func (p *WebSearchPlugin) orderedCandidateProvidersLocked(preferred string) []string {
	enabled := make([]ProviderConfig, 0, len(p.state.Providers))
	for _, pr := range p.state.Providers {
		if pr.Enabled {
			enabled = append(enabled, pr)
		}
	}
	sort.SliceStable(enabled, func(i, j int) bool {
		if enabled[i].Priority != enabled[j].Priority {
			return enabled[i].Priority < enabled[j].Priority
		}
		return enabled[i].Name < enabled[j].Name
	})

	first := normalizeProviderName(preferred)
	if first == "" {
		first = normalizeProviderName(p.state.DefaultProvider)
	}

	var out []string
	added := map[string]bool{}
	if first != "" {
		for _, pr := range enabled {
			if pr.Name == first {
				out = append(out, pr.Name)
				added[pr.Name] = true
				break
			}
		}
	}
	for _, pr := range enabled {
		if !added[pr.Name] {
			out = append(out, pr.Name)
			added[pr.Name] = true
		}
	}
	return out
}

func (p *WebSearchPlugin) findProviderIndexLocked(name string) int {
	for i := range p.state.Providers {
		if p.state.Providers[i].Name == name {
			return i
		}
	}
	return -1
}

// --- HTTP & Streamable HTTP MCP Endpoints (sidecar.HTTPHandler) ---

type mcpEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *mcpError       `json:"error,omitempty"`
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

var webProxyMCPTools = []map[string]any{
	{
		"name":        "web_search",
		"description": "Search the live web via configured search providers (Tavily, Brave, Exa, SearXNG) with automatic multi-key rotation and failover.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "Search query string",
				},
				"provider": map[string]any{
					"type":        "string",
					"enum":        []string{ProviderTavily, ProviderBrave, ProviderExa, ProviderSearXNG},
					"description": "Optional preferred provider override",
				},
				"max_results": map[string]any{
					"type":        "integer",
					"description": "Maximum number of search results (1-20)",
				},
			},
			"required": []string{"query"},
		},
	},
	{
		"name":        "web_fetch",
		"description": "Fetch a public HTTP/HTTPS web page with strict SSRF protection and extract clean readable text bounded to 32 KB.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{
					"type":        "string",
					"description": "Public http:// or https:// URL to fetch",
				},
				"max_bytes": map[string]any{
					"type":        "integer",
					"description": "Optional max UTF-8 output bytes (capped at 32768)",
				},
			},
			"required": []string{"url"},
		},
	},
}

// HandleHTTP exposes JSON HTTP (/search, /fetch) and Streamable HTTP MCP (/mcp) endpoints.
func (p *WebSearchPlugin) HandleHTTP(ctx context.Context, req sidecar.HTTPRequest) (*sidecar.HTTPResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	cleanPath := strings.TrimRight(strings.TrimSpace(req.Path), "/")
	if cleanPath == "" {
		cleanPath = "/"
	}

	switch cleanPath {
	case "/search":
		return p.handleHTTPSearch(ctx, host, req), nil
	case "/fetch":
		return p.handleHTTPFetch(ctx, host, req), nil
	case "/mcp":
		return p.handleHTTPMCP(ctx, host, req), nil
	case "/":
		return jsonResp(http.StatusOK, map[string]any{
			"service":   PluginID,
			"endpoints": []string{"/search", "/fetch", "/mcp"},
		}), nil
	default:
		return jsonResp(http.StatusNotFound, map[string]any{
			"error": "unknown route; available routes: /search, /fetch, /mcp",
		}), nil
	}
}

func (p *WebSearchPlugin) handleHTTPSearch(ctx context.Context, host *sidecar.HostClient, req sidecar.HTTPRequest) *sidecar.HTTPResponse {
	var (
		query      string
		provider   string
		maxResults int
	)
	switch req.Method {
	case http.MethodGet:
		vals, _ := url.ParseQuery(req.Query)
		query = vals.Get("q")
		if query == "" {
			query = vals.Get("query")
		}
		provider = vals.Get("provider")
		if mr, err := strconv.Atoi(vals.Get("max_results")); err == nil {
			maxResults = mr
		}
	case http.MethodPost:
		var body struct {
			Query      string `json:"query"`
			Q          string `json:"q"`
			Provider   string `json:"provider"`
			MaxResults int    `json:"max_results"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonResp(http.StatusBadRequest, map[string]any{"error": "invalid JSON body: " + err.Error()})
		}
		query = body.Query
		if query == "" {
			query = body.Q
		}
		provider = body.Provider
		maxResults = body.MaxResults
	default:
		return jsonResp(http.StatusMethodNotAllowed, map[string]any{"error": "use GET or POST /search"})
	}

	if strings.TrimSpace(query) == "" {
		return jsonResp(http.StatusBadRequest, map[string]any{"error": "query is required"})
	}

	res, err := p.Search(ctx, host, query, provider, maxResults)
	if err != nil {
		return jsonResp(http.StatusBadGateway, map[string]any{"error": err.Error()})
	}
	return jsonResp(http.StatusOK, res)
}

func (p *WebSearchPlugin) handleHTTPFetch(ctx context.Context, host *sidecar.HostClient, req sidecar.HTTPRequest) *sidecar.HTTPResponse {
	var (
		targetURL string
		maxBytes  int
	)
	switch req.Method {
	case http.MethodGet:
		vals, _ := url.ParseQuery(req.Query)
		targetURL = vals.Get("url")
		if mb, err := strconv.Atoi(vals.Get("max_bytes")); err == nil {
			maxBytes = mb
		}
	case http.MethodPost:
		var body struct {
			URL      string `json:"url"`
			MaxBytes int    `json:"max_bytes"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonResp(http.StatusBadRequest, map[string]any{"error": "invalid JSON body: " + err.Error()})
		}
		targetURL = body.URL
		maxBytes = body.MaxBytes
	default:
		return jsonResp(http.StatusMethodNotAllowed, map[string]any{"error": "use GET or POST /fetch"})
	}

	if strings.TrimSpace(targetURL) == "" {
		return jsonResp(http.StatusBadRequest, map[string]any{"error": "url is required"})
	}

	res, err := p.doFetch(ctx, host, targetURL, maxBytes)
	if err != nil {
		switch {
		case errors.Is(err, ErrSSRFBlocked):
			return jsonResp(http.StatusForbidden, map[string]any{"error": err.Error()})
		case errors.Is(err, ErrInvalidFetchURL):
			return jsonResp(http.StatusBadRequest, map[string]any{"error": err.Error()})
		default:
			return jsonResp(http.StatusBadGateway, map[string]any{"error": err.Error()})
		}
	}
	return jsonResp(http.StatusOK, res)
}

func (p *WebSearchPlugin) doFetch(ctx context.Context, host *sidecar.HostClient, targetURL string, maxBytes int) (*FetchResult, error) {
	res, err := p.fetcher.Fetch(ctx, targetURL, maxBytes)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.state.TotalFetches++
	p.mu.Unlock()
	p.persistCurrentState(ctx, host)
	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("web_fetch ok url=%s status=%d bytes=%d truncated=%v", res.FinalURL, res.StatusCode, res.Bytes, res.Truncated))
	}
	return res, nil
}

func (p *WebSearchPlugin) handleHTTPMCP(ctx context.Context, host *sidecar.HostClient, req sidecar.HTTPRequest) *sidecar.HTTPResponse {
	if req.Method == http.MethodOptions {
		return &sidecar.HTTPResponse{Status: http.StatusNoContent, Headers: map[string]string{"Allow": "POST, OPTIONS"}}
	}
	if req.Method != http.MethodPost {
		return jsonResp(http.StatusMethodNotAllowed, map[string]any{"error": "use POST /mcp for Streamable HTTP MCP"})
	}

	trimmed := bytes.TrimSpace(req.Body)
	if len(trimmed) == 0 {
		return mcpErrResp(http.StatusBadRequest, nil, -32700, "empty JSON-RPC payload")
	}

	var rpcReq mcpEnvelope
	if err := json.Unmarshal(trimmed, &rpcReq); err != nil {
		return mcpErrResp(http.StatusBadRequest, nil, -32700, "parse error: "+err.Error())
	}
	if rpcReq.Method == "" {
		return mcpErrResp(http.StatusBadRequest, rpcReq.ID, -32600, "invalid request: method is required")
	}

	switch rpcReq.Method {
	case "notifications/initialized", "notifications/cancelled":
		return &sidecar.HTTPResponse{
			Status:  http.StatusAccepted,
			Headers: map[string]string{"Content-Type": "application/json; charset=utf-8"},
		}
	case "initialize":
		resp := mcpOKResp(rpcReq.ID, map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": PluginID, "version": "1.0.0"},
		})
		resp.Headers["Mcp-Session-Id"] = fmt.Sprintf("mt-web-%d", p.sessionSeq.Add(1))
		return resp
	case "ping":
		return mcpOKResp(rpcReq.ID, map[string]any{})
	case "tools/list":
		return mcpOKResp(rpcReq.ID, map[string]any{"tools": webProxyMCPTools})
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(rpcReq.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			return mcpErrResp(http.StatusOK, rpcReq.ID, -32602, "tools/call requires non-empty name")
		}
		switch strings.TrimSpace(params.Name) {
		case "web_search":
			var args struct {
				Query      string `json:"query"`
				Provider   string `json:"provider"`
				MaxResults int    `json:"max_results"`
			}
			if err := json.Unmarshal(params.Arguments, &args); err != nil || strings.TrimSpace(args.Query) == "" {
				return mcpErrResp(http.StatusOK, rpcReq.ID, -32602, "web_search requires arguments.query")
			}
			res, err := p.Search(ctx, host, args.Query, args.Provider, args.MaxResults)
			if err != nil {
				return mcpOKResp(rpcReq.ID, map[string]any{
					"content": []map[string]any{{"type": "text", "text": "web_search error: " + err.Error()}},
					"isError": true,
				})
			}
			pretty, _ := json.MarshalIndent(res, "", "  ")
			return mcpOKResp(rpcReq.ID, map[string]any{
				"content":           []map[string]any{{"type": "text", "text": string(pretty)}},
				"structuredContent": res,
				"isError":           false,
			})

		case "web_fetch":
			var args struct {
				URL      string `json:"url"`
				MaxBytes int    `json:"max_bytes"`
			}
			if err := json.Unmarshal(params.Arguments, &args); err != nil || strings.TrimSpace(args.URL) == "" {
				return mcpErrResp(http.StatusOK, rpcReq.ID, -32602, "web_fetch requires arguments.url")
			}
			res, err := p.doFetch(ctx, host, args.URL, args.MaxBytes)
			if err != nil {
				return mcpOKResp(rpcReq.ID, map[string]any{
					"content": []map[string]any{{"type": "text", "text": "web_fetch error: " + err.Error()}},
					"isError": true,
				})
			}
			header := res.Text
			if res.Title != "" {
				header = fmt.Sprintf("# %s\n\n%s", res.Title, res.Text)
			}
			return mcpOKResp(rpcReq.ID, map[string]any{
				"content":           []map[string]any{{"type": "text", "text": header}},
				"structuredContent": res,
				"isError":           false,
			})

		default:
			return mcpErrResp(http.StatusOK, rpcReq.ID, -32602, fmt.Sprintf("unknown tool %q", params.Name))
		}
	default:
		return mcpErrResp(http.StatusOK, rpcReq.ID, -32601, fmt.Sprintf("method %q not found", rpcReq.Method))
	}
}

// --- UIHandler (Meso SDUI Page /ext/mytoken-web-search/search) ---

func (p *WebSearchPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return []sdui.UIPatch{}, nil
}

func (p *WebSearchPlugin) RenderView(ctx context.Context, _ sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	root := p.buildSearchPage()
	return sdui.Response(&root), nil
}

func (p *WebSearchPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	action := strings.TrimSpace(ev.ActionID)
	switch {
	case action == "save_base_config":
		p.mu.Lock()
		if dp := normalizeProviderName(asString(ev.FormValues["default_provider"])); dp != "" {
			p.state.DefaultProvider = dp
		}
		if mr, ok := asInt(ev.FormValues["max_results"]); ok && mr >= 1 {
			p.state.MaxResults = min(mr, maxAllowedResults)
		}
		if su, ok := ev.FormValues["searxng_url"].(string); ok {
			trimmed := strings.TrimSpace(su)
			p.state.SearXNGURL = trimmed
			if idx := p.findProviderIndexLocked(ProviderSearXNG); idx >= 0 {
				p.state.Providers[idx].BaseURL = trimmed
				if trimmed != "" {
					p.state.Providers[idx].Enabled = true
				}
			}
		}
		p.mu.Unlock()
		p.persistCurrentState(ctx, host)
		root := p.buildSearchPage()
		return sdui.Response(&root).WithToast("基础搜索配置已保存", sdui.ToneSuccess), nil

	case action == "add_key":
		provName := normalizeProviderName(asString(ev.FormValues["key_provider"]))
		if provName == "" {
			provName = ProviderTavily
		}
		label := strings.TrimSpace(asString(ev.FormValues["key_label"]))
		secret := strings.TrimSpace(asString(ev.FormValues["key_secret"]))
		if secret == "" {
			root := p.buildSearchPage()
			return sdui.Response(&root).WithToast("请输入有效的 API Key", sdui.ToneWarning), nil
		}
		if label == "" {
			label = fmt.Sprintf("%s-key-%d", provName, p.idSeq.Add(1))
		}
		entry := APIKeyEntry{
			ID:      fmt.Sprintf("k-%d-%d", p.nowFn().UnixMilli(), p.idSeq.Add(1)),
			Label:   label,
			Key:     secret,
			Enabled: true,
		}
		p.mu.Lock()
		if idx := p.findProviderIndexLocked(provName); idx >= 0 {
			p.state.Providers[idx].Keys = append(p.state.Providers[idx].Keys, entry)
			p.state.Providers[idx].Enabled = true
		}
		p.mu.Unlock()
		p.persistCurrentState(ctx, host)
		root := p.buildSearchPage()
		return sdui.Response(&root).WithToast(fmt.Sprintf("已为 %s 添加密钥 %s", strings.ToUpper(provName), label), sdui.ToneSuccess), nil

	case strings.HasPrefix(action, "remove_key:"):
		rest := strings.TrimPrefix(action, "remove_key:")
		provName, keyID, ok := strings.Cut(rest, ":")
		if !ok {
			root := p.buildSearchPage()
			return sdui.Response(&root).WithToast("无效的删除请求", sdui.ToneWarning), nil
		}
		p.mu.Lock()
		if idx := p.findProviderIndexLocked(provName); idx >= 0 {
			kept := make([]APIKeyEntry, 0, len(p.state.Providers[idx].Keys))
			for _, k := range p.state.Providers[idx].Keys {
				if k.ID != keyID {
					kept = append(kept, k)
				}
			}
			p.state.Providers[idx].Keys = kept
		}
		p.mu.Unlock()
		p.persistCurrentState(ctx, host)
		root := p.buildSearchPage()
		return sdui.Response(&root).WithToast("已删除 API 密钥", sdui.ToneNeutral), nil

	case strings.HasPrefix(action, "toggle_provider:"):
		provName := normalizeProviderName(strings.TrimPrefix(action, "toggle_provider:"))
		var next bool
		p.mu.Lock()
		if idx := p.findProviderIndexLocked(provName); idx >= 0 {
			p.state.Providers[idx].Enabled = !p.state.Providers[idx].Enabled
			next = p.state.Providers[idx].Enabled
		}
		p.mu.Unlock()
		p.persistCurrentState(ctx, host)
		root := p.buildSearchPage()
		stateLbl := "已停用"
		if next {
			stateLbl = "已启用"
		}
		return sdui.Response(&root).WithToast(fmt.Sprintf("%s %s", strings.ToUpper(provName), stateLbl), sdui.ToneSuccess), nil

	case strings.HasPrefix(action, "promote_provider:"):
		provName := normalizeProviderName(strings.TrimPrefix(action, "promote_provider:"))
		p.mu.Lock()
		sort.SliceStable(p.state.Providers, func(i, j int) bool {
			return p.state.Providers[i].Priority < p.state.Providers[j].Priority
		})
		for i := range p.state.Providers {
			if p.state.Providers[i].Name == provName && i > 0 {
				p.state.Providers[i-1], p.state.Providers[i] = p.state.Providers[i], p.state.Providers[i-1]
				break
			}
		}
		for i := range p.state.Providers {
			p.state.Providers[i].Priority = i + 1
		}
		p.mu.Unlock()
		p.persistCurrentState(ctx, host)
		root := p.buildSearchPage()
		return sdui.Response(&root).WithToast("已提升 "+strings.ToUpper(provName)+" 容灾优先级", sdui.ToneSuccess), nil

	case action == "clear_cooldowns":
		p.mu.Lock()
		for i := range p.state.Providers {
			p.state.Providers[i].LastError = ""
			for j := range p.state.Providers[i].Keys {
				p.state.Providers[i].Keys[j].CooldownUntil = time.Time{}
				p.state.Providers[i].Keys[j].LastError = ""
			}
		}
		p.mu.Unlock()
		p.persistCurrentState(ctx, host)
		root := p.buildSearchPage()
		return sdui.Response(&root).WithToast("已清除所有密钥冷却状态", sdui.ToneSuccess), nil

	case action == "run_test_search":
		query := strings.TrimSpace(asString(ev.FormValues["test_query"]))
		preferred := normalizeProviderName(asString(ev.FormValues["test_provider"]))
		if query == "" {
			root := p.buildSearchPage()
			return sdui.Response(&root).WithToast("请输入测试搜索关键词", sdui.ToneWarning), nil
		}
		res, err := p.Search(ctx, host, query, preferred, 0)
		p.mu.Lock()
		p.lastTestQuery = query
		if err != nil {
			p.lastTestResult = nil
			p.lastTestError = err.Error()
		} else {
			p.lastTestResult = res
			p.lastTestError = ""
		}
		p.mu.Unlock()
		root := p.buildSearchPage()
		if err != nil {
			return sdui.Response(&root).WithToast("实时搜索失败："+err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast(fmt.Sprintf("%s 返回 %d 条结果 (%s)", strings.ToUpper(res.Provider), len(res.Results), sdui.FormatDurationIntMs(res.LatencyMs)), sdui.ToneSuccess), nil

	default:
		root := p.buildSearchPage()
		return sdui.Response(&root).WithToast("未知操作："+action, sdui.ToneWarning), nil
	}
}

func (p *WebSearchPlugin) buildSearchPage() sdui.UINode {
	p.mu.RLock()
	st := cloneSearchState(p.state)
	lastQuery := p.lastTestQuery
	lastErr := p.lastTestError
	var lastRes *SearchResponse
	if p.lastTestResult != nil {
		cp := *p.lastTestResult
		lastRes = &cp
	}
	p.mu.RUnlock()

	now := p.nowFn()
	enabledProviders := 0
	totalKeys := 0
	healthyKeys := 0
	coolingKeys := 0
	for _, pr := range st.Providers {
		if pr.Enabled {
			enabledProviders++
		}
		for _, k := range pr.Keys {
			totalKeys++
			if !k.Enabled {
				continue
			}
			if !k.CooldownUntil.IsZero() && now.Before(k.CooldownUntil) {
				coolingKeys++
			} else {
				healthyKeys++
			}
		}
	}

	coolTone := sdui.ToneSuccess
	if coolingKeys > 0 {
		coolTone = sdui.ToneWarning
	}

	kpiGrid := sdui.Grid(4,
		sdui.KpiMetric("已启用搜索商", fmt.Sprintf("%d / %d", enabledProviders, len(st.Providers)), "默认: "+strings.ToUpper(st.DefaultProvider), sdui.ToneAccent).WithID("ws-kpi-providers"),
		sdui.KpiMetric("可用 API 密钥", fmt.Sprintf("%d / %d", healthyKeys, totalKeys), "多密钥轮询池", sdui.ToneSuccess).WithID("ws-kpi-keys"),
		sdui.KpiMetric("冷却中密钥", fmt.Sprintf("%d", coolingKeys), "429 / 401 自动隔离", coolTone).WithID("ws-kpi-cooldown"),
		sdui.KpiMetric("累计搜索 / 抓取", fmt.Sprintf("%d / %d", st.TotalSearches, st.TotalFetches), "SSRF 防护已开启", sdui.ToneNeutral).WithID("ws-kpi-totals"),
	).WithID("ws-kpi-grid")

	endpointsCard := sdui.MesoCard("统一搜索与网页读取端点 (MCP & HTTP)",
		sdui.KeyValueRow("Streamable HTTP MCP 端点 (web_search + web_fetch)", httpBaseRoute+"/mcp").WithID("ws-mcp-url-kv"),
		sdui.KeyValueRow("HTTP 搜索接口", httpBaseRoute+"/search").WithID("ws-search-url-kv"),
		sdui.KeyValueRow("HTTP SSRF-Safe 网页抓取接口", httpBaseRoute+"/fetch").WithID("ws-fetch-url-kv"),
		sdui.Divider(),
		sdui.SettingRow("默认首选搜索商", "未指定 provider 时优先尝试该搜索商，失败后按优先级自动容灾",
			sdui.Select("default_provider", allProviderOrder, st.DefaultProvider).
				WithProp("value", st.DefaultProvider).
				WithID("ws-select-default-provider"),
		),
		sdui.Divider(),
		sdui.SettingRow("SearXNG 自建实例 URL", "例如 https://search.example.com（无需 API Key，支持 ?format=json）",
			sdui.Input("searxng_url", "https://searxng.example.com", st.SearXNGURL).
				WithProp("width", 320).
				WithID("ws-input-searxng-url"),
		),
		sdui.Divider(),
		sdui.SettingRow("默认最大返回条数", "单次 web_search 默认返回结果数 (1-20)",
			sdui.Input("max_results", "5", strconv.Itoa(st.MaxResults)).
				WithProp("width", 90).
				WithID("ws-input-max-results"),
		),
		sdui.Row(
			sdui.Spacer(0),
			sdui.Button("保存基础配置", "save_base_config", sdui.ToneAccent).WithID("ws-btn-save-base"),
		),
	).WithID("ws-endpoints-card").
		WithProp("subtitle", "聚合 Tavily / Brave / Exa / SearXNG，多密钥轮换容灾，内置私网/元数据 SSRF 防护").
		WithTone(sdui.ToneAccent)

	sort.SliceStable(st.Providers, func(i, j int) bool {
		return st.Providers[i].Priority < st.Providers[j].Priority
	})
	provRows := make([]sdui.UINode, 0, len(st.Providers))
	for i, pr := range st.Providers {
		statusPill := sdui.StatusPill("已停用", sdui.ToneNeutral)
		toggleLbl := "启用"
		if pr.Enabled {
			statusPill = sdui.StatusPill("已启用", sdui.ToneSuccess)
			toggleLbl = "停用"
		}
		meta := fmt.Sprintf("优先级 #%d · 密钥 %d 个 · 成功 %d / 失败 %d", pr.Priority, len(pr.Keys), pr.SuccessCount, pr.ErrorCount)
		if pr.Name == ProviderSearXNG {
			meta = fmt.Sprintf("优先级 #%d · 实例 %s · 成功 %d / 失败 %d", pr.Priority, nonEmptyOrDash(pr.BaseURL), pr.SuccessCount, pr.ErrorCount)
		}
		btns := []sdui.UINode{
			statusPill,
			sdui.Button(toggleLbl, "toggle_provider:"+pr.Name, sdui.ToneNeutral).WithID("ws-btn-toggle-" + pr.Name),
		}
		if i > 0 {
			btns = append(btns, sdui.Button("上移", "promote_provider:"+pr.Name, sdui.ToneNeutral).WithID("ws-btn-promote-"+pr.Name))
		}
		provRows = append(provRows, sdui.SettingRow(strings.ToUpper(pr.Name), meta, sdui.Row(btns...)))
	}
	providersCard := sdui.MesoCard("搜索商开关与容灾优先级", provRows...).WithID("ws-providers-card")

	keyCols := []sdui.TableColumnSpec{
		{ID: "provider", TitleZh: "搜索商", TitleEn: "Provider", Width: 95, Renderer: "text"},
		{ID: "label", TitleZh: "密钥名称", TitleEn: "Label", Width: 130, Renderer: "text"},
		{ID: "masked", TitleZh: "密钥掩码", TitleEn: "Masked Key", Width: 145, Renderer: "text"},
		{ID: "status", TitleZh: "状态 / 冷却", TitleEn: "Status", Width: 140, Renderer: "text"},
		{ID: "usage", TitleZh: "成功 / 失败", TitleEn: "OK / Err", Width: 105, Renderer: "text"},
		{ID: "last_err", TitleZh: "最近错误", TitleEn: "Last Error", Width: 220, Renderer: "text"},
	}
	var keyTableRows []map[string]any
	var keyDeleteBtns []sdui.UINode
	for _, pr := range st.Providers {
		for _, k := range pr.Keys {
			status := "可用"
			if !k.Enabled {
				status = "已停用"
			} else if !k.CooldownUntil.IsZero() && now.Before(k.CooldownUntil) {
				rem := int(k.CooldownUntil.Sub(now).Seconds())
				if rem < 1 {
					rem = 1
				}
				status = fmt.Sprintf("冷却中 (%ds)", rem)
			}
			keyTableRows = append(keyTableRows, map[string]any{
				"provider": strings.ToUpper(pr.Name),
				"label":    k.Label,
				"masked":   maskAPIKey(k.Key),
				"status":   status,
				"usage":    fmt.Sprintf("%d / %d", k.SuccessCount, k.ErrorCount),
				"last_err": nonEmptyOrDash(k.LastError),
			})
			if len(keyDeleteBtns) < 16 {
				keyDeleteBtns = append(keyDeleteBtns,
					sdui.Button("删除 "+pr.Name+"/"+k.Label, "remove_key:"+pr.Name+":"+k.ID, sdui.ToneDanger).
						WithID("ws-btn-del-key-"+k.ID),
				)
			}
		}
	}

	keyCardChildren := []sdui.UINode{
		sdui.Row(
			sdui.Select("key_provider", []string{ProviderTavily, ProviderBrave, ProviderExa, ProviderSearXNG}, ProviderTavily).
				WithProp("value", ProviderTavily).
				WithProp("label", "搜索商").
				WithID("ws-select-key-provider"),
			sdui.Input("key_label", "例如 primary / backup-1", "").
				WithProp("label", "密钥备注").
				WithProp("width", 160).
				WithID("ws-input-key-label"),
			sdui.SecretInput("key_secret", "输入 API Key").
				WithProp("label", "API Key").
				WithProp("width", 260).
				WithID("ws-input-key-secret"),
			sdui.Button("添加 API Key", "add_key", sdui.ToneAccent).WithID("ws-btn-add-key"),
			sdui.Button("清除全部冷却", "clear_cooldowns", sdui.ToneNeutral).WithID("ws-btn-clear-cooldowns"),
		).WithProp("wrap", true).WithProp("align", "end"),
	}
	if len(keyTableRows) == 0 {
		keyCardChildren = append(keyCardChildren, sdui.Text("尚未添加任何 API Key。支持为同一搜索商添加多把密钥自动轮询并在 429/401 时冷却切换。").WithProp("muted", true))
	} else {
		keyCardChildren = append(keyCardChildren, sdui.DataTable(keyCols, keyTableRows).WithID("ws-keys-table"))
		if len(keyDeleteBtns) > 0 {
			keyCardChildren = append(keyCardChildren, sdui.Row(keyDeleteBtns...).WithProp("wrap", true))
		}
	}
	keysCard := sdui.MesoCard("多密钥轮换池与冷却监控", keyCardChildren...).WithID("ws-keys-card")

	testChildren := []sdui.UINode{
		sdui.Row(
			sdui.Input("test_query", "输入实时搜索词进行端到端测试...", lastQuery).
				WithProp("width", 360).
				WithAction("run_test_search").
				WithID("ws-input-test-query"),
			sdui.Select("test_provider", []string{"auto", ProviderTavily, ProviderBrave, ProviderExa, ProviderSearXNG}, "auto").
				WithProp("value", "auto").
				WithProp("label", "搜索商").
				WithID("ws-select-test-provider"),
			sdui.Button("执行实时搜索", "run_test_search", sdui.ToneAccent).WithID("ws-btn-test-search"),
		).WithProp("wrap", true),
	}
	if lastErr != "" {
		testChildren = append(testChildren, sdui.Text("搜索失败："+lastErr).WithTone(sdui.ToneDanger))
	} else if lastRes != nil {
		testChildren = append(testChildren, sdui.Row(
			sdui.StatusPill(fmt.Sprintf("%s · %s · %d 条结果", strings.ToUpper(lastRes.Provider), sdui.FormatDurationIntMs(lastRes.LatencyMs), len(lastRes.Results)), sdui.ToneSuccess),
			sdui.Badge("Key: "+nonEmptyOrDash(lastRes.KeyLabel), sdui.ToneNeutral),
		))
		resCols := []sdui.TableColumnSpec{
			{ID: "title", TitleZh: "标题", TitleEn: "Title", Width: 220, Renderer: "text"},
			{ID: "url", TitleZh: "链接", TitleEn: "URL", Width: 240, Renderer: "text"},
			{ID: "snippet", TitleZh: "摘要", TitleEn: "Snippet", Width: 340, Renderer: "text"},
		}
		resRows := make([]map[string]any, 0, len(lastRes.Results))
		for _, item := range lastRes.Results {
			resRows = append(resRows, map[string]any{
				"title":   item.Title,
				"url":     item.URL,
				"snippet": item.Snippet,
			})
		}
		testChildren = append(testChildren, sdui.DataTable(resCols, resRows).WithID("ws-test-results-table"))
	}
	testCard := sdui.MesoCard("实时搜索测试", testChildren...).WithID("ws-test-card")

	return sdui.Column(kpiGrid, endpointsCard, providersCard, keysCard, testCard).WithID("ws-page-root").WithProp("gap", 12)
}

// --- KV Persistence & Helpers ---

func (p *WebSearchPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	p.mu.RLock()
	loaded := p.loaded
	p.mu.RUnlock()
	if loaded || host == nil {
		return
	}
	p.hydrateFromKV(ctx, host)
}

func (p *WebSearchPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	raw, _, found, err := host.KVGet(ctx, kvCollection, kvKeyState)
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loaded = true
	if !found || len(raw) == 0 {
		return
	}
	var saved SearchState
	if err := json.Unmarshal(raw, &saved); err != nil {
		return
	}
	if dp := normalizeProviderName(saved.DefaultProvider); dp != "" {
		p.state.DefaultProvider = dp
	}
	if strings.TrimSpace(saved.SearXNGURL) != "" {
		p.state.SearXNGURL = saved.SearXNGURL
	}
	if saved.MaxResults >= 1 {
		p.state.MaxResults = min(saved.MaxResults, maxAllowedResults)
	}
	if len(saved.Providers) > 0 {
		p.state.Providers = mergeDefaultProviders(saved.Providers, p.state.SearXNGURL)
	}
	p.state.TotalSearches = saved.TotalSearches
	p.state.TotalFetches = saved.TotalFetches
}

func mergeDefaultProviders(saved []ProviderConfig, searxngURL string) []ProviderConfig {
	byName := make(map[string]ProviderConfig, len(saved))
	for _, pr := range saved {
		if n := normalizeProviderName(pr.Name); n != "" {
			pr.Name = n
			byName[n] = cloneProvider(pr)
		}
	}
	defaults := defaultProviderConfigs(searxngURL)
	out := make([]ProviderConfig, 0, len(defaults))
	for _, def := range defaults {
		if existing, ok := byName[def.Name]; ok {
			if existing.BaseURL == "" && def.BaseURL != "" {
				existing.BaseURL = def.BaseURL
			}
			out = append(out, existing)
		} else {
			out = append(out, def)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Priority < out[j].Priority
	})
	return out
}

func (p *WebSearchPlugin) persistCurrentState(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	p.mu.RLock()
	snap := cloneSearchState(p.state)
	p.mu.RUnlock()
	b, err := json.Marshal(snap)
	if err != nil {
		return
	}
	_, _ = host.KVPut(ctx, kvCollection, kvKeyState, b, nil, 0)
}

func cloneSearchState(st SearchState) SearchState {
	cp := st
	cp.Providers = make([]ProviderConfig, len(st.Providers))
	for i, pr := range st.Providers {
		cp.Providers[i] = cloneProvider(pr)
	}
	return cp
}

func cloneProvider(pr ProviderConfig) ProviderConfig {
	cp := pr
	if pr.Keys != nil {
		cp.Keys = append([]APIKeyEntry(nil), pr.Keys...)
	} else {
		cp.Keys = []APIKeyEntry{}
	}
	return cp
}

func jsonResp(status int, payload any) *sidecar.HTTPResponse {
	b, _ := json.Marshal(payload)
	return &sidecar.HTTPResponse{
		Status: status,
		Headers: map[string]string{
			"Content-Type":  "application/json; charset=utf-8",
			"Cache-Control": "no-store",
		},
		Body: b,
	}
}

func mcpOKResp(id json.RawMessage, result any) *sidecar.HTTPResponse {
	raw, _ := json.Marshal(result)
	return jsonResp(http.StatusOK, mcpEnvelope{
		JSONRPC: "2.0",
		ID:      id,
		Result:  raw,
	})
}

func mcpErrResp(status int, id json.RawMessage, code int, msg string) *sidecar.HTTPResponse {
	return jsonResp(status, mcpEnvelope{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &mcpError{Code: code, Message: msg},
	})
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err == nil {
			return n, true
		}
	}
	return 0, false
}

func nonEmptyOrDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}
