package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	// PluginID is the canonical identifier declared in manifest.json.
	PluginID = "mytoken-commerce-pay"

	// Supported commercial payment channels.
	ChannelAlipay = "alipay"
	ChannelWeChat = "wechat"
	ChannelStripe = "stripe"
	ChannelEPUSDT = "epusdt"

	// ErrCodeCurrencyRateMissing is returned whenever a required cross-currency
	// exchange rate is missing or non-positive.
	ErrCodeCurrencyRateMissing = "PAYMENT_CURRENCY_RATE_MISSING"

	// Wallet ledger currency unit (1 USD = 1_000_000 micros).
	WalletLedgerCurrency = "USD"
	MicrosPerMajorUnit   = int64(1_000_000)

	defaultUserID          = "user-default"
	defaultOrderTTLMinutes = 30
	maxPersistedOrders     = 200

	kvCollectionCommerce = "commerce_pay"
	kvKeyState           = "state"
)

// ErrCurrencyRateMissing is the sentinel error matched via errors.Is for missing exchange rates.
var ErrCurrencyRateMissing = errors.New(ErrCodeCurrencyRateMissing)

// CurrencyRateError provides structured diagnostics for missing cross-currency rates.
type CurrencyRateError struct {
	Code    string
	From    string
	To      string
	Base    string
	Missing string
}

func (e *CurrencyRateError) Error() string {
	return fmt.Sprintf("%s: cannot convert %s -> %s via base %s (missing rate for %s)", e.Code, e.From, e.To, e.Base, e.Missing)
}

// Is allows callers to match errors.Is(err, ErrCurrencyRateMissing).
func (e *CurrencyRateError) Is(target error) bool {
	return target == ErrCurrencyRateMissing
}

// OrderStatus tracks the commercial payment order lifecycle.
type OrderStatus string

const (
	StatusPending   OrderStatus = "pending"
	StatusPaid      OrderStatus = "paid"
	StatusFulfilled OrderStatus = "fulfilled"
	StatusExpired   OrderStatus = "expired"
	StatusRefunded  OrderStatus = "refunded"
)

// ChannelSpec defines metadata and default currency for a supported payment channel.
type ChannelSpec struct {
	ID              string
	LabelZh         string
	LabelEn         string
	DefaultCurrency string
	Subtitle        string
}

var supportedChannels = []ChannelSpec{
	{
		ID:              ChannelAlipay,
		LabelZh:         "支付宝",
		LabelEn:         "Alipay",
		DefaultCurrency: "CNY",
		Subtitle:        "支付宝当面付 / 扫码即时到账",
	},
	{
		ID:              ChannelWeChat,
		LabelZh:         "微信支付",
		LabelEn:         "WeChat Pay",
		DefaultCurrency: "CNY",
		Subtitle:        "微信 Native V3 二维码收款",
	},
	{
		ID:              ChannelStripe,
		LabelZh:         "Stripe",
		LabelEn:         "Stripe",
		DefaultCurrency: "USD",
		Subtitle:        "国际信用卡 / Apple Pay / Google Pay",
	},
	{
		ID:              ChannelEPUSDT,
		LabelZh:         "EPUSDT Crypto",
		LabelEn:         "EPUSDT Crypto",
		DefaultCurrency: "USDT",
		Subtitle:        "TRC20 / ERC20 USDT 链上自动确认",
	},
}

var supportedCurrencies = []string{"CNY", "USD", "EUR", "JPY", "KRW", "USDT"}

// ExchangeRateTable stores hub-currency conversion rates where Rates[C] represents
// how many units of currency C equal 1 unit of BaseCurrency (e.g. BaseCurrency="USD", Rates["CNY"]=7.20).
type ExchangeRateTable struct {
	BaseCurrency string             `json:"base_currency"`
	Rates        map[string]float64 `json:"rates"`
}

// DefaultExchangeRates returns a hub-currency table rooted in USD or CNY.
func DefaultExchangeRates(baseCurrency string) ExchangeRateTable {
	base := normalizeCurrency(baseCurrency)
	if base == "CNY" {
		return ExchangeRateTable{
			BaseCurrency: "CNY",
			Rates: map[string]float64{
				"CNY":  1.0,
				"USD":  0.138889,
				"USDT": 0.138889,
				"EUR":  0.127778,
				"JPY":  21.5278,
				"KRW":  191.6667,
			},
		}
	}
	return ExchangeRateTable{
		BaseCurrency: "USD",
		Rates: map[string]float64{
			"USD":  1.0,
			"USDT": 1.0,
			"CNY":  7.20,
			"EUR":  0.92,
			"JPY":  155.0,
			"KRW":  1380.0,
		},
	}
}

// CurrencyMinorDecimals returns standard ISO minor-unit decimal precision
// (0 decimals for JPY/KRW, 2 decimals for USD/CNY/EUR/USDT and others).
func CurrencyMinorDecimals(currency string) int {
	switch normalizeCurrency(currency) {
	case "JPY", "KRW":
		return 0
	default:
		return 2
	}
}

// CurrencySymbol returns the display prefix for a currency code.
func CurrencySymbol(currency string) string {
	switch normalizeCurrency(currency) {
	case "USD":
		return "$"
	case "CNY":
		return "¥"
	case "EUR":
		return "€"
	case "GBP":
		return "£"
	case "JPY":
		return "¥"
	case "KRW":
		return "₩"
	case "USDT":
		return "USDT "
	default:
		return normalizeCurrency(currency) + " "
	}
}

// MinorUnitMicros returns the size of 1 minor unit in micros (10_000 for 2-decimal currencies,
// 1_000_000 for 0-decimal currencies like JPY/KRW).
func MinorUnitMicros(currency string) int64 {
	dec := CurrencyMinorDecimals(currency)
	step := MicrosPerMajorUnit
	for i := 0; i < dec; i++ {
		step /= 10
	}
	return step
}

// RoundToMinorUnitMicros rounds a micro-unit amount to the target currency's minor unit
// using commercial round-half-away-from-zero semantics.
func RoundToMinorUnitMicros(micros int64, currency string) int64 {
	step := MinorUnitMicros(currency)
	if step <= 1 {
		return micros
	}
	r := new(big.Rat).SetInt64(micros)
	return roundRatToStep(r, step)
}

// ConvertAmountMicros converts amountMicros from fromCurrency to toCurrency through the
// hub BaseCurrency in table, applying exact rational arithmetic and target minor-unit rounding.
// Returns an error wrapping ErrCurrencyRateMissing (with code PAYMENT_CURRENCY_RATE_MISSING)
// whenever a required cross-currency rate is missing or non-positive.
func ConvertAmountMicros(amountMicros int64, fromCurrency, toCurrency string, table ExchangeRateTable) (int64, error) {
	from := normalizeCurrency(fromCurrency)
	to := normalizeCurrency(toCurrency)
	base := normalizeCurrency(table.BaseCurrency)

	if from == "" || to == "" {
		return 0, fmt.Errorf("%s: currency code must not be empty", ErrCodeCurrencyRateMissing)
	}
	if from == to {
		return RoundToMinorUnitMicros(amountMicros, to), nil
	}
	if base == "" {
		return 0, &CurrencyRateError{
			Code:    ErrCodeCurrencyRateMissing,
			From:    from,
			To:      to,
			Base:    "(unset)",
			Missing: "base_currency",
		}
	}

	fromRate, ok := lookupHubRate(from, base, table.Rates)
	if !ok {
		return 0, &CurrencyRateError{
			Code:    ErrCodeCurrencyRateMissing,
			From:    from,
			To:      to,
			Base:    base,
			Missing: from,
		}
	}
	toRate, ok := lookupHubRate(to, base, table.Rates)
	if !ok {
		return 0, &CurrencyRateError{
			Code:    ErrCodeCurrencyRateMissing,
			From:    from,
			To:      to,
			Base:    base,
			Missing: to,
		}
	}

	fromRat, err := floatToExactRat(fromRate)
	if err != nil {
		return 0, &CurrencyRateError{Code: ErrCodeCurrencyRateMissing, From: from, To: to, Base: base, Missing: from}
	}
	toRat, err := floatToExactRat(toRate)
	if err != nil {
		return 0, &CurrencyRateError{Code: ErrCodeCurrencyRateMissing, From: from, To: to, Base: base, Missing: to}
	}

	// convertedMicros = amountMicros * (toRate / fromRate)
	converted := new(big.Rat).SetInt64(amountMicros)
	converted.Mul(converted, toRat)
	converted.Quo(converted, fromRat)

	step := MinorUnitMicros(to)
	return roundRatToStep(converted, step), nil
}

