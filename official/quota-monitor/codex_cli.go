package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const codexCLIMaxLineBytes = 4 << 20

// resolveCodexCLIBinary locates the official `codex` binary even when launched from a macOS
// GUI .app bundle whose minimal PATH omits ~/.local/bin or Homebrew directories.
func resolveCodexCLIBinary(override string) (string, error) {
	if custom := strings.TrimSpace(override); custom != "" {
		if filepath.IsAbs(custom) {
			if st, err := os.Stat(custom); err == nil && !st.IsDir() {
				return custom, nil
			}
			return "", fmt.Errorf("未找到指定的 codex CLI 路径: %s", custom)
		}
		if p, err := exec.LookPath(custom); err == nil {
			return p, nil
		}
		if custom != "codex" {
			return "", fmt.Errorf("PATH 中未找到 codex CLI: %s", custom)
		}
	}

	if p, err := exec.LookPath("codex"); err == nil {
		return p, nil
	}

	home, _ := os.UserHomeDir()
	var candidates []string
	if home != "" {
		if runtime.GOOS == "windows" {
			candidates = append(candidates,
				filepath.Join(home, ".local", "bin", "codex.exe"),
				filepath.Join(home, ".local", "bin", "codex.cmd"),
			)
		} else {
			candidates = append(candidates,
				filepath.Join(home, ".local", "bin", "codex"),
				filepath.Join(home, "bin", "codex"),
			)
		}
	}
	if runtime.GOOS != "windows" {
		candidates = append(candidates,
			"/opt/homebrew/bin/codex",
			"/usr/local/bin/codex",
			"/usr/bin/codex",
		)
	}
	for _, cand := range candidates {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, nil
		}
	}
	return "", fmt.Errorf("未找到本机 codex CLI（请先安装 OpenAI Codex CLI，或在编辑表单中手动填写 codex 路径）")
}

func buildCodexCLIEnv(codexHome string) []string {
	base := os.Environ()
	cleanHome := strings.TrimSpace(codexHome)
	if cleanHome == "" {
		return base
	}
	cleanHome = filepath.Clean(cleanHome)
	out := make([]string, 0, len(base)+1)
	replaced := false
	for _, kv := range base {
		if strings.HasPrefix(kv, "CODEX_HOME=") {
			out = append(out, "CODEX_HOME="+cleanHome)
			replaced = true
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, "CODEX_HOME="+cleanHome)
	}
	return out
}

type codexRPCEnvelope struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func parseRPCIntID(raw json.RawMessage) int {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return 0
	}
	n, err := strconv.Atoi(strings.Trim(s, `"`))
	if err != nil {
		return 0
	}
	return n
}

