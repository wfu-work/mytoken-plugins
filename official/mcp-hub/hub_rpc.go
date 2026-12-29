package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	toolFindTools = "find_tools"
	toolCallTool  = "call_tool"
)

var onDemandMetaTools = []MCPTool{
	{
		Name:        toolFindTools,
		Description: "Search aggregated upstream MCP tools by English or CJK keywords. Returns top 5 full schemas and up to 15 compact summaries.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Search keywords in English or Chinese/CJK (e.g. 'github issue', '搜索网页', '文件读取')"},"server":{"type":"string","description":"Optional upstream server name filter"},"limit":{"type":"integer","description":"Max full schemas to return (default 5, max 10)"}},"required":["query"]}`),
	},
	{
		Name:        toolCallTool,
		Description: "Invoke any upstream MCP tool discovered via find_tools using its namespaced <server>__<tool> name.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"Namespaced tool name returned by find_tools (e.g. github__search_issues)"},"arguments":{"type":"object","description":"JSON arguments object forwarded to the upstream tool"}},"required":["name"]}`),
	},
}

// HandleHTTP implements sidecar.HTTPHandler for /api/v1/plugins/mytoken-mcp-hub/http/hub.
func (p *MCPHubPlugin) HandleHTTP(ctx context.Context, req sidecar.HTTPRequest) (*sidecar.HTTPResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	cleanPath := strings.TrimRight(strings.TrimSpace(req.Path), "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	if cleanPath != "/hub" && cleanPath != "/" {
		return jsonHTTPResponse(http.StatusNotFound, map[string]any{
			"error": "route not found; use POST /hub for Streamable HTTP MCP",
		}), nil
	}

	if req.Method == http.MethodOptions {
		return &sidecar.HTTPResponse{
			Status: http.StatusNoContent,
			Headers: map[string]string{
				"Allow": "POST, GET, OPTIONS",
			},
		}, nil
	}

	if req.Method == http.MethodGet {
		snap := p.snapshotState()
		tools := BuildAggregatedTools(snap.Servers)
		return jsonHTTPResponse(http.StatusOK, map[string]any{
			"service":             "mytoken-mcp-hub",
			"protocol_version":    mcpProtocolVersion,
			"enabled":             snap.Enabled,
			"on_demand_threshold": snap.OnDemandThreshold,
			"on_demand_active":    len(tools) > snap.OnDemandThreshold,
			"server_count":        len(snap.Servers),
			"enabled_tool_count":  len(tools),
		}), nil
	}

	if req.Method != http.MethodPost {
		return jsonHTTPResponse(http.StatusMethodNotAllowed, map[string]any{
			"error": "method not allowed; use POST /hub",
		}), nil
	}

	snap := p.snapshotState()
	if !snap.Enabled {
		return rpcErrorHTTPResponse(http.StatusServiceUnavailable, nil, -32000, "MCP Hub Router is currently disabled"), nil
	}

	trimmed := bytes.TrimSpace(req.Body)
	if len(trimmed) == 0 {
		return rpcErrorHTTPResponse(http.StatusBadRequest, nil, -32700, "empty JSON-RPC body"), nil
	}

	var rpcReq mcpRPCEnvelope
	if err := json.Unmarshal(trimmed, &rpcReq); err != nil {
		return rpcErrorHTTPResponse(http.StatusBadRequest, nil, -32700, "parse error: "+err.Error()), nil
	}
	if rpcReq.Method == "" {
		return rpcErrorHTTPResponse(http.StatusBadRequest, rpcReq.ID, -32600, "invalid request: method is required"), nil
	}

	isNotification := len(bytes.TrimSpace(rpcReq.ID)) == 0 || bytes.Equal(bytes.TrimSpace(rpcReq.ID), []byte("null"))

	switch rpcReq.Method {
	case "notifications/initialized", "notifications/cancelled":
		return &sidecar.HTTPResponse{
			Status: http.StatusAccepted,
			Headers: map[string]string{
				"Content-Type": "application/json; charset=utf-8",
			},
		}, nil

	case "initialize":
		sessionID := fmt.Sprintf("mt-hub-%d", p.sessionSeq.Add(1))
		result := map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{
					"listChanged": true,
				},
			},
			"serverInfo": map[string]any{
				"name":    "mytoken-mcp-hub",
				"version": "1.0.0",
			},
		}
		resp := rpcResultHTTPResponse(rpcReq.ID, result)
		resp.Headers["Mcp-Session-Id"] = sessionID
		return resp, nil

	case "ping":
		if isNotification {
			return &sidecar.HTTPResponse{Status: http.StatusAccepted}, nil
		}
		return rpcResultHTTPResponse(rpcReq.ID, map[string]any{}), nil

	case "tools/list":
		allTools := BuildAggregatedTools(snap.Servers)
		queryVals, _ := url.ParseQuery(req.Query)
		toolsMode := strings.ToLower(strings.TrimSpace(queryVals.Get("tools")))
		useOnDemand := toolsMode == "on-demand" || (toolsMode != "all" && len(allTools) > snap.OnDemandThreshold)

		var listed []MCPTool
		if useOnDemand {
			listed = append([]MCPTool(nil), onDemandMetaTools...)
		} else {
			listed = make([]MCPTool, 0, len(allTools))
			for _, t := range allTools {
				listed = append(listed, MCPTool{
					Name:        t.QualifiedName,
					Description: formatAggregatedDescription(t),
					InputSchema: t.InputSchema,
				})
			}
		}
		return rpcResultHTTPResponse(rpcReq.ID, map[string]any{
			"tools": listed,
		}), nil

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(rpcReq.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			return rpcErrorHTTPResponse(http.StatusOK, rpcReq.ID, -32602, "tools/call requires non-empty name"), nil
		}
		callRes, rpcErr := p.dispatchToolCall(ctx, snap, strings.TrimSpace(params.Name), params.Arguments)
		if rpcErr != nil {
			return rpcErrorHTTPResponse(http.StatusOK, rpcReq.ID, rpcErr.Code, rpcErr.Message), nil
		}
		return rpcRawResultHTTPResponse(rpcReq.ID, callRes), nil

	default:
		if isNotification {
			return &sidecar.HTTPResponse{Status: http.StatusAccepted}, nil
		}
		return rpcErrorHTTPResponse(http.StatusOK, rpcReq.ID, -32601, fmt.Sprintf("method %q not found", rpcReq.Method)), nil
	}
}

