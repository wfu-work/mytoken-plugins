package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

// PKCESession holds an in-progress OpenAI OAuth 2.0 + PKCE browser login session.
type PKCESession struct {
	State        string
	CodeVerifier string
	RedirectURI  string
	AuthorizeURL string
	TokenURL     string
	ClientID     string
	PoolTag      string
	ProxyID      string
	ProxyURL     string
	LabelHint    string
	CreatedAt    time.Time
	ExpiresAt    time.Time

	ListenerActive bool
	ListenAddr     string
	Completed      bool
	CompletedAcct  string
	LastError      string

	srv *http.Server
}

func generatePKCEPair() (verifier, challenge, state string, err error) {
	vb := make([]byte, 32)
	if _, err = rand.Read(vb); err != nil {
		return "", "", "", err
	}
	sb := make([]byte, 16)
	if _, err = rand.Read(sb); err != nil {
		return "", "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(vb)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	state = base64.RawURLEncoding.EncodeToString(sb)
	return verifier, challenge, state, nil
}

// startOpenAIPKCESession initiates a new OAuth 2.0 PKCE browser authorization flow
// and attempts to listen on 127.0.0.1:<port>/auth/callback for automatic capture.
// If the port is occupied or running remotely/in Docker, manual callback URL paste still succeeds.
func (p *Plugin) startOpenAIPKCESession(ctx context.Context, host *sidecar.HostClient, labelHint, poolTag, proxyID, proxyURL string) (*PKCESession, error) {
	p.stopPKCESession()

	verifier, challenge, state, err := generatePKCEPair()
	if err != nil {
		return nil, fmt.Errorf("generate PKCE pair: %w", err)
	}

	p.mu.RLock()
	clientID := nonEmpty(stringVal(p.config, "openai_oauth_client_id"), DefaultOpenAIClientID)
	authURL := nonEmpty(stringVal(p.config, "openai_oauth_authorize_url"), DefaultOpenAIAuthURL)
	tokenURL := nonEmpty(stringVal(p.config, "openai_oauth_token_url"), DefaultOpenAITokenURL)
	port := DefaultOpenAICallbackPort
	if cfgPort, ok := asInt(p.config["oauth_callback_port"]); ok && cfgPort > 0 && cfgPort <= 65535 {
		port = cfgPort
	}
	p.mu.RUnlock()

	redirectURI := fmt.Sprintf("http://localhost:%d/auth/callback", port)
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", DefaultOpenAIScope)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("id_token_add_organizations", "true")
	q.Set("codex_cli_simplified_flow", "true")
	q.Set("state", state)

	now := p.nowFn()
	sess := &PKCESession{
		State:        state,
		CodeVerifier: verifier,
		RedirectURI:  redirectURI,
		AuthorizeURL: authURL + "?" + q.Encode(),
		TokenURL:     tokenURL,
		ClientID:     clientID,
		PoolTag:      normalizePoolTag(poolTag),
		ProxyID:      strings.TrimSpace(proxyID),
		ProxyURL:     strings.TrimSpace(proxyURL),
		LabelHint:    strings.TrimSpace(labelHint),
		CreatedAt:    now,
		ExpiresAt:    now.Add(10 * time.Minute),
		ListenAddr:   fmt.Sprintf("127.0.0.1:%d", port),
	}

	// Best-effort local callback server (works automatically on local macOS/Windows/Linux desktop).
	ln, listenErr := net.Listen("tcp", sess.ListenAddr)
	if listenErr == nil {
		sess.ListenerActive = true
		mux := http.NewServeMux()
		mux.HandleFunc("/auth/callback", func(w http.ResponseWriter, r *http.Request) {
			p.handleLocalPKCECallback(w, r, host, sess)
		})
		srv := &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		sess.srv = srv
		go func() {
			_ = srv.Serve(ln)
		}()
		// Auto-shutdown listener after 10 minutes to avoid leaking ports.
		go func(s *PKCESession) {
			timer := time.NewTimer(10 * time.Minute)
			defer timer.Stop()
			<-timer.C
			p.mu.Lock()
			if p.pkceSession == s && s.srv != nil {
				_ = s.srv.Close()
				s.ListenerActive = false
			}
			p.mu.Unlock()
		}(sess)
	}

	p.mu.Lock()
	p.pkceSession = sess
	p.mu.Unlock()
	return sess, nil
}

func (p *Plugin) stopPKCESession() {
	p.mu.Lock()
	sess := p.pkceSession
	p.pkceSession = nil
	p.mu.Unlock()
	if sess != nil && sess.srv != nil {
		_ = sess.srv.Close()
	}
}

func (p *Plugin) handleLocalPKCECallback(w http.ResponseWriter, r *http.Request, host *sidecar.HostClient, sess *PKCESession) {
	q := r.URL.Query()
	if errCode := q.Get("error"); errCode != "" {
		desc := nonEmpty(q.Get("error_description"), errCode)
		p.mu.Lock()
		sess.LastError = desc
		p.mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `<!doctype html><html><body style="font-family:system-ui;padding:40px;max-width:520px;margin:auto;color:#111"><h2>授权未完成</h2><p>%s</p><p>可关闭此页面并返回 myToken 重试。</p></body></html>`, html.EscapeString(desc))
		return
	}

	acct, err := p.completePKCEExchange(r.Context(), host, sess, q.Get("code"), q.Get("state"))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `<!doctype html><html><body style="font-family:system-ui;padding:40px;max-width:520px;margin:auto;color:#111"><h2>换取 OAuth Token 失败</h2><p>%s</p><p>请检查网络/代理配置后返回 myToken 重试。</p></body></html>`, html.EscapeString(err.Error()))
		return
	}

	_, _ = fmt.Fprintf(w, `<!doctype html><html><body style="font-family:system-ui;padding:40px;max-width:520px;margin:auto;color:#111"><h2>✅ 授权成功，已加入 myToken OAuth 号池</h2><p>账号：<strong>%s</strong>（%s）</p><p>你现在可以关闭此浏览器标签页，回到 myToken 点击「刷新列表」即可看到最新状态与额度。</p></body></html>`,
		html.EscapeString(acct.Label), html.EscapeString(formatPlanBadge(acct.PlanType)))

	// Gracefully close one-shot callback listener after responding.
	go func() {
		time.Sleep(400 * time.Millisecond)
		if sess.srv != nil {
			_ = sess.srv.Close()
		}
		p.mu.Lock()
		sess.ListenerActive = false
		p.mu.Unlock()
	}()
}

