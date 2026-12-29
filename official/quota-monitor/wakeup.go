package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	defaultWakeupPrompt       = "hi"
	defaultWakeupMaxTokens    = 8
	defaultWakeupCooldownMins = 10
	defaultWakeupGatewayURL   = "http://127.0.0.1:3333"
	maxWakeupHistoryRecords   = 50
)

// WakeupTask defines a scheduled or quota-reset-triggered wakeup probe that sends
// a minimal low-cost prompt (e.g. "hi", max_tokens=8) to start a rolling 5h quota
// timer early as soon as a window resets or at fixed daily times.
type WakeupTask struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	Enabled           bool      `json:"enabled"`
	AccountID         string    `json:"account_id"`
	Model             string    `json:"model"`
	Prompt            string    `json:"prompt,omitempty"`
	MaxOutputTokens   int       `json:"max_output_tokens,omitempty"`
	GatewayURL        string    `json:"gateway_url,omitempty"`
	APIKey            string    `json:"api_key,omitempty"`
	DailyTimes        []string  `json:"daily_times,omitempty"`         // e.g. ["07:00", "12:05"]
	WakeOnReset       bool      `json:"wake_on_reset,omitempty"`       // trigger when 5h window resets / becomes untouched
	QuietStart        string    `json:"quiet_start,omitempty"`         // HH:MM quiet window start (no wakeup)
	QuietEnd          string    `json:"quiet_end,omitempty"`           // HH:MM quiet window end
	CooldownMinutes   int       `json:"cooldown_minutes,omitempty"`    // anti-bounce cooldown (default 10m)
	LastRunAt         time.Time `json:"last_run_at,omitempty"`
	LastTriggerReason string    `json:"last_trigger_reason,omitempty"` // "scheduled" | "quota_reset" | "manual"
	LastStatus        string    `json:"last_status,omitempty"`         // "ok" | "error"
	LastError         string    `json:"last_error,omitempty"`
	LastResetBoundary string    `json:"last_reset_boundary,omitempty"` // dedup key per reset boundary
	TotalRuns         int64     `json:"total_runs,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
}

// WakeupHistoryRecord records one wakeup execution outcome for auditability.
type WakeupHistoryRecord struct {
	TaskID    string    `json:"task_id"`
	TaskName  string    `json:"task_name"`
	AccountID string    `json:"account_id"`
	Model     string    `json:"model"`
	Reason    string    `json:"reason"`
	OK        bool      `json:"ok"`
	LatencyMs int       `json:"latency_ms"`
	Error     string    `json:"error,omitempty"`
	RanAt     time.Time `json:"ran_at"`
}

type wakeupDueTrigger struct {
	TaskID        string
	Reason        string
	ResetBoundary string
}

// isInQuietWindow reports whether now falls inside [startHHMM, endHHMM).
// Supports overnight wrap-around ranges such as 23:00 -> 06:30.
func isInQuietWindow(now time.Time, startHHMM, endHHMM string) bool {
	sMin, okS := parseHHMM(startHHMM)
	eMin, okE := parseHHMM(endHHMM)
	if !okS || !okE || sMin == eMin {
		return false
	}
	cur := now.Hour()*60 + now.Minute()
	if sMin < eMin {
		return cur >= sMin && cur < eMin
	}
	// Overnight wrap: e.g. 23:00 (1380) .. 06:30 (390)
	return cur >= sMin || cur < eMin
}

func parseHHMM(raw string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 {
		return 0, false
	}
	h, errH := strconv.Atoi(parts[0])
	m, errM := strconv.Atoi(parts[1])
	if errH != nil || errM != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

// evaluateDueWakeupsLocked evaluates all enabled wakeup tasks against now and current
// account window states (detecting daily schedule slots and untouched/reset 5h windows).
func (p *QuotaMonitorPlugin) evaluateDueWakeupsLocked(now time.Time) []wakeupDueTrigger {
	if len(p.wakeupTasks) == 0 {
		return nil
	}
	acctByID := make(map[string]MonitoredAccount, len(p.accounts))
	for _, a := range p.accounts {
		acctByID[a.ID] = a
	}

	var due []wakeupDueTrigger
	for _, task := range p.wakeupTasks {
		if !task.Enabled {
			continue
		}
		if isInQuietWindow(now, task.QuietStart, task.QuietEnd) {
			continue
		}
		cooldown := time.Duration(task.CooldownMinutes) * time.Minute
		if cooldown <= 0 {
			cooldown = defaultWakeupCooldownMins * time.Minute
		}
		if !task.LastRunAt.IsZero() && now.Sub(task.LastRunAt) < cooldown {
			continue
		}

		// 1. Check quota-reset / untouched 5h window trigger first.
		matchedReset := false
		if task.WakeOnReset {
			if acct, ok := acctByID[task.AccountID]; ok && acct.Enabled {
				for _, w := range acct.Windows {
					if w.DurationHours <= 0 || w.DurationHours > 24 {
						continue
					}
					pct, _ := bucketUsagePct(w, 0, 0)
					if w.Untouched || (w.RemoteUsedPct != nil && pct <= 0.5) {
						boundary := fmt.Sprintf("%s|%s|%d", acct.ID, w.ID, w.ResetAt.UTC().Unix()/300)
						if boundary != task.LastResetBoundary {
							due = append(due, wakeupDueTrigger{
								TaskID:        task.ID,
								Reason:        "quota_reset",
								ResetBoundary: boundary,
							})
							matchedReset = true
							break
						}
					}
				}
			}
		}
		if matchedReset {
			continue
		}

		// 2. Check fixed daily HH:MM slots (matches within a 10-minute cron window without double-firing same day slot).
		curMin := now.Hour()*60 + now.Minute()
		for _, slot := range task.DailyTimes {
			slotMin, ok := parseHHMM(slot)
			if !ok {
				continue
			}
			diff := curMin - slotMin
			if diff < 0 || diff > 10 {
				continue
			}
			slotStart := time.Date(now.Year(), now.Month(), now.Day(), slotMin/60, slotMin%60, 0, 0, now.Location())
			if !task.LastRunAt.IsZero() && !task.LastRunAt.Before(slotStart) {
				continue
			}
			due = append(due, wakeupDueTrigger{
				TaskID: task.ID,
				Reason: "scheduled",
			})
			break
		}
	}
	return due
}

// executeWakeupTask dispatches a single minimal wakeup call and records telemetry/history.
func (p *QuotaMonitorPlugin) executeWakeupTask(ctx context.Context, host *sidecar.HostClient, taskID, reason, resetBoundary string) (WakeupHistoryRecord, error) {
	p.mu.RLock()
	var task WakeupTask
	found := false
	for _, t := range p.wakeupTasks {
		if t.ID == taskID {
			task = t
			found = true
			break
		}
	}
	execFn := p.wakeupExecFn
	p.mu.RUnlock()

	if !found {
		return WakeupHistoryRecord{}, fmt.Errorf("wakeup task %q not found", taskID)
	}
	if reason == "" {
		reason = "manual"
	}

	start := time.Now()
	var runErr error
	if execFn != nil {
		runErr = execFn(ctx, task)
	} else {
		runErr = p.defaultExecuteWakeupHTTP(ctx, task)
	}
	latencyMs := int(time.Since(start).Milliseconds())
	if latencyMs < 1 {
		latencyMs = 1
	}

	now := p.now()
	rec := WakeupHistoryRecord{
		TaskID:    task.ID,
		TaskName:  task.Name,
		AccountID: task.AccountID,
		Model:     task.Model,
		Reason:    reason,
		OK:        runErr == nil,
		LatencyMs: latencyMs,
		RanAt:     now,
	}
	if runErr != nil {
		rec.Error = runErr.Error()
	}

	p.mu.Lock()
	for i := range p.wakeupTasks {
		if p.wakeupTasks[i].ID == taskID {
			p.wakeupTasks[i].LastRunAt = now
			p.wakeupTasks[i].LastTriggerReason = reason
			p.wakeupTasks[i].TotalRuns++
			if resetBoundary != "" {
				p.wakeupTasks[i].LastResetBoundary = resetBoundary
			}
			if runErr == nil {
				p.wakeupTasks[i].LastStatus = "ok"
				p.wakeupTasks[i].LastError = ""
			} else {
				p.wakeupTasks[i].LastStatus = "error"
				p.wakeupTasks[i].LastError = runErr.Error()
			}
			break
		}
	}
	p.wakeupHistory = append([]WakeupHistoryRecord{rec}, p.wakeupHistory...)
	if len(p.wakeupHistory) > maxWakeupHistoryRecords {
		p.wakeupHistory = p.wakeupHistory[:maxWakeupHistoryRecords]
	}
	_ = p.saveLocked(ctx, host)
	p.mu.Unlock()

	return rec, runErr
}

func (p *QuotaMonitorPlugin) defaultExecuteWakeupHTTP(ctx context.Context, task WakeupTask) error {
	gw := strings.TrimRight(nonEmpty(task.GatewayURL, defaultWakeupGatewayURL), "/")
	model := nonEmpty(task.Model, "gpt-5.4")
	prompt := nonEmpty(task.Prompt, defaultWakeupPrompt)
	maxTok := task.MaxOutputTokens
	if maxTok <= 0 {
		maxTok = defaultWakeupMaxTokens
	}
	payload, err := json.Marshal(map[string]any{
		"model":      model,
		"max_tokens": maxTok,
		"stream":     false,
		"messages": []map[string]any{
			{"role": "user", "content": prompt},
		},
	})
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, gw+"/v1/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(task.APIKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(task.APIKey))
	}
	resp, err := p.httpClient("").Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("wakeup HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return nil
}

func (p *QuotaMonitorPlugin) renderWakeupSection(accounts []MonitoredAccount, tasks []WakeupTask, history []WakeupHistoryRecord) sdui.UINode {
	acctName := make(map[string]string, len(accounts))
	acctOpts := make([]sdui.SelectOption, 0, len(accounts)+1)
	acctOpts = append(acctOpts, sdui.SelectOption{Label: "不绑定特定监控账号（仅按模型定时）", Value: ""})
	for _, a := range accounts {
		acctName[a.ID] = a.Name
		acctOpts = append(acctOpts, sdui.SelectOption{Label: a.Name, Value: a.ID})
	}

	var rows []sdui.UINode
	rows = append(rows,
		sdui.Text("针对 Antigravity / Claude / Codex「首次调用才开始计时 5 小时窗口」规则，自动在每日固定时刻或检测到 5h 窗口刚重置为 100% 时发送极低消耗的 `hi`（8 tokens），提前激活倒计时多滚一轮额度。").
			WithProp("muted", true),
		sdui.Row(
			sdui.Input("wk_name", "早间 5h 预热", "早间 5h 唤醒").WithProp("label", "任务名称").WithProp("grow", true),
			sdui.SelectWithOptions("wk_account", acctOpts, "").WithProp("label", "关联监控账号").WithProp("grow", true),
			sdui.Input("wk_model", "gpt-5.4 / claude-sonnet-4-6", "gpt-5.4").WithProp("label", "唤醒模型").WithProp("width", 190),
		).WithProp("gap", 8),
		sdui.Row(
			sdui.Input("wk_times", "07:00,12:05", "07:00").WithProp("label", "每日定时 (HH:MM 逗号分隔)").WithProp("grow", true),
			sdui.Input("wk_quiet", "23:00-06:30", "23:00-06:30").WithProp("label", "夜间静默时段").WithProp("width", 150),
			sdui.SecretInput("wk_api_key", "myToken API Key (mt_live_...)").WithProp("label", "网关 API Key").WithProp("grow", true),
			sdui.Button("+ 添加唤醒任务（含重置触发）", "wakeup_add", sdui.ToneAccent).WithID("qm-wakeup-add"),
		).WithProp("gap", 8).WithProp("align", "end"),
	)

	if len(tasks) > 0 {
		rows = append(rows, sdui.Divider())
		for _, t := range tasks {
			stTone := sdui.ToneNeutral
			stLbl := "已暂停"
			if t.Enabled {
				stTone = sdui.ToneSuccess
				stLbl = "运行中"
				if t.LastStatus == "error" {
					stTone = sdui.ToneDanger
					stLbl = "上次异常"
				}
			}
			schedDesc := strings.Join(t.DailyTimes, ", ")
			if t.WakeOnReset {
				if schedDesc != "" {
					schedDesc += " · "
				}
				schedDesc += "配额重置自动触发"
			}
			if t.QuietStart != "" && t.QuietEnd != "" {
				schedDesc += fmt.Sprintf(" · 静默 %s-%s", t.QuietStart, t.QuietEnd)
			}
			bindLbl := acctName[t.AccountID]
			if bindLbl == "" {
				bindLbl = "全局模型"
			}
			toggleLbl := "启用"
			if t.Enabled {
				toggleLbl = "暂停"
			}
			rows = append(rows, sdui.Row(
				sdui.Column(
					sdui.Row(
						sdui.Text(t.Name).WithProp("weight", 600),
						sdui.StatusPill(stLbl, stTone),
						sdui.Badge(t.Model, sdui.ToneAccent),
					).WithProp("gap", 6).WithProp("align", "center"),
					sdui.Text(fmt.Sprintf("%s · %s · 已执行 %d 次", bindLbl, schedDesc, t.TotalRuns)).WithProp("muted", true).WithProp("size", 11.5),
				).WithProp("grow", true).WithProp("gap", 2),
				sdui.Button("立即唤醒", "wakeup_run:"+t.ID, sdui.ToneAccent).WithProp("size", "sm"),
				sdui.Button(toggleLbl, "wakeup_toggle:"+t.ID, sdui.ToneNeutral).WithProp("size", "sm"),
				sdui.Button("删除", "wakeup_delete:"+t.ID, sdui.ToneDanger).WithProp("size", "sm"),
			).WithProp("align", "center").WithProp("gap", 8))
		}
	}

	if len(history) > 0 {
		latest := history[0]
		hTone := sdui.ToneSuccess
		hTxt := fmt.Sprintf("最近唤醒：%s (%s) 成功 · %dms · %s", latest.TaskName, latest.Reason, latest.LatencyMs, latest.RanAt.Local().Format("15:04:05"))
		if !latest.OK {
			hTone = sdui.ToneWarning
			hTxt = fmt.Sprintf("最近唤醒：%s 失败 (%s)", latest.TaskName, latest.Error)
		}
		rows = append(rows, sdui.StatusPill(hTxt, hTone))
	}

	return sdui.MesoCard("⏰ 定时与配额重置自动唤醒（Wakeup Tasks）", sdui.Column(rows...).WithProp("gap", 8)).
		WithID("qm-wakeup-card").
		WithProp("variant", "subtle")
}
