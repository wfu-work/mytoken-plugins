package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID     = "mytoken-provider-cloud-enterprise"
	kvCollection = "enterprise_cloud_state"
	kvConfigKey  = "config"
)

// Config holds persisted enterprise cloud defaults and deployment mappings.
type Config struct {
	AzureAPIVersion       string            `json:"azure_api_version"`
	AzureDeploymentMap    map[string]string `json:"azure_deployment_map"`
	VertexProjectID       string            `json:"vertex_project_id"`
	VertexLocation        string            `json:"vertex_location"`
	VertexAnthropicVer    string            `json:"vertex_anthropic_version"`
	PreferEntraID         bool              `json:"prefer_entra_id"`
}

func defaultConfig() Config {
	return Config{
		AzureAPIVersion: "2024-10-21",
		AzureDeploymentMap: map[string]string{
			"gpt-4o":      "gpt-4o",
			"gpt-4o-mini": "gpt-4o-mini",
		},
		VertexLocation:     "us-central1",
		VertexAnthropicVer: "vertex-2023-10-16",
	}
}

type cachedToken struct {
	AccessToken string
	ExpiresAt   time.Time
}

type gcpServiceAccount struct {
	Type        string `json:"type"`
	ProjectID   string `json:"project_id"`
	PrivateKey  string `json:"private_key"`
	ClientEmail string `json:"client_email"`
	TokenURI    string `json:"token_uri"`
}

// EnterpriseCloudPlugin implements ProviderAdapter and UIHandler for Azure OpenAI & Google Vertex AI.
type EnterpriseCloudPlugin struct {
	mu           sync.RWMutex
	cfg          Config
	loaded       bool
	tokens       map[string]cachedToken
	azureCalls   int64
	vertexCalls  int64
	lastCloud    string
	lastModel    string
	lastError    string
	httpClient   *http.Client
	nowFn        func() time.Time
}

// NewEnterpriseCloudPlugin constructs a ready-to-serve enterprise cloud adapter.
func NewEnterpriseCloudPlugin() *EnterpriseCloudPlugin {
	return &EnterpriseCloudPlugin{
		cfg:        defaultConfig(),
		tokens:     make(map[string]cachedToken),
		httpClient: &http.Client{Timeout: 180 * time.Second},
		nowFn:      time.Now,
	}
}

// Handler wires the Sidecar SDK capabilities.
func (p *EnterpriseCloudPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Provider: p,
		UI:       p,
		OnInit: func(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
			p.ensureLoaded(ctx, host)
			p.applyBootstrapConfig(cfg)
			return nil
		},
		OnHealth: func(context.Context) error { return nil },
	}
}

func (p *EnterpriseCloudPlugin) applyBootstrapConfig(raw map[string]any) {
	if len(raw) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := raw["azure_api_version"].(string); ok && strings.TrimSpace(s) != "" && p.cfg.AzureAPIVersion == "" {
		p.cfg.AzureAPIVersion = strings.TrimSpace(s)
	}
	if s, ok := raw["vertex_project_id"].(string); ok && strings.TrimSpace(s) != "" && p.cfg.VertexProjectID == "" {
		p.cfg.VertexProjectID = strings.TrimSpace(s)
	}
	if s, ok := raw["vertex_location"].(string); ok && strings.TrimSpace(s) != "" && p.cfg.VertexLocation == "" {
		p.cfg.VertexLocation = strings.TrimSpace(s)
	}
}

func (p *EnterpriseCloudPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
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
	if raw, _, found, err := host.KVGet(ctx, kvCollection, kvConfigKey); err == nil && found && len(raw) > 0 {
		var saved Config
		if json.Unmarshal(raw, &saved) == nil {
			if strings.TrimSpace(saved.AzureAPIVersion) == "" {
				saved.AzureAPIVersion = "2024-10-21"
			}
			if strings.TrimSpace(saved.VertexLocation) == "" {
				saved.VertexLocation = "us-central1"
			}
			if strings.TrimSpace(saved.VertexAnthropicVer) == "" {
				saved.VertexAnthropicVer = "vertex-2023-10-16"
			}
			if saved.AzureDeploymentMap == nil {
				saved.AzureDeploymentMap = make(map[string]string)
			}
			p.cfg = saved
		}
	}
}

func (p *EnterpriseCloudPlugin) persistConfig(ctx context.Context, host *sidecar.HostClient) error {
	if host == nil {
		return nil
	}
	p.mu.RLock()
	cfg := p.cfg
	p.mu.RUnlock()
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvConfigKey, raw, nil, 0)
	return err
}

func (p *EnterpriseCloudPlugin) clientForProxy(proxyURL string) *http.Client {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return p.httpClient
	}
	pu, err := url.Parse(proxyURL)
	if err != nil {
		return p.httpClient
	}
	tr := &http.Transport{Proxy: http.ProxyURL(pu)}
	return &http.Client{Timeout: 180 * time.Second, Transport: tr}
}

// InvokeStream dispatches canonical IR requests to either Azure OpenAI or Google Vertex AI.
func (p *EnterpriseCloudPlugin) InvokeStream(ctx context.Context, req sidecar.ProviderInvokeRequest, stream *sidecar.StreamEmitter) error {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))

	cloud := detectCloudKind(req.Platform, req.BaseURL, req.Credentials)
	p.mu.Lock()
	p.lastCloud = cloud
	p.lastModel = req.Request.Model
	if cloud == "vertex_ai" {
		p.vertexCalls++
	} else {
		p.azureCalls++
	}
	p.mu.Unlock()

	var err error
	if cloud == "vertex_ai" {
		err = p.invokeVertexAI(ctx, req, stream)
	} else {
		err = p.invokeAzureOpenAI(ctx, req, stream)
	}
	if err != nil {
		p.mu.Lock()
		p.lastError = err.Error()
		p.mu.Unlock()
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: cloud + "_error",
			ErrorMsg:  err.Error(),
			Terminal:  true,
		})
	}
	return err
}

