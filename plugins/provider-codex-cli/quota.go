package main

import (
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

// CodexQuotaBucket stores one normalized rate-limit window returned by `codex app-server`.
type CodexQuotaBucket struct {
	ID            string    `json:"id"`
	PoolLabel     string    `json:"pool_label"`
	Window        string    `json:"window"` // "5h" | "weekly" | custom
	DurationHours float64   `json:"duration_hours"`
	UsedPct       float64   `json:"used_pct"`
	RemainingPct  float64   `json:"remaining_pct"`
	ResetAt       time.Time `json:"reset_at,omitempty"`
	Untouched     bool      `json:"untouched,omitempty"`
}

// resolveCodexBinPath locates the `codex` binary even when launched from a macOS GUI .app
// bundle whose minimal PATH omits ~/.local/bin or Homebrew paths.
func resolveCodexBinPath(bin string) (string, error) {
	b := strings.TrimSpace(bin)
	if b == "" {
		b = defaultCodexBin
	}
	if p, err := exec.LookPath(b); err == nil {
		return p, nil
	}
	if b != defaultCodexBin {
		return "", fmt.Errorf("executable %q not found in PATH", b)
	}
	home, _ := os.UserHomeDir()
	var cands []string
	if home != "" {
		if runtime.GOOS == "windows" {
			cands = append(cands, filepath.Join(home, ".local", "bin", "codex.exe"))
		} else {
			cands = append(cands, filepath.Join(home, ".local", "bin", "codex"), filepath.Join(home, "bin", "codex"))
		}
	}
	if runtime.GOOS != "windows" {
		cands = append(cands, "/opt/homebrew/bin/codex", "/usr/local/bin/codex", "/usr/bin/codex")
	}
	for _, c := range cands {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("executable %q not found in PATH", b)
}

type codexAppQuotaSummary struct {
	PlanBadge      string
	CreditsSummary string
	Buckets        []CodexQuotaBucket
}

func parseCodexQuotaSummary(acctRaw, limitsRaw json.RawMessage) *codexAppQuotaSummary {
	if len(limitsRaw) == 0 {
		return nil
	}
	var acctDoc struct {
		Account *struct {
			PlanType string `json:"planType"`
		} `json:"account"`
	}
	if len(acctRaw) > 0 {
		_ = json.Unmarshal(acctRaw, &acctDoc)
	}

	type winDTO struct {
		UsedPercent        float64 `json:"usedPercent"`
		WindowDurationMins *int64  `json:"windowDurationMins"`
		ResetsAt           *int64  `json:"resetsAt"`
	}
	type snapDTO struct {
		LimitID   string  `json:"limitId"`
		LimitName string  `json:"limitName"`
		PlanType  string  `json:"planType"`
		Primary   *winDTO `json:"primary"`
		Secondary *winDTO `json:"secondary"`
		Credits   *struct {
			HasCredits bool   `json:"hasCredits"`
			Unlimited  bool   `json:"unlimited"`
			Balance    string `json:"balance"`
		} `json:"credits"`
	}
	var limDoc struct {
		RateLimits          *snapDTO           `json:"rateLimits"`
		RateLimitsByLimitID map[string]snapDTO `json:"rateLimitsByLimitId"`
	}
	if json.Unmarshal(limitsRaw, &limDoc) != nil {
		return nil
	}

	var snaps []snapDTO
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
			snaps = append(snaps, s)
		}
	} else if limDoc.RateLimits != nil {
		snaps = append(snaps, *limDoc.RateLimits)
	}
	if len(snaps) == 0 {
		return nil
	}

	out := &codexAppQuotaSummary{}
	if acctDoc.Account != nil && acctDoc.Account.PlanType != "" {
		out.PlanBadge = formatPlanBadge(acctDoc.Account.PlanType)
	}

	multi := len(snaps) > 1
	for idx, s := range snaps {
		if out.PlanBadge == "" && s.PlanType != "" {
			out.PlanBadge = formatPlanBadge(s.PlanType)
		}
		if out.CreditsSummary == "" && s.Credits != nil && (s.Credits.HasCredits || s.Credits.Unlimited || strings.TrimSpace(s.Credits.Balance) != "") {
			if s.Credits.Unlimited {
				out.CreditsSummary = "扩展 Credits 不限额"
			} else if bal := strings.TrimSpace(s.Credits.Balance); bal != "" && bal != "0" && bal != "0.00" {
				out.CreditsSummary = "扩展 Credits $" + bal
			}
		}
		poolLbl := "Codex"
		if idx > 0 || (multi && !strings.EqualFold(s.LimitID, "codex")) {
			poolLbl = nonEmpty(s.LimitName, s.LimitID, "Codex")
		}
		appendWin := func(w *winDTO, secondary bool) {
			if w == nil {
				return
			}
			durH := 5.0
			winLbl := "5h"
			if secondary {
				durH = 168.0
				winLbl = "weekly"
			}
			if w.WindowDurationMins != nil && *w.WindowDurationMins > 0 {
				durH = float64(*w.WindowDurationMins) / 60.0
				if durH >= 160 {
					winLbl = "weekly"
				} else {
					winLbl = fmt.Sprintf("%dh", int(math.Round(durH)))
				}
			}
			var resetAt time.Time
			if w.ResetsAt != nil && *w.ResetsAt > 0 {
				resetAt = time.Unix(*w.ResetsAt, 0).UTC()
			}
			used := math.Max(0, math.Min(100, math.Round(w.UsedPercent*10.0)/10.0))
			rem := math.Max(0, math.Min(100, math.Round((100.0-used)*10.0)/10.0))
			out.Buckets = append(out.Buckets, CodexQuotaBucket{
				ID:            fmt.Sprintf("%s-%s", strings.ToLower(poolLbl), winLbl),
				PoolLabel:     poolLbl,
				Window:        winLbl,
				DurationHours: durH,
				UsedPct:       used,
				RemainingPct:  rem,
				ResetAt:       resetAt,
				Untouched:     resetAt.IsZero() && used == 0,
			})
		}
		appendWin(s.Primary, false)
		appendWin(s.Secondary, true)
	}
	if len(out.Buckets) == 0 && out.CreditsSummary == "" {
		return nil
	}
	return out
}

func formatPlanBadge(planType string) string {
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
	default:
		return ""
	}
}

func tightestCodexBucket(buckets []CodexQuotaBucket) (CodexQuotaBucket, bool) {
	if len(buckets) == 0 {
		return CodexQuotaBucket{}, false
	}
	best := buckets[0]
	for _, b := range buckets[1:] {
		if b.UsedPct > best.UsedPct {
			best = b
		}
	}
	return best, true
}

func formatCodexBalanceSummary(authSummary, planBadge string, buckets []CodexQuotaBucket) string {
	if len(buckets) == 0 {
		return "Codex · " + nonEmpty(authSummary, "已登录")
	}
	parts := make([]string, 0, 3)
	if planBadge != "" {
		parts = append(parts, planBadge)
	}
	for i, b := range buckets {
		if i >= 2 {
			break
		}
		w := b.Window
		if w == "weekly" {
			w = "周"
		}
		parts = append(parts, fmt.Sprintf("%s %.0f%%", w, b.UsedPct))
	}
	return strings.Join(parts, " · ")
}

func formatCodexCountdown(b CodexQuotaBucket, now time.Time) string {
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

func codexBucketPacePct(b CodexQuotaBucket, now time.Time) float64 {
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
