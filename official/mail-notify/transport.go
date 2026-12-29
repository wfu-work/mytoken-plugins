package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"strings"
	"time"
)

const (
	TransportSMTP       = "smtp"
	TransportResend     = "resend"
	TransportCustomHTTP = "custom_http"

	TLSModeSSL      = "ssl"
	TLSModeStartTLS = "starttls"
	TLSModePlain    = "plain"
)

// ServerPreset describes one-click mail provider defaults for quick configuration.
type ServerPreset struct {
	ID          string
	Name        string
	Transport   string
	Host        string
	Port        int
	TLSMode     string
	EndpointURL string
	Hint        string
}

var mailServerPresets = []ServerPreset{
	{
		ID:        "qq",
		Name:      "QQ 邮箱 (SMTP SSL 465)",
		Transport: TransportSMTP,
		Host:      "smtp.qq.com",
		Port:      465,
		TLSMode:   TLSModeSSL,
		Hint:      "请使用 QQ 邮箱网页版 → 设置 → 账号 → 开启 POP3/SMTP 后生成的 16 位授权码作为密码。",
	},
	{
		ID:        "163",
		Name:      "网易 163 邮箱 (SMTP SSL 465)",
		Transport: TransportSMTP,
		Host:      "smtp.163.com",
		Port:      465,
		TLSMode:   TLSModeSSL,
		Hint:      "请使用网易邮箱网页版开启 SMTP 服务后生成的客户端授权密码。",
	},
	{
		ID:        "exmail",
		Name:      "腾讯企业邮箱 (SMTP SSL 465)",
		Transport: TransportSMTP,
		Host:      "smtp.exmail.qq.com",
		Port:      465,
		TLSMode:   TLSModeSSL,
		Hint:      "使用企业邮箱完整地址作为账号，若开启安全登录请填写客户端专用密码。",
	},
	{
		ID:        "ali",
		Name:      "阿里企业邮箱 (SMTP SSL 465)",
		Transport: TransportSMTP,
		Host:      "smtp.qiye.aliyun.com",
		Port:      465,
		TLSMode:   TLSModeSSL,
		Hint:      "使用阿里企业邮箱完整地址与密码/三方客户端安全密码。",
	},
	{
		ID:        "gmail",
		Name:      "Gmail (SMTP STARTTLS 587)",
		Transport: TransportSMTP,
		Host:      "smtp.gmail.com",
		Port:      587,
		TLSMode:   TLSModeStartTLS,
		Hint:      "需在 Google 账号开启两步验证后生成 16 位应用专用密码 (App Password)。",
	},
	{
		ID:        "outlook",
		Name:      "Outlook / Office 365 (STARTTLS 587)",
		Transport: TransportSMTP,
		Host:      "smtp.office365.com",
		Port:      587,
		TLSMode:   TLSModeStartTLS,
		Hint:      "使用 Microsoft 365 / Outlook 邮箱账号与 SMTP 认证密码。",
	},
	{
		ID:        "ses",
		Name:      "AWS SES (STARTTLS 587)",
		Transport: TransportSMTP,
		Host:      "email-smtp.us-east-1.amazonaws.com",
		Port:      587,
		TLSMode:   TLSModeStartTLS,
		Hint:      "填写对应区域的 SES SMTP Endpoint、SMTP 凭证用户名与密码，发件域名需已在 SES 验证。",
	},
	{
		ID:          "resend",
		Name:        "Resend HTTP API（免 25/465 端口）",
		Transport:   TransportResend,
		EndpointURL: "https://api.resend.com/emails",
		Hint:        "适合云服务器封禁 SMTP 端口场景；填写 Resend API Key (re_...) 即可 HTTPS 发信。",
	},
	{
		ID:        "custom_smtp",
		Name:      "自定义 SMTP 服务器",
		Transport: TransportSMTP,
		Host:      "",
		Port:      587,
		TLSMode:   TLSModeStartTLS,
		Hint:      "支持 Postfix / Mailcow / Stalwart / 自建内网中继等任意标准 SMTP 服务器。",
	},
	{
		ID:          "custom_http",
		Name:        "自定义 HTTP Mailer 接口",
		Transport:   TransportCustomHTTP,
		EndpointURL: "",
		Hint:        "向自定义 HTTP 接口 POST JSON（含 from/to/cc/subject/text/html/template_id）。",
	},
}

