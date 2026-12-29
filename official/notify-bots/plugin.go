package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID = "mytoken-notify-bots"

	ChannelFeishu   = "feishu"
	ChannelDingTalk = "dingtalk"
	ChannelWeCom    = "wecom"
	ChannelTelegram = "telegram"
	ChannelSlack    = "slack"
	ChannelDiscord  = "discord"
	ChannelCustom   = "webhook"

	kvCollection = "notify_bots"
	kvKeyConfig  = "config"
)

// NotifyConfig persists IM channel credentials, alert thresholds, and cooldown rules.
type NotifyConfig struct {
	Enabled             bool   `json:"enabled"`
	ChannelType         string `json:"channel_type"`
	WebhookURL          string `json:"webhook_url"`
	SigningSecret       string `json:"signing_secret,omitempty"` // Feishu / DingTalk HMAC secret
	TelegramBotToken    string `json:"telegram_bot_token,omitempty"`
	TelegramChatID      string `json:"telegram_chat_id,omitempty"`
	AlertOnErrorBurst   bool   `json:"alert_on_error_burst"`
	ErrorBurstThreshold int    `json:"error_burst_threshold"` // errors in 5m window
	AlertOnBudget       bool   `json:"alert_on_budget"`
	BudgetAlertPct      int    `json:"budget_alert_pct"` // e.g. 80
	AlertOnFailover     bool   `json:"alert_on_failover"`
	DailyDigestEnabled  bool   `json:"daily_digest_enabled"`
	CooldownSeconds     int    `json:"cooldown_seconds"` // deduplication window
}

// DeliveryRecord records recent outbound notification attempts for UI inspection.
type DeliveryRecord struct {
	Timestamp time.Time `json:"timestamp"`
	Channel   string    `json:"channel"`
	Severity  string    `json:"severity"` // info | warning | critical
	Title     string    `json:"title"`
	Status    string    `json:"status"` // sent | failed
	Detail    string    `json:"detail"`
}

type dailyStats struct {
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

// NotifyBotsPlugin implements GatewayHook, CronHandler, and UIHandler for real-time IM notifications.
type NotifyBotsPlugin struct {
	httpClient *http.Client
	nowFn      func() time.Time

	mu           sync.RWMutex
	cfg          NotifyConfig
	loaded       bool
	stats        dailyStats
	recentErrors []time.Time
	lastSentByK  map[string]time.Time
	deliveries   []DeliveryRecord
}

// NewNotifyBotsPlugin constructs a NotifyBotsPlugin with safe defaults.
func NewNotifyBotsPlugin() *NotifyBotsPlugin {
	now := time.Now
	return &NotifyBotsPlugin{
		httpClient:  &http.Client{Timeout: 8 * time.Second},
		nowFn:       now,
		cfg:         defaultNotifyConfig(),
		stats:       newDailyStats(now().Format("2006-01-02")),
		lastSentByK: make(map[string]time.Time),
	}
}

func defaultNotifyConfig() NotifyConfig {
	return NotifyConfig{
		Enabled:             true,
		ChannelType:         ChannelFeishu,
		AlertOnErrorBurst:   true,
		ErrorBurstThreshold: 3,
		AlertOnBudget:       true,
		BudgetAlertPct:      80,
		AlertOnFailover:     true,
		DailyDigestEnabled:  true,
		CooldownSeconds:     300,
	}
}

func newDailyStats(dayKey string) dailyStats {
	return dailyStats{
		DayKey:      dayKey,
		ModelCounts: make(map[string]int64),
	}
}

// Handler wires NotifyBotsPlugin into sidecar.Server.
func (p *NotifyBotsPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Hook:     p,
		Cron:     p,
		UI:       p,
		OnInit:   p.onInit,
		OnHealth: func(_ context.Context) error { return nil },
	}
}

func (p *NotifyBotsPlugin) onInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	nc := defaultNotifyConfig()
	if cfg != nil {
		if s := strings.TrimSpace(asString(cfg["channel_type"])); s != "" {
			nc.ChannelType = normalizeChannel(s)
		}
		if s := strings.TrimSpace(asString(cfg["webhook_url"])); s != "" {
			nc.WebhookURL = s
		}
		if pct, ok := asInt(cfg["budget_alert_pct"]); ok && pct > 0 && pct <= 100 {
			nc.BudgetAlertPct = pct
		}
	}
	p.cfg = nc
	p.mu.Unlock()
	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// Evaluate observes post_settle & on_error events to detect error bursts, failovers, and budget crossings.
