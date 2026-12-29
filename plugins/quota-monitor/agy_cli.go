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
	"sort"
	"strings"
	"time"
)

const (
	agyCLICacheTTL       = 5 * time.Minute
	agyCLIForceMinGap    = 5 * time.Second
	agyCLIMaxOutputBytes = 2 << 20
)

// resolveAgyCLIBinary locates the official `agy` binary even when launched from a macOS
// GUI .app bundle whose minimal PATH omits ~/.local/bin or Homebrew directories.
func resolveAgyCLIBinary(override string) (string, error) {
	if custom := strings.TrimSpace(override); custom != "" {
		if filepath.IsAbs(custom) {
			if st, err := os.Stat(custom); err == nil && !st.IsDir() {
				return custom, nil
			}
			return "", fmt.Errorf("未找到指定的 agy CLI 路径: %s", custom)
		}
		if p, err := exec.LookPath(custom); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("PATH 中未找到 agy CLI: %s", custom)
	}

	if p, err := exec.LookPath("agy"); err == nil {
		return p, nil
	}
	if p, err := exec.LookPath("antigravity-cli"); err == nil {
		return p, nil
	}

	home, _ := os.UserHomeDir()
	var candidates []string
	if home != "" {
		if runtime.GOOS == "windows" {
			candidates = append(candidates,
				filepath.Join(home, ".local", "bin", "agy.exe"),
				filepath.Join(home, ".local", "bin", "agy.cmd"),
			)
		} else {
			candidates = append(candidates,
				filepath.Join(home, ".local", "bin", "agy"),
				filepath.Join(home, "bin", "agy"),
			)
		}
	}
	if runtime.GOOS != "windows" {
		candidates = append(candidates,
			"/opt/homebrew/bin/agy",
			"/usr/local/bin/agy",
			"/usr/bin/agy",
		)
	}
	for _, cand := range candidates {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, nil
		}
	}
	return "", fmt.Errorf("未找到本机 agy CLI（请确认已安装 Antigravity CLI 并完成登录，或在编辑表单中手动填写 agy 路径）")
}

// buildAgyCLIEnv constructs an isolated child environment with anti-recursion flags
// and optional multi-account HOME override.
func buildAgyCLIEnv(homeDir string) []string {
	base := os.Environ()
	cleanHome := strings.TrimSpace(homeDir)
	if cleanHome != "" {
		cleanHome = filepath.Clean(cleanHome)
	}
	out := make([]string, 0, len(base)+3)
	replacedHome := false
	for _, kv := range base {
		if strings.HasPrefix(kv, "USAGE_MONITOR_INTERNAL_CLI_QUOTA_PROBE=") ||
			strings.HasPrefix(kv, "MYTOKEN_INTERNAL_QUOTA_PROBE=") {
			continue
		}
		if cleanHome != "" && strings.HasPrefix(kv, "HOME=") {
			out = append(out, "HOME="+cleanHome)
			replacedHome = true
			continue
		}
		out = append(out, kv)
	}
	if cleanHome != "" && !replacedHome {
		out = append(out, "HOME="+cleanHome)
	}
	out = append(out,
		"USAGE_MONITOR_INTERNAL_CLI_QUOTA_PROBE=1",
		"MYTOKEN_INTERNAL_QUOTA_PROBE=1",
	)
	return out
}

// runAgyUsageCLI executes the official zero-token `agy -p "/usage" --output-format json` command
// inside os.TempDir() so it never scans user workspaces or creates conversations.
func runAgyUsageCLI(ctx context.Context, bin, homeDir string) ([]byte, error) {
	resolved, err := resolveAgyCLIBinary(bin)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, resolved, "-p", "/usage", "--output-format", "json")
	cmd.Dir = os.TempDir()
	cmd.Env = buildAgyCLIEnv(homeDir)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = strings.TrimSpace(stdout.String())
		}
		if len(errMsg) > 180 {
			errMsg = errMsg[:180] + "…"
		}
		if errMsg != "" {
			return nil, fmt.Errorf("agy /usage 执行失败: %s", errMsg)
		}
		return nil, fmt.Errorf("agy /usage 执行失败: %w", err)
	}
	out := stdout.Bytes()
	if len(out) > agyCLIMaxOutputBytes {
		out = out[:agyCLIMaxOutputBytes]
	}
	return out, nil
}

