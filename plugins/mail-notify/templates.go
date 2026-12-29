package main

import (
	"fmt"
	"html"
	"regexp"
	"strings"
)

const (
	CatGateway  = "gateway"
	CatBilling  = "billing"
	CatAccount  = "account"
	CatCommerce = "commerce"

	RecipientAdmin      = "admin"
	RecipientTargetUser = "target_user"
	RecipientCustom     = "custom"

	FormatMarkdown = "markdown"
	FormatHTML     = "html"
)

// MailTemplate defines one reusable notification message template in the Content Panel.
type MailTemplate struct {
	ID               string            `json:"id"`
	Category         string            `json:"category"` // gateway | billing | account | commerce
	Name             string            `json:"name"`
	Description      string            `json:"description"`
	Enabled          bool              `json:"enabled"`
	RecipientMode    string            `json:"recipient_mode"` // admin | target_user | custom
	CustomRecipients string            `json:"custom_recipients,omitempty"`
	CooldownSeconds  int               `json:"cooldown_seconds"`
	BodyFormat       string            `json:"body_format"` // markdown | html
	Subject          string            `json:"subject"`
	Body             string            `json:"body"`
	AccentColor      string            `json:"accent_color,omitempty"`
	Variables        []string          `json:"variables,omitempty"`
	SampleVars       map[string]string `json:"sample_vars,omitempty"`
	Builtin          bool              `json:"builtin"`
}