func (p *NotifyBotsPlugin) Evaluate(ctx context.Context, stage sidecar.HookStage, _ *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	if stage != sidecar.HookPostSettle && stage != sidecar.HookOnError {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	now := p.nowFn()
	dayKey := now.Format("2006-01-02")

	var pendingAlerts []alertMessage

	p.mu.Lock()
	cfg := p.cfg
	if p.stats.DayKey != dayKey {
		p.stats = newDailyStats(dayKey)
	}

	if stage == sidecar.HookPostSettle {
		statusCode := intFromMeta(meta, "status_code")
		costMicros := int64FromMeta(meta, "cost_micros")
		inTok := int64FromMeta(meta, "input_tokens")
		outTok := int64FromMeta(meta, "output_tokens")
		cacheTok := int64FromMeta(meta, "cache_read_tokens")
		failovers := intFromMeta(meta, "failover_attempts")
		budgetMicros := int64FromMeta(meta, "daily_budget_micros")
		model := strFromMeta(meta, "requested_model")
		providerID := strFromMeta(meta, "provider_id")
		errMsg := strFromMeta(meta, "error_message")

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
			if cfg.Enabled && cfg.AlertOnFailover && p.canFireLocked("failover:"+providerID, now, cfg.CooldownSeconds) {
				pendingAlerts = append(pendingAlerts, alertMessage{
					Severity: "warning",
					Title:    "上游渠道发生故障切换 (Failover)",
					Body: fmt.Sprintf("- 请求模型：%s\n- 切换次数：%d 次\n- 最终落点：%s\n- 响应状态：HTTP %d",
						nonEmpty(model, "unknown"), failovers, nonEmpty(providerID, "—"), statusCode),
				})
			}
		}
		if statusCode >= 400 {
			p.stats.Errors++
			p.recentErrors = append(p.recentErrors, now)
			p.pruneErrorsLocked(now)
			threshold := cfg.ErrorBurstThreshold
			if threshold <= 0 {
				threshold = 3
			}
			if cfg.Enabled && cfg.AlertOnErrorBurst && len(p.recentErrors) >= threshold &&
				p.canFireLocked("error_burst", now, cfg.CooldownSeconds) {
				pendingAlerts = append(pendingAlerts, alertMessage{
					Severity: "critical",
					Title:    fmt.Sprintf("上游异常尖峰：5 分钟内累计 %d 次失败", len(p.recentErrors)),
					Body: fmt.Sprintf("- 最近状态码：HTTP %d\n- 渠道：%s\n- 模型：%s\n- 错误摘要：%s",
						statusCode, nonEmpty(providerID, "—"), nonEmpty(model, "—"), truncate(nonEmpty(errMsg, "上游返回错误"), 160)),
				})
			}
		}
		if cfg.Enabled && cfg.AlertOnBudget && budgetMicros > 0 && !p.stats.BudgetHit {
			pct := cfg.BudgetAlertPct
			if pct <= 0 || pct > 100 {
				pct = 80
			}
			usedPct := float64(p.stats.CostMicros) * 100.0 / float64(budgetMicros)
			if usedPct >= float64(pct) {
				p.stats.BudgetHit = true
				pendingAlerts = append(pendingAlerts, alertMessage{
					Severity: "critical",
					Title:    fmt.Sprintf("日预算已达 %.1f%%（阈值 %d%%）", usedPct, pct),
					Body: fmt.Sprintf("- 今日已消耗：$%.4f\n- 日预算软上限：$%.2f\n- 今日请求数：%d 次\n- 建议检查高频 Key 或切换低成本模型",
						float64(p.stats.CostMicros)/1e6, float64(budgetMicros)/1e6, p.stats.Requests),
				})
			}
		}
	} else if stage == sidecar.HookOnError {
		statusCode := intFromMeta(meta, "status_code")
		if statusCode == 429 || statusCode >= 500 {
			p.recentErrors = append(p.recentErrors, now)
			p.pruneErrorsLocked(now)
		}
	}
	p.mu.Unlock()

	for _, al := range pendingAlerts {
		if cfg.isConfigured() {
			go p.sendAlertBackground(cfg, al)
		}
	}

	return &sidecar.HookDecision{Allow: true}, nil
}

