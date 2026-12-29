package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID     = "mytoken-api-docs"
	kvCollection = "api_docs_state"
	kvStoreKey   = "store"
)

var (
	categoryTabOptions = []string{"全部", "OpenAI", "Anthropic", "Gemini", "Ollama", "扩展与自定义"}
	exampleProtoTabs   = []string{"OpenAI Chat", "OpenAI Responses", "Anthropic", "Gemini", "Ollama"}
	codeLangOptions    = []string{"cURL", "Python", "TypeScript", "Go"}
)

// EndpointDoc describes one supported external API endpoint.
type EndpointDoc struct {
	ID         string `json:"id"`
	Category   string `json:"category"` // openai | anthropic | gemini | ollama | extensions | custom
	Method     string `json:"method"`   // GET | POST | PUT | DELETE
	Path       string `json:"path"`
	Auth       string `json:"auth"`
	Streaming  string `json:"streaming,omitempty"`
	Summary    string `json:"summary"`
	SampleBody string `json:"sample_body,omitempty"`
	BuiltIn    bool   `json:"built_in,omitempty"`
}

// DocsConfig stores customizable documentation presentation fields.
type DocsConfig struct {
	Title          string `json:"title"`
	GatewayBaseURL string `json:"gateway_base_url"`
	ExampleModel   string `json:"example_model"`
	AnthropicModel string `json:"anthropic_model"`
	GeminiModel    string `json:"gemini_model"`
	Notice         string `json:"notice"`
}

// DocsState is persisted in plugin KV storage.
type DocsState struct {
	Config          DocsConfig    `json:"config"`
	CustomEndpoints []EndpointDoc `json:"custom_endpoints,omitempty"`
}

func defaultDocsState() DocsState {
	return DocsState{
		Config: DocsConfig{
			Title:          "myToken 对外 API 接入指南",
			GatewayBaseURL: "http://127.0.0.1:3333",
			ExampleModel:   "gpt-4o",
			AnthropicModel: "claude-sonnet-4-6",
			GeminiModel:    "gemini-2.5-pro",
			Notice:         "请在「API 密钥」页面创建令牌（格式 mt-...）。支持点击下方任意接口行查看完整请求体与可复制 cURL 示例。",
		},
	}
}

