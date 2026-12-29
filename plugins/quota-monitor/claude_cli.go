package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	claudeStatuslineSnapshotName = "mytoken-quota-snapshot.json"
	claudeStatuslineScriptName   = "mytoken-statusline-bridge.sh"
	claudeSnapshotMaxAge         = 24 * time.Hour
)

// resolveClaudeCLIBinary locates the official `claude` binary even when launched from a macOS
// GUI .app bundle whose minimal PATH omits ~/.local/bin or Homebrew directories.
func resolveClaudeCLIBinary(override string) (string, error) {
	if custom := strings.TrimSpace(override); custom != "" {
		if filepath.IsAbs(custom) {
			if st, err := os.Stat(custom); err == nil && !st.IsDir() {
				return custom, nil
			}
			return "", fmt.Errorf("未找到指定的 claude CLI 路径: %s", custom)
		}
		if p, err := exec.LookPath(custom); err == nil {
			return p, nil
		}
		if custom != "claude" {
			return "", fmt.Errorf("PATH 中未找到 claude CLI: %s", custom)
		}
	}

	if p, err := exec.LookPath("claude"); err == nil {
		return p, nil
	}

	home, _ := os.UserHomeDir()
	var candidates []string
	if home != "" {
		if runtime.GOOS == "windows" {
			candidates = append(candidates,
				filepath.Join(home, ".local", "bin", "claude.exe"),
				filepath.Join(home, ".local", "bin", "claude.cmd"),
			)
		} else {
			candidates = append(candidates,
				filepath.Join(home, ".local", "bin", "claude"),
				filepath.Join(home, ".claude", "local", "claude"),
				filepath.Join(home, "bin", "claude"),
			)
		}
	}
	if runtime.GOOS != "windows" {
		candidates = append(candidates,
			"/opt/homebrew/bin/claude",
			"/usr/local/bin/claude",
			"/usr/bin/claude",
		)
	}
	for _, cand := range candidates {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, nil
		}
	}
	return "", fmt.Errorf("未检测到本机 claude CLI（安装 Claude Code 并执行 claude auth login 后即可自动识别，或通过 statusLine 桥接同步额度）")
}

func resolveClaudeConfigDir(override string) string {
	if d := strings.TrimSpace(override); d != "" {
		return filepath.Clean(d)
	}
	if envDir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); envDir != "" {
		return filepath.Clean(envDir)
	}
	home, _ := os.UserHomeDir()
	if home == "" {
		return ".claude"
	}
	return filepath.Join(home, ".claude")
}

func buildClaudeCLIEnv(configDir string) []string {
	base := os.Environ()
	cleanDir := strings.TrimSpace(configDir)
	if cleanDir == "" {
		return base
	}
	cleanDir = filepath.Clean(cleanDir)
	out := make([]string, 0, len(base)+1)
	replaced := false
	for _, kv := range base {
		if strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			out = append(out, "CLAUDE_CONFIG_DIR="+cleanDir)
			replaced = true
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, "CLAUDE_CONFIG_DIR="+cleanDir)
	}
	return out
}

// runClaudeAuthStatusCLI runs official `claude auth status --json` in os.TempDir().
func runClaudeAuthStatusCLI(ctx context.Context, bin, configDir string) ([]byte, error) {
	resolved, err := resolveClaudeCLIBinary(bin)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, resolved, "auth", "status", "--json")
	cmd.Dir = os.TempDir()
	cmd.Env = buildClaudeCLIEnv(configDir)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	if len(bytes.TrimSpace(stdout.Bytes())) > 0 {
		// `claude auth status --json` may exit non-zero when loggedIn=false while still returning valid JSON.
		return stdout.Bytes(), nil
	}
	if runErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 160 {
			msg = msg[:160] + "…"
		}
		if msg != "" {
			return nil, fmt.Errorf("claude auth status 失败: %s", msg)
		}
		return nil, fmt.Errorf("claude auth status 失败: %w", runErr)
	}
	return stdout.Bytes(), nil
}