// Probe validates enterprise credentials and discovers deployments or Vertex AI models.
func (p *EnterpriseCloudPlugin) Probe(ctx context.Context, providerID string, creds map[string]any) (*sidecar.ProviderProbeResult, error) {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))
	start := p.nowFn()
	cloud := detectCloudKind(credStr(creds, "platform"), credStr(creds, "base_url"), creds)

	if cloud == "vertex_ai" {
		return p.probeVertexAI(ctx, creds, start)
	}
	return p.probeAzureOpenAI(ctx, creds, start)
}

func detectCloudKind(platform, baseURL string, creds map[string]any) string {
	plat := strings.ToLower(strings.TrimSpace(platform))
	if strings.Contains(plat, "vertex") || strings.Contains(plat, "gcp") {
		return "vertex_ai"
	}
	if strings.Contains(plat, "azure") {
		return "azure_openai"
	}
	u := strings.ToLower(strings.TrimSpace(baseURL))
	if strings.Contains(u, "aiplatform.googleapis.com") || strings.Contains(u, "vertex") {
		return "vertex_ai"
	}
	if strings.Contains(u, "openai.azure.com") || strings.Contains(u, "cognitiveservices.azure.com") {
		return "azure_openai"
	}
	if credStr(creds, "service_account_json") != "" || credStr(creds, "private_key") != "" || credStr(creds, "project_id") != "" {
		return "vertex_ai"
	}
	if strings.HasPrefix(strings.TrimSpace(credStr(creds, "api_key")), "{") {
		return "vertex_ai"
	}
	return "azure_openai"
}

// ============================================================================
// Azure OpenAI Engine (Deployment Path + api-version + API Key / Entra ID)
// ============================================================================

func (p *EnterpriseCloudPlugin) resolveAzureDeployment(model string, creds map[string]any) string {
	if d := credStr(creds, "deployment"); d != "" {
		return d
	}
	if d := credStr(creds, "deployment_name"); d != "" {
		return d
	}
	p.mu.RLock()
	if mapped, ok := p.cfg.AzureDeploymentMap[model]; ok && strings.TrimSpace(mapped) != "" {
		p.mu.RUnlock()
		return strings.TrimSpace(mapped)
	}
	p.mu.RUnlock()
	return strings.TrimSpace(model)
}

func (p *EnterpriseCloudPlugin) resolveAzureEndpoint(baseURL, deployment, apiVersion string) (string, error) {
	base := strings.TrimSpace(baseURL)
	if base == "" {
		return "", errors.New("azure_openai requires base_url (e.g. https://<resource>.openai.azure.com)")
	}
	if apiVersion == "" {
		p.mu.RLock()
		apiVersion = p.cfg.AzureAPIVersion
		p.mu.RUnlock()
		if apiVersion == "" {
			apiVersion = "2024-10-21"
		}
	}
	if strings.Contains(base, "/openai/deployments/") {
		if !strings.Contains(base, "api-version=") {
			sep := "?"
			if strings.Contains(base, "?") {
				sep = "&"
			}
			return base + sep + "api-version=" + url.QueryEscape(apiVersion), nil
		}
		return base, nil
	}
	base = strings.TrimRight(base, "/")
	base = strings.TrimSuffix(base, "/v1")
	return fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s",
		base, url.PathEscape(deployment), url.QueryEscape(apiVersion)), nil
}

func (p *EnterpriseCloudPlugin) mintEntraIDToken(ctx context.Context, client *http.Client, creds map[string]any) (string, error) {
	tenantID := credStr(creds, "tenant_id")
	clientID := credStr(creds, "client_id")
	clientSecret := credStr(creds, "client_secret")
	if tenantID == "" || clientID == "" || clientSecret == "" {
		return "", errors.New("entra_id requires tenant_id, client_id, and client_secret")
	}
	cacheKey := "entra:" + tenantID + ":" + clientID
	p.mu.RLock()
	if tok, ok := p.tokens[cacheKey]; ok && p.nowFn().Add(2*time.Minute).Before(tok.ExpiresAt) {
		p.mu.RUnlock()
		return tok.AccessToken, nil
	}
	p.mu.RUnlock()

	tokenURL := credStr(creds, "token_url")
	if tokenURL == "" {
		tokenURL = fmt.Sprintf("https://login.microsoftonline.com/%s/oauth2/v2.0/token", url.PathEscape(tenantID))
	}
	scope := credStr(creds, "scope")
	if scope == "" {
		scope = "https://cognitiveservices.azure.com/.default"
	}

	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"scope":         {scope},
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("entra_id token HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", err
	}
	if out.AccessToken == "" {
		return "", errors.New("entra_id returned empty access_token")
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 3600
	}
	p.mu.Lock()
	p.tokens[cacheKey] = cachedToken{
		AccessToken: out.AccessToken,
		ExpiresAt:   p.nowFn().Add(time.Duration(out.ExpiresIn) * time.Second),
	}
	p.mu.Unlock()
	return out.AccessToken, nil
}

func (p *EnterpriseCloudPlugin) invokeAzureOpenAI(ctx context.Context, req sidecar.ProviderInvokeRequest, stream *sidecar.StreamEmitter) error {
	deployment := p.resolveAzureDeployment(req.Request.Model, req.Credentials)
	apiVersion := credStr(req.Credentials, "api_version")
	endpoint, err := p.resolveAzureEndpoint(firstNonEmpty(req.BaseURL, credStr(req.Credentials, "base_url")), deployment, apiVersion)
	if err != nil {
		return err
	}

	bodyMap := buildOpenAIChatBody(req.Request, deployment)
	rawBody, err := json.Marshal(bodyMap)
	if err != nil {
		return err
	}

	client := p.clientForProxy(req.ProxyURL)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for k, v := range req.Headers {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			httpReq.Header.Set(k, v)
		}
	}

	// Authenticate via Entra ID if tenant/client credentials exist; otherwise Azure api-key header.
	if credStr(req.Credentials, "tenant_id") != "" && credStr(req.Credentials, "client_id") != "" && credStr(req.Credentials, "client_secret") != "" {
		tok, err := p.mintEntraIDToken(ctx, client, req.Credentials)
		if err != nil {
			return err
		}
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	} else if apiKey := firstNonEmpty(credStr(req.Credentials, "api_key"), credStr(req.Credentials, "key")); apiKey != "" {
		httpReq.Header.Set("api-key", apiKey)
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("azure_openai HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawErr)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") || req.Request.Stream {
		return consumeOpenAISSE(resp.Body, req.Request.Model, stream)
	}
	return consumeOpenAIJSON(resp.Body, req.Request.Model, stream)
}