// RunCron executes the scheduled daily cost digest push.
func (p *NotifyBotsPlugin) RunCron(ctx context.Context, taskName string) error {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	cfg := p.snapshotConfig()
	if !cfg.Enabled || !cfg.DailyDigestEnabled || !cfg.isConfigured() {
		return nil
	}
	if taskName == "daily_cost_digest" || taskName == "" {
		msg := p.buildDigestMessage()
		return p.SendNotification(ctx, cfg, msg)
	}
	return nil
}

type alertMessage struct {
	Severity string // info | warning | critical
	Title    string
	Body     string
}

func (p *NotifyBotsPlugin) sendAlertBackground(cfg NotifyConfig, msg alertMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_ = p.SendNotification(ctx, cfg, msg)
}

func (p *NotifyBotsPlugin) buildDigestMessage() alertMessage {
	p.mu.RLock()
	st := p.stats
	topModels := make([]struct {
		Name  string
		Count int64
	}, 0, len(st.ModelCounts))
	for m, c := range st.ModelCounts {
		topModels = append(topModels, struct {
			Name  string
			Count int64
		}{m, c})
	}
	p.mu.RUnlock()

	sort.Slice(topModels, func(i, j int) bool { return topModels[i].Count > topModels[j].Count })
	var topStrs []string
	for i := 0; i < len(topModels) && i < 3; i++ {
		topStrs = append(topStrs, fmt.Sprintf("%s (%d)", topModels[i].Name, topModels[i].Count))
	}
	topLine := "暂无请求"
	if len(topStrs) > 0 {
		topLine = strings.Join(topStrs, " · ")
	}
	succRate := 100.0
	if st.Requests > 0 {
		succRate = float64(st.Requests-st.Errors) * 100.0 / float64(st.Requests)
	}
	return alertMessage{
		Severity: "info",
		Title:    fmt.Sprintf("myToken 每日用量与费用简报 (%s)", st.DayKey),
		Body: fmt.Sprintf("- 总请求数：%d 次（成功率 %.1f%% · 失败 %d 次）\n- Token 消耗：输入 %d · 输出 %d · 缓存读 %d\n- 预估总费用：$%.4f\n- 热门模型：%s",
			st.Requests, succRate, st.Errors, st.InputTok, st.OutputTok, st.CacheTok, float64(st.CostMicros)/1e6, topLine),
	}
}

// SendNotification formats and dispatches an IM notification across Feishu, DingTalk, WeCom, Telegram, Slack, Discord, or custom webhook.
func (p *NotifyBotsPlugin) SendNotification(ctx context.Context, cfg NotifyConfig, msg alertMessage) error {
	targetURL, payload, err := p.buildChannelPayload(cfg, msg)
	if err != nil {
		p.recordDelivery(cfg.ChannelType, msg.Severity, msg.Title, "failed", err.Error())
		return err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		p.recordDelivery(cfg.ChannelType, msg.Severity, msg.Title, "failed", err.Error())
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(raw))
	if err != nil {
		p.recordDelivery(cfg.ChannelType, msg.Severity, msg.Title, "failed", err.Error())
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		p.recordDelivery(cfg.ChannelType, msg.Severity, msg.Title, "failed", err.Error())
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		errMsg := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
		p.recordDelivery(cfg.ChannelType, msg.Severity, msg.Title, "failed", errMsg)
		return errors.New(errMsg)
	}
	p.recordDelivery(cfg.ChannelType, msg.Severity, msg.Title, "sent", fmt.Sprintf("HTTP %d", resp.StatusCode))
	return nil
}

