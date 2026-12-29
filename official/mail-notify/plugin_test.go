package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/plugintest"
	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestManifestIntegrity(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var mf struct {
		ID          string   `json:"id"`
		NameZh      string   `json:"name_zh"`
		NameEn      string   `json:"name_en"`
		Entrypoint  string   `json:"entrypoint"`
		Permissions []string `json:"permissions"`
		CronTasks   []struct {
			Name string `json:"name"`
		} `json:"cron_tasks"`
		Pages []struct {
			ID    string `json:"id"`
			Route string `json:"route"`
		} `json:"pages"`
	}
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if mf.ID != PluginID || mf.Entrypoint != "mail-notify" || mf.NameZh == "" || mf.NameEn == "" {
		t.Fatalf("unexpected manifest: %+v", mf)
	}
	if len(mf.CronTasks) != 1 || mf.CronTasks[0].Name != "daily_mail_digest" {
		t.Fatalf("unexpected cron tasks: %+v", mf.CronTasks)
	}
	if len(mf.Pages) != 1 || mf.Pages[0].Route != "mail" {
		t.Fatalf("unexpected pages: %+v", mf.Pages)
	}
}

// startMockSMTPServer spins up a minimal RFC 5321 SMTP server over local TCP for real wire verification.
func startMockSMTPServer(t *testing.T) (host string, port int, getCaptured func() []string, closeFn func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock smtp: %v", err)
	}
	var mu sync.Mutex
	var captured []string

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				w := bufio.NewWriter(c)
				writeLine := func(s string) {
					_, _ = w.WriteString(s + "\r\n")
					_ = w.Flush()
				}
				writeLine("220 mock-smtp.local ESMTP ready")
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					cmd := strings.TrimSpace(line)
					upper := strings.ToUpper(cmd)
					switch {
					case strings.HasPrefix(upper, "EHLO") || strings.HasPrefix(upper, "HELO"):
						writeLine("250-mock-smtp.local")
						writeLine("250-AUTH PLAIN LOGIN")
						writeLine("250 OK")
					case strings.HasPrefix(upper, "AUTH"):
						writeLine("235 Authentication successful")
					case strings.HasPrefix(upper, "NOOP"):
						writeLine("250 OK")
					case strings.HasPrefix(upper, "MAIL FROM:"):
						writeLine("250 OK")
					case strings.HasPrefix(upper, "RCPT TO:"):
						writeLine("250 OK")
					case upper == "DATA":
						writeLine("354 Start mail input")
						var dataBuf strings.Builder
						for {
							dl, dErr := r.ReadString('\n')
							if dErr != nil {
								return
							}
							if strings.TrimSpace(dl) == "." {
								break
							}
							dataBuf.WriteString(dl)
						}
						mu.Lock()
						captured = append(captured, dataBuf.String())
						mu.Unlock()
						writeLine("250 Queued")
					case upper == "QUIT":
						writeLine("221 Bye")
						return
					default:
						writeLine("250 OK")
					}
				}
			}(conn)
		}
	}()

	h, pStr, _ := net.SplitHostPort(ln.Addr().String())
	pNum, _ := strconv.Atoi(pStr)
	return h, pNum, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), captured...)
	}, func() { _ = ln.Close() }
}