func (p *EnterpriseCloudPlugin) probeAzureOpenAI(ctx context.Context, creds map[string]any, start time.Time) (*sidecar.ProviderProbeResult, error) {
	base := strings.TrimRight(strings.TrimSpace(credStr(creds, "base_url")), "/")
	if base == "" {
		return &sidecar.ProviderProbeResult{
			Healthy: false,
			Error:   "缺少 Azure OpenAI 端点地址 (https://<resource>.openai.azure.com)",
		}, nil
	}
	apiVersion := firstNonEmpty(credStr(creds, "api_version"), p.cfg.AzureAPIVersion, "2024-10-21")
	probeURL := fmt.Sprintf("%s/openai/models?api-version=%s", strings.TrimSuffix(base, "/v1"), url.QueryEscape(apiVersion))

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return &sidecar.ProviderProbeResult{Healthy: false, Error: err.Error()}, nil
	}
	if credStr(creds, "tenant_id") != "" && credStr(creds, "client_id") != "" && credStr(creds, "client_secret") != "" {
		tok, err := p.mintEntraIDToken(ctx, p.httpClient, creds)
		if err != nil {
			return &sidecar.ProviderProbeResult{Healthy: false, Error: err.Error()}, nil
		}
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	} else if apiKey := firstNonEmpty(credStr(creds, "api_key"), credStr(creds, "key")); apiKey != "" {
		httpReq.Header.Set("api-key", apiKey)
	}

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return &sidecar.ProviderProbeResult{Healthy: false, LatencyMs: int(p.nowFn().Sub(start).Milliseconds()), Error: err.Error()}, nil
	}
	defer resp.Body.Close()
	lat := int(p.nowFn().Sub(start).Milliseconds())
	if resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &sidecar.ProviderProbeResult{Healthy: false, LatencyMs: lat, Error: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawErr)))}, nil
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out)
	models := make([]string, 0, len(out.Data))
	for _, d := range out.Data {
		if s := strings.TrimSpace(d.ID); s != "" {
			models = append(models, s)
		}
	}
	if len(models) == 0 {
		p.mu.RLock()
		for m := range p.cfg.AzureDeploymentMap {
			models = append(models, m)
		}
		p.mu.RUnlock()
		sort.Strings(models)
	}
	return &sidecar.ProviderProbeResult{
		Healthy:     true,
		LatencyMs:   lat,
		BalanceText: fmt.Sprintf("Azure %s", apiVersion),
		Models:      models,
	}, nil
}

// ============================================================================
// Google Vertex AI Engine (Pure-Go RS256 Service Account JWT + Gemini & Claude)
// ============================================================================

func parseGCPServiceAccount(creds map[string]any) (*gcpServiceAccount, error) {
	if rawJSON := credStr(creds, "service_account_json"); rawJSON != "" {
		var sa gcpServiceAccount
		if err := json.Unmarshal([]byte(rawJSON), &sa); err != nil {
			return nil, fmt.Errorf("invalid service_account_json: %w", err)
		}
		return &sa, nil
	}
	if rawKey := strings.TrimSpace(credStr(creds, "api_key")); strings.HasPrefix(rawKey, "{") {
		var sa gcpServiceAccount
		if err := json.Unmarshal([]byte(rawKey), &sa); err == nil && sa.PrivateKey != "" && sa.ClientEmail != "" {
			return &sa, nil
		}
	}
	email := credStr(creds, "client_email")
	pk := credStr(creds, "private_key")
	if email != "" && pk != "" {
		return &gcpServiceAccount{
			ProjectID:   credStr(creds, "project_id"),
			ClientEmail: email,
			PrivateKey:  strings.ReplaceAll(pk, `\n`, "\n"),
			TokenURI:    credStr(creds, "token_uri"),
		}, nil
	}
	return nil, nil
}

// SignGCPServiceAccountJWT creates an RS256-signed OAuth2 JWT assertion for Google Cloud IAM.
func SignGCPServiceAccountJWT(sa *gcpServiceAccount, now time.Time) (string, string, error) {
	if sa == nil || strings.TrimSpace(sa.ClientEmail) == "" || strings.TrimSpace(sa.PrivateKey) == "" {
		return "", "", errors.New("vertex_ai service account requires client_email and private_key")
	}
	tokenURI := strings.TrimSpace(sa.TokenURI)
	if tokenURI == "" {
		tokenURI = "https://oauth2.googleapis.com/token"
	}

	pemBytes := []byte(strings.ReplaceAll(sa.PrivateKey, `\n`, "\n"))
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return "", "", errors.New("vertex_ai failed to decode PEM private_key")
	}
	var rsaKey *rsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return "", "", errors.New("vertex_ai PKCS8 private_key is not RSA")
		}
		rsaKey = rk
	} else if rk, err2 := x509.ParsePKCS1PrivateKey(block.Bytes); err2 == nil {
		rsaKey = rk
	} else {
		return "", "", fmt.Errorf("vertex_ai parse private_key: %v / %v", err, err2)
	}

	headerJSON, _ := json.Marshal(map[string]string{
		"alg": "RS256",
		"typ": "JWT",
	})
	iat := now.Unix()
	claimJSON, _ := json.Marshal(map[string]any{
		"iss":   sa.ClientEmail,
		"scope": "https://www.googleapis.com/auth/cloud-platform",
		"aud":   tokenURI,
		"iat":   iat,
		"exp":   iat + 3600,
	})

	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString(headerJSON) + "." + enc.EncodeToString(claimJSON)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", "", fmt.Errorf("vertex_ai sign jwt: %w", err)
	}
	return signingInput + "." + enc.EncodeToString(sig), tokenURI, nil
}

