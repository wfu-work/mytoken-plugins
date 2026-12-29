package main

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

// GetPatches returns nil (cost-reports renders via native SDUI page, settings tab, and usage summary slot).
func (p *CostReportsPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return nil, nil
}

// RenderView renders the full 4-tab Cost Reports console, Settings tab, or usage.summary.cards slot.
func (p *CostReportsPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch req.Kind {
	case "slot":
		if req.SlotID == sdui.SlotUsageSummaryCards {
			return sdui.Response(p.renderUsageSlotCard()), nil
		}
		return sdui.Response(nil), nil
	case "settings":
		return sdui.Response(p.renderSettingsTab()), nil
	default:
		return sdui.Response(p.renderConsolePage()), nil
	}
}

// HandleEvent processes all interactive UI events from the Cost Reports console & settings tab.
func (p *CostReportsPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	toastMsg := ""
	toastTone := sdui.ToneSuccess

	switch ev.ActionID {
	case "select_period":
		lbl := strings.TrimSpace(asString(ev.FormValues["cr_period_label"]))
		raw := ev.FormValues["cr_period"]
		p.mu.Lock()
		switch {
		case lbl == "日报 (24h)" || asString(raw) == PeriodDaily || asString(raw) == "日报 (24h)":
			p.selectedPeriod = PeriodDaily
		case lbl == "月报 (30天)" || asString(raw) == PeriodMonthly || asString(raw) == "月报 (30天)":
			p.selectedPeriod = PeriodMonthly
		case lbl == "周报 (7天)" || asString(raw) == PeriodWeekly || asString(raw) == "周报 (7天)":
			p.selectedPeriod = PeriodWeekly
		default:
			if idx, ok := asInt(raw); ok {
				switch idx {
				case 0:
					p.selectedPeriod = PeriodDaily
				case 2:
					p.selectedPeriod = PeriodMonthly
				default:
					p.selectedPeriod = PeriodWeekly
				}
			}
		}
		p.mu.Unlock()

	case "select_tab":
		lbl := strings.TrimSpace(asString(ev.FormValues["cr_tab_label"]))
		raw := ev.FormValues["cr_tab"]
		p.mu.Lock()
		switch {
		case lbl == "团队分摊对账单" || asString(raw) == "团队分摊对账单":
			p.activeTab = 1
		case lbl == "异常监控与告警" || asString(raw) == "异常监控与告警":
			p.activeTab = 2
		case lbl == "定时推送与历史" || asString(raw) == "定时推送与历史":
			p.activeTab = 3
		case lbl == "概览与降本建议" || asString(raw) == "概览与降本建议":
			p.activeTab = 0
		default:
			if idx, ok := asInt(raw); ok && idx >= 0 && idx <= 3 {
				p.activeTab = idx
			}
		}
		p.mu.Unlock()

	case "select_export_fmt":
		lbl := strings.TrimSpace(asString(ev.FormValues["cr_export_fmt_label"]))
		raw := ev.FormValues["cr_export_fmt"]
		p.mu.Lock()
		if strings.EqualFold(lbl, "CSV 财务表格") || strings.EqualFold(asString(raw), "csv") || strings.EqualFold(asString(raw), "CSV 财务表格") {
			p.exportFormat = "csv"
		} else if idx, ok := asInt(raw); ok && idx == 1 {
			p.exportFormat = "csv"
		} else {
			p.exportFormat = "markdown"
		}
		p.mu.Unlock()

	case "generate_report":
		p.mu.RLock()
		period := p.selectedPeriod
		p.mu.RUnlock()
		item, err := p.generateAndMaybeDeliverReport(ctx, host, period, false)
		if err != nil {
			toastMsg = "生成报表失败：" + err.Error()
			toastTone = sdui.ToneDanger
		} else {
			toastMsg = "已生成并归档：" + item.Title
		}

	case "generate_and_push":
		p.mu.RLock()
		period := p.selectedPeriod
		p.mu.RUnlock()
		item, err := p.generateAndMaybeDeliverReport(ctx, host, period, true)
		if err != nil {
			toastMsg = "生成推送失败：" + err.Error()
			toastTone = sdui.ToneDanger
		} else if item.Delivered {
			toastMsg = "报表已生成并成功推送：" + item.DeliveryMsg
		} else {
			toastMsg = "报表已归档（" + item.DeliveryMsg + "）"
			toastTone = sdui.ToneWarning
		}

	case "test_webhook":
		p.mu.RLock()
		cfg := p.cfg
		p.mu.RUnlock()
		ok, msg := p.deliverWebhook(ctx, cfg, "test", "myToken 成本管家 · 连通性测试",
			"这是一条来自 **定时报表与成本管家** 插件的测试推送，当前渠道配置正常。", "info")
		p.persistState(ctx, host)
		if ok {
			toastMsg = "测试推送成功：" + msg
		} else {
			toastMsg = "测试推送失败：" + msg
			toastTone = sdui.ToneDanger
		}

	case "ack_all_anomalies":
		p.mu.Lock()
		for i := range p.anomalies {
			p.anomalies[i].Acknowledged = true
		}
		p.mu.Unlock()
		p.persistState(ctx, host)
		toastMsg = "已将全部异常告警标记为已知晓"

	case "save_alias":
		grpID := strings.TrimSpace(asString(ev.FormValues["alias_group_id"]))
		dept := strings.TrimSpace(asString(ev.FormValues["alias_dept_name"]))
		if grpID == "" {
			toastMsg = "请填写分组 ID（例如 grp-default）"
			toastTone = sdui.ToneWarning
		} else {
			p.mu.Lock()
			if p.cfg.CostCenterAliases == nil {
				p.cfg.CostCenterAliases = map[string]string{}
			}
			if dept == "" {
				delete(p.cfg.CostCenterAliases, grpID)
				toastMsg = "已清除分组 " + grpID + " 的部门别名"
			} else {
				p.cfg.CostCenterAliases[grpID] = dept
				toastMsg = fmt.Sprintf("已绑定成本中心：%s → %s", grpID, dept)
			}
			p.mu.Unlock()
			p.persistState(ctx, host)
		}

	case "save_thresholds":
		p.mu.Lock()
		if v, ok := asBool(ev.FormValues["anomaly_alert_enabled"]); ok {
			p.cfg.AnomalyAlertEnabled = v
		}
		if f, ok := asFloat(ev.FormValues["anomaly_multiplier"]); ok && f >= 1.2 && f <= 20 {
			p.cfg.AnomalyMultiplier = f
		}
		if f, ok := asFloat(ev.FormValues["anomaly_min_usd"]); ok && f >= 0 {
			p.cfg.AnomalyMinMicros = int64(math.Round(f * 1_000_000))
		}
		if n, ok := asInt(ev.FormValues["key_burst_threshold"]); ok && n >= 10 {
			p.cfg.KeyBurstThreshold = n
		}
		if f, ok := asFloat(ev.FormValues["error_rate_threshold_pct"]); ok && f >= 1 && f <= 100 {
			p.cfg.ErrorRateThresholdPct = f
		}
		p.mu.Unlock()
		p.persistState(ctx, host)
		toastMsg = "已保存异常监测阈值配置"

	case "save_delivery_config":
		p.mu.Lock()
		if v, ok := asBool(ev.FormValues["enabled"]); ok {
			p.cfg.Enabled = v
		}
		if v, ok := asBool(ev.FormValues["daily_digest_enabled"]); ok {
			p.cfg.DailyDigestEnabled = v
		}
		if v, ok := asBool(ev.FormValues["weekly_chargeback_enabled"]); ok {
			p.cfg.WeeklyChargebackEnabled = v
		}
		if ch := strings.TrimSpace(asString(ev.FormValues["channel_type"])); ch != "" {
			p.cfg.ChannelType = normalizeChannel(ch)
		}
		if u, exists := ev.FormValues["webhook_url"]; exists {
			p.cfg.WebhookURL = strings.TrimSpace(asString(u))
		}
		if sec := strings.TrimSpace(asString(ev.FormValues["signing_secret"])); sec != "" {
			p.cfg.SigningSecret = sec
		}
		if cd, ok := asInt(ev.FormValues["cooldown_seconds"]); ok && cd >= 60 {
			p.cfg.CooldownSeconds = cd
		}
		p.mu.Unlock()
		p.persistState(ctx, host)
		toastMsg = "已保存定时推送与渠道配置"

	case "open_cost_console":
		resp := sdui.Response(p.renderUsageSlotCard()).WithNavigate("ext:" + PluginID + ":console")
		return resp, nil
	}

	var root *sdui.UINode
	if strings.Contains(ev.ViewID, "settings") {
		root = p.renderSettingsTab()
	} else if strings.Contains(ev.ViewID, "slot") {
		root = p.renderUsageSlotCard()
	} else {
		root = p.renderConsolePage()
	}
	resp := sdui.Response(root)
	if toastMsg != "" {
		resp = resp.WithToast(toastMsg, toastTone)
	}
	return resp, nil
}