func findServerPreset(id string) (ServerPreset, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, pr := range mailServerPresets {
		if pr.ID == id {
			return pr, true
		}
	}
	return ServerPreset{}, false
}

// MailServerConfig stores SMTP or HTTP mailer settings; Password / APIKey are encrypted at rest.
type MailServerConfig struct {
	Enabled           bool   `json:"enabled"`
	PresetID          string `json:"preset_id"`
	Transport         string `json:"transport"` // smtp | resend | custom_http
	SMTPHost          string `json:"smtp_host,omitempty"`
	SMTPPort          int    `json:"smtp_port,omitempty"`
	TLSMode           string `json:"tls_mode,omitempty"` // ssl | starttls | plain
	SkipTLSVerify     bool   `json:"skip_tls_verify,omitempty"`
	Username          string `json:"username,omitempty"`
	HTTPEndpoint      string `json:"http_endpoint,omitempty"`
	FromName          string `json:"from_name"`
	FromEmail         string `json:"from_email"`
	ReplyTo           string `json:"reply_to,omitempty"`
	DefaultRecipients string `json:"default_recipients,omitempty"` // comma-separated admin emails
	TimeoutSeconds    int    `json:"timeout_seconds"`
	HourlyLimit       int    `json:"hourly_limit"`
	AppName           string `json:"app_name"`
	EncSecret         string `json:"enc_secret,omitempty"` // AES-256-GCM sealed password/api_key

	// Runtime plaintext secret (never marshaled to JSON).
	Secret string `json:"-"`
}

// MailMessage represents one fully rendered email ready for delivery.
type MailMessage struct {
	TemplateID string
	To         []string
	CC         []string
	Subject    string
	TextBody   string
	HTMLBody   string
}

type secretBox struct {
	Secret string `json:"secret,omitempty"`
}

func sealMailSecret(key []byte, secret string) (string, error) {
	if secret == "" {
		return "", nil
	}
	plain, err := json.Marshal(secretBox{Secret: secret})
	if err != nil {
		return "", err
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nonce, nonce, plain, []byte("mytoken-mail-notify-secret-v1"))
	return "v1:" + base64.StdEncoding.EncodeToString(ct), nil
}

func unsealMailSecret(key []byte, enc string) (string, error) {
	enc = strings.TrimSpace(enc)
	if enc == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(enc, "v1:"))
	if err != nil {
		return "", err
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("ciphertext too short")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], []byte("mytoken-mail-notify-secret-v1"))
	if err != nil {
		return "", err
	}
	var box secretBox
	if err := json.Unmarshal(plain, &box); err != nil {
		return "", err
	}
	return box.Secret, nil
}

func deriveVaultKey(secret string) []byte {
	sum := sha256.Sum256([]byte("mytoken-mail-notify-v1:" + secret))
	return sum[:]
}

// loginAuth implements SMTP AUTH LOGIN (required by Office 365 / Outlook / some enterprise relays).
type loginAuth struct {
	username, password string
}

func (a *loginAuth) Start(_ *smtp.ServerInfo) (string, []byte, error) {
	return "LOGIN", []byte{}, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	prompt := strings.ToLower(strings.TrimSpace(string(fromServer)))
	switch {
	case strings.Contains(prompt, "user"):
		return []byte(a.username), nil
	case strings.Contains(prompt, "pass"):
		return []byte(a.password), nil
	default:
		return nil, fmt.Errorf("unexpected SMTP LOGIN challenge: %q", string(fromServer))
	}
}