func (p *NotifyBotsPlugin) buildChannelPayload(cfg NotifyConfig, msg alertMessage) (string, any, error) {
	ch := normalizeChannel(cfg.ChannelType)
	now := p.nowFn()
	fullMarkdown := fmt.Sprintf("**%s**\n%s", msg.Title, msg.Body)

	switch ch {
	case ChannelFeishu:
		if strings.TrimSpace(cfg.WebhookURL) == "" {
			return "", nil, errors.New("飞书 Webhook 地址未配置")
		}
		headerTpl := "blue"
		if msg.Severity == "critical" {
			headerTpl = "red"
		} else if msg.Severity == "warning" {
			headerTpl = "orange"
		}
		body := map[string]any{
			"msg_type": "interactive",
			"card": map[string]any{
				"header": map[string]any{
					"template": headerTpl,
					"title": map[string]any{
						"tag":     "plain_text",
						"content": msg.Title,
					},
				},
				"elements": []any{
					map[string]any{
						"tag":     "markdown",
						"content": msg.Body,
					},
				},
			},
		}
		if sec := strings.TrimSpace(cfg.SigningSecret); sec != "" {
			ts := strconv.FormatInt(now.Unix(), 10)
			body["timestamp"] = ts
			body["sign"] = computeFeishuSign(ts, sec)
		}
		return cfg.WebhookURL, body, nil

	case ChannelDingTalk:
		if strings.TrimSpace(cfg.WebhookURL) == "" {
			return "", nil, errors.New("钉钉 Webhook 地址未配置")
		}
		target := cfg.WebhookURL
		if sec := strings.TrimSpace(cfg.SigningSecret); sec != "" {
			tsMs := strconv.FormatInt(now.UnixMilli(), 10)
			sig := computeDingTalkSign(tsMs, sec)
			sep := "?"
			if strings.Contains(target, "?") {
				sep = "&"
			}
			target = target + sep + "timestamp=" + tsMs + "&sign=" + url.QueryEscape(sig)
		}
		body := map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]any{
				"title": msg.Title,
				"text":  "### " + msg.Title + "\n" + msg.Body,
			},
		}
		return target, body, nil

	case ChannelWeCom:
		if strings.TrimSpace(cfg.WebhookURL) == "" {
			return "", nil, errors.New("企业微信 Webhook 地址未配置")
		}
		body := map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]any{
				"content": "### " + msg.Title + "\n" + msg.Body,
			},
		}
		return cfg.WebhookURL, body, nil

	case ChannelTelegram:
		tok := strings.TrimSpace(cfg.TelegramBotToken)
		chatID := strings.TrimSpace(cfg.TelegramChatID)
		target := strings.TrimSpace(cfg.WebhookURL)
		if target == "" {
			if tok == "" {
				return "", nil, errors.New("Telegram Bot Token 未配置")
			}
			target = "https://api.telegram.org/bot" + tok + "/sendMessage"
		}
		if chatID == "" {
			return "", nil, errors.New("Telegram Chat ID 未配置")
		}
		body := map[string]any{
			"chat_id":    chatID,
			"text":       fullMarkdown,
			"parse_mode": "Markdown",
		}
		return target, body, nil

	case ChannelSlack:
		if strings.TrimSpace(cfg.WebhookURL) == "" {
			return "", nil, errors.New("Slack Webhook 地址未配置")
		}
		body := map[string]any{
			"text": fmt.Sprintf("*%s*\n%s", msg.Title, msg.Body),
		}
		return cfg.WebhookURL, body, nil

	case ChannelDiscord:
		if strings.TrimSpace(cfg.WebhookURL) == "" {
			return "", nil, errors.New("Discord Webhook 地址未配置")
		}
		color := 0x007AFF
		if msg.Severity == "critical" {
			color = 0xEF4444
		} else if msg.Severity == "warning" {
			color = 0xF59E0B
		}
		body := map[string]any{
			"embeds": []any{
				map[string]any{
					"title":       msg.Title,
					"description": msg.Body,
					"color":       color,
				},
			},
		}
		return cfg.WebhookURL, body, nil

	default:
		if strings.TrimSpace(cfg.WebhookURL) == "" {
			return "", nil, errors.New("自定义 Webhook 地址未配置")
		}
		body := map[string]any{
			"source":    "myToken",
			"severity":  msg.Severity,
			"title":     msg.Title,
			"body":      msg.Body,
			"timestamp": now.UTC().Format(time.RFC3339),
		}
		return cfg.WebhookURL, body, nil
	}
}