func (p *CostReportsPlugin) renderUsageSlotCard() *sdui.UINode {
	snap := p.buildPeriodSummary(PeriodDaily)
	recs := p.buildRecommendations(snap)
	unacked := p.countUnackedAnomalies()

	statusTxt := "异常监控正常"
	statusTone := sdui.ToneSuccess
	if unacked > 0 {
		statusTxt = fmt.Sprintf("%d 条消费异常待查看", unacked)
		statusTone = sdui.ToneDanger
	}
	adviceHint := fmt.Sprintf("今日估算缓存省 %s", formatUSD(snap.EstSavingsMicros))
	if len(recs) > 0 && recs[0].Severity == "high" {
		adviceHint = recs[0].Title
	}

	card := sdui.MesoCard("成本管家速览",
		sdui.Row(
			sdui.StatusPill(statusTxt, statusTone),
			sdui.Text(adviceHint).WithProp("muted", true),
			sdui.Spacer(0),
			sdui.Button("打开成本管家 →", "open_cost_console", sdui.ToneAccent).WithID("cr-slot-open"),
		),
	).WithID("cr-usage-slot-card")
	return &card
}

func (p *CostReportsPlugin) renderConsolePage() *sdui.UINode {
	p.mu.RLock()
	period := p.selectedPeriod
	activeTab := p.activeTab
	expFmt := p.exportFormat
	cfg := p.cfg
	anoms := append([]AnomalyEvent(nil), p.anomalies...)
	reps := append([]ReportArchiveItem(nil), p.reports...)
	dels := append([]DeliveryLogEntry(nil), p.deliveries...)
	p.mu.RUnlock()

	snap := p.buildPeriodSummary(period)
	recs := p.buildRecommendations(snap)
	unacked := 0
	for _, a := range anoms {
		if !a.Acknowledged {
			unacked++
		}
	}

	periodOpts := []string{"日报 (24h)", "周报 (7天)", "月报 (30天)"}
	selPeriodLbl := "周报 (7天)"
	if period == PeriodDaily {
		selPeriodLbl = "日报 (24h)"
	} else if period == PeriodMonthly {
		selPeriodLbl = "月报 (30天)"
	}

	tabOpts := []string{"概览与降本建议", "团队分摊对账单", "异常监控与告警", "定时推送与历史"}
	if activeTab < 0 || activeTab >= len(tabOpts) {
		activeTab = 0
	}

	// 1. Top Control Banner
	headerCard := sdui.MesoCard("定时报表与成本管家",
		sdui.Row(
			sdui.Segmented("cr_period", periodOpts, selPeriodLbl).WithAction("select_period").WithID("cr-period-seg"),
			sdui.Spacer(0),
			sdui.Button("生成报表快照", "generate_report", sdui.ToneNeutral).WithID("cr-gen-btn"),
			sdui.Button("生成并推送", "generate_and_push", sdui.ToneAccent).WithID("cr-push-btn"),
		),
	).WithID("cr-header-card").WithProp("subtitle",
		fmt.Sprintf("统计范围 %s ~ %s · 定时任务：每 15 分钟异常巡检 / 每日 09:00 日报 / 每周一 09:00 团队分摊账单", snap.StartDate, snap.EndDate))

	// 2. 4-Column Executive KPI Grid
	anomVal := "运行正常"
	anomTone := sdui.ToneSuccess
	anomSub := fmt.Sprintf("突增阈值 %.1f× · 最低 %s", cfg.AnomalyMultiplier, formatUSD(cfg.AnomalyMinMicros))
	if unacked > 0 {
		anomVal = fmt.Sprintf("%d 条未处理", unacked)
		anomTone = sdui.ToneDanger
		anomSub = "点击「异常监控与告警」核查详情"
	}
	highRecs := 0
	var totalEstSave int64
	for _, r := range recs {
		if r.Severity == "high" || r.Severity == "medium" {
			highRecs++
		}
		totalEstSave += r.EstMonthlySaveMicros
	}
	advSub := "当前成本结构健康"
	if totalEstSave > 0 {
		advSub = fmt.Sprintf("预计每月可额外省 %s", formatUSD(totalEstSave))
	}

	kpiGrid := sdui.Grid(4,
		sdui.KpiMetric("区间总费用", formatUSD(snap.CostMicros),
			fmt.Sprintf("日均 %s · 预计月 %s", formatUSD(snap.DailyAvgMicros), formatUSD(snap.ProjectedMoMicros)), sdui.ToneAccent),
		sdui.KpiMetric("Prompt 缓存估算省钱", formatUSD(snap.EstSavingsMicros),
			fmt.Sprintf("缓存命中 %.1f%% · %s 缓存读", snap.CacheHitPct, formatTokens(snap.CacheReadTokens)), sdui.ToneSuccess),
		sdui.KpiMetric("异常突增守卫", anomVal, anomSub, anomTone),
		sdui.KpiMetric("降本优化建议", fmt.Sprintf("%d 项", highRecs), advSub, sdui.ToneWarning),
	).WithProp("gap", 12).WithID("cr-kpi-grid")

	// 3. Sub-Tab Navigation
	tabBar := sdui.Row(
		sdui.Segmented("cr_tab", tabOpts, tabOpts[activeTab]).WithAction("select_tab").WithID("cr-tab-seg"),
		sdui.Spacer(0),
		sdui.StatusPill(fmt.Sprintf("已归档 %d 份报表", len(reps)), sdui.ToneNeutral),
	)

	var body sdui.UINode
	switch activeTab {
	case 1:
		body = p.renderChargebackTab(snap, expFmt)
	case 2:
		body = p.renderAnomaliesTab(snap, cfg, anoms)
	case 3:
		body = p.renderSchedulesTab(cfg, reps, dels)
	default:
		body = p.renderAdvisorOverviewTab(snap, recs)
	}

	root := sdui.Column(headerCard, kpiGrid, tabBar, body).WithProp("gap", 12).WithID("cr-console-root")
	return &root
}

