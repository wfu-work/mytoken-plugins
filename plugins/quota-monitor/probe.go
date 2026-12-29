package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maxProbeResponseBytes = 2 << 20

// probeResult captures normalized live telemetry from any upstream balance/quota probe.
type probeResult struct {
	Balance        *BalanceDetail
	PlanBadge      string
	WindowUpdates  []windowProbeUpdate
	ReplaceWindows bool // true when authoritative CLI/API returns the exact active pool set
	ProbeSource    string
	LatencyMs      int
	ResolvedURL    string   // exact upstream URL that succeeded
	AttemptedURLs  []string // diagnostic trace of endpoints tried
}

type windowProbeUpdate struct {
	BucketID      string
	LabelZh       string
	LabelEn       string
	GroupTag      string
	ModelPattern  string
	DurationHours float64
	UsedPct       float64
	ResetAt       time.Time
	Untouched     bool
	Description   string
}

func isAgyCLIModeAccount(acct MonitoredAccount) bool {
	if acct.Platform != "antigravity" {
		return false
	}
	if acct.CLIMode {
		return true
	}
	// Default zero-login CLI mode whenever no OAuth token is configured.
	return strings.TrimSpace(acct.APIKey) == ""
}

func isCodexCLIModeAccount(acct MonitoredAccount) bool {
	if acct.Platform != "codex_oauth" {
		return false
	}
	if acct.CLIMode {
		return true
	}
	// Default zero-login CLI mode whenever no OAuth token is configured.
	return strings.TrimSpace(acct.APIKey) == ""
}

func isClaudeCLIModeAccount(acct MonitoredAccount) bool {
	if acct.Platform != "claude_oauth" {
		return false
	}
	if acct.CLIMode {
		return true
	}
	// Default zero-login CLI / statusLine mode whenever no OAuth token is configured.
	return strings.TrimSpace(acct.APIKey) == ""
}

func isCLIModeAccount(acct MonitoredAccount) bool {
	return isAgyCLIModeAccount(acct) || isCodexCLIModeAccount(acct) || isClaudeCLIModeAccount(acct)
}

func (p *QuotaMonitorPlugin) probeAccount(ctx context.Context, acct MonitoredAccount) (*probeResult, error) {
	if isAgyCLIModeAccount(acct) {
		start := time.Now()
		res, err := p.probeAgyCLIQuota(ctx, acct)
		if err != nil {
			return nil, err
		}
		if res == nil {
			res = &probeResult{}
		}
		res.LatencyMs = int(time.Since(start).Milliseconds())
		if res.ProbeSource == "" {
			res.ProbeSource = "agy_cli"
		}
		return res, nil
	}
	if isCodexCLIModeAccount(acct) {
		start := time.Now()
		res, err := p.probeCodexCLIQuota(ctx, acct)
		if err != nil {
			return nil, err
		}
		if res == nil {
			res = &probeResult{}
		}
		res.LatencyMs = int(time.Since(start).Milliseconds())
		if res.ProbeSource == "" {
			res.ProbeSource = "codex_cli"
		}
		return res, nil
	}
	if isClaudeCLIModeAccount(acct) {
		start := time.Now()
		res, err := p.probeClaudeCLIQuota(ctx, acct)
		if err != nil {
			return nil, err
		}
		if res == nil {
			res = &probeResult{}
		}
		res.LatencyMs = int(time.Since(start).Milliseconds())
		if res.ProbeSource == "" {
			res.ProbeSource = "claude_cli"
		}
		return res, nil
	}

	spec := findPlatformSpec(acct.Platform)
	if !spec.SupportsProbe && strings.TrimSpace(acct.EndpointURL) == "" {
		return nil, fmt.Errorf("平台 %s 为被动响应头/本地预算模式，无需远端余额接口探测", spec.ID)
	}
	endpoint := strings.TrimSpace(acct.EndpointURL)
	if endpoint == "" {
		endpoint = spec.DefaultEndpoint
	}
	if endpoint == "" {
		return nil, fmt.Errorf("未配置余额/额度查询地址")
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("无效的查询地址: %s", endpoint)
	}
	apiKey := strings.TrimSpace(acct.APIKey)
	if apiKey == "" && acct.Platform != "custom_http" {
		return nil, fmt.Errorf("未配置 API Key 或 OAuth Token，无法发起远端查询（仍可通过网关被动统计实占/预占）")
	}

	client := p.httpClient(acct.ProxyURL)
	start := time.Now()

	var res *probeResult
	switch acct.Platform {
	case "deepseek":
		res, err = probeDeepSeek(ctx, client, endpoint, apiKey)
	case "moonshot":
		res, err = probeMoonshot(ctx, client, endpoint, apiKey)
	case "openrouter":
		res, err = probeOpenRouter(ctx, client, endpoint, apiKey)
	case "siliconflow":
		res, err = probeSiliconFlow(ctx, client, endpoint, apiKey)
	case "newapi":
		res, err = probeNewAPI(ctx, client, endpoint, apiKey, acct.ExtraHeaderName, acct.ExtraHeaderVal)
	case "claude_oauth":
		res, err = probeClaudeOAuth(ctx, client, endpoint, apiKey)
	case "codex_oauth":
		res, err = probeCodexOAuth(ctx, client, endpoint, apiKey)
	case "antigravity", "gemini_cli":
		res, err = probeCloudCodeQuota(ctx, client, endpoint, apiKey)
	case "openai_api":
		res, err = probeOpenAICosts(ctx, client, endpoint, apiKey)
	case "github_copilot":
		res, err = probeGitHubCopilot(ctx, client, endpoint, apiKey)
	case "grok_cli":
		res, err = probeGrokSubscriptions(ctx, client, endpoint, apiKey)
	default:
		res, err = probeCustomHTTP(ctx, client, endpoint, apiKey, acct)
	}
	if err != nil {
		return res, err
	}
	if res == nil {
		res = &probeResult{}
	}
	res.LatencyMs = int(time.Since(start).Milliseconds())
	if res.ProbeSource == "" {
		res.ProbeSource = "http_api"
	}
	if res.ResolvedURL == "" {
		res.ResolvedURL = endpoint
	}
	return res, nil
}

