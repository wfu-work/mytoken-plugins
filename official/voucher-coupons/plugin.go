package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID            = "mytoken-voucher-coupons"
	kvCollection        = "voucher_state"
	kvStoreKey          = "store"
	microsPerUSD        = int64(1_000_000)
	maxBatchCount       = 100
	maxRedemptionAudits = 200
	codeAlphabet        = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
)

// VoucherStatus tracks the lifecycle of a voucher card or promo code.
type VoucherStatus string

const (
	VoucherActive    VoucherStatus = "active"
	VoucherExhausted VoucherStatus = "exhausted"
	VoucherRevoked   VoucherStatus = "revoked"
	VoucherExpired   VoucherStatus = "expired"
)

// Voucher represents a single redeemable gift card, promo code, or referral coupon.
type Voucher struct {
	Code                string               `json:"code"`
	BatchID             string               `json:"batch_id"`
	Kind                string               `json:"kind"` // gift_card | promo_code | referral
	AmountMicros        int64                `json:"amount_micros"`
	MaxUses             int                  `json:"max_uses"`
	UsedCount           int                  `json:"used_count"`
	RedeemedBy          map[string]time.Time `json:"redeemed_by,omitempty"`
	ReferrerUserID      string               `json:"referrer_user_id,omitempty"`
	ReferralBonusMicros int64                `json:"referral_bonus_micros,omitempty"`
	Status              VoucherStatus        `json:"status"`
	Note                string               `json:"note,omitempty"`
	CreatedAt           time.Time            `json:"created_at"`
	ExpiresAt           *time.Time           `json:"expires_at,omitempty"`
}

// RedemptionRecord stores an immutable audit entry for each fulfilled voucher.
type RedemptionRecord struct {
	ID                  string    `json:"id"`
	Code                string    `json:"code"`
	UserID              string    `json:"user_id"`
	AmountMicros        int64     `json:"amount_micros"`
	LedgerID            string    `json:"ledger_id"`
	NewBalanceMicros    int64     `json:"new_balance_micros"`
	ReferrerUserID      string    `json:"referrer_user_id,omitempty"`
	ReferralBonusMicros int64     `json:"referral_bonus_micros,omitempty"`
	ReferralLedgerID    string    `json:"referral_ledger_id,omitempty"`
	Replayed            bool      `json:"replayed"`
	RedeemedAt          time.Time `json:"redeemed_at"`
}

// VoucherState is persisted as JSON in the plugin's isolated KV namespace.
type VoucherState struct {
	DefaultPrefix        string             `json:"default_prefix"`
	DefaultUserID        string             `json:"default_user_id"`
	DefaultExpiryDays    int                `json:"default_expiry_days"`
	Vouchers             map[string]Voucher `json:"vouchers"`
	Redemptions          []RedemptionRecord `json:"redemptions"`
	LastGeneratedCodes   []string           `json:"last_generated_codes,omitempty"`
	TotalCreditedMicros  int64              `json:"total_credited_micros"`
	TotalReferralMicros  int64              `json:"total_referral_micros"`
}

func defaultState() VoucherState {
	return VoucherState{
		DefaultPrefix:     "MT",
		DefaultUserID:     "user-default",
		DefaultExpiryDays: 30,
		Vouchers:          make(map[string]Voucher),
	}
}

// BatchRequest defines parameters for issuing a new batch of voucher codes.
type BatchRequest struct {
	Prefix              string
	Count               int
	AmountUSD           float64
	MaxUses             int
	ExpiryDays          int
	ReferrerUserID      string
	ReferralBonusUSD    float64
	Note                string
}

// RedeemResult reports the wallet settlement result of redeeming a code.
type RedeemResult struct {
	Code                string `json:"code"`
	UserID              string `json:"user_id"`
	CreditedMicros      int64  `json:"credited_micros"`
	CreditedUSD         string `json:"credited_usd"`
	LedgerID            string `json:"ledger_id"`
	NewBalanceMicros    int64  `json:"new_balance_micros"`
	ReferralCreditedUSD string `json:"referral_credited_usd,omitempty"`
	ReferralLedgerID    string `json:"referral_ledger_id,omitempty"`
	Replayed            bool   `json:"replayed"`
}

