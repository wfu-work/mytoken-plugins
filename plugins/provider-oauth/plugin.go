package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical identifier declared in manifest.json.
	PluginID = "mytoken-provider-oauth"

	PlatformAnthropicOAuth   = "anthropic_oauth"
	PlatformOpenAICodexOAuth = "openai_codex_oauth"
	PlatformGeminiOAuth      = "gemini_oauth"
	PlatformAntigravityOAuth = "antigravity_oauth"

	kvCollectionTokens = "oauth_tokens"
	kvCollectionQuotas = "oauth_quotas"
	kvCollectionPrefs  = "oauth_prefs"
	kvCollectionDiag   = "oauth_diag"

	defaultRefreshSkew  = 5 * time.Minute
	defaultProbeTimeout = 10 * time.Second
	maxErrorBodyBytes   = 16 << 10
	maxProbeBodyBytes   = 2 << 20
	maxSSELineBytes     = 4 << 20
)

// OAuthPlatformPreset defines official endpoints and wire conventions for each OAuth pool platform.
type OAuthPlatformPreset struct {
	ID            string
	DisplayName   string
	BaseURL       string
	TokenURL      string
	QuotaURL      string
	InvokePath    string
	WireFormat    string // "anthropic" | "openai"
	DefaultModels []string
}

var oauthPresets = map[string]OAuthPlatformPreset{
	PlatformAnthropicOAuth: {
		ID:            PlatformAnthropicOAuth,
		DisplayName:   "Anthropic Claude OAuth",
		BaseURL:       "https://api.anthropic.com",
		TokenURL:      "https://console.anthropic.com/v1/oauth/token",
		QuotaURL:      "https://api.anthropic.com/api/oauth/usage",
		InvokePath:    "/v1/messages",
		WireFormat:    "anthropic",
		DefaultModels: []string{"claude-sonnet-4-6", "claude-opus-4-6", "claude-haiku-4-5"},
	},
	PlatformOpenAICodexOAuth: {
		ID:            PlatformOpenAICodexOAuth,
		DisplayName:   "OpenAI Codex OAuth Pool",
		BaseURL:       DefaultCodexBaseURL,
		TokenURL:      DefaultOpenAITokenURL,
		QuotaURL:      DefaultCodexQuotaURL,
		InvokePath:    DefaultCodexInvokePath,
		WireFormat:    "codex_responses",
		DefaultModels: defaultCodexOAuthModels,
	},
	PlatformGeminiOAuth: {
		ID:            PlatformGeminiOAuth,
		DisplayName:   "Gemini Code Assist OAuth",
		BaseURL:       "https://generativelanguage.googleapis.com/v1beta/openai",
		TokenURL:      "https://oauth2.googleapis.com/token",
		QuotaURL:      "https://generativelanguage.googleapis.com/v1beta/models",
		InvokePath:    "/chat/completions",
		WireFormat:    "openai",
		DefaultModels: []string{"gemini-2.5-pro", "gemini-2.5-flash"},
	},
	PlatformAntigravityOAuth: {
		ID:            PlatformAntigravityOAuth,
		DisplayName:   "Antigravity OAuth Pool",
		BaseURL:       "https://cloudcode-pa.googleapis.com",
		TokenURL:      "https://oauth2.googleapis.com/token",
		QuotaURL:      "https://cloudcode-pa.googleapis.com/v1internal:loadCodeAssist",
		InvokePath:    "/v1/chat/completions",
		WireFormat:    "openai",
		DefaultModels: []string{"claude-sonnet-4-6", "gemini-2.5-pro"},
	},
}

