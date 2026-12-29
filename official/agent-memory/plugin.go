package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID            = "mytoken-agent-memory"
	kvCollection        = "agent_memory_state"
	kvStoreKey          = "store"
	memoryMarkerStart   = "<mytoken_long_term_memory>"
	memoryMarkerEnd     = "</mytoken_long_term_memory>"
	maxStoredMemories   = 500
	maxInjectedBytes    = 2400
	mcpProtocolVersion  = "2024-11-05"
)

// MemoryItem represents one persisted preference, project fact, or rule.
type MemoryItem struct {
	ID         string    `json:"id"`
	Scope      string    `json:"scope"` // preference | project | fact
	Content    string    `json:"content"`
	Tags       []string  `json:"tags,omitempty"`
	Source     string    `json:"source,omitempty"` // manual | auto | mcp
	Pinned     bool      `json:"pinned"`
	HitCount   int64     `json:"hit_count"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// MemoryConfig controls injection and auto-extraction behavior.
type MemoryConfig struct {
	Enabled      bool    `json:"enabled"`
	AutoExtract  bool    `json:"auto_extract"`
	TopK         int     `json:"top_k"`
	MinScore     float64 `json:"min_score"`
	IncludePinned bool   `json:"include_pinned"`
}

// MemoryState is persisted to plugin KV storage.
type MemoryState struct {
	Config         MemoryConfig `json:"config"`
	Memories       []MemoryItem `json:"memories"`
	TotalInjects   int64        `json:"total_injects"`
	AutoExtracted  int64        `json:"auto_extracted"`
}

func defaultMemoryState() MemoryState {
	return MemoryState{
		Config: MemoryConfig{
			Enabled:       true,
			AutoExtract:   true,
			TopK:          5,
			MinScore:      0.12,
			IncludePinned: true,
		},
	}
}

// ScoredMemory pairs a memory item with its retrieval relevance score.
type ScoredMemory struct {
	Item  MemoryItem `json:"item"`
	Score float64    `json:"score"`
}

// AgentMemoryPlugin implements GatewayHook, HTTPHandler (MCP + REST), and UIHandler.
type AgentMemoryPlugin struct {
	mu           sync.RWMutex
	state        MemoryState
	loaded       bool
	searchQuery  string
	searchResult []ScoredMemory
	nowFn        func() time.Time
}

// NewAgentMemoryPlugin creates a new AgentMemoryPlugin.
func NewAgentMemoryPlugin() *AgentMemoryPlugin {
	return &AgentMemoryPlugin{
		state: defaultMemoryState(),
		nowFn: time.Now,
	}
}

// Handler wires the Sidecar SDK capabilities.
func (p *AgentMemoryPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Hook: p,
		HTTP: p,
		UI:   p,
		OnInit: func(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
			p.ensureLoaded(ctx, host)
			p.applyBootstrapConfig(cfg)
			return nil
		},
		OnHealth: func(context.Context) error { return nil },
	}
}

func (p *AgentMemoryPlugin) applyBootstrapConfig(raw map[string]any) {
	if len(raw) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if b, ok := raw["enabled"].(bool); ok {
		p.state.Config.Enabled = b
	}
	if b, ok := raw["auto_extract"].(bool); ok {
		p.state.Config.AutoExtract = b
	}
	if n, ok := asInt(raw["top_k"]); ok && n >= 1 && n <= 20 {
		p.state.Config.TopK = n
	}
}

func (p *AgentMemoryPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	p.mu.RLock()
	if p.loaded {
		p.mu.RUnlock()
		return
	}
	p.mu.RUnlock()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loaded {
		return
	}
	p.loaded = true
	if host == nil {
		return
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollection, kvStoreKey); err == nil && found && len(raw) > 0 {
		var saved MemoryState
		if json.Unmarshal(raw, &saved) == nil {
			if saved.Config.TopK <= 0 {
				saved.Config.TopK = 5
			}
			if saved.Config.MinScore <= 0 {
				saved.Config.MinScore = 0.12
			}
			p.state = saved
		}
	}
}

func (p *AgentMemoryPlugin) persistState(ctx context.Context, host *sidecar.HostClient) error {
	if host == nil {
		return nil
	}
	p.mu.RLock()
	raw, err := json.Marshal(p.state)
	p.mu.RUnlock()
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvStoreKey, raw, nil, 0)
	return err
}

// AddMemory stores or deduplicates a memory entry and persists to KV.
func (p *AgentMemoryPlugin) AddMemory(ctx context.Context, host *sidecar.HostClient, scope, content string, tags []string, pinned bool, source string) (MemoryItem, bool, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return MemoryItem{}, false, errors.New("记忆内容不能为空")
	}
	scope = normalizeScope(scope)
	if source == "" {
		source = "manual"
	}
	cleanTags := normalizeTags(tags)
	now := p.nowFn().UTC()

	p.mu.Lock()
	// Deduplicate by normalized content match.
	normNew := strings.ToLower(strings.Join(strings.Fields(content), " "))
	for i := range p.state.Memories {
		normCur := strings.ToLower(strings.Join(strings.Fields(p.state.Memories[i].Content), " "))
		if normCur == normNew {
			p.state.Memories[i].UpdatedAt = now
			if pinned {
				p.state.Memories[i].Pinned = true
			}
			if len(cleanTags) > 0 {
				p.state.Memories[i].Tags = mergeTags(p.state.Memories[i].Tags, cleanTags)
			}
			updated := p.state.Memories[i]
			p.mu.Unlock()
			_ = p.persistState(ctx, host)
			return updated, false, nil
		}
	}

	item := MemoryItem{
		ID:        shortHashID(content, now),
		Scope:     scope,
		Content:   content,
		Tags:      cleanTags,
		Source:    source,
		Pinned:    pinned,
		CreatedAt: now,
		UpdatedAt: now,
	}
	p.state.Memories = append([]MemoryItem{item}, p.state.Memories...)
	if source == "auto" {
		p.state.AutoExtracted++
	}
	if len(p.state.Memories) > maxStoredMemories {
		// Evict oldest unpinned entries first.
		p.evictOverflowLocked()
	}
	p.mu.Unlock()

	if err := p.persistState(ctx, host); err != nil {
		return item, true, err
	}
	return item, true, nil
}

func (p *AgentMemoryPlugin) evictOverflowLocked() {
	for len(p.state.Memories) > maxStoredMemories {
		victim := -1
		for i := len(p.state.Memories) - 1; i >= 0; i-- {
			if !p.state.Memories[i].Pinned {
				victim = i
				break
			}
		}
		if victim < 0 {
			victim = len(p.state.Memories) - 1
		}
		p.state.Memories = append(p.state.Memories[:victim], p.state.Memories[victim+1:]...)
	}
}

// DeleteMemory removes a memory entry by ID.
func (p *AgentMemoryPlugin) DeleteMemory(ctx context.Context, host *sidecar.HostClient, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("请输入要删除的记忆 ID")
	}
	p.mu.Lock()
	idx := -1
	for i, m := range p.state.Memories {
		if strings.EqualFold(m.ID, id) {
			idx = i
			break
		}
	}
	if idx < 0 {
		p.mu.Unlock()
		return fmt.Errorf("未找到记忆 ID: %s", id)
	}
	p.state.Memories = append(p.state.Memories[:idx], p.state.Memories[idx+1:]...)
	p.mu.Unlock()
	return p.persistState(ctx, host)
}

// SearchMemories ranks memories by N-gram cosine relevance + tag overlap + pinned boost.
func (p *AgentMemoryPlugin) SearchMemories(query string, topK int, minScore float64, includePinned bool) []ScoredMemory {
	if topK <= 0 {
		topK = 5
	}
	qVec := buildTextVector(query)

	p.mu.RLock()
	items := append([]MemoryItem(nil), p.state.Memories...)
	p.mu.RUnlock()

	var results []ScoredMemory
	for _, m := range items {
		hay := m.Content + " " + strings.Join(m.Tags, " ")
		score := 0.0
		if len(qVec) > 0 {
			score = cosineSim(qVec, buildTextVector(hay))
		}
		if m.Pinned && includePinned {
			if score < minScore {
				score = minScore + 0.15
			} else {
				score += 0.20
			}
		}
		if strings.TrimSpace(query) == "" || score >= minScore {
			results = append(results, ScoredMemory{Item: m, Score: math.Round(score*1000) / 1000})
		}
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].Item.Pinned != results[j].Item.Pinned && math.Abs(results[i].Score-results[j].Score) < 0.08 {
			return results[i].Item.Pinned
		}
		if results[i].Score != results[j].Score {
			return results[i].Score > results[j].Score
		}
		return results[i].Item.UpdatedAt.After(results[j].Item.UpdatedAt)
	})
	if len(results) > topK {
		results = results[:topK]
	}
	return results
}

// Evaluate implements sidecar.GatewayHook: auto-extracts user facts/preferences and injects top-K memories.
func (p *AgentMemoryPlugin) Evaluate(ctx context.Context, stage sidecar.HookStage, req *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	if stage != sidecar.HookOnRequest || req == nil {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	p.mu.RLock()
	cfg := p.state.Config
	p.mu.RUnlock()

	lastUser := extractLastUserText(req)
	if lastUser == "" {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	// 1. Optional automatic extraction of explicit user preferences & facts.
	var extractedCount int
	if cfg.AutoExtract {
		for _, cand := range extractExplicitMemories(lastUser) {
			if _, created, err := p.AddMemory(ctx, host, cand.scope, cand.content, cand.tags, false, "auto"); err == nil && created {
				extractedCount++
			}
		}
	}

	if !cfg.Enabled {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	// Skip if memory block was already injected upstream/by another hop.
	for _, sp := range req.System {
		if strings.Contains(sp.Text, memoryMarkerStart) {
			return &sidecar.HookDecision{Allow: true}, nil
		}
	}

	matches := p.SearchMemories(lastUser, cfg.TopK, cfg.MinScore, cfg.IncludePinned)
	if len(matches) == 0 {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	var sb strings.Builder
	sb.WriteString(memoryMarkerStart + "\n")
	sb.WriteString("Relevant long-term user preferences and project facts (apply silently when helpful):\n")
	hitIDs := make(map[string]bool, len(matches))
	injected := 0
	for _, m := range matches {
		line := fmt.Sprintf("- [%s] %s\n", m.Item.Scope, m.Item.Content)
		if sb.Len()+len(line)+len(memoryMarkerEnd)+2 > maxInjectedBytes {
			break
		}
		sb.WriteString(line)
		hitIDs[m.Item.ID] = true
		injected++
	}
	sb.WriteString(memoryMarkerEnd)
	if injected == 0 {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	// Update hit statistics.
	p.mu.Lock()
	p.state.TotalInjects++
	for i := range p.state.Memories {
		if hitIDs[p.state.Memories[i].ID] {
			p.state.Memories[i].HitCount++
		}
	}
	p.mu.Unlock()

	mut := *req
	mut.System = make([]sidecar.IRPart, 0, len(req.System)+1)
	mut.System = append(mut.System, req.System...)
	mut.System = append(mut.System, sidecar.IRPart{
		Kind: sidecar.PartText,
		Text: sb.String(),
	})

	decMeta := map[string]any{
		"memory_injected": injected,
	}
	if extractedCount > 0 {
		decMeta["memory_extracted"] = extractedCount
	}
	return &sidecar.HookDecision{
		Allow:      true,
		MutatedReq: &mut,
		Meta:       decMeta,
	}, nil
}

// ============================================================================
// HTTP & Streamable HTTP MCP Memory Server
// ============================================================================

// HandleHTTP serves Streamable HTTP MCP (/mcp) and REST (/memories, /search).
func (p *AgentMemoryPlugin) HandleHTTP(ctx context.Context, req sidecar.HTTPRequest) (*sidecar.HTTPResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	cleanPath := strings.TrimRight(strings.TrimSpace(req.Path), "/")
	if cleanPath == "" {
		cleanPath = "/"
	}

	switch {
	case cleanPath == "/mcp" || cleanPath == "/":
		return p.handleMCP(ctx, host, req), nil

	case cleanPath == "/memories" && req.Method == http.MethodGet:
		p.mu.RLock()
		items := append([]MemoryItem(nil), p.state.Memories...)
		p.mu.RUnlock()
		return jsonResp(http.StatusOK, map[string]any{"count": len(items), "memories": items}), nil

	case cleanPath == "/memories" && req.Method == http.MethodPost:
		var body struct {
			Scope   string   `json:"scope"`
			Content string   `json:"content"`
			Tags    []string `json:"tags"`
			Pinned  bool     `json:"pinned"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonResp(http.StatusBadRequest, map[string]any{"error": "invalid JSON body"}), nil
		}
		item, created, err := p.AddMemory(ctx, host, body.Scope, body.Content, body.Tags, body.Pinned, "api")
		if err != nil {
			return jsonResp(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return jsonResp(http.StatusOK, map[string]any{"created": created, "memory": item}), nil

	case strings.HasPrefix(cleanPath, "/memories/") && req.Method == http.MethodDelete:
		id := strings.TrimPrefix(cleanPath, "/memories/")
		if err := p.DeleteMemory(ctx, host, id); err != nil {
			return jsonResp(http.StatusNotFound, map[string]any{"error": err.Error()}), nil
		}
		return jsonResp(http.StatusOK, map[string]any{"deleted": id}), nil

	case cleanPath == "/search":
		q := parseQueryParam(req.Query, "q")
		res := p.SearchMemories(q, 10, 0.05, true)
		return jsonResp(http.StatusOK, map[string]any{"query": q, "results": res}), nil

	default:
		return jsonResp(http.StatusNotFound, map[string]any{"error": "route not found; use POST /mcp, GET/POST /memories, or GET /search?q=..."}), nil
	}
}

