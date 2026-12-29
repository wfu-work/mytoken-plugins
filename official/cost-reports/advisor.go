package main

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"strings"
	"time"
)

// PeriodSummary holds aggregated usage, cost, savings, and multi-dimensional splits for one report window.
type PeriodSummary struct {
	Period            string           `json:"period"`
	PeriodLabel       string           `json:"period_label"`
	StartDate         string           `json:"start_date"`
	EndDate           string           `json:"end_date"`
	ActiveDays        int              `json:"active_days"`
	Requests          int64            `json:"requests"`
	Errors            int64            `json:"errors"`
	ErrorRatePct      float64          `json:"error_rate_pct"`
	InputTokens       int64            `json:"input_tokens"`
	CacheReadTokens   int64            `json:"cache_read_tokens"`
	CacheWriteTokens  int64            `json:"cache_write_tokens"`
	ReasoningTokens   int64            `json:"reasoning_tokens"`
	OutputTokens      int64            `json:"output_tokens"`
	TotalTokens       int64            `json:"total_tokens"`
	CacheHitPct       float64          `json:"cache_hit_pct"`
	CostMicros        int64            `json:"cost_micros"`
	EstSavingsMicros  int64            `json:"est_savings_micros"`
	LongContextReqs   int64            `json:"long_context_reqs"`
	DailyAvgMicros    int64            `json:"daily_avg_micros"`
	ProjectedMoMicros int64            `json:"projected_monthly_micros"`
	TopModels         []EntityCounters `json:"top_models"`
	ByGroup           []EntityCounters `json:"by_group"`
	ByKey             []EntityCounters `json:"by_key"`
	ByProvider        []EntityCounters `json:"by_provider"`
	HourlyBaseline    int64            `json:"hourly_baseline_micros"`
	CurrentHourCost   int64            `json:"current_hour_cost_micros"`
	CurrentHourReqs   int64            `json:"current_hour_reqs"`
}

// SavingsRecommendation is an actionable, quantified cost optimization tip.
type SavingsRecommendation struct {
	ID                   string `json:"id"`
	Severity             string `json:"severity"` // "high" | "medium" | "info"
	Category             string `json:"category"` // "cache" | "routing" | "long_context" | "errors"
	Title                string `json:"title"`
	Detail               string `json:"detail"`
	EstMonthlySaveMicros int64  `json:"est_monthly_save_micros,omitempty"`
}

func (p *CostReportsPlugin) buildPeriodSummary(period string) PeriodSummary {
	p.mu.RLock()
	defer p.mu.RUnlock()

	now := p.nowFn().UTC()
	daysBack := 7
	label := "周报（近 7 天）"
	switch period {
	case PeriodDaily:
		daysBack = 1
		label = "日报（今日 / 近 24h）"
	case PeriodMonthly:
		daysBack = 30
		label = "月报（近 30 天）"
	default:
		period = PeriodWeekly
	}

	startDay := now.AddDate(0, 0, -(daysBack - 1)).Format("2006-01-02")
	endDay := now.Format("2006-01-02")

	sum := PeriodSummary{
		Period:      period,
		PeriodLabel: label,
		StartDate:   startDay,
		EndDate:     endDay,
	}

	models := make(map[string]*EntityCounters)
	groups := make(map[string]*EntityCounters)
	keys := make(map[string]*EntityCounters)
	provs := make(map[string]*EntityCounters)

	mergeMap := func(dst map[string]*EntityCounters, src map[string]*EntityCounters) {
		for k, v := range src {
			e, ok := dst[k]
			if !ok {
				cp := *v
				dst[k] = &cp
				continue
			}
			e.Requests += v.Requests
			e.Errors += v.Errors
			e.InputTokens += v.InputTokens
			e.CacheReadTokens += v.CacheReadTokens
			e.CacheWriteTokens += v.CacheWriteTokens
			e.ReasoningTokens += v.ReasoningTokens
			e.OutputTokens += v.OutputTokens
			e.CostMicros += v.CostMicros
			e.EstSavingsMicros += v.EstSavingsMicros
			e.LongContextReqs += v.LongContextReqs
			e.TTFTSumMs += v.TTFTSumMs
			e.TTFTCount += v.TTFTCount
		}
	}

	for dayKey, db := range p.days {
		if dayKey < startDay || dayKey > endDay {
			continue
		}
		if db.Requests > 0 {
			sum.ActiveDays++
		}
		sum.Requests += db.Requests
		sum.Errors += db.Errors
		sum.InputTokens += db.InputTokens
		sum.CacheReadTokens += db.CacheReadTokens
		sum.CacheWriteTokens += db.CacheWriteTokens
		sum.ReasoningTokens += db.ReasoningTokens
		sum.OutputTokens += db.OutputTokens
		sum.CostMicros += db.CostMicros
		sum.EstSavingsMicros += db.EstSavingsMicros
		sum.LongContextReqs += db.LongContextReqs
		mergeMap(models, db.ByModel)
		mergeMap(groups, db.ByGroup)
		mergeMap(keys, db.ByKey)
		mergeMap(provs, db.ByProvider)
	}

	sum.TotalTokens = sum.InputTokens + sum.CacheReadTokens + sum.CacheWriteTokens + sum.OutputTokens
	if sum.Requests > 0 {
		sum.ErrorRatePct = float64(sum.Errors) / float64(sum.Requests) * 100
	}
	ctxTok := sum.InputTokens + sum.CacheReadTokens + sum.CacheWriteTokens
	if ctxTok > 0 {
		sum.CacheHitPct = float64(sum.CacheReadTokens) / float64(ctxTok) * 100
	}
	denomDays := max(1, sum.ActiveDays)
	if sum.CostMicros > 0 {
		sum.DailyAvgMicros = sum.CostMicros / int64(denomDays)
		sum.ProjectedMoMicros = sum.DailyAvgMicros * 30
	}

	sum.TopModels = sortedCounters(models)
	sum.ByGroup = sortedCounters(groups)
	sum.ByKey = sortedCounters(keys)
	sum.ByProvider = sortedCounters(provs)

	curHourKey := now.Format("2006-01-02T15")
	sum.HourlyBaseline = p.hourlyBaselineLocked(curHourKey)
	if hb, ok := p.hours[curHourKey]; ok {
		sum.CurrentHourCost = hb.CostMicros
		sum.CurrentHourReqs = hb.Requests
	}

	return sum
}

