package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical plugin identifier declared in manifest.json.
	PluginID = "mytoken-provider-agy-cli"

	PlatformAgyCLI         = "agy_cli"
	PlatformAntigravityCLI = "antigravity_cli"

	kvCollectionStatus = "agy_cli_status"

	defaultAgyBin        = "agy"
	defaultEffort        = ""
	defaultExecutionMode = "plan"
	defaultTurnTimeout   = 180 * time.Second
	defaultProbeTimeout  = 15 * time.Second
	maxIdlePerKey        = 1
	maxTotalIdleWorkers  = 4
	maxNDJSONLineBytes   = 8 << 20
	maxStderrBytes       = 16 << 10
)

var allowedEfforts = map[string]bool{
	"low":    true,
	"medium": true,
	"high":   true,
	"xhigh":  true,
	"max":    true,
}

// CLIStatusSnapshot caches live probe & runtime telemetry per provider for Meso SDUI views.
type CLIStatusSnapshot struct {
	ProviderID    string    `json:"provider_id"`
	BinaryPath    string    `json:"binary_path"`
	ExecutionMode string    `json:"execution_mode"`
	SandboxOn     bool      `json:"sandbox_on"`
	Healthy       bool      `json:"healthy"`
	AuthRequired  bool      `json:"auth_required,omitempty"`
	LatencyMs     int       `json:"latency_ms"`
	Models        []string  `json:"models,omitempty"`
	PoolHits       int64            `json:"pool_hits"`
	PoolMisses     int64            `json:"pool_misses"`
	TotalTurns     int64            `json:"total_turns"`
	QuotaBuckets   []AgyQuotaBucket `json:"quota_buckets,omitempty"`
	QuotaUpdatedAt time.Time        `json:"quota_updated_at,omitempty"`
	LastError      string           `json:"last_error,omitempty"`
	UpdatedAt      time.Time        `json:"updated_at"`
}

type pluginConfig struct {
	AgyBin        string
	DefaultModel  string
	DefaultEffort string
	ExecutionMode string
	EnableSandbox bool
	UseWarmPool   bool
	TurnTimeout   time.Duration
}

type invocationOptions struct {
	Bin           string
	HomeDir       string
	Model         string
	Effort        string
	ExecutionMode string
	EnableSandbox bool
	UseWarmPool   bool
	TurnTimeout   time.Duration
	JSONSchema    string
}

type workerKey struct {
	Bin           string
	HomeDir       string
	Model         string
	Effort        string
	ExecutionMode string
	EnableSandbox bool
}

type warmWorker struct {
	key       workerKey
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	scanner   *bufio.Scanner
	stderrBuf *cappedBuffer
	initDone  bool
	initConv  string
	initModel string
	exited    chan struct{}
	closeOnce sync.Once
}

func (w *warmWorker) isAlive() bool {
	select {
	case <-w.exited:
		return false
	default:
		return true
	}
}

func (w *warmWorker) closeGraceful() {
	w.closeOnce.Do(func() {
		if w.stdin != nil {
			_ = w.stdin.Close()
		}
		select {
		case <-w.exited:
		case <-time.After(2 * time.Second):
			if w.cmd != nil && w.cmd.Process != nil {
				_ = w.cmd.Process.Kill()
			}
			<-w.exited
		}
	})
}

func (w *warmWorker) killNow() {
	w.closeOnce.Do(func() {
		if w.stdin != nil {
			_ = w.stdin.Close()
		}
		if w.cmd != nil && w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
		<-w.exited
	})
}

type cappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rem := c.max - c.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = c.buf.Write(p[:rem])
		} else {
			_, _ = c.buf.Write(p)
		}
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.TrimSpace(c.buf.String())
}

// Plugin implements myToken's Sidecar ProviderAdapter and UIHandler backed by the official Antigravity CLI (agy).
type Plugin struct {
	nowFn        func() time.Time
	probeTimeout time.Duration

	mu         sync.Mutex
	closed     bool
	sandboxDir string
	cfg        pluginConfig
	statuses   map[string]CLIStatusSnapshot
	probeCreds map[string]map[string]any
	lastProvID string
	idlePool   map[workerKey][]*warmWorker
	totalIdle  int
	poolHits   int64
	poolMisses int64
	totalTurns int64
	warmWG     sync.WaitGroup
}

// NewPlugin initializes the Antigravity CLI sidecar plugin with safe read-only defaults.
func NewPlugin() *Plugin {
	return &Plugin{
		nowFn:        func() time.Time { return time.Now().UTC() },
		probeTimeout: defaultProbeTimeout,
		cfg: pluginConfig{
			AgyBin:        defaultAgyBin,
			DefaultEffort: defaultEffort,
			ExecutionMode: defaultExecutionMode,
			EnableSandbox: true,
			UseWarmPool:   true,
			TurnTimeout:   defaultTurnTimeout,
		},
		statuses:   make(map[string]CLIStatusSnapshot),
		probeCreds: make(map[string]map[string]any),
		idlePool:   make(map[workerKey][]*warmWorker),
	}
}

// Close terminates all idle pre-warmed agy worker processes and removes the temporary sandbox directory.
func (p *Plugin) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	workers := p.drainAllLocked()
	dir := p.sandboxDir
	p.sandboxDir = ""
	p.mu.Unlock()

	for _, w := range workers {
		w.killNow()
	}
	p.warmWG.Wait()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// Handler wires ProviderAdapter, UIHandler, and lifecycle hooks into sidecar.ServeStdio.
func (p *Plugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Provider: p,
		UI:       p,
		OnInit:   p.onInit,
		OnHealth: func(_ context.Context) error { return nil },
	}
}

