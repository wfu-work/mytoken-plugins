package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

var mailTabLabels = []string{
	"概览与发送记录",
	"邮件服务器",
	"消息内容面板",
	"告警规则与 API",
}

var tplCategoryLabels = []string{
	"全部场景",
	"网关与渠道告警",
	"费用与额度预警",
	"账号与安全通知",
	"商业化与自定义",
}

var tplCategoryKeys = []string{
	"all",
	CatGateway,
	CatBilling,
	CatAccount,
	CatCommerce,
}

func resolveTabIndex(raw any, fallback int) int {
	switch v := raw.(type) {
	case int:
		if v >= 0 && v < len(mailTabLabels) {
			return v
		}
	case float64:
		idx := int(v)
		if idx >= 0 && idx < len(mailTabLabels) {
			return idx
		}
	case string:
		s := strings.TrimSpace(v)
		if idx, err := strconv.Atoi(s); err == nil && idx >= 0 && idx < len(mailTabLabels) {
			return idx
		}
		for i, lbl := range mailTabLabels {
			if s == lbl {
				return i
			}
		}
	}
	return fallback
}

func resolveCategorySelection(raw any, fallback string) string {
	switch v := raw.(type) {
	case int:
		if v >= 0 && v < len(tplCategoryKeys) {
			return tplCategoryKeys[v]
		}
	case float64:
		idx := int(v)
		if idx >= 0 && idx < len(tplCategoryKeys) {
			return tplCategoryKeys[idx]
		}
	case string:
		s := strings.TrimSpace(v)
		if idx, err := strconv.Atoi(s); err == nil && idx >= 0 && idx < len(tplCategoryKeys) {
			return tplCategoryKeys[idx]
		}
		for i, lbl := range tplCategoryLabels {
			if s == lbl || s == tplCategoryKeys[i] {
				return tplCategoryKeys[i]
			}
		}
	}
	return nonEmpty(fallback, "all")
}

func categoryIndex(key string) int {
	for i, k := range tplCategoryKeys {
		if k == key {
			return i
		}
	}
	return 0
}

// GetPatches implements sidecar.UIHandler (mail-notify contributes a full sidebar page without table patches).
func (p *MailNotifyPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return nil, nil
}

// RenderView renders the 4-Tab Meso SDUI Mail Service & Notification Center page.
func (p *MailNotifyPlugin) RenderView(ctx context.Context, _ sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	_, vaultBacked := p.ensureSealKey(ctx, host)

	p.mu.RLock()
	activeTab := p.activeTab
	cfg := p.serverCfg
	rules := p.rules
	deliveries := append([]DeliveryRecord(nil), p.deliveries...)
	selCat := nonEmpty(p.selectedCategory, "all")
	selTplID := p.selectedTplID
	showNewTpl := p.showNewTplDrawer
	prevSub := p.previewSubject
	prevBody := p.previewBody
	connText := p.lastConnTestText
	connOK := p.lastConnTestOK
	p.mu.RUnlock()

	allTpls := p.orderedTemplates("")
	enabledTpls := 0
	for _, t := range allTpls {
		if t.Enabled {
			enabledTpls++
		}
	}
	var sentCnt, failCnt, suppCnt int
	for _, d := range deliveries {
		switch d.Status {
		case "sent":
			sentCnt++
		case "failed":
			failCnt++
		case "suppressed":
			suppCnt++
		}
	}

	serverStatus := "未启用"
	serverSub := "请在「邮件服务器」完成配置"
	serverTone := sdui.ToneWarning
	if cfg.Enabled {
		serverTone = sdui.ToneSuccess
		switch cfg.Transport {
		case TransportResend:
			serverStatus = "Resend API 就绪"
			serverSub = nonEmpty(cfg.FromEmail, "HTTPS 发信")
		case TransportCustomHTTP:
			serverStatus = "HTTP Mailer 就绪"
			serverSub = nonEmpty(cfg.FromEmail, "自定义接口")
		default:
			serverStatus = fmt.Sprintf("SMTP (%s)", strings.ToUpper(nonEmpty(cfg.TLSMode, TLSModeStartTLS)))
			serverSub = fmt.Sprintf("%s:%d", nonEmpty(cfg.SMTPHost, "未填主机"), cfg.SMTPPort)
		}
	}

	vaultBadge := "本地 AES 密文"
	if vaultBacked {
		vaultBadge = "Vault 密文保护"
	}

	// Top KPI Strip + 4-Tab Navigation Bar
	sections := []sdui.UINode{
		sdui.Grid(4,
			sdui.KpiMetric("发信通道状态", serverStatus, serverSub, serverTone),
			sdui.KpiMetric("发送成功 / 失败", fmt.Sprintf("%d / %d", sentCnt, failCnt), fmt.Sprintf("冷却或限频拦截 %d 封", suppCnt), func() sdui.Tone {
				if failCnt > 0 {
					return sdui.ToneWarning
				}
				return sdui.ToneSuccess
			}()),
			sdui.KpiMetric("已启用消息模板", fmt.Sprintf("%d / %d", enabledTpls, len(allTpls)), "支持 4 大类场景 + 自定义", sdui.ToneAccent),
			sdui.KpiMetric("凭据加密保护", vaultBadge, fmt.Sprintf("限频 %d 封/小时", maxInt(1, cfg.HourlyLimit)), func() sdui.Tone {
				if vaultBacked {
					return sdui.ToneSuccess
				}
				return sdui.ToneNeutral
			}()),
		).WithID("mail-kpi-grid"),
		sdui.Row(
			sdui.Segmented("mail_active_tab", mailTabLabels, mailTabLabels[activeTab]).
				WithID("mail-tab-switcher").
				WithProp("value", activeTab).
				WithAction("mail_switch_tab"),
		).WithProp("gap", 8),
	}

	switch activeTab {
	case 1:
		sections = append(sections, p.buildServerConfigTab(cfg, connText, connOK))
	case 2:
		sections = append(sections, p.buildTemplatesPanelTab(selCat, selTplID, showNewTpl, prevSub, prevBody, cfg))
	case 3:
		sections = append(sections, p.buildRulesAndAPITab(rules, cfg))
	default:
		sections = append(sections, p.buildOverviewAndLogsTab(cfg, allTpls, deliveries)...)
	}

	root := sdui.Column(sections...).WithID("mail-notify-page-root").WithProp("gap", 12)
	return sdui.Response(&root), nil
}

