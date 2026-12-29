package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestJSONValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var m struct {
		ID          string   `json:"id"`
		Runtime     string   `json:"runtime"`
		Entrypoint  string   `json:"entrypoint"`
		Permissions []string `json:"permissions"`
		Pages       []struct {
			ID      string `json:"id"`
			Route   string `json:"route"`
			TitleZh string `json:"title_zh"`
		} `json:"pages"`
		Slots []struct {
			SlotID string `json:"slot_id"`
		} `json:"slots"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if m.ID != PluginID || m.Runtime != "sidecar" || m.Entrypoint == "" {
		t.Fatalf("unexpected manifest identity: %+v", m)
	}
	if len(m.Pages) != 1 || m.Pages[0].Route != "orders" || m.Pages[0].TitleZh != "订单与收银台" {
		t.Fatalf("unexpected page declaration: %+v", m.Pages)
	}
	slotSet := map[string]bool{}
	for _, s := range m.Slots {
		slotSet[s.SlotID] = true
	}
	if !slotSet[string(sdui.SlotBillingCheckoutMethods)] || !slotSet[string(sdui.SlotBillingOverviewCards)] {
		t.Fatalf("expected billing.checkout.methods and billing.overview.cards slots, got %+v", m.Slots)
	}
	permSet := map[string]bool{}
	for _, p := range m.Permissions {
		permSet[p] = true
	}
	for _, reqPerm := range []string{"kv.storage", "wallet.adjust", "ui.slot", "task.cron"} {
		if !permSet[reqPerm] {
			t.Fatalf("manifest missing required permission %q", reqPerm)
		}
	}
}

func TestConvertAmountMicrosRoundingAndMissingRate(t *testing.T) {
	usdHub := ExchangeRateTable{
		BaseCurrency: "USD",
		Rates: map[string]float64{
			"USD": 1.0,
			"CNY": 7.20,
			"EUR": 0.92,
			"JPY": 155.34,
			"KRW": 1380.6,
		},
	}

	// 1. 100.00 CNY -> USD: 100 / 7.20 = 13.8888... -> $13.89 (2 decimals).
	gotUSD, err := ConvertAmountMicros(100_000_000, "CNY", "USD", usdHub)
	if err != nil {
		t.Fatalf("CNY -> USD unexpected error: %v", err)
	}
	if gotUSD != 13_890_000 {
		t.Fatalf("expected 13_890_000 USD micros ($13.89), got %d", gotUSD)
	}

	// 2. $10.00 USD -> EUR: 10 * 0.92 = 9.20 EUR (2 decimals).
	gotEUR, err := ConvertAmountMicros(10_000_000, "USD", "EUR", usdHub)
	if err != nil {
		t.Fatalf("USD -> EUR unexpected error: %v", err)
	}
	if gotEUR != 9_200_000 {
		t.Fatalf("expected 9_200_000 EUR micros (€9.20), got %d", gotEUR)
	}

	// 3. $10.00 USD -> JPY (0 decimals): 1553.4 -> 1553 JPY = 1_553_000_000 micros.
	gotJPYDown, err := ConvertAmountMicros(10_000_000, "USD", "JPY", usdHub)
	if err != nil {
		t.Fatalf("USD -> JPY unexpected error: %v", err)
	}
	if gotJPYDown != 1_553_000_000 {
		t.Fatalf("expected 1_553_000_000 JPY micros (¥1553), got %d", gotJPYDown)
	}

	// 4. Half-away-from-zero for 0-decimal JPY: 10 * 155.35 = 1553.5 -> 1554 JPY.
	usdHubHalf := cloneExchangeRates(usdHub)
	usdHubHalf.Rates["JPY"] = 155.35
	gotJPYUp, err := ConvertAmountMicros(10_000_000, "USD", "JPY", usdHubHalf)
	if err != nil {
		t.Fatalf("USD -> JPY half-up unexpected error: %v", err)
	}
	if gotJPYUp != 1_554_000_000 {
		t.Fatalf("expected 1_554_000_000 JPY micros (¥1554), got %d", gotJPYUp)
	}

	// 5. $1.00 USD -> KRW (0 decimals): 1380.6 -> 1381 KRW = 1_381_000_000 micros.
	gotKRW, err := ConvertAmountMicros(1_000_000, "USD", "KRW", usdHub)
	if err != nil {
		t.Fatalf("USD -> KRW unexpected error: %v", err)
	}
	if gotKRW != 1_381_000_000 {
		t.Fatalf("expected 1_381_000_000 KRW micros (₩1381), got %d", gotKRW)
	}

	// 6. CNY hub base cross-currency conversion: 1550 JPY -> USD via CNY hub.
	cnyHub := ExchangeRateTable{
		BaseCurrency: "CNY",
		Rates: map[string]float64{
			"CNY": 1.0,
			"USD": 0.14,
			"JPY": 21.7,
		},
	}
	// 1550 * (0.14 / 21.7) = 10.00 USD exactly.
	gotViaCNY, err := ConvertAmountMicros(1_550_000_000, "JPY", "USD", cnyHub)
	if err != nil {
		t.Fatalf("JPY -> USD via CNY hub failed: %v", err)
	}
	if gotViaCNY != 10_000_000 {
		t.Fatalf("expected 10_000_000 USD micros ($10.00), got %d", gotViaCNY)
	}

	// 7. Missing cross-currency rate MUST fail explicitly with PAYMENT_CURRENCY_RATE_MISSING.
	if _, err := ConvertAmountMicros(50_000_000, "CHF", "USD", usdHub); err == nil {
		t.Fatal("expected error for missing CHF rate")
	} else if !errors.Is(err, ErrCurrencyRateMissing) || !strings.Contains(err.Error(), ErrCodeCurrencyRateMissing) {
		t.Fatalf("expected PAYMENT_CURRENCY_RATE_MISSING error, got %v", err)
	}
	if _, err := ConvertAmountMicros(50_000_000, "USD", "AUD", usdHub); err == nil {
		t.Fatal("expected error for missing AUD rate")
	} else if !errors.Is(err, ErrCurrencyRateMissing) || !strings.Contains(err.Error(), ErrCodeCurrencyRateMissing) {
		t.Fatalf("expected PAYMENT_CURRENCY_RATE_MISSING error, got %v", err)
	}
}

func TestCheckoutSlotQRCodeModalAndIdempotentFulfillment(t *testing.T) {
	ctx := context.Background()
	plug := NewCommercePayPlugin()
	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "wallet.adjust", "ui.slot", "task.cron"),
		plugintest.WithUserBalance("u-alice", 5_000_000), // $5.00 starting balance
		plugintest.WithConfig(map[string]any{
			"base_currency":   "USD",
			"default_user_id": "u-alice",
		}),
	)

	// 1. Render billing.checkout.methods slot and verify channels + amount input.
	slotView, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID:    "slot:" + string(sdui.SlotBillingCheckoutMethods),
		Kind:      "slot",
		SlotID:    sdui.SlotBillingCheckoutMethods,
		ContextID: "u-alice",
	})
	if err != nil || slotView.Root == nil {
		t.Fatalf("render billing.checkout.methods failed: resp=%+v err=%v", slotView, err)
	}
	seg := findNodeByID(slotView.Root, "pay-channel-segmented")
	if seg == nil || seg.Kind != sdui.NodeSegmented {
		t.Fatalf("expected channel Segmented selector, got %+v", seg)
	}
	opts, _ := seg.Props["options"].([]any)
	if len(opts) != 4 || opts[0] != "支付宝" || opts[1] != "微信支付" || opts[2] != "Stripe" || opts[3] != "EPUSDT Crypto" {
		t.Fatalf("unexpected channel options: %+v", seg.Props["options"])
	}
	if amtInp := findNodeByID(slotView.Root, "pay-amount-input"); amtInp == nil || amtInp.Kind != sdui.NodeInput {
		t.Fatalf("expected amount Input node, got %+v", amtInp)
	}

	// 2. Create Alipay CNY 100 order -> renders native QRCode checkout Modal with "确认支付 / 模拟回调".
	createResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:  PluginID,
		ViewID:    "slot:" + string(sdui.SlotBillingCheckoutMethods),
		ActionID:  "create_checkout_order",
		ContextID: "u-alice",
		FormValues: map[string]any{
			"channel":  ChannelAlipay,
			"currency": "CNY",
			"amount":   "100",
		},
	})
	if err != nil || createResp.Root == nil {
		t.Fatalf("create_checkout_order failed: resp=%+v err=%v", createResp, err)
	}
	modal := findNodeByID(createResp.Root, "pay-checkout-modal")
	if modal == nil || modal.Kind != sdui.NodeModal || modal.Props["open"] != true {
		t.Fatalf("expected open checkout Modal, got %+v", modal)
	}
	qr := findNodeByID(modal, "pay-checkout-qrcode")
	if qr == nil || qr.Kind != sdui.NodeQRCode {
		t.Fatalf("expected native QRCode node inside checkout modal, got %+v", qr)
	}
	qrContent, _ := qr.Props["content"].(string)
	qrValue, _ := qr.Props["value"].(string)
	if !strings.HasPrefix(qrContent, "https://qr.alipay.com/") || qrContent != qrValue {
		t.Fatalf("expected Alipay QR payload in content & value, got content=%q value=%q", qrContent, qrValue)
	}
	simBtn := findNodeByID(modal, "pay-simulate-callback-btn")
	if simBtn == nil || simBtn.Props["label"] != "确认到账并入账" {
		t.Fatalf("expected '确认到账并入账' button inside modal, got %+v", simBtn)
	}

	stAfterCreate := plug.snapshotState()
	if len(stAfterCreate.Orders) != 1 || stAfterCreate.Orders[0].Status != StatusPending {
		t.Fatalf("expected 1 pending order, got %+v", stAfterCreate.Orders)
	}
	orderID := stAfterCreate.Orders[0].ID

	// 3. First callback -> transitions pending -> paid -> fulfilled and credits $13.89 (13_890_000 micros).
	cb1, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "slot:" + string(sdui.SlotBillingCheckoutMethods),
		ActionID: "simulate_payment_callback",
		FormValues: map[string]any{
			"order_id":       orderID,
			"provider_tx_id": "alipay-tx-001",
		},
	})
	if err != nil || cb1.Root == nil {
		t.Fatalf("first payment callback failed: resp=%+v err=%v", cb1, err)
	}
	expectedBalance := int64(5_000_000 + 13_890_000)
	if got := h.UserBalance("u-alice"); got != expectedBalance {
		t.Fatalf("expected balance %d after first callback, got %d", expectedBalance, got)
	}
	if len(cb1.RefreshHost) == 0 {
		t.Fatal("expected RefreshHost targets after wallet credit")
	}

	// 4. Duplicate callback for the same order -> MUST be idempotent (ZERO double-credit!).
	cb2, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "slot:" + string(sdui.SlotBillingCheckoutMethods),
		ActionID: "simulate_payment_callback",
		FormValues: map[string]any{
			"order_id":       orderID,
			"provider_tx_id": "alipay-tx-001",
		},
	})
	if err != nil || cb2.Root == nil {
		t.Fatalf("duplicate payment callback failed: resp=%+v err=%v", cb2, err)
	}
	if got := h.UserBalance("u-alice"); got != expectedBalance {
		t.Fatalf("DUPLICATE CALLBACK DOUBLE-CREDITED WALLET! expected %d, got %d", expectedBalance, got)
	}
	if cb2.Toast == nil || !strings.Contains(cb2.Toast.Text, "幂等") {
		t.Fatalf("expected idempotent replay toast on duplicate callback, got %+v", cb2.Toast)
	}

	stAfterDup := plug.snapshotState()
	ord := stAfterDup.Orders[0]
	if ord.Status != StatusFulfilled || ord.LedgerID != "ldg-order:"+orderID || ord.CallbackCount != 2 {
		t.Fatalf("unexpected fulfilled order state: %+v", ord)
	}

	// 5. Verify remaining channels (WeChat, Stripe, EPUSDT) generate channel-specific QR payloads.
	for _, tc := range []struct {
		channel  string
		currency string
		prefix   string
	}{
		{ChannelWeChat, "CNY", "weixin://wxpay/"},
		{ChannelStripe, "USD", "https://checkout.stripe.com/"},
		{ChannelEPUSDT, "USDT", "epusdt://pay?"},
	} {
		resp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
			PluginID: PluginID,
			ViewID:   "slot:" + string(sdui.SlotBillingCheckoutMethods),
			ActionID: "create_checkout_order",
			FormValues: map[string]any{
				"channel":  tc.channel,
				"currency": tc.currency,
				"amount":   "20",
			},
		})
		if err != nil || resp.Root == nil {
			t.Fatalf("create order for %s failed: %v", tc.channel, err)
		}
		qrNode := findNodeByID(resp.Root, "pay-checkout-qrcode")
		if qrNode == nil {
			t.Fatalf("missing QRCode node for %s", tc.channel)
		}
		if payload, _ := qrNode.Props["content"].(string); !strings.HasPrefix(payload, tc.prefix) {
			t.Fatalf("channel %s: expected QR prefix %q, got %q", tc.channel, tc.prefix, payload)
		}
	}
}

func TestOverviewSlotOrdersPageRateEditorRefundAndExpiry(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	plug := NewCommercePayPlugin()
	plug.nowFn = func() time.Time { return now }

	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("kv.storage", "wallet.adjust", "ui.slot", "task.cron"),
		plugintest.WithUserBalance("u-bob", 1_000_000), // $1.00
		plugintest.WithConfig(map[string]any{
			"base_currency":     "USD",
			"default_user_id":   "u-bob",
			"order_ttl_minutes": 15,
		}),
	)

	// 1. Create and manually fulfill a JPY order (1550 JPY @ 155 JPY/USD = $10.00) on the orders page.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:orders",
		ActionID: "create_checkout_order",
		FormValues: map[string]any{
			"channel":  ChannelStripe,
			"currency": "JPY",
			"amount":   "1550",
		},
	}); err != nil {
		t.Fatalf("create JPY order failed: %v", err)
	}
	jpyOrderID := plug.snapshotState().Orders[0].ID

	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:orders",
		ActionID:   "manual_fulfill_order",
		FormValues: map[string]any{"target_order_id": jpyOrderID},
	}); err != nil {
		t.Fatalf("manual_fulfill_order failed: %v", err)
	}
	if got := h.UserBalance("u-bob"); got != 11_000_000 {
		t.Fatalf("expected $11.00 (11_000_000) after 1550 JPY order, got %d", got)
	}

	// 2. Render billing.overview.cards slot -> verifies multi-currency revenue KPI summary card.
	ovView, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "slot:" + string(sdui.SlotBillingOverviewCards),
		Kind:   "slot",
		SlotID: sdui.SlotBillingOverviewCards,
	})
	if err != nil || ovView.Root == nil {
		t.Fatalf("render billing.overview.cards failed: %v", err)
	}
	kpiRev := findNodeByID(ovView.Root, "pay-kpi-revenue-usd")
	if kpiRev == nil || kpiRev.Kind != sdui.NodeKpiMetric || kpiRev.Props["value"] != "$10.00 USD" {
		t.Fatalf("unexpected revenue KPI metric: %+v", kpiRev)
	}
	breakdown := findNodeByID(ovView.Root, "pay-overview-currency-breakdown")
	if breakdown == nil || !strings.Contains(fmtStr(breakdown.Props["value"]), "¥1550 JPY") {
		t.Fatalf("expected JPY breakdown in overview card, got %+v", breakdown)
	}

	// 3. Render /ext/mytoken-commerce-pay/orders page -> verifies DataTable, rate editor, and controls.
	pageView, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "page:orders",
		Kind:   "page",
		Route:  "orders",
	})
	if err != nil || pageView.Root == nil {
		t.Fatalf("render orders page failed: %v", err)
	}
	tbl := findNodeByID(pageView.Root, "pay-orders-table")
	if tbl == nil || tbl.Kind != sdui.NodeDataTable {
		t.Fatalf("expected orders DataTable, got %+v", tbl)
	}
	rows, _ := tbl.Props["rows"].([]any)
	if len(rows) != 1 {
		t.Fatalf("expected 1 order row in DataTable, got %d", len(rows))
	}
	if findNodeByID(pageView.Root, "pay-rates-card") == nil {
		t.Fatal("expected currency exchange-rate editor card on orders page")
	}

	// 4. Edit exchange rates (add GBP=0.80), verify checkout succeeds for GBP and rejects unconfigured CHF.
	rateResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:orders",
		ActionID: "save_exchange_rates",
		FormValues: map[string]any{
			"base_currency":   "USD",
			"custom_currency": "GBP",
			"custom_rate":     "0.80",
		},
	})
	if err != nil || rateResp.Toast == nil || rateResp.Toast.Tone != sdui.ToneSuccess {
		t.Fatalf("save_exchange_rates failed: resp=%+v err=%v", rateResp, err)
	}

	missingRateResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:orders",
		ActionID: "create_checkout_order",
		FormValues: map[string]any{
			"channel":  ChannelStripe,
			"currency": "CHF",
			"amount":   "50",
		},
	})
	if err != nil || missingRateResp.Toast == nil || !strings.Contains(missingRateResp.Toast.Text, ErrCodeCurrencyRateMissing) {
		t.Fatalf("expected PAYMENT_CURRENCY_RATE_MISSING toast for CHF, got resp=%+v err=%v", missingRateResp, err)
	}

	// 5. Manual refund of the fulfilled JPY order -> reverses wallet credit back to $1.00.
	refundResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:orders",
		ActionID:   "manual_refund_order",
		FormValues: map[string]any{"target_order_id": jpyOrderID},
	})
	if err != nil || refundResp.Root == nil {
		t.Fatalf("manual_refund_order failed: %v", err)
	}
	if got := h.UserBalance("u-bob"); got != 1_000_000 {
		t.Fatalf("expected balance restored to 1_000_000 after refund, got %d", got)
	}
	// Duplicate refund must remain idempotent and NOT subtract again.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:orders",
		ActionID:   "manual_refund_order",
		FormValues: map[string]any{"target_order_id": jpyOrderID},
	}); err != nil {
		t.Fatalf("duplicate manual_refund_order failed: %v", err)
	}
	if got := h.UserBalance("u-bob"); got != 1_000_000 {
		t.Fatalf("duplicate refund must not double-deduct wallet, got %d", got)
	}

	// 6. Create a pending GBP order, advance clock past 15m TTL, run cron expire_pending_orders.
	if _, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ViewID:   "page:orders",
		ActionID: "create_checkout_order",
		FormValues: map[string]any{
			"channel":  ChannelStripe,
			"currency": "GBP",
			"amount":   "80",
		},
	}); err != nil {
		t.Fatalf("create GBP order failed: %v", err)
	}
	gbpOrderID := plug.snapshotState().Orders[0].ID

	now = now.Add(20 * time.Minute)
	if err := h.RunCron(ctx, "expire_pending_orders"); err != nil {
		t.Fatalf("RunCron expire_pending_orders failed: %v", err)
	}
	if st := plug.snapshotState().Orders[0].Status; st != StatusExpired {
		t.Fatalf("expected GBP order expired after cron, got %s", st)
	}
	// Attempting to fulfill an expired order must fail without touching wallet balance.
	expFulfill, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ViewID:     "page:orders",
		ActionID:   "manual_fulfill_order",
		FormValues: map[string]any{"target_order_id": gbpOrderID},
	})
	if err != nil || expFulfill.Toast == nil || expFulfill.Toast.Tone != sdui.ToneDanger {
		t.Fatalf("expected Danger toast when fulfilling expired order, got %+v err=%v", expFulfill, err)
	}
	if got := h.UserBalance("u-bob"); got != 1_000_000 {
		t.Fatalf("expired order fulfillment must not modify balance, got %d", got)
	}

	// 7. Verify KV persistence survives full in-memory reset.
	plug.mu.Lock()
	plug.state = defaultCommerceState("USD")
	plug.loaded = false
	plug.mu.Unlock()

	reloaded, err := h.RenderUIView(ctx, sidecar.ViewRequest{
		ViewID: "page:orders",
		Kind:   "page",
		Route:  "orders",
	})
	if err != nil || reloaded.Root == nil {
		t.Fatalf("reloaded orders page failed: %v", err)
	}
	tblAfter := findNodeByID(reloaded.Root, "pay-orders-table")
	if tblAfter == nil {
		t.Fatal("missing orders table after KV reload")
	}
	rowsAfter, _ := tblAfter.Props["rows"].([]any)
	if len(rowsAfter) != 2 {
		t.Fatalf("expected 2 persisted orders after KV reload, got %d", len(rowsAfter))
	}
	if _, ok := plug.snapshotState().Rates.Rates["GBP"]; !ok {
		t.Fatal("expected custom GBP exchange rate persisted across KV reload")
	}
}

func findNodeByID(n *sdui.UINode, id string) *sdui.UINode {
	if n == nil {
		return nil
	}
	if n.ID == id {
		return n
	}
	for i := range n.Children {
		if found := findNodeByID(&n.Children[i], id); found != nil {
			return found
		}
	}
	return nil
}

func fmtStr(v any) string {
	s, _ := v.(string)
	return s
}
