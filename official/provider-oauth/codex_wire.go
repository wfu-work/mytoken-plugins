package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// Official ChatGPT / Codex OAuth subscription backend endpoints.
	DefaultCodexBaseURL       = "https://chatgpt.com/backend-api/codex"
	DefaultCodexInvokePath    = "/responses"
	DefaultCodexQuotaURL      = "https://chatgpt.com/backend-api/wham/usage"
	DefaultOpenAIAuthURL      = "https://auth.openai.com/oauth/authorize"
	DefaultOpenAITokenURL     = "https://auth.openai.com/oauth/token"
	DefaultOpenAIClientID     = "app_EMoamEEZ73f0CkXaXp7hrann"
	DefaultOpenAIScope        = "openid profile email offline_access"
	DefaultOpenAICallbackPort = 1455
	DefaultCodexOriginator    = "codex_cli_rs"
	DefaultCodexUserAgent     = "codex_cli_rs/0.1.0 (myToken OAuth Pool)"
)

var defaultCodexOAuthModels = []string{
	"gpt-5.4",
	"gpt-5.3-codex",
	"gpt-5.2-codex",
	"gpt-5.1-codex",
	"gpt-5.1-codex-mini",
	"o4-mini",
}

// OpenAIJWTMeta captures non-secret account identity claims parsed from an OpenAI OAuth JWT.
type OpenAIJWTMeta struct {
	Email     string
	AccountID string
	PlanType  string
	UserID    string
	AvatarURL string
	ExpiresAt time.Time
}

// parseOpenAIJWTMeta extracts email, chatgpt_account_id, plan_type, and expiry from id_token/access_token JWTs.
// Non-JWT opaque tokens are safely ignored without returning an error.
func parseOpenAIJWTMeta(idToken, accessToken string) OpenAIJWTMeta {
	var meta OpenAIJWTMeta
	applyToken := func(tok string) {
		parts := strings.Split(strings.TrimSpace(tok), ".")
		if len(parts) < 2 {
			return
		}
		payload, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			// Try standard base64 padding fallback.
			if padded, pErr := base64.URLEncoding.DecodeString(parts[1]); pErr == nil {
				payload = padded
			} else {
				return
			}
		}
		var claims map[string]any
		if err := json.Unmarshal(payload, &claims); err != nil {
			return
		}
		if meta.Email == "" {
			meta.Email = strings.TrimSpace(stringVal(claims, "email"))
		}
		if meta.AvatarURL == "" {
			meta.AvatarURL = strings.TrimSpace(stringVal(claims, "picture"))
		}
		if exp, ok := asFloat64(claims["exp"]); ok && exp > 1e8 && meta.ExpiresAt.IsZero() {
			meta.ExpiresAt = time.Unix(int64(exp), 0).UTC()
		}
		if authObj, ok := claims["https://api.openai.com/auth"].(map[string]any); ok {
			if meta.AccountID == "" {
				meta.AccountID = strings.TrimSpace(stringVal(authObj, "chatgpt_account_id"))
			}
			if meta.PlanType == "" {
				meta.PlanType = strings.ToLower(strings.TrimSpace(stringVal(authObj, "chatgpt_plan_type")))
			}
			if meta.UserID == "" {
				meta.UserID = strings.TrimSpace(stringVal(authObj, "chatgpt_user_id"))
			}
		}
		if profileObj, ok := claims["https://api.openai.com/profile"].(map[string]any); ok {
			if meta.Email == "" {
				meta.Email = strings.TrimSpace(stringVal(profileObj, "email"))
			}
			if meta.AvatarURL == "" {
				meta.AvatarURL = strings.TrimSpace(stringVal(profileObj, "picture"))
			}
		}
	}
	// Prefer access_token expiry and auth claims, then enrich email/account from id_token.
	applyToken(accessToken)
	applyToken(idToken)
	return meta
}

// codexHeaderQuota holds live 5h/7d rate-limit telemetry extracted from ChatGPT/Codex HTTP headers.
type codexHeaderQuota struct {
	HasPrimary       bool
	PrimaryUsedPct   float64
	PrimaryResetAt   time.Time
	HasSecondary     bool
	SecondaryUsedPct float64
	SecondaryResetAt time.Time
	RetryAfter       time.Duration
}