// TokenRecord stores an OAuth access/refresh token pair cached in HostClient KV.
type TokenRecord struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	IDToken      string    `json:"id_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// QuotaPoint is a single point in the 6-hour rolling window chart.
type QuotaPoint struct {
	Time  string  `json:"t"`
	Value float64 `json:"v"`
}

// QuotaSnapshot captures live OAuth window utilization, balance, renewal status, and preferences.
type QuotaSnapshot struct {
	ProviderID      string       `json:"provider_id"`
	Platform        string       `json:"platform"`
	WindowUsedPct   float64      `json:"window_used_pct"`
	RemainingUSD    float64      `json:"remaining_usd"`
	BalanceText     string       `json:"balance_text"`
	WindowPillText  string       `json:"window_pill_text"`
	AutoRefreshText string       `json:"auto_refresh_text"`
	TokenExpiresAt  time.Time    `json:"token_expires_at,omitempty"`
	LatencyMs       int          `json:"latency_ms"`
	Healthy         bool         `json:"healthy"`
	Series6h        []QuotaPoint `json:"series_6h"`
	AutoFailover    bool         `json:"auto_failover"`
	Models          []string     `json:"models,omitempty"`
	LastDiagnostic  string       `json:"last_diagnostic,omitempty"`
	UpdatedAt       time.Time    `json:"updated_at"`
}

// Plugin implements myToken's OAuth Subscription Pool ProviderAdapter, UIHandler, and CronHandler.
type Plugin struct {
	streamClient *http.Client
	probeClient  *http.Client
	nowFn        func() time.Time

	mu                sync.RWMutex
	refreshSkew       time.Duration
	probeTimeout      time.Duration
	failoverThreshold float64
	config            map[string]any
	tokens            map[string]TokenRecord
	quotas            map[string]QuotaSnapshot
	probeCreds        map[string]map[string]any
	lastProvID        string

	// Multi-account OAuth pool state (encrypted at rest via AES-256-GCM).
	poolKey               []byte
	poolVaultBacked       bool
	poolLoaded            bool
	poolStrategy          string
	poolAccounts          map[string]PoolAccount
	poolGroups            map[string]PoolGroup
	stickySessions        map[string]string
	rrCounter             uint64
	refreshMu             sync.Mutex
	refreshInFlight       map[string]*poolRefreshCall
	pkceSession           *PKCESession
	pkceDraftTag          string
	pkceDraftProxySel     string
	pkceDraftCustomProxy  string
	showImportDrawer      bool
	importFiles           []sdui.PickedFile
	importResetSeq        int
	importDraftLabel      string
	importDraftTag        string
	importDraftWeight     string
	importDraftProxySel   string
	importDraftProxy      string
	importDraftPayload    string
	importNewGroupTag     string
	importNewGroupName    string
	showGroupDrawer       bool
	editingGroupTag       string
	groupDraftTag         string
	groupDraftName        string
	groupDraftDesc        string
	groupDraftProxySel    string
	groupDraftCustomProxy string
	groupDraftTone        string
	filterGroupTag        string
	filterStatus          string
	showExportPanel       bool
	exportFormat          string
	exportIncludeProxies  bool
	selectedExportIDs     map[string]bool
	editingAcctID         string
	editDraftTag          string
	editDraftProxySel     string
	editDraftCustomProxy  string
	editNewGroupTag       string
	editNewGroupName      string
}

// NewPlugin initializes the OAuth subscription pool plugin with clean empty state.
func NewPlugin() *Plugin {
	return &Plugin{
		streamClient:         &http.Client{Transport: newBaseTransport("")},
		probeClient:          &http.Client{Transport: newBaseTransport(""), Timeout: defaultProbeTimeout},
		nowFn:                func() time.Time { return time.Now().UTC() },
		refreshSkew:          defaultRefreshSkew,
		probeTimeout:         defaultProbeTimeout,
		failoverThreshold:    90,
		config:               make(map[string]any),
		tokens:               make(map[string]TokenRecord),
		quotas:               make(map[string]QuotaSnapshot),
		probeCreds:           make(map[string]map[string]any),
		poolStrategy:         StrategyStickyLow,
		poolAccounts:         make(map[string]PoolAccount),
		poolGroups:           make(map[string]PoolGroup),
		stickySessions:       make(map[string]string),
		refreshInFlight:      make(map[string]*poolRefreshCall),
		importDraftTag:       "default",
		importDraftProxySel:  proxySelDirect,
		pkceDraftTag:         "default",
		pkceDraftProxySel:    proxySelDirect,
		groupDraftProxySel:   proxySelDirect,
		groupDraftTone:       "accent",
		exportFormat:         ExportFormatSub2API,
		exportIncludeProxies: true,
		selectedExportIDs:    make(map[string]bool),
	}
}

// Handler wires ProviderAdapter, UIHandler, CronHandler, and lifecycle hooks into sidecar.Serve.
func (p *Plugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Provider: p,
		UI:       p,
		Cron:     p,
		OnInit:   p.onInit,
		OnHealth: func(_ context.Context) error { return nil },
	}
}

func (p *Plugin) onInit(ctx context.Context, host *sidecar.HostClient, config map[string]any) error {
	p.mu.Lock()
	for k, v := range config {
		p.config[k] = v
	}
	if sec, ok := asInt(config["refresh_skew_seconds"]); ok && sec > 0 && sec <= 3600 {
		p.refreshSkew = time.Duration(sec) * time.Second
	}
	if thr, ok := asFloat64(config["auto_failover_threshold_pct"]); ok && thr > 0 && thr <= 100 {
		p.failoverThreshold = thr
	}
	// Reset cached cipher key on re-init so newly provided Vault secrets take effect immediately.
	p.poolKey = nil
	p.mu.Unlock()

	p.ensurePoolLoaded(ctx, host)

	if host != nil {
		if raw, _, found, err := host.KVGet(ctx, kvCollectionQuotas, "latest"); err == nil && found {
			var snap QuotaSnapshot
			if err := json.Unmarshal(raw, &snap); err == nil && snap.ProviderID != "" {
				p.mu.Lock()
				p.quotas[snap.ProviderID] = snap
				p.lastProvID = snap.ProviderID
				p.mu.Unlock()
			}
		}
	}
	return nil
}

// EnsureValidToken checks KV/in-memory token state against expiry + refresh skew,
// calls the OAuth refresh endpoint automatically when expired/expiring, and caches
// the refreshed TokenRecord in HostClient KV.
func (p *Plugin) EnsureValidToken(
	ctx context.Context,
	host *sidecar.HostClient,
	providerID string,
	platform string,
	creds map[string]any,
	forceRefresh bool,
) (TokenRecord, bool, error) {
	if providerID == "" {
		providerID = "oauth-default"
	}
	now := p.nowFn()
	p.mu.RLock()
	skew := p.refreshSkew
	cachedMem, hasMem := p.tokens[providerID]
	p.mu.RUnlock()

	var rec TokenRecord
	var loaded bool

	// 1. Prefer HostClient KV cache (survives sidecar restarts).
	if host != nil {
		if raw, _, found, err := host.KVGet(ctx, kvCollectionTokens, providerID); err == nil && found {
			if err := json.Unmarshal(raw, &rec); err == nil && (rec.AccessToken != "" || rec.RefreshToken != "") {
				loaded = true
			}
		}
	}
	if !loaded && hasMem {
		rec = cachedMem
		loaded = true
	}

	// 2. Merge credentials passed by the host (never clobbering a fresher cached token).
	credTok := parseTokenFromCreds(creds, now)
	if !loaded {
		rec = credTok
	} else {
		if rec.RefreshToken == "" && credTok.RefreshToken != "" {
			rec.RefreshToken = credTok.RefreshToken
		}
		if rec.AccessToken == "" && credTok.AccessToken != "" {
			rec.AccessToken = credTok.AccessToken
			if rec.ExpiresAt.IsZero() {
				rec.ExpiresAt = credTok.ExpiresAt
			}
		}
		if !credTok.ExpiresAt.IsZero() && credTok.ExpiresAt.After(rec.ExpiresAt) && credTok.AccessToken != "" {
			rec.AccessToken = credTok.AccessToken
			rec.ExpiresAt = credTok.ExpiresAt
		}
	}

	expiredOrSoon := rec.AccessToken == "" || (!rec.ExpiresAt.IsZero() && !rec.ExpiresAt.After(now.Add(skew)))
	if !forceRefresh && !expiredOrSoon {
		p.cacheToken(ctx, host, providerID, rec)
		return rec, false, nil
	}

	if rec.RefreshToken == "" {
		if rec.AccessToken != "" && !forceRefresh {
			p.cacheToken(ctx, host, providerID, rec)
			return rec, false, nil
		}
		return TokenRecord{}, false, errors.New("provider-oauth: access token expired and no refresh_token configured")
	}

	preset, ok := oauthPresets[normalizePlatform(platform)]
	if !ok {
		preset = oauthPresets[PlatformAnthropicOAuth]
	}
	tokenURL := nonEmpty(stringVal(creds, "token_url"), preset.TokenURL)
	refreshed, err := p.callRefreshEndpoint(ctx, tokenURL, rec.RefreshToken, creds)
	if err != nil {
		return TokenRecord{}, false, err
	}
	if refreshed.RefreshToken == "" {
		refreshed.RefreshToken = rec.RefreshToken
	}
	refreshed.UpdatedAt = now
	p.cacheToken(ctx, host, providerID, refreshed)
	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("refreshed OAuth token for provider=%s platform=%s expires_at=%s", providerID, platform, refreshed.ExpiresAt.Format(time.RFC3339)))
	}
	return refreshed, true, nil
}

func (p *Plugin) callRefreshEndpoint(ctx context.Context, tokenURL, refreshToken string, creds map[string]any) (TokenRecord, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	if cid := stringVal(creds, "client_id"); cid != "" {
		form.Set("client_id", cid)
	}
	if csec := stringVal(creds, "client_secret"); csec != "" {
		form.Set("client_secret", csec)
	}
	if scope := stringVal(creds, "scope"); scope != "" {
		form.Set("scope", scope)
	}

	reqCtx, cancel := context.WithTimeout(ctx, p.probeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return TokenRecord{}, fmt.Errorf("provider-oauth: build refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	client := p.httpClientForProbe(stringVal(creds, "proxy_url"), p.probeTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return TokenRecord{}, fmt.Errorf("provider-oauth: token refresh request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
	if err != nil {
		return TokenRecord{}, fmt.Errorf("provider-oauth: read refresh response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return TokenRecord{}, fmt.Errorf("provider-oauth: token refresh HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		TokenType    string `json:"token_type"`
		Scope        string `json:"scope"`
		ExpiresIn    int64  `json:"expires_in"`
		ExpiresAt    string `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return TokenRecord{}, fmt.Errorf("provider-oauth: decode refresh response: %w", err)
	}
	if strings.TrimSpace(payload.AccessToken) == "" {
		return TokenRecord{}, errors.New("provider-oauth: token refresh returned empty access_token")
	}

	now := p.nowFn()
	var exp time.Time
	if payload.ExpiresIn > 0 {
		exp = now.Add(time.Duration(payload.ExpiresIn) * time.Second)
	} else if payload.ExpiresAt != "" {
		if parsed, ok := parseTimeFlexible(payload.ExpiresAt); ok {
			exp = parsed
		}
	}
	if exp.IsZero() {
		exp = now.Add(1 * time.Hour)
	}

	return TokenRecord{
		AccessToken:  payload.AccessToken,
		RefreshToken: payload.RefreshToken,
		IDToken:      payload.IDToken,
		TokenType:    nonEmpty(payload.TokenType, "Bearer"),
		Scope:        payload.Scope,
		ExpiresAt:    exp,
		UpdatedAt:    now,
	}, nil
}