func defaultMailTemplates() []MailTemplate {
	return []MailTemplate{
		// --- 1. 网关与渠道告警 ---
		{
			ID:              "provider_failover",
			Category:        CatGateway,
			Name:            "上游渠道故障切换 / 熔断",
			Description:     "当请求在主力上游失败并自动切往备用渠道时通知管理员",
			Enabled:         true,
			RecipientMode:   RecipientAdmin,
			CooldownSeconds: 300,
			BodyFormat:      FormatMarkdown,
			AccentColor:     "#F59E0B",
			Subject:         "[{{app_name}}] 上游渠道发生故障切换 · {{model}}",
			Body: `### 上游渠道故障切换告警

网关检测到请求发生上游故障切换，已由 Scheduler v2 自动容灾接管：

- **请求模型**：{{model}}
- **落点渠道**：{{provider_name}}
- **切换次数**：{{failover_count}} 次
- **最终状态**：HTTP {{status_code}}
- **触发时间**：{{time}}

建议前往「调度诊断」检查上游渠道健康度与延迟曲线。`,
			Variables: []string{"app_name", "model", "provider_name", "failover_count", "status_code", "time"},
			SampleVars: map[string]string{
				"model":          "claude-sonnet-4-6",
				"provider_name":  "Anthropic-Backup-US",
				"failover_count": "2",
				"status_code":    "200",
			},
			Builtin: true,
		},
		{
			ID:              "error_burst",
			Category:        CatGateway,
			Name:            "429 / 5xx 错误尖峰告警",
			Description:     "5 分钟窗口内上游异常次数超过阈值时触发高优告警",
			Enabled:         true,
			RecipientMode:   RecipientAdmin,
			CooldownSeconds: 300,
			BodyFormat:      FormatMarkdown,
			AccentColor:     "#EF4444",
			Subject:         "[{{app_name}}] 高危告警：上游错误尖峰 ({{error_count}} 次/5m)",
			Body: `### 网关 429 / 5xx 错误尖峰告警

近 5 分钟内上游错误数已触发告警阈值，请尽快排查限流或余额状态：

- **近 5 分钟错误数**：{{error_count}} 次
- **最近异常模型**：{{model}}
- **最近异常渠道**：{{provider_name}}
- **HTTP 状态码**：{{status_code}}
- **错误详情**：{{error_msg}}
- **告警时间**：{{time}}`,
			Variables: []string{"app_name", "error_count", "model", "provider_name", "status_code", "error_msg", "time"},
			SampleVars: map[string]string{
				"error_count":   "6",
				"model":         "gpt-5.4",
				"provider_name": "OpenAI-Main",
				"status_code":   "429",
				"error_msg":     "Rate limit reached for requests per min",
			},
			Builtin: true,
		},
		{
			ID:              "oauth_expiring",
			Category:        CatGateway,
			Name:            "OAuth 订阅号池失效 / 冷却告警",
			Description:     "当 OAuth 订阅账号令牌续期失败或连续 429 进入冷却时通知",
			Enabled:         true,
			RecipientMode:   RecipientAdmin,
			CooldownSeconds: 1800,
			BodyFormat:      FormatMarkdown,
			AccentColor:     "#8B5CF6",
			Subject:         "[{{app_name}}] OAuth 账号池异常 · {{account_label}}",
			Body: `### OAuth 订阅账号状态告警

账号池中存在需要关注的 OAuth 订阅账号：

- **账号标识**：{{account_label}}
- **所属平台**：{{platform}}
- **当前状态**：{{status}}
- **错误原因**：{{error_msg}}
- **检测时间**：{{time}}

请前往「OAuth 号池」重新授权或切换独立代理出口。`,
			Variables: []string{"app_name", "account_label", "platform", "status", "error_msg", "time"},
			SampleVars: map[string]string{
				"account_label": "pro-account@example.com",
				"platform":      "OpenAI Codex OAuth",
				"status":        "冷却中 (15分钟)",
				"error_msg":     "refresh_token revoked (HTTP 401)",
			},
			Builtin: true,
		},

		// --- 2. 费用与额度预警 ---
		{
			ID:              "budget_alert",
			Category:        CatBilling,
			Name:            "日预算 / 钱包余额不足预警",
			Description:     "当单日费用越过预算阈值或用户钱包余额偏低时及时提醒",
			Enabled:         true,
			RecipientMode:   RecipientTargetUser,
			CooldownSeconds: 21600,
			BodyFormat:      FormatMarkdown,
			AccentColor:     "#F59E0B",
			Subject:         "[{{app_name}}] 余额 / 日预算预警通知",
			Body: `### 费用与余额预警提醒

您好 **{{user_name}}**，系统检测到账户预算或余额接近预警线：

- **当前剩余余额**：{{balance_after}}
- **今日已消费**：{{used_usd}} / 预算 {{budget_usd}} ({{used_pct}}%)
- **触发说明**：{{reason}}
- **提醒时间**：{{time}}

为避免业务调用中断，请及时前往工作台充值或调整日预算额度。`,
			Variables: []string{"app_name", "user_name", "user_email", "balance_after", "used_usd", "budget_usd", "used_pct", "reason", "time"},
			SampleVars: map[string]string{
				"user_name":     "alex",
				"balance_after": "$0.85",
				"used_usd":      "$16.40",
				"budget_usd":    "$20.00",
				"used_pct":      "82.0",
				"reason":        "今日消费已超过 80% 预警线",
			},
			Builtin: true,
		},
		{
			ID:              "quota_threshold",
			Category:        CatBilling,
			Name:            "5h / 周限窗口额度红线告警",
			Description:     "当订阅账号或渠道 5h/7d 滚动窗口占用超过红线时触发通知",
			Enabled:         true,
			RecipientMode:   RecipientAdmin,
			CooldownSeconds: 3600,
			BodyFormat:      FormatMarkdown,
			AccentColor:     "#EF4444",
			Subject:         "[{{app_name}}] 窗口额度红线告警 · {{provider_name}} ({{used_pct}}%)",
			Body: `### 滚动窗口额度红线通知

上游渠道或订阅账号窗口占用率已达到高危阈值：

- **渠道 / 账号**：{{provider_name}}
- **窗口桶名称**：{{window_label}}
- **当前占用率**：{{used_pct}}%
- **预计重置**：{{reset_in}}
- **检测时间**：{{time}}

可在「账号额度」插件查看实占/预占详情或开启高危自动保护。`,
			Variables: []string{"app_name", "provider_name", "window_label", "used_pct", "reset_in", "time"},
			SampleVars: map[string]string{
				"provider_name": "Google AI Ultra · 20x",
				"window_label":  "周限 (Gemini)",
				"used_pct":      "94.6",
				"reset_in":      "7小时 7分钟后",
			},
			Builtin: true,
		},
		{
			ID:              "daily_digest",
			Category:        CatBilling,
			Name:            "每日 Token 消耗与费用日报",
			Description:     "每晚定时汇总当日请求量、Token 分布、缓存命中与 Top 模型",
			Enabled:         true,
			RecipientMode:   RecipientAdmin,
			CooldownSeconds: 43200,
			BodyFormat:      FormatMarkdown,
			AccentColor:     "#007AFF",
			Subject:         "[{{app_name}}] 每日用量与费用日报 · {{date}}",
			Body: `### {{date}} 网关用量与费用汇总

今日 **{{app_name}}** 网关运行概览如下：

- **总请求数**：{{requests}} 次（异常 {{errors}} 次 / 故障切换 {{failovers}} 次）
- **Token 消耗**：输入 {{input_tokens}} · 输出 {{output_tokens}} · 缓存命中 {{cache_tokens}}
- **预估费用**：{{used_usd}}
- **热门模型**：{{top_models}}
- **统计时间**：{{time}}`,
			Variables: []string{"app_name", "date", "requests", "errors", "failovers", "input_tokens", "output_tokens", "cache_tokens", "used_usd", "top_models", "time"},
			SampleVars: map[string]string{
				"date":          "2026-12-13",
				"requests":      "1,428",
				"errors":        "3",
				"failovers":     "1",
				"input_tokens":  "4.82M",
				"output_tokens": "612.4k",
				"cache_tokens":  "2.15M",
				"used_usd":      "$18.65",
				"top_models":    "claude-sonnet-4-6 (620), gpt-5.4 (510), gemini-2.5-pro (298)",
			},
			Builtin: true,
		},

		// --- 3. 账号与安全通知 ---
		{
			ID:              "auth_verify_code",
			Category:        CatAccount,
			Name:            "邮箱验证码 / 安全验证",
			Description:     "用于用户注册、登录二次校验、修改密码或绑定邮箱时发送一次性验证码",
			Enabled:         true,
			RecipientMode:   RecipientTargetUser,
			CooldownSeconds: 30,
			BodyFormat:      FormatMarkdown,
			AccentColor:     "#007AFF",
			Subject:         "[{{app_name}}] 您的安全验证码：{{code}}",
			Body: `### 邮箱安全验证码

您好，您正在进行 **{{action_name}}** 操作，本次一次性验证码为：

**{{code}}**

- **有效期**：{{expire_minutes}} 分钟内有效
- **请求来源 IP**：{{ip}}
- **发送时间**：{{time}}

如非本人操作，请忽略此邮件并及时修改账户密码。`,
			Variables: []string{"app_name", "code", "action_name", "expire_minutes", "ip", "time"},
			SampleVars: map[string]string{
				"code":           "842916",
				"action_name":    "账号安全验证",
				"expire_minutes": "10",
				"ip":             "127.0.0.1",
			},
			Builtin: true,
		},
		{
			ID:              "welcome_user",
			Category:        CatAccount,
			Name:            "新成员开通欢迎信",
			Description:     "管理员在「用户与钱包」创建带邮箱的新成员账号时自动发送欢迎指南",
			Enabled:         true,
			RecipientMode:   RecipientTargetUser,
			CooldownSeconds: 60,
			BodyFormat:      FormatMarkdown,
			AccentColor:     "#10B981",
			Subject:         "欢迎加入 {{app_name}} AI 网关工作台",
			Body: `### 欢迎加入 {{app_name}}

您好 **{{user_name}}**，管理员已为您开通工作台账号：

- **登录用户名**：{{user_name}}
- **绑定邮箱**：{{user_email}}
- **账号角色**：{{role}}
- **开通时间**：{{time}}

登录后即可在「API 密钥」页面创建专属令牌，并兼容 OpenAI / Anthropic / Gemini / Claude Code / Codex CLI 等客户端直接接入。`,
			Variables: []string{"app_name", "user_name", "user_email", "role", "time"},
			SampleVars: map[string]string{
				"user_name":  "alice",
				"user_email": "alice@example.com",
				"role":       "member",
			},
			Builtin: true,
		},
		{
			ID:              "key_expiring",
			Category:        CatAccount,
			Name:            "API 密钥即将过期 / 额度耗尽",
			Description:     "提醒密钥持有人提前续期或轮换即将失效的 API Key",
			Enabled:         true,
			RecipientMode:   RecipientTargetUser,
			CooldownSeconds: 86400,
			BodyFormat:      FormatMarkdown,
			AccentColor:     "#F59E0B",
			Subject:         "[{{app_name}}] API 密钥 {{key_name}} 即将到期提醒",
			Body: `### API 密钥状态提醒

您好 **{{user_name}}**，您的 API 密钥即将触发限制：

- **密钥名称**：{{key_name}}
- **密钥前缀**：{{key_prefix}}
- **状态说明**：{{reason}}
- **到期时间**：{{expire_at}}

请尽快登录工作台创建新密钥并平滑替换客户端配置。`,
			Variables: []string{"app_name", "user_name", "key_name", "key_prefix", "reason", "expire_at", "time"},
			SampleVars: map[string]string{
				"user_name":  "alice",
				"key_name":   "Cursor-Prod",
				"key_prefix": "mt-9f2a…",
				"reason":     "距离过期不足 3 天",
				"expire_at":  "2026-12-16 00:00:00 UTC",
			},
			Builtin: true,
		},

		// --- 4. 商业化与自定义 ---
		{
			ID:              "order_paid",
			Category:        CatCommerce,
			Name:            "充值到账 / 兑换码发放通知",
			Description:     "管理员充值入账、支付订单完成或发放赠金卡密时向用户发送回执",
			Enabled:         true,
			RecipientMode:   RecipientTargetUser,
			CooldownSeconds: 10,
			BodyFormat:      FormatMarkdown,
			AccentColor:     "#10B981",
			Subject:         "[{{app_name}}] 余额充值到账通知 · {{amount}}",
			Body: `### 余额变动与到账回执

您好 **{{user_name}}**，您的账户已成功入账：

- **入账金额**：{{amount}}
- **当前余额**：{{balance_after}}
- **账单流水号**：{{order_id}}
- **变动备注**：{{reason}}
- **入账时间**：{{time}}

感谢您的使用，余额已实时生效。`,
			Variables: []string{"app_name", "user_name", "user_email", "amount", "balance_after", "order_id", "reason", "time"},
			SampleVars: map[string]string{
				"user_name":     "alice",
				"amount":        "$50.00",
				"balance_after": "$62.40",
				"order_id":      "ord_20261213_001",
				"reason":        "管理员人工充值",
			},
			Builtin: true,
		},
	}
}