func (p *Plugin) onInit(ctx context.Context, host *sidecar.HostClient, config map[string]any) error {
	p.mu.Lock()
	if bin := strings.TrimSpace(anyString(config["agy_bin"])); bin != "" {
		p.cfg.AgyBin = bin
	}
	if m := strings.TrimSpace(anyString(config["default_model"])); m != "" {
		p.cfg.DefaultModel = m
	}
	if eff := normalizeEffort(anyString(config["default_effort"])); eff != "" {
		p.cfg.DefaultEffort = eff
	}
	if mode := normalizeMode(anyString(config["execution_mode"])); mode != "" {
		p.cfg.ExecutionMode = mode
	}
	if b, ok := asBool(config["enable_sandbox"]); ok {
		p.cfg.EnableSandbox = b
	}
	if b, ok := asBool(config["use_warm_pool"]); ok {
		p.cfg.UseWarmPool = b
	}
	if sec, ok := asInt(config["turn_timeout_seconds"]); ok && sec >= 10 && sec <= 1800 {
		p.cfg.TurnTimeout = time.Duration(sec) * time.Second
	}
	p.mu.Unlock()

	if host != nil {
		if raw, _, found, err := host.KVGet(ctx, kvCollectionStatus, "latest"); err == nil && found {
			var snap CLIStatusSnapshot
			if err := json.Unmarshal(raw, &snap); err == nil && snap.ProviderID != "" {
				p.mu.Lock()
				p.statuses[snap.ProviderID] = snap
				p.lastProvID = snap.ProviderID
				p.mu.Unlock()
			}
		}
	}
	return nil
}

func (p *Plugin) ensureSandboxDir() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sandboxDir != "" {
		if info, err := os.Stat(p.sandboxDir); err == nil && info.IsDir() {
			return p.sandboxDir, nil
		}
	}
	dir, err := os.MkdirTemp("", "mytoken-agy-sandbox-*")
	if err != nil {
		return "", fmt.Errorf("provider-agy-cli: create isolated sandbox dir: %w", err)
	}
	p.sandboxDir = dir
	return dir, nil
}

func (p *Plugin) resolveOptions(req sidecar.ProviderInvokeRequest) invocationOptions {
	p.mu.Lock()
	cfg := p.cfg
	p.mu.Unlock()

	opts := invocationOptions{
		Bin:           cfg.AgyBin,
		Model:         strings.TrimSpace(req.Request.Model),
		Effort:        cfg.DefaultEffort,
		ExecutionMode: cfg.ExecutionMode,
		EnableSandbox: cfg.EnableSandbox,
		UseWarmPool:   cfg.UseWarmPool,
		TurnTimeout:   cfg.TurnTimeout,
	}

	if v := strings.TrimSpace(stringVal(req.Credentials, "agy_bin")); v != "" {
		opts.Bin = v
	}
	if v := strings.TrimSpace(stringVal(req.Credentials, "home_dir")); v != "" {
		opts.HomeDir = v
	}
	if v := strings.TrimSpace(stringVal(req.Credentials, "default_model")); v != "" && opts.Model == "" {
		opts.Model = v
	}
	if opts.Model == "" {
		opts.Model = cfg.DefaultModel
	}
	if v := normalizeEffort(stringVal(req.Credentials, "default_effort")); v != "" {
		opts.Effort = v
	}
	if v := normalizeMode(stringVal(req.Credentials, "execution_mode")); v != "" {
		opts.ExecutionMode = v
	}
	if b, ok := asBool(req.Credentials["enable_sandbox"]); ok {
		opts.EnableSandbox = b
	}
	if b, ok := asBool(req.Credentials["use_warm_pool"]); ok {
		opts.UseWarmPool = b
	}

	// Extract reasoning effort from IR Request if explicitly requested by client.
	explicitEffort := false
	if eff := extractEffortFromIR(req.Request.Reasoning); eff != "" {
		opts.Effort = eff
		explicitEffort = true
	}

	// Optional explicit header overrides from myToken HeaderOverrides.
	if v := strings.TrimSpace(headerFold(req.Headers, "X-Agy-Model")); v != "" {
		opts.Model = v
	}
	if v := normalizeEffort(headerFold(req.Headers, "X-Agy-Effort")); v != "" {
		opts.Effort = v
		explicitEffort = true
	}
	if v := normalizeMode(headerFold(req.Headers, "X-Agy-Mode")); v != "" {
		opts.ExecutionMode = v
	}
	if v := strings.TrimSpace(headerFold(req.Headers, "X-Agy-Home")); v != "" {
		opts.HomeDir = v
	}

	// Antigravity CLI rejects --effort when --model already encodes an effort suffix
	// (e.g. "claude-opus-5-5-high" conflicts with "--effort=medium"). Omit default/redundant
	// --effort whenever the model slug already specifies its effort tier.
	if suffix := modelEffortSuffix(opts.Model); suffix != "" {
		if !explicitEffort || opts.Effort == suffix {
			opts.Effort = ""
		}
	}

	// Optional OpenAI-style structured JSON schema extraction.
	opts.JSONSchema = extractJSONSchemaFromIR(req.Request.Extra)

	if opts.Bin == "" {
		opts.Bin = defaultAgyBin
	}
	if opts.TurnTimeout <= 0 {
		opts.TurnTimeout = defaultTurnTimeout
	}
	return opts
}

// InvokeStream bridges a myToken canonical IRRequest into the official Antigravity CLI
// headless stream-json protocol and streams real-time IREvent frames back to the gateway.
func (p *Plugin) InvokeStream(ctx context.Context, req sidecar.ProviderInvokeRequest, stream *sidecar.StreamEmitter) error {
	host := sidecar.HostFromContext(ctx)
	opts := p.resolveOptions(req)

	binPath, err := resolveAgyBinPath(opts.Bin)
	if err != nil {
		errMsg := fmt.Sprintf("provider-agy-cli: binary %q not found on PATH: %v", opts.Bin, err)
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: "agy_cli_not_found",
			ErrorMsg:  errMsg,
			Terminal:  true,
		})
		return errors.New(errMsg)
	}
	opts.Bin = binPath

	prompt := formatIRPrompt(req.Request)
	if strings.TrimSpace(prompt) == "" {
		errMsg := "provider-agy-cli: empty prompt after formatting IR messages"
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: "invalid_request",
			ErrorMsg:  errMsg,
			Terminal:  true,
		})
		return errors.New(errMsg)
	}

	turnCtx, cancel := context.WithTimeout(ctx, opts.TurnTimeout)
	defer cancel()

	// Use pre-warmed stream-json worker when enabled and no per-request --json-schema is needed.
	// Note: Each warm worker handles exactly ONE request and is then closed to guarantee
	// zero cross-request context leakage across stateless HTTP API callers.
	if opts.UseWarmPool && opts.JSONSchema == "" {
		key := workerKey{
			Bin:           opts.Bin,
			HomeDir:       opts.HomeDir,
			Model:         opts.Model,
			Effort:        opts.Effort,
			ExecutionMode: opts.ExecutionMode,
			EnableSandbox: opts.EnableSandbox,
		}
		if w := p.popWarmWorker(key); w != nil {
			p.recordTurn(req.ProviderID, true)
			defer p.scheduleWarmRefill(key)
			if host != nil {
				_ = host.Log(ctx, "info", fmt.Sprintf("invoke warm-pool provider=%s model=%s effort=%s", req.ProviderID, opts.Model, opts.Effort))
			}
			return p.runWarmTurn(turnCtx, w, prompt, opts.Model, stream)
		}
		// Pool miss: execute via one-shot stream-json and asynchronously pre-warm a worker for the next turn.
		p.recordTurn(req.ProviderID, false)
		defer p.scheduleWarmRefill(key)
	} else {
		p.recordTurn(req.ProviderID, false)
	}

	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("invoke oneshot provider=%s model=%s effort=%s", req.ProviderID, opts.Model, opts.Effort))
	}
	return p.runOneShot(turnCtx, opts, prompt, stream)
}