func (p *Plugin) cacheToken(ctx context.Context, host *sidecar.HostClient, providerID string, rec TokenRecord) {
	p.mu.Lock()
	p.tokens[providerID] = rec
	p.mu.Unlock()

	if host != nil {
		if b, err := json.Marshal(rec); err == nil {
			ttl := 24 * time.Hour
			if !rec.ExpiresAt.IsZero() {
				if rem := time.Until(rec.ExpiresAt); rem > 0 {
					ttl = rem + 24*time.Hour
				}
			}
			_, _ = host.KVPut(ctx, kvCollectionTokens, providerID, b, nil, ttl)
		}
	}
}

// InvokeStream ensures a fresh OAuth Bearer token, dispatches the request to the
// upstream OAuth platform (or internal multi-account pool), and emits canonical IREvent frames.
func (p *Plugin) InvokeStream(ctx context.Context, req sidecar.ProviderInvokeRequest, stream *sidecar.StreamEmitter) error {
	platform := normalizePlatform(req.Platform)
	preset, ok := oauthPresets[platform]
	if !ok {
		return fmt.Errorf("provider-oauth: unsupported platform %q", req.Platform)
	}
	host := sidecar.HostFromContext(ctx)

	if p.shouldUseInternalPool(ctx, host, platform, req.Credentials) {
		return p.invokePoolStream(ctx, host, req, stream)
	}

	tok, _, err := p.EnsureValidToken(ctx, host, req.ProviderID, platform, req.Credentials, false)
	if err != nil {
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: "oauth_token_error",
			ErrorMsg:  err.Error(),
			Terminal:  true,
		})
		return err
	}

	baseURL := strings.TrimRight(nonEmpty(req.BaseURL, stringVal(req.Credentials, "base_url"), preset.BaseURL), "/")
	endpoint := joinEndpoint(baseURL, preset.InvokePath)

	var bodyBytes []byte
	switch preset.WireFormat {
	case "anthropic":
		payload, err := buildAnthropicPayload(req.Request)
		if err != nil {
			return err
		}
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("provider-oauth: marshal anthropic payload: %w", err)
		}
	case "codex_responses":
		payload, err := buildCodexResponsesPayload(req.Request)
		if err != nil {
			return err
		}
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("provider-oauth: marshal codex responses payload: %w", err)
		}
	default:
		payload, err := buildOpenAIPayload(req.Request)
		if err != nil {
			return err
		}
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("provider-oauth: marshal openai payload: %w", err)
		}
	}

	accountID := nonEmpty(stringVal(req.Credentials, "account_id"), stringVal(req.Credentials, "chatgpt_account_id"))
	if accountID == "" && platform == PlatformOpenAICodexOAuth {
		meta := parseOpenAIJWTMeta(tok.IDToken, tok.AccessToken)
		accountID = meta.AccountID
	}

	client := p.httpClientForStream(req.ProxyURL)

	doAttempt := func(accessToken string) (*http.Response, error) {
		return p.sendUpstreamAttempt(ctx, client, endpoint, platform, preset.WireFormat, accessToken, accountID, req, bodyBytes)
	}

	resp, err := doAttempt(tok.AccessToken)
	if err != nil {
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: "upstream_network_error",
			ErrorMsg:  err.Error(),
			Terminal:  true,
		})
		return fmt.Errorf("provider-oauth: upstream call failed: %w", err)
	}

	// Retry once on 401 by forcing an OAuth token refresh before any events are emitted.
	if resp.StatusCode == http.StatusUnauthorized && tok.RefreshToken != "" {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		_ = resp.Body.Close()
		if refreshed, _, rErr := p.EnsureValidToken(ctx, host, req.ProviderID, platform, req.Credentials, true); rErr == nil {
			tok = refreshed
			resp, err = doAttempt(tok.AccessToken)
			if err != nil {
				_ = stream.Emit(sidecar.IREvent{
					Kind:      sidecar.EventError,
					ErrorCode: "upstream_network_error",
					ErrorMsg:  err.Error(),
					Terminal:  true,
				})
				return fmt.Errorf("provider-oauth: retry after refresh failed: %w", err)
			}
		} else {
			_ = stream.Emit(sidecar.IREvent{
				Kind:      sidecar.EventError,
				ErrorCode: "oauth_refresh_failed",
				ErrorMsg:  rErr.Error(),
				Terminal:  true,
			})
			return rErr
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		msg := strings.TrimSpace(string(errBody))
		if msg == "" {
			msg = resp.Status
		}
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: fmt.Sprintf("http_%d", resp.StatusCode),
			ErrorMsg:  msg,
			Terminal:  true,
		})
		return fmt.Errorf("provider-oauth: upstream HTTP %d: %s", resp.StatusCode, msg)
	}

	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("invoke platform=%s provider=%s model=%s stream=%v", platform, req.ProviderID, req.Request.Model, req.Request.Stream))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	switch preset.WireFormat {
	case "anthropic":
		if strings.Contains(ct, "text/event-stream") || req.Request.Stream {
			return consumeAnthropicOrOpenAISSE(resp.Body, req.Request.Model, stream)
		}
		return consumeAnthropicJSON(resp.Body, req.Request.Model, stream)
	case "codex_responses":
		if strings.Contains(ct, "text/event-stream") || req.Request.Stream {
			_, err := consumeCodexResponsesOrCompatSSE(resp.Body, req.Request.Model, stream)
			return err
		}
		_, err := consumeCodexResponsesOrCompatJSON(resp.Body, req.Request.Model, stream)
		return err
	default:
		if strings.Contains(ct, "text/event-stream") || req.Request.Stream {
			return consumeAnthropicOrOpenAISSE(resp.Body, req.Request.Model, stream)
		}
		return consumeOpenAIJSON(resp.Body, req.Request.Model, stream)
	}
}