func (p *AgentMemoryPlugin) handleMCP(ctx context.Context, host *sidecar.HostClient, req sidecar.HTTPRequest) *sidecar.HTTPResponse {
	if req.Method == http.MethodGet {
		p.mu.RLock()
		count := len(p.state.Memories)
		p.mu.RUnlock()
		return jsonResp(http.StatusOK, map[string]any{
			"service":          PluginID,
			"protocol_version": mcpProtocolVersion,
			"memory_count":     count,
			"tools":            []string{"memory_search", "memory_add", "memory_delete"},
		})
	}
	if req.Method != http.MethodPost {
		return jsonResp(http.StatusMethodNotAllowed, map[string]any{"error": "use POST /mcp"})
	}
	var rpc struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(req.Body, &rpc); err != nil {
		return mcpErr(nil, -32700, "parse error")
	}

	switch rpc.Method {
	case "initialize":
		return mcpOK(rpc.ID, map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"serverInfo":      map[string]any{"name": PluginID, "version": "1.0.0"},
			"capabilities":    map[string]any{"tools": map[string]any{}},
		})

	case "tools/list":
		return mcpOK(rpc.ID, map[string]any{
			"tools": []map[string]any{
				{
					"name":        "memory_search",
					"description": "Search persisted user preferences and project facts across all AI clients.",
					"inputSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"query": map[string]any{"type": "string"},
							"top_k": map[string]any{"type": "integer"},
						},
						"required": []string{"query"},
					},
				},
				{
					"name":        "memory_add",
					"description": "Store a durable user preference, coding convention, or project fact.",
					"inputSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"content": map[string]any{"type": "string"},
							"scope":   map[string]any{"type": "string", "enum": []string{"preference", "project", "fact"}},
							"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"pinned":  map[string]any{"type": "boolean"},
						},
						"required": []string{"content"},
					},
				},
				{
					"name":        "memory_delete",
					"description": "Delete a stored long-term memory by ID.",
					"inputSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id": map[string]any{"type": "string"},
						},
						"required": []string{"id"},
					},
				},
			},
		})

	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(rpc.Params, &params); err != nil {
			return mcpErr(rpc.ID, -32602, "invalid params")
		}
		switch params.Name {
		case "memory_search":
			q := strVal(params.Arguments["query"])
			k, _ := asInt(params.Arguments["top_k"])
			if k <= 0 {
				k = 5
			}
			hits := p.SearchMemories(q, k, 0.05, true)
			raw, _ := json.Marshal(hits)
			return mcpToolText(rpc.ID, string(raw))

		case "memory_add":
			content := strVal(params.Arguments["content"])
			scope := strVal(params.Arguments["scope"])
			pinned, _ := params.Arguments["pinned"].(bool)
			var tags []string
			if rawTags, ok := params.Arguments["tags"].([]any); ok {
				for _, t := range rawTags {
					tags = append(tags, strVal(t))
				}
			}
			item, created, err := p.AddMemory(ctx, host, scope, content, tags, pinned, "mcp")
			if err != nil {
				return mcpErr(rpc.ID, -32602, err.Error())
			}
			raw, _ := json.Marshal(map[string]any{"created": created, "memory": item})
			return mcpToolText(rpc.ID, string(raw))

		case "memory_delete":
			id := strVal(params.Arguments["id"])
			if err := p.DeleteMemory(ctx, host, id); err != nil {
				return mcpErr(rpc.ID, -32602, err.Error())
			}
			return mcpToolText(rpc.ID, fmt.Sprintf(`{"deleted":%q}`, id))
		}
		return mcpErr(rpc.ID, -32601, "unknown tool: "+params.Name)

	default:
		return mcpErr(rpc.ID, -32601, "method not found: "+rpc.Method)
	}
}

