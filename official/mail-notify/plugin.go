package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID = "mytoken-mail-notify"

	kvCollectionMail  = "mail_notify"
	kvKeyServerConfig = "server_config_v1"
	kvKeyTemplates    = "templates_v1"
	kvKeyAlertRules   = "alert_rules_v1"
	kvKeyDeliveries   = "deliveries_v1"
	kvKeySealKey      = "seal_key_v1"

	maxDeliveriesLog = 60
)

// AlertRules controls automatic gateway & cron email triggers.
type AlertRules struct {
	AlertOnFailover     bool `json:"alert_on_failover"`
	AlertOnErrorBurst   bool `json:"alert_on_error_burst"`
	ErrorBurstThreshold int  `json:"error_burst_threshold"` // errors in 5m window
	AlertOnBudget       bool `json:"alert_on_budget"`
	BudgetAlertPct      int  `json:"budget_alert_pct"`
	AlertOnQuota        bool `json:"alert_on_quota"`
	QuotaAlertPct       int  `json:"quota_alert_pct"`
	DailyDigestEnabled  bool `json:"daily_digest_enabled"`
}

// DeliveryRecord stores one outbound email attempt for the audit log and 1-click resend.
type DeliveryRecord struct {
	ID         string    `json:"id"`
	Timestamp  time.Time `json:"timestamp"`
	TemplateID string    `json:"template_id"`
	To         []string  `json:"to"`
	CC         []string  `json:"cc,omitempty"`
	Subject    string    `json:"subject"`
	TextBody   string    `json:"text_body,omitempty"`
	HTMLBody   string    `json:"html_body,omitempty"`
	Transport  string    `json:"transport"`
	Status     string    `json:"status"` // sent | failed | suppressed
	LatencyMs  int       `json:"latency_ms"`
	Error      string    `json:"error,omitempty"`
}

type dailyMailStats struct {
	DayKey      string
	Requests    int64
	Errors      int64
	Failovers   int64
	InputTok    int64
	OutputTok   int64
	CacheTok    int64
	CostMicros  int64
	BudgetHit   bool
	ModelCounts map[string]int64
}

// MailNotifyPlugin implements GatewayHook, CronHandler, HTTPHandler, and UIHandler for email delivery.
type MailNotifyPlugin struct {
	httpClient *http.Client
	nowFn      func() time.Time
	deliverFn  func(ctx context.Context, cfg MailServerConfig, msg MailMessage) error
	testConnFn func(ctx context.Context, cfg MailServerConfig) (string, error)

	mu              sync.RWMutex
	rawConfig       map[string]any
	sealKey         []byte
	vaultBacked     bool
	loaded          bool
	serverCfg       MailServerConfig
	rules           AlertRules
	templates       map[string]MailTemplate
	templateOrder   []string
	deliveries      []DeliveryRecord
	recentErrors    []time.Time
	hourlySentTimes []time.Time
	lastSentByKey   map[string]time.Time
	stats           dailyMailStats

	// UI state for 4-Tab Meso SDUI console
	activeTab         int
	selectedCategory  string
	selectedTplID     string
	showNewTplDrawer  bool
	previewSubject    string
	previewBody       string
	lastConnTestText  string
	lastConnTestOK    bool
}

func defaultServerConfig() MailServerConfig {
	return MailServerConfig{
		Enabled:        false,
		PresetID:       "qq",
		Transport:      TransportSMTP,
		SMTPHost:       "smtp.qq.com",
		SMTPPort:       465,
		TLSMode:        TLSModeSSL,
		FromName:       "myToken 通知中心",
		TimeoutSeconds: 12,
		HourlyLimit:    60,
		AppName:        "myToken",
	}
}

func defaultAlertRules() AlertRules {
	return AlertRules{
		AlertOnFailover:     true,
		AlertOnErrorBurst:   true,
		ErrorBurstThreshold: 3,
		AlertOnBudget:       true,
		BudgetAlertPct:      80,
		AlertOnQuota:        true,
		QuotaAlertPct:       90,
		DailyDigestEnabled:  true,
	}
}