func extractCodexHeaderQuota(hdr http.Header, now time.Time) codexHeaderQuota {
	var q codexHeaderQuota
	if hdr == nil {
		return q
	}
	if raw := strings.TrimSpace(hdr.Get("x-codex-primary-used-percent")); raw != "" {
		if v, err := strconv.ParseFloat(strings.TrimSuffix(raw, "%"), 64); err == nil {
			q.HasPrimary = true
			q.PrimaryUsedPct = clampPct(v)
		}
	}
	if raw := strings.TrimSpace(hdr.Get("x-codex-primary-reset-at")); raw != "" {
		if t, ok := parseTimeFlexible(raw); ok {
			q.PrimaryResetAt = t
		}
	} else if raw := strings.TrimSpace(hdr.Get("x-codex-primary-reset-after-seconds")); raw != "" {
		if sec, err := strconv.ParseFloat(raw, 64); err == nil && sec > 0 {
			q.PrimaryResetAt = now.Add(time.Duration(sec) * time.Second)
		}
	}
	if raw := strings.TrimSpace(hdr.Get("x-codex-secondary-used-percent")); raw != "" {
		if v, err := strconv.ParseFloat(strings.TrimSuffix(raw, "%"), 64); err == nil {
			q.HasSecondary = true
			q.SecondaryUsedPct = clampPct(v)
		}
	}
	if raw := strings.TrimSpace(hdr.Get("x-codex-secondary-reset-at")); raw != "" {
		if t, ok := parseTimeFlexible(raw); ok {
			q.SecondaryResetAt = t
		}
	} else if raw := strings.TrimSpace(hdr.Get("x-codex-secondary-reset-after-seconds")); raw != "" {
		if sec, err := strconv.ParseFloat(raw, 64); err == nil && sec > 0 {
			q.SecondaryResetAt = now.Add(time.Duration(sec) * time.Second)
		}
	}
	if raw := strings.TrimSpace(hdr.Get("Retry-After")); raw != "" {
		if sec, err := strconv.ParseInt(raw, 10, 64); err == nil && sec > 0 {
			q.RetryAfter = time.Duration(sec) * time.Second
		} else if t, err := http.ParseTime(raw); err == nil && t.After(now) {
			q.RetryAfter = t.Sub(now)
		}
	}
	return q
}