// VoucherPlugin implements UIHandler and HTTPHandler for gift cards & promo codes.
type VoucherPlugin struct {
	mu           sync.RWMutex
	state        VoucherState
	loaded       bool
	nowFn        func() time.Time
	adjustFn     func(ctx context.Context, host *sidecar.HostClient, req sidecar.WalletAdjustRequest) (*sidecar.WalletAdjustResult, error)
}

// NewVoucherPlugin constructs a new VoucherPlugin.
func NewVoucherPlugin() *VoucherPlugin {
	return &VoucherPlugin{
		state: defaultState(),
		nowFn: time.Now,
		adjustFn: func(ctx context.Context, host *sidecar.HostClient, req sidecar.WalletAdjustRequest) (*sidecar.WalletAdjustResult, error) {
			if host == nil {
				return nil, errors.New("host client unavailable for wallet adjustment")
			}
			return host.AdjustWallet(ctx, req)
		},
	}
}

// Handler wires the Sidecar SDK capabilities.
func (p *VoucherPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		UI:   p,
		HTTP: p,
		OnInit: func(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
			p.ensureLoaded(ctx, host)
			p.applyBootstrapConfig(cfg)
			return nil
		},
		OnHealth: func(context.Context) error { return nil },
	}
}

func (p *VoucherPlugin) applyBootstrapConfig(raw map[string]any) {
	if len(raw) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := raw["default_prefix"].(string); ok && strings.TrimSpace(s) != "" {
		p.state.DefaultPrefix = sanitizePrefix(s)
	}
	if s, ok := raw["default_user_id"].(string); ok && strings.TrimSpace(s) != "" {
		p.state.DefaultUserID = strings.TrimSpace(s)
	}
	if n, ok := asInt(raw["default_expiry_days"]); ok && n >= 0 {
		p.state.DefaultExpiryDays = n
	}
}

func (p *VoucherPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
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
	if raw, _, found, err := host.KVGet(ctx, kvCollection, kvStoreKey); err == nil && found && len(raw) > 0 {
		var saved VoucherState
		if json.Unmarshal(raw, &saved) == nil {
			if saved.Vouchers == nil {
				saved.Vouchers = make(map[string]Voucher)
			}
			if strings.TrimSpace(saved.DefaultPrefix) == "" {
				saved.DefaultPrefix = "MT"
			}
			if strings.TrimSpace(saved.DefaultUserID) == "" {
				saved.DefaultUserID = "user-default"
			}
			p.state = saved
		}
	}
}

func (p *VoucherPlugin) persistState(ctx context.Context, host *sidecar.HostClient) error {
	if host == nil {
		return nil
	}
	p.mu.RLock()
	raw, err := json.Marshal(p.state)
	p.mu.RUnlock()
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvStoreKey, raw, nil, 0)
	return err
}