func (p *CostReportsPlugin) hourlyBaselineLocked(excludeHourKey string) int64 {
	var totalCost int64
	var activeHours int64
	for k, hb := range p.hours {
		if k == excludeHourKey || hb.Requests == 0 {
			continue
		}
		totalCost += hb.CostMicros
		activeHours++
	}
	if activeHours == 0 {
		return 0
	}
	return totalCost / activeHours
}

func (p *CostReportsPlugin) evaluateAnomaliesLocked(now time.Time, hourKey string) []AnomalyEvent {
	hb, ok := p.hours[hourKey]
	if !ok || hb == nil {
		return nil
	}

	mult := p.cfg.AnomalyMultiplier
	if mult < 1.2 {
		mult = 3.0
	}
	minMicros := p.cfg.AnomalyMinMicros
	if minMicros < 0 {
		minMicros = 500_000
	}
	burstLimit := p.cfg.KeyBurstThreshold
	if burstLimit < 10 {
		burstLimit = 200
	}
	errPctLimit := p.cfg.ErrorRateThresholdPct
	if errPctLimit <= 0 {
		errPctLimit = 25.0
	}

	var triggered []AnomalyEvent

	// Rule 1: Hourly spend spike >= multiplier * 7d rolling hourly average (above floor)
	baseline := p.hourlyBaselineLocked(hourKey)
	if baseline > 0 && hb.CostMicros >= minMicros && float64(hb.CostMicros) >= float64(baseline)*mult {
		dedup := "spend_spike:" + hourKey
		if p.canFireAlertLocked(dedup, now) {
			ratio := float64(hb.CostMicros) / float64(baseline)
			ev := AnomalyEvent{
				ID:           fmt.Sprintf("anom-spike-%d", now.UnixNano()),
				Timestamp:    now,
				Kind:         "spend_spike",
				Severity:     "critical",
				Title:        fmt.Sprintf("小时消费突增 %.1f×（当前 %s）", ratio, formatUSD(hb.CostMicros)),
				Detail:       fmt.Sprintf("当前小时消费较 7 日小时均线 (%s) 激增 %.1f 倍，请检查高频调用模型或异常任务。", formatUSD(baseline), ratio),
				BaselineText: formatUSD(baseline) + "/h",
				ActualText:   formatUSD(hb.CostMicros) + "/h",
			}
			p.prependAnomalyLocked(ev)
			triggered = append(triggered, ev)
		}
	}

	// Rule 2: Per-Key runaway request loop burst
	for keyID, reqs := range hb.KeyReqs {
		if reqs < int64(burstLimit) {
			continue
		}
		dedup := "key_burst:" + hourKey + ":" + keyID
		if p.canFireAlertLocked(dedup, now) {
			keyCost := hb.KeyCost[keyID]
			ev := AnomalyEvent{
				ID:           fmt.Sprintf("anom-burst-%d", now.UnixNano()),
				Timestamp:    now,
				Kind:         "key_burst",
				Severity:     "critical",
				Title:        fmt.Sprintf("API 密钥 %s 疑似高频刷量（%d 次/小时）", keyID, reqs),
				Detail:       fmt.Sprintf("密钥 %s 在本小时内发起 %d 次请求（累计 %s），超出阈值 %d 次/小时，建议核查脚本死循环或开启 RPM 限流。", keyID, reqs, formatUSD(keyCost), burstLimit),
				TargetKey:    keyID,
				BaselineText: fmt.Sprintf("≤ %d 次/h", burstLimit),
				ActualText:   fmt.Sprintf("%d 次/h (%s)", reqs, formatUSD(keyCost)),
			}
			p.prependAnomalyLocked(ev)
			triggered = append(triggered, ev)
		}
	}

	// Rule 3: Sustained high error rate burn (>= 10 errors & >= 25% error rate)
	if hb.Requests >= 10 && hb.Errors >= 10 {
		errPct := float64(hb.Errors) / float64(hb.Requests) * 100
		if errPct >= errPctLimit {
			dedup := "error_burn:" + hourKey
			if p.canFireAlertLocked(dedup, now) {
				ev := AnomalyEvent{
					ID:           fmt.Sprintf("anom-err-%d", now.UnixNano()),
					Timestamp:    now,
					Kind:         "error_burn",
					Severity:     "warning",
					Title:        fmt.Sprintf("本小时请求异常率偏高（%.1f%%）", errPct),
					Detail:       fmt.Sprintf("本小时累计 %d 次失败 / %d 次总请求，高频重试可能导致无效延迟与配额损耗。", hb.Errors, hb.Requests),
					BaselineText: fmt.Sprintf("< %.0f%%", errPctLimit),
					ActualText:   fmt.Sprintf("%.1f%% (%d 失败)", errPct, hb.Errors),
				}
				p.prependAnomalyLocked(ev)
				triggered = append(triggered, ev)
			}
		}
	}

	return triggered
}