func lookupHubRate(currency, base string, rates map[string]float64) (float64, bool) {
	if currency == base {
		if rates != nil {
			if r, ok := lookupRateCaseInsensitive(rates, currency); ok && r > 0 {
				return r, true
			}
		}
		return 1.0, true
	}
	if rates == nil {
		return 0, false
	}
	r, ok := lookupRateCaseInsensitive(rates, currency)
	if !ok || r <= 0 {
		return 0, false
	}
	return r, true
}

func lookupRateCaseInsensitive(rates map[string]float64, currency string) (float64, bool) {
	if v, ok := rates[currency]; ok {
		return v, true
	}
	for k, v := range rates {
		if normalizeCurrency(k) == currency {
			return v, true
		}
	}
	return 0, false
}

func floatToExactRat(f float64) (*big.Rat, error) {
	if f <= 0 {
		return nil, errors.New("rate must be positive")
	}
	// Format with shortest exact decimal representation so 7.20 -> 72/10 rather than IEEE binary noise.
	s := strconv.FormatFloat(f, 'f', -1, 64)
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 {
		return nil, fmt.Errorf("invalid rate %v", f)
	}
	return r, nil
}

// roundRatToStep rounds rational r to the nearest integer multiple of step (half away from zero).
func roundRatToStep(r *big.Rat, step int64) int64 {
	if step <= 0 {
		step = 1
	}
	neg := r.Sign() < 0
	absR := new(big.Rat).Abs(r)
	stepRat := new(big.Rat).SetInt64(step)
	units := new(big.Rat).Quo(absR, stepRat) // units in minor-unit space

	num := units.Num()
	den := units.Denom()
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	// Half away from zero: if 2*rem >= den, increment q.
	twiceRem := new(big.Int).Lsh(rem, 1)
	if twiceRem.Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	res := new(big.Int).Mul(q, big.NewInt(step)).Int64()
	if neg {
		return -res
	}
	return res
}

// ParseAmountToMicros parses a decimal money string into minor-unit rounded micros using exact rational math.
func ParseAmountToMicros(raw string, currency string) (int64, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimLeft(cleaned, "$¥€£₩")
	cleaned = strings.ReplaceAll(cleaned, ",", "")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return 0, errors.New("金额不能为空")
	}
	r, ok := new(big.Rat).SetString(cleaned)
	if !ok || r.Sign() <= 0 {
		return 0, fmt.Errorf("无效金额: %q", raw)
	}
	microsRat := new(big.Rat).Mul(r, new(big.Rat).SetInt64(MicrosPerMajorUnit))
	rounded := roundRatToStep(microsRat, MinorUnitMicros(currency))
	if rounded <= 0 {
		return 0, fmt.Errorf("金额过小: %q", raw)
	}
	return rounded, nil
}

// FormatMoneyMicros formats micros according to currency minor-unit precision (0 or 2 decimals).
func FormatMoneyMicros(micros int64, currency string) string {
	cur := normalizeCurrency(currency)
	sym := CurrencySymbol(cur)
	dec := CurrencyMinorDecimals(cur)
	neg := micros < 0
	absVal := micros
	if neg {
		absVal = -absVal
	}
	sign := ""
	if neg {
		sign = "-"
	}
	if dec == 0 {
		major := RoundToMinorUnitMicros(absVal, cur) / MicrosPerMajorUnit
		return fmt.Sprintf("%s%s%d %s", sign, sym, major, cur)
	}
	rounded := RoundToMinorUnitMicros(absVal, cur)
	cents := rounded / 10_000
	major := cents / 100
	minor := cents % 100
	return fmt.Sprintf("%s%s%d.%02d %s", sign, sym, major, minor, cur)
}

// PaymentOrder represents a persisted commercial checkout order and its wallet fulfillment state.
type PaymentOrder struct {
	ID                 string      `json:"id"`
	UserID             string      `json:"user_id"`
	Channel            string      `json:"channel"`
	Currency           string      `json:"currency"`
	PayAmountMicros    int64       `json:"pay_amount_micros"`
	WalletCurrency     string      `json:"wallet_currency"`
	WalletCreditMicros int64       `json:"wallet_credit_micros"`
	Status             OrderStatus `json:"status"`
	QRCodePayload      string      `json:"qr_code_payload"`
	ProviderTxID       string      `json:"provider_tx_id,omitempty"`
	LedgerID           string      `json:"ledger_id,omitempty"`
	RefundLedgerID     string      `json:"refund_ledger_id,omitempty"`
	CallbackCount      int         `json:"callback_count"`
	CreatedAt          time.Time   `json:"created_at"`
	PaidAt             *time.Time  `json:"paid_at,omitempty"`
	FulfilledAt        *time.Time  `json:"fulfilled_at,omitempty"`
	RefundedAt         *time.Time  `json:"refunded_at,omitempty"`
	ExpiresAt          time.Time   `json:"expires_at"`
}

// FulfillmentResult summarizes an idempotent payment callback or manual fulfillment attempt.
type FulfillmentResult struct {
	Order            PaymentOrder
	LedgerID         string
	NewBalanceMicros int64
	Replayed         bool
}

// CommerceState persists exchange rates, checkout draft state, and order history in plugin KV.
type CommerceState struct {
	Rates                 ExchangeRateTable `json:"rates"`
	SelectedChannel       string            `json:"selected_channel"`
	SelectedCurrency      string            `json:"selected_currency"`
	DraftAmount           string            `json:"draft_amount"`
	DefaultUserID         string            `json:"default_user_id"`
	OrderTTLMinutes       int               `json:"order_ttl_minutes"`
	SandboxMode           bool              `json:"sandbox_mode"`
	ActiveCheckoutOrderID string            `json:"active_checkout_order_id,omitempty"`
	SelectedOrderID       string            `json:"selected_order_id,omitempty"`
	Orders                []PaymentOrder    `json:"orders"`
	UpdatedAt             time.Time         `json:"updated_at"`
}

// CommercePayPlugin implements myToken's multi-currency commercial payment checkout,
// idempotent HostClient.AdjustWallet fulfillment, and Meso SDUI slots & orders page.
type CommercePayPlugin struct {
	nowFn    func() time.Time
	orderSeq atomic.Int64

	mu     sync.RWMutex
	state  CommerceState
	loaded bool
}

// NewCommercePayPlugin creates a CommercePayPlugin with sensible multi-currency defaults.
func NewCommercePayPlugin() *CommercePayPlugin {
	return &CommercePayPlugin{
		nowFn: func() time.Time { return time.Now().UTC() },
		state: defaultCommerceState("USD"),
	}
}

func defaultCommerceState(baseCurrency string) CommerceState {
	return CommerceState{
		Rates:            DefaultExchangeRates(baseCurrency),
		SelectedChannel:  ChannelAlipay,
		SelectedCurrency: "CNY",
		DraftAmount:      "100",
		DefaultUserID:    defaultUserID,
		OrderTTLMinutes:  defaultOrderTTLMinutes,
		SandboxMode:      true,
		Orders:           []PaymentOrder{},
	}
}