func (p *Plugin) runOneShot(ctx context.Context, opts invocationOptions, prompt string, stream *sidecar.StreamEmitter) error {
	sandboxDir, err := p.ensureSandboxDir()
	if err != nil {
		_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventError, ErrorCode: "sandbox_error", ErrorMsg: err.Error(), Terminal: true})
		return err
	}

	args := buildCLIArgs(opts, false, prompt)
	cmd := exec.CommandContext(ctx, opts.Bin, args...)
	cmd.Dir = sandboxDir
	cmd.Env = buildChildEnv(opts.HomeDir)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("provider-agy-cli: stdout pipe: %w", err)
	}
	stderrBuf := &cappedBuffer{max: maxStderrBytes}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		errMsg := fmt.Sprintf("provider-agy-cli: start agy: %v", err)
		_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventError, ErrorCode: "agy_start_failed", ErrorMsg: errMsg, Terminal: true})
		return errors.New(errMsg)
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), maxNDJSONLineBytes)

	streamErr := consumeAgyNDJSON(scanner, opts.Model, "", "", stream)
	waitErr := cmd.Wait()

	if streamErr != nil {
		return streamErr
	}
	if waitErr != nil {
		errText := classifyCLIError(stderrBuf.String(), waitErr)
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: errorCodeForCLI(errText),
			ErrorMsg:  errText,
			Terminal:  true,
		})
		return errors.New(errText)
	}
	return nil
}

func (p *Plugin) runWarmTurn(ctx context.Context, w *warmWorker, prompt, fallbackModel string, stream *sidecar.StreamEmitter) error {
	done := make(chan struct{})
	defer close(done)

	go func() {
		select {
		case <-ctx.Done():
			w.killNow()
		case <-done:
		}
	}()

	msgPayload, err := json.Marshal(map[string]any{
		"event": "user",
		"message": map[string]any{
			"content": prompt,
		},
	})
	if err != nil {
		w.killNow()
		return err
	}
	if _, err := w.stdin.Write(append(msgPayload, '\n')); err != nil {
		w.killNow()
		errMsg := fmt.Sprintf("provider-agy-cli: write prompt to warm worker: %v", err)
		_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventError, ErrorCode: "agy_worker_write_failed", ErrorMsg: errMsg, Terminal: true})
		return errors.New(errMsg)
	}
	// Close stdin immediately after writing the single turn so agy exits cleanly once result is emitted.
	_ = w.stdin.Close()

	streamErr := consumeAgyNDJSON(w.scanner, fallbackModel, w.initConv, w.initModel, stream)
	w.closeGraceful()

	if streamErr != nil {
		return streamErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (p *Plugin) spawnWarmWorker(key workerKey) (*warmWorker, error) {
	sandboxDir, err := p.ensureSandboxDir()
	if err != nil {
		return nil, err
	}

	opts := invocationOptions{
		Bin:           key.Bin,
		HomeDir:       key.HomeDir,
		Model:         key.Model,
		Effort:        key.Effort,
		ExecutionMode: key.ExecutionMode,
		EnableSandbox: key.EnableSandbox,
	}
	args := buildCLIArgs(opts, true, "")
	cmd := exec.Command(key.Bin, args...)
	cmd.Dir = sandboxDir
	cmd.Env = buildChildEnv(key.HomeDir)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	stderrBuf := &cappedBuffer{max: maxStderrBytes}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), maxNDJSONLineBytes)

	w := &warmWorker{
		key:       key,
		cmd:       cmd,
		stdin:     stdin,
		stdout:    stdout,
		scanner:   scanner,
		stderrBuf: stderrBuf,
		exited:    make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(w.exited)
	}()

	return w, nil
}

func (p *Plugin) popWarmWorker(key workerKey) *warmWorker {
	p.mu.Lock()
	defer p.mu.Unlock()
	list := p.idlePool[key]
	for len(list) > 0 {
		w := list[0]
		list = list[1:]
		p.totalIdle--
		if w.isAlive() {
			if len(list) == 0 {
				delete(p.idlePool, key)
			} else {
				p.idlePool[key] = list
			}
			return w
		}
	}
	delete(p.idlePool, key)
	return nil
}

func (p *Plugin) scheduleWarmRefill(key workerKey) {
	p.mu.Lock()
	if p.closed || !p.cfg.UseWarmPool {
		p.mu.Unlock()
		return
	}
	if len(p.idlePool[key]) >= maxIdlePerKey || p.totalIdle >= maxTotalIdleWorkers {
		p.mu.Unlock()
		return
	}
	p.warmWG.Add(1)
	p.mu.Unlock()

	go func() {
		defer p.warmWG.Done()
		w, err := p.spawnWarmWorker(key)
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.closed || len(p.idlePool[key]) >= maxIdlePerKey || p.totalIdle >= maxTotalIdleWorkers || !w.isAlive() {
			p.mu.Unlock()
			w.killNow()
			return
		}
		p.idlePool[key] = append(p.idlePool[key], w)
		p.totalIdle++
		p.mu.Unlock()
	}()
}

