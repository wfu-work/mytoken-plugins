package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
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
	PluginID = "mytoken-mcp-hub"

	defaultOnDemandThreshold = 10
	hubEndpointPath          = "/api/v1/plugins/mytoken-mcp-hub/http/hub"
	hubOnDemandEndpointPath  = "/api/v1/plugins/mytoken-mcp-hub/http/hub?tools=on-demand"

	kvCollection = "mcp_hub"
	kvKeyState   = "state"
)

// HubState persists hub routing settings and upstream MCP servers in plugin KV.
type HubState struct {
	Enabled           bool             `json:"enabled"`
	OnDemandThreshold int              `json:"on_demand_threshold"`
	Servers           []UpstreamServer `json:"servers"`
}

// MCPHubPlugin aggregates multiple upstream Streamable HTTP MCP servers with automatic Tools-on-Demand.
type MCPHubPlugin struct {
	upstream   *UpstreamClient
	nowFn      func() time.Time
	sessionSeq atomic.Int64
	idSeq      atomic.Int64

	mu               sync.RWMutex
	state            HubState
	lastSearchQuery  string
	lastSearchResult *SearchToolsResult
	loaded           bool
}

// NewMCPHubPlugin constructs a new MCPHubPlugin with default settings.
func NewMCPHubPlugin() *MCPHubPlugin {
	return &MCPHubPlugin{
		upstream: NewUpstreamClient(),
		nowFn:    func() time.Time { return time.Now().UTC() },
		state:    defaultHubState(),
	}
}

func defaultHubState() HubState {
	return HubState{
		Enabled:           true,
		OnDemandThreshold: defaultOnDemandThreshold,
		Servers:           []UpstreamServer{},
	}
}

// Handler wires MCPHubPlugin into sidecar.Server.
func (p *MCPHubPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		HTTP:   p,
		UI:     p,
		OnInit: p.OnInit,
		OnHealth: func(_ context.Context) error {
			return nil
		},
	}
}

// OnInit applies manifest defaults and hydrates persisted upstream servers from KV.
func (p *MCPHubPlugin) OnInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	st := defaultHubState()
	if cfg != nil {
		if en, ok := asBool(cfg["enabled"]); ok {
			st.Enabled = en
		}
		if th, ok := asInt(cfg["on_demand_threshold"]); ok && th >= 1 {
			st.OnDemandThreshold = th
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

// --- Server & Tool Registry Operations ---

func (p *MCPHubPlugin) addServer(ctx context.Context, host *sidecar.HostClient, name, rawURL, rawHeaders string) (UpstreamServer, error) {
	name = strings.TrimSpace(name)
	rawURL = strings.TrimSpace(rawURL)
	if name == "" {
		return UpstreamServer{}, fmt.Errorf("上游服务器名称不能为空")
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return UpstreamServer{}, fmt.Errorf("上游地址必须是有效的 http:// 或 https:// URL")
	}
	headers, err := parseHeadersInput(rawHeaders)
	if err != nil {
		return UpstreamServer{}, err
	}

	srv := UpstreamServer{
		ID:            fmt.Sprintf("srv-%d-%d", p.nowFn().UnixMilli(), p.idSeq.Add(1)),
		Name:          name,
		URL:           rawURL,
		Headers:       headers,
		Enabled:       true,
		DisabledTools: map[string]bool{},
	}

	tools, discErr := p.upstream.DiscoverTools(ctx, srv)
	srv.LastSyncAt = p.nowFn()
	if discErr != nil {
		srv.LastError = discErr.Error()
	} else {
		srv.Tools = tools
		srv.LastError = ""
	}

	p.mu.Lock()
	p.state.Servers = append(p.state.Servers, srv)
	snap := cloneHubState(p.state)
	p.mu.Unlock()

	if err := p.persistState(ctx, host, snap); err != nil {
		return srv, err
	}
	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("mcp-hub added server=%s url=%s tools=%d err=%q", srv.Name, srv.URL, len(srv.Tools), srv.LastError))
	}
	return srv, discErr
}