func (p *CostReportsPlugin) renderAdvisorOverviewTab(snap PeriodSummary, recs []SavingsRecommendation) sdui.UINode {
	recNodes := make([]sdui.UINode, 0, len(recs))
	for _, r := range recs {
		tone := sdui.ToneNeutral
		sevLbl := "健康提示"
		switch r.Severity {
		case "high":
			tone = sdui.ToneDanger
			sevLbl = "高收益优化"
		case "medium":
			tone = sdui.ToneWarning
			sevLbl = "建议优化"
		}
		headerRow := sdui.Row(
			sdui.StatusPill(sevLbl, tone),
			sdui.Text(r.Title).WithProp("weight", "semibold"),
			sdui.Spacer(0),
		)
		if r.EstMonthlySaveMicros > 0 {
			headerRow = headerRow.WithChildren(sdui.StatusPill("预计月省 "+formatUSD(r.EstMonthlySaveMicros), sdui.ToneSuccess))
		}
		recNodes = append(recNodes, sdui.InsetGroup("",
			headerRow,
			sdui.Text(r.Detail).WithProp("muted", true),
		))
	}
	advisorCard := sdui.MesoCard("智能降本优化建议", recNodes...).WithID("cr-advisor-card")

	// Top Models & Top Keys table
	cols := []sdui.TableColumnSpec{
		{ID: "model", TitleZh: "模型", TitleEn: "Model", Renderer: "text"},
		{ID: "reqs", TitleZh: "请求 / 异常", TitleEn: "Req / Err", Width: 96, Renderer: "text"},
		{ID: "tokens", TitleZh: "总 Tokens", TitleEn: "Tokens", Width: 88, Renderer: "text"},
		{ID: "cache", TitleZh: "缓存命中", TitleEn: "Cache %", Width: 80, Renderer: "text"},
		{ID: "saved", TitleZh: "估算省钱", TitleEn: "Est. Saved", Width: 92, Renderer: "text"},
		{ID: "cost", TitleZh: "实际费用", TitleEn: "Cost", Width: 92, Renderer: "text"},
	}
	rows := make([]map[string]any, 0, len(snap.TopModels))
	for i, m := range snap.TopModels {
		if i >= 10 {
			break
		}
		totTok := m.InputTokens + m.CacheReadTokens + m.CacheWriteTokens + m.OutputTokens
		ctxTok := m.InputTokens + m.CacheReadTokens + m.CacheWriteTokens
		hitStr := "—"
		if ctxTok > 0 {
			hitStr = fmt.Sprintf("%.1f%%", float64(m.CacheReadTokens)/float64(ctxTok)*100)
		}
		rows = append(rows, map[string]any{
			"model":  m.Key,
			"reqs":   fmt.Sprintf("%d / %d", m.Requests, m.Errors),
			"tokens": formatTokens(totTok),
			"cache":  hitStr,
			"saved":  formatUSD(m.EstSavingsMicros),
			"cost":   formatUSD(m.CostMicros),
		})
	}
	modelsCard := sdui.MesoCard("模型成本与缓存收益排行",
		sdui.DataTable(cols, rows),
	).WithID("cr-models-table-card")

	return sdui.Column(advisorCard, modelsCard).WithProp("gap", 12)
}

