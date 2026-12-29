package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

var poolStrategyOptions = []string{
	"会话粘性 + 低占用优先",
	"最低 5h 占用优先",
	"加权轮询",
}

var poolStrategyShortOptions = []string{
	"会话粘性",
	"最低 5h",
	"加权轮询",
}

var poolStrategyKeys = []string{
	StrategyStickyLow,
	StrategyLowestQuota,
	StrategyRoundRobin,
}

var exportFormatOptions = []string{
	"Sub2API 格式 (sub2api-data v1)",
	"通用 JSON 数组",
}

var exportFormatKeys = []string{
	ExportFormatSub2API,
	ExportFormatGeneric,
}

var groupToneOptions = []sdui.SelectOption{
	{Value: "neutral", Label: "默认灰"},
	{Value: "accent", Label: "强调蓝"},
	{Value: "success", Label: "健康绿"},
	{Value: "warning", Label: "预警琥珀"},
}

func strategyIndex(key string) int {
	for i, k := range poolStrategyKeys {
		if k == key {
			return i
		}
	}
	return 0
}

func resolveStrategySelection(raw any, fallback string) string {
	switch v := raw.(type) {
	case int:
		if v >= 0 && v < len(poolStrategyKeys) {
			return poolStrategyKeys[v]
		}
	case float64:
		idx := int(v)
		if idx >= 0 && idx < len(poolStrategyKeys) {
			return poolStrategyKeys[idx]
		}
	case string:
		s := strings.TrimSpace(v)
		if idx, err := strconv.Atoi(s); err == nil && idx >= 0 && idx < len(poolStrategyKeys) {
			return poolStrategyKeys[idx]
		}
		for i, lbl := range poolStrategyOptions {
			if s == lbl || s == poolStrategyShortOptions[i] || s == poolStrategyKeys[i] {
				return poolStrategyKeys[i]
			}
		}
	}
	return nonEmpty(fallback, StrategyStickyLow)
}

func exportFormatIndex(key string) int {
	for i, k := range exportFormatKeys {
		if k == key {
			return i
		}
	}
	return 0
}

func resolveExportFormatSelection(raw any, fallback string) string {
	switch v := raw.(type) {
	case int:
		if v >= 0 && v < len(exportFormatKeys) {
			return exportFormatKeys[v]
		}
	case float64:
		idx := int(v)
		if idx >= 0 && idx < len(exportFormatKeys) {
			return exportFormatKeys[idx]
		}
	case string:
		s := strings.TrimSpace(v)
		if idx, err := strconv.Atoi(s); err == nil && idx >= 0 && idx < len(exportFormatKeys) {
			return exportFormatKeys[idx]
		}
		for i, lbl := range exportFormatOptions {
			if s == lbl || s == exportFormatKeys[i] {
				return exportFormatKeys[i]
			}
		}
	}
	return nonEmpty(fallback, ExportFormatSub2API)
}

func sduiToneFromString(raw string) sdui.Tone {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "accent":
		return sdui.ToneAccent
	case "success":
		return sdui.ToneSuccess
	case "warning":
		return sdui.ToneWarning
	case "danger":
		return sdui.ToneDanger
	default:
		return sdui.ToneNeutral
	}
}

func buildGroupSelectOptions(groups []PoolGroup, counts map[string]int, includeCreate bool) []sdui.SelectOption {
	opts := make([]sdui.SelectOption, 0, len(groups)+1)
	for _, g := range groups {
		lbl := g.Name
		if lbl == "" || strings.EqualFold(lbl, g.Tag) {
			lbl = g.Tag
		} else {
			lbl = fmt.Sprintf("%s (%s)", g.Name, g.Tag)
		}
		if cnt := counts[g.Tag]; cnt > 0 {
			lbl = fmt.Sprintf("%s · %d", lbl, cnt)
		}
		opts = append(opts, sdui.SelectOption{Value: g.Tag, Label: lbl})
	}
	if includeCreate {
		opts = append(opts, sdui.SelectOption{Value: groupSelCreate, Label: "+ 新建分组..."})
	}
	return opts
}

func buildProxySelectOptions(hostProxies []sidecar.ProxyDescriptor) []sdui.SelectOption {
	opts := make([]sdui.SelectOption, 0, len(hostProxies)+2)
	opts = append(opts, sdui.SelectOption{Value: proxySelDirect, Label: "直连（不走独立代理）"})
	for _, hp := range hostProxies {
		status := "可用"
		if !hp.Healthy {
			status = "异常"
		} else if hp.LatencyMs > 0 {
			status = fmt.Sprintf("%dms", hp.LatencyMs)
		}
		name := nonEmpty(hp.Name, hp.Host)
		lbl := fmt.Sprintf("%s (%s://%s:%d · %s)", name, hp.Scheme, hp.Host, hp.Port, status)
		opts = append(opts, sdui.SelectOption{
			Value: proxySelIDPrefix + hp.ID,
			Label: lbl,
		})
	}
	opts = append(opts, sdui.SelectOption{Value: proxySelCustom, Label: "自定义代理 URL..."})
	return opts
}

func formatProxyDisplayLabel(proxyID, proxyURL string, hostProxyMap map[string]sidecar.ProxyDescriptor) string {
	if id := strings.TrimSpace(proxyID); id != "" {
		if hp, ok := hostProxyMap[id]; ok {
			return nonEmpty(hp.Name, fmt.Sprintf("%s://%s:%d", hp.Scheme, hp.Host, hp.Port))
		}
		return "代理 " + shortSuffix(id, 6)
	}
	if strings.TrimSpace(proxyURL) != "" {
		return "自定义代理"
	}
	return ""
}