type claudeAuthStatusDoc struct {
	LoggedIn         bool   `json:"loggedIn"`
	AuthMethod       string `json:"authMethod"`
	APIProvider      string `json:"apiProvider"`
	SubscriptionType string `json:"subscriptionType"`
	Email            string `json:"email"`
	OrgName          string `json:"orgName"`
}

// claudeStatuslinePayload matches the official Claude Code statusLine stdin JSON schema.
type claudeStatuslinePayload struct {
	Model *struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
	} `json:"model,omitempty"`
	Cost *struct {
		TotalCostUSD float64 `json:"total_cost_usd"`
	} `json:"cost,omitempty"`
	ContextWindow *struct {
		UsedPercentage float64 `json:"used_percentage"`
	} `json:"context_window,omitempty"`
	RateLimits *struct {
		FiveHour *claudeStatuslineWindow `json:"five_hour,omitempty"`
		SevenDay *claudeStatuslineWindow `json:"seven_day,omitempty"`
	} `json:"rate_limits,omitempty"`
	// Optional wrapper metadata added by myToken's local statusLine bridge script
	UpdatedAtUnix int64 `json:"updated_at_unix,omitempty"`
}

type claudeStatuslineWindow struct {
	UsedPercentage *float64 `json:"used_percentage,omitempty"`
	Utilization    *float64 `json:"utilization,omitempty"` // tolerate alternate field name
	ResetsAt       any      `json:"resets_at,omitempty"`   // unix seconds or RFC3339 string
}

func formatClaudePlanBadge(subType string) string {
	switch strings.ToLower(strings.TrimSpace(subType)) {
	case "max", "claude_max", "max_5x", "max_20x":
		if strings.Contains(strings.ToLower(subType), "20x") {
			return "Claude Max · 20x"
		}
		if strings.Contains(strings.ToLower(subType), "5x") {
			return "Claude Max · 5x"
		}
		return "Claude Max"
	case "pro", "claude_pro":
		return "Claude Pro"
	case "team", "claude_team":
		return "Claude Team"
	case "enterprise", "claude_enterprise":
		return "Claude Enterprise"
	case "free":
		return "Claude Free"
	default:
		return ""
	}
}

func parseClaudeStatuslineWindows(raw []byte, now time.Time) (updates []windowProbeUpdate, sessionCostUSD float64, updatedAt time.Time, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, 0, time.Time{}, fmt.Errorf("empty statusLine payload")
	}
	var doc claudeStatuslinePayload
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, 0, time.Time{}, fmt.Errorf("解析 Claude statusLine JSON 失败: %w", err)
	}
	if doc.UpdatedAtUnix > 0 {
		updatedAt = time.Unix(doc.UpdatedAtUnix, 0).UTC()
	}
	if doc.Cost != nil && doc.Cost.TotalCostUSD > 0 {
		sessionCostUSD = doc.Cost.TotalCostUSD
	}
	if doc.RateLimits == nil {
		return nil, sessionCostUSD, updatedAt, nil
	}

	addWin := func(w *claudeStatuslineWindow, id, lblZh, lblEn string, durH float64) {
		if w == nil {
			return
		}
		var pct float64
		hasPct := false
		if w.UsedPercentage != nil && !math.IsNaN(*w.UsedPercentage) && !math.IsInf(*w.UsedPercentage, 0) {
			pct = clampFloat(math.Round(*w.UsedPercentage*10.0)/10.0, 0, 100)
			hasPct = true
		} else if w.Utilization != nil && !math.IsNaN(*w.Utilization) && !math.IsInf(*w.Utilization, 0) {
			pct = clampFloat(math.Round(normalizePercent(*w.Utilization)*10.0)/10.0, 0, 100)
			hasPct = true
		}
		resetAt := parseFlexibleTime(w.ResetsAt)
		if !hasPct {
			return
		}
		// Per official Claude Code docs, drop expired windows once resets_at has passed.
		if !resetAt.IsZero() && !resetAt.After(now) {
			return
		}
		updates = append(updates, windowProbeUpdate{
			BucketID:      id,
			LabelZh:       lblZh,
			LabelEn:       lblEn,
			GroupTag:      "claude",
			ModelPattern:  "claude*",
			DurationHours: durH,
			UsedPct:       pct,
			ResetAt:       resetAt,
			Untouched:     resetAt.IsZero() && pct == 0,
		})
	}

	addWin(doc.RateLimits.FiveHour, "5h_all", "5h 滚动窗口", "5h Window", 5)
	addWin(doc.RateLimits.SevenDay, "7d_all", "7 天周限窗口", "7-Day Weekly", 168)
	return updates, sessionCostUSD, updatedAt, nil
}