func (p *MCPHubPlugin) refreshServer(ctx context.Context, host *sidecar.HostClient, serverID string) (UpstreamServer, error) {
	p.mu.RLock()
	var target *UpstreamServer
	for i := range p.state.Servers {
		if p.state.Servers[i].ID == serverID {
			cp := cloneServer(p.state.Servers[i])
			target = &cp
			break
		}
	}
	p.mu.RUnlock()
	if target == nil {
		return UpstreamServer{}, fmt.Errorf("未找到服务器 %s", serverID)
	}

	tools, discErr := p.upstream.DiscoverTools(ctx, *target)
	now := p.nowFn()

	p.mu.Lock()
	var updated UpstreamServer
	for i := range p.state.Servers {
		if p.state.Servers[i].ID == serverID {
			p.state.Servers[i].LastSyncAt = now
			if discErr != nil {
				p.state.Servers[i].LastError = discErr.Error()
			} else {
				p.state.Servers[i].Tools = tools
				p.state.Servers[i].LastError = ""
			}
			updated = cloneServer(p.state.Servers[i])
			break
		}
	}
	snap := cloneHubState(p.state)
	p.mu.Unlock()

	if err := p.persistState(ctx, host, snap); err != nil {
		return updated, err
	}
	return updated, discErr
}

func (p *MCPHubPlugin) refreshAllServers(ctx context.Context, host *sidecar.HostClient) (int, int) {
	snap := p.snapshotState()
	okCount := 0
	errCount := 0
	for _, srv := range snap.Servers {
		if !srv.Enabled {
			continue
		}
		if _, err := p.refreshServer(ctx, host, srv.ID); err != nil {
			errCount++
		} else {
			okCount++
		}
	}
	return okCount, errCount
}

// --- UIHandler (Meso SDUI Page /ext/mytoken-mcp-hub/hub) ---

func (p *MCPHubPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return []sdui.UIPatch{}, nil
}

func (p *MCPHubPlugin) RenderView(ctx context.Context, _ sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	root := p.buildHubPage()
	return sdui.Response(&root), nil
}