func (p *CostReportsPlugin) renderChargebackTab(snap PeriodSummary, expFmt string) sdui.UINode {
	cols := []sdui.TableColumnSpec{
		{ID: "group", TitleZh: "分组 / 成本中心", TitleEn: "Cost Center", Renderer: "text"},
		{ID: "reqs", TitleZh: "请求数", TitleEn: "Requests", Width: 80, Renderer: "text"},
		{ID: "tokens", TitleZh: "总 Tokens", TitleEn: "Tokens", Width: 90, Renderer: "text"},
		{ID: "cache", TitleZh: "缓存率", TitleEn: "Cache %", Width: 76, Renderer: "text"},
		{ID: "cost", TitleZh: "分摊费用", TitleEn: "Allocated Cost", Width: 92, Renderer: "text"},
		{ID: "share", TitleZh: "费用占比", TitleEn: "Share", Width: 80, Renderer: "text"},
	}
	rows := make([]map[string]any, 0, len(snap.ByGroup))
	for _, g := range snap.ByGroup {
		totTok := g.InputTokens + g.CacheReadTokens + g.CacheWriteTokens + g.OutputTokens
		ctxTok := g.InputTokens + g.CacheReadTokens + g.CacheWriteTokens
		hit := 0.0
		if ctxTok > 0 {
			hit = float64(g.CacheReadTokens) / float64(ctxTok) * 100
		}
		share := 0.0
		if snap.CostMicros > 0 {
			share = float64(g.CostMicros) / float64(snap.CostMicros) * 100
		} else if snap.Requests > 0 {
			share = float64(g.Requests) / float64(snap.Requests) * 100
		}
		rows = append(rows, map[string]any{
			"group":  p.resolveGroupAlias(g.Key),
			"reqs":   fmt.Sprintf("%d", g.Requests),
			"tokens": formatTokens(totTok),
			"cache":  fmt.Sprintf("%.1f%%", hit),
			"cost":   formatUSD(g.CostMicros),
			"share":  fmt.Sprintf("%.1f%%", share),
		})
	}

	tableCard := sdui.MesoCard("团队分组成本分摊表 (Chargeback)",
		sdui.DataTable(cols, rows),
		sdui.Divider(),
		sdui.Row(
			sdui.Input("alias_group_id", "分组 ID（如 grp-default）", "").WithProp("grow", true),
			sdui.Input("alias_dept_name", "部门/成本中心备注（如 研发部-AI 平台）", "").WithProp("grow", true),
			sdui.Button("绑定部门备注", "save_alias", sdui.ToneNeutral).WithID("cr-save-alias"),
		),
	).WithID("cr-chargeback-table-card")

	// Exportable Markdown / CSV statement preview
	fmtOpts := []string{"Markdown 账单", "CSV 财务表格"}
	selFmt := "Markdown 账单"
	content := p.renderMarkdownReport(snap, p.buildRecommendations(snap))
	lang := "markdown"
	if expFmt == "csv" {
		selFmt = "CSV 财务表格"
		content = p.renderChargebackCSV(snap)
		lang = "csv"
	}

	exportCard := sdui.MesoCard("财务对账单导出预览",
		sdui.Row(
			sdui.Segmented("cr_export_fmt", fmtOpts, selFmt).WithAction("select_export_fmt").WithID("cr-expfmt-seg"),
			sdui.Spacer(0),
			sdui.StatusPill(fmt.Sprintf("HTTP: /api/v1/plugins/%s/http/chargeback.csv?period=%s", PluginID, snap.Period), sdui.ToneNeutral),
		),
		sdui.UINode{
			ID:      "cr-export-preview",
			Kind:    sdui.NodeCodeEditor,
			BindKey: "cr_export_content",
			Props: map[string]any{
				"value":     content,
				"language":  lang,
				"height":    240,
				"read_only": true,
			},
		},
	).WithID("cr-export-card")

	return sdui.Column(tableCard, exportCard).WithProp("gap", 12)
}