func (p *MCPHubPlugin) dispatchToolCall(
	ctx context.Context,
	snap HubState,
	name string,
	rawArgs json.RawMessage,
) (json.RawMessage, *mcpRPCError) {
	allTools := BuildAggregatedTools(snap.Servers)

	switch name {
	case toolFindTools:
		var args struct {
			Query  string `json:"query"`
			Server string `json:"server"`
			Limit  int    `json:"limit"`
		}
		if len(bytes.TrimSpace(rawArgs)) > 0 && !bytes.Equal(bytes.TrimSpace(rawArgs), []byte("null")) {
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				return nil, &mcpRPCError{Code: -32602, Message: "invalid find_tools arguments: " + err.Error()}
			}
		}
		maxFull := defaultMaxFullTools
		if args.Limit > 0 {
			maxFull = min(args.Limit, 10)
		}
		searchRes := SearchTools(allTools, args.Query, args.Server, maxFull, defaultMaxCompactTools)
		prettyJSON, _ := json.MarshalIndent(searchRes, "", "  ")
		out, _ := json.Marshal(map[string]any{
			"content": []map[string]any{
				{
					"type": "text",
					"text": string(prettyJSON),
				},
			},
			"structuredContent": searchRes,
			"isError":           false,
		})
		return out, nil

	case toolCallTool:
		var args struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.Name) == "" {
			return nil, &mcpRPCError{Code: -32602, Message: "call_tool requires non-empty arguments.name"}
		}
		targetName := strings.TrimSpace(args.Name)
		if targetName == toolFindTools || targetName == toolCallTool {
			return nil, &mcpRPCError{Code: -32602, Message: "call_tool cannot recursively invoke meta-tools"}
		}
		return p.invokeAggregatedTool(ctx, snap, allTools, targetName, args.Arguments)

	default:
		return p.invokeAggregatedTool(ctx, snap, allTools, name, rawArgs)
	}
}

func (p *MCPHubPlugin) invokeAggregatedTool(
	ctx context.Context,
	snap HubState,
	allTools []AggregatedTool,
	qualifiedName string,
	rawArgs json.RawMessage,
) (json.RawMessage, *mcpRPCError) {
	var matched *AggregatedTool
	for i := range allTools {
		if allTools[i].QualifiedName == qualifiedName {
			matched = &allTools[i]
			break
		}
	}
	if matched == nil {
		return nil, &mcpRPCError{
			Code:    -32602,
			Message: fmt.Sprintf("tool %q not found or disabled", qualifiedName),
		}
	}

	var srv *UpstreamServer
	for i := range snap.Servers {
		if snap.Servers[i].ID == matched.ServerID {
			srv = &snap.Servers[i]
			break
		}
	}
	if srv == nil || !srv.Enabled {
		return nil, &mcpRPCError{
			Code:    -32603,
			Message: fmt.Sprintf("upstream server %q is unavailable", matched.ServerName),
		}
	}

	res, err := p.upstream.CallTool(ctx, *srv, matched.OriginalName, rawArgs)
	if err != nil {
		return nil, &mcpRPCError{
			Code:    -32603,
			Message: fmt.Sprintf("upstream tool %s (%s) failed: %v", matched.QualifiedName, srv.Name, err),
		}
	}
	return res, nil
}

func formatAggregatedDescription(t AggregatedTool) string {
	if strings.TrimSpace(t.Description) == "" {
		return fmt.Sprintf("[%s] %s", t.ServerName, t.OriginalName)
	}
	return fmt.Sprintf("[%s] %s", t.ServerName, t.Description)
}

func jsonHTTPResponse(status int, payload any) *sidecar.HTTPResponse {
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

func rpcResultHTTPResponse(id json.RawMessage, result any) *sidecar.HTTPResponse {
	raw, _ := json.Marshal(result)
	return rpcRawResultHTTPResponse(id, raw)
}

func rpcRawResultHTTPResponse(id json.RawMessage, raw json.RawMessage) *sidecar.HTTPResponse {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage(`{}`)
	}
	env := mcpRPCEnvelope{
		JSONRPC: "2.0",
		ID:      id,
		Result:  raw,
	}
	return jsonHTTPResponse(http.StatusOK, env)
}

func rpcErrorHTTPResponse(status int, id json.RawMessage, code int, msg string) *sidecar.HTTPResponse {
	env := mcpRPCEnvelope{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &mcpRPCError{Code: code, Message: msg},
	}
	return jsonHTTPResponse(status, env)
}