func (p *Plugin) renderPoolPage(ctx context.Context) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	accts := p.listPoolAccounts(ctx, host, "", "")
	groups := p.listPoolGroups(ctx, host)
	hostProxies := p.listHostProxies(ctx, host)
	_, vaultBacked := p.ensurePoolCipherKey(ctx, host)
	now := p.nowFn()

	groupMap := make(map[string]PoolGroup, len(groups))
	groupCounts := make(map[string]int, len(groups))
	for _, g := range groups {
		groupMap[g.Tag] = g
	}
	for _, a := range accts {
		groupCounts[normalizePoolTag(a.PoolTag)]++
	}
	hostProxyMap := make(map[string]sidecar.ProxyDescriptor, len(hostProxies))
	for _, hp := range hostProxies {
		hostProxyMap[hp.ID] = hp
	}

	p.mu.RLock()
	strategy := nonEmpty(p.poolStrategy, StrategyStickyLow)
	threshold := p.failoverThreshold
	if threshold <= 0 {
		threshold = 95
	}
	pkce := p.pkceSession
	pkceTag := nonEmpty(p.pkceDraftTag, "default")
	pkceProxySel := nonEmpty(p.pkceDraftProxySel, proxySelDirect)
	pkceCustomProxy := p.pkceDraftCustomProxy
	if pkce != nil {
		pkceTag = nonEmpty(pkce.PoolTag, "default")
		pkceProxySel, pkceCustomProxy = proxySelectionFromAccount(pkce.ProxyID, pkce.ProxyURL)
	}

	showImport := p.showImportDrawer
	importFiles := append([]sdui.PickedFile(nil), p.importFiles...)
	importResetSeq := p.importResetSeq
	impLabel := p.importDraftLabel
	impTag := nonEmpty(p.importDraftTag, "default")
	impWeight := nonEmpty(p.importDraftWeight, "10")
	impProxySel := nonEmpty(p.importDraftProxySel, proxySelDirect)
	impProxy := p.importDraftProxy
	impPayload := p.importDraftPayload
	impNewGrpTag := p.importNewGroupTag
	impNewGrpName := p.importNewGroupName

	showGroups := p.showGroupDrawer
	editGrpTag := p.editingGroupTag
	grpDraftTag := p.groupDraftTag
	grpDraftName := p.groupDraftName
	grpDraftDesc := p.groupDraftDesc
	grpDraftProxySel := nonEmpty(p.groupDraftProxySel, proxySelDirect)
	grpDraftCustomProxy := p.groupDraftCustomProxy
	grpDraftTone := nonEmpty(p.groupDraftTone, "accent")

	filterTag := strings.TrimSpace(p.filterGroupTag)
	filterStatus := strings.TrimSpace(p.filterStatus)
	showExport := p.showExportPanel
	exportFmt := nonEmpty(p.exportFormat, ExportFormatSub2API)
	exportIncludeProxies := p.exportIncludeProxies
	selectedMap := make(map[string]bool, len(p.selectedExportIDs))
	for id, sel := range p.selectedExportIDs {
		if sel {
			selectedMap[id] = true
		}
	}

	editingID := p.editingAcctID
	editTag := nonEmpty(p.editDraftTag, "default")
	editProxySel := nonEmpty(p.editDraftProxySel, proxySelDirect)
	editCustomProxy := p.editDraftCustomProxy
	editNewGrpTag := p.editNewGroupTag
	editNewGrpName := p.editNewGroupName
	p.mu.RUnlock()

	if len(accts) == 0 {
		showExport = false
	}
	if filterTag != "" {
		if _, ok := groupMap[filterTag]; !ok {
			filterTag = ""
		}
	}

	var healthyCount, unavailableCount, disabledCount, proxyBoundCount, inFlightTotal int
	var sumPrimaryPct float64
	var totalReqs, totalTokens int64
	selectedCount := 0
	for _, a := range accts {
		if selectedMap[a.ID] {
			selectedCount++
		}
		totalReqs += a.TotalRequests
		totalTokens += a.TotalTokens
		inFlightTotal += a.InFlight
		if formatProxyDisplayLabel(a.ProxyID, a.ProxyURL, hostProxyMap) != "" {
			proxyBoundCount++
		}
		st := classifyPoolAccountStatus(a, now)
		switch st.Code {
		case "disabled":
			disabledCount++
		case "unavailable":
			unavailableCount++
		default:
			if st.Available {
				healthyCount++
				sumPrimaryPct += a.PrimaryUsedPct
			} else {
				unavailableCount++
			}
		}
	}
	avgPct := 0.0
	if healthyCount > 0 {
		avgPct = sumPrimaryPct / float64(healthyCount)
	}
	avgPill := "充裕"
	avgTone := sdui.ToneSuccess
	if healthyCount == 0 {
		avgPill = "空载"
		avgTone = sdui.ToneNeutral
	} else if avgPct >= 90 {
		avgPill = "紧张"
		avgTone = sdui.ToneDanger
	} else if avgPct >= 75 {
		avgPill = "偏高"
		avgTone = sdui.ToneWarning
	}

	vaultValue := "本地密文"
	vaultPill := "AES-256"
	vaultTone := sdui.ToneWarning
	if vaultBacked {
		vaultValue = "Vault"
		vaultTone = sdui.ToneSuccess
	}
	vaultSub := fmt.Sprintf("%d 个分组 · %d 个代理绑定", len(groups), proxyBoundCount)

	availPill := "空池"
	availTone := sdui.ToneNeutral
	headerSummary := "待添加订阅账号"
	headerSummaryTone := sdui.ToneNeutral
	if len(accts) > 0 {
		switch {
		case healthyCount > 0 && unavailableCount == 0:
			availPill = "健康"
			availTone = sdui.ToneSuccess
			headerSummary = fmt.Sprintf("● %d 个账号健康就绪", healthyCount)
			headerSummaryTone = sdui.ToneSuccess
		case healthyCount > 0 && unavailableCount > 0:
			availPill = fmt.Sprintf("%d 异常", unavailableCount)
			availTone = sdui.ToneWarning
			headerSummary = fmt.Sprintf("● %d 可用 · %d 不可用", healthyCount, unavailableCount)
			headerSummaryTone = sdui.ToneWarning
		case unavailableCount > 0:
			availPill = "不可用"
			availTone = sdui.ToneDanger
			headerSummary = fmt.Sprintf("● %d 个账号不可用", unavailableCount)
			headerSummaryTone = sdui.ToneDanger
		case disabledCount == len(accts):
			availPill = "全禁用"
			availTone = sdui.ToneNeutral
			headerSummary = fmt.Sprintf("已全部禁用 (%d)", disabledCount)
			headerSummaryTone = sdui.ToneNeutral
		}
	}

	groupOptsWithCreate := buildGroupSelectOptions(groups, groupCounts, true)
	groupOptsPlain := buildGroupSelectOptions(groups, groupCounts, false)
	proxyOpts := buildProxySelectOptions(hostProxies)

	var sections []sdui.UINode

	// 1. Native-Grade Page Action Header (replaces raw plugin slug + bulky prose card)
	pageHeader := sdui.Row(
		sdui.Column(
			sdui.Row(
				sdui.Text("OpenAI / ChatGPT 订阅号池").WithProp("size", 15.5).WithProp("weight", 600),
				sdui.StatusPill(headerSummary, headerSummaryTone),
			).WithProp("gap", 8).WithProp("align", "center").WithProp("wrap", true),
			sdui.Text("直连 Codex Responses · 多账号 5h/7d 额度均衡调度 · 401 自动续期 / 429 自动瞬切").
				WithProp("size", 11.5).WithProp("muted", true),
		).WithProp("gap", 3).WithProp("grow", true),
		sdui.Row(
			sdui.Button("+ 登录 OpenAI", "pool_start_pkce", sdui.ToneAccent).WithID("pool-btn-pkce"),
			sdui.Button("导入账号", "pool_toggle_import", func() sdui.Tone {
				if showImport {
					return sdui.ToneAccent
				}
				return sdui.ToneNeutral
			}()).WithID("pool-btn-import"),
			sdui.Button(fmt.Sprintf("分组管理 (%d)", len(groups)), "pool_toggle_groups", func() sdui.Tone {
				if showGroups {
					return sdui.ToneAccent
				}
				return sdui.ToneNeutral
			}()).WithID("pool-btn-groups"),
			sdui.Button(func() string {
				if showExport {
					return fmt.Sprintf("退出导出 (%d)", selectedCount)
				}
				return "导出"
			}(), "pool_toggle_export", func() sdui.Tone {
				if showExport {
					return sdui.ToneAccent
				}
				return sdui.ToneNeutral
			}()).WithID("pool-btn-export"),
			sdui.Button("本机 auth.json", "pool_import_local", sdui.ToneNeutral).WithID("pool-btn-local"),
			sdui.Button("全部探测", "pool_probe_all", sdui.ToneNeutral).WithID("pool-btn-probe-all"),
		).WithProp("gap", 7).WithProp("align", "center").WithProp("wrap", true),
	).WithID("oauth-pool-toolbar").WithProp("gap", 12).WithProp("align", "center").WithProp("justify", "between").WithProp("wrap", true)
	sections = append(sections, pageHeader)

	// 2. Compact 4-Column KPI Strip (crisp numbers + top-right semantic pills, zero truncation)
	kpiGrid := sdui.Grid(4,
		sdui.KpiMetric(
			"在池可用账号",
			fmt.Sprintf("%d / %d", healthyCount, len(accts)),
			fmt.Sprintf("可用 %d · 不可用 %d · 已禁用 %d", healthyCount, unavailableCount, disabledCount),
			availTone,
		).WithProp("delta", availPill).WithProp("delta_tone", string(availTone)),
		sdui.KpiMetric(
			"池均 5h 负载",
			fmt.Sprintf("%.1f%%", avgPct),
			fmt.Sprintf("超过 %.0f%% 自动切换备用号", threshold),
			avgTone,
		).WithProp("delta", avgPill).WithProp("delta_tone", string(avgTone)),
		sdui.KpiMetric(
			"累计承接请求",
			fmt.Sprintf("%d", totalReqs),
			fmt.Sprintf("累计消耗 %s Tokens", formatCompactTokens(totalTokens)),
			func() sdui.Tone {
				if inFlightTotal > 0 {
					return sdui.ToneAccent
				}
				return sdui.ToneNeutral
			}(),
		).WithProp("delta", fmt.Sprintf("%d 在途", inFlightTotal)),
		sdui.KpiMetric(
			"凭据静态保护",
			vaultValue,
			vaultSub,
			vaultTone,
		).WithProp("delta", vaultPill).WithProp("delta_tone", string(vaultTone)),
	).WithID("oauth-pool-kpi-grid").WithProp("gap", 10)
	sections = append(sections, kpiGrid)

	stratIdx := strategyIndex(strategy)

	// 3. Active Browser OAuth PKCE Login Session Card
	if pkce != nil {
		var pkceChildren []sdui.UINode
		if pkce.Completed {
			pkceChildren = append(pkceChildren,
				sdui.StatusPill("授权已完成 · "+pkce.CompletedAcct, sdui.ToneSuccess),
				sdui.Row(
					sdui.Button("继续登录下一个账号", "pool_start_pkce", sdui.ToneAccent),
					sdui.Button("关闭提示", "pool_cancel_pkce", sdui.ToneNeutral),
				).WithProp("gap", 8),
			)
		} else {
			listenerBadge := sdui.StatusPill("本机回调监听中: http://"+pkce.ListenAddr+"/auth/callback", sdui.ToneSuccess)
			if !pkce.ListenerActive {
				listenerBadge = sdui.StatusPill("端口 "+pkce.ListenAddr+" 未监听（可使用下方手动粘贴回调链接完成）", sdui.ToneWarning)
			}
			pkceGroupName := pkceTag
			if g, ok := groupMap[pkceTag]; ok && g.Name != "" {
				pkceGroupName = g.Name
			}
			pkceChildren = append(pkceChildren,
				sdui.Row(
					listenerBadge,
					sdui.Badge("PKCE S256", sdui.ToneAccent),
					sdui.Badge("目标分组: "+pkceGroupName, sdui.ToneNeutral),
				).WithProp("gap", 8).WithProp("wrap", true),
				sdui.Row(
					sdui.SelectWithOptions("pkce_tag", groupOptsPlain, pkceTag).
						WithID("pool-pkce-tag-sel").
						WithProp("label", "登录入池分组").
						WithProp("label_top", true).
						WithProp("grow", true).
						WithAction("pool_pkce_target_changed"),
					sdui.SelectWithOptions("pkce_proxy_sel", proxyOpts, pkceProxySel).
						WithID("pool-pkce-proxy-sel").
						WithProp("label", "账号出口代理").
						WithProp("label_top", true).
						WithProp("grow", true).
						WithAction("pool_pkce_target_changed"),
				).WithProp("gap", 10),
			)
			if pkceProxySel == proxySelCustom {
				pkceChildren = append(pkceChildren,
					sdui.Input("pkce_custom_proxy", "http://127.0.0.1:7890 或 socks5://...", pkceCustomProxy).
						WithID("pool-pkce-custom-proxy").
						WithProp("label", "自定义代理 URL").
						WithProp("grow", true).
						WithAction("pool_pkce_target_changed"),
				)
			}
			pkceChildren = append(pkceChildren,
				sdui.Text("第 1 步：点击下方链接在系统浏览器中登录你的 OpenAI / ChatGPT 账号并授权。桌面端登录完成后会自动回调入池；如为远程/Docker 部署，请复制浏览器最终跳转的地址栏 URL 粘贴到下方。").
					WithProp("muted", true),
				sdui.ExternalLink("打开 OpenAI 官方 OAuth 授权页（浏览器登录）", pkce.AuthorizeURL).WithID("pool-pkce-link"),
				sdui.Input("pkce_callback_url", "远程/手动兜底：粘贴完整回调地址 http://localhost:1455/auth/callback?code=...&state=...", "").
					WithID("pool-pkce-callback-input").
					WithProp("label", "手动回调 URL（可选）").
					WithProp("grow", true),
				sdui.Row(
					sdui.Button("检测本机回调结果", "pool_check_pkce", sdui.ToneAccent).WithID("pool-btn-pkce-check"),
					sdui.Button("提交粘贴的回调 URL", "pool_complete_pkce_url", sdui.ToneNeutral).WithID("pool-btn-pkce-submit"),
					sdui.Button("取消本次登录", "pool_cancel_pkce", sdui.ToneNeutral).WithID("pool-btn-pkce-cancel"),
				).WithProp("gap", 8).WithProp("wrap", true),
			)
			if pkce.LastError != "" {
				pkceChildren = append(pkceChildren,
					sdui.StatusPill("上次错误: "+pkce.LastError, sdui.ToneDanger),
				)
			}
		}
		sections = append(sections,
			sdui.MesoCard("OpenAI OAuth 2.0 PKCE 浏览器登录", sdui.Column(pkceChildren...).WithProp("gap", 10)).
				WithID("oauth-pool-pkce-card").WithProp("transition", "expand"),
		)
	}

	// 3.5 Pool Groups Management Drawer
	if showGroups {
		saveGrpLabel := "创建分组"
		formTitle := "新建号池分组"
		if editGrpTag != "" {
			saveGrpLabel = "保存分组修改"
			formTitle = "编辑号池分组 · " + editGrpTag
		}
		grpFormChildren := []sdui.UINode{
			sdui.Text(formTitle).WithProp("weight", "medium"),
			sdui.Row(
				sdui.Input("grp_tag", "英文标识：pro / backup / team-a", grpDraftTag).
					WithID("pool-grp-tag-in").
					WithProp("label", "分组标识 (tag)").
					WithProp("grow", true),
				sdui.Input("grp_name", "显示名：Pro 主力池", grpDraftName).
					WithID("pool-grp-name-in").
					WithProp("label", "显示名称").
					WithProp("grow", true),
				sdui.SelectWithOptions("grp_tone", groupToneOptions, grpDraftTone).
					WithID("pool-grp-tone-sel").
					WithProp("label", "徽章色标").
					WithProp("label_top", true).
					WithProp("width", 140),
			).WithProp("gap", 10),
			sdui.Row(
				sdui.SelectWithOptions("grp_proxy_sel", proxyOpts, grpDraftProxySel).
					WithID("pool-grp-proxy-sel").
					WithProp("label", "分组默认出口代理（选此分组导入时自动推荐）").
					WithProp("label_top", true).
					WithProp("grow", true).
					WithAction("pool_group_proxy_changed"),
				sdui.Input("grp_desc", "可选说明，如：主力高并发 ChatGPT Pro 账号池", grpDraftDesc).
					WithID("pool-grp-desc-in").
					WithProp("label", "分组说明（可选）").
					WithProp("grow", true),
			).WithProp("gap", 10),
		}
		if grpDraftProxySel == proxySelCustom {
			grpFormChildren = append(grpFormChildren,
				sdui.Input("grp_custom_proxy", "http://127.0.0.1:7890 或 socks5://user:pass@host:port", grpDraftCustomProxy).
					WithID("pool-grp-custom-proxy").
					WithProp("label", "自定义分组默认代理 URL").
					WithProp("grow", true),
			)
		}
		grpActions := []sdui.UINode{
			sdui.Button(saveGrpLabel, "pool_save_group", sdui.ToneAccent).WithID("pool-btn-save-group"),
		}
		if editGrpTag != "" {
			grpActions = append(grpActions, sdui.Button("取消编辑", "pool_cancel_group_edit", sdui.ToneNeutral))
		}
		grpActions = append(grpActions,
			sdui.Button("前往「代理与传输」管理代理", "pool_nav_proxies", sdui.ToneNeutral).WithID("pool-grp-nav-proxies"),
			sdui.Button("收起", "pool_toggle_groups", sdui.ToneNeutral),
		)
		grpFormChildren = append(grpFormChildren, sdui.Row(grpActions...).WithProp("gap", 8).WithProp("wrap", true))

		grpFormChildren = append(grpFormChildren, sdui.Divider())
		grpFormChildren = append(grpFormChildren, sdui.Text(fmt.Sprintf("已配置分组（%d 个，供号池导入、编辑与「上游供应商」渠道下拉复用）", len(groups))).WithProp("muted", true))

		for _, g := range groups {
			cnt := groupCounts[g.Tag]
			rowNodes := []sdui.UINode{
				sdui.StatusPill(nonEmpty(g.Name, g.Tag), sduiToneFromString(g.Tone)),
				sdui.Badge("tag: "+g.Tag, sdui.ToneNeutral),
				sdui.Badge(fmt.Sprintf("%d 个账号", cnt), func() sdui.Tone {
					if cnt > 0 {
						return sdui.ToneSuccess
					}
					return sdui.ToneNeutral
				}()),
			}
			if pLbl := formatProxyDisplayLabel(g.DefaultProxyID, g.DefaultProxyURL, hostProxyMap); pLbl != "" {
				rowNodes = append(rowNodes, sdui.Badge("默认代理: "+pLbl, sdui.ToneAccent))
			}
			if g.Description != "" {
				rowNodes = append(rowNodes, sdui.Text(g.Description).WithProp("muted", true))
			}
			rowNodes = append(rowNodes, sdui.Button("编辑", "pool_edit_group:"+g.Tag, sdui.ToneNeutral).WithID("pool-grp-edit-"+g.Tag))
			if g.Tag != "default" {
				rowNodes = append(rowNodes, sdui.Button("删除", "pool_delete_group:"+g.Tag, sdui.ToneDanger).WithID("pool-grp-del-"+g.Tag))
			}
			grpFormChildren = append(grpFormChildren, sdui.Row(rowNodes...).WithProp("gap", 8).WithProp("align", "center").WithProp("wrap", true))
		}

		sections = append(sections,
			sdui.MesoCard("号池分组管理", sdui.Column(grpFormChildren...).WithProp("gap", 10)).
				WithID("oauth-pool-groups-card").WithProp("transition", "expand"),
		)
	}

	// 4. Import / Batch Add Drawer (supports local file picker + drag-drop + Sub2API v1 + paste + Select dropdowns)
	if showImport {
		importChildren := []sdui.UINode{
			sdui.Row(
				sdui.Input("imp_label", "可选备注名（留空自动取邮箱/文件内名称）", impLabel).WithProp("label", "账号备注").WithProp("grow", true),
				sdui.SelectWithOptions("imp_tag", groupOptsWithCreate, impTag).
					WithID("pool-imp-tag-sel").
					WithProp("label", "号池分组").
					WithProp("label_top", true).
					WithProp("grow", true).
					WithAction("pool_import_group_changed"),
				sdui.Input("imp_weight", "10", impWeight).WithProp("label", "调度权重 (1-100)").WithProp("width", 130),
			).WithProp("gap", 10),
		}

		if impTag == groupSelCreate {
			importChildren = append(importChildren,
				sdui.Row(
					sdui.Input("imp_new_grp_tag", "新分组标识，如 pro / backup", impNewGrpTag).
						WithID("pool-imp-new-grp-tag").
						WithProp("label", "新分组标识 (tag)").
						WithProp("grow", true),
					sdui.Input("imp_new_grp_name", "显示名称，如 Pro 主力池", impNewGrpName).
						WithID("pool-imp-new-grp-name").
						WithProp("label", "新分组名称").
						WithProp("grow", true),
					sdui.Button("创建并选中", "pool_import_create_group", sdui.ToneAccent).WithID("pool-imp-btn-create-grp"),
					sdui.Button("取消", "pool_import_cancel_new_group", sdui.ToneNeutral),
				).WithProp("gap", 8),
			)
		}

		importChildren = append(importChildren,
			sdui.Row(
				sdui.SelectWithOptions("imp_proxy_sel", proxyOpts, impProxySel).
					WithID("pool-imp-proxy-sel").
					WithProp("label", "独立出口代理（推荐：多号隔离降低风控，Sub2API 文件已绑代理时优先使用文件内代理）").
					WithProp("label_top", true).
					WithProp("grow", true).
					WithAction("pool_import_proxy_changed"),
				sdui.Button("管理代理", "pool_nav_proxies", sdui.ToneNeutral).WithID("pool-imp-nav-proxies"),
				sdui.Button("管理分组", "pool_toggle_groups", sdui.ToneNeutral).WithID("pool-imp-open-groups"),
			).WithProp("gap", 8),
		)

		if impProxySel == proxySelCustom {
			importChildren = append(importChildren,
				sdui.Input("imp_proxy", "http://127.0.0.1:7890 或 socks5://user:pass@host:port", impProxy).
					WithID("pool-imp-custom-proxy").
					WithProp("label", "自定义出口代理 URL").
					WithProp("grow", true),
			)
		}

		importChildren = append(importChildren,
			sdui.FileDrop(
				"imp_files",
				"拖入本机文件到此处，或点击下方按钮选择文件",
				"支持多选：Sub2API 导出文件 (sub2api-data v1)、~/.codex/auth.json、JSON 数组、JSONL 或逐行 Token（总计上限 2MB）",
			).
				WithID("pool-import-filedrop").
				WithProp("button_label", "选择本机文件 (.json / .txt)").
				WithProp("accept", ".json,.jsonl,.txt").
				WithProp("multiple", true).
				WithProp("read_content", true).
				WithProp("reset_seq", importResetSeq).
				WithAction("pool_import_files_changed"),
		)

		submitLabel := "解析并加密入池"
		if len(importFiles) > 0 {
			previewTag := impTag
			if previewTag == groupSelCreate {
				previewTag = "default"
			}
			preview := parseImportSources(importFiles, "", "", previewTag, impProxy, 10)
			badges := []sdui.UINode{
				sdui.StatusPill(fmt.Sprintf("已载入 %d 个文件", len(importFiles)), sdui.ToneAccent),
				sdui.Badge("格式: "+preview.FormatLabel(), sdui.ToneNeutral),
				sdui.StatusPill(fmt.Sprintf("预计导入 %d 个 OAuth 账号", len(preview.Records)), func() sdui.Tone {
					if len(preview.Records) > 0 {
						return sdui.ToneSuccess
					}
					return sdui.ToneWarning
				}()),
			}
			if preview.ProxyCount > 0 {
				badges = append(badges, sdui.Badge(fmt.Sprintf("含 %d 个代理配置", preview.ProxyCount), sdui.ToneSuccess))
			}
			if len(preview.Skipped) > 0 {
				badges = append(badges, sdui.StatusPill(fmt.Sprintf("%d 项将跳过", len(preview.Skipped)), sdui.ToneWarning))
			}
			importChildren = append(importChildren, sdui.Row(badges...).WithProp("gap", 6).WithProp("wrap", true))
			if len(preview.Skipped) > 0 {
				note := preview.Skipped[0]
				if len(preview.Skipped) > 1 {
					note += "；" + preview.Skipped[1]
				}
				importChildren = append(importChildren, sdui.Text("跳过提示："+truncateStr(note, 160)).WithProp("muted", true))
			}
			if len(preview.Records) > 0 {
				submitLabel = fmt.Sprintf("解析并加密入池（%d 个文件账号）", len(preview.Records))
			}
		}

		importChildren = append(importChildren,
			sdui.Input("imp_payload", "也可直接粘贴 Sub2API JSON、~/.codex/auth.json、JSON 数组 [{...},{...}]，或每行一个 refresh_token...", impPayload).
				WithID("pool-import-textarea").
				WithProp("label", "手动粘贴凭据内容（可选，可与上方文件同时导入）").
				WithProp("multiline", true).
				WithProp("height", 110),
			sdui.Row(
				sdui.Button(submitLabel, "pool_submit_import", sdui.ToneAccent).WithID("pool-btn-submit-import"),
				sdui.Button("取消", "pool_toggle_import", sdui.ToneNeutral),
			).WithProp("gap", 8),
		)

		importCard := sdui.MesoCard("导入 OAuth 账号（兼容 Sub2API 格式 / auth.json / JSON 数组 / 逐行 Token）",
			sdui.Column(importChildren...).WithProp("gap", 10),
		).WithID("oauth-pool-import-card").WithProp("transition", "expand")
		sections = append(sections, importCard)
	}

	// 4.5 Export Selection & Sub2API Compatible Export Panel
	if showExport {
		expFmtIdx := exportFormatIndex(exportFmt)
		selTone := sdui.ToneNeutral
		if selectedCount > 0 {
			selTone = sdui.ToneAccent
		}
		quickSelectNodes := []sdui.UINode{
			sdui.StatusPill(fmt.Sprintf("已选 %d / %d 个账号", selectedCount, len(accts)), selTone).WithID("pool-exp-sel-count"),
			sdui.Button(fmt.Sprintf("全选 (%d)", len(accts)), "pool_export_select_all", sdui.ToneNeutral).WithID("pool-exp-sel-all"),
			sdui.Button(fmt.Sprintf("仅选健康可用 (%d)", healthyCount), "pool_export_select_healthy", sdui.ToneNeutral).WithID("pool-exp-sel-healthy"),
		}
		if filterTag != "" {
			gName := filterTag
			if g, ok := groupMap[filterTag]; ok && g.Name != "" {
				gName = g.Name
			}
			quickSelectNodes = append(quickSelectNodes,
				sdui.Button(fmt.Sprintf("仅选「%s」(%d)", gName, groupCounts[filterTag]), "pool_export_select_group", sdui.ToneNeutral).WithID("pool-exp-sel-group"),
			)
		}
		quickSelectNodes = append(quickSelectNodes,
			sdui.Button("反选", "pool_export_select_invert", sdui.ToneNeutral).WithID("pool-exp-sel-invert"),
			sdui.Button("清空选择", "pool_export_select_clear", sdui.ToneNeutral).WithID("pool-exp-sel-clear"),
		)

		exportCard := sdui.MesoCard("导出号池账号（勾选下方账号或使用快捷选择）",
			sdui.Column(
				sdui.Row(quickSelectNodes...).WithProp("gap", 8).WithProp("wrap", true).WithProp("align", "center"),
				sdui.Divider(),
				sdui.Row(
					sdui.Text("导出格式").WithProp("weight", "medium"),
					sdui.Segmented("exp_format", exportFormatOptions, exportFormatOptions[expFmtIdx]).
						WithID("pool-exp-fmt-seg").
						WithProp("value", expFmtIdx).
						WithAction("pool_export_set_format"),
					sdui.Switch("exp_include_proxies", exportIncludeProxies).
						WithID("pool-exp-proxy-sw").
						WithProp("label", "包含代理配置 (proxies)").
						WithAction("pool_export_toggle_proxies"),
					sdui.Text("包含代理配置 (proxies)").WithProp("muted", true),
				).WithProp("gap", 10).WithProp("wrap", true).WithProp("align", "center"),
				sdui.Text("Sub2API 格式（sub2api-data v1）可直接导入 Wei-Shaw/sub2api「账号管理 → 导入数据」，自动生成 proxies 表与 proxy_key 绑定；通用 JSON 数组适合 Codex CLI 或跨节点迁移。").
					WithProp("muted", true),
				sdui.StatusPill("安全提示：导出 JSON 包含明文 Access / Refresh Token，桌面端将以 0600 权限写入，请妥善保管切勿提交至 Git 仓库", sdui.ToneWarning),
				sdui.Row(
					sdui.Button(fmt.Sprintf("导出所选 (%d 个) 到文件", selectedCount), "pool_export_download", sdui.ToneAccent).
						WithID("pool-exp-btn-download").
						WithProp("disabled", selectedCount == 0),
					sdui.Button("复制导出 JSON", "pool_export_copy", sdui.ToneNeutral).
						WithID("pool-exp-btn-copy").
						WithProp("disabled", selectedCount == 0),
					sdui.Button("退出导出", "pool_toggle_export", sdui.ToneNeutral).WithID("pool-exp-btn-close"),
				).WithProp("gap", 8).WithProp("wrap", true),
			).WithProp("gap", 10),
		).WithID("oauth-pool-export-card").WithProp("transition", "expand")
		sections = append(sections, exportCard)
	}

	// 5. Inline Edit Account Card
	if editingID != "" {
		var target *PoolAccount
		for i := range accts {
			if accts[i].ID == editingID {
				target = &accts[i]
				break
			}
		}
		if target != nil {
			editChildren := []sdui.UINode{
				sdui.Row(
					sdui.Input("edit_label", "账号名称", target.Label).WithProp("label", "账号备注名").WithProp("grow", true),
					sdui.SelectWithOptions("edit_tag", groupOptsWithCreate, editTag).
						WithID("pool-edit-tag-sel").
						WithProp("label", "号池分组").
						WithProp("label_top", true).
						WithProp("grow", true).
						WithAction("pool_edit_group_changed"),
					sdui.Input("edit_weight", "10", strconv.Itoa(maxInt(1, target.Weight))).WithProp("label", "权重 (1-100)").WithProp("width", 130),
				).WithProp("gap", 10),
			}
			if editTag == groupSelCreate {
				editChildren = append(editChildren,
					sdui.Row(
						sdui.Input("edit_new_grp_tag", "新分组标识，如 pro / backup", editNewGrpTag).
							WithProp("label", "新分组标识 (tag)").
							WithProp("grow", true),
						sdui.Input("edit_new_grp_name", "显示名称，如 Pro 主力池", editNewGrpName).
							WithProp("label", "新分组名称").
							WithProp("grow", true),
						sdui.Button("创建并选中", "pool_edit_create_group", sdui.ToneAccent),
						sdui.Button("取消", "pool_edit_cancel_new_group", sdui.ToneNeutral),
					).WithProp("gap", 8),
				)
			}
			editChildren = append(editChildren,
				sdui.Row(
					sdui.SelectWithOptions("edit_proxy_sel", proxyOpts, editProxySel).
						WithID("pool-edit-proxy-sel").
						WithProp("label", "独立出口代理").
						WithProp("label_top", true).
						WithProp("grow", true).
						WithAction("pool_edit_proxy_changed"),
					sdui.Button("管理代理", "pool_nav_proxies", sdui.ToneNeutral),
				).WithProp("gap", 8),
			)
			if editProxySel == proxySelCustom {
				editChildren = append(editChildren,
					sdui.Input("edit_proxy", "http://127.0.0.1:7890 或 socks5://...", editCustomProxy).
						WithID("pool-edit-custom-proxy").
						WithProp("label", "自定义代理 URL").
						WithProp("grow", true),
				)
			}
			editChildren = append(editChildren,
				sdui.Row(
					sdui.Input("edit_reserve_5h", "0 (不保留)", formatOptionalFloat(target.ReserveHourlyPct)).
						WithProp("label", "5h 个人保留底线 (%)").
						WithProp("grow", true),
					sdui.Input("edit_reserve_7d", "0 (不保留)", formatOptionalFloat(target.ReserveWeeklyPct)).
						WithProp("label", "周限个人保留底线 (%)").
						WithProp("grow", true),
					sdui.Input("edit_max_conc", "0 (不限)", formatOptionalInt(target.MaxConcurrency)).
						WithProp("label", "单号最大并发").
						WithProp("width", 130),
				).WithProp("gap", 10),
				sdui.SecretInput("edit_refresh_token", "留空保留现有 Refresh Token，填写则覆盖轮换并解除永久撤销状态").
					WithProp("label", "轮换 Refresh Token（可选）"),
				sdui.Row(
					sdui.Button("保存修改", "pool_save_edit", sdui.ToneAccent).WithID("pool-btn-save-edit"),
					sdui.Button("取消", "pool_cancel_edit", sdui.ToneNeutral),
				).WithProp("gap", 8),
			)
			editCard := sdui.MesoCard("编辑号池账号 · "+target.Label,
				sdui.Column(editChildren...).WithProp("gap", 10),
			).WithID("oauth-pool-edit-card").WithProp("transition", "expand")
			sections = append(sections, editCard)
		}
	}

	// 6. Unified Filter & Strategy Control Bar + 2-Column Account Card Grid
	if len(accts) == 0 {
		emptyGrid := sdui.Grid(3,
			sdui.MesoCard("1. 浏览器一键登录",
				sdui.Column(
					sdui.Text("通过 OpenAI 官方 OAuth 2.0 PKCE 授权，直接登录 ChatGPT Plus / Pro / Team 订阅账号入池。").WithProp("muted", true),
					sdui.Button("立即浏览器登录", "pool_start_pkce", sdui.ToneAccent).WithProp("size", "sm"),
				).WithProp("gap", 10),
			).WithProp("variant", "subtle"),
			sdui.MesoCard("2. 批量文件导入",
				sdui.Column(
					sdui.Text("支持选择本机 Sub2API 导出文件、auth.json、JSON 数组或逐行 Refresh Token 加密入池。").WithProp("muted", true),
					sdui.Button("打开文件导入", "pool_toggle_import", sdui.ToneNeutral).WithProp("size", "sm"),
				).WithProp("gap", 10),
			).WithProp("variant", "subtle"),
			sdui.MesoCard("3. 读取本机 Codex CLI",
				sdui.Column(
					sdui.Text("一键扫描并导入本机 ~/.codex/auth.json 登录态，无需手动复制凭据。").WithProp("muted", true),
					sdui.Button("导入本机凭据", "pool_import_local", sdui.ToneNeutral).WithProp("size", "sm"),
				).WithProp("gap", 10),
			).WithProp("variant", "subtle"),
		).WithID("oauth-pool-empty-card").WithProp("gap", 12)
		sections = append(sections, emptyGrid)
	} else {
		// Unified Filter + Strategy Bar
		statusChip := func(id, label, target, chipTone string, dot bool) sdui.UINode {
			return sdui.Button(label, "pool_filter_status:"+target, sdui.ToneNeutral).
				WithID(id).
				WithProp("variant", "chip").
				WithProp("chip_tone", chipTone).
				WithProp("active", filterStatus == target).
				WithProp("dot", dot)
		}
		statusFilterRow := sdui.Row(
			sdui.Row(
				sdui.Text("状态").WithProp("size", 11.5).WithProp("weight", 500).WithProp("muted", true),
				statusChip("pool-st-all", fmt.Sprintf("全部 (%d)", len(accts)), "", "accent", false),
				statusChip("pool-st-avail", fmt.Sprintf("可用 (%d)", healthyCount), "available", "success", true),
				statusChip("pool-st-unavail", fmt.Sprintf("不可用 (%d)", unavailableCount), "unavailable", "danger", true),
				statusChip("pool-st-dis", fmt.Sprintf("已禁用 (%d)", disabledCount), "disabled", "disabled", true),
			).WithProp("gap", 6).WithProp("align", "center").WithProp("shrink0", true),
			sdui.Row(
				sdui.Text("调度策略").WithProp("size", 11.5).WithProp("weight", 500).WithProp("muted", true),
				sdui.Segmented("pool_strategy", poolStrategyShortOptions, poolStrategyShortOptions[stratIdx]).
					WithID("pool-seg-strategy").
					WithProp("value", stratIdx).
					WithAction("pool_set_strategy"),
			).WithProp("gap", 8).WithProp("align", "center").WithProp("shrink0", true),
		).WithID("oauth-pool-status-strategy-bar").WithProp("gap", 10).WithProp("align", "center").WithProp("justify", "between").WithProp("wrap", true)

		ctrlBarChildren := []sdui.UINode{statusFilterRow}
		if len(groups) >= 2 {
			groupChips := []sdui.UINode{
				sdui.Text("按分组筛选").WithProp("size", 11.5).WithProp("weight", 500).WithProp("muted", true),
				sdui.Button(fmt.Sprintf("全部 (%d)", len(accts)), "pool_filter_group:", sdui.ToneNeutral).
					WithID("pool-flt-all").
					WithProp("variant", "chip").
					WithProp("chip_tone", "accent").
					WithProp("active", filterTag == ""),
			}
			for _, g := range groups {
				lbl := fmt.Sprintf("%s (%d)", nonEmpty(g.Name, g.Tag), groupCounts[g.Tag])
				groupChips = append(groupChips,
					sdui.Button(lbl, "pool_filter_group:"+g.Tag, sdui.ToneNeutral).
						WithID("pool-flt-"+g.Tag).
						WithProp("variant", "chip").
						WithProp("chip_tone", nonEmpty(g.Tone, "accent")).
						WithProp("active", filterTag == g.Tag),
				)
			}
			ctrlBarChildren = append(ctrlBarChildren,
				sdui.Divider(),
				sdui.Row(groupChips...).WithID("oauth-pool-group-filter").WithProp("gap", 6).WithProp("align", "center").WithProp("wrap", true),
			)
		}
		sections = append(sections,
			sdui.MesoCard("", sdui.Column(ctrlBarChildren...).WithProp("gap", 9)).
				WithID("oauth-pool-control-bar").
				WithProp("variant", "subtle"),
		)

		filtered := make([]PoolAccount, 0, len(accts))
		for _, a := range accts {
			if filterTag != "" && normalizePoolTag(a.PoolTag) != filterTag {
				continue
			}
			if filterStatus != "" {
				st := classifyPoolAccountStatus(a, now)
				switch filterStatus {
				case "available":
					if !st.Available {
						continue
					}
				case "unavailable":
					if st.Code != "unavailable" {
						continue
					}
				case "disabled":
					if st.Code != "disabled" {
						continue
					}
				}
			}
			filtered = append(filtered, a)
		}

		if len(filtered) == 0 {
			sections = append(sections,
				sdui.MesoCard("当前筛选条件下暂无账号",
					sdui.Row(
						sdui.Text("可切换其他状态或分组筛选条件查看号池账号。").WithProp("muted", true),
						sdui.Button("重置筛选", "pool_reset_filters", sdui.ToneAccent).WithProp("size", "sm"),
					).WithProp("gap", 10).WithProp("align", "center"),
				).WithID("oauth-pool-filter-empty").WithProp("variant", "subtle"),
			)
		} else {
			cards := make([]sdui.UINode, 0, len(filtered)+1)
			for _, a := range filtered {
				g := groupMap[normalizePoolTag(a.PoolTag)]
				cards = append(cards, buildPoolAccountCard(a, g, hostProxyMap, now, showExport, selectedMap[a.ID]))
			}
			if len(filtered) == 1 && !showExport && filterStatus == "" {
				cards = append(cards, buildPoolQuickAddCard())
			}
			sections = append(sections,
				sdui.Grid(2, cards...).WithID("oauth-pool-account-grid").WithProp("gap", 12),
			)
		}
	}

	root := sdui.Column(sections...).
		WithID("oauth-pool-page-root").
		WithProp("gap", 12).
		WithProp("hide_host_header", true)
	return sdui.Response(&root), nil
}