func builtInEndpoints(cfg DocsConfig) []EndpointDoc {
	oaiModel := firstNonEmpty(cfg.ExampleModel, "gpt-4o")
	antModel := firstNonEmpty(cfg.AnthropicModel, "claude-sonnet-4-6")
	gemModel := firstNonEmpty(cfg.GeminiModel, "gemini-2.5-pro")

	return []EndpointDoc{
		// OpenAI
		{
			ID: "bi-oai-chat", Category: "openai", Method: "POST", Path: "/v1/chat/completions",
			Auth: "Bearer <API_KEY>", Streaming: "SSE / JSON",
			Summary:    "OpenAI 对话补全（支持流式、工具调用与思维链）",
			SampleBody: fmt.Sprintf("{\n  \"model\": %q,\n  \"stream\": true,\n  \"messages\": [\n    {\"role\": \"system\", \"content\": \"You are a helpful assistant.\"},\n    {\"role\": \"user\", \"content\": \"你好，介绍一下你自己\"}\n  ]\n}", oaiModel),
			BuiltIn:    true,
		},
		{
			ID: "bi-oai-resp", Category: "openai", Method: "POST", Path: "/v1/responses",
			Auth: "Bearer <API_KEY>", Streaming: "SSE / JSON",
			Summary:    "OpenAI Responses 新一代响应接口（支持多轮推理与多模态）",
			SampleBody: fmt.Sprintf("{\n  \"model\": %q,\n  \"stream\": true,\n  \"input\": \"用三句话总结 Go 并发模型\"\n}", oaiModel),
			BuiltIn:    true,
		},
		{
			ID: "bi-oai-resp-ws", Category: "openai", Method: "GET", Path: "/v1/responses",
			Auth: "Bearer <API_KEY>", Streaming: "WebSocket",
			Summary: "OpenAI Responses WebSocket 持久流式连接（Upgrade: websocket）",
			BuiltIn: true,
		},
		{
			ID: "bi-oai-emb", Category: "openai", Method: "POST", Path: "/v1/embeddings",
			Auth: "Bearer <API_KEY>", Streaming: "JSON",
			Summary:    "文本向量嵌入生成（兼容 OpenAI Embeddings SDK）",
			SampleBody: "{\n  \"model\": \"text-embedding-3-small\",\n  \"input\": \"myToken multi-protocol AI gateway\"\n}",
			BuiltIn:    true,
		},
		{
			ID: "bi-oai-models", Category: "openai", Method: "GET", Path: "/v1/models",
			Auth: "Bearer <API_KEY>", Streaming: "JSON",
			Summary: "查询当前 API Key 可访问的全部模型列表",
			BuiltIn: true,
		},
		{
			ID: "bi-oai-usage", Category: "openai", Method: "GET", Path: "/v1/usage",
			Auth: "Bearer <API_KEY>", Streaming: "JSON",
			Summary: "查询当前密钥累计用量统计与消费汇总",
			BuiltIn: true,
		},

		// Anthropic
		{
			ID: "bi-ant-msg", Category: "anthropic", Method: "POST", Path: "/v1/messages",
			Auth: "x-api-key / Bearer", Streaming: "SSE / JSON",
			Summary:    "Anthropic Messages 原生接口（支持 Prompt Caching 与 Thinking）",
			SampleBody: fmt.Sprintf("{\n  \"model\": %q,\n  \"max_tokens\": 1024,\n  \"stream\": true,\n  \"messages\": [\n    {\"role\": \"user\", \"content\": \"Explain prompt caching concisely.\"}\n  ]\n}", antModel),
			BuiltIn:    true,
		},
		{
			ID: "bi-ant-cnt", Category: "anthropic", Method: "POST", Path: "/v1/messages/count_tokens",
			Auth: "x-api-key / Bearer", Streaming: "JSON",
			Summary:    "估算请求输入 Token 数量",
			SampleBody: fmt.Sprintf("{\n  \"model\": %q,\n  \"messages\": [{\"role\": \"user\", \"content\": \"Hello world\"}]\n}", antModel),
			BuiltIn:    true,
		},

		// Gemini
		{
			ID: "bi-gem-gen", Category: "gemini", Method: "POST", Path: "/v1beta/models/" + gemModel + ":generateContent",
			Auth: "x-goog-api-key / ?key=", Streaming: "JSON",
			Summary:    "Gemini 原生非流式内容生成",
			SampleBody: "{\n  \"contents\": [\n    {\"role\": \"user\", \"parts\": [{\"text\": \"你好，请列出 3 个 Go 性能调优技巧\"}]}\n  ]\n}",
			BuiltIn:    true,
		},
		{
			ID: "bi-gem-stream", Category: "gemini", Method: "POST", Path: "/v1beta/models/" + gemModel + ":streamGenerateContent?alt=sse",
			Auth: "x-goog-api-key / ?key=", Streaming: "SSE",
			Summary:    "Gemini 原生 SSE 流式内容生成（加 ?alt=sse）",
			SampleBody: "{\n  \"contents\": [\n    {\"role\": \"user\", \"parts\": [{\"text\": \"Write a haiku about latency.\"}]}\n  ]\n}",
			BuiltIn:    true,
		},
		{
			ID: "bi-gem-list", Category: "gemini", Method: "GET", Path: "/v1beta/models",
			Auth: "x-goog-api-key / ?key=", Streaming: "JSON",
			Summary: "获取 Gemini 协议模型清单",
			BuiltIn: true,
		},

		// Ollama
		{
			ID: "bi-oll-chat", Category: "ollama", Method: "POST", Path: "/api/chat",
			Auth: "可选 Bearer", Streaming: "NDJSON",
			Summary:    "Ollama 原生对话接口（兼容 Ollama CLI / Open WebUI）",
			SampleBody: fmt.Sprintf("{\n  \"model\": %q,\n  \"stream\": true,\n  \"messages\": [{\"role\": \"user\", \"content\": \"Hello Ollama!\"}]\n}", oaiModel),
			BuiltIn:    true,
		},
		{
			ID: "bi-oll-gen", Category: "ollama", Method: "POST", Path: "/api/generate",
			Auth: "可选 Bearer", Streaming: "NDJSON",
			Summary:    "Ollama 文本续写接口",
			SampleBody: fmt.Sprintf("{\n  \"model\": %q,\n  \"prompt\": \"Why is the sky blue?\",\n  \"stream\": false\n}", oaiModel),
			BuiltIn:    true,
		},
		{
			ID: "bi-oll-tags", Category: "ollama", Method: "GET", Path: "/api/tags",
			Auth: "可选 Bearer", Streaming: "JSON",
			Summary: "获取 Ollama 兼容模型标签列表",
			BuiltIn: true,
		},
		{
			ID: "bi-oll-show", Category: "ollama", Method: "POST", Path: "/api/show",
			Auth: "可选 Bearer", Streaming: "JSON",
			Summary:    "查询单个模型元信息与上下文配置",
			SampleBody: fmt.Sprintf("{\n  \"name\": %q\n}", oaiModel),
			BuiltIn:    true,
		},

		// Extensions / Media
		{
			ID: "bi-ext-img", Category: "extensions", Method: "POST", Path: "/api/v1/plugins/mytoken-media-studio/http/v1/images/generations",
			Auth: "Admin / Session", Streaming: "JSON",
			Summary:    "文生图（需启用「多模态媒体统一网关」插件）",
			SampleBody: "{\n  \"model\": \"gpt-image-1\",\n  \"prompt\": \"Minimalist glass prism logo on dark background\",\n  \"size\": \"1024x1024\"\n}",
			BuiltIn:    true,
		},
		{
			ID: "bi-ext-tts", Category: "extensions", Method: "POST", Path: "/api/v1/plugins/mytoken-media-studio/http/v1/audio/speech",
			Auth: "Admin / Session", Streaming: "Audio Binary",
			Summary:    "语音合成 TTS（需启用「多模态媒体统一网关」插件）",
			SampleBody: "{\n  \"model\": \"gpt-4o-mini-tts\",\n  \"voice\": \"alloy\",\n  \"input\": \"欢迎使用 myToken 多协议网关\"\n}",
			BuiltIn:    true,
		},
		{
			ID: "bi-ext-asr", Category: "extensions", Method: "POST", Path: "/api/v1/plugins/mytoken-media-studio/http/v1/audio/transcriptions",
			Auth: "Admin / Session", Streaming: "JSON (Multipart)",
			Summary: "语音转写 Whisper ASR（multipart/form-data 上传音频文件）",
			BuiltIn: true,
		},
		{
			ID: "bi-ext-rerank", Category: "extensions", Method: "POST", Path: "/api/v1/plugins/mytoken-media-studio/http/v1/rerank",
			Auth: "Admin / Session", Streaming: "JSON",
			Summary:    "文档相关性重排 Rerank",
			SampleBody: "{\n  \"model\": \"BAAI/bge-reranker-v2-m3\",\n  \"query\": \"Go zero-CGO gateway\",\n  \"documents\": [\"myToken is a zero-CGO AI gateway\", \"Unrelated document\"],\n  \"top_n\": 2\n}",
			BuiltIn:    true,
		},
		{
			ID: "bi-ext-mcp", Category: "extensions", Method: "POST", Path: "/api/v1/plugins/mytoken-agent-memory/http/mcp",
			Auth: "Admin / Session", Streaming: "JSON-RPC 2.0",
			Summary:    "跨客户端长期记忆 MCP Memory 服务（Streamable HTTP）",
			SampleBody: "{\n  \"jsonrpc\": \"2.0\",\n  \"id\": 1,\n  \"method\": \"tools/list\"\n}",
			BuiltIn:    true,
		},
		{
			ID: "bi-ext-prom", Category: "extensions", Method: "GET", Path: "/api/v1/plugins/mytoken-otel-observability/http/metrics",
			Auth: "Admin / Session", Streaming: "Prometheus Text",
			Summary: "Prometheus 实时指标抓取端点（请求量 / Token / 成本 / TTFT）",
			BuiltIn: true,
		},
	}
}

// APIDocsPlugin implements UIHandler and HTTPHandler for in-app API documentation & exports.
type APIDocsPlugin struct {
	mu           sync.RWMutex
	state        DocsState
	loaded       bool
	activeCat    string
	searchQuery  string
	selectedEpID string
	activeProto  string
	activeLang   string
	activeExport string // "" | markdown | openapi | llmstxt
	nowFn        func() time.Time
}

// NewAPIDocsPlugin constructs a new APIDocsPlugin.
func NewAPIDocsPlugin() *APIDocsPlugin {
	return &APIDocsPlugin{
		state:       defaultDocsState(),
		activeCat:   categoryTabOptions[0],
		activeProto: exampleProtoTabs[0],
		activeLang:  codeLangOptions[0],
		nowFn:       time.Now,
	}
}

// Handler wires the Sidecar SDK capabilities.
func (p *APIDocsPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		UI:   p,
		HTTP: p,
		OnInit: func(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
			p.ensureLoaded(ctx, host)
			p.applyBootstrapConfig(cfg)
			return nil
		},
		OnHealth: func(context.Context) error { return nil },
	}
}

func (p *APIDocsPlugin) applyBootstrapConfig(raw map[string]any) {
	if len(raw) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := raw["gateway_base_url"].(string); ok && strings.TrimSpace(s) != "" && p.state.Config.GatewayBaseURL == "http://127.0.0.1:3333" {
		p.state.Config.GatewayBaseURL = strings.TrimRight(strings.TrimSpace(s), "/")
	}
	if s, ok := raw["example_model"].(string); ok && strings.TrimSpace(s) != "" {
		p.state.Config.ExampleModel = strings.TrimSpace(s)
	}
}

