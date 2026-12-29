// Package plugintest provides an in-memory io.Pipe test harness for exercising
// myToken Go SDK sidecar plugins without spawning OS processes.
package plugintest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

// Option customizes the in-memory test harness host behavior.
type Option func(*config)

type config struct {
	permissions    map[string]bool
	configPlain    map[string]any
	balances       map[string]int64
	dailyWalletCap int64
	exportBackup   func(ctx context.Context) ([]byte, error)
	restoreBackup  func(ctx context.Context, payload []byte) error
	proxies        []sidecar.ProxyDescriptor
}

// WithPermissions grants the listed host permissions (e.g. "kv.storage", "wallet.adjust").
func WithPermissions(perms ...string) Option {
	return func(c *config) {
		for _, p := range perms {
			c.permissions[p] = true
		}
	}
}

// WithConfig sets the non-secret config map passed during initialize and host.config.get.
func WithConfig(cfg map[string]any) Option {
	return func(c *config) {
		for k, v := range cfg {
			c.configPlain[k] = v
		}
	}
}

// WithUserBalance seeds an initial user balance in USD micros (1 USD = 1_000_000).
func WithUserBalance(userID string, balanceMicros int64) Option {
	return func(c *config) {
		c.balances[userID] = balanceMicros
	}
}

// WithDailyWalletCap sets the plugin's daily wallet adjustment limit in USD micros.
func WithDailyWalletCap(capMicros int64) Option {
	return func(c *config) {
		c.dailyWalletCap = capMicros
	}
}

// WithProxies seeds host outbound proxies returned by HostClient.ListProxies in tests.
func WithProxies(proxies ...sidecar.ProxyDescriptor) Option {
	return func(c *config) {
		c.proxies = append([]sidecar.ProxyDescriptor(nil), proxies...)
	}
}

// WithBackupHandlers sets custom host backup export/restore callbacks for backup.sync tests.
func WithBackupHandlers(exportFn func(context.Context) ([]byte, error), restoreFn func(context.Context, []byte) error) Option {
	return func(c *config) {
		c.exportBackup = exportFn
		c.restoreBackup = restoreFn
	}
}

type kvEntry struct {
	val     []byte
	ver     int64
	expires *time.Time
}

type ledgerRec struct {
	deltaMicros int64
	userID      string
	result      sidecar.WalletAdjustResult
}

// Harness runs a sidecar.Handler over paired in-memory io.Pipe streams.
type Harness struct {
	cfg config

	hostToPlugW *io.PipeWriter
	plugToHostR *io.PipeReader
	srvDone     chan error

	wMu sync.Mutex
	bw  *bufio.Writer

	nextID    atomic.Int64
	streamSeq atomic.Int64

	pendMu  sync.Mutex
	pending map[string]chan sidecar.RPCMessage

	streamMu sync.RWMutex
	streams  map[string]chan sidecar.IREvent

	stateMu    sync.Mutex
	kv         map[string]kvEntry
	ledger     map[string]ledgerRec
	dailyUsed  int64
	backupData []byte
	logs       []string
	uiDeltas   []sdui.NodeDelta
	closed     chan struct{}
	closeOnce  sync.Once
	cancelFunc context.CancelFunc
}

// NewHarness starts h inside a background goroutine wired to an in-memory host over io.Pipe.
func NewHarness(t *testing.T, h sidecar.Handler, opts ...Option) *Harness {
	t.Helper()
	harn, err := Start(h, opts...)
	if err != nil {
		t.Fatalf("plugintest.NewHarness: %v", err)
	}
	t.Cleanup(func() {
		_ = harn.Close()
	})
	return harn
}