func newDailyMailStats(dayKey string) dailyMailStats {
	return dailyMailStats{
		DayKey:      dayKey,
		ModelCounts: make(map[string]int64),
	}
}

// NewMailNotifyPlugin creates a MailNotifyPlugin with sensible defaults and 10 built-in templates.
func NewMailNotifyPlugin() *MailNotifyPlugin {
	now := time.Now
	p := &MailNotifyPlugin{
		httpClient:       &http.Client{Timeout: 12 * time.Second},
		nowFn:            now,
		rawConfig:        make(map[string]any),
		serverCfg:        defaultServerConfig(),
		rules:            defaultAlertRules(),
		templates:        make(map[string]MailTemplate),
		lastSentByKey:    make(map[string]time.Time),
		stats:            newDailyMailStats(now().Format("2006-01-02")),
		selectedCategory: "all",
		selectedTplID:    "provider_failover",
	}
	p.deliverFn = func(ctx context.Context, cfg MailServerConfig, msg MailMessage) error {
		return deliverEmail(ctx, p.httpClient, cfg, msg)
	}
	p.testConnFn = func(ctx context.Context, cfg MailServerConfig) (string, error) {
		return testServerConnection(ctx, p.httpClient, cfg)
	}
	for _, tpl := range defaultMailTemplates() {
		p.templates[tpl.ID] = tpl
		p.templateOrder = append(p.templateOrder, tpl.ID)
	}
	return p
}

// Handler wires Hook, Cron, HTTP, UI, and lifecycle handlers into sidecar.ServeStdio.
func (p *MailNotifyPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Hook:     p,
		Cron:     p,
		HTTP:     p,
		UI:       p,
		OnInit:   p.onInit,
		OnHealth: func(_ context.Context) error { return nil },
	}
}

func (p *MailNotifyPlugin) onInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	for k, v := range cfg {
		p.rawConfig[k] = v
	}
	if appName := strings.TrimSpace(asString(cfg["app_name"])); appName != "" {
		p.serverCfg.AppName = appName
	}
	if lim, ok := asInt(cfg["hourly_limit"]); ok && lim > 0 {
		p.serverCfg.HourlyLimit = lim
	}
	p.sealKey = nil
	p.mu.Unlock()

	p.ensureLoaded(ctx, host)
	return nil
}

func (p *MailNotifyPlugin) ensureSealKey(ctx context.Context, host *sidecar.HostClient) ([]byte, bool) {
	p.mu.Lock()
	if len(p.sealKey) == 32 {
		cp := append([]byte(nil), p.sealKey...)
		vb := p.vaultBacked
		p.mu.Unlock()
		return cp, vb
	}
	vaultSecret := strings.TrimSpace(asString(p.rawConfig["vault_secret"]))
	p.mu.Unlock()

	if vaultSecret != "" {
		key := deriveVaultKey(vaultSecret)
		p.mu.Lock()
		p.sealKey = key
		p.vaultBacked = true
		p.mu.Unlock()
		return key, true
	}

	if host != nil {
		if raw, _, found, err := host.KVGet(ctx, kvCollectionMail, kvKeySealKey); err == nil && found {
			if decoded, dErr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw))); dErr == nil && len(decoded) == 32 {
				p.mu.Lock()
				p.sealKey = decoded
				p.vaultBacked = false
				p.mu.Unlock()
				return decoded, false
			}
		}
	}

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	if host != nil {
		_, _ = host.KVPut(ctx, kvCollectionMail, kvKeySealKey, []byte(base64.StdEncoding.EncodeToString(key)), nil, 0)
	}
	p.mu.Lock()
	p.sealKey = key
	p.vaultBacked = false
	p.mu.Unlock()
	return key, false
}