func buildPoolQuickAddCard() sdui.UINode {
	return sdui.MesoCard("扩展号池容量",
		sdui.Column(
			sdui.Text("添加 2 个及以上 OpenAI 订阅账号后，可开启多号并发与自动容灾：").WithProp("size", 12).WithProp("muted", true),
			sdui.Column(
				sdui.Text("• 5h / 7d 窗口额度智能均衡，低负载账号优先承接").WithProp("size", 11.5).WithProp("muted", true),
				sdui.Text("• 遇到 401 自动静默续期，遇到 429 自动瞬切备用号").WithProp("size", 11.5).WithProp("muted", true),
				sdui.Text("• 支持为每个账号绑定独立出口代理，兼容 Sub2API 导入导出").WithProp("size", 11.5).WithProp("muted", true),
			).WithProp("gap", 5),
			sdui.Divider(),
			sdui.Row(
				sdui.Button("+ 登录新账号", "pool_start_pkce", sdui.ToneAccent).WithProp("size", "sm"),
				sdui.Button("导入文件 / Sub2API", "pool_toggle_import", sdui.ToneNeutral).WithProp("size", "sm"),
				sdui.Button("读取本机 auth.json", "pool_import_local", sdui.ToneNeutral).WithProp("size", "sm"),
			).WithProp("gap", 6).WithProp("wrap", true),
		).WithProp("gap", 10),
	).WithID("oauth-pool-quick-add").
		WithProp("variant", "subtle").
		WithProp("subtitle", "多账号高可用调度 · 建议配置 2+ 订阅账号")
}

