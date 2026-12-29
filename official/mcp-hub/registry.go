package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

const (
	mcpProtocolVersion    = "2025-03-26"
	maxQualifiedNameLen   = 64
	maxUpstreamRespBytes  = 8 << 20
	maxToolsListPages     = 16
	defaultUpstreamTime   = 25 * time.Second
)

// MCPTool mirrors the Model Context Protocol Tool schema.
type MCPTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// UpstreamServer describes one upstream Streamable HTTP MCP server persisted in KV.
type UpstreamServer struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	URL           string            `json:"url"`
	Headers       map[string]string `json:"headers,omitempty"`
	Enabled       bool              `json:"enabled"`
	DisabledTools map[string]bool   `json:"disabled_tools,omitempty"`
	Tools         []MCPTool         `json:"tools,omitempty"`
	LastSyncAt    time.Time         `json:"last_sync_at,omitempty"`
	LastError     string            `json:"last_error,omitempty"`
}

// AggregatedTool is an enabled upstream tool exposed under a sanitized <server>__<tool> namespace.
type AggregatedTool struct {
	QualifiedName string          `json:"name"`
	ServerID      string          `json:"server_id"`
	ServerName    string          `json:"server_name"`
	OriginalName  string          `json:"original_name"`
	Description   string          `json:"description,omitempty"`
	InputSchema   json.RawMessage `json:"inputSchema,omitempty"`
}

// SanitizeSegment normalizes a server or tool name strictly to [A-Za-z0-9_-].
func SanitizeSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unnamed"
	}
	var b strings.Builder
	b.Grow(len(s))
	prevUnderscore := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		isValid := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '-'
		if isValid {
			b.WriteByte(c)
			prevUnderscore = false
		} else if !prevUnderscore {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		sum := sha256.Sum256([]byte(s))
		return "t_" + hex.EncodeToString(sum[:4])
	}
	return out
}

// SanitizeQualifiedName builds a valid <server>__<tool> identifier matching ^[A-Za-z0-9_-]{1,64}$.
func SanitizeQualifiedName(serverName, toolName string) string {
	srv := SanitizeSegment(serverName)
	tool := SanitizeSegment(toolName)
	full := srv + "__" + tool
	if len(full) <= maxQualifiedNameLen {
		return full
	}
	// Preserve uniqueness with deterministic 8-hex digest suffix while staying <= 64 chars.
	sum := sha256.Sum256([]byte(serverName + "\x00" + toolName))
	suffix := "_" + hex.EncodeToString(sum[:4]) // 9 chars
	budget := maxQualifiedNameLen - len(suffix)
	// Keep up to 24 chars of server name so tool name stays readable.
	maxSrv := 24
	if len(srv) > maxSrv {
		srv = strings.TrimRight(srv[:maxSrv], "_-")
		if srv == "" {
			srv = "srv"
		}
	}
	toolBudget := budget - len(srv) - 2 // "__"
	if toolBudget < 4 {
		prefix := full[:budget]
		return strings.TrimRight(prefix, "_-") + suffix
	}
	if len(tool) > toolBudget {
		tool = strings.TrimRight(tool[:toolBudget], "_-")
	}
	candidate := srv + "__" + tool + suffix
	if len(candidate) > maxQualifiedNameLen {
		candidate = candidate[:maxQualifiedNameLen]
	}
	return candidate
}

// BuildAggregatedTools collects all enabled tools across enabled upstream servers with unique namespacing.
func BuildAggregatedTools(servers []UpstreamServer) []AggregatedTool {
	used := make(map[string]int)
	var out []AggregatedTool
	for _, srv := range servers {
		if !srv.Enabled {
			continue
		}
		for _, t := range srv.Tools {
			if srv.DisabledTools != nil && srv.DisabledTools[t.Name] {
				continue
			}
			qName := SanitizeQualifiedName(srv.Name, t.Name)
			if cnt, exists := used[qName]; exists {
				used[qName] = cnt + 1
				tag := fmt.Sprintf("_%d", cnt+1)
				if len(qName)+len(tag) > maxQualifiedNameLen {
					qName = qName[:maxQualifiedNameLen-len(tag)] + tag
				} else {
					qName += tag
				}
			} else {
				used[qName] = 1
			}
			schema := t.InputSchema
			if len(bytes.TrimSpace(schema)) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			out = append(out, AggregatedTool{
				QualifiedName: qName,
				ServerID:      srv.ID,
				ServerName:    srv.Name,
				OriginalName:  t.Name,
				Description:   t.Description,
				InputSchema:   schema,
			})
		}
	}
	return out
}

// mcpRPCEnvelope is a standard JSON-RPC 2.0 frame used for MCP over Streamable HTTP.
type mcpRPCEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *mcpRPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("mcp rpc error (%d): %s", e.Code, e.Message)
}

// UpstreamClient talks real MCP JSON-RPC 2.0 over Streamable HTTP (JSON or SSE responses).
type UpstreamClient struct {
	HTTPClient *http.Client
	reqSeq     atomic.Int64
}

func NewUpstreamClient() *UpstreamClient {
	return &UpstreamClient{
		HTTPClient: &http.Client{Timeout: defaultUpstreamTime},
	}
}

func (c *UpstreamClient) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

// Initialize performs the MCP initialize handshake and returns any Mcp-Session-Id header.
func (c *UpstreamClient) Initialize(ctx context.Context, srv UpstreamServer) (string, error) {
	params := map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "mytoken-mcp-hub",
			"version": "1.0.0",
		},
	}
	_, sessionID, err := c.call(ctx, srv, "", "initialize", params)
	if err != nil {
		return "", err
	}
	// Best-effort notifications/initialized per MCP Streamable HTTP spec.
	_ = c.notify(ctx, srv, sessionID, "notifications/initialized", map[string]any{})
	return sessionID, nil
}

