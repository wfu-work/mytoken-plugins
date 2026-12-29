package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical manifest identifier for the Amazon Bedrock adapter.
	PluginID = "mytoken-provider-bedrock"

	PlatformBedrock = "bedrock"
	DefaultRegion   = "us-east-1"

	AuthModeIAM = "IAM 长期凭证 (AccessKey)"
	AuthModeSTS = "STS 临时会话令牌 (X-Amz-Security-Token)"

	kvCollectionBedrock = "bedrock_state"
	kvKeyConfig         = "config"
	kvKeyLatest         = "latest"

	defaultProbeTimeout      = 15 * time.Second
	maxErrorBodyBytes        = 16 << 10
	maxProbeBodyBytes        = 4 << 20
	maxEventStreamFrameBytes = 16 << 20
)

// BedrockConfig holds user-editable plugin defaults persisted in KV.
type BedrockConfig struct {
	DefaultRegion    string `json:"default_region"`
	EndpointOverride string `json:"endpoint_override,omitempty"`
}

// BedrockTelemetry caches the latest real Probe outcome for a provider in KV.
// Zero fake or pre-seeded data: before a real Probe runs, Probed is false.
type BedrockTelemetry struct {
	ProviderID string    `json:"provider_id"`
	Region     string    `json:"region"`
	AuthMode   string    `json:"auth_mode"`
	Endpoint   string    `json:"endpoint"`
	Probed     bool      `json:"probed"`
	Healthy    bool      `json:"healthy"`
	LatencyMs  int       `json:"latency_ms"`
	Models     []string  `json:"models,omitempty"`
	Error      string    `json:"error,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// BedrockCredentials holds normalized AWS credentials parsed from provider credentials.
type BedrockCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Region          string
	BaseURL         string
	ProxyURL        string
}

// AuthMode returns a human-readable auth mode label without exposing any secret material.
func (c BedrockCredentials) AuthMode() string {
	if c.SessionToken != "" {
		return AuthModeSTS
	}
	return AuthModeIAM
}

// Plugin implements myToken's Amazon Bedrock ProviderAdapter and Meso SDUI UIHandler.
type Plugin struct {
	streamClient *http.Client
	probeClient  *http.Client
	nowFunc      func() time.Time

	mu               sync.RWMutex
	defaultRegion    string
	endpointOverride string
	telemetry        map[string]BedrockTelemetry
	probeCreds       map[string]map[string]any
	lastProviderID   string
}

// NewPlugin constructs an Amazon Bedrock provider plugin with zero fake initial telemetry.
func NewPlugin() *Plugin {
	return &Plugin{
		streamClient:  &http.Client{Transport: newTransport("")},
		probeClient:   &http.Client{Transport: newTransport(""), Timeout: defaultProbeTimeout},
		nowFunc:       func() time.Time { return time.Now().UTC() },
		defaultRegion: DefaultRegion,
		telemetry:     make(map[string]BedrockTelemetry),
		probeCreds:    make(map[string]map[string]any),
	}
}

// Handler wires the Bedrock plugin into sidecar.Serve / sidecar.ServeStdio.
func (p *Plugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Provider: p,
		UI:       p,
		OnInit:   p.onInit,
		OnHealth: func(_ context.Context) error { return nil },
	}
}

func (p *Plugin) onInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	if cfg != nil {
		if r := strings.TrimSpace(asString(cfg["default_region"])); r != "" {
			p.defaultRegion = r
		}
		if ep := strings.TrimRight(strings.TrimSpace(asString(cfg["endpoint_override"])), "/"); ep != "" {
			p.endpointOverride = ep
		}
	}
	p.mu.Unlock()

	if host != nil {
		if raw, _, found, err := host.KVGet(ctx, kvCollectionBedrock, kvKeyConfig); err == nil && found && len(raw) > 0 {
			var saved BedrockConfig
			if json.Unmarshal(raw, &saved) == nil {
				p.mu.Lock()
				if saved.DefaultRegion != "" {
					p.defaultRegion = saved.DefaultRegion
				}
				p.endpointOverride = strings.TrimRight(strings.TrimSpace(saved.EndpointOverride), "/")
				p.mu.Unlock()
			}
		}
		if raw, _, found, err := host.KVGet(ctx, kvCollectionBedrock, kvKeyLatest); err == nil && found && len(raw) > 0 {
			var tel BedrockTelemetry
			if json.Unmarshal(raw, &tel) == nil && tel.ProviderID != "" {
				p.mu.Lock()
				p.telemetry[tel.ProviderID] = tel
				p.lastProviderID = tel.ProviderID
				p.mu.Unlock()
			}
		}
	}
	return nil
}

func (p *Plugin) extractCreds(explicitBaseURL, explicitProxyURL string, creds map[string]any) BedrockCredentials {
	p.mu.RLock()
	defRegion := p.defaultRegion
	defEndpoint := p.endpointOverride
	p.mu.RUnlock()
	if defRegion == "" {
		defRegion = DefaultRegion
	}

	region := firstNonEmpty(
		strings.TrimSpace(asString(creds["aws_region"])),
		strings.TrimSpace(asString(creds["region"])),
		defRegion,
	)
	baseURL := firstNonEmpty(
		strings.TrimRight(strings.TrimSpace(explicitBaseURL), "/"),
		strings.TrimRight(strings.TrimSpace(asString(creds["base_url"])), "/"),
		defEndpoint,
	)
	proxyURL := firstNonEmpty(
		strings.TrimSpace(explicitProxyURL),
		strings.TrimSpace(asString(creds["proxy_url"])),
	)

	return BedrockCredentials{
		AccessKeyID:     strings.TrimSpace(asString(creds["aws_access_key_id"])),
		SecretAccessKey: asString(creds["aws_secret_access_key"]),
		SessionToken:    strings.TrimSpace(asString(creds["aws_session_token"])),
		Region:          region,
		BaseURL:         baseURL,
		ProxyURL:        proxyURL,
	}
}

// InvokeStream translates a canonical IRRequest into an Amazon Bedrock Converse
// or ConverseStream API call signed with AWS SigV4 (Service: "bedrock", Few: true, Twice: true)
// and emits canonical IREvent frames.
func (p *Plugin) InvokeStream(ctx context.Context, req sidecar.ProviderInvokeRequest, stream *sidecar.StreamEmitter) error {
	if strings.TrimSpace(req.Request.Model) == "" {
		return errors.New("provider-bedrock: request model is required")
	}
	creds := p.extractCreds(req.BaseURL, req.ProxyURL, req.Credentials)
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return errors.New("provider-bedrock: aws_access_key_id and aws_secret_access_key are required")
	}

	payload, err := BuildConversePayload(req.Request)
	if err != nil {
		return err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("provider-bedrock: marshal converse payload: %w", err)
	}

	runtimeBase := creds.BaseURL
	if runtimeBase == "" {
		runtimeBase = fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", creds.Region)
	}
	action := "converse"
	if req.Request.Stream {
		action = "converse-stream"
	}
	endpointURL, err := buildBedrockModelURL(runtimeBase, req.Request.Model, action)
	if err != nil {
		return fmt.Errorf("provider-bedrock: build model endpoint: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL.String(), bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("provider-bedrock: create request: %w", err)
	}
	// Preserve exact single-encoded model path (e.g. ':' -> %3A, ARN '/' -> %2F) for wire & SigV4 double encoding.
	httpReq.URL.Path = endpointURL.Path
	httpReq.URL.RawPath = endpointURL.RawPath

	httpReq.Header.Set("Content-Type", "application/json")
	if req.Request.Stream {
		httpReq.Header.Set("Accept", "application/vnd.amazon.eventstream")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	for k, v := range req.Headers {
		if strings.TrimSpace(k) == "" {
			continue
		}
		httpReq.Header.Set(k, v)
	}

	signer := SigV4Signer{
		AccessKeyID:     creds.AccessKeyID,
		SecretAccessKey: creds.SecretAccessKey,
		SessionToken:    creds.SessionToken,
		Region:          creds.Region,
		Service:         PlatformBedrock,
		Few:             true,
		Twice:           true,
	}
	if err := signer.Sign(httpReq, SHA256Hex(bodyBytes), p.nowFunc()); err != nil {
		return fmt.Errorf("provider-bedrock: sigv4 sign: %w", err)
	}

	client := p.httpClientForStream(creds.ProxyURL)
	resp, err := client.Do(httpReq)
	if err != nil {
		safeErr := redactCredentials(err.Error(), creds)
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: "upstream_network_error",
			ErrorMsg:  safeErr,
			Terminal:  true,
		})
		return fmt.Errorf("provider-bedrock: request failed: %s", safeErr)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		msg := redactCredentials(strings.TrimSpace(string(rawErr)), creds)
		if msg == "" {
			msg = resp.Status
		}
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: fmt.Sprintf("http_%d", resp.StatusCode),
			ErrorMsg:  msg,
			Terminal:  true,
		})
		return fmt.Errorf("provider-bedrock: upstream HTTP %d: %s", resp.StatusCode, msg)
	}

	if host := sidecar.HostFromContext(ctx); host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("bedrock invoke provider=%s region=%s model=%s stream=%v",
			req.ProviderID, creds.Region, req.Request.Model, req.Request.Stream))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	switch {
	case strings.Contains(ct, "application/vnd.amazon.eventstream"):
		return consumeBedrockEventStream(resp.Body, req.Request.Model, stream)
	case strings.Contains(ct, "text/event-stream"):
		return consumeBedrockSSE(resp.Body, req.Request.Model, stream)
	default:
		return consumeBedrockConverseJSON(resp.Body, req.Request.Model, stream)
	}
}

// Probe sends a SigV4-signed GET /foundation-models request to Amazon Bedrock
// (or base_url override) to verify credentials, measure real latency, and discover models.
func (p *Plugin) Probe(ctx context.Context, providerID string, credsMap map[string]any) (*sidecar.ProviderProbeResult, error) {
	if strings.TrimSpace(providerID) == "" {
		providerID = "bedrock-default"
	}
	creds := p.extractCreds("", "", credsMap)

	p.mu.Lock()
	p.probeCreds[providerID] = cloneMap(credsMap)
	p.mu.Unlock()

	controlBase := creds.BaseURL
	if controlBase == "" {
		controlBase = fmt.Sprintf("https://bedrock.%s.amazonaws.com", creds.Region)
	}
	endpoint := strings.TrimRight(controlBase, "/") + "/foundation-models"

	start := time.Now()
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		errMsg := "missing aws_access_key_id or aws_secret_access_key"
		res := &sidecar.ProviderProbeResult{
			Healthy:   false,
			LatencyMs: 1,
			Error:     errMsg,
			Extra: map[string]any{
				"region":    creds.Region,
				"auth_mode": creds.AuthMode(),
				"endpoint":  endpoint,
			},
		}
		p.saveTelemetry(ctx, BedrockTelemetry{
			ProviderID: providerID,
			Region:     creds.Region,
			AuthMode:   creds.AuthMode(),
			Endpoint:   endpoint,
			Probed:     true,
			Healthy:    false,
			LatencyMs:  1,
			Error:      errMsg,
			UpdatedAt:  p.nowFunc(),
		})
		return res, nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("provider-bedrock: build probe request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")

	signer := SigV4Signer{
		AccessKeyID:     creds.AccessKeyID,
		SecretAccessKey: creds.SecretAccessKey,
		SessionToken:    creds.SessionToken,
		Region:          creds.Region,
		Service:         PlatformBedrock,
		Few:             true,
		Twice:           true,
	}
	if err := signer.Sign(httpReq, emptySHA256Hex, p.nowFunc()); err != nil {
		return nil, fmt.Errorf("provider-bedrock: sign probe request: %w", err)
	}

	client := p.httpClientForProbe(creds.ProxyURL)
	resp, reqErr := client.Do(httpReq)
	latencyMs := int(time.Since(start).Milliseconds())
	if latencyMs < 1 {
		latencyMs = 1
	}

	var (
		healthy bool
		models  []string
		errText string
	)
	if reqErr != nil {
		errText = redactCredentials(reqErr.Error(), creds)
	} else {
		defer resp.Body.Close()
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
		if readErr != nil {
			errText = redactCredentials(readErr.Error(), creds)
		} else if resp.StatusCode >= 400 {
			msg := strings.TrimSpace(string(body))
			if msg == "" {
				msg = resp.Status
			}
			errText = redactCredentials(fmt.Sprintf("HTTP %d: %s", resp.StatusCode, msg), creds)
		} else {
			var parsed struct {
				ModelSummaries []struct {
					ModelID string `json:"modelId"`
				} `json:"modelSummaries"`
			}
			if uErr := json.Unmarshal(body, &parsed); uErr != nil {
				errText = redactCredentials("decode foundation-models response: "+uErr.Error(), creds)
			} else {
				seen := make(map[string]struct{}, len(parsed.ModelSummaries))
				for _, m := range parsed.ModelSummaries {
					id := strings.TrimSpace(m.ModelID)
					if id == "" {
						continue
					}
					if _, dup := seen[id]; dup {
						continue
					}
					seen[id] = struct{}{}
					models = append(models, id)
				}
				healthy = true
			}
		}
	}

	balanceText := ""
	if healthy {
		balanceText = fmt.Sprintf("%s · %d 个模型", creds.Region, len(models))
	}

	tel := BedrockTelemetry{
		ProviderID: providerID,
		Region:     creds.Region,
		AuthMode:   creds.AuthMode(),
		Endpoint:   endpoint,
		Probed:     true,
		Healthy:    healthy,
		LatencyMs:  latencyMs,
		Models:     models,
		Error:      errText,
		UpdatedAt:  p.nowFunc(),
	}
	p.saveTelemetry(ctx, tel)

	return &sidecar.ProviderProbeResult{
		Healthy:     healthy,
		LatencyMs:   latencyMs,
		BalanceText: balanceText,
		Models:      models,
		Error:       errText,
		Extra: map[string]any{
			"region":    creds.Region,
			"auth_mode": creds.AuthMode(),
			"endpoint":  endpoint,
		},
	}, nil
}

// ============================================================================
// Bedrock Converse Request Builder
// ============================================================================

// BuildConversePayload converts a canonical sidecar.IRRequest into an Amazon Bedrock Converse JSON body.
func BuildConversePayload(irReq sidecar.IRRequest) (map[string]any, error) {
	if strings.TrimSpace(irReq.Model) == "" {
		return nil, errors.New("provider-bedrock: model is required")
	}

	var systemBlocks []map[string]any
	for _, part := range irReq.System {
		if part.Kind == sidecar.PartText && strings.TrimSpace(part.Text) != "" {
			systemBlocks = append(systemBlocks, map[string]any{"text": part.Text})
		}
	}

	var messages []map[string]any
	appendMessage := func(role string, blocks []map[string]any) {
		if len(blocks) == 0 {
			return
		}
		if len(messages) > 0 && messages[len(messages)-1]["role"] == role {
			prev := messages[len(messages)-1]["content"].([]map[string]any)
			messages[len(messages)-1]["content"] = append(prev, blocks...)
			return
		}
		messages = append(messages, map[string]any{
			"role":    role,
			"content": blocks,
		})
	}

	for _, m := range irReq.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "system" || role == "developer" {
			for _, part := range m.Parts {
				if part.Kind == sidecar.PartText && strings.TrimSpace(part.Text) != "" {
					systemBlocks = append(systemBlocks, map[string]any{"text": part.Text})
				}
			}
			continue
		}

		var contentBlocks []map[string]any
		var toolResultBlocks []map[string]any

		for _, part := range m.Parts {
			switch part.Kind {
			case sidecar.PartText:
				if part.Text != "" {
					contentBlocks = append(contentBlocks, map[string]any{"text": part.Text})
				}
			case sidecar.PartReasoning:
				if part.Reasoning != "" {
					contentBlocks = append(contentBlocks, map[string]any{
						"reasoningContent": map[string]any{
							"reasoningText": map[string]any{"text": part.Reasoning},
						},
					})
				}
			case sidecar.PartToolCall:
				var tc struct {
					CallID    string `json:"call_id"`
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				}
				if err := json.Unmarshal(part.ToolCall, &tc); err == nil && tc.Name != "" {
					inputObj := parseToolInputObject(tc.Arguments)
					contentBlocks = append(contentBlocks, map[string]any{
						"toolUse": map[string]any{
							"toolUseId": tc.CallID,
							"name":      tc.Name,
							"input":     inputObj,
						},
					})
				}
			case sidecar.PartToolResult:
				var tr struct {
					CallID  string           `json:"call_id"`
					Content []sidecar.IRPart `json:"content"`
					IsError bool             `json:"is_error,omitempty"`
				}
				if err := json.Unmarshal(part.ToolRes, &tr); err == nil {
					resContent := make([]map[string]any, 0, len(tr.Content))
					for _, cp := range tr.Content {
						if cp.Kind == sidecar.PartText && cp.Text != "" {
							resContent = append(resContent, map[string]any{"text": cp.Text})
						}
					}
					if len(resContent) == 0 {
						resContent = append(resContent, map[string]any{"text": ""})
					}
					trObj := map[string]any{
						"toolUseId": tr.CallID,
						"content":   resContent,
					}
					if tr.IsError {
						trObj["status"] = "error"
					}
					toolResultBlocks = append(toolResultBlocks, map[string]any{"toolResult": trObj})
				}
			case sidecar.PartMedia:
				var media struct {
					MIMEType string `json:"mime_type"`
					DataB64  string `json:"data_b64"`
				}
				if err := json.Unmarshal(part.Media, &media); err == nil && media.DataB64 != "" {
					if imgFmt := bedrockImageFormat(media.MIMEType); imgFmt != "" {
						contentBlocks = append(contentBlocks, map[string]any{
							"image": map[string]any{
								"format": imgFmt,
								"source": map[string]any{"bytes": media.DataB64},
							},
						})
					}
				}
			}
		}

		if role == "tool" {
			appendMessage("user", toolResultBlocks)
			continue
		}
		targetRole := "user"
		if role == "assistant" {
			targetRole = "assistant"
		}
		if len(toolResultBlocks) > 0 {
			appendMessage("user", toolResultBlocks)
		}
		appendMessage(targetRole, contentBlocks)
	}

	payload := map[string]any{
		"messages": messages,
	}
	if len(systemBlocks) > 0 {
		payload["system"] = systemBlocks
	}

	if len(irReq.Sampling) > 0 && !bytes.Equal(bytes.TrimSpace(irReq.Sampling), []byte("null")) {
		var sampling struct {
			MaxTokens     *int     `json:"max_tokens,omitempty"`
			Temperature   *float64 `json:"temperature,omitempty"`
			TopP          *float64 `json:"top_p,omitempty"`
			StopSequences []string `json:"stop_sequences,omitempty"`
		}
		if err := json.Unmarshal(irReq.Sampling, &sampling); err == nil {
			inf := make(map[string]any)
			if sampling.MaxTokens != nil && *sampling.MaxTokens > 0 {
				inf["maxTokens"] = *sampling.MaxTokens
			}
			if sampling.Temperature != nil {
				inf["temperature"] = *sampling.Temperature
			}
			if sampling.TopP != nil {
				inf["topP"] = *sampling.TopP
			}
			if len(sampling.StopSequences) > 0 {
				inf["stopSequences"] = sampling.StopSequences
			}
			if len(inf) > 0 {
				payload["inferenceConfig"] = inf
			}
		}
	}

	if len(irReq.Tools) > 0 && !bytes.Equal(bytes.TrimSpace(irReq.Tools), []byte("null")) {
		if toolSpecs := convertBedrockToolSpecs(irReq.Tools); len(toolSpecs) > 0 {
			payload["toolConfig"] = map[string]any{"tools": toolSpecs}
		}
	}

	return payload, nil
}

func convertBedrockToolSpecs(raw json.RawMessage) []map[string]any {
	var list []map[string]any
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil
	}
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		var name, desc string
		var params any

		if fn, ok := item["function"].(map[string]any); ok {
			name = asString(fn["name"])
			desc = asString(fn["description"])
			params = fn["parameters"]
		} else {
			name = asString(item["name"])
			desc = asString(item["description"])
			params = item["parameters"]
			if params == nil {
				params = item["input_schema"]
			}
		}
		if strings.TrimSpace(name) == "" {
			continue
		}
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		spec := map[string]any{
			"name":        name,
			"inputSchema": map[string]any{"json": params},
		}
		if desc != "" {
			spec["description"] = desc
		}
		out = append(out, map[string]any{"toolSpec": spec})
	}
	return out
}

func parseToolInputObject(arguments string) map[string]any {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return map[string]any{}
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && obj != nil {
		return obj
	}
	return map[string]any{"raw": trimmed}
}

func bedrockImageFormat(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "image/png":
		return "png"
	case "image/jpeg", "image/jpg":
		return "jpeg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	default:
		return ""
	}
}

// ============================================================================
// Bedrock Converse Response & EventStream Decoders
// ============================================================================

type bedrockUsage struct {
	InputTokens           int64 `json:"inputTokens"`
	OutputTokens          int64 `json:"outputTokens"`
	CacheReadInputTokens  int64 `json:"cacheReadInputTokens"`
	CacheWriteInputTokens int64 `json:"cacheWriteInputTokens"`
}

func (u *bedrockUsage) toIRUsage() sidecar.IRUsage {
	if u == nil {
		return sidecar.IRUsage{}
	}
	return sidecar.IRUsage{
		Input:        u.InputTokens,
		CacheRead:    u.CacheReadInputTokens,
		CacheWrite5m: u.CacheWriteInputTokens,
		Output:       u.OutputTokens,
	}
}

func consumeBedrockConverseJSON(r io.Reader, model string, stream *sidecar.StreamEmitter) error {
	body, err := io.ReadAll(io.LimitReader(r, maxProbeBodyBytes))
	if err != nil {
		return fmt.Errorf("provider-bedrock: read converse response: %w", err)
	}
	var resp struct {
		Output struct {
			Message struct {
				Role    string `json:"role"`
				Content []struct {
					Text             string `json:"text"`
					ReasoningContent *struct {
						ReasoningText *struct {
							Text string `json:"text"`
						} `json:"reasoningText"`
					} `json:"reasoningContent"`
					ToolUse *struct {
						ToolUseID string          `json:"toolUseId"`
						Name      string          `json:"name"`
						Input     json.RawMessage `json:"input"`
					} `json:"toolUse"`
				} `json:"content"`
			} `json:"message"`
		} `json:"output"`
		StopReason string        `json:"stopReason"`
		Usage      *bedrockUsage `json:"usage"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("provider-bedrock: decode converse JSON: %w", err)
	}

	if err := stream.EmitResponseStart("bedrock-converse", model); err != nil {
		return err
	}

	partIdx := 0
	for _, blk := range resp.Output.Message.Content {
		if blk.ReasoningContent != nil && blk.ReasoningContent.ReasoningText != nil && blk.ReasoningContent.ReasoningText.Text != "" {
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: partIdx, PartKind: sidecar.PartReasoning}); err != nil {
				return err
			}
			if err := stream.Emit(sidecar.IREvent{
				Kind:      sidecar.EventPartDelta,
				Index:     partIdx,
				PartKind:  sidecar.PartReasoning,
				DeltaText: blk.ReasoningContent.ReasoningText.Text,
				Semantic:  true,
			}); err != nil {
				return err
			}
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: partIdx, PartKind: sidecar.PartReasoning}); err != nil {
				return err
			}
			partIdx++
		}

		if blk.Text != "" {
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: partIdx, PartKind: sidecar.PartText}); err != nil {
				return err
			}
			if err := stream.EmitTextDelta(partIdx, blk.Text); err != nil {
				return err
			}
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: partIdx, PartKind: sidecar.PartText}); err != nil {
				return err
			}
			partIdx++
		}

		if blk.ToolUse != nil {
			args := strings.TrimSpace(string(blk.ToolUse.Input))
			if args == "" {
				args = "{}"
			}
			if err := stream.Emit(sidecar.IREvent{
				Kind:     sidecar.EventPartStart,
				Index:    partIdx,
				PartKind: sidecar.PartToolCall,
				CallID:   blk.ToolUse.ToolUseID,
				ToolName: blk.ToolUse.Name,
			}); err != nil {
				return err
			}
			if err := stream.Emit(sidecar.IREvent{
				Kind:      sidecar.EventPartDelta,
				Index:     partIdx,
				PartKind:  sidecar.PartToolCall,
				CallID:    blk.ToolUse.ToolUseID,
				ToolName:  blk.ToolUse.Name,
				DeltaArgs: args,
				Semantic:  true,
			}); err != nil {
				return err
			}
			if err := stream.Emit(sidecar.IREvent{
				Kind:     sidecar.EventPartEnd,
				Index:    partIdx,
				PartKind: sidecar.PartToolCall,
				CallID:   blk.ToolUse.ToolUseID,
				ToolName: blk.ToolUse.Name,
			}); err != nil {
				return err
			}
			partIdx++
		}
	}

	if resp.Usage != nil {
		if err := stream.EmitUsage(resp.Usage.toIRUsage()); err != nil {
			return err
		}
	}
	return stream.EmitResponseEnd(mapBedrockStopReason(resp.StopReason))
}