func (p *EnterpriseCloudPlugin) mintGCPAccessToken(ctx context.Context, client *http.Client, creds map[string]any) (token string, projectID string, err error) {
	if direct := credStr(creds, "access_token"); direct != "" {
		return direct, credStr(creds, "project_id"), nil
	}
	sa, err := parseGCPServiceAccount(creds)
	if err != nil {
		return "", "", err
	}
	if sa == nil {
		// Allow plain bearer token in api_key when no service account JSON is configured.
		if ak := credStr(creds, "api_key"); ak != "" {
			return ak, credStr(creds, "project_id"), nil
		}
		return "", "", errors.New("vertex_ai requires service_account_json (or client_email+private_key) or access_token")
	}

	projectID = firstNonEmpty(credStr(creds, "project_id"), sa.ProjectID)
	cacheKey := "gcp:" + sa.ClientEmail + ":" + sa.TokenURI
	p.mu.RLock()
	if tok, ok := p.tokens[cacheKey]; ok && p.nowFn().Add(5*time.Minute).Before(tok.ExpiresAt) {
		p.mu.RUnlock()
		return tok.AccessToken, projectID, nil
	}
	p.mu.RUnlock()

	assertion, tokenURI, err := SignGCPServiceAccountJWT(sa, p.nowFn())
	if err != nil {
		return "", projectID, err
	}
	if override := credStr(creds, "token_uri"); override != "" {
		tokenURI = override
	}
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", projectID, err
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(httpReq)
	if err != nil {
		return "", projectID, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", projectID, fmt.Errorf("vertex oauth HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", projectID, err
	}
	if out.AccessToken == "" {
		return "", projectID, errors.New("vertex oauth returned empty access_token")
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 3600
	}
	p.mu.Lock()
	p.tokens[cacheKey] = cachedToken{
		AccessToken: out.AccessToken,
		ExpiresAt:   p.nowFn().Add(time.Duration(out.ExpiresIn) * time.Second),
	}
	p.mu.Unlock()
	return out.AccessToken, projectID, nil
}

func (p *EnterpriseCloudPlugin) resolveVertexHost(baseURL, location string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b != "" {
		return b
	}
	if strings.EqualFold(location, "global") {
		return "https://aiplatform.googleapis.com"
	}
	return fmt.Sprintf("https://%s-aiplatform.googleapis.com", location)
}

func (p *EnterpriseCloudPlugin) invokeVertexAI(ctx context.Context, req sidecar.ProviderInvokeRequest, stream *sidecar.StreamEmitter) error {
	client := p.clientForProxy(req.ProxyURL)
	accessToken, saProject, err := p.mintGCPAccessToken(ctx, client, req.Credentials)
	if err != nil {
		return err
	}

	p.mu.RLock()
	cfg := p.cfg
	p.mu.RUnlock()

	projectID := firstNonEmpty(credStr(req.Credentials, "project_id"), saProject, cfg.VertexProjectID)
	if projectID == "" {
		return errors.New("vertex_ai requires project_id (in credentials, service_account_json, or plugin defaults)")
	}
	location := firstNonEmpty(credStr(req.Credentials, "location"), credStr(req.Credentials, "region"), cfg.VertexLocation, "us-central1")
	host := p.resolveVertexHost(firstNonEmpty(req.BaseURL, credStr(req.Credentials, "base_url")), location)
	model := strings.TrimSpace(req.Request.Model)

	if strings.Contains(strings.ToLower(model), "claude") {
		return p.invokeVertexClaude(ctx, client, host, projectID, location, model, accessToken, cfg.VertexAnthropicVer, req, stream)
	}
	return p.invokeVertexGemini(ctx, client, host, projectID, location, model, accessToken, req, stream)
}

func (p *EnterpriseCloudPlugin) invokeVertexGemini(
	ctx context.Context,
	client *http.Client,
	host, projectID, location, model, accessToken string,
	req sidecar.ProviderInvokeRequest,
	stream *sidecar.StreamEmitter,
) error {
	action := "generateContent"
	if req.Request.Stream {
		action = "streamGenerateContent?alt=sse"
	}
	endpoint := fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s:%s",
		host, url.PathEscape(projectID), url.PathEscape(location), url.PathEscape(model), action)

	bodyMap := buildVertexGeminiBody(req.Request)
	rawBody, err := json.Marshal(bodyMap)
	if err != nil {
		return err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("vertex_gemini HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawErr)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") || req.Request.Stream {
		return consumeVertexGeminiSSE(resp.Body, model, stream)
	}
	return consumeVertexGeminiJSON(resp.Body, model, stream)
}

func (p *EnterpriseCloudPlugin) invokeVertexClaude(
	ctx context.Context,
	client *http.Client,
	host, projectID, location, model, accessToken, anthropicVer string,
	req sidecar.ProviderInvokeRequest,
	stream *sidecar.StreamEmitter,
) error {
	action := "rawPredict"
	if req.Request.Stream {
		action = "streamRawPredict"
	}
	endpoint := fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/anthropic/models/%s:%s",
		host, url.PathEscape(projectID), url.PathEscape(location), url.PathEscape(model), action)

	if strings.TrimSpace(anthropicVer) == "" {
		anthropicVer = "vertex-2023-10-16"
	}
	bodyMap := buildVertexClaudeBody(req.Request, anthropicVer)
	rawBody, err := json.Marshal(bodyMap)
	if err != nil {
		return err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("vertex_claude HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawErr)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") || req.Request.Stream {
		return consumeAnthropicSSE(resp.Body, model, stream)
	}
	return consumeAnthropicJSON(resp.Body, model, stream)
}