func (p *MailNotifyPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	p.mu.Lock()
	if p.loaded || host == nil {
		p.mu.Unlock()
		return
	}
	p.loaded = true
	p.mu.Unlock()

	key, _ := p.ensureSealKey(ctx, host)

	if raw, _, found, err := host.KVGet(ctx, kvCollectionMail, kvKeyServerConfig); err == nil && found && len(raw) > 0 {
		var sc MailServerConfig
		if err := json.Unmarshal(raw, &sc); err == nil {
			if sc.EncSecret != "" {
				if sec, uErr := unsealMailSecret(key, sc.EncSecret); uErr == nil {
					sc.Secret = sec
				}
			}
			if sc.TimeoutSeconds <= 0 {
				sc.TimeoutSeconds = 12
			}
			if sc.HourlyLimit <= 0 {
				sc.HourlyLimit = 60
			}
			if sc.AppName == "" {
				sc.AppName = "myToken"
			}
			p.mu.Lock()
			p.serverCfg = sc
			p.mu.Unlock()
		}
	}

	if raw, _, found, err := host.KVGet(ctx, kvCollectionMail, kvKeyTemplates); err == nil && found && len(raw) > 0 {
		var saved []MailTemplate
		if err := json.Unmarshal(raw, &saved); err == nil && len(saved) > 0 {
			p.mu.Lock()
			for _, tpl := range saved {
				if tpl.ID == "" {
					continue
				}
				if _, exists := p.templates[tpl.ID]; !exists {
					p.templateOrder = append(p.templateOrder, tpl.ID)
				}
				p.templates[tpl.ID] = tpl
			}
			p.mu.Unlock()
		}
	}

	if raw, _, found, err := host.KVGet(ctx, kvCollectionMail, kvKeyAlertRules); err == nil && found && len(raw) > 0 {
		var r AlertRules
		if err := json.Unmarshal(raw, &r); err == nil {
			p.mu.Lock()
			p.rules = r
			p.mu.Unlock()
		}
	}

	if raw, _, found, err := host.KVGet(ctx, kvCollectionMail, kvKeyDeliveries); err == nil && found && len(raw) > 0 {
		var list []DeliveryRecord
		if err := json.Unmarshal(raw, &list); err == nil {
			p.mu.Lock()
			p.deliveries = list
			p.mu.Unlock()
		}
	}
}

func (p *MailNotifyPlugin) persistServerConfig(ctx context.Context, host *sidecar.HostClient) error {
	key, _ := p.ensureSealKey(ctx, host)
	p.mu.Lock()
	cp := p.serverCfg
	if cp.Secret != "" {
		enc, err := sealMailSecret(key, cp.Secret)
		if err != nil {
			p.mu.Unlock()
			return err
		}
		cp.EncSecret = enc
		p.serverCfg.EncSecret = enc
	}
	cp.Secret = ""
	p.mu.Unlock()

	if host == nil {
		return nil
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionMail, kvKeyServerConfig, raw, nil, 0)
	return err
}

func (p *MailNotifyPlugin) persistTemplates(ctx context.Context, host *sidecar.HostClient) error {
	if host == nil {
		return nil
	}
	list := p.orderedTemplates("")
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionMail, kvKeyTemplates, raw, nil, 0)
	return err
}

func (p *MailNotifyPlugin) persistRules(ctx context.Context, host *sidecar.HostClient) error {
	if host == nil {
		return nil
	}
	p.mu.RLock()
	r := p.rules
	p.mu.RUnlock()
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollectionMail, kvKeyAlertRules, raw, nil, 0)
	return err
}

func (p *MailNotifyPlugin) recordDelivery(ctx context.Context, host *sidecar.HostClient, rec DeliveryRecord) {
	p.mu.Lock()
	if rec.ID == "" {
		rec.ID = newShortMailID("ml")
	}
	p.deliveries = append([]DeliveryRecord{rec}, p.deliveries...)
	if len(p.deliveries) > maxDeliveriesLog {
		p.deliveries = p.deliveries[:maxDeliveriesLog]
	}
	cp := append([]DeliveryRecord(nil), p.deliveries...)
	p.mu.Unlock()

	if host != nil {
		if raw, err := json.Marshal(cp); err == nil {
			_, _ = host.KVPut(ctx, kvCollectionMail, kvKeyDeliveries, raw, nil, 0)
		}
	}
}