// completePKCEFromCallbackURL allows remote/Docker/headless users to paste the full
// browser callback URL (http://localhost:1455/auth/callback?code=...&state=...) or raw code.
func (p *Plugin) completePKCEFromCallbackURL(ctx context.Context, host *sidecar.HostClient, rawInput string) (PoolAccount, error) {
	p.mu.RLock()
	sess := p.pkceSession
	p.mu.RUnlock()
	if sess == nil {
		return PoolAccount{}, errors.New("当前没有进行中的 OAuth 登录会话，请先点击「浏览器一键登录 OpenAI」")
	}
	rawInput = strings.TrimSpace(rawInput)
	if rawInput == "" {
		return PoolAccount{}, errors.New("请粘贴浏览器回调 URL（含 code= 参数）")
	}

	var code, state string
	if strings.Contains(rawInput, "://") || strings.Contains(rawInput, "code=") {
		parseTarget := rawInput
		if !strings.Contains(parseTarget, "://") && !strings.HasPrefix(parseTarget, "?") {
			parseTarget = "http://localhost/auth/callback?" + strings.TrimPrefix(parseTarget, "?")
		}
		u, err := url.Parse(parseTarget)
		if err != nil {
			return PoolAccount{}, fmt.Errorf("无法解析回调 URL: %w", err)
		}
		q := u.Query()
		if errMsg := q.Get("error"); errMsg != "" {
			return PoolAccount{}, fmt.Errorf("OpenAI 授权错误: %s", nonEmpty(q.Get("error_description"), errMsg))
		}
		code = strings.TrimSpace(q.Get("code"))
		state = strings.TrimSpace(q.Get("state"))
	} else {
		code = rawInput
		state = sess.State
	}

	acct, err := p.completePKCEExchange(ctx, host, sess, code, state)
	if err == nil && sess.srv != nil {
		_ = sess.srv.Close()
		p.mu.Lock()
		sess.ListenerActive = false
		p.mu.Unlock()
	}
	return acct, err
}