// Probe ensures token freshness, queries the upstream quota/usage endpoint (or pooled accounts),
// updates KV-cached QuotaSnapshot telemetry, and returns normalized ProviderProbeResult.
func (p *Plugin) Probe(ctx context.Context, providerID string, creds map[string]any) (*sidecar.ProviderProbeResult, error) {
	if providerID == "" {
		providerID = p.lastProvID
	}
	platform := inferPlatform(providerID, creds)
	preset, ok := oauthPresets[platform]
	if !ok {
		preset = oauthPresets[PlatformAnthropicOAuth]
		platform = PlatformAnthropicOAuth
	}

	p.mu.Lock()
	p.probeCreds[providerID] = cloneMap(creds)
	p.probeCreds[providerID]["platform"] = platform
	timeout := p.probeTimeout
	p.mu.Unlock()

	host := sidecar.HostFromContext(ctx)
	if p.shouldUseInternalPool(ctx, host, platform, creds) {
		return p.probePool(ctx, host, providerID, platform, stringVal(creds, "pool_tag"))
	}
	start := time.Now()

	tok, refreshed, err := p.EnsureValidToken(ctx, host, providerID, platform, creds, false)
	if err != nil {
		return &sidecar.ProviderProbeResult{
			Healthy:   false,
			LatencyMs: maxInt(1, int(time.Since(start).Milliseconds())),
			Error:     err.Error(),
		}, nil
	}

	quotaURL := resolveQuotaURL(creds, preset)
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(probeCtx, http.MethodGet, quotaURL, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	httpReq.Header.Set("Accept", "application/json")
	if preset.WireFormat == "anthropic" {
		httpReq.Header.Set("anthropic-version", "2023-06-01")
	}

	client := p.httpClientForProbe(stringVal(creds, "proxy_url"), timeout)
	resp, err := client.Do(httpReq)
	if err != nil {
		return &sidecar.ProviderProbeResult{
			Healthy:   false,
			LatencyMs: maxInt(1, int(time.Since(start).Milliseconds())),
			Error:     err.Error(),
		}, nil
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
	latencyMs := maxInt(1, int(time.Since(start).Milliseconds()))

	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return &sidecar.ProviderProbeResult{
			Healthy:   false,
			LatencyMs: latencyMs,
			Error:     fmt.Sprintf("HTTP %d: %s", resp.StatusCode, msg),
		}, nil
	}

	prev := p.quotaFor(ctx, providerID)
	snap := parseQuotaResponse(providerID, platform, body, resp.Header, prev, tok, latencyMs, preset, p.nowFn())
	p.saveQuota(ctx, host, snap)

	return &sidecar.ProviderProbeResult{
		Healthy:       true,
		LatencyMs:     latencyMs,
		BalanceText:   snap.BalanceText,
		WindowUsedPct: snap.WindowUsedPct,
		Models:        snap.Models,
		Extra: map[string]any{
			"platform":          platform,
			"token_refreshed":   refreshed,
			"auto_refresh_text": snap.AutoRefreshText,
			"auto_failover":     snap.AutoFailover,
			"remaining_usd":     snap.RemainingUSD,
		},
	}, nil
}

// RenderView implements sidecar.UIHandler for both the full OAuth Pool console page
// and Mockup 02 provider slots in pure Meso SDUI.
func (p *Plugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	if req.Kind == "page" || strings.Contains(req.ViewID, "pool") || req.SlotID == "" {
		if req.SlotID == "" && (req.Kind == "page" || strings.Contains(req.ViewID, "pool")) {
			return p.renderPoolPage(ctx)
		}
	}

	provID := nonEmpty(req.ContextID, p.defaultProvID())
	snap := p.quotaFor(ctx, provID)

	switch req.SlotID {
	case sdui.SlotProvidersRowBadges:
		row := buildRowBadges(snap)
		return sdui.Response(&row), nil

	case sdui.SlotProvidersRowActions:
		btn := sdui.Button("测速", "speedtest_provider", sdui.ToneNeutral).WithID("oauth-btn-speedtest")
		return sdui.Response(&btn), nil

	case sdui.SlotProvidersDetailTabs:
		card := buildQuotaMonitorTab(snap)
		return sdui.Response(&card), nil

	default:
		card := buildQuotaMonitorTab(snap)
		return sdui.Response(&card), nil
	}
}

// HandleEvent processes OAuth Pool page interactions as well as provider slot actions.
func (p *Plugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	if strings.HasPrefix(ev.ActionID, "pool_") || strings.Contains(ev.ViewID, "pool") {
		return p.handlePoolEvent(ctx, host, ev)
	}
	provID := nonEmpty(ev.ContextID, p.defaultProvID())
	snap := p.quotaFor(ctx, provID)

	switch ev.ActionID {
	case "toggle_auto_failover":
		nextVal := !snap.AutoFailover
		if ev.FormValues != nil {
			if b, ok := asBool(ev.FormValues["auto_failover"]); ok {
				nextVal = b
			} else if b, ok := asBool(ev.FormValues["auto_failover_backup"]); ok {
				nextVal = b
			}
		}
		snap.AutoFailover = nextVal
		snap.UpdatedAt = p.nowFn()
		p.saveQuota(ctx, host, snap)
		if host != nil {
			_, _ = host.KVPut(ctx, kvCollectionPrefs, "auto_failover:"+provID, []byte(strconv.FormatBool(nextVal)), nil, 0)
			_ = host.Log(ctx, "info", fmt.Sprintf("set auto_failover=%v provider=%s", nextVal, provID))
		}
		card := buildQuotaMonitorTab(snap)
		toastText := "已开启低额度自动切换至备用渠道"
		toastTone := sdui.ToneSuccess
		if !nextVal {
			toastText = "已关闭低额度自动切换至备用渠道"
			toastTone = sdui.ToneNeutral
		}
		return sdui.Response(&card).
			WithToast(toastText, toastTone).
			WithRefresh("providers"), nil

	case "refresh_quota", "speedtest_provider":
		creds := p.resolveProbeCreds(provID, ev.FormValues)
		var toastText string
		var toastTone sdui.Tone

		if hasLiveProbeEndpoint(creds) {
			res, err := p.Probe(ctx, provID, creds)
			if err != nil {
				toastText = "用量刷新失败: " + err.Error()
				toastTone = sdui.ToneDanger
			} else if !res.Healthy {
				toastText = "探测异常: " + nonEmpty(res.Error, "上游不可达")
				toastTone = sdui.ToneWarning
			} else if ev.ActionID == "speedtest_provider" {
				toastText = fmt.Sprintf("测速完成 · %s · %s", sdui.FormatDurationIntMs(int64(res.LatencyMs)), res.BalanceText)
				toastTone = sdui.ToneSuccess
			} else {
				toastText = fmt.Sprintf("用量已刷新 · %s (5h 窗口 %.0f%%)", res.BalanceText, res.WindowUsedPct)
				toastTone = sdui.ToneSuccess
			}
		} else {
			snap.UpdatedAt = p.nowFn()
			p.saveQuota(ctx, host, snap)
			if ev.ActionID == "speedtest_provider" {
				toastText = fmt.Sprintf("测速完成 · %s · %s", sdui.FormatDurationIntMs(int64(snap.LatencyMs)), snap.BalanceText)
			} else {
				toastText = fmt.Sprintf("已刷新额度监控 · %s (5h 窗口 %.0f%%)", snap.BalanceText, snap.WindowUsedPct)
			}
			toastTone = sdui.ToneSuccess
		}

		updated := p.quotaFor(ctx, provID)
		card := buildQuotaMonitorTab(updated)
		if host != nil {
			_ = host.EmitUIDelta(sdui.NodeDelta{
				TargetNodeID: "oauth-quota-card",
				Op:           "replace",
				Node:         &card,
			})
		}
		return sdui.Response(&card).
			WithToast(toastText, toastTone).
			WithRefresh("providers"), nil

	case "export_diagnostics":
		diagReport := map[string]any{
			"plugin_id":         PluginID,
			"provider_id":       snap.ProviderID,
			"platform":          snap.Platform,
			"healthy":           snap.Healthy,
			"latency_ms":        snap.LatencyMs,
			"window_used_pct":   snap.WindowUsedPct,
			"remaining_usd":     snap.RemainingUSD,
			"auto_refresh":      snap.AutoRefreshText,
			"auto_failover":     snap.AutoFailover,
			"tokens_redacted":   true,
			"exported_at":       p.nowFn().Format(time.RFC3339),
		}
		diagBytes, _ := json.MarshalIndent(diagReport, "", "  ")
		snap.LastDiagnostic = string(diagBytes)
		snap.UpdatedAt = p.nowFn()
		p.saveQuota(ctx, host, snap)
		if host != nil {
			_, _ = host.KVPut(ctx, kvCollectionDiag, provID, diagBytes, nil, 24*time.Hour)
			_ = host.Log(ctx, "info", fmt.Sprintf("exported redacted OAuth diagnostics for provider=%s", provID))
		}
		card := buildQuotaMonitorTab(snap)
		return sdui.Response(&card).
			WithToast("已导出 OAuth 诊断报告（凭据已自动脱敏）", sdui.ToneSuccess), nil

	default:
		card := buildQuotaMonitorTab(snap)
		return sdui.Response(&card).WithToast("未知操作: "+ev.ActionID, sdui.ToneWarning), nil
	}
}

// GetPatches declares the v1:table:providers insert_column patch adding "窗口余量".
func (p *Plugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	patch := sdui.TableInsertColumnPatch(
		"oauth-providers-window-col",
		"v1:table:providers",
		"health",
		sdui.TableColumnSpec{
			ID:       "window_remaining",
			TitleZh:  "窗口余量",
			TitleEn:  "Window Remaining",
			Width:    110,
			Renderer: "slot:providers.row.badges",
		},
	)
	patch.PluginID = PluginID
	patch.Priority = 10
	patch.Description = "在提供商列表插入 OAuth 5 小时窗口余量列"
	return []sdui.UIPatch{patch}, nil
}

// RunCron executes scheduled non-reentrant background quota/token refreshes.
func (p *Plugin) RunCron(ctx context.Context, taskName string) error {
	host := sidecar.HostFromContext(ctx)
	if taskName != "refresh_oauth_quotas" {
		return nil
	}
	p.mu.RLock()
	targets := make(map[string]map[string]any, len(p.probeCreds))
	for id, c := range p.probeCreds {
		targets[id] = cloneMap(c)
	}
	p.mu.RUnlock()

	refreshedCount := 0
	for id, creds := range targets {
		if hasLiveProbeEndpoint(creds) {
			if _, err := p.Probe(ctx, id, creds); err == nil {
				refreshedCount++
			}
		}
	}
	// Also proactively refresh & probe all enabled accounts in the encrypted OAuth pool.
	for _, acct := range p.listPoolAccounts(ctx, host, "", "") {
		if !acct.Enabled {
			continue
		}
		if _, err := p.probePoolAccount(ctx, host, acct.ID); err == nil {
			refreshedCount++
		}
	}
	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("cron %s completed refreshed=%d", taskName, refreshedCount))
	}
	return nil
}