func (p *EnterpriseCloudPlugin) probeVertexAI(ctx context.Context, creds map[string]any, start time.Time) (*sidecar.ProviderProbeResult, error) {
	_, saProject, err := p.mintGCPAccessToken(ctx, p.httpClient, creds)
	lat := int(p.nowFn().Sub(start).Milliseconds())
	if err != nil {
		return &sidecar.ProviderProbeResult{
			Healthy:   false,
			LatencyMs: lat,
			Error:     err.Error(),
		}, nil
	}
	p.mu.RLock()
	cfg := p.cfg
	p.mu.RUnlock()
	project := firstNonEmpty(credStr(creds, "project_id"), saProject, cfg.VertexProjectID)
	location := firstNonEmpty(credStr(creds, "location"), credStr(creds, "region"), cfg.VertexLocation, "us-central1")
	return &sidecar.ProviderProbeResult{
		Healthy:     true,
		LatencyMs:   lat,
		BalanceText: fmt.Sprintf("Vertex %s/%s", firstNonEmpty(project, "gcp"), location),
		Models: []string{
			"gemini-2.5-pro",
			"gemini-2.5-flash",
			"claude-sonnet-4-6",
			"claude-opus-4-6",
			"claude-3-7-sonnet@20250219",
		},
	}, nil
}

// ============================================================================
// Request Builders & Strict IR Stream Consumers
// ============================================================================

func buildOpenAIChatBody(irReq sidecar.IRRequest, model string) map[string]any {
	msgs := make([]map[string]any, 0, len(irReq.Messages)+1)
	if len(irReq.System) > 0 {
		var sb strings.Builder
		for _, pt := range irReq.System {
			sb.WriteString(pt.Text)
		}
		if s := strings.TrimSpace(sb.String()); s != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": s})
		}
	}
	for _, m := range irReq.Messages {
		var sb strings.Builder
		for _, pt := range m.Parts {
			if pt.Text != "" {
				sb.WriteString(pt.Text)
			}
		}
		msgs = append(msgs, map[string]any{"role": m.Role, "content": sb.String()})
	}
	body := map[string]any{
		"model":    model,
		"messages": msgs,
		"stream":   irReq.Stream,
	}
	if irReq.Stream {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	applySamplingOpenAI(body, irReq.Sampling)
	return body
}

func buildVertexGeminiBody(irReq sidecar.IRRequest) map[string]any {
	contents := make([]map[string]any, 0, len(irReq.Messages))
	for _, m := range irReq.Messages {
		role := "user"
		if strings.EqualFold(m.Role, "assistant") || strings.EqualFold(m.Role, "model") {
			role = "model"
		}
		parts := make([]map[string]any, 0, len(m.Parts))
		for _, pt := range m.Parts {
			if pt.Text != "" {
				parts = append(parts, map[string]any{"text": pt.Text})
			}
		}
		if len(parts) > 0 {
			contents = append(contents, map[string]any{"role": role, "parts": parts})
		}
	}
	body := map[string]any{"contents": contents}
	if len(irReq.System) > 0 {
		var sb strings.Builder
		for _, pt := range irReq.System {
			sb.WriteString(pt.Text)
		}
		if s := strings.TrimSpace(sb.String()); s != "" {
			body["systemInstruction"] = map[string]any{
				"role":  "system",
				"parts": []map[string]any{{"text": s}},
			}
		}
	}
	if len(irReq.Sampling) > 0 {
		var samp struct {
			Temperature     *float64 `json:"temperature"`
			TopP            *float64 `json:"top_p"`
			MaxOutputTokens *int     `json:"max_output_tokens"`
		}
		if json.Unmarshal(irReq.Sampling, &samp) == nil {
			gc := map[string]any{}
			if samp.Temperature != nil {
				gc["temperature"] = *samp.Temperature
			}
			if samp.TopP != nil {
				gc["topP"] = *samp.TopP
			}
			if samp.MaxOutputTokens != nil && *samp.MaxOutputTokens > 0 {
				gc["maxOutputTokens"] = *samp.MaxOutputTokens
			}
			if len(gc) > 0 {
				body["generationConfig"] = gc
			}
		}
	}
	return body
}

func buildVertexClaudeBody(irReq sidecar.IRRequest, anthropicVer string) map[string]any {
	msgs := make([]map[string]any, 0, len(irReq.Messages))
	for _, m := range irReq.Messages {
		role := "user"
		if strings.EqualFold(m.Role, "assistant") {
			role = "assistant"
		}
		var sb strings.Builder
		for _, pt := range m.Parts {
			if pt.Text != "" {
				sb.WriteString(pt.Text)
			}
		}
		msgs = append(msgs, map[string]any{
			"role":    role,
			"content": sb.String(),
		})
	}
	maxTokens := 4096
	body := map[string]any{
		"anthropic_version": anthropicVer,
		"max_tokens":        maxTokens,
		"messages":          msgs,
		"stream":            irReq.Stream,
	}
	if len(irReq.System) > 0 {
		var sb strings.Builder
		for _, pt := range irReq.System {
			sb.WriteString(pt.Text)
		}
		if s := strings.TrimSpace(sb.String()); s != "" {
			body["system"] = s
		}
	}
	if len(irReq.Sampling) > 0 {
		var samp struct {
			Temperature     *float64 `json:"temperature"`
			MaxOutputTokens *int     `json:"max_output_tokens"`
		}
		if json.Unmarshal(irReq.Sampling, &samp) == nil {
			if samp.Temperature != nil {
				body["temperature"] = *samp.Temperature
			}
			if samp.MaxOutputTokens != nil && *samp.MaxOutputTokens > 0 {
				body["max_tokens"] = *samp.MaxOutputTokens
			}
		}
	}
	return body
}

func applySamplingOpenAI(body map[string]any, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var samp struct {
		Temperature     *float64 `json:"temperature"`
		TopP            *float64 `json:"top_p"`
		MaxOutputTokens *int     `json:"max_output_tokens"`
	}
	if json.Unmarshal(raw, &samp) == nil {
		if samp.Temperature != nil {
			body["temperature"] = *samp.Temperature
		}
		if samp.TopP != nil {
			body["top_p"] = *samp.TopP
		}
		if samp.MaxOutputTokens != nil && *samp.MaxOutputTokens > 0 {
			body["max_tokens"] = *samp.MaxOutputTokens
		}
	}
}

type partFrameHelper struct {
	stream       *sidecar.StreamEmitter
	openPartKind sidecar.IRPartKind
	openPartIdx  int
	nextPartIdx  int
	buf          strings.Builder
}

func newPartFrameHelper(stream *sidecar.StreamEmitter) *partFrameHelper {
	return &partFrameHelper{stream: stream, openPartIdx: -1}
}