type poolAccountStatus struct {
	Code        string    // "available" | "warning" | "pending" | "unavailable" | "disabled"
	CardLabel   string    // 卡片右上角主状态标识：可用 / 不可用 / 已禁用 / 额度紧张 / 待验证
	CardTone    string    // "success" | "danger" | "disabled" | "warning" | "accent"
	DetailLabel string    // 细化状态说明
	DetailTone  sdui.Tone // 细化标签语义色
	Available   bool      // 是否计入在池可用账号
}

func classifyPoolAccountStatus(a PoolAccount, now time.Time) poolAccountStatus {
	if !a.Enabled {
		return poolAccountStatus{
			Code:        "disabled",
			CardLabel:   "已禁用",
			CardTone:    "disabled",
			DetailLabel: "已停用调度",
			DetailTone:  sdui.ToneNeutral,
			Available:   false,
		}
	}
	if a.RevokedPermanent {
		reason := "需重新授权"
		if a.RevokedReason != "" {
			reason = "凭据已失效 (" + a.RevokedReason + ")"
		}
		return poolAccountStatus{
			Code:        "unavailable",
			CardLabel:   "需重新授权",
			CardTone:    "danger",
			DetailLabel: reason,
			DetailTone:  sdui.ToneDanger,
			Available:   false,
		}
	}
	if blocked, reason := isAccountReserveBlocked(a, now); blocked {
		return poolAccountStatus{
			Code:        "warning",
			CardLabel:   "保留中",
			CardTone:    "warning",
			DetailLabel: reason,
			DetailTone:  sdui.ToneWarning,
			Available:   false,
		}
	}
	if strings.TrimSpace(a.AccessToken) == "" && strings.TrimSpace(a.RefreshToken) == "" {
		return poolAccountStatus{
			Code:        "unavailable",
			CardLabel:   "不可用",
			CardTone:    "danger",
			DetailLabel: "缺少凭据",
			DetailTone:  sdui.ToneDanger,
			Available:   false,
		}
	}
	if !a.CooldownUntil.IsZero() && a.CooldownUntil.After(now) {
		return poolAccountStatus{
			Code:        "unavailable",
			CardLabel:   "不可用",
			CardTone:    "danger",
			DetailLabel: "冷却中 " + formatCountdownShort(a.CooldownUntil.Sub(now)),
			DetailTone:  sdui.ToneDanger,
			Available:   false,
		}
	}
	if !a.Healthy || strings.TrimSpace(a.LastError) != "" {
		reason := "异常不可用"
		lowErr := strings.ToLower(a.LastError)
		switch {
		case strings.Contains(lowErr, "401") || strings.Contains(lowErr, "403") || strings.Contains(lowErr, "invalid_grant") || strings.Contains(lowErr, "unauthorized") || strings.Contains(lowErr, "token refresh"):
			reason = "认证失效"
		case strings.Contains(lowErr, "429") || strings.Contains(lowErr, "rate limit") || strings.Contains(lowErr, "quota"):
			reason = "额度受限"
		case strings.TrimSpace(a.LastError) != "":
			reason = "探测异常"
		}
		return poolAccountStatus{
			Code:        "unavailable",
			CardLabel:   "不可用",
			CardTone:    "danger",
			DetailLabel: reason,
			DetailTone:  sdui.ToneDanger,
			Available:   false,
		}
	}
	if strings.TrimSpace(a.RefreshToken) == "" && !a.ExpiresAt.IsZero() && !a.ExpiresAt.After(now) {
		return poolAccountStatus{
			Code:        "unavailable",
			CardLabel:   "不可用",
			CardTone:    "danger",
			DetailLabel: "Token 已过期",
			DetailTone:  sdui.ToneDanger,
			Available:   false,
		}
	}
	if !a.HasUsableCredits && (a.PrimaryUsedPct >= 100 || a.SecondaryUsedPct >= 100) {
		return poolAccountStatus{
			Code:        "unavailable",
			CardLabel:   "不可用",
			CardTone:    "danger",
			DetailLabel: "额度已耗尽",
			DetailTone:  sdui.ToneDanger,
			Available:   false,
		}
	}
	if a.PrimaryUsedPct >= 90 || a.SecondaryUsedPct >= 90 {
		return poolAccountStatus{
			Code:        "warning",
			CardLabel:   "额度紧张",
			CardTone:    "warning",
			DetailLabel: "接近上限",
			DetailTone:  sdui.ToneWarning,
			Available:   true,
		}
	}
	if a.LastProbedAt.IsZero() && a.TotalRequests == 0 {
		if strings.TrimSpace(a.AccessToken) != "" && (a.ExpiresAt.IsZero() || a.ExpiresAt.After(now)) {
			return poolAccountStatus{
				Code:        "available",
				CardLabel:   "可用",
				CardTone:    "success",
				DetailLabel: "待探测",
				DetailTone:  sdui.ToneAccent,
				Available:   true,
			}
		}
		return poolAccountStatus{
			Code:        "pending",
			CardLabel:   "待验证",
			CardTone:    "accent",
			DetailLabel: "待续期探测",
			DetailTone:  sdui.ToneAccent,
			Available:   true,
		}
	}
	return poolAccountStatus{
		Code:        "available",
		CardLabel:   "可用",
		CardTone:    "success",
		DetailLabel: "健康可用",
		DetailTone:  sdui.ToneSuccess,
		Available:   true,
	}
}

