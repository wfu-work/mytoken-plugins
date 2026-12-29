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

const quotaProbeTimeout = 6 * time.Second

// AgyQuotaBucket stores one normalized official quota pool window returned by
// `agy -p "/usage" --output-format json`.
type AgyQuotaBucket struct {
	ID            string    `json:"id"`
	PoolLabel     string    `json:"pool_label"`
	Window        string    `json:"window"` // "5h" | "weekly"
	DurationHours float64   `json:"duration_hours"`
	UsedPct       float64   `json:"used_pct"`
	RemainingPct  float64   `json:"remaining_pct"`
	ResetAt       time.Time `json:"reset_at,omitempty"`
	Untouched     bool      `json:"untouched,omitempty"`
}

// resolveAgyBinPath locates the `agy` binary even when launched from a macOS GUI .app
// bundle whose minimal PATH omits ~/.local/bin or Homebrew paths.
func resolveAgyBinPath(bin string) (string, error) {
	b := strings.TrimSpace(bin)
	if b == "" {
		b = defaultAgyBin
	}
	if p, err := exec.LookPath(b); err == nil {
		return p, nil
	}
	// Only probe well-known user/Homebrew install locations for standard `agy` defaults.
	if b != defaultAgyBin && b != "antigravity-cli" {
		return "", fmt.Errorf("executable %q not found in PATH", b)
	}
	home, _ := os.UserHomeDir()
	var cands []string
	if home != "" {
		if runtime.GOOS == "windows" {
			cands = append(cands, filepath.Join(home, ".local", "bin", "agy.exe"))
		} else {
			cands = append(cands, filepath.Join(home, ".local", "bin", "agy"), filepath.Join(home, "bin", "agy"))
		}
	}
	if runtime.GOOS != "windows" {
		cands = append(cands, "/opt/homebrew/bin/agy", "/usr/local/bin/agy", "/usr/bin/agy")
	}
	for _, c := range cands {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("executable %q not found in PATH", b)
}

// probeAgyUsageBestEffort runs the official zero-token `agy -p "/usage" --output-format json`
// command in sandboxDir. Failures are non-fatal so older CLIs or stub test binaries still pass Probe.
func probeAgyUsageBestEffort(ctx context.Context, resolvedBin, sandboxDir, homeDir string, now time.Time) []AgyQuotaBucket {
	qCtx, cancel := context.WithTimeout(ctx, quotaProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(qCtx, resolvedBin, "-p", "/usage", "--output-format", "json")
	cmd.Dir = sandboxDir
	env := buildChildEnv(homeDir)
	env = append(env, "USAGE_MONITOR_INTERNAL_CLI_QUOTA_PROBE=1", "MYTOKEN_INTERNAL_QUOTA_PROBE=1")
	cmd.Env = env

	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil
	}
	return parseAgyUsageBuckets(stdout.Bytes(), now)
}

func parseAgyUsageBuckets(raw []byte, now time.Time) []AgyQuotaBucket {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(text), &root); err != nil {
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
	}
	if root == nil {
		return nil
	}
	if st := strings.TrimSpace(anyString(root["status"])); st != "" && !strings.EqualFold(st, "SUCCESS") {
		return nil
	}

	dataObj := root
	if cmd, ok := root["command"].(map[string]any); ok {
		if d, ok := cmd["data"].(map[string]any); ok {
			dataObj = d
		}
	} else if d, ok := root["data"].(map[string]any); ok {
		dataObj = d
	}

	rawGroups, _ := dataObj["groups"].([]any)
	if len(rawGroups) == 0 {
		return nil
	}

	type orderedBucket struct {
		poolOrder int
		winOrder  int
		b         AgyQuotaBucket
	}
	var list []orderedBucket

	for _, rg := range rawGroups {
		gm, ok := rg.(map[string]any)
		if !ok {
			continue
		}
		gName := nonEmpty(anyString(gm["displayName"]), anyString(gm["name"]))
		gDesc := anyString(gm["description"])
		rawBuckets, _ := gm["buckets"].([]any)
		for _, rb := range rawBuckets {
			bm, ok := rb.(map[string]any)
			if !ok {
				continue
			}
			bID := nonEmpty(anyString(bm["bucketId"]), anyString(bm["id"]))
			bName := nonEmpty(anyString(bm["displayName"]), anyString(bm["name"]))
			bWin := strings.ToLower(strings.TrimSpace(anyString(bm["window"])))

			resetStr := nonEmpty(anyString(bm["resetTime"]), anyString(bm["reset_time"]))
			var resetAt time.Time
			if resetStr != "" {
				if t, err := time.Parse(time.RFC3339, resetStr); err == nil {
					resetAt = t.UTC()
				}
			}

			disabled, _ := bm["disabled"].(bool)
			rawFrac, hasFrac := bm["remainingFraction"]
			if !hasFrac || rawFrac == nil {
				rawFrac, hasFrac = bm["remaining_fraction"]
			}
			var remFrac float64
			valid := false
			if disabled {
				remFrac = 0
				valid = true
			} else if hasFrac && rawFrac != nil {
				if f, ok := rawFrac.(float64); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
					remFrac = math.Max(0, math.Min(1, f))
					valid = true
				}
			} else if !resetAt.IsZero() && resetAt.After(now) {
				// Proto3 omits 0.0 float on complete exhaustion.
				remFrac = 0
				valid = true
			}
			if !valid {
				continue
			}

			poolLabel, poolOrder := classifyQuotaPoolShort(gName, gDesc, bID, bName)
			win := "weekly"
			durH := 168.0
			winOrder := 1
			low := strings.ToLower(bWin + " " + bID + " " + bName)
			if strings.Contains(low, "5h") || strings.Contains(low, "five") ||
				(!strings.Contains(low, "week") && !strings.Contains(low, "7d") && !resetAt.IsZero() && resetAt.After(now) && resetAt.Sub(now) <= 6*time.Hour) {
				win = "5h"
				durH = 5.0
				winOrder = 0
			}

			usedPct := math.Round((1.0-remFrac)*1000.0) / 10.0
			remPct := math.Round(remFrac*1000.0) / 10.0
			list = append(list, orderedBucket{
				poolOrder: poolOrder,
				winOrder:  winOrder,
				b: AgyQuotaBucket{
					ID:            nonEmpty(bID, fmt.Sprintf("%s-%s", strings.ToLower(poolLabel), win)),
					PoolLabel:     poolLabel,
					Window:        win,
					DurationHours: durH,
					UsedPct:       usedPct,
					RemainingPct:  remPct,
					ResetAt:       resetAt,
					Untouched:     resetAt.IsZero() && usedPct == 0,
				},
			})
		}
	}

	sort.SliceStable(list, func(i, j int) bool {
		if list[i].poolOrder != list[j].poolOrder {
			return list[i].poolOrder < list[j].poolOrder
		}
		return list[i].winOrder < list[j].winOrder
	})
	out := make([]AgyQuotaBucket, len(list))
	for i := range list {
		out[i] = list[i].b
	}
	return out
}