func buildRowBadges(snap QuotaSnapshot) sdui.UINode {
	if !snap.Healthy && snap.BalanceText == "" && snap.RemainingUSD == 0 && snap.WindowUsedPct == 0 {
		return sdui.Row(
			sdui.StatusPill("待探测", sdui.ToneNeutral).WithID("oauth-balance-pill"),
		).WithID("oauth-row-badges").WithProp("gap", 6)
	}
	tone := sdui.ToneAccent
	if snap.WindowUsedPct >= 85 {
		tone = sdui.ToneWarning
	}
	balanceLabel := nonEmpty(snap.BalanceText, fmt.Sprintf("余额 $%.2f", snap.RemainingUSD))
	windowLabel := nonEmpty(snap.WindowPillText, fmt.Sprintf("5h 窗口 %.0f%%", snap.WindowUsedPct))
	return sdui.Row(
		sdui.StatusPill(balanceLabel, tone).WithID("oauth-balance-pill"),
		sdui.Badge(windowLabel, tone).WithID("oauth-window-pill"),
	).WithID("oauth-row-badges").WithProp("gap", 6)
}

func buildQuotaMonitorTab(snap QuotaSnapshot) sdui.UINode {
	labels := make([]string, 0, len(snap.Series6h))
	values := make([]float64, 0, len(snap.Series6h))
	series := make([]map[string]any, 0, len(snap.Series6h))
	for _, pt := range snap.Series6h {
		labels = append(labels, pt.Time)
		values = append(values, pt.Value)
		series = append(series, map[string]any{"t": pt.Time, "v": pt.Value})
	}

	windowVal := "—"
	balanceVal := "—"
	if snap.Healthy || !snap.UpdatedAt.IsZero() {
		windowVal = fmt.Sprintf("%.0f%%", snap.WindowUsedPct)
		balanceVal = fmt.Sprintf("$%.2f", snap.RemainingUSD)
	}

	children := []sdui.UINode{
		sdui.Badge("由插件 mytoken-provider-oauth 经 Meso SDUI 注入", sdui.ToneNeutral).WithID("oauth-caption-badge"),
		sdui.KeyValueRow("5 小时窗口用量", windowVal).WithID("oauth-kv-window"),
		sdui.KeyValueRow("剩余额度", balanceVal).WithID("oauth-kv-balance"),
		sdui.KeyValueRow("自动续期状态", nonEmpty(snap.AutoRefreshText, "未探测")).WithID("oauth-kv-refresh"),
	}
	if len(series) > 0 {
		children = append(children,
			sdui.Chart("area", "6 小时窗口用量趋势", series).
				WithID("oauth-chart-6h").
				WithTone(sdui.ToneAccent).
				WithProp("labels", labels).
				WithProp("values", values).
				WithProp("height", 132),
		)
	} else {
		children = append(children,
			sdui.Text("暂无实时配额采样数据，点击「立即刷新用量」执行上游探测。").WithProp("muted", true),
		)
	}
	children = append(children,
		sdui.Divider(),
		sdui.SettingRow(
			"低额度自动切换至备用渠道",
			"当 5 小时窗口接近上限或剩余额度偏低时自动切往备用渠道",
			sdui.Switch("auto_failover", snap.AutoFailover).
				WithID("oauth-switch-failover").
				WithAction("toggle_auto_failover"),
		),
		sdui.Row(
			sdui.Button("立即刷新用量", "refresh_quota", sdui.ToneNeutral).WithID("oauth-btn-refresh"),
			sdui.Button("导出诊断", "export_diagnostics", sdui.ToneNeutral).WithID("oauth-btn-export"),
		).WithProp("gap", 8),
	)

	if snap.LastDiagnostic != "" {
		children = append(children,
			sdui.Divider(),
			sdui.Markdown("```json\n"+snap.LastDiagnostic+"\n```").WithID("oauth-diag-preview"),
		)
	}

	return sdui.MesoCard("额度监控",
		sdui.Column(children...).WithProp("gap", 10),
	).WithID("oauth-quota-card")
}

func emptyQuotaSnapshot(providerID, platform string) QuotaSnapshot {
	return QuotaSnapshot{
		ProviderID: providerID,
		Platform:   platform,
	}
}