// DiscoverTools initializes the upstream MCP server and fetches all tools via tools/list.
func (c *UpstreamClient) DiscoverTools(ctx context.Context, srv UpstreamServer) ([]MCPTool, error) {
	sessionID, err := c.Initialize(ctx, srv)
	if err != nil {
		return nil, fmt.Errorf("initialize %s: %w", srv.Name, err)
	}

	var (
		all    []MCPTool
		cursor string
	)
	for page := 0; page < maxToolsListPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		rawRes, nextSession, err := c.call(ctx, srv, sessionID, "tools/list", params)
		if err != nil {
			return nil, fmt.Errorf("tools/list %s: %w", srv.Name, err)
		}
		if nextSession != "" {
			sessionID = nextSession
		}
		var pageRes struct {
			Tools      []MCPTool `json:"tools"`
			NextCursor string    `json:"nextCursor"`
		}
		if err := json.Unmarshal(rawRes, &pageRes); err != nil {
			return nil, fmt.Errorf("decode tools/list from %s: %w", srv.Name, err)
		}
		all = append(all, pageRes.Tools...)
		if pageRes.NextCursor == "" {
			break
		}
		cursor = pageRes.NextCursor
	}
	return all, nil
}

// CallTool invokes a single upstream tool via JSON-RPC tools/call and returns the raw MCP result JSON.
func (c *UpstreamClient) CallTool(ctx context.Context, srv UpstreamServer, toolName string, arguments json.RawMessage) (json.RawMessage, error) {
	sessionID, err := c.Initialize(ctx, srv)
	if err != nil {
		return nil, fmt.Errorf("initialize %s: %w", srv.Name, err)
	}

	args := json.RawMessage(`{}`)
	if len(bytes.TrimSpace(arguments)) > 0 && !bytes.Equal(bytes.TrimSpace(arguments), []byte("null")) {
		args = arguments
	}
	params := map[string]any{
		"name":      toolName,
		"arguments": args,
	}
	res, _, err := c.call(ctx, srv, sessionID, "tools/call", params)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (c *UpstreamClient) notify(ctx context.Context, srv UpstreamServer, sessionID, method string, params any) error {
	rawParams, _ := json.Marshal(params)
	env := mcpRPCEnvelope{
		JSONRPC: "2.0",
		Method:  method,
		Params:  rawParams,
	}
	payload, _ := json.Marshal(env)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	c.applyHeaders(req, srv, sessionID)
	resp, err := c.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (c *UpstreamClient) call(ctx context.Context, srv UpstreamServer, sessionID, method string, params any) (json.RawMessage, string, error) {
	if strings.TrimSpace(srv.URL) == "" {
		return nil, "", errors.New("upstream server URL is empty")
	}
	idNum := c.reqSeq.Add(1)
	idRaw, _ := json.Marshal(idNum)
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, "", err
		}
		rawParams = b
	}

	payload, err := json.Marshal(mcpRPCEnvelope{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  method,
		Params:  rawParams,
	})
	if err != nil {
		return nil, "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, bytes.NewReader(payload))
	if err != nil {
		return nil, "", err
	}
	c.applyHeaders(req, srv, sessionID)

	resp, err := c.client().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	respSession := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id"))
	ct := strings.ToLower(resp.Header.Get("Content-Type"))

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamRespBytes+1))
	if err != nil {
		return nil, respSession, fmt.Errorf("read upstream response: %w", err)
	}
	if len(body) > maxUpstreamRespBytes {
		return nil, respSession, fmt.Errorf("upstream response exceeds %d bytes", maxUpstreamRespBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 240 {
			msg = msg[:240] + "..."
		}
		return nil, respSession, fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, srv.URL, msg)
	}

	var rpcResp mcpRPCEnvelope
	if strings.Contains(ct, "text/event-stream") {
		parsed, ok := extractRPCFromSSE(body, idRaw)
		if !ok {
			return nil, respSession, errors.New("no JSON-RPC response found in SSE stream")
		}
		rpcResp = parsed
	} else {
		if err := json.Unmarshal(body, &rpcResp); err != nil {
			return nil, respSession, fmt.Errorf("decode JSON-RPC response: %w", err)
		}
	}

	if rpcResp.Error != nil {
		return nil, respSession, rpcResp.Error
	}
	return rpcResp.Result, respSession, nil
}

func (c *UpstreamClient) applyHeaders(req *http.Request, srv UpstreamServer, sessionID string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	for k, v := range srv.Headers {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}
}

func extractRPCFromSSE(body []byte, expectedID json.RawMessage) (mcpRPCEnvelope, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), maxUpstreamRespBytes)

	var (
		dataLines []string
		lastValid mcpRPCEnvelope
		hasValid  bool
	)
	flush := func() (mcpRPCEnvelope, bool) {
		if len(dataLines) == 0 {
			return mcpRPCEnvelope{}, false
		}
		raw := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if raw == "" || raw == "[DONE]" {
			return mcpRPCEnvelope{}, false
		}
		var env mcpRPCEnvelope
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			return mcpRPCEnvelope{}, false
		}
		if len(env.Result) > 0 || env.Error != nil {
			lastValid = env
			hasValid = true
			if bytes.Equal(bytes.TrimSpace(env.ID), bytes.TrimSpace(expectedID)) {
				return env, true
			}
		}
		return mcpRPCEnvelope{}, false
	}

	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			if match, ok := flush(); ok {
				return match, true
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if match, ok := flush(); ok {
		return match, true
	}
	return lastValid, hasValid
}