func dialSMTPClient(ctx context.Context, cfg MailServerConfig) (*smtp.Client, error) {
	host := strings.TrimSpace(cfg.SMTPHost)
	if host == "" {
		return nil, errors.New("未配置 SMTP 服务器主机地址")
	}
	port := cfg.SMTPPort
	if port <= 0 {
		if cfg.TLSMode == TLSModeSSL {
			port = 465
		} else {
			port = 587
		}
	}
	timeout := time.Duration(maxInt(3, cfg.TimeoutSeconds)) * time.Second
	dialer := &net.Dialer{Timeout: timeout}
	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	tlsCfg := &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: cfg.SkipTLSVerify, //nolint:gosec // user-controlled option for self-signed enterprise relays
		MinVersion:         tls.VersionTLS12,
	}

	var conn net.Conn
	var err error
	if strings.ToLower(strings.TrimSpace(cfg.TLSMode)) == TLSModeSSL {
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: tlsCfg}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("连接 SMTP %s 失败: %w", addr, err)
	}

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("初始化 SMTP 会话失败: %w", err)
	}

	if strings.ToLower(strings.TrimSpace(cfg.TLSMode)) == TLSModeStartTLS {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsCfg); err != nil {
				_ = client.Close()
				return nil, fmt.Errorf("SMTP STARTTLS 升级失败: %w", err)
			}
		}
	}

	user := strings.TrimSpace(cfg.Username)
	if user != "" && cfg.Secret != "" {
		if ok, ext := client.Extension("AUTH"); ok {
			upper := strings.ToUpper(ext)
			var auth smtp.Auth
			if strings.Contains(upper, "PLAIN") {
				auth = smtp.PlainAuth("", user, cfg.Secret, host)
			} else if strings.Contains(upper, "LOGIN") {
				auth = &loginAuth{username: user, password: cfg.Secret}
			} else {
				auth = smtp.PlainAuth("", user, cfg.Secret, host)
			}
			if err := client.Auth(auth); err != nil {
				// Retry with LOGIN if PLAIN failed on quirky mail servers.
				if strings.Contains(upper, "LOGIN") {
					if err2 := client.Auth(&loginAuth{username: user, password: cfg.Secret}); err2 != nil {
						_ = client.Close()
						return nil, fmt.Errorf("SMTP 认证失败: %w", err)
					}
				} else {
					_ = client.Close()
					return nil, fmt.Errorf("SMTP 认证失败: %w", err)
				}
			}
		}
	}
	return client, nil
}

// testServerConnection verifies SMTP handshake + auth (or HTTP endpoint configuration) without sending a message.
func testServerConnection(ctx context.Context, httpClient *http.Client, cfg MailServerConfig) (string, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Transport)) {
	case TransportResend:
		if strings.TrimSpace(cfg.Secret) == "" {
			return "", errors.New("Resend 模式需要填写 API Key (re_...)")
		}
		if strings.TrimSpace(cfg.FromEmail) == "" {
			return "", errors.New("请填写已验证的发件人邮箱 (From Email)")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.resend.com/domains", nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+cfg.Secret)
		resp, err := httpClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("连接 Resend API 失败: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return "", fmt.Errorf("Resend API Key 鉴权失败 (HTTP %d)", resp.StatusCode)
		}
		return fmt.Sprintf("Resend API 连通正常 (HTTP %d)", resp.StatusCode), nil

	case TransportCustomHTTP:
		ep := strings.TrimSpace(cfg.HTTPEndpoint)
		if ep == "" || (!strings.HasPrefix(ep, "http://") && !strings.HasPrefix(ep, "https://")) {
			return "", errors.New("请填写有效的 HTTP Mailer 地址 (http:// 或 https://)")
		}
		return "自定义 HTTP Mailer 地址格式有效，可点击「发送测试邮件」验证实际投递", nil

	default:
		client, err := dialSMTPClient(ctx, cfg)
		if err != nil {
			return "", err
		}
		defer client.Close()
		if err := client.Noop(); err != nil {
			return "", fmt.Errorf("SMTP NOOP 探活失败: %w", err)
		}
		_ = client.Quit()
		return fmt.Sprintf("SMTP 握手与认证成功 (%s:%d · %s)", cfg.SMTPHost, cfg.SMTPPort, strings.ToUpper(nonEmpty(cfg.TLSMode, TLSModeStartTLS))), nil
	}
}