func (h *partFrameHelper) emitDelta(kind sidecar.IRPartKind, delta string) {
	if delta == "" {
		return
	}
	if h.openPartIdx < 0 || h.openPartKind != kind {
		h.closeOpen()
		h.openPartIdx = h.nextPartIdx
		h.openPartKind = kind
		h.nextPartIdx++
		_ = h.stream.Emit(sidecar.IREvent{Kind: sidecar.EventPartStart, Index: h.openPartIdx, PartKind: kind})
	}
	h.buf.WriteString(delta)
	_ = h.stream.Emit(sidecar.IREvent{
		Kind:      sidecar.EventPartDelta,
		Index:     h.openPartIdx,
		PartKind:  kind,
		DeltaText: delta,
		Semantic:  true,
	})
}

func (h *partFrameHelper) closeOpen() {
	if h.openPartIdx < 0 {
		return
	}
	part := &sidecar.IRPart{Kind: h.openPartKind}
	if h.openPartKind == sidecar.PartReasoning {
		part.Reasoning = h.buf.String()
	} else {
		part.Text = h.buf.String()
	}
	_ = h.stream.Emit(sidecar.IREvent{
		Kind:     sidecar.EventPartEnd,
		Index:    h.openPartIdx,
		PartKind: h.openPartKind,
		Part:     part,
	})
	h.openPartIdx = -1
	h.buf.Reset()
}

func consumeOpenAISSE(r io.Reader, model string, stream *sidecar.StreamEmitter) error {
	if err := stream.EmitResponseStart("azure-"+fmt.Sprintf("%d", time.Now().UnixNano()), model); err != nil {
		return err
	}
	ph := newPartFrameHelper(stream)
	finish := sidecar.FinishStop
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		for _, ch := range chunk.Choices {
			ph.emitDelta(sidecar.PartReasoning, ch.Delta.ReasoningContent)
			ph.emitDelta(sidecar.PartText, ch.Delta.Content)
			if ch.FinishReason == "length" {
				finish = sidecar.FinishLength
			}
		}
		if chunk.Usage != nil && (chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0) {
			ph.closeOpen()
			_ = stream.EmitUsage(sidecar.IRUsage{Input: chunk.Usage.PromptTokens, Output: chunk.Usage.CompletionTokens})
		}
	}
	ph.closeOpen()
	return stream.EmitResponseEnd(finish)
}

func consumeOpenAIJSON(r io.Reader, model string, stream *sidecar.StreamEmitter) error {
	var body struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(io.LimitReader(r, 8<<20)).Decode(&body); err != nil {
		return err
	}
	if err := stream.EmitResponseStart(firstNonEmpty(body.ID, "azure-resp"), firstNonEmpty(body.Model, model)); err != nil {
		return err
	}
	ph := newPartFrameHelper(stream)
	finish := sidecar.FinishStop
	if len(body.Choices) > 0 {
		ph.emitDelta(sidecar.PartReasoning, body.Choices[0].Message.ReasoningContent)
		ph.emitDelta(sidecar.PartText, body.Choices[0].Message.Content)
		if body.Choices[0].FinishReason == "length" {
			finish = sidecar.FinishLength
		}
	}
	ph.closeOpen()
	if body.Usage != nil {
		_ = stream.EmitUsage(sidecar.IRUsage{Input: body.Usage.PromptTokens, Output: body.Usage.CompletionTokens})
	}
	return stream.EmitResponseEnd(finish)
}

type vertexGeminiResp struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text    string `json:"text"`
				Thought bool   `json:"thought"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	UsageMetadata *struct {
		PromptTokenCount     int64 `json:"promptTokenCount"`
		CandidatesTokenCount int64 `json:"candidatesTokenCount"`
		CachedContentCount   int64 `json:"cachedContentTokenCount"`
		ThoughtsTokenCount   int64 `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
}

func consumeVertexGeminiSSE(r io.Reader, model string, stream *sidecar.StreamEmitter) error {
	if err := stream.EmitResponseStart("vertex-gm-"+fmt.Sprintf("%d", time.Now().UnixNano()), model); err != nil {
		return err
	}
	ph := newPartFrameHelper(stream)
	finish := sidecar.FinishStop
	var usage sidecar.IRUsage

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk vertexGeminiResp
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		for _, c := range chunk.Candidates {
			for _, pt := range c.Content.Parts {
				if pt.Thought {
					ph.emitDelta(sidecar.PartReasoning, pt.Text)
				} else {
					ph.emitDelta(sidecar.PartText, pt.Text)
				}
			}
			if strings.EqualFold(c.FinishReason, "MAX_TOKENS") {
				finish = sidecar.FinishLength
			}
		}
		if chunk.UsageMetadata != nil {
			usage = sidecar.IRUsage{
				Input:           chunk.UsageMetadata.PromptTokenCount,
				Output:          chunk.UsageMetadata.CandidatesTokenCount,
				CacheRead:       chunk.UsageMetadata.CachedContentCount,
				ReasoningOutput: chunk.UsageMetadata.ThoughtsTokenCount,
			}
		}
	}
	ph.closeOpen()
	if usage.Input > 0 || usage.Output > 0 {
		_ = stream.EmitUsage(usage)
	}
	return stream.EmitResponseEnd(finish)
}

func consumeVertexGeminiJSON(r io.Reader, model string, stream *sidecar.StreamEmitter) error {
	var body vertexGeminiResp
	if err := json.NewDecoder(io.LimitReader(r, 8<<20)).Decode(&body); err != nil {
		return err
	}
	if err := stream.EmitResponseStart("vertex-gm-resp", model); err != nil {
		return err
	}
	ph := newPartFrameHelper(stream)
	finish := sidecar.FinishStop
	for _, c := range body.Candidates {
		for _, pt := range c.Content.Parts {
			if pt.Thought {
				ph.emitDelta(sidecar.PartReasoning, pt.Text)
			} else {
				ph.emitDelta(sidecar.PartText, pt.Text)
			}
		}
		if strings.EqualFold(c.FinishReason, "MAX_TOKENS") {
			finish = sidecar.FinishLength
		}
	}
	ph.closeOpen()
	if body.UsageMetadata != nil {
		_ = stream.EmitUsage(sidecar.IRUsage{
			Input:           body.UsageMetadata.PromptTokenCount,
			Output:          body.UsageMetadata.CandidatesTokenCount,
			CacheRead:       body.UsageMetadata.CachedContentCount,
			ReasoningOutput: body.UsageMetadata.ThoughtsTokenCount,
		})
	}
	return stream.EmitResponseEnd(finish)
}