func (p *APIDocsPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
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
		var saved DocsState
		if json.Unmarshal(raw, &saved) == nil {
			if strings.TrimSpace(saved.Config.Title) == "" {
				saved.Config.Title = defaultDocsState().Config.Title
			}
			if strings.TrimSpace(saved.Config.GatewayBaseURL) == "" {
				saved.Config.GatewayBaseURL = "http://127.0.0.1:3333"
			}
			if strings.TrimSpace(saved.Config.ExampleModel) == "" {
				saved.Config.ExampleModel = "gpt-4o"
			}
			if strings.TrimSpace(saved.Config.AnthropicModel) == "" {
				saved.Config.AnthropicModel = "claude-sonnet-4-6"
			}
			if strings.TrimSpace(saved.Config.GeminiModel) == "" {
				saved.Config.GeminiModel = "gemini-2.5-pro"
			}
			p.state = saved
		}
	}
}

func (p *APIDocsPlugin) persistState(ctx context.Context, host *sidecar.HostClient) error {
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

// AllEndpoints returns built-in endpoints combined with admin-defined custom endpoints.
func (p *APIDocsPlugin) AllEndpoints() []EndpointDoc {
	p.mu.RLock()
	cfg := p.state.Config
	custom := append([]EndpointDoc(nil), p.state.CustomEndpoints...)
	p.mu.RUnlock()
	all := builtInEndpoints(cfg)
	all = append(all, custom...)
	return all
}

// AddCustomEndpoint adds a custom external API route entry (e.g. image edits or vendor passthrough).
func (p *APIDocsPlugin) AddCustomEndpoint(ctx context.Context, host *sidecar.HostClient, ep EndpointDoc) (EndpointDoc, error) {
	ep.Method = strings.ToUpper(strings.TrimSpace(ep.Method))
	if ep.Method == "" {
		ep.Method = "POST"
	}
	ep.Path = strings.TrimSpace(ep.Path)
	if ep.Path == "" {
		return EndpointDoc{}, errors.New("接口路径不能为空（例如 /v1/images/edits）")
	}
	if !strings.HasPrefix(ep.Path, "/") {
		ep.Path = "/" + ep.Path
	}
	ep.Summary = strings.TrimSpace(ep.Summary)
	if ep.Summary == "" {
		return EndpointDoc{}, errors.New("功能说明不能为空")
	}
	ep.Category = normalizeCategory(ep.Category)
	if strings.TrimSpace(ep.Auth) == "" {
		ep.Auth = "Bearer <API_KEY>"
	}
	if strings.TrimSpace(ep.Streaming) == "" {
		ep.Streaming = "JSON"
	}
	ep.ID = fmt.Sprintf("custom-%d", p.nowFn().UnixNano()%1_000_000)
	ep.BuiltIn = false

	p.mu.Lock()
	p.state.CustomEndpoints = append(p.state.CustomEndpoints, ep)
	p.mu.Unlock()
	return ep, p.persistState(ctx, host)
}

// DeleteCustomEndpoint removes a custom endpoint by its ID or exact path.
func (p *APIDocsPlugin) DeleteCustomEndpoint(ctx context.Context, host *sidecar.HostClient, idOrPath string) error {
	key := strings.TrimSpace(idOrPath)
	if key == "" {
		return errors.New("请输入要删除的自定义接口 ID 或路径")
	}
	p.mu.Lock()
	idx := -1
	for i, ep := range p.state.CustomEndpoints {
		if strings.EqualFold(ep.ID, key) || strings.EqualFold(ep.Path, key) {
			idx = i
			break
		}
	}
	if idx < 0 {
		p.mu.Unlock()
		return fmt.Errorf("未找到自定义接口 %q（内置标准接口不可删除）", key)
	}
	removedID := p.state.CustomEndpoints[idx].ID
	p.state.CustomEndpoints = append(p.state.CustomEndpoints[:idx], p.state.CustomEndpoints[idx+1:]...)
	if p.selectedEpID == removedID {
		p.selectedEpID = ""
	}
	p.mu.Unlock()
	return p.persistState(ctx, host)
}

// ============================================================================
// Exporters: OpenAPI 3.1 JSON, Markdown, and llms.txt
// ============================================================================

// RenderOpenAPIJSON builds a standards-compliant OpenAPI 3.1.0 specification covering all endpoints.
func (p *APIDocsPlugin) RenderOpenAPIJSON() []byte {
	p.mu.RLock()
	cfg := p.state.Config
	p.mu.RUnlock()
	endpoints := p.AllEndpoints()

	paths := make(map[string]map[string]any)
	for _, ep := range endpoints {
		cleanPath := ep.Path
		if idx := strings.IndexByte(cleanPath, '?'); idx > 0 {
			cleanPath = cleanPath[:idx]
		}
		if paths[cleanPath] == nil {
			paths[cleanPath] = make(map[string]any)
		}
		methodKey := strings.ToLower(ep.Method)
		op := map[string]any{
			"summary":     ep.Summary,
			"tags":        []string{categoryDisplayZh(ep.Category)},
			"description": fmt.Sprintf("鉴权方式：%s · 响应模式：%s", ep.Auth, firstNonEmpty(ep.Streaming, "JSON")),
			"responses": map[string]any{
				"200": map[string]any{"description": "OK"},
				"401": map[string]any{"description": "Invalid or missing API key"},
				"429": map[string]any{"description": "Rate limit or upstream quota exceeded"},
			},
		}
		if methodKey == "post" || methodKey == "put" {
			op["requestBody"] = map[string]any{
				"required": true,
				"content": map[string]any{
					"application/json": map[string]any{
						"schema": map[string]any{"type": "object"},
					},
				},
			}
		}
		paths[cleanPath][methodKey] = op
	}

	spec := map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       cfg.Title,
			"version":     "1.0.0",
			"description": cfg.Notice,
		},
		"servers": []map[string]any{
			{"url": strings.TrimRight(cfg.GatewayBaseURL, "/"), "description": "myToken AI Gateway"},
		},
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"bearerAuth":      map[string]any{"type": "http", "scheme": "bearer"},
				"anthropicApiKey": map[string]any{"type": "apiKey", "in": "header", "name": "x-api-key"},
			},
		},
		"security": []map[string]any{{"bearerAuth": []string{}}},
		"paths":    paths,
	}
	raw, _ := json.MarshalIndent(spec, "", "  ")
	return raw
}

// RenderMarkdownDoc exports full Markdown documentation ready to paste into Feishu/Notion/README.
func (p *APIDocsPlugin) RenderMarkdownDoc() string {
	p.mu.RLock()
	cfg := p.state.Config
	p.mu.RUnlock()
	base := strings.TrimRight(cfg.GatewayBaseURL, "/")
	endpoints := p.AllEndpoints()

	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\n", cfg.Title)
	fmt.Fprintf(&sb, "- **网关基址 (Base URL)**: `%s`\n", base)
	fmt.Fprintf(&sb, "- **OpenAI SDK Base URL**: `%s/v1`\n", base)
	if cfg.Notice != "" {
		fmt.Fprintf(&sb, "\n> %s\n", cfg.Notice)
	}
	sb.WriteString("\n## 支持接口\n\n| 接口路径 | 协议分类 | 鉴权方式 | 功能说明 |\n| :--- | :--- | :--- | :--- |\n")
	for _, ep := range endpoints {
		fmt.Fprintf(&sb, "| `%s %s` | %s | `%s` | %s |\n",
			ep.Method, ep.Path, categoryDisplayZh(ep.Category), ep.Auth, ep.Summary)
	}
	sb.WriteString("\n## 快速调用示例 (cURL)\n\n```bash\n")
	sb.WriteString(renderCodeExample(cfg, "OpenAI Chat", "cURL"))
	sb.WriteString("\n```\n")
	return sb.String()
}

