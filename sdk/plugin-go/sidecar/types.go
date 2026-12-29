// Package sidecar provides a zero-dependency Go SDK for authoring myToken L2
// Sidecar plugins communicating over framed JSON-Line JSON-RPC 2.0 on stdio.
package sidecar

import (
	"context"
	"encoding/json"

	"mytoken.dev/sdk/plugin-go/sdui"
)

// HookStage identifies where a gateway.hook plugin intercepts traffic.
type HookStage string

const (
	HookPreRoute   HookStage = "pre_route"
	HookOnRequest  HookStage = "on_ir_request"
	HookOnEvent    HookStage = "on_ir_event"
	HookOnError    HookStage = "on_error"
	HookPostSettle HookStage = "post_settle"
	HookRequestEnd HookStage = "request_end" // resource cleanup, independent of billing
)

// IREventKind enumerates myToken's 7 canonical streaming event kinds.
type IREventKind string

const (
	EventResponseStart IREventKind = "response_start"
	EventPartStart     IREventKind = "part_start"
	EventPartDelta     IREventKind = "part_delta"
	EventPartEnd       IREventKind = "part_end"
	EventUsage         IREventKind = "usage"
	EventResponseEnd   IREventKind = "response_end"
	EventError         IREventKind = "error"
)

// IRPartKind selects the active payload branch inside an IRPart.
type IRPartKind string

const (
	PartText          IRPartKind = "text"
	PartReasoning     IRPartKind = "reasoning"
	PartToolCall      IRPartKind = "tool_call"
	PartToolResult    IRPartKind = "tool_result"
	PartToolReference IRPartKind = "tool_reference"
	PartMedia         IRPartKind = "media"
	PartRefusal       IRPartKind = "refusal"
	PartOpaque        IRPartKind = "opaque"
)

// FinishReason normalizes upstream finish causes.
type FinishReason string

const (
	FinishStop          FinishReason = "stop"
	FinishLength        FinishReason = "length"
	FinishToolCalls     FinishReason = "tool_calls"
	FinishContentFilter FinishReason = "content_filter"
	FinishRefusal       FinishReason = "refusal"
	FinishError         FinishReason = "error"
)

// IRUsage holds mutually disjoint token counters.
// ReasoningOutput is included in Output. Fresh and cached input are disjoint.
type IRUsage struct {
	Input           int64 `json:"input"`
	CacheRead       int64 `json:"cache_read,omitempty"`
	CacheWrite5m    int64 `json:"cache_write_5m,omitempty"`
	CacheWrite1h    int64 `json:"cache_write_1h,omitempty"`
	Output          int64 `json:"output"`
	ReasoningOutput int64 `json:"reasoning_output,omitempty"`
}

// IRPart represents a content block inside an IRMessage or IREvent.
type IRPart struct {
	Kind      IRPartKind      `json:"kind"`
	Text      string          `json:"text,omitempty"`
	Reasoning string          `json:"reasoning,omitempty"`
	Refusal   string          `json:"refusal,omitempty"`
	ToolCall  json.RawMessage `json:"tool_call,omitempty"`
	ToolRes   json.RawMessage `json:"tool_result,omitempty"`
	Media     json.RawMessage `json:"media,omitempty"`
	Opaque    json.RawMessage `json:"opaque,omitempty"`
}

// IRMessage represents one conversational turn in canonical IR.
type IRMessage struct {
	ID    string   `json:"id,omitempty"`
	Role  string   `json:"role"`
	Name  string   `json:"name,omitempty"`
	Parts []IRPart `json:"parts"`
}

// IRRequest mirrors mytoken's canonical IR Request wire schema.
type IRRequest struct {
	Origin    string          `json:"origin"`
	Model     string          `json:"model"`
	Stream    bool            `json:"stream"`
	System    []IRPart        `json:"system,omitempty"`
	Messages  []IRMessage     `json:"messages"`
	Tools     json.RawMessage `json:"tools,omitempty"`
	Reasoning json.RawMessage `json:"reasoning,omitempty"`
	Sampling  json.RawMessage `json:"sampling,omitempty"`
	SessionID string          `json:"session_id,omitempty"`
	User      string          `json:"user,omitempty"`
	Extra     json.RawMessage `json:"extra,omitempty"`
}

// IREvent is a canonical streaming event frame emitted during ProviderAdapter.InvokeStream.
type IREvent struct {
	Kind       IREventKind  `json:"kind"`
	ResponseID string       `json:"response_id,omitempty"`
	Model      string       `json:"model,omitempty"`
	Index      int          `json:"index,omitempty"`
	PartKind   IRPartKind   `json:"part_kind,omitempty"`
	DeltaText  string       `json:"delta_text,omitempty"`
	DeltaArgs  string       `json:"delta_args,omitempty"`
	CallID     string       `json:"call_id,omitempty"`
	ToolName   string       `json:"tool_name,omitempty"`
	Part       *IRPart      `json:"part,omitempty"`
	Usage      *IRUsage     `json:"usage,omitempty"`
	Finish     FinishReason `json:"finish,omitempty"`
	ErrorCode  string       `json:"error_code,omitempty"`
	ErrorMsg   string       `json:"error_msg,omitempty"`
	Semantic   bool         `json:"semantic,omitempty"`
	Terminal   bool         `json:"terminal,omitempty"`
}

