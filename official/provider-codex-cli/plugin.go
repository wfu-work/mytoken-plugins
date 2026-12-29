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
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical identifier declared in manifest.json.
	PluginID = "mytoken-provider-codex-cli"

	PlatformCodexCLI       = "codex_cli"
	PlatformOpenAICodexCLI = "openai_codex_cli"

	kvCollectionStatus = "codex_cli_status"

	defaultCodexBin      = "codex"
	defaultCodexModel    = "gpt-5.4"
	defaultEffort        = "medium"
	defaultSandboxPolicy = "read-only"
	defaultTurnTimeout   = 180 * time.Second
	defaultProbeTimeout  = 10 * time.Second
	maxJSONLLineBytes    = 8 << 20
	maxStderrBytes       = 16 << 10
)

var allowedEfforts = map[string]bool{
	"low":    true,
	"medium": true,
	"high":   true,
	"xhigh":  true,
	"max":    true,
}

// CodexStatusSnapshot caches live login probe & runtime telemetry per provider for Meso SDUI views.
type CodexStatusSnapshot struct {
	ProviderID     string             `json:"provider_id"`
	BinaryPath     string             `json:"binary_path"`
	CodexHome      string             `json:"codex_home,omitempty"`
	Profile        string             `json:"profile,omitempty"`
	SandboxPolicy  string             `json:"sandbox_policy"`
	AuthSummary    string             `json:"auth_summary,omitempty"`
	PlanBadge      string             `json:"plan_badge,omitempty"`
	CreditsSummary string             `json:"credits_summary,omitempty"`
	Healthy        bool               `json:"healthy"`
	AuthRequired   bool               `json:"auth_required,omitempty"`
	LatencyMs      int                `json:"latency_ms"`
	Models         []string           `json:"models,omitempty"`
	ModelsComplete bool               `json:"models_complete,omitempty"`
	QuotaBuckets   []CodexQuotaBucket `json:"quota_buckets,omitempty"`
	QuotaUpdatedAt time.Time          `json:"quota_updated_at,omitempty"`
	TotalTurns     int64              `json:"total_turns"`
	LastError      string             `json:"last_error,omitempty"`
	UpdatedAt      time.Time          `json:"updated_at"`
}

type pluginConfig struct {
	CodexBin      string
	DefaultModel  string
	DefaultEffort string
	SandboxPolicy string
	TurnTimeout   time.Duration
}