func doJSONRequest(ctx context.Context, client *http.Client, method, rawURL string, headers map[string]string, body []byte) ([]byte, http.Header, int, error) {
	var rdr io.Reader
	if len(body) > 0 {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		return nil, nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "myToken-QuotaMonitor/1.0")
	for k, v := range headers {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeResponseBytes))
	if err != nil {
		return nil, resp.Header, resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 160 {
			snippet = snippet[:160] + "…"
		}
		return raw, resp.Header, resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
	}
	return raw, resp.Header, resp.StatusCode, nil
}

// 1. DeepSeek: GET /user/balance
func probeDeepSeek(ctx context.Context, client *http.Client, endpoint, apiKey string) (*probeResult, error) {
	raw, _, _, err := doJSONRequest(ctx, client, http.MethodGet, endpoint, map[string]string{
		"Authorization": "Bearer " + apiKey,
	}, nil)
	if err != nil {
		return nil, err
	}
	var payload struct {
		IsAvailable  bool `json:"is_available"`
		BalanceInfos []struct {
			Currency        string `json:"currency"`
			TotalBalance    string `json:"total_balance"`
			GrantedBalance  string `json:"granted_balance"`
			ToppedUpBalance string `json:"topped_up_balance"`
		} `json:"balance_infos"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("解析 DeepSeek 响应失败: %w", err)
	}
	if len(payload.BalanceInfos) == 0 {
		return nil, fmt.Errorf("DeepSeek 未返回 balance_infos")
	}
	info := payload.BalanceInfos[0]
	for _, b := range payload.BalanceInfos {
		if strings.EqualFold(b.Currency, "CNY") || strings.EqualFold(b.Currency, "USD") {
			if parseFloatLoose(b.TotalBalance) > 0 {
				info = b
				break
			}
		}
	}
	tot := parseFloatLoose(info.TotalBalance)
	grant := parseFloatLoose(info.GrantedBalance)
	topup := parseFloatLoose(info.ToppedUpBalance)
	cur := nonEmpty(strings.ToUpper(info.Currency), "CNY")
	return &probeResult{
		Balance: &BalanceDetail{
			Available:  tot,
			Total:      tot,
			Granted:    grant,
			ToppedUp:   topup,
			Currency:   cur,
			RawSummary: fmt.Sprintf("%s%.2f (赠金 %s%.2f / 充值 %s%.2f)", currencySymbol(cur), tot, currencySymbol(cur), grant, currencySymbol(cur), topup),
		},
	}, nil
}

// 2. Moonshot Kimi: GET /v1/users/me/balance
func probeMoonshot(ctx context.Context, client *http.Client, endpoint, apiKey string) (*probeResult, error) {
	raw, _, _, err := doJSONRequest(ctx, client, http.MethodGet, endpoint, map[string]string{
		"Authorization": "Bearer " + apiKey,
	}, nil)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data struct {
			AvailableBalance float64 `json:"available_balance"`
			VoucherBalance   float64 `json:"voucher_balance"`
			CashBalance      float64 `json:"cash_balance"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("解析 Kimi 响应失败: %w", err)
	}
	cur := "CNY"
	if strings.Contains(strings.ToLower(endpoint), "moonshot.ai") {
		cur = "USD"
	}
	d := payload.Data
	return &probeResult{
		Balance: &BalanceDetail{
			Available:  d.AvailableBalance,
			Total:      d.AvailableBalance,
			Granted:    d.VoucherBalance,
			ToppedUp:   d.CashBalance,
			Currency:   cur,
			RawSummary: fmt.Sprintf("%s%.2f (代金券 %s%.2f / 现金 %s%.2f)", currencySymbol(cur), d.AvailableBalance, currencySymbol(cur), d.VoucherBalance, currencySymbol(cur), d.CashBalance),
		},
	}, nil
}