// buildCodexResponsesPayload converts canonical myToken IR into the exact OpenAI Codex
// Responses API request body accepted by https://chatgpt.com/backend-api/codex/responses.
func buildCodexResponsesPayload(req sidecar.IRRequest) (map[string]any, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		return nil, errors.New("provider-oauth: request model is required")
	}

	var sysParts []string
	for _, sp := range req.System {
		if txt := strings.TrimSpace(sp.Text); txt != "" {
			sysParts = append(sysParts, txt)
		}
	}

	input := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "system" || role == "developer" {
			if txt := strings.TrimSpace(joinTextParts(m.Parts)); txt != "" {
				sysParts = append(sysParts, txt)
			}
			continue
		}

		if role == "tool" {
			for _, pt := range m.Parts {
				if pt.Kind == sidecar.PartToolResult && len(pt.ToolRes) > 0 {
					var tr struct {
						CallID  string           `json:"call_id"`
						Content []sidecar.IRPart `json:"content"`
					}
					if err := json.Unmarshal(pt.ToolRes, &tr); err == nil && tr.CallID != "" {
						input = append(input, map[string]any{
							"type":    "function_call_output",
							"call_id": tr.CallID,
							"output":  joinTextParts(tr.Content),
						})
					}
				}
			}
			continue
		}

		if role == "assistant" {
			var contentBlocks []map[string]any
			var toolCalls []map[string]any
			for _, pt := range m.Parts {
				switch pt.Kind {
				case sidecar.PartText:
					if pt.Text != "" {
						contentBlocks = append(contentBlocks, map[string]any{
							"type": "output_text",
							"text": pt.Text,
						})
					}
				case sidecar.PartToolCall:
					if len(pt.ToolCall) > 0 {
						var tc struct {
							CallID    string `json:"call_id"`
							ID        string `json:"id"`
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						}
						if err := json.Unmarshal(pt.ToolCall, &tc); err == nil && tc.Name != "" {
							callID := nonEmpty(tc.CallID, tc.ID, "call_codex")
							args := tc.Arguments
							if strings.TrimSpace(args) == "" {
								args = "{}"
							}
							toolCalls = append(toolCalls, map[string]any{
								"type":      "function_call",
								"call_id":   callID,
								"name":      tc.Name,
								"arguments": args,
							})
						}
					}
				}
			}
			if len(contentBlocks) > 0 {
				input = append(input, map[string]any{
					"type":    "message",
					"role":    "assistant",
					"content": contentBlocks,
				})
			}
			input = append(input, toolCalls...)
			continue
		}

		// User message (supports text, inline images/media, and embedded tool results).
		var contentBlocks []map[string]any
		for _, pt := range m.Parts {
			switch pt.Kind {
			case sidecar.PartText:
				if pt.Text != "" {
					contentBlocks = append(contentBlocks, map[string]any{
						"type": "input_text",
						"text": pt.Text,
					})
				}
			case sidecar.PartMedia:
				if imgURL := extractMediaImageURL(pt.Media); imgURL != "" {
					contentBlocks = append(contentBlocks, map[string]any{
						"type":      "input_image",
						"image_url": imgURL,
					})
				}
			case sidecar.PartToolResult:
				if len(pt.ToolRes) > 0 {
					var tr struct {
						CallID  string           `json:"call_id"`
						Content []sidecar.IRPart `json:"content"`
					}
					if err := json.Unmarshal(pt.ToolRes, &tr); err == nil && tr.CallID != "" {
						input = append(input, map[string]any{
							"type":    "function_call_output",
							"call_id": tr.CallID,
							"output":  joinTextParts(tr.Content),
						})
					}
				}
			}
		}
		if len(contentBlocks) > 0 {
			input = append(input, map[string]any{
				"type":    "message",
				"role":    "user",
				"content": contentBlocks,
			})
		}
	}

	if len(input) == 0 {
		input = append(input, map[string]any{
			"type": "message",
			"role": "user",
			"content": []map[string]any{
				{"type": "input_text", "text": ""},
			},
		})
	}

	instructions := strings.TrimSpace(strings.Join(sysParts, "\n\n"))
	if instructions == "" {
		instructions = "You are a helpful AI assistant."
	}

	payload := map[string]any{
		"model":        model,
		"instructions": instructions,
		"input":        input,
		"store":        false,
		"stream":       true, // Codex backend requires SSE streaming; host gateway accumulates non-stream callers transparently.
	}

	// Map IR tools into Responses flat function definitions.
	if tools, toolChoice := convertIRToolsToResponses(req.Tools); len(tools) > 0 {
		payload["tools"] = tools
		if toolChoice != nil {
			payload["tool_choice"] = toolChoice
		}
	}

	// Map IR reasoning effort.
	if effort := extractIRReasoningEffort(req.Reasoning); effort != "" {
		payload["reasoning"] = map[string]any{
			"effort":  effort,
			"summary": "auto",
		}
	}

	return payload, nil
}