type converseStreamState struct {
	model      string
	started    bool
	finish     sidecar.FinishReason
	openKinds  map[int]sidecar.IRPartKind
	toolCallID map[int]string
	toolName   map[int]string
}

func newConverseStreamState(model string) *converseStreamState {
	return &converseStreamState{
		model:      model,
		finish:     sidecar.FinishStop,
		openKinds:  make(map[int]sidecar.IRPartKind),
		toolCallID: make(map[int]string),
		toolName:   make(map[int]string),
	}
}

func (st *converseStreamState) ensureStarted(stream *sidecar.StreamEmitter) error {
	if st.started {
		return nil
	}
	st.started = true
	return stream.EmitResponseStart("bedrock-converse-stream", st.model)
}

func (st *converseStreamState) handleEvent(eventType string, payload []byte, stream *sidecar.StreamEmitter) error {
	switch eventType {
	case "messageStart":
		return st.ensureStarted(stream)

	case "contentBlockStart":
		if err := st.ensureStarted(stream); err != nil {
			return err
		}
		var ev struct {
			ContentBlockIndex int `json:"contentBlockIndex"`
			Start             struct {
				ToolUse *struct {
					ToolUseID string `json:"toolUseId"`
					Name      string `json:"name"`
				} `json:"toolUse"`
			} `json:"start"`
		}
		if err := json.Unmarshal(payload, &ev); err != nil {
			return nil
		}
		if ev.Start.ToolUse != nil {
			idx := ev.ContentBlockIndex
			st.openKinds[idx] = sidecar.PartToolCall
			st.toolCallID[idx] = ev.Start.ToolUse.ToolUseID
			st.toolName[idx] = ev.Start.ToolUse.Name
			return stream.Emit(sidecar.IREvent{
				Kind:     sidecar.EventPartStart,
				Index:    idx,
				PartKind: sidecar.PartToolCall,
				CallID:   ev.Start.ToolUse.ToolUseID,
				ToolName: ev.Start.ToolUse.Name,
			})
		}
		return nil

	case "contentBlockDelta":
		if err := st.ensureStarted(stream); err != nil {
			return err
		}
		var ev struct {
			ContentBlockIndex int `json:"contentBlockIndex"`
			Delta             struct {
				Text             string `json:"text"`
				ReasoningContent *struct {
					Text string `json:"text"`
				} `json:"reasoningContent"`
				ToolUse *struct {
					Input string `json:"input"`
				} `json:"toolUse"`
			} `json:"delta"`
		}
		if err := json.Unmarshal(payload, &ev); err != nil {
			return nil
		}
		idx := ev.ContentBlockIndex
		if ev.Delta.ReasoningContent != nil && ev.Delta.ReasoningContent.Text != "" {
			if _, ok := st.openKinds[idx]; !ok {
				st.openKinds[idx] = sidecar.PartReasoning
				if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: idx, PartKind: sidecar.PartReasoning}); err != nil {
					return err
				}
			}
			return stream.Emit(sidecar.IREvent{
				Kind:      sidecar.EventPartDelta,
				Index:     idx,
				PartKind:  sidecar.PartReasoning,
				DeltaText: ev.Delta.ReasoningContent.Text,
				Semantic:  true,
			})
		}
		if ev.Delta.Text != "" {
			if _, ok := st.openKinds[idx]; !ok {
				st.openKinds[idx] = sidecar.PartText
				if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: idx, PartKind: sidecar.PartText}); err != nil {
					return err
				}
			}
			return stream.EmitTextDelta(idx, ev.Delta.Text)
		}
		if ev.Delta.ToolUse != nil && ev.Delta.ToolUse.Input != "" {
			if _, ok := st.openKinds[idx]; !ok {
				st.openKinds[idx] = sidecar.PartToolCall
				if err := stream.Emit(sidecar.IREvent{
					Kind:     sidecar.EventPartStart,
					Index:    idx,
					PartKind: sidecar.PartToolCall,
					CallID:   st.toolCallID[idx],
					ToolName: st.toolName[idx],
				}); err != nil {
					return err
				}
			}
			return stream.Emit(sidecar.IREvent{
				Kind:      sidecar.EventPartDelta,
				Index:     idx,
				PartKind:  sidecar.PartToolCall,
				CallID:    st.toolCallID[idx],
				ToolName:  st.toolName[idx],
				DeltaArgs: ev.Delta.ToolUse.Input,
				Semantic:  true,
			})
		}
		return nil

	case "contentBlockStop":
		var ev struct {
			ContentBlockIndex int `json:"contentBlockIndex"`
		}
		if err := json.Unmarshal(payload, &ev); err != nil {
			return nil
		}
		idx := ev.ContentBlockIndex
		if kind, ok := st.openKinds[idx]; ok {
			delete(st.openKinds, idx)
			return stream.Emit(sidecar.IREvent{
				Kind:     sidecar.EventPartEnd,
				Index:    idx,
				PartKind: kind,
				CallID:   st.toolCallID[idx],
				ToolName: st.toolName[idx],
			})
		}
		return nil

	case "messageStop":
		var ev struct {
			StopReason string `json:"stopReason"`
		}
		if err := json.Unmarshal(payload, &ev); err == nil && ev.StopReason != "" {
			st.finish = mapBedrockStopReason(ev.StopReason)
		}
		return nil

	case "metadata":
		var ev struct {
			Usage *bedrockUsage `json:"usage"`
		}
		if err := json.Unmarshal(payload, &ev); err == nil && ev.Usage != nil {
			return stream.EmitUsage(ev.Usage.toIRUsage())
		}
		return nil
	}
	return nil
}