func (p *CostReportsPlugin) renderAnomaliesTab(snap PeriodSummary, cfg CostReportConfig, anoms []AnomalyEvent) sdui.UINode {
	baselineTxt := "暂无 7 日基线"
	ratioPct := 0.0
	if snap.HourlyBaseline > 0 {
		baselineTxt = fmt.Sprintf("%s/h（触发线 %s/h）",
			formatUSD(snap.HourlyBaseline),
			formatUSD(int64(float64(snap.HourlyBaseline)*cfg.AnomalyMultiplier)))
		ratioPct = math.Min(100.0, float64(snap.CurrentHourCost)/(float64(snap.HourlyBaseline)*cfg.AnomalyMultiplier)*100.0)
	}

	watchCard := sdui.MesoCard("实时 7 日滚动基线监测",
		sdui.KeyValueRow("当前小时消费", fmt.Sprintf("%s（%d 次请求）", formatUSD(snap.CurrentHourCost), snap.CurrentHourReqs)),
		sdui.KeyValueRow("7 日小时均线", baselineTxt),
		sdui.QuotaProgress("小时消费水位（相对突增触发线）", baselineTxt, fmt.Sprintf("%.0f%%", ratioPct), ratioPct, 0),
	).WithID("cr-baseline-card")

	// Threshold settings card
	cfgCard := sdui.MesoCard("异常突增规则阈值",
		sdui.SettingRow("启用异常实时告警", "触发规则时通过下方推送渠道立即通知（含冷却防轰炸）",
			sdui.Switch("anomaly_alert_enabled", cfg.AnomalyAlertEnabled)),
		sdui.SettingRow("小时消费突增倍数", "当前小时消费超过 7 日均线的该倍数即报警（如 3.0）",
			sdui.Input("anomaly_multiplier", "3.0", fmt.Sprintf("%.1f", cfg.AnomalyMultiplier))),
		sdui.SettingRow("最低触发金额 (USD)", "低于此金额时不报警，避免低流量测试误报",
			sdui.Input("anomaly_min_usd", "0.50", fmt.Sprintf("%.2f", float64(cfg.AnomalyMinMicros)/1_000_000.0))),
		sdui.SettingRow("单 Key 小时刷量阈值 (次)", "识别脚本死循环或异常并发调用",
			sdui.Input("key_burst_threshold", "200", strconv.Itoa(cfg.KeyBurstThreshold))),
		sdui.SettingRow("异常错误率告警阈值 (%)", "单小时错误 ≥ 10 次且错误率超过该百分比",
			sdui.Input("error_rate_threshold_pct", "25", fmt.Sprintf("%.0f", cfg.ErrorRateThresholdPct))),
		sdui.Row(
			sdui.Spacer(0),
			sdui.Button("保存检测阈值", "save_thresholds", sdui.ToneAccent).WithID("cr-save-thresh"),
		),
	).WithID("cr-thresh-card")

	// Anomaly history table
	cols := []sdui.TableColumnSpec{
		{ID: "time", TitleZh: "时间", TitleEn: "Time", Width: 118, Renderer: "text"},
		{ID: "severity", TitleZh: "级别", TitleEn: "Severity", Width: 72, Renderer: "text"},
		{ID: "title", TitleZh: "异常摘要", TitleEn: "Summary", Renderer: "text"},
		{ID: "compare", TitleZh: "基线 → 当前", TitleEn: "Baseline → Actual", Width: 150, Renderer: "text"},
		{ID: "state", TitleZh: "状态", TitleEn: "Status", Width: 74, Renderer: "text"},
	}
	rows := make([]map[string]any, 0, len(anoms))
	for _, a := range anoms {
		st := "待处理"
		if a.Acknowledged {
			st = "已知晓"
		}
		rows = append(rows, map[string]any{
			"time":     a.Timestamp.Local().Format("01-02 15:04"),
			"severity": strings.ToUpper(a.Severity),
			"title":    a.Title,
			"compare":  fmt.Sprintf("%s → %s", nonEmpty(a.BaselineText, "—"), nonEmpty(a.ActualText, "—")),
			"state":    st,
		})
	}
	histCard := sdui.MesoCard("近期异常检测记录",
		sdui.Row(
			sdui.Text(fmt.Sprintf("共记录 %d 条历史异常", len(anoms))).WithProp("muted", true),
			sdui.Spacer(0),
			sdui.Button("全部标记已知晓", "ack_all_anomalies", sdui.ToneNeutral).WithID("cr-ack-all"),
		),
		sdui.DataTable(cols, rows),
	).WithID("cr-anom-history-card")

	return sdui.Column(watchCard, cfgCard, histCard).WithProp("gap", 12)
}