func extractMediaImageURL(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m struct {
		URL        string `json:"url"`
		MIMEType   string `json:"mime_type"`
		DataBase64 string `json:"data_base64"`
		Data       string `json:"data"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	if strings.TrimSpace(m.URL) != "" {
		return strings.TrimSpace(m.URL)
	}
	b64 := nonEmpty(m.DataBase64, m.Data)
	if b64 != "" {
		mime := nonEmpty(m.MIMEType, "image/png")
		return "data:" + mime + ";base64," + b64
	}
	return ""
}

func convertIRToolsToResponses(raw json.RawMessage) ([]map[string]any, any) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	// Canonical IR Tools can be either a struct {tools: [...], choice: ...} or a direct JSON array of tools.
	var list []map[string]any
	var choice any

	if trimmed[0] == '{' {
		var wrapper struct {
			Tools  []map[string]any `json:"tools"`
			Items  []map[string]any `json:"items"`
			Choice any              `json:"choice"`
		}
		if err := json.Unmarshal(trimmed, &wrapper); err == nil {
			list = wrapper.Tools
			if len(list) == 0 {
				list = wrapper.Items
			}
			choice = wrapper.Choice
		}
	} else if trimmed[0] == '[' {
		_ = json.Unmarshal(trimmed, &list)
	}

	out := make([]map[string]any, 0, len(list))
	for _, t := range list {
		name := stringVal(t, "name")
		desc := stringVal(t, "description")
		params := t["parameters"]
		if fn, ok := t["function"].(map[string]any); ok {
			name = nonEmpty(name, stringVal(fn, "name"))
			desc = nonEmpty(desc, stringVal(fn, "description"))
			if params == nil {
				params = fn["parameters"]
			}
		}
		if name == "" {
			continue
		}
		item := map[string]any{
			"type": "function",
			"name": name,
		}
		if desc != "" {
			item["description"] = desc
		}
		if params != nil {
			item["parameters"] = params
		} else {
			item["parameters"] = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, item)
	}
	return out, choice
}

func extractIRReasoningEffort(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var r struct {
		Effort string `json:"effort"`
	}
	if err := json.Unmarshal(trimmed, &r); err != nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(r.Effort)) {
	case "low", "medium", "high", "xhigh":
		return strings.ToLower(strings.TrimSpace(r.Effort))
	case "max":
		return "high"
	default:
		return ""
	}
}

// consumeCodexResponsesOrCompatSSE parses OpenAI Codex Responses API SSE streams
// (response.created, output_item.added, output_text.delta, reasoning*_text.delta,
// function_call_arguments.delta, output_item.done, response.completed) while remaining
// backward-compatible with OpenAI Chat Completions SSE streams.
// Returns total tokens reported by upstream usage for pool accounting.
func consumeCodexResponsesOrCompatSSE(r io.Reader, fallbackModel string, stream *sidecar.StreamEmitter) (int64, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)

	started := false
	finishReason := sidecar.FinishStop
	sawToolCall := false
	var currentEvent string
	var openParts []int
	openSet := make(map[int]bool)
	partKinds := make(map[int]sidecar.IRPartKind)
	itemToIndex := make(map[string]int)
	nextPartIndex := 0
	var accUsage sidecar.IRUsage
	hasUsage := false

	ensureStarted := func(id, model string) error {
		if started {
			return nil
		}
		started = true
		return stream.EmitResponseStart(nonEmpty(id, "resp-codex-stream"), nonEmpty(model, fallbackModel))
	}

	allocIndex := func(itemID string, preferred int) int {
		if itemID != "" {
			if idx, ok := itemToIndex[itemID]; ok {
				return idx
			}
		}
		idx := preferred
		if idx < 0 {
			idx = nextPartIndex
		}
		for openSet[idx] {
			idx++
		}
		if idx >= nextPartIndex {
			nextPartIndex = idx + 1
		}
		if itemID != "" {
			itemToIndex[itemID] = idx
		}
		return idx
	}

	markOpen := func(idx int, kind sidecar.IRPartKind, callID, toolName string) error {
		if openSet[idx] {
			return nil
		}
		openSet[idx] = true
		partKinds[idx] = kind
		openParts = append(openParts, idx)
		if kind == sidecar.PartToolCall {
			sawToolCall = true
		}
		return stream.Emit(sidecar.IREvent{
			Kind:     sidecar.EventPartStart,
			Index:    idx,
			PartKind: kind,
			CallID:   callID,
			ToolName: toolName,
		})
	}

	closePart := func(idx int) error {
		if !openSet[idx] {
			return nil
		}
		delete(openSet, idx)
		return stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: idx})
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			currentEvent = ""
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			currentEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}

		var raw map[string]any
		if err := json.Unmarshal([]byte(data), &raw); err != nil {
			continue
		}
		evType := nonEmpty(stringVal(raw, "type"), currentEvent)

		switch evType {
		case "response.created", "response.in_progress":
			var rc struct {
				Response struct {
					ID    string `json:"id"`
					Model string `json:"model"`
				} `json:"response"`
			}
			if err := json.Unmarshal([]byte(data), &rc); err == nil {
				if err := ensureStarted(rc.Response.ID, rc.Response.Model); err != nil {
					return 0, err
				}
			}
			continue

		case "response.output_item.added":
			var itemEv struct {
				OutputIndex int `json:"output_index"`
				Item        struct {
					ID     string `json:"id"`
					Type   string `json:"type"`
					CallID string `json:"call_id"`
					Name   string `json:"name"`
				} `json:"item"`
			}
			if err := json.Unmarshal([]byte(data), &itemEv); err == nil {
				if err := ensureStarted("", fallbackModel); err != nil {
					return 0, err
				}
				switch itemEv.Item.Type {
				case "function_call":
					idx := allocIndex(itemEv.Item.ID, itemEv.OutputIndex)
					if err := markOpen(idx, sidecar.PartToolCall, nonEmpty(itemEv.Item.CallID, itemEv.Item.ID), itemEv.Item.Name); err != nil {
						return 0, err
					}
				case "reasoning":
					idx := allocIndex(itemEv.Item.ID, itemEv.OutputIndex)
					if err := markOpen(idx, sidecar.PartReasoning, "", ""); err != nil {
						return 0, err
					}
				case "message":
					idx := allocIndex(itemEv.Item.ID, itemEv.OutputIndex)
					if err := markOpen(idx, sidecar.PartText, "", ""); err != nil {
						return 0, err
					}
				}
			}
			continue

		case "response.output_text.delta":
			var td struct {
				ItemID      string `json:"item_id"`
				OutputIndex int    `json:"output_index"`
				Delta       string `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &td); err == nil && td.Delta != "" {
				if err := ensureStarted("", fallbackModel); err != nil {
					return 0, err
				}
				idx := allocIndex(td.ItemID, td.OutputIndex)
				if openSet[idx] && partKinds[idx] != sidecar.PartText {
					if err := closePart(idx); err != nil {
						return 0, err
					}
				}
				if err := markOpen(idx, sidecar.PartText, "", ""); err != nil {
					return 0, err
				}
				if err := stream.EmitTextDelta(idx, td.Delta); err != nil {
					return 0, err
				}
			}
			continue

		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			var rd struct {
				ItemID      string `json:"item_id"`
				OutputIndex int    `json:"output_index"`
				Delta       string `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &rd); err == nil && rd.Delta != "" {
				if err := ensureStarted("", fallbackModel); err != nil {
					return 0, err
				}
				idx := allocIndex(rd.ItemID, rd.OutputIndex)
				if err := markOpen(idx, sidecar.PartReasoning, "", ""); err != nil {
					return 0, err
				}
				if err := stream.Emit(sidecar.IREvent{
					Kind:      sidecar.EventPartDelta,
					Index:     idx,
					PartKind:  sidecar.PartReasoning,
					DeltaText: rd.Delta,
					Semantic:  true,
				}); err != nil {
					return 0, err
				}
			}
			continue

		case "response.function_call_arguments.delta":
			var fd struct {
				ItemID      string `json:"item_id"`
				OutputIndex int    `json:"output_index"`
				Delta       string `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &fd); err == nil && fd.Delta != "" {
				if err := ensureStarted("", fallbackModel); err != nil {
					return 0, err
				}
				idx := allocIndex(fd.ItemID, fd.OutputIndex)
				if err := markOpen(idx, sidecar.PartToolCall, fd.ItemID, ""); err != nil {
					return 0, err
				}
				if err := stream.Emit(sidecar.IREvent{
					Kind:      sidecar.EventPartDelta,
					Index:     idx,
					PartKind:  sidecar.PartToolCall,
					DeltaArgs: fd.Delta,
					Semantic:  true,
				}); err != nil {
					return 0, err
				}
			}
			continue

		case "response.output_item.done":
			var doneEv struct {
				OutputIndex int `json:"output_index"`
				Item        struct {
					ID string `json:"id"`
				} `json:"item"`
			}
			if err := json.Unmarshal([]byte(data), &doneEv); err == nil {
				idx := doneEv.OutputIndex
				if doneEv.Item.ID != "" {
					if mapped, ok := itemToIndex[doneEv.Item.ID]; ok {
						idx = mapped
					}
				}
				if err := closePart(idx); err != nil {
					return 0, err
				}
			}
			continue

		case "response.completed", "response.incomplete":
			var comp struct {
				Response struct {
					ID                string `json:"id"`
					Model             string `json:"model"`
					Status            string `json:"status"`
					IncompleteDetails *struct {
						Reason string `json:"reason"`
					} `json:"incomplete_details"`
					Usage *struct {
						InputTokens        int64 `json:"input_tokens"`
						OutputTokens       int64 `json:"output_tokens"`
						InputTokensDetails *struct {
							CachedTokens int64 `json:"cached_tokens"`
						} `json:"input_tokens_details"`
						OutputTokensDetails *struct {
							ReasoningTokens int64 `json:"reasoning_tokens"`
						} `json:"output_tokens_details"`
					} `json:"usage"`
				} `json:"response"`
			}
			if err := json.Unmarshal([]byte(data), &comp); err == nil {
				if err := ensureStarted(comp.Response.ID, comp.Response.Model); err != nil {
					return 0, err
				}
				if comp.Response.Status == "incomplete" && comp.Response.IncompleteDetails != nil {
					if comp.Response.IncompleteDetails.Reason == "max_output_tokens" {
						finishReason = sidecar.FinishLength
					} else if comp.Response.IncompleteDetails.Reason == "content_filter" {
						finishReason = sidecar.FinishContentFilter
					}
				}
				if u := comp.Response.Usage; u != nil {
					var cached, reasoning int64
					if u.InputTokensDetails != nil {
						cached = u.InputTokensDetails.CachedTokens
					}
					if u.OutputTokensDetails != nil {
						reasoning = u.OutputTokensDetails.ReasoningTokens
					}
					// Keep IRUsage counters mutually disjoint.
					inUncached := u.InputTokens - cached
					if inUncached < 0 {
						inUncached = 0
					}
					outVisible := u.OutputTokens - reasoning
					if outVisible < 0 {
						outVisible = 0
					}
					accUsage = sidecar.IRUsage{
						Input:           inUncached,
						CacheRead:       cached,
						Output:          outVisible,
						ReasoningOutput: reasoning,
					}
					hasUsage = true
				}
			}
			continue

		case "response.failed", "error":
			var failEv struct {
				Message  string `json:"message"`
				Code     string `json:"code"`
				Error    *struct {
					Message string `json:"message"`
					Code    string `json:"code"`
				} `json:"error"`
				Response *struct {
					Error *struct {
						Message string `json:"message"`
						Code    string `json:"code"`
					} `json:"error"`
				} `json:"response"`
			}
			_ = json.Unmarshal([]byte(data), &failEv)
			errCode := nonEmpty(failEv.Code, "codex_response_failed")
			errMsg := failEv.Message
			if failEv.Error != nil {
				errCode = nonEmpty(failEv.Error.Code, errCode)
				errMsg = nonEmpty(failEv.Error.Message, errMsg)
			}
			if failEv.Response != nil && failEv.Response.Error != nil {
				errCode = nonEmpty(failEv.Response.Error.Code, errCode)
				errMsg = nonEmpty(failEv.Response.Error.Message, errMsg)
			}
			errMsg = nonEmpty(errMsg, "Codex upstream returned response.failed")
			_ = stream.Emit(sidecar.IREvent{
				Kind:      sidecar.EventError,
				ErrorCode: errCode,
				ErrorMsg:  errMsg,
				Terminal:  true,
			})
			return 0, fmt.Errorf("provider-oauth: %s: %s", errCode, errMsg)
		}

		// Backward-compatible OpenAI Chat Completions SSE fallback.
		var oa struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &oa); err == nil && (len(oa.Choices) > 0 || oa.Usage != nil) {
			if err := ensureStarted(oa.ID, oa.Model); err != nil {
				return 0, err
			}
			for _, ch := range oa.Choices {
				if ch.Delta.ReasoningContent != "" {
					if err := markOpen(0, sidecar.PartReasoning, "", ""); err != nil {
						return 0, err
					}
					if err := stream.Emit(sidecar.IREvent{
						Kind:      sidecar.EventPartDelta,
						Index:     0,
						PartKind:  sidecar.PartReasoning,
						DeltaText: ch.Delta.ReasoningContent,
						Semantic:  true,
					}); err != nil {
						return 0, err
					}
				}
				if ch.Delta.Content != "" {
					if err := markOpen(0, sidecar.PartText, "", ""); err != nil {
						return 0, err
					}
					if err := stream.EmitTextDelta(0, ch.Delta.Content); err != nil {
						return 0, err
					}
				}
				if ch.FinishReason != "" {
					finishReason = mapFinishReason(ch.FinishReason)
				}
			}
			if oa.Usage != nil {
				accUsage.Input = oa.Usage.PromptTokens
				accUsage.Output = oa.Usage.CompletionTokens
				hasUsage = true
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("provider-oauth: read codex SSE stream: %w", err)
	}
	if err := ensureStarted("resp-codex-stream", fallbackModel); err != nil {
		return 0, err
	}
	for _, idx := range openParts {
		if err := closePart(idx); err != nil {
			return 0, err
		}
	}
	if sawToolCall && finishReason == sidecar.FinishStop {
		finishReason = sidecar.FinishToolCalls
	}
	var totalTokens int64
	if hasUsage {
		totalTokens = accUsage.Input + accUsage.CacheRead + accUsage.Output + accUsage.ReasoningOutput
		if err := stream.EmitUsage(accUsage); err != nil {
			return totalTokens, err
		}
	}
	return totalTokens, stream.EmitResponseEnd(finishReason)
}