func buildPoolAccountCard(
	a PoolAccount,
	group PoolGroup,
	hostProxyMap map[string]sidecar.ProxyDescriptor,
	now time.Time,
	exportMode, selected bool,
) sdui.UINode {
	st := classifyPoolAccountStatus(a, now)

	var headerBadges []sdui.UINode
	if exportMode {
		selLbl := "○ 选择导出"
		selTone := sdui.ToneNeutral
		if selected {
			selLbl = "✓ 已选导出"
			selTone = sdui.ToneAccent
		}
		headerBadges = append(headerBadges,
			sdui.Button(selLbl, "pool_toggle_select:"+a.ID, selTone).WithID("pool-sel-"+a.ID),
		)
	}
	groupName := nonEmpty(group.Name, nonEmpty(a.PoolTag, "default"))
	groupTone := sduiToneFromString(group.Tone)
	if !a.Enabled {
		groupTone = sdui.ToneNeutral
	}
	planTone := sdui.ToneAccent
	if !a.Enabled {
		planTone = sdui.ToneNeutral
	}
	headerBadges = append(headerBadges,
		sdui.StatusPill(st.DetailLabel, st.DetailTone),
		sdui.Badge(formatPlanBadge(a.PlanType), planTone),
		sdui.Badge("池: "+groupName, groupTone),
		sdui.Badge(fmt.Sprintf("权重 %d", maxInt(1, a.Weight)), sdui.ToneNeutral),
	)
	if pLbl := formatProxyDisplayLabel(a.ProxyID, a.ProxyURL, hostProxyMap); pLbl != "" {
		headerBadges = append(headerBadges, sdui.Badge("代理: "+pLbl, sdui.ToneSuccess))
	}
	if a.InFlight > 0 {
		headerBadges = append(headerBadges, sdui.StatusPill(fmt.Sprintf("在途 %d", a.InFlight), sdui.ToneAccent))
	}

	// Estimate purple in-flight reserved percentage visually (each concurrent turn ~2.5%, capped).
	reservedPct := float64(a.InFlight) * 2.5
	if reservedPct > 25 {
		reservedPct = 25
	}

	rem5h := 100.0 - a.PrimaryUsedPct
	if rem5h < 0 {
		rem5h = 0
	}
	rem7d := 100.0 - a.SecondaryUsedPct
	if rem7d < 0 {
		rem7d = 0
	}
	reset5h := "满额待机"
	if !a.PrimaryResetAt.IsZero() && a.PrimaryResetAt.After(now) {
		reset5h = formatCountdownShort(a.PrimaryResetAt.Sub(now)) + "后重置"
	} else if a.PrimaryUsedPct > 0 {
		reset5h = "活跃窗口"
	}
	reset7d := "满额待机"
	if !a.SecondaryResetAt.IsZero() && a.SecondaryResetAt.After(now) {
		reset7d = formatCountdownShort(a.SecondaryResetAt.Sub(now)) + "后重置"
	} else if a.SecondaryUsedPct > 0 {
		reset7d = "活跃周期"
	}

	foot5h := fmt.Sprintf("已用 %.1f%%", a.PrimaryUsedPct)
	if reservedPct > 0 {
		foot5h = fmt.Sprintf("已用 %.1f%% (+%.1f%%)", a.PrimaryUsedPct, reservedPct)
	}
	p5h := sdui.QuotaProgress("5h 主窗口", "", fmt.Sprintf("剩 %.0f%%", rem5h), a.PrimaryUsedPct, reservedPct).
		WithProp("tile", true).
		WithProp("right_accent", true).
		WithProp("height", 6).
		WithProp("footer_left", foot5h).
		WithProp("footer_right", reset5h).
		WithProp("show_legend", false)
	p7d := sdui.QuotaProgress("7d 周限", "", fmt.Sprintf("剩 %.0f%%", rem7d), a.SecondaryUsedPct, 0).
		WithProp("tile", true).
		WithProp("right_accent", true).
		WithProp("height", 6).
		WithProp("footer_left", fmt.Sprintf("已用 %.1f%%", a.SecondaryUsedPct)).
		WithProp("footer_right", reset7d).
		WithProp("show_legend", false)

	quotaGrid := sdui.Grid(2, p5h, p7d).WithProp("gap", 8)

	refreshText := formatAutoRefresh(a.ExpiresAt, now)
	refreshTone := sdui.ToneNeutral
	if refreshText == "待续期" {
		refreshTone = sdui.ToneWarning
	} else if !a.ExpiresAt.IsZero() && a.ExpiresAt.After(now) {
		refreshTone = sdui.ToneSuccess
	}
	latText := formatLatencyShort(a.LastLatencyMs)
	latTone := sdui.ToneNeutral
	if a.LastLatencyMs > 0 {
		if a.LastLatencyMs >= 4000 {
			latTone = sdui.ToneDanger
		} else if a.LastLatencyMs >= 1800 {
			latTone = sdui.ToneWarning
		} else {
			latTone = sdui.ToneSuccess
		}
	}
	usageText := fmt.Sprintf("%d 次 · %s", a.TotalRequests, formatCompactTokens(a.TotalTokens))
	telemetryGrid := sdui.Grid(3,
		sdui.KeyValueRow("Token 续期", refreshText).WithProp("variant", "tile").WithTone(refreshTone),
		sdui.KeyValueRow("探测延迟", latText).WithProp("variant", "tile").WithTone(latTone),
		sdui.KeyValueRow("累计调度", usageText).WithProp("variant", "tile"),
	).WithProp("gap", 8)

	toggleLbl := "禁用"
	toggleTone := sdui.ToneNeutral
	if !a.Enabled {
		toggleLbl = "启用"
		toggleTone = sdui.ToneAccent
	}
	leftActions := []sdui.UINode{
		sdui.Button("探测", "pool_probe_acct:"+a.ID, sdui.ToneNeutral).WithProp("size", "sm"),
		sdui.Button("续期", "pool_refresh_acct:"+a.ID, sdui.ToneNeutral).WithProp("size", "sm"),
		sdui.Button("配置", "pool_edit_acct:"+a.ID, sdui.ToneNeutral).WithProp("size", "sm"),
		sdui.Button(toggleLbl, "pool_toggle_acct:"+a.ID, toggleTone).WithProp("size", "sm"),
	}
	if !a.CooldownUntil.IsZero() && a.CooldownUntil.After(now) {
		leftActions = append(leftActions, sdui.Button("解冷", "pool_clear_cooldown:"+a.ID, sdui.ToneAccent).WithProp("size", "sm"))
	}
	actionBar := sdui.Row(
		sdui.Row(leftActions...).WithProp("gap", 6).WithProp("shrink0", true),
		sdui.Button("移除", "pool_delete_acct:"+a.ID, sdui.ToneDanger).WithProp("size", "sm"),
	).WithProp("gap", 8).WithProp("align", "center").WithProp("justify", "between").WithProp("wrap", true)

	cardChildren := []sdui.UINode{
		sdui.Row(headerBadges...).WithProp("gap", 6).WithProp("wrap", true),
		quotaGrid,
		telemetryGrid,
	}
	if a.LastError != "" {
		cardChildren = append(cardChildren,
			sdui.StatusPill("最近错误："+summarizePoolError(a.LastError), sdui.ToneDanger).WithProp("variant", "callout"),
		)
	}
	cardChildren = append(cardChildren,
		sdui.Divider(),
		actionBar,
	)

	title := nonEmpty(a.Label, a.Email, a.ID)
	subtitle := ""
	if a.Email != "" && !strings.EqualFold(title, a.Email) {
		subtitle = a.Email
	} else if a.AccountID != "" {
		subtitle = "OpenAI OAuth · " + maskMiddle(a.AccountID)
	}
	avatarSeed := nonEmpty(a.Email, a.AccountID, a.Label, a.ID)
	avatarTone := ""
	switch st.Code {
	case "disabled":
		avatarTone = "neutral"
	case "unavailable":
		avatarTone = "danger"
	case "warning":
		avatarTone = "warning"
	}
	card := sdui.MesoCard(title, sdui.Column(cardChildren...).WithProp("gap", 8)).
		WithID("oauth-pool-acct-" + a.ID).
		WithProp("avatar_text", nonEmpty(a.Label, a.Email, a.ID)).
		WithProp("avatar_seed", avatarSeed).
		WithProp("status_label", st.CardLabel).
		WithProp("status_tone", st.CardTone)
	if a.AvatarURL != "" {
		card = card.WithProp("avatar_url", a.AvatarURL)
	}
	if avatarTone != "" {
		card = card.WithProp("avatar_tone", avatarTone)
	}
	if subtitle != "" {
		card = card.WithProp("subtitle", subtitle)
	}
	return card
}