func deliverEmail(ctx context.Context, httpClient *http.Client, cfg MailServerConfig, msg MailMessage) error {
	if len(msg.To) == 0 {
		return errors.New("收件人邮箱不能为空")
	}
	fromEmail := nonEmpty(strings.TrimSpace(cfg.FromEmail), strings.TrimSpace(cfg.Username))
	if fromEmail == "" {
		return errors.New("未配置发件人邮箱 (From Email)")
	}

	switch strings.ToLower(strings.TrimSpace(cfg.Transport)) {
	case TransportResend:
		return deliverViaResend(ctx, httpClient, cfg, fromEmail, msg)
	case TransportCustomHTTP:
		return deliverViaCustomHTTP(ctx, httpClient, cfg, fromEmail, msg)
	default:
		return deliverViaSMTP(ctx, cfg, fromEmail, msg)
	}
}

func deliverViaSMTP(ctx context.Context, cfg MailServerConfig, fromEmail string, msg MailMessage) error {
	client, err := dialSMTPClient(ctx, cfg)
	if err != nil {
		return err
	}
	defer client.Close()

	if err := client.Mail(fromEmail); err != nil {
		return fmt.Errorf("SMTP MAIL FROM 失败: %w", err)
	}
	allRcpts := make([]string, 0, len(msg.To)+len(msg.CC))
	allRcpts = append(allRcpts, msg.To...)
	allRcpts = append(allRcpts, msg.CC...)
	for _, rcpt := range allRcpts {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("SMTP RCPT TO <%s> 失败: %w", rcpt, err)
		}
	}

	wc, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA 失败: %w", err)
	}
	mimeBytes := buildMIMEMessage(cfg, fromEmail, msg)
	if _, err := wc.Write(mimeBytes); err != nil {
		_ = wc.Close()
		return fmt.Errorf("写入邮件正文失败: %w", err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("提交邮件 DATA 失败: %w", err)
	}
	_ = client.Quit()
	return nil
}