func (p *CostReportsPlugin) prependAnomalyLocked(ev AnomalyEvent) {
	p.anomalies = append([]AnomalyEvent{ev}, p.anomalies...)
	if len(p.anomalies) > maxAnomaliesStored {
		p.anomalies = p.anomalies[:maxAnomaliesStored]
	}
}

func (p *CostReportsPlugin) buildRecommendations(snap PeriodSummary) []SavingsRecommendation {
	var recs []SavingsRecommendation
	if snap.Requests == 0 {
		return recs
	}

	// 1. Low Prompt Cache Hit Rate on high-input workload
	ctxTok := snap.InputTokens + snap.CacheReadTokens + snap.CacheWriteTokens
	if ctxTok >= 100_000 && snap.CacheHitPct < 35.0 {
		// Quantify extra savings if cache hit rises from current to 75%
		targetCacheRead := int64(float64(ctxTok) * 0.75)
		extraCache := targetCacheRead - snap.CacheReadTokens
		var estExtra int64
		if extraCache > 0 {
			topModel := "sonnet"
			if len(snap.TopModels) > 0 {
				topModel = snap.TopModels[0].Key
			}
			estExtra = estimateCacheSavingsMicros(topModel, extraCache)
			if snap.ActiveDays > 0 {
				estExtra = estExtra * 30 / int64(snap.ActiveDays)
			}
		}
		recs = append(recs, SavingsRecommendation{
			ID:                   "rec-low-cache",
			Severity:             "high",
			Category:             "cache",
			Title:                fmt.Sprintf("Prompt 缓存命中率偏低（当前 %.1f%%）", snap.CacheHitPct),
			Detail:               fmt.Sprintf("统计区间输入上下文达 %s Tokens，但缓存读取占比不足 35%%。建议保持系统提示词前缀稳定，并在 API 密钥设置中为长会话开启「强制 Claude 1h 缓存」，预计每月可额外节省约 %s。", formatTokens(ctxTok), formatUSD(estExtra)),
			EstMonthlySaveMicros: estExtra,
		})
	}

	// 2. Flagship model dominance on short-output requests
	for _, m := range snap.TopModels {
		ml := strings.ToLower(m.Key)
		isFlagship := strings.Contains(ml, "opus") || strings.Contains(ml, "gpt-5-pro") || strings.Contains(ml, "o1-pro")
		if !isFlagship || m.Requests < 5 || snap.CostMicros <= 0 {
			continue
		}
		share := float64(m.CostMicros) / float64(snap.CostMicros) * 100
		avgOut := m.OutputTokens / max64(1, m.Requests)
		if share >= 50.0 && avgOut < 350 {
			estMonthly := int64(float64(m.CostMicros) * 0.45)
			if snap.ActiveDays > 0 {
				estMonthly = estMonthly * 30 / int64(snap.ActiveDays)
			}
			recs = append(recs, SavingsRecommendation{
				ID:                   "rec-flagship-offload",
				Severity:             "high",
				Category:             "routing",
				Title:                fmt.Sprintf("旗舰模型 %s 占比达 %.0f%% 且平均输出较短（%d tok）", m.Key, share, avgOut),
				Detail:               fmt.Sprintf("简短问答或分类任务使用旗舰模型性价比偏低；建议启用「AI 意图智能路由」插件或配置分组模型映射，将简单任务分流至 Sonnet / Flash / Mini 模型，预计月省约 %s。", formatUSD(estMonthly)),
				EstMonthlySaveMicros: estMonthly,
			})
			break
		}
	}

	// 3. Long-context >200K multiplier exposure
	if snap.LongContextReqs > 0 {
		lcPct := float64(snap.LongContextReqs) / float64(snap.Requests) * 100
		recs = append(recs, SavingsRecommendation{
			ID:       "rec-long-context",
			Severity: "medium",
			Category: "long_context",
			Title:    fmt.Sprintf("检测到 %d 次超长上下文调用（>200K，占比 %.1f%%）", snap.LongContextReqs, lcPct),
			Detail:   "超过 200K 上下文通常会触发 2× 长上下文分段费率；建议定期压缩对话历史或启用「跨客户端长期记忆」按需检索上下文以规避倍乘计费。",
		})
	}

	// 4. Elevated error rate waste
	if snap.Errors >= 5 && snap.ErrorRatePct >= 10.0 {
		recs = append(recs, SavingsRecommendation{
			ID:       "rec-error-waste",
			Severity: "medium",
			Category: "errors",
			Title:    fmt.Sprintf("区间错误率达 %.1f%%（%d 次失败）", snap.ErrorRatePct, snap.Errors),
			Detail:   "频繁失败不仅影响响应体验，也会引起客户端自动重试放大开销；建议前往「健康体检」或「调度诊断」排查限流与失效上游。",
		})
	}

	if len(recs) == 0 {
		recs = append(recs, SavingsRecommendation{
			ID:       "rec-healthy",
			Severity: "info",
			Category: "cache",
			Title:    "当前成本结构健康，缓存与路由效率良好",
			Detail:   fmt.Sprintf("区间累计估算通过 Prompt 缓存节省 %s，无显著超长上下文或异常重试损耗。", formatUSD(snap.EstSavingsMicros)),
		})
	}
	return recs
}