func (p *Plugin) completePKCEExchange(ctx context.Context, host *sidecar.HostClient, sess *PKCESession, code, state string) (PoolAccount, error) {
	if code == "" {
		return PoolAccount{}, errors.New("回调中缺少 authorization code")
	}
	if state != "" && state != sess.State {
		return PoolAccount{}, errors.New("OAuth state 校验失败，请重新发起登录")
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", sess.RedirectURI)
	form.Set("client_id", sess.ClientID)
	form.Set("code_verifier", sess.CodeVerifier)

	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, sess.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return PoolAccount{}, err
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	httpReq.Header.Set("Accept", "application/json")

	effProxy := resolveProxyURLFromList(sess.ProxyID, sess.ProxyURL, p.listHostProxies(ctx, host))
	client := p.httpClientForProbe(effProxy, 20*time.Second)
	resp, err := client.Do(httpReq)
	if err != nil {
		p.mu.Lock()
		sess.LastError = err.Error()
		p.mu.Unlock()
		return PoolAccount{}, fmt.Errorf("请求 OpenAI Token 端点失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
	if resp.StatusCode >= 400 {
		msg := nonEmpty(strings.TrimSpace(string(raw)), resp.Status)
		p.mu.Lock()
		sess.LastError = msg
		p.mu.Unlock()
		return PoolAccount{}, fmt.Errorf("OpenAI Token 换取失败 (HTTP %d): %s", resp.StatusCode, msg)
	}

	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &tokResp); err != nil {
		return PoolAccount{}, fmt.Errorf("解析 OpenAI Token 响应失败: %w", err)
	}
	if strings.TrimSpace(tokResp.AccessToken) == "" {
		return PoolAccount{}, errors.New("OpenAI Token 响应未包含 access_token")
	}

	now := p.nowFn()
	var exp time.Time
	if tokResp.ExpiresIn > 0 {
		exp = now.Add(time.Duration(tokResp.ExpiresIn) * time.Second)
	}
	meta := parseOpenAIJWTMeta(tokResp.IDToken, tokResp.AccessToken)
	if exp.IsZero() && !meta.ExpiresAt.IsZero() {
		exp = meta.ExpiresAt
	}

	p.mu.RLock()
	quotaOverride := stringVal(p.config, "openai_oauth_quota_url")
	p.mu.RUnlock()

	acct := PoolAccount{
		Platform:     PlatformOpenAICodexOAuth,
		Label:        nonEmpty(sess.LabelHint, meta.Email),
		Email:        meta.Email,
		AccountID:    meta.AccountID,
		PlanType:     meta.PlanType,
		PoolTag:      sess.PoolTag,
		ProxyID:      sess.ProxyID,
		ProxyURL:     sess.ProxyURL,
		ClientID:     sess.ClientID,
		TokenURL:     sess.TokenURL,
		QuotaURL:     quotaOverride,
		AccessToken:  tokResp.AccessToken,
		RefreshToken: tokResp.RefreshToken,
		IDToken:      tokResp.IDToken,
		ExpiresAt:    exp,
		Enabled:      true,
		Healthy:      true,
		Weight:       10,
	}

	saved, _, err := p.upsertPoolAccount(ctx, host, acct)
	if err != nil {
		return saved, err
	}

	// Best-effort initial quota probe so the card immediately displays 5h/7d window bars.
	if probed, pErr := p.probePoolAccount(ctx, host, saved.ID); pErr == nil {
		saved = probed
	}

	p.mu.Lock()
	sess.Completed = true
	sess.CompletedAcct = fmt.Sprintf("%s (%s)", saved.Label, formatPlanBadge(saved.PlanType))
	sess.LastError = ""
	p.mu.Unlock()
	return saved, nil
}

// importCodexAuthPayload parses and imports one or many OAuth accounts from:
//   - Sub2API `sub2api-data` v1 JSON export (with proxies[] & proxy_key)
//   - Official `~/.codex/auth.json` (`{"tokens":{"access_token":...,"refresh_token":...,"id_token":...,"account_id":...}}`)
//   - Flat single JSON object (`{"access_token":...,"refresh_token":...,"proxy_url":...}`)
//   - JSON array of multiple objects (batch import)
//   - Multi-line plain refresh tokens / JSONL (one per line)
func (p *Plugin) importCodexAuthPayload(ctx context.Context, host *sidecar.HostClient, rawText, defaultLabel, defaultTag, defaultProxy string, defaultWeight int) (added int, updated int, errs []string) {
	return p.importAuthSources(ctx, host, nil, rawText, defaultLabel, defaultTag, "", defaultProxy, defaultWeight)
}

// importLocalCodexAuthFile locates and imports ~/.codex/auth.json (or $CODEX_HOME/auth.json).
func (p *Plugin) importLocalCodexAuthFile(ctx context.Context, host *sidecar.HostClient, poolTag, proxyURL string) (string, error) {
	candidates := make([]string, 0, 2)
	if ch := strings.TrimSpace(os.Getenv("CODEX_HOME")); ch != "" {
		candidates = append(candidates, filepath.Join(ch, "auth.json"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".codex", "auth.json"))
	}

	var foundPath string
	var data []byte
	for _, path := range candidates {
		b, err := os.ReadFile(path)
		if err == nil && len(bytes.TrimSpace(b)) > 0 {
			foundPath = path
			data = b
			break
		}
	}
	if foundPath == "" {
		return "", errors.New("未在本机找到 ~/.codex/auth.json（请先运行 `codex login` 或使用「浏览器一键登录 OpenAI」）")
	}

	added, updated, errs := p.importCodexAuthPayload(ctx, host, string(data), "", poolTag, proxyURL, 10)
	if len(errs) > 0 && added == 0 && updated == 0 {
		return "", errors.New(strings.Join(errs, "; "))
	}
	return fmt.Sprintf("已从 %s 导入本机账号（新增 %d / 更新 %d）", foundPath, added, updated), nil
}