// Handler wires UIHandler, CronHandler, and lifecycle hooks into sidecar.Server.
func (p *CommercePayPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		UI:     p,
		Cron:   p,
		OnInit: p.OnInit,
		OnHealth: func(_ context.Context) error {
			return nil
		},
	}
}

// OnInit applies plugin config and hydrates persisted orders & exchange rates from plugin KV.
func (p *CommercePayPlugin) OnInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	baseCur := "USD"
	if cfg != nil {
		if bc := normalizeCurrency(asString(cfg["base_currency"])); bc == "CNY" || bc == "USD" {
			baseCur = bc
		}
	}
	st := defaultCommerceState(baseCur)
	if cfg != nil {
		if uid := strings.TrimSpace(asString(cfg["default_user_id"])); uid != "" {
			st.DefaultUserID = uid
		}
		if ttl, ok := asInt(cfg["order_ttl_minutes"]); ok && ttl > 0 {
			st.OrderTTLMinutes = ttl
		}
		if sb, ok := cfg["sandbox_mode"].(bool); ok {
			st.SandboxMode = sb
		}
		if customRates, ok := cfg["rates"].(map[string]any); ok {
			for k, v := range customRates {
				if f, ok := asFloat64(v); ok && f > 0 {
					st.Rates.Rates[normalizeCurrency(k)] = f
				}
			}
		}
	}
	p.state = st
	p.loaded = false
	p.mu.Unlock()

	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// GetPatches returns no host UI patches (Commerce Pay contributes named billing slots and an Orders page).
func (p *CommercePayPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return []sdui.UIPatch{}, nil
}

// RunCron expires overdue pending orders on schedule.
func (p *CommercePayPlugin) RunCron(ctx context.Context, taskName string) error {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	if taskName != "expire_pending_orders" {
		return nil
	}
	expiredCount, err := p.ExpirePendingOrders(ctx, host)
	if err != nil {
		return err
	}
	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("cron %s expired_orders=%d", taskName, expiredCount))
	}
	return nil
}

// CreateOrder creates a pending multi-currency order with exact hub-currency conversion and QR payload.
func (p *CommercePayPlugin) CreateOrder(
	ctx context.Context,
	host *sidecar.HostClient,
	userID string,
	channel string,
	currency string,
	amountStr string,
) (PaymentOrder, error) {
	ch := resolveChannel(channel)
	if ch == "" {
		return PaymentOrder{}, fmt.Errorf("不支持的支付渠道: %q", channel)
	}
	cur := normalizeCurrency(currency)
	if cur == "" {
		cur = findChannelSpec(ch).DefaultCurrency
	}

	payMicros, err := ParseAmountToMicros(amountStr, cur)
	if err != nil {
		return PaymentOrder{}, err
	}

	p.mu.Lock()
	ratesCopy := cloneExchangeRates(p.state.Rates)
	ttlMin := p.state.OrderTTLMinutes
	if ttlMin <= 0 {
		ttlMin = defaultOrderTTLMinutes
	}
	uid := strings.TrimSpace(userID)
	if uid == "" {
		uid = p.state.DefaultUserID
	}
	if uid == "" {
		uid = defaultUserID
	}
	p.mu.Unlock()

	walletMicros, err := ConvertAmountMicros(payMicros, cur, WalletLedgerCurrency, ratesCopy)
	if err != nil {
		return PaymentOrder{}, err
	}
	if walletMicros <= 0 {
		return PaymentOrder{}, errors.New("折算后钱包入账金额必须大于 0")
	}

	now := p.nowFn()
	seq := p.orderSeq.Add(1)
	orderID := fmt.Sprintf("ord-%s-%04d", now.Format("20060102"), seq)
	qrPayload := buildChannelQRPayload(ch, orderID, payMicros, cur)

	order := PaymentOrder{
		ID:                 orderID,
		UserID:             uid,
		Channel:            ch,
		Currency:           cur,
		PayAmountMicros:    payMicros,
		WalletCurrency:     WalletLedgerCurrency,
		WalletCreditMicros: walletMicros,
		Status:             StatusPending,
		QRCodePayload:      qrPayload,
		CreatedAt:          now,
		ExpiresAt:          now.Add(time.Duration(ttlMin) * time.Minute),
	}

	p.mu.Lock()
	p.state.SelectedChannel = ch
	p.state.SelectedCurrency = cur
	p.state.DraftAmount = strings.TrimSpace(amountStr)
	p.state.ActiveCheckoutOrderID = order.ID
	p.state.SelectedOrderID = order.ID
	p.state.Orders = append([]PaymentOrder{order}, p.state.Orders...)
	if len(p.state.Orders) > maxPersistedOrders {
		p.state.Orders = append([]PaymentOrder(nil), p.state.Orders[:maxPersistedOrders]...)
	}
	p.state.UpdatedAt = now
	st := cloneCommerceState(p.state)
	p.mu.Unlock()

	if err := p.persistState(ctx, host, st); err != nil {
		return PaymentOrder{}, err
	}
	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("created order=%s channel=%s pay=%s wallet_credit=%s",
			order.ID, order.Channel, FormatMoneyMicros(order.PayAmountMicros, order.Currency), FormatMoneyMicros(order.WalletCreditMicros, order.WalletCurrency)))
	}
	return order, nil
}