// consumeCodexResponsesOrCompatJSON handles non-streaming JSON responses from either
// OpenAI Responses API or OpenAI Chat Completions API.
func consumeCodexResponsesOrCompatJSON(r io.Reader, fallbackModel string, stream *sidecar.StreamEmitter) (int64, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxSSELineBytes))
	if err != nil {
		return 0, err
	}
	var probe map[string]any
	if err := json.Unmarshal(raw, &probe); err != nil {
		return 0, err
	}
	if _, hasChoices := probe["choices"]; hasChoices {
		err := consumeOpenAIJSON(bytes.NewReader(raw), fallbackModel, stream)
		return 0, err
	}

	var resp struct {
		ID     string `json:"id"`
		Model  string `json:"model"`
		Output []struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage *struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	if err := stream.EmitResponseStart(nonEmpty(resp.ID, "resp-codex-json"), nonEmpty(resp.Model, fallbackModel)); err != nil {
		return 0, err
	}
	partIdx := 0
	sawTools := false
	for _, out := range resp.Output {
		switch out.Type {
		case "message":
			for _, blk := range out.Content {
				if blk.Text == "" {
					continue
				}
				if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: partIdx, PartKind: sidecar.PartText}); err != nil {
					return 0, err
				}
				if err := stream.EmitTextDelta(partIdx, blk.Text); err != nil {
					return 0, err
				}
				if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: partIdx}); err != nil {
					return 0, err
				}
				partIdx++
			}
		case "function_call":
			sawTools = true
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: partIdx, PartKind: sidecar.PartToolCall, CallID: out.CallID, ToolName: out.Name}); err != nil {
				return 0, err
			}
			if out.Arguments != "" {
				if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartDelta, Index: partIdx, PartKind: sidecar.PartToolCall, DeltaArgs: out.Arguments, Semantic: true}); err != nil {
					return 0, err
				}
			}
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: partIdx}); err != nil {
				return 0, err
			}
			partIdx++
		}
	}
	var totalTokens int64
	if resp.Usage != nil {
		totalTokens = resp.Usage.InputTokens + resp.Usage.OutputTokens
		if err := stream.EmitUsage(sidecar.IRUsage{Input: resp.Usage.InputTokens, Output: resp.Usage.OutputTokens}); err != nil {
			return totalTokens, err
		}
	}
	fin := sidecar.FinishStop
	if sawTools {
		fin = sidecar.FinishToolCalls
	}
	return totalTokens, stream.EmitResponseEnd(fin)
}

