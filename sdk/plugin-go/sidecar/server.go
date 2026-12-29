package sidecar

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
)

// Standard JSON-RPC 2.0 error codes aligned with myToken PluginHost.
const (
	CodeMethodNotFound   = -32601
	CodeInvalidParams    = -32602
	CodeInternalError    = -32603
	CodePermissionDenied = -32001
	CodeBudgetOrConflict = -32002
	CodeNotFound         = -32003
)

const maxLineBytes = 16 << 20

// RPCError represents a structured JSON-RPC 2.0 error returned by either peer.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("rpc error (%d): %s", e.Code, e.Message)
}

// RPCMessage is a single JSON-Line JSON-RPC 2.0 frame.
type RPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type hostCtxKey struct{}

// HostFromContext extracts the *HostClient bound to any handler invocation context.
func HostFromContext(ctx context.Context) *HostClient {
	h, _ := ctx.Value(hostCtxKey{}).(*HostClient)
	return h
}

// HostClient invokes permission-gated reverse host callbacks on the myToken PluginHost.
type HostClient struct {
	srv *Server
}

// KVGet reads a value from the plugin's isolated KV namespace (requires kv.storage).
func (c *HostClient) KVGet(ctx context.Context, collection, key string) ([]byte, int64, bool, error) {
	var resp struct {
		Value   []byte `json:"value"`
		Version int64  `json:"version"`
		Found   bool   `json:"found"`
	}
	if err := c.srv.callHost(ctx, "host.kv.get", map[string]any{
		"collection": collection,
		"key":        key,
	}, &resp); err != nil {
		return nil, 0, false, err
	}
	return resp.Value, resp.Version, resp.Found, nil
}

// KVPut writes a value with optional CAS expectedVer and TTL (requires kv.storage).
func (c *HostClient) KVPut(ctx context.Context, collection, key string, value []byte, expectedVer *int64, ttl time.Duration) (int64, error) {
	var resp struct {
		Version int64 `json:"version"`
	}
	params := map[string]any{
		"collection": collection,
		"key":        key,
		"value":      value,
	}
	if expectedVer != nil {
		params["expected_version"] = *expectedVer
	}
	if ttl > 0 {
		params["ttl_seconds"] = int64(ttl / time.Second)
	}
	if err := c.srv.callHost(ctx, "host.kv.put", params, &resp); err != nil {
		return 0, err
	}
	return resp.Version, nil
}

// KVDelete deletes a key from the plugin's isolated KV namespace (requires kv.storage).
func (c *HostClient) KVDelete(ctx context.Context, collection, key string) error {
	return c.srv.callHost(ctx, "host.kv.delete", map[string]any{
		"collection": collection,
		"key":        key,
	}, nil)
}