// RenderLLMsTxt exports a compact llms.txt index designed for Cursor / Claude Code / AI agents.
func (p *APIDocsPlugin) RenderLLMsTxt() string {
	p.mu.RLock()
	cfg := p.state.Config
	p.mu.RUnlock()
	base := strings.TrimRight(cfg.GatewayBaseURL, "/")
	endpoints := p.AllEndpoints()

	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\n", cfg.Title)
	fmt.Fprintf(&sb, "> Unified multi-protocol AI gateway at %s\n\n", base)
	sb.WriteString("## Authentication\n")
	sb.WriteString("- OpenAI / Ollama: `Authorization: Bearer <YOUR_API_KEY>`\n")
	sb.WriteString("- Anthropic: `x-api-key: <YOUR_API_KEY>` + `anthropic-version: 2023-06-01`\n")
	sb.WriteString("- Gemini: `x-goog-api-key: <YOUR_API_KEY>`\n\n")
	sb.WriteString("## Supported Endpoints\n")
	for _, ep := range endpoints {
		fmt.Fprintf(&sb, "- `%s %s%s`: %s\n", ep.Method, base, ep.Path, ep.Summary)
	}
	return sb.String()
}

// HandleHTTP exposes /openapi.json, /docs.md, and /llms.txt under /api/v1/plugins/mytoken-api-docs/http/*.
func (p *APIDocsPlugin) HandleHTTP(ctx context.Context, req sidecar.HTTPRequest) (*sidecar.HTTPResponse, error) {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))

	cleanPath := strings.TrimRight(strings.TrimSpace(req.Path), "/")
	if cleanPath == "" {
		cleanPath = "/"
	}
	switch cleanPath {
	case "/openapi.json":
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json; charset=utf-8"},
			Body:    p.RenderOpenAPIJSON(),
		}, nil
	case "/docs.md", "/markdown":
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "text/markdown; charset=utf-8"},
			Body:    []byte(p.RenderMarkdownDoc()),
		}, nil
	case "/llms.txt":
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "text/plain; charset=utf-8"},
			Body:    []byte(p.RenderLLMsTxt()),
		}, nil
	case "/", "/endpoints":
		raw, _ := json.Marshal(map[string]any{
			"service":   PluginID,
			"endpoints": p.AllEndpoints(),
			"exports":   []string{"/openapi.json", "/docs.md", "/llms.txt"},
		})
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json; charset=utf-8"},
			Body:    raw,
		}, nil
	default:
		return &sidecar.HTTPResponse{
			Status:  http.StatusNotFound,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    []byte(`{"error":"route not found; use GET /openapi.json, /docs.md, /llms.txt, or /endpoints"}`),
		}, nil
	}
}

// ============================================================================
// Meso SDUI Views & Interactive Actions
// ============================================================================