// Start launches h over paired in-memory io.Pipe streams and completes initialize + health handshakes.
func Start(h sidecar.Handler, opts ...Option) (*Harness, error) {
	cfg := config{
		permissions: make(map[string]bool),
		configPlain: make(map[string]any),
		balances:    make(map[string]int64),
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	hostToPlugR, hostToPlugW := io.Pipe()
	plugToHostR, plugToHostW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() {
		err := sidecar.Serve(ctx, hostToPlugR, plugToHostW, h)
		_ = plugToHostW.Close()
		srvDone <- err
		close(srvDone)
	}()

	harn := &Harness{
		cfg:         cfg,
		hostToPlugW: hostToPlugW,
		plugToHostR: plugToHostR,
		srvDone:     srvDone,
		bw:          bufio.NewWriterSize(hostToPlugW, 32*1024),
		pending:     make(map[string]chan sidecar.RPCMessage),
		streams:     make(map[string]chan sidecar.IREvent),
		kv:          make(map[string]kvEntry),
		ledger:      make(map[string]ledgerRec),
		closed:      make(chan struct{}),
		cancelFunc:  cancel,
	}
	go harn.readLoop()

	initCtx, initCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer initCancel()
	if err := harn.call(initCtx, "initialize", map[string]any{"config": cfg.configPlain}, nil); err != nil {
		_ = harn.Close()
		return nil, fmt.Errorf("plugintest initialize: %w", err)
	}
	if err := harn.Health(initCtx); err != nil {
		_ = harn.Close()
		return nil, fmt.Errorf("plugintest health: %w", err)
	}
	return harn, nil
}

// Close shuts down the in-memory plugin loop and closes pipes.
func (h *Harness) Close() error {
	h.closeOnce.Do(func() {
		_ = h.notify("shutdown", nil)
		h.cancelFunc()
		_ = h.hostToPlugW.Close()
		_ = h.plugToHostR.Close()
		close(h.closed)
		h.pendMu.Lock()
		for k, ch := range h.pending {
			close(ch)
			delete(h.pending, k)
		}
		h.pendMu.Unlock()
	})
	<-h.srvDone
	return nil
}

// Health calls the plugin's health RPC.
func (h *Harness) Health(ctx context.Context) error {
	return h.call(ctx, "health", map[string]any{}, nil)
}

// InvokeStream calls provider.invoke_stream and collects all emitted IREvent frames in order.
func (h *Harness) InvokeStream(ctx context.Context, req sidecar.ProviderInvokeRequest) ([]sidecar.IREvent, error) {
	streamID := fmt.Sprintf("test-st-%d", h.streamSeq.Add(1))
	ch := make(chan sidecar.IREvent, 64)
	h.streamMu.Lock()
	h.streams[streamID] = ch
	h.streamMu.Unlock()
	defer func() {
		h.streamMu.Lock()
		delete(h.streams, streamID)
		h.streamMu.Unlock()
	}()

	done := make(chan error, 1)
	go func() {
		done <- h.call(ctx, "provider.invoke_stream", map[string]any{
			"stream_id": streamID,
			"request":   req,
		}, nil)
	}()

	var events []sidecar.IREvent
	for {
		select {
		case ev := <-ch:
			events = append(events, ev)
		case err := <-done:
			for {
				select {
				case ev := <-ch:
					events = append(events, ev)
				default:
					return events, err
				}
			}
		case <-ctx.Done():
			_ = h.notify("stream_cancel", map[string]any{"stream_id": streamID})
			return events, ctx.Err()
		}
	}
}

// Probe calls provider.probe on the plugin.
func (h *Harness) Probe(ctx context.Context, providerID string, creds map[string]any) (*sidecar.ProviderProbeResult, error) {
	var res sidecar.ProviderProbeResult
	if err := h.call(ctx, "provider.probe", map[string]any{
		"provider_id": providerID,
		"credentials": creds,
	}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// EvaluateHook calls gateway.hook on the plugin.
func (h *Harness) EvaluateHook(ctx context.Context, stage sidecar.HookStage, req *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	var dec sidecar.HookDecision
	if err := h.call(ctx, "gateway.hook", map[string]any{
		"stage":   stage,
		"request": req,
		"meta":    meta,
	}, &dec); err != nil {
		return nil, err
	}
	return &dec, nil
}

// EvaluateEvent calls gateway.evaluate_event on the plugin.
func (h *Harness) EvaluateEvent(ctx context.Context, ev *sidecar.IREvent, meta map[string]any) (*sidecar.HookDecision, error) {
	var dec sidecar.HookDecision
	if err := h.call(ctx, "gateway.evaluate_event", map[string]any{
		"event": ev,
		"meta":  meta,
	}, &dec); err != nil {
		return nil, err
	}
	return &dec, nil
}

// HandleHTTP calls http.handle on the plugin.
func (h *Harness) HandleHTTP(ctx context.Context, req sidecar.HTTPRequest) (*sidecar.HTTPResponse, error) {
	var resp sidecar.HTTPResponse
	if err := h.call(ctx, "http.handle", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// RenderUIView calls ui.render_view on the plugin.
func (h *Harness) RenderUIView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	var resp sdui.UIResponse
	if err := h.call(ctx, "ui.render_view", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// HandleUIEvent calls ui.handle_event on the plugin.
func (h *Harness) HandleUIEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	var resp sdui.UIResponse
	if err := h.call(ctx, "ui.handle_event", ev, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetUIPatches calls ui.get_patches on the plugin.
func (h *Harness) GetUIPatches(ctx context.Context) ([]sdui.UIPatch, error) {
	var patches []sdui.UIPatch
	if err := h.call(ctx, "ui.get_patches", map[string]any{}, &patches); err != nil {
		return nil, err
	}
	return patches, nil
}

// RunCron calls cron.run on the plugin.
func (h *Harness) RunCron(ctx context.Context, taskName string) error {
	return h.call(ctx, "cron.run", map[string]any{"name": taskName}, nil)
}

// Logs returns all log lines recorded via HostClient.Log.
func (h *Harness) Logs() []string {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return append([]string(nil), h.logs...)
}

// UIDeltas returns all ui_delta notifications emitted by the plugin.
func (h *Harness) UIDeltas() []sdui.NodeDelta {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return append([]sdui.NodeDelta(nil), h.uiDeltas...)
}

// UserBalance returns the current in-memory balance for userID.
func (h *Harness) UserBalance(userID string) int64 {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.cfg.balances[userID]
}

func (h *Harness) writeMsg(msg sidecar.RPCMessage) error {
	msg.JSONRPC = "2.0"
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	h.wMu.Lock()
	defer h.wMu.Unlock()
	if _, err := h.bw.Write(b); err != nil {
		return err
	}
	if err := h.bw.WriteByte('\n'); err != nil {
		return err
	}
	return h.bw.Flush()
}

func (h *Harness) notify(method string, params any) error {
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		raw = b
	}
	return h.writeMsg(sidecar.RPCMessage{Method: method, Params: raw})
}

func (h *Harness) call(ctx context.Context, method string, params any, out any) error {
	idKey := fmt.Sprintf("h-%d", h.nextID.Add(1))
	idRaw, _ := json.Marshal(idKey)
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	ch := make(chan sidecar.RPCMessage, 1)
	h.pendMu.Lock()
	h.pending[idKey] = ch
	h.pendMu.Unlock()

	if err := h.writeMsg(sidecar.RPCMessage{ID: idRaw, Method: method, Params: rawParams}); err != nil {
		h.pendMu.Lock()
		delete(h.pending, idKey)
		h.pendMu.Unlock()
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.closed:
		return errors.New("plugintest: harness closed")
	case resp, ok := <-ch:
		if !ok {
			return errors.New("plugintest: harness closed")
		}
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 && !bytes.Equal(bytes.TrimSpace(resp.Result), []byte("null")) {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	}
}

func (h *Harness) readLoop() {
	br := bufio.NewReaderSize(h.plugToHostR, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var msg sidecar.RPCMessage
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			continue
		}
		hasID := len(bytes.TrimSpace(msg.ID)) > 0 && !bytes.Equal(bytes.TrimSpace(msg.ID), []byte("null"))
		switch {
		case hasID && msg.Method == "":
			var key string
			if err := json.Unmarshal(msg.ID, &key); err != nil {
				key = string(bytes.TrimSpace(msg.ID))
			}
			h.pendMu.Lock()
			ch := h.pending[key]
			delete(h.pending, key)
			h.pendMu.Unlock()
			if ch != nil {
				ch <- msg
			}

		case !hasID && msg.Method != "":
			h.handleNotification(msg.Method, msg.Params)

		case hasID && msg.Method != "":
			go h.handleReverse(msg)
		}
	}
}

func (h *Harness) handleNotification(method string, params json.RawMessage) {
	switch method {
	case "stream_event":
		var p struct {
			StreamID string          `json:"stream_id"`
			Event    sidecar.IREvent `json:"event"`
		}
		if err := json.Unmarshal(params, &p); err == nil && p.StreamID != "" {
			h.streamMu.RLock()
			ch := h.streams[p.StreamID]
			h.streamMu.RUnlock()
			if ch != nil {
				ch <- p.Event
			}
		}
	case "ui_delta":
		var d sdui.NodeDelta
		if err := json.Unmarshal(params, &d); err == nil {
			h.stateMu.Lock()
			h.uiDeltas = append(h.uiDeltas, d)
			h.stateMu.Unlock()
		}
	}
}

func (h *Harness) handleReverse(req sidecar.RPCMessage) {
	var (
		res    any
		rpcErr *sidecar.RPCError
	)

	switch req.Method {
	case "host.log":
		var p struct {
			Level   string `json:"level"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)
		h.stateMu.Lock()
		h.logs = append(h.logs, fmt.Sprintf("[%s] %s", p.Level, p.Message))
		h.stateMu.Unlock()
		res = map[string]any{"ok": true}

	case "host.config.get":
		var p struct {
			Key string `json:"key"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.Key == "" {
			res = h.cfg.configPlain
		} else if val, ok := h.cfg.configPlain[p.Key]; ok {
			res = map[string]any{"value": val}
		} else {
			rpcErr = &sidecar.RPCError{Code: sidecar.CodeNotFound, Message: "config key not found"}
		}

	case "host.kv.get":
		if !h.cfg.permissions["kv.storage"] {
			rpcErr = &sidecar.RPCError{Code: sidecar.CodePermissionDenied, Message: "permission kv.storage not granted"}
			break
		}
		var p struct {
			Collection string `json:"collection"`
			Key        string `json:"key"`
		}
		_ = json.Unmarshal(req.Params, &p)
		h.stateMu.Lock()
		ent, ok := h.kv[p.Collection+"|"+p.Key]
		h.stateMu.Unlock()
		if !ok || (ent.expires != nil && !ent.expires.After(time.Now().UTC())) {
			res = map[string]any{"found": false}
		} else {
			res = map[string]any{"value": ent.val, "version": ent.ver, "found": true}
		}

	case "host.kv.put":
		if !h.cfg.permissions["kv.storage"] {
			rpcErr = &sidecar.RPCError{Code: sidecar.CodePermissionDenied, Message: "permission kv.storage not granted"}
			break
		}
		var p struct {
			Collection      string `json:"collection"`
			Key             string `json:"key"`
			Value           []byte `json:"value"`
			ExpectedVersion *int64 `json:"expected_version,omitempty"`
			TTLSeconds      int64  `json:"ttl_seconds,omitempty"`
		}
		_ = json.Unmarshal(req.Params, &p)
		k := p.Collection + "|" + p.Key
		h.stateMu.Lock()
		cur, exists := h.kv[k]
		if p.ExpectedVersion != nil {
			if *p.ExpectedVersion == 0 && exists {
				h.stateMu.Unlock()
				rpcErr = &sidecar.RPCError{Code: sidecar.CodeBudgetOrConflict, Message: "version conflict"}
				break
			}
			if *p.ExpectedVersion > 0 && (!exists || cur.ver != *p.ExpectedVersion) {
				h.stateMu.Unlock()
				rpcErr = &sidecar.RPCError{Code: sidecar.CodeBudgetOrConflict, Message: "version conflict"}
				break
			}
		}
		nextVer := cur.ver + 1
		var exp *time.Time
		if p.TTLSeconds > 0 {
			t := time.Now().UTC().Add(time.Duration(p.TTLSeconds) * time.Second)
			exp = &t
		}
		h.kv[k] = kvEntry{val: append([]byte(nil), p.Value...), ver: nextVer, expires: exp}
		h.stateMu.Unlock()
		res = map[string]any{"version": nextVer}

	case "host.kv.delete":
		if !h.cfg.permissions["kv.storage"] {
			rpcErr = &sidecar.RPCError{Code: sidecar.CodePermissionDenied, Message: "permission kv.storage not granted"}
			break
		}
		var p struct {
			Collection string `json:"collection"`
			Key        string `json:"key"`
		}
		_ = json.Unmarshal(req.Params, &p)
		h.stateMu.Lock()
		delete(h.kv, p.Collection+"|"+p.Key)
		h.stateMu.Unlock()
		res = map[string]any{"ok": true}

	case "host.wallet.adjust":
		if !h.cfg.permissions["wallet.adjust"] {
			rpcErr = &sidecar.RPCError{Code: sidecar.CodePermissionDenied, Message: "permission wallet.adjust not granted"}
			break
		}
		var p sidecar.WalletAdjustRequest
		if err := json.Unmarshal(req.Params, &p); err != nil || p.IdempotencyKey == "" || p.UserID == "" || p.DeltaMicros == 0 {
			rpcErr = &sidecar.RPCError{Code: sidecar.CodeInvalidParams, Message: "invalid wallet adjust request"}
			break
		}
		h.stateMu.Lock()
		if prev, ok := h.ledger[p.IdempotencyKey]; ok {
			h.stateMu.Unlock()
			if prev.deltaMicros != p.DeltaMicros || prev.userID != p.UserID {
				rpcErr = &sidecar.RPCError{Code: sidecar.CodeBudgetOrConflict, Message: "idempotency key payload conflict"}
				break
			}
			out := prev.result
			out.Replayed = true
			res = out
			break
		}
		absDelta := p.DeltaMicros
		if absDelta < 0 {
			absDelta = -absDelta
		}
		if h.cfg.dailyWalletCap > 0 && h.dailyUsed+absDelta > h.cfg.dailyWalletCap {
			h.stateMu.Unlock()
			rpcErr = &sidecar.RPCError{Code: sidecar.CodeBudgetOrConflict, Message: "daily wallet cap exceeded"}
			break
		}
		h.dailyUsed += absDelta
		h.cfg.balances[p.UserID] += p.DeltaMicros
		out := sidecar.WalletAdjustResult{
			LedgerID:         "ldg-" + p.IdempotencyKey,
			NewBalanceMicros: h.cfg.balances[p.UserID],
			Replayed:         false,
		}
		h.ledger[p.IdempotencyKey] = ledgerRec{deltaMicros: p.DeltaMicros, userID: p.UserID, result: out}
		h.stateMu.Unlock()
		res = out

	case "host.backup_export":
		if !h.cfg.permissions["backup.sync"] {
			rpcErr = &sidecar.RPCError{Code: sidecar.CodePermissionDenied, Message: "permission backup.sync not granted"}
			break
		}
		if h.cfg.exportBackup != nil {
			payload, err := h.cfg.exportBackup(context.Background())
			if err != nil {
				rpcErr = &sidecar.RPCError{Code: sidecar.CodeInternalError, Message: err.Error()}
				break
			}
			res = map[string]any{"payload": payload}
			break
		}
		h.stateMu.Lock()
		payload := append([]byte(nil), h.backupData...)
		h.stateMu.Unlock()
		res = map[string]any{"payload": payload}

	case "host.backup_restore":
		if !h.cfg.permissions["backup.sync"] {
			rpcErr = &sidecar.RPCError{Code: sidecar.CodePermissionDenied, Message: "permission backup.sync not granted"}
			break
		}
		var p struct {
			Payload []byte `json:"payload"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || len(p.Payload) == 0 {
			rpcErr = &sidecar.RPCError{Code: sidecar.CodeInvalidParams, Message: "payload is required"}
			break
		}
		if h.cfg.restoreBackup != nil {
			if err := h.cfg.restoreBackup(context.Background(), append([]byte(nil), p.Payload...)); err != nil {
				rpcErr = &sidecar.RPCError{Code: sidecar.CodeInternalError, Message: err.Error()}
				break
			}
			res = map[string]any{"ok": true}
			break
		}
		h.stateMu.Lock()
		h.backupData = append([]byte(nil), p.Payload...)
		h.stateMu.Unlock()
		res = map[string]any{"ok": true}

	case "host.proxies.list":
		if !h.cfg.permissions["net.http_outbound"] {
			rpcErr = &sidecar.RPCError{Code: sidecar.CodePermissionDenied, Message: "permission net.http_outbound not granted"}
			break
		}
		list := append([]sidecar.ProxyDescriptor(nil), h.cfg.proxies...)
		res = map[string]any{"proxies": list}

	default:
		rpcErr = &sidecar.RPCError{Code: sidecar.CodeMethodNotFound, Message: "unknown host method"}
	}

	reply := sidecar.RPCMessage{JSONRPC: "2.0", ID: req.ID}
	if rpcErr != nil {
		reply.Error = rpcErr
	} else {
		b, _ := json.Marshal(res)
		reply.Result = b
	}
	_ = h.writeMsg(reply)
}