func consumeAnthropicSSE(r io.Reader, model string, stream *sidecar.StreamEmitter) error {
	if err := stream.EmitResponseStart("vertex-cl-"+fmt.Sprintf("%d", time.Now().UnixNano()), model); err != nil {
		return err
	}
	ph := newPartFrameHelper(stream)
	finish := sidecar.FinishStop
	var usage sidecar.IRUsage

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var ev struct {
			Type    string `json:"type"`
			Message *struct {
				Usage *struct {
					InputTokens int64 `json:"input_tokens"`
				} `json:"usage"`
			} `json:"message"`
			Delta *struct {
				Type       string `json:"type"`
				Text       string `json:"text"`
				Thinking   string `json:"thinking"`
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
			Usage *struct {
				OutputTokens int64 `json:"output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "message_start":
			if ev.Message != nil && ev.Message.Usage != nil {
				usage.Input = ev.Message.Usage.InputTokens
			}
		case "content_block_delta":
			if ev.Delta != nil {
				if ev.Delta.Thinking != "" {
					ph.emitDelta(sidecar.PartReasoning, ev.Delta.Thinking)
				}
				if ev.Delta.Text != "" {
					ph.emitDelta(sidecar.PartText, ev.Delta.Text)
				}
			}
		case "message_delta":
			if ev.Delta != nil && ev.Delta.StopReason == "max_tokens" {
				finish = sidecar.FinishLength
			}
			if ev.Usage != nil {
				usage.Output = ev.Usage.OutputTokens
			}
		}
	}
	ph.closeOpen()
	if usage.Input > 0 || usage.Output > 0 {
		_ = stream.EmitUsage(usage)
	}
	return stream.EmitResponseEnd(finish)
}

func consumeAnthropicJSON(r io.Reader, model string, stream *sidecar.StreamEmitter) error {
	var body struct {
		ID         string `json:"id"`
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"content"`
		Usage *struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(io.LimitReader(r, 8<<20)).Decode(&body); err != nil {
		return err
	}
	if err := stream.EmitResponseStart(firstNonEmpty(body.ID, "vertex-cl-resp"), firstNonEmpty(body.Model, model)); err != nil {
		return err
	}
	ph := newPartFrameHelper(stream)
	for _, c := range body.Content {
		if c.Type == "thinking" {
			ph.emitDelta(sidecar.PartReasoning, c.Thinking)
		} else if c.Text != "" {
			ph.emitDelta(sidecar.PartText, c.Text)
		}
	}
	ph.closeOpen()
	if body.Usage != nil {
		_ = stream.EmitUsage(sidecar.IRUsage{Input: body.Usage.InputTokens, Output: body.Usage.OutputTokens})
	}
	finish := sidecar.FinishStop
	if body.StopReason == "max_tokens" {
		finish = sidecar.FinishLength
	}
	return stream.EmitResponseEnd(finish)
}

// ============================================================================
// Meso SDUI Views (Page + Provider Slots)
// ============================================================================

func (p *EnterpriseCloudPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))

	switch req.SlotID {
	case sdui.SlotProvidersRowBadges:
		p.mu.RLock()
		nTok := len(p.tokens)
		loc := p.cfg.VertexLocation
		ver := p.cfg.AzureAPIVersion
		p.mu.RUnlock()
		badge := sdui.Row(
			sdui.Badge("Azure "+ver, sdui.ToneAccent),
			sdui.Badge("Vertex "+loc, sdui.ToneSuccess),
			sdui.Badge(fmt.Sprintf("Token缓存:%d", nTok), sdui.ToneNeutral),
		).WithProp("gap", 6).WithID("ent-cloud-row-badges")
		return sdui.Response(&badge), nil

	case sdui.SlotProvidersDetailTabs:
		p.mu.RLock()
		cfg := p.cfg
		p.mu.RUnlock()
		card := sdui.MesoCard("Azure OpenAI / Vertex AI 运行摘要",
			sdui.KeyValueRow("Azure 默认 api-version", cfg.AzureAPIVersion),
			sdui.KeyValueRow("Deployment 映射数", fmt.Sprintf("%d 条", len(cfg.AzureDeploymentMap))),
			sdui.KeyValueRow("Vertex 默认 Project / 区域", firstNonEmpty(cfg.VertexProjectID, "(按渠道凭证读取)")+" · "+cfg.VertexLocation),
			sdui.KeyValueRow("Claude on Vertex 版本", cfg.VertexAnthropicVer),
		).WithID("ent-cloud-detail-tab")
		return sdui.Response(&card), nil
	}

	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *EnterpriseCloudPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch strings.TrimSpace(ev.ActionID) {
	case "save_enterprise_config":
		p.mu.Lock()
		if s, ok := ev.FormValues["azure_api_version"].(string); ok && strings.TrimSpace(s) != "" {
			p.cfg.AzureAPIVersion = strings.TrimSpace(s)
		}
		if s, ok := ev.FormValues["deployment_map_text"].(string); ok {
			p.cfg.AzureDeploymentMap = parseDeploymentMap(s)
		}
		if s, ok := ev.FormValues["vertex_project_id"].(string); ok {
			p.cfg.VertexProjectID = strings.TrimSpace(s)
		}
		if s, ok := ev.FormValues["vertex_location"].(string); ok && strings.TrimSpace(s) != "" {
			p.cfg.VertexLocation = strings.TrimSpace(s)
		}
		if s, ok := ev.FormValues["vertex_anthropic_version"].(string); ok && strings.TrimSpace(s) != "" {
			p.cfg.VertexAnthropicVer = strings.TrimSpace(s)
		}
		if b, ok := ev.FormValues["prefer_entra_id"].(bool); ok {
			p.cfg.PreferEntraID = b
		}
		p.mu.Unlock()

		if err := p.persistConfig(ctx, host); err != nil {
			root := p.buildPage()
			return sdui.Response(&root).WithToast("保存失败："+err.Error(), sdui.ToneDanger), nil
		}
		root := p.buildPage()
		return sdui.Response(&root).WithToast("企业云适配配置已保存并立即生效", sdui.ToneSuccess), nil

	case "clear_token_cache":
		p.mu.Lock()
		n := len(p.tokens)
		p.tokens = make(map[string]cachedToken)
		p.lastError = ""
		p.mu.Unlock()
		root := p.buildPage()
		return sdui.Response(&root).WithToast(fmt.Sprintf("已清除 %d 个已缓存的 Entra ID / GCP OAuth 令牌", n), sdui.ToneNeutral), nil
	}

	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *EnterpriseCloudPlugin) GetPatches(context.Context) ([]sdui.UIPatch, error) { return nil, nil }

func (p *EnterpriseCloudPlugin) buildPage() sdui.UINode {
	p.mu.RLock()
	cfg := p.cfg
	azCalls := p.azureCalls
	vxCalls := p.vertexCalls
	tokCount := len(p.tokens)
	lastErr := p.lastError
	p.mu.RUnlock()

	kpis := sdui.Grid(4,
		sdui.KpiMetric("Azure OpenAI 调用", fmt.Sprintf("%d", azCalls), "API Key / Entra ID 双鉴权", sdui.ToneAccent),
		sdui.KpiMetric("Google Vertex AI 调用", fmt.Sprintf("%d", vxCalls), "Gemini + Claude on Vertex", sdui.ToneSuccess),
		sdui.KpiMetric("OAuth 令牌缓存", fmt.Sprintf("%d", tokCount), "提前 5 分钟自动静默续签", sdui.ToneNeutral),
		sdui.KpiMetric("Deployment 映射", fmt.Sprintf("%d", len(cfg.AzureDeploymentMap)), "模型名 → Azure 部署 ID", sdui.ToneWarning),
	).WithID("ent-cloud-kpi")

	azureCard := sdui.MesoCard("Azure OpenAI 默认路由与 Deployment 映射",
		sdui.SettingRow("默认 api-version", "渠道未单独指定时自动附加到部署 URL",
			sdui.Input("azure_api_version", "2024-10-21", cfg.AzureAPIVersion).WithProp("width", 180).WithID("ent-az-ver")),
		sdui.Divider(),
		sdui.SettingRow("优先使用 Entra ID OAuth2", "配置 tenant_id/client_id/client_secret 时自动换取 Bearer Token",
			sdui.Switch("prefer_entra_id", cfg.PreferEntraID).WithID("ent-az-entra")),
		sdui.Divider(),
		sdui.SettingRow("模型 → Deployment 映射（逗号分隔）", "格式：gpt-4o=prod-gpt4o, gpt-4o-mini=prod-mini",
			sdui.Input("deployment_map_text", "gpt-4o=prod-gpt4o, o3-mini=prod-o3", formatDeploymentMap(cfg.AzureDeploymentMap)).WithProp("width", 320).WithID("ent-az-map")),
	).WithID("ent-azure-card")

	vertexCard := sdui.MesoCard("Google Vertex AI 默认区域与鉴权（纯 Go RS256 JWT）",
		sdui.SettingRow("默认 GCP Project ID", "也可直接从渠道 Service Account JSON 自动读取",
			sdui.Input("vertex_project_id", "my-gcp-project-id", cfg.VertexProjectID).WithProp("width", 240).WithID("ent-vx-proj")),
		sdui.Divider(),
		sdui.SettingRow("默认区域 (Location)", "支持 us-central1 / global / europe-west4 / asia-northeast1",
			sdui.Select("vertex_location", []string{"us-central1", "global", "us-east5", "europe-west4", "asia-northeast1"}, cfg.VertexLocation).WithID("ent-vx-loc")),
		sdui.Divider(),
		sdui.SettingRow("Claude on Vertex 版本头", "调用 Anthropic on Vertex (:streamRawPredict) 时注入",
			sdui.Input("vertex_anthropic_version", "vertex-2023-10-16", cfg.VertexAnthropicVer).WithProp("width", 200).WithID("ent-vx-clver")),
		sdui.Divider(),
		sdui.Row(
			func() sdui.UINode {
				if lastErr != "" {
					return sdui.Badge("最近错误: "+lastErr, sdui.ToneDanger)
				}
				return sdui.Badge("纯 Go RS256 签名就绪（零 CGO）", sdui.ToneSuccess)
			}(),
			sdui.Spacer(0),
			sdui.Button("清空令牌缓存", "clear_token_cache", sdui.ToneNeutral).WithID("ent-clear-tok"),
			sdui.Button("保存企业云配置", "save_enterprise_config", sdui.ToneAccent).WithID("ent-save-btn"),
		).WithProp("gap", 8),
	).WithID("ent-vertex-card")

	guideCard := sdui.MesoCard("渠道凭证填写指南",
		sdui.KeyValueRow("Azure OpenAI (API Key)", "上游提供商选「Azure OpenAI」，填 Base URL (https://<res>.openai.azure.com) 与 api_key"),
		sdui.KeyValueRow("Azure OpenAI (Entra ID)", "凭证 JSON 填 tenant_id / client_id / client_secret，自动换取 cognitiveservices Token"),
		sdui.KeyValueRow("Vertex AI (Gemini / Claude)", "上游提供商选「Google Vertex AI」，API Key 直接粘贴 GCP Service Account JSON 即可"),
	).WithID("ent-guide-card")

	return sdui.Column(kpis, azureCard, vertexCard, guideCard).WithID("enterprise-cloud-root").WithProp("gap", 12)
}

func parseDeploymentMap(text string) map[string]string {
	out := make(map[string]string)
	for _, entry := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == '\n' || r == ';' }) {
		k, v, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}

func formatDeploymentMap(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ", ")
}

func credStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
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