func readClaudeStatuslineSnapshotFile(configDir string, now time.Time) ([]windowProbeUpdate, time.Time, bool) {
	snapPath := filepath.Join(resolveClaudeConfigDir(configDir), claudeStatuslineSnapshotName)
	st, err := os.Stat(snapPath)
	if err != nil || st.IsDir() {
		return nil, time.Time{}, false
	}
	raw, err := os.ReadFile(snapPath)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil, time.Time{}, false
	}
	updates, _, ts, err := parseClaudeStatuslineWindows(raw, now)
	if err != nil {
		return nil, time.Time{}, false
	}
	if ts.IsZero() {
		ts = st.ModTime().UTC()
	}
	if now.Sub(ts) > claudeSnapshotMaxAge {
		return nil, ts, false
	}
	return updates, ts, len(updates) > 0
}

func (p *QuotaMonitorPlugin) probeClaudeCLIQuota(ctx context.Context, acct MonitoredAccount) (*probeResult, error) {
	p.mu.RLock()
	to := p.probeTimeout
	authFn := p.claudeAuthFn
	snapReadFn := p.claudeSnapReadFn
	p.mu.RUnlock()
	if to <= 0 {
		to = 12 * time.Second
	}
	if authFn == nil {
		authFn = runClaudeAuthStatusCLI
	}
	if snapReadFn == nil {
		snapReadFn = readClaudeStatuslineSnapshotFile
	}

	now := p.now()
	cliCtx, cancel := context.WithTimeout(ctx, to)
	defer cancel()

	// 1. Check local statusLine snapshot first (works even if claude binary isn't on PATH yet or offline).
	snapUpdates, _, hasSnap := snapReadFn(acct.CLIHomeDir, now)

	// 2. Run official `claude auth status --json` to detect login & subscription tier.
	authRaw, authErr := authFn(cliCtx, acct.CLIBinary, acct.CLIHomeDir)
	var badge string
	var authNote string
	if authErr == nil && len(bytes.TrimSpace(authRaw)) > 0 {
		var doc claudeAuthStatusDoc
		if json.Unmarshal(bytes.TrimSpace(authRaw), &doc) == nil {
			if !doc.LoggedIn {
				if !hasSnap {
					return nil, fmt.Errorf("本机 Claude Code 尚未登录，请在终端执行 claude auth login 后刷新")
				}
			} else {
				badge = formatClaudePlanBadge(doc.SubscriptionType)
				if strings.EqualFold(doc.AuthMethod, "api_key") || strings.EqualFold(doc.AuthMethod, "apiKey") {
					if !hasSnap {
						return nil, fmt.Errorf("当前 Claude Code 使用 API Key 认证，仅 Claude Pro / Max 订阅提供 5h/周限配额窗口")
					}
				}
			}
		}
	} else if !hasSnap {
		return nil, authErr
	}

	if hasSnap {
		return &probeResult{
			PlanBadge:     badge,
			WindowUpdates: snapUpdates,
			ProbeSource:   "claude_statusline",
		}, nil
	}

	// Logged in via Claude Pro/Max CLI, but no statusLine snapshot received yet.
	_ = authNote
	return &probeResult{
		PlanBadge:   badge,
		ProbeSource: "claude_cli",
	}, nil
}