func (st *converseStreamState) finalize(stream *sidecar.StreamEmitter) error {
	if err := st.ensureStarted(stream); err != nil {
		return err
	}
	for idx, kind := range st.openKinds {
		if err := stream.Emit(sidecar.IREvent{
			Kind:     sidecar.EventPartEnd,
			Index:    idx,
			PartKind: kind,
			CallID:   st.toolCallID[idx],
			ToolName: st.toolName[idx],
		}); err != nil {
			return err
		}
		delete(st.openKinds, idx)
	}
	return stream.EmitResponseEnd(st.finish)
}

// consumeBedrockEventStream decodes binary AWS EventStream frames (`application/vnd.amazon.eventstream`)
// with IEEE CRC32 validation and emits canonical IREvent frames.
func consumeBedrockEventStream(r io.Reader, model string, stream *sidecar.StreamEmitter) error {
	st := newConverseStreamState(model)
	prelude := make([]byte, 12)

	for {
		_, err := io.ReadFull(r, prelude)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("provider-bedrock: read eventstream prelude: %w", err)
		}

		totalLen := binary.BigEndian.Uint32(prelude[0:4])
		headersLen := binary.BigEndian.Uint32(prelude[4:8])
		preludeCRC := binary.BigEndian.Uint32(prelude[8:12])
		if crc32.ChecksumIEEE(prelude[0:8]) != preludeCRC {
			return errors.New("provider-bedrock: eventstream prelude CRC mismatch")
		}
		if totalLen < 16 || totalLen > maxEventStreamFrameBytes || uint64(headersLen)+16 > uint64(totalLen) {
			return fmt.Errorf("provider-bedrock: invalid eventstream frame lengths total=%d headers=%d", totalLen, headersLen)
		}

		rest := make([]byte, totalLen-12)
		if _, err := io.ReadFull(r, rest); err != nil {
			return fmt.Errorf("provider-bedrock: read eventstream body: %w", err)
		}

		msgCRC := binary.BigEndian.Uint32(rest[len(rest)-4:])
		h := crc32.NewIEEE()
		_, _ = h.Write(prelude)
		_, _ = h.Write(rest[:len(rest)-4])
		if h.Sum32() != msgCRC {
			return errors.New("provider-bedrock: eventstream message CRC mismatch")
		}

		hdrs, err := parseEventStreamHeaders(rest[:headersLen])
		if err != nil {
			return fmt.Errorf("provider-bedrock: parse eventstream headers: %w", err)
		}
		payload := rest[headersLen : len(rest)-4]

		msgType := hdrs[":message-type"]
		if msgType == "exception" || msgType == "error" {
			excType := firstNonEmpty(hdrs[":exception-type"], hdrs[":error-code"], "bedrock_stream_exception")
			errMsg := strings.TrimSpace(string(payload))
			_ = stream.Emit(sidecar.IREvent{
				Kind:      sidecar.EventError,
				ErrorCode: excType,
				ErrorMsg:  errMsg,
				Terminal:  true,
			})
			return fmt.Errorf("provider-bedrock: stream %s: %s", excType, errMsg)
		}
		if err := st.handleEvent(hdrs[":event-type"], payload, stream); err != nil {
			return err
		}
	}

	return st.finalize(stream)
}