func (p *CostReportsPlugin) renderSchedulesTab(cfg CostReportConfig, reps []ReportArchiveItem, dels []DeliveryLogEntry) sdui.UINode {
	chOpts := []string{ChannelFeishu, ChannelDingTalk, ChannelWeCom, ChannelSlack, ChannelDiscord, ChannelWebhook}
	schedCard := sdui.MesoCard("定时推送计划与渠道配置",
		sdui.SettingRow("启用成本管家推送", "关闭后仍持续本地统计与归档，但不外发 Webhook",
			sdui.Switch("enabled", cfg.Enabled)),
		sdui.SettingRow("每日成本日报（每日 09:00）", "汇总前 24h 消费、缓存省钱、Top 模型与降本建议",
			sdui.Switch("daily_digest_enabled", cfg.DailyDigestEnabled)),
		sdui.SettingRow("每周分摊对账单（每周一 09:00）", "汇总过去 7 天团队分组分摊明细与预测月消费",
			sdui.Switch("weekly_chargeback_enabled", cfg.WeeklyChargebackEnabled)),
		sdui.SettingRow("推送目标渠道", "自动按各平台卡片 / Markdown 协议格式化",
			sdui.Select("channel_type", chOpts, cfg.ChannelType)),
		sdui.SettingRow("Webhook 地址", "粘贴飞书/钉钉/企业微信/Slack/Discord 机器人 Webhook",
			sdui.Input("webhook_url", "https://open.feishu.cn/open-apis/bot/v2/hook/...", cfg.WebhookURL)),
		sdui.SettingRow("HMAC 签名密钥（可选）", "飞书/钉钉开启加签安全校验时填写；留空保持原密钥",
			sdui.SecretInput("signing_secret", "留空表示不修改")),
		sdui.SettingRow("告警防轰炸冷却 (秒)", "同类异常在冷却期内只推送一次",
			sdui.Input("cooldown_seconds", "1800", strconv.Itoa(cfg.CooldownSeconds))),
		sdui.Row(
			sdui.Spacer(0),
			sdui.Button("发送测试推送", "test_webhook", sdui.ToneNeutral).WithID("cr-test-wh"),
			sdui.Button("保存推送配置", "save_delivery_config", sdui.ToneAccent).WithID("cr-save-deliv"),
		),
	).WithID("cr-sched-cfg-card")

	// Report Archive Table
	repCols := []sdui.TableColumnSpec{
		{ID: "time", TitleZh: "生成时间", TitleEn: "Generated", Width: 118, Renderer: "text"},
		{ID: "period", TitleZh: "类型", TitleEn: "Period", Width: 76, Renderer: "text"},
		{ID: "title", TitleZh: "报表标题", TitleEn: "Title", Renderer: "text"},
		{ID: "cost", TitleZh: "费用 / 省钱", TitleEn: "Cost / Saved", Width: 132, Renderer: "text"},
		{ID: "status", TitleZh: "投递状态", TitleEn: "Delivery", Width: 120, Renderer: "text"},
	}
	repRows := make([]map[string]any, 0, len(reps))
	for _, r := range reps {
		repRows = append(repRows, map[string]any{
			"time":   r.GeneratedAt.Local().Format("01-02 15:04"),
			"period": r.Period,
			"title":  r.Title,
			"cost":   fmt.Sprintf("%s / 省 %s", formatUSD(r.TotalCost), formatUSD(r.EstSavings)),
			"status": nonEmpty(r.DeliveryMsg, "已归档"),
		})
	}
	archiveCard := sdui.MesoCard("历史报表归档",
		sdui.DataTable(repCols, repRows),
	).WithID("cr-archive-card")

	// Recent Delivery Logs
	delCols := []sdui.TableColumnSpec{
		{ID: "time", TitleZh: "时间", TitleEn: "Time", Width: 118, Renderer: "text"},
		{ID: "channel", TitleZh: "渠道", TitleEn: "Channel", Width: 82, Renderer: "text"},
		{ID: "kind", TitleZh: "类型", TitleEn: "Kind", Width: 76, Renderer: "text"},
		{ID: "title", TitleZh: "标题", TitleEn: "Title", Renderer: "text"},
		{ID: "status", TitleZh: "结果", TitleEn: "Result", Width: 110, Renderer: "text"},
	}
	delRows := make([]map[string]any, 0, len(dels))
	for _, d := range dels {
		delRows = append(delRows, map[string]any{
			"time":    d.Timestamp.Local().Format("01-02 15:04"),
			"channel": d.Channel,
			"kind":    d.Kind,
			"title":   d.Title,
			"status":  fmt.Sprintf("%s (%s)", d.Status, d.Detail),
		})
	}
	delivCard := sdui.MesoCard("Webhook 投递日志",
		sdui.DataTable(delCols, delRows),
	).WithID("cr-deliv-log-card")

	return sdui.Column(schedCard, archiveCard, delivCard).WithProp("gap", 12)
}