type invocationOptions struct {
	Bin           string
	CodexHome     string
	Profile       string
	Model         string
	Effort        string
	SandboxPolicy string
	TurnTimeout   time.Duration
	JSONSchema    string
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

// Plugin implements myToken's Sidecar ProviderAdapter and UIHandler backed by the official OpenAI Codex CLI.
type Plugin struct {
	nowFn        func() time.Time
	probeTimeout time.Duration

	mu         sync.Mutex
	sandboxDir string
	cfg        pluginConfig
	statuses   map[string]CodexStatusSnapshot
	probeCreds map[string]map[string]any
	lastProvID string
	totalTurns int64
}

// NewPlugin initializes the Codex CLI sidecar plugin with safe read-only defaults.
func NewPlugin() *Plugin {
	return &Plugin{
		nowFn:        func() time.Time { return time.Now().UTC() },
		probeTimeout: defaultProbeTimeout,
		cfg: pluginConfig{
			CodexBin:      defaultCodexBin,
			DefaultModel:  defaultCodexModel,
			DefaultEffort: defaultEffort,
			SandboxPolicy: defaultSandboxPolicy,
			TurnTimeout:   defaultTurnTimeout,
		},
		statuses:   make(map[string]CodexStatusSnapshot),
		probeCreds: make(map[string]map[string]any),
	}
}

// Close removes the temporary isolated sandbox working directory created for codex exec.
func (p *Plugin) Close() {
	p.mu.Lock()
	dir := p.sandboxDir
	p.sandboxDir = ""
	p.mu.Unlock()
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
	if bin := strings.TrimSpace(anyString(config["codex_bin"])); bin != "" {
		p.cfg.CodexBin = bin
	}
	if m := strings.TrimSpace(anyString(config["default_model"])); m != "" {
		p.cfg.DefaultModel = m
	}
	if eff := normalizeEffort(anyString(config["default_effort"])); eff != "" {
		p.cfg.DefaultEffort = eff
	}
	if sb := normalizeSandbox(anyString(config["sandbox_policy"])); sb != "" {
		p.cfg.SandboxPolicy = sb
	}
	if sec, ok := asInt(config["turn_timeout_seconds"]); ok && sec >= 10 && sec <= 1800 {
		p.cfg.TurnTimeout = time.Duration(sec) * time.Second
	}
	p.mu.Unlock()

	if host != nil {
		if raw, _, found, err := host.KVGet(ctx, kvCollectionStatus, "latest"); err == nil && found {
			var snap CodexStatusSnapshot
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
	dir, err := os.MkdirTemp("", "mytoken-codex-sandbox-*")
	if err != nil {
		return "", fmt.Errorf("provider-codex-cli: create isolated sandbox dir: %w", err)
	}
	p.sandboxDir = dir
	return dir, nil
}

func (p *Plugin) resolveOptions(req sidecar.ProviderInvokeRequest) invocationOptions {
	p.mu.Lock()
	cfg := p.cfg
	p.mu.Unlock()

	opts := invocationOptions{
		Bin:           cfg.CodexBin,
		Model:         strings.TrimSpace(req.Request.Model),
		Effort:        cfg.DefaultEffort,
		SandboxPolicy: cfg.SandboxPolicy,
		TurnTimeout:   cfg.TurnTimeout,
	}

	if v := strings.TrimSpace(stringVal(req.Credentials, "codex_bin")); v != "" {
		opts.Bin = v
	}
	if v := strings.TrimSpace(stringVal(req.Credentials, "codex_home")); v != "" {
		opts.CodexHome = v
	}
	if v := strings.TrimSpace(stringVal(req.Credentials, "profile")); v != "" {
		opts.Profile = v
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
	if v := normalizeSandbox(stringVal(req.Credentials, "sandbox_policy")); v != "" {
		opts.SandboxPolicy = v
	}

	if eff := extractEffortFromIR(req.Request.Reasoning); eff != "" {
		opts.Effort = eff
	}

	// Optional header overrides via myToken HeaderOverrides.
	if v := strings.TrimSpace(headerFold(req.Headers, "X-Codex-Model")); v != "" {
		opts.Model = v
	}
	if v := normalizeEffort(headerFold(req.Headers, "X-Codex-Effort")); v != "" {
		opts.Effort = v
	}
	if v := strings.TrimSpace(headerFold(req.Headers, "X-Codex-Home")); v != "" {
		opts.CodexHome = v
	}
	if v := strings.TrimSpace(headerFold(req.Headers, "X-Codex-Profile")); v != "" {
		opts.Profile = v
	}

	opts.JSONSchema = extractJSONSchemaFromIR(req.Request.Extra)

	if opts.Bin == "" {
		opts.Bin = defaultCodexBin
	}
	if opts.SandboxPolicy == "" {
		opts.SandboxPolicy = defaultSandboxPolicy
	}
	if opts.TurnTimeout <= 0 {
		opts.TurnTimeout = defaultTurnTimeout
	}
	return opts
}

// InvokeStream runs `codex exec --json --skip-git-repo-check --sandbox read-only -`
// inside an empty sandbox directory, streams reasoning & assistant message events into
// myToken's canonical IR, and reports disjoint token usage for billing and audit logs.
func (p *Plugin) InvokeStream(ctx context.Context, req sidecar.ProviderInvokeRequest, stream *sidecar.StreamEmitter) error {
	host := sidecar.HostFromContext(ctx)
	opts := p.resolveOptions(req)

	binPath, err := resolveCodexBinPath(opts.Bin)
	if err != nil {
		errMsg := fmt.Sprintf("provider-codex-cli: binary %q not found on PATH: %v", opts.Bin, err)
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: "codex_cli_not_found",
			ErrorMsg:  errMsg,
			Terminal:  true,
		})
		return errors.New(errMsg)
	}
	opts.Bin = binPath

	prompt := formatIRPrompt(req.Request)
	if strings.TrimSpace(prompt) == "" {
		errMsg := "provider-codex-cli: empty prompt after formatting IR messages"
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: "invalid_request",
			ErrorMsg:  errMsg,
			Terminal:  true,
		})
		return errors.New(errMsg)
	}

	sandboxDir, err := p.ensureSandboxDir()
	if err != nil {
		_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventError, ErrorCode: "sandbox_error", ErrorMsg: err.Error(), Terminal: true})
		return err
	}

	// Write optional JSON schema to a temporary file for `--output-schema`.
	var schemaPath string
	if opts.JSONSchema != "" {
		f, err := os.CreateTemp(sandboxDir, "schema-*.json")
		if err != nil {
			errMsg := fmt.Sprintf("provider-codex-cli: create schema temp file: %v", err)
			_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventError, ErrorCode: "schema_file_error", ErrorMsg: errMsg, Terminal: true})
			return errors.New(errMsg)
		}
		schemaPath = f.Name()
		_, wErr := f.WriteString(opts.JSONSchema)
		_ = f.Close()
		defer os.Remove(schemaPath)
		if wErr != nil {
			errMsg := fmt.Sprintf("provider-codex-cli: write schema file: %v", wErr)
			_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventError, ErrorCode: "schema_file_error", ErrorMsg: errMsg, Terminal: true})
			return errors.New(errMsg)
		}
	}

	p.recordTurn(req.ProviderID)

	turnCtx, cancel := context.WithTimeout(ctx, opts.TurnTimeout)
	defer cancel()

	args := buildCodexExecArgs(opts, schemaPath)
	cmd := exec.CommandContext(turnCtx, opts.Bin, args...)
	cmd.Dir = sandboxDir
	cmd.Env = buildChildEnv(opts.CodexHome)
	cmd.Stdin = strings.NewReader(prompt)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("provider-codex-cli: stdout pipe: %w", err)
	}
	stderrBuf := &cappedBuffer{max: maxStderrBytes}
	cmd.Stderr = stderrBuf

	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("invoke codex exec provider=%s model=%s effort=%s", req.ProviderID, opts.Model, opts.Effort))
	}

	if err := cmd.Start(); err != nil {
		errMsg := fmt.Sprintf("provider-codex-cli: start codex: %v", err)
		_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventError, ErrorCode: "codex_start_failed", ErrorMsg: errMsg, Terminal: true})
		return errors.New(errMsg)
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), maxJSONLLineBytes)

	streamErr := consumeCodexJSONL(scanner, opts.Model, stream)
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