func (p *MailNotifyPlugin) orderedTemplates(category string) []MailTemplate {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]MailTemplate, 0, len(p.templateOrder))
	cat := strings.ToLower(strings.TrimSpace(category))
	for _, id := range p.templateOrder {
		tpl, ok := p.templates[id]
		if !ok {
			continue
		}
		if cat != "" && cat != "all" && tpl.Category != cat {
			continue
		}
		out = append(out, tpl)
	}
	return out
}

func (p *MailNotifyPlugin) resolveRecipients(tpl MailTemplate, explicitTo string, vars map[string]string, cfg MailServerConfig) []string {
	if list := parseEmailList(explicitTo); len(list) > 0 {
		return list
	}
	switch tpl.RecipientMode {
	case RecipientTargetUser:
		if list := parseEmailList(vars["user_email"]); len(list) > 0 {
			return list
		}
		return parseEmailList(cfg.DefaultRecipients)
	case RecipientCustom:
		if list := parseEmailList(tpl.CustomRecipients); len(list) > 0 {
			return list
		}
		return parseEmailList(cfg.DefaultRecipients)
	default:
		return parseEmailList(cfg.DefaultRecipients)
	}
}

// sendByTemplate renders a named message template, checks cooldown/hourly rate limits, and sends email.
func (p *MailNotifyPlugin) sendByTemplate(ctx context.Context, host *sidecar.HostClient, templateID, explicitTo, explicitCC string, vars map[string]string, force bool) (DeliveryRecord, error) {
	p.ensureLoaded(ctx, host)
	now := p.nowFn()

	p.mu.RLock()
	cfg := p.serverCfg
	tpl, ok := p.templates[strings.TrimSpace(templateID)]
	p.mu.RUnlock()

	if !ok {
		return DeliveryRecord{}, fmt.Errorf("未找到消息模板 %q", templateID)
	}
	if !force && (!cfg.Enabled || !tpl.Enabled) {
		return DeliveryRecord{Status: "suppressed", TemplateID: tpl.ID}, nil
	}

	toList := p.resolveRecipients(tpl, explicitTo, vars, cfg)
	if len(toList) == 0 {
		return DeliveryRecord{}, errors.New("未找到收件人邮箱：请配置默认管理员收件人或显式指定收件人")
	}
	ccList := parseEmailList(explicitCC)

	enriched := make(map[string]string, len(vars)+2)
	for k, v := range vars {
		enriched[k] = v
	}
	if enriched["time"] == "" {
		enriched["time"] = now.Format("2006-01-02 15:04:05 MST")
	}
	if enriched["date"] == "" {
		enriched["date"] = now.Format("2006-01-02")
	}

	subject, textBody, htmlBody := renderMailTemplate(tpl, enriched, cfg.AppName)

	// Enforce per-template cooldown & global hourly limit for automatic triggers.
	if !force {
		coolKey := tpl.ID + ":" + strings.Join(toList, ",")
		p.mu.Lock()
		if tpl.CooldownSeconds > 0 {
			if last, seen := p.lastSentByKey[coolKey]; seen && now.Sub(last) < time.Duration(tpl.CooldownSeconds)*time.Second {
				p.mu.Unlock()
				rec := DeliveryRecord{
					Timestamp:  now,
					TemplateID: tpl.ID,
					To:         toList,
					Subject:    subject,
					Transport:  cfg.Transport,
					Status:     "suppressed",
					Error:      fmt.Sprintf("命中防轰炸冷却窗口 (%ds)", tpl.CooldownSeconds),
				}
				p.recordDelivery(ctx, host, rec)
				return rec, nil
			}
		}
		if !p.checkHourlyLimitLocked(now, cfg.HourlyLimit) {
			p.mu.Unlock()
			rec := DeliveryRecord{
				Timestamp:  now,
				TemplateID: tpl.ID,
				To:         toList,
				Subject:    subject,
				Transport:  cfg.Transport,
				Status:     "suppressed",
				Error:      fmt.Sprintf("已达每小时发信上限 (%d 封/h)", cfg.HourlyLimit),
			}
			p.recordDelivery(ctx, host, rec)
			return rec, errors.New(rec.Error)
		}
		p.lastSentByKey[coolKey] = now
		p.hourlySentTimes = append(p.hourlySentTimes, now)
		p.mu.Unlock()
	}

	return p.deliverAndRecord(ctx, host, cfg, MailMessage{
		TemplateID: tpl.ID,
		To:         toList,
		CC:         ccList,
		Subject:    subject,
		TextBody:   textBody,
		HTMLBody:   htmlBody,
	})
}