func parseEventStreamHeaders(buf []byte) (map[string]string, error) {
	out := make(map[string]string)
	pos := 0
	for pos < len(buf) {
		nameLen := int(buf[pos])
		pos++
		if pos+nameLen+1 > len(buf) {
			return nil, errors.New("truncated header name")
		}
		name := string(buf[pos : pos+nameLen])
		pos += nameLen
		valType := buf[pos]
		pos++

		switch valType {
		case 0, 1: // bool true / false
		case 2: // byte
			pos++
		case 3: // int16
			pos += 2
		case 4: // int32
			pos += 4
		case 5, 8: // int64 / timestamp
			pos += 8
		case 6, 7: // bytes / utf-8 string
			if pos+2 > len(buf) {
				return nil, errors.New("truncated string header length")
			}
			vLen := int(binary.BigEndian.Uint16(buf[pos : pos+2]))
			pos += 2
			if pos+vLen > len(buf) {
				return nil, errors.New("truncated string header value")
			}
			if valType == 7 {
				out[name] = string(buf[pos : pos+vLen])
			}
			pos += vLen
		case 9: // uuid
			pos += 16
		default:
			return nil, fmt.Errorf("unknown eventstream header type %d", valType)
		}
		if pos > len(buf) {
			return nil, errors.New("header value out of bounds")
		}
	}
	return out, nil
}

