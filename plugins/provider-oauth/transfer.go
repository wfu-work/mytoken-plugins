package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	ExportFormatSub2API = "sub2api"
	ExportFormatGeneric = "generic"
)

// Sub2APIDataEnvelope is the standard Wei-Shaw/sub2api v1 export/import JSON envelope.
type Sub2APIDataEnvelope struct {
	Type       string           `json:"type"`
	Version    int              `json:"version"`
	ExportedAt string           `json:"exported_at"`
	Proxies    []Sub2APIProxy   `json:"proxies"`
	Accounts   []Sub2APIAccount `json:"accounts"`
}

// Sub2APIProxy represents one proxy entry inside a sub2api-data v1 export.
type Sub2APIProxy struct {
	ProxyKey string `json:"proxy_key"`
	Name     string `json:"name,omitempty"`
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Status   string `json:"status,omitempty"`
}

// Sub2APIAccount represents one upstream account entry inside a sub2api-data v1 export.
type Sub2APIAccount struct {
	Name               string         `json:"name"`
	Notes              string         `json:"notes,omitempty"`
	Platform           string         `json:"platform"`
	Type               string         `json:"type"`
	Status             string         `json:"status,omitempty"`
	Credentials        map[string]any `json:"credentials"`
	Extra              map[string]any `json:"extra,omitempty"`
	Concurrency        int            `json:"concurrency,omitempty"`
	Priority           int            `json:"priority,omitempty"`
	RateMultiplier     float64        `json:"rate_multiplier,omitempty"`
	AutoPauseOnExpired bool           `json:"auto_pause_on_expired,omitempty"`
	ProxyKey           string         `json:"proxy_key,omitempty"`
}