func (p *MailNotifyPlugin) sendAdhoc(ctx context.Context, host *sidecar.HostClient, toRaw, ccRaw, subject, body, format string) (DeliveryRecord, error) {
	p.ensureLoaded(ctx, host)
	p.mu.RLock()
	cfg := p.serverCfg
	p.mu.RUnlock()

	toList := parseEmailList(toRaw)
	if len(toList) == 0 {
		toList = parseEmailList(cfg.DefaultRecipients)
	}
	if len(toList) == 0 {
		return DeliveryRecord{}, errors.New("请填写有效的收件人邮箱")
	}
	if strings.TrimSpace(subject) == "" {
		return DeliveryRecord{}, errors.New("邮件主题不能为空")
	}
	tpl := MailTemplate{
		ID:          "adhoc",
		Subject:     subject,
		Body:        nonEmpty(body, "这是一封来自 myToken 邮件服务与通知中心的通知邮件。"),
		BodyFormat:  nonEmpty(format, FormatMarkdown),
		AccentColor: "#007AFF",
	}
	sub, txt, htmlDoc := renderMailTemplate(tpl, nil, cfg.AppName)
	return p.deliverAndRecord(ctx, host, cfg, MailMessage{
		TemplateID: "adhoc",
		To:         toList,
		CC:         parseEmailList(ccRaw),
		Subject:    sub,
		TextBody:   txt,
		HTMLBody:   htmlDoc,
	})
}

func (p *MailNotifyPlugin) deliverAndRecord(ctx context.Context, host *sidecar.HostClient, cfg MailServerConfig, msg MailMessage) (DeliveryRecord, error) {
	start := time.Now()
	err := p.deliverFn(ctx, cfg, msg)
	latency := maxInt(1, int(time.Since(start).Milliseconds()))
	rec := DeliveryRecord{
		Timestamp:  p.nowFn(),
		TemplateID: msg.TemplateID,
		To:         msg.To,
		CC:         msg.CC,
		Subject:    msg.Subject,
		TextBody:   msg.TextBody,
		HTMLBody:   msg.HTMLBody,
		Transport:  cfg.Transport,
		LatencyMs:  latency,
		Status:     "sent",
	}
	if err != nil {
		rec.Status = "failed"
		rec.Error = err.Error()
	}
	p.recordDelivery(ctx, host, rec)
	if host != nil {
		level := "info"
		if err != nil {
			level = "warn"
		}
		_ = host.Log(ctx, level, fmt.Sprintf("mail template=%s to=%s status=%s latency=%dms err=%v",
			msg.TemplateID, strings.Join(msg.To, ","), rec.Status, latency, err))
	}
	return rec, err
}

func (p *MailNotifyPlugin) checkHourlyLimitLocked(now time.Time, limit int) bool {
	if limit <= 0 {
		limit = 60
	}
	cutoff := now.Add(-1 * time.Hour)
	kept := p.hourlySentTimes[:0]
	for _, ts := range p.hourlySentTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	p.hourlySentTimes = kept
	return len(p.hourlySentTimes) < limit
}