func (p *MailNotifyPlugin) buildOverviewAndLogsTab(cfg MailServerConfig, allTpls []MailTemplate, deliveries []DeliveryRecord) []sdui.UINode {
	tplOpts := []string{"adhoc (自由撰写邮件)"}
	for _, t := range allTpls {
		tplOpts = append(tplOpts, fmt.Sprintf("%s · %s", t.ID, t.Name))
	}

	quickSend := sdui.MesoCard("快捷发信与场景试发",
		sdui.Column(
			sdui.Text("可直接向任意收件人发送自定义通知邮件，或选择任意场景模板按模拟变量立即发送验证送达效果。").WithProp("muted", true),
			sdui.Row(
				sdui.Input("quick_to", "收件人邮箱（留空发往默认管理员邮箱）", cfg.DefaultRecipients).WithProp("label", "收件人 To").WithProp("grow", true),
				sdui.Select("quick_tpl", tplOpts, tplOpts[0]).WithProp("label", "发信模式 / 模板").WithProp("grow", true),
			).WithProp("gap", 10),
			sdui.Input("quick_subject", "自由撰写时的邮件主题（选模板时自动使用模板主题）", "[myToken] 系统通知").WithProp("label", "邮件主题").WithProp("grow", true),
			sdui.Input("quick_body", "自由撰写时的正文（支持 Markdown：### 标题、- 列表、**加粗**）...", "").
				WithProp("label", "邮件正文（自由模式）").
				WithProp("multiline", true).
				WithProp("height", 84),
			sdui.Row(
				sdui.Button("立即发送邮件", "mail_quick_send", sdui.ToneAccent).WithID("mail-btn-quick-send"),
				sdui.Button("发送测试连接信", "mail_send_test", sdui.ToneNeutral),
			).WithProp("gap", 8),
		).WithProp("gap", 10),
	).WithID("mail-quick-send-card")

	var logChildren []sdui.UINode
	if len(deliveries) == 0 {
		logChildren = append(logChildren,
			sdui.Text("暂无邮件发送记录。配置好邮件服务器后，点击「发送测试连接信」或触发网关告警即可在此查看审计记录。").WithProp("muted", true),
		)
	} else {
		limit := len(deliveries)
		if limit > 15 {
			limit = 15
		}
		for i := 0; i < limit; i++ {
			d := deliveries[i]
			tone := sdui.ToneSuccess
			stText := "已发送"
			if d.Status == "failed" {
				tone = sdui.ToneDanger
				stText = "失败"
			} else if d.Status == "suppressed" {
				tone = sdui.ToneWarning
				stText = "已拦截"
			}
			metaText := fmt.Sprintf("%s · 模板: %s · 通道: %s · 耗时 %dms · 收件人: %s",
				d.Timestamp.Format("01-02 15:04:05"),
				nonEmpty(d.TemplateID, "adhoc"),
				strings.ToUpper(nonEmpty(d.Transport, TransportSMTP)),
				d.LatencyMs,
				strings.Join(d.To, ", "),
			)
			rowChildren := []sdui.UINode{
				sdui.Row(
					sdui.StatusPill(stText, tone),
					sdui.Text(d.Subject).WithProp("weight", "medium").WithProp("grow", true),
					sdui.Button("重发", "mail_resend:"+d.ID, sdui.ToneNeutral),
				).WithProp("gap", 8).WithProp("align", "center"),
				sdui.Text(metaText).WithProp("muted", true),
			}
			if d.Error != "" {
				rowChildren = append(rowChildren, sdui.StatusPill("详情: "+d.Error, sdui.ToneDanger))
			}
			logChildren = append(logChildren,
				sdui.Column(rowChildren...).WithProp("gap", 4),
				sdui.Divider(),
			)
		}
	}

	logsCard := sdui.MesoCard(fmt.Sprintf("最近发送审计日志（共 %d 条）", len(deliveries)),
		sdui.Column(logChildren...).WithProp("gap", 8),
	).WithID("mail-deliveries-card")

	return []sdui.UINode{quickSend, logsCard}
}