var (
	rePlaceholder = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.-]+)\s*\}\}`)
	reBold        = regexp.MustCompile(`\*\*(.+?)\*\*`)
	reInlineCode  = regexp.MustCompile("`([^`]+)`")
)

// renderMailTemplate interpolates {{var}} placeholders and renders both text/plain and responsive HTML.
func renderMailTemplate(tpl MailTemplate, vars map[string]string, appName string) (subject, textBody, htmlBody string) {
	merged := make(map[string]string, len(vars)+2)
	for k, v := range vars {
		merged[k] = v
	}
	if strings.TrimSpace(merged["app_name"]) == "" {
		merged["app_name"] = nonEmpty(strings.TrimSpace(appName), "myToken")
	}

	replacePlain := func(input string) string {
		return rePlaceholder.ReplaceAllStringFunc(input, func(match string) string {
			sub := rePlaceholder.FindStringSubmatch(match)
			if len(sub) < 2 {
				return match
			}
			if val, ok := merged[sub[1]]; ok && val != "" {
				return val
			}
			return "—"
		})
	}
	replaceHTMLSafe := func(input string) string {
		return rePlaceholder.ReplaceAllStringFunc(input, func(match string) string {
			sub := rePlaceholder.FindStringSubmatch(match)
			if len(sub) < 2 {
				return match
			}
			if val, ok := merged[sub[1]]; ok && val != "" {
				return html.EscapeString(val)
			}
			return "—"
		})
	}

	subject = replacePlain(tpl.Subject)
	accent := nonEmpty(strings.TrimSpace(tpl.AccentColor), "#007AFF")

	if strings.EqualFold(strings.TrimSpace(tpl.BodyFormat), FormatHTML) {
		rawHTML := replaceHTMLSafe(tpl.Body)
		textBody = stripHTMLTags(rawHTML)
		htmlBody = wrapMesoEmailHTML(merged["app_name"], subject, accent, rawHTML)
		return subject, textBody, htmlBody
	}

	renderedMD := replacePlain(tpl.Body)
	textBody = renderedMD
	innerHTML := markdownToEmailHTML(renderedMD)
	htmlBody = wrapMesoEmailHTML(merged["app_name"], subject, accent, innerHTML)
	return subject, textBody, htmlBody
}

func markdownToEmailHTML(md string) string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var out strings.Builder
	inList := false

	closeList := func() {
		if inList {
			out.WriteString("</ul>\n")
			inList = false
		}
	}

	formatInline := func(s string) string {
		esc := html.EscapeString(s)
		esc = reBold.ReplaceAllString(esc, `<strong style="color:#111827;font-weight:600">$1</strong>`)
		esc = reInlineCode.ReplaceAllString(esc, `<code style="background:#F3F4F6;padding:2px 5px;border-radius:4px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12.5px;color:#1F2937">$1</code>`)
		return esc
	}

	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			closeList()
			continue
		}
		switch {
		case strings.HasPrefix(line, "### "):
			closeList()
			out.WriteString(`<h3 style="margin:0 0 12px 0;font-size:17px;font-weight:600;color:#111827;line-height:1.4">`)
			out.WriteString(formatInline(strings.TrimPrefix(line, "### ")))
			out.WriteString("</h3>\n")
		case strings.HasPrefix(line, "## "):
			closeList()
			out.WriteString(`<h2 style="margin:0 0 14px 0;font-size:19px;font-weight:600;color:#111827;line-height:1.35">`)
			out.WriteString(formatInline(strings.TrimPrefix(line, "## ")))
			out.WriteString("</h2>\n")
		case strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* "):
			if !inList {
				out.WriteString(`<ul style="margin:0 0 14px 0;padding:12px 16px 12px 28px;background:#F9FAFB;border:1px solid #E5E7EB;border-radius:10px;list-style:disc">`)
				inList = true
			}
			item := strings.TrimSpace(line[2:])
			out.WriteString(`<li style="margin:5px 0;font-size:14px;color:#374151;line-height:1.6">`)
			out.WriteString(formatInline(item))
			out.WriteString("</li>\n")
		default:
			closeList()
			out.WriteString(`<p style="margin:0 0 12px 0;font-size:14px;color:#374151;line-height:1.65">`)
			out.WriteString(formatInline(line))
			out.WriteString("</p>\n")
		}
	}
	closeList()
	return out.String()
}