func classifyQuotaPoolShort(gName, gDesc, bID, bName string) (string, int) {
	primary := strings.ToLower(strings.TrimSpace(bID + " " + bName + " " + gName))
	gNameLow := strings.ToLower(strings.TrimSpace(gName))
	gDescLow := strings.ToLower(strings.TrimSpace(gDesc))
	switch {
	case strings.Contains(primary, "carbon") || (strings.Contains(gDescLow, "carbon") && !strings.Contains(gDescLow, "flash") && gNameLow != "gemini models"):
		return "Carbon", 2
	case strings.Contains(primary, "argon") || (strings.Contains(gDescLow, "argon") && !strings.Contains(gDescLow, "flash") && gNameLow != "gemini models"):
		return "Argon", 1
	case strings.Contains(primary, "claude") || strings.Contains(primary, "gpt") || strings.Contains(primary, "3p") || strings.Contains(primary, "anthropic") || strings.Contains(primary, "openai"):
		return "Claude & GPT", 3
	case strings.Contains(primary, "gemini") || strings.Contains(gDescLow, "gemini"):
		return "Gemini", 0
	default:
		return nonEmpty(gName, bID, "Quota"), 9
	}
}

func tightestQuotaBucket(buckets []AgyQuotaBucket) (AgyQuotaBucket, bool) {
	if len(buckets) == 0 {
		return AgyQuotaBucket{}, false
	}
	best := buckets[0]
	for _, b := range buckets[1:] {
		if b.UsedPct > best.UsedPct {
			best = b
		}
	}
	return best, true
}

func formatQuotaBalanceSummary(buckets []AgyQuotaBucket) string {
	if len(buckets) == 0 {
		return "CLI 就绪"
	}
	parts := make([]string, 0, min(len(buckets), 2))
	// Prefer tightest bucket first, then second distinct pool if present.
	sorted := append([]AgyQuotaBucket(nil), buckets...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].UsedPct > sorted[j].UsedPct
	})
	seenPool := map[string]bool{}
	for _, b := range sorted {
		if seenPool[b.PoolLabel] && len(parts) >= 1 {
			continue
		}
		seenPool[b.PoolLabel] = true
		winLbl := "周"
		if b.Window == "5h" {
			winLbl = "5h"
		}
		parts = append(parts, fmt.Sprintf("%s %s %.0f%%", b.PoolLabel, winLbl, b.UsedPct))
		if len(parts) >= 2 {
			break
		}
	}
	return strings.Join(parts, " · ")
}

func formatBucketCountdown(b AgyQuotaBucket, now time.Time) string {
	if b.Untouched {
		return "满额待机"
	}
	if b.ResetAt.IsZero() {
		return "未设定重置"
	}
	rem := b.ResetAt.Sub(now)
	if rem <= 0 {
		return "即将重置"
	}
	totalMins := int(rem.Minutes())
	if totalMins < 1 {
		return "1分钟内重置"
	}
	days := totalMins / (24 * 60)
	hours := (totalMins % (24 * 60)) / 60
	mins := totalMins % 60
	if days > 0 {
		return fmt.Sprintf("%d天%d小时后重置", days, hours)
	}
	if hours > 0 {
		return fmt.Sprintf("%d小时%d分后重置", hours, mins)
	}
	return fmt.Sprintf("%d分钟后重置", mins)
}

func bucketPacePct(b AgyQuotaBucket, now time.Time) float64 {
	if b.Untouched || b.DurationHours <= 0 || b.ResetAt.IsZero() || !b.ResetAt.After(now) {
		return -1
	}
	total := b.DurationHours * 3600.0
	rem := b.ResetAt.Sub(now).Seconds()
	if rem >= total {
		return 0
	}
	pct := (1.0 - rem/total) * 100.0
	return math.Max(0, math.Min(100, math.Round(pct*10.0)/10.0))
}