// AdjustWallet requests an idempotent wallet balance adjustment (requires wallet.adjust).
func (c *HostClient) AdjustWallet(ctx context.Context, req WalletAdjustRequest) (*WalletAdjustResult, error) {
	var res WalletAdjustResult
	if err := c.srv.callHost(ctx, "host.wallet.adjust", req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ExportBackup exports an encrypted host configuration backup snapshot (requires backup.sync).
func (c *HostClient) ExportBackup(ctx context.Context) ([]byte, error) {
	var resp struct {
		Payload []byte `json:"payload"`
	}
	if err := c.srv.callHost(ctx, "host.backup_export", map[string]any{}, &resp); err != nil {
		return nil, err
	}
	return resp.Payload, nil
}

// RestoreBackup restores an encrypted host configuration backup snapshot (requires backup.sync).
func (c *HostClient) RestoreBackup(ctx context.Context, payload []byte) error {
	return c.srv.callHost(ctx, "host.backup_restore", map[string]any{
		"payload": payload,
	}, nil)
}

// ListProxies lists outbound proxies configured in the host's Proxies & Transport page
// (requires net.http_outbound).
func (c *HostClient) ListProxies(ctx context.Context) ([]ProxyDescriptor, error) {
	var resp struct {
		Proxies []ProxyDescriptor `json:"proxies"`
	}
	if err := c.srv.callHost(ctx, "host.proxies.list", map[string]any{}, &resp); err != nil {
		return nil, err
	}
	return resp.Proxies, nil
}

// ConfigGet retrieves a non-secret configuration key (or full config map if key == "").
func (c *HostClient) ConfigGet(ctx context.Context, key string) (any, error) {
	if key == "" {
		var all map[string]any
		if err := c.srv.callHost(ctx, "host.config.get", map[string]any{}, &all); err != nil {
			return nil, err
		}
		return all, nil
	}
	var resp struct {
		Value any `json:"value"`
	}
	if err := c.srv.callHost(ctx, "host.config.get", map[string]any{"key": key}, &resp); err != nil {
		return nil, err
	}
	return resp.Value, nil
}

// Log writes a structured log entry into the host's per-plugin ring buffer.
func (c *HostClient) Log(ctx context.Context, level, message string) error {
	return c.srv.callHost(ctx, "host.log", map[string]any{
		"level":   level,
		"message": message,
	}, nil)
}

// EmitUIDelta pushes an incremental Meso SDUI NodeDelta notification to the host.
func (c *HostClient) EmitUIDelta(delta sdui.NodeDelta) error {
	return c.srv.notifyHost("ui_delta", delta)
}

// StreamEmitter sends ordered canonical IREvent frames back to the host during InvokeStream.
type StreamEmitter struct {
	srv      *Server
	streamID string
	ctx      context.Context
}

// Context returns the stream's context (canceled if the host sends stream_cancel).
func (e *StreamEmitter) Context() context.Context {
	return e.ctx
}

// Emit sends a single canonical IREvent notification for this stream.
func (e *StreamEmitter) Emit(ev IREvent) error {
	if err := e.ctx.Err(); err != nil {
		return err
	}
	return e.srv.notifyHost("stream_event", map[string]any{
		"stream_id": e.streamID,
		"event":     ev,
	})
}

// EmitResponseStart emits an EventResponseStart frame.
func (e *StreamEmitter) EmitResponseStart(responseID, model string) error {
	return e.Emit(IREvent{Kind: EventResponseStart, ResponseID: responseID, Model: model})
}

// EmitTextDelta emits an EventPartDelta text chunk for part index.
func (e *StreamEmitter) EmitTextDelta(index int, text string) error {
	return e.Emit(IREvent{Kind: EventPartDelta, Index: index, PartKind: PartText, DeltaText: text, Semantic: true})
}

// EmitUsage emits an EventUsage token usage frame.
func (e *StreamEmitter) EmitUsage(usage IRUsage) error {
	u := usage
	return e.Emit(IREvent{Kind: EventUsage, Usage: &u})
}

// EmitResponseEnd emits a terminal EventResponseEnd frame.
func (e *StreamEmitter) EmitResponseEnd(finish FinishReason) error {
	return e.Emit(IREvent{Kind: EventResponseEnd, Finish: finish, Terminal: true})
}

// Server serves JSON-RPC 2.0 over a bidirectional byte stream (typically stdio).
type Server struct {
	handler Handler
	host    *HostClient

	handlerMu      sync.RWMutex
	gatewayEventFn func(ctx context.Context, ev *IREvent, meta map[string]any) (*HookDecision, error)
	httpFn         func(ctx context.Context, req HTTPRequest) (*HTTPResponse, error)

	reader   *bufio.Reader
	writerMu sync.Mutex
	writer   *bufio.Writer

	nextID    atomic.Int64
	pendingMu sync.Mutex
	pending   map[string]chan RPCMessage

	streamMu      sync.Mutex
	streamCancels map[string]context.CancelFunc

	closed    chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// NewServer constructs a sidecar JSON-RPC server over (r, w).
func NewServer(r io.Reader, w io.Writer, h Handler) *Server {
	s := &Server{
		handler:       h,
		reader:        bufio.NewReaderSize(r, 64*1024),
		writer:        bufio.NewWriterSize(w, 64*1024),
		pending:       make(map[string]chan RPCMessage),
		streamCancels: make(map[string]context.CancelFunc),
		closed:        make(chan struct{}),
	}
	s.host = &HostClient{srv: s}
	return s
}

// Host returns the typed HostClient for reverse callbacks to myToken.
func (s *Server) Host() *HostClient {
	return s.host
}

// HandleGatewayEvent registers a handler for streaming "gateway.evaluate_event" RPC calls.
func (s *Server) HandleGatewayEvent(fn func(ctx context.Context, ev *IREvent, meta map[string]any) (*HookDecision, error)) {
	s.handlerMu.Lock()
	s.gatewayEventFn = fn
	s.handlerMu.Unlock()
}

// HandleHTTP registers a handler for custom plugin "http.handle" RPC calls.
func (s *Server) HandleHTTP(fn func(ctx context.Context, req HTTPRequest) (*HTTPResponse, error)) {
	s.handlerMu.Lock()
	s.httpFn = fn
	s.handlerMu.Unlock()
}

// ServeStdio runs the sidecar plugin loop over os.Stdin and os.Stdout until EOF,
// shutdown notification, or context cancellation.
func ServeStdio(ctx context.Context, h Handler) error {
	return Serve(ctx, os.Stdin, os.Stdout, h)
}

// Serve runs the sidecar JSON-RPC loop over arbitrary (r, w) streams.
func Serve(ctx context.Context, r io.Reader, w io.Writer, h Handler) error {
	return NewServer(r, w, h).Run(ctx)
}

// Run blocks processing incoming JSON-Line frames until EOF, shutdown, or ctx cancellation.
func (s *Server) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	baseCtx := context.WithValue(runCtx, hostCtxKey{}, s.host)

	var wg sync.WaitGroup
	defer func() {
		s.closeAll(io.EOF)
		wg.Wait()
	}()

	for {
		line, err := readBoundedLine(s.reader, maxLineBytes)
		if err != nil {
			if errors.Is(err, io.EOF) || runCtx.Err() != nil {
				return nil
			}
			return err
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}

		var msg RPCMessage
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			continue
		}

		hasID := len(bytes.TrimSpace(msg.ID)) > 0 && !bytes.Equal(bytes.TrimSpace(msg.ID), []byte("null"))
		switch {
		case hasID && msg.Method == "":
			// Response to a plugin -> host reverse RPC call.
			key := normalizeID(msg.ID)
			s.pendingMu.Lock()
			ch, ok := s.pending[key]
			if ok {
				delete(s.pending, key)
			}
			s.pendingMu.Unlock()
			if ok {
				ch <- msg
			}

		case !hasID && msg.Method != "":
			// Notification from host -> plugin.
			if msg.Method == "shutdown" {
				cancel()
				return nil
			}
			if msg.Method == "stream_cancel" {
				var p struct {
					StreamID string `json:"stream_id"`
				}
				if err := json.Unmarshal(msg.Params, &p); err == nil && p.StreamID != "" {
					s.cancelStream(p.StreamID)
				}
			}

		case hasID && msg.Method != "":
			// Request from host -> plugin: execute concurrently so reverse callbacks never deadlock.
			wg.Add(1)
			go func(req RPCMessage) {
				defer wg.Done()
				s.handleRequest(baseCtx, req)
			}(msg)
		}
	}
}

func (s *Server) closeAll(err error) {
	s.closeOnce.Do(func() {
		s.closeErr = err
		close(s.closed)
		s.pendingMu.Lock()
		for k, ch := range s.pending {
			close(ch)
			delete(s.pending, k)
		}
		s.pendingMu.Unlock()
		s.streamMu.Lock()
		for id, fn := range s.streamCancels {
			fn()
			delete(s.streamCancels, id)
		}
		s.streamMu.Unlock()
	})
}

func (s *Server) registerStream(streamID string, cancel context.CancelFunc) {
	s.streamMu.Lock()
	s.streamCancels[streamID] = cancel
	s.streamMu.Unlock()
}

func (s *Server) unregisterStream(streamID string) {
	s.streamMu.Lock()
	delete(s.streamCancels, streamID)
	s.streamMu.Unlock()
}

func (s *Server) cancelStream(streamID string) {
	s.streamMu.Lock()
	fn := s.streamCancels[streamID]
	delete(s.streamCancels, streamID)
	s.streamMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (s *Server) writeMsg(msg RPCMessage) error {
	if msg.JSONRPC == "" {
		msg.JSONRPC = "2.0"
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	s.writerMu.Lock()
	defer s.writerMu.Unlock()
	if _, err := s.writer.Write(b); err != nil {
		return err
	}
	if err := s.writer.WriteByte('\n'); err != nil {
		return err
	}
	return s.writer.Flush()
}

func (s *Server) notifyHost(method string, params any) error {
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		raw = b
	}
	return s.writeMsg(RPCMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  raw,
	})
}

func (s *Server) callHost(ctx context.Context, method string, params any, resultOut any) error {
	select {
	case <-s.closed:
		return s.closeErr
	default:
	}

	idStr := fmt.Sprintf("sdk-%d", s.nextID.Add(1))
	idRaw, _ := json.Marshal(idStr)
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}

	ch := make(chan RPCMessage, 1)
	s.pendingMu.Lock()
	select {
	case <-s.closed:
		s.pendingMu.Unlock()
		return s.closeErr
	default:
		s.pending[idStr] = ch
	}
	s.pendingMu.Unlock()

	if err := s.writeMsg(RPCMessage{
		JSONRPC: "2.0",
		ID:      idRaw,
		Method:  method,
		Params:  rawParams,
	}); err != nil {
		s.pendingMu.Lock()
		delete(s.pending, idStr)
		s.pendingMu.Unlock()
		return err
	}

	select {
	case <-ctx.Done():
		s.pendingMu.Lock()
		delete(s.pending, idStr)
		s.pendingMu.Unlock()
		return ctx.Err()
	case <-s.closed:
		return s.closeErr
	case resp, ok := <-ch:
		if !ok {
			return s.closeErr
		}
		if resp.Error != nil {
			return resp.Error
		}
		if resultOut != nil && len(resp.Result) > 0 && !bytes.Equal(bytes.TrimSpace(resp.Result), []byte("null")) {
			return json.Unmarshal(resp.Result, resultOut)
		}
		return nil
	}
}