func consumeBedrockSSE(r io.Reader, model string, stream *sidecar.StreamEmitter) error {
	st := newConverseStreamState(model)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	var curEvent string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			curEvent = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "" || data == "[DONE]" {
				continue
			}
			if err := st.handleEvent(curEvent, []byte(data), stream); err != nil {
				return err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return st.finalize(stream)
}

func mapBedrockStopReason(reason string) sidecar.FinishReason {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "end_turn", "stop_sequence":
		return sidecar.FinishStop
	case "max_tokens", "model_context_window_exceeded":
		return sidecar.FinishLength
	case "tool_use":
		return sidecar.FinishToolCalls
	case "content_filtered", "guardrail_intervened":
		return sidecar.FinishContentFilter
	default:
		return sidecar.FinishStop
	}
}

// ============================================================================
// Meso SDUI Provider Detail Tab (providers.detail.tabs)
// ============================================================================

// GetPatches returns no UI patches (Bedrock plugin uses providers.detail.tabs slot).
func (p *Plugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return []sdui.UIPatch{}, nil
}

// RenderView renders the Bedrock SigV4 & Region detail tab from real config and KV probe telemetry.
func (p *Plugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	p.hydrateTelemetryFromKV(ctx, req.ContextID)
	tel := p.telemetryFor(req.ContextID)
	card := p.buildDetailTab(tel)
	return sdui.Response(&card), nil
}