func mcpOK(id json.RawMessage, result any) *sidecar.HTTPResponse {
	return jsonResp(http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func mcpToolText(id json.RawMessage, text string) *sidecar.HTTPResponse {
	return mcpOK(id, map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
	})
}

func mcpErr(id json.RawMessage, code int, msg string) *sidecar.HTTPResponse {
	return jsonResp(http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": msg},
	})
}

// ============================================================================
// Meso SDUI Memory Notebook Page
// ============================================================================

func (p *AgentMemoryPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))
	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *AgentMemoryPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch strings.TrimSpace(ev.ActionID) {
	case "save_memory_config":
		p.mu.Lock()
		if b, ok := ev.FormValues["enabled"].(bool); ok {
			p.state.Config.Enabled = b
		}
		if b, ok := ev.FormValues["auto_extract"].(bool); ok {
			p.state.Config.AutoExtract = b
		}
		if b, ok := ev.FormValues["include_pinned"].(bool); ok {
			p.state.Config.IncludePinned = b
		}
		if n, ok := asInt(ev.FormValues["top_k"]); ok && n >= 1 && n <= 20 {
			p.state.Config.TopK = n
		}
		if f, ok := asFloat(ev.FormValues["min_score"]); ok && f >= 0.01 && f <= 1.0 {
			p.state.Config.MinScore = f
		}
		p.mu.Unlock()
		_ = p.persistState(ctx, host)
		root := p.buildPage()
		return sdui.Response(&root).WithToast("长期记忆检索配置已保存", sdui.ToneSuccess), nil

	case "add_memory":
		content := strVal(ev.FormValues["new_content"])
		scope := strVal(ev.FormValues["new_scope"])
		tagsRaw := strVal(ev.FormValues["new_tags"])
		pinned, _ := ev.FormValues["new_pinned"].(bool)
		var tags []string
		for _, t := range strings.FieldsFunc(tagsRaw, func(r rune) bool { return r == ',' || r == ' ' || r == '，' }) {
			if s := strings.TrimSpace(t); s != "" {
				tags = append(tags, s)
			}
		}
		item, created, err := p.AddMemory(ctx, host, scope, content, tags, pinned, "manual")
		root := p.buildPage()
		if err != nil {
			return sdui.Response(&root).WithToast("保存记忆失败："+err.Error(), sdui.ToneDanger), nil
		}
		verb := "已新增记忆"
		if !created {
			verb = "已合并更新记忆"
		}
		return sdui.Response(&root).WithToast(verb+" ("+item.ID+")", sdui.ToneSuccess), nil

	case "delete_memory":
		id := strVal(ev.FormValues["delete_id"])
		err := p.DeleteMemory(ctx, host, id)
		root := p.buildPage()
		if err != nil {
			return sdui.Response(&root).WithToast(err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast("已删除记忆 "+id, sdui.ToneNeutral), nil

	case "search_memory":
		q := strVal(ev.FormValues["search_query"])
		hits := p.SearchMemories(q, 10, 0.05, true)
		p.mu.Lock()
		p.searchQuery = q
		p.searchResult = hits
		p.mu.Unlock()
		root := p.buildPage()
		return sdui.Response(&root).WithToast(fmt.Sprintf("检索到 %d 条相关记忆", len(hits)), sdui.ToneAccent), nil
	}

	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *AgentMemoryPlugin) GetPatches(context.Context) ([]sdui.UIPatch, error) { return nil, nil }

func (p *AgentMemoryPlugin) buildPage() sdui.UINode {
	p.mu.RLock()
	st := p.state
	memories := append([]MemoryItem(nil), st.Memories...)
	q := p.searchQuery
	hits := append([]ScoredMemory(nil), p.searchResult...)
	p.mu.RUnlock()

	pinnedCount := 0
	for _, m := range memories {
		if m.Pinned {
			pinnedCount++
		}
	}

	kpis := sdui.Grid(4,
		sdui.KpiMetric("长期记忆条目", fmt.Sprintf("%d", len(memories)), fmt.Sprintf("置顶常驻 %d 条", pinnedCount), sdui.ToneAccent),
		sdui.KpiMetric("跨客户端自动注入", fmt.Sprintf("%d", st.TotalInjects), "Claude Code / Codex / Cursor 共享", sdui.ToneSuccess),
		sdui.KpiMetric("自动提炼沉淀", fmt.Sprintf("%d", st.AutoExtracted), "从对话偏好中无感提取", sdui.ToneWarning),
		sdui.KpiMetric("MCP Memory 端点", "就绪", "/api/v1/plugins/"+PluginID+"/http/mcp", sdui.ToneNeutral),
	).WithID("mem-kpi-grid")

	cfgCard := sdui.MesoCard("跨客户端记忆策略",
		sdui.SettingRow("启用请求前自动检索注入", "根据当前提问自动检索 Top-K 记忆并注入系统上下文",
			sdui.Switch("enabled", st.Config.Enabled).WithID("mem-enabled-sw")),
		sdui.Divider(),
		sdui.SettingRow("自动提炼个人偏好与项目事实", "识别「记住… / 以后请… / remember that…」等显式指令自动沉淀",
			sdui.Switch("auto_extract", st.Config.AutoExtract).WithID("mem-auto-sw")),
		sdui.Divider(),
		sdui.SettingRow("始终携带置顶记忆 · Top-K · 相关性阈值", "防止无关记忆污染上下文窗口",
			sdui.Row(
				sdui.Switch("include_pinned", st.Config.IncludePinned).WithID("mem-pin-sw"),
				sdui.Input("top_k", "5", strconv.Itoa(st.Config.TopK)).WithProp("width", 72).WithID("mem-topk"),
				sdui.Input("min_score", "0.12", fmt.Sprintf("%.2f", st.Config.MinScore)).WithProp("width", 80).WithID("mem-minscore"),
				sdui.Button("保存策略", "save_memory_config", sdui.ToneAccent).WithID("mem-save-cfg"),
			).WithProp("gap", 8),
		),
	).WithID("mem-cfg-card")

	editCard := sdui.MesoCard("记忆笔记管理（手动写入 / 检索测试 / 删除）",
		sdui.SettingRow("新增长期记忆", "支持个人偏好、代码规范或项目架构事实",
			sdui.Row(
				sdui.Select("new_scope", []string{"preference", "project", "fact"}, "preference").WithID("mem-new-scope"),
				sdui.Input("new_content", "如：回答一律用中文，Go 项目要求 CGO_ENABLED=0", "").WithProp("width", 300).WithID("mem-new-content"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("标签（逗号分隔）与置顶开关", "置顶记忆将在每次跨客户端对话中优先注入",
			sdui.Row(
				sdui.Input("new_tags", "go, coding, style", "").WithProp("width", 180).WithID("mem-new-tags"),
				sdui.Switch("new_pinned", false).WithID("mem-new-pin"),
				sdui.Button("添加记忆", "add_memory", sdui.ToneAccent).WithID("mem-add-btn"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Input("search_query", "输入提问测试召回效果…", q).WithProp("width", 220).WithID("mem-search-in"),
			sdui.Button("检索测试", "search_memory", sdui.ToneNeutral).WithID("mem-search-btn"),
			sdui.Spacer(0),
			sdui.Input("delete_id", "输入记忆 ID 删除", "").WithProp("width", 140).WithID("mem-del-in"),
			sdui.Button("删除", "delete_memory", sdui.ToneDanger).WithID("mem-del-btn"),
		).WithProp("gap", 8),
	).WithID("mem-edit-card")

	cols := []sdui.TableColumnSpec{
		{ID: "id", TitleZh: "ID", TitleEn: "ID", Width: 92, Renderer: "text"},
		{ID: "scope", TitleZh: "分类 / 状态", TitleEn: "Scope", Width: 115, Renderer: "text"},
		{ID: "content", TitleZh: "记忆内容", TitleEn: "Memory", Renderer: "text"},
		{ID: "meta", TitleZh: "标签 / 命中", TitleEn: "Tags / Hits", Width: 150, Renderer: "text"},
	}

	displayList := memories
	tableTitle := "已沉淀长期记忆库"
	if q != "" && len(hits) > 0 {
		tableTitle = fmt.Sprintf("检索「%s」命中结果 (%d 条)", q, len(hits))
		displayList = make([]MemoryItem, 0, len(hits))
		for _, h := range hits {
			displayList = append(displayList, h.Item)
		}
	}

	rows := make([]map[string]any, 0, len(displayList))
	for i, m := range displayList {
		if i >= 60 {
			break
		}
		scopeLabel := scopeZh(m.Scope)
		if m.Pinned {
			scopeLabel += " · 置顶"
		}
		tagStr := strings.Join(m.Tags, ",")
		if tagStr == "" {
			tagStr = m.Source
		}
		rows = append(rows, map[string]any{
			"id":      m.ID,
			"scope":   scopeLabel,
			"content": m.Content,
			"meta":    fmt.Sprintf("%s · 命中 %d", tagStr, m.HitCount),
		})
	}
	var tableNode sdui.UINode
	if len(rows) > 0 {
		tableNode = sdui.DataTable(cols, rows).WithID("mem-list-table")
	} else {
		tableNode = sdui.Text("记忆库为空；可在上方手动添加偏好/项目规范，或在对话中说「记住…」自动沉淀。").WithProp("muted", true)
	}
	listCard := sdui.MesoCard(tableTitle, tableNode).WithID("mem-list-card")

	return sdui.Column(kpis, cfgCard, editCard, listCard).WithID("agent-memory-root").WithProp("gap", 12)
}

// ============================================================================
// Extraction & Similarity Helpers
// ============================================================================

type extractedCand struct {
	scope   string
	content string
	tags    []string
}

func extractExplicitMemories(userText string) []extractedCand {
	var out []extractedCand
	for _, rawLine := range strings.Split(userText, "\n") {
		line := strings.TrimSpace(rawLine)
		if len([]rune(line)) < 6 || len([]rune(line)) > 240 {
			continue
		}
		lower := strings.ToLower(line)
		switch {
		case strings.HasPrefix(line, "记住："), strings.HasPrefix(line, "记住:"), strings.HasPrefix(line, "请记住"), strings.HasPrefix(line, "以后请"):
			out = append(out, extractedCand{scope: "preference", content: line, tags: []string{"auto"}})
		case strings.HasPrefix(lower, "remember that "), strings.HasPrefix(lower, "remember: "), strings.HasPrefix(lower, "always use "), strings.HasPrefix(lower, "prefer "):
			out = append(out, extractedCand{scope: "preference", content: line, tags: []string{"auto"}})
		case strings.Contains(lower, "our project uses ") || strings.Contains(lower, "my project uses ") || strings.Contains(line, "本项目使用") || strings.Contains(line, "我们的项目使用"):
			out = append(out, extractedCand{scope: "project", content: line, tags: []string{"project", "auto"}})
		}
	}
	return out
}

func extractLastUserText(req *sidecar.IRRequest) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if strings.EqualFold(req.Messages[i].Role, "user") {
			var sb strings.Builder
			for _, pt := range req.Messages[i].Parts {
				if pt.Text != "" {
					sb.WriteString(pt.Text)
				}
			}
			if s := strings.TrimSpace(sb.String()); s != "" {
				return s
			}
		}
	}
	return ""
}

func buildTextVector(text string) map[string]float64 {
	vec := make(map[string]float64)
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return vec
	}
	for _, tok := range strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len([]rune(tok)) >= 2 {
			vec["w:"+tok] += 1.5
		}
	}
	runes := []rune(lower)
	for i := 0; i+1 < len(runes); i++ {
		if unicode.IsSpace(runes[i]) || unicode.IsSpace(runes[i+1]) {
			continue
		}
		vec["bg:"+string(runes[i:i+2])] += 1.0
	}
	var norm float64
	for _, v := range vec {
		norm += v * v
	}
	if norm > 0 {
		inv := 1.0 / math.Sqrt(norm)
		for k, v := range vec {
			vec[k] = v * inv
		}
	}
	return vec
}

func cosineSim(a, b map[string]float64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	var dot float64
	for k, va := range a {
		if vb, ok := b[k]; ok {
			dot += va * vb
		}
	}
	return dot
}

func normalizeScope(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "project":
		return "project"
	case "fact":
		return "fact"
	default:
		return "preference"
	}
}

func scopeZh(s string) string {
	switch s {
	case "project":
		return "项目事实"
	case "fact":
		return "通用事实"
	default:
		return "个人偏好"
	}
}

func normalizeTags(tags []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, t := range tags {
		s := strings.ToLower(strings.TrimSpace(t))
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func mergeTags(a, b []string) []string {
	return normalizeTags(append(append([]string(nil), a...), b...))
}

func shortHashID(content string, now time.Time) string {
	sum := sha256.Sum256([]byte(content + "|" + strconv.FormatInt(now.UnixNano(), 10)))
	return "mem_" + hex.EncodeToString(sum[:4])
}

func parseQueryParam(rawQuery, key string) string {
	for _, pair := range strings.Split(rawQuery, "&") {
		k, v, ok := strings.Cut(pair, "=")
		if ok && k == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func jsonResp(status int, payload any) *sidecar.HTTPResponse {
	raw, _ := json.Marshal(payload)
	return &sidecar.HTTPResponse{
		Status:  status,
		Headers: map[string]string{"Content-Type": "application/json"},
		Body:    raw,
	}
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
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
		return n, err == nil
	default:
		return 0, false
	}
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	default:
		return 0, false
	}
}
