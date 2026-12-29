package main

import (
	"fmt"
	"math"
	"sort"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
)

const (
	maxObservationsTotal       = 2000
	calibrationResetDropPct    = 20.0
	calibrationResetJumpMinSec = 30 * 60
)

// QuotaObservation captures a point-in-time pairing of remote authoritative quota
// usage percentage and local gateway-measured token/USD spend for dynamic capacity
// calibration across reset cycles (eras).
type QuotaObservation struct {
	Timestamp       time.Time `json:"ts"`
	AccountID       string    `json:"account_id"`
	BucketID        string    `json:"bucket_id"`
	UsedPct         float64   `json:"used_pct"`
	ResetAt         time.Time `json:"reset_at,omitempty"`
	UsedTokens      int64     `json:"used_tokens"`
	UsedUSD         float64   `json:"used_usd"`
	CacheReadTokens int64     `json:"cache_read_tokens,omitempty"`
	InputTokens     int64     `json:"input_tokens,omitempty"`
	OutputTokens    int64     `json:"output_tokens,omitempty"`
}

// CalibratedWindowEstimate holds the regressed equivalent API USD value and token
// capacity of 100% of a subscription rolling window based on real observed Δ% vs ΔUSD.
type CalibratedWindowEstimate struct {
	AccountID                string    `json:"account_id"`
	AccountName              string    `json:"account_name"`
	BucketID                 string    `json:"bucket_id"`
	BucketLabel              string    `json:"bucket_label"`
	DurationHours            float64   `json:"duration_hours"`
	EraStart                 time.Time `json:"era_start"`
	Samples                  int       `json:"samples"`
	CurrentUsedPct           float64   `json:"current_used_pct"`
	ObservedDeltaPct         float64   `json:"observed_delta_pct"`
	ObservedSpendUSD         float64   `json:"observed_spend_usd"`
	ObservedTokens           int64     `json:"observed_tokens"`
	CacheHitPct              float64   `json:"cache_hit_pct"`
	EstimatedFullPoolUSD     float64   `json:"estimated_full_pool_usd"`
	EstimatedFullPoolTokens  int64     `json:"estimated_full_pool_tokens"`
	EstimatedRemainingUSD    float64   `json:"estimated_remaining_usd"`
	EstimatedRemainingTokens int64     `json:"estimated_remaining_tokens"`
	Confidence               string    `json:"confidence"` // "high" | "medium" | "low" | "insufficient"
}

func (p *QuotaMonitorPlugin) recordAccountObservationsLocked(acct MonitoredAccount, now time.Time, cacheRead, inputTok, outputTok int64) {
	for _, w := range acct.Windows {
		if w.RemoteUsedPct == nil {
			continue
		}
		obs := QuotaObservation{
			Timestamp:       now,
			AccountID:       acct.ID,
			BucketID:        w.ID,
			UsedPct:         *w.RemoteUsedPct,
			ResetAt:         w.ResetAt,
			UsedTokens:      w.UsedTokens,
			UsedUSD:         w.UsedUSD,
			CacheReadTokens: cacheRead,
			InputTokens:     inputTok,
			OutputTokens:    outputTok,
		}
		p.observations = append(p.observations, obs)
	}
	if len(p.observations) > maxObservationsTotal {
		p.observations = p.observations[len(p.observations)-maxObservationsTotal:]
	}
}

// ComputeCalibrations segments each (account, bucket) observation series by reset-cycle
// boundaries and correlates monotonic percentage consumption with gateway-measured USD
// and token spend to estimate real 100% pool capacity and remaining headroom.
func ComputeCalibrations(accounts []MonitoredAccount, observations []QuotaObservation) []CalibratedWindowEstimate {
	type seriesKey struct {
		acctID   string
		bucketID string
	}
	grouped := make(map[seriesKey][]QuotaObservation)
	for _, obs := range observations {
		k := seriesKey{acctID: obs.AccountID, bucketID: obs.BucketID}
		grouped[k] = append(grouped[k], obs)
	}

	var out []CalibratedWindowEstimate
	for _, acct := range accounts {
		for _, w := range acct.Windows {
			series := grouped[seriesKey{acctID: acct.ID, bucketID: w.ID}]
			if len(series) < 2 {
				continue
			}
			sort.Slice(series, func(i, j int) bool {
				return series[i].Timestamp.Before(series[j].Timestamp)
			})

			// Segment into reset eras: start a new era when UsedPct drops sharply (>=20%)
			// or ResetAt jumps forward by more than 30 minutes.
			eraStartIdx := 0
			for i := 1; i < len(series); i++ {
				prev := series[i-1]
				cur := series[i]
				resetJumped := !prev.ResetAt.IsZero() && !cur.ResetAt.IsZero() &&
					cur.ResetAt.Sub(prev.ResetAt).Seconds() >= calibrationResetJumpMinSec
				pctDropped := (prev.UsedPct - cur.UsedPct) >= calibrationResetDropPct
				if resetJumped || pctDropped {
					eraStartIdx = i
				}
			}

			era := series[eraStartIdx:]
			if len(era) < 2 {
				continue
			}

			first := era[0]
			last := era[len(era)-1]
			deltaPct := last.UsedPct - first.UsedPct
			deltaUSD := last.UsedUSD - first.UsedUSD
			deltaTok := last.UsedTokens - first.UsedTokens
			if deltaPct <= 0 || (deltaUSD <= 0 && deltaTok <= 0) {
				continue
			}

			var totalIn, totalCacheRead int64
			for _, pt := range era {
				totalIn += pt.InputTokens
				totalCacheRead += pt.CacheReadTokens
			}
			cacheHitPct := 0.0
			if totalIn+totalCacheRead > 0 {
				cacheHitPct = float64(totalCacheRead) * 100.0 / float64(totalIn+totalCacheRead)
			}

			est := CalibratedWindowEstimate{
				AccountID:        acct.ID,
				AccountName:      acct.Name,
				BucketID:         w.ID,
				BucketLabel:      nonEmpty(w.LabelZh, w.LabelEn, w.ID),
				DurationHours:    w.DurationHours,
				EraStart:         first.Timestamp,
				Samples:          len(era),
				CurrentUsedPct:   last.UsedPct,
				ObservedDeltaPct: math.Round(deltaPct*100) / 100,
				ObservedSpendUSD: math.Round(deltaUSD*10000) / 10000,
				ObservedTokens:   deltaTok,
				CacheHitPct:      math.Round(cacheHitPct*10) / 10,
				Confidence:       "insufficient",
			}

			if deltaPct >= 1.0 {
				scale := 100.0 / deltaPct
				remFrac := math.Max(0, 100.0-last.UsedPct) / 100.0
				if deltaUSD > 0 {
					est.EstimatedFullPoolUSD = math.Round(deltaUSD*scale*100) / 100
					est.EstimatedRemainingUSD = math.Round(est.EstimatedFullPoolUSD*remFrac*100) / 100
				}
				if deltaTok > 0 {
					est.EstimatedFullPoolTokens = int64(math.Round(float64(deltaTok) * scale))
					est.EstimatedRemainingTokens = int64(math.Round(float64(est.EstimatedFullPoolTokens) * remFrac))
				}
				switch {
				case deltaPct >= 15.0 && len(era) >= 5:
					est.Confidence = "high"
				case deltaPct >= 5.0 && len(era) >= 3:
					est.Confidence = "medium"
				default:
					est.Confidence = "low"
				}
			}
			out = append(out, est)
		}
	}
	return out
}