// FulfillOrder transitions pending -> paid -> fulfilled and invokes HostClient.AdjustWallet
// using idempotency_key = "order:" + orderID so duplicate callbacks NEVER double-credit.
func (p *CommercePayPlugin) FulfillOrder(
	ctx context.Context,
	host *sidecar.HostClient,
	orderID string,
	providerTxID string,
) (FulfillmentResult, error) {
	oid := strings.TrimSpace(orderID)
	if oid == "" {
		return FulfillmentResult{}, errors.New("订单号不能为空")
	}

	now := p.nowFn()

	// Step 1: Validate order state and transition pending -> paid before calling AdjustWallet.
	p.mu.Lock()
	idx := findOrderIndex(p.state.Orders, oid)
	if idx < 0 {
		p.mu.Unlock()
		return FulfillmentResult{}, fmt.Errorf("未找到订单 %s", oid)
	}
	ord := p.state.Orders[idx]

	switch ord.Status {
	case StatusExpired:
		p.mu.Unlock()
		return FulfillmentResult{}, fmt.Errorf("订单 %s 已过期，无法履约", oid)
	case StatusRefunded:
		p.mu.Unlock()
		return FulfillmentResult{}, fmt.Errorf("订单 %s 已退款，无法履约", oid)
	case StatusPending:
		if !ord.ExpiresAt.IsZero() && now.After(ord.ExpiresAt) {
			ord.Status = StatusExpired
			p.state.Orders[idx] = ord
			p.state.UpdatedAt = now
			st := cloneCommerceState(p.state)
			p.mu.Unlock()
			_ = p.persistState(ctx, host, st)
			return FulfillmentResult{}, fmt.Errorf("订单 %s 已超时过期", oid)
		}
		paidAt := now
		ord.Status = StatusPaid
		ord.PaidAt = &paidAt
		if strings.TrimSpace(providerTxID) != "" {
			ord.ProviderTxID = strings.TrimSpace(providerTxID)
		} else if ord.ProviderTxID == "" {
			ord.ProviderTxID = "tx-" + oid
		}
		ord.CallbackCount++
		p.state.Orders[idx] = ord
		p.state.UpdatedAt = now
		paidSnapshot := cloneCommerceState(p.state)
		p.mu.Unlock()
		if err := p.persistState(ctx, host, paidSnapshot); err != nil {
			return FulfillmentResult{}, err
		}

	case StatusPaid, StatusFulfilled:
		ord.CallbackCount++
		if ord.ProviderTxID == "" && strings.TrimSpace(providerTxID) != "" {
			ord.ProviderTxID = strings.TrimSpace(providerTxID)
		}
		p.state.Orders[idx] = ord
		p.state.UpdatedAt = now
		p.mu.Unlock()
	}

	// Step 2: Idempotent wallet credit via HostClient.AdjustWallet with key "order:" + orderID.
	if host == nil {
		return FulfillmentResult{}, errors.New("commerce-pay: host client unavailable for wallet fulfillment")
	}

	adjRes, err := host.AdjustWallet(ctx, sidecar.WalletAdjustRequest{
		IdempotencyKey: "order:" + ord.ID,
		UserID:         ord.UserID,
		DeltaMicros:    ord.WalletCreditMicros,
		Reason: fmt.Sprintf("commerce-pay %s order %s (%s)",
			ord.Channel, ord.ID, FormatMoneyMicros(ord.PayAmountMicros, ord.Currency)),
	})
	if err != nil {
		return FulfillmentResult{}, fmt.Errorf("钱包入账失败: %w", err)
	}

	// Step 3: Transition paid -> fulfilled (or confirm already fulfilled) and persist to KV.
	p.mu.Lock()
	idx = findOrderIndex(p.state.Orders, oid)
	if idx < 0 {
		p.mu.Unlock()
		return FulfillmentResult{}, fmt.Errorf("订单 %s 在入账后丢失", oid)
	}
	ord = p.state.Orders[idx]
	alreadyFulfilled := ord.Status == StatusFulfilled
	ord.Status = StatusFulfilled
	if ord.FulfilledAt == nil {
		ft := now
		ord.FulfilledAt = &ft
	}
	ord.LedgerID = adjRes.LedgerID
	p.state.Orders[idx] = ord
	p.state.SelectedOrderID = ord.ID
	p.state.UpdatedAt = now
	finalSnapshot := cloneCommerceState(p.state)
	p.mu.Unlock()

	if err := p.persistState(ctx, host, finalSnapshot); err != nil {
		return FulfillmentResult{}, err
	}

	replayed := adjRes.Replayed || alreadyFulfilled
	_ = host.Log(ctx, "info", fmt.Sprintf("fulfilled order=%s ledger=%s replayed=%v callbacks=%d balance_micros=%d",
		ord.ID, adjRes.LedgerID, replayed, ord.CallbackCount, adjRes.NewBalanceMicros))

	return FulfillmentResult{
		Order:            ord,
		LedgerID:         adjRes.LedgerID,
		NewBalanceMicros: adjRes.NewBalanceMicros,
		Replayed:         replayed,
	}, nil
}

// RefundOrder refunds a paid or fulfilled order, reversing wallet credit idempotently when fulfilled.
func (p *CommercePayPlugin) RefundOrder(ctx context.Context, host *sidecar.HostClient, orderID string) (PaymentOrder, bool, error) {
	oid := strings.TrimSpace(orderID)
	if oid == "" {
		return PaymentOrder{}, false, errors.New("订单号不能为空")
	}

	p.mu.RLock()
	idx := findOrderIndex(p.state.Orders, oid)
	if idx < 0 {
		p.mu.RUnlock()
		return PaymentOrder{}, false, fmt.Errorf("未找到订单 %s", oid)
	}
	ord := p.state.Orders[idx]
	p.mu.RUnlock()

	switch ord.Status {
	case StatusRefunded:
		return ord, true, nil
	case StatusPending, StatusExpired:
		return PaymentOrder{}, false, fmt.Errorf("订单 %s 当前状态为 %s，无需退款", oid, ord.Status)
	}

	var refundLedgerID string
	replayed := false
	if ord.Status == StatusFulfilled {
		if host == nil {
			return PaymentOrder{}, false, errors.New("commerce-pay: host client unavailable for refund")
		}
		adjRes, err := host.AdjustWallet(ctx, sidecar.WalletAdjustRequest{
			IdempotencyKey: "refund:" + ord.ID,
			UserID:         ord.UserID,
			DeltaMicros:    -ord.WalletCreditMicros,
			Reason:         fmt.Sprintf("commerce-pay refund order %s", ord.ID),
		})
		if err != nil {
			return PaymentOrder{}, false, fmt.Errorf("钱包冲正退款失败: %w", err)
		}
		refundLedgerID = adjRes.LedgerID
		replayed = adjRes.Replayed
	}

	now := p.nowFn()
	p.mu.Lock()
	idx = findOrderIndex(p.state.Orders, oid)
	if idx < 0 {
		p.mu.Unlock()
		return PaymentOrder{}, false, fmt.Errorf("未找到订单 %s", oid)
	}
	ord = p.state.Orders[idx]
	ord.Status = StatusRefunded
	rt := now
	ord.RefundedAt = &rt
	if refundLedgerID != "" {
		ord.RefundLedgerID = refundLedgerID
	}
	p.state.Orders[idx] = ord
	p.state.UpdatedAt = now
	st := cloneCommerceState(p.state)
	p.mu.Unlock()

	if err := p.persistState(ctx, host, st); err != nil {
		return PaymentOrder{}, false, err
	}
	if host != nil {
		_ = host.Log(ctx, "info", fmt.Sprintf("refunded order=%s refund_ledger=%s", ord.ID, ord.RefundLedgerID))
	}
	return ord, replayed, nil
}

// ExpirePendingOrders transitions all overdue pending orders to StatusExpired.
func (p *CommercePayPlugin) ExpirePendingOrders(ctx context.Context, host *sidecar.HostClient) (int, error) {
	now := p.nowFn()
	expired := 0
	p.mu.Lock()
	for i := range p.state.Orders {
		if p.state.Orders[i].Status == StatusPending && !p.state.Orders[i].ExpiresAt.IsZero() && now.After(p.state.Orders[i].ExpiresAt) {
			p.state.Orders[i].Status = StatusExpired
			expired++
		}
	}
	if expired > 0 {
		p.state.UpdatedAt = now
	}
	st := cloneCommerceState(p.state)
	p.mu.Unlock()

	if expired > 0 {
		if err := p.persistState(ctx, host, st); err != nil {
			return 0, err
		}
	}
	return expired, nil
}

// --- sidecar.UIHandler Implementation ---

// RenderView renders billing.checkout.methods, billing.overview.cards, or /ext/mytoken-commerce-pay/orders.
func (p *CommercePayPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch {
	case req.SlotID == sdui.SlotBillingCheckoutMethods || req.ViewID == "slot:"+string(sdui.SlotBillingCheckoutMethods):
		root := p.buildCheckoutMethodsSlot(req.ContextID)
		return sdui.Response(&root), nil

	case req.SlotID == sdui.SlotBillingOverviewCards || req.ViewID == "slot:"+string(sdui.SlotBillingOverviewCards):
		root := p.buildOverviewCardsSlot()
		return sdui.Response(&root), nil

	default:
		root := p.buildOrdersPage()
		return sdui.Response(&root), nil
	}
}