func deliverViaResend(ctx context.Context, httpClient *http.Client, cfg MailServerConfig, fromEmail string, msg MailMessage) error {
	if strings.TrimSpace(cfg.Secret) == "" {
		return errors.New("未配置 Resend API Key")
	}
	endpoint := nonEmpty(strings.TrimSpace(cfg.HTTPEndpoint), "https://api.resend.com/emails")
	fromField := fromEmail
	if name := strings.TrimSpace(cfg.FromName); name != "" {
		fromField = fmt.Sprintf("%s <%s>", name, fromEmail)
	}
	payload := map[string]any{
		"from":    fromField,
		"to":      msg.To,
		"subject": msg.Subject,
		"text":    msg.TextBody,
		"html":    msg.HTMLBody,
	}
	if len(msg.CC) > 0 {
		payload["cc"] = msg.CC
	}
	if rt := strings.TrimSpace(cfg.ReplyTo); rt != "" {
		payload["reply_to"] = rt
	}
	bodyBytes, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.Secret)
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("调用 Resend 发信接口失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("Resend 发信失败 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

func deliverViaCustomHTTP(ctx context.Context, httpClient *http.Client, cfg MailServerConfig, fromEmail string, msg MailMessage) error {
	endpoint := strings.TrimSpace(cfg.HTTPEndpoint)
	if endpoint == "" {
		return errors.New("未配置自定义 HTTP Mailer 地址")
	}
	payload := map[string]any{
		"template_id": msg.TemplateID,
		"from_name":   cfg.FromName,
		"from":        fromEmail,
		"reply_to":    cfg.ReplyTo,
		"to":          msg.To,
		"cc":          msg.CC,
		"subject":     msg.Subject,
		"text":        msg.TextBody,
		"html":        msg.HTMLBody,
	}
	bodyBytes, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(cfg.Secret) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(cfg.Secret))
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("调用自定义 HTTP Mailer 失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("自定义 HTTP Mailer 返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

// buildMIMEMessage constructs an RFC 5322 multipart/alternative message (UTF-8 plain + HTML)
// with RFC 2047 MIME header encoding so CJK subjects and sender names render crisply everywhere.
func buildMIMEMessage(cfg MailServerConfig, fromEmail string, msg MailMessage) []byte {
	var b bytes.Buffer
	boundary := newBoundaryID()

	fromHeader := fmt.Sprintf("<%s>", fromEmail)
	if name := strings.TrimSpace(cfg.FromName); name != "" {
		fromHeader = fmt.Sprintf("%s <%s>", mime.BEncoding.Encode("UTF-8", name), fromEmail)
	}
	domainPart := "mytoken.local"
	if at := strings.LastIndex(fromEmail, "@"); at > 0 && at+1 < len(fromEmail) {
		domainPart = fromEmail[at+1:]
	}

	writeHdr := func(k, v string) {
		b.WriteString(k)
		b.WriteString(": ")
		b.WriteString(sanitizeHeaderValue(v))
		b.WriteString("\r\n")
	}

	writeHdr("From", fromHeader)
	writeHdr("To", strings.Join(msg.To, ", "))
	if len(msg.CC) > 0 {
		writeHdr("Cc", strings.Join(msg.CC, ", "))
	}
	if rt := strings.TrimSpace(cfg.ReplyTo); rt != "" {
		writeHdr("Reply-To", rt)
	}
	writeHdr("Subject", mime.BEncoding.Encode("UTF-8", msg.Subject))
	writeHdr("Date", time.Now().UTC().Format(time.RFC1123Z))
	writeHdr("Message-ID", fmt.Sprintf("<%s@%s>", boundary, domainPart))
	writeHdr("MIME-Version", "1.0")
	writeHdr("Content-Type", fmt.Sprintf("multipart/alternative; boundary=%q", boundary))
	b.WriteString("\r\n")

	// Part 1: text/plain
	b.WriteString("--" + boundary + "\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
	writeBase64Wrapped(&b, []byte(msg.TextBody))

	// Part 2: text/html
	b.WriteString("--" + boundary + "\r\n")
	b.WriteString("Content-Type: text/html; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
	writeBase64Wrapped(&b, []byte(msg.HTMLBody))

	b.WriteString("--" + boundary + "--\r\n")
	return b.Bytes()
}

func writeBase64Wrapped(dst *bytes.Buffer, raw []byte) {
	enc := base64.StdEncoding.EncodeToString(raw)
	for i := 0; i < len(enc); i += 76 {
		end := i + 76
		if end > len(enc) {
			end = len(enc)
		}
		dst.WriteString(enc[i:end])
		dst.WriteString("\r\n")
	}
	dst.WriteString("\r\n")
}

func newBoundaryID() string {
	buf := make([]byte, 12)
	_, _ = rand.Read(buf)
	return fmt.Sprintf("mt_%x", buf)
}

func sanitizeHeaderValue(v string) string {
	v = strings.ReplaceAll(v, "\r", "")
	v = strings.ReplaceAll(v, "\n", " ")
	return strings.TrimSpace(v)
}

func parseEmailList(raw string) []string {
	raw = strings.ReplaceAll(raw, ";", ",")
	raw = strings.ReplaceAll(raw, "\n", ",")
	parts := strings.Split(raw, ",")
	seen := make(map[string]bool)
	var out []string
	for _, p := range parts {
		addr := strings.TrimSpace(p)
		if addr == "" || !strings.Contains(addr, "@") {
			continue
		}
		low := strings.ToLower(addr)
		if seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, addr)
	}
	return out
}