// GenerateBatch creates count cryptographically random voucher codes and persists them.
func (p *VoucherPlugin) GenerateBatch(ctx context.Context, host *sidecar.HostClient, req BatchRequest) ([]Voucher, error) {
	if req.Count < 1 || req.Count > maxBatchCount {
		return nil, fmt.Errorf("生成数量必须在 1 到 %d 之间", maxBatchCount)
	}
	if req.AmountUSD <= 0 || math.IsNaN(req.AmountUSD) || math.IsInf(req.AmountUSD, 0) {
		return nil, errors.New("面额必须大于 0 USD")
	}
	amountMicros := int64(math.Round(req.AmountUSD * float64(microsPerUSD)))
	if amountMicros <= 0 {
		return nil, errors.New("面额过小")
	}
	maxUses := req.MaxUses
	if maxUses <= 0 {
		maxUses = 1
	}
	refBonusMicros := int64(0)
	if req.ReferralBonusUSD > 0 && !math.IsNaN(req.ReferralBonusUSD) {
		refBonusMicros = int64(math.Round(req.ReferralBonusUSD * float64(microsPerUSD)))
	}

	prefix := sanitizePrefix(req.Prefix)
	now := p.nowFn().UTC()
	batchID := fmt.Sprintf("B%s", now.Format("0102150405"))

	var expiresAt *time.Time
	if req.ExpiryDays > 0 {
		t := now.Add(time.Duration(req.ExpiryDays) * 24 * time.Hour)
		expiresAt = &t
	}

	kind := "gift_card"
	if maxUses > 1 {
		kind = "promo_code"
	}
	if strings.TrimSpace(req.ReferrerUserID) != "" && refBonusMicros > 0 {
		kind = "referral"
	}

	created := make([]Voucher, 0, req.Count)
	codes := make([]string, 0, req.Count)

	p.mu.Lock()
	if p.state.Vouchers == nil {
		p.state.Vouchers = make(map[string]Voucher)
	}
	for i := 0; i < req.Count; i++ {
		var code string
		for attempt := 0; attempt < 16; attempt++ {
			cand := formatVoucherCode(prefix)
			if _, exists := p.state.Vouchers[cand]; !exists {
				code = cand
				break
			}
		}
		if code == "" {
			p.mu.Unlock()
			return nil, errors.New("生成唯一卡密失败，请重试")
		}
		v := Voucher{
			Code:                code,
			BatchID:             batchID,
			Kind:                kind,
			AmountMicros:        amountMicros,
			MaxUses:             maxUses,
			UsedCount:           0,
			RedeemedBy:          make(map[string]time.Time),
			ReferrerUserID:      strings.TrimSpace(req.ReferrerUserID),
			ReferralBonusMicros: refBonusMicros,
			Status:              VoucherActive,
			Note:                strings.TrimSpace(req.Note),
			CreatedAt:           now,
			ExpiresAt:           expiresAt,
		}
		p.state.Vouchers[code] = v
		created = append(created, v)
		codes = append(codes, code)
	}
	p.state.LastGeneratedCodes = codes
	p.mu.Unlock()

	if err := p.persistState(ctx, host); err != nil {
		return nil, err
	}
	return created, nil
}