func TestSMTPRealHandshakeDeliveryAndMIMEEncoding(t *testing.T) {
	host, port, getCaptured, stop := startMockSMTPServer(t)
	defer stop()

	cfg := MailServerConfig{
		Enabled:        true,
		Transport:      TransportSMTP,
		SMTPHost:       host,
		SMTPPort:       port,
		TLSMode:        TLSModePlain,
		Username:       "bot@example.com",
		Secret:         "auth-code-1234",
		FromName:       "myToken 通知中心",
		FromEmail:      "bot@example.com",
		ReplyTo:        "ops@example.com",
		TimeoutSeconds: 5,
		AppName:        "myToken",
	}

	// 1. Handshake test
	connMsg, err := testServerConnection(context.Background(), http.DefaultClient, cfg)
	if err != nil || !strings.Contains(connMsg, "成功") {
		t.Fatalf("SMTP handshake failed: msg=%q err=%v", connMsg, err)
	}

	// 2. Real MIME multipart/alternative delivery
	tpl := defaultMailTemplates()[0] // provider_failover
	sub, txt, htmlDoc := renderMailTemplate(tpl, map[string]string{
		"model":          "claude-sonnet-4-6",
		"provider_name":  "Backup-US",
		"failover_count": "2",
		"status_code":    "200",
		"time":           "2026-12-13 02:10:00",
	}, "myToken")

	if err := deliverEmail(context.Background(), http.DefaultClient, cfg, MailMessage{
		TemplateID: tpl.ID,
		To:         []string{"admin@example.com"},
		Subject:    sub,
		TextBody:   txt,
		HTMLBody:   htmlDoc,
	}); err != nil {
		t.Fatalf("deliverEmail via SMTP failed: %v", err)
	}

	msgs := getCaptured()
	if len(msgs) != 1 {
		t.Fatalf("expected 1 captured SMTP message, got %d", len(msgs))
	}
	rawMIME := msgs[0]
	for _, want := range []string{
		"MIME-Version: 1.0",
		"multipart/alternative",
		"Content-Type: text/plain; charset=UTF-8",
		"Content-Type: text/html; charset=UTF-8",
		"=?UTF-8?b?", // RFC 2047 UTF-8 Base64 subject/from encoding
		"Reply-To: ops@example.com",
	} {
		if !strings.Contains(rawMIME, want) {
			t.Fatalf("captured MIME missing %q:\n%s", want, rawMIME)
		}
	}
}