func computeFeishuSign(timestamp, secret string) string {
	stringToSign := timestamp + "\n" + secret
	mac := hmac.New(sha256.New, []byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func computeDingTalkSign(timestampMs, secret string) string {
	stringToSign := timestampMs + "\n" + secret
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (c NotifyConfig) isConfigured() bool {
	if normalizeChannel(c.ChannelType) == ChannelTelegram {
		return (strings.TrimSpace(c.TelegramBotToken) != "" || strings.TrimSpace(c.WebhookURL) != "") &&
			strings.TrimSpace(c.TelegramChatID) != ""
	}
	return strings.TrimSpace(c.WebhookURL) != ""
}

func (p *NotifyBotsPlugin) canFireLocked(key string, now time.Time, cooldownSec int) bool {
	if cooldownSec <= 0 {
		cooldownSec = 300
	}
	if prev, ok := p.lastSentByK[key]; ok && now.Sub(prev) < time.Duration(cooldownSec)*time.Second {
		return false
	}
	p.lastSentByK[key] = now
	return true
}

func (p *NotifyBotsPlugin) pruneErrorsLocked(now time.Time) {
	cutoff := now.Add(-5 * time.Minute)
	n := 0
	for _, ts := range p.recentErrors {
		if ts.After(cutoff) {
			p.recentErrors[n] = ts
			n++
		}
	}
	p.recentErrors = p.recentErrors[:n]
}

func (p *NotifyBotsPlugin) recordDelivery(channel, severity, title, status, detail string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deliveries = append([]DeliveryRecord{{
		Timestamp: p.nowFn(),
		Channel:   channel,
		Severity:  severity,
		Title:     title,
		Status:    status,
		Detail:    detail,
	}}, p.deliveries...)
	if len(p.deliveries) > 30 {
		p.deliveries = p.deliveries[:30]
	}
}

// RenderView renders the Meso SDUI IM Alert Bots management page.
func (p *NotifyBotsPlugin) RenderView(ctx context.Context, _ sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)
	root := p.buildPageView()
	return sdui.Response(&root), nil
}

// HandleEvent persists channel settings and executes test/digest pushes.
func (p *NotifyBotsPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch strings.TrimSpace(ev.ActionID) {
	case "save_notify_config":
		cfg := p.applyFormToConfig(ev.FormValues)
		p.mu.Lock()
		p.cfg = cfg
		p.mu.Unlock()
		if err := p.persistConfig(ctx, host, cfg); err != nil {
			return nil, err
		}
		root := p.buildPageView()
		return sdui.Response(&root).WithToast("告警推送配置已保存", sdui.ToneSuccess), nil

	case "send_test_message":
		cfg := p.applyFormToConfig(ev.FormValues)
		p.mu.Lock()
		p.cfg = cfg
		p.mu.Unlock()
		_ = p.persistConfig(ctx, host, cfg)
		err := p.SendNotification(ctx, cfg, alertMessage{
			Severity: "info",
			Title:    "myToken 告警通道连通性测试",
			Body:     fmt.Sprintf("- 推送渠道：%s\n- 测试时间：%s\n- 状态：配置验证成功，可正常接收实时告警与费用日报。", channelLabel(cfg.ChannelType), p.nowFn().Format("2006-01-02 15:04:05")),
		})
		root := p.buildPageView()
		if err != nil {
			return sdui.Response(&root).WithToast("测试推送失败："+err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast("测试消息已成功发送至 "+channelLabel(cfg.ChannelType), sdui.ToneSuccess), nil

	case "send_digest_now":
		cfg := p.applyFormToConfig(ev.FormValues)
		p.mu.Lock()
		p.cfg = cfg
		p.mu.Unlock()
		_ = p.persistConfig(ctx, host, cfg)
		err := p.SendNotification(ctx, cfg, p.buildDigestMessage())
		root := p.buildPageView()
		if err != nil {
			return sdui.Response(&root).WithToast("日报推送失败："+err.Error(), sdui.ToneDanger), nil
		}
		return sdui.Response(&root).WithToast("今日用量与费用简报已发送", sdui.ToneSuccess), nil

	default:
		root := p.buildPageView()
		return sdui.Response(&root), nil
	}
}

func (p *NotifyBotsPlugin) applyFormToConfig(vals map[string]any) NotifyConfig {
	cfg := p.snapshotConfig()
	if vals == nil {
		return cfg
	}
	if v, ok := vals["enabled"].(bool); ok {
		cfg.Enabled = v
	}
	if v, ok := vals["channel_type"].(string); ok && strings.TrimSpace(v) != "" {
		cfg.ChannelType = normalizeChannel(v)
	}
	if v, ok := vals["webhook_url"].(string); ok {
		cfg.WebhookURL = strings.TrimSpace(v)
	}
	if v, ok := vals["signing_secret"].(string); ok {
		cfg.SigningSecret = strings.TrimSpace(v)
	}
	if v, ok := vals["telegram_bot_token"].(string); ok {
		cfg.TelegramBotToken = strings.TrimSpace(v)
	}
	if v, ok := vals["telegram_chat_id"].(string); ok {
		cfg.TelegramChatID = strings.TrimSpace(v)
	}
	if v, ok := vals["alert_on_error_burst"].(bool); ok {
		cfg.AlertOnErrorBurst = v
	}
	if n, ok := asInt(vals["error_burst_threshold"]); ok && n > 0 {
		cfg.ErrorBurstThreshold = n
	}
	if v, ok := vals["alert_on_budget"].(bool); ok {
		cfg.AlertOnBudget = v
	}
	if n, ok := asInt(vals["budget_alert_pct"]); ok && n > 0 && n <= 100 {
		cfg.BudgetAlertPct = n
	}
	if v, ok := vals["alert_on_failover"].(bool); ok {
		cfg.AlertOnFailover = v
	}
	if v, ok := vals["daily_digest_enabled"].(bool); ok {
		cfg.DailyDigestEnabled = v
	}
	if n, ok := asInt(vals["cooldown_seconds"]); ok && n >= 10 {
		cfg.CooldownSeconds = n
	}
	return cfg
}

func (p *NotifyBotsPlugin) buildPageView() sdui.UINode {
	cfg := p.snapshotConfig()
	p.mu.RLock()
	st := p.stats
	deliveries := append([]DeliveryRecord(nil), p.deliveries...)
	p.mu.RUnlock()

	sentCount := 0
	for _, d := range deliveries {
		if d.Status == "sent" {
			sentCount++
		}
	}

	kpiRow := sdui.Grid(4,
		sdui.KpiMetric("当前推送渠道", channelLabel(cfg.ChannelType), func() string {
			if cfg.isConfigured() {
				return "已配置"
			}
			return "待填写地址"
		}(), sdui.ToneAccent),
		sdui.KpiMetric("今日观测请求", fmt.Sprintf("%d", st.Requests), fmt.Sprintf("错误 %d · 切换 %d", st.Errors, st.Failovers), sdui.ToneNeutral),
		sdui.KpiMetric("今日累计费用", fmt.Sprintf("$%.4f", float64(st.CostMicros)/1e6), fmt.Sprintf("预算阈值 %d%%", cfg.BudgetAlertPct), sdui.ToneWarning),
		sdui.KpiMetric("成功推送次数", fmt.Sprintf("%d", sentCount), fmt.Sprintf("冷却去重 %ds", cfg.CooldownSeconds), sdui.ToneSuccess),
	).WithID("notify-kpi-grid")

	channelOpts := []map[string]any{
		{"value": ChannelFeishu, "label": "飞书自定义机器人", "label_zh": "飞书自定义机器人", "label_en": "Feishu / Lark Bot"},
		{"value": ChannelDingTalk, "label": "钉钉自定义机器人", "label_zh": "钉钉自定义机器人", "label_en": "DingTalk Bot"},
		{"value": ChannelWeCom, "label": "企业微信群机器人", "label_zh": "企业微信群机器人", "label_en": "WeCom Bot"},
		{"value": ChannelTelegram, "label": "Telegram Bot", "label_zh": "Telegram Bot", "label_en": "Telegram Bot"},
		{"value": ChannelSlack, "label": "Slack Webhook", "label_zh": "Slack Webhook", "label_en": "Slack Webhook"},
		{"value": ChannelDiscord, "label": "Discord Webhook", "label_zh": "Discord Webhook", "label_en": "Discord Webhook"},
		{"value": ChannelCustom, "label": "自定义 JSON Webhook", "label_zh": "自定义 JSON Webhook", "label_en": "Custom JSON Webhook"},
	}

	channelCard := sdui.MesoCard("推送渠道与凭证配置",
		sdui.SettingRow("启用实时推送", "开启后自动监听网关异常与预算阈值并推送卡片",
			sdui.Switch("enabled", cfg.Enabled).WithID("notify-enabled-sw"),
		),
		sdui.Divider(),
		sdui.SettingRow("通知渠道", "自动按目标平台格式化富文本卡片与加签参数",
			sdui.UINode{
				ID:      "notify-channel-select",
				Kind:    sdui.NodeSelect,
				BindKey: "channel_type",
				Props: map[string]any{
					"options":  channelOpts,
					"value":    cfg.ChannelType,
					"selected": cfg.ChannelType,
				},
			},
		),
		sdui.Divider(),
		sdui.SettingRow("Webhook 地址", "飞书 / 钉钉 / 企微 / Slack / Discord 机器人 Webhook URL",
			sdui.Input("webhook_url", "https://open.feishu.cn/open-apis/bot/v2/hook/...", cfg.WebhookURL).WithProp("width", 280).WithID("notify-webhook-url"),
		),
		sdui.Divider(),
		sdui.SettingRow("签名密钥（可选）", "飞书 / 钉钉开启「签名校验」时填写，自动计算 HMAC-SHA256",
			sdui.SecretInput("signing_secret", "SEC...（留空不签名）").WithProp("value", cfg.SigningSecret).WithID("notify-signing-secret"),
		),
		sdui.Divider(),
		sdui.SettingRow("Telegram Bot Token & Chat ID", "仅当渠道选择 Telegram 时填写",
			sdui.Row(
				sdui.Input("telegram_bot_token", "123456:ABC...", cfg.TelegramBotToken).WithProp("width", 160).WithID("notify-tg-token"),
				sdui.Input("telegram_chat_id", "-10012345678", cfg.TelegramChatID).WithProp("width", 115).WithID("notify-tg-chat"),
			).WithProp("gap", 6),
		),
	).WithID("notify-channel-card")

	ruleCard := sdui.MesoCard("告警触发规则与费用日报",
		sdui.SettingRow("上游故障尖峰告警", "5 分钟内 429 / 5xx 失败达到阈值时立刻告警",
			sdui.Row(
				sdui.Switch("alert_on_error_burst", cfg.AlertOnErrorBurst).WithID("notify-err-sw"),
				sdui.Input("error_burst_threshold", "3", strconv.Itoa(cfg.ErrorBurstThreshold)).WithProp("width", 64).WithID("notify-err-thr"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("日预算超限预警 (%)", "当日累计成本达到每日预算上限指定百分比时提醒",
			sdui.Row(
				sdui.Switch("alert_on_budget", cfg.AlertOnBudget).WithID("notify-budget-sw"),
				sdui.Input("budget_alert_pct", "80", strconv.Itoa(cfg.BudgetAlertPct)).WithProp("width", 64).WithID("notify-budget-pct"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("渠道故障切换告警 (Failover)", "自动故障转移触发时发送提醒",
			sdui.Switch("alert_on_failover", cfg.AlertOnFailover).WithID("notify-failover-sw"),
		),
		sdui.Divider(),
		sdui.SettingRow("每日 21:00 定时费用日报", "汇总当日总请求数、成功率、Token 消耗与热门模型",
			sdui.Switch("daily_digest_enabled", cfg.DailyDigestEnabled).WithID("notify-digest-sw"),
		),
		sdui.Divider(),
		sdui.SettingRow("同类告警冷却时间（秒）", "防止同一渠道异常反复轰炸群消息（默认 300 秒）",
			sdui.Input("cooldown_seconds", "300", strconv.Itoa(cfg.CooldownSeconds)).WithProp("width", 96).WithID("notify-cooldown"),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Button("发送测试消息", "send_test_message", sdui.ToneNeutral).WithID("notify-test-btn"),
			sdui.Button("立即推送今日日报", "send_digest_now", sdui.ToneNeutral).WithID("notify-digest-btn"),
			sdui.Spacer(0),
			sdui.Button("保存推送配置", "save_notify_config", sdui.ToneAccent).WithID("notify-save-btn"),
		).WithProp("wrap", true),
	).WithID("notify-rules-card")

	cols := []sdui.TableColumnSpec{
		{ID: "time", TitleZh: "时间", TitleEn: "Time", Width: 86, Renderer: "text"},
		{ID: "channel", TitleZh: "渠道", TitleEn: "Channel", Width: 96, Renderer: "text"},
		{ID: "title", TitleZh: "消息标题", TitleEn: "Title", Renderer: "text"},
		{ID: "status", TitleZh: "状态", TitleEn: "Status", Width: 110, Renderer: "text"},
	}
	rows := make([]map[string]any, 0, len(deliveries))
	for _, d := range deliveries {
		stText := "已送达 · " + d.Detail
		if d.Status != "sent" {
			stText = "失败 · " + truncate(d.Detail, 36)
		}
		rows = append(rows, map[string]any{
			"time":    d.Timestamp.Format("15:04:05"),
			"channel": channelLabel(d.Channel),
			"title":   d.Title,
			"status":  stText,
		})
	}
	var logNode sdui.UINode
	if len(rows) > 0 {
		logNode = sdui.DataTable(cols, rows).WithID("notify-history-table")
	} else {
		logNode = sdui.Text("暂无推送记录，配置 Webhook 后可点击「发送测试消息」验证连通性。").WithProp("muted", true).WithID("notify-history-empty")
	}
	historyCard := sdui.MesoCard("最近推送记录", logNode).WithID("notify-history-card")

	return sdui.Column(kpiRow, channelCard, ruleCard, historyCard).WithID("notify-bots-root").WithProp("gap", 12)
}

func (p *NotifyBotsPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) { return nil, nil }

func normalizeChannel(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case ChannelFeishu, "lark":
		return ChannelFeishu
	case ChannelDingTalk, "ding":
		return ChannelDingTalk
	case ChannelWeCom, "wechat", "wxwork":
		return ChannelWeCom
	case ChannelTelegram, "tg":
		return ChannelTelegram
	case ChannelSlack:
		return ChannelSlack
	case ChannelDiscord:
		return ChannelDiscord
	default:
		return ChannelCustom
	}
}

func channelLabel(ch string) string {
	switch normalizeChannel(ch) {
	case ChannelFeishu:
		return "飞书"
	case ChannelDingTalk:
		return "钉钉"
	case ChannelWeCom:
		return "企业微信"
	case ChannelTelegram:
		return "Telegram"
	case ChannelSlack:
		return "Slack"
	case ChannelDiscord:
		return "Discord"
	default:
		return "Webhook"
	}
}

func (p *NotifyBotsPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	p.mu.RLock()
	already := p.loaded
	p.mu.RUnlock()
	if !already {
		p.hydrateFromKV(ctx, host)
	}
}

func (p *NotifyBotsPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	if raw, _, found, err := host.KVGet(ctx, kvCollection, kvKeyConfig); err == nil && found && len(raw) > 0 {
		var nc NotifyConfig
		if json.Unmarshal(raw, &nc) == nil {
			p.mu.Lock()
			p.cfg = nc
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.loaded = true
	p.mu.Unlock()
}

func (p *NotifyBotsPlugin) persistConfig(ctx context.Context, host *sidecar.HostClient, cfg NotifyConfig) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvKeyConfig, b, nil, 0)
	return err
}

func (p *NotifyBotsPlugin) snapshotConfig() NotifyConfig {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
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

func intFromMeta(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	n, _ := asInt(m[key])
	return n
}

func int64FromMeta(m map[string]any, key string) int64 {
	if m == nil {
		return 0
	}
	switch tv := m[key].(type) {
	case int64:
		return tv
	case int:
		return int64(tv)
	case float64:
		return int64(tv)
	}
	return 0
}

func strFromMeta(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	return asString(m[key])
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func truncate(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}