// ProviderInvokeRequest supplies decrypted credentials and canonical IR to a provider plugin.
type ProviderInvokeRequest struct {
	ProviderID  string            `json:"provider_id"`
	Platform    string            `json:"platform"`
	BaseURL     string            `json:"base_url,omitempty"`
	Credentials map[string]any    `json:"credentials"`
	Headers     map[string]string `json:"headers,omitempty"`
	ProxyURL    string            `json:"proxy_url,omitempty"`
	Request     IRRequest         `json:"request"`
}

// ProviderProbeResult reports upstream health, latency, balance, and available models.
type ProviderProbeResult struct {
	Healthy       bool           `json:"healthy"`
	LatencyMs     int            `json:"latency_ms"`
	BalanceText   string         `json:"balance_text,omitempty"`
	WindowUsedPct float64        `json:"window_used_pct,omitempty"`
	Models        []string       `json:"models,omitempty"`
	Extra         map[string]any `json:"extra,omitempty"`
	Error         string         `json:"error,omitempty"`
}

// HookDecision allows a gateway hook plugin to allow, mutate, or reject a request.
type HookDecision struct {
	Allow              bool           `json:"allow"`
	BlockStatus        int            `json:"block_status,omitempty"`
	BlockCode          string         `json:"block_code,omitempty"`
	BlockMsg           string         `json:"block_msg,omitempty"`
	MutatedReq         *IRRequest     `json:"mutated_req,omitempty"`
	MutatedEvent       *IREvent       `json:"mutated_event,omitempty"`
	DropEvent          bool           `json:"drop_event,omitempty"`
	ShortCircuitEvents []IREvent      `json:"short_circuit_events,omitempty"`
	Meta               map[string]any `json:"meta,omitempty"`
}

// HTTPRequest models an inbound custom plugin HTTP request routed under /api/v1/plugins/{id}/http/...
type HTTPRequest struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Query   string            `json:"query,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    []byte            `json:"body,omitempty"`
}

// HTTPResponse models the HTTP response produced by a plugin granted http.route.
type HTTPResponse struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    []byte            `json:"body,omitempty"`
}

// WalletAdjustRequest performs an idempotent balance change via HostClient.AdjustWallet.
type WalletAdjustRequest struct {
	IdempotencyKey string `json:"idempotency_key"`
	UserID         string `json:"user_id"`
	DeltaMicros    int64  `json:"delta_micros"`
	Reason         string `json:"reason"`
}

// WalletAdjustResult confirms an idempotent wallet ledger transaction.
type WalletAdjustResult struct {
	LedgerID         string `json:"ledger_id"`
	NewBalanceMicros int64  `json:"new_balance_micros"`
	Replayed         bool   `json:"replayed"`
}

// ProxyDescriptor describes an outbound proxy configured in host Proxies & Transport.
type ProxyDescriptor struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Scheme    string `json:"scheme"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	Username  string `json:"username,omitempty"`
	Healthy   bool   `json:"healthy"`
	LatencyMs int    `json:"latency_ms"`
	URL       string `json:"url,omitempty"`
}

// ViewRequest describes an SDUI page, slot, or settings view render call.
type ViewRequest struct {
	ViewID    string         `json:"view_id"`
	Kind      string         `json:"kind"` // "page" | "slot" | "settings"
	Route     string         `json:"route,omitempty"`
	SlotID    sdui.SlotID    `json:"slot_id,omitempty"`
	ContextID string         `json:"context_id,omitempty"`
	Params    map[string]any `json:"params,omitempty"`
}

// ProviderAdapter is implemented by plugins contributing custom upstream LLM platforms.
type ProviderAdapter interface {
	InvokeStream(ctx context.Context, req ProviderInvokeRequest, stream *StreamEmitter) error
	Probe(ctx context.Context, providerID string, creds map[string]any) (*ProviderProbeResult, error)
}

// GatewayHook is implemented by plugins intercepting gateway traffic.
type GatewayHook interface {
	Evaluate(ctx context.Context, stage HookStage, req *IRRequest, meta map[string]any) (*HookDecision, error)
}

// EventHook is optionally implemented alongside GatewayHook by plugins that
// inspect, transform, drop, or block streaming IREvent frames.
type EventHook interface {
	GatewayHook
	EvaluateEvent(ctx context.Context, ev *IREvent, meta map[string]any) (*HookDecision, error)
}

// HTTPHandler is implemented by plugins exposing custom HTTP endpoints (requires http.route).
type HTTPHandler interface {
	HandleHTTP(ctx context.Context, req HTTPRequest) (*HTTPResponse, error)
}

// UIHandler is implemented by plugins rendering Meso SDUI views and handling UI events.
type UIHandler interface {
	RenderView(ctx context.Context, req ViewRequest) (*sdui.UIResponse, error)
	HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error)
	GetPatches(ctx context.Context) ([]sdui.UIPatch, error)
}

// CronHandler is implemented by plugins running non-reentrant scheduled tasks.
type CronHandler interface {
	RunCron(ctx context.Context, taskName string) error
}

// Handler composes all optional extension capabilities exposed by a Sidecar plugin.
type Handler struct {
	Provider       ProviderAdapter
	Hook           GatewayHook
	HTTP           HTTPHandler
	UI             UIHandler
	Cron           CronHandler
	OnGatewayEvent func(ctx context.Context, ev *IREvent, meta map[string]any) (*HookDecision, error)
	OnInit         func(ctx context.Context, host *HostClient, config map[string]any) error
	OnHealth       func(ctx context.Context) error
}