func (p *MCPHubPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	action := strings.TrimSpace(ev.ActionID)
	switch {
	case action == "save_settings" || action == "toggle_enabled":
		p.mu.Lock()
		if action == "toggle_enabled" {
			if en, ok := asBool(ev.FormValues["enabled"]); ok {
				p.state.Enabled = en
			} else {
				p.state.Enabled = !p.state.Enabled
			}
		} else {
			if en, ok := asBool(ev.FormValues["enabled"]); ok {
				p.state.Enabled = en
			}
			if th, ok := asInt(ev.FormValues["on_demand_threshold"]); ok && th >= 1 {
				p.state.OnDemandThreshold = th
			}
		}
		snap := cloneHubState(p.state)
		p.mu.Unlock()
		if err := p.persistState(ctx, host, snap); err != nil {
			return nil, err
		}
		root := p.buildHubPage()
		return sdui.Response(&root).WithToast("MCP 聚合路由设置已保存", sdui.ToneSuccess), nil

	case action == "add_server":
		name := asString(ev.FormValues["server_name"])
		srvURL := asString(ev.FormValues["server_url"])
		hdrs := asString(ev.FormValues["server_headers"])
		srv, err := p.addServer(ctx, host, name, srvURL, hdrs)
		root := p.buildHubPage()
		if err != nil {
			if srv.ID == "" {
				return sdui.Response(&root).WithToast("添加上游失败："+err.Error(), sdui.ToneDanger), nil
			}
			return sdui.Response(&root).WithToast(fmt.Sprintf("已添加 %s，但首次发现工具失败：%v", srv.Name, err), sdui.ToneWarning), nil
		}
		return sdui.Response(&root).WithToast(fmt.Sprintf("已添加 %s，发现 %d 个工具", srv.Name, len(srv.Tools)), sdui.ToneSuccess), nil

	case action == "refresh_all":
		okCount, errCount := p.refreshAllServers(ctx, host)
		root := p.buildHubPage()
		if errCount > 0 {
			return sdui.Response(&root).WithToast(fmt.Sprintf("刷新完成：成功 %d 个，失败 %d 个", okCount, errCount), sdui.ToneWarning), nil
		}
		return sdui.Response(&root).WithToast(fmt.Sprintf("已刷新 %d 个上游 MCP 服务器", okCount), sdui.ToneSuccess), nil

	case strings.HasPrefix(action, "refresh_server:"):
		serverID := strings.TrimPrefix(action, "refresh_server:")
		srv, err := p.refreshServer(ctx, host, serverID)
		root := p.buildHubPage()
		if err != nil {
			return sdui.Response(&root).WithToast(fmt.Sprintf("刷新 %s 失败：%v", srv.Name, err), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast(fmt.Sprintf("已刷新 %s，共 %d 个工具", srv.Name, len(srv.Tools)), sdui.ToneSuccess), nil

	case strings.HasPrefix(action, "toggle_server:"):
		serverID := strings.TrimPrefix(action, "toggle_server:")
		var toggledName string
		var nextState bool
		p.mu.Lock()
		for i := range p.state.Servers {
			if p.state.Servers[i].ID == serverID {
				p.state.Servers[i].Enabled = !p.state.Servers[i].Enabled
				toggledName = p.state.Servers[i].Name
				nextState = p.state.Servers[i].Enabled
				break
			}
		}
		snap := cloneHubState(p.state)
		p.mu.Unlock()
		if err := p.persistState(ctx, host, snap); err != nil {
			return nil, err
		}
		root := p.buildHubPage()
		stateText := "已停用"
		if nextState {
			stateText = "已启用"
		}
		return sdui.Response(&root).WithToast(fmt.Sprintf("上游 %s %s", toggledName, stateText), sdui.ToneSuccess), nil

	case strings.HasPrefix(action, "remove_server:"):
		serverID := strings.TrimPrefix(action, "remove_server:")
		var removedName string
		p.mu.Lock()
		kept := make([]UpstreamServer, 0, len(p.state.Servers))
		for _, s := range p.state.Servers {
			if s.ID == serverID {
				removedName = s.Name
				continue
			}
			kept = append(kept, s)
		}
		p.state.Servers = kept
		snap := cloneHubState(p.state)
		p.mu.Unlock()
		if err := p.persistState(ctx, host, snap); err != nil {
			return nil, err
		}
		root := p.buildHubPage()
		return sdui.Response(&root).WithToast("已移除上游服务器 "+removedName, sdui.ToneNeutral), nil

	case strings.HasPrefix(action, "toggle_tool:"):
		rest := strings.TrimPrefix(action, "toggle_tool:")
		serverID, toolName, ok := strings.Cut(rest, ":")
		if !ok || serverID == "" || toolName == "" {
			root := p.buildHubPage()
			return sdui.Response(&root).WithToast("无效的工具切换指令", sdui.ToneWarning), nil
		}
		disabledNow := false
		p.mu.Lock()
		for i := range p.state.Servers {
			if p.state.Servers[i].ID == serverID {
				if p.state.Servers[i].DisabledTools == nil {
					p.state.Servers[i].DisabledTools = map[string]bool{}
				}
				if p.state.Servers[i].DisabledTools[toolName] {
					delete(p.state.Servers[i].DisabledTools, toolName)
					disabledNow = false
				} else {
					p.state.Servers[i].DisabledTools[toolName] = true
					disabledNow = true
				}
				break
			}
		}
		snap := cloneHubState(p.state)
		p.mu.Unlock()
		if err := p.persistState(ctx, host, snap); err != nil {
			return nil, err
		}
		root := p.buildHubPage()
		lbl := "已启用工具 " + toolName
		if disabledNow {
			lbl = "已禁用工具 " + toolName
		}
		return sdui.Response(&root).WithToast(lbl, sdui.ToneNeutral), nil

	case action == "search_tools":
		query := strings.TrimSpace(asString(ev.FormValues["search_query"]))
		snap := p.snapshotState()
		allTools := BuildAggregatedTools(snap.Servers)
		res := SearchTools(allTools, query, "", defaultMaxFullTools, defaultMaxCompactTools)
		p.mu.Lock()
		p.lastSearchQuery = query
		p.lastSearchResult = &res
		p.mu.Unlock()
		root := p.buildHubPage()
		return sdui.Response(&root).WithToast(fmt.Sprintf("命中 %d 个工具（展示 %d 个完整 Schema）", res.TotalMatches, len(res.Tools)), sdui.ToneSuccess), nil

	default:
		root := p.buildHubPage()
		return sdui.Response(&root).WithToast("未知操作："+action, sdui.ToneWarning), nil
	}
}

func (p *MCPHubPlugin) buildHubPage() sdui.UINode {
	p.mu.RLock()
	snap := cloneHubState(p.state)
	lastQuery := p.lastSearchQuery
	var lastSearch *SearchToolsResult
	if p.lastSearchResult != nil {
		cp := *p.lastSearchResult
		lastSearch = &cp
	}
	p.mu.RUnlock()

	allTools := BuildAggregatedTools(snap.Servers)
	onDemandActive := len(allTools) > snap.OnDemandThreshold
	modeLabel := "直出全部工具"
	modeTone := sdui.ToneNeutral
	if onDemandActive {
		modeLabel = "按需加载 (find_tools + call_tool)"
		modeTone = sdui.ToneSuccess
	}

	enabledServers := 0
	for _, s := range snap.Servers {
		if s.Enabled {
			enabledServers++
		}
	}

	kpiGrid := sdui.Grid(4,
		sdui.KpiMetric("上游 MCP 服务器", fmt.Sprintf("%d / %d", enabledServers, len(snap.Servers)), "已启用 / 总数", sdui.ToneAccent).WithID("mh-kpi-servers"),
		sdui.KpiMetric("可用聚合工具", fmt.Sprintf("%d", len(allTools)), fmt.Sprintf("阈值 > %d 自动按需", snap.OnDemandThreshold), sdui.ToneNeutral).WithID("mh-kpi-tools"),
		sdui.KpiMetric("当前路由模式", modeLabel, "支持 ?tools=on-demand 强制开启", modeTone).WithID("mh-kpi-mode"),
		sdui.KpiMetric("Hub 路由状态", boolLabel(snap.Enabled, "运行中", "已暂停"), "Streamable HTTP MCP", boolTone(snap.Enabled)).WithID("mh-kpi-enabled"),
	).WithID("mh-kpi-grid")

	endpointCard := sdui.MesoCard("MCP 聚合入口与路由策略",
		sdui.KeyValueRow("聚合 Streamable HTTP URL", hubEndpointPath).WithID("mh-hub-url-kv"),
		sdui.KeyValueRow("强制按需加载 URL", hubOnDemandEndpointPath).WithID("mh-hub-ondemand-url-kv"),
		sdui.Divider(),
		sdui.SettingRow("复制聚合入口路径", "可直接配置到 Claude Code / Cursor / Codex CLI 的 Streamable HTTP MCP URL（拼接网关域名）",
			sdui.Input("hub_url_copy", hubEndpointPath, hubEndpointPath).
				WithProp("width", 420).
				WithID("mh-hub-url-input"),
		),
		sdui.Divider(),
		sdui.SettingRow("启用 MCP 聚合路由", "关闭后 /hub 入口将返回 HTTP 503",
			sdui.Switch("enabled", snap.Enabled).
				WithAction("toggle_enabled").
				WithID("mh-switch-enabled"),
		),
		sdui.Divider(),
		sdui.SettingRow("按需加载阈值 (on_demand_threshold)", "可用工具总数大于该值时，tools/list 自动仅暴露 find_tools + call_tool",
			sdui.Input("on_demand_threshold", "10", strconv.Itoa(snap.OnDemandThreshold)).
				WithProp("width", 100).
				WithID("mh-input-threshold"),
		),
		sdui.Row(
			sdui.Button("保存设置", "save_settings", sdui.ToneNeutral).WithID("mh-btn-save-settings"),
			sdui.Button("刷新全部上游", "refresh_all", sdui.ToneAccent).WithID("mh-btn-refresh-all"),
		).WithID("mh-settings-actions"),
	).WithID("mh-endpoint-card").
		WithProp("subtitle", "单一 Streamable HTTP 入口聚合多台上游 MCP 服务器，中英文工具检索显著降低上下文 Token 开销").
		WithTone(sdui.ToneAccent)

	addServerCard := sdui.MesoCard("添加上游 Streamable HTTP MCP 服务器",
		sdui.Row(
			sdui.Input("server_name", "例如 github / filesystem / docs", "").
				WithProp("label", "服务器名称").
				WithProp("width", 200).
				WithID("mh-input-server-name"),
			sdui.Input("server_url", "https://mcp.example.com/mcp", "").
				WithProp("label", "Streamable HTTP URL").
				WithProp("width", 340).
				WithID("mh-input-server-url"),
		).WithProp("wrap", true),
		sdui.Input("server_headers", `可选请求头（每行 Key: Value 或 JSON 对象，如 Authorization: Bearer ...）`, "").
			WithProp("label", "自定义 Headers").
			WithProp("multiline", true).
			WithProp("height", 64).
			WithID("mh-input-server-headers"),
		sdui.Row(
			sdui.Spacer(0),
			sdui.Button("添加并发现工具", "add_server", sdui.ToneAccent).WithID("mh-btn-add-server"),
		),
	).WithID("mh-add-server-card")

	serverNodes := make([]sdui.UINode, 0, len(snap.Servers))
	if len(snap.Servers) == 0 {
		serverNodes = append(serverNodes, sdui.MesoCard("上游服务器列表",
			sdui.Text("尚未配置上游 MCP 服务器。在上方填写名称和 Streamable HTTP URL 即可自动完成 initialize 与 tools/list 工具发现。").WithProp("muted", true),
		).WithID("mh-servers-empty"))
	} else {
		for _, srv := range snap.Servers {
			serverNodes = append(serverNodes, p.buildServerCard(srv))
		}
	}

	searchNodes := []sdui.UINode{
		sdui.Row(
			sdui.Input("search_query", "输入英文或中文关键词测试 find_tools（如 github issue / 搜索网页 / 文件读取）", lastQuery).
				WithProp("width", 420).
				WithAction("search_tools").
				WithID("mh-input-search-query"),
			sdui.Button("测试工具搜索", "search_tools", sdui.ToneAccent).WithID("mh-btn-search-tools"),
		).WithProp("wrap", true),
	}
	if lastSearch != nil {
		cols := []sdui.TableColumnSpec{
			{ID: "rank", TitleZh: "档位", TitleEn: "Tier", Width: 95, Renderer: "text"},
			{ID: "name", TitleZh: "命名空间工具名", TitleEn: "Tool Name", Width: 230, Renderer: "text"},
			{ID: "server", TitleZh: "所属上游", TitleEn: "Server", Width: 110, Renderer: "text"},
			{ID: "score", TitleZh: "相关度", TitleEn: "Score", Width: 75, Renderer: "text"},
			{ID: "desc", TitleZh: "描述", TitleEn: "Description", Width: 300, Renderer: "text"},
		}
		rows := make([]map[string]any, 0, len(lastSearch.Tools)+len(lastSearch.CompactSummaries))
		for _, m := range lastSearch.Tools {
			rows = append(rows, map[string]any{
				"rank":   "完整 Schema",
				"name":   m.Name,
				"server": m.Server,
				"score":  fmt.Sprintf("%d", m.Score),
				"desc":   truncateRunes(m.Description, 120),
			})
		}
		for _, c := range lastSearch.CompactSummaries {
			rows = append(rows, map[string]any{
				"rank":   "精简摘要",
				"name":   c.Name,
				"server": c.Server,
				"score":  fmt.Sprintf("%d", c.Score),
				"desc":   c.Description,
			})
		}
		if len(rows) == 0 {
			searchNodes = append(searchNodes, sdui.Text("未匹配到相关工具。").WithProp("muted", true))
		} else {
			searchNodes = append(searchNodes, sdui.DataTable(cols, rows).WithID("mh-search-results-table"))
		}
	}
	searchCard := sdui.MesoCard("中英文 find_tools 检索调试", searchNodes...).WithID("mh-search-card")

	children := []sdui.UINode{kpiGrid, endpointCard, addServerCard}
	children = append(children, serverNodes...)
	children = append(children, searchCard)
	return sdui.Column(children...).WithID("mh-page-root").WithProp("gap", 12)
}

func (p *MCPHubPlugin) buildServerCard(srv UpstreamServer) sdui.UINode {
	enabledCount := 0
	for _, t := range srv.Tools {
		if srv.DisabledTools == nil || !srv.DisabledTools[t.Name] {
			enabledCount++
		}
	}

	pillText := fmt.Sprintf("已启用 · %d/%d 工具", enabledCount, len(srv.Tools))
	pillTone := sdui.ToneSuccess
	if !srv.Enabled {
		pillText = "已停用"
		pillTone = sdui.ToneNeutral
	} else if srv.LastError != "" {
		pillText = "同步异常"
		pillTone = sdui.ToneDanger
	}

	toggleLabel := "停用"
	if !srv.Enabled {
		toggleLabel = "启用"
	}

	children := []sdui.UINode{
		sdui.Row(
			sdui.StatusPill(pillText, pillTone),
			sdui.Badge(srv.URL, sdui.ToneNeutral),
			sdui.Spacer(0),
			sdui.Button("刷新工具", "refresh_server:"+srv.ID, sdui.ToneNeutral).WithID("mh-btn-refresh-"+srv.ID),
			sdui.Button(toggleLabel, "toggle_server:"+srv.ID, sdui.ToneNeutral).WithID("mh-btn-toggle-"+srv.ID),
			sdui.Button("删除", "remove_server:"+srv.ID, sdui.ToneDanger).WithID("mh-btn-remove-"+srv.ID),
		).WithProp("wrap", true),
	}

	if srv.LastError != "" {
		children = append(children, sdui.Text("最近错误："+srv.LastError).WithTone(sdui.ToneDanger))
	}

	if len(srv.Tools) > 0 {
		cols := []sdui.TableColumnSpec{
			{ID: "qualified", TitleZh: "聚合工具名", TitleEn: "Qualified Name", Width: 230, Renderer: "text"},
			{ID: "original", TitleZh: "原始名称", TitleEn: "Original", Width: 150, Renderer: "text"},
			{ID: "status", TitleZh: "状态", TitleEn: "Status", Width: 80, Renderer: "text"},
			{ID: "description", TitleZh: "描述", TitleEn: "Description", Width: 320, Renderer: "text"},
		}
		rows := make([]map[string]any, 0, len(srv.Tools))
		var toggleButtons []sdui.UINode
		for i, t := range srv.Tools {
			disabled := srv.DisabledTools != nil && srv.DisabledTools[t.Name]
			status := "启用"
			btnTone := sdui.ToneNeutral
			btnLbl := "禁用 " + t.Name
			if disabled {
				status = "已禁用"
				btnTone = sdui.ToneWarning
				btnLbl = "启用 " + t.Name
			}
			rows = append(rows, map[string]any{
				"qualified":   SanitizeQualifiedName(srv.Name, t.Name),
				"original":    t.Name,
				"status":      status,
				"description": truncateRunes(t.Description, 140),
			})
			// Show compact per-tool toggle controls (bounded for SDUI tree safety).
			if i < 20 {
				toggleButtons = append(toggleButtons,
					sdui.Button(btnLbl, "toggle_tool:"+srv.ID+":"+t.Name, btnTone).
						WithID("mh-toggle-tool-"+srv.ID+"-"+SanitizeSegment(t.Name)),
				)
			}
		}
		children = append(children, sdui.DataTable(cols, rows).WithID("mh-tools-table-"+srv.ID))
		if len(toggleButtons) > 0 {
			children = append(children, sdui.Row(toggleButtons...).WithProp("wrap", true))
		}
	} else {
		children = append(children, sdui.Text("尚未发现工具，请点击「刷新工具」。").WithProp("muted", true))
	}

	return sdui.MesoCard("上游 · "+srv.Name, children...).WithID("mh-server-card-" + srv.ID)
}

// --- KV Persistence & Helpers ---

func (p *MCPHubPlugin) snapshotState() HubState {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return cloneHubState(p.state)
}

func (p *MCPHubPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	p.mu.RLock()
	loaded := p.loaded
	p.mu.RUnlock()
	if loaded || host == nil {
		return
	}
	p.hydrateFromKV(ctx, host)
}

func (p *MCPHubPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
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
	var saved HubState
	if err := json.Unmarshal(raw, &saved); err != nil {
		return
	}
	p.state.Enabled = saved.Enabled
	if saved.OnDemandThreshold >= 1 {
		p.state.OnDemandThreshold = saved.OnDemandThreshold
	}
	if saved.Servers != nil {
		p.state.Servers = make([]UpstreamServer, len(saved.Servers))
		for i, s := range saved.Servers {
			p.state.Servers[i] = cloneServer(s)
		}
	}
}

func (p *MCPHubPlugin) persistState(ctx context.Context, host *sidecar.HostClient, st HubState) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvKeyState, b, nil, 0)
	return err
}