func (s *Server) handleRequest(ctx context.Context, req RPCMessage) {
	var (
		res    any
		rpcErr *RPCError
	)

	switch req.Method {
	case "initialize":
		var params struct {
			Config map[string]any `json:"config"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &params)
		}
		if s.handler.OnInit != nil {
			if err := s.handler.OnInit(ctx, s.host, params.Config); err != nil {
				rpcErr = toRPCError(err)
			}
		}
		if rpcErr == nil {
			res = map[string]any{"ok": true}
		}

	case "health":
		if s.handler.OnHealth != nil {
			if err := s.handler.OnHealth(ctx); err != nil {
				rpcErr = toRPCError(err)
			}
		}
		if rpcErr == nil {
			res = map[string]any{"healthy": true}
		}

	case "provider.invoke_stream":
		if s.handler.Provider == nil {
			rpcErr = &RPCError{Code: CodeMethodNotFound, Message: "provider.adapter not implemented"}
			break
		}
		var params struct {
			StreamID string                `json:"stream_id"`
			Request  ProviderInvokeRequest `json:"request"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.StreamID == "" {
			rpcErr = &RPCError{Code: CodeInvalidParams, Message: "stream_id and request are required"}
			break
		}
		streamCtx, streamCancel := context.WithCancel(ctx)
		s.registerStream(params.StreamID, streamCancel)
		emitter := &StreamEmitter{srv: s, streamID: params.StreamID, ctx: streamCtx}
		err := s.handler.Provider.InvokeStream(streamCtx, params.Request, emitter)
		s.unregisterStream(params.StreamID)
		streamCancel()
		if err != nil {
			rpcErr = toRPCError(err)
		} else {
			res = map[string]any{"ok": true}
		}

	case "provider.oauth_pool_groups.v1":
		reader, ok := s.handler.Provider.(OAuthPoolGroupReader)
		if !ok {
			rpcErr = &RPCError{Code: CodeMethodNotFound, Message: "oauth.pool-groups.v1 not implemented"}
			break
		}
		groups, err := reader.ListOAuthPoolGroups(ctx)
		if err != nil {
			rpcErr = toRPCError(err)
		} else {
			res = groups
		}

	case "provider.probe":
		if s.handler.Provider == nil {
			rpcErr = &RPCError{Code: CodeMethodNotFound, Message: "provider.adapter not implemented"}
			break
		}
		var params struct {
			ProviderID  string         `json:"provider_id"`
			Credentials map[string]any `json:"credentials"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			rpcErr = &RPCError{Code: CodeInvalidParams, Message: err.Error()}
			break
		}
		probeRes, err := s.handler.Provider.Probe(ctx, params.ProviderID, params.Credentials)
		if err != nil {
			rpcErr = toRPCError(err)
		} else {
			res = probeRes
		}

	case "gateway.hook":
		if s.handler.Hook == nil {
			rpcErr = &RPCError{Code: CodeMethodNotFound, Message: "gateway.hook not implemented"}
			break
		}
		var params struct {
			Stage   HookStage      `json:"stage"`
			Request *IRRequest     `json:"request"`
			Meta    map[string]any `json:"meta"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			rpcErr = &RPCError{Code: CodeInvalidParams, Message: err.Error()}
			break
		}
		dec, err := s.handler.Hook.Evaluate(ctx, params.Stage, params.Request, params.Meta)
		if err != nil {
			rpcErr = toRPCError(err)
		} else if dec == nil {
			res = &HookDecision{Allow: true}
		} else {
			res = dec
		}

	case "gateway.evaluate_event":
		s.handlerMu.RLock()
		evFn := s.gatewayEventFn
		s.handlerMu.RUnlock()
		if evFn == nil {
			evFn = s.handler.OnGatewayEvent
		}
		if evFn == nil {
			if eh, ok := s.handler.Hook.(EventHook); ok && eh != nil {
				evFn = eh.EvaluateEvent
			}
		}
		if evFn == nil {
			rpcErr = &RPCError{Code: CodeMethodNotFound, Message: "gateway.evaluate_event not implemented"}
			break
		}
		var params struct {
			Event *IREvent       `json:"event"`
			Meta  map[string]any `json:"meta"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			rpcErr = &RPCError{Code: CodeInvalidParams, Message: err.Error()}
			break
		}
		dec, err := evFn(ctx, params.Event, params.Meta)
		if err != nil {
			rpcErr = toRPCError(err)
		} else if dec == nil {
			res = &HookDecision{Allow: true}
		} else {
			res = dec
		}

	case "http.handle":
		s.handlerMu.RLock()
		httpFn := s.httpFn
		s.handlerMu.RUnlock()
		if httpFn == nil && s.handler.HTTP != nil {
			httpFn = s.handler.HTTP.HandleHTTP
		}
		if httpFn == nil {
			rpcErr = &RPCError{Code: CodeMethodNotFound, Message: "http.handle not implemented"}
			break
		}
		var httpReq HTTPRequest
		if err := json.Unmarshal(req.Params, &httpReq); err != nil {
			rpcErr = &RPCError{Code: CodeInvalidParams, Message: err.Error()}
			break
		}
		httpResp, err := httpFn(ctx, httpReq)
		if err != nil {
			rpcErr = toRPCError(err)
		} else {
			res = httpResp
		}

	case "ui.render_view":
		if s.handler.UI == nil {
			rpcErr = &RPCError{Code: CodeMethodNotFound, Message: "ui.handler not implemented"}
			break
		}
		var viewReq ViewRequest
		if err := json.Unmarshal(req.Params, &viewReq); err != nil {
			rpcErr = &RPCError{Code: CodeInvalidParams, Message: err.Error()}
			break
		}
		uiResp, err := s.handler.UI.RenderView(ctx, viewReq)
		if err != nil {
			rpcErr = toRPCError(err)
		} else {
			res = uiResp
		}

	case "ui.handle_event":
		if s.handler.UI == nil {
			rpcErr = &RPCError{Code: CodeMethodNotFound, Message: "ui.handler not implemented"}
			break
		}
		var ev sdui.UIEvent
		if err := json.Unmarshal(req.Params, &ev); err != nil {
			rpcErr = &RPCError{Code: CodeInvalidParams, Message: err.Error()}
			break
		}
		uiResp, err := s.handler.UI.HandleEvent(ctx, ev)
		if err != nil {
			rpcErr = toRPCError(err)
		} else {
			res = uiResp
		}

	case "ui.get_patches":
		if s.handler.UI == nil {
			rpcErr = &RPCError{Code: CodeMethodNotFound, Message: "ui.handler not implemented"}
			break
		}
		patches, err := s.handler.UI.GetPatches(ctx)
		if err != nil {
			rpcErr = toRPCError(err)
		} else {
			res = patches
		}

	case "cron.run":
		if s.handler.Cron == nil {
			rpcErr = &RPCError{Code: CodeMethodNotFound, Message: "cron.handler not implemented"}
			break
		}
		var params struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			rpcErr = &RPCError{Code: CodeInvalidParams, Message: err.Error()}
			break
		}
		if err := s.handler.Cron.RunCron(ctx, params.Name); err != nil {
			rpcErr = toRPCError(err)
		} else {
			res = map[string]any{"ok": true}
		}

	default:
		rpcErr = &RPCError{Code: CodeMethodNotFound, Message: fmt.Sprintf("unknown method %q", req.Method)}
	}

	reply := RPCMessage{
		JSONRPC: "2.0",
		ID:      req.ID,
	}
	if rpcErr != nil {
		reply.Error = rpcErr
	} else {
		b, err := json.Marshal(res)
		if err != nil {
			reply.Error = &RPCError{Code: CodeInternalError, Message: err.Error()}
		} else {
			reply.Result = b
		}
	}
	_ = s.writeMsg(reply)
}

func toRPCError(err error) *RPCError {
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		return rpcErr
	}
	return &RPCError{Code: CodeInternalError, Message: err.Error()}
}

func normalizeID(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return s
	}
	return string(trimmed)
}

func readBoundedLine(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		frag, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		if len(buf)+len(frag) > max {
			return nil, fmt.Errorf("sdk/sidecar: frame exceeds %d bytes", max)
		}
		buf = append(buf, frag...)
		if !isPrefix {
			return buf, nil
		}
	}
}