// 3. OpenRouter: GET /api/v1/credits (with /api/v1/auth/key fallback & enrichment)
func probeOpenRouter(ctx context.Context, client *http.Client, endpoint, apiKey string) (*probeResult, error) {
	headers := map[string]string{"Authorization": "Bearer " + apiKey}
	raw, _, _, err := doJSONRequest(ctx, client, http.MethodGet, endpoint, headers, nil)
	if err == nil {
		var credits struct {
			Data struct {
				TotalCredits float64 `json:"total_credits"`
				TotalUsage   float64 `json:"total_usage"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &credits) == nil && (credits.Data.TotalCredits > 0 || credits.Data.TotalUsage > 0) {
			rem := credits.Data.TotalCredits - credits.Data.TotalUsage
			if rem < 0 {
				rem = 0
			}
			bal := &BalanceDetail{
				Available: rem,
				Total:     credits.Data.TotalCredits,
				Used:      credits.Data.TotalUsage,
				Currency:  "USD",
			}
			// Enrich with key daily/weekly/monthly usage when available.
			keyURL := strings.Replace(endpoint, "/credits", "/auth/key", 1)
			if keyURL != endpoint {
				if kRaw, _, _, kErr := doJSONRequest(ctx, client, http.MethodGet, keyURL, headers, nil); kErr == nil {
					var kd struct {
						Data struct {
							UsageDaily   float64 `json:"usage_daily"`
							UsageWeekly  float64 `json:"usage_weekly"`
							UsageMonthly float64 `json:"usage_monthly"`
						} `json:"data"`
					}
					if json.Unmarshal(kRaw, &kd) == nil {
						bal.DailyUsedUSD = kd.Data.UsageDaily
						bal.WeeklyUsedUSD = kd.Data.UsageWeekly
						bal.MonthlyUsedUSD = kd.Data.UsageMonthly
					}
				}
			}
			return &probeResult{Balance: bal}, nil
		}
	}

	// Fallback to /api/v1/auth/key for key-scoped API keys.
	keyURL := endpoint
	if strings.HasSuffix(endpoint, "/credits") {
		keyURL = strings.TrimSuffix(endpoint, "/credits") + "/auth/key"
	}
	kRaw, _, _, kErr := doJSONRequest(ctx, client, http.MethodGet, keyURL, headers, nil)
	if kErr != nil {
		if err != nil {
			return nil, err
		}
		return nil, kErr
	}
	var kp struct {
		Data struct {
			Label          string   `json:"label"`
			Usage          float64  `json:"usage"`
			UsageDaily     float64  `json:"usage_daily"`
			UsageWeekly    float64  `json:"usage_weekly"`
			UsageMonthly   float64  `json:"usage_monthly"`
			Limit          *float64 `json:"limit"`
			LimitRemaining *float64 `json:"limit_remaining"`
		} `json:"data"`
	}
	if err := json.Unmarshal(kRaw, &kp); err != nil {
		return nil, fmt.Errorf("解析 OpenRouter 响应失败: %w", err)
	}
	bal := &BalanceDetail{
		Used:           kp.Data.Usage,
		DailyUsedUSD:   kp.Data.UsageDaily,
		WeeklyUsedUSD:  kp.Data.UsageWeekly,
		MonthlyUsedUSD: kp.Data.UsageMonthly,
		Currency:       "USD",
	}
	if kp.Data.Limit != nil {
		bal.Total = *kp.Data.Limit
		if kp.Data.LimitRemaining != nil {
			bal.Available = *kp.Data.LimitRemaining
		} else if rem := *kp.Data.Limit - kp.Data.Usage; rem > 0 {
			bal.Available = rem
		}
	} else {
		bal.Unlimited = true
	}
	return &probeResult{Balance: bal}, nil
}

// 4. SiliconFlow: GET /v1/user/info
func probeSiliconFlow(ctx context.Context, client *http.Client, endpoint, apiKey string) (*probeResult, error) {
	raw, _, _, err := doJSONRequest(ctx, client, http.MethodGet, endpoint, map[string]string{
		"Authorization": "Bearer " + apiKey,
	}, nil)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data struct {
			Balance       any `json:"balance"`
			ChargeBalance any `json:"chargeBalance"`
			TotalBalance  any `json:"totalBalance"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("解析硅基流动响应失败: %w", err)
	}
	grant := parseAnyFloat(payload.Data.Balance)
	charge := parseAnyFloat(payload.Data.ChargeBalance)
	total := parseAnyFloat(payload.Data.TotalBalance)
	if total == 0 && (grant > 0 || charge > 0) {
		total = grant + charge
	}
	return &probeResult{
		Balance: &BalanceDetail{
			Available:  total,
			Total:      total,
			Granted:    grant,
			ToppedUp:   charge,
			Currency:   "CNY",
			RawSummary: fmt.Sprintf("¥%.2f (赠金 ¥%.2f / 充值 ¥%.2f)", total, grant, charge),
		},
	}, nil
}

// 5. New API / One API / Veloera / VoAPI / Sub2API Relay
func probeNewAPI(ctx context.Context, client *http.Client, baseURL, apiKey, extraHdrName, extraHdrVal string) (*probeResult, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	base = strings.TrimSuffix(base, "/v1")

	// Mode A: User-level /api/user/self when New-Api-User (or explicit /api/user/self path) is provided.
	if strings.Contains(base, "/api/user/self") || strings.EqualFold(strings.TrimSpace(extraHdrName), "New-Api-User") {
		selfURL := base
		if !strings.Contains(selfURL, "/api/user/self") {
			selfURL += "/api/user/self"
		}
		hdrs := map[string]string{"Authorization": "Bearer " + apiKey}
		if extraHdrName != "" && extraHdrVal != "" {
			hdrs[extraHdrName] = extraHdrVal
		}
		raw, _, status, err := doJSONRequest(ctx, client, http.MethodGet, selfURL, hdrs, nil)
		if err != nil {
			return &probeResult{
				ResolvedURL:   selfURL,
				AttemptedURLs: []string{fmt.Sprintf("GET %s -> %v", selfURL, err)},
			}, fmt.Errorf("GET %s 失败 (HTTP %d): %w", selfURL, status, err)
		}
		var self struct {
			Success bool `json:"success"`
			Data    struct {
				Quota          float64 `json:"quota"`
				UsedQuota      float64 `json:"used_quota"`
				UnlimitedQuota bool    `json:"unlimited_quota"`
				Group          string  `json:"group"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &self); err != nil {
			return &probeResult{ResolvedURL: selfURL}, fmt.Errorf("解析 New API %s 失败: %w", selfURL, err)
		}
		const quotaPerUSD = 500000.0
		avail := self.Data.Quota / quotaPerUSD
		used := self.Data.UsedQuota / quotaPerUSD
		return &probeResult{
			PlanBadge:     nonEmpty(self.Data.Group, "New API"),
			ResolvedURL:   selfURL,
			AttemptedURLs: []string{fmt.Sprintf("GET %s -> HTTP 200", selfURL)},
			Balance: &BalanceDetail{
				Available: avail,
				Used:      used,
				Total:     avail + used,
				Unlimited: self.Data.UnlimitedQuota,
				Currency:  "USD",
			},
		}, nil
	}

	// Mode B: API-Key multi-endpoint auto-cascade covering One API, New API v0.5+, Sub2API, Veloera, VoAPI.
	headers := map[string]string{
		"Authorization": "Bearer " + apiKey,
		"x-api-key":     apiKey,
	}
	if extraHdrName != "" && extraHdrVal != "" {
		headers[extraHdrName] = extraHdrVal
	}
	var attempted []string

	trySub2APIUsage := func(targetURL string) (*probeResult, bool) {
		raw, _, _, err := doJSONRequest(ctx, client, http.MethodGet, targetURL, headers, nil)
		if err != nil {
			attempted = append(attempted, fmt.Sprintf("GET %s -> %v", targetURL, err))
			return nil, false
		}
		res, ok := parseSub2APIUsage(raw, targetURL, append(append([]string(nil), attempted...), fmt.Sprintf("GET %s -> HTTP 200", targetURL)), time.Now().UTC())
		if !ok {
			attempted = append(attempted, fmt.Sprintf("GET %s -> 响应非 Sub2API 额度结构", targetURL))
			return nil, false
		}
		return res, true
	}

	// Fast-path when user explicitly passed a Sub2API usage endpoint URL.
	if strings.HasSuffix(base, "/v1/usage") || strings.HasSuffix(base, "/backend-api/wham/usage") {
		if res, ok := trySub2APIUsage(base); ok {
			return res, nil
		}
		return &probeResult{AttemptedURLs: attempted}, fmt.Errorf("Sub2API 余额接口未命中 (%s)", strings.Join(attempted, " | "))
	}

	tryBillingPair := func(prefix string) (*probeResult, bool) {
		subURL := base + prefix + "/dashboard/billing/subscription"
		subRaw, _, _, err := doJSONRequest(ctx, client, http.MethodGet, subURL, headers, nil)
		if err != nil {
			attempted = append(attempted, fmt.Sprintf("GET %s -> %v", subURL, err))
			return nil, false
		}
		var sub struct {
			HardLimitUSD       float64 `json:"hard_limit_usd"`
			SystemHardLimitUSD float64 `json:"system_hard_limit_usd"`
			HasPaymentMethod   bool    `json:"has_payment_method"`
		}
		if err := json.Unmarshal(subRaw, &sub); err != nil {
			attempted = append(attempted, fmt.Sprintf("GET %s -> 非法 JSON", subURL))
			return nil, false
		}
		limit := sub.HardLimitUSD
		if limit <= 0 {
			limit = sub.SystemHardLimitUSD
		}
		if limit <= 0 && !sub.HasPaymentMethod && !strings.Contains(string(subRaw), "hard_limit_usd") {
			attempted = append(attempted, fmt.Sprintf("GET %s -> 响应不含 hard_limit_usd", subURL))
			return nil, false
		}

		now := time.Now().UTC()
		usageURL := fmt.Sprintf("%s%s/dashboard/billing/usage?start_date=%s&end_date=%s",
			base, prefix, now.AddDate(0, 0, -90).Format("2006-01-02"), now.AddDate(0, 0, 1).Format("2006-01-02"))
		var usedUSD float64
		if uRaw, _, _, uErr := doJSONRequest(ctx, client, http.MethodGet, usageURL, headers, nil); uErr == nil {
			var u struct {
				TotalUsage float64 `json:"total_usage"` // US cents on OpenAI/One-API schema
			}
			if json.Unmarshal(uRaw, &u) == nil {
				usedUSD = u.TotalUsage / 100.0
			}
		}
		avail := limit - usedUSD
		if avail < 0 {
			avail = 0
		}
		attempted = append(attempted, fmt.Sprintf("GET %s -> HTTP 200", subURL))
		return &probeResult{
			ResolvedURL:   subURL,
			AttemptedURLs: attempted,
			Balance: &BalanceDetail{
				Available: avail,
				Total:     limit,
				Used:      usedUSD,
				Unlimited: limit >= 100_000_000,
				Currency:  "USD",
			},
		}, true
	}

	// 1) /v1/dashboard/billing/subscription (One API / New API)
	if res, ok := tryBillingPair("/v1"); ok {
		return res, nil
	}
	// 2) /dashboard/billing/subscription (relays without /v1 prefix)
	if res, ok := tryBillingPair(""); ok {
		return res, nil
	}
	// 3) /v1/usage (Sub2API official key-scoped balance & subscription usage endpoint)
	if res, ok := trySub2APIUsage(base + "/v1/usage"); ok {
		return res, nil
	}
	// 4) /backend-api/wham/usage (Sub2API CodexBar / CC-Switch compatibility endpoint)
	if res, ok := trySub2APIUsage(base + "/backend-api/wham/usage"); ok {
		return res, nil
	}

	// 5) /api/usage/token (New API v0.5+ / Veloera / Done Hub token usage endpoint)
	tokenUsageURL := base + "/api/usage/token"
	if raw, _, _, err := doJSONRequest(ctx, client, http.MethodGet, tokenUsageURL, headers, nil); err == nil {
		var doc map[string]any
		if json.Unmarshal(raw, &doc) == nil {
			dataObj := doc
			if nested, ok := doc["data"].(map[string]any); ok {
				dataObj = nested
			}
			granted, hasG := extractJSONFloat(dataObj, "total_granted")
			used, hasU := extractJSONFloat(dataObj, "total_used")
			avail, hasA := extractJSONFloat(dataObj, "total_available")
			if hasG || hasU || hasA {
				scale := 1.0
				if qpu, ok := extractJSONFloat(dataObj, "quota_per_unit"); ok && qpu > 1 {
					scale = 1.0 / qpu
				} else if granted >= 10000 || avail >= 10000 || used >= 10000 {
					// New API raw quota units: 500,000 = $1.00
					scale = 1.0 / 500000.0
				}
				granted *= scale
				used *= scale
				avail *= scale
				if !hasA && granted >= used {
					avail = granted - used
				}
				unlimited, _ := dataObj["unlimited_quota"].(bool)
				badge := nonEmpty(extractJSONString(dataObj, "name"), "New API Token")
				attempted = append(attempted, fmt.Sprintf("GET %s -> HTTP 200", tokenUsageURL))
				return &probeResult{
					PlanBadge:     badge,
					ResolvedURL:   tokenUsageURL,
					AttemptedURLs: attempted,
					Balance: &BalanceDetail{
						Available: avail,
						Total:     granted,
						Used:      used,
						Unlimited: unlimited,
						Currency:  "USD",
					},
				}, nil
			}
			attempted = append(attempted, fmt.Sprintf("GET %s -> 响应不含额度字段", tokenUsageURL))
		}
	} else {
		attempted = append(attempted, fmt.Sprintf("GET %s -> %v", tokenUsageURL, err))
	}

	// 6) /v1/billing/credit_grants (OpenAI credit grants schema)
	grantsURL := base + "/v1/billing/credit_grants"
	if raw, _, _, err := doJSONRequest(ctx, client, http.MethodGet, grantsURL, headers, nil); err == nil {
		var doc map[string]any
		if json.Unmarshal(raw, &doc) == nil {
			granted, hasG := extractJSONFloat(doc, "total_granted")
			used, hasU := extractJSONFloat(doc, "total_used")
			avail, hasA := extractJSONFloat(doc, "total_available")
			if hasG || hasU || hasA {
				if !hasA && granted >= used {
					avail = granted - used
				}
				attempted = append(attempted, fmt.Sprintf("GET %s -> HTTP 200", grantsURL))
				return &probeResult{
					ResolvedURL:   grantsURL,
					AttemptedURLs: attempted,
					Balance: &BalanceDetail{
						Available: avail,
						Total:     granted,
						Used:      used,
						Currency:  "USD",
					},
				}, nil
			}
		}
	} else {
		attempted = append(attempted, fmt.Sprintf("GET %s -> %v", grantsURL, err))
	}

	return &probeResult{
		AttemptedURLs: attempted,
	}, fmt.Errorf("中转站余额接口均未命中 (%s)", strings.Join(attempted, " | "))
}

// parseSub2APIUsage decodes Sub2API's `/v1/usage` and `/backend-api/wham/usage` responses
// across wallet balance mode, subscription pool mode (daily/weekly/monthly limits), and rate_limit windows.
func parseSub2APIUsage(raw []byte, resolvedURL string, attempted []string, now time.Time) (*probeResult, bool) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil || len(root) == 0 {
		return nil, false
	}
	doc := root
	if nested, ok := root["data"].(map[string]any); ok && len(nested) > 0 {
		doc = nested
	}

	// Recognize Sub2API payloads by any of their characteristic keys.
	_, hasIsValid := doc["isValid"]
	_, hasPlanName := doc["planName"]
	_, hasPlanSnake := doc["plan_name"]
	_, hasRemaining := doc["remaining"]
	_, hasBalance := doc["balance"]
	subObj, hasSub := doc["subscription"].(map[string]any)
	s2aObj, hasS2A := doc["sub2api"].(map[string]any)
	rlObj, hasRL := doc["rate_limit"].(map[string]any)
	if !hasIsValid && !hasPlanName && !hasPlanSnake && !hasRemaining && !hasBalance && !hasSub && !hasS2A && !hasRL {
		return nil, false
	}

	badge := nonEmpty(
		extractJSONString(doc, "planName"),
		extractJSONString(doc, "plan_name"),
		extractJSONString(doc, "plan_type"),
		"Sub2API",
	)
	currency := nonEmpty(strings.ToUpper(extractJSONString(doc, "unit")), "USD")
	if currency != "CNY" && currency != "EUR" {
		currency = "USD"
	}

	bal := &BalanceDetail{Currency: currency}
	hasAnyBalance := false
	var winUpdates []windowProbeUpdate

	// 1. Top-level wallet/remaining fields (`/v1/usage`)
	if rem, ok := extractJSONFloat(doc, "remaining"); ok {
		hasAnyBalance = true
		if rem < 0 {
			bal.Unlimited = true
		} else {
			bal.Available = rem
		}
	} else if bVal, ok := extractJSONFloat(doc, "balance"); ok {
		hasAnyBalance = true
		if bVal < 0 {
			bal.Unlimited = true
		} else {
			bal.Available = bVal
		}
	}

	// Optional today / total spend counters (`/v1/usage`)
	if v, ok := extractJSONFloat(doc, "today.cost"); ok {
		bal.DailyUsedUSD = v
	} else if v, ok := extractJSONFloat(doc, "today.spend"); ok {
		bal.DailyUsedUSD = v
	} else if v, ok := extractJSONFloat(doc, "usage.today.cost"); ok {
		bal.DailyUsedUSD = v
	} else if v, ok := extractJSONFloat(doc, "usage.today.spend"); ok {
		bal.DailyUsedUSD = v
	}
	if v, ok := extractJSONFloat(doc, "total.cost"); ok {
		bal.Used = v
	} else if v, ok := extractJSONFloat(doc, "total.spend"); ok {
		bal.Used = v
	} else if v, ok := extractJSONFloat(doc, "usage.total.cost"); ok {
		bal.Used = v
	} else if v, ok := extractJSONFloat(doc, "usage.total.spend"); ok {
		bal.Used = v
	}
	if totalQ, ok := extractJSONFloat(doc, "total_quota"); ok && totalQ > 0 {
		bal.Total = totalQ
		hasAnyBalance = true
	}

	// 2. Subscription sliding limits (`/v1/usage` -> `subscription` object)
	if hasSub {
		addSubWin := func(id, zh, en string, durHours float64, used, lim float64) {
			if lim <= 0 {
				return
			}
			pct := clampPercent((used / lim) * 100.0)
			winUpdates = append(winUpdates, windowProbeUpdate{
				BucketID:      id,
				LabelZh:       zh,
				LabelEn:       en,
				GroupTag:      "sub2api",
				DurationHours: durHours,
				UsedPct:       pct,
				ResetAt:       now.Add(time.Duration(durHours) * time.Hour),
				Description:   fmt.Sprintf("$%.2f / $%.2f", used, lim),
			})
		}
		dUsed, _ := extractJSONFloat(subObj, "daily_usage_usd")
		dLim, _ := extractJSONFloat(subObj, "daily_limit_usd")
		wUsed, _ := extractJSONFloat(subObj, "weekly_usage_usd")
		wLim, _ := extractJSONFloat(subObj, "weekly_limit_usd")
		mUsed, _ := extractJSONFloat(subObj, "monthly_usage_usd")
		mLim, _ := extractJSONFloat(subObj, "monthly_limit_usd")
		if dUsed > 0 {
			bal.DailyUsedUSD = dUsed
		}
		if wUsed > 0 {
			bal.WeeklyUsedUSD = wUsed
		}
		if mUsed > 0 {
			bal.MonthlyUsedUSD = mUsed
		}
		addSubWin("sub2api_daily", "日限 (Sub2API)", "Daily (Sub2API)", 24, dUsed, dLim)
		addSubWin("sub2api_weekly", "周限 (Sub2API)", "Weekly (Sub2API)", 168, wUsed, wLim)
		addSubWin("sub2api_monthly", "月限 (Sub2API)", "Monthly (Sub2API)", 720, mUsed, mLim)
		if !hasAnyBalance && mLim > 0 {
			bal.Total = mLim
			bal.Used = mUsed
			if mLim >= mUsed {
				bal.Available = mLim - mUsed
			}
			hasAnyBalance = true
		} else if !hasAnyBalance && dLim > 0 {
			bal.Total = dLim
			bal.Used = dUsed
			if dLim >= dUsed {
				bal.Available = dLim - dUsed
			}
			hasAnyBalance = true
		}
		if bal.Total == 0 && bal.Available > 0 && bal.Used > 0 {
			bal.Total = bal.Available + bal.Used
		}
	}

	// 3. `/backend-api/wham/usage` -> `sub2api` + `rate_limit` blocks
	if hasS2A {
		dLim, _ := extractJSONFloat(s2aObj, "daily_limit_usd")
		dUsed, _ := extractJSONFloat(s2aObj, "daily_used_usd")
		dRem, hasDRem := extractJSONFloat(s2aObj, "daily_remaining_usd")
		wBal, hasWBal := extractJSONFloat(s2aObj, "wallet_balance_usd")
		resetAt := parseFlexibleTime(s2aObj["reset_at"])
		if dUsed > 0 {
			bal.DailyUsedUSD = dUsed
		}
		if hasWBal {
			bal.Available = wBal
			hasAnyBalance = true
		} else if hasDRem {
			bal.Available = dRem
			hasAnyBalance = true
		}
		if dLim > 0 {
			if bal.Total == 0 {
				bal.Total = dLim
			}
			if bal.Used == 0 {
				bal.Used = dUsed
			}
			pct := clampPercent((dUsed / dLim) * 100.0)
			if resetAt.IsZero() {
				resetAt = now.Add(24 * time.Hour)
			}
			winUpdates = append(winUpdates, windowProbeUpdate{
				BucketID:      "sub2api_daily",
				LabelZh:       "日限 (Sub2API)",
				LabelEn:       "Daily (Sub2API)",
				GroupTag:      "sub2api",
				DurationHours: 24,
				UsedPct:       pct,
				ResetAt:       resetAt,
				Description:   fmt.Sprintf("$%.2f / $%.2f", dUsed, dLim),
			})
		}
		if badge == "Sub2API" && hasWBal && dLim > 0 {
			bal.RawSummary = fmt.Sprintf("钱包 $%.2f · 今日 $%.2f / $%.2f", wBal, dUsed, dLim)
		}
	}
	if hasRL && len(winUpdates) == 0 {
		parseRLWin := func(key, id, zh, en string, fallbackHrs float64) {
			w, ok := rlObj[key].(map[string]any)
			if !ok {
				return
			}
			pct := normalizePercent(parseAnyFloat(w["used_percent"]))
			durHrs := fallbackHrs
			if sec := parseAnyFloat(w["limit_window_seconds"]); sec > 0 {
				durHrs = sec / 3600.0
			}
			resetAt := parseFlexibleTime(w["reset_at"])
			if resetAt.IsZero() {
				if sec := parseAnyFloat(w["reset_after_seconds"]); sec > 0 {
					resetAt = now.Add(time.Duration(sec) * time.Second)
				}
			}
			winUpdates = append(winUpdates, windowProbeUpdate{
				BucketID:      id,
				LabelZh:       zh,
				LabelEn:       en,
				GroupTag:      "sub2api",
				DurationHours: durHrs,
				UsedPct:       pct,
				ResetAt:       resetAt,
			})
		}
		parseRLWin("primary_window", "sub2api_primary", "主窗口 (Sub2API)", "Primary (Sub2API)", 24)
		parseRLWin("secondary_window", "sub2api_secondary", "次窗口 (Sub2API)", "Secondary (Sub2API)", 168)
	}

	if !hasAnyBalance && len(winUpdates) == 0 {
		return nil, false
	}

	res := &probeResult{
		PlanBadge:      badge,
		ResolvedURL:    resolvedURL,
		AttemptedURLs:  attempted,
		WindowUpdates:  winUpdates,
		ReplaceWindows: len(winUpdates) > 0,
	}
	if hasAnyBalance {
		if bal.Total == 0 && !bal.Unlimited && bal.Available > 0 && bal.Used > 0 {
			bal.Total = bal.Available + bal.Used
		}
		res.Balance = bal
	}
	return res, true
}

func clampPercent(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// 6. Anthropic Claude OAuth: GET /api/oauth/usage
func probeClaudeOAuth(ctx context.Context, client *http.Client, endpoint, token string) (*probeResult, error) {
	raw, _, _, err := doJSONRequest(ctx, client, http.MethodGet, endpoint, map[string]string{
		"Authorization":  "Bearer " + token,
		"anthropic-beta": "oauth-2025-04-20",
	}, nil)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("解析 Claude OAuth 额度响应失败: %w", err)
	}
	var updates []windowProbeUpdate
	parseWin := func(key, bucketID string) {
		m, ok := doc[key].(map[string]any)
		if !ok {
			return
		}
		pct := normalizePercent(parseAnyFloat(m["utilization"]))
		resetAt := parseFlexibleTime(m["resets_at"])
		updates = append(updates, windowProbeUpdate{BucketID: bucketID, UsedPct: pct, ResetAt: resetAt})
	}
	parseWin("five_hour", "5h_all")
	parseWin("seven_day", "7d_all")
	if len(updates) == 0 {
		// Fallback for generic percentage payload.
		if pct, ok := extractJSONFloat(doc, "window_used_pct"); ok {
			updates = append(updates, windowProbeUpdate{BucketID: "5h_all", UsedPct: normalizePercent(pct)})
		}
	}
	return &probeResult{WindowUpdates: updates}, nil
}

// 7. OpenAI Codex / ChatGPT Plus·Pro: GET /backend-api/wham/usage
func probeCodexOAuth(ctx context.Context, client *http.Client, endpoint, token string) (*probeResult, error) {
	raw, _, _, err := doJSONRequest(ctx, client, http.MethodGet, endpoint, map[string]string{
		"Authorization": "Bearer " + token,
	}, nil)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("解析 Codex 额度响应失败: %w", err)
	}
	var badge string
	if plan := strings.TrimSpace(asString(doc["plan_type"])); plan != "" {
		badge = "ChatGPT " + strings.ToUpper(plan[:1]) + plan[1:]
	}
	var updates []windowProbeUpdate
	now := time.Now()
	if rl, ok := doc["rate_limit"].(map[string]any); ok {
		parseCodexWin := func(key, bucketID string) {
			w, ok := rl[key].(map[string]any)
			if !ok {
				return
			}
			pct := normalizePercent(parseAnyFloat(w["used_percent"]))
			resetAt := parseFlexibleTime(w["reset_at"])
			if resetAt.IsZero() {
				if sec := parseAnyFloat(w["reset_after_seconds"]); sec > 0 {
					resetAt = now.Add(time.Duration(sec) * time.Second)
				}
			}
			updates = append(updates, windowProbeUpdate{BucketID: bucketID, UsedPct: pct, ResetAt: resetAt})
		}
		parseCodexWin("primary_window", "5h_primary")
		parseCodexWin("secondary_window", "7d_secondary")
	}
	return &probeResult{PlanBadge: badge, WindowUpdates: updates}, nil
}

// 8. Antigravity / Gemini Cloud Code Assist: POST loadCodeAssist or custom quota JSON
func probeCloudCodeQuota(ctx context.Context, client *http.Client, endpoint, token string) (*probeResult, error) {
	method := http.MethodGet
	var body []byte
	headers := map[string]string{"Authorization": "Bearer " + token}
	if strings.Contains(endpoint, "loadCodeAssist") {
		method = http.MethodPost
		headers["Content-Type"] = "application/json"
		body = []byte(`{"metadata":{"ideType":"IDE_UNSPECIFIED","platform":"PLATFORM_UNSPECIFIED","pluginType":"GEMINI"}}`)
	}
	raw, _, _, err := doJSONRequest(ctx, client, method, endpoint, headers, body)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("解析 Google/Antigravity 配额响应失败: %w", err)
	}
	var badge string
	if tierName := extractJSONString(doc, "currentTier.name"); tierName != "" {
		badge = tierName
	} else if tierID := extractJSONString(doc, "paidTier.name"); tierID != "" {
		badge = tierID
	}
	var updates []windowProbeUpdate
	if v, ok := extractJSONFloat(doc, "gemini_5h_pct"); ok {
		updates = append(updates, windowProbeUpdate{BucketID: "5h_gemini", UsedPct: normalizePercent(v), ResetAt: parseFlexibleTime(extractJSONAny(doc, "gemini_5h_reset_at"))})
	}
	if v, ok := extractJSONFloat(doc, "gemini_7d_pct"); ok {
		updates = append(updates, windowProbeUpdate{BucketID: "7d_gemini", UsedPct: normalizePercent(v), ResetAt: parseFlexibleTime(extractJSONAny(doc, "gemini_7d_reset_at"))})
	}
	if v, ok := extractJSONFloat(doc, "claude_5h_pct"); ok {
		updates = append(updates, windowProbeUpdate{BucketID: "5h_claude_gpt", UsedPct: normalizePercent(v), ResetAt: parseFlexibleTime(extractJSONAny(doc, "claude_5h_reset_at"))})
	}
	if v, ok := extractJSONFloat(doc, "claude_7d_pct"); ok {
		updates = append(updates, windowProbeUpdate{BucketID: "7d_claude_gpt", UsedPct: normalizePercent(v), ResetAt: parseFlexibleTime(extractJSONAny(doc, "claude_7d_reset_at"))})
	}
	return &probeResult{PlanBadge: badge, WindowUpdates: updates}, nil
}

// 9. OpenAI Organization Costs API (Admin Key): GET /v1/organization/costs
func probeOpenAICosts(ctx context.Context, client *http.Client, endpoint, apiKey string) (*probeResult, error) {
	now := time.Now().UTC()
	startOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	u := endpoint
	if !strings.Contains(u, "start_time=") {
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u = fmt.Sprintf("%s%sstart_time=%d&limit=31", u, sep, startOfMonth.Unix())
	}
	raw, _, _, err := doJSONRequest(ctx, client, http.MethodGet, u, map[string]string{
		"Authorization": "Bearer " + apiKey,
	}, nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data []struct {
			Results []struct {
				Amount struct {
					Value float64 `json:"value"`
				} `json:"amount"`
			} `json:"results"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("解析 OpenAI 成本响应失败: %w", err)
	}
	var monthUSD float64
	for _, b := range resp.Data {
		for _, r := range b.Results {
			monthUSD += r.Amount.Value
		}
	}
	return &probeResult{
		Balance: &BalanceDetail{
			Used:           monthUSD,
			MonthlyUsedUSD: monthUSD,
			Currency:       "USD",
			RawSummary:     fmt.Sprintf("本月组织账单 $%.2f", monthUSD),
		},
	}, nil
}

// 10. Custom HTTP JSON dot-path probe
func probeCustomHTTP(ctx context.Context, client *http.Client, endpoint, apiKey string, acct MonitoredAccount) (*probeResult, error) {
	headers := map[string]string{}
	if apiKey != "" {
		if strings.TrimSpace(acct.ExtraHeaderName) != "" && strings.TrimSpace(acct.ExtraHeaderVal) == "" {
			headers[strings.TrimSpace(acct.ExtraHeaderName)] = apiKey
		} else {
			headers["Authorization"] = "Bearer " + apiKey
		}
	}
	if strings.TrimSpace(acct.ExtraHeaderName) != "" && strings.TrimSpace(acct.ExtraHeaderVal) != "" {
		headers[strings.TrimSpace(acct.ExtraHeaderName)] = strings.TrimSpace(acct.ExtraHeaderVal)
	}
	raw, _, _, err := doJSONRequest(ctx, client, http.MethodGet, endpoint, headers, nil)
	if err != nil {
		return nil, err
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("响应不是有效 JSON: %w", err)
	}
	scale := acct.ValueScale
	if scale <= 0 {
		scale = 1
	}
	pathAvail := nonEmpty(strings.TrimSpace(acct.JSONPathAvail), "data.balance")
	avail, ok := extractJSONFloat(doc, pathAvail)
	if !ok {
		for _, fallbackPath := range []string{"data.available_balance", "data.total_balance", "balance", "available", "quota", "data.quota"} {
			if v, found := extractJSONFloat(doc, fallbackPath); found {
				avail = v
				ok = true
				break
			}
		}
	}
	if !ok {
		return nil, fmt.Errorf("JSON 路径 %q 未提取到数值", pathAvail)
	}
	avail = math.Round(avail*scale*1e6) / 1e6
	bal := &BalanceDetail{
		Available: avail,
		Total:     avail,
		Currency:  nonEmpty(acct.Currency, "USD"),
	}
	if tp := strings.TrimSpace(acct.JSONPathTotal); tp != "" {
		if tot, found := extractJSONFloat(doc, tp); found {
			bal.Total = math.Round(tot*scale*1e6) / 1e6
			if bal.Total >= bal.Available {
				bal.Used = math.Round((bal.Total-bal.Available)*1e6) / 1e6
			}
		}
	}
	return &probeResult{Balance: bal}, nil
}

// applyUpstreamQuotaHeaders passively updates window utilization & reset timers
// from real upstream HTTP rate-limit/quota headers captured by the gateway.
func applyUpstreamQuotaHeaders(acct *MonitoredAccount, headers map[string]string, now time.Time) bool {
	if acct == nil || len(headers) == 0 {
		return false
	}
	updated := false
	setWin := func(bucketID, labelZh, labelEn string, durHours, pct float64, resetAt time.Time) {
		pct = normalizePercent(pct)
		for i := range acct.Windows {
			if acct.Windows[i].ID == bucketID {
				p := pct
				acct.Windows[i].RemoteUsedPct = &p
				if !resetAt.IsZero() {
					acct.Windows[i].ResetAt = resetAt
				}
				updated = true
				return
			}
		}
		p := pct
		acct.Windows = append(acct.Windows, WindowBucket{
			ID:            bucketID,
			LabelZh:       labelZh,
			LabelEn:       labelEn,
			DurationHours: durHours,
			RemoteUsedPct: &p,
			ResetAt:       resetAt,
		})
		updated = true
	}

	// Anthropic unified 5h / 7d OAuth headers
	if raw5h, ok := headers["anthropic-ratelimit-unified-5h-utilization"]; ok {
		pct := parseFloatLoose(raw5h)
		resetAt := parseFlexibleTime(headers["anthropic-ratelimit-unified-5h-reset"])
		setWin("5h_all", "5h 滚动窗口", "5h Window", 5, pct, resetAt)
	}
	if raw7d, ok := headers["anthropic-ratelimit-unified-7d-utilization"]; ok {
		pct := parseFloatLoose(raw7d)
		resetAt := parseFlexibleTime(headers["anthropic-ratelimit-unified-7d-reset"])
		setWin("7d_all", "7 天周限窗口", "7-Day Weekly", 168, pct, resetAt)
	}

	// OpenAI Codex headers
	if rawP, ok := headers["x-codex-primary-used-percent"]; ok {
		resetAt := parseFlexibleTime(headers["x-codex-primary-reset-at"])
		setWin("5h_primary", "5h 主窗口 (Codex)", "5h Primary", 5, parseFloatLoose(rawP), resetAt)
	}
	if rawS, ok := headers["x-codex-secondary-used-percent"]; ok {
		resetAt := parseFlexibleTime(headers["x-codex-secondary-reset-at"])
		setWin("7d_secondary", "周限次窗口 (Codex)", "Weekly Secondary", 168, parseFloatLoose(rawS), resetAt)
	}

	// Standard OpenAI / Anthropic / Groq / xAI token rate-limit headers
	remTokStr := firstHeader(headers, "x-ratelimit-remaining-tokens", "anthropic-ratelimit-tokens-remaining")
	limTokStr := firstHeader(headers, "x-ratelimit-limit-tokens", "anthropic-ratelimit-tokens-limit")
	if remTokStr != "" && limTokStr != "" {
		rem := parseFloatLoose(remTokStr)
		lim := parseFloatLoose(limTokStr)
		if lim > 0 {
			usedPct := ((lim - rem) / lim) * 100.0
			if usedPct < 0 {
				usedPct = 0
			}
			resetAt := parseRelativeOrTimeHeader(firstHeader(headers, "x-ratelimit-reset-tokens", "anthropic-ratelimit-tokens-reset"), now)
			setWin("tpm_live", "实时 TPM 窗口", "Live TPM Window", 1.0/60.0, usedPct, resetAt)
		}
	}

	if updated {
		acct.LastPassiveAt = now
		acct.PassiveSource = "upstream_headers"
	}
	return updated
}

func firstHeader(h map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(h[k]); v != "" {
			return v
		}
	}
	return ""
}

func extractJSONAny(doc any, dotPath string) any {
	cur := doc
	for _, seg := range strings.Split(strings.TrimSpace(dotPath), ".") {
		if seg == "" || cur == nil {
			continue
		}
		switch node := cur.(type) {
		case map[string]any:
			cur = node[seg]
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil
			}
			cur = node[idx]
		default:
			return nil
		}
	}
	return cur
}

func extractJSONFloat(doc any, dotPath string) (float64, bool) {
	v := extractJSONAny(doc, dotPath)
	if v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		s := strings.TrimSpace(strings.TrimLeft(x, "$¥€"))
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func extractJSONString(doc any, dotPath string) string {
	v := extractJSONAny(doc, dotPath)
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func normalizePercent(v float64) float64 {
	if v < 0 {
		return 0
	}
	// Fractions like 0.175 (Anthropic unified headers) normalize to 17.5%.
	if v > 0 && v <= 1.0 {
		v *= 100.0
	}
	if v > 100 {
		return 100
	}
	return v
}

func parseFloatLoose(s string) float64 {
	clean := strings.TrimSpace(strings.TrimRight(strings.TrimLeft(s, "$¥€"), "%"))
	f, _ := strconv.ParseFloat(clean, 64)
	return f
}

func parseAnyFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	case string:
		return parseFloatLoose(x)
	default:
		return 0
	}
}

func parseFlexibleTime(v any) time.Time {
	switch x := v.(type) {
	case float64:
		if x > 1e12 {
			return time.UnixMilli(int64(x)).UTC()
		}
		if x > 1e8 {
			return time.Unix(int64(x), 0).UTC()
		}
	case int64:
		if x > 1e12 {
			return time.UnixMilli(x).UTC()
		}
		if x > 1e8 {
			return time.Unix(x, 0).UTC()
		}
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return time.Time{}
		}
		if ts, err := strconv.ParseInt(s, 10, 64); err == nil {
			return parseFlexibleTime(ts)
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC()
			}
		}
	}
	return time.Time{}
}

func parseRelativeOrTimeHeader(raw string, now time.Time) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t := parseFlexibleTime(s); !t.IsZero() {
		return t
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return now.Add(d)
	}
	return time.Time{}
}