// runCodexAppServerRPC runs a short-lived `codex app-server --listen stdio://` subprocess in
// os.TempDir(), queries `account/read` and `account/rateLimits/read`, and exits cleanly.
func runCodexAppServerRPC(ctx context.Context, bin, codexHome string) (acctRaw json.RawMessage, limitsRaw json.RawMessage, rpcErr string, err error) {
	resolved, err := resolveCodexCLIBinary(bin)
	if err != nil {
		return nil, nil, "", err
	}

	cmd := exec.CommandContext(ctx, resolved, "app-server", "--listen", "stdio://")
	cmd.Dir = os.TempDir()
	cmd.Env = buildCodexCLIEnv(codexHome)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, "", fmt.Errorf("codex app-server stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, "", fmt.Errorf("codex app-server stdout: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, nil, "", fmt.Errorf("启动 codex app-server 失败: %w", err)
	}
	defer func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(1500 * time.Millisecond):
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			<-done
		}
	}()

	reqs := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"mytoken-quota-monitor","version":"1.2.0"}}}`,
		`{"jsonrpc":"2.0","method":"initialized","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"account/read","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"account/rateLimits/read","params":{"excludeResetCreditDetails":true}}`,
	}
	for _, line := range reqs {
		if _, wErr := stdin.Write([]byte(line + "\n")); wErr != nil {
			return nil, nil, "", fmt.Errorf("发送 codex app-server 请求失败: %w", wErr)
		}
	}

	type readResult struct {
		acct   json.RawMessage
		limits json.RawMessage
		rpcErr string
		err    error
	}
	resCh := make(chan readResult, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), codexCLIMaxLineBytes)
		var r readResult
		got2, got3 := false, false
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var env codexRPCEnvelope
			if json.Unmarshal([]byte(line), &env) != nil {
				continue
			}
			switch parseRPCIntID(env.ID) {
			case 2:
				got2 = true
				if env.Error == nil {
					r.acct = append(json.RawMessage(nil), env.Result...)
				}
			case 3:
				got3 = true
				if env.Error != nil {
					r.rpcErr = strings.TrimSpace(env.Error.Message)
				} else {
					r.limits = append(json.RawMessage(nil), env.Result...)
				}
			}
			if got2 && got3 {
				break
			}
		}
		if scErr := sc.Err(); scErr != nil && !got3 {
			r.err = scErr
		}
		resCh <- r
	}()

	select {
	case r := <-resCh:
		if r.err != nil {
			return nil, nil, "", fmt.Errorf("读取 codex app-server 响应失败: %w", r.err)
		}
		return r.acct, r.limits, r.rpcErr, nil
	case <-ctx.Done():
		return nil, nil, "", fmt.Errorf("codex app-server 查询超时（请确认本机 codex CLI 正常可用）")
	}
}

func (p *QuotaMonitorPlugin) probeCodexCLIQuota(ctx context.Context, acct MonitoredAccount) (*probeResult, error) {
	p.mu.RLock()
	to := p.probeTimeout
	execFn := p.codexExecFn
	p.mu.RUnlock()
	if to <= 0 {
		to = 12 * time.Second
	}
	if execFn == nil {
		execFn = runCodexAppServerRPC
	}

	cliCtx, cancel := context.WithTimeout(ctx, to)
	defer cancel()

	acctRaw, limitsRaw, rpcErr, err := execFn(cliCtx, acct.CLIBinary, acct.CLIHomeDir)
	if err != nil {
		return nil, err
	}
	return parseCodexAppServerQuota(acctRaw, limitsRaw, rpcErr, p.now())
}

type codexAccountReadResp struct {
	Account *struct {
		Type     string `json:"type"`
		Email    string `json:"email"`
		PlanType string `json:"planType"`
	} `json:"account"`
}

type codexRateLimitWindow struct {
	UsedPercent        float64 `json:"usedPercent"`
	WindowDurationMins *int64  `json:"windowDurationMins"`
	ResetsAt           *int64  `json:"resetsAt"`
}

type codexCreditsSnapshot struct {
	HasCredits bool   `json:"hasCredits"`
	Unlimited  bool   `json:"unlimited"`
	Balance    string `json:"balance"`
}

type codexRateLimitSnapshot struct {
	LimitID         string                `json:"limitId"`
	LimitName       string                `json:"limitName"`
	NormalModelSlug string                `json:"normalModelSlug"`
	PlanType        string                `json:"planType"`
	Primary         *codexRateLimitWindow `json:"primary"`
	Secondary       *codexRateLimitWindow `json:"secondary"`
	Credits         *codexCreditsSnapshot `json:"credits"`
}

type codexRateLimitsResp struct {
	RateLimits          *codexRateLimitSnapshot           `json:"rateLimits"`
	RateLimitsByLimitID map[string]codexRateLimitSnapshot `json:"rateLimitsByLimitId"`
}

func formatCodexPlanBadge(planType string) string {
	switch strings.ToLower(strings.TrimSpace(planType)) {
	case "pro":
		return "ChatGPT Pro"
	case "prolite":
		return "ChatGPT Pro Lite"
	case "plus":
		return "ChatGPT Plus"
	case "go":
		return "ChatGPT Go"
	case "team":
		return "ChatGPT Team"
	case "business", "self_serve_business_prolite", "self_serve_business_usage_based":
		return "ChatGPT Business"
	case "enterprise", "ent26", "enterprise_cbp_automation", "enterprise_cbp_usage_based":
		return "ChatGPT Enterprise"
	case "edu", "edu_plus", "edu_pro":
		return "ChatGPT Edu"
	case "free":
		return "ChatGPT Free"
	default:
		return ""
	}
}

func parseCodexAppServerQuota(acctRaw, limitsRaw json.RawMessage, rpcErr string, now time.Time) (*probeResult, error) {
	var acctDoc codexAccountReadResp
	if len(acctRaw) > 0 {
		_ = json.Unmarshal(acctRaw, &acctDoc)
	}

	if rpcErr != "" {
		low := strings.ToLower(rpcErr)
		if acctDoc.Account != nil && strings.EqualFold(acctDoc.Account.Type, "apiKey") {
			return nil, fmt.Errorf("当前 Codex CLI 使用 API Key 登录，仅 ChatGPT Plus/Pro/Team 订阅账号支持 5h/周限配额查询")
		}
		if strings.Contains(low, "authentication required") || strings.Contains(low, "not logged in") || strings.Contains(low, "unauthorized") {
			return nil, fmt.Errorf("本机 Codex CLI 尚未登录 ChatGPT 账号，请在终端执行 codex login 后刷新")
		}
		return nil, fmt.Errorf("Codex CLI 额度查询失败: %s", rpcErr)
	}

	if len(limitsRaw) == 0 {
		if acctDoc.Account == nil {
			return nil, fmt.Errorf("本机 Codex CLI 尚未登录 ChatGPT 账号，请在终端执行 codex login 后刷新")
		}
		return nil, fmt.Errorf("Codex CLI 未返回配额数据")
	}

	var limDoc codexRateLimitsResp
	if err := json.Unmarshal(limitsRaw, &limDoc); err != nil {
		return nil, fmt.Errorf("解析 Codex app-server 配额响应失败: %w", err)
	}

	var snapshots []codexRateLimitSnapshot
	if len(limDoc.RateLimitsByLimitID) > 0 {
		keys := make([]string, 0, len(limDoc.RateLimitsByLimitID))
		for k := range limDoc.RateLimitsByLimitID {
			keys = append(keys, k)
		}
		sort.SliceStable(keys, func(i, j int) bool {
			li, lj := strings.ToLower(keys[i]), strings.ToLower(keys[j])
			if li == "codex" && lj != "codex" {
				return true
			}
			if lj == "codex" && li != "codex" {
				return false
			}
			return li < lj
		})
		for _, k := range keys {
			s := limDoc.RateLimitsByLimitID[k]
			if s.LimitID == "" {
				s.LimitID = k
			}
			snapshots = append(snapshots, s)
		}
	} else if limDoc.RateLimits != nil {
		snapshots = append(snapshots, *limDoc.RateLimits)
	}

	var badge string
	if acctDoc.Account != nil && acctDoc.Account.PlanType != "" {
		badge = formatCodexPlanBadge(acctDoc.Account.PlanType)
	}

	var updates []windowProbeUpdate
	var balance *BalanceDetail

	multiBucket := len(snapshots) > 1
	for idx, snap := range snapshots {
		if badge == "" && snap.PlanType != "" {
			badge = formatCodexPlanBadge(snap.PlanType)
		}
		if balance == nil && snap.Credits != nil && (snap.Credits.HasCredits || snap.Credits.Unlimited || parseFloatLoose(snap.Credits.Balance) > 0) {
			avail := parseFloatLoose(snap.Credits.Balance)
			balance = &BalanceDetail{
				Available: avail,
				Currency:  "USD",
				Unlimited: snap.Credits.Unlimited,
			}
			if snap.Credits.Unlimited {
				balance.RawSummary = "扩展 Credits 不限额"
			} else {
				balance.RawSummary = fmt.Sprintf("扩展 Credits $%.2f", avail)
			}
		}

		isDefault := idx == 0 && (snap.LimitID == "" || strings.EqualFold(snap.LimitID, "codex") || !multiBucket)
		groupSlug := "codex"
		groupLabel := "Codex"
		modelPat := "gpt*,o1*,o3*,o4*,codex*"
		if !isDefault {
			rawID := nonEmpty(snap.LimitID, snap.LimitName, fmt.Sprintf("pool_%d", idx))
			groupSlug = strings.ToLower(strings.NewReplacer(" ", "_", "-", "_", "/", "_").Replace(rawID))
			groupLabel = nonEmpty(snap.LimitName, snap.LimitID, "Codex")
			if snap.NormalModelSlug != "" {
				modelPat = "*" + strings.ToLower(strings.TrimSpace(snap.NormalModelSlug)) + "*"
			}
		}

		addWin := func(win *codexRateLimitWindow, isSecondary bool) {
			if win == nil {
				return
			}
			durHours := 5.0
			if isSecondary {
				durHours = 168.0
			}
			if win.WindowDurationMins != nil && *win.WindowDurationMins > 0 {
				durHours = float64(*win.WindowDurationMins) / 60.0
			}
			var resetAt time.Time
			if win.ResetsAt != nil && *win.ResetsAt > 0 {
				resetAt = time.Unix(*win.ResetsAt, 0).UTC()
			}
			usedPct := clampFloat(math.Round(win.UsedPercent*10.0)/10.0, 0, 100)
			untouched := resetAt.IsZero() && usedPct == 0

			var bucketID, lblZh, lblEn string
			if isDefault {
				if !isSecondary {
					bucketID = "5h_primary"
					lblZh = formatCodexWinLabel(durHours, groupLabel, true, false)
					lblEn = formatCodexWinLabel(durHours, groupLabel, false, false)
				} else {
					bucketID = "7d_secondary"
					lblZh = formatCodexWinLabel(durHours, groupLabel, true, true)
					lblEn = formatCodexWinLabel(durHours, groupLabel, false, true)
				}
			} else {
				if !isSecondary {
					bucketID = "5h_" + groupSlug
					lblZh = formatCodexWinLabel(durHours, groupLabel, true, false)
					lblEn = formatCodexWinLabel(durHours, groupLabel, false, false)
				} else {
					bucketID = "7d_" + groupSlug
					lblZh = formatCodexWinLabel(durHours, groupLabel, true, true)
					lblEn = formatCodexWinLabel(durHours, groupLabel, false, true)
				}
			}

			updates = append(updates, windowProbeUpdate{
				BucketID:      bucketID,
				LabelZh:       lblZh,
				LabelEn:       lblEn,
				GroupTag:      groupSlug,
				ModelPattern:  modelPat,
				DurationHours: durHours,
				UsedPct:       usedPct,
				ResetAt:       resetAt,
				Untouched:     untouched,
			})
		}

		addWin(snap.Primary, false)
		addWin(snap.Secondary, true)
	}

	if len(updates) == 0 && balance == nil {
		return nil, fmt.Errorf("Codex CLI 未返回任何有效配额窗口（请确认账号已开通 ChatGPT Plus/Pro/Team 订阅）")
	}

	return &probeResult{
		PlanBadge:      badge,
		Balance:        balance,
		WindowUpdates:  updates,
		ReplaceWindows: len(updates) > 0,
		ProbeSource:    "codex_cli",
	}, nil
}

func formatCodexWinLabel(durHours float64, poolLabel string, zh, isSecondary bool) string {
	var spanZh, spanEn string
	switch {
	case durHours >= 160:
		spanZh, spanEn = "周限", "Weekly"
	case durHours >= 24:
		days := int(math.Round(durHours / 24.0))
		spanZh = fmt.Sprintf("%d天", days)
		spanEn = fmt.Sprintf("%dd", days)
	default:
		hrs := int(math.Round(durHours))
		if hrs <= 0 {
			if isSecondary {
				spanZh, spanEn = "周限", "Weekly"
			} else {
				spanZh, spanEn = "5h", "5h"
			}
		} else {
			spanZh = fmt.Sprintf("%dh", hrs)
			spanEn = fmt.Sprintf("%dh", hrs)
		}
	}
	if zh {
		return fmt.Sprintf("%s (%s)", spanZh, poolLabel)
	}
	return fmt.Sprintf("%s (%s)", spanEn, poolLabel)
}
