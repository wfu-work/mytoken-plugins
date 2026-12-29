package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPoolRefreshSingleflightCoalescesConcurrentRequests(t *testing.T) {
	var tokenCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "new_access_sf",
			"refresh_token": "new_refresh_sf",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	p := NewPlugin()
	p.poolLoaded = true
	now := time.Now().UTC()
	p.poolAccounts["acct_sf"] = PoolAccount{
		ID:           "acct_sf",
		Platform:     PlatformOpenAICodexOAuth,
		Label:        "SF Account",
		Enabled:      true,
		Healthy:      true,
		TokenURL:     srv.URL,
		AccessToken:  "old_expired",
		RefreshToken: "single_use_rt_1",
		ExpiresAt:    now.Add(-5 * time.Minute),
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			acct, _, err := p.ensurePoolAccountToken(context.Background(), nil, "acct_sf", false)
			if err != nil {
				errs <- err
				return
			}
			if acct.AccessToken != "new_access_sf" {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("unexpected concurrent refresh error: %v", err)
		}
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("expected singleflight to make exactly 1 token refresh call, got %d", got)
	}
}

func TestPoolTerminalRevocationAndFailClosedQuotaReserve(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	p := NewPlugin()
	p.nowFn = func() time.Time { return now }
	p.poolLoaded = true

	// 1. Revoked permanent account must be excluded even with valid tokens.
	revoked := PoolAccount{
		ID:               "acct_revoked",
		Platform:         PlatformOpenAICodexOAuth,
		Label:            "Revoked",
		Enabled:          true,
		AccessToken:      "tok",
		RefreshToken:     "rt",
		RevokedPermanent: true,
		RevokedReason:    "refresh_token_reused",
	}
	// 2. Personal account with 20% 5h reserve, currently at 82% used (18% remaining <= 20+2%) -> blocked.
	reserved := PoolAccount{
		ID:               "acct_reserved",
		Platform:         PlatformOpenAICodexOAuth,
		Label:            "Personal",
		Enabled:          true,
		Healthy:          true,
		AccessToken:      "tok",
		PrimaryUsedPct:   82,
		ReserveHourlyPct: 20,
		LastProbedAt:     now.Add(-2 * time.Minute),
	}
	// 3. Stale personal account with reserve -> fail-closed blocked!
	staleReserved := PoolAccount{
		ID:               "acct_stale",
		Platform:         PlatformOpenAICodexOAuth,
		Label:            "StalePersonal",
		Enabled:          true,
		Healthy:          true,
		AccessToken:      "tok",
		PrimaryUsedPct:   10,
		ReserveHourlyPct: 20,
		LastProbedAt:     now.Add(-30 * time.Minute),
	}
	// 4. Team account at 100% 5h but with usable paid credits -> eligible!
	teamCredits := PoolAccount{
		ID:               "acct_credits",
		Platform:         PlatformOpenAICodexOAuth,
		Label:            "TeamCredits",
		Enabled:          true,
		Healthy:          true,
		AccessToken:      "tok",
		PrimaryUsedPct:   100,
		HasUsableCredits: true,
		LastProbedAt:     now.Add(-1 * time.Minute),
	}

	for _, a := range []PoolAccount{revoked, reserved, staleReserved, teamCredits} {
		p.poolAccounts[a.ID] = a
	}

	cands := p.selectPoolCandidates(context.Background(), nil, PlatformOpenAICodexOAuth, "", "")
	if len(cands) != 1 || cands[0].ID != "acct_credits" {
		t.Fatalf("expected only acct_credits eligible, got %+v", cands)
	}

	// Verify WHAM workspace credits parser.
	whamTeam := []byte(`{"plan_type":"team","credits":{"has_credits":true,"overage_limit_reached":false},"spend_control":{"reached":false}}`)
	if !parseWhamUsableCredits(whamTeam) {
		t.Fatalf("expected workspace credits to be detected as usable")
	}
	whamReached := []byte(`{"plan_type":"team","credits":{"has_credits":true,"overage_limit_reached":true}}`)
	if parseWhamUsableCredits(whamReached) {
		t.Fatalf("expected overage_limit_reached workspace credits to return false")
	}
}
