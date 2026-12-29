package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	kvCollectionPoolAccounts = "oauth_pool_accounts"
	kvKeyPoolState           = "pool_state_v1"
	kvKeyPoolSealKey         = "pool_seal_key_v1"

	StrategyLowestQuota = "lowest_quota"
	StrategyStickyLow   = "sticky_lowest"
	StrategyRoundRobin  = "round_robin"

	defaultPoolCooldown     = 5 * time.Minute
	authErrPoolCooldown     = 15 * time.Minute
	maxPoolFailoverTries    = 4
	maxPoolQuotaCooldown    = 24 * time.Hour
	defaultReserveMarginPct = 2.0
	defaultReserveMaxAgeSec = 600
	poolLargeReqBytes       = 4 << 20
	poolNetRecoveryTimeout  = 120 * time.Second
	poolNetRecoveryMaxFails = 4
	poolLargeNetTimeout     = 30 * time.Second
	poolLargeNetMaxFails    = 2

	proxySelDirect   = "__direct__"
	proxySelCustom   = "__custom__"
	proxySelIDPrefix = "proxy:"
	groupSelCreate   = "__new_group__"
)

// PoolGroup defines a named routing subgroup inside the OAuth subscription pool.
type PoolGroup struct {
	Tag             string    `json:"tag"`
	Name            string    `json:"name"`
	Description     string    `json:"description,omitempty"`
	DefaultProxyID  string    `json:"default_proxy_id,omitempty"`
	DefaultProxyURL string    `json:"default_proxy_url,omitempty"`
	Tone            string    `json:"tone,omitempty"` // "neutral" | "accent" | "success" | "warning"
	CreatedAt       time.Time `json:"created_at,omitempty"`
	UpdatedAt       time.Time `json:"updated_at,omitempty"`
}

// PoolAccount represents one OAuth subscription account managed inside the plugin pool.
type PoolAccount struct {
	ID               string    `json:"id"`
	Platform         string    `json:"platform"`
	Label            string    `json:"label"`
	Email            string    `json:"email,omitempty"`
	AvatarURL        string    `json:"avatar_url,omitempty"`
	AccountID        string    `json:"account_id,omitempty"` // ChatGPT-Account-Id
	PlanType         string    `json:"plan_type,omitempty"`
	PoolTag          string    `json:"pool_tag,omitempty"`
	Enabled          bool      `json:"enabled"`
	Weight           int       `json:"weight"`
	ProxyID          string    `json:"proxy_id,omitempty"`  // linked host Proxies & Transport ID
	ProxyURL         string    `json:"proxy_url,omitempty"` // custom or imported standalone proxy URL
	BaseURL          string    `json:"base_url,omitempty"`
	TokenURL         string    `json:"token_url,omitempty"`
	QuotaURL         string    `json:"quota_url,omitempty"`
	ClientID         string    `json:"client_id,omitempty"`
	ExpiresAt        time.Time `json:"expires_at,omitempty"`
	EncSecrets       string    `json:"enc_secrets,omitempty"` // AES-256-GCM encrypted token bundle
	Healthy          bool      `json:"healthy"`
	PrimaryUsedPct   float64   `json:"primary_used_pct"`
	PrimaryResetAt   time.Time `json:"primary_reset_at,omitempty"`
	SecondaryUsedPct float64   `json:"secondary_used_pct"`
	SecondaryResetAt time.Time `json:"secondary_reset_at,omitempty"`
	TotalRequests    int64     `json:"total_requests"`
	TotalTokens      int64     `json:"total_tokens"`
	ConsecutiveErrs  int       `json:"consecutive_errs"`
	CooldownUntil    time.Time `json:"cooldown_until,omitempty"`
	LastLatencyMs    int       `json:"last_latency_ms"`
	LastError        string    `json:"last_error,omitempty"`
	LastUsedAt       time.Time `json:"last_used_at,omitempty"`
	LastProbedAt     time.Time `json:"last_probed_at,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`

	// Fail-closed personal quota reserve & operational safety bounds.
	ReserveHourlyPct    float64 `json:"reserve_hourly_pct,omitempty"`    // keep >= N% remaining on 5h window
	ReserveWeeklyPct    float64 `json:"reserve_weekly_pct,omitempty"`    // keep >= N% remaining on 7d window
	ReserveSafetyMargin float64 `json:"reserve_safety_margin,omitempty"` // extra safety cushion % (default 2%)
	ReserveMaxAgeSec    int     `json:"reserve_max_age_sec,omitempty"`   // fail-closed snapshot staleness TTL (default 600s)
	MaxConcurrency      int     `json:"max_concurrency,omitempty"`       // optional per-account in-flight cap
	HasUsableCredits    bool    `json:"has_usable_credits,omitempty"`    // Team/Business paid credits / overage headroom
	FailClosedProxy     bool    `json:"fail_closed_proxy,omitempty"`     // never fall back to direct egress if bound proxy fails
	RevokedPermanent    bool    `json:"revoked_permanent,omitempty"`     // terminal revocation (e.g. refresh_token_reused / account_disabled)
	RevokedReason       string  `json:"revoked_reason,omitempty"`

	// Runtime-only fields (never persisted in plaintext JSON).
	AccessToken  string `json:"-"`
	RefreshToken string `json:"-"`
	IDToken      string `json:"-"`
	InFlight     int    `json:"-"`
}

type poolRefreshCall struct {
	done      chan struct{}
	acct      PoolAccount
	refreshed bool
	err       error
}