func (p *Plugin) drainAllLocked() []*warmWorker {
	var all []*warmWorker
	for k, list := range p.idlePool {
		all = append(all, list...)
		delete(p.idlePool, k)
	}
	p.totalIdle = 0
	return all
}

func (p *Plugin) drainPool() int {
	p.mu.Lock()
	workers := p.drainAllLocked()
	p.mu.Unlock()
	for _, w := range workers {
		w.killNow()
	}
	return len(workers)
}

func (p *Plugin) recordTurn(providerID string, hit bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.totalTurns++
	if hit {
		p.poolHits++
	} else {
		p.poolMisses++
	}
	if providerID != "" {
		p.lastProvID = providerID
		snap := p.statuses[providerID]
		snap.ProviderID = providerID
		snap.PoolHits = p.poolHits
		snap.PoolMisses = p.poolMisses
		snap.TotalTurns = p.totalTurns
		p.statuses[providerID] = snap
	}
}

// Probe locates the agy CLI binary, executes `agy models` to verify authentication and
// discover all models available to the current account tier, and caches status in KV.
func (p *Plugin) Probe(ctx context.Context, providerID string, creds map[string]any) (*sidecar.ProviderProbeResult, error) {
	if providerID == "" {
		p.mu.Lock()
		providerID = p.lastProvID
		p.mu.Unlock()
	}
	if providerID == "" {
		providerID = "agy-cli-default"
	}

	p.mu.Lock()
	cfg := p.cfg
	p.probeCreds[providerID] = cloneMap(creds)
	p.lastProvID = providerID
	hits, misses, turns := p.poolHits, p.poolMisses, p.totalTurns
	p.mu.Unlock()

	bin := nonEmpty(stringVal(creds, "agy_bin"), cfg.AgyBin, defaultAgyBin)
	homeDir := strings.TrimSpace(stringVal(creds, "home_dir"))
	mode := nonEmpty(normalizeMode(stringVal(creds, "execution_mode")), cfg.ExecutionMode, defaultExecutionMode)
	sandboxOn := cfg.EnableSandbox
	if b, ok := asBool(creds["enable_sandbox"]); ok {
		sandboxOn = b
	}

	host := sidecar.HostFromContext(ctx)
	start := time.Now()

	resolvedBin, err := resolveAgyBinPath(bin)
	if err != nil {
		latencyMs := maxInt(1, int(time.Since(start).Milliseconds()))
		errText := fmt.Sprintf("未找到 agy CLI (%s)：请确认已安装 Antigravity CLI 并在 PATH 中", bin)
		snap := CLIStatusSnapshot{
			ProviderID:    providerID,
			BinaryPath:    bin,
			ExecutionMode: mode,
			SandboxOn:     sandboxOn,
			Healthy:       false,
			LatencyMs:     latencyMs,
			PoolHits:      hits,
			PoolMisses:    misses,
			TotalTurns:    turns,
			LastError:     errText,
			UpdatedAt:     p.nowFn(),
		}
		p.saveStatus(ctx, host, snap)
		return &sidecar.ProviderProbeResult{
			Healthy:   false,
			LatencyMs: latencyMs,
			Error:     errText,
		}, nil
	}

	sandboxDir, err := p.ensureSandboxDir()
	if err != nil {
		return nil, err
	}

	probeCtx, cancel := context.WithTimeout(ctx, p.probeTimeout)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, resolvedBin, "models")
	cmd.Dir = sandboxDir
	cmd.Env = buildChildEnv(homeDir)

	var stdoutBuf bytes.Buffer
	stderrBuf := &cappedBuffer{max: maxStderrBytes}
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = stderrBuf

	runErr := cmd.Run()
	latencyMs := maxInt(1, int(time.Since(start).Milliseconds()))
	stderrStr := stderrBuf.String()

	if runErr != nil {
		errText := classifyCLIError(stderrStr, runErr)
		authReq := isAuthErrorText(errText)
		snap := CLIStatusSnapshot{
			ProviderID:    providerID,
			BinaryPath:    resolvedBin,
			ExecutionMode: mode,
			SandboxOn:     sandboxOn,
			Healthy:       false,
			AuthRequired:  authReq,
			LatencyMs:     latencyMs,
			PoolHits:      hits,
			PoolMisses:    misses,
			TotalTurns:    turns,
			LastError:     errText,
			UpdatedAt:     p.nowFn(),
		}
		p.saveStatus(ctx, host, snap)
		return &sidecar.ProviderProbeResult{
			Healthy:   false,
			LatencyMs: latencyMs,
			Error:     errText,
		}, nil
	}

	models := parseAgyModelsOutput(stdoutBuf.String())
	if len(models) == 0 && cfg.DefaultModel != "" {
		models = []string{cfg.DefaultModel}
	}

	now := p.nowFn()
	quotaBuckets := probeAgyUsageBestEffort(ctx, resolvedBin, sandboxDir, homeDir, now)
	var quotaUpdatedAt time.Time
	if len(quotaBuckets) > 0 {
		quotaUpdatedAt = now
	}

	snap := CLIStatusSnapshot{
		ProviderID:     providerID,
		BinaryPath:     resolvedBin,
		ExecutionMode:  mode,
		SandboxOn:      sandboxOn,
		Healthy:        true,
		LatencyMs:      latencyMs,
		Models:         models,
		PoolHits:       hits,
		PoolMisses:     misses,
		TotalTurns:     turns,
		QuotaBuckets:   quotaBuckets,
		QuotaUpdatedAt: quotaUpdatedAt,
		UpdatedAt:      now,
	}
	p.saveStatus(ctx, host, snap)

	balanceText := formatQuotaBalanceSummary(quotaBuckets)
	return &sidecar.ProviderProbeResult{
		Healthy:     true,
		LatencyMs:   latencyMs,
		BalanceText: balanceText,
		Models:      models,
		Extra: map[string]any{
			"binary_path":    resolvedBin,
			"execution_mode": mode,
			"sandbox_on":     sandboxOn,
			"pool_hits":      hits,
			"pool_misses":    misses,
			"quota_buckets":  quotaBuckets,
		},
	}, nil
}