func (p *QuotaMonitorPlugin) probeAgyCLIQuota(ctx context.Context, acct MonitoredAccount) (*probeResult, error) {
	p.mu.RLock()
	to := p.probeTimeout
	execFn := p.agyExecFn
	p.mu.RUnlock()
	if to <= 0 {
		to = 12 * time.Second
	}
	if execFn == nil {
		execFn = runAgyUsageCLI
	}

	cliCtx, cancel := context.WithTimeout(ctx, to)
	defer cancel()

	raw, err := execFn(cliCtx, acct.CLIBinary, acct.CLIHomeDir)
	if err != nil {
		return nil, err
	}
	updates, err := parseAgyUsageQuotaJSON(raw, p.now())
	if err != nil {
		return nil, err
	}
	return &probeResult{
		WindowUpdates:  updates,
		ReplaceWindows: true,
		ProbeSource:    "agy_cli",
	}, nil
}

type agyPoolIdentity struct {
	Key          string
	Order        int
	LabelZh      string
	LabelEn      string
	GroupTag     string
	ModelPattern string
}

func classifyAgyPoolIdentity(groupName, groupDesc, bucketID, bucketName string) agyPoolIdentity {
	primary := strings.ToLower(strings.TrimSpace(bucketID + " " + bucketName + " " + groupName))
	gName := strings.TrimSpace(groupName)
	gNameLow := strings.ToLower(gName)
	gDescLow := strings.ToLower(strings.TrimSpace(groupDesc))

	// 1. Explicit Carbon sub-pool (Google AI Pro independent pool)
	if strings.Contains(primary, "carbon") ||
		(strings.Contains(gDescLow, "carbon") && !strings.Contains(gDescLow, "flash") && gNameLow != "gemini models") {
		return agyPoolIdentity{
			Key:          "carbon",
			Order:        2,
			LabelZh:      "Gemini 4 Carbon",
			LabelEn:      "Gemini 4 Carbon",
			GroupTag:     "carbon",
			ModelPattern: "*carbon*",
		}
	}

	// 2. Explicit Argon sub-pool (Google AI Pro independent pool)
	if strings.Contains(primary, "argon") ||
		(strings.Contains(gDescLow, "argon") && !strings.Contains(gDescLow, "flash") && gNameLow != "gemini models") {
		return agyPoolIdentity{
			Key:          "argon",
			Order:        1,
			LabelZh:      "Gemini 4 Argon",
			LabelEn:      "Gemini 4 Argon",
			GroupTag:     "argon",
			ModelPattern: "*argon*",
		}
	}

	// 3. Third-party Claude & GPT pool (checked BEFORE Gemini so "separate from Gemini" doesn't misclassify)
	isThirdParty := func(s string) bool {
		for _, tok := range []string{"claude", "gpt", "3p", "anthropic", "openai", "codex", "partner", "third-party", "third party"} {
			if strings.Contains(s, tok) {
				return true
			}
		}
		return false
	}
	if isThirdParty(primary) || (!strings.Contains(primary, "gemini") && isThirdParty(gDescLow)) {
		return agyPoolIdentity{
			Key:          "claude_gpt",
			Order:        3,
			LabelZh:      "Claude & GPT",
			LabelEn:      "Claude & GPT",
			GroupTag:     "claude_gpt",
			ModelPattern: "claude*,gpt*,o1*,o3*,o4*,codex*",
		}
	}

	// 4. Standard Gemini pool
	if strings.Contains(primary, "gemini") || strings.Contains(gDescLow, "gemini") {
		return agyPoolIdentity{
			Key:          "gemini",
			Order:        0,
			LabelZh:      "Gemini",
			LabelEn:      "Gemini",
			GroupTag:     "gemini",
			ModelPattern: "gemini*,*neon*,*hydrogen*",
		}
	}

	clean := nonEmpty(gName, bucketID, "Other")
	slug := strings.ToLower(strings.NewReplacer(" ", "_", "-", "_", "/", "_").Replace(clean))
	return agyPoolIdentity{
		Key:          slug,
		Order:        9,
		LabelZh:      clean,
		LabelEn:      clean,
		GroupTag:     slug,
		ModelPattern: "*",
	}
}