type genericExportTokens struct {
	AccessToken  string `json:"access_token,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	IDToken      string `json:"id_token,omitempty"`
	AccountID    string `json:"account_id,omitempty"`
}

type genericExportAccount struct {
	Label     string              `json:"label"`
	Email     string              `json:"email,omitempty"`
	AvatarURL string              `json:"avatar_url,omitempty"`
	Platform  string              `json:"platform"`
	AccountID string              `json:"account_id,omitempty"`
	PlanType  string              `json:"plan_type,omitempty"`
	PoolTag   string              `json:"pool_tag,omitempty"`
	Weight    int                 `json:"weight"`
	Enabled   bool                `json:"enabled"`
	ProxyURL  string              `json:"proxy_url,omitempty"`
	BaseURL   string              `json:"base_url,omitempty"`
	TokenURL  string              `json:"token_url,omitempty"`
	QuotaURL  string              `json:"quota_url,omitempty"`
	ClientID  string              `json:"client_id,omitempty"`
	ExpiresAt string              `json:"expires_at,omitempty"`
	Tokens    genericExportTokens `json:"tokens"`
}

type parsedImportAccount struct {
	Account    PoolAccount
	SourceDesc string
}

type parsedImportSummary struct {
	Formats    []string
	ProxyCount int
	Records    []parsedImportAccount
	Skipped    []string
}

func (s parsedImportSummary) FormatLabel() string {
	if len(s.Formats) == 0 {
		return "未识别"
	}
	if len(s.Formats) == 1 {
		return s.Formats[0]
	}
	return strings.Join(s.Formats, " + ")
}

func sub2APIPlatformFromInternal(plat string) string {
	switch normalizePlatform(plat) {
	case PlatformAnthropicOAuth:
		return "anthropic"
	case PlatformGeminiOAuth:
		return "gemini"
	case PlatformAntigravityOAuth:
		return "antigravity"
	default:
		return "openai"
	}
}

func parseTimeAny(v any) (time.Time, bool) {
	switch tv := v.(type) {
	case string:
		s := strings.TrimSpace(tv)
		if s == "" {
			return time.Time{}, false
		}
		if t, ok := parseTimeFlexible(s); ok {
			return t, true
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return unixTimestampFlexible(n), true
		}
	case float64:
		if tv > 0 {
			return unixTimestampFlexible(int64(tv)), true
		}
	case int64:
		if tv > 0 {
			return unixTimestampFlexible(tv), true
		}
	case int:
		if tv > 0 {
			return unixTimestampFlexible(int64(tv)), true
		}
	case json.Number:
		if n, err := tv.Int64(); err == nil && n > 0 {
			return unixTimestampFlexible(n), true
		}
	}
	return time.Time{}, false
}

func unixTimestampFlexible(n int64) time.Time {
	// Treat values >= 1e12 as Unix milliseconds (JS Date.now()), otherwise Unix seconds.
	if n >= 1_000_000_000_000 {
		return time.UnixMilli(n).UTC()
	}
	return time.Unix(n, 0).UTC()
}

func buildSub2APIProxyKey(protocol, host string, port int, username, password string) string {
	return fmt.Sprintf("%s|%s|%d|%s|%s",
		strings.ToLower(strings.TrimSpace(protocol)),
		strings.TrimSpace(host),
		port,
		username,
		password,
	)
}

func parseProxyURLToSub2API(rawURL string) (Sub2APIProxy, bool) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return Sub2APIProxy{}, false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return Sub2APIProxy{}, false
	}
	proto := strings.ToLower(strings.TrimSpace(u.Scheme))
	switch proto {
	case "http", "https", "socks5":
	case "socks5h":
		proto = "socks5"
	default:
		if proto == "" {
			proto = "http"
		}
	}
	port := 0
	if ps := u.Port(); ps != "" {
		port, _ = strconv.Atoi(ps)
	}
	if port <= 0 {
		switch proto {
		case "https":
			port = 443
		case "socks5":
			port = 1080
		default:
			port = 80
		}
	}
	user := ""
	pass := ""
	if u.User != nil {
		user = u.User.Username()
		pass, _ = u.User.Password()
	}
	host := u.Hostname()
	key := buildSub2APIProxyKey(proto, host, port, user, pass)
	return Sub2APIProxy{
		ProxyKey: key,
		Name:     fmt.Sprintf("%s-%s-%d", proto, host, port),
		Protocol: proto,
		Host:     host,
		Port:     port,
		Username: user,
		Password: pass,
		Status:   "active",
	}, true
}

func parseSub2APIProxyEntry(raw map[string]any) (keys []string, proxyURL string, ok bool) {
	if raw == nil {
		return nil, "", false
	}
	if direct := nonEmpty(stringVal(raw, "url"), stringVal(raw, "proxy_url")); direct != "" {
		if pk := stringVal(raw, "proxy_key"); pk != "" {
			keys = append(keys, pk)
		}
		if nm := stringVal(raw, "name"); nm != "" {
			keys = append(keys, nm)
		}
		return keys, direct, true
	}
	proto := strings.ToLower(nonEmpty(stringVal(raw, "protocol"), stringVal(raw, "scheme"), "http"))
	host := strings.TrimSpace(stringVal(raw, "host"))
	if host == "" {
		return nil, "", false
	}
	port, _ := asInt(raw["port"])
	if port <= 0 {
		switch proto {
		case "https":
			port = 443
		case "socks5", "socks5h":
			port = 1080
		default:
			port = 80
		}
	}
	user := stringVal(raw, "username")
	pass := stringVal(raw, "password")
	if creds, ok := raw["credentials"].(map[string]any); ok {
		user = nonEmpty(user, stringVal(creds, "username"))
		pass = nonEmpty(pass, stringVal(creds, "password"))
	}
	u := &url.URL{
		Scheme: proto,
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
	}
	if user != "" || pass != "" {
		u.User = url.UserPassword(user, pass)
	}
	proxyURL = u.String()

	seen := make(map[string]bool)
	addKey := func(k string) {
		k = strings.TrimSpace(k)
		if k != "" && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	addKey(stringVal(raw, "proxy_key"))
	addKey(buildSub2APIProxyKey(proto, host, port, user, pass))
	if proto == "socks5h" {
		addKey(buildSub2APIProxyKey("socks5", host, port, user, pass))
	}
	addKey(stringVal(raw, "name"))
	return keys, proxyURL, true
}

func proxyURLFromProxyKeyString(proxyKey string) string {
	parts := strings.Split(strings.TrimSpace(proxyKey), "|")
	if len(parts) < 3 {
		return ""
	}
	proto := strings.ToLower(strings.TrimSpace(parts[0]))
	host := strings.TrimSpace(parts[1])
	port, err := strconv.Atoi(strings.TrimSpace(parts[2]))
	if proto == "" || host == "" || err != nil || port <= 0 {
		return ""
	}
	user := ""
	pass := ""
	if len(parts) >= 4 {
		user = parts[3]
	}
	if len(parts) >= 5 {
		pass = parts[4]
	}
	u := &url.URL{
		Scheme: proto,
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
	}
	if user != "" || pass != "" {
		u.User = url.UserPassword(user, pass)
	}
	return u.String()
}

func extractPoolTagFromNotes(notes string) string {
	for _, field := range strings.Fields(notes) {
		lower := strings.ToLower(field)
		if strings.HasPrefix(lower, "pool_tag:") {
			return strings.TrimSpace(field[len("pool_tag:"):])
		}
		if strings.HasPrefix(lower, "pool_tag=") {
			return strings.TrimSpace(field[len("pool_tag="):])
		}
	}
	return ""
}

func parsePickedFilesFromForm(raw any) []sdui.PickedFile {
	if raw == nil {
		return nil
	}
	if typed, ok := raw.([]sdui.PickedFile); ok {
		out := make([]sdui.PickedFile, len(typed))
		copy(out, typed)
		return out
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []sdui.PickedFile
	if err := json.Unmarshal(b, &out); err != nil {
		return nil
	}
	return out
}

func parseImportSources(files []sdui.PickedFile, rawText, defaultLabel, defaultTag, defaultProxy string, defaultWeight int) parsedImportSummary {
	if defaultWeight <= 0 {
		defaultWeight = 10
	}
	if strings.TrimSpace(defaultTag) == "" {
		defaultTag = "default"
	}

	var sum parsedImportSummary
	seenFmt := make(map[string]bool)
	addFormat := func(lbl string) {
		if lbl != "" && !seenFmt[lbl] {
			seenFmt[lbl] = true
			sum.Formats = append(sum.Formats, lbl)
		}
	}

	sources := make([]struct {
		name string
		text string
	}, 0, len(files)+1)
	for _, f := range files {
		if strings.TrimSpace(f.Content) != "" {
			sources = append(sources, struct {
				name string
				text string
			}{name: nonEmpty(f.Name, "file"), text: f.Content})
		}
	}
	if strings.TrimSpace(rawText) != "" {
		sources = append(sources, struct {
			name string
			text string
		}{name: "粘贴内容", text: rawText})
	}

	for _, src := range sources {
		part := parseSingleImportText(src.text, src.name, defaultLabel, defaultTag, defaultProxy, defaultWeight)
		for _, f := range part.Formats {
			addFormat(f)
		}
		sum.ProxyCount += part.ProxyCount
		sum.Records = append(sum.Records, part.Records...)
		sum.Skipped = append(sum.Skipped, part.Skipped...)
	}
	return sum
}

func parseSingleImportText(rawText, sourceName, defaultLabel, defaultTag, defaultProxy string, defaultWeight int) parsedImportSummary {
	var out parsedImportSummary
	rawText = strings.TrimSpace(strings.TrimPrefix(rawText, "\uFEFF"))
	if rawText == "" {
		return out
	}

	proxyLookup := make(map[string]string)
	var entries []map[string]any
	formatLabel := ""

	switch {
	case strings.HasPrefix(rawText, "["):
		if err := json.Unmarshal([]byte(rawText), &entries); err != nil {
			out.Skipped = append(out.Skipped, fmt.Sprintf("%s: JSON 数组解析失败: %v", sourceName, err))
			return out
		}
		formatLabel = "JSON 数组"

	case strings.HasPrefix(rawText, "{"):
		var doc map[string]any
		if err := json.Unmarshal([]byte(rawText), &doc); err != nil {
			out.Skipped = append(out.Skipped, fmt.Sprintf("%s: JSON 对象解析失败: %v", sourceName, err))
			return out
		}
		docType := strings.ToLower(strings.TrimSpace(stringVal(doc, "type")))
		if rawProxies, ok := doc["proxies"].([]any); ok {
			for _, rp := range rawProxies {
				if pm, ok := rp.(map[string]any); ok {
					keys, pURL, valid := parseSub2APIProxyEntry(pm)
					if valid && pURL != "" {
						out.ProxyCount++
						for _, k := range keys {
							proxyLookup[k] = pURL
						}
					}
				}
			}
		}
		if arr, ok := doc["accounts"].([]any); ok {
			for _, item := range arr {
				if m, ok := item.(map[string]any); ok {
					entries = append(entries, m)
				}
			}
			if docType == "sub2api-data" || docType == "sub2api-bundle" || doc["exported_at"] != nil || doc["proxies"] != nil {
				formatLabel = "Sub2API 格式 (sub2api-data v1)"
			} else {
				formatLabel = "账号集合 JSON"
			}
		} else {
			entries = append(entries, doc)
			if _, hasTokens := doc["tokens"].(map[string]any); hasTokens {
				formatLabel = "Codex auth.json"
			} else if _, hasCreds := doc["credentials"].(map[string]any); hasCreds {
				formatLabel = "Sub2API 单账号 JSON"
			} else {
				formatLabel = "单账号 JSON"
			}
		}

	default:
		hasJSONLine := false
		hasRawToken := false
		for _, line := range strings.Split(rawText, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if strings.HasPrefix(line, "{") {
				var m map[string]any
				if err := json.Unmarshal([]byte(line), &m); err == nil {
					entries = append(entries, m)
					hasJSONLine = true
					continue
				}
			}
			hasRawToken = true
			if strings.Count(line, ".") == 2 && strings.HasPrefix(line, "eyJ") {
				entries = append(entries, map[string]any{"access_token": line})
			} else {
				entries = append(entries, map[string]any{"refresh_token": line})
			}
		}
		switch {
		case hasJSONLine && !hasRawToken:
			formatLabel = "JSONL 逐行记录"
		case hasRawToken && !hasJSONLine:
			formatLabel = "逐行 Refresh Token"
		case hasJSONLine && hasRawToken:
			formatLabel = "混合文本格式"
		}
	}

	if formatLabel != "" {
		out.Formats = append(out.Formats, formatLabel)
	}
	if len(entries) == 0 {
		out.Skipped = append(out.Skipped, fmt.Sprintf("%s: 未识别到有效账号记录", sourceName))
		return out
	}

	for i, item := range entries {
		desc := fmt.Sprintf("%s #%d", sourceName, i+1)
		if nm := nonEmpty(stringVal(item, "name"), stringVal(item, "label")); nm != "" {
			desc = nm
		}

		// Sub2API exports can contain both OAuth and API-key accounts; skip pure apikey accounts cleanly.
		acctType := strings.ToLower(strings.TrimSpace(stringVal(item, "type")))
		credsMap, _ := item["credentials"].(map[string]any)
		tokMap, _ := item["tokens"].(map[string]any)
		extraMap, _ := item["extra"].(map[string]any)

		accessTok := nonEmpty(
			stringVal(credsMap, "access_token"),
			stringVal(tokMap, "access_token"),
			stringVal(item, "access_token"),
			stringVal(item, "token"),
		)
		refreshTok := nonEmpty(
			stringVal(credsMap, "refresh_token"),
			stringVal(tokMap, "refresh_token"),
			stringVal(item, "refresh_token"),
		)
		idTok := nonEmpty(
			stringVal(credsMap, "id_token"),
			stringVal(tokMap, "id_token"),
			stringVal(item, "id_token"),
		)

		if acctType != "" && acctType != "oauth" && acctType != "oauth_token" && acctType != "setup-token" {
			if accessTok == "" && refreshTok == "" {
				out.Skipped = append(out.Skipped, fmt.Sprintf("%s: 非 OAuth 账号类型 (%s)，已跳过", desc, acctType))
				continue
			}
		}
		if accessTok == "" && refreshTok == "" {
			out.Skipped = append(out.Skipped, fmt.Sprintf("%s: 缺少 access_token 或 refresh_token", desc))
			continue
		}

		accountID := nonEmpty(
			stringVal(credsMap, "chatgpt_account_id"),
			stringVal(credsMap, "account_id"),
			stringVal(tokMap, "account_id"),
			stringVal(extraMap, "chatgpt_account_id"),
			stringVal(extraMap, "account_id"),
			stringVal(item, "chatgpt_account_id"),
			stringVal(item, "account_id"),
		)
		email := nonEmpty(
			stringVal(item, "email"),
			stringVal(extraMap, "email"),
			stringVal(credsMap, "email"),
		)
		planType := nonEmpty(
			stringVal(item, "plan_type"),
			stringVal(extraMap, "plan_type"),
			stringVal(credsMap, "plan_type"),
		)
		avatarURL := nonEmpty(
			stringVal(item, "avatar_url"),
			stringVal(item, "picture"),
			stringVal(extraMap, "avatar_url"),
			stringVal(extraMap, "picture"),
			stringVal(credsMap, "avatar_url"),
			stringVal(credsMap, "picture"),
		)

		label := nonEmpty(stringVal(item, "label"), stringVal(item, "name"))
		if label == "" && len(entries) == 1 && defaultLabel != "" {
			label = defaultLabel
		} else if label == "" && defaultLabel != "" {
			label = fmt.Sprintf("%s #%d", defaultLabel, i+1)
		}

		// Resolve proxy: explicit proxy_url -> inline proxy map -> proxy_key in proxies[] -> proxy_key direct parse -> form defaultProxy.
		proxyURL := nonEmpty(stringVal(item, "proxy_url"), stringVal(credsMap, "proxy_url"))
		if proxyURL == "" {
			if inlineProxy, ok := item["proxy"].(map[string]any); ok {
				if _, pURL, valid := parseSub2APIProxyEntry(inlineProxy); valid {
					proxyURL = pURL
				}
			}
		}
		if proxyURL == "" {
			if pk := strings.TrimSpace(stringVal(item, "proxy_key")); pk != "" {
				if resolved, ok := proxyLookup[pk]; ok {
					proxyURL = resolved
				} else if parsed := proxyURLFromProxyKeyString(pk); parsed != "" {
					proxyURL = parsed
				}
			}
		}
		if proxyURL == "" {
			proxyURL = strings.TrimSpace(defaultProxy)
		}

		// Resolve pool tag: explicit pool_tag -> extra.pool_tag -> notes "pool_tag:xxx" -> form defaultTag.
		poolTag := nonEmpty(
			stringVal(item, "pool_tag"),
			stringVal(extraMap, "pool_tag"),
			extractPoolTagFromNotes(stringVal(item, "notes")),
			defaultTag,
			"default",
		)

		// Resolve weight: explicit weight -> extra.mytoken_weight -> non-default Sub2API priority -> form defaultWeight.
		w := defaultWeight
		if iw, ok := asInt(item["weight"]); ok && iw > 0 {
			w = iw
		} else if ew, ok := asInt(extraMap["mytoken_weight"]); ok && ew > 0 {
			w = ew
		} else if prio, ok := asInt(item["priority"]); ok && prio > 0 && prio <= 100 && prio != 50 {
			w = 101 - prio
		}
		if w < 1 {
			w = 1
		}
		if w > 100 {
			w = 100
		}

		// Resolve enabled status: respect Sub2API "status": "disabled" / "enabled": false.
		enabled := true
		if b, ok := asBool(item["enabled"]); ok {
			enabled = b
		} else if st := strings.ToLower(strings.TrimSpace(stringVal(item, "status"))); st != "" {
			if st == "disabled" || st == "inactive" || st == "paused" {
				enabled = false
			}
		}

		plat := normalizePlatform(stringVal(item, "platform"))
		if plat == "" {
			plat = PlatformOpenAICodexOAuth
		}
		if _, known := oauthPresets[plat]; !known {
			plat = PlatformOpenAICodexOAuth
		}

		acct := PoolAccount{
			Platform:     plat,
			Label:        label,
			Email:        email,
			AvatarURL:    avatarURL,
			AccountID:    accountID,
			PlanType:     planType,
			PoolTag:      poolTag,
			ProxyURL:     proxyURL,
			BaseURL:      nonEmpty(stringVal(item, "base_url"), stringVal(credsMap, "base_url")),
			TokenURL:     nonEmpty(stringVal(item, "token_url"), stringVal(credsMap, "token_url")),
			QuotaURL:     nonEmpty(stringVal(item, "quota_url"), stringVal(credsMap, "quota_url")),
			ClientID:     nonEmpty(stringVal(item, "client_id"), stringVal(credsMap, "client_id")),
			AccessToken:  accessTok,
			RefreshToken: refreshTok,
			IDToken:      idTok,
			Enabled:      enabled,
			Healthy:      accessTok != "" || refreshTok != "",
			Weight:       w,
		}
		for _, cand := range []any{
			credsMap["expires_at"],
			tokMap["expires_at"],
			item["expires_at"],
		} {
			if t, ok := parseTimeAny(cand); ok {
				acct.ExpiresAt = t
				break
			}
		}

		out.Records = append(out.Records, parsedImportAccount{
			Account:    acct,
			SourceDesc: desc,
		})
	}
	return out
}

// importAuthSources parses and imports accounts from any combination of picked local files
// and pasted text (supporting Sub2API sub2api-data v1, ~/.codex/auth.json, JSON arrays,
// JSONL, and line-by-line refresh tokens).
func (p *Plugin) importAuthSources(
	ctx context.Context,
	host *sidecar.HostClient,
	files []sdui.PickedFile,
	rawText, defaultLabel, defaultTag, defaultProxyID, defaultProxyURL string,
	defaultWeight int,
) (added int, updated int, errs []string) {
	if len(files) == 0 && strings.TrimSpace(rawText) == "" {
		return 0, 0, []string{"请先选择本机文件或粘贴凭据内容"}
	}
	hostProxies := p.listHostProxies(ctx, host)
	urlToHostProxyID := make(map[string]string, len(hostProxies))
	for _, hp := range hostProxies {
		if strings.TrimSpace(hp.URL) != "" {
			urlToHostProxyID[strings.TrimSpace(hp.URL)] = hp.ID
		}
	}
	parsed := parseImportSources(files, rawText, defaultLabel, defaultTag, defaultProxyURL, defaultWeight)
	errs = append(errs, parsed.Skipped...)
	if len(parsed.Records) == 0 {
		if len(errs) == 0 {
			errs = append(errs, "未识别到可导入的 OAuth 账号")
		}
		return 0, 0, errs
	}

	for _, rec := range parsed.Records {
		acct := rec.Account
		// If record had no explicit proxy from file/payload, inherit selected host ProxyID.
		if acct.ProxyURL == "" && strings.TrimSpace(defaultProxyID) != "" {
			acct.ProxyID = strings.TrimSpace(defaultProxyID)
		} else if acct.ProxyURL != "" {
			if matchedID, ok := urlToHostProxyID[strings.TrimSpace(acct.ProxyURL)]; ok {
				acct.ProxyID = matchedID
				acct.ProxyURL = ""
			}
		}
		saved, wasUpdated, err := p.upsertPoolAccount(ctx, host, acct)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s 入池失败: %v", rec.SourceDesc, err))
			continue
		}
		// If imported with refresh_token only, try refreshing immediately to get access_token & metadata.
		if saved.AccessToken == "" && saved.RefreshToken != "" && saved.Enabled {
			_, _, _ = p.ensurePoolAccountToken(ctx, host, saved.ID, true)
		}
		if wasUpdated {
			updated++
		} else {
			added++
		}
	}
	return added, updated, errs
}

// exportPoolAccounts serializes selected PoolAccounts into either Sub2API v1
// (sub2api-data) format or generic Codex/myToken JSON array format.
func exportPoolAccounts(accts []PoolAccount, format string, includeProxies bool, now time.Time) (filename string, content string, err error) {
	if len(accts) == 0 {
		return "", "", errors.New("请至少勾选 1 个号池账号再导出")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.UTC().Format("20060102-150405")

	if format == ExportFormatGeneric {
		items := make([]genericExportAccount, 0, len(accts))
		for _, a := range accts {
			expStr := ""
			if !a.ExpiresAt.IsZero() {
				expStr = a.ExpiresAt.UTC().Format(time.RFC3339)
			}
			proxyURL := ""
			if includeProxies {
				proxyURL = strings.TrimSpace(a.ProxyURL)
			}
			items = append(items, genericExportAccount{
				Label:     a.Label,
				Email:     a.Email,
				AvatarURL: a.AvatarURL,
				Platform:  nonEmpty(a.Platform, PlatformOpenAICodexOAuth),
				AccountID: a.AccountID,
				PlanType:  a.PlanType,
				PoolTag:   nonEmpty(a.PoolTag, "default"),
				Weight:    maxInt(1, a.Weight),
				Enabled:   a.Enabled,
				ProxyURL:  proxyURL,
				BaseURL:   a.BaseURL,
				TokenURL:  a.TokenURL,
				QuotaURL:  a.QuotaURL,
				ClientID:  a.ClientID,
				ExpiresAt: expStr,
				Tokens: genericExportTokens{
					AccessToken:  a.AccessToken,
					RefreshToken: a.RefreshToken,
					IDToken:      a.IDToken,
					AccountID:    a.AccountID,
				},
			})
		}
		raw, mErr := json.MarshalIndent(items, "", "  ")
		if mErr != nil {
			return "", "", mErr
		}
		return fmt.Sprintf("mytoken-oauth-pool-%s.json", ts), string(raw) + "\n", nil
	}

	// Default: Wei-Shaw/sub2api compatible sub2api-data v1 format.
	proxies := make([]Sub2APIProxy, 0)
	seenProxy := make(map[string]bool)
	accounts := make([]Sub2APIAccount, 0, len(accts))

	for _, a := range accts {
		creds := map[string]any{}
		if a.AccessToken != "" {
			creds["access_token"] = a.AccessToken
		}
		if a.RefreshToken != "" {
			creds["refresh_token"] = a.RefreshToken
		}
		if a.IDToken != "" {
			creds["id_token"] = a.IDToken
		}
		if a.AccessToken != "" {
			creds["token_type"] = "Bearer"
		}
		if a.AccountID != "" {
			creds["chatgpt_account_id"] = a.AccountID
			creds["account_id"] = a.AccountID
		}
		if !a.ExpiresAt.IsZero() {
			creds["expires_at"] = a.ExpiresAt.UTC().Format(time.RFC3339)
		}
		if a.ClientID != "" {
			creds["client_id"] = a.ClientID
		}
		if a.BaseURL != "" {
			creds["base_url"] = a.BaseURL
		}
		if a.TokenURL != "" {
			creds["token_url"] = a.TokenURL
		}

		extra := map[string]any{
			"pool_tag":       nonEmpty(a.PoolTag, "default"),
			"mytoken_weight": maxInt(1, a.Weight),
		}
		if a.Email != "" {
			extra["email"] = a.Email
		}
		if a.PlanType != "" {
			extra["plan_type"] = a.PlanType
		}
		if a.AccountID != "" {
			extra["chatgpt_account_id"] = a.AccountID
		}
		if a.AvatarURL != "" {
			extra["avatar_url"] = a.AvatarURL
		}

		proxyKey := ""
		if includeProxies && strings.TrimSpace(a.ProxyURL) != "" {
			if sp, ok := parseProxyURLToSub2API(a.ProxyURL); ok {
				proxyKey = sp.ProxyKey
				if !seenProxy[sp.ProxyKey] {
					seenProxy[sp.ProxyKey] = true
					proxies = append(proxies, sp)
				}
			}
		}

		status := "active"
		if !a.Enabled {
			status = "disabled"
		}
		prio := 101 - maxInt(1, min(100, a.Weight))
		if prio < 1 {
			prio = 1
		}
		notes := ""
		if tag := strings.TrimSpace(a.PoolTag); tag != "" && tag != "default" {
			notes = "pool_tag:" + tag
		}

		accounts = append(accounts, Sub2APIAccount{
			Name:               nonEmpty(a.Label, a.Email, a.ID),
			Notes:              notes,
			Platform:           sub2APIPlatformFromInternal(a.Platform),
			Type:               "oauth",
			Status:             status,
			Credentials:        creds,
			Extra:              extra,
			Concurrency:        5,
			Priority:           prio,
			RateMultiplier:     1,
			AutoPauseOnExpired: true,
			ProxyKey:           proxyKey,
		})
	}

	env := Sub2APIDataEnvelope{
		Type:       "sub2api-data",
		Version:    1,
		ExportedAt: now.UTC().Format(time.RFC3339),
		Proxies:    proxies,
		Accounts:   accounts,
	}
	raw, mErr := json.MarshalIndent(env, "", "  ")
	if mErr != nil {
		return "", "", mErr
	}
	return fmt.Sprintf("sub2api-oauth-pool-%s.json", ts), string(raw) + "\n", nil
}