// RenderView renders Meso SDUI pills and detail inspector tabs for Antigravity CLI providers.
func (p *Plugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	provID := nonEmpty(req.ContextID, p.defaultProvID())
	snap := p.statusFor(ctx, provID)

	switch req.SlotID {
	case sdui.SlotProvidersRowBadges:
		row := buildRowBadges(snap)
		return sdui.Response(&row), nil
	default:
		card := buildDetailTab(snap, p.nowFn())
		return sdui.Response(&card), nil
	}
}

// HandleEvent processes SDUI refresh and warm-pool recycling actions.
func (p *Plugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	provID := nonEmpty(ev.ContextID, p.defaultProvID())
	switch ev.ActionID {
	case "probe_agy_cli":
		p.mu.Lock()
		creds := cloneMap(p.probeCreds[provID])
		p.mu.Unlock()
		res, err := p.Probe(ctx, provID, creds)
		snap := p.statusFor(ctx, provID)
		card := buildDetailTab(snap, p.nowFn())
		if err != nil {
			return sdui.Response(&card).WithToast("探活失败: "+err.Error(), sdui.ToneDanger), nil
		}
		if !res.Healthy {
			return sdui.Response(&card).WithToast(nonEmpty(res.Error, "agy CLI 未就绪"), sdui.ToneWarning), nil
		}
		return sdui.Response(&card).
			WithToast(fmt.Sprintf("已探测到 %d 个 Antigravity 模型 (%s)", len(res.Models), sdui.FormatDurationIntMs(int64(res.LatencyMs))), sdui.ToneSuccess).
			WithRefresh("providers"), nil

	case "drain_agy_pool":
		n := p.drainPool()
		snap := p.statusFor(ctx, provID)
		card := buildDetailTab(snap, p.nowFn())
		return sdui.Response(&card).
			WithToast(fmt.Sprintf("已回收 %d 个预热 agy 进程", n), sdui.ToneSuccess), nil

	case "refresh_agy_quota":
		p.mu.Lock()
		creds := cloneMap(p.probeCreds[provID])
		cfg := p.cfg
		p.mu.Unlock()
		bin := nonEmpty(stringVal(creds, "agy_bin"), cfg.AgyBin, defaultAgyBin)
		homeDir := strings.TrimSpace(stringVal(creds, "home_dir"))
		snap := p.statusFor(ctx, provID)
		if resolved, err := resolveAgyBinPath(bin); err == nil {
			if sandboxDir, sErr := p.ensureSandboxDir(); sErr == nil {
				now := p.nowFn()
				if bs := probeAgyUsageBestEffort(ctx, resolved, sandboxDir, homeDir, now); len(bs) > 0 {
					snap.QuotaBuckets = bs
					snap.QuotaUpdatedAt = now
					p.saveStatus(ctx, sidecar.HostFromContext(ctx), snap)
					card := buildDetailTab(snap, now)
					return sdui.Response(&card).
						WithToast(fmt.Sprintf("已同步 %d 个官方配额桶", len(bs)), sdui.ToneSuccess).
						WithRefresh("providers"), nil
				}
			}
		}
		card := buildDetailTab(snap, p.nowFn())
		return sdui.Response(&card).WithToast("未获取到 agy /usage 配额数据（请确认本机 agy CLI 已登录）", sdui.ToneWarning), nil

	default:
		snap := p.statusFor(ctx, provID)
		card := buildDetailTab(snap, p.nowFn())
		return sdui.Response(&card).WithToast("未知操作: "+ev.ActionID, sdui.ToneWarning), nil
	}
}

// GetPatches declares no table mutation patches (this plugin contributes pure badges and detail tabs).
func (p *Plugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return nil, nil
}

func (p *Plugin) defaultProvID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastProvID != "" {
		return p.lastProvID
	}
	return "agy-cli-default"
}

func (p *Plugin) statusFor(ctx context.Context, providerID string) CLIStatusSnapshot {
	p.mu.Lock()
	snap, ok := p.statuses[providerID]
	cfg := p.cfg
	hits, misses, turns := p.poolHits, p.poolMisses, p.totalTurns
	p.mu.Unlock()

	if !ok {
		if host := sidecar.HostFromContext(ctx); host != nil {
			for _, key := range []string{providerID, "latest"} {
				if key == "latest" && providerID != p.defaultProvID() {
					continue
				}
				if raw, _, found, err := host.KVGet(ctx, kvCollectionStatus, key); err == nil && found {
					if json.Unmarshal(raw, &snap) == nil {
						ok = true
						break
					}
				}
			}
		}
	}
	if !ok {
		snap = CLIStatusSnapshot{
			ProviderID:    providerID,
			BinaryPath:    cfg.AgyBin,
			ExecutionMode: cfg.ExecutionMode,
			SandboxOn:     cfg.EnableSandbox,
		}
	}
	snap.PoolHits = hits
	snap.PoolMisses = misses
	snap.TotalTurns = turns
	return snap
}

func (p *Plugin) saveStatus(ctx context.Context, host *sidecar.HostClient, snap CLIStatusSnapshot) {
	p.mu.Lock()
	p.statuses[snap.ProviderID] = snap
	p.lastProvID = snap.ProviderID
	p.mu.Unlock()

	if host != nil {
		if raw, err := json.Marshal(snap); err == nil {
			_, _ = host.KVPut(ctx, kvCollectionStatus, snap.ProviderID, raw, nil, 7*24*time.Hour)
			_, _ = host.KVPut(ctx, kvCollectionStatus, "latest", raw, nil, 7*24*time.Hour)
		}
	}
}