func (p *MailNotifyPlugin) buildServerConfigTab(cfg MailServerConfig, connText string, connOK bool) sdui.UINode {
	presetOpts := make([]string, 0, len(mailServerPresets))
	selectedPresetOpt := mailServerPresets[0].ID + " · " + mailServerPresets[0].Name
	presetHint := mailServerPresets[0].Hint
	for _, pr := range mailServerPresets {
		opt := pr.ID + " · " + pr.Name
		presetOpts = append(presetOpts, opt)
		if pr.ID == cfg.PresetID {
			selectedPresetOpt = opt
			presetHint = pr.Hint
		}
	}

	transportOpts := []string{
		TransportSMTP + " · 标准 SMTP (SSL/STARTTLS)",
		TransportResend + " · Resend HTTP API",
		TransportCustomHTTP + " · 自定义 HTTP Mailer",
	}
	curTransport := transportOpts[0]
	for _, opt := range transportOpts {
		if strings.HasPrefix(opt, cfg.Transport+" ") {
			curTransport = opt
			break
		}
	}

	tlsOpts := []string{
		TLSModeSSL + " · 隐式 SSL/TLS (推荐 465)",
		TLSModeStartTLS + " · STARTTLS 加密升级 (推荐 587)",
		TLSModePlain + " · 明文内网中继 (25)",
	}
	curTLS := tlsOpts[0]
	for _, opt := range tlsOpts {
		if strings.HasPrefix(opt, cfg.TLSMode+" ") {
			curTLS = opt
			break
		}
	}

	secretPlaceholder := "填写 SMTP 授权码 / 密码或 Resend API Key (re_...)"
	if cfg.Secret != "" || cfg.EncSecret != "" {
		secretPlaceholder = "已加密保存（留空保持原密钥不变，填写则更新）"
	}

	children := []sdui.UINode{
		sdui.SettingRow(
			"启用邮件发信服务",
			"关闭时所有自动告警与宿主联动发信均静默跳过（手动测试发信仍可用）",
			sdui.Switch("srv_enabled", cfg.Enabled).WithID("mail-switch-enabled"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Select("srv_preset", presetOpts, selectedPresetOpt).WithProp("label", "一键邮箱厂商预设").WithProp("grow", true),
			sdui.Button("应用预设参数", "mail_apply_preset", sdui.ToneNeutral).WithID("mail-btn-apply-preset"),
		).WithProp("gap", 10).WithProp("align", "end"),
		sdui.Badge("厂商提示："+presetHint, sdui.ToneAccent),
		sdui.Row(
			sdui.Select("srv_transport", transportOpts, curTransport).WithProp("label", "发信通道类型").WithProp("grow", true),
			sdui.Select("srv_tls_mode", tlsOpts, curTLS).WithProp("label", "SMTP 加密模式").WithProp("grow", true),
		).WithProp("gap", 10),
		sdui.Row(
			sdui.Input("srv_smtp_host", "smtp.qq.com / smtp.gmail.com", cfg.SMTPHost).WithProp("label", "SMTP 主机地址").WithProp("grow", true),
			sdui.Input("srv_smtp_port", "465 / 587", strconv.Itoa(maxInt(25, cfg.SMTPPort))).WithProp("label", "SMTP 端口").WithProp("width", 130),
		).WithProp("gap", 10),
		sdui.Input("srv_http_endpoint", "https://api.resend.com/emails（仅 Resend / HTTP 模式使用）", cfg.HTTPEndpoint).
			WithProp("label", "HTTP Mailer 接口地址（可选）").
			WithProp("grow", true),
		sdui.Row(
			sdui.Input("srv_username", "发件邮箱账号或 SMTP 用户名", cfg.Username).WithProp("label", "SMTP 认证账号").WithProp("grow", true),
			sdui.SecretInput("srv_secret", secretPlaceholder).WithProp("label", "密码 / 授权码 / API Key").WithProp("grow", true),
		).WithProp("gap", 10),
		sdui.Row(
			sdui.Input("srv_from_name", "myToken 通知中心", cfg.FromName).WithProp("label", "发件人显示名 (From Name)").WithProp("grow", true),
			sdui.Input("srv_from_email", "noreply@example.com", cfg.FromEmail).WithProp("label", "发件人邮箱 (From Email)").WithProp("grow", true),
		).WithProp("gap", 10),
		sdui.Row(
			sdui.Input("srv_reply_to", "可选回邮地址 support@example.com", cfg.ReplyTo).WithProp("label", "Reply-To 回复邮箱").WithProp("grow", true),
			sdui.Input("srv_default_to", "admin@example.com, ops@example.com", cfg.DefaultRecipients).WithProp("label", "默认管理员收件人（逗号分隔）").WithProp("grow", true),
		).WithProp("gap", 10),
		sdui.Row(
			sdui.Input("srv_hourly_limit", "60", strconv.Itoa(maxInt(1, cfg.HourlyLimit))).WithProp("label", "每小时发信上限").WithProp("width", 160),
			sdui.Input("srv_timeout", "12", strconv.Itoa(maxInt(3, cfg.TimeoutSeconds))).WithProp("label", "连接超时 (秒)").WithProp("width", 140),
			sdui.SettingRow("允许自签名 TLS 证书", "仅用于企业内网自建中继", sdui.Switch("srv_skip_tls", cfg.SkipTLSVerify)),
		).WithProp("gap", 12).WithProp("wrap", true),
		sdui.Divider(),
		sdui.Row(
			sdui.Input("srv_test_to", "可选测试收件邮箱（留空发往默认管理员邮箱）", cfg.DefaultRecipients).WithProp("label", "测试收件人").WithProp("grow", true),
		).WithProp("gap", 10),
		sdui.Row(
			sdui.Button("保存服务器配置", "mail_save_server", sdui.ToneAccent).WithID("mail-btn-save-server"),
			sdui.Button("测试连接握手", "mail_test_conn", sdui.ToneNeutral).WithID("mail-btn-test-conn"),
			sdui.Button("发送测试邮件", "mail_send_test", sdui.ToneNeutral).WithID("mail-btn-send-test"),
		).WithProp("gap", 8).WithProp("wrap", true),
	}

	if connText != "" {
		tone := sdui.ToneSuccess
		if !connOK {
			tone = sdui.ToneDanger
		}
		children = append(children, sdui.StatusPill(connText, tone))
	}

	return sdui.MesoCard("邮件服务器与发信通道配置", sdui.Column(children...).WithProp("gap", 10)).
		WithID("mail-server-config-card")
}

func (p *MailNotifyPlugin) buildTemplatesPanelTab(selCat, selTplID string, showNewTpl bool, prevSub, prevBody string, cfg MailServerConfig) sdui.UINode {
	catIdx := categoryIndex(selCat)
	filtered := p.orderedTemplates(selCat)
	if len(filtered) == 0 {
		filtered = p.orderedTemplates("")
	}

	var curTpl MailTemplate
	foundCur := false
	tplOpts := make([]string, 0, len(filtered))
	selectedOpt := ""
	for _, t := range filtered {
		st := "启用"
		if !t.Enabled {
			st = "停用"
		}
		opt := fmt.Sprintf("%s · %s [%s]", t.ID, t.Name, st)
		tplOpts = append(tplOpts, opt)
		if t.ID == selTplID {
			curTpl = t
			selectedOpt = opt
			foundCur = true
		}
	}
	if !foundCur && len(filtered) > 0 {
		curTpl = filtered[0]
		selectedOpt = tplOpts[0]
	}

	rcptOpts := []string{
		RecipientAdmin + " · 默认管理员邮箱",
		RecipientTargetUser + " · 触发事件的用户本人 (回退管理员)",
		RecipientCustom + " · 指定覆盖收件人列表",
	}
	curRcpt := rcptOpts[0]
	for _, opt := range rcptOpts {
		if strings.HasPrefix(opt, curTpl.RecipientMode+" ") {
			curRcpt = opt
			break
		}
	}

	fmtOpts := []string{
		FormatMarkdown + " · Markdown（自动渲染 Meso HTML 卡片）",
		FormatHTML + " · 原生 HTML 片段",
	}
	curFmt := fmtOpts[0]
	if curTpl.BodyFormat == FormatHTML {
		curFmt = fmtOpts[1]
	}

	varListText := "支持变量：无固定变量（可自由使用 {{app_name}} {{time}} 及自定义键）"
	if len(curTpl.Variables) > 0 {
		chips := make([]string, 0, len(curTpl.Variables))
		for _, v := range curTpl.Variables {
			chips = append(chips, "{{"+v+"}}")
		}
		varListText = "可用动态变量：" + strings.Join(chips, "  ")
	}

	var children []sdui.UINode
	children = append(children,
		sdui.Row(
			sdui.Segmented("tpl_cat_seg", tplCategoryLabels, tplCategoryLabels[catIdx]).
				WithID("mail-tpl-cat-seg").
				WithProp("value", catIdx).
				WithAction("mail_tpl_filter_cat"),
			sdui.Button("+ 新建自定义模板", "mail_toggle_new_tpl", sdui.ToneNeutral).WithID("mail-btn-new-tpl"),
		).WithProp("gap", 10).WithProp("align", "center").WithProp("wrap", true),
	)

	if showNewTpl {
		children = append(children,
			sdui.MesoCard("创建自定义消息模板",
				sdui.Column(
					sdui.Row(
						sdui.Input("new_tpl_id", "英文唯一标识，如 order_refund", "").WithProp("label", "模板 ID").WithProp("grow", true),
						sdui.Input("new_tpl_name", "中文展示名称，如 退款到账通知", "").WithProp("label", "模板名称").WithProp("grow", true),
					).WithProp("gap", 10),
					sdui.Input("new_tpl_subject", "[{{app_name}}] 自定义通知 · {{title}}", "[{{app_name}}] {{title}}").WithProp("label", "默认邮件主题").WithProp("grow", true),
					sdui.Input("new_tpl_body", "### {{title}}\n\n{{content}}", "### {{title}}\n\n- **通知内容**：{{content}}\n- **发送时间**：{{time}}").
						WithProp("label", "默认正文内容").
						WithProp("multiline", true).
						WithProp("height", 90),
					sdui.Row(
						sdui.Button("创建并编辑", "mail_create_tpl", sdui.ToneAccent).WithID("mail-btn-create-tpl"),
						sdui.Button("取消", "mail_toggle_new_tpl", sdui.ToneNeutral),
					).WithProp("gap", 8),
				).WithProp("gap", 8),
			).WithID("mail-new-tpl-card"),
		)
	}

	if foundCur || len(filtered) > 0 {
		tplBadge := "官方内置模板"
		if !curTpl.Builtin {
			tplBadge = "用户自定义模板"
		}
		actions := []sdui.UINode{
			sdui.Button("保存模板内容", "mail_save_tpl", sdui.ToneAccent).WithID("mail-btn-save-tpl"),
			sdui.Button("渲染预览", "mail_preview_tpl", sdui.ToneNeutral).WithID("mail-btn-preview-tpl"),
			sdui.Button("用模拟数据发测试信", "mail_test_tpl", sdui.ToneNeutral).WithID("mail-btn-test-tpl"),
		}
		if curTpl.Builtin {
			actions = append(actions, sdui.Button("恢复默认文案", "mail_reset_tpl", sdui.ToneNeutral))
		} else {
			actions = append(actions, sdui.Button("删除此模板", "mail_delete_tpl", sdui.ToneDanger))
		}

		children = append(children,
			sdui.Divider(),
			sdui.Row(
				sdui.Select("tpl_selector", tplOpts, selectedOpt).
					WithID("mail-tpl-selector").
					WithProp("label", "选择消息场景模板").
					WithProp("grow", true).
					WithAction("mail_select_tpl"),
				sdui.Badge(categoryLabel(curTpl.Category), sdui.ToneAccent),
				sdui.Badge(tplBadge, sdui.ToneNeutral),
			).WithProp("gap", 10).WithProp("align", "end").WithProp("wrap", true),
			sdui.Text(curTpl.Description).WithProp("muted", true),
			sdui.SettingRow(
				"启用该场景邮件通知",
				"停用后该类触发事件不会发送邮件（不影响其它场景）",
				sdui.Switch("tpl_enabled", curTpl.Enabled).WithID("mail-tpl-switch-enabled"),
			),
			sdui.Row(
				sdui.Select("tpl_rcpt_mode", rcptOpts, curRcpt).WithProp("label", "收件人策略").WithProp("grow", true),
				sdui.Select("tpl_format", fmtOpts, curFmt).WithProp("label", "正文格式").WithProp("grow", true),
			).WithProp("gap", 10),
			sdui.Row(
				sdui.Input("tpl_custom_rcpts", "覆盖收件人（仅「指定覆盖」模式生效，逗号分隔）", curTpl.CustomRecipients).WithProp("label", "覆盖收件人").WithProp("grow", true),
				sdui.Input("tpl_cooldown", "300", strconv.Itoa(maxInt(0, curTpl.CooldownSeconds))).WithProp("label", "防轰炸冷却 (秒)").WithProp("width", 140),
				sdui.Input("tpl_accent", "#007AFF", nonEmpty(curTpl.AccentColor, "#007AFF")).WithProp("label", "主题强调色").WithProp("width", 120),
			).WithProp("gap", 10),
			sdui.Input("tpl_subject", "邮件主题，支持 {{变量}}", curTpl.Subject).WithProp("label", "邮件主题 (Subject)").WithProp("grow", true),
			sdui.Badge(varListText, sdui.ToneNeutral),
			sdui.Input("tpl_body", "邮件正文模板...", curTpl.Body).
				WithID("mail-tpl-body-editor").
				WithProp("label", "消息内容正文模板").
				WithProp("multiline", true).
				WithProp("height", 170),
			sdui.Input("tpl_test_to", "试发样信收件人（留空发往默认管理员邮箱）", cfg.DefaultRecipients).
				WithProp("label", "测试样信收件邮箱").
				WithProp("grow", true),
			sdui.Row(actions...).WithProp("gap", 8).WithProp("wrap", true),
		)

		if prevSub != "" || prevBody != "" {
			children = append(children,
				sdui.Divider(),
				sdui.MesoCard("渲染效果预览 · "+prevSub,
					sdui.Markdown(prevBody),
				).WithID("mail-tpl-preview-card"),
			)
		}
	}

	return sdui.MesoCard("不同类型消息内容面板（10 套场景模板 + 自定义）", sdui.Column(children...).WithProp("gap", 10)).
		WithID("mail-templates-panel-card")
}

func (p *MailNotifyPlugin) buildRulesAndAPITab(rules AlertRules, cfg MailServerConfig) sdui.UINode {
	apiSnippet := "```bash\n" +
		"# 1. 按场景模板发信（推荐：宿主/其他插件/外部脚本统一调用）\n" +
		"curl -X POST http://127.0.0.1:3333/api/v1/plugins/mytoken-mail-notify/http/send-template \\\n" +
		"  -H 'Content-Type: application/json' \\\n" +
		"  -d '{\"template_id\":\"auth_verify_code\",\"to\":\"user@example.com\",\"vars\":{\"code\":\"842916\",\"action_name\":\"安全登录\",\"expire_minutes\":\"10\"}}'\n\n" +
		"# 2. 自由主题与正文发信\n" +
		"curl -X POST http://127.0.0.1:3333/api/v1/plugins/mytoken-mail-notify/http/send \\\n" +
		"  -H 'Content-Type: application/json' \\\n" +
		"  -d '{\"to\":\"ops@example.com\",\"subject\":\"自定义告警\",\"body\":\"### 通知\\n- 服务已恢复\"}'\n" +
		"```"

	return sdui.Column(
		sdui.MesoCard("网关自动触发规则与每日日报",
			sdui.Column(
				sdui.SettingRow("上游故障切换 (Failover) 自动发信", "使用 provider_failover 模板通知管理员", sdui.Switch("rule_failover", rules.AlertOnFailover)),
				sdui.SettingRow("429 / 5xx 错误尖峰自动发信", "5 分钟内错误达到阈值后触发 error_burst 模板", sdui.Switch("rule_error_burst", rules.AlertOnErrorBurst)),
				sdui.SettingRow("日预算 / 余额预警自动发信", "费用越过日预算阈值时触发 budget_alert 模板", sdui.Switch("rule_budget", rules.AlertOnBudget)),
				sdui.SettingRow("5h / 周限窗口红线自动发信", "基于网关透传的上游限流响应头触发 quota_threshold 模板", sdui.Switch("rule_quota", rules.AlertOnQuota)),
				sdui.SettingRow("每晚 21:00 定时发送用量日报", "汇总当日请求数、Token 分布、费用与热门模型", sdui.Switch("rule_daily_digest", rules.DailyDigestEnabled)),
				sdui.Divider(),
				sdui.Row(
					sdui.Input("rule_burst_thr", "3", strconv.Itoa(maxInt(1, rules.ErrorBurstThreshold))).WithProp("label", "5m 错误尖峰阈值 (次)").WithProp("grow", true),
					sdui.Input("rule_budget_pct", "80", strconv.Itoa(maxInt(1, rules.BudgetAlertPct))).WithProp("label", "预算告警线 (%)").WithProp("grow", true),
					sdui.Input("rule_quota_pct", "90", strconv.Itoa(maxInt(1, rules.QuotaAlertPct))).WithProp("label", "窗口额度红线 (%)").WithProp("grow", true),
					sdui.Input("rule_app_name", "myToken", nonEmpty(cfg.AppName, "myToken")).WithProp("label", "邮件品牌名").WithProp("grow", true),
				).WithProp("gap", 10),
				sdui.Row(
					sdui.Button("保存告警规则", "mail_save_rules", sdui.ToneAccent).WithID("mail-btn-save-rules"),
					sdui.Button("立即发送今日日报", "mail_send_digest_now", sdui.ToneNeutral),
				).WithProp("gap", 8),
			).WithProp("gap", 10),
		).WithID("mail-rules-card"),
		sdui.MesoCard("全系统统一发信 HTTP API（供宿主与插件调用）",
			sdui.Column(
				sdui.Text("宿主服务（新建用户欢迎信、余额充值/不足提醒）已自动桥接本插件；其它插件或外部系统也可直接调用以下接口：").WithProp("muted", true),
				sdui.Markdown(apiSnippet),
			).WithProp("gap", 8),
		).WithID("mail-api-guide-card"),
	).WithProp("gap", 12)
}

// HandleEvent processes all interactive actions across the 4 tabs of the Mail Center.
func (p *MailNotifyPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	act := strings.TrimSpace(ev.ActionID)
	fv := ev.FormValues

	switch {
	case act == "mail_switch_tab":
		p.mu.Lock()
		p.activeTab = resolveTabIndex(fv["mail_active_tab"], p.activeTab)
		p.mu.Unlock()
		return p.RenderView(ctx, sidecar.ViewRequest{})

	case act == "mail_apply_preset":
		presetID := firstTokenBeforeDot(asString(fv["srv_preset"]))
		if pr, ok := findServerPreset(presetID); ok {
			p.mu.Lock()
			p.serverCfg.PresetID = pr.ID
			p.serverCfg.Transport = pr.Transport
			if pr.Host != "" {
				p.serverCfg.SMTPHost = pr.Host
			}
			if pr.Port > 0 {
				p.serverCfg.SMTPPort = pr.Port
			}
			if pr.TLSMode != "" {
				p.serverCfg.TLSMode = pr.TLSMode
			}
			if pr.EndpointURL != "" {
				p.serverCfg.HTTPEndpoint = pr.EndpointURL
			}
			p.mu.Unlock()
			_ = p.persistServerConfig(ctx, host)
			resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
			return resp.WithToast("已应用「"+pr.Name+"」预设参数，请补充账号/授权码后保存", sdui.ToneAccent), nil
		}
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		return resp.WithToast("未识别的邮箱预设", sdui.ToneWarning), nil

	case act == "mail_save_server":
		p.applyServerForm(fv)
		if err := p.persistServerConfig(ctx, host); err != nil {
			resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
			return resp.WithToast("保存失败: "+err.Error(), sdui.ToneDanger), nil
		}
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		return resp.WithToast("邮件服务器配置已加密保存", sdui.ToneSuccess), nil

	case act == "mail_test_conn":
		p.applyServerForm(fv)
		_ = p.persistServerConfig(ctx, host)
		p.mu.RLock()
		cfg := p.serverCfg
		p.mu.RUnlock()
		msg, err := p.testConnFn(ctx, cfg)
		p.mu.Lock()
		if err != nil {
			p.lastConnTestOK = false
			p.lastConnTestText = err.Error()
		} else {
			p.lastConnTestOK = true
			p.lastConnTestText = msg
		}
		p.mu.Unlock()
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		if err != nil {
			return resp.WithToast("连接测试失败: "+err.Error(), sdui.ToneDanger), nil
		}
		return resp.WithToast(msg, sdui.ToneSuccess), nil

	case act == "mail_send_test":
		if _, hasHost := fv["srv_smtp_host"]; hasHost {
			p.applyServerForm(fv)
			_ = p.persistServerConfig(ctx, host)
		}
		to := nonEmpty(asString(fv["srv_test_to"]), asString(fv["quick_to"]))
		p.mu.RLock()
		appName := nonEmpty(p.serverCfg.AppName, "myToken")
		p.mu.RUnlock()
		rec, err := p.sendAdhoc(ctx, host, to, "", "["+appName+"] 邮件服务连通性测试",
			"### 邮件服务配置成功\n\n这封测试邮件确认 **"+appName+"** 邮件服务已连通并可正常投递。\n\n- **发送通道**："+strings.ToUpper(p.serverCfg.Transport)+"\n- **测试时间**："+p.nowFn().Format("2006-01-02 15:04:05 MST"),
			FormatMarkdown)
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		if err != nil {
			return resp.WithToast("测试邮件发送失败: "+err.Error(), sdui.ToneDanger), nil
		}
		return resp.WithToast("测试邮件已成功发往 "+strings.Join(rec.To, ", "), sdui.ToneSuccess), nil

	case act == "mail_quick_send":
		to := asString(fv["quick_to"])
		tplChoice := firstTokenBeforeDot(asString(fv["quick_tpl"]))
		var rec DeliveryRecord
		var err error
		if tplChoice != "" && tplChoice != "adhoc" {
			p.mu.RLock()
			tpl := p.templates[tplChoice]
			p.mu.RUnlock()
			rec, err = p.sendByTemplate(ctx, host, tplChoice, to, "", tpl.SampleVars, true)
		} else {
			rec, err = p.sendAdhoc(ctx, host, to, "", asString(fv["quick_subject"]), asString(fv["quick_body"]), FormatMarkdown)
		}
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		if err != nil {
			return resp.WithToast("发送失败: "+err.Error(), sdui.ToneDanger), nil
		}
		return resp.WithToast("邮件已发往 "+strings.Join(rec.To, ", "), sdui.ToneSuccess), nil

	case strings.HasPrefix(act, "mail_resend:"):
		id := strings.TrimPrefix(act, "mail_resend:")
		var target *DeliveryRecord
		p.mu.RLock()
		cfg := p.serverCfg
		for i := range p.deliveries {
			if p.deliveries[i].ID == id {
				cp := p.deliveries[i]
				target = &cp
				break
			}
		}
		p.mu.RUnlock()
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		if target == nil {
			return resp.WithToast("未找到该发送记录", sdui.ToneWarning), nil
		}
		_, err := p.deliverAndRecord(ctx, host, cfg, MailMessage{
			TemplateID: target.TemplateID,
			To:         target.To,
			CC:         target.CC,
			Subject:    target.Subject,
			TextBody:   target.TextBody,
			HTMLBody:   target.HTMLBody,
		})
		resp, _ = p.RenderView(ctx, sidecar.ViewRequest{})
		if err != nil {
			return resp.WithToast("重发失败: "+err.Error(), sdui.ToneDanger), nil
		}
		return resp.WithToast("已成功重发至 "+strings.Join(target.To, ", "), sdui.ToneSuccess), nil

	case act == "mail_tpl_filter_cat":
		nextCat := resolveCategorySelection(fv["tpl_cat_seg"], p.selectedCategory)
		p.mu.Lock()
		p.selectedCategory = nextCat
		p.previewSubject = ""
		p.previewBody = ""
		p.mu.Unlock()
		filtered := p.orderedTemplates(nextCat)
		if len(filtered) > 0 {
			p.mu.Lock()
			p.selectedTplID = filtered[0].ID
			p.mu.Unlock()
		}
		return p.RenderView(ctx, sidecar.ViewRequest{})

	case act == "mail_select_tpl":
		chosen := firstTokenBeforeDot(asString(fv["tpl_selector"]))
		p.mu.Lock()
		if _, ok := p.templates[chosen]; ok {
			p.selectedTplID = chosen
			p.previewSubject = ""
			p.previewBody = ""
		}
		p.mu.Unlock()
		return p.RenderView(ctx, sidecar.ViewRequest{})

	case act == "mail_toggle_new_tpl":
		p.mu.Lock()
		p.showNewTplDrawer = !p.showNewTplDrawer
		p.mu.Unlock()
		return p.RenderView(ctx, sidecar.ViewRequest{})

	case act == "mail_create_tpl":
		id := strings.ToLower(strings.TrimSpace(asString(fv["new_tpl_id"])))
		name := strings.TrimSpace(asString(fv["new_tpl_name"]))
		if id == "" || strings.ContainsAny(id, " /\\") {
			resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
			return resp.WithToast("模板 ID 不能为空且不能包含空格或斜杠", sdui.ToneWarning), nil
		}
		if name == "" {
			name = id
		}
		tpl := MailTemplate{
			ID:              id,
			Category:        CatCommerce,
			Name:            name,
			Description:     "用户自定义消息模板，可通过 HTTP /send-template 按 ID 调用",
			Enabled:         true,
			RecipientMode:   RecipientAdmin,
			CooldownSeconds: 60,
			BodyFormat:      FormatMarkdown,
			AccentColor:     "#007AFF",
			Subject:         nonEmpty(strings.TrimSpace(asString(fv["new_tpl_subject"])), "[{{app_name}}] "+name),
			Body:            nonEmpty(asString(fv["new_tpl_body"]), "### {{title}}\n\n{{content}}"),
			Variables:       []string{"app_name", "title", "content", "time"},
			SampleVars:      map[string]string{"title": name, "content": "这是一条自定义模板测试内容"},
			Builtin:         false,
		}
		p.mu.Lock()
		if _, exists := p.templates[id]; !exists {
			p.templateOrder = append(p.templateOrder, id)
		}
		p.templates[id] = tpl
		p.selectedCategory = "all"
		p.selectedTplID = id
		p.showNewTplDrawer = false
		p.mu.Unlock()
		_ = p.persistTemplates(ctx, host)
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		return resp.WithToast("已创建自定义模板："+name, sdui.ToneSuccess), nil

	case act == "mail_save_tpl":
		p.applyTemplateForm(fv)
		_ = p.persistTemplates(ctx, host)
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		return resp.WithToast("消息模板内容已保存", sdui.ToneSuccess), nil

	case act == "mail_preview_tpl":
		p.applyTemplateForm(fv)
		p.mu.RLock()
		tpl := p.templates[p.selectedTplID]
		appName := p.serverCfg.AppName
		p.mu.RUnlock()
		sample := make(map[string]string, len(tpl.SampleVars)+2)
		for k, v := range tpl.SampleVars {
			sample[k] = v
		}
		sample["time"] = p.nowFn().Format("2006-01-02 15:04:05 MST")
		sub, txt, _ := renderMailTemplate(tpl, sample, appName)
		p.mu.Lock()
		p.previewSubject = sub
		p.previewBody = txt
		p.mu.Unlock()
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		return resp.WithToast("已生成模拟数据渲染预览", sdui.ToneAccent), nil

	case act == "mail_test_tpl":
		p.applyTemplateForm(fv)
		_ = p.persistTemplates(ctx, host)
		p.mu.RLock()
		tplID := p.selectedTplID
		tpl := p.templates[tplID]
		p.mu.RUnlock()
		rec, err := p.sendByTemplate(ctx, host, tplID, asString(fv["tpl_test_to"]), "", tpl.SampleVars, true)
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		if err != nil {
			return resp.WithToast("试发样信失败: "+err.Error(), sdui.ToneDanger), nil
		}
		return resp.WithToast("已发送「"+tpl.Name+"」样信至 "+strings.Join(rec.To, ", "), sdui.ToneSuccess), nil

	case act == "mail_reset_tpl":
		p.mu.Lock()
		curID := p.selectedTplID
		for _, def := range defaultMailTemplates() {
			if def.ID == curID {
				p.templates[curID] = def
				break
			}
		}
		p.previewSubject = ""
		p.previewBody = ""
		p.mu.Unlock()
		_ = p.persistTemplates(ctx, host)
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		return resp.WithToast("已恢复该场景默认文案", sdui.ToneSuccess), nil

	case act == "mail_delete_tpl":
		p.mu.Lock()
		curID := p.selectedTplID
		if cur, ok := p.templates[curID]; ok && !cur.Builtin {
			delete(p.templates, curID)
			nextOrder := p.templateOrder[:0]
			for _, id := range p.templateOrder {
				if id != curID {
					nextOrder = append(nextOrder, id)
				}
			}
			p.templateOrder = nextOrder
			if len(p.templateOrder) > 0 {
				p.selectedTplID = p.templateOrder[0]
			}
		}
		p.mu.Unlock()
		_ = p.persistTemplates(ctx, host)
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		return resp.WithToast("已删除自定义模板", sdui.ToneNeutral), nil

	case act == "mail_save_rules":
		p.mu.Lock()
		if b, ok := asBool(fv["rule_failover"]); ok {
			p.rules.AlertOnFailover = b
		}
		if b, ok := asBool(fv["rule_error_burst"]); ok {
			p.rules.AlertOnErrorBurst = b
		}
		if b, ok := asBool(fv["rule_budget"]); ok {
			p.rules.AlertOnBudget = b
		}
		if b, ok := asBool(fv["rule_quota"]); ok {
			p.rules.AlertOnQuota = b
		}
		if b, ok := asBool(fv["rule_daily_digest"]); ok {
			p.rules.DailyDigestEnabled = b
		}
		if n, ok := asInt(fv["rule_burst_thr"]); ok && n > 0 {
			p.rules.ErrorBurstThreshold = n
		}
		if n, ok := asInt(fv["rule_budget_pct"]); ok && n > 0 && n <= 100 {
			p.rules.BudgetAlertPct = n
		}
		if n, ok := asInt(fv["rule_quota_pct"]); ok && n > 0 && n <= 100 {
			p.rules.QuotaAlertPct = n
		}
		if appName := strings.TrimSpace(asString(fv["rule_app_name"])); appName != "" {
			p.serverCfg.AppName = appName
		}
		p.mu.Unlock()
		_ = p.persistRules(ctx, host)
		_ = p.persistServerConfig(ctx, host)
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		return resp.WithToast("告警触发规则已保存", sdui.ToneSuccess), nil

	case act == "mail_send_digest_now":
		p.mu.RLock()
		st := p.stats
		top := formatTopModelsSummary(st.ModelCounts)
		p.mu.RUnlock()
		rec, err := p.sendByTemplate(ctx, host, "daily_digest", "", "", map[string]string{
			"date":          st.DayKey,
			"requests":      strconv.FormatInt(st.Requests, 10),
			"errors":        strconv.FormatInt(st.Errors, 10),
			"failovers":     strconv.FormatInt(st.Failovers, 10),
			"input_tokens":  formatCompactCount(st.InputTok),
			"output_tokens": formatCompactCount(st.OutputTok),
			"cache_tokens":  formatCompactCount(st.CacheTok),
			"used_usd":      fmt.Sprintf("$%.4f", float64(st.CostMicros)/1e6),
			"top_models":    top,
		}, true)
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		if err != nil {
			return resp.WithToast("发送日报失败: "+err.Error(), sdui.ToneDanger), nil
		}
		return resp.WithToast("今日用量日报已发往 "+strings.Join(rec.To, ", "), sdui.ToneSuccess), nil

	default:
		resp, _ := p.RenderView(ctx, sidecar.ViewRequest{})
		return resp.WithToast("未知邮件操作: "+act, sdui.ToneWarning), nil
	}
}

func (p *MailNotifyPlugin) applyServerForm(fv map[string]any) {
	if fv == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if b, ok := asBool(fv["srv_enabled"]); ok {
		p.serverCfg.Enabled = b
	}
	if b, ok := asBool(fv["srv_skip_tls"]); ok {
		p.serverCfg.SkipTLSVerify = b
	}
	if s := firstTokenBeforeDot(asString(fv["srv_preset"])); s != "" {
		p.serverCfg.PresetID = s
	}
	if s := firstTokenBeforeDot(asString(fv["srv_transport"])); s != "" {
		p.serverCfg.Transport = s
	}
	if s := firstTokenBeforeDot(asString(fv["srv_tls_mode"])); s != "" {
		p.serverCfg.TLSMode = s
	}
	if _, ok := fv["srv_smtp_host"]; ok {
		p.serverCfg.SMTPHost = strings.TrimSpace(asString(fv["srv_smtp_host"]))
	}
	if n, ok := asInt(fv["srv_smtp_port"]); ok && n > 0 && n <= 65535 {
		p.serverCfg.SMTPPort = n
	}
	if _, ok := fv["srv_http_endpoint"]; ok {
		p.serverCfg.HTTPEndpoint = strings.TrimSpace(asString(fv["srv_http_endpoint"]))
	}
	if _, ok := fv["srv_username"]; ok {
		p.serverCfg.Username = strings.TrimSpace(asString(fv["srv_username"]))
	}
	if sec := strings.TrimSpace(asString(fv["srv_secret"])); sec != "" {
		p.serverCfg.Secret = sec
	}
	if _, ok := fv["srv_from_name"]; ok {
		p.serverCfg.FromName = strings.TrimSpace(asString(fv["srv_from_name"]))
	}
	if _, ok := fv["srv_from_email"]; ok {
		p.serverCfg.FromEmail = strings.TrimSpace(asString(fv["srv_from_email"]))
	}
	if _, ok := fv["srv_reply_to"]; ok {
		p.serverCfg.ReplyTo = strings.TrimSpace(asString(fv["srv_reply_to"]))
	}
	if _, ok := fv["srv_default_to"]; ok {
		p.serverCfg.DefaultRecipients = strings.TrimSpace(asString(fv["srv_default_to"]))
	}
	if n, ok := asInt(fv["srv_hourly_limit"]); ok && n > 0 {
		p.serverCfg.HourlyLimit = n
	}
	if n, ok := asInt(fv["srv_timeout"]); ok && n >= 3 && n <= 120 {
		p.serverCfg.TimeoutSeconds = n
	}
}

func (p *MailNotifyPlugin) applyTemplateForm(fv map[string]any) {
	if fv == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	id := p.selectedTplID
	tpl, ok := p.templates[id]
	if !ok {
		return
	}
	if b, ok := asBool(fv["tpl_enabled"]); ok {
		tpl.Enabled = b
	}
	if s := firstTokenBeforeDot(asString(fv["tpl_rcpt_mode"])); s != "" {
		tpl.RecipientMode = s
	}
	if s := firstTokenBeforeDot(asString(fv["tpl_format"])); s != "" {
		tpl.BodyFormat = s
	}
	if _, ok := fv["tpl_custom_rcpts"]; ok {
		tpl.CustomRecipients = strings.TrimSpace(asString(fv["tpl_custom_rcpts"]))
	}
	if n, ok := asInt(fv["tpl_cooldown"]); ok && n >= 0 {
		tpl.CooldownSeconds = n
	}
	if s := strings.TrimSpace(asString(fv["tpl_accent"])); s != "" {
		tpl.AccentColor = s
	}
	if s := strings.TrimSpace(asString(fv["tpl_subject"])); s != "" {
		tpl.Subject = s
	}
	if _, ok := fv["tpl_body"]; ok {
		tpl.Body = asString(fv["tpl_body"])
	}
	p.templates[id] = tpl
}

func firstTokenBeforeDot(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(s, "·"); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if idx := strings.Index(s, " "); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}