// HandleEvent handles region/endpoint config updates and live re-probe triggers.
func (p *Plugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	provID := strings.TrimSpace(ev.ContextID)
	if provID == "" {
		p.mu.RLock()
		provID = p.lastProviderID
		p.mu.RUnlock()
	}

	switch strings.TrimSpace(ev.ActionID) {
	case "save_bedrock_config":
		p.mu.Lock()
		if r := strings.TrimSpace(asString(ev.FormValues["default_region"])); r != "" {
			p.defaultRegion = r
		}
		if ep, hasEP := ev.FormValues["endpoint_override"]; hasEP {
			p.endpointOverride = strings.TrimRight(strings.TrimSpace(asString(ep)), "/")
		}
		cfg := BedrockConfig{
			DefaultRegion:    p.defaultRegion,
			EndpointOverride: p.endpointOverride,
		}
		p.mu.Unlock()

		if host != nil {
			if raw, err := json.Marshal(cfg); err == nil {
				_, _ = host.KVPut(ctx, kvCollectionBedrock, kvKeyConfig, raw, nil, 0)
			}
		}
		tel := p.telemetryFor(provID)
		card := p.buildDetailTab(tel)
		return sdui.Response(&card).
			WithToast("已更新 Bedrock 默认区域: "+cfg.DefaultRegion, sdui.ToneSuccess).
			WithRefresh("providers"), nil

	case "probe_bedrock_now":
		p.mu.RLock()
		creds := cloneMap(p.probeCreds[provID])
		p.mu.RUnlock()
		if len(creds) == 0 && len(ev.FormValues) > 0 {
			creds = cloneMap(ev.FormValues)
		}
		if asString(creds["aws_access_key_id"]) == "" || asString(creds["aws_secret_access_key"]) == "" {
			tel := p.telemetryFor(provID)
			card := p.buildDetailTab(tel)
			return sdui.Response(&card).WithToast("请在提供商表单保存 AWS 凭证后执行探活", sdui.ToneWarning), nil
		}
		res, err := p.Probe(ctx, provID, creds)
		tel := p.telemetryFor(provID)
		card := p.buildDetailTab(tel)
		if err != nil {
			return sdui.Response(&card).WithToast("Bedrock 探测失败: "+err.Error(), sdui.ToneDanger), nil
		}
		if !res.Healthy {
			return sdui.Response(&card).WithToast("Bedrock 探测异常: "+res.Error, sdui.ToneWarning), nil
		}
		return sdui.Response(&card).
			WithToast(fmt.Sprintf("Bedrock 探测成功 · %d 个模型 (%s)", len(res.Models), sdui.FormatDurationIntMs(int64(res.LatencyMs))), sdui.ToneSuccess).
			WithRefresh("providers"), nil

	default:
		tel := p.telemetryFor(provID)
		card := p.buildDetailTab(tel)
		return sdui.Response(&card), nil
	}
}