// Evaluate observes gateway post_settle & on_error hooks to detect failovers, error bursts,
// budget crossings, and upstream quota redlines, automatically sending templated emails.
func (p *MailNotifyPlugin) Evaluate(ctx context.Context, stage sidecar.HookStage, _ *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	if stage != sidecar.HookPostSettle && stage != sidecar.HookOnError {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	now := p.nowFn()
	dayKey := now.Format("2006-01-02")

	type queuedTrigger struct {
		templateID string
		vars       map[string]string
	}
	var triggers []queuedTrigger

	p.mu.Lock()
	cfg := p.serverCfg
	rules := p.rules
	if p.stats.DayKey != dayKey {
		p.stats = newDailyMailStats(dayKey)
	}

	statusCode := intFromMeta(meta, "status_code")
	costMicros := int64FromMeta(meta, "cost_micros")
	inTok := int64FromMeta(meta, "input_tokens")
	outTok := int64FromMeta(meta, "output_tokens")
	cacheTok := int64FromMeta(meta, "cache_read_tokens")
	failovers := intFromMeta(meta, "failover_attempts")
	budgetMicros := int64FromMeta(meta, "daily_budget_micros")
	model := nonEmpty(strFromMeta(meta, "requested_model"), "unknown")
	providerID := nonEmpty(strFromMeta(meta, "provider_id"), "—")
	errMsg := strFromMeta(meta, "error_message")

	if stage == sidecar.HookPostSettle {
		p.stats.Requests++
		p.stats.InputTok += inTok
		p.stats.OutputTok += outTok
		p.stats.CacheTok += cacheTok
		p.stats.CostMicros += costMicros
		if model != "" {
			p.stats.ModelCounts[model]++
		}
		if failovers > 0 {
			p.stats.Failovers += int64(failovers)
			if cfg.Enabled && rules.AlertOnFailover {
				triggers = append(triggers, queuedTrigger{
					templateID: "provider_failover",
					vars: map[string]string{
						"model":          model,
						"provider_name":  providerID,
						"failover_count": strconv.Itoa(failovers),
						"status_code":    strconv.Itoa(statusCode),
					},
				})
			}
		}
		if budgetMicros > 0 && cfg.Enabled && rules.AlertOnBudget && !p.stats.BudgetHit {
			pct := float64(p.stats.CostMicros) * 100.0 / float64(budgetMicros)
			if pct >= float64(maxInt(1, rules.BudgetAlertPct)) {
				p.stats.BudgetHit = true
				triggers = append(triggers, queuedTrigger{
					templateID: "budget_alert",
					vars: map[string]string{
						"user_name":     nonEmpty(strFromMeta(meta, "user_id"), "网关全局"),
						"used_usd":      fmt.Sprintf("$%.2f", float64(p.stats.CostMicros)/1e6),
						"budget_usd":    fmt.Sprintf("$%.2f", float64(budgetMicros)/1e6),
						"used_pct":      fmt.Sprintf("%.1f", pct),
						"balance_after": fmt.Sprintf("$%.2f", float64(maxInt64(0, budgetMicros-p.stats.CostMicros))/1e6),
						"reason":        fmt.Sprintf("今日消费已达日预算 %.1f%%（阈值 %d%%）", pct, rules.BudgetAlertPct),
					},
				})
			}
		}
		// Inspect upstream_quota_headers forwarded by gateway for 5h/7d quota redline alerts.
		if cfg.Enabled && rules.AlertOnQuota {
			if pct, winLbl := detectQuotaRedlineFromMeta(meta, float64(maxInt(1, rules.QuotaAlertPct))); pct > 0 {
				triggers = append(triggers, queuedTrigger{
					templateID: "quota_threshold",
					vars: map[string]string{
						"provider_name": providerID,
						"window_label":  winLbl,
						"used_pct":      fmt.Sprintf("%.1f", pct),
						"reset_in":      "详见余额与额度监控面板",
					},
				})
			}
		}
	}

	if statusCode >= 400 || stage == sidecar.HookOnError {
		p.stats.Errors++
		p.recentErrors = append(p.recentErrors, now)
		cutoff := now.Add(-5 * time.Minute)
		kept := p.recentErrors[:0]
		for _, ts := range p.recentErrors {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		p.recentErrors = kept
		thr := maxInt(1, rules.ErrorBurstThreshold)
		if cfg.Enabled && rules.AlertOnErrorBurst && len(p.recentErrors) >= thr {
			triggers = append(triggers, queuedTrigger{
				templateID: "error_burst",
				vars: map[string]string{
					"error_count":   strconv.Itoa(len(p.recentErrors)),
					"model":         model,
					"provider_name": providerID,
					"status_code":   strconv.Itoa(statusCode),
					"error_msg":     nonEmpty(errMsg, "上游返回错误状态"),
				},
			})
		}
	}
	p.mu.Unlock()

	for _, tr := range triggers {
		_, _ = p.sendByTemplate(ctx, host, tr.templateID, "", "", tr.vars, false)
	}
	return &sidecar.HookDecision{Allow: true}, nil
}

// RunCron sends the scheduled daily usage & cost digest email.
func (p *MailNotifyPlugin) RunCron(ctx context.Context, taskName string) error {
	if taskName != "daily_mail_digest" {
		return nil
	}
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	p.mu.RLock()
	cfg := p.serverCfg
	rules := p.rules
	st := p.stats
	topModels := formatTopModelsSummary(st.ModelCounts)
	p.mu.RUnlock()

	if !cfg.Enabled || !rules.DailyDigestEnabled {
		return nil
	}
	_, err := p.sendByTemplate(ctx, host, "daily_digest", "", "", map[string]string{
		"date":          st.DayKey,
		"requests":      strconv.FormatInt(st.Requests, 10),
		"errors":        strconv.FormatInt(st.Errors, 10),
		"failovers":     strconv.FormatInt(st.Failovers, 10),
		"input_tokens":  formatCompactCount(st.InputTok),
		"output_tokens": formatCompactCount(st.OutputTok),
		"cache_tokens":  formatCompactCount(st.CacheTok),
		"used_usd":      fmt.Sprintf("$%.4f", float64(st.CostMicros)/1e6),
		"top_models":    topModels,
	}, false)
	return err
}

// HandleHTTP exposes unified shared mail endpoints for host services, other plugins, and external scripts:
//   - POST /send
//   - POST /send-template
//   - GET  /templates
//   - GET  /status
func (p *MailNotifyPlugin) HandleHTTP(ctx context.Context, req sidecar.HTTPRequest) (*sidecar.HTTPResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	path := "/" + strings.Trim(strings.TrimSpace(req.Path), "/")

	switch {
	case req.Method == http.MethodGet && path == "/status":
		p.mu.RLock()
		sc := p.serverCfg
		dels := len(p.deliveries)
		var sentCnt, failCnt int
		for _, d := range p.deliveries {
			if d.Status == "sent" {
				sentCnt++
			} else if d.Status == "failed" {
				failCnt++
			}
		}
		p.mu.RUnlock()
		return jsonHTTPResp(http.StatusOK, map[string]any{
			"enabled":         sc.Enabled,
			"transport":       sc.Transport,
			"from_email":      sc.FromEmail,
			"template_count":  len(p.orderedTemplates("")),
			"deliveries_log":  dels,
			"sent_count":      sentCnt,
			"failed_count":    failCnt,
		}), nil

	case req.Method == http.MethodGet && path == "/templates":
		return jsonHTTPResp(http.StatusOK, map[string]any{
			"templates": p.orderedTemplates(""),
		}), nil

	case req.Method == http.MethodPost && path == "/send":
		var body struct {
			To      string `json:"to"`
			CC      string `json:"cc"`
			Subject string `json:"subject"`
			Body    string `json:"body"`
			Format  string `json:"format"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonHTTPResp(http.StatusBadRequest, map[string]any{"error": "无效 JSON 请求体: " + err.Error()}), nil
		}
		rec, err := p.sendAdhoc(ctx, host, body.To, body.CC, body.Subject, body.Body, body.Format)
		if err != nil {
			return jsonHTTPResp(http.StatusBadGateway, map[string]any{"error": err.Error(), "delivery": rec}), nil
		}
		return jsonHTTPResp(http.StatusOK, map[string]any{"ok": true, "delivery": rec}), nil

	case req.Method == http.MethodPost && path == "/send-template":
		var body struct {
			TemplateID string         `json:"template_id"`
			To         string         `json:"to"`
			CC         string         `json:"cc"`
			Vars       map[string]any `json:"vars"`
			Force      bool           `json:"force"`
		}
		if err := json.Unmarshal(req.Body, &body); err != nil {
			return jsonHTTPResp(http.StatusBadRequest, map[string]any{"error": "无效 JSON 请求体: " + err.Error()}), nil
		}
		strVars := make(map[string]string, len(body.Vars))
		for k, v := range body.Vars {
			strVars[k] = asString(v)
		}
		rec, err := p.sendByTemplate(ctx, host, body.TemplateID, body.To, body.CC, strVars, body.Force)
		if err != nil {
			return jsonHTTPResp(http.StatusBadGateway, map[string]any{"error": err.Error(), "delivery": rec}), nil
		}
		return jsonHTTPResp(http.StatusOK, map[string]any{"ok": true, "delivery": rec}), nil

	default:
		return jsonHTTPResp(http.StatusNotFound, map[string]any{
			"error": "unknown mail-notify route; supported: GET /status, GET /templates, POST /send, POST /send-template",
		}), nil
	}
}

func jsonHTTPResp(status int, payload any) *sidecar.HTTPResponse {
	b, _ := json.Marshal(payload)
	return &sidecar.HTTPResponse{
		Status:  status,
		Headers: map[string]string{"Content-Type": "application/json"},
		Body:    b,
	}
}

func detectQuotaRedlineFromMeta(meta map[string]any, threshold float64) (float64, string) {
	raw, ok := meta["upstream_quota_headers"]
	if !ok || raw == nil {
		return 0, ""
	}
	hdrs := make(map[string]string)
	switch m := raw.(type) {
	case map[string]string:
		for k, v := range m {
			hdrs[strings.ToLower(k)] = v
		}
	case map[string]any:
		for k, v := range m {
			hdrs[strings.ToLower(k)] = asString(v)
		}
	}
	checks := []struct {
		key   string
		label string
	}{
		{"x-codex-primary-used-percent", "5h 主窗口 (Codex)"},
		{"x-codex-secondary-used-percent", "7天周限窗口 (Codex)"},
		{"anthropic-ratelimit-unified-5h-utilization", "5h 窗口 (Claude)"},
		{"anthropic-ratelimit-unified-7d-utilization", "7天周限 (Claude)"},
	}
	for _, c := range checks {
		if valStr, ok := hdrs[c.key]; ok {
			v, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(valStr), "%"), 64)
			if err == nil {
				if v > 0 && v <= 1.0 {
					v *= 100.0
				}
				if v >= threshold {
					return v, c.label
				}
			}
		}
	}
	return 0, ""
}

func formatTopModelsSummary(counts map[string]int64) string {
	if len(counts) == 0 {
		return "暂无调用记录"
	}
	type kv struct {
		k string
		v int64
	}
	var list []kv
	for k, v := range counts {
		list = append(list, kv{k, v})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].v != list[j].v {
			return list[i].v > list[j].v
		}
		return list[i].k < list[j].k
	})
	if len(list) > 5 {
		list = list[:5]
	}
	parts := make([]string, 0, len(list))
	for _, item := range list {
		parts = append(parts, fmt.Sprintf("%s (%d)", item.k, item.v))
	}
	return strings.Join(parts, ", ")
}

func formatCompactCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	default:
		return strconv.FormatInt(n, 10)
	}
}

func newShortMailID(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s_%x", prefix, b)
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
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
		n, err := strconv.Atoi(strings.TrimSpace(tv))
		return n, err == nil
	}
	return 0, false
}

func asBool(v any) (bool, bool) {
	switch tv := v.(type) {
	case bool:
		return tv, true
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(tv))
		return b, err == nil
	}
	return false, false
}

func intFromMeta(meta map[string]any, key string) int {
	if meta == nil {
		return 0
	}
	v, _ := asInt(meta[key])
	return v
}

func int64FromMeta(meta map[string]any, key string) int64 {
	if meta == nil {
		return 0
	}
	switch tv := meta[key].(type) {
	case int64:
		return tv
	case int:
		return int64(tv)
	case float64:
		return int64(tv)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(tv), 10, 64)
		return n
	}
	return 0
}

func strFromMeta(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	return strings.TrimSpace(asString(meta[key]))
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func nonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