func parseQuotaResponse(
	providerID string,
	platform string,
	body []byte,
	hdr http.Header,
	prev QuotaSnapshot,
	tok TokenRecord,
	latencyMs int,
	preset OAuthPlatformPreset,
	now time.Time,
) QuotaSnapshot {
	snap := prev
	snap.ProviderID = providerID
	snap.Platform = platform
	snap.LatencyMs = latencyMs
	snap.Healthy = true
	snap.TokenExpiresAt = tok.ExpiresAt
	snap.AutoRefreshText = formatAutoRefresh(tok.ExpiresAt, now)
	snap.UpdatedAt = now

	var parsed struct {
		BalanceText string       `json:"balance_text"`
		Models      []string     `json:"models"`
		Series6h    []QuotaPoint `json:"series_6h"`
		Data        []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	var rawMap map[string]any
	if err := json.Unmarshal(body, &rawMap); err == nil {
		if v, ok := asFloat64(rawMap["window_used_pct"]); ok {
			snap.WindowUsedPct = v
		} else if fiveHr, ok := rawMap["five_hour"].(map[string]any); ok {
			if util, ok := asFloat64(fiveHr["utilization"]); ok {
				if util <= 1.0 && util > 0 {
					util *= 100
				}
				snap.WindowUsedPct = util
			}
		}
		if v, ok := asFloat64(rawMap["remaining_usd"]); ok {
			snap.RemainingUSD = v
		} else if v, ok := asFloat64(rawMap["balance_usd"]); ok {
			snap.RemainingUSD = v
		}
	}
	if err := json.Unmarshal(body, &parsed); err == nil {
		if parsed.BalanceText != "" {
			snap.BalanceText = parsed.BalanceText
		} else {
			snap.BalanceText = fmt.Sprintf("余额 $%.2f", snap.RemainingUSD)
		}
		if len(parsed.Series6h) > 0 {
			snap.Series6h = parsed.Series6h
		} else {
			// Append/roll latest real sampled point into 6h trend series (cap at 7 points).
			if len(snap.Series6h) >= 7 {
				snap.Series6h = snap.Series6h[len(snap.Series6h)-6:]
			}
			snap.Series6h = append(snap.Series6h, QuotaPoint{
				Time:  now.Format("15:04"),
				Value: snap.WindowUsedPct,
			})
		}
		if len(parsed.Models) > 0 {
			snap.Models = parsed.Models
		} else if len(parsed.Data) > 0 {
			ms := make([]string, 0, len(parsed.Data))
			for _, d := range parsed.Data {
				if d.ID != "" {
					ms = append(ms, d.ID)
				}
			}
			snap.Models = ms
		}
	}

	// Support ChatGPT/Codex /backend-api/wham/usage JSON payloads & x-codex-* headers.
	if plan, pPct, _, _, _, okWham := parseWhamUsageResponse(body, now); okWham {
		snap.WindowUsedPct = pPct
		if snap.BalanceText == "" || snap.BalanceText == "余额 $0.00" {
			snap.BalanceText = formatPlanBadge(plan)
		}
	}
	if hq := extractCodexHeaderQuota(hdr, now); hq.HasPrimary {
		snap.WindowUsedPct = hq.PrimaryUsedPct
	}

	// Fallback: derive window utilization from rate-limit headers if present.
	if remStr := hdr.Get("anthropic-ratelimit-tokens-remaining"); remStr != "" {
		if limStr := hdr.Get("anthropic-ratelimit-tokens-limit"); limStr != "" {
			rem, err1 := strconv.ParseFloat(remStr, 64)
			lim, err2 := strconv.ParseFloat(limStr, 64)
			if err1 == nil && err2 == nil && lim > 0 {
				snap.WindowUsedPct = (1.0 - rem/lim) * 100.0
			}
		}
	}

	if snap.BalanceText == "" {
		snap.BalanceText = fmt.Sprintf("余额 $%.2f", snap.RemainingUSD)
	}
	snap.WindowPillText = fmt.Sprintf("5h 窗口 %.0f%%", snap.WindowUsedPct)
	if len(snap.Models) == 0 {
		snap.Models = append([]string(nil), preset.DefaultModels...)
	}
	return snap
}

func formatAutoRefresh(expiresAt, now time.Time) string {
	if expiresAt.IsZero() {
		return "正常 (自动托管)"
	}
	rem := expiresAt.Sub(now)
	if rem <= 0 {
		return "待续期"
	}
	if rem >= time.Hour {
		return fmt.Sprintf("正常 (%dh 后)", int(rem.Hours()))
	}
	mins := int(rem.Minutes())
	if mins < 1 {
		mins = 1
	}
	return fmt.Sprintf("正常 (%dm 后)", mins)
}

func (p *Plugin) saveQuota(ctx context.Context, host *sidecar.HostClient, snap QuotaSnapshot) {
	p.mu.Lock()
	p.quotas[snap.ProviderID] = snap
	p.lastProvID = snap.ProviderID
	p.mu.Unlock()

	if host != nil {
		if b, err := json.Marshal(snap); err == nil {
			_, _ = host.KVPut(ctx, kvCollectionQuotas, snap.ProviderID, b, nil, 24*time.Hour)
			_, _ = host.KVPut(ctx, kvCollectionQuotas, "latest", b, nil, 24*time.Hour)
		}
	}
}

func (p *Plugin) quotaFor(ctx context.Context, providerID string) QuotaSnapshot {
	host := sidecar.HostFromContext(ctx)
	if host != nil && providerID != "" {
		if raw, _, found, err := host.KVGet(ctx, kvCollectionQuotas, providerID); err == nil && found {
			var snap QuotaSnapshot
			if err := json.Unmarshal(raw, &snap); err == nil && snap.ProviderID != "" {
				// Overlay saved auto_failover preference if present.
				if pref, _, pFound, pErr := host.KVGet(ctx, kvCollectionPrefs, "auto_failover:"+providerID); pErr == nil && pFound {
					if b, err := strconv.ParseBool(strings.TrimSpace(string(pref))); err == nil {
						snap.AutoFailover = b
					}
				}
				p.mu.Lock()
				p.quotas[providerID] = snap
				p.mu.Unlock()
				return snap
			}
		}
	}

	p.mu.RLock()
	if snap, ok := p.quotas[providerID]; ok {
		p.mu.RUnlock()
		return snap
	}
	if snap, ok := p.quotas[p.lastProvID]; ok {
		p.mu.RUnlock()
		snap.ProviderID = nonEmpty(providerID, snap.ProviderID)
		return snap
	}
	p.mu.RUnlock()
	return emptyQuotaSnapshot(providerID, PlatformAnthropicOAuth)
}

func (p *Plugin) defaultProvID() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.lastProvID
}

func (p *Plugin) resolveProbeCreds(provID string, formValues map[string]any) map[string]any {
	out := make(map[string]any)
	p.mu.RLock()
	for k, v := range p.config {
		out[k] = v
	}
	if saved, ok := p.probeCreds[provID]; ok {
		for k, v := range saved {
			out[k] = v
		}
	}
	p.mu.RUnlock()
	for _, key := range []string{"platform", "base_url", "quota_url", "token_url", "access_token", "refresh_token", "client_id", "proxy_url"} {
		if val, ok := formValues[key]; ok && val != nil {
			out[key] = val
		}
	}
	return out
}

func hasLiveProbeEndpoint(creds map[string]any) bool {
	return stringVal(creds, "quota_url") != "" || stringVal(creds, "base_url") != "" || stringVal(creds, "access_token") != "" || stringVal(creds, "refresh_token") != ""
}

func resolveQuotaURL(creds map[string]any, preset OAuthPlatformPreset) string {
	if u := strings.TrimSpace(stringVal(creds, "quota_url")); u != "" {
		return u
	}
	if base := strings.TrimSpace(stringVal(creds, "base_url")); base != "" {
		return joinEndpoint(base, "/api/oauth/usage")
	}
	return preset.QuotaURL
}

func parseTokenFromCreds(creds map[string]any, now time.Time) TokenRecord {
	rec := TokenRecord{
		AccessToken:  nonEmpty(stringVal(creds, "access_token"), stringVal(creds, "token")),
		RefreshToken: stringVal(creds, "refresh_token"),
		TokenType:    nonEmpty(stringVal(creds, "token_type"), "Bearer"),
		Scope:        stringVal(creds, "scope"),
		UpdatedAt:    now,
	}
	if rawExp, ok := creds["expires_at"]; ok && rawExp != nil {
		switch tv := rawExp.(type) {
		case string:
			if t, ok := parseTimeFlexible(tv); ok {
				rec.ExpiresAt = t
			}
		case float64:
			rec.ExpiresAt = time.Unix(int64(tv), 0).UTC()
		case int64:
			rec.ExpiresAt = time.Unix(tv, 0).UTC()
		case int:
			rec.ExpiresAt = time.Unix(int64(tv), 0).UTC()
		}
	} else if expIn, ok := asInt(creds["expires_in"]); ok && expIn != 0 {
		rec.ExpiresAt = now.Add(time.Duration(expIn) * time.Second)
	}
	return rec
}