func (p *Plugin) buildDetailTab(tel BedrockTelemetry) sdui.UINode {
	p.mu.RLock()
	defRegion := p.defaultRegion
	epOverride := p.endpointOverride
	p.mu.RUnlock()

	region := firstNonEmpty(tel.Region, defRegion, DefaultRegion)
	authMode := tel.AuthMode
	if authMode == "" {
		authMode = "尚未探测"
	}

	statusLabel := "尚未探测"
	statusTone := sdui.ToneNeutral
	latencyLabel := "—"
	if tel.Probed {
		latencyLabel = sdui.FormatDurationIntMs(int64(tel.LatencyMs))
		if tel.Healthy {
			statusLabel = "健康"
			statusTone = sdui.ToneSuccess
		} else {
			statusLabel = "异常"
			statusTone = sdui.ToneDanger
		}
	}

	runtimeEP := epOverride
	if runtimeEP == "" {
		runtimeEP = fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", region)
	}
	controlEP := tel.Endpoint
	if controlEP == "" {
		if epOverride != "" {
			controlEP = epOverride + "/foundation-models"
		} else {
			controlEP = fmt.Sprintf("https://bedrock.%s.amazonaws.com/foundation-models", region)
		}
	}

	children := []sdui.UINode{
		sdui.Row(
			sdui.StatusPill(statusLabel, statusTone).WithID("bedrock-status-pill"),
			sdui.Badge("SigV4 · service=bedrock · Few=true · Twice=true", sdui.ToneAccent).WithID("bedrock-sigv4-badge"),
		).WithProp("gap", 8),
		sdui.KeyValueRow("AWS 区域 (Region)", region).WithID("bedrock-kv-region"),
		sdui.KeyValueRow("鉴权模式 (Auth Mode)", authMode).WithID("bedrock-kv-auth-mode"),
		sdui.KeyValueRow("Converse 运行时端点", runtimeEP).WithID("bedrock-kv-runtime-ep"),
		sdui.KeyValueRow("探活端点 (Foundation Models)", controlEP).WithID("bedrock-kv-control-ep"),
		sdui.KeyValueRow("最近探测延迟", latencyLabel).WithID("bedrock-kv-latency"),
		sdui.KeyValueRow("已发现基础模型数", fmt.Sprintf("%d", len(tel.Models))).WithID("bedrock-kv-model-count"),
	}

	if tel.Probed && !tel.UpdatedAt.IsZero() {
		children = append(children, sdui.KeyValueRow("最近探测时间 (UTC)", tel.UpdatedAt.UTC().Format(time.RFC3339)).WithID("bedrock-kv-updated"))
	}
	if tel.Error != "" {
		children = append(children, sdui.KeyValueRow("最近错误（已脱敏）", tel.Error).WithID("bedrock-kv-error"))
	}

	children = append(children,
		sdui.Divider(),
		sdui.SettingRow("默认 AWS 区域", "当凭证未显式指定 aws_region 时使用",
			sdui.Input("default_region", DefaultRegion, defRegion).WithProp("width", 180).WithID("bedrock-input-region"),
		),
		sdui.SettingRow("自定义终端节点（可选）", "留空使用官方 *.amazonaws.com 区域端点",
			sdui.Input("endpoint_override", "https://bedrock-runtime.us-east-1.amazonaws.com", epOverride).WithProp("width", 260).WithID("bedrock-input-endpoint"),
		),
		sdui.Row(
			sdui.Button("保存区域配置", "save_bedrock_config", sdui.ToneAccent).WithID("bedrock-btn-save-config"),
			sdui.Button("重新探测模型", "probe_bedrock_now", sdui.ToneNeutral).WithID("bedrock-btn-probe"),
		).WithProp("gap", 8),
	)

	if len(tel.Models) > 0 {
		limit := len(tel.Models)
		if limit > 20 {
			limit = 20
		}
		rows := make([]map[string]any, 0, limit)
		for _, m := range tel.Models[:limit] {
			rows = append(rows, map[string]any{"model_id": m})
		}
		children = append(children,
			sdui.Divider(),
			sdui.DataTable(
				[]sdui.TableColumnSpec{
					{ID: "model_id", TitleZh: "Foundation Model ID", TitleEn: "Foundation Model ID", Renderer: "meta:model_id"},
				},
				rows,
			).WithID("bedrock-models-table"),
		)
	}

	return sdui.MesoCard("Bedrock 区域与 SigV4 签名遥测", sdui.Column(children...).WithProp("gap", 8)).
		WithID("bedrock-detail-card").
		WithProp("badge", region)
}