func cloneHubState(st HubState) HubState {
	cp := HubState{
		Enabled:           st.Enabled,
		OnDemandThreshold: st.OnDemandThreshold,
		Servers:           make([]UpstreamServer, len(st.Servers)),
	}
	for i, s := range st.Servers {
		cp.Servers[i] = cloneServer(s)
	}
	return cp
}

func cloneServer(s UpstreamServer) UpstreamServer {
	cp := s
	if s.Headers != nil {
		cp.Headers = make(map[string]string, len(s.Headers))
		for k, v := range s.Headers {
			cp.Headers[k] = v
		}
	}
	if s.DisabledTools != nil {
		cp.DisabledTools = make(map[string]bool, len(s.DisabledTools))
		for k, v := range s.DisabledTools {
			cp.DisabledTools[k] = v
		}
	}
	if s.Tools != nil {
		cp.Tools = append([]MCPTool(nil), s.Tools...)
	}
	return cp
}

func parseHeadersInput(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "{") {
		var m map[string]string
		if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
			return nil, fmt.Errorf("Headers JSON 解析失败: %v", err)
		}
		return m, nil
	}
	out := make(map[string]string)
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("无效的 Header 行 %q（需使用 Key: Value 格式）", line)
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out, nil
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "1", "yes":
			return true, true
		case "false", "0", "no":
			return false, true
		}
	}
	return false, false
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

func boolLabel(b bool, t, f string) string {
	if b {
		return t
	}
	return f
}

func boolTone(b bool) sdui.Tone {
	if b {
		return sdui.ToneSuccess
	}
	return sdui.ToneWarning
}