func buildAnthropicPayload(req sidecar.IRRequest) (map[string]any, error) {
	if strings.TrimSpace(req.Model) == "" {
		return nil, errors.New("provider-oauth: request model is required")
	}
	maxTokens := 4096
	var sampling struct {
		MaxTokens     *int     `json:"max_tokens,omitempty"`
		Temperature   *float64 `json:"temperature,omitempty"`
		TopP          *float64 `json:"top_p,omitempty"`
		StopSequences []string `json:"stop_sequences,omitempty"`
	}
	if len(req.Sampling) > 0 && !bytes.Equal(bytes.TrimSpace(req.Sampling), []byte("null")) {
		if err := json.Unmarshal(req.Sampling, &sampling); err == nil && sampling.MaxTokens != nil && *sampling.MaxTokens > 0 {
			maxTokens = *sampling.MaxTokens
		}
	}

	var sysParts []string
	for _, sp := range req.System {
		if sp.Text != "" {
			sysParts = append(sysParts, sp.Text)
		}
	}

	msgs := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "system" || role == "developer" {
			if txt := joinTextParts(m.Parts); txt != "" {
				sysParts = append(sysParts, txt)
			}
			continue
		}
		if role == "tool" {
			role = "user"
		}
		if role != "assistant" {
			role = "user"
		}
		blocks := make([]map[string]any, 0, len(m.Parts))
		for _, pt := range m.Parts {
			switch pt.Kind {
			case sidecar.PartText:
				blocks = append(blocks, map[string]any{"type": "text", "text": pt.Text})
			case sidecar.PartToolResult:
				var tr struct {
					CallID  string           `json:"call_id"`
					Content []sidecar.IRPart `json:"content"`
					IsError bool             `json:"is_error"`
				}
				if err := json.Unmarshal(pt.ToolRes, &tr); err == nil {
					blocks = append(blocks, map[string]any{
						"type":        "tool_result",
						"tool_use_id": tr.CallID,
						"content":     joinTextParts(tr.Content),
						"is_error":    tr.IsError,
					})
				}
			}
		}
		if len(blocks) == 0 {
			blocks = append(blocks, map[string]any{"type": "text", "text": ""})
		}
		msgs = append(msgs, map[string]any{"role": role, "content": blocks})
	}

	payload := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTokens,
		"stream":     req.Stream,
		"messages":   msgs,
	}
	if len(sysParts) > 0 {
		payload["system"] = strings.Join(sysParts, "\n")
	}
	if sampling.Temperature != nil {
		payload["temperature"] = *sampling.Temperature
	}
	if sampling.TopP != nil {
		payload["top_p"] = *sampling.TopP
	}
	if len(sampling.StopSequences) > 0 {
		payload["stop_sequences"] = sampling.StopSequences
	}
	return payload, nil
}

func buildOpenAIPayload(req sidecar.IRRequest) (map[string]any, error) {
	if strings.TrimSpace(req.Model) == "" {
		return nil, errors.New("provider-oauth: request model is required")
	}
	msgs := make([]map[string]any, 0, len(req.Messages)+1)
	if len(req.System) > 0 {
		if sys := joinTextParts(req.System); sys != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": sys})
		}
	}
	for _, m := range req.Messages {
		role := nonEmpty(m.Role, "user")
		msgs = append(msgs, map[string]any{
			"role":    role,
			"content": joinTextParts(m.Parts),
		})
	}
	payload := map[string]any{
		"model":    req.Model,
		"messages": msgs,
		"stream":   req.Stream,
	}
	if req.Stream {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	return payload, nil
}

func consumeAnthropicOrOpenAISSE(r io.Reader, fallbackModel string, stream *sidecar.StreamEmitter) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)

	started := false
	finishReason := sidecar.FinishStop
	var currentEvent string
	var openParts []int
	openSet := make(map[int]bool)
	var accUsage sidecar.IRUsage
	hasUsage := false

	ensureStarted := func(id, model string) error {
		if started {
			return nil
		}
		started = true
		return stream.EmitResponseStart(nonEmpty(id, "resp-oauth-stream"), nonEmpty(model, fallbackModel))
	}
	markOpen := func(idx int, kind sidecar.IRPartKind, callID, toolName string) error {
		if openSet[idx] {
			return nil
		}
		openSet[idx] = true
		openParts = append(openParts, idx)
		return stream.Emit(sidecar.IREvent{
			Kind:     sidecar.EventPartStart,
			Index:    idx,
			PartKind: kind,
			CallID:   callID,
			ToolName: toolName,
		})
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

		// Anthropic Messages SSE events.
		switch evType {
		case "message_start":
			var ms struct {
				Message struct {
					ID    string `json:"id"`
					Model string `json:"model"`
					Usage *struct {
						InputTokens              int64 `json:"input_tokens"`
						CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
						CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
					} `json:"usage"`
				} `json:"message"`
			}
			if err := json.Unmarshal([]byte(data), &ms); err == nil {
				if err := ensureStarted(ms.Message.ID, ms.Message.Model); err != nil {
					return err
				}
				if ms.Message.Usage != nil {
					accUsage.Input = ms.Message.Usage.InputTokens
					accUsage.CacheRead = ms.Message.Usage.CacheReadInputTokens
					accUsage.CacheWrite5m = ms.Message.Usage.CacheCreationInputTokens
					hasUsage = true
				}
			}
			continue

		case "content_block_start":
			var cbs struct {
				Index        int `json:"index"`
				ContentBlock struct {
					Type string `json:"type"`
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"content_block"`
			}
			if err := json.Unmarshal([]byte(data), &cbs); err == nil {
				if err := ensureStarted("", fallbackModel); err != nil {
					return err
				}
				pk := sidecar.PartText
				if cbs.ContentBlock.Type == "thinking" {
					pk = sidecar.PartReasoning
				} else if cbs.ContentBlock.Type == "tool_use" {
					pk = sidecar.PartToolCall
				}
				if err := markOpen(cbs.Index, pk, cbs.ContentBlock.ID, cbs.ContentBlock.Name); err != nil {
					return err
				}
			}
			continue

		case "content_block_delta":
			var cbd struct {
				Index int `json:"index"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					Thinking    string `json:"thinking"`
					PartialJSON string `json:"partial_json"`
				} `json:"delta"`
			}
			if err := json.Unmarshal([]byte(data), &cbd); err == nil {
				if err := ensureStarted("", fallbackModel); err != nil {
					return err
				}
				switch cbd.Delta.Type {
				case "text_delta":
					if err := markOpen(cbd.Index, sidecar.PartText, "", ""); err != nil {
						return err
					}
					if err := stream.EmitTextDelta(cbd.Index, cbd.Delta.Text); err != nil {
						return err
					}
				case "thinking_delta":
					if err := markOpen(cbd.Index, sidecar.PartReasoning, "", ""); err != nil {
						return err
					}
					if err := stream.Emit(sidecar.IREvent{
						Kind:      sidecar.EventPartDelta,
						Index:     cbd.Index,
						PartKind:  sidecar.PartReasoning,
						DeltaText: cbd.Delta.Thinking,
						Semantic:  true,
					}); err != nil {
						return err
					}
				case "input_json_delta":
					if err := markOpen(cbd.Index, sidecar.PartToolCall, "", ""); err != nil {
						return err
					}
					if err := stream.Emit(sidecar.IREvent{
						Kind:      sidecar.EventPartDelta,
						Index:     cbd.Index,
						PartKind:  sidecar.PartToolCall,
						DeltaArgs: cbd.Delta.PartialJSON,
						Semantic:  true,
					}); err != nil {
						return err
					}
				}
			}
			continue

		case "content_block_stop":
			var cbStop struct {
				Index int `json:"index"`
			}
			if err := json.Unmarshal([]byte(data), &cbStop); err == nil && openSet[cbStop.Index] {
				delete(openSet, cbStop.Index)
				if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: cbStop.Index}); err != nil {
					return err
				}
			}
			continue

		case "message_delta":
			var md struct {
				Delta struct {
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
				Usage *struct {
					OutputTokens int64 `json:"output_tokens"`
				} `json:"usage"`
			}
			if err := json.Unmarshal([]byte(data), &md); err == nil {
				if md.Delta.StopReason != "" {
					finishReason = mapFinishReason(md.Delta.StopReason)
				}
				if md.Usage != nil {
					accUsage.Output = md.Usage.OutputTokens
					hasUsage = true
				}
			}
			continue

		case "message_stop":
			break
		}

		// OpenAI-compatible SSE chunk fallback.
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
				return err
			}
			for _, ch := range oa.Choices {
				if ch.Delta.ReasoningContent != "" {
					if err := markOpen(0, sidecar.PartReasoning, "", ""); err != nil {
						return err
					}
					if err := stream.Emit(sidecar.IREvent{
						Kind:      sidecar.EventPartDelta,
						Index:     0,
						PartKind:  sidecar.PartReasoning,
						DeltaText: ch.Delta.ReasoningContent,
						Semantic:  true,
					}); err != nil {
						return err
					}
				}
				if ch.Delta.Content != "" {
					if err := markOpen(0, sidecar.PartText, "", ""); err != nil {
						return err
					}
					if err := stream.EmitTextDelta(0, ch.Delta.Content); err != nil {
						return err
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
		return fmt.Errorf("provider-oauth: read SSE stream: %w", err)
	}
	if err := ensureStarted("resp-oauth-stream", fallbackModel); err != nil {
		return err
	}
	for _, idx := range openParts {
		if openSet[idx] {
			delete(openSet, idx)
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: idx}); err != nil {
				return err
			}
		}
	}
	if hasUsage {
		if err := stream.EmitUsage(accUsage); err != nil {
			return err
		}
	}
	return stream.EmitResponseEnd(finishReason)
}