// Probe verifies that `codex` is installed and authenticated (`codex login status`)
// under the configured CODEX_HOME, updates KV telemetry, and returns available Codex models.
func (p *Plugin) Probe(ctx context.Context, providerID string, creds map[string]any) (*sidecar.ProviderProbeResult, error) {
	if providerID == "" {
		p.mu.Lock()
		providerID = p.lastProvID
		p.mu.Unlock()
	}
	if providerID == "" {
		providerID = "codex-cli-default"
	}

	p.mu.Lock()
	cfg := p.cfg
	p.probeCreds[providerID] = cloneMap(creds)
	p.lastProvID = providerID
	turns := p.totalTurns
	p.mu.Unlock()

	bin := nonEmpty(stringVal(creds, "codex_bin"), cfg.CodexBin, defaultCodexBin)
	codexHome := strings.TrimSpace(stringVal(creds, "codex_home"))
	profile := strings.TrimSpace(stringVal(creds, "profile"))
	sandboxPolicy := nonEmpty(normalizeSandbox(stringVal(creds, "sandbox_policy")), cfg.SandboxPolicy, defaultSandboxPolicy)

	host := sidecar.HostFromContext(ctx)
	start := time.Now()

	resolvedBin, err := resolveCodexBinPath(bin)
	if err != nil {
		latencyMs := maxInt(1, int(time.Since(start).Milliseconds()))
		errText := fmt.Sprintf("未找到 codex CLI (%s)：请先安装 OpenAI Codex CLI (npm i -g @openai/codex)", bin)
		snap := CodexStatusSnapshot{
			ProviderID:    providerID,
			BinaryPath:    bin,
			CodexHome:     codexHome,
			Profile:       profile,
			SandboxPolicy: sandboxPolicy,
			Healthy:       false,
			LatencyMs:     latencyMs,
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

	cmd := exec.CommandContext(probeCtx, resolvedBin, "login", "status")
	cmd.Dir = sandboxDir
	cmd.Env = buildChildEnv(codexHome)

	var stdoutBuf bytes.Buffer
	stderrBuf := &cappedBuffer{max: maxStderrBytes}
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = stderrBuf

	runErr := cmd.Run()
	latencyMs := maxInt(1, int(time.Since(start).Milliseconds()))
	combined := strings.TrimSpace(stdoutBuf.String() + "\n" + stderrBuf.String())

	if runErr != nil || isAuthErrorText(combined) {
		errText := classifyCLIError(combined, runErr)
		snap := CodexStatusSnapshot{
			ProviderID:    providerID,
			BinaryPath:    resolvedBin,
			CodexHome:     codexHome,
			Profile:       profile,
			SandboxPolicy: sandboxPolicy,
			Healthy:       false,
			AuthRequired:  true,
			LatencyMs:     latencyMs,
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

	authSummary := parseLoginStatusSummary(combined)
	quota, models := probeCodexAppServer(probeCtx, resolvedBin, sandboxDir, codexHome, true)
	latencyMs = maxInt(1, int(time.Since(start).Milliseconds()))

	now := p.nowFn()
	var planBadge, creditsSummary string
	var quotaBuckets []CodexQuotaBucket
	var quotaUpdatedAt time.Time
	if quota != nil {
		planBadge = quota.PlanBadge
		creditsSummary = quota.CreditsSummary
		quotaBuckets = quota.Buckets
		if len(quotaBuckets) > 0 || creditsSummary != "" {
			quotaUpdatedAt = now
		}
	}

	snap := CodexStatusSnapshot{
		ProviderID:     providerID,
		BinaryPath:     resolvedBin,
		CodexHome:      codexHome,
		Profile:        profile,
		SandboxPolicy:  sandboxPolicy,
		AuthSummary:    authSummary,
		PlanBadge:      planBadge,
		CreditsSummary: creditsSummary,
		Healthy:        true,
		LatencyMs:      latencyMs,
		Models:         models,
		ModelsComplete: models != nil,
		QuotaBuckets:   quotaBuckets,
		QuotaUpdatedAt: quotaUpdatedAt,
		TotalTurns:     turns,
		UpdatedAt:      now,
	}
	balance := formatCodexBalanceSummary(authSummary, planBadge, quotaBuckets)
	if models == nil {
		snap.LastError = "模型列表未更新（codex app-server model/list 读取失败）"
		balance += " · 模型列表未更新"
	} else {
		balance += fmt.Sprintf(" · CLI 可见 %d 个模型", len(models))
	}
	p.saveStatus(ctx, host, snap)

	return &sidecar.ProviderProbeResult{
		Healthy:     true,
		LatencyMs:   latencyMs,
		BalanceText: balance,
		Models:      models,
		Extra: map[string]any{
			"models_complete": snap.ModelsComplete,
			"binary_path":     resolvedBin,
			"auth_summary":    authSummary,
			"plan_badge":      planBadge,
			"credits_summary": creditsSummary,
			"quota_buckets":   quotaBuckets,
			"codex_home":      codexHome,
			"sandbox_policy":  sandboxPolicy,
		},
	}, nil
}

// RenderView renders Meso SDUI pills and detail inspector tabs for Codex CLI providers.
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

// HandleEvent processes SDUI login status probe and quota refreshes.
func (p *Plugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	provID := nonEmpty(ev.ContextID, p.defaultProvID())
	switch ev.ActionID {
	case "probe_codex_cli":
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
			return sdui.Response(&card).WithToast(nonEmpty(res.Error, "Codex CLI 未就绪"), sdui.ToneWarning), nil
		}
		return sdui.Response(&card).
			WithToast(fmt.Sprintf("Codex CLI 就绪 · %s (%s)", snap.AuthSummary, sdui.FormatDurationIntMs(int64(res.LatencyMs))), sdui.ToneSuccess).
			WithRefresh("providers"), nil

	case "refresh_codex_quota":
		p.mu.Lock()
		creds := cloneMap(p.probeCreds[provID])
		cfg := p.cfg
		p.mu.Unlock()
		bin := nonEmpty(stringVal(creds, "codex_bin"), cfg.CodexBin, defaultCodexBin)
		codexHome := strings.TrimSpace(stringVal(creds, "codex_home"))
		snap := p.statusFor(ctx, provID)
		if resolved, err := resolveCodexBinPath(bin); err == nil {
			if sandboxDir, sErr := p.ensureSandboxDir(); sErr == nil {
				now := p.nowFn()
				if q, _ := probeCodexAppServer(ctx, resolved, sandboxDir, codexHome, false); q != nil && (len(q.Buckets) > 0 || q.CreditsSummary != "") {
					if q.PlanBadge != "" {
						snap.PlanBadge = q.PlanBadge
					}
					snap.CreditsSummary = q.CreditsSummary
					snap.QuotaBuckets = q.Buckets
					snap.QuotaUpdatedAt = now
					p.saveStatus(ctx, sidecar.HostFromContext(ctx), snap)
					card := buildDetailTab(snap, now)
					return sdui.Response(&card).
						WithToast(fmt.Sprintf("已同步 %d 个 Codex 官方配额窗口", len(q.Buckets)), sdui.ToneSuccess).
						WithRefresh("providers"), nil
				}
			}
		}
		card := buildDetailTab(snap, p.nowFn())
		return sdui.Response(&card).WithToast("未获取到 Codex 实时额度（请确认已执行 codex login 登录 ChatGPT 订阅账号）", sdui.ToneWarning), nil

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

func (p *Plugin) recordTurn(providerID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.totalTurns++
	if providerID != "" {
		p.lastProvID = providerID
		snap := p.statuses[providerID]
		snap.ProviderID = providerID
		snap.TotalTurns = p.totalTurns
		p.statuses[providerID] = snap
	}
}

func (p *Plugin) defaultProvID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastProvID != "" {
		return p.lastProvID
	}
	return "codex-cli-default"
}

func (p *Plugin) statusFor(ctx context.Context, providerID string) CodexStatusSnapshot {
	p.mu.Lock()
	snap, ok := p.statuses[providerID]
	cfg := p.cfg
	turns := p.totalTurns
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
		snap = CodexStatusSnapshot{
			ProviderID:    providerID,
			BinaryPath:    cfg.CodexBin,
			SandboxPolicy: cfg.SandboxPolicy,
		}
	}
	snap.TotalTurns = turns
	return snap
}

func (p *Plugin) saveStatus(ctx context.Context, host *sidecar.HostClient, snap CodexStatusSnapshot) {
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

func buildRowBadges(snap CodexStatusSnapshot) sdui.UINode {
	if snap.UpdatedAt.IsZero() {
		return sdui.Row(
			sdui.StatusPill("codex 待探测", sdui.ToneNeutral).WithID("codex-cli-pill"),
		).WithID("codex-cli-row-badges").WithProp("gap", 6)
	}
	if !snap.Healthy {
		lbl := "codex 异常"
		if snap.AuthRequired {
			lbl = "codex 需登录"
		}
		return sdui.Row(
			sdui.StatusPill(lbl, sdui.ToneWarning).WithID("codex-cli-pill"),
		).WithID("codex-cli-row-badges").WithProp("gap", 6)
	}
	nodes := []sdui.UINode{
		sdui.StatusPill("codex · "+nonEmpty(snap.PlanBadge, snap.AuthSummary, "已登录"), sdui.ToneSuccess).WithID("codex-cli-pill"),
		sdui.Badge(sdui.FormatDurationIntMs(int64(snap.LatencyMs)), sdui.ToneNeutral).WithID("codex-cli-lat"),
	}
	if tight, ok := tightestCodexBucket(snap.QuotaBuckets); ok {
		qTone := sdui.ToneSuccess
		if tight.UsedPct >= 90 {
			qTone = sdui.ToneDanger
		} else if tight.UsedPct >= 80 {
			qTone = sdui.ToneWarning
		}
		w := tight.Window
		if w == "weekly" {
			w = "周"
		}
		nodes = append(nodes, sdui.StatusPill(fmt.Sprintf("%s %s %.0f%%", tight.PoolLabel, w, tight.UsedPct), qTone).WithID("codex-cli-quota-pill"))
	}
	return sdui.Row(nodes...).WithID("codex-cli-row-badges").WithProp("gap", 6)
}

func buildDetailTab(snap CodexStatusSnapshot, now time.Time) sdui.UINode {
	homeLabel := "默认 (~/.codex)"
	if snap.CodexHome != "" {
		homeLabel = snap.CodexHome
	}
	authVal := nonEmpty(snap.AuthSummary, "未探测")
	if snap.PlanBadge != "" && !strings.Contains(authVal, snap.PlanBadge) {
		authVal = authVal + " · " + snap.PlanBadge
	}
	children := []sdui.UINode{
		sdui.Badge("由插件 mytoken-provider-codex-cli 经官方 codex exec + app-server 驱动", sdui.ToneNeutral).WithID("codex-caption"),
		sdui.KeyValueRow("CLI 路径", nonEmpty(snap.BinaryPath, defaultCodexBin)).WithID("codex-kv-bin"),
		sdui.KeyValueRow("登录与订阅", authVal).WithID("codex-kv-auth"),
		sdui.KeyValueRow("CODEX_HOME", homeLabel).WithID("codex-kv-home"),
		sdui.KeyValueRow("安全沙箱", fmt.Sprintf("--sandbox %s · --skip-git-repo-check · 空工作区", nonEmpty(snap.SandboxPolicy, defaultSandboxPolicy))).WithID("codex-kv-sandbox"),
		sdui.KeyValueRow("累计推理轮次", fmt.Sprintf("%d 轮", snap.TotalTurns)).WithID("codex-kv-turns"),
	}
	if snap.ModelsComplete {
		children = append(children, sdui.KeyValueRow("模型目录", fmt.Sprintf("codex app-server model/list · %d 个可见模型", len(snap.Models))).WithID("codex-kv-models"))
	}
	if snap.CreditsSummary != "" {
		children = append(children, sdui.KeyValueRow("扩展点数", snap.CreditsSummary).WithID("codex-kv-credits"))
	}
	if len(snap.QuotaBuckets) > 0 {
		children = append(children, sdui.Divider())
		for i, b := range snap.QuotaBuckets {
			winLbl := b.Window
			if winLbl == "weekly" {
				winLbl = "周限"
			}
			pacePct := codexBucketPacePct(b, now)
			detail := fmt.Sprintf("· 剩余 %.1f%%", b.RemainingPct)
			right := fmt.Sprintf("%s · 已用 %.1f%%", formatCodexCountdown(b, now), b.UsedPct)
			bar := sdui.QuotaProgress(fmt.Sprintf("%s (%s)", winLbl, b.PoolLabel), detail, right, b.UsedPct, 0).
				WithID(fmt.Sprintf("codex-qbar-%d", i))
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
		children = append(children, sdui.KeyValueRow("最近诊断", snap.LastError).WithID("codex-kv-err"))
	}
	children = append(children, sdui.Row(
		sdui.Button("重新检查登录与额度", "probe_codex_cli", sdui.ToneAccent).WithID("codex-btn-probe"),
		sdui.Button("仅刷新额度", "refresh_codex_quota", sdui.ToneNeutral).WithID("codex-btn-quota"),
	).WithID("codex-actions").WithProp("gap", 8))

	return sdui.MesoCard("Codex CLI 上游诊断与实时额度",
		sdui.Column(children...).WithProp("gap", 10),
	).WithID("codex-cli-detail-card")
}

// --- Official OpenAI Codex CLI `exec --json` JSONL Wire Protocol ---

type codexJSONLEvent struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id,omitempty"`
	Message  string          `json:"message,omitempty"`
	Error    *codexErrorBody `json:"error,omitempty"`
	Item     *codexItem      `json:"item,omitempty"`
	Usage    *codexUsage     `json:"usage,omitempty"`
}

type codexErrorBody struct {
	Message string `json:"message,omitempty"`
	Code    string `json:"code,omitempty"`
}

type codexItem struct {
	ID   string `json:"id,omitempty"`
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type codexUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
}

func (u codexUsage) toIRUsage() sidecar.IRUsage {
	nonCachedInput := u.InputTokens - u.CachedInputTokens
	if nonCachedInput < 0 {
		nonCachedInput = 0
	}
	textOutput := u.OutputTokens - u.ReasoningOutputTokens
	if textOutput < 0 {
		textOutput = u.OutputTokens
	}
	return sidecar.IRUsage{
		Input:           nonCachedInput,
		CacheRead:       u.CachedInputTokens,
		Output:          textOutput,
		ReasoningOutput: u.ReasoningOutputTokens,
	}
}

func consumeCodexJSONL(scanner *bufio.Scanner, fallbackModel string, stream *sidecar.StreamEmitter) error {
	var (
		started           bool
		threadID          string
		modelName         = nonEmpty(fallbackModel, defaultCodexModel)
		nextPartIndex     = 0
		reasoningPartIdx  = -1
		reasoningPartOpen bool
		textPartIdx       = -1
		textPartOpen      bool
		emittedAny        bool
		seenTurnComplete  bool
		lastUsage         *codexUsage
		seenTextByID      = make(map[string]string)
		seenReasonByID    = make(map[string]string)
	)

	ensureStarted := func() error {
		if started {
			return nil
		}
		started = true
		return stream.EmitResponseStart(nonEmpty(threadID, "resp-codex-cli"), modelName)
	}

	closeReasoning := func() error {
		if !reasoningPartOpen {
			return nil
		}
		reasoningPartOpen = false
		return stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: reasoningPartIdx})
	}

	closeText := func() error {
		if !textPartOpen {
			return nil
		}
		textPartOpen = false
		return stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: textPartIdx})
	}

	emitReasoningDelta := func(delta string) error {
		if delta == "" {
			return nil
		}
		if err := ensureStarted(); err != nil {
			return err
		}
		if textPartOpen {
			if err := closeText(); err != nil {
				return err
			}
		}
		if !reasoningPartOpen {
			reasoningPartIdx = nextPartIndex
			nextPartIndex++
			reasoningPartOpen = true
			if err := stream.Emit(sidecar.IREvent{
				Kind:     sidecar.EventPartStart,
				Index:    reasoningPartIdx,
				PartKind: sidecar.PartReasoning,
			}); err != nil {
				return err
			}
		}
		emittedAny = true
		return stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventPartDelta,
			Index:     reasoningPartIdx,
			PartKind:  sidecar.PartReasoning,
			DeltaText: delta,
			Semantic:  true,
		})
	}

	emitTextDelta := func(delta string) error {
		if delta == "" {
			return nil
		}
		if err := ensureStarted(); err != nil {
			return err
		}
		if reasoningPartOpen {
			if err := closeReasoning(); err != nil {
				return err
			}
		}
		if !textPartOpen {
			textPartIdx = nextPartIndex
			nextPartIndex++
			textPartOpen = true
			if err := stream.Emit(sidecar.IREvent{
				Kind:     sidecar.EventPartStart,
				Index:    textPartIdx,
				PartKind: sidecar.PartText,
			}); err != nil {
				return err
			}
		}
		emittedAny = true
		return stream.EmitTextDelta(textPartIdx, delta)
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var ev codexJSONLEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.ThreadID != "" {
			threadID = ev.ThreadID
		}

		switch ev.Type {
		case "thread.started", "turn.started":
			if err := ensureStarted(); err != nil {
				return err
			}

		case "item.started", "item.updated", "item.completed":
			if ev.Item == nil {
				continue
			}
			itemID := nonEmpty(ev.Item.ID, ev.Item.Type)
			switch ev.Item.Type {
			case "reasoning":
				delta := computeCumulativeDelta(seenReasonByID, itemID, ev.Item.Text)
				if err := emitReasoningDelta(delta); err != nil {
					return err
				}
				if ev.Type == "item.completed" {
					if err := closeReasoning(); err != nil {
						return err
					}
				}
			case "agent_message":
				delta := computeCumulativeDelta(seenTextByID, itemID, ev.Item.Text)
				if err := emitTextDelta(delta); err != nil {
					return err
				}
				if ev.Type == "item.completed" {
					if err := closeText(); err != nil {
						return err
					}
				}
			}

		case "turn.completed":
			seenTurnComplete = true
			if ev.Usage != nil {
				lastUsage = ev.Usage
			}
			if err := ensureStarted(); err != nil {
				return err
			}
			if err := closeReasoning(); err != nil {
				return err
			}
			if err := closeText(); err != nil {
				return err
			}
			if lastUsage != nil {
				if err := stream.EmitUsage(lastUsage.toIRUsage()); err != nil {
					return err
				}
			}
			return stream.EmitResponseEnd(sidecar.FinishStop)

		case "turn.failed", "error":
			errMsg := ev.Message
			if ev.Error != nil && ev.Error.Message != "" {
				errMsg = ev.Error.Message
			}
			errMsg = nonEmpty(errMsg, "codex CLI turn failed")
			_ = stream.Emit(sidecar.IREvent{
				Kind:      sidecar.EventError,
				ErrorCode: errorCodeForCLI(errMsg),
				ErrorMsg:  errMsg,
				Terminal:  true,
			})
			return errors.New(errMsg)
		}
	}

	if err := scanner.Err(); err != nil {
		errMsg := fmt.Sprintf("provider-codex-cli: read JSONL stream: %v", err)
		_ = stream.Emit(sidecar.IREvent{Kind: sidecar.EventError, ErrorCode: "codex_stream_read_error", ErrorMsg: errMsg, Terminal: true})
		return errors.New(errMsg)
	}
	if !seenTurnComplete && emittedAny {
		_ = closeReasoning()
		_ = closeText()
		if lastUsage != nil {
			_ = stream.EmitUsage(lastUsage.toIRUsage())
		}
		return stream.EmitResponseEnd(sidecar.FinishStop)
	}
	return nil
}

