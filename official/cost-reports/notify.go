package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

func (p *CostReportsPlugin) generateAndMaybeDeliverReport(ctx context.Context, host *sidecar.HostClient, period string, deliver bool) (ReportArchiveItem, error) {
	now := p.nowFn().UTC()
	snap := p.buildPeriodSummary(period)
	recs := p.buildRecommendations(snap)
	md := p.renderMarkdownReport(snap, recs)
	csvText := p.renderChargebackCSV(snap)

	title := fmt.Sprintf("myToken %s · %s (%s)", snap.PeriodLabel, formatUSD(snap.CostMicros), snap.EndDate)
	item := ReportArchiveItem{
		ID:          fmt.Sprintf("rep-%s-%d", period, now.Unix()),
		Period:      period,
		GeneratedAt: now,
		Title:       title,
		TotalCost:   snap.CostMicros,
		EstSavings:  snap.EstSavingsMicros,
		Requests:    snap.Requests,
		Markdown:    md,
		CSV:         csvText,
	}

	p.mu.RLock()
	cfg := p.cfg
	p.mu.RUnlock()

	if deliver && cfg.Enabled && strings.TrimSpace(cfg.WebhookURL) != "" {
		ok, msg := p.deliverWebhook(ctx, cfg, period, title, md, "info")
		item.Delivered = ok
		item.DeliveryMsg = msg
	} else if deliver {
		item.DeliveryMsg = "未配置 Webhook，已归档至本地报表库"
	}

	p.mu.Lock()
	p.reports = append([]ReportArchiveItem{item}, p.reports...)
	if len(p.reports) > maxReportsStored {
		p.reports = p.reports[:maxReportsStored]
	}
	p.selectedRepID = item.ID
	p.mu.Unlock()

	p.persistState(ctx, host)
	return item, nil
}

func (p *CostReportsPlugin) deliverWebhook(ctx context.Context, cfg CostReportConfig, kind, title, markdownBody, severity string) (bool, string) {
	now := p.nowFn().UTC()
	endpoint := strings.TrimSpace(cfg.WebhookURL)
	ch := normalizeChannel(cfg.ChannelType)
	if endpoint == "" {
		p.recordDelivery(DeliveryLogEntry{
			Timestamp: now,
			Channel:   ch,
			Kind:      kind,
			Title:     title,
			Status:    "skipped",
			Detail:    "未填写 Webhook URL",
		})
		return false, "未填写 Webhook URL"
	}

	targetURL, payload, err := buildChannelWebhookRequest(ch, endpoint, cfg.SigningSecret, title, markdownBody, severity, now)
	if err != nil {
		p.recordDelivery(DeliveryLogEntry{
			Timestamp: now,
			Channel:   ch,
			Kind:      kind,
			Title:     title,
			Status:    "failed",
			Detail:    err.Error(),
		})
		return false, err.Error()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		p.recordDelivery(DeliveryLogEntry{
			Timestamp: now,
			Channel:   ch,
			Kind:      kind,
			Title:     title,
			Status:    "failed",
			Detail:    err.Error(),
		})
		return false, err.Error()
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		p.recordDelivery(DeliveryLogEntry{
			Timestamp: now,
			Channel:   ch,
			Kind:      kind,
			Title:     title,
			Status:    "failed",
			Detail:    err.Error(),
		})
		return false, err.Error()
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		p.recordDelivery(DeliveryLogEntry{
			Timestamp: now,
			Channel:   ch,
			Kind:      kind,
			Title:     title,
			Status:    "failed",
			Detail:    msg,
		})
		return false, msg
	}

	msg := fmt.Sprintf("HTTP %d 已投递", resp.StatusCode)
	p.recordDelivery(DeliveryLogEntry{
		Timestamp: now,
		Channel:   ch,
		Kind:      kind,
		Title:     title,
		Status:    "sent",
		Detail:    msg,
	})
	return true, msg
}

func (p *CostReportsPlugin) recordDelivery(entry DeliveryLogEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deliveries = append([]DeliveryLogEntry{entry}, p.deliveries...)
	if len(p.deliveries) > maxDeliveries {
		p.deliveries = p.deliveries[:maxDeliveries]
	}
}

func buildChannelWebhookRequest(channel, endpoint, secret, title, mdBody, severity string, now time.Time) (string, []byte, error) {
	switch normalizeChannel(channel) {
	case ChannelFeishu:
		template := "blue"
		if severity == "critical" {
			template = "red"
		} else if severity == "warning" {
			template = "orange"
		}
		payload := map[string]any{
			"msg_type": "interactive",
			"card": map[string]any{
				"header": map[string]any{
					"title":    map[string]any{"tag": "plain_text", "content": title},
					"template": template,
				},
				"elements": []any{
					map[string]any{"tag": "markdown", "content": mdBody},
				},
			},
		}
		if sec := strings.TrimSpace(secret); sec != "" {
			ts := fmt.Sprintf("%d", now.Unix())
			payload["timestamp"] = ts
			payload["sign"] = signFeishu(ts, sec)
		}
		b, err := json.Marshal(payload)
		return endpoint, b, err

	case ChannelDingTalk:
		targetURL := endpoint
		if sec := strings.TrimSpace(secret); sec != "" {
			tsMs := now.UnixMilli()
			sign := signDingTalk(tsMs, sec)
			sep := "?"
			if strings.Contains(targetURL, "?") {
				sep = "&"
			}
			targetURL = fmt.Sprintf("%s%stimestamp=%d&sign=%s", targetURL, sep, tsMs, url.QueryEscape(sign))
		}
		payload := map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]any{
				"title": title,
				"text":  mdBody,
			},
		}
		b, err := json.Marshal(payload)
		return targetURL, b, err

	case ChannelWeCom:
		payload := map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]any{"content": mdBody},
		}
		b, err := json.Marshal(payload)
		return endpoint, b, err

	case ChannelSlack:
		payload := map[string]any{
			"text": fmt.Sprintf("*%s*\n%s", title, mdBody),
		}
		b, err := json.Marshal(payload)
		return endpoint, b, err

	case ChannelDiscord:
		color := 0x3D8BFF
		if severity == "critical" {
			color = 0xEF4444
		} else if severity == "warning" {
			color = 0xF59E0B
		}
		desc := mdBody
		if len(desc) > 3800 {
			desc = desc[:3800] + "\n..."
		}
		payload := map[string]any{
			"embeds": []any{
				map[string]any{
					"title":       title,
					"description": desc,
					"color":       color,
				},
			},
		}
		b, err := json.Marshal(payload)
		return endpoint, b, err

	default: // generic JSON webhook
		payload := map[string]any{
			"plugin":    PluginID,
			"severity":  severity,
			"title":     title,
			"markdown":  mdBody,
			"timestamp": now.Format(time.RFC3339),
		}
		b, err := json.Marshal(payload)
		return endpoint, b, err
	}
}

func signFeishu(timestamp, secret string) string {
	strToSign := timestamp + "\n" + secret
	mac := hmac.New(sha256.New, []byte(strToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func signDingTalk(tsMs int64, secret string) string {
	strToSign := fmt.Sprintf("%d\n%s", tsMs, secret)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
