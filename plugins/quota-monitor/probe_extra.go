package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

func probeGitHubCopilot(ctx context.Context, client *http.Client, endpoint, token string) (*probeResult, error) {
	body, _, status, err := doJSONRequest(ctx, client, http.MethodGet, endpoint, map[string]string{
		"Authorization": "token " + token,
		"Editor-Version": "vscode/1.99.0",
	}, nil)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, &httpStatusError{status: status, body: strings.TrimSpace(string(body))}
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	plan := nonEmpty(asString(doc["copilot_plan"]), asString(doc["access_type_sku"]), "Copilot")
	res := &probeResult{PlanBadge: "GitHub " + plan}
	if snaps, ok := doc["quota_snapshots"].(map[string]any); ok {
		for _, key := range []string{"premium_interactions", "chat"} {
			if entry, ok := snaps[key].(map[string]any); ok {
				remPct, hasRem := toFloat64Any(entry["percent_remaining"])
				if hasRem {
					usedPct := 100.0 - remPct
					if usedPct < 0 {
						usedPct = 0
					}
					if usedPct > 100 {
						usedPct = 100
					}
					res.WindowUpdates = append(res.WindowUpdates, windowProbeUpdate{
						BucketID:      "30d_copilot",
						LabelZh:       "月度 Premium 配额",
						LabelEn:       "Monthly Premium",
						GroupTag:      "copilot",
						DurationHours: 720,
						UsedPct:       usedPct,
					})
					break
				}
			}
		}
	}
	return res, nil
}

func probeGrokSubscriptions(ctx context.Context, client *http.Client, endpoint, token string) (*probeResult, error) {
	body, _, status, err := doJSONRequest(ctx, client, http.MethodGet, endpoint, map[string]string{
		"Authorization": "Bearer " + token,
	}, nil)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, &httpStatusError{status: status, body: strings.TrimSpace(string(body))}
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	plan := nonEmpty(asString(doc["plan"]), asString(doc["tier"]), "Grok Code")
	res := &probeResult{PlanBadge: plan}
	if pct, ok := toFloat64Any(doc["used_percent"]); ok {
		res.WindowUpdates = append(res.WindowUpdates, windowProbeUpdate{
			BucketID:      "30d_grok",
			LabelZh:       "周期配额 (Grok CLI)",
			LabelEn:       "Cycle (Grok)",
			GroupTag:      "grok",
			ModelPattern:  "grok*",
			DurationHours: 720,
			UsedPct:       pct,
			ResetAt:       time.Now().UTC().Add(30 * 24 * time.Hour),
		})
	}
	return res, nil
}

type httpStatusError struct {
	status int
	body   string
}

func (e *httpStatusError) Error() string {
	return "HTTP " + asString(e.status) + ": " + e.body
}

func toFloat64Any(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}