// parseWhamUsageResponse parses ChatGPT's /backend-api/wham/usage JSON payload.
func parseWhamUsageResponse(body []byte, now time.Time) (planType string, primaryPct float64, primaryReset time.Time, secondaryPct float64, secondaryReset time.Time, ok bool) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", 0, time.Time{}, 0, time.Time{}, false
	}
	planType = strings.ToLower(strings.TrimSpace(stringVal(doc, "plan_type")))
	rl, hasRL := doc["rate_limit"].(map[string]any)
	if !hasRL {
		return planType, 0, time.Time{}, 0, time.Time{}, planType != ""
	}
	parseWin := func(key string) (float64, time.Time, bool) {
		w, ok := rl[key].(map[string]any)
		if !ok {
			return 0, time.Time{}, false
		}
		pct, _ := asFloat64(w["used_percent"])
		var resetAt time.Time
		if raw := stringVal(w, "reset_at"); raw != "" {
			if t, parsed := parseTimeFlexible(raw); parsed {
				resetAt = t
			}
		} else if ts, hasTS := asFloat64(w["reset_at"]); hasTS && ts > 1e8 {
			resetAt = time.Unix(int64(ts), 0).UTC()
		}
		if resetAt.IsZero() {
			if sec, hasSec := asFloat64(w["reset_after_seconds"]); hasSec && sec > 0 {
				resetAt = now.Add(time.Duration(sec) * time.Second)
			}
		}
		return clampPct(pct), resetAt, true
	}
	if p, r, found := parseWin("primary_window"); found {
		primaryPct, primaryReset = p, r
		ok = true
	}
	if p, r, found := parseWin("secondary_window"); found {
		secondaryPct, secondaryReset = p, r
		ok = true
	}
	return planType, primaryPct, primaryReset, secondaryPct, secondaryReset, ok
}