// installClaudeStatuslineBridge safely installs a non-destructive official Claude Code
// `statusLine` command in <configDir>/settings.json that saves official `rate_limits` JSON
// into <configDir>/mytoken-quota-snapshot.json while chaining any existing user statusLine command.
func installClaudeStatuslineBridge(configDir string) (string, error) {
	dir := resolveClaudeConfigDir(configDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("创建 Claude 配置目录失败: %w", err)
	}

	settingsPath := filepath.Join(dir, "settings.json")
	scriptPath := filepath.Join(dir, claudeStatuslineScriptName)
	snapPath := filepath.Join(dir, claudeStatuslineSnapshotName)

	settings := map[string]any{}
	if raw, err := os.ReadFile(settingsPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &settings); err != nil {
			return "", fmt.Errorf("现有 %s 不是有效 JSON，已中止写入以防覆盖: %w", settingsPath, err)
		}
	}

	// Preserve any previously configured user statusLine command so we never clobber it.
	var prevCmd string
	if sl, ok := settings["statusLine"].(map[string]any); ok {
		if c, ok := sl["command"].(string); ok && strings.TrimSpace(c) != "" && !strings.Contains(c, claudeStatuslineScriptName) {
			prevCmd = strings.TrimSpace(c)
		}
	}

	bridgeCmd := fmt.Sprintf("bash %q", scriptPath)
	script := buildClaudeStatuslineScript(snapPath, prevCmd)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		return "", fmt.Errorf("写入桥接脚本失败: %w", err)
	}

	settings["statusLine"] = map[string]any{
		"type":    "command",
		"command": bridgeCmd,
	}
	encoded, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return "", err
	}
	encoded = append(encoded, '\n')
	tmpPath := settingsPath + ".mytoken.tmp"
	if err := os.WriteFile(tmpPath, encoded, 0o644); err != nil {
		return "", fmt.Errorf("写入 settings.json 临时文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, settingsPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("更新 %s 失败: %w", settingsPath, err)
	}
	return settingsPath, nil
}

func buildClaudeStatuslineScript(snapPath, prevCmd string) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("# Managed by myToken Quota Monitor (official Claude Code statusLine bridge)\n")
	b.WriteString("set -u\n")
	b.WriteString("INPUT=\"$(cat)\"\n")
	fmt.Fprintf(&b, "SNAP=%q\n", snapPath)
	b.WriteString("TMP=\"${SNAP}.tmp.$$\"\n")
	b.WriteString("if [ -n \"$INPUT\" ]; then\n")
	b.WriteString("  printf '%s' \"$INPUT\" > \"$TMP\" 2>/dev/null && mv -f \"$TMP\" \"$SNAP\" 2>/dev/null || rm -f \"$TMP\" 2>/dev/null\n")
	b.WriteString("fi\n")
	if prevCmd != "" {
		// Chain user's original statusLine command transparently.
		fmt.Fprintf(&b, "printf '%%s' \"$INPUT\" | %s\n", prevCmd)
	} else {
		// Print a compact, zero-dependency status summary when no previous command existed.
		b.WriteString("if command -v jq >/dev/null 2>&1; then\n")
		b.WriteString("  P5=$(printf '%s' \"$INPUT\" | jq -r '.rate_limits.five_hour.used_percentage // empty' 2>/dev/null)\n")
		b.WriteString("  P7=$(printf '%s' \"$INPUT\" | jq -r '.rate_limits.seven_day.used_percentage // empty' 2>/dev/null)\n")
		b.WriteString("  if [ -n \"$P5\" ] || [ -n \"$P7\" ]; then\n")
		b.WriteString("    printf 'Claude 5h:%s%% 7d:%s%%' \"${P5:-0}\" \"${P7:-0}\"\n")
		b.WriteString("  fi\n")
		b.WriteString("fi\n")
	}
	return b.String()
}