// RedeemCode validates a voucher and credits the target user's wallet idempotently via AdjustWallet.
func (p *VoucherPlugin) RedeemCode(ctx context.Context, host *sidecar.HostClient, rawCode, userID string) (*RedeemResult, error) {
	code := strings.ToUpper(strings.TrimSpace(rawCode))
	userID = strings.TrimSpace(userID)
	if code == "" {
		return nil, errors.New("请输入兑换码")
	}
	if userID == "" {
		p.mu.RLock()
		userID = p.state.DefaultUserID
		p.mu.RUnlock()
	}
	if userID == "" {
		return nil, errors.New("缺少核销用户 ID")
	}

	now := p.nowFn().UTC()

	p.mu.Lock()
	v, ok := p.state.Vouchers[code]
	if !ok {
		p.mu.Unlock()
		return nil, fmt.Errorf("兑换码 %s 不存在", code)
	}
	if v.Status == VoucherRevoked {
		p.mu.Unlock()
		return nil, fmt.Errorf("兑换码 %s 已被作废", code)
	}
	if v.ExpiresAt != nil && now.After(*v.ExpiresAt) {
		v.Status = VoucherExpired
		p.state.Vouchers[code] = v
		p.mu.Unlock()
		_ = p.persistState(ctx, host)
		return nil, fmt.Errorf("兑换码 %s 已过期", code)
	}
	if _, already := v.RedeemedBy[userID]; already {
		p.mu.Unlock()
		return nil, fmt.Errorf("用户 %s 已核销过该兑换码", userID)
	}
	if v.UsedCount >= v.MaxUses {
		v.Status = VoucherExhausted
		p.state.Vouchers[code] = v
		p.mu.Unlock()
		return nil, fmt.Errorf("兑换码 %s 已被领完", code)
	}
	p.mu.Unlock()

	reason := fmt.Sprintf("voucher redeem %s", code)
	if v.Note != "" {
		reason += " (" + v.Note + ")"
	}
	adj, err := p.adjustFn(ctx, host, sidecar.WalletAdjustRequest{
		IdempotencyKey: "voucher:" + code + ":" + userID,
		UserID:         userID,
		DeltaMicros:    v.AmountMicros,
		Reason:         reason,
	})
	if err != nil {
		return nil, fmt.Errorf("钱包入账失败：%w", err)
	}

	var refLedgerID string
	var refBonusPaid int64
	if v.ReferrerUserID != "" && v.ReferrerUserID != userID && v.ReferralBonusMicros > 0 {
		refAdj, refErr := p.adjustFn(ctx, host, sidecar.WalletAdjustRequest{
			IdempotencyKey: "voucher-ref:" + code + ":" + userID,
			UserID:         v.ReferrerUserID,
			DeltaMicros:    v.ReferralBonusMicros,
			Reason:         fmt.Sprintf("voucher referral bonus %s from %s", code, userID),
		})
		if refErr == nil && refAdj != nil {
			refLedgerID = refAdj.LedgerID
			refBonusPaid = v.ReferralBonusMicros
		}
	}

	p.mu.Lock()
	v = p.state.Vouchers[code]
	if v.RedeemedBy == nil {
		v.RedeemedBy = make(map[string]time.Time)
	}
	v.RedeemedBy[userID] = now
	v.UsedCount++
	if v.UsedCount >= v.MaxUses {
		v.Status = VoucherExhausted
	}
	p.state.Vouchers[code] = v
	p.state.TotalCreditedMicros += v.AmountMicros
	p.state.TotalReferralMicros += refBonusPaid

	rec := RedemptionRecord{
		ID:                  fmt.Sprintf("rdm-%d", now.UnixNano()),
		Code:                code,
		UserID:              userID,
		AmountMicros:        v.AmountMicros,
		LedgerID:            adj.LedgerID,
		NewBalanceMicros:    adj.NewBalanceMicros,
		ReferrerUserID:      v.ReferrerUserID,
		ReferralBonusMicros: refBonusPaid,
		ReferralLedgerID:    refLedgerID,
		Replayed:            adj.Replayed,
		RedeemedAt:          now,
	}
	p.state.Redemptions = append([]RedemptionRecord{rec}, p.state.Redemptions...)
	if len(p.state.Redemptions) > maxRedemptionAudits {
		p.state.Redemptions = p.state.Redemptions[:maxRedemptionAudits]
	}
	p.mu.Unlock()

	if err := p.persistState(ctx, host); err != nil {
		return nil, err
	}

	res := &RedeemResult{
		Code:             code,
		UserID:           userID,
		CreditedMicros:   v.AmountMicros,
		CreditedUSD:      formatUSD(v.AmountMicros),
		LedgerID:         adj.LedgerID,
		NewBalanceMicros: adj.NewBalanceMicros,
		Replayed:         adj.Replayed,
	}
	if refBonusPaid > 0 {
		res.ReferralCreditedUSD = formatUSD(refBonusPaid)
		res.ReferralLedgerID = refLedgerID
	}
	return res, nil
}

// RevokeCode marks an active voucher code as revoked.
func (p *VoucherPlugin) RevokeCode(ctx context.Context, host *sidecar.HostClient, rawCode string) error {
	code := strings.ToUpper(strings.TrimSpace(rawCode))
	if code == "" {
		return errors.New("请输入要作废的卡密")
	}
	p.mu.Lock()
	v, ok := p.state.Vouchers[code]
	if !ok {
		p.mu.Unlock()
		return fmt.Errorf("未找到卡密 %s", code)
	}
	v.Status = VoucherRevoked
	p.state.Vouchers[code] = v
	p.mu.Unlock()
	return p.persistState(ctx, host)
}