func TestResendCustomHTTPTransportsAndSecretVaultEncryption(t *testing.T) {
	// 1. AES-256-GCM secret vault seal/unseal round-trip
	key := deriveVaultKey("vault-master-key-xyz")
	sealed, err := sealMailSecret(key, "re_live_secret_token_999")
	if err != nil || !strings.HasPrefix(sealed, "v1:") || strings.Contains(sealed, "re_live_secret") {
		t.Fatalf("unexpected sealed secret: %q err=%v", sealed, err)
	}
	unsealed, err := unsealMailSecret(key, sealed)
	if err != nil || unsealed != "re_live_secret_token_999" {
		t.Fatalf("unsealMailSecret failed: %q err=%v", unsealed, err)
	}

	// 2. Resend & Custom HTTP delivery
	var resendGot, customGot map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/resend":
			if r.Header.Get("Authorization") != "Bearer re_key_1" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&resendGot)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"em_123"}`))
		case "/custom":
			_ = json.NewDecoder(r.Body).Decode(&customGot)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	err = deliverEmail(context.Background(), srv.Client(), MailServerConfig{
		Transport:    TransportResend,
		HTTPEndpoint: srv.URL + "/resend",
		Secret:       "re_key_1",
		FromName:     "myToken",
		FromEmail:    "noreply@example.com",
	}, MailMessage{To: []string{"u@example.com"}, Subject: "Hello Resend", TextBody: "hi", HTMLBody: "<p>hi</p>"})
	if err != nil || resendGot["subject"] != "Hello Resend" {
		t.Fatalf("Resend delivery failed: got=%+v err=%v", resendGot, err)
	}

	err = deliverEmail(context.Background(), srv.Client(), MailServerConfig{
		Transport:    TransportCustomHTTP,
		HTTPEndpoint: srv.URL + "/custom",
		FromEmail:    "noreply@example.com",
	}, MailMessage{TemplateID: "welcome_user", To: []string{"u@example.com"}, Subject: "Welcome", TextBody: "w", HTMLBody: "<p>w</p>"})
	if err != nil || customGot["template_id"] != "welcome_user" {
		t.Fatalf("Custom HTTP delivery failed: got=%+v err=%v", customGot, err)
	}
}

func TestGatewayHooksCooldownCronHTTPAPIAnd4TabSDUIConsole(t *testing.T) {
	var sent []MailMessage
	var mu sync.Mutex

	baseNow := time.Date(2026, 12, 13, 2, 0, 0, 0, time.UTC)
	curNow := baseNow

	plug := NewMailNotifyPlugin()
	plug.nowFn = func() time.Time { return curNow }
	plug.deliverFn = func(_ context.Context, _ MailServerConfig, msg MailMessage) error {
		mu.Lock()
		sent = append(sent, msg)
		mu.Unlock()
		return nil
	}
	plug.testConnFn = func(_ context.Context, cfg MailServerConfig) (string, error) {
		return fmt.Sprintf("SMTP OK (%s:%d)", cfg.SMTPHost, cfg.SMTPPort), nil
	}

	h := plugintest.NewHarness(t, plug.Handler(),
		plugintest.WithPermissions("gateway.hook", "usage.read", "notify.send", "task.cron", "http.route", "kv.storage", "ui.slot"),
		plugintest.WithConfig(map[string]any{"vault_secret": "test-vault-secret", "app_name": "TokenApi"}),
	)
	ctx := context.Background()

	// 1. Switch to Tab 1 (邮件服务器), apply QQ preset, save config, test connection.
	tab1, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "mail_switch_tab",
		FormValues: map[string]any{"mail_active_tab": 1},
	})
	if err != nil || !nodeContainsText(tab1.Root, "一键邮箱厂商预设") {
		t.Fatalf("Tab 1 render failed: err=%v", err)
	}

	_, err = h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "mail_apply_preset",
		FormValues: map[string]any{"srv_preset": "qq · QQ 邮箱 (SMTP SSL 465)"},
	})
	if err != nil {
		t.Fatalf("apply preset failed: %v", err)
	}

	saveResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ActionID: "mail_save_server",
		FormValues: map[string]any{
			"srv_enabled":    true,
			"srv_smtp_host":  "smtp.qq.com",
			"srv_smtp_port":  "465",
			"srv_tls_mode":   "ssl · 隐式 SSL/TLS",
			"srv_username":   "notice@qq.com",
			"srv_secret":     "qq-auth-code-secret",
			"srv_from_name":  "TokenApi 通知",
			"srv_from_email": "notice@qq.com",
			"srv_default_to": "admin@example.com",
		},
	})
	if err != nil || saveResp.Toast == nil || !strings.Contains(saveResp.Toast.Text, "加密保存") {
		t.Fatalf("save server failed: resp=%+v err=%v", saveResp, err)
	}

	// 2. Switch to Tab 2 (消息内容面板), create custom template, preview, and test send.
	tab2, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID:   PluginID,
		ActionID:   "mail_switch_tab",
		FormValues: map[string]any{"mail_active_tab": 2},
	})
	if err != nil || !nodeContainsText(tab2.Root, "不同类型消息内容面板") {
		t.Fatalf("Tab 2 render failed: err=%v", err)
	}

	createResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ActionID: "mail_create_tpl",
		FormValues: map[string]any{
			"new_tpl_id":      "invoice_ready",
			"new_tpl_name":    "月度账单已出炉",
			"new_tpl_subject": "[{{app_name}}] {{month}} 账单通知",
			"new_tpl_body":    "### {{month}} 账单\n- **总额**：{{amount}}",
		},
	})
	if err != nil || createResp.Toast == nil || !strings.Contains(createResp.Toast.Text, "月度账单已出炉") {
		t.Fatalf("create custom template failed: %+v err=%v", createResp, err)
	}

	prevResp, err := h.HandleUIEvent(ctx, sdui.UIEvent{
		PluginID: PluginID,
		ActionID: "mail_preview_tpl",
		FormValues: map[string]any{
			"tpl_subject": "[{{app_name}}] {{month}} 账单通知",
			"tpl_body":    "### {{month}} 账单\n- **总额**：{{amount}}",
		},
	})
	if err != nil || !nodeContainsText(prevResp.Root, "渲染效果预览") {
		t.Fatalf("template preview failed: err=%v", err)
	}

	// 3. Gateway Hook triggers: failover + quota redline + error burst + cooldown dedup.
	_, err = h.EvaluateHook(ctx, sidecar.HookPostSettle, nil, map[string]any{
		"status_code":       200,
		"requested_model":   "gpt-5.4",
		"provider_id":       "prov-openai-1",
		"failover_attempts": 2,
		"input_tokens":      1200,
		"output_tokens":     400,
		"cost_micros":       900000,
		"daily_budget_micros": 1000000, // 90% >= 80% budget alert!
		"upstream_quota_headers": map[string]any{
			"x-codex-primary-used-percent": "95.5", // >= 90% quota alert!
		},
	})
	if err != nil {
		t.Fatalf("EvaluateHook post_settle failed: %v", err)
	}

	// Second failover within 300s cooldown must be deduplicated!
	_, _ = h.EvaluateHook(ctx, sidecar.HookPostSettle, nil, map[string]any{
		"status_code":       200,
		"requested_model":   "gpt-5.4",
		"provider_id":       "prov-openai-1",
		"failover_attempts": 1,
	})

	mu.Lock()
	gotCount := len(sent)
	mu.Unlock()
	if gotCount != 3 { // provider_failover + budget_alert + quota_threshold
		t.Fatalf("expected 3 unique triggered emails (failover+budget+quota, 2nd failover deduped), got %d", gotCount)
	}

	// 4. Unified HTTP API: POST /send-template (used by host welcome_user & external callers)
	reqBody, _ := json.Marshal(map[string]any{
		"template_id": "welcome_user",
		"to":          "newbie@example.com",
		"vars":        map[string]any{"user_name": "newbie", "user_email": "newbie@example.com", "role": "member"},
	})
	httpResp, err := h.HandleHTTP(ctx, sidecar.HTTPRequest{
		Method: http.MethodPost,
		Path:   "/send-template",
		Body:   reqBody,
	})
	if err != nil || httpResp.Status != http.StatusOK {
		t.Fatalf("HTTP /send-template failed: resp=%+v err=%v", httpResp, err)
	}

	// 5. Scheduled Daily Digest Cron
	if err := h.RunCron(ctx, "daily_mail_digest"); err != nil {
		t.Fatalf("RunCron daily_mail_digest failed: %v", err)
	}

	mu.Lock()
	finalCount := len(sent)
	lastMsg := sent[len(sent)-1]
	mu.Unlock()
	if finalCount != 5 || lastMsg.TemplateID != "daily_digest" {
		t.Fatalf("expected 5 total sent emails ending with daily_digest, got count=%d last=%q", finalCount, lastMsg.TemplateID)
	}

	// 6. Verify HTML escaping in template engine prevents injection
	_, _, safeHTML := renderMailTemplate(MailTemplate{
		BodyFormat: FormatMarkdown,
		Subject:    "Hi {{name}}",
		Body:       "Hello {{name}}",
	}, map[string]string{"name": `<script>alert(1)</script>`}, "TokenApi")
	if strings.Contains(safeHTML, "<script>") {
		t.Fatalf("HTML email template failed to escape unsafe script tags")
	}
}

func nodeContainsText(n *sdui.UINode, target string) bool {
	if n == nil {
		return false
	}
	for _, v := range n.Props {
		if strings.Contains(fmt.Sprint(v), target) {
			return true
		}
	}
	for i := range n.Children {
		if nodeContainsText(&n.Children[i], target) {
			return true
		}
	}
	return false
}