func summarizePoolError(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	prefix := ""
	body := s
	if idx := strings.Index(s, "{"); idx >= 0 {
		prefix = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s[:idx]), ":"))
		body = strings.TrimSpace(s[idx:])
	}
	prefix = strings.TrimPrefix(prefix, "provider-oauth:")
	prefix = strings.TrimSpace(prefix)
	if strings.HasPrefix(body, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(body), &obj); err == nil {
			msg := ""
			if errObj, ok := obj["error"].(map[string]any); ok {
				msg = nonEmpty(stringVal(errObj, "message"), stringVal(errObj, "code"), stringVal(errObj, "type"))
			}
			if msg == "" {
				msg = nonEmpty(stringVal(obj, "error_description"), stringVal(obj, "message"), stringVal(obj, "error"))
			}
			if msg != "" {
				if prefix != "" {
					return truncateStr(prefix+" · "+msg, 120)
				}
				return truncateStr(msg, 120)
			}
		}
		// Fallback for truncated JSON bodies (e.g. stored truncated LastError): extract "message": "..."
		if mIdx := strings.Index(body, `"message"`); mIdx >= 0 {
			rest := body[mIdx+len(`"message"`):]
			if cIdx := strings.Index(rest, ":"); cIdx >= 0 {
				rest = strings.TrimSpace(rest[cIdx+1:])
				if strings.HasPrefix(rest, `"`) {
					rest = rest[1:]
					if qEnd := strings.Index(rest, `"`); qEnd > 0 {
						msg := strings.TrimSpace(rest[:qEnd])
						if prefix != "" {
							return truncateStr(prefix+" · "+msg, 120)
						}
						return truncateStr(msg, 120)
					}
				}
			}
		}
	}
	compact := strings.Join(strings.Fields(strings.TrimPrefix(s, "provider-oauth:")), " ")
	return truncateStr(compact, 120)
}

func (p *Plugin) captureImportDraftLocked(fv map[string]any) {
	if fv == nil {
		return
	}
	if _, ok := fv["imp_label"]; ok {
		p.importDraftLabel = stringVal(fv, "imp_label")
	}
	if t := strings.TrimSpace(stringVal(fv, "imp_tag")); t != "" {
		p.importDraftTag = t
	}
	if w := strings.TrimSpace(stringVal(fv, "imp_weight")); w != "" {
		p.importDraftWeight = w
	}
	if ps := strings.TrimSpace(stringVal(fv, "imp_proxy_sel")); ps != "" {
		p.importDraftProxySel = ps
	}
	if _, ok := fv["imp_proxy"]; ok {
		p.importDraftProxy = stringVal(fv, "imp_proxy")
	}
	if _, ok := fv["imp_payload"]; ok {
		p.importDraftPayload = stringVal(fv, "imp_payload")
	}
	if _, ok := fv["imp_new_grp_tag"]; ok {
		p.importNewGroupTag = stringVal(fv, "imp_new_grp_tag")
	}
	if _, ok := fv["imp_new_grp_name"]; ok {
		p.importNewGroupName = stringVal(fv, "imp_new_grp_name")
	}
}