func wrapMesoEmailHTML(appName, subject, accentColor, innerHTML string) string {
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width,initial-scale=1.0">
<title>%s</title>
</head>
<body style="margin:0;padding:24px 12px;background:#F1F1F4;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,'PingFang SC','Microsoft YaHei',sans-serif;">
  <table role="presentation" width="100%%" cellpadding="0" cellspacing="0" style="max-width:600px;margin:0 auto;background:#FFFFFF;border-radius:12px;border:1px solid #E5E7EB;overflow:hidden;">
    <tr>
      <td style="height:4px;background:%s;font-size:0;line-height:0;">&nbsp;</td>
    </tr>
    <tr>
      <td style="padding:20px 26px 12px 26px;border-bottom:1px solid #F3F4F6;">
        <span style="font-size:15px;font-weight:600;color:#111827;">%s</span>
        <span style="font-size:12px;color:#6B7280;margin-left:8px;">通知服务</span>
      </td>
    </tr>
    <tr>
      <td style="padding:22px 26px 18px 26px;">
        %s
      </td>
    </tr>
    <tr>
      <td style="padding:14px 26px 18px 26px;background:#F9FAFB;border-top:1px solid #F3F4F6;font-size:12px;color:#9CA3AF;">
        此邮件由 %s 邮件服务与通知中心自动发送，请勿直接回复未配置回邮地址的系统信件。
      </td>
    </tr>
  </table>
</body>
</html>`,
		html.EscapeString(subject),
		html.EscapeString(accentColor),
		html.EscapeString(appName),
		innerHTML,
		html.EscapeString(appName),
	)
}

var reHTMLTag = regexp.MustCompile(`<[^>]+>`)

func stripHTMLTags(s string) string {
	txt := reHTMLTag.ReplaceAllString(s, " ")
	txt = html.UnescapeString(txt)
	return strings.TrimSpace(strings.Join(strings.Fields(txt), " "))
}

func categoryLabel(cat string) string {
	switch cat {
	case CatGateway:
		return "网关与渠道告警"
	case CatBilling:
		return "费用与额度预警"
	case CatAccount:
		return "账号与安全通知"
	case CatCommerce:
		return "商业化与自定义"
	default:
		return "全部场景"
	}
}