func (p *APIDocsPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))
	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *APIDocsPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	// Always sync tab selections if present in FormValues so no user click is ever dropped.
	p.mu.Lock()
	if cat, ok := resolveSegmented(ev.FormValues, "category_tab", categoryTabOptions); ok {
		p.activeCat = cat
	}
	if proto, ok := resolveSegmented(ev.FormValues, "example_proto", exampleProtoTabs); ok {
		p.activeProto = proto
	}
	if lang, ok := resolveSegmented(ev.FormValues, "code_lang", codeLangOptions); ok {
		p.activeLang = lang
	}
	p.mu.Unlock()

	switch strings.TrimSpace(ev.ActionID) {
	case "filter_category":
		// Also sync search query if typed.
		if _, exists := ev.FormValues["search_query"]; exists {
			p.mu.Lock()
			p.searchQuery = strVal(ev.FormValues["search_query"])
			p.mu.Unlock()
		}
		root := p.buildPage()
		return sdui.Response(&root), nil

	case "search_endpoints":
		p.mu.Lock()
		p.searchQuery = strVal(ev.FormValues["search_query"])
		p.mu.Unlock()
		root := p.buildPage()
		return sdui.Response(&root), nil

	case "reset_filter":
		p.mu.Lock()
		p.activeCat = categoryTabOptions[0]
		p.searchQuery = ""
		p.selectedEpID = ""
		p.mu.Unlock()
		root := p.buildPage()
		return sdui.Response(&root), nil

	case "select_endpoint":
		id := strVal(ev.FormValues["selected_row_id"])
		p.mu.Lock()
		if p.selectedEpID == id {
			p.selectedEpID = ""
		} else {
			p.selectedEpID = id
		}
		p.mu.Unlock()
		root := p.buildPage()
		return sdui.Response(&root), nil

	case "close_endpoint_detail":
		p.mu.Lock()
		p.selectedEpID = ""
		p.mu.Unlock()
		root := p.buildPage()
		return sdui.Response(&root), nil

	case "delete_selected_endpoint":
		p.mu.RLock()
		selID := p.selectedEpID
		p.mu.RUnlock()
		err := p.DeleteCustomEndpoint(ctx, host, selID)
		root := p.buildPage()
		if err != nil {
			return sdui.Response(&root).WithToast(err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast("已删除自定义接口 "+selID, sdui.ToneNeutral), nil

	case "switch_proto", "switch_lang":
		root := p.buildPage()
		return sdui.Response(&root), nil

	case "preview_markdown":
		p.mu.Lock()
		p.activeExport = "markdown"
		p.mu.Unlock()
		root := p.buildPage()
		return sdui.Response(&root).WithToast("已生成 Markdown 文档（可在下方代码框内全选复制）", sdui.ToneSuccess), nil

	case "preview_openapi":
		p.mu.Lock()
		p.activeExport = "openapi"
		p.mu.Unlock()
		root := p.buildPage()
		return sdui.Response(&root).WithToast("已生成 OpenAPI 3.1 JSON（可直接导入 Apifox / Postman）", sdui.ToneSuccess), nil

	case "preview_llmstxt":
		p.mu.Lock()
		p.activeExport = "llmstxt"
		p.mu.Unlock()
		root := p.buildPage()
		return sdui.Response(&root).WithToast("已生成 llms.txt（可直接投喂给 Cursor / Claude Code）", sdui.ToneSuccess), nil

	case "close_export":
		p.mu.Lock()
		p.activeExport = ""
		p.mu.Unlock()
		root := p.buildPage()
		return sdui.Response(&root), nil

	case "save_docs_config":
		p.mu.Lock()
		if s := strVal(ev.FormValues["doc_title"]); s != "" {
			p.state.Config.Title = s
		}
		if s := strVal(ev.FormValues["gateway_base_url"]); s != "" {
			p.state.Config.GatewayBaseURL = strings.TrimRight(s, "/")
		}
		if s := strVal(ev.FormValues["example_model"]); s != "" {
			p.state.Config.ExampleModel = s
		}
		if s := strVal(ev.FormValues["anthropic_model"]); s != "" {
			p.state.Config.AnthropicModel = s
		}
		if s := strVal(ev.FormValues["gemini_model"]); s != "" {
			p.state.Config.GeminiModel = s
		}
		if _, exists := ev.FormValues["doc_notice"]; exists {
			p.state.Config.Notice = strVal(ev.FormValues["doc_notice"])
		}
		p.mu.Unlock()
		_ = p.persistState(ctx, host)
		root := p.buildPage()
		return sdui.Response(&root).WithToast("API 文档配置已保存，所有示例代码已实时更新", sdui.ToneSuccess), nil

	case "add_endpoint":
		ep, err := p.AddCustomEndpoint(ctx, host, EndpointDoc{
			Category:   strVal(ev.FormValues["ep_category"]),
			Method:     strVal(ev.FormValues["ep_method"]),
			Path:       strVal(ev.FormValues["ep_path"]),
			Auth:       strVal(ev.FormValues["ep_auth"]),
			Summary:    strVal(ev.FormValues["ep_summary"]),
			SampleBody: strVal(ev.FormValues["ep_sample_body"]),
		})
		root := p.buildPage()
		if err != nil {
			return sdui.Response(&root).WithToast("添加失败："+err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast(fmt.Sprintf("已添加自定义接口：%s %s (%s)", ep.Method, ep.Path, ep.ID), sdui.ToneSuccess), nil

	case "delete_endpoint":
		key := strVal(ev.FormValues["del_ep_key"])
		err := p.DeleteCustomEndpoint(ctx, host, key)
		root := p.buildPage()
		if err != nil {
			return sdui.Response(&root).WithToast(err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast("已移除自定义接口 "+key, sdui.ToneNeutral), nil
	}

	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *APIDocsPlugin) GetPatches(context.Context) ([]sdui.UIPatch, error) { return nil, nil }

func (p *APIDocsPlugin) buildPage() sdui.UINode {
	p.mu.RLock()
	cfg := p.state.Config
	customCount := len(p.state.CustomEndpoints)
	activeCat := p.activeCat
	searchQ := p.searchQuery
	selectedEpID := p.selectedEpID
	activeProto := p.activeProto
	activeLang := p.activeLang
	activeExport := p.activeExport
	p.mu.RUnlock()

	all := p.AllEndpoints()
	base := strings.TrimRight(cfg.GatewayBaseURL, "/")

	// Filter endpoints by category tab + optional keyword query.
	filtered := make([]EndpointDoc, 0, len(all))
	var selectedEp *EndpointDoc
	qLower := strings.ToLower(strings.TrimSpace(searchQ))
	for i := range all {
		ep := all[i]
		if ep.ID == selectedEpID {
			cp := ep
			selectedEp = &cp
		}
		if !matchesCategoryTab(ep.Category, activeCat) {
			continue
		}
		if qLower != "" {
			hay := strings.ToLower(ep.Method + " " + ep.Path + " " + ep.Category + " " + categoryDisplayZh(ep.Category) + " " + ep.Auth + " " + ep.Summary)
			if !strings.Contains(hay, qLower) {
				continue
			}
		}
		filtered = append(filtered, ep)
	}

	kpis := sdui.Grid(4,
		sdui.KpiMetric("支持对外接口", fmt.Sprintf("%d", len(all)), fmt.Sprintf("内置 %d + 自定义 %d", len(all)-customCount, customCount), sdui.ToneAccent),
		sdui.KpiMetric("兼容协议体系", "5 套", "OpenAI · Anthropic · Gemini · Ollama · 扩展", sdui.ToneSuccess),
		sdui.KpiMetric("当前文档基址", base, "支持一键切换为公网域名", sdui.ToneNeutral),
		sdui.KpiMetric("当前筛选命中", fmt.Sprintf("%d / %d", len(filtered), len(all)), "分类："+activeCat, sdui.ToneWarning),
	).WithID("docs-kpi-grid")

	overviewCard := sdui.MesoCard(cfg.Title,
		sdui.Text(cfg.Notice).WithProp("muted", true),
		sdui.Divider(),
		sdui.KeyValueRow("OpenAI SDK Base URL", base+"/v1"),
		sdui.KeyValueRow("Anthropic SDK Base URL", base),
		sdui.KeyValueRow("Gemini Native Base URL", base+"/v1beta"),
		sdui.KeyValueRow("认证请求头", "Authorization: Bearer <API_KEY>  或  x-api-key: <API_KEY>"),
	).WithID("docs-overview-card")

	epCols := []sdui.TableColumnSpec{
		{ID: "route", TitleZh: "接口路径", TitleEn: "Endpoint", Width: 330, Renderer: "code"},
		{ID: "category", TitleZh: "分类", TitleEn: "Category", Width: 96, Renderer: "badge"},
		{ID: "auth", TitleZh: "鉴权方式", TitleEn: "Auth", Width: 150, Renderer: "text"},
		{ID: "summary", TitleZh: "功能说明（点击行查看详情与示例）", TitleEn: "Description", Renderer: "text"},
	}
	epRows := make([]map[string]any, 0, len(filtered))
	for _, ep := range filtered {
		summary := ep.Summary
		if !ep.BuiltIn {
			summary = fmt.Sprintf("[%s] %s", ep.ID, ep.Summary)
		}
		epRows = append(epRows, map[string]any{
			"id":       ep.ID,
			"route":    fmt.Sprintf("%s %s", ep.Method, ep.Path),
			"category": categoryDisplayZh(ep.Category),
			"auth":     ep.Auth,
			"summary":  summary,
		})
	}

	catIdx := optionIndex(categoryTabOptions, activeCat)
	endpointsCard := sdui.MesoCard("支持接口",
		sdui.Row(
			sdui.Segmented("category_tab", categoryTabOptions, activeCat).
				WithProp("value", catIdx).
				WithAction("filter_category").
				WithID("docs-cat-seg"),
			sdui.Spacer(0),
			sdui.Button("导出 Markdown", "preview_markdown", sdui.ToneNeutral).WithID("docs-exp-md"),
			sdui.Button("导出 OpenAPI 3.1", "preview_openapi", sdui.ToneNeutral).WithID("docs-exp-oa"),
			sdui.Button("导出 llms.txt", "preview_llmstxt", sdui.ToneNeutral).WithID("docs-exp-llms"),
		).WithProp("gap", 8).WithProp("wrap", true),
		sdui.Row(
			sdui.Input("search_query", "按路径或功能关键词筛选（如 images / stream / responses）…", searchQ).
				WithAction("search_endpoints").
				WithProp("grow", true).
				WithID("docs-search-in"),
			sdui.Button("筛选", "search_endpoints", sdui.ToneNeutral).WithID("docs-search-btn"),
			sdui.Button("重置", "reset_filter", sdui.ToneNeutral).WithID("docs-reset-btn"),
		).WithProp("gap", 8),
		sdui.Divider(),
		sdui.DataTable(epCols, epRows).WithAction("select_endpoint").WithID("docs-endpoints-table"),
	).WithID("docs-endpoints-card").
		WithProp("badge", fmt.Sprintf("显示 %d / %d 个接口", len(filtered), len(all))).
		WithTone(sdui.ToneAccent)

	var children []sdui.UINode
	children = append(children, kpis, overviewCard, endpointsCard)

	if selectedEp != nil {
		curlText := renderEndpointCurl(base, *selectedEp)
		detailItems := []sdui.UINode{
			sdui.Row(
				sdui.Badge(selectedEp.Method, sdui.ToneAccent),
				sdui.Text(base+selectedEp.Path).WithProp("variant", "mono"),
				sdui.Spacer(0),
				sdui.StatusPill(firstNonEmpty(selectedEp.Streaming, "JSON"), sdui.ToneSuccess),
				sdui.Button("收起详情", "close_endpoint_detail", sdui.ToneNeutral).WithID("docs-detail-close"),
			).WithProp("gap", 8),
			sdui.KeyValueRow("功能说明", selectedEp.Summary),
			sdui.KeyValueRow("鉴权请求头", selectedEp.Auth),
			codeEditorNode("docs-ep-curl", curlText, "bash", 165),
		}
		if !selectedEp.BuiltIn {
			detailItems = append(detailItems, sdui.Row(
				sdui.Badge("自定义接口 ID: "+selectedEp.ID, sdui.ToneWarning),
				sdui.Spacer(0),
				sdui.Button("删除此自定义接口", "delete_selected_endpoint", sdui.ToneDanger).WithID("docs-detail-del"),
			))
		}
		children = append(children, sdui.MesoCard("接口调用详情 · "+selectedEp.Method+" "+selectedEp.Path, detailItems...).
			WithID("docs-endpoint-detail").
			WithProp("variant", "elevated"))
	}

	if activeExport != "" {
		var title, content, lang string
		switch activeExport {
		case "openapi":
			title = "OpenAPI 3.1 JSON 导出预览（GET /api/v1/plugins/" + PluginID + "/http/openapi.json）"
			content = string(p.RenderOpenAPIJSON())
			lang = "json"
		case "llmstxt":
			title = "llms.txt 导出预览（GET /api/v1/plugins/" + PluginID + "/http/llms.txt）"
			content = p.RenderLLMsTxt()
			lang = "txt"
		default:
			title = "Markdown 文档导出预览（GET /api/v1/plugins/" + PluginID + "/http/docs.md）"
			content = p.RenderMarkdownDoc()
			lang = "md"
		}
		children = append(children, sdui.MesoCard(title,
			sdui.Row(
				sdui.Badge("只读代码框：支持 Cmd+A 全选复制", sdui.ToneSuccess),
				sdui.Spacer(0),
				sdui.Button("收起预览", "close_export", sdui.ToneNeutral).WithID("docs-exp-close"),
			),
			codeEditorNode("docs-export-ed", content, lang, 280),
		).WithID("docs-export-preview"))
	}

	protoIdx := optionIndex(exampleProtoTabs, activeProto)
	langIdx := optionIndex(codeLangOptions, activeLang)
	snippet := renderCodeExample(cfg, activeProto, activeLang)
	codeCard := sdui.MesoCard("快速调用示例（支持 5 套协议 × 4 种语言实时切换）",
		sdui.Row(
			sdui.Segmented("example_proto", exampleProtoTabs, activeProto).
				WithProp("value", protoIdx).
				WithAction("switch_proto").
				WithID("docs-proto-seg"),
			sdui.Spacer(0),
			sdui.Segmented("code_lang", codeLangOptions, activeLang).
				WithProp("value", langIdx).
				WithAction("switch_lang").
				WithID("docs-lang-seg"),
		).WithProp("gap", 8).WithProp("wrap", true),
		sdui.Divider(),
		codeEditorNode("docs-example-ed", snippet, editorLangExt(activeLang), 215),
	).WithID("docs-code-card").
		WithProp("badge", activeProto+" · "+activeLang).
		WithTone(sdui.ToneAccent)

	errCols := []sdui.TableColumnSpec{
		{ID: "code", TitleZh: "状态码", TitleEn: "Status", Width: 96, Renderer: "code"},
		{ID: "meaning", TitleZh: "常见原因", TitleEn: "Meaning", Width: 210, Renderer: "text"},
		{ID: "action", TitleZh: "排查与处理建议", TitleEn: "Resolution", Renderer: "text"},
	}
	errRows := []map[string]any{
		{"code": "401", "meaning": "API Key 缺失、无效或已禁用", "action": "检查 Authorization: Bearer mt-... 或 x-api-key 请求头是否正确"},
		{"code": "402", "meaning": "账户余额不足或日预算耗尽", "action": "在用户与钱包页充值、核销兑换码或调高预算上限"},
		{"code": "404", "meaning": "当前分组未绑定支持该模型的渠道", "action": "检查模型名称拼写，或在分组与路由页配置模型映射 / 关联渠道"},
		{"code": "429", "meaning": "触发 RPM/TPM 限流或上游额度受限", "action": "建议启用指数退避重试，并在分组中配置多渠道自动故障切换"},
		{"code": "502 / 504", "meaning": "上游渠道不可达或流式首字超时", "action": "前往「调度诊断」查看渠道健康状态，或开启备用渠道容灾"},
	}
	errCard := sdui.MesoCard("常见状态码与排错速查",
		sdui.DataTable(errCols, errRows).WithID("docs-errors-table"),
	).WithID("docs-errors-card")

	manageCard := sdui.MesoCard("文档维护：自定义接口说明与对外域名",
		sdui.SettingRow("文档标题与对外网关地址", "填写公网域名（如 https://api.yourdomain.com）后，所有示例、详情与导出自动同步",
			sdui.Row(
				sdui.Input("doc_title", "myToken 对外 API 接入指南", cfg.Title).WithProp("width", 200).WithID("docs-cfg-title"),
				sdui.Input("gateway_base_url", "https://api.example.com", cfg.GatewayBaseURL).WithProp("width", 230).WithID("docs-cfg-url"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("示例模型配置（OpenAI / Anthropic / Gemini）", "展示在上方多语言快速调用代码段中",
			sdui.Row(
				sdui.Input("example_model", "gpt-4o", cfg.ExampleModel).WithProp("width", 130).WithID("docs-cfg-oai"),
				sdui.Input("anthropic_model", "claude-sonnet-4-6", cfg.AnthropicModel).WithProp("width", 155).WithID("docs-cfg-ant"),
				sdui.Input("gemini_model", "gemini-2.5-pro", cfg.GeminiModel).WithProp("width", 145).WithID("docs-cfg-gem"),
			).WithProp("gap", 6),
		),
		sdui.Divider(),
		sdui.SettingRow("顶部接入公告", "可写计费说明、并发限制或技术支持方式",
			sdui.Row(
				sdui.Input("doc_notice", "接入公告说明…", cfg.Notice).WithProp("width", 330).WithID("docs-cfg-notice"),
				sdui.Button("保存文档设置", "save_docs_config", sdui.ToneAccent).WithID("docs-cfg-save"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("新增自定义接口条目", "例如补充图片编辑、火山原样透传或异步生图等自定义接口说明",
			sdui.Row(
				sdui.Select("ep_method", []string{"POST", "GET", "PUT", "DELETE"}, "POST").WithID("docs-ep-method"),
				sdui.Select("ep_category", []string{"custom", "openai", "anthropic", "gemini", "extensions"}, "custom").WithID("docs-ep-cat"),
				sdui.Input("ep_path", "/v1/images/edits", "").WithProp("width", 210).WithID("docs-ep-path"),
			).WithProp("gap", 6),
		),
		sdui.Divider(),
		sdui.SettingRow("功能说明与鉴权头", "新增后将同步出现在「支持接口」表、Markdown、OpenAPI 3.1 与 llms.txt 中",
			sdui.Row(
				sdui.Input("ep_summary", "如：图片编辑，支持传入 1~10 张参考图", "").WithProp("width", 260).WithID("docs-ep-sum"),
				sdui.Input("ep_auth", "Bearer <API_KEY>", "Bearer <API_KEY>").WithProp("width", 145).WithID("docs-ep-auth"),
				sdui.Button("添加接口", "add_endpoint", sdui.ToneAccent).WithID("docs-ep-add"),
			).WithProp("gap", 6),
		),
		sdui.Divider(),
		sdui.SettingRow("可选请求体 JSON 示例（点击该行时自动生成 cURL）", "留空将自动生成基础模板",
			sdui.Input("ep_sample_body", `{"model":"seedream-3-0","prompt":"..."}`, "").WithProp("width", 380).WithID("docs-ep-body"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Input("del_ep_key", "输入自定义接口 ID 或路径删除（也可点击行后在详情中删除）", "").WithProp("width", 340).WithID("docs-ep-del-in"),
			sdui.Button("删除自定义接口", "delete_endpoint", sdui.ToneDanger).WithID("docs-ep-del-btn"),
		).WithProp("gap", 8),
	).WithID("docs-manage-card")

	children = append(children, codeCard, errCard, manageCard)
	return sdui.Column(children...).WithID("api-docs-root").WithProp("gap", 12)
}

// codeEditorNode creates a read-only syntax-highlighted editor whose BindKey incorporates a
// short content hash so ViewState.EditorState always refreshes immediately on tab/config changes.
func codeEditorNode(prefix, code, lang string, height float64) sdui.UINode {
	sum := sha256.Sum256([]byte(lang + "\x00" + code))
	tag := hex.EncodeToString(sum[:4])
	key := prefix + "-" + tag
	return sdui.UINode{
		ID:      key,
		Kind:    sdui.NodeCodeEditor,
		BindKey: key,
		Props: map[string]any{
			"value":     code,
			"code":      code,
			"language":  lang,
			"read_only": true,
			"height":    height,
		},
	}
}

func renderEndpointCurl(base string, ep EndpointDoc) string {
	fullURL := base + ep.Path
	var authHeader string
	switch ep.Category {
	case "anthropic":
		authHeader = "  -H \"x-api-key: mt-your-api-key\" \\\n  -H \"anthropic-version: 2023-06-01\""
	case "gemini":
		authHeader = "  -H \"x-goog-api-key: mt-your-api-key\""
	default:
		authHeader = "  -H \"Authorization: Bearer mt-your-api-key\""
	}
	if ep.Method == "GET" {
		return fmt.Sprintf("curl -X GET %q \\\n%s", fullURL, authHeader)
	}
	body := strings.TrimSpace(ep.SampleBody)
	if body == "" {
		body = "{\n  \"model\": \"gpt-4o\"\n}"
	}
	return fmt.Sprintf("curl -X %s %q \\\n%s \\\n  -H \"Content-Type: application/json\" \\\n  -d '%s'", ep.Method, fullURL, authHeader, body)
}

func renderCodeExample(cfg DocsConfig, proto, lang string) string {
	base := strings.TrimRight(cfg.GatewayBaseURL, "/")
	oaiModel := firstNonEmpty(cfg.ExampleModel, "gpt-4o")
	antModel := firstNonEmpty(cfg.AnthropicModel, "claude-sonnet-4-6")
	gemModel := firstNonEmpty(cfg.GeminiModel, "gemini-2.5-pro")

	switch proto {
	case "OpenAI Responses":
		switch lang {
		case "Python":
			return fmt.Sprintf(`from openai import OpenAI

client = OpenAI(base_url="%s/v1", api_key="mt-your-api-key")
resp = client.responses.create(
    model="%s",
    input="用三句话解释 OpenAI Responses API 的优势",
)
print(resp.output_text)`, base, oaiModel)
		case "TypeScript":
			return fmt.Sprintf(`import OpenAI from "openai";

const client = new OpenAI({ baseURL: "%s/v1", apiKey: "mt-your-api-key" });
const resp = await client.responses.create({
  model: "%s",
  input: "Summarize Go concurrency in 3 bullets.",
});
console.log(resp.output_text);`, base, oaiModel)
		case "Go":
			return fmt.Sprintf(`body := `+"`"+`{"model":"%s","input":"Hello Responses API"}`+"`"+`
req, _ := http.NewRequest("POST", "%s/v1/responses", strings.NewReader(body))
req.Header.Set("Authorization", "Bearer mt-your-api-key")
req.Header.Set("Content-Type", "application/json")
resp, err := http.DefaultClient.Do(req)`, oaiModel, base)
		default:
			return fmt.Sprintf(`curl %s/v1/responses \
  -H "Authorization: Bearer mt-your-api-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"%s","stream":true,"input":"Hello Responses API!"}'`, base, oaiModel)
		}

	case "Anthropic":
		switch lang {
		case "Python":
			return fmt.Sprintf(`import anthropic

client = anthropic.Anthropic(
    base_url="%s",
    api_key="mt-your-api-key",
)
msg = client.messages.create(
    model="%s",
    max_tokens=1024,
    messages=[{"role": "user", "content": "你好 Claude!"}],
)
print(msg.content[0].text)`, base, antModel)
		case "TypeScript":
			return fmt.Sprintf(`import Anthropic from "@anthropic-ai/sdk";

const client = new Anthropic({
  baseURL: "%s",
  apiKey: "mt-your-api-key",
});
const msg = await client.messages.create({
  model: "%s",
  max_tokens: 1024,
  messages: [{ role: "user", content: "Hello Claude!" }],
});
console.log(msg.content);`, base, antModel)
		case "Go":
			return fmt.Sprintf(`body := `+"`"+`{"model":"%s","max_tokens":1024,"messages":[{"role":"user","content":"Hello Claude!"}]}`+"`"+`
req, _ := http.NewRequest("POST", "%s/v1/messages", strings.NewReader(body))
req.Header.Set("x-api-key", "mt-your-api-key")
req.Header.Set("anthropic-version", "2023-06-01")
req.Header.Set("Content-Type", "application/json")
resp, err := http.DefaultClient.Do(req)`, antModel, base)
		default:
			return fmt.Sprintf(`curl %s/v1/messages \
  -H "x-api-key: mt-your-api-key" \
  -H "anthropic-version: 2023-06-01" \
  -H "Content-Type: application/json" \
  -d '{"model":"%s","max_tokens":1024,"stream":true,"messages":[{"role":"user","content":"Hello!"}]}'`, base, antModel)
		}

	case "Gemini":
		switch lang {
		case "Python":
			return fmt.Sprintf(`from google import genai
from google.genai import types

client = genai.Client(
    api_key="mt-your-api-key",
    http_options=types.HttpOptions(base_url="%s"),
)
resp = client.models.generate_content(
    model="%s",
    contents="你好 Gemini，请用中文回答",
)
print(resp.text)`, base, gemModel)
		case "TypeScript":
			return fmt.Sprintf(`const res = await fetch("%s/v1beta/models/%s:generateContent", {
  method: "POST",
  headers: {
    "x-goog-api-key": "mt-your-api-key",
    "Content-Type": "application/json",
  },
  body: JSON.stringify({
    contents: [{ role: "user", parts: [{ text: "Hello Gemini!" }] }],
  }),
});
console.log(await res.json());`, base, gemModel)
		case "Go":
			return fmt.Sprintf(`body := `+"`"+`{"contents":[{"role":"user","parts":[{"text":"Hello Gemini!"}]}]}`+"`"+`
req, _ := http.NewRequest("POST", "%s/v1beta/models/%s:generateContent", strings.NewReader(body))
req.Header.Set("x-goog-api-key", "mt-your-api-key")
req.Header.Set("Content-Type", "application/json")
resp, err := http.DefaultClient.Do(req)`, base, gemModel)
		default:
			return fmt.Sprintf(`curl "%s/v1beta/models/%s:streamGenerateContent?alt=sse" \
  -H "x-goog-api-key: mt-your-api-key" \
  -H "Content-Type: application/json" \
  -d '{"contents":[{"role":"user","parts":[{"text":"Hello Gemini!"}]}]}'`, base, gemModel)
		}

	case "Ollama":
		switch lang {
		case "Python":
			return fmt.Sprintf(`import requests

resp = requests.post(
    "%s/api/chat",
    headers={"Authorization": "Bearer mt-your-api-key"},
    json={"model": "%s", "stream": False, "messages": [{"role": "user", "content": "Hello Ollama!"}]},
)
print(resp.json()["message"]["content"])`, base, oaiModel)
		case "TypeScript":
			return fmt.Sprintf(`const res = await fetch("%s/api/chat", {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: "Bearer mt-your-api-key" },
  body: JSON.stringify({
    model: "%s",
    stream: false,
    messages: [{ role: "user", content: "Hello Ollama!" }],
  }),
});
console.log(await res.json());`, base, oaiModel)
		case "Go":
			return fmt.Sprintf(`body := `+"`"+`{"model":"%s","stream":false,"messages":[{"role":"user","content":"Hello Ollama!"}]}`+"`"+`
req, _ := http.NewRequest("POST", "%s/api/chat", strings.NewReader(body))
req.Header.Set("Content-Type", "application/json")
resp, err := http.DefaultClient.Do(req)`, oaiModel, base)
		default:
			return fmt.Sprintf(`curl %s/api/chat \
  -H "Authorization: Bearer mt-your-api-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"%s","stream":false,"messages":[{"role":"user","content":"Hello Ollama!"}]}'`, base, oaiModel)
		}

	default: // OpenAI Chat
		switch lang {
		case "Python":
			return fmt.Sprintf(`from openai import OpenAI

client = OpenAI(
    base_url="%s/v1",
    api_key="mt-your-api-key",
)

resp = client.chat.completions.create(
    model="%s",
    messages=[{"role": "user", "content": "你好，介绍一下你自己"}],
    stream=True,
)
for chunk in resp:
    if chunk.choices and chunk.choices[0].delta.content:
        print(chunk.choices[0].delta.content, end="", flush=True)`, base, oaiModel)
		case "TypeScript":
			return fmt.Sprintf(`import OpenAI from "openai";

const client = new OpenAI({
  baseURL: "%s/v1",
  apiKey: process.env.MYTOKEN_API_KEY || "mt-your-api-key",
});

const completion = await client.chat.completions.create({
  model: "%s",
  messages: [{ role: "user", content: "Hello from TypeScript!" }],
});
console.log(completion.choices[0].message.content);`, base, oaiModel)
		case "Go":
			return fmt.Sprintf(`reqBody := `+"`"+`{"model":"%s","messages":[{"role":"user","content":"Hello from Go!"}]}`+"`"+`
req, _ := http.NewRequest("POST", "%s/v1/chat/completions", strings.NewReader(reqBody))
req.Header.Set("Authorization", "Bearer mt-your-api-key")
req.Header.Set("Content-Type", "application/json")
resp, err := http.DefaultClient.Do(req)`, oaiModel, base)
		default:
			return fmt.Sprintf(`curl %s/v1/chat/completions \
  -H "Authorization: Bearer mt-your-api-key" \
  -H "Content-Type: application/json" \
  -d '{"model":"%s","stream":true,"messages":[{"role":"user","content":"Hello!"}]}'`, base, oaiModel)
		}
	}
}

func resolveSegmented(vals map[string]any, key string, options []string) (string, bool) {
	if vals == nil || len(options) == 0 {
		return "", false
	}
	if lbl := strVal(vals[key+"_label"]); lbl != "" {
		for _, opt := range options {
			if opt == lbl {
				return opt, true
			}
		}
	}
	raw, exists := vals[key]
	if !exists || raw == nil {
		return "", false
	}
	if idx, ok := asInt(raw); ok && idx >= 0 && idx < len(options) {
		return options[idx], true
	}
	s := strVal(raw)
	for _, opt := range options {
		if opt == s {
			return opt, true
		}
	}
	return "", false
}

func optionIndex(options []string, target string) int {
	for i, opt := range options {
		if opt == target {
			return i
		}
	}
	return 0
}

func editorLangExt(lang string) string {
	switch lang {
	case "Python":
		return "py"
	case "TypeScript":
		return "ts"
	case "Go":
		return "go"
	default:
		return "bash"
	}
}

func matchesCategoryTab(cat, tab string) bool {
	switch tab {
	case "", "全部":
		return true
	case "OpenAI":
		return cat == "openai"
	case "Anthropic":
		return cat == "anthropic"
	case "Gemini":
		return cat == "gemini"
	case "Ollama":
		return cat == "ollama"
	case "扩展与自定义":
		return cat == "extensions" || cat == "custom"
	default:
		return true
	}
}

func normalizeCategory(cat string) string {
	switch strings.ToLower(strings.TrimSpace(cat)) {
	case "openai", "anthropic", "gemini", "ollama", "extensions":
		return strings.ToLower(strings.TrimSpace(cat))
	default:
		return "custom"
	}
}

func categoryDisplayZh(cat string) string {
	switch cat {
	case "openai":
		return "OpenAI"
	case "anthropic":
		return "Anthropic"
	case "gemini":
		return "Gemini"
	case "ollama":
		return "Ollama"
	case "extensions":
		return "扩展插件"
	default:
		return "自定义接口"
	}
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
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
		return n, err == nil
	default:
		return 0, false
	}
}