func (p *Plugin) handlePoolEvent(ctx context.Context, host *sidecar.HostClient, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	p.ensurePoolLoaded(ctx, host)
	act := strings.TrimSpace(ev.ActionID)
	fv := ev.FormValues

	switch {
	case act == "pool_nav_proxies":
		resp, _ := p.renderPoolPage(ctx)
		return resp.WithNavigate("/proxies"), nil

	case act == "pool_start_pkce":
		p.mu.RLock()
		tag := nonEmpty(p.pkceDraftTag, p.importDraftTag, "default")
		if tag == groupSelCreate {
			tag = "default"
		}
		pSel := nonEmpty(p.pkceDraftProxySel, p.importDraftProxySel, proxySelDirect)
		pCustom := nonEmpty(p.pkceDraftCustomProxy, p.importDraftProxy)
		p.mu.RUnlock()
		if t := strings.TrimSpace(stringVal(fv, "imp_tag")); t != "" && t != groupSelCreate {
			tag = t
		}
		proxyID, proxyURL := resolveProxySelection(nonEmpty(stringVal(fv, "imp_proxy_sel"), pSel), nonEmpty(stringVal(fv, "imp_proxy"), pCustom))
		sess, err := p.startOpenAIPKCESession(ctx, host, stringVal(fv, "imp_label"), tag, proxyID, proxyURL)
		if err != nil {
			resp, _ := p.renderPoolPage(ctx)
			return resp.WithToast("启动 OAuth PKCE 失败: "+err.Error(), sdui.ToneDanger), nil
		}
		resp, _ := p.renderPoolPage(ctx)
		msg := "已生成 OpenAI OAuth 授权链接，请点击卡片中的链接在浏览器登录"
		if sess.ListenerActive {
			msg = "已启动本地回调监听 (" + sess.ListenAddr + ")，请点击卡片中的链接在浏览器完成 OpenAI 登录"
		}
		return resp.WithToast(msg, sdui.ToneAccent), nil

	case act == "pool_pkce_target_changed":
		tag := normalizePoolTag(nonEmpty(stringVal(fv, "pkce_tag"), "default"))
		pSel := nonEmpty(stringVal(fv, "pkce_proxy_sel"), proxySelDirect)
		pCustom := stringVal(fv, "pkce_custom_proxy")
		proxyID, proxyURL := resolveProxySelection(pSel, pCustom)
		p.mu.Lock()
		p.pkceDraftTag = tag
		p.pkceDraftProxySel = pSel
		p.pkceDraftCustomProxy = pCustom
		if p.pkceSession != nil {
			p.pkceSession.PoolTag = tag
			p.pkceSession.ProxyID = proxyID
			p.pkceSession.ProxyURL = proxyURL
		}
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_check_pkce":
		p.mu.RLock()
		sess := p.pkceSession
		p.mu.RUnlock()
		resp, _ := p.renderPoolPage(ctx)
		if sess == nil {
			return resp.WithToast("当前无进行中的登录会话", sdui.ToneNeutral), nil
		}
		if sess.Completed {
			return resp.WithToast("授权已完成："+sess.CompletedAcct, sdui.ToneSuccess).WithRefresh("providers"), nil
		}
		if sess.LastError != "" {
			return resp.WithToast("回调失败: "+sess.LastError, sdui.ToneDanger), nil
		}
		return resp.WithToast("正在等待浏览器回调完成，如已登录请稍候再点检测或直接粘贴回调 URL", sdui.ToneNeutral), nil

	case act == "pool_complete_pkce_url":
		acct, err := p.completePKCEFromCallbackURL(ctx, host, stringVal(fv, "pkce_callback_url"))
		resp, _ := p.renderPoolPage(ctx)
		if err != nil {
			return resp.WithToast(err.Error(), sdui.ToneDanger), nil
		}
		return resp.WithToast("已成功授权并入池："+acct.Label, sdui.ToneSuccess).WithRefresh("providers"), nil

	case act == "pool_cancel_pkce":
		p.stopPKCESession()
		resp, _ := p.renderPoolPage(ctx)
		return resp.WithToast("已关闭本次 OAuth 登录会话", sdui.ToneNeutral), nil

	// --- Pool Group Management ---
	case act == "pool_toggle_groups":
		p.mu.Lock()
		p.showGroupDrawer = !p.showGroupDrawer
		if p.showGroupDrawer {
			p.showImportDrawer = false
			p.showExportPanel = false
			p.editingAcctID = ""
		}
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_group_proxy_changed":
		p.mu.Lock()
		p.groupDraftTag = stringVal(fv, "grp_tag")
		p.groupDraftName = stringVal(fv, "grp_name")
		p.groupDraftDesc = stringVal(fv, "grp_desc")
		if tn := strings.TrimSpace(stringVal(fv, "grp_tone")); tn != "" {
			p.groupDraftTone = tn
		}
		p.groupDraftProxySel = nonEmpty(stringVal(fv, "grp_proxy_sel"), proxySelDirect)
		p.groupDraftCustomProxy = stringVal(fv, "grp_custom_proxy")
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case strings.HasPrefix(act, "pool_edit_group:"):
		tag := normalizePoolTag(strings.TrimPrefix(act, "pool_edit_group:"))
		p.mu.Lock()
		p.ensureDefaultGroupsLocked()
		if g, ok := p.poolGroups[tag]; ok {
			p.showGroupDrawer = true
			p.editingGroupTag = g.Tag
			p.groupDraftTag = g.Tag
			p.groupDraftName = g.Name
			p.groupDraftDesc = g.Description
			p.groupDraftTone = nonEmpty(g.Tone, "neutral")
			p.groupDraftProxySel, p.groupDraftCustomProxy = proxySelectionFromAccount(g.DefaultProxyID, g.DefaultProxyURL)
		}
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_cancel_group_edit":
		p.mu.Lock()
		p.editingGroupTag = ""
		p.groupDraftTag = ""
		p.groupDraftName = ""
		p.groupDraftDesc = ""
		p.groupDraftProxySel = proxySelDirect
		p.groupDraftCustomProxy = ""
		p.groupDraftTone = "accent"
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_save_group":
		p.mu.RLock()
		editingTag := p.editingGroupTag
		p.mu.RUnlock()
		tag := strings.TrimSpace(stringVal(fv, "grp_tag"))
		if editingTag == "default" {
			tag = "default"
		} else if tag == "" && editingTag != "" {
			tag = editingTag
		}
		proxyID, proxyURL := resolveProxySelection(stringVal(fv, "grp_proxy_sel"), stringVal(fv, "grp_custom_proxy"))
		saved, existed, err := p.upsertPoolGroup(ctx, host, PoolGroup{
			Tag:             tag,
			Name:            stringVal(fv, "grp_name"),
			Description:     stringVal(fv, "grp_desc"),
			DefaultProxyID:  proxyID,
			DefaultProxyURL: proxyURL,
			Tone:            stringVal(fv, "grp_tone"),
		})
		if err != nil {
			resp, _ := p.renderPoolPage(ctx)
			return resp.WithToast("保存分组失败: "+err.Error(), sdui.ToneDanger), nil
		}
		p.mu.Lock()
		p.editingGroupTag = ""
		p.groupDraftTag = ""
		p.groupDraftName = ""
		p.groupDraftDesc = ""
		p.groupDraftProxySel = proxySelDirect
		p.groupDraftCustomProxy = ""
		p.groupDraftTone = "accent"
		p.mu.Unlock()
		resp, _ := p.renderPoolPage(ctx)
		verb := "已创建号池分组："
		if existed {
			verb = "已更新号池分组："
		}
		return resp.WithToast(fmt.Sprintf("%s%s (%s)", verb, saved.Name, saved.Tag), sdui.ToneSuccess).WithRefresh("providers"), nil

	case strings.HasPrefix(act, "pool_delete_group:"):
		tag := strings.TrimPrefix(act, "pool_delete_group:")
		reassigned, err := p.deletePoolGroup(ctx, host, tag)
		resp, _ := p.renderPoolPage(ctx)
		if err != nil {
			return resp.WithToast(err.Error(), sdui.ToneWarning), nil
		}
		msg := fmt.Sprintf("已删除分组 %s", tag)
		if reassigned > 0 {
			msg += fmt.Sprintf("（旗下 %d 个账号已安全归入默认分组）", reassigned)
		}
		return resp.WithToast(msg, sdui.ToneSuccess).WithRefresh("providers"), nil

	case strings.HasPrefix(act, "pool_filter_group:"):
		tag := strings.TrimSpace(strings.TrimPrefix(act, "pool_filter_group:"))
		p.mu.Lock()
		p.filterGroupTag = tag
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case strings.HasPrefix(act, "pool_filter_status:"):
		st := strings.TrimSpace(strings.TrimPrefix(act, "pool_filter_status:"))
		p.mu.Lock()
		p.filterStatus = st
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_reset_filters":
		p.mu.Lock()
		p.filterGroupTag = ""
		p.filterStatus = ""
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	// --- Import Drawer & Inline Group/Proxy Selectors ---
	case act == "pool_toggle_import":
		p.mu.Lock()
		p.showImportDrawer = !p.showImportDrawer
		if p.showImportDrawer {
			p.showExportPanel = false
			p.showGroupDrawer = false
			if p.importDraftTag == "" || p.importDraftTag == groupSelCreate {
				p.importDraftTag = "default"
			}
			if p.importDraftProxySel == "" {
				p.importDraftProxySel = proxySelDirect
			}
		}
		p.editingAcctID = ""
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_import_group_changed":
		var autoProxyMsg string
		p.mu.Lock()
		p.captureImportDraftLocked(fv)
		selTag := p.importDraftTag
		if selTag != groupSelCreate {
			if g, ok := p.poolGroups[normalizePoolTag(selTag)]; ok {
				if p.importDraftProxySel == "" || p.importDraftProxySel == proxySelDirect {
					if g.DefaultProxyID != "" || g.DefaultProxyURL != "" {
						p.importDraftProxySel, p.importDraftProxy = proxySelectionFromAccount(g.DefaultProxyID, g.DefaultProxyURL)
						autoProxyMsg = fmt.Sprintf("已自动带出分组「%s」的默认代理", nonEmpty(g.Name, g.Tag))
					}
				}
			}
		}
		p.mu.Unlock()
		resp, _ := p.renderPoolPage(ctx)
		if autoProxyMsg != "" {
			return resp.WithToast(autoProxyMsg, sdui.ToneAccent), nil
		}
		return resp, nil

	case act == "pool_import_create_group":
		p.mu.Lock()
		p.captureImportDraftLocked(fv)
		newTag := p.importNewGroupTag
		newName := p.importNewGroupName
		p.mu.Unlock()
		saved, _, err := p.upsertPoolGroup(ctx, host, PoolGroup{
			Tag:  newTag,
			Name: newName,
			Tone: "accent",
		})
		if err != nil {
			resp, _ := p.renderPoolPage(ctx)
			return resp.WithToast("创建分组失败: "+err.Error(), sdui.ToneDanger), nil
		}
		p.mu.Lock()
		p.importDraftTag = saved.Tag
		p.importNewGroupTag = ""
		p.importNewGroupName = ""
		p.mu.Unlock()
		resp, _ := p.renderPoolPage(ctx)
		return resp.WithToast(fmt.Sprintf("已创建并选中分组：%s (%s)", saved.Name, saved.Tag), sdui.ToneSuccess).WithRefresh("providers"), nil

	case act == "pool_import_cancel_new_group":
		p.mu.Lock()
		p.importDraftTag = "default"
		p.importNewGroupTag = ""
		p.importNewGroupName = ""
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_import_proxy_changed":
		p.mu.Lock()
		p.captureImportDraftLocked(fv)
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_import_files_changed":
		files := parsePickedFilesFromForm(fv["imp_files"])
		p.mu.Lock()
		p.importFiles = files
		p.captureImportDraftLocked(fv)
		previewTag := nonEmpty(p.importDraftTag, "default")
		if previewTag == groupSelCreate {
			previewTag = "default"
		}
		previewProxy := p.importDraftProxy
		p.mu.Unlock()
		resp, _ := p.renderPoolPage(ctx)
		if len(files) == 0 {
			return resp.WithToast("已清空已选导入文件", sdui.ToneNeutral), nil
		}
		preview := parseImportSources(files, "", "", previewTag, previewProxy, 10)
		msg := fmt.Sprintf("已载入 %d 个文件（%s · 预计 %d 个 OAuth 账号），确认参数后点击「解析并加密入池」",
			len(files), preview.FormatLabel(), len(preview.Records))
		tone := sdui.ToneAccent
		if len(preview.Records) == 0 {
			tone = sdui.ToneWarning
		}
		return resp.WithToast(msg, tone), nil

	case act == "pool_submit_import":
		weight, _ := strconv.Atoi(strings.TrimSpace(stringVal(fv, "imp_weight")))
		files := parsePickedFilesFromForm(fv["imp_files"])
		p.mu.RLock()
		if len(files) == 0 {
			files = append([]sdui.PickedFile(nil), p.importFiles...)
		}
		fallbackTag := p.importDraftTag
		fallbackProxySel := p.importDraftProxySel
		fallbackProxyURL := p.importDraftProxy
		p.mu.RUnlock()

		selTag := nonEmpty(stringVal(fv, "imp_tag"), fallbackTag, "default")
		if selTag == groupSelCreate {
			selTag = "default"
		}
		proxySel := nonEmpty(stringVal(fv, "imp_proxy_sel"), fallbackProxySel)
		customProxy := nonEmpty(stringVal(fv, "imp_proxy"), fallbackProxyURL)
		// Backward compatibility: if caller passed raw imp_proxy without imp_proxy_sel, honor it.
		if proxySel == "" && customProxy != "" {
			proxySel = proxySelCustom
		}
		defaultProxyID, defaultProxyURL := resolveProxySelection(proxySel, customProxy)

		added, updated, errs := p.importAuthSources(
			ctx, host,
			files,
			stringVal(fv, "imp_payload"),
			stringVal(fv, "imp_label"),
			selTag,
			defaultProxyID,
			defaultProxyURL,
			weight,
		)
		if added > 0 || updated > 0 {
			p.mu.Lock()
			p.showImportDrawer = false
			p.importFiles = nil
			p.importDraftLabel = ""
			p.importDraftTag = "default"
			p.importDraftWeight = ""
			p.importDraftProxySel = proxySelDirect
			p.importDraftProxy = ""
			p.importDraftPayload = ""
			p.importNewGroupTag = ""
			p.importNewGroupName = ""
			p.importResetSeq++
			p.mu.Unlock()
		}
		resp, _ := p.renderPoolPage(ctx)
		if len(errs) > 0 && added == 0 && updated == 0 {
			return resp.WithToast("导入失败: "+strings.Join(errs, "; "), sdui.ToneDanger), nil
		}
		msg := fmt.Sprintf("导入完成：新增 %d 个，更新 %d 个账号", added, updated)
		tone := sdui.ToneSuccess
		if len(errs) > 0 {
			msg += fmt.Sprintf("（%d 项跳过）", len(errs))
			tone = sdui.ToneWarning
		}
		return resp.WithToast(msg, tone).WithRefresh("providers"), nil

	// --- Selective Export Panel ---
	case act == "pool_toggle_export":
		accts := p.listPoolAccounts(ctx, host, "", "")
		if len(accts) == 0 {
			p.mu.Lock()
			p.showExportPanel = false
			p.mu.Unlock()
			resp, _ := p.renderPoolPage(ctx)
			return resp.WithToast("号池暂无可导出的账号", sdui.ToneWarning), nil
		}
		p.mu.Lock()
		p.showExportPanel = !p.showExportPanel
		if p.showExportPanel {
			p.showImportDrawer = false
			p.showGroupDrawer = false
			p.editingAcctID = ""
		}
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case strings.HasPrefix(act, "pool_toggle_select:"):
		id := strings.TrimPrefix(act, "pool_toggle_select:")
		p.mu.Lock()
		if p.selectedExportIDs == nil {
			p.selectedExportIDs = make(map[string]bool)
		}
		if p.selectedExportIDs[id] {
			delete(p.selectedExportIDs, id)
		} else if _, exists := p.poolAccounts[id]; exists {
			p.selectedExportIDs[id] = true
		}
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_export_select_all":
		accts := p.listPoolAccounts(ctx, host, "", "")
		p.mu.Lock()
		p.selectedExportIDs = make(map[string]bool, len(accts))
		for _, a := range accts {
			p.selectedExportIDs[a.ID] = true
		}
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_export_select_healthy":
		accts := p.listPoolAccounts(ctx, host, "", "")
		now := p.nowFn()
		p.mu.Lock()
		p.selectedExportIDs = make(map[string]bool)
		for _, a := range accts {
			if classifyPoolAccountStatus(a, now).Available {
				p.selectedExportIDs[a.ID] = true
			}
		}
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_export_select_group":
		accts := p.listPoolAccounts(ctx, host, "", "")
		p.mu.Lock()
		tag := strings.TrimSpace(p.filterGroupTag)
		p.selectedExportIDs = make(map[string]bool)
		for _, a := range accts {
			if tag == "" || normalizePoolTag(a.PoolTag) == tag {
				p.selectedExportIDs[a.ID] = true
			}
		}
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_export_select_invert":
		accts := p.listPoolAccounts(ctx, host, "", "")
		p.mu.Lock()
		nextSel := make(map[string]bool, len(accts))
		for _, a := range accts {
			if !p.selectedExportIDs[a.ID] {
				nextSel[a.ID] = true
			}
		}
		p.selectedExportIDs = nextSel
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_export_select_clear":
		p.mu.Lock()
		p.selectedExportIDs = make(map[string]bool)
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_export_set_format":
		nextFmt := resolveExportFormatSelection(fv["exp_format"], p.exportFormat)
		p.mu.Lock()
		p.exportFormat = nextFmt
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_export_toggle_proxies":
		p.mu.Lock()
		if b, ok := asBool(fv["exp_include_proxies"]); ok {
			p.exportIncludeProxies = b
		} else {
			p.exportIncludeProxies = !p.exportIncludeProxies
		}
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_export_download" || act == "pool_export_copy":
		accts := p.listPoolAccounts(ctx, host, "", "")
		hostProxies := p.listHostProxies(ctx, host)
		p.mu.RLock()
		fmtKey := nonEmpty(p.exportFormat, ExportFormatSub2API)
		incProxies := p.exportIncludeProxies
		selected := make([]PoolAccount, 0, len(p.selectedExportIDs))
		for _, a := range accts {
			if p.selectedExportIDs[a.ID] {
				cp := a
				if cp.ProxyID != "" {
					cp.ProxyURL = resolveProxyURLFromList(cp.ProxyID, cp.ProxyURL, hostProxies)
				}
				selected = append(selected, cp)
			}
		}
		p.mu.RUnlock()

		resp, _ := p.renderPoolPage(ctx)
		if len(selected) == 0 {
			return resp.WithToast("请先勾选至少 1 个要导出的账号", sdui.ToneWarning), nil
		}
		filename, content, err := exportPoolAccounts(selected, fmtKey, incProxies, p.nowFn())
		if err != nil {
			return resp.WithToast("生成导出数据失败: "+err.Error(), sdui.ToneDanger), nil
		}
		fmtName := "Sub2API 格式"
		if fmtKey == ExportFormatGeneric {
			fmtName = "通用 JSON 数组"
		}
		if act == "pool_export_copy" {
			return resp.
				WithCopyText(content).
				WithToast(fmt.Sprintf("已复制 %d 个账号的 %s 到剪贴板（含明文 Token，请妥善保管）", len(selected), fmtName), sdui.ToneSuccess), nil
		}
		return resp.
			WithDownload(filename, "application/json", content, true).
			WithToast(fmt.Sprintf("已准备好 %d 个账号的 %s，请在保存框中确认保存路径", len(selected), fmtName), sdui.ToneAccent), nil

	case act == "pool_import_local":
		tag := nonEmpty(stringVal(fv, "imp_tag"), p.importDraftTag, "default")
		if tag == groupSelCreate {
			tag = "default"
		}
		msg, err := p.importLocalCodexAuthFile(ctx, host, tag, stringVal(fv, "imp_proxy"))
		resp, _ := p.renderPoolPage(ctx)
		if err != nil {
			return resp.WithToast(err.Error(), sdui.ToneWarning), nil
		}
		return resp.WithToast(msg, sdui.ToneSuccess).WithRefresh("providers"), nil

	case act == "pool_probe_all":
		res, err := p.probePool(ctx, host, p.defaultProvID(), PlatformOpenAICodexOAuth, "")
		resp, _ := p.renderPoolPage(ctx)
		if err != nil {
			return resp.WithToast("探测失败: "+err.Error(), sdui.ToneDanger), nil
		}
		if !res.Healthy {
			return resp.WithToast("探测完成，但暂无可用账号: "+res.Error, sdui.ToneWarning).WithRefresh("providers"), nil
		}
		return resp.WithToast(fmt.Sprintf("全部探测完成 · %s · 平均 5h 占用 %.1f%%", res.BalanceText, res.WindowUsedPct), sdui.ToneSuccess).WithRefresh("providers"), nil

	case act == "pool_set_strategy":
		next := resolveStrategySelection(fv["pool_strategy"], p.poolStrategy)
		p.mu.Lock()
		p.poolStrategy = next
		p.mu.Unlock()
		_ = p.savePoolState(ctx, host)
		resp, _ := p.renderPoolPage(ctx)
		return resp.WithToast("选号策略已切换为："+poolStrategyOptions[strategyIndex(next)], sdui.ToneSuccess), nil

	case strings.HasPrefix(act, "pool_probe_acct:"):
		id := strings.TrimPrefix(act, "pool_probe_acct:")
		acct, err := p.probePoolAccount(ctx, host, id)
		resp, _ := p.renderPoolPage(ctx)
		if err != nil {
			return resp.WithToast("探测失败: "+err.Error(), sdui.ToneDanger), nil
		}
		return resp.WithToast(fmt.Sprintf("%s 探测正常 · 5h %.1f%% · %dms", acct.Label, acct.PrimaryUsedPct, acct.LastLatencyMs), sdui.ToneSuccess).WithRefresh("providers"), nil

	case strings.HasPrefix(act, "pool_refresh_acct:"):
		id := strings.TrimPrefix(act, "pool_refresh_acct:")
		acct, _, err := p.ensurePoolAccountToken(ctx, host, id, true)
		resp, _ := p.renderPoolPage(ctx)
		if err != nil {
			return resp.WithToast("强制续期失败: "+err.Error(), sdui.ToneDanger), nil
		}
		return resp.WithToast(fmt.Sprintf("%s Token 续期成功（%s）", acct.Label, formatAutoRefresh(acct.ExpiresAt, p.nowFn())), sdui.ToneSuccess), nil

	case strings.HasPrefix(act, "pool_toggle_acct:"):
		id := strings.TrimPrefix(act, "pool_toggle_acct:")
		var nextState bool
		var label string
		p.mu.Lock()
		if cur, ok := p.poolAccounts[id]; ok {
			cur.Enabled = !cur.Enabled
			cur.UpdatedAt = p.nowFn()
			p.poolAccounts[id] = cur
			nextState = cur.Enabled
			label = cur.Label
		}
		p.mu.Unlock()
		_ = p.savePoolState(ctx, host)
		resp, _ := p.renderPoolPage(ctx)
		if nextState {
			return resp.WithToast("已启用账号："+label, sdui.ToneSuccess).WithRefresh("providers"), nil
		}
		return resp.WithToast("已禁用账号："+label, sdui.ToneNeutral).WithRefresh("providers"), nil

	case strings.HasPrefix(act, "pool_clear_cooldown:"):
		id := strings.TrimPrefix(act, "pool_clear_cooldown:")
		p.mu.Lock()
		if cur, ok := p.poolAccounts[id]; ok {
			cur.CooldownUntil = time.Time{}
			cur.ConsecutiveErrs = 0
			cur.Healthy = true
			cur.RevokedPermanent = false
			cur.RevokedReason = ""
			cur.LastError = ""
			cur.UpdatedAt = p.nowFn()
			p.poolAccounts[id] = cur
		}
		p.mu.Unlock()
		_ = p.savePoolState(ctx, host)
		resp, _ := p.renderPoolPage(ctx)
		return resp.WithToast("已解除冷却状态，账号重新参与调度", sdui.ToneSuccess).WithRefresh("providers"), nil

	// --- Inline Edit Account ---
	case strings.HasPrefix(act, "pool_edit_acct:"):
		id := strings.TrimPrefix(act, "pool_edit_acct:")
		p.mu.Lock()
		p.editingAcctID = id
		p.showImportDrawer = false
		p.showGroupDrawer = false
		p.showExportPanel = false
		if cur, ok := p.poolAccounts[id]; ok {
			p.editDraftTag = normalizePoolTag(cur.PoolTag)
			p.editDraftProxySel, p.editDraftCustomProxy = proxySelectionFromAccount(cur.ProxyID, cur.ProxyURL)
		}
		p.editNewGroupTag = ""
		p.editNewGroupName = ""
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_edit_group_changed":
		p.mu.Lock()
		if t := strings.TrimSpace(stringVal(fv, "edit_tag")); t != "" {
			p.editDraftTag = t
		}
		if ps := strings.TrimSpace(stringVal(fv, "edit_proxy_sel")); ps != "" {
			p.editDraftProxySel = ps
		}
		if _, ok := fv["edit_proxy"]; ok {
			p.editDraftCustomProxy = stringVal(fv, "edit_proxy")
		}
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_edit_create_group":
		saved, _, err := p.upsertPoolGroup(ctx, host, PoolGroup{
			Tag:  stringVal(fv, "edit_new_grp_tag"),
			Name: stringVal(fv, "edit_new_grp_name"),
			Tone: "accent",
		})
		if err != nil {
			resp, _ := p.renderPoolPage(ctx)
			return resp.WithToast("创建分组失败: "+err.Error(), sdui.ToneDanger), nil
		}
		p.mu.Lock()
		p.editDraftTag = saved.Tag
		p.editNewGroupTag = ""
		p.editNewGroupName = ""
		p.mu.Unlock()
		resp, _ := p.renderPoolPage(ctx)
		return resp.WithToast(fmt.Sprintf("已创建并选中分组：%s (%s)", saved.Name, saved.Tag), sdui.ToneSuccess).WithRefresh("providers"), nil

	case act == "pool_edit_cancel_new_group":
		p.mu.Lock()
		if cur, ok := p.poolAccounts[p.editingAcctID]; ok {
			p.editDraftTag = normalizePoolTag(cur.PoolTag)
		} else {
			p.editDraftTag = "default"
		}
		p.editNewGroupTag = ""
		p.editNewGroupName = ""
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_edit_proxy_changed":
		p.mu.Lock()
		if ps := strings.TrimSpace(stringVal(fv, "edit_proxy_sel")); ps != "" {
			p.editDraftProxySel = ps
		}
		if _, ok := fv["edit_proxy"]; ok {
			p.editDraftCustomProxy = stringVal(fv, "edit_proxy")
		}
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_cancel_edit":
		p.mu.Lock()
		p.editingAcctID = ""
		p.mu.Unlock()
		return p.renderPoolPage(ctx)

	case act == "pool_save_edit":
		p.mu.Lock()
		id := p.editingAcctID
		cur, ok := p.poolAccounts[id]
		if ok {
			if lbl := strings.TrimSpace(stringVal(fv, "edit_label")); lbl != "" {
				cur.Label = lbl
			}
			nextTag := nonEmpty(stringVal(fv, "edit_tag"), p.editDraftTag, cur.PoolTag, "default")
			if nextTag == groupSelCreate {
				nextTag = normalizePoolTag(cur.PoolTag)
			}
			cur.PoolTag = normalizePoolTag(nextTag)
			proxySel := nonEmpty(stringVal(fv, "edit_proxy_sel"), p.editDraftProxySel)
			customProxy := nonEmpty(stringVal(fv, "edit_proxy"), p.editDraftCustomProxy)
			if proxySel == "" && customProxy != "" {
				proxySel = proxySelCustom
			}
			cur.ProxyID, cur.ProxyURL = resolveProxySelection(proxySel, customProxy)
			if w, err := strconv.Atoi(strings.TrimSpace(stringVal(fv, "edit_weight"))); err == nil && w > 0 {
				if w > 100 {
					w = 100
				}
				cur.Weight = w
			}
			if r5, err := strconv.ParseFloat(strings.TrimSpace(stringVal(fv, "edit_reserve_5h")), 64); err == nil {
				if r5 < 0 {
					r5 = 0
				}
				if r5 > 95 {
					r5 = 95
				}
				cur.ReserveHourlyPct = r5
			}
			if r7, err := strconv.ParseFloat(strings.TrimSpace(stringVal(fv, "edit_reserve_7d")), 64); err == nil {
				if r7 < 0 {
					r7 = 0
				}
				if r7 > 95 {
					r7 = 95
				}
				cur.ReserveWeeklyPct = r7
			}
			if mc, err := strconv.Atoi(strings.TrimSpace(stringVal(fv, "edit_max_conc"))); err == nil && mc >= 0 {
				if mc > 64 {
					mc = 64
				}
				cur.MaxConcurrency = mc
			}
			if rt := strings.TrimSpace(stringVal(fv, "edit_refresh_token")); rt != "" {
				cur.RefreshToken = rt
				cur.RevokedPermanent = false
				cur.RevokedReason = ""
				cur.Healthy = true
			}
			cur.UpdatedAt = p.nowFn()
			p.poolAccounts[id] = cur
			p.ensureDefaultGroupsLocked()
			p.editingAcctID = ""
		}
		p.mu.Unlock()
		_ = p.savePoolState(ctx, host)
		resp, _ := p.renderPoolPage(ctx)
		return resp.WithToast("已保存账号配置", sdui.ToneSuccess).WithRefresh("providers"), nil

	case strings.HasPrefix(act, "pool_delete_acct:"):
		id := strings.TrimPrefix(act, "pool_delete_acct:")
		p.deletePoolAccount(ctx, host, id)
		p.mu.Lock()
		if p.editingAcctID == id {
			p.editingAcctID = ""
		}
		delete(p.selectedExportIDs, id)
		p.mu.Unlock()
		resp, _ := p.renderPoolPage(ctx)
		return resp.WithToast("已从号池移除该账号", sdui.ToneNeutral).WithRefresh("providers"), nil

	default:
		resp, _ := p.renderPoolPage(ctx)
		return resp.WithToast("未知号池操作: "+act, sdui.ToneWarning), nil
	}
}