func (p *CostReportsPlugin) resolveGroupAlias(groupID string) string {
	p.mu.RLock()
	alias := p.cfg.CostCenterAliases[groupID]
	p.mu.RUnlock()
	if strings.TrimSpace(alias) != "" {
		return fmt.Sprintf("%s (%s)", alias, groupID)
	}
	return groupID
}

func (p *CostReportsPlugin) renderMarkdownReport(snap PeriodSummary, recs []SavingsRecommendation) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# myToken 成本管家 · %s\n\n", snap.PeriodLabel)
	fmt.Fprintf(&b, "- **统计区间**：%s ~ %s（活跃 %d 天）\n", snap.StartDate, snap.EndDate, snap.ActiveDays)
	fmt.Fprintf(&b, "- **区间总费用**：%s（日均 %s · 预计月消费 %s）\n",
		formatUSD(snap.CostMicros), formatUSD(snap.DailyAvgMicros), formatUSD(snap.ProjectedMoMicros))
	fmt.Fprintf(&b, "- **Prompt 缓存估算节省**：%s（缓存命中率 %.1f%% · 缓存读取 %s）\n",
		formatUSD(snap.EstSavingsMicros), snap.CacheHitPct, formatTokens(snap.CacheReadTokens))
	fmt.Fprintf(&b, "- **请求量与稳定性**：%d 次请求 · %d 次异常（错误率 %.1f%%）· 总计 %s Tokens\n\n",
		snap.Requests, snap.Errors, snap.ErrorRatePct, formatTokens(snap.TotalTokens))

	if len(snap.ByGroup) > 0 {
		b.WriteString("## 团队分组成本分摊 (Chargeback)\n\n")
		b.WriteString("| 分组 / 成本中心 | 请求数 | 总 Tokens | 缓存率 | 实际费用 | 占比 |\n")
		b.WriteString("| :--- | ---: | ---: | ---: | ---: | ---: |\n")
		for _, g := range snap.ByGroup {
			share := 0.0
			if snap.CostMicros > 0 {
				share = float64(g.CostMicros) / float64(snap.CostMicros) * 100
			} else if snap.Requests > 0 {
				share = float64(g.Requests) / float64(snap.Requests) * 100
			}
			totTok := g.InputTokens + g.CacheReadTokens + g.CacheWriteTokens + g.OutputTokens
			ctxTok := g.InputTokens + g.CacheReadTokens + g.CacheWriteTokens
			hit := 0.0
			if ctxTok > 0 {
				hit = float64(g.CacheReadTokens) / float64(ctxTok) * 100
			}
			fmt.Fprintf(&b, "| %s | %d | %s | %.1f%% | %s | %.1f%% |\n",
				p.resolveGroupAlias(g.Key), g.Requests, formatTokens(totTok), hit, formatUSD(g.CostMicros), share)
		}
		b.WriteString("\n")
	}

	if len(snap.TopModels) > 0 {
		b.WriteString("## Top 消费模型\n\n")
		limit := min(len(snap.TopModels), 5)
		for i := 0; i < limit; i++ {
			m := snap.TopModels[i]
			totTok := m.InputTokens + m.CacheReadTokens + m.CacheWriteTokens + m.OutputTokens
			fmt.Fprintf(&b, "%d. **%s** — %s · %d 次请求 · %s Tokens（估算缓存省 %s）\n",
				i+1, m.Key, formatUSD(m.CostMicros), m.Requests, formatTokens(totTok), formatUSD(m.EstSavingsMicros))
		}
		b.WriteString("\n")
	}

	if len(recs) > 0 {
		b.WriteString("## 智能降本建议\n\n")
		for _, r := range recs {
			fmt.Fprintf(&b, "- **[%s] %s**：%s\n", strings.ToUpper(r.Severity), r.Title, r.Detail)
		}
	}
	return b.String()
}

