package main

import (
	"context"
	"math"
	"testing"
	"time"
)

func TestWakeupQuietHoursScheduledAndQuotaResetTrigger(t *testing.T) {
	p := NewQuotaMonitorPlugin()
	p.loaded = true
	now := time.Date(2026, 12, 13, 7, 2, 0, 0, time.UTC)
	p.nowFn = func() time.Time { return now }

	var triggered []string
	p.wakeupExecFn = func(ctx context.Context, task WakeupTask) error {
		triggered = append(triggered, task.ID+":"+task.Model)
		return nil
	}

	// Overnight quiet window test: 23:00-06:30.
	if !isInQuietWindow(time.Date(2026, 12, 13, 23, 30, 0, 0, time.UTC), "23:00", "06:30") {
		t.Fatalf("expected 23:30 inside overnight quiet window")
	}
	if !isInQuietWindow(time.Date(2026, 12, 13, 2, 0, 0, 0, time.UTC), "23:00", "06:30") {
		t.Fatalf("expected 02:00 inside overnight quiet window")
	}
	if isInQuietWindow(now, "23:00", "06:30") {
		t.Fatalf("expected 07:02 outside quiet window")
	}

	zero := 0.0
	p.accounts = []MonitoredAccount{
		{
			ID:       "acct_agy",
			Name:     "AGY Ultra",
			Platform: "antigravity",
			Enabled:  true,
			Windows: []WindowBucket{
				{ID: "5h_gemini", DurationHours: 5, RemoteUsedPct: &zero, Untouched: true, ResetAt: now.Add(5 * time.Hour)},
			},
		},
	}
	p.wakeupTasks = []WakeupTask{
		{
			ID:              "wk_1",
			Name:            "Morning Reset Wakeup",
			Enabled:         true,
			AccountID:       "acct_agy",
			Model:           "gemini-2.5-pro",
			DailyTimes:      []string{"07:00"},
			WakeOnReset:     true,
			QuietStart:      "23:00",
			QuietEnd:        "06:30",
			CooldownMinutes: 10,
		},
	}

	p.mu.Lock()
	due := p.evaluateDueWakeupsLocked(now)
	p.mu.Unlock()
	if len(due) != 1 || due[0].Reason != "quota_reset" {
		t.Fatalf("expected quota_reset trigger, got %+v", due)
	}
	rec, err := p.executeWakeupTask(context.Background(), nil, due[0].TaskID, due[0].Reason, due[0].ResetBoundary)
	if err != nil || !rec.OK || len(triggered) != 1 {
		t.Fatalf("executeWakeupTask failed: rec=%+v err=%v triggered=%v", rec, err, triggered)
	}

	// Within 10m cooldown -> MUST NOT double-fire.
	p.mu.Lock()
	due2 := p.evaluateDueWakeupsLocked(now.Add(3 * time.Minute))
	p.mu.Unlock()
	if len(due2) != 0 {
		t.Fatalf("expected cooldown to suppress duplicate wakeup, got %+v", due2)
	}
}

func TestComputeCalibrationsEraSegmentationAndRegression(t *testing.T) {
	base := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	acct := MonitoredAccount{
		ID:   "acct_claude",
		Name: "Claude Max",
		Windows: []WindowBucket{
			{ID: "5h_all", LabelZh: "5h 滚动窗口", DurationHours: 5, LimitUSD: 45},
		},
	}
	era1Reset := base.Add(1 * time.Hour)
	era2Reset := base.Add(7 * time.Hour)

	obs := []QuotaObservation{
		// Previous era (should be segmented out cleanly after the reset drop!)
		{Timestamp: base, AccountID: "acct_claude", BucketID: "5h_all", UsedPct: 60, ResetAt: era1Reset, UsedTokens: 100000, UsedUSD: 10},
		{Timestamp: base.Add(30 * time.Minute), AccountID: "acct_claude", BucketID: "5h_all", UsedPct: 90, ResetAt: era1Reset, UsedTokens: 200000, UsedUSD: 20},
		// New era after reset: 0% -> 20% costs $12 and 400k tokens => 100% pool == $60 & 2,000,000 tokens, remaining 80% == $48 & 1,600,000 tokens!
		{Timestamp: base.Add(2 * time.Hour), AccountID: "acct_claude", BucketID: "5h_all", UsedPct: 0, ResetAt: era2Reset, UsedTokens: 0, UsedUSD: 0, InputTokens: 50000, CacheReadTokens: 150000},
		{Timestamp: base.Add(2*time.Hour + 20*time.Minute), AccountID: "acct_claude", BucketID: "5h_all", UsedPct: 5, ResetAt: era2Reset, UsedTokens: 100000, UsedUSD: 3, InputTokens: 50000, CacheReadTokens: 150000},
		{Timestamp: base.Add(2*time.Hour + 40*time.Minute), AccountID: "acct_claude", BucketID: "5h_all", UsedPct: 10, ResetAt: era2Reset, UsedTokens: 200000, UsedUSD: 6, InputTokens: 50000, CacheReadTokens: 150000},
		{Timestamp: base.Add(3 * time.Hour), AccountID: "acct_claude", BucketID: "5h_all", UsedPct: 15, ResetAt: era2Reset, UsedTokens: 300000, UsedUSD: 9, InputTokens: 50000, CacheReadTokens: 150000},
		{Timestamp: base.Add(3*time.Hour + 20*time.Minute), AccountID: "acct_claude", BucketID: "5h_all", UsedPct: 20, ResetAt: era2Reset, UsedTokens: 400000, UsedUSD: 12, InputTokens: 50000, CacheReadTokens: 150000},
	}

	ests := ComputeCalibrations([]MonitoredAccount{acct}, obs)
	if len(ests) != 1 {
		t.Fatalf("expected 1 calibrated estimate, got %d", len(ests))
	}
	e := ests[0]
	if e.Confidence != "high" {
		t.Fatalf("expected high confidence, got %s", e.Confidence)
	}
	if math.Abs(e.EstimatedFullPoolUSD-60.0) > 0.01 {
		t.Fatalf("EstimatedFullPoolUSD = %.2f, want 60.00", e.EstimatedFullPoolUSD)
	}
	if e.EstimatedRemainingTokens != 1_600_000 {
		t.Fatalf("EstimatedRemainingTokens = %d, want 1600000", e.EstimatedRemainingTokens)
	}
	if math.Abs(e.CacheHitPct-75.0) > 0.1 {
		t.Fatalf("CacheHitPct = %.1f, want 75.0", e.CacheHitPct)
	}
}