// parseWhamUsableCredits inspects ChatGPT /backend-api/wham/usage JSON to detect
// whether a Team/Business/Plus account still has usable paid credits or spend-control
// headroom even when standard 5h/weekly windows reach 100%.
func parseWhamUsableCredits(body []byte) bool {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return false
	}
	planType := strings.ToLower(strings.TrimSpace(stringVal(doc, "plan_type")))
	workspace := planType == "team" || planType == "business" || planType == "enterprise"

	spend, _ := doc["spend_control"].(map[string]any)
	credits, _ := doc["credits"].(map[string]any)
	if workspace {
		if spend != nil {
			if reached, ok := asBool(spend["reached"]); ok && reached {
				return false
			}
		}
		if credits != nil {
			if reached, ok := asBool(credits["overage_limit_reached"]); ok && reached {
				return false
			}
		}
	}
	if spend != nil {
		if ind, ok := spend["individual_limit"].(map[string]any); ok {
			if unlim, ok := asBool(ind["unlimited"]); ok && unlim {
				return true
			}
			if rem, ok := asFloat64(ind["remaining"]); ok && rem > 0 {
				return true
			}
			if remPct, ok := asFloat64(ind["remaining_percent"]); ok && remPct > 0 {
				return true
			}
			if lim, okL := asFloat64(ind["limit"]); okL {
				if used, okU := asFloat64(ind["used"]); okU && (lim-used) > 0 {
					return true
				}
			}
		}
	}
	if credits == nil {
		return false
	}
	if unlim, ok := asBool(credits["unlimited"]); ok && unlim {
		return true
	}
	if rem, ok := asFloat64(credits["remaining"]); ok && rem > 0 {
		return true
	}
	if bal, ok := asFloat64(credits["balance"]); ok && bal > 0 {
		return true
	}
	if workspace {
		if has, ok := asBool(credits["has_credits"]); ok {
			return has
		}
		if amb, ok := doc["ambient_usage"].(map[string]any); ok {
			if def, ok := amb["default"].(map[string]any); ok {
				if src, ok := def["source"].(map[string]any); ok {
					return strings.EqualFold(stringVal(src, "kind"), "credits")
				}
			}
		}
	}
	return false
}

func clampPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func formatPlanBadge(planType string) string {
	switch strings.ToLower(strings.TrimSpace(planType)) {
	case "pro":
		return "ChatGPT Pro"
	case "plus":
		return "ChatGPT Plus"
	case "team":
		return "ChatGPT Team"
	case "enterprise":
		return "ChatGPT Enterprise"
	case "free":
		return "ChatGPT Free"
	case "":
		return "OpenAI OAuth"
	default:
		p := strings.TrimSpace(planType)
		return "ChatGPT " + strings.ToUpper(p[:1]) + p[1:]
	}
}