func buildRowBadges(snap CLIStatusSnapshot) sdui.UINode {
	if snap.UpdatedAt.IsZero() {
		return sdui.Row(
			sdui.StatusPill("agy 待探测", sdui.ToneNeutral).WithID("agy-cli-pill"),
		).WithID("agy-cli-row-badges").WithProp("gap", 6)
	}
	if !snap.Healthy {
		lbl := "agy 异常"
		if snap.AuthRequired {
			lbl = "agy 需登录"
		}
		return sdui.Row(
			sdui.StatusPill(lbl, sdui.ToneWarning).WithID("agy-cli-pill"),
		).WithID("agy-cli-row-badges").WithProp("gap", 6)
	}
	nodes := []sdui.UINode{
		sdui.StatusPill(fmt.Sprintf("agy · %d 模型", len(snap.Models)), sdui.ToneSuccess).WithID("agy-cli-pill"),
		sdui.Badge(sdui.FormatDurationIntMs(int64(snap.LatencyMs)), sdui.ToneNeutral).WithID("agy-cli-lat"),
	}
	if tight, ok := tightestQuotaBucket(snap.QuotaBuckets); ok {
		qTone := sdui.ToneSuccess
		if tight.UsedPct >= 90 {
			qTone = sdui.ToneDanger
		} else if tight.UsedPct >= 80 {
			qTone = sdui.ToneWarning
		}
		winLbl := "周"
		if tight.Window == "5h" {
			winLbl = "5h"
		}
		nodes = append(nodes, sdui.StatusPill(fmt.Sprintf("%s %s %.0f%%", tight.PoolLabel, winLbl, tight.UsedPct), qTone).WithID("agy-cli-quota-pill"))
	}
	return sdui.Row(nodes...).WithID("agy-cli-row-badges").WithProp("gap", 6)
}

func buildDetailTab(snap CLIStatusSnapshot, now time.Time) sdui.UINode {
	sandboxLabel := "关闭"
	if snap.SandboxOn {
		sandboxLabel = "已启用 (--sandbox + 空工作区)"
	}
	modelSummary := "未探测"
	if len(snap.Models) > 0 {
		preview := snap.Models
		if len(preview) > 6 {
			preview = preview[:6]
		}
		modelSummary = fmt.Sprintf("%d 个 (%s)", len(snap.Models), strings.Join(preview, ", "))
	}

	children := []sdui.UINode{
		sdui.Badge("由插件 mytoken-provider-agy-cli 经官方 agy stream-json + /usage 驱动", sdui.ToneNeutral).WithID("agy-caption"),
		sdui.KeyValueRow("CLI 路径", nonEmpty(snap.BinaryPath, defaultAgyBin)).WithID("agy-kv-bin"),
		sdui.KeyValueRow("安全模式", fmt.Sprintf("--mode %s · %s", nonEmpty(snap.ExecutionMode, defaultExecutionMode), sandboxLabel)).WithID("agy-kv-sandbox"),
		sdui.KeyValueRow("可用模型", modelSummary).WithID("agy-kv-models"),
		sdui.KeyValueRow("进程池复用", fmt.Sprintf("命中 %d / 冷启 %d（累计 %d 轮）", snap.PoolHits, snap.PoolMisses, snap.TotalTurns)).WithID("agy-kv-pool"),
	}
	if len(snap.QuotaBuckets) > 0 {
		children = append(children, sdui.Divider())
		for i, b := range snap.QuotaBuckets {
			winLbl := "周限"
			if b.Window == "5h" {
				winLbl = "5h"
			}
			pacePct := bucketPacePct(b, now)
			detail := fmt.Sprintf("· 剩余 %.1f%%", b.RemainingPct)
			right := fmt.Sprintf("%s · 已用 %.1f%%", formatBucketCountdown(b, now), b.UsedPct)
			bar := sdui.QuotaProgress(fmt.Sprintf("%s (%s)", winLbl, b.PoolLabel), detail, right, b.UsedPct, 0).
				WithID(fmt.Sprintf("agy-qbar-%d", i))
			if pacePct > 0 && pacePct < 100 {
				bar = bar.WithProp("pace_pct", pacePct)
			}
			if i == len(snap.QuotaBuckets)-1 {
				bar = bar.WithProp("show_legend", true)
			}
			children = append(children, bar)
		}
	}
	if snap.LastError != "" {
		children = append(children, sdui.KeyValueRow("最近诊断", snap.LastError).WithID("agy-kv-err"))
	}
	children = append(children, sdui.Row(
		sdui.Button("重新探测模型与额度", "probe_agy_cli", sdui.ToneAccent).WithID("agy-btn-probe"),
		sdui.Button("仅刷新额度", "refresh_agy_quota", sdui.ToneNeutral).WithID("agy-btn-quota"),
		sdui.Button("回收预热进程", "drain_agy_pool", sdui.ToneNeutral).WithID("agy-btn-drain"),
	).WithID("agy-actions").WithProp("gap", 8))

	return sdui.MesoCard("Antigravity CLI 上游诊断与实时额度",
		sdui.Column(children...).WithProp("gap", 10),
	).WithID("agy-cli-detail-card")
}

// --- Official Antigravity CLI NDJSON Wire Protocol ---

type agyStreamEnvelope struct {
	Event          string           `json:"event"`
	ConversationID string           `json:"conversation_id,omitempty"`
	Init           *agyInitPayload  `json:"init,omitempty"`
	StepUpdate     *agyStepPayload  `json:"step_update,omitempty"`
	Result         *agyResultObject `json:"result,omitempty"`
}

type agyInitPayload struct {
	Cwd            string   `json:"cwd,omitempty"`
	Model          string   `json:"model,omitempty"`
	Agent          string   `json:"agent,omitempty"`
	PermissionMode string   `json:"permission_mode,omitempty"`
	Tools          []string `json:"tools,omitempty"`
}

type agyStepPayload struct {
	ConversationID  string        `json:"conversation_id,omitempty"`
	StepIndex       int           `json:"step_index"`
	State           string        `json:"state"`
	StepType        string        `json:"step_type"`
	TextDelta       string        `json:"text_delta,omitempty"`
	DurationSeconds float64       `json:"duration_seconds,omitempty"`
	Usage           *agyUsageInfo `json:"usage,omitempty"`
}

type agyResultObject struct {
	ConversationID  string          `json:"conversation_id,omitempty"`
	Status          string          `json:"status"`
	Response        string          `json:"response,omitempty"`
	Error           string          `json:"error,omitempty"`
	StructuredOut   json.RawMessage `json:"structured_output,omitempty"`
	DurationSeconds float64         `json:"duration_seconds,omitempty"`
	NumTurns        int             `json:"num_turns,omitempty"`
	Usage           *agyUsageInfo   `json:"usage,omitempty"`
}