func computeCumulativeDelta(seen map[string]string, id, fullText string) string {
	if fullText == "" {
		return ""
	}
	prev := seen[id]
	if prev == "" {
		seen[id] = fullText
		return fullText
	}
	if fullText == prev {
		return ""
	}
	if strings.HasPrefix(fullText, prev) {
		seen[id] = fullText
		return fullText[len(prev):]
	}
	seen[id] = fullText
	return fullText
}

// --- Args, Env, Prompt & Helpers ---

func buildCodexExecArgs(opts invocationOptions, schemaPath string) []string {
	args := []string{
		"exec",
		"--json",
		"--skip-git-repo-check",
		"--sandbox", nonEmpty(opts.SandboxPolicy, defaultSandboxPolicy),
	}
	if opts.Profile != "" {
		args = append(args, "-p", opts.Profile)
	}
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	if opts.Effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+opts.Effort)
	}
	if schemaPath != "" {
		args = append(args, "--output-schema", schemaPath)
	}
	args = append(args, "-")
	return args
}

func buildChildEnv(codexHome string) []string {
	base := os.Environ()
	if strings.TrimSpace(codexHome) == "" {
		return base
	}
	cleanHome := filepath.Clean(strings.TrimSpace(codexHome))
	out := make([]string, 0, len(base)+1)
	replaced := false
	for _, kv := range base {
		if strings.HasPrefix(kv, "CODEX_HOME=") {
			out = append(out, "CODEX_HOME="+cleanHome)
			replaced = true
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, "CODEX_HOME="+cleanHome)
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

func parseLoginStatusSummary(out string) string {
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "chatgpt"):
		return "ChatGPT 订阅已登录"
	case strings.Contains(low, "api key"):
		return "API Key 已就绪"
	default:
		first := strings.TrimSpace(strings.Split(strings.TrimSpace(out), "\n")[0])
		if first != "" && len(first) <= 48 {
			return first
		}
		return "已登录"
	}
}