func (p *CostReportsPlugin) renderChargebackCSV(snap PeriodSummary) string {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{
		"period", "start_date", "end_date", "dimension", "entity_id", "display_name",
		"requests", "errors", "input_tokens", "cache_read_tokens", "output_tokens",
		"cache_hit_pct", "actual_cost_usd", "est_cache_savings_usd", "allocation_share_pct",
	})
	writeRows := func(dim string, rows []EntityCounters) {
		for _, r := range rows {
			ctxTok := r.InputTokens + r.CacheReadTokens + r.CacheWriteTokens
			hit := 0.0
			if ctxTok > 0 {
				hit = float64(r.CacheReadTokens) / float64(ctxTok) * 100
			}
			share := 0.0
			if snap.CostMicros > 0 {
				share = float64(r.CostMicros) / float64(snap.CostMicros) * 100
			} else if snap.Requests > 0 {
				share = float64(r.Requests) / float64(snap.Requests) * 100
			}
			disp := r.Key
			if dim == "group" {
				disp = p.resolveGroupAlias(r.Key)
			}
			_ = w.Write([]string{
				snap.Period,
				snap.StartDate,
				snap.EndDate,
				dim,
				r.Key,
				disp,
				fmt.Sprintf("%d", r.Requests),
				fmt.Sprintf("%d", r.Errors),
				fmt.Sprintf("%d", r.InputTokens),
				fmt.Sprintf("%d", r.CacheReadTokens),
				fmt.Sprintf("%d", r.OutputTokens),
				fmt.Sprintf("%.1f", hit),
				fmt.Sprintf("%.6f", float64(r.CostMicros)/1_000_000.0),
				fmt.Sprintf("%.6f", float64(r.EstSavingsMicros)/1_000_000.0),
				fmt.Sprintf("%.2f", share),
			})
		}
	}
	writeRows("group", snap.ByGroup)
	writeRows("api_key", snap.ByKey)
	writeRows("model", snap.TopModels)
	w.Flush()
	return buf.String()
}