type agyUsageInfo struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ThinkingTokens  int64 `json:"thinking_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
}

func (u agyUsageInfo) toIRUsage() sidecar.IRUsage {
	nonCachedInput := u.InputTokens - u.CacheReadTokens
	if nonCachedInput < 0 {
		nonCachedInput = 0
	}
	textOutput := u.OutputTokens - u.ThinkingTokens
	if textOutput < 0 {
		textOutput = u.OutputTokens
	}
	return sidecar.IRUsage{
		Input:           nonCachedInput,
		CacheRead:       u.CacheReadTokens,
		Output:          textOutput,
		ReasoningOutput: u.ThinkingTokens,
	}
}

func consumeAgyNDJSON(
	scanner *bufio.Scanner,
	fallbackModel string,
	seedConvID string,
	seedModel string,
	stream *sidecar.StreamEmitter,
) error {
	var (
		started      bool
		textPartOpen bool
		emittedAny   bool
		seenResult   bool
		textBuf      strings.Builder
		convID       = seedConvID
		modelName    = nonEmpty(seedModel, fallbackModel, "agy-cli")
		lastUsage    *agyUsageInfo
	)

	ensureStarted := func() error {
		if started {
			return nil
		}
		started = true
		respID := nonEmpty(convID, "resp-agy-cli")
		return stream.EmitResponseStart(respID, modelName)
	}

	emitTextChunk := func(delta string) error {
		if delta == "" {
			return nil
		}
		if err := ensureStarted(); err != nil {
			return err
		}
		if !textPartOpen {
			textPartOpen = true
			if err := stream.Emit(sidecar.IREvent{
				Kind:     sidecar.EventPartStart,
				Index:    0,
				PartKind: sidecar.PartText,
			}); err != nil {
				return err
			}
		}
		emittedAny = true
		textBuf.WriteString(delta)
		return stream.EmitTextDelta(0, delta)
	}

	closeTextPart := func() error {
		if !textPartOpen {
			return nil
		}
		textPartOpen = false
		return stream.Emit(sidecar.IREvent{
			Kind:     sidecar.EventPartEnd,
			Index:    0,
			PartKind: sidecar.PartText,
			Part:     &sidecar.IRPart{Kind: sidecar.PartText, Text: textBuf.String()},
		})
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var env agyStreamEnvelope
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			continue
		}
		if env.ConversationID != "" {
			convID = env.ConversationID
		}

		switch env.Event {
		case "init":
			if env.Init != nil && env.Init.Model != "" {
				modelName = env.Init.Model
			}
			if err := ensureStarted(); err != nil {
				return err
			}

		case "step_update":
			su := env.StepUpdate
			if su == nil {
				continue
			}
			if su.ConversationID != "" {
				convID = su.ConversationID
			}
			if su.Usage != nil {
				lastUsage = su.Usage
			}
			if su.StepType == "agent_response" && su.TextDelta != "" {
				if err := emitTextChunk(su.TextDelta); err != nil {
					return err
				}
			}

		case "result":
			seenResult = true
			res := env.Result
			if res == nil {
				continue
			}
			if res.ConversationID != "" {
				convID = res.ConversationID
			}
			statusUpper := strings.ToUpper(strings.TrimSpace(res.Status))
			if statusUpper != "" && statusUpper != "SUCCESS" {
				errMsg := nonEmpty(res.Error, fmt.Sprintf("agy CLI returned terminal status %s", statusUpper))
				_ = ensureStarted()
				_ = closeTextPart()
				_ = stream.Emit(sidecar.IREvent{
					Kind:      sidecar.EventError,
					ErrorCode: errorCodeForCLI(errMsg),
					ErrorMsg:  errMsg,
					Terminal:  true,
				})
				return errors.New(errMsg)
			}
			// If short response arrived only on final result envelope without prior text_delta events:
			if !emittedAny {
				fallbackText := res.Response
				if fallbackText == "" && len(res.StructuredOut) > 0 {
					fallbackText = string(res.StructuredOut)
				}
				if fallbackText != "" {
					if err := emitTextChunk(fallbackText); err != nil {
						return err
					}
				}
			}
			if res.Usage != nil {
				lastUsage = res.Usage
			}
			if err := ensureStarted(); err != nil {
				return err
			}
			if err := closeTextPart(); err != nil {
				return err
			}
			if lastUsage != nil {
				if err := stream.EmitUsage(lastUsage.toIRUsage()); err != nil {
					return err
				}
			}
			return stream.EmitResponseEnd(sidecar.FinishStop)
		}
	}

	if err := scanner.Err(); err != nil {
		errMsg := fmt.Sprintf("provider-agy-cli: read stream-json: %v", err)
		_ = ensureStarted()
		_ = closeTextPart()
		_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventError, ErrorCode: "agy_stream_read_error", ErrorMsg: errMsg, Terminal: true})
		return errors.New(errMsg)
	}
	if !seenResult {
		if emittedAny {
			_ = closeTextPart()
			if lastUsage != nil {
				_ = stream.EmitUsage(lastUsage.toIRUsage())
			}
			return stream.EmitResponseEnd(sidecar.FinishStop)
		}
		return nil
	}
	return nil
}

// --- Prompt, Args, Env & Parsing Helpers ---

func modelEffortSuffix(model string) string {
	lm := strings.ToLower(strings.TrimSpace(model))
	for _, eff := range []string{"xhigh", "medium", "high", "low", "max"} {
		if strings.HasSuffix(lm, "-"+eff) {
			return eff
		}
	}
	return ""
}

func buildCLIArgs(opts invocationOptions, streamInput bool, prompt string) []string {
	var args []string
	if streamInput {
		args = append(args, "--input-format", "stream-json", "--output-format", "stream-json")
	} else {
		args = append(args, "-p", prompt, "--output-format", "stream-json")
	}
	args = append(args, "--disable-slash-commands")
	if opts.ExecutionMode != "" {
		args = append(args, "--mode", opts.ExecutionMode)
	}
	if opts.EnableSandbox {
		args = append(args, "--sandbox")
	}
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	if opts.Effort != "" {
		args = append(args, "--effort", opts.Effort)
	}
	if !streamInput && opts.JSONSchema != "" {
		args = append(args, "--json-schema", opts.JSONSchema)
	}
	return args
}

func buildChildEnv(homeDir string) []string {
	base := os.Environ()
	if strings.TrimSpace(homeDir) == "" {
		return base
	}
	cleanHome := filepath.Clean(strings.TrimSpace(homeDir))
	out := make([]string, 0, len(base)+1)
	replaced := false
	for _, kv := range base {
		if strings.HasPrefix(kv, "HOME=") {
			out = append(out, "HOME="+cleanHome)
			replaced = true
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, "HOME="+cleanHome)
	}
	return out
}

func formatIRPrompt(req sidecar.IRRequest) string {
	var sysLines []string
	for _, part := range req.System {
		if t := strings.TrimSpace(extractPartText(part)); t != "" {
			sysLines = append(sysLines, t)
		}
	}

	// Fast path: single plain user turn with no system instructions — send verbatim.
	if len(sysLines) == 0 && len(req.Messages) == 1 && strings.EqualFold(req.Messages[0].Role, "user") {
		var parts []string
		for _, pt := range req.Messages[0].Parts {
			if t := extractPartText(pt); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n")
	}

	var b strings.Builder
	if len(sysLines) > 0 {
		b.WriteString("[System Instructions]\n")
		b.WriteString(strings.Join(sysLines, "\n"))
		b.WriteString("\n\n")
	}
	for i, msg := range req.Messages {
		role := strings.ToUpper(nonEmpty(msg.Role, "user"))
		var chunks []string
		for _, pt := range msg.Parts {
			if t := extractPartText(pt); t != "" {
				chunks = append(chunks, t)
			}
		}
		if len(chunks) == 0 {
			continue
		}
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("[")
		b.WriteString(role)
		b.WriteString("]\n")
		b.WriteString(strings.Join(chunks, "\n"))
	}
	return strings.TrimSpace(b.String())
}

func extractPartText(pt sidecar.IRPart) string {
	switch pt.Kind {
	case sidecar.PartText:
		return pt.Text
	case sidecar.PartReasoning:
		return pt.Reasoning
	case sidecar.PartRefusal:
		return pt.Refusal
	case sidecar.PartToolCall:
		if len(pt.ToolCall) > 0 {
			return "[tool_call] " + string(pt.ToolCall)
		}
	case sidecar.PartToolResult:
		if len(pt.ToolRes) > 0 {
			return "[tool_result] " + string(pt.ToolRes)
		}
	}
	return pt.Text
}

func extractEffortFromIR(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var obj struct {
		Effort string `json:"effort"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return normalizeEffort(obj.Effort)
	}
	return ""
}