func formatAccountDetailText(a PoolAccount) string {
	if a.TotalTokens > 0 {
		return formatCompactTokens(a.TotalTokens) + " tokens"
	}
	return ""
}

func formatCountdownShort(d time.Duration) string {
	if d <= 0 {
		return "即将"
	}
	days := int(d / (24 * time.Hour))
	d -= time.Duration(days) * 24 * time.Hour
	hours := int(d / time.Hour)
	d -= time.Duration(hours) * time.Hour
	mins := int(d / time.Minute)
	if days > 0 {
		return fmt.Sprintf("%d天%d小时", days, hours)
	}
	if hours > 0 {
		return fmt.Sprintf("%d小时%d分", hours, mins)
	}
	if mins < 1 {
		mins = 1
	}
	return fmt.Sprintf("%d分钟", mins)
}

func formatCompactTokens(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2fB", float64(n)/1e9)
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	default:
		return strconv.FormatInt(n, 10)
	}
}

func formatLatencyShort(ms int) string {
	if ms <= 0 {
		return "—"
	}
	return fmt.Sprintf("%dms", ms)
}

func formatOptionalFloat(v float64) string {
	if v <= 0 {
		return ""
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func formatOptionalInt(v int) string {
	if v <= 0 {
		return ""
	}
	return strconv.Itoa(v)
}

func maskMiddle(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "—"
	}
	if len(s) <= 10 {
		return s
	}
	return s[:4] + "…" + s[len(s)-4:]
}