// HandleHTTP exposes /redeem, /summary, and /export under /api/v1/plugins/mytoken-voucher-coupons/http/*.
func (p *VoucherPlugin) HandleHTTP(ctx context.Context, req sidecar.HTTPRequest) (*sidecar.HTTPResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	cleanPath := strings.TrimRight(strings.TrimSpace(req.Path), "/")
	if cleanPath == "" {
		cleanPath = "/"
	}

	switch cleanPath {
	case "/redeem":
		if req.Method != http.MethodPost {
			return jsonResp(http.StatusMethodNotAllowed, map[string]any{"error": "use POST /redeem"}), nil
		}
		var body struct {
			Code   string `json:"code"`
			UserID string `json:"user_id"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonResp(http.StatusBadRequest, map[string]any{"error": "invalid JSON body"}), nil
		}
		res, err := p.RedeemCode(ctx, host, body.Code, body.UserID)
		if err != nil {
			return jsonResp(http.StatusBadRequest, map[string]any{"error": err.Error()}), nil
		}
		return jsonResp(http.StatusOK, map[string]any{"ok": true, "result": res}), nil

	case "/summary", "/":
		active, total, redemptions, credited, refTotal := p.stats()
		return jsonResp(http.StatusOK, map[string]any{
			"service":            PluginID,
			"active_codes":       active,
			"total_codes":        total,
			"total_redemptions":  redemptions,
			"total_credited_usd": formatUSD(credited),
			"total_referral_usd": formatUSD(refTotal),
		}), nil

	case "/export":
		codes := p.activeCodeList()
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "text/plain; charset=utf-8"},
			Body:    []byte(strings.Join(codes, "\n")),
		}, nil

	default:
		return jsonResp(http.StatusNotFound, map[string]any{"error": "route not found; use POST /redeem, GET /summary, or GET /export"}), nil
	}
}

func (p *VoucherPlugin) stats() (active, total, redemptions int, creditedMicros, referralMicros int64) {
	now := p.nowFn().UTC()
	p.mu.RLock()
	defer p.mu.RUnlock()
	total = len(p.state.Vouchers)
	for _, v := range p.state.Vouchers {
		if v.Status == VoucherActive && v.UsedCount < v.MaxUses && (v.ExpiresAt == nil || !now.After(*v.ExpiresAt)) {
			active++
		}
	}
	return active, total, len(p.state.Redemptions), p.state.TotalCreditedMicros, p.state.TotalReferralMicros
}

func (p *VoucherPlugin) activeCodeList() []string {
	now := p.nowFn().UTC()
	p.mu.RLock()
	defer p.mu.RUnlock()
	var codes []string
	for _, v := range p.state.Vouchers {
		if v.Status == VoucherActive && v.UsedCount < v.MaxUses && (v.ExpiresAt == nil || !now.After(*v.ExpiresAt)) {
			codes = append(codes, fmt.Sprintf("%s  (%s · 剩余 %d 次)", v.Code, formatUSD(v.AmountMicros), v.MaxUses-v.UsedCount))
		}
	}
	sort.Strings(codes)
	return codes
}

// ============================================================================
// Meso SDUI Views (Page + Billing Slots)
// ============================================================================

func (p *VoucherPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	p.ensureLoaded(ctx, sidecar.HostFromContext(ctx))

	switch req.SlotID {
	case sdui.SlotBillingCheckoutMethods:
		card := sdui.MesoCard("兑换码 / 礼品卡密核销",
			sdui.Text("输入团队发放的礼品卡密或活动优惠码，校验通过后即时向钱包账本入账。").WithProp("muted", true),
			sdui.Row(
				sdui.Input("redeem_code", "MT-XXXX-XXXX-XXXX", "").WithProp("width", 230).WithID("slot-voucher-code"),
				sdui.Input("redeem_user_id", "用户 ID（留空使用默认）", req.ContextID).WithProp("width", 160).WithID("slot-voucher-uid"),
				sdui.Button("立即核销入账", "redeem_voucher", sdui.ToneAccent).WithID("slot-voucher-btn"),
			).WithProp("gap", 8),
		).WithID("voucher-billing-slot")
		return sdui.Response(&card), nil

	case sdui.SlotBillingOverviewCards:
		active, _, redemptions, credited, _ := p.stats()
		kpi := sdui.KpiMetric(
			"卡密赠金累计入账",
			formatUSD(credited),
			fmt.Sprintf("已核销 %d 次 · 待核销 %d 张", redemptions, active),
			sdui.ToneSuccess,
		).WithID("voucher-billing-kpi")
		return sdui.Response(&kpi), nil
	}

	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *VoucherPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch strings.TrimSpace(ev.ActionID) {
	case "generate_batch":
		prefix := strVal(ev.FormValues["prefix"])
		if prefix == "" {
			prefix = p.state.DefaultPrefix
		}
		count, _ := asInt(ev.FormValues["count"])
		if count == 0 {
			count = 5
		}
		amountUSD, _ := asFloat(ev.FormValues["amount_usd"])
		if amountUSD <= 0 {
			amountUSD = 5.0
		}
		maxUses, _ := asInt(ev.FormValues["max_uses"])
		if maxUses <= 0 {
			maxUses = 1
		}
		expiryDays, okExp := asInt(ev.FormValues["expiry_days"])
		if !okExp {
			expiryDays = p.state.DefaultExpiryDays
		}
		refUser := strVal(ev.FormValues["referrer_user_id"])
		refBonusUSD, _ := asFloat(ev.FormValues["referral_bonus_usd"])
		note := strVal(ev.FormValues["note"])

		created, err := p.GenerateBatch(ctx, host, BatchRequest{
			Prefix:           prefix,
			Count:            count,
			AmountUSD:        amountUSD,
			MaxUses:          maxUses,
			ExpiryDays:       expiryDays,
			ReferrerUserID:   refUser,
			ReferralBonusUSD: refBonusUSD,
			Note:             note,
		})
		root := p.buildPage()
		if err != nil {
			return sdui.Response(&root).WithToast("批量制卡失败："+err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast(
			fmt.Sprintf("已成功生成 %d 张卡密（每张 %s，首批 %s）", len(created), formatUSD(created[0].AmountMicros), created[0].Code),
			sdui.ToneSuccess,
		), nil

	case "redeem_voucher":
		code := strVal(ev.FormValues["redeem_code"])
		userID := strVal(ev.FormValues["redeem_user_id"])
		if userID == "" {
			userID = ev.ContextID
		}
		res, err := p.RedeemCode(ctx, host, code, userID)
		root := p.buildPage()
		if err != nil {
			return sdui.Response(&root).WithToast("核销失败："+err.Error(), sdui.ToneDanger), nil
		}
		msg := fmt.Sprintf("兑换成功！已向 %s 入账 %s（账本 %s）", res.UserID, res.CreditedUSD, res.LedgerID)
		if res.ReferralCreditedUSD != "" {
			msg += fmt.Sprintf("，邀请人返佣 %s", res.ReferralCreditedUSD)
		}
		return sdui.Response(&root).WithToast(msg, sdui.ToneSuccess).WithRefresh("users", "billing"), nil

	case "revoke_voucher":
		code := strVal(ev.FormValues["revoke_code"])
		err := p.RevokeCode(ctx, host, code)
		root := p.buildPage()
		if err != nil {
			return sdui.Response(&root).WithToast("作废失败："+err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast("卡密 "+strings.ToUpper(strings.TrimSpace(code))+" 已作废", sdui.ToneWarning), nil
	}

	root := p.buildPage()
	return sdui.Response(&root), nil
}

func (p *VoucherPlugin) GetPatches(context.Context) ([]sdui.UIPatch, error) { return nil, nil }

func (p *VoucherPlugin) buildPage() sdui.UINode {
	active, total, redemptions, credited, refTotal := p.stats()
	p.mu.RLock()
	st := p.state
	allVouchers := make([]Voucher, 0, len(st.Vouchers))
	for _, v := range st.Vouchers {
		allVouchers = append(allVouchers, v)
	}
	recentRedeem := append([]RedemptionRecord(nil), st.Redemptions...)
	lastBatch := append([]string(nil), st.LastGeneratedCodes...)
	p.mu.RUnlock()

	sort.Slice(allVouchers, func(i, j int) bool { return allVouchers[i].CreatedAt.After(allVouchers[j].CreatedAt) })

	kpis := sdui.Grid(4,
		sdui.KpiMetric("有效卡密 / 总计", fmt.Sprintf("%d / %d", active, total), "支持单次卡密与多人活动券", sdui.ToneAccent),
		sdui.KpiMetric("累计核销次数", fmt.Sprintf("%d", redemptions), "幂等防重放账本入账", sdui.ToneSuccess),
		sdui.KpiMetric("累计赠金发放", formatUSD(credited), "自动记入用户钱包余额", sdui.ToneWarning),
		sdui.KpiMetric("邀请返佣累计", formatUSD(refTotal), "HTTP API: /http/redeem", sdui.ToneNeutral),
	).WithID("voucher-kpi-grid")

	redeemCard := sdui.MesoCard("兑换码核销（实时写入钱包账本）",
		sdui.Row(
			sdui.Input("redeem_code", "输入卡密（如 MT-XXXX-XXXX-XXXX）", "").WithProp("width", 260).WithID("vc-redeem-code"),
			sdui.Input("redeem_user_id", "目标用户 ID", st.DefaultUserID).WithProp("width", 180).WithID("vc-redeem-uid"),
			sdui.Spacer(0),
			sdui.Button("立即核销入账", "redeem_voucher", sdui.ToneAccent).WithID("vc-redeem-btn"),
		).WithProp("gap", 8),
	).WithID("voucher-redeem-card")

	genCard := sdui.MesoCard("批量制卡与活动券发行",
		sdui.SettingRow("卡密前缀与生成数量 (1–100)", "使用高熵无混淆字符集（去除 0/O/1/I）",
			sdui.Row(
				sdui.Input("prefix", "MT", st.DefaultPrefix).WithProp("width", 90).WithID("vc-gen-prefix"),
				sdui.Input("count", "5", "5").WithProp("width", 90).WithID("vc-gen-count"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("单次面额 (USD) · 可核销次数 · 有效天数", "核销次数=1 为礼品卡密，>1 为公开活动码；0 天表示永不过期",
			sdui.Row(
				sdui.Input("amount_usd", "5.00", "5.00").WithProp("width", 96).WithID("vc-gen-amt"),
				sdui.Input("max_uses", "1", "1").WithProp("width", 80).WithID("vc-gen-uses"),
				sdui.Input("expiry_days", "30", strconv.Itoa(st.DefaultExpiryDays)).WithProp("width", 80).WithID("vc-gen-exp"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("邀请返佣（可选）", "填写邀请人用户 ID 与返佣美元，核销时自动双边入账",
			sdui.Row(
				sdui.Input("referrer_user_id", "可选：邀请人用户 ID", "").WithProp("width", 180).WithID("vc-gen-ref-uid"),
				sdui.Input("referral_bonus_usd", "0.00", "").WithProp("width", 96).WithID("vc-gen-ref-usd"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("批次备注", "例如：新人体验券 / 内部研发额度 / 2026 活动",
			sdui.Input("note", "活动或部门备注", "").WithProp("width", 260).WithID("vc-gen-note"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Input("revoke_code", "输入卡密快速作废…", "").WithProp("width", 210).WithID("vc-revoke-code"),
			sdui.Button("作废卡密", "revoke_voucher", sdui.ToneDanger).WithID("vc-revoke-btn"),
			sdui.Spacer(0),
			sdui.Button("批量生成卡密", "generate_batch", sdui.ToneAccent).WithID("vc-gen-btn"),
		).WithProp("gap", 8),
	).WithID("voucher-gen-card")

	var children []sdui.UINode
	children = append(children, kpis, redeemCard, genCard)

	if len(lastBatch) > 0 {
		preview := strings.Join(lastBatch, "\n")
		if len(lastBatch) > 12 {
			preview = strings.Join(lastBatch[:12], "\n") + fmt.Sprintf("\n…共 %d 张，完整清单见 GET /api/v1/plugins/%s/http/export", len(lastBatch), PluginID)
		}
		children = append(children, sdui.MesoCard("最近生成的卡密批次（可直接复制分发）",
			sdui.Markdown("```text\n"+preview+"\n```"),
		).WithID("voucher-export-card"))
	}

	vCols := []sdui.TableColumnSpec{
		{ID: "code", TitleZh: "卡密", TitleEn: "Code", Width: 190, Renderer: "text"},
		{ID: "amount", TitleZh: "面额", TitleEn: "Amount", Width: 88, Renderer: "text"},
		{ID: "uses", TitleZh: "核销进度", TitleEn: "Uses", Width: 90, Renderer: "text"},
		{ID: "status", TitleZh: "状态", TitleEn: "Status", Width: 84, Renderer: "text"},
		{ID: "note", TitleZh: "备注 / 有效期", TitleEn: "Note / Expiry", Renderer: "text"},
	}
	vRows := make([]map[string]any, 0, len(allVouchers))
	for i, v := range allVouchers {
		if i >= 40 {
			break
		}
		expText := "永不过期"
		if v.ExpiresAt != nil {
			expText = "截止 " + v.ExpiresAt.Local().Format("2006-01-02")
		}
		noteText := expText
		if v.Note != "" {
			noteText = v.Note + " · " + expText
		}
		vRows = append(vRows, map[string]any{
			"code":   v.Code,
			"amount": formatUSD(v.AmountMicros),
			"uses":   fmt.Sprintf("%d / %d", v.UsedCount, v.MaxUses),
			"status": voucherStatusZh(v.Status),
			"note":   noteText,
		})
	}
	var vTable sdui.UINode
	if len(vRows) > 0 {
		vTable = sdui.DataTable(vCols, vRows).WithID("voucher-list-table")
	} else {
		vTable = sdui.Text("尚未发行卡密；在上方填写面额与数量后点击「批量生成卡密」。").WithProp("muted", true)
	}
	children = append(children, sdui.MesoCard("卡密发行台账", vTable).WithID("voucher-list-card"))

	rCols := []sdui.TableColumnSpec{
		{ID: "time", TitleZh: "核销时间", TitleEn: "Time", Width: 120, Renderer: "text"},
		{ID: "code", TitleZh: "卡密", TitleEn: "Code", Width: 180, Renderer: "text"},
		{ID: "user", TitleZh: "用户 ID", TitleEn: "User", Width: 120, Renderer: "text"},
		{ID: "amount", TitleZh: "入账金额", TitleEn: "Credited", Width: 100, Renderer: "text"},
		{ID: "ledger", TitleZh: "钱包账本流水", TitleEn: "Ledger ID", Renderer: "text"},
	}
	rRows := make([]map[string]any, 0, len(recentRedeem))
	for i, r := range recentRedeem {
		if i >= 30 {
			break
		}
		amt := formatUSD(r.AmountMicros)
		if r.ReferralBonusMicros > 0 {
			amt += " (+" + formatUSD(r.ReferralBonusMicros) + "返佣)"
		}
		rRows = append(rRows, map[string]any{
			"time":   r.RedeemedAt.Local().Format("01-02 15:04:05"),
			"code":   r.Code,
			"user":   r.UserID,
			"amount": amt,
			"ledger": r.LedgerID,
		})
	}
	var rTable sdui.UINode
	if len(rRows) > 0 {
		rTable = sdui.DataTable(rCols, rRows).WithID("voucher-audit-table")
	} else {
		rTable = sdui.Text("暂无核销审计记录。").WithProp("muted", true)
	}
	children = append(children, sdui.MesoCard("核销账本审计记录", rTable).WithID("voucher-audit-card"))

	return sdui.Column(children...).WithID("voucher-coupons-root").WithProp("gap", 12)
}

func voucherStatusZh(s VoucherStatus) string {
	switch s {
	case VoucherActive:
		return "可用"
	case VoucherExhausted:
		return "已领完"
	case VoucherRevoked:
		return "已作废"
	case VoucherExpired:
		return "已过期"
	default:
		return string(s)
	}
}

func formatVoucherCode(prefix string) string {
	return fmt.Sprintf("%s-%s-%s-%s", prefix, randGroup(4), randGroup(4), randGroup(4))
}

func randGroup(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	out := make([]byte, n)
	for i, b := range buf {
		out[i] = codeAlphabet[int(b)%len(codeAlphabet)]
	}
	return string(out)
}

func sanitizePrefix(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
		if b.Len() >= 6 {
			break
		}
	}
	if b.Len() == 0 {
		return "MT"
	}
	return b.String()
}

func formatUSD(micros int64) string {
	return fmt.Sprintf("$%.2f", float64(micros)/float64(microsPerUSD))
}

func jsonResp(status int, payload any) *sidecar.HTTPResponse {
	raw, _ := json.Marshal(payload)
	return &sidecar.HTTPResponse{
		Status:  status,
		Headers: map[string]string{"Content-Type": "application/json"},
		Body:    raw,
	}
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	default:
		return 0, false
	}
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	default:
		return 0, false
	}
}
