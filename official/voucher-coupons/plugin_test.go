package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestValid(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var mf struct {
		ID          string   `json:"id"`
		NameZh      string   `json:"name_zh"`
		Permissions []string `json:"permissions"`
	}
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if mf.ID != PluginID || mf.NameZh == "" {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
}

func TestBatchGenerateRedeemReferralDuplicateAndRevoke(t *testing.T) {
	ctx := context.Background()
	p := NewVoucherPlugin()
	p.loaded = true

	var ledgerCalls []sidecar.WalletAdjustRequest
	balances := map[string]int64{}
	p.adjustFn = func(_ context.Context, _ *sidecar.HostClient, req sidecar.WalletAdjustRequest) (*sidecar.WalletAdjustResult, error) {
		ledgerCalls = append(ledgerCalls, req)
		balances[req.UserID] += req.DeltaMicros
		return &sidecar.WalletAdjustResult{
			LedgerID:         "ldg-" + req.UserID,
			NewBalanceMicros: balances[req.UserID],
		}, nil
	}

	// 1. Generate 2 referral promo codes ($10 credit + $2 referrer bonus, max 2 uses each).
	batch, err := p.GenerateBatch(ctx, nil, BatchRequest{
		Prefix:           "VIP",
		Count:            2,
		AmountUSD:        10.0,
		MaxUses:          2,
		ExpiryDays:       7,
		ReferrerUserID:   "user-inviter",
		ReferralBonusUSD: 2.0,
		Note:             "Launch promo",
	})
	if err != nil || len(batch) != 2 {
		t.Fatalf("GenerateBatch failed: len=%d err=%v", len(batch), err)
	}
	code1 := batch[0].Code
	if !strings.HasPrefix(code1, "VIP-") {
		t.Fatalf("expected VIP- prefix, got %q", code1)
	}

	// 2. Redeem via HTTP POST /redeem for user-alice -> credits $10 to alice AND $2 to inviter!
	reqBody, _ := json.Marshal(map[string]string{"code": code1, "user_id": "user-alice"})
	httpResp, err := p.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/redeem",
		Body:   reqBody,
	})
	if err != nil || httpResp.Status != http.StatusOK {
		t.Fatalf("HTTP /redeem failed: status=%d body=%s err=%v", httpResp.Status, string(httpResp.Body), err)
	}
	if balances["user-alice"] != 10_000_000 || balances["user-inviter"] != 2_000_000 {
		t.Fatalf("unexpected balances after redeem: %+v", balances)
	}
	if len(ledgerCalls) != 2 || !strings.HasPrefix(ledgerCalls[0].IdempotencyKey, "voucher:"+code1) {
		t.Fatalf("unexpected ledger calls: %+v", ledgerCalls)
	}

	// 3. Same user cannot redeem the same code twice.
	if _, err := p.RedeemCode(ctx, nil, code1, "user-alice"); err == nil {
		t.Fatal("expected duplicate redemption error for same user")
	}

	// 4. Second user redeems -> hits MaxUses=2 -> status transitions to exhausted.
	if _, err := p.RedeemCode(ctx, nil, code1, "user-bob"); err != nil {
		t.Fatalf("second user redeem failed: %v", err)
	}
	if _, err := p.RedeemCode(ctx, nil, code1, "user-charlie"); err == nil {
		t.Fatal("expected exhausted error on 3rd redemption")
	}

	// 5. Revoke second card -> cannot be redeemed.
	code2 := batch[1].Code
	if err := p.RevokeCode(ctx, nil, code2); err != nil {
		t.Fatalf("RevokeCode failed: %v", err)
	}
	if _, err := p.RedeemCode(ctx, nil, code2, "user-charlie"); err == nil {
		t.Fatal("expected revoked voucher to fail redemption")
	}

	// 6. Expiry check
	p.nowFn = func() time.Time { return time.Now().Add(10 * 24 * time.Hour) }
	expBatch, _ := p.GenerateBatch(ctx, nil, BatchRequest{Prefix: "EXP", Count: 1, AmountUSD: 1, MaxUses: 1, ExpiryDays: 1})
	p.nowFn = func() time.Time { return time.Now().Add(15 * 24 * time.Hour) }
	if _, err := p.RedeemCode(ctx, nil, expBatch[0].Code, "user-late"); err == nil {
		t.Fatal("expected expired voucher error")
	}
}