func extractJSONSchemaFromIR(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var wrapper struct {
		Members map[string]json.RawMessage `json:"members"`
	}
	if json.Unmarshal(raw, &wrapper) != nil || len(wrapper.Members) == 0 {
		return ""
	}
	rfRaw, ok := wrapper.Members["response_format"]
	if !ok || len(rfRaw) == 0 {
		return ""
	}
	var rf struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if json.Unmarshal(rfRaw, &rf) == nil && rf.Type == "json_schema" && rf.JSONSchema != nil && len(rf.JSONSchema.Schema) > 0 {
		return strings.TrimSpace(string(rf.JSONSchema.Schema))
	}
	return ""
}

func parseAgyModelsOutput(raw string) []string {
	var models []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "=") || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		slug := strings.TrimRight(fields[0], ":,")
		lower := strings.ToLower(slug)
		if lower == "model" || lower == "slug" || lower == "id" || lower == "available" || lower == "name" {
			continue
		}
		if !isLikelyModelSlug(slug) || seen[slug] {
			continue
		}
		seen[slug] = true
		models = append(models, slug)
	}
	return models
}

func isLikelyModelSlug(s string) bool {
	if len(s) < 3 || len(s) > 128 {
		return false
	}
	hasAlpha := false
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
			hasAlpha = true
		case r >= '0' && r <= '9':
		case i > 0 && (r == '-' || r == '_' || r == '.' || r == '/' || r == ':'):
		default:
			return false
		}
	}
	return hasAlpha && (strings.ContainsAny(s, "-._/:") || slices.Contains([]string{"gemini", "claude"}, strings.ToLower(s)))
}

func classifyCLIError(stderr string, err error) string {
	s := strings.TrimSpace(stderr)
	if isAuthErrorText(s) {
		return "Antigravity CLI 未登录：请先在终端交互运行 `agy` 完成官方授权登录 (" + s + ")"
	}
	if s != "" {
		return "agy CLI error: " + s
	}
	if err != nil {
		return "agy CLI error: " + err.Error()
	}
	return "agy CLI failed"
}

func isAuthErrorText(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "authentication required") ||
		strings.Contains(low, "not authenticated") ||
		strings.Contains(low, "not logged in") ||
		strings.Contains(low, "login required") ||
		strings.Contains(low, "unauthenticated")
}

func errorCodeForCLI(msg string) string {
	if isAuthErrorText(msg) {
		return "agy_auth_required"
	}
	if strings.Contains(strings.ToLower(msg), "timeout") || strings.Contains(strings.ToLower(msg), "deadline") {
		return "agy_timeout"
	}
	return "agy_cli_error"
}

func normalizeEffort(v string) string {
	low := strings.ToLower(strings.TrimSpace(v))
	if allowedEfforts[low] {
		return low
	}
	return ""
}

func normalizeMode(v string) string {
	low := strings.ToLower(strings.TrimSpace(v))
	switch low {
	case "plan", "default":
		return low
	default:
		return ""
	}
}

func headerFold(hdrs map[string]string, name string) string {
	for k, v := range hdrs {
		if strings.EqualFold(strings.TrimSpace(k), name) {
			return v
		}
	}
	return ""
}

func stringVal(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	return anyString(v)
}

func anyString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case fmt.Stringer:
		return t.String()
	default:
		if v == nil {
			return ""
		}
		return fmt.Sprint(v)
	}
}

func asBool(v any) (bool, bool) {
	switch t := v.(type) {
	case bool:
		return t, true
	case string:
		if b, err := strconv.ParseBool(strings.TrimSpace(t)); err == nil {
			return b, true
		}
	}
	return false, false
}

func asInt(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case float64:
		return int(t), true
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(t)); err == nil {
			return n, true
		}
	}
	return 0, false
}

func cloneMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return map[string]any{}
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func nonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