func classifyCLIError(stderr string, err error) string {
	s := strings.TrimSpace(stderr)
	if isAuthErrorText(s) {
		return "Codex CLI 未登录：请先在终端运行 `codex` 选择 Sign in with ChatGPT 完成官方登录 (" + s + ")"
	}
	if s != "" {
		return "codex CLI error: " + s
	}
	if err != nil {
		return "codex CLI error: " + err.Error()
	}
	return "codex CLI failed"
}

func isAuthErrorText(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "not logged in") ||
		strings.Contains(low, "not authenticated") ||
		strings.Contains(low, "authentication required") ||
		strings.Contains(low, "login required") ||
		strings.Contains(low, "unauthenticated") ||
		strings.Contains(low, "sign in")
}

func errorCodeForCLI(msg string) string {
	if isAuthErrorText(msg) {
		return "codex_auth_required"
	}
	if strings.Contains(strings.ToLower(msg), "timeout") || strings.Contains(strings.ToLower(msg), "deadline") {
		return "codex_timeout"
	}
	return "codex_cli_error"
}

func normalizeEffort(v string) string {
	low := strings.ToLower(strings.TrimSpace(v))
	if allowedEfforts[low] {
		return low
	}
	return ""
}

func normalizeSandbox(v string) string {
	low := strings.ToLower(strings.TrimSpace(v))
	switch low {
	case "read-only":
		return low
	default:
		// Always enforce read-only sandbox for untrusted API gateway prompts.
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

// Keep unused io import guard clean if needed.
var _ io.Reader = (*strings.Reader)(nil)