func classifyAgyBucketWindow(rawWindow, bucketID, bucketName string, resetAt, now time.Time) (winKey string, durHours float64) {
	w := strings.ToLower(strings.TrimSpace(rawWindow))
	idAndName := strings.ToLower(strings.TrimSpace(bucketID + " " + bucketName))

	if w == "5h" || strings.Contains(w, "5h") || strings.Contains(w, "five") ||
		strings.Contains(idAndName, "5h") || strings.Contains(idAndName, "five hour") || strings.Contains(idAndName, "five-hour") {
		return "5h", 5
	}
	if w == "weekly" || w == "7d" || strings.Contains(w, "week") || strings.Contains(idAndName, "week") || strings.Contains(idAndName, "7d") {
		return "7d", 168
	}
	if !resetAt.IsZero() && resetAt.After(now) && resetAt.Sub(now) <= 6*time.Hour {
		return "5h", 5
	}
	return "7d", 168
}

// parseAgyUsageQuotaJSON parses official `agy -p "/usage" --output-format json` stdout
// (as well as RetrieveUserQuotaSummary-shaped camelCase/snake_case payloads) into
// normalized WindowProbeUpdate buckets with Proto3 zero-value exhaustion support.
func parseAgyUsageQuotaJSON(raw []byte, now time.Time) ([]windowProbeUpdate, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil, fmt.Errorf("agy /usage 返回空内容")
	}

	var root map[string]any
	if err := json.Unmarshal([]byte(text), &root); err != nil {
		// Fallback: scan lines from the bottom in case CLI printed warnings before JSON.
		lines := strings.Split(text, "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			line := strings.TrimSpace(lines[i])
			if strings.HasPrefix(line, "{") && strings.HasSuffix(line, "}") {
				var cand map[string]any
				if json.Unmarshal([]byte(line), &cand) == nil && cand != nil {
					root = cand
					break
				}
			}
		}
		if root == nil {
			return nil, fmt.Errorf("解析 agy /usage JSON 失败: %w", err)
		}
	}

	if st := strings.TrimSpace(asString(root["status"])); st != "" && !strings.EqualFold(st, "SUCCESS") {
		errMsg := strings.TrimSpace(asString(root["error"]))
		if errMsg == "" {
			errMsg = strings.TrimSpace(asString(root["response"]))
		}
		if errMsg == "" {
			errMsg = st
		}
		return nil, fmt.Errorf("agy /usage 返回失败状态: %s", errMsg)
	}

	// Unwrap command.data -> data -> root
	dataObj := root
	if cmd, ok := root["command"].(map[string]any); ok {
		if d, ok := cmd["data"].(map[string]any); ok {
			dataObj = d
		}
	} else if d, ok := root["data"].(map[string]any); ok {
		dataObj = d
	}

	var rawGroups []map[string]any
	if gs, ok := dataObj["groups"].([]any); ok {
		for _, g := range gs {
			if gm, ok := g.(map[string]any); ok {
				rawGroups = append(rawGroups, gm)
			}
		}
	} else if bs, ok := dataObj["buckets"].([]any); ok && len(bs) > 0 {
		rawGroups = append(rawGroups, map[string]any{
			"name":    "",
			"buckets": bs,
		})
	}
	if len(rawGroups) == 0 {
		return nil, fmt.Errorf("agy /usage 响应中未找到有效配额分组（请确认 agy CLI 已登录有效账号）")
	}

	type orderedUpdate struct {
		poolOrder int
		winOrder  int
		upd       windowProbeUpdate
	}
	seen := make(map[string]int)
	var list []orderedUpdate

	for _, grp := range rawGroups {
		gName := firstNonEmpty(asString(grp["displayName"]), asString(grp["name"]))
		gDesc := asString(grp["description"])
		rawBuckets, _ := grp["buckets"].([]any)
		for _, rb := range rawBuckets {
			bm, ok := rb.(map[string]any)
			if !ok {
				continue
			}
			bID := firstNonEmpty(asString(bm["bucketId"]), asString(bm["id"]))
			bName := firstNonEmpty(asString(bm["displayName"]), asString(bm["name"]))
			bWindow := asString(bm["window"])
			bDesc := asString(bm["description"])

			resetRaw := bm["resetTime"]
			if resetRaw == nil {
				resetRaw = bm["reset_time"]
			}
			resetAt := parseFlexibleTime(resetRaw)

			disabled, _ := bm["disabled"].(bool)
			remFracRaw, hasRem := bm["remainingFraction"]
			if !hasRem || remFracRaw == nil {
				remFracRaw, hasRem = bm["remaining_fraction"]
			}

			var remFrac float64
			validFrac := false
			if disabled {
				remFrac = 0
				validFrac = true
			} else if hasRem && remFracRaw != nil {
				if f, ok := strictFloat(remFracRaw); ok {
					remFrac = clampFloat(f, 0, 1)
					validFrac = true
				}
			} else if !resetAt.IsZero() && resetAt.After(now) {
				// Proto3 omits 0.0 default float values when a bucket is completely exhausted.
				remFrac = 0
				validFrac = true
			}
			if !validFrac {
				continue
			}

			usedPct := math.Round((1.0-remFrac)*1000.0) / 10.0 // 0.1% precision
			usedPct = clampFloat(usedPct, 0, 100)
			untouched := resetAt.IsZero() && usedPct == 0

			ident := classifyAgyPoolIdentity(gName, gDesc, bID, bName)
			winKey, durHours := classifyAgyBucketWindow(bWindow, bID, bName, resetAt, now)
			canonicalID := winKey + "_" + ident.Key

			// Disambiguate if two unnamed buckets in the same pool both fell into the same window.
			if prevIdx, exists := seen[canonicalID]; exists {
				prev := list[prevIdx]
				if winKey == "5h" {
					// Earlier reset belongs to 5h, later reset belongs to weekly (7d).
					if !resetAt.IsZero() && !prev.upd.ResetAt.IsZero() && resetAt.Before(prev.upd.ResetAt) {
						// Demote previous to weekly, take 5h.
						prev.winOrder = 1
						prev.upd.BucketID = "7d_" + ident.Key
						prev.upd.DurationHours = 168
						prev.upd.LabelZh = "周限 (" + ident.LabelZh + ")"
						prev.upd.LabelEn = "Weekly (" + ident.LabelEn + ")"
						list[prevIdx] = prev
						seen[prev.upd.BucketID] = prevIdx
					} else {
						winKey = "7d"
						durHours = 168
						canonicalID = "7d_" + ident.Key
					}
				}
			}

			winOrder := 0
			lblZh := "5h (" + ident.LabelZh + ")"
			lblEn := "5h (" + ident.LabelEn + ")"
			if winKey == "7d" {
				winOrder = 1
				lblZh = "周限 (" + ident.LabelZh + ")"
				lblEn = "Weekly (" + ident.LabelEn + ")"
			}

			upd := windowProbeUpdate{
				BucketID:      canonicalID,
				LabelZh:       lblZh,
				LabelEn:       lblEn,
				GroupTag:      ident.GroupTag,
				ModelPattern:  ident.ModelPattern,
				DurationHours: durHours,
				UsedPct:       usedPct,
				ResetAt:       resetAt,
				Untouched:     untouched,
				Description:   nonEmpty(bDesc, gDesc),
			}
			if idx, exists := seen[canonicalID]; exists {
				list[idx] = orderedUpdate{poolOrder: ident.Order, winOrder: winOrder, upd: upd}
			} else {
				seen[canonicalID] = len(list)
				list = append(list, orderedUpdate{poolOrder: ident.Order, winOrder: winOrder, upd: upd})
			}
		}
	}

	if len(list) == 0 {
		return nil, fmt.Errorf("agy /usage 未解析出任何可用配额桶")
	}

	sort.SliceStable(list, func(i, j int) bool {
		if list[i].poolOrder != list[j].poolOrder {
			return list[i].poolOrder < list[j].poolOrder
		}
		if list[i].winOrder != list[j].winOrder {
			return list[i].winOrder < list[j].winOrder
		}
		return list[i].upd.BucketID < list[j].upd.BucketID
	})

	out := make([]windowProbeUpdate, len(list))
	for i := range list {
		out[i] = list[i].upd
	}
	return out, nil
}

// windowPacePct returns elapsed cycle time percentage (0..100) for rendering a Pace Marker
// on rolling 5h/weekly quota bars, or -1 if the window hasn't started ticking yet.
func windowPacePct(w WindowBucket, now time.Time) float64 {
	if w.Untouched || w.DurationHours <= 0 || w.ResetAt.IsZero() || !w.ResetAt.After(now) {
		return -1
	}
	totalSec := w.DurationHours * 3600.0
	remSec := w.ResetAt.Sub(now).Seconds()
	if remSec >= totalSec {
		return 0
	}
	elapsed := (1.0 - remSec/totalSec) * 100.0
	return clampFloat(math.Round(elapsed*10.0)/10.0, 0, 100)
}

func strictFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