type accountSecretPayload struct {
	AccessToken  string `json:"access_token,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	IDToken      string `json:"id_token,omitempty"`
}

type poolPersistedState struct {
	Strategy          string        `json:"strategy"`
	FailoverThreshold float64       `json:"failover_threshold_pct"`
	Groups            []PoolGroup   `json:"groups,omitempty"`
	Accounts          []PoolAccount `json:"accounts"`
	UpdatedAt         time.Time     `json:"updated_at"`
}

// poolSeal encrypts/decrypts account token secrets using AES-256-GCM.
// When `pool_encryption_key` is set in plugin secret config (stored by host AES-256-GCM vault),
// the derived key is bound to that vault secret; otherwise a generated per-instance seal key is used.
func (p *Plugin) ensurePoolCipherKey(ctx context.Context, host *sidecar.HostClient) ([]byte, bool) {
	p.mu.Lock()
	if len(p.poolKey) == 32 {
		keyCopy := append([]byte(nil), p.poolKey...)
		vaultBacked := p.poolVaultBacked
		p.mu.Unlock()
		return keyCopy, vaultBacked
	}
	cfgSecret := strings.TrimSpace(stringVal(p.config, "pool_encryption_key"))
	p.mu.Unlock()

	if cfgSecret != "" {
		sum := sha256.Sum256([]byte("mytoken-oauth-pool-v1:" + cfgSecret))
		p.mu.Lock()
		p.poolKey = sum[:]
		p.poolVaultBacked = true
		p.mu.Unlock()
		return sum[:], true
	}

	// Zero-config fallback: load or generate a 32-byte random local seal key in KV.
	if host != nil {
		if raw, _, found, err := host.KVGet(ctx, kvCollectionPoolAccounts, kvKeyPoolSealKey); err == nil && found {
			if decoded, dErr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw))); dErr == nil && len(decoded) == 32 {
				p.mu.Lock()
				p.poolKey = decoded
				p.poolVaultBacked = false
				p.mu.Unlock()
				return decoded, false
			}
		}
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		sum := sha256.Sum256([]byte("mytoken-oauth-pool-fallback"))
		copy(key, sum[:])
	}
	if host != nil {
		_, _ = host.KVPut(ctx, kvCollectionPoolAccounts, kvKeyPoolSealKey, []byte(base64.StdEncoding.EncodeToString(key)), nil, 0)
	}
	p.mu.Lock()
	p.poolKey = key
	p.poolVaultBacked = false
	p.mu.Unlock()
	return key, false
}

func encryptAccountSecrets(key []byte, sec accountSecretPayload) (string, error) {
	plain, err := json.Marshal(sec)
	if err != nil {
		return "", err
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nonce, nonce, plain, []byte("mytoken-oauth-pool-secret-v1"))
	return "v1:" + base64.StdEncoding.EncodeToString(ct), nil
}

func decryptAccountSecrets(key []byte, enc string) (accountSecretPayload, error) {
	var out accountSecretPayload
	enc = strings.TrimSpace(enc)
	if enc == "" {
		return out, nil
	}
	enc = strings.TrimPrefix(enc, "v1:")
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return out, err
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return out, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return out, err
	}
	if len(raw) < gcm.NonceSize() {
		return out, errors.New("ciphertext too short")
	}
	nonce := raw[:gcm.NonceSize()]
	ct := raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, []byte("mytoken-oauth-pool-secret-v1"))
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(plain, &out); err != nil {
		return out, err
	}
	return out, nil
}

func (p *Plugin) loadPoolStateLocked(ctx context.Context, host *sidecar.HostClient) {
	if p.poolLoaded || host == nil {
		return
	}
	p.poolLoaded = true
	raw, _, found, err := host.KVGet(ctx, kvCollectionPoolAccounts, kvKeyPoolState)
	if err != nil || !found || len(raw) == 0 {
		return
	}
	var st poolPersistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return
	}
	if st.Strategy != "" {
		p.poolStrategy = st.Strategy
	}
	if st.FailoverThreshold > 0 && st.FailoverThreshold <= 100 {
		p.failoverThreshold = st.FailoverThreshold
	}
	p.mu.Unlock()
	key, _ := p.ensurePoolCipherKey(ctx, host)
	p.mu.Lock()
	for _, g := range st.Groups {
		tag := normalizePoolTag(g.Tag)
		if tag == "" {
			continue
		}
		g.Tag = tag
		if strings.TrimSpace(g.Name) == "" {
			if tag == "default" {
				g.Name = "默认分组"
			} else {
				g.Name = tag
			}
		}
		g.Tone = normalizeGroupTone(g.Tone)
		p.poolGroups[tag] = g
	}
	for _, a := range st.Accounts {
		if a.ID == "" {
			continue
		}
		if a.EncSecrets != "" {
			if sec, dErr := decryptAccountSecrets(key, a.EncSecrets); dErr == nil {
				a.AccessToken = sec.AccessToken
				a.RefreshToken = sec.RefreshToken
				a.IDToken = sec.IDToken
				if a.AvatarURL == "" && (a.IDToken != "" || a.AccessToken != "") {
					meta := parseOpenAIJWTMeta(a.IDToken, a.AccessToken)
					if meta.AvatarURL != "" {
						a.AvatarURL = meta.AvatarURL
					}
				}
			}
		}
		if a.Weight <= 0 {
			a.Weight = 10
		}
		if a.Platform == "" {
			a.Platform = PlatformOpenAICodexOAuth
		}
		a.PoolTag = normalizePoolTag(a.PoolTag)
		p.poolAccounts[a.ID] = a
	}
	p.ensureDefaultGroupsLocked()
}

func normalizePoolTag(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return "default"
	}
	s = strings.ReplaceAll(s, " ", "-")
	return s
}

func normalizeGroupTone(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "accent", "success", "warning", "danger":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "neutral"
	}
}

func (p *Plugin) ensureDefaultGroupsLocked() {
	if p.poolGroups == nil {
		p.poolGroups = make(map[string]PoolGroup)
	}
	now := p.nowFn()
	if _, ok := p.poolGroups["default"]; !ok {
		p.poolGroups["default"] = PoolGroup{
			Tag:         "default",
			Name:        "默认分组",
			Description: "系统默认 OAuth 订阅号池分组",
			Tone:        "neutral",
			CreatedAt:   now,
			UpdatedAt:   now,
		}
	}
	for _, a := range p.poolAccounts {
		tag := normalizePoolTag(a.PoolTag)
		if _, ok := p.poolGroups[tag]; !ok {
			p.poolGroups[tag] = PoolGroup{
				Tag:       tag,
				Name:      tag,
				Tone:      "accent",
				CreatedAt: now,
				UpdatedAt: now,
			}
		}
	}
}

func (p *Plugin) listPoolGroups(ctx context.Context, host *sidecar.HostClient) []PoolGroup {
	p.ensurePoolLoaded(ctx, host)
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sortedPoolGroupsLocked()
}

// ListOAuthPoolGroups returns the public projection from one consistent pool snapshot.
func (p *Plugin) ListOAuthPoolGroups(ctx context.Context) ([]sidecar.OAuthPoolGroupSummary, error) {
	p.ensurePoolLoaded(ctx, sidecar.HostFromContext(ctx))
	p.mu.Lock()
	defer p.mu.Unlock()
	counts := make(map[string]int)
	for _, account := range p.poolAccounts {
		counts[normalizePoolTag(account.PoolTag)]++
	}
	groups := p.sortedPoolGroupsLocked()
	out := make([]sidecar.OAuthPoolGroupSummary, 0, len(groups))
	for _, group := range groups {
		out = append(out, sidecar.OAuthPoolGroupSummary{
			Tag: group.Tag, Name: group.Name, Description: group.Description,
			Tone: group.Tone, AccountCount: counts[group.Tag],
		})
	}
	return out, nil
}

func (p *Plugin) sortedPoolGroupsLocked() []PoolGroup {
	p.ensureDefaultGroupsLocked()
	out := make([]PoolGroup, 0, len(p.poolGroups))
	for _, g := range p.poolGroups {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Tag == "default" {
			return true
		}
		if out[j].Tag == "default" {
			return false
		}
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].Tag < out[j].Tag
	})
	return out
}

func (p *Plugin) upsertPoolGroup(ctx context.Context, host *sidecar.HostClient, incoming PoolGroup) (PoolGroup, bool, error) {
	p.ensurePoolLoaded(ctx, host)
	rawTag := strings.TrimSpace(incoming.Tag)
	if rawTag == "" {
		return PoolGroup{}, false, errors.New("分组标识 (tag) 不能为空")
	}
	tag := normalizePoolTag(rawTag)
	if tag == groupSelCreate || tag == "all" {
		return PoolGroup{}, false, fmt.Errorf("分组标识 %q 为系统保留字，请更换名称", tag)
	}
	name := strings.TrimSpace(incoming.Name)
	if name == "" {
		if tag == "default" {
			name = "默认分组"
		} else {
			name = tag
		}
	}
	now := p.nowFn()
	p.mu.Lock()
	p.ensureDefaultGroupsLocked()
	prev, existed := p.poolGroups[tag]
	created := now
	if existed && !prev.CreatedAt.IsZero() {
		created = prev.CreatedAt
	}
	saved := PoolGroup{
		Tag:             tag,
		Name:            name,
		Description:     strings.TrimSpace(incoming.Description),
		DefaultProxyID:  strings.TrimSpace(incoming.DefaultProxyID),
		DefaultProxyURL: strings.TrimSpace(incoming.DefaultProxyURL),
		Tone:            normalizeGroupTone(incoming.Tone),
		CreatedAt:       created,
		UpdatedAt:       now,
	}
	if saved.DefaultProxyID != "" {
		saved.DefaultProxyURL = ""
	}
	p.poolGroups[tag] = saved
	p.mu.Unlock()

	if err := p.savePoolState(ctx, host); err != nil {
		return saved, existed, err
	}
	return saved, existed, nil
}

func (p *Plugin) deletePoolGroup(ctx context.Context, host *sidecar.HostClient, tag string) (int, error) {
	p.ensurePoolLoaded(ctx, host)
	norm := normalizePoolTag(tag)
	if norm == "default" {
		return 0, errors.New("默认分组 (default) 不可删除")
	}
	now := p.nowFn()
	reassigned := 0
	p.mu.Lock()
	if _, ok := p.poolGroups[norm]; !ok {
		p.mu.Unlock()
		return 0, fmt.Errorf("分组 %q 不存在", norm)
	}
	for id, a := range p.poolAccounts {
		if normalizePoolTag(a.PoolTag) == norm {
			a.PoolTag = "default"
			a.UpdatedAt = now
			p.poolAccounts[id] = a
			reassigned++
		}
	}
	delete(p.poolGroups, norm)
	if p.filterGroupTag == norm {
		p.filterGroupTag = ""
	}
	if p.importDraftTag == norm {
		p.importDraftTag = "default"
	}
	if p.pkceDraftTag == norm {
		p.pkceDraftTag = "default"
	}
	if p.editingGroupTag == norm {
		p.editingGroupTag = ""
	}
	p.mu.Unlock()

	if err := p.savePoolState(ctx, host); err != nil {
		return reassigned, err
	}
	return reassigned, nil
}

func (p *Plugin) listHostProxies(ctx context.Context, host *sidecar.HostClient) []sidecar.ProxyDescriptor {
	if host == nil {
		return nil
	}
	list, err := host.ListProxies(ctx)
	if err != nil || len(list) == 0 {
		return nil
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Healthy != list[j].Healthy {
			return list[i].Healthy
		}
		return strings.ToLower(list[i].Name) < strings.ToLower(list[j].Name)
	})
	return list
}

func resolveProxySelection(sel, customURL string) (proxyID, proxyURL string) {
	s := strings.TrimSpace(sel)
	switch {
	case s == "" || s == proxySelDirect:
		return "", ""
	case s == proxySelCustom:
		return "", strings.TrimSpace(customURL)
	case strings.HasPrefix(s, proxySelIDPrefix):
		return strings.TrimSpace(strings.TrimPrefix(s, proxySelIDPrefix)), ""
	default:
		// Backward-compatible fallback if raw URL is passed directly.
		return "", s
	}
}

func proxySelectionFromAccount(proxyID, proxyURL string) (sel, customURL string) {
	if id := strings.TrimSpace(proxyID); id != "" {
		return proxySelIDPrefix + id, ""
	}
	if u := strings.TrimSpace(proxyURL); u != "" {
		return proxySelCustom, u
	}
	return proxySelDirect, ""
}

func resolveProxyURLFromList(proxyID, proxyURL string, hostProxies []sidecar.ProxyDescriptor) string {
	if id := strings.TrimSpace(proxyID); id != "" {
		for _, hp := range hostProxies {
			if hp.ID == id && strings.TrimSpace(hp.URL) != "" {
				return strings.TrimSpace(hp.URL)
			}
		}
	}
	return strings.TrimSpace(proxyURL)
}

func (p *Plugin) resolveAccountProxyURL(ctx context.Context, host *sidecar.HostClient, acct PoolAccount) string {
	if strings.TrimSpace(acct.ProxyID) != "" {
		proxies := p.listHostProxies(ctx, host)
		if resolved := resolveProxyURLFromList(acct.ProxyID, acct.ProxyURL, proxies); resolved != "" {
			return resolved
		}
	}
	return strings.TrimSpace(acct.ProxyURL)
}

func (p *Plugin) ensurePoolLoaded(ctx context.Context, host *sidecar.HostClient) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loadPoolStateLocked(ctx, host)
}

func (p *Plugin) savePoolState(ctx context.Context, host *sidecar.HostClient) error {
	key, _ := p.ensurePoolCipherKey(ctx, host)

	p.mu.Lock()
	list := make([]PoolAccount, 0, len(p.poolAccounts))
	for _, a := range p.poolAccounts {
		copyAcct := a
		if copyAcct.AccessToken != "" || copyAcct.RefreshToken != "" || copyAcct.IDToken != "" {
			enc, err := encryptAccountSecrets(key, accountSecretPayload{
				AccessToken:  copyAcct.AccessToken,
				RefreshToken: copyAcct.RefreshToken,
				IDToken:      copyAcct.IDToken,
			})
			if err != nil {
				p.mu.Unlock()
				return fmt.Errorf("encrypt pool account secrets: %w", err)
			}
			copyAcct.EncSecrets = enc
		}
		copyAcct.AccessToken = ""
		copyAcct.RefreshToken = ""
		copyAcct.IDToken = ""
		list = append(list, copyAcct)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].CreatedAt.Before(list[j].CreatedAt)
		}
		return list[i].ID < list[j].ID
	})
	p.ensureDefaultGroupsLocked()
	groups := make([]PoolGroup, 0, len(p.poolGroups))
	for _, g := range p.poolGroups {
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].Tag == "default" {
			return true
		}
		if groups[j].Tag == "default" {
			return false
		}
		if !groups[i].CreatedAt.Equal(groups[j].CreatedAt) {
			return groups[i].CreatedAt.Before(groups[j].CreatedAt)
		}
		return groups[i].Tag < groups[j].Tag
	})
	st := poolPersistedState{
		Strategy:          nonEmpty(p.poolStrategy, StrategyStickyLow),
		FailoverThreshold: p.failoverThreshold,
		Groups:            groups,
		Accounts:          list,
		UpdatedAt:         p.nowFn(),
	}
	p.mu.Unlock()

	if host == nil {
		return nil
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionPoolAccounts, kvKeyPoolState, raw, nil, 0)
	return err
}

func (p *Plugin) listPoolAccounts(ctx context.Context, host *sidecar.HostClient, platformFilter, tagFilter string) []PoolAccount {
	p.ensurePoolLoaded(ctx, host)
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]PoolAccount, 0, len(p.poolAccounts))
	normPlat := normalizePlatform(platformFilter)
	normTag := strings.ToLower(strings.TrimSpace(tagFilter))
	for _, a := range p.poolAccounts {
		if normPlat != "" && normalizePlatform(a.Platform) != normPlat {
			continue
		}
		if normTag != "" && normTag != "all" {
			aTag := strings.ToLower(strings.TrimSpace(nonEmpty(a.PoolTag, "default")))
			if aTag != normTag {
				continue
			}
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (p *Plugin) upsertPoolAccount(ctx context.Context, host *sidecar.HostClient, incoming PoolAccount) (PoolAccount, bool, error) {
	p.ensurePoolLoaded(ctx, host)
	now := p.nowFn()
	if incoming.Platform == "" {
		incoming.Platform = PlatformOpenAICodexOAuth
	} else {
		incoming.Platform = normalizePlatform(incoming.Platform)
	}
	if incoming.Weight <= 0 {
		incoming.Weight = 10
	}
	if incoming.Weight > 100 {
		incoming.Weight = 100
	}
	incoming.PoolTag = normalizePoolTag(incoming.PoolTag)

	// Auto-enrich metadata from JWT if tokens are present.
	if incoming.AccessToken != "" || incoming.IDToken != "" {
		meta := parseOpenAIJWTMeta(incoming.IDToken, incoming.AccessToken)
		if incoming.Email == "" && meta.Email != "" {
			incoming.Email = meta.Email
		}
		if incoming.AvatarURL == "" && meta.AvatarURL != "" {
			incoming.AvatarURL = meta.AvatarURL
		}
		if incoming.AccountID == "" && meta.AccountID != "" {
			incoming.AccountID = meta.AccountID
		}
		if incoming.PlanType == "" && meta.PlanType != "" {
			incoming.PlanType = meta.PlanType
		}
		if incoming.ExpiresAt.IsZero() && !meta.ExpiresAt.IsZero() {
			incoming.ExpiresAt = meta.ExpiresAt
		}
	}

	p.mu.Lock()
	// Deduplicate by explicit ID, AccountID, or Email when re-authorizing.
	var existingID string
	if incoming.ID != "" {
		if _, ok := p.poolAccounts[incoming.ID]; ok {
			existingID = incoming.ID
		}
	}
	if existingID == "" {
		for id, cur := range p.poolAccounts {
			if normalizePlatform(cur.Platform) != incoming.Platform {
				continue
			}
			if incoming.AccountID != "" && cur.AccountID != "" && cur.AccountID == incoming.AccountID {
				existingID = id
				break
			}
			if incoming.Email != "" && cur.Email != "" && strings.EqualFold(cur.Email, incoming.Email) {
				existingID = id
				break
			}
		}
	}

	updated := false
	if existingID != "" {
		cur := p.poolAccounts[existingID]
		updated = true
		incoming.ID = existingID
		incoming.CreatedAt = cur.CreatedAt
		incoming.TotalRequests = cur.TotalRequests
		incoming.TotalTokens = cur.TotalTokens
		if incoming.Label == "" {
			incoming.Label = cur.Label
		}
		if incoming.AvatarURL == "" {
			incoming.AvatarURL = cur.AvatarURL
		}
		if incoming.ProxyID == "" && incoming.ProxyURL == "" {
			incoming.ProxyID = cur.ProxyID
			incoming.ProxyURL = cur.ProxyURL
		}
		if incoming.ProxyID != "" {
			incoming.ProxyURL = ""
		}
		if incoming.BaseURL == "" {
			incoming.BaseURL = cur.BaseURL
		}
		if incoming.TokenURL == "" {
			incoming.TokenURL = cur.TokenURL
		}
		if incoming.QuotaURL == "" {
			incoming.QuotaURL = cur.QuotaURL
		}
		if incoming.ClientID == "" {
			incoming.ClientID = cur.ClientID
		}
		if incoming.AccessToken == "" {
			incoming.AccessToken = cur.AccessToken
		}
		if incoming.RefreshToken == "" {
			incoming.RefreshToken = cur.RefreshToken
		}
		if incoming.IDToken == "" {
			incoming.IDToken = cur.IDToken
		}
		if incoming.ExpiresAt.IsZero() {
			incoming.ExpiresAt = cur.ExpiresAt
		}
	} else {
		if incoming.ID == "" {
			incoming.ID = newShortID("oa")
		}
		incoming.CreatedAt = now
	}

	if strings.TrimSpace(incoming.Label) == "" {
		if incoming.Email != "" {
			incoming.Label = incoming.Email
		} else if incoming.AccountID != "" {
			incoming.Label = "OpenAI-" + shortSuffix(incoming.AccountID, 6)
		} else {
			incoming.Label = fmt.Sprintf("OpenAI 账号 #%d", len(p.poolAccounts)+1)
		}
	}
	incoming.UpdatedAt = now
	p.poolAccounts[incoming.ID] = incoming
	p.ensureDefaultGroupsLocked()
	p.mu.Unlock()

	if err := p.savePoolState(ctx, host); err != nil {
		return incoming, updated, err
	}
	return incoming, updated, nil
}

func (p *Plugin) deletePoolAccount(ctx context.Context, host *sidecar.HostClient, id string) bool {
	p.ensurePoolLoaded(ctx, host)
	p.mu.Lock()
	_, ok := p.poolAccounts[id]
	if ok {
		delete(p.poolAccounts, id)
	}
	p.mu.Unlock()
	if ok {
		_ = p.savePoolState(ctx, host)
	}
	return ok
}

// shouldUseInternalPool returns true when the request should route through the plugin's
// multi-account pool rather than single-provider static credentials.
func (p *Plugin) shouldUseInternalPool(ctx context.Context, host *sidecar.HostClient, platform string, creds map[string]any) bool {
	if b, ok := asBool(creds["use_pool"]); ok {
		return b
	}
	if b, ok := asBool(creds["pool_mode"]); ok {
		return b
	}
	// If explicit static tokens are configured on the provider, preserve direct single-provider behavior.
	if stringVal(creds, "access_token") != "" || stringVal(creds, "refresh_token") != "" || stringVal(creds, "token") != "" {
		return false
	}
	// No static tokens on provider -> route through internal pool when accounts exist (or for openai_codex_oauth default).
	p.ensurePoolLoaded(ctx, host)
	accts := p.listPoolAccounts(ctx, host, platform, stringVal(creds, "pool_tag"))
	return len(accts) > 0 || normalizePlatform(platform) == PlatformOpenAICodexOAuth
}

// isTerminalOAuthRevocation detects non-recoverable token/account revocations that
// must permanently fence an account until the user explicitly re-authorizes it.
func isTerminalOAuthRevocation(status int, body string) (bool, string) {
	low := strings.ToLower(strings.TrimSpace(body))
	if low == "" {
		return false, ""
	}
	for _, code := range []string{
		"refresh_token_reused",
		"invalid_grant",
		"account_deactivated",
		"account_disabled",
		"account_suspended",
		"organization_deactivated",
		"subscription_sharing_usage_limit_exceeded",
	} {
		if strings.Contains(low, code) {
			return true, code
		}
	}
	if status == http.StatusForbidden && (strings.Contains(low, "deactivated") || strings.Contains(low, "suspended")) {
		return true, "account_suspended"
	}
	return false, ""
}

// isAccountReserveBlocked evaluates an account's fail-closed personal quota reserve.
// When a reserve floor is configured, stale/unverified snapshots or remaining quota
// within (floor + safetyMargin) exclude the account from pool traffic so personal
// interactive usage is never drained.
func isAccountReserveBlocked(a PoolAccount, now time.Time) (bool, string) {
	if a.ReserveHourlyPct <= 0 && a.ReserveWeeklyPct <= 0 {
		return false, ""
	}
	margin := a.ReserveSafetyMargin
	if margin <= 0 {
		margin = defaultReserveMarginPct
	}
	if margin > 20 {
		margin = 20
	}
	maxAgeSec := a.ReserveMaxAgeSec
	if maxAgeSec <= 0 {
		maxAgeSec = defaultReserveMaxAgeSec
	}
	// Fail-closed: if we have no fresh verified quota evidence, skip this reserved account.
	if a.LastProbedAt.IsZero() && a.LastUsedAt.IsZero() {
		return true, "保留线待探测 (Fail-Closed)"
	}
	latestObs := a.LastProbedAt
	if a.LastUsedAt.After(latestObs) {
		latestObs = a.LastUsedAt
	}
	if now.Sub(latestObs) > time.Duration(maxAgeSec)*time.Second {
		return true, "保留线快照已过期 (Fail-Closed)"
	}
	if a.ReserveHourlyPct > 0 {
		rem5h := 100.0 - a.PrimaryUsedPct
		cutoff := math.Min(100.0, a.ReserveHourlyPct+margin)
		if rem5h <= cutoff {
			return true, fmt.Sprintf("5h 保留线保护 (剩 %.0f%% ≤ %.0f%%)", math.Max(0, rem5h), a.ReserveHourlyPct)
		}
	}
	if a.ReserveWeeklyPct > 0 {
		rem7d := 100.0 - a.SecondaryUsedPct
		cutoff := math.Min(100.0, a.ReserveWeeklyPct+margin)
		if rem7d <= cutoff {
			return true, fmt.Sprintf("周限保留线保护 (剩 %.0f%% ≤ %.0f%%)", math.Max(0, rem7d), a.ReserveWeeklyPct)
		}
	}
	return false, ""
}

func (p *Plugin) selectPoolCandidates(ctx context.Context, host *sidecar.HostClient, platform, poolTag, sessionID string) []PoolAccount {
	accts := p.listPoolAccounts(ctx, host, platform, poolTag)
	if len(accts) == 0 {
		return nil
	}
	now := p.nowFn()
	p.mu.Lock()
	strategy := nonEmpty(p.poolStrategy, StrategyStickyLow)
	threshold := p.failoverThreshold
	if threshold <= 0 {
		threshold = 95
	}
	stickyID := ""
	if sessionID != "" {
		stickyID = p.stickySessions[sessionID]
	}
	rrSeq := p.rrCounter
	p.rrCounter++
	p.mu.Unlock()

	var primaryReady []PoolAccount
	var overThreshold []PoolAccount
	var cooling []PoolAccount

	for _, a := range accts {
		if !a.Enabled || a.RevokedPermanent {
			continue
		}
		if a.AccessToken == "" && a.RefreshToken == "" {
			continue
		}
		if a.MaxConcurrency > 0 && a.InFlight >= a.MaxConcurrency {
			continue
		}
		if blocked, _ := isAccountReserveBlocked(a, now); blocked {
			// Hard fail-closed personal reserve: never fall back into overThreshold.
			continue
		}
		if !a.CooldownUntil.IsZero() && a.CooldownUntil.After(now) {
			cooling = append(cooling, a)
			continue
		}
		if !a.HasUsableCredits && (a.PrimaryUsedPct >= threshold || a.SecondaryUsedPct >= 100) {
			overThreshold = append(overThreshold, a)
			continue
		}
		primaryReady = append(primaryReady, a)
	}

	score := func(a PoolAccount) float64 {
		rem5h := math.Max(1.0, 100.0-a.PrimaryUsedPct)
		rem7d := math.Max(1.0, 100.0-a.SecondaryUsedPct)
		w := float64(maxInt(1, a.Weight))
		loadPenalty := 1.0 + float64(maxInt(0, a.InFlight))*2.0
		errPenalty := 1.0 + float64(maxInt(0, a.ConsecutiveErrs))*0.6
		s := (rem5h*0.8 + rem7d*0.2) * w / (loadPenalty * errPenalty)
		if strategy == StrategyStickyLow && stickyID != "" && a.ID == stickyID {
			s *= 1.8
		}
		return s
	}

	sortReady := func(list []PoolAccount) {
		if strategy == StrategyRoundRobin && len(list) > 1 {
			sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
			offset := int(rrSeq % uint64(len(list)))
			rotated := append(append([]PoolAccount(nil), list[offset:]...), list[:offset]...)
			copy(list, rotated)
			return
		}
		sort.SliceStable(list, func(i, j int) bool {
			si, sj := score(list[i]), score(list[j])
			if math.Abs(si-sj) > 1e-6 {
				return si > sj
			}
			return list[i].LastUsedAt.Before(list[j].LastUsedAt)
		})
	}

	sortReady(primaryReady)
	sortReady(overThreshold)
	sort.SliceStable(cooling, func(i, j int) bool {
		return cooling[i].CooldownUntil.Before(cooling[j].CooldownUntil)
	})

	ordered := make([]PoolAccount, 0, len(primaryReady)+len(overThreshold)+len(cooling))
	ordered = append(ordered, primaryReady...)
	ordered = append(ordered, overThreshold...)
	// Only fall back to cooling accounts if nothing else is available.
	if len(ordered) == 0 {
		ordered = append(ordered, cooling...)
	}
	return ordered
}

// ensurePoolAccountToken refreshes a pool account's OAuth token when missing or expiring within skew.
// Concurrent refresh attempts for the same acctID are coalesced via per-account singleflight so
// single-use rotating refresh tokens (OpenAI/Grok) are never raced into refresh_token_reused.
func (p *Plugin) ensurePoolAccountToken(ctx context.Context, host *sidecar.HostClient, acctID string, forceRefresh bool) (PoolAccount, bool, error) {
	p.ensurePoolLoaded(ctx, host)
	p.mu.RLock()
	acct, ok := p.poolAccounts[acctID]
	skew := p.refreshSkew
	defaultClientID := nonEmpty(stringVal(p.config, "openai_oauth_client_id"), DefaultOpenAIClientID)
	p.mu.RUnlock()
	if !ok {
		return PoolAccount{}, false, fmt.Errorf("provider-oauth: pool account %q not found", acctID)
	}
	if acct.RevokedPermanent && !forceRefresh {
		return acct, false, fmt.Errorf("provider-oauth: account %s permanently revoked (%s); please re-authorize", acct.Label, nonEmpty(acct.RevokedReason, "revoked"))
	}

	now := p.nowFn()
	expiredOrSoon := acct.AccessToken == "" || (!acct.ExpiresAt.IsZero() && !acct.ExpiresAt.After(now.Add(skew)))
	if !forceRefresh && !expiredOrSoon {
		return acct, false, nil
	}
	if acct.RefreshToken == "" {
		if acct.AccessToken != "" && !forceRefresh {
			return acct, false, nil
		}
		return acct, false, errors.New("provider-oauth: account access_token expired and no refresh_token available")
	}

	// Per-account singleflight coalescing.
	p.refreshMu.Lock()
	if p.refreshInFlight == nil {
		p.refreshInFlight = make(map[string]*poolRefreshCall)
	}
	if call, running := p.refreshInFlight[acctID]; running {
		p.refreshMu.Unlock()
		select {
		case <-call.done:
			return call.acct, call.refreshed, call.err
		case <-ctx.Done():
			return acct, false, ctx.Err()
		}
	}
	call := &poolRefreshCall{done: make(chan struct{})}
	p.refreshInFlight[acctID] = call
	p.refreshMu.Unlock()

	defer func() {
		p.refreshMu.Lock()
		delete(p.refreshInFlight, acctID)
		p.refreshMu.Unlock()
		close(call.done)
	}()

	// Re-check latest state inside singleflight leader in case a just-finished refresh already renewed it.
	p.mu.RLock()
	acct, ok = p.poolAccounts[acctID]
	p.mu.RUnlock()
	if !ok {
		call.err = fmt.Errorf("provider-oauth: pool account %q not found", acctID)
		return PoolAccount{}, false, call.err
	}
	now = p.nowFn()
	if !forceRefresh && acct.AccessToken != "" && (acct.ExpiresAt.IsZero() || acct.ExpiresAt.After(now.Add(skew))) {
		call.acct = acct
		return acct, false, nil
	}

	preset, ok := oauthPresets[normalizePlatform(acct.Platform)]
	if !ok {
		preset = oauthPresets[PlatformOpenAICodexOAuth]
	}
	tokenURL := nonEmpty(acct.TokenURL, preset.TokenURL, DefaultOpenAITokenURL)
	clientID := nonEmpty(acct.ClientID, defaultClientID)
	effProxy := p.resolveAccountProxyURL(ctx, host, acct)
	if acct.FailClosedProxy && (acct.ProxyID != "" || acct.ProxyURL != "") && effProxy == "" {
		call.err = fmt.Errorf("provider-oauth: account %s proxy unavailable (fail-closed, direct egress blocked)", acct.Label)
		return acct, false, call.err
	}
	creds := map[string]any{
		"client_id": clientID,
		"proxy_url": effProxy,
	}
	if normalizePlatform(acct.Platform) == PlatformOpenAICodexOAuth {
		creds["scope"] = DefaultOpenAIScope
	}

	refreshed, err := p.callRefreshEndpoint(ctx, tokenURL, acct.RefreshToken, creds)
	if err != nil {
		isRevoked, revCode := isTerminalOAuthRevocation(http.StatusUnauthorized, err.Error())
		p.mu.Lock()
		if cur, exists := p.poolAccounts[acctID]; exists {
			cur.Healthy = false
			cur.LastError = err.Error()
			cur.ConsecutiveErrs++
			if isRevoked {
				cur.RevokedPermanent = true
				cur.RevokedReason = revCode
				cur.CooldownUntil = time.Time{}
			}
			cur.UpdatedAt = now
			p.poolAccounts[acctID] = cur
			acct = cur
		}
		p.mu.Unlock()
		_ = p.savePoolState(ctx, host)
		call.acct = acct
		call.err = err
		return acct, false, err
	}

	meta := parseOpenAIJWTMeta(refreshed.IDToken, refreshed.AccessToken)
	p.mu.Lock()
	cur := p.poolAccounts[acctID]
	cur.AccessToken = refreshed.AccessToken
	if refreshed.RefreshToken != "" {
		cur.RefreshToken = refreshed.RefreshToken
	}
	if refreshed.IDToken != "" {
		cur.IDToken = refreshed.IDToken
	}
	if !refreshed.ExpiresAt.IsZero() {
		cur.ExpiresAt = refreshed.ExpiresAt
	} else if !meta.ExpiresAt.IsZero() {
		cur.ExpiresAt = meta.ExpiresAt
	}
	if meta.Email != "" && cur.Email == "" {
		cur.Email = meta.Email
	}
	if meta.AvatarURL != "" && cur.AvatarURL == "" {
		cur.AvatarURL = meta.AvatarURL
	}
	if meta.AccountID != "" && cur.AccountID == "" {
		cur.AccountID = meta.AccountID
	}
	if meta.PlanType != "" {
		cur.PlanType = meta.PlanType
	}
	cur.Healthy = true
	cur.RevokedPermanent = false
	cur.RevokedReason = ""
	cur.ConsecutiveErrs = 0
	cur.LastError = ""
	cur.UpdatedAt = now
	p.poolAccounts[acctID] = cur
	p.mu.Unlock()

	_ = p.savePoolState(ctx, host)
	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("pool refreshed OAuth token account=%s label=%s", cur.ID, cur.Label))
	}
	call.acct = cur
	call.refreshed = true
	return cur, true, nil
}

// invokePoolStream executes an upstream streaming call across pooled OAuth accounts
// with automatic token refresh on 401 and transparent failover on 429/quota exhaustion.
func (p *Plugin) invokePoolStream(ctx context.Context, host *sidecar.HostClient, req sidecar.ProviderInvokeRequest, stream *sidecar.StreamEmitter) error {
	platform := normalizePlatform(req.Platform)
	poolTag := nonEmpty(headerFold(req.Headers, "X-OAuth-Pool-Tag"), stringVal(req.Credentials, "pool_tag"))
	candidates := p.selectPoolCandidates(ctx, host, platform, poolTag, req.Request.SessionID)
	if len(candidates) == 0 {
		msg := "OAuth 号池暂无可用账号：请前往左侧「OAuth 号池」一键登录 OpenAI 账号或导入 ~/.codex/auth.json"
		_ = stream.Emit(sidecar.IREvent{
			Kind:      sidecar.EventError,
			ErrorCode: "oauth_pool_empty",
			ErrorMsg:  msg,
			Terminal:  true,
		})
		return errors.New(msg)
	}

	preset, ok := oauthPresets[platform]
	if !ok {
		preset = oauthPresets[PlatformOpenAICodexOAuth]
	}

	var bodyBytes []byte
	var err error
	if platform == PlatformOpenAICodexOAuth {
		payload, pErr := buildCodexResponsesPayload(req.Request)
		if pErr != nil {
			return pErr
		}
		bodyBytes, err = json.Marshal(payload)
	} else if preset.WireFormat == "anthropic" {
		payload, pErr := buildAnthropicPayload(req.Request)
		if pErr != nil {
			return pErr
		}
		bodyBytes, err = json.Marshal(payload)
	} else {
		payload, pErr := buildOpenAIPayload(req.Request)
		if pErr != nil {
			return pErr
		}
		bodyBytes, err = json.Marshal(payload)
	}
	if err != nil {
		return fmt.Errorf("provider-oauth: marshal pool payload: %w", err)
	}

	maxTries := len(candidates)
	if maxTries > maxPoolFailoverTries {
		maxTries = maxPoolFailoverTries
	}

	// Request-local bounded transport recovery budget: local network glitches
	// never poison healthy accounts with cooldowns and terminate fast for large bodies.
	netBudgetTimeout := poolNetRecoveryTimeout
	netBudgetMaxFails := poolNetRecoveryMaxFails
	if len(bodyBytes) >= poolLargeReqBytes {
		netBudgetTimeout = poolLargeNetTimeout
		netBudgetMaxFails = poolLargeNetMaxFails
	}
	var transportStarted time.Time
	transportFails := 0

	var lastErr error
	var lastCode string
	for attempt := 0; attempt < maxTries; attempt++ {
		if transportFails > 0 && (transportFails >= netBudgetMaxFails || p.nowFn().Sub(transportStarted) >= netBudgetTimeout) {
			lastCode = "network_recovery_exhausted"
			lastErr = fmt.Errorf("provider-oauth: network recovery budget exhausted after %d transport failures", transportFails)
			break
		}
		acct := candidates[attempt]
		freshAcct, _, tokErr := p.ensurePoolAccountToken(ctx, host, acct.ID, false)
		if tokErr != nil {
			lastCode = "oauth_token_error"
			lastErr = tokErr
			if !freshAcct.RevokedPermanent {
				p.markPoolAccountFailure(ctx, host, acct.ID, http.StatusUnauthorized, tokErr.Error(), 0, authErrPoolCooldown)
			}
			continue
		}
		acct = freshAcct

		baseURL := strings.TrimRight(nonEmpty(acct.BaseURL, req.BaseURL, stringVal(req.Credentials, "base_url"), preset.BaseURL), "/")
		endpoint := joinEndpoint(baseURL, preset.InvokePath)
		acctProxy := p.resolveAccountProxyURL(ctx, host, acct)
		if acct.FailClosedProxy && (acct.ProxyID != "" || acct.ProxyURL != "") && acctProxy == "" {
			lastCode = "proxy_unavailable_fail_closed"
			lastErr = fmt.Errorf("provider-oauth: account %s bound proxy unavailable (direct fallback blocked)", acct.Label)
			continue
		}
		proxyURL := nonEmpty(acctProxy, req.ProxyURL)
		client := p.httpClientForStream(proxyURL)

		attemptCtx := ctx
		var attemptCancel context.CancelFunc
		if transportFails > 0 && !transportStarted.IsZero() {
			attemptCtx, attemptCancel = context.WithDeadline(ctx, transportStarted.Add(netBudgetTimeout))
		}

		p.adjustPoolInFlight(acct.ID, +1)
		start := time.Now()
		resp, doErr := p.sendUpstreamAttempt(attemptCtx, client, endpoint, platform, preset.WireFormat, acct.AccessToken, acct.AccountID, req, bodyBytes)

		// Retry once on 401 with forced token refresh for this account.
		if doErr == nil && resp.StatusCode == http.StatusUnauthorized && acct.RefreshToken != "" {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
			_ = resp.Body.Close()
			if refAcct, _, rErr := p.ensurePoolAccountToken(attemptCtx, host, acct.ID, true); rErr == nil {
				acct = refAcct
				resp, doErr = p.sendUpstreamAttempt(attemptCtx, client, endpoint, platform, preset.WireFormat, acct.AccessToken, acct.AccountID, req, bodyBytes)
			} else {
				doErr = rErr
			}
		}
		if attemptCancel != nil {
			attemptCancel()
		}

		if doErr != nil {
			p.adjustPoolInFlight(acct.ID, -1)
			lastCode = "upstream_network_error"
			lastErr = doErr
			// Non-credential transport failure: DO NOT cool down healthy account or wipe affinity!
			if transportStarted.IsZero() {
				transportStarted = p.nowFn()
			}
			transportFails++
			if transportFails >= netBudgetMaxFails || p.nowFn().Sub(transportStarted) >= netBudgetTimeout {
				lastCode = "network_recovery_exhausted"
				lastErr = fmt.Errorf("provider-oauth: network recovery budget exhausted after %d transport failures: %w", transportFails, doErr)
				break
			}
			continue
		}

		// Valid HTTP headers received -> reset consecutive transport-failure episode.
		transportFails = 0
		transportStarted = time.Time{}

		now := p.nowFn()
		hq := extractCodexHeaderQuota(resp.Header, now)

		if resp.StatusCode >= 400 {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
			_ = resp.Body.Close()
			p.adjustPoolInFlight(acct.ID, -1)
			msg := strings.TrimSpace(string(errBody))
			if msg == "" {
				msg = resp.Status
			}
			lastCode = fmt.Sprintf("http_%d", resp.StatusCode)
			lastErr = fmt.Errorf("provider-oauth: pool account %s HTTP %d: %s", acct.Label, resp.StatusCode, msg)

			if isRevoked, revCode := isTerminalOAuthRevocation(resp.StatusCode, msg); isRevoked {
				p.markPoolAccountRevoked(ctx, host, acct.ID, revCode, msg)
				continue
			}

			cooldown := defaultPoolCooldown
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				cooldown = authErrPoolCooldown
			} else if resp.StatusCode == http.StatusTooManyRequests {
				if hq.RetryAfter > 0 {
					cooldown = hq.RetryAfter
				} else if !hq.SecondaryResetAt.IsZero() && hq.SecondaryUsedPct >= 100 && hq.SecondaryResetAt.After(now) {
					cooldown = hq.SecondaryResetAt.Sub(now)
				} else if !hq.PrimaryResetAt.IsZero() && hq.PrimaryResetAt.After(now) {
					cooldown = hq.PrimaryResetAt.Sub(now)
				}
				if cooldown > maxPoolQuotaCooldown {
					cooldown = maxPoolQuotaCooldown
				}
			}
			p.applyPoolAccountHeaderQuota(acct.ID, hq, now)
			p.markPoolAccountFailure(ctx, host, acct.ID, resp.StatusCode, msg, int(time.Since(start).Milliseconds()), cooldown)

			// Fail over transparently on 401/402/403/429/5xx.
			if resp.StatusCode == http.StatusUnauthorized ||
				resp.StatusCode == http.StatusPaymentRequired ||
				resp.StatusCode == http.StatusForbidden ||
				resp.StatusCode == http.StatusTooManyRequests ||
				resp.StatusCode >= 500 {
				if host != nil && attempt+1 < maxTries {
					_ = host.Log(ctx, "warn", fmt.Sprintf("pool account=%s failed (%d), failing over to next account", acct.Label, resp.StatusCode))
				}
				continue
			}
			_ = stream.Emit(sidecar.IREvent{
				Kind:      sidecar.EventError,
				ErrorCode: lastCode,
				ErrorMsg:  msg,
				Terminal:  true,
			})
			return lastErr
		}

		// 200 OK -> stream response back to gateway.
		defer resp.Body.Close()
		latencyMs := maxInt(1, int(time.Since(start).Milliseconds()))
		if req.Request.SessionID != "" {
			p.mu.Lock()
			p.stickySessions[req.Request.SessionID] = acct.ID
			p.mu.Unlock()
		}
		if host != nil {
			_ = host.Log(ctx, "info", fmt.Sprintf("pool invoke platform=%s account=%s (%s) model=%s", platform, acct.ID, acct.Label, req.Request.Model))
		}

		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		var totalTokens int64
		var streamErr error
		switch {
		case platform == PlatformOpenAICodexOAuth:
			if strings.Contains(ct, "text/event-stream") || req.Request.Stream {
				totalTokens, streamErr = consumeCodexResponsesOrCompatSSE(resp.Body, req.Request.Model, stream)
			} else {
				totalTokens, streamErr = consumeCodexResponsesOrCompatJSON(resp.Body, req.Request.Model, stream)
			}
		case preset.WireFormat == "anthropic":
			if strings.Contains(ct, "text/event-stream") || req.Request.Stream {
				streamErr = consumeAnthropicOrOpenAISSE(resp.Body, req.Request.Model, stream)
			} else {
				streamErr = consumeAnthropicJSON(resp.Body, req.Request.Model, stream)
			}
		default:
			if strings.Contains(ct, "text/event-stream") || req.Request.Stream {
				streamErr = consumeAnthropicOrOpenAISSE(resp.Body, req.Request.Model, stream)
			} else {
				streamErr = consumeOpenAIJSON(resp.Body, req.Request.Model, stream)
			}
		}

		p.adjustPoolInFlight(acct.ID, -1)
		p.applyPoolAccountSuccess(ctx, host, acct.ID, hq, latencyMs, totalTokens, req.ProviderID)
		return streamErr
	}

	if lastErr == nil {
		lastErr = errors.New("provider-oauth: all pooled accounts exhausted")
	}
	_ = stream.Emit(sidecar.IREvent{
		Kind:      sidecar.EventError,
		ErrorCode: nonEmpty(lastCode, "oauth_pool_exhausted"),
		ErrorMsg:  lastErr.Error(),
		Terminal:  true,
	})
	return lastErr
}

func (p *Plugin) sendUpstreamAttempt(
	ctx context.Context,
	client *http.Client,
	endpoint, platform, wireFormat, accessToken, accountID string,
	req sidecar.ProviderInvokeRequest,
	bodyBytes []byte,
) (*http.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+accessToken)

	if platform == PlatformOpenAICodexOAuth {
		httpReq.Header.Set("Accept", "text/event-stream")
		httpReq.Header.Set("originator", DefaultCodexOriginator)
		httpReq.Header.Set("User-Agent", DefaultCodexUserAgent)
		httpReq.Header.Set("OpenAI-Beta", "responses=experimental")
		if strings.TrimSpace(accountID) != "" {
			httpReq.Header.Set("ChatGPT-Account-Id", strings.TrimSpace(accountID))
		}
		if strings.TrimSpace(req.Request.SessionID) != "" {
			httpReq.Header.Set("session_id", strings.TrimSpace(req.Request.SessionID))
		}
	} else {
		if wireFormat == "anthropic" {
			httpReq.Header.Set("anthropic-version", "2023-06-01")
			httpReq.Header.Set("anthropic-beta", "oauth-2025-04-20")
		}
		if req.Request.Stream {
			httpReq.Header.Set("Accept", "text/event-stream")
		} else {
			httpReq.Header.Set("Accept", "application/json")
		}
	}

	for k, v := range req.Headers {
		if strings.TrimSpace(k) != "" && !strings.EqualFold(k, "X-OAuth-Pool-Tag") {
			httpReq.Header.Set(k, v)
		}
	}
	return client.Do(httpReq)
}

func (p *Plugin) adjustPoolInFlight(acctID string, delta int) {
	p.mu.Lock()
	if cur, ok := p.poolAccounts[acctID]; ok {
		cur.InFlight += delta
		if cur.InFlight < 0 {
			cur.InFlight = 0
		}
		p.poolAccounts[acctID] = cur
	}
	p.mu.Unlock()
}

func (p *Plugin) applyPoolAccountHeaderQuota(acctID string, hq codexHeaderQuota, now time.Time) {
	if !hq.HasPrimary && !hq.HasSecondary {
		return
	}
	p.mu.Lock()
	if cur, ok := p.poolAccounts[acctID]; ok {
		if hq.HasPrimary {
			cur.PrimaryUsedPct = hq.PrimaryUsedPct
			if !hq.PrimaryResetAt.IsZero() {
				cur.PrimaryResetAt = hq.PrimaryResetAt
			}
		}
		if hq.HasSecondary {
			cur.SecondaryUsedPct = hq.SecondaryUsedPct
			if !hq.SecondaryResetAt.IsZero() {
				cur.SecondaryResetAt = hq.SecondaryResetAt
			}
		}
		cur.UpdatedAt = now
		p.poolAccounts[acctID] = cur
	}
	p.mu.Unlock()
}

func (p *Plugin) applyPoolAccountSuccess(ctx context.Context, host *sidecar.HostClient, acctID string, hq codexHeaderQuota, latencyMs int, tokens int64, providerID string) {
	now := p.nowFn()
	p.mu.Lock()
	if cur, ok := p.poolAccounts[acctID]; ok {
		cur.Healthy = true
		cur.ConsecutiveErrs = 0
		cur.CooldownUntil = time.Time{}
		cur.LastError = ""
		cur.LastLatencyMs = latencyMs
		cur.LastUsedAt = now
		cur.TotalRequests++
		cur.TotalTokens += tokens
		if hq.HasPrimary {
			cur.PrimaryUsedPct = hq.PrimaryUsedPct
			if !hq.PrimaryResetAt.IsZero() {
				cur.PrimaryResetAt = hq.PrimaryResetAt
			}
		}
		if hq.HasSecondary {
			cur.SecondaryUsedPct = hq.SecondaryUsedPct
			if !hq.SecondaryResetAt.IsZero() {
				cur.SecondaryResetAt = hq.SecondaryResetAt
			}
		}
		cur.UpdatedAt = now
		p.poolAccounts[acctID] = cur
	}
	p.mu.Unlock()
	_ = p.savePoolState(ctx, host)
	if providerID != "" {
		p.refreshAggregateSnapshot(ctx, host, providerID, PlatformOpenAICodexOAuth, "")
	}
}

func (p *Plugin) markPoolAccountRevoked(ctx context.Context, host *sidecar.HostClient, acctID, reason, msg string) {
	now := p.nowFn()
	p.mu.Lock()
	if cur, ok := p.poolAccounts[acctID]; ok {
		cur.Healthy = false
		cur.RevokedPermanent = true
		cur.RevokedReason = reason
		cur.CooldownUntil = time.Time{}
		cur.LastError = truncateStr(msg, 220)
		cur.UpdatedAt = now
		p.poolAccounts[acctID] = cur
	}
	p.mu.Unlock()
	_ = p.savePoolState(ctx, host)
}

func (p *Plugin) markPoolAccountFailure(ctx context.Context, host *sidecar.HostClient, acctID string, status int, msg string, latencyMs int, cooldown time.Duration) {
	now := p.nowFn()
	p.mu.Lock()
	if cur, ok := p.poolAccounts[acctID]; ok {
		cur.ConsecutiveErrs++
		cur.LastError = truncateStr(msg, 220)
		if latencyMs > 0 {
			cur.LastLatencyMs = latencyMs
		}
		if status == http.StatusTooManyRequests || status == http.StatusUnauthorized || status == http.StatusForbidden || cur.ConsecutiveErrs >= 2 {
			cur.Healthy = false
			if cooldown > 0 {
				cur.CooldownUntil = now.Add(cooldown)
			}
		}
		if status == http.StatusTooManyRequests && cur.PrimaryUsedPct < 99 {
			cur.PrimaryUsedPct = 100
		}
		cur.UpdatedAt = now
		p.poolAccounts[acctID] = cur
	}
	p.mu.Unlock()
	_ = p.savePoolState(ctx, host)
}

// probePoolAccount probes a single pool account's live usage (/backend-api/wham/usage for Codex)
// and refreshes expiring tokens automatically.
func (p *Plugin) probePoolAccount(ctx context.Context, host *sidecar.HostClient, acctID string) (PoolAccount, error) {
	acct, _, err := p.ensurePoolAccountToken(ctx, host, acctID, false)
	if err != nil {
		return acct, err
	}
	preset, ok := oauthPresets[normalizePlatform(acct.Platform)]
	if !ok {
		preset = oauthPresets[PlatformOpenAICodexOAuth]
	}
	quotaURL := nonEmpty(acct.QuotaURL, preset.QuotaURL, DefaultCodexQuotaURL)
	start := time.Now()

	probeCtx, cancel := context.WithTimeout(ctx, p.probeTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(probeCtx, http.MethodGet, quotaURL, nil)
	if err != nil {
		return acct, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+acct.AccessToken)
	httpReq.Header.Set("Accept", "application/json")
	if normalizePlatform(acct.Platform) == PlatformOpenAICodexOAuth {
		httpReq.Header.Set("originator", DefaultCodexOriginator)
		httpReq.Header.Set("User-Agent", DefaultCodexUserAgent)
		if acct.AccountID != "" {
			httpReq.Header.Set("ChatGPT-Account-Id", acct.AccountID)
		}
	} else if preset.WireFormat == "anthropic" {
		httpReq.Header.Set("anthropic-version", "2023-06-01")
		httpReq.Header.Set("anthropic-beta", "oauth-2025-04-20")
	}

	client := p.httpClientForProbe(p.resolveAccountProxyURL(ctx, host, acct), p.probeTimeout)
	resp, err := client.Do(httpReq)
	if err != nil {
		p.markPoolAccountFailure(ctx, host, acctID, http.StatusBadGateway, err.Error(), 0, 0)
		p.mu.Lock()
		if cur, ok := p.poolAccounts[acctID]; ok {
			cur.Healthy = false
			p.poolAccounts[acctID] = cur
		}
		p.mu.Unlock()
		_ = p.savePoolState(ctx, host)
		return acct, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
	latencyMs := maxInt(1, int(time.Since(start).Milliseconds()))
	now := p.nowFn()

	if resp.StatusCode == http.StatusUnauthorized && acct.RefreshToken != "" {
		// Force refresh once and retry probe.
		if refAcct, _, rErr := p.ensurePoolAccountToken(ctx, host, acctID, true); rErr == nil {
			acct = refAcct
			req2, _ := http.NewRequestWithContext(probeCtx, http.MethodGet, quotaURL, nil)
			req2.Header = httpReq.Header.Clone()
			req2.Header.Set("Authorization", "Bearer "+acct.AccessToken)
			if resp2, err2 := client.Do(req2); err2 == nil {
				defer resp2.Body.Close()
				body, _ = io.ReadAll(io.LimitReader(resp2.Body, maxProbeBodyBytes))
				resp = resp2
				latencyMs = maxInt(1, int(time.Since(start).Milliseconds()))
			}
		}
	}

	if resp.StatusCode >= 400 {
		msg := nonEmpty(strings.TrimSpace(string(body)), resp.Status)
		p.markPoolAccountFailure(ctx, host, acctID, resp.StatusCode, msg, latencyMs, defaultPoolCooldown)
		p.mu.Lock()
		if cur, ok := p.poolAccounts[acctID]; ok {
			cur.Healthy = false
			p.poolAccounts[acctID] = cur
		}
		p.mu.Unlock()
		_ = p.savePoolState(ctx, host)
		return acct, fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
	}

	hq := extractCodexHeaderQuota(resp.Header, now)
	plan, pPct, pReset, sPct, sReset, hasWham := parseWhamUsageResponse(body, now)
	hasCredits := parseWhamUsableCredits(body)

	p.mu.Lock()
	cur := p.poolAccounts[acctID]
	cur.Healthy = true
	cur.RevokedPermanent = false
	cur.RevokedReason = ""
	cur.ConsecutiveErrs = 0
	cur.CooldownUntil = time.Time{}
	cur.LastError = ""
	cur.LastLatencyMs = latencyMs
	cur.LastProbedAt = now
	cur.UpdatedAt = now
	cur.HasUsableCredits = hasCredits
	if hasWham {
		if plan != "" {
			cur.PlanType = plan
		}
		cur.PrimaryUsedPct = pPct
		if !pReset.IsZero() {
			cur.PrimaryResetAt = pReset
		}
		cur.SecondaryUsedPct = sPct
		if !sReset.IsZero() {
			cur.SecondaryResetAt = sReset
		}
	}
	if hq.HasPrimary {
		cur.PrimaryUsedPct = hq.PrimaryUsedPct
		if !hq.PrimaryResetAt.IsZero() {
			cur.PrimaryResetAt = hq.PrimaryResetAt
		}
	}
	if hq.HasSecondary {
		cur.SecondaryUsedPct = hq.SecondaryUsedPct
		if !hq.SecondaryResetAt.IsZero() {
			cur.SecondaryResetAt = hq.SecondaryResetAt
		}
	}
	p.poolAccounts[acctID] = cur
	p.mu.Unlock()

	_ = p.savePoolState(ctx, host)
	return cur, nil
}

// probePool probes all enabled accounts matching platform/tag and returns aggregate provider health.
func (p *Plugin) probePool(ctx context.Context, host *sidecar.HostClient, providerID, platform, poolTag string) (*sidecar.ProviderProbeResult, error) {
	accts := p.listPoolAccounts(ctx, host, platform, poolTag)
	if len(accts) == 0 {
		return &sidecar.ProviderProbeResult{
			Healthy:   false,
			LatencyMs: 1,
			Error:     "OAuth 号池暂无账号：请在左侧「OAuth 号池」一键登录 OpenAI 账号或导入 auth.json",
		}, nil
	}

	var healthyCount, enabledCount int
	var sumPct float64
	var sumLat int
	var lastErr string
	for _, a := range accts {
		if !a.Enabled {
			continue
		}
		enabledCount++
		updated, err := p.probePoolAccount(ctx, host, a.ID)
		if err == nil && updated.Healthy {
			healthyCount++
			sumPct += updated.PrimaryUsedPct
			sumLat += updated.LastLatencyMs
		} else if err != nil {
			lastErr = fmt.Sprintf("%s: %v", a.Label, err)
		}
	}

	snap := p.refreshAggregateSnapshot(ctx, host, providerID, platform, poolTag)
	avgLat := 1
	if healthyCount > 0 {
		avgLat = maxInt(1, sumLat/healthyCount)
	}
	avgPct := 0.0
	if healthyCount > 0 {
		avgPct = sumPct / float64(healthyCount)
	}
	preset := oauthPresets[normalizePlatform(platform)]
	models := append([]string(nil), preset.DefaultModels...)
	if len(models) == 0 {
		models = append([]string(nil), defaultCodexOAuthModels...)
	}

	res := &sidecar.ProviderProbeResult{
		Healthy:       healthyCount > 0,
		LatencyMs:     avgLat,
		BalanceText:   snap.BalanceText,
		WindowUsedPct: avgPct,
		Models:        models,
		Extra: map[string]any{
			"platform":      platform,
			"pool_mode":     true,
			"pool_total":    enabledCount,
			"pool_healthy":  healthyCount,
			"pool_strategy": p.poolStrategy,
		},
	}
	if healthyCount == 0 {
		res.Error = nonEmpty(lastErr, "号池内暂无健康可用账号")
	}
	return res, nil
}

func (p *Plugin) refreshAggregateSnapshot(ctx context.Context, host *sidecar.HostClient, providerID, platform, poolTag string) QuotaSnapshot {
	accts := p.listPoolAccounts(ctx, host, platform, poolTag)
	now := p.nowFn()
	var totalEnabled, healthyCnt int
	var sumPct float64
	var sumLat int
	for _, a := range accts {
		if !a.Enabled {
			continue
		}
		totalEnabled++
		if a.Healthy && (a.CooldownUntil.IsZero() || !a.CooldownUntil.After(now)) {
			healthyCnt++
			sumPct += a.PrimaryUsedPct
			sumLat += a.LastLatencyMs
		}
	}
	avgPct := 0.0
	avgLat := 0
	if healthyCnt > 0 {
		avgPct = sumPct / float64(healthyCnt)
		avgLat = sumLat / healthyCnt
	}
	prev := p.quotaFor(ctx, providerID)
	series := prev.Series6h
	if len(series) >= 7 {
		series = series[len(series)-6:]
	}
	series = append(series, QuotaPoint{Time: now.Format("15:04"), Value: math.Round(avgPct*10) / 10})

	snap := QuotaSnapshot{
		ProviderID:      nonEmpty(providerID, "oauth-pool"),
		Platform:        nonEmpty(platform, PlatformOpenAICodexOAuth),
		WindowUsedPct:   avgPct,
		BalanceText:     fmt.Sprintf("号池 %d/%d 可用", healthyCnt, totalEnabled),
		WindowPillText:  fmt.Sprintf("5h 均占 %.0f%%", avgPct),
		AutoRefreshText: fmt.Sprintf("号池托管 (%d 账号)", totalEnabled),
		LatencyMs:       avgLat,
		Healthy:         healthyCnt > 0,
		Series6h:        series,
		AutoFailover:    true,
		Models:          append([]string(nil), defaultCodexOAuthModels...),
		UpdatedAt:       now,
	}
	p.saveQuota(ctx, host, snap)
	return snap
}

func newShortID(prefix string) string {
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s_%x", prefix, b)
}

func shortSuffix(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func truncateStr(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen]) + "…"
}

func headerFold(h map[string]string, target string) string {
	for k, v := range h {
		if strings.EqualFold(strings.TrimSpace(k), target) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