// applyCalibratedLimitsLocked writes medium/high-confidence calibrated pool USD ceilings
// back into WindowBucket.LimitUSD so local budget bars mirror real subscription capacity.
func (p *QuotaMonitorPlugin) applyCalibratedLimitsLocked() int {
	ests := ComputeCalibrations(p.accounts, p.observations)
	updated := 0
	for _, est := range ests {
		if (est.Confidence != "high" && est.Confidence != "medium") || est.EstimatedFullPoolUSD <= 0 {
			continue
		}
		for ai := range p.accounts {
			if p.accounts[ai].ID != est.AccountID {
				continue
			}
			for wi := range p.accounts[ai].Windows {
				if p.accounts[ai].Windows[wi].ID == est.BucketID {
					p.accounts[ai].Windows[wi].LimitUSD = est.EstimatedFullPoolUSD
					updated++
					break
				}
			}
		}
	}
	return updated
}

func (p *QuotaMonitorPlugin) renderCalibrationSection(accounts []MonitoredAccount, observations []QuotaObservation) sdui.UINode {
	ests := ComputeCalibrations(accounts, observations)
	var rows []sdui.UINode
	rows = append(rows,
		sdui.Row(
			sdui.Text("将远程实测配额单调下降 Δ% 与网关精确记录的 Token / 等价 API 成本自动回归，推算 100% 订阅池等价美元价值与按当前缓存命中率可继续运行的剩余 Token 容量。").
				WithProp("muted", true).WithProp("grow", true),
			sdui.Button("将高置信校准值写回预算上限", "apply_calibration", sdui.ToneAccent).WithID("qm-apply-cal").WithProp("size", "sm"),
		).WithProp("gap", 8).WithProp("align", "center"),
	)
	if len(ests) == 0 {
		rows = append(rows, sdui.StatusPill("样本积累中：完成 2 次以上远端探测并经过网关产生真实用量后自动输出容量校准模型", sdui.ToneNeutral))
	} else {
		for _, est := range ests {
			cTone := sdui.ToneNeutral
			cLabel := "低置信"
			switch est.Confidence {
			case "high":
				cTone = sdui.ToneSuccess
				cLabel = "高置信"
			case "medium":
				cTone = sdui.ToneAccent
				cLabel = "中置信"
			}
			detail := fmt.Sprintf("实测 Δ%.1f%% = $%.2f (%s tokens) → 推算 100%% 池 ≈ $%.2f · 剩余约 %s tokens",
				est.ObservedDeltaPct, est.ObservedSpendUSD, formatCompactTokens(est.ObservedTokens),
				est.EstimatedFullPoolUSD, formatCompactTokens(est.EstimatedRemainingTokens))
			if est.CacheHitPct > 0 {
				detail += fmt.Sprintf(" (缓存命中 %.1f%%)", est.CacheHitPct)
			}
			rows = append(rows, sdui.Row(
				sdui.Column(
					sdui.Row(
						sdui.Text(est.AccountName+" · "+est.BucketLabel).WithProp("weight", 600),
						sdui.StatusPill(cLabel, cTone),
					).WithProp("gap", 6).WithProp("align", "center"),
					sdui.Text(detail).WithProp("muted", true).WithProp("size", 11.5),
				).WithProp("grow", true).WithProp("gap", 2),
			))
		}
	}
	return sdui.MesoCard("📊 订阅配额真实容量动态校准（Capacity Calibration）", sdui.Column(rows...).WithProp("gap", 8)).
		WithID("qm-calibration-card").
		WithProp("variant", "subtle")
}