func (p *CostReportsPlugin) renderSettingsTab() *sdui.UINode {
	p.mu.RLock()
	cfg := p.cfg
	p.mu.RUnlock()

	chOpts := []string{ChannelFeishu, ChannelDingTalk, ChannelWeCom, ChannelSlack, ChannelDiscord, ChannelWebhook}
	card := sdui.MesoCard("定时报表与成本管家设置",
		sdui.SettingRow("启用成本推送服务", "控制日报、周报与异常突增 Webhook 自动外发",
			sdui.Switch("enabled", cfg.Enabled)),
		sdui.SettingRow("每日日报 (09:00)", "每天早上自动汇总过去 24 小时费用与降本建议",
			sdui.Switch("daily_digest_enabled", cfg.DailyDigestEnabled)),
		sdui.SettingRow("每周团队分摊账单 (周一 09:00)", "自动发送按分组归集的团队分摊费用表",
			sdui.Switch("weekly_chargeback_enabled", cfg.WeeklyChargebackEnabled)),
		sdui.SettingRow("推送渠道", "支持飞书、钉钉、企业微信、Slack、Discord 与通用 Webhook",
			sdui.Select("channel_type", chOpts, cfg.ChannelType)),
		sdui.SettingRow("Webhook URL", "目标接收地址",
			sdui.Input("webhook_url", "https://...", cfg.WebhookURL)),
		sdui.Row(
			sdui.Spacer(0),
			sdui.Button("发送测试", "test_webhook", sdui.ToneNeutral).WithID("cr-set-test"),
			sdui.Button("保存设置", "save_delivery_config", sdui.ToneAccent).WithID("cr-set-save"),
		),
	).WithID("cr-settings-root")
	return &card
}