func (p *Plugin) saveTelemetry(ctx context.Context, tel BedrockTelemetry) {
	p.mu.Lock()
	p.telemetry[tel.ProviderID] = tel
	p.lastProviderID = tel.ProviderID
	p.mu.Unlock()

	if host := sidecar.HostFromContext(ctx); host != nil {
		if raw, err := json.Marshal(tel); err == nil {
			_, _ = host.KVPut(ctx, kvCollectionBedrock, "provider:"+tel.ProviderID, raw, nil, 0)
			_, _ = host.KVPut(ctx, kvCollectionBedrock, kvKeyLatest, raw, nil, 0)
		}
	}
}

func (p *Plugin) hydrateTelemetryFromKV(ctx context.Context, providerID string) {
	host := sidecar.HostFromContext(ctx)
	if host == nil {
		return
	}
	trimmed := strings.TrimSpace(providerID)
	key := kvKeyLatest
	if trimmed != "" {
		key = "provider:" + trimmed
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollectionBedrock, key); err == nil && found && len(raw) > 0 {
		var tel BedrockTelemetry
		if json.Unmarshal(raw, &tel) == nil && tel.ProviderID != "" {
			p.mu.Lock()
			p.telemetry[tel.ProviderID] = tel
			if p.lastProviderID == "" {
				p.lastProviderID = tel.ProviderID
			}
			p.mu.Unlock()
		}
	}
}

func (p *Plugin) telemetryFor(providerID string) BedrockTelemetry {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if trimmed := strings.TrimSpace(providerID); trimmed != "" {
		if tel, ok := p.telemetry[trimmed]; ok {
			return tel
		}
		return BedrockTelemetry{ProviderID: trimmed, Region: p.defaultRegion}
	}
	if p.lastProviderID != "" {
		if tel, ok := p.telemetry[p.lastProviderID]; ok {
			return tel
		}
	}
	return BedrockTelemetry{Region: p.defaultRegion}
}

// ============================================================================
// HTTP, URL & Redaction Helpers
// ============================================================================

func buildBedrockModelURL(baseURL, modelID, action string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil {
		return nil, err
	}
	basePath := strings.TrimRight(u.Path, "/")
	u.Path = basePath + "/model/" + modelID + "/" + action
	u.RawPath = basePath + "/model/" + awsURIEncode(modelID) + "/" + action
	return u, nil
}

func redactCredentials(s string, creds BedrockCredentials) string {
	for _, secret := range []string{creds.SecretAccessKey, creds.SessionToken, creds.AccessKeyID} {
		if len(secret) >= 4 {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
	}
	return s
}

func (p *Plugin) httpClientForStream(proxyURL string) *http.Client {
	if strings.TrimSpace(proxyURL) == "" {
		return p.streamClient
	}
	return &http.Client{Transport: newTransport(proxyURL)}
}

func (p *Plugin) httpClientForProbe(proxyURL string) *http.Client {
	if strings.TrimSpace(proxyURL) == "" {
		return p.probeClient
	}
	return &http.Client{Transport: newTransport(proxyURL), Timeout: defaultProbeTimeout}
}

func newTransport(proxyURL string) *http.Transport {
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	if strings.TrimSpace(proxyURL) != "" {
		if u, err := url.Parse(strings.TrimSpace(proxyURL)); err == nil {
			tr.Proxy = http.ProxyURL(u)
		}
	} else {
		tr.Proxy = http.ProxyFromEnvironment
	}
	return tr
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