// HandleEvent processes checkout creation, QR modal callback simulation, manual fulfill/refund,
// order selection, and hub exchange-rate editing.
func (p *CommercePayPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	action := strings.TrimSpace(ev.ActionID)
	isCheckoutSlot := strings.Contains(ev.ViewID, string(sdui.SlotBillingCheckoutMethods))
	isOverviewSlot := strings.Contains(ev.ViewID, string(sdui.SlotBillingOverviewCards))

	renderCurrent := func() *sdui.UINode {
		var root sdui.UINode
		switch {
		case isCheckoutSlot:
			root = p.buildCheckoutMethodsSlot(ev.ContextID)
		case isOverviewSlot:
			root = p.buildOverviewCardsSlot()
		default:
			root = p.buildOrdersPage()
		}
		return &root
	}

	switch action {
	case "select_checkout_channel":
		ch := extractChannelFromForm(ev.FormValues)
		p.mu.Lock()
		if ch != "" {
			p.state.SelectedChannel = ch
			p.state.SelectedCurrency = findChannelSpec(ch).DefaultCurrency
		}
		if cur := normalizeCurrency(asString(ev.FormValues["currency"])); cur != "" {
			p.state.SelectedCurrency = cur
		}
		if amt := strings.TrimSpace(asString(ev.FormValues["amount"])); amt != "" {
			p.state.DraftAmount = amt
		}
		st := cloneCommerceState(p.state)
		p.mu.Unlock()
		_ = p.persistState(ctx, host, st)
		return sdui.Response(renderCurrent()).WithToast("已切换支付渠道："+findChannelSpec(st.SelectedChannel).LabelZh, sdui.ToneNeutral), nil

	case "create_checkout_order":
		stSnap := p.snapshotState()
		ch := firstNonEmpty(extractChannelFromForm(ev.FormValues), stSnap.SelectedChannel)
		cur := firstNonEmpty(normalizeCurrency(asString(ev.FormValues["currency"])), stSnap.SelectedCurrency)
		amt := firstNonEmpty(strings.TrimSpace(asString(ev.FormValues["amount"])), stSnap.DraftAmount)
		uid := firstNonEmpty(strings.TrimSpace(asString(ev.FormValues["user_id"])), ev.ContextID, stSnap.DefaultUserID)

		order, err := p.CreateOrder(ctx, host, uid, ch, cur, amt)
		if err != nil {
			return sdui.Response(renderCurrent()).WithToast("创建订单失败: "+err.Error(), sdui.ToneDanger), nil
		}
		msg := fmt.Sprintf("已生成支付二维码 · %s（入账 %s）",
			FormatMoneyMicros(order.PayAmountMicros, order.Currency),
			FormatMoneyMicros(order.WalletCreditMicros, order.WalletCurrency))
		return sdui.Response(renderCurrent()).WithToast(msg, sdui.ToneSuccess), nil

	case "simulate_payment_callback", "manual_fulfill_order":
		stSnap := p.snapshotState()
		orderID := firstNonEmpty(
			strings.TrimSpace(asString(ev.FormValues["order_id"])),
			strings.TrimSpace(asString(ev.FormValues["target_order_id"])),
			strings.TrimSpace(asString(ev.FormValues["selected_row_id"])),
			ev.ContextID,
		)
		if orderID == "" {
			if action == "simulate_payment_callback" {
				orderID = stSnap.ActiveCheckoutOrderID
			} else {
				orderID = firstNonEmpty(stSnap.SelectedOrderID, stSnap.ActiveCheckoutOrderID)
			}
		}
		providerTx := strings.TrimSpace(asString(ev.FormValues["provider_tx_id"]))

		res, err := p.FulfillOrder(ctx, host, orderID, providerTx)
		if err != nil {
			return sdui.Response(renderCurrent()).WithToast("履约失败: "+err.Error(), sdui.ToneDanger), nil
		}
		if res.Replayed {
			return sdui.Response(renderCurrent()).
				WithToast(fmt.Sprintf("重复回调已幂等处理（订单 %s 未重复入账）", res.Order.ID), sdui.ToneNeutral).
				WithRefresh("billing", "wallet"), nil
		}
		return sdui.Response(renderCurrent()).
			WithToast(fmt.Sprintf("订单 %s 支付成功，已入账 %s", res.Order.ID, FormatMoneyMicros(res.Order.WalletCreditMicros, res.Order.WalletCurrency)), sdui.ToneSuccess).
			WithRefresh("billing", "wallet"), nil

	case "manual_refund_order":
		stSnap := p.snapshotState()
		orderID := firstNonEmpty(
			strings.TrimSpace(asString(ev.FormValues["target_order_id"])),
			strings.TrimSpace(asString(ev.FormValues["order_id"])),
			strings.TrimSpace(asString(ev.FormValues["selected_row_id"])),
			stSnap.SelectedOrderID,
		)
		ord, replayed, err := p.RefundOrder(ctx, host, orderID)
		if err != nil {
			return sdui.Response(renderCurrent()).WithToast("退款失败: "+err.Error(), sdui.ToneDanger), nil
		}
		toast := fmt.Sprintf("订单 %s 已退款并冲正钱包", ord.ID)
		if replayed {
			toast = fmt.Sprintf("订单 %s 已处于退款状态", ord.ID)
		}
		return sdui.Response(renderCurrent()).WithToast(toast, sdui.ToneWarning).WithRefresh("billing", "wallet"), nil

	case "close_checkout_modal":
		p.mu.Lock()
		p.state.ActiveCheckoutOrderID = ""
		st := cloneCommerceState(p.state)
		p.mu.Unlock()
		_ = p.persistState(ctx, host, st)
		return sdui.Response(renderCurrent()), nil

	case "select_order":
		selID := firstNonEmpty(
			strings.TrimSpace(asString(ev.FormValues["selected_row_id"])),
			strings.TrimSpace(asString(ev.FormValues["target_order_id"])),
		)
		if selID != "" {
			p.mu.Lock()
			p.state.SelectedOrderID = selID
			st := cloneCommerceState(p.state)
			p.mu.Unlock()
			_ = p.persistState(ctx, host, st)
		}
		return sdui.Response(renderCurrent()), nil

	case "expire_orders":
		n, err := p.ExpirePendingOrders(ctx, host)
		if err != nil {
			return nil, err
		}
		return sdui.Response(renderCurrent()).WithToast(fmt.Sprintf("已清理 %d 笔超时未支付订单", n), sdui.ToneNeutral), nil

	case "save_exchange_rates":
		if err := p.applyExchangeRateForm(ctx, host, ev.FormValues); err != nil {
			return sdui.Response(renderCurrent()).WithToast("保存汇率失败: "+err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(renderCurrent()).WithToast("已更新多币种汇率表并持久化", sdui.ToneSuccess), nil

	case "open_orders_page":
		return sdui.Response(nil).WithNavigate("/ext/" + PluginID + "/orders"), nil

	default:
		return sdui.Response(renderCurrent()).WithToast("未知操作: "+action, sdui.ToneWarning), nil
	}
}

func (p *CommercePayPlugin) applyExchangeRateForm(ctx context.Context, host *sidecar.HostClient, vals map[string]any) error {
	if vals == nil {
		return errors.New("缺少汇率表单参数")
	}

	p.mu.Lock()
	nextRates := cloneExchangeRates(p.state.Rates)

	if base := resolveBaseCurrency(vals); base == "USD" || base == "CNY" {
		if base != nextRates.BaseCurrency {
			// Reset base defaults when switching hub base currency unless explicit rates are provided below.
			nextRates = DefaultExchangeRates(base)
		}
		nextRates.BaseCurrency = base
	}

	for k, v := range vals {
		if !strings.HasPrefix(k, "rate_") {
			continue
		}
		cur := normalizeCurrency(strings.TrimPrefix(k, "rate_"))
		if cur == "" {
			continue
		}
		rawStr := strings.TrimSpace(fmt.Sprint(v))
		if rawStr == "" {
			// Allow clearing a rate explicitly (e.g. removing an optional currency).
			if cur != nextRates.BaseCurrency {
				delete(nextRates.Rates, cur)
			}
			continue
		}
		f, err := strconv.ParseFloat(rawStr, 64)
		if err != nil || f <= 0 {
			p.mu.Unlock()
			return fmt.Errorf("币种 %s 的汇率无效: %q", cur, rawStr)
		}
		nextRates.Rates[cur] = f
	}

	if customCur := normalizeCurrency(asString(vals["custom_currency"])); customCur != "" {
		rawCustom := strings.TrimSpace(fmt.Sprint(vals["custom_rate"]))
		f, err := strconv.ParseFloat(rawCustom, 64)
		if err != nil || f <= 0 {
			p.mu.Unlock()
			return fmt.Errorf("自定义币种 %s 的汇率无效", customCur)
		}
		nextRates.Rates[customCur] = f
	}

	nextRates.Rates[nextRates.BaseCurrency] = 1.0
	p.state.Rates = nextRates
	p.state.UpdatedAt = p.nowFn()
	st := cloneCommerceState(p.state)
	p.mu.Unlock()

	return p.persistState(ctx, host, st)
}

// --- Pure Meso SDUI View Builders ---

func (p *CommercePayPlugin) buildCheckoutMethodsSlot(contextUserID string) sdui.UINode {
	st := p.snapshotState()
	chLabels, chIdx := channelSegmentedOptions(st.SelectedChannel)
	activeChannel := findChannelSpec(st.SelectedChannel)

	previewText := "汇率未配置"
	if amtMicros, err := ParseAmountToMicros(st.DraftAmount, st.SelectedCurrency); err == nil {
		if creditMicros, convErr := ConvertAmountMicros(amtMicros, st.SelectedCurrency, WalletLedgerCurrency, st.Rates); convErr == nil {
			previewText = fmt.Sprintf("%s → 钱包入账 %s",
				FormatMoneyMicros(amtMicros, st.SelectedCurrency),
				FormatMoneyMicros(creditMicros, WalletLedgerCurrency))
		} else {
			previewText = convErr.Error()
		}
	}

	children := []sdui.UINode{
		sdui.Row(
			sdui.Segmented("channel", chLabels, activeChannel.LabelZh).
				WithProp("value", chIdx).
				WithAction("select_checkout_channel").
				WithID("pay-channel-segmented"),
			sdui.Spacer(0),
			sdui.StatusPill(activeChannel.Subtitle, sdui.ToneAccent).WithID("pay-channel-hint-pill"),
		).WithProp("wrap", true),
		sdui.Row(
			sdui.Select("currency", supportedCurrencies, st.SelectedCurrency).
				WithProp("value", st.SelectedCurrency).
				WithProp("label", "支付币种").
				WithID("pay-currency-select"),
			sdui.Input("amount", "输入充值金额，例如 100", st.DraftAmount).
				WithProp("label", "充值金额").
				WithProp("width", 180).
				WithID("pay-amount-input"),
			sdui.Button("生成支付二维码", "create_checkout_order", sdui.ToneAccent).
				WithID("pay-create-order-btn"),
		).WithProp("wrap", true),
		sdui.KeyValueRow("实时换算预估", previewText).WithID("pay-conversion-preview"),
	}

	if contextUserID != "" {
		children = append(children, sdui.KeyValueRow("入账账户", contextUserID))
	}

	if modal := p.buildActiveCheckoutModal(st); modal != nil {
		children = append(children, sdui.Divider(), *modal)
	}

	return sdui.MesoCard("商业化多币种收银台", children...).
		WithID("pay-checkout-methods-card").
		WithProp("subtitle", "支持支付宝、微信支付、Stripe 与 EPUSDT 加密支付，原生二维码扫码并自动幂等入账").
		WithProp("badge", st.Rates.BaseCurrency+" Hub").
		WithTone(sdui.ToneAccent)
}

func (p *CommercePayPlugin) buildActiveCheckoutModal(st CommerceState) *sdui.UINode {
	if st.ActiveCheckoutOrderID == "" {
		return nil
	}
	idx := findOrderIndex(st.Orders, st.ActiveCheckoutOrderID)
	if idx < 0 {
		return nil
	}
	order := st.Orders[idx]
	chSpec := findChannelSpec(order.Channel)
	qrCaption := fmt.Sprintf("%s · %s · %s", chSpec.LabelZh, FormatMoneyMicros(order.PayAmountMicros, order.Currency), order.ID)

	statusLabel, statusTone := orderStatusBadge(order.Status)

	actions := []sdui.UINode{
		sdui.Button("关闭收银弹窗", "close_checkout_modal", sdui.ToneNeutral).WithID("pay-close-modal-btn"),
	}
	if order.Status == StatusPending || order.Status == StatusPaid || order.Status == StatusFulfilled {
		actions = append(actions,
			sdui.Button("确认到账并入账", "simulate_payment_callback", sdui.ToneAccent).WithID("pay-simulate-callback-btn"),
		)
	}

	modal := sdui.UINode{
		ID:      "pay-checkout-modal",
		Kind:    sdui.NodeModal,
		BindKey: "checkout_modal_" + order.ID,
		Props: map[string]any{
			"title": fmt.Sprintf("扫码完成支付 · %s", chSpec.LabelZh),
			"open":  true,
		},
		Children: []sdui.UINode{
			sdui.Row(
				sdui.QRCode(order.QRCodePayload, qrCaption).
					WithID("pay-checkout-qrcode").
					WithProp("value", order.QRCodePayload).
					WithProp("data", order.QRCodePayload).
					WithProp("label", qrCaption).
					WithProp("size", 168),
				sdui.Column(
					sdui.Row(
						sdui.Badge(chSpec.LabelZh, sdui.ToneAccent),
						sdui.StatusPill(statusLabel, statusTone).WithID("pay-modal-status-pill"),
					),
					sdui.KeyValueRow("订单编号", order.ID),
					sdui.KeyValueRow("入账用户", order.UserID),
					sdui.KeyValueRow("应付金额", FormatMoneyMicros(order.PayAmountMicros, order.Currency)),
					sdui.KeyValueRow("钱包入账 (USD)", FormatMoneyMicros(order.WalletCreditMicros, order.WalletCurrency)),
					sdui.KeyValueRow("幂等凭证", "order:"+order.ID),
				).WithProp("grow", true),
			).WithProp("gap", 14),
			sdui.Row(actions...).WithID("pay-modal-actions"),
		},
	}
	return &modal
}

func (p *CommercePayPlugin) buildOverviewCardsSlot() sdui.UINode {
	st := p.snapshotState()
	summary := computeRevenueSummary(st.Orders)

	currencyLine := formatPerCurrencyTotals(summary.ByCurrencyMicros)
	if currencyLine == "" {
		currencyLine = "暂无已入账多币种实收"
	}

	return sdui.MesoCard("多币种商业营收概览",
		sdui.Grid(3,
			sdui.KpiMetric("累计钱包入账", FormatMoneyMicros(summary.FulfilledWalletMicros, WalletLedgerCurrency), "USD Hub 净入账", sdui.ToneSuccess).
				WithID("pay-kpi-revenue-usd"),
			sdui.KpiMetric("已履约 / 待支付", fmt.Sprintf("%d / %d", summary.FulfilledCount, summary.PendingCount), fmt.Sprintf("总订单 %d · 已退款 %d", len(st.Orders), summary.RefundedCount), sdui.ToneAccent).
				WithID("pay-kpi-order-counts"),
			sdui.KpiMetric("结算基准币种", st.Rates.BaseCurrency, fmt.Sprintf("已配置 %d 种汇率", len(st.Rates.Rates)), sdui.ToneNeutral).
				WithID("pay-kpi-base-currency"),
		).WithID("pay-overview-kpi-grid"),
		sdui.KeyValueRow("各币种实收汇总", currencyLine).WithID("pay-overview-currency-breakdown"),
		sdui.Row(
			sdui.StatusPill(fmt.Sprintf("支付宝 %d", summary.ByChannelCount[ChannelAlipay]), sdui.ToneNeutral),
			sdui.StatusPill(fmt.Sprintf("微信 %d", summary.ByChannelCount[ChannelWeChat]), sdui.ToneNeutral),
			sdui.StatusPill(fmt.Sprintf("Stripe %d", summary.ByChannelCount[ChannelStripe]), sdui.ToneNeutral),
			sdui.StatusPill(fmt.Sprintf("EPUSDT %d", summary.ByChannelCount[ChannelEPUSDT]), sdui.ToneNeutral),
			sdui.Spacer(0),
			sdui.Button("管理订单与汇率", "open_orders_page", sdui.ToneNeutral).WithID("pay-open-orders-btn"),
		).WithProp("wrap", true),
	).WithID("pay-overview-card").WithProp("badge", "Commerce Pay")
}

func (p *CommercePayPlugin) buildOrdersPage() sdui.UINode {
	st := p.snapshotState()

	overviewCard := p.buildOverviewCardsSlot()
	checkoutCard := p.buildCheckoutMethodsSlot(st.DefaultUserID)

	// Orders DataTable
	orderCols := []sdui.TableColumnSpec{
		{ID: "id", TitleZh: "订单号", TitleEn: "Order ID", Width: 155, Renderer: "text"},
		{ID: "user_id", TitleZh: "用户", TitleEn: "User", Width: 110, Renderer: "text"},
		{ID: "channel", TitleZh: "渠道", TitleEn: "Channel", Width: 105, Renderer: "text"},
		{ID: "pay_amount", TitleZh: "支付金额", TitleEn: "Pay Amount", Width: 135, Renderer: "text"},
		{ID: "wallet_credit", TitleZh: "钱包入账", TitleEn: "Wallet Credit", Width: 125, Renderer: "text"},
		{ID: "status", TitleZh: "状态", TitleEn: "Status", Width: 95, Renderer: "text"},
		{ID: "ledger_id", TitleZh: "账本凭证", TitleEn: "Ledger", Width: 145, Renderer: "text"},
	}
	orderRows := make([]map[string]any, 0, len(st.Orders))
	for _, ord := range st.Orders {
		statusLbl, _ := orderStatusBadge(ord.Status)
		orderRows = append(orderRows, map[string]any{
			"id":            ord.ID,
			"user_id":       ord.UserID,
			"channel":       findChannelSpec(ord.Channel).LabelZh,
			"pay_amount":    FormatMoneyMicros(ord.PayAmountMicros, ord.Currency),
			"wallet_credit": FormatMoneyMicros(ord.WalletCreditMicros, ord.WalletCurrency),
			"status":        statusLbl,
			"ledger_id":     firstNonEmpty(ord.LedgerID, "—"),
		})
	}

	ordersTableCard := sdui.MesoCard("订单记录与手工履约",
		sdui.DataTable(orderCols, orderRows).
			WithAction("select_order").
			WithID("pay-orders-table"),
		sdui.Divider(),
		sdui.Row(
			sdui.Input("target_order_id", "输入或点击订单行选择订单号", st.SelectedOrderID).
				WithProp("label", "目标订单号").
				WithProp("width", 220).
				WithID("pay-target-order-input"),
			sdui.Button("手动履约入账", "manual_fulfill_order", sdui.ToneAccent).WithID("pay-manual-fulfill-btn"),
			sdui.Button("退款并冲正钱包", "manual_refund_order", sdui.ToneDanger).WithID("pay-manual-refund-btn"),
			sdui.Button("清理过期订单", "expire_orders", sdui.ToneNeutral).WithID("pay-expire-orders-btn"),
		).WithID("pay-manual-controls-row").WithProp("wrap", true),
	).WithID("pay-orders-card").WithProp("badge", fmt.Sprintf("%d 笔", len(st.Orders)))

	// Exchange-Rate Editor Card
	baseOpts := []string{"USD", "CNY"}
	baseIdx := 0
	if st.Rates.BaseCurrency == "CNY" {
		baseIdx = 1
	}

	rateInputs := make([]sdui.UINode, 0, len(supportedCurrencies))
	for _, cur := range supportedCurrencies {
		valStr := ""
		if r, ok := st.Rates.Rates[cur]; ok && r > 0 {
			valStr = strconv.FormatFloat(r, 'f', -1, 64)
		}
		label := fmt.Sprintf("1 %s → %s (%d位小数)", st.Rates.BaseCurrency, cur, CurrencyMinorDecimals(cur))
		rateInputs = append(rateInputs,
			sdui.Input("rate_"+cur, "例如 7.20", valStr).
				WithProp("label", label).
				WithProp("width", 160).
				WithID("pay-rate-input-"+cur),
		)
	}

	ratesCard := sdui.MesoCard("多币种基准汇率表编辑",
		sdui.SettingRow("基准结算币种 (Hub Base)", "支持 USD 或 CNY 作为交叉换算枢纽；JPY/KRW 自动按 0 位小数舍入",
			sdui.Segmented("base_currency", baseOpts, st.Rates.BaseCurrency).
				WithProp("value", baseIdx).
				WithID("pay-base-currency-seg"),
		),
		sdui.Divider(),
		sdui.Grid(3, rateInputs...).WithID("pay-rates-grid"),
		sdui.Row(
			sdui.Input("custom_currency", "新增币种代码，如 GBP", "").
				WithProp("label", "扩展币种").
				WithProp("width", 150).
				WithID("pay-custom-currency-input"),
			sdui.Input("custom_rate", "对基准币种汇率", "").
				WithProp("label", "扩展汇率").
				WithProp("width", 150).
				WithID("pay-custom-rate-input"),
			sdui.Spacer(0),
			sdui.Button("保存汇率表", "save_exchange_rates", sdui.ToneAccent).WithID("pay-save-rates-btn"),
		).WithProp("wrap", true),
	).WithID("pay-rates-card").WithProp("badge", "Base: "+st.Rates.BaseCurrency)

	return sdui.Column(
		overviewCard,
		checkoutCard,
		ordersTableCard,
		ratesCard,
	).WithID("pay-orders-page-root").WithProp("gap", 12)
}

// --- Revenue Aggregation & Helpers ---

type revenueSummary struct {
	FulfilledWalletMicros int64
	FulfilledCount        int
	PendingCount          int
	RefundedCount         int
	ExpiredCount          int
	ByCurrencyMicros      map[string]int64
	ByChannelCount        map[string]int
}

func computeRevenueSummary(orders []PaymentOrder) revenueSummary {
	sum := revenueSummary{
		ByCurrencyMicros: make(map[string]int64),
		ByChannelCount:   make(map[string]int),
	}
	for _, ord := range orders {
		switch ord.Status {
		case StatusFulfilled:
			sum.FulfilledCount++
			sum.FulfilledWalletMicros += ord.WalletCreditMicros
			sum.ByCurrencyMicros[ord.Currency] += ord.PayAmountMicros
			sum.ByChannelCount[ord.Channel]++
		case StatusPending, StatusPaid:
			sum.PendingCount++
		case StatusRefunded:
			sum.RefundedCount++
		case StatusExpired:
			sum.ExpiredCount++
		}
	}
	return sum
}

func formatPerCurrencyTotals(byCur map[string]int64) string {
	if len(byCur) == 0 {
		return ""
	}
	keys := make([]string, 0, len(byCur))
	for k := range byCur {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, FormatMoneyMicros(byCur[k], k))
	}
	return strings.Join(parts, " · ")
}

func buildChannelQRPayload(channel, orderID string, payMicros int64, currency string) string {
	digest := sha256.Sum256([]byte(channel + "|" + orderID + "|" + strconv.FormatInt(payMicros, 10) + "|" + currency))
	token := hex.EncodeToString(digest[:8])
	amountFormatted := formatPlainDecimal(payMicros, currency)
	switch channel {
	case ChannelAlipay:
		return fmt.Sprintf("https://qr.alipay.com/bax%s?order=%s&amount=%s&currency=%s", token, orderID, amountFormatted, currency)
	case ChannelWeChat:
		return fmt.Sprintf("weixin://wxpay/bizpayurl?pr=%s&order=%s&amount=%s&currency=%s", token, orderID, amountFormatted, currency)
	case ChannelStripe:
		return fmt.Sprintf("https://checkout.stripe.com/c/pay/cs_%s?order=%s&amount=%s&currency=%s", token, orderID, amountFormatted, strings.ToLower(currency))
	case ChannelEPUSDT:
		return fmt.Sprintf("epusdt://pay?token=%s&order=%s&amount=%s&asset=%s", token, orderID, amountFormatted, currency)
	default:
		return fmt.Sprintf("mytoken://pay/%s?amount=%s&currency=%s", orderID, amountFormatted, currency)
	}
}

func formatPlainDecimal(micros int64, currency string) string {
	dec := CurrencyMinorDecimals(currency)
	rounded := RoundToMinorUnitMicros(micros, currency)
	if dec == 0 {
		return strconv.FormatInt(rounded/MicrosPerMajorUnit, 10)
	}
	cents := rounded / 10_000
	return fmt.Sprintf("%d.%02d", cents/100, cents%100)
}

func orderStatusBadge(st OrderStatus) (string, sdui.Tone) {
	switch st {
	case StatusPending:
		return "待支付", sdui.ToneWarning
	case StatusPaid:
		return "已支付待入账", sdui.ToneAccent
	case StatusFulfilled:
		return "已入账", sdui.ToneSuccess
	case StatusExpired:
		return "已过期", sdui.ToneNeutral
	case StatusRefunded:
		return "已退款", sdui.ToneDanger
	default:
		return string(st), sdui.ToneNeutral
	}
}

func findChannelSpec(ch string) ChannelSpec {
	resolved := resolveChannel(ch)
	for _, spec := range supportedChannels {
		if spec.ID == resolved {
			return spec
		}
	}
	return supportedChannels[0]
}

func channelSegmentedOptions(selectedID string) ([]string, int) {
	labels := make([]string, len(supportedChannels))
	idx := 0
	for i, c := range supportedChannels {
		labels[i] = c.LabelZh
		if c.ID == selectedID {
			idx = i
		}
	}
	return labels, idx
}

func resolveChannel(raw any) string {
	switch v := raw.(type) {
	case int:
		if v >= 0 && v < len(supportedChannels) {
			return supportedChannels[v].ID
		}
	case int64:
		iv := int(v)
		if iv >= 0 && iv < len(supportedChannels) {
			return supportedChannels[iv].ID
		}
	case float64:
		iv := int(v)
		if iv >= 0 && iv < len(supportedChannels) {
			return supportedChannels[iv].ID
		}
	case string:
		norm := strings.ToLower(strings.TrimSpace(v))
		switch norm {
		case ChannelAlipay, "支付宝":
			return ChannelAlipay
		case ChannelWeChat, "wechat_pay", "wechatpay", "wxpay", "微信", "微信支付":
			return ChannelWeChat
		case ChannelStripe:
			return ChannelStripe
		case ChannelEPUSDT, "epusdt crypto", "usdt", "crypto":
			return ChannelEPUSDT
		}
	}
	return ""
}

func extractChannelFromForm(vals map[string]any) string {
	if vals == nil {
		return ""
	}
	for _, key := range []string{"channel_label", "channel", "payment_channel"} {
		if ch := resolveChannel(vals[key]); ch != "" {
			return ch
		}
	}
	return ""
}

func resolveBaseCurrency(vals map[string]any) string {
	if vals == nil {
		return ""
	}
	for _, key := range []string{"base_currency_label", "base_currency"} {
		v, ok := vals[key]
		if !ok || v == nil {
			continue
		}
		switch tv := v.(type) {
		case int:
			if tv == 0 {
				return "USD"
			}
			if tv == 1 {
				return "CNY"
			}
		case float64:
			if int(tv) == 0 {
				return "USD"
			}
			if int(tv) == 1 {
				return "CNY"
			}
		case string:
			c := normalizeCurrency(tv)
			if c == "USD" || c == "CNY" {
				return c
			}
		}
	}
	return ""
}

func findOrderIndex(orders []PaymentOrder, orderID string) int {
	for i := range orders {
		if orders[i].ID == orderID {
			return i
		}
	}
	return -1
}

// --- KV Hydration & State Cloning ---

func (p *CommercePayPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	p.mu.RLock()
	already := p.loaded
	p.mu.RUnlock()
	if !already {
		p.hydrateFromKV(ctx, host)
	}
}

func (p *CommercePayPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	if raw, _, found, err := host.KVGet(ctx, kvCollectionCommerce, kvKeyState); err == nil && found && len(raw) > 0 {
		var saved CommerceState
		if err := json.Unmarshal(raw, &saved); err == nil {
			p.mu.Lock()
			if normalizeCurrency(saved.Rates.BaseCurrency) == "" {
				saved.Rates = DefaultExchangeRates(p.state.Rates.BaseCurrency)
			}
			if saved.Rates.Rates == nil {
				saved.Rates.Rates = DefaultExchangeRates(saved.Rates.BaseCurrency).Rates
			}
			if resolveChannel(saved.SelectedChannel) == "" {
				saved.SelectedChannel = ChannelAlipay
			}
			if normalizeCurrency(saved.SelectedCurrency) == "" {
				saved.SelectedCurrency = "CNY"
			}
			if saved.DefaultUserID == "" {
				saved.DefaultUserID = p.state.DefaultUserID
			}
			if saved.OrderTTLMinutes <= 0 {
				saved.OrderTTLMinutes = p.state.OrderTTLMinutes
			}
			p.state = saved
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.loaded = true
	p.mu.Unlock()
}

func (p *CommercePayPlugin) persistState(ctx context.Context, host *sidecar.HostClient, st CommerceState) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionCommerce, kvKeyState, b, nil, 0)
	return err
}

func (p *CommercePayPlugin) snapshotState() CommerceState {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return cloneCommerceState(p.state)
}

func cloneCommerceState(st CommerceState) CommerceState {
	cp := st
	cp.Rates = cloneExchangeRates(st.Rates)
	cp.Orders = make([]PaymentOrder, len(st.Orders))
	for i, ord := range st.Orders {
		co := ord
		if ord.PaidAt != nil {
			t := *ord.PaidAt
			co.PaidAt = &t
		}
		if ord.FulfilledAt != nil {
			t := *ord.FulfilledAt
			co.FulfilledAt = &t
		}
		if ord.RefundedAt != nil {
			t := *ord.RefundedAt
			co.RefundedAt = &t
		}
		cp.Orders[i] = co
	}
	return cp
}

func cloneExchangeRates(t ExchangeRateTable) ExchangeRateTable {
	cp := ExchangeRateTable{
		BaseCurrency: normalizeCurrency(t.BaseCurrency),
		Rates:        make(map[string]float64, len(t.Rates)),
	}
	for k, v := range t.Rates {
		cp.Rates[normalizeCurrency(k)] = v
	}
	return cp
}

func normalizeCurrency(c string) string {
	return strings.ToUpper(strings.TrimSpace(c))
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asInt(v any) (int, bool) {
	switch tv := v.(type) {
	case int:
		return tv, true
	case int64:
		return int(tv), true
	case float64:
		return int(tv), true
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(tv)); err == nil {
			return n, true
		}
	}
	return 0, false
}

func asFloat64(v any) (float64, bool) {
	switch tv := v.(type) {
	case float64:
		return tv, true
	case float32:
		return float64(tv), true
	case int:
		return float64(tv), true
	case int64:
		return float64(tv), true
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(tv), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