func consumeAnthropicJSON(r io.Reader, fallbackModel string, stream *sidecar.StreamEmitter) error {
	raw, err := io.ReadAll(io.LimitReader(r, maxSSELineBytes))
	if err != nil {
		return err
	}
	var resp struct {
		ID         string `json:"id"`
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage *struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	if err := stream.EmitResponseStart(nonEmpty(resp.ID, "resp-oauth-json"), nonEmpty(resp.Model, fallbackModel)); err != nil {
		return err
	}
	for i, blk := range resp.Content {
		if blk.Type == "text" && blk.Text != "" {
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: i, PartKind: sidecar.PartText}); err != nil {
				return err
			}
			if err := stream.EmitTextDelta(i, blk.Text); err != nil {
				return err
			}
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: i}); err != nil {
				return err
			}
		}
	}
	if resp.Usage != nil {
		if err := stream.EmitUsage(sidecar.IRUsage{Input: resp.Usage.InputTokens, Output: resp.Usage.OutputTokens}); err != nil {
			return err
		}
	}
	return stream.EmitResponseEnd(mapFinishReason(resp.StopReason))
}

func consumeOpenAIJSON(r io.Reader, fallbackModel string, stream *sidecar.StreamEmitter) error {
	raw, err := io.ReadAll(io.LimitReader(r, maxSSELineBytes))
	if err != nil {
		return err
	}
	var resp struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	if err := stream.EmitResponseStart(nonEmpty(resp.ID, "resp-oauth-json"), nonEmpty(resp.Model, fallbackModel)); err != nil {
		return err
	}
	finish := sidecar.FinishStop
	if len(resp.Choices) > 0 {
		ch := resp.Choices[0]
		if ch.FinishReason != "" {
			finish = mapFinishReason(ch.FinishReason)
		}
		if ch.Message.Content != "" {
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: 0, PartKind: sidecar.PartText}); err != nil {
				return err
			}
			if err := stream.EmitTextDelta(0, ch.Message.Content); err != nil {
				return err
			}
			if err := stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartEnd, Index: 0}); err != nil {
				return err
			}
		}
	}
	if resp.Usage != nil {
		if err := stream.EmitUsage(sidecar.IRUsage{Input: resp.Usage.PromptTokens, Output: resp.Usage.CompletionTokens}); err != nil {
			return err
		}
	}
	return stream.EmitResponseEnd(finish)
}

func (p *Plugin) httpClientForStream(proxyURL string) *http.Client {
	if strings.TrimSpace(proxyURL) == "" {
		return p.streamClient
	}
	return &http.Client{Transport: newBaseTransport(proxyURL)}
}

func (p *Plugin) httpClientForProbe(proxyURL string, timeout time.Duration) *http.Client {
	if strings.TrimSpace(proxyURL) == "" {
		return p.probeClient
	}
	return &http.Client{Transport: newBaseTransport(proxyURL), Timeout: timeout}
}

func newBaseTransport(proxyURL string) *http.Transport {
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
	}
	if strings.TrimSpace(proxyURL) != "" {
		if u, err := url.Parse(strings.TrimSpace(proxyURL)); err == nil && u.Scheme != "" {
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return tr
}

func joinEndpoint(baseURL, path string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if path == "" || strings.HasSuffix(b, path) {
		return b
	}
	if strings.HasPrefix(path, "/v1/") && strings.HasSuffix(b, "/v1") {
		path = strings.TrimPrefix(path, "/v1")
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return b + path
}

func normalizePlatform(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "anthropic_oauth", "claude_oauth", "anthropic", "claude":
		return PlatformAnthropicOAuth
	case "openai_codex_oauth", "codex_oauth", "openai_oauth", "openai", "chatgpt", "codex":
		return PlatformOpenAICodexOAuth
	case "gemini_oauth", "google_oauth", "gemini", "google":
		return PlatformGeminiOAuth
	case "antigravity_oauth", "antigravity":
		return PlatformAntigravityOAuth
	default:
		return s
	}
}

func inferPlatform(providerID string, creds map[string]any) string {
	if p := normalizePlatform(stringVal(creds, "platform")); p != "" {
		if _, ok := oauthPresets[p]; ok {
			return p
		}
	}
	hint := strings.ToLower(providerID + " " + stringVal(creds, "base_url"))
	switch {
	case strings.Contains(hint, "codex") || strings.Contains(hint, "openai"):
		return PlatformOpenAICodexOAuth
	case strings.Contains(hint, "antigravity"):
		return PlatformAntigravityOAuth
	case strings.Contains(hint, "gemini") || strings.Contains(hint, "google"):
		return PlatformGeminiOAuth
	default:
		return PlatformAnthropicOAuth
	}
}

func mapFinishReason(raw string) sidecar.FinishReason {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stop", "end_turn", "stop_sequence":
		return sidecar.FinishStop
	case "length", "max_tokens":
		return sidecar.FinishLength
	case "tool_calls", "tool_use":
		return sidecar.FinishToolCalls
	case "content_filter":
		return sidecar.FinishContentFilter
	case "refusal":
		return sidecar.FinishRefusal
	default:
		return sidecar.FinishStop
	}
}

func parseTimeFlexible(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	if sec, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(sec, 0).UTC(), true
	}
	return time.Time{}, false
}

func joinTextParts(parts []sidecar.IRPart) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Text != "" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func stringVal(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func asInt(v any) (int, bool) {
	switch tv := v.(type) {
	case int:
		return tv, true
	case int64:
		return int(tv), true
	case float64:
		return int(tv), true
	case json.Number:
		if n, err := tv.Int64(); err == nil {
			return int(n), true
		}
	}
	return 0, false
}

func asFloat64(v any) (float64, bool) {
	switch tv := v.(type) {
	case float64:
		return tv, true
	case int:
		return float64(tv), true
	case int64:
		return float64(tv), true
	case json.Number:
		if f, err := tv.Float64(); err == nil {
			return f, true
		}
	}
	return 0, false
}

func asBool(v any) (bool, bool) {
	switch tv := v.(type) {
	case bool:
		return tv, true
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(tv))
		return b, err == nil
	}
	return false, false
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func nonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
