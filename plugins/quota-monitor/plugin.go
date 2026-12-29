package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID = "mytoken-quota-monitor"

	kvCollection   = "quota_monitor"
	kvKeyState     = "state"
	leaseTTL       = 3 * time.Minute
	defaultWarnPct = 80.0
	defaultDangPct = 90.0
)

type persistedState struct {
	Settled       sidecar.RecentSettlements `json:"settled,omitempty"`
	Accounts      []MonitoredAccount        `json:"accounts"`
	WakeupTasks   []WakeupTask              `json:"wakeup_tasks,omitempty"`
	WakeupHistory []WakeupHistoryRecord     `json:"wakeup_history,omitempty"`
	Observations  []QuotaObservation        `json:"observations,omitempty"`
}

type reservationLease struct {
	RequestID      string
	AccountID      string
	BucketID       string
	ReservedTokens int64
	ReservedUSD    float64
	CreatedAt      time.Time
}

// QuotaMonitorPlugin implements unified multi-platform balance & rolling-window
// quota monitoring with live Actual + Reserved dual progress bars, passive upstream
// rate-limit header capture, cron auto-polling, and high-usage failover guards.
type QuotaMonitorPlugin struct {
	mu            sync.RWMutex
	settled       sidecar.RecentSettlements
	loaded        bool
	accounts      []MonitoredAccount
	wakeupTasks   []WakeupTask
	wakeupHistory []WakeupHistoryRecord
	observations  []QuotaObservation
	reservations  map[string][]reservationLease // request_id -> leases
	inFlight     map[string]chan error         // singleflight probe coalescing per account_id
	host         *sidecar.HostClient

	// Configurable thresholds
	warnPct        float64
	dangerPct      float64
	probeTimeout   time.Duration
	passiveHeaders bool

	// Transient UI state (per-view form & tabs)
	activeCatIdx    int
	editorOpen      bool
	editingID       string
	draftPlatform   string
	draftName       string
	draftBadge      string
	draftProvMatch  string
	draftEndpoint   string
	draftAPIKey     string
	draftCLIMode    bool
	draftCLIBin     string
	draftCLIHome    string
	draftExtraHdr   string
	draftExtraVal   string
	draftPathAvail  string
	draftPathTotal  string
	draftScale      string
	draftCurrency   string
	draftProxyURL   string
	draftLimit5h    string
	draftLimit7d    string
	draftGuard      bool
	draftGuardPct   string

	nowFn            func() time.Time
	agyExecFn        func(ctx context.Context, bin, homeDir string) ([]byte, error)
	codexExecFn      func(ctx context.Context, bin, codexHome string) (json.RawMessage, json.RawMessage, string, error)
	claudeAuthFn     func(ctx context.Context, bin, configDir string) ([]byte, error)
	claudeSnapReadFn func(configDir string, now time.Time) ([]windowProbeUpdate, time.Time, bool)
	wakeupExecFn     func(ctx context.Context, task WakeupTask) error
	baseTransport    *http.Transport
}

// NewQuotaMonitorPlugin constructs a ready-to-run QuotaMonitorPlugin.
func NewQuotaMonitorPlugin() *QuotaMonitorPlugin {
	return &QuotaMonitorPlugin{
		reservations:   make(map[string][]reservationLease),
		inFlight:       make(map[string]chan error),
		warnPct:        defaultWarnPct,
		dangerPct:      defaultDangPct,
		probeTimeout:   12 * time.Second,
		passiveHeaders: true,
		nowFn:          time.Now,
		baseTransport: &http.Transport{
			MaxIdleConns:          16,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   8 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
		},
	}
}

func (p *QuotaMonitorPlugin) now() time.Time {
	if p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

func (p *QuotaMonitorPlugin) httpClient(proxyURL string) *http.Client {
	tr := p.baseTransport
	if trimmed := strings.TrimSpace(proxyURL); trimmed != "" {
		if pu, err := url.Parse(trimmed); err == nil && pu.Scheme != "" && pu.Host != "" {
			cp := p.baseTransport.Clone()
			cp.Proxy = http.ProxyURL(pu)
			tr = cp
		}
	}
	p.mu.RLock()
	to := p.probeTimeout
	p.mu.RUnlock()
	if to <= 0 {
		to = 10 * time.Second
	}
	return &http.Client{Transport: tr, Timeout: to}
}

// Handler wires the plugin into sidecar.Server.
func (p *QuotaMonitorPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Hook:   p,
		UI:     p,
		Cron:   p,
		HTTP:   p,
		OnInit: p.OnInit,
		OnHealth: func(_ context.Context) error {
			return nil
		},
	}
}

// OnInit applies plugin config thresholds and hydrates persisted accounts from KV.
func (p *QuotaMonitorPlugin) OnInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	p.host = host
	if cfg != nil {
		if v := parseAnyFloat(cfg["warn_threshold_pct"]); v > 0 && v < 100 {
			p.warnPct = v
		}
		if v := parseAnyFloat(cfg["danger_threshold_pct"]); v > 0 && v <= 100 {
			p.dangerPct = v
		}
		if v := parseAnyFloat(cfg["probe_timeout_seconds"]); v >= 2 && v <= 60 {
			p.probeTimeout = time.Duration(v) * time.Second
		}
		if v, ok := cfg["enable_passive_headers"].(bool); ok {
			p.passiveHeaders = v
		}
	}
	p.mu.Unlock()
	p.ensureLoaded(ctx, host)
	return nil
}

func (p *QuotaMonitorPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	p.mu.RLock()
	if p.loaded {
		p.mu.RUnlock()
		return
	}
	h := host
	if h == nil {
		h = p.host
	}
	p.mu.RUnlock()

	if h == nil {
		p.mu.Lock()
		p.loaded = true
		p.mu.Unlock()
		return
	}
	raw, _, found, err := h.KVGet(ctx, kvCollection, kvKeyState)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loaded {
		return
	}
	p.loaded = true
	if err == nil && found && len(raw) > 0 {
		var st persistedState
		if json.Unmarshal(raw, &st) == nil {
			p.settled = st.Settled
			if len(st.Accounts) > 0 {
				p.accounts = st.Accounts
			}
			if len(st.WakeupTasks) > 0 {
				p.wakeupTasks = st.WakeupTasks
			}
			if len(st.WakeupHistory) > 0 {
				p.wakeupHistory = st.WakeupHistory
			}
			if len(st.Observations) > 0 {
				p.observations = st.Observations
			}
		}
	}
}

func (p *QuotaMonitorPlugin) saveLocked(ctx context.Context, host *sidecar.HostClient) error {
	h := host
	if h == nil {
		h = p.host
	}
	if h == nil {
		return nil
	}
	raw, err := json.Marshal(persistedState{
		Settled:       p.settled,
		Accounts:      p.accounts,
		WakeupTasks:   p.wakeupTasks,
		WakeupHistory: p.wakeupHistory,
		Observations:  p.observations,
	})
	if err != nil {
		return err
	}
	saveCtx := ctx
	if saveCtx == nil || saveCtx.Err() != nil {
		var cancel context.CancelFunc
		saveCtx, cancel = context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
	}
	_, err = h.KVPut(saveCtx, kvCollection, kvKeyState, raw, nil, 0)
	return err
}

func (p *QuotaMonitorPlugin) sweepExpiredLeasesLocked(now time.Time) {
	for reqID, leases := range p.reservations {
		kept := leases[:0]
		for _, ls := range leases {
			if now.Sub(ls.CreatedAt) < leaseTTL {
				kept = append(kept, ls)
			}
		}
		if len(kept) == 0 {
			delete(p.reservations, reqID)
		} else {
			p.reservations[reqID] = kept
		}
	}
}

func (p *QuotaMonitorPlugin) rollWindowsLocked(acct *MonitoredAccount, now time.Time) bool {
	changed := false
	for i := range acct.Windows {
		w := &acct.Windows[i]
		dur := time.Duration(w.DurationHours * float64(time.Hour))
		if dur <= 0 {
			continue
		}
		if w.ResetAt.IsZero() {
			if w.Untouched {
				continue
			}
			w.ResetAt = now.Add(dur)
			changed = true
			continue
		}
		if !now.Before(w.ResetAt) {
			// Window expired: reset local counters and roll forward cleanly.
			w.UsedTokens = 0
			w.UsedUSD = 0
			w.RemoteUsedPct = nil
			w.Untouched = false
			for !now.Before(w.ResetAt) {
				w.ResetAt = w.ResetAt.Add(dur)
			}
			changed = true
		}
	}
	return changed
}

func (p *QuotaMonitorPlugin) reservedForLocked(accountID, bucketID string) (int64, float64) {
	var tok int64
	var usd float64
	for _, leases := range p.reservations {
		for _, ls := range leases {
			if ls.AccountID == accountID && ls.BucketID == bucketID {
				tok += ls.ReservedTokens
				usd += ls.ReservedUSD
			}
		}
	}
	return tok, usd
}

func bucketUsagePct(w WindowBucket, resTok int64, resUSD float64) (actualPct, reservedPct float64) {
	if w.RemoteUsedPct != nil {
		actualPct = *w.RemoteUsedPct
	} else if w.LimitUSD > 0 {
		actualPct = (w.UsedUSD / w.LimitUSD) * 100.0
	} else if w.LimitTokens > 0 {
		actualPct = (float64(w.UsedTokens) / float64(w.LimitTokens)) * 100.0
	}
	if actualPct < 0 {
		actualPct = 0
	}
	if actualPct > 100 {
		actualPct = 100
	}

	if w.LimitUSD > 0 && resUSD > 0 {
		reservedPct = (resUSD / w.LimitUSD) * 100.0
	} else if w.LimitTokens > 0 && resTok > 0 {
		reservedPct = (float64(resTok) / float64(w.LimitTokens)) * 100.0
	} else if resTok > 0 && w.UsedTokens > 0 && actualPct > 0 {
		// Estimate reserved fraction proportionally when only remote % is known.
		reservedPct = actualPct * (float64(resTok) / float64(w.UsedTokens))
	} else if resTok > 0 {
		// Visible small in-flight slice when window has active request but 0 prior usage.
		reservedPct = 2.0
	}
	if reservedPct < 0 {
		reservedPct = 0
	}
	if actualPct+reservedPct > 100 {
		reservedPct = 100 - actualPct
	}
	return actualPct, reservedPct
}

func accountMatchesRequest(acct MonitoredAccount, providerID, platform, model string) bool {
	if !acct.Enabled {
		return false
	}
	if pm := strings.TrimSpace(acct.ProviderIDMatch); pm != "" {
		if providerID != "" {
			return strings.EqualFold(pm, strings.TrimSpace(providerID))
		}
		// During HookPreRoute providerID may not be selected yet; fall through to platform/model check.
	}
	if plm := strings.TrimSpace(acct.PlatformMatch); plm != "" && platform != "" {
		platNorm := strings.TrimSpace(platform)
		matched := false
		for _, candidate := range strings.Split(plm, ",") {
			if strings.EqualFold(strings.TrimSpace(candidate), platNorm) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(acct.Windows) > 0 && model != "" {
		for _, w := range acct.Windows {
			if matchModelPatterns(model, w.ModelPattern) {
				return true
			}
		}
		return false
	}
	return strings.TrimSpace(acct.ProviderIDMatch) == "" || strings.EqualFold(acct.ProviderIDMatch, providerID)
}

func estimateRequestReservation(req *sidecar.IRRequest) (int64, float64) {
	var chars int64
	if req != nil {
		for _, part := range req.System {
			chars += int64(len(part.Text))
		}
		for _, msg := range req.Messages {
			for _, part := range msg.Parts {
				chars += int64(len(part.Text))
			}
		}
	}
	estIn := chars/4 + 256
	estOut := int64(1024)
	total := estIn + estOut
	// Conservative blended equivalent estimate (~$3/1M in, $15/1M out).
	estUSD := float64(estIn)*3.0/1_000_000.0 + float64(estOut)*15.0/1_000_000.0
	return total, estUSD
}

// Evaluate implements sidecar.GatewayHook:
// - HookPreRoute: creates in-flight 预占 (reserved) leases and enforces optional high-usage guard.
// - HookPostSettle: releases 预占 leases, settles exact tokens/USD into 实占 windows, and captures passive upstream quota headers.
func (p *QuotaMonitorPlugin) Evaluate(ctx context.Context, stage sidecar.HookStage, req *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	now := p.now()
	reqID := strings.TrimSpace(asString(meta["request_id"]))
	providerID := strings.TrimSpace(asString(meta["provider_id"]))
	platform := strings.TrimSpace(asString(meta["platform"]))
	model := firstNonEmpty(
		strings.TrimSpace(asString(meta["upstream_model"])),
		strings.TrimSpace(asString(meta["mapped_model"])),
		strings.TrimSpace(asString(meta["requested_model"])),
	)
	if model == "" && req != nil {
		model = strings.TrimSpace(req.Model)
	}

	switch stage {
	case sidecar.HookPreRoute:
		p.mu.Lock()
		p.sweepExpiredLeasesLocked(now)
		estTok, estUSD := estimateRequestReservation(req)
		var newLeases []reservationLease
		for i := range p.accounts {
			acct := &p.accounts[i]
			p.rollWindowsLocked(acct, now)
			if !accountMatchesRequest(*acct, providerID, platform, model) {
				continue
			}
			guardPct := acct.GuardPct
			if guardPct <= 0 {
				guardPct = 95
			}
			for _, w := range acct.Windows {
				if !matchModelPatterns(model, w.ModelPattern) {
					continue
				}
				rTok, rUSD := p.reservedForLocked(acct.ID, w.ID)
				actPct, resPct := bucketUsagePct(w, rTok, rUSD)
				if acct.GuardEnabled && (actPct+resPct) >= guardPct {
					p.mu.Unlock()
					return &sidecar.HookDecision{
						Allow:       false,
						BlockStatus: http.StatusTooManyRequests,
						BlockCode:   "quota_guard_exceeded",
						BlockMsg:    fmt.Sprintf("quota monitor guard: %s (%s) reached %.1f%% >= %.0f%%", acct.Name, w.LabelZh, actPct+resPct, guardPct),
					}, nil
				}
				if reqID != "" {
					newLeases = append(newLeases, reservationLease{
						RequestID:      reqID,
						AccountID:      acct.ID,
						BucketID:       w.ID,
						ReservedTokens: estTok,
						ReservedUSD:    estUSD,
						CreatedAt:      now,
					})
				}
			}
		}
		if reqID != "" && len(newLeases) > 0 {
			p.reservations[reqID] = newLeases
		}
		p.mu.Unlock()
		return &sidecar.HookDecision{Allow: true}, nil

	case sidecar.HookRequestEnd:
		p.mu.Lock()
		delete(p.reservations, reqID)
		p.mu.Unlock()
	case sidecar.HookPostSettle:
		created, _ := time.Parse(time.RFC3339Nano, asString(meta["created_at"]))
		inTok := parseAnyInt64(meta["input_tokens"])
		outTok := parseAnyInt64(meta["output_tokens"])
		cacheR := parseAnyInt64(meta["cache_read_tokens"])
		cacheW := parseAnyInt64(meta["cache_write_tokens"])
		reasonTok := parseAnyInt64(meta["reasoning_tokens"])
		// Reasoning is a breakdown of output, including for legacy events.
		outTok = max(outTok, reasonTok)
		totalTok := inTok + outTok + cacheR + cacheW
		if v := parseAnyInt64(meta["total_tokens"]); v > 0 {
			totalTok = v
		}
		costUSD := float64(parseAnyInt64(meta["cost_micros"])) / 1_000_000.0
		if costUSD <= 0 && totalTok > 0 {
			// Fallback equivalent USD estimate for subscription/zero-price models.
			costUSD = float64(inTok+cacheR/10)*2.5/1_000_000.0 + float64(outTok)*12.0/1_000_000.0
		}

		hdrs := extractStringMap(meta["upstream_quota_headers"])

		p.mu.Lock()
		if reqID != "" {
			delete(p.reservations, reqID)
		}
		p.sweepExpiredLeasesLocked(now)

		if p.settled.SeenOrRemember(reqID) {
			err := p.saveLocked(ctx, host)
			p.mu.Unlock()
			return &sidecar.HookDecision{Allow: true}, err
		}
		dirty := false
		for i := range p.accounts {
			acct := &p.accounts[i]
			rolled := p.rollWindowsLocked(acct, now)
			dirty = dirty || rolled
			changed := false
			if !accountMatchesRequest(*acct, providerID, platform, model) {
				continue
			}
			if totalTok > 0 || costUSD > 0 {
				for wi := range acct.Windows {
					if !matchModelPatterns(model, acct.Windows[wi].ModelPattern) {
						continue
					}
					// A delayed delivery from an expired window must not consume
					// the fresh budget after a reset.
					window := &acct.Windows[wi]
					duration := time.Duration(window.DurationHours * float64(time.Hour))
					if !created.IsZero() && duration > 0 && !window.ResetAt.IsZero() && created.Before(window.ResetAt.Add(-duration)) {
						continue
					}
					acct.Windows[wi].UsedTokens += totalTok
					acct.Windows[wi].UsedUSD += costUSD
					changed = true
				}
			}
			if p.passiveHeaders && len(hdrs) > 0 && (created.IsZero() || !created.Before(acct.UpdatedAt)) {
				if applyUpstreamQuotaHeaders(acct, hdrs, now) {
					changed = true
				}
			}
			if changed {
				dirty = true
				acct.UpdatedAt = now
				p.recordAccountObservationsLocked(*acct, now, cacheR, inTok, outTok)
			}
		}
		var saveErr error
		if dirty {
			saveErr = p.saveLocked(ctx, host)
		}
		p.mu.Unlock()
		return &sidecar.HookDecision{Allow: true}, saveErr
	}

	return &sidecar.HookDecision{Allow: true}, nil
}

// RunCron refreshes all probe-enabled accounts periodically and sweeps stale reservations.
func (p *QuotaMonitorPlugin) RunCron(ctx context.Context, taskName string) error {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	p.mu.Lock()
	now := p.now()
	p.sweepExpiredLeasesLocked(now)
	targets := make([]MonitoredAccount, 0, len(p.accounts))
	for i := range p.accounts {
		p.rollWindowsLocked(&p.accounts[i], now)
		if p.accounts[i].Enabled && p.canProbeAccount(p.accounts[i]) {
			targets = append(targets, p.accounts[i])
		}
	}
	p.mu.Unlock()

	for _, acct := range targets {
		_ = p.refreshSingleAccount(ctx, host, acct.ID, false)
	}

	// Evaluate scheduled & quota-reset wakeup tasks after fresh quota snapshots arrive.
	p.mu.Lock()
	dueWakeups := p.evaluateDueWakeupsLocked(p.now())
	p.mu.Unlock()
	for _, trig := range dueWakeups {
		_, _ = p.executeWakeupTask(ctx, host, trig.TaskID, trig.Reason, trig.ResetBoundary)
	}
	return nil
}

func (p *QuotaMonitorPlugin) canProbeAccount(acct MonitoredAccount) bool {
	if isCLIModeAccount(acct) {
		return true
	}
	spec := findPlatformSpec(acct.Platform)
	if !spec.SupportsProbe && strings.TrimSpace(acct.EndpointURL) == "" {
		return false
	}
	if strings.TrimSpace(acct.APIKey) == "" && acct.Platform != "custom_http" {
		return false
	}
	return true
}

func (p *QuotaMonitorPlugin) refreshSingleAccount(ctx context.Context, host *sidecar.HostClient, accountID string, force bool) error {
	now := p.now()
	p.mu.Lock()
	var target *MonitoredAccount
	for i := range p.accounts {
		if p.accounts[i].ID == accountID {
			cp := p.accounts[i]
			target = &cp
			break
		}
	}
	if target == nil {
		p.mu.Unlock()
		return fmt.Errorf("未找到监控账号 %s", accountID)
	}

	// SWR TTL gate for background/non-forced CLI refreshes to avoid redundant subprocess spawns.
	if !force && isCLIModeAccount(*target) && target.LastProbeOK && !target.LastSuccessAt.IsZero() && now.Sub(target.LastSuccessAt) < agyCLICacheTTL {
		p.mu.Unlock()
		return nil
	}

	// Singleflight coalescing: wait on any in-flight refresh for the same account.
	if p.inFlight == nil {
		p.inFlight = make(map[string]chan error)
	}
	if waitCh, busy := p.inFlight[accountID]; busy {
		p.mu.Unlock()
		select {
		case err := <-waitCh:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	doneCh := make(chan error, 1)
	p.inFlight[accountID] = doneCh
	p.mu.Unlock()

	res, err := p.probeAccount(ctx, *target)
	doneAt := p.now()

	p.mu.Lock()
	defer func() {
		delete(p.inFlight, accountID)
		p.mu.Unlock()
		doneCh <- err
		close(doneCh)
	}()

	for i := range p.accounts {
		if p.accounts[i].ID != accountID {
			continue
		}
		acct := &p.accounts[i]
		acct.LastProbedAt = doneAt
		acct.UpdatedAt = doneAt
		if err != nil {
			// Stale-while-error: preserve existing Windows/Balance so UI keeps last known snapshot.
			acct.LastProbeOK = false
			acct.LastProbeError = err.Error()
		} else {
			acct.LastProbeOK = true
			acct.LastProbeError = ""
			acct.LastSuccessAt = doneAt
			acct.LastProbeLatency = res.LatencyMs
			if res.ProbeSource != "" {
				acct.ProbeSource = res.ProbeSource
			}
			if res.Balance != nil {
				acct.Balance = res.Balance
			}
			if res.PlanBadge != "" {
				acct.PlanBadge = res.PlanBadge
			}
			if len(res.WindowUpdates) > 0 {
				if res.ReplaceWindows {
					// Build authoritative window list while preserving local accumulated counters.
					prevByID := make(map[string]WindowBucket, len(acct.Windows))
					for _, w := range acct.Windows {
						prevByID[w.ID] = w
					}
					nextWins := make([]WindowBucket, 0, len(res.WindowUpdates))
					for _, upd := range res.WindowUpdates {
						pct := upd.UsedPct
						wb := WindowBucket{
							ID:            upd.BucketID,
							LabelZh:       nonEmpty(upd.LabelZh, upd.BucketID),
							LabelEn:       nonEmpty(upd.LabelEn, upd.BucketID),
							GroupTag:      upd.GroupTag,
							ModelPattern:  upd.ModelPattern,
							DurationHours: upd.DurationHours,
							RemoteUsedPct: &pct,
							ResetAt:       upd.ResetAt,
							Untouched:     upd.Untouched,
							Description:   upd.Description,
						}
						if prev, ok := prevByID[upd.BucketID]; ok {
							wb.UsedTokens = prev.UsedTokens
							wb.UsedUSD = prev.UsedUSD
							wb.LimitUSD = prev.LimitUSD
							wb.LimitTokens = prev.LimitTokens
							if wb.ModelPattern == "" {
								wb.ModelPattern = prev.ModelPattern
							}
							if wb.GroupTag == "" {
								wb.GroupTag = prev.GroupTag
							}
						}
						nextWins = append(nextWins, wb)
					}
					acct.Windows = nextWins
				} else {
					for _, upd := range res.WindowUpdates {
						applied := false
						for wi := range acct.Windows {
							if acct.Windows[wi].ID == upd.BucketID {
								pct := upd.UsedPct
								acct.Windows[wi].RemoteUsedPct = &pct
								acct.Windows[wi].Untouched = upd.Untouched
								if !upd.ResetAt.IsZero() {
									acct.Windows[wi].ResetAt = upd.ResetAt
								}
								if upd.Description != "" {
									acct.Windows[wi].Description = upd.Description
								}
								applied = true
								break
							}
						}
						if !applied {
							pct := upd.UsedPct
							acct.Windows = append(acct.Windows, WindowBucket{
								ID:            upd.BucketID,
								LabelZh:       nonEmpty(upd.LabelZh, upd.BucketID),
								LabelEn:       nonEmpty(upd.LabelEn, upd.BucketID),
								GroupTag:      upd.GroupTag,
								ModelPattern:  upd.ModelPattern,
								DurationHours: upd.DurationHours,
								RemoteUsedPct: &pct,
								ResetAt:       upd.ResetAt,
								Untouched:     upd.Untouched,
								Description:   upd.Description,
							})
						}
					}
				}
			}
		}
		p.recordAccountObservationsLocked(*acct, now, 0, 0, 0)
		p.saveLocked(ctx, host)
		break
	}
	return err
}

// HandleHTTP serves JSON summaries and programmatic refresh endpoints under /api/v1/ext/mytoken-quota-monitor/*.
func (p *QuotaMonitorPlugin) HandleHTTP(ctx context.Context, req sidecar.HTTPRequest) (*sidecar.HTTPResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	cleanPath := strings.TrimRight(strings.TrimSpace(req.Path), "/")
	switch {
	case req.Method == http.MethodGet && (cleanPath == "" || cleanPath == "/summary" || cleanPath == "/accounts"):
		p.mu.Lock()
		now := p.now()
		p.sweepExpiredLeasesLocked(now)
		sanitized := make([]MonitoredAccount, len(p.accounts))
		reservedByWindow := make(map[string]float64)
		for i, a := range p.accounts {
			p.rollWindowsLocked(&p.accounts[i], now)
			a = p.accounts[i]
			a.APIKey = "" // never leak secrets over extension HTTP
			sanitized[i] = a
			for _, w := range a.Windows {
				resTok, resUSD := p.reservedForLocked(a.ID, w.ID)
				if resTok > 0 || resUSD > 0 {
					_, resPct := bucketUsagePct(w, resTok, resUSD)
					if resPct > 0 {
						reservedByWindow[a.ID+"|"+w.ID] = resPct
					}
				}
			}
		}
		inFlight := len(p.reservations)
		warnPct := p.warnPct
		dangerPct := p.dangerPct
		p.mu.Unlock()
		raw, _ := json.Marshal(map[string]any{
			"ok":                 true,
			"accounts":           sanitized,
			"active_in_flight":   inFlight,
			"platforms":          len(platformCatalog),
			"warn_pct":           warnPct,
			"danger_pct":         dangerPct,
			"reserved_by_window": reservedByWindow,
		})
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    raw,
		}, nil

	case req.Method == http.MethodGet && cleanPath == "/calibration":
		p.mu.RLock()
		ests := ComputeCalibrations(p.accounts, p.observations)
		p.mu.RUnlock()
		raw, _ := json.Marshal(map[string]any{"ok": true, "estimates": ests})
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    raw,
		}, nil

	case req.Method == http.MethodGet && cleanPath == "/wakeup":
		p.mu.RLock()
		tasks := make([]WakeupTask, len(p.wakeupTasks))
		for i, t := range p.wakeupTasks {
			t.APIKey = ""
			tasks[i] = t
		}
		hist := append([]WakeupHistoryRecord(nil), p.wakeupHistory...)
		p.mu.RUnlock()
		raw, _ := json.Marshal(map[string]any{"ok": true, "tasks": tasks, "history": hist})
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    raw,
		}, nil

	case req.Method == http.MethodPost && cleanPath == "/refresh":
		if qv, err := url.ParseQuery(req.Query); err == nil {
			if acctID := strings.TrimSpace(qv.Get("account_id")); acctID != "" {
				var probeErr string
				if err := p.refreshSingleAccount(ctx, host, acctID, true); err != nil {
					probeErr = err.Error()
				}
				balText, maxPct := p.summarizeAccountTelemetry(acctID)
				raw, _ := json.Marshal(map[string]any{
					"ok":              probeErr == "",
					"refreshed":       true,
					"account_id":      acctID,
					"balance_text":    balText,
					"window_used_pct": maxPct,
					"probe_error":     probeErr,
				})
				return &sidecar.HTTPResponse{
					Status:  http.StatusOK,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body:    raw,
				}, nil
			}
		}
		_ = p.RunCron(ctx, "refresh_all_quotas")
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    []byte(`{"ok":true,"refreshed":true}`),
		}, nil

	case req.Method == http.MethodPost && cleanPath == "/claude-statusline":
		now := p.now()
		updates, sessCost, _, err := parseClaudeStatuslineWindows(req.Body, now)
		if err != nil {
			b, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
			return &sidecar.HTTPResponse{
				Status:  http.StatusBadRequest,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body:    b,
			}, nil
		}
		targetAcctID := ""
		if qv, err := url.ParseQuery(req.Query); err == nil {
			targetAcctID = strings.TrimSpace(qv.Get("account_id"))
		}
		applied := p.applyClaudeStatuslineUpdates(ctx, host, targetAcctID, updates, sessCost, now)
		b, _ := json.Marshal(map[string]any{"ok": true, "updated_windows": applied})
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    b,
		}, nil

	case req.Method == http.MethodPost && cleanPath == "/test-provider":
		var sp providerSyncPayload
		if err := json.Unmarshal(req.Body, &sp); err != nil {
			return &sidecar.HTTPResponse{
				Status:  http.StatusBadRequest,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body:    []byte(`{"ok":false,"error":"invalid test-provider JSON payload"}`),
			}, nil
		}
		raw := p.runDryTestProvider(ctx, sp)
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    raw,
		}, nil

	case req.Method == http.MethodPost && (cleanPath == "/sync-provider" || cleanPath == "/probe-provider"):
		var sp providerSyncPayload
		if err := json.Unmarshal(req.Body, &sp); err != nil || strings.TrimSpace(sp.ProviderID) == "" {
			return &sidecar.HTTPResponse{
				Status:  http.StatusBadRequest,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body:    []byte(`{"ok":false,"error":"provider_id is required"}`),
			}, nil
		}
		acctID, removed := p.upsertSyncedProviderAccount(ctx, host, sp)
		if removed || acctID == "" {
			return &sidecar.HTTPResponse{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body:    []byte(`{"ok":true,"synced":false,"removed":true}`),
			}, nil
		}
		forceProbe := cleanPath == "/probe-provider"
		var probeErr string
		if forceProbe || p.canProbeAccountByID(acctID) {
			if err := p.refreshSingleAccount(ctx, host, acctID, forceProbe); err != nil {
				probeErr = err.Error()
			}
		}
		balText, maxPct := p.summarizeAccountTelemetry(acctID)
		raw, _ := json.Marshal(map[string]any{
			"ok":              true,
			"synced":          true,
			"account_id":      acctID,
			"balance_text":    balText,
			"window_used_pct": maxPct,
			"probe_error":     probeErr,
		})
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    raw,
		}, nil

	case req.Method == http.MethodDelete && cleanPath == "/sync-provider":
		q, _ := url.ParseQuery(req.Query)
		provID := strings.TrimSpace(q.Get("provider_id"))
		removed := p.deleteSyncedProviderAccount(ctx, host, provID)
		raw, _ := json.Marshal(map[string]any{"ok": true, "removed": removed})
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    raw,
		}, nil

	default:
		return &sidecar.HTTPResponse{
			Status:  http.StatusNotFound,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    []byte(`{"ok":false,"error":"unknown quota-monitor route"}`),
		}, nil
	}
}

// GetPatches returns nil (quota-monitor uses native pages & named slots).
func (p *QuotaMonitorPlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) {
	return nil, nil
}

type providerSyncPayload struct {
	ProviderID       string  `json:"provider_id"`
	Name             string  `json:"name"`
	ProviderPlatform string  `json:"provider_platform"`
	Platform         string  `json:"platform"`
	Enabled          bool    `json:"enabled"`
	BaseURL          string  `json:"base_url"`
	EndpointURL      string  `json:"endpoint_url"`
	APIKey           string  `json:"api_key"`
	ExtraHeaderName  string  `json:"extra_header_name"`
	ExtraHeaderVal   string  `json:"extra_header_val"`
	JSONPathAvail    string  `json:"json_path_avail"`
	JSONPathTotal    string  `json:"json_path_total"`
	ValueScale       float64 `json:"value_scale"`
	Currency         string  `json:"currency"`
	ProxyURL         string  `json:"proxy_url"`
	CLIMode          bool    `json:"cli_mode"`
	CLIBinary        string  `json:"cli_binary"`
	CLIHomeDir       string  `json:"cli_home_dir"`
	GuardEnabled     bool    `json:"guard_enabled"`
	GuardPct         float64 `json:"guard_pct"`
}

func deriveSyncedEndpoint(platform, explicitURL, baseURL string, spec PlatformSpec) string {
	if ep := strings.TrimSpace(explicitURL); ep != "" {
		return ep
	}
	if platform == "newapi" || platform == "custom_http" {
		if b := strings.TrimRight(strings.TrimSpace(baseURL), "/"); b != "" {
			if u, err := url.Parse(b); err == nil && u.Scheme != "" && u.Host != "" {
				if platform == "newapi" {
					cleanedPath := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/v1")
					u.Path = cleanedPath
					return strings.TrimRight(u.String(), "/")
				}
				return b
			}
		}
	}
	return spec.DefaultEndpoint
}

func buildInitialWindowsForSpec(spec PlatformSpec, now time.Time) []WindowBucket {
	if spec.BuildWindows != nil {
		return spec.BuildWindows(now)
	}
	return nil
}

func (p *QuotaMonitorPlugin) upsertSyncedProviderAccount(ctx context.Context, host *sidecar.HostClient, sp providerSyncPayload) (string, bool) {
	provID := strings.TrimSpace(sp.ProviderID)
	if provID == "" {
		return "", false
	}
	if !sp.Enabled {
		removed := p.deleteSyncedProviderAccount(ctx, host, provID)
		return "", removed
	}

	spec := findPlatformSpec(nonEmpty(sp.Platform, "newapi"))
	now := p.now()
	syncID := "prov_sync_" + provID
	endpoint := deriveSyncedEndpoint(spec.ID, sp.EndpointURL, sp.BaseURL, spec)
	guardPct := sp.GuardPct
	if guardPct <= 0 {
		guardPct = 95
	}

	p.mu.Lock()
	idx := -1
	for i := range p.accounts {
		if p.accounts[i].ID == syncID || (p.accounts[i].ManagedByProvider && p.accounts[i].ProviderIDMatch == provID) {
			idx = i
			break
		}
	}

	var acct MonitoredAccount
	if idx >= 0 {
		acct = p.accounts[idx]
		if acct.Platform != spec.ID {
			acct.Windows = buildInitialWindowsForSpec(spec, now)
			acct.Balance = nil
		}
	} else {
		acct = MonitoredAccount{
			ID:        syncID,
			CreatedAt: now,
			Windows:   buildInitialWindowsForSpec(spec, now),
		}
	}

	acct.Name = nonEmpty(strings.TrimSpace(sp.Name), provID)
	acct.Platform = spec.ID
	acct.Category = spec.Category
	if acct.PlanBadge == "" {
		acct.PlanBadge = spec.DefaultBadge
	}
	acct.ProviderIDMatch = provID
	acct.PlatformMatch = strings.TrimSpace(sp.ProviderPlatform)
	acct.EndpointURL = endpoint
	if strings.TrimSpace(sp.APIKey) != "" {
		acct.APIKey = strings.TrimSpace(sp.APIKey)
	}
	acct.ExtraHeaderName = strings.TrimSpace(sp.ExtraHeaderName)
	acct.ExtraHeaderVal = strings.TrimSpace(sp.ExtraHeaderVal)
	acct.JSONPathAvail = strings.TrimSpace(sp.JSONPathAvail)
	acct.JSONPathTotal = strings.TrimSpace(sp.JSONPathTotal)
	acct.ValueScale = sp.ValueScale
	acct.Currency = nonEmpty(strings.TrimSpace(sp.Currency), spec.DefaultCurrency, "USD")
	acct.ProxyURL = strings.TrimSpace(sp.ProxyURL)
	acct.CLIMode = sp.CLIMode && spec.ID == "antigravity"
	acct.CLIBinary = strings.TrimSpace(sp.CLIBinary)
	acct.CLIHomeDir = strings.TrimSpace(sp.CLIHomeDir)
	acct.Enabled = true
	acct.ManagedByProvider = true
	acct.GuardEnabled = sp.GuardEnabled
	acct.GuardPct = guardPct
	acct.UpdatedAt = now

	if idx >= 0 {
		p.accounts[idx] = acct
	} else {
		p.accounts = append(p.accounts, acct)
	}
	p.saveLocked(ctx, host)
	p.mu.Unlock()
	return acct.ID, false
}

func (p *QuotaMonitorPlugin) deleteSyncedProviderAccount(ctx context.Context, host *sidecar.HostClient, provID string) bool {
	if provID == "" {
		return false
	}
	syncID := "prov_sync_" + provID
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.accounts[:0]
	removed := false
	for _, a := range p.accounts {
		if a.ID == syncID || (a.ManagedByProvider && a.ProviderIDMatch == provID) {
			removed = true
			continue
		}
		out = append(out, a)
	}
	if removed {
		p.accounts = out
		p.saveLocked(ctx, host)
	}
	return removed
}

func (p *QuotaMonitorPlugin) canProbeAccountByID(accountID string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, a := range p.accounts {
		if a.ID == accountID {
			return p.canProbeAccount(a)
		}
	}
	return false
}

func (p *QuotaMonitorPlugin) summarizeAccountTelemetry(accountID string) (string, float64) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, a := range p.accounts {
		if a.ID != accountID {
			continue
		}
		return formatTelemetrySummary(a.Balance, a.Windows)
	}
	return "", 0
}

func formatTelemetrySummary(b *BalanceDetail, wins []WindowBucket) (string, float64) {
	var maxPct float64
	for _, w := range wins {
		act, _ := bucketUsagePct(w, 0, 0)
		if act > maxPct {
			maxPct = act
		}
	}
	if b != nil {
		sym := currencySymbol(b.Currency)
		if b.Unlimited {
			return fmt.Sprintf("不限额 · 已用 %s%.2f", sym, b.Used), maxPct
		}
		if b.Total > 0 {
			return fmt.Sprintf("余 %s%.2f / %s%.2f (已用 %s%.2f)", sym, b.Available, sym, b.Total, sym, b.Used), maxPct
		}
		return fmt.Sprintf("余额 %s%.2f", sym, b.Available), maxPct
	}
	if maxPct > 0 {
		return fmt.Sprintf("窗口已用 %.1f%%", maxPct), maxPct
	}
	return "", 0
}

// runDryTestProvider probes an unsaved provider quota configuration without mutating state,
// returning resolved endpoint, attempted URLs, balance summary, latency, and actionable hints.
func (p *QuotaMonitorPlugin) runDryTestProvider(ctx context.Context, sp providerSyncPayload) []byte {
	spec := findPlatformSpec(nonEmpty(sp.Platform, "newapi"))
	now := p.now()
	endpoint := deriveSyncedEndpoint(spec.ID, sp.EndpointURL, sp.BaseURL, spec)

	acct := MonitoredAccount{
		ID:              "dry_test",
		Name:            nonEmpty(strings.TrimSpace(sp.Name), "test"),
		Platform:        spec.ID,
		Category:        spec.Category,
		PlanBadge:       spec.DefaultBadge,
		ProviderIDMatch: strings.TrimSpace(sp.ProviderID),
		PlatformMatch:   strings.TrimSpace(sp.ProviderPlatform),
		EndpointURL:     endpoint,
		APIKey:          strings.TrimSpace(sp.APIKey),
		ExtraHeaderName: strings.TrimSpace(sp.ExtraHeaderName),
		ExtraHeaderVal:  strings.TrimSpace(sp.ExtraHeaderVal),
		JSONPathAvail:   strings.TrimSpace(sp.JSONPathAvail),
		JSONPathTotal:   strings.TrimSpace(sp.JSONPathTotal),
		ValueScale:      sp.ValueScale,
		Currency:        nonEmpty(strings.TrimSpace(sp.Currency), spec.DefaultCurrency, "USD"),
		ProxyURL:        strings.TrimSpace(sp.ProxyURL),
		CLIMode:         sp.CLIMode && (spec.ID == "antigravity" || spec.ID == "codex_oauth" || spec.ID == "claude_oauth"),
		CLIBinary:       strings.TrimSpace(sp.CLIBinary),
		CLIHomeDir:      strings.TrimSpace(sp.CLIHomeDir),
		Enabled:         true,
		Windows:         buildInitialWindowsForSpec(spec, now),
	}

	isCLI := isAgyCLIModeAccount(acct) || isCodexCLIModeAccount(acct) || isClaudeCLIModeAccount(acct)
	if !spec.SupportsProbe && !isCLI && strings.TrimSpace(sp.EndpointURL) == "" {
		raw, _ := json.Marshal(map[string]any{
			"ok":           true,
			"platform":     spec.ID,
			"latency_ms":   1,
			"balance_text": "被动限流头与本地周期账本模式（无需远端余额接口）",
			"plan_badge":   spec.DefaultBadge,
			"hint":         "保存后，网关在每次转发请求时自动累计实占/预占 Token 与费用，并被动捕获上游限流响应头。",
		})
		return raw
	}

	start := time.Now()
	res, err := p.probeAccount(ctx, acct)
	latencyMs := int(time.Since(start).Milliseconds())
	if latencyMs < 1 {
		latencyMs = 1
	}

	var resolvedURL string
	var attempted []string
	if res != nil {
		if res.LatencyMs > 0 {
			latencyMs = res.LatencyMs
		}
		resolvedURL = res.ResolvedURL
		attempted = res.AttemptedURLs
	}

	if err != nil {
		hint := buildProbeErrorHint(spec.ID, err.Error(), sp.ExtraHeaderName)
		raw, _ := json.Marshal(map[string]any{
			"ok":             false,
			"platform":       spec.ID,
			"resolved_url":   nonEmpty(resolvedURL, endpoint),
			"attempted_urls": attempted,
			"latency_ms":     latencyMs,
			"error":          err.Error(),
			"hint":           hint,
		})
		return raw
	}

	if res != nil {
		if res.Balance != nil {
			acct.Balance = res.Balance
		}
		if res.PlanBadge != "" {
			acct.PlanBadge = res.PlanBadge
		}
		if res.ReplaceWindows && len(res.WindowUpdates) > 0 {
			nextWins := make([]WindowBucket, 0, len(res.WindowUpdates))
			for _, upd := range res.WindowUpdates {
				pct := upd.UsedPct
				nextWins = append(nextWins, WindowBucket{
					ID:            upd.BucketID,
					LabelZh:       nonEmpty(upd.LabelZh, upd.BucketID),
					LabelEn:       nonEmpty(upd.LabelEn, upd.BucketID),
					GroupTag:      upd.GroupTag,
					DurationHours: upd.DurationHours,
					RemoteUsedPct: &pct,
					ResetAt:       upd.ResetAt,
					Untouched:     upd.Untouched,
					Description:   upd.Description,
				})
			}
			acct.Windows = nextWins
		} else {
			for _, upd := range res.WindowUpdates {
				for i := range acct.Windows {
					if acct.Windows[i].ID == upd.BucketID {
						pct := upd.UsedPct
						acct.Windows[i].RemoteUsedPct = &pct
						if !upd.ResetAt.IsZero() {
							acct.Windows[i].ResetAt = upd.ResetAt
						}
					}
				}
			}
		}
	}

	balText, maxPct := formatTelemetrySummary(acct.Balance, acct.Windows)
	if balText == "" {
		balText = "探测连通正常（接口返回有效 JSON）"
	}
	raw, _ := json.Marshal(map[string]any{
		"ok":              true,
		"platform":        spec.ID,
		"resolved_url":    nonEmpty(resolvedURL, endpoint),
		"attempted_urls":  attempted,
		"latency_ms":      latencyMs,
		"balance_text":    balText,
		"plan_badge":      acct.PlanBadge,
		"window_used_pct": maxPct,
	})
	return raw
}

func buildProbeErrorHint(platform, errText, extraHdr string) string {
	low := strings.ToLower(errText)
	switch {
	case platform == "newapi" && strings.Contains(low, "404"):
		if extraHdr == "" {
			return "该中转站未命中常见余额接口（已自动尝试 New API / One API / Sub2API /v1/usage 与 /backend-api/wham/usage / /api/usage/token）。排查建议：① New API/One API 站点可在「独立查询密钥」填系统 Access Token 并填 New-Api-User=<用户ID> 走 /api/user/self；② 若为特殊路径的 Sub2API 或自建站，请切换「自定义 HTTP JSON 接口」；③ 若站点关闭余额接口，可改选「仅本地周期预算追踪」。"
		}
		return "所填 /api/user/self 地址返回 404，请检查「查询接口地址」是否包含正确域名与路径（例如 https://你的站点/api/user/self）。"
	case strings.Contains(low, "401") || strings.Contains(low, "403"):
		return "上游拒绝鉴权 (401/403)：请确认 API Key 有效，或该接口需在「独立查询密钥」填写专用系统 Access Token / Admin Key。"
	case strings.Contains(low, "未提取到数值"):
		return "接口返回了 JSON 但路径未匹配，请检查「可用余额 JSON 路径」（如 data.balance / data.quota）与换算系数。"
	default:
		return "请检查查询地址、代理网络以及密钥是否与所选平台模板匹配。"
	}
}

// RenderView renders the main overview page and the 3 host UI slots.
func (p *QuotaMonitorPlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	p.mu.Lock()
	now := p.now()
	p.sweepExpiredLeasesLocked(now)
	for i := range p.accounts {
		p.rollWindowsLocked(&p.accounts[i], now)
	}
	p.mu.Unlock()

	switch req.Kind {
	case "slot":
		switch req.SlotID {
		case sdui.SlotHomeBentoCards:
			return p.renderHomeBentoSlot(), nil
		case sdui.SlotProvidersRowBadges:
			return p.renderProviderRowBadgeSlot(req.ContextID), nil
		case sdui.SlotDesktopMenuBarQuickRows:
			return p.renderMenuBarSlot(), nil
		}
	}
	return p.renderOverviewPage(), nil
}

// HandleEvent handles interactive SDUI actions (tabs, refresh, add/edit/delete, reset window).
func (p *QuotaMonitorPlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	act := strings.TrimSpace(ev.ActionID)
	switch {
	case act == "filter_category":
		p.mu.Lock()
		p.activeCatIdx = resolveSegmentedIndex(ev.FormValues, "cat_tab", 5)
		p.mu.Unlock()
		return p.renderOverviewPage(), nil

	case act == "open_add_form":
		p.openEditorForPlatform("antigravity", nil)
		return p.renderOverviewPage(), nil

	case act == "quick_add_agy_local":
		toast := p.quickAddLocalAntigravity(ctx, host)
		resp := p.renderOverviewPage()
		resp.Toast = toast
		resp.RefreshHost = []string{"ui_manifest", "providers"}
		return resp, nil

	case act == "quick_add_codex_local":
		toast := p.quickAddLocalCodex(ctx, host)
		resp := p.renderOverviewPage()
		resp.Toast = toast
		resp.RefreshHost = []string{"ui_manifest", "providers"}
		return resp, nil

	case act == "quick_add_claude_local":
		toast := p.quickAddLocalClaude(ctx, host)
		resp := p.renderOverviewPage()
		resp.Toast = toast
		resp.RefreshHost = []string{"ui_manifest", "providers"}
		return resp, nil

	case strings.HasPrefix(act, "install_claude_bridge:"):
		acctID := strings.TrimPrefix(act, "install_claude_bridge:")
		p.mu.RLock()
		cfgDir := ""
		for _, a := range p.accounts {
			if a.ID == acctID {
				cfgDir = a.CLIHomeDir
				break
			}
		}
		p.mu.RUnlock()
		settingsPath, err := installClaudeStatuslineBridge(cfgDir)
		resp := p.renderOverviewPage()
		if err != nil {
			resp.Toast = &sdui.ToastMessage{Text: "安装 Claude statusLine 桥接失败：" + err.Error(), Tone: sdui.ToneDanger}
		} else {
			resp.Toast = &sdui.ToastMessage{Text: "已安装官方 statusLine 桥接（" + settingsPath + "），Claude Code 下一轮对话后自动同步 5h/周限", Tone: sdui.ToneSuccess}
		}
		return resp, nil

	case strings.HasPrefix(act, "quick_add:"):
		plat := strings.TrimPrefix(act, "quick_add:")
		p.openEditorForPlatform(plat, nil)
		return p.renderOverviewPage(), nil

	case act == "select_platform":
		platLabel := strings.TrimSpace(asString(ev.FormValues["draft_platform"]))
		platID := resolvePlatformIDFromLabel(platLabel)
		p.applyPlatformDefaultsToDraft(platID)
		return p.renderOverviewPage(), nil

	case act == "close_editor":
		p.mu.Lock()
		p.editorOpen = false
		p.editingID = ""
		p.mu.Unlock()
		return p.renderOverviewPage(), nil

	case strings.HasPrefix(act, "edit_acct:"):
		id := strings.TrimPrefix(act, "edit_acct:")
		p.mu.Lock()
		var found *MonitoredAccount
		for i := range p.accounts {
			if p.accounts[i].ID == id {
				cp := p.accounts[i]
				found = &cp
				break
			}
		}
		p.mu.Unlock()
		if found != nil {
			p.openEditorForPlatform(found.Platform, found)
		}
		return p.renderOverviewPage(), nil

	case act == "save_account":
		toast := p.saveDraftAccount(ctx, host, ev.FormValues)
		resp := p.renderOverviewPage()
		resp.Toast = toast
		resp.RefreshHost = []string{"ui_manifest", "providers"}
		return resp, nil

	case strings.HasPrefix(act, "delete_acct:"):
		id := strings.TrimSpace(strings.TrimPrefix(act, "delete_acct:"))
		p.mu.Lock()
		prev := append([]MonitoredAccount(nil), p.accounts...)
		next := make([]MonitoredAccount, 0, len(p.accounts))
		found := false
		removedName := ""
		removedManaged := false
		for _, a := range p.accounts {
			if a.ID == id {
				found = true
				removedName = a.Name
				removedManaged = a.ManagedByProvider
				continue
			}
			next = append(next, a)
		}
		var saveErr error
		if found {
			p.accounts = next
			if p.editingID == id {
				p.editorOpen = false
				p.editingID = ""
			}
			// Remove any in-flight reservations belonging to the deleted account.
			for reqID, leases := range p.reservations {
				kept := leases[:0]
				for _, ls := range leases {
					if ls.AccountID != id {
						kept = append(kept, ls)
					}
				}
				if len(kept) == 0 {
					delete(p.reservations, reqID)
				} else {
					p.reservations[reqID] = kept
				}
			}
			if saveErr = p.saveLocked(ctx, host); saveErr != nil {
				p.accounts = prev
			}
		}
		p.mu.Unlock()
		resp := p.renderOverviewPage()
		switch {
		case !found:
			resp.Toast = &sdui.ToastMessage{Text: "该监控账号已不存在，已刷新列表", Tone: sdui.ToneNeutral}
		case saveErr != nil:
			resp.Toast = &sdui.ToastMessage{Text: "删除失败（持久化异常）：" + saveErr.Error(), Tone: sdui.ToneDanger}
		case removedManaged:
			resp.Toast = &sdui.ToastMessage{Text: "已移除联动卡片「" + nonEmpty(removedName, id) + "」（如需永久关闭，请在「上游提供商」编辑页关闭额度查询）", Tone: sdui.ToneWarning}
			resp.RefreshHost = []string{"ui_manifest", "providers"}
		default:
			resp.Toast = &sdui.ToastMessage{Text: "已删除监控账号：" + nonEmpty(removedName, id), Tone: sdui.ToneSuccess}
			resp.RefreshHost = []string{"ui_manifest", "providers"}
		}
		return resp, nil

	case strings.HasPrefix(act, "reset_windows:"):
		id := strings.TrimPrefix(act, "reset_windows:")
		now := p.now()
		p.mu.Lock()
		for i := range p.accounts {
			if p.accounts[i].ID == id {
				for wi := range p.accounts[i].Windows {
					p.accounts[i].Windows[wi].UsedTokens = 0
					p.accounts[i].Windows[wi].UsedUSD = 0
					p.accounts[i].Windows[wi].RemoteUsedPct = nil
					dur := time.Duration(p.accounts[i].Windows[wi].DurationHours * float64(time.Hour))
					if dur > 0 {
						p.accounts[i].Windows[wi].ResetAt = now.Add(dur)
					}
				}
				p.accounts[i].UpdatedAt = now
				break
			}
		}
		p.saveLocked(ctx, host)
		p.mu.Unlock()
		resp := p.renderOverviewPage()
		resp.Toast = &sdui.ToastMessage{Text: "已重置该账号的本地窗口计数器", Tone: sdui.ToneSuccess}
		resp.RefreshHost = []string{"ui_manifest", "providers"}
		return resp, nil

	case strings.HasPrefix(act, "refresh_acct:"):
		id := strings.TrimPrefix(act, "refresh_acct:")
		err := p.refreshSingleAccount(ctx, host, id, true)
		resp := p.renderOverviewPage()
		if err != nil {
			resp.Toast = &sdui.ToastMessage{Text: "刷新失败（已保留上次缓存）：" + err.Error(), Tone: sdui.ToneWarning}
		} else {
			resp.Toast = &sdui.ToastMessage{Text: "余额与额度已更新", Tone: sdui.ToneSuccess}
		}
		resp.RefreshHost = []string{"ui_manifest", "providers"}
		return resp, nil

	case act == "refresh_all":
		p.mu.RLock()
		ids := make([]string, 0, len(p.accounts))
		for _, a := range p.accounts {
			if a.Enabled && p.canProbeAccount(a) {
				ids = append(ids, a.ID)
			}
		}
		p.mu.RUnlock()
		okCnt, failCnt := 0, 0
		for _, id := range ids {
			if err := p.refreshSingleAccount(ctx, host, id, true); err != nil {
				failCnt++
			} else {
				okCnt++
			}
		}
		resp := p.renderOverviewPage()
		if len(ids) == 0 {
			resp.Toast = &sdui.ToastMessage{Text: "当前账号均为网关实时本地追踪模式（无需远端轮询）", Tone: sdui.ToneNeutral}
		} else if failCnt == 0 {
			resp.Toast = &sdui.ToastMessage{Text: fmt.Sprintf("已刷新 %d 个账号的最新余额与额度", okCnt), Tone: sdui.ToneSuccess}
		} else {
			resp.Toast = &sdui.ToastMessage{Text: fmt.Sprintf("刷新完成：成功 %d 个，失败 %d 个", okCnt, failCnt), Tone: sdui.ToneWarning}
		}
		resp.RefreshHost = []string{"ui_manifest", "providers"}
		return resp, nil

	case act == "wakeup_add":
		now := p.now()
		name := nonEmpty(asString(ev.FormValues["wk_name"]), "5h 自动唤醒任务")
		acctID := strings.TrimSpace(asString(ev.FormValues["wk_account"]))
		model := nonEmpty(asString(ev.FormValues["wk_model"]), "gpt-5.4")
		rawTimes := strings.TrimSpace(asString(ev.FormValues["wk_times"]))
		var dailyTimes []string
		for _, part := range strings.Split(rawTimes, ",") {
			if t := strings.TrimSpace(part); t != "" {
				if _, ok := parseHHMM(t); ok {
					dailyTimes = append(dailyTimes, t)
				}
			}
		}
		qStart, qEnd := "", ""
		if quiet := strings.TrimSpace(asString(ev.FormValues["wk_quiet"])); strings.Contains(quiet, "-") {
			parts := strings.SplitN(quiet, "-", 2)
			qStart, qEnd = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		}
		task := WakeupTask{
			ID:              fmt.Sprintf("wk_%d", now.UnixNano()),
			Name:            name,
			Enabled:         true,
			AccountID:       acctID,
			Model:           model,
			Prompt:          defaultWakeupPrompt,
			MaxOutputTokens: defaultWakeupMaxTokens,
			APIKey:          strings.TrimSpace(asString(ev.FormValues["wk_api_key"])),
			DailyTimes:      dailyTimes,
			WakeOnReset:     true,
			QuietStart:      qStart,
			QuietEnd:        qEnd,
			CooldownMinutes: defaultWakeupCooldownMins,
			CreatedAt:       now,
		}
		p.mu.Lock()
		p.wakeupTasks = append(p.wakeupTasks, task)
		_ = p.saveLocked(ctx, host)
		p.mu.Unlock()
		resp := p.renderOverviewPage()
		resp.Toast = &sdui.ToastMessage{Text: "已添加唤醒任务：" + name, Tone: sdui.ToneSuccess}
		return resp, nil

	case strings.HasPrefix(act, "wakeup_toggle:"):
		id := strings.TrimPrefix(act, "wakeup_toggle:")
		p.mu.Lock()
		for i := range p.wakeupTasks {
			if p.wakeupTasks[i].ID == id {
				p.wakeupTasks[i].Enabled = !p.wakeupTasks[i].Enabled
				break
			}
		}
		_ = p.saveLocked(ctx, host)
		p.mu.Unlock()
		resp := p.renderOverviewPage()
		resp.Toast = &sdui.ToastMessage{Text: "已更新唤醒任务状态", Tone: sdui.ToneSuccess}
		return resp, nil

	case strings.HasPrefix(act, "wakeup_run:"):
		id := strings.TrimPrefix(act, "wakeup_run:")
		rec, err := p.executeWakeupTask(ctx, host, id, "manual", "")
		resp := p.renderOverviewPage()
		if err != nil {
			resp.Toast = &sdui.ToastMessage{Text: "唤醒执行失败：" + err.Error(), Tone: sdui.ToneWarning}
		} else {
			resp.Toast = &sdui.ToastMessage{Text: fmt.Sprintf("唤醒成功：%s (%dms)", rec.Model, rec.LatencyMs), Tone: sdui.ToneSuccess}
		}
		return resp, nil

	case strings.HasPrefix(act, "wakeup_delete:"):
		id := strings.TrimPrefix(act, "wakeup_delete:")
		p.mu.Lock()
		kept := p.wakeupTasks[:0]
		for _, t := range p.wakeupTasks {
			if t.ID != id {
				kept = append(kept, t)
			}
		}
		p.wakeupTasks = kept
		_ = p.saveLocked(ctx, host)
		p.mu.Unlock()
		resp := p.renderOverviewPage()
		resp.Toast = &sdui.ToastMessage{Text: "已删除唤醒任务", Tone: sdui.ToneNeutral}
		return resp, nil

	case act == "apply_calibration":
		p.mu.Lock()
		n := p.applyCalibratedLimitsLocked()
		_ = p.saveLocked(ctx, host)
		p.mu.Unlock()
		resp := p.renderOverviewPage()
		if n > 0 {
			resp.Toast = &sdui.ToastMessage{Text: fmt.Sprintf("已将 %d 个高/中置信校准值同步到窗口预算上限", n), Tone: sdui.ToneSuccess}
		} else {
			resp.Toast = &sdui.ToastMessage{Text: "暂无达到中/高置信度的校准窗口（需积累 ≥5% 实测消耗样本）", Tone: sdui.ToneNeutral}
		}
		return resp, nil
	}

	return p.renderOverviewPage(), nil
}

func (p *QuotaMonitorPlugin) openEditorForPlatform(platID string, existing *MonitoredAccount) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.editorOpen = true
	if existing != nil {
		p.editingID = existing.ID
		p.draftPlatform = existing.Platform
		p.draftName = existing.Name
		p.draftBadge = existing.PlanBadge
		p.draftProvMatch = existing.ProviderIDMatch
		p.draftEndpoint = existing.EndpointURL
		p.draftAPIKey = "" // keep secret blank unless replaced
		p.draftCLIMode = isCLIModeAccount(*existing)
		p.draftCLIBin = existing.CLIBinary
		p.draftCLIHome = existing.CLIHomeDir
		p.draftExtraHdr = existing.ExtraHeaderName
		p.draftExtraVal = existing.ExtraHeaderVal
		p.draftPathAvail = existing.JSONPathAvail
		p.draftPathTotal = existing.JSONPathTotal
		if existing.ValueScale > 0 && existing.ValueScale != 1 {
			p.draftScale = strconv.FormatFloat(existing.ValueScale, 'f', -1, 64)
		} else {
			p.draftScale = ""
		}
		p.draftCurrency = nonEmpty(existing.Currency, "USD")
		p.draftProxyURL = existing.ProxyURL
		p.draftGuard = existing.GuardEnabled
		if existing.GuardPct > 0 {
			p.draftGuardPct = fmt.Sprintf("%.0f", existing.GuardPct)
		} else {
			p.draftGuardPct = "95"
		}
		p.draftLimit5h = ""
		p.draftLimit7d = ""
		for _, w := range existing.Windows {
			if w.DurationHours <= 24 && p.draftLimit5h == "" && w.LimitUSD > 0 {
				p.draftLimit5h = strconv.FormatFloat(w.LimitUSD, 'f', -1, 64)
			} else if w.DurationHours > 24 && p.draftLimit7d == "" && w.LimitUSD > 0 {
				p.draftLimit7d = strconv.FormatFloat(w.LimitUSD, 'f', -1, 64)
			}
		}
		return
	}

	spec := findPlatformSpec(platID)
	p.editingID = ""
	p.draftPlatform = spec.ID
	p.draftName = spec.DefaultBadge
	p.draftBadge = spec.DefaultBadge
	p.draftProvMatch = ""
	p.draftEndpoint = spec.DefaultEndpoint
	p.draftAPIKey = ""
	p.draftCLIMode = spec.ID == "antigravity" || spec.ID == "codex_oauth" || spec.ID == "claude_oauth"
	p.draftCLIBin = ""
	p.draftCLIHome = ""
	p.draftExtraHdr = ""
	p.draftExtraVal = ""
	p.draftPathAvail = ""
	p.draftPathTotal = ""
	p.draftScale = ""
	p.draftCurrency = nonEmpty(spec.DefaultCurrency, "USD")
	p.draftProxyURL = ""
	p.draftGuard = false
	p.draftGuardPct = "95"
	p.draftLimit5h = ""
	p.draftLimit7d = ""
	if spec.ID == "custom_http" {
		p.draftPathAvail = "data.balance"
		p.draftScale = "1"
	}
	if spec.BuildWindows != nil {
		ws := spec.BuildWindows(p.now())
		if len(ws) >= 1 && ws[0].LimitUSD > 0 {
			p.draftLimit5h = strconv.FormatFloat(ws[0].LimitUSD, 'f', -1, 64)
		}
		if len(ws) >= 2 && ws[1].LimitUSD > 0 {
			p.draftLimit7d = strconv.FormatFloat(ws[1].LimitUSD, 'f', -1, 64)
		}
	}
}

func (p *QuotaMonitorPlugin) applyPlatformDefaultsToDraft(platID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	spec := findPlatformSpec(platID)
	p.draftPlatform = spec.ID
	if p.editingID == "" {
		p.draftName = spec.DefaultBadge
		p.draftBadge = spec.DefaultBadge
		p.draftEndpoint = spec.DefaultEndpoint
		p.draftCLIMode = spec.ID == "antigravity" || spec.ID == "codex_oauth" || spec.ID == "claude_oauth"
		p.draftCurrency = nonEmpty(spec.DefaultCurrency, "USD")
		if spec.ID == "custom_http" && p.draftPathAvail == "" {
			p.draftPathAvail = "data.balance"
		}
		if spec.BuildWindows != nil {
			ws := spec.BuildWindows(p.now())
			if len(ws) >= 1 && ws[0].LimitUSD > 0 {
				p.draftLimit5h = strconv.FormatFloat(ws[0].LimitUSD, 'f', -1, 64)
			}
			if len(ws) >= 2 && ws[1].LimitUSD > 0 {
				p.draftLimit7d = strconv.FormatFloat(ws[1].LimitUSD, 'f', -1, 64)
			}
		} else {
			p.draftLimit5h = ""
			p.draftLimit7d = ""
		}
	}
}

func (p *QuotaMonitorPlugin) saveDraftAccount(ctx context.Context, host *sidecar.HostClient, fv map[string]any) *sdui.ToastMessage {
	now := p.now()
	p.mu.Lock()
	platID := p.draftPlatform
	if rawPlat := strings.TrimSpace(asString(fv["draft_platform"])); rawPlat != "" {
		platID = resolvePlatformIDFromLabel(rawPlat)
	}
	spec := findPlatformSpec(platID)
	name := firstNonEmpty(strings.TrimSpace(asString(fv["draft_name"])), p.draftName, spec.DefaultBadge)
	badge := firstNonEmpty(strings.TrimSpace(asString(fv["draft_badge"])), p.draftBadge, spec.DefaultBadge)
	provMatch := strings.TrimSpace(asString(fv["draft_prov_match"]))
	endpoint := firstNonEmpty(strings.TrimSpace(asString(fv["draft_endpoint"])), spec.DefaultEndpoint)
	apiKey := strings.TrimSpace(asString(fv["draft_api_key"]))
	cliMode := p.draftCLIMode
	if b, ok := fv["draft_cli_mode"].(bool); ok {
		cliMode = b
	}
	if spec.ID != "antigravity" && spec.ID != "codex_oauth" && spec.ID != "claude_oauth" {
		cliMode = false
	}
	cliBin := strings.TrimSpace(asString(fv["draft_cli_bin"]))
	cliHome := strings.TrimSpace(asString(fv["draft_cli_home"]))
	extraHdr := strings.TrimSpace(asString(fv["draft_extra_hdr"]))
	extraVal := strings.TrimSpace(asString(fv["draft_extra_val"]))
	pathAvail := strings.TrimSpace(asString(fv["draft_path_avail"]))
	pathTotal := strings.TrimSpace(asString(fv["draft_path_total"]))
	scale := parseFloatLoose(asString(fv["draft_scale"]))
	if scale <= 0 {
		scale = 1
	}
	cur := firstNonEmpty(strings.ToUpper(strings.TrimSpace(asString(fv["draft_currency"]))), spec.DefaultCurrency, "USD")
	proxyURL := strings.TrimSpace(asString(fv["draft_proxy_url"]))
	guardOn := p.draftGuard
	if b, ok := fv["draft_guard"].(bool); ok {
		guardOn = b
	}
	guardPct := parseFloatLoose(asString(fv["draft_guard_pct"]))
	if guardPct <= 0 || guardPct > 100 {
		guardPct = 95
	}
	lim5h := parseFloatLoose(asString(fv["draft_limit_5h"]))
	lim7d := parseFloatLoose(asString(fv["draft_limit_7d"]))

	editID := p.editingID
	var targetID string
	if editID != "" {
		for i := range p.accounts {
			if p.accounts[i].ID != editID {
				continue
			}
			a := &p.accounts[i]
			a.Name = name
			a.Platform = spec.ID
			a.Category = spec.Category
			a.PlanBadge = badge
			a.ProviderIDMatch = provMatch
			a.PlatformMatch = spec.PlatformMatch
			a.EndpointURL = endpoint
			if apiKey != "" {
				a.APIKey = apiKey
			}
			a.CLIMode = cliMode
			a.CLIBinary = cliBin
			a.CLIHomeDir = cliHome
			a.ExtraHeaderName = extraHdr
			a.ExtraHeaderVal = extraVal
			a.JSONPathAvail = pathAvail
			a.JSONPathTotal = pathTotal
			a.ValueScale = scale
			a.Currency = cur
			a.ProxyURL = proxyURL
			a.GuardEnabled = guardOn
			a.GuardPct = guardPct
			a.UpdatedAt = now
			applyWindowLimits(a, lim5h, lim7d)
			targetID = a.ID
			break
		}
	} else {
		var windows []WindowBucket
		if spec.BuildWindows != nil {
			windows = spec.BuildWindows(now)
		}
		acct := MonitoredAccount{
			ID:              fmt.Sprintf("qm_%d", now.UnixNano()),
			Name:            name,
			Platform:        spec.ID,
			Category:        spec.Category,
			PlanBadge:       badge,
			ProviderIDMatch: provMatch,
			PlatformMatch:   spec.PlatformMatch,
			EndpointURL:     endpoint,
			APIKey:          apiKey,
			CLIMode:         cliMode,
			CLIBinary:       cliBin,
			CLIHomeDir:      cliHome,
			ExtraHeaderName: extraHdr,
			ExtraHeaderVal:  extraVal,
			JSONPathAvail:   pathAvail,
			JSONPathTotal:   pathTotal,
			ValueScale:      scale,
			Currency:        cur,
			ProxyURL:        proxyURL,
			Enabled:         true,
			GuardEnabled:    guardOn,
			GuardPct:        guardPct,
			Windows:         windows,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		applyWindowLimits(&acct, lim5h, lim7d)
		p.accounts = append(p.accounts, acct)
		targetID = acct.ID
	}

	p.editorOpen = false
	p.editingID = ""
	p.saveLocked(ctx, host)
	canProbe := false
	for _, a := range p.accounts {
		if a.ID == targetID && p.canProbeAccount(a) {
			canProbe = true
			break
		}
	}
	p.mu.Unlock()

	if canProbe {
		if err := p.refreshSingleAccount(ctx, host, targetID, true); err != nil {
			return &sdui.ToastMessage{Text: fmt.Sprintf("已保存「%s」，首次探测提示：%s", name, err.Error()), Tone: sdui.ToneWarning}
		}
		return &sdui.ToastMessage{Text: fmt.Sprintf("已保存「%s」并完成实时额度探测", name), Tone: sdui.ToneSuccess}
	}
	return &sdui.ToastMessage{Text: fmt.Sprintf("已保存监控账号「%s」", name), Tone: sdui.ToneSuccess}
}

func (p *QuotaMonitorPlugin) quickAddLocalAntigravity(ctx context.Context, host *sidecar.HostClient) *sdui.ToastMessage {
	now := p.now()
	p.mu.Lock()
	var existingID string
	for _, a := range p.accounts {
		if a.Platform == "antigravity" && isAgyCLIModeAccount(a) && strings.TrimSpace(a.CLIHomeDir) == "" {
			existingID = a.ID
			break
		}
	}
	if existingID == "" {
		spec := findPlatformSpec("antigravity")
		acct := MonitoredAccount{
			ID:            fmt.Sprintf("qm_agy_%d", now.UnixNano()),
			Name:          "本机 Antigravity (CLI 免登录)",
			Platform:      spec.ID,
			Category:      spec.Category,
			PlanBadge:     spec.DefaultBadge,
			PlatformMatch: spec.PlatformMatch,
			EndpointURL:   spec.DefaultEndpoint,
			Currency:      "USD",
			CLIMode:       true,
			Enabled:       true,
			GuardPct:      95,
			Windows:       spec.BuildWindows(now),
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		p.accounts = append(p.accounts, acct)
		existingID = acct.ID
		p.saveLocked(ctx, host)
	}
	p.editorOpen = false
	p.editingID = ""
	p.mu.Unlock()

	if err := p.refreshSingleAccount(ctx, host, existingID, true); err != nil {
		return &sdui.ToastMessage{Text: "已添加本机 Antigravity 监控，首次探测提示：" + err.Error(), Tone: sdui.ToneWarning}
	}
	return &sdui.ToastMessage{Text: "已通过本机 agy CLI 免登录同步实时额度！", Tone: sdui.ToneSuccess}
}

func (p *QuotaMonitorPlugin) quickAddLocalCodex(ctx context.Context, host *sidecar.HostClient) *sdui.ToastMessage {
	now := p.now()
	p.mu.Lock()
	var existingID string
	for _, a := range p.accounts {
		if a.Platform == "codex_oauth" && isCodexCLIModeAccount(a) && strings.TrimSpace(a.CLIHomeDir) == "" {
			existingID = a.ID
			break
		}
	}
	if existingID == "" {
		spec := findPlatformSpec("codex_oauth")
		acct := MonitoredAccount{
			ID:            fmt.Sprintf("qm_codex_%d", now.UnixNano()),
			Name:          "本机 Codex CLI (免登录)",
			Platform:      spec.ID,
			Category:      spec.Category,
			PlanBadge:     spec.DefaultBadge,
			PlatformMatch: spec.PlatformMatch,
			EndpointURL:   spec.DefaultEndpoint,
			Currency:      "USD",
			CLIMode:       true,
			Enabled:       true,
			GuardPct:      95,
			Windows:       spec.BuildWindows(now),
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		p.accounts = append(p.accounts, acct)
		existingID = acct.ID
		p.saveLocked(ctx, host)
	}
	p.editorOpen = false
	p.editingID = ""
	p.mu.Unlock()

	if err := p.refreshSingleAccount(ctx, host, existingID, true); err != nil {
		return &sdui.ToastMessage{Text: "已添加本机 Codex CLI 监控，首次探测提示：" + err.Error(), Tone: sdui.ToneWarning}
	}
	return &sdui.ToastMessage{Text: "已通过本机 Codex CLI 免登录同步实时额度！", Tone: sdui.ToneSuccess}
}

func (p *QuotaMonitorPlugin) quickAddLocalClaude(ctx context.Context, host *sidecar.HostClient) *sdui.ToastMessage {
	now := p.now()
	p.mu.Lock()
	var existingID string
	for _, a := range p.accounts {
		if a.Platform == "claude_oauth" && isClaudeCLIModeAccount(a) && strings.TrimSpace(a.CLIHomeDir) == "" {
			existingID = a.ID
			break
		}
	}
	if existingID == "" {
		spec := findPlatformSpec("claude_oauth")
		acct := MonitoredAccount{
			ID:            fmt.Sprintf("qm_claude_%d", now.UnixNano()),
			Name:          "本机 Claude Code (免登录)",
			Platform:      spec.ID,
			Category:      spec.Category,
			PlanBadge:     spec.DefaultBadge,
			PlatformMatch: spec.PlatformMatch,
			EndpointURL:   spec.DefaultEndpoint,
			Currency:      "USD",
			CLIMode:       true,
			Enabled:       true,
			GuardPct:      95,
			Windows:       spec.BuildWindows(now),
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		p.accounts = append(p.accounts, acct)
		existingID = acct.ID
		p.saveLocked(ctx, host)
	}
	p.editorOpen = false
	p.editingID = ""
	p.mu.Unlock()

	if err := p.refreshSingleAccount(ctx, host, existingID, true); err != nil {
		return &sdui.ToastMessage{Text: "已添加本机 Claude Code 监控，提示：" + err.Error(), Tone: sdui.ToneWarning}
	}
	return &sdui.ToastMessage{Text: "已接入本机 Claude Code（可点击卡片「安装 statusLine 桥接」实现直连自动同步 5h/周限）", Tone: sdui.ToneSuccess}
}

func (p *QuotaMonitorPlugin) applyClaudeStatuslineUpdates(ctx context.Context, host *sidecar.HostClient, targetAcctID string, updates []windowProbeUpdate, _ float64, now time.Time) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	idx := -1
	for i := range p.accounts {
		if targetAcctID != "" && p.accounts[i].ID == targetAcctID {
			idx = i
			break
		}
		if targetAcctID == "" && p.accounts[i].Platform == "claude_oauth" && p.accounts[i].Enabled {
			idx = i
			break
		}
	}
	if idx < 0 {
		spec := findPlatformSpec("claude_oauth")
		acct := MonitoredAccount{
			ID:            fmt.Sprintf("qm_claude_%d", now.UnixNano()),
			Name:          "本机 Claude Code (statusLine)",
			Platform:      spec.ID,
			Category:      spec.Category,
			PlanBadge:     spec.DefaultBadge,
			PlatformMatch: spec.PlatformMatch,
			EndpointURL:   spec.DefaultEndpoint,
			Currency:      "USD",
			CLIMode:       true,
			Enabled:       true,
			GuardPct:      95,
			Windows:       spec.BuildWindows(now),
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		p.accounts = append(p.accounts, acct)
		idx = len(p.accounts) - 1
	}

	acct := &p.accounts[idx]
	applied := 0
	for _, upd := range updates {
		matched := false
		for wi := range acct.Windows {
			if acct.Windows[wi].ID == upd.BucketID {
				pct := upd.UsedPct
				acct.Windows[wi].RemoteUsedPct = &pct
				acct.Windows[wi].Untouched = upd.Untouched
				if !upd.ResetAt.IsZero() {
					acct.Windows[wi].ResetAt = upd.ResetAt
				}
				matched = true
				applied++
				break
			}
		}
		if !matched {
			pct := upd.UsedPct
			acct.Windows = append(acct.Windows, WindowBucket{
				ID:            upd.BucketID,
				LabelZh:       nonEmpty(upd.LabelZh, upd.BucketID),
				LabelEn:       nonEmpty(upd.LabelEn, upd.BucketID),
				GroupTag:      upd.GroupTag,
				ModelPattern:  upd.ModelPattern,
				DurationHours: upd.DurationHours,
				RemoteUsedPct: &pct,
				ResetAt:       upd.ResetAt,
				Untouched:     upd.Untouched,
			})
			applied++
		}
	}
	if applied > 0 {
		acct.LastProbeOK = true
		acct.LastProbeError = ""
		acct.LastProbedAt = now
		acct.LastSuccessAt = now
		acct.LastPassiveAt = now
		acct.ProbeSource = "claude_statusline"
		acct.UpdatedAt = now
		p.saveLocked(ctx, host)
	}
	return applied
}

func applyWindowLimits(acct *MonitoredAccount, limShort, limLong float64) {
	if acct == nil || len(acct.Windows) == 0 {
		return
	}
	for i := range acct.Windows {
		if acct.Windows[i].DurationHours <= 24 && limShort > 0 {
			acct.Windows[i].LimitUSD = limShort
		} else if acct.Windows[i].DurationHours > 24 && limLong > 0 {
			acct.Windows[i].LimitUSD = limLong
		}
	}
}

// --- Meso SDUI Rendering ---

func (p *QuotaMonitorPlugin) renderOverviewPage() *sdui.UIResponse {
	p.mu.RLock()
	accounts := append([]MonitoredAccount(nil), p.accounts...)
	catIdx := p.activeCatIdx
	editorOpen := p.editorOpen
	warnPct := p.warnPct
	dangerPct := p.dangerPct
	inFlightReqs := len(p.reservations)
	now := p.now()

	// Snapshot reserved amounts per (account, bucket)
	resByKey := make(map[string][2]float64)
	for _, leases := range p.reservations {
		for _, ls := range leases {
			k := ls.AccountID + "|" + ls.BucketID
			cur := resByKey[k]
			cur[0] += float64(ls.ReservedTokens)
			cur[1] += ls.ReservedUSD
			resByKey[k] = cur
		}
	}
	p.mu.RUnlock()

	// Compute summary KPIs
	var totalUSD, totalCNY float64
	highAlertCount := 0
	for _, a := range accounts {
		if !a.Enabled {
			continue
		}
		if a.Balance != nil && !a.Balance.Unlimited {
			if strings.EqualFold(a.Balance.Currency, "CNY") {
				totalCNY += a.Balance.Available
			} else {
				totalUSD += a.Balance.Available
			}
			if a.Balance.Total > 0 && a.Balance.Available/a.Balance.Total <= 0.15 {
				highAlertCount++
			}
		}
		for _, w := range a.Windows {
			r := resByKey[a.ID+"|"+w.ID]
			actPct, _ := bucketUsagePct(w, int64(r[0]), r[1])
			if actPct >= warnPct {
				highAlertCount++
			}
		}
	}
	balText := "$0.00"
	switch {
	case totalUSD > 0 && totalCNY > 0:
		balText = fmt.Sprintf("$%.2f / ¥%.2f", totalUSD, totalCNY)
	case totalCNY > 0:
		balText = fmt.Sprintf("¥%.2f", totalCNY)
	case totalUSD > 0:
		balText = fmt.Sprintf("$%.2f", totalUSD)
	}

	alertTone := sdui.ToneSuccess
	if highAlertCount > 0 {
		alertTone = sdui.ToneDanger
	}

	kpiGrid := sdui.Grid(4,
		sdui.KpiMetric("已监控账号", fmt.Sprintf("%d", len(accounts)), fmt.Sprintf("支持 %d+ 主流平台", len(platformCatalog)), sdui.ToneAccent),
		sdui.KpiMetric("汇总可用余额", balText, "官方 API 与中转站直查汇总", sdui.ToneSuccess),
		sdui.KpiMetric("高危预警窗口", fmt.Sprintf("%d", highAlertCount), fmt.Sprintf("使用率 ≥ %.0f%% 或低余额", warnPct), alertTone),
		sdui.KpiMetric("在途预占请求", fmt.Sprintf("%d", inFlightReqs), "实时显示紫色斜纹预占段", sdui.ToneNeutral),
	).WithID("qm-kpi-grid")

	catLabels := []string{"全部", "订阅窗口", "API 余额", "中转站", "本地预算"}
	if catIdx < 0 || catIdx >= len(catLabels) {
		catIdx = 0
	}
	toolbar := sdui.Row(
		sdui.Segmented("cat_tab", catLabels, catLabels[catIdx]).
			WithID("qm-cat-seg").
			WithAction("filter_category").
			WithProp("value", catIdx),
		sdui.Spacer(12),
		sdui.Button("⚡ 免登录接入本机 Antigravity", "quick_add_agy_local", sdui.ToneNeutral).WithID("qm-quick-agy-local"),
		sdui.Button("⚡ 免登录接入本机 Codex CLI", "quick_add_codex_local", sdui.ToneNeutral).WithID("qm-quick-codex-local"),
		sdui.Button("⚡ 免登录接入本机 Claude Code", "quick_add_claude_local", sdui.ToneNeutral).WithID("qm-quick-claude-local"),
		sdui.Button("立即刷新全部", "refresh_all", sdui.ToneNeutral).WithID("qm-refresh-all"),
		sdui.Button("+ 添加监控账号", "open_add_form", sdui.ToneAccent).WithID("qm-open-add"),
	).WithID("qm-toolbar").WithProp("wrap", true)

	children := []sdui.UINode{kpiGrid, toolbar}

	if editorOpen {
		children = append(children, p.renderAccountEditorCard())
	}

	// Filter accounts by active category tab
	filtered := make([]MonitoredAccount, 0, len(accounts))
	for _, a := range accounts {
		switch catIdx {
		case 1:
			if a.Category != CatSubscription {
				continue
			}
		case 2:
			if a.Category != CatAPIBalance {
				continue
			}
		case 3:
			if a.Category != CatRelay {
				continue
			}
		case 4:
			if a.Category != CatLocalBudget {
				continue
			}
		}
		filtered = append(filtered, a)
	}

	if len(accounts) == 0 && !editorOpen {
		children = append(children, p.renderQuickStartCard())
	} else if len(filtered) == 0 && !editorOpen {
		children = append(children, sdui.MesoCard("该分类下暂无监控账号",
			sdui.Text("点击右上角「+ 添加监控账号」即可配置该分类的余额或 5h/周限窗口监控。").WithProp("muted", true),
		).WithID("qm-empty-cat"))
	} else {
		for _, acct := range filtered {
			children = append(children, p.renderAccountQuotaCard(acct, resByKey, warnPct, dangerPct, now))
		}
	}

	p.mu.RLock()
	wakeupTasks := append([]WakeupTask(nil), p.wakeupTasks...)
	wakeupHistory := append([]WakeupHistoryRecord(nil), p.wakeupHistory...)
	observations := append([]QuotaObservation(nil), p.observations...)
	p.mu.RUnlock()
	children = append(children, p.renderCalibrationSection(accounts, observations))
	children = append(children, p.renderWakeupSection(accounts, wakeupTasks, wakeupHistory))

	root := sdui.Column(children...).WithID("qm-root")
	return &sdui.UIResponse{Root: &root}
}

func (p *QuotaMonitorPlugin) renderQuickStartCard() sdui.UINode {
	return sdui.MesoCard("快速接入余额与额度监控（支持 15+ 平台）",
		sdui.Text("融合「上游官方余额/额度 API 直查 + 响应头被动捕获 + 网关实占/预占实时账本」，一站掌握所有订阅号池、官方 API 与中转站剩余额度。").
			WithProp("muted", true),
		sdui.Divider(),
		sdui.Row(
			sdui.Button("⚡ 一键接入本机 Antigravity（免登录）", "quick_add_agy_local", sdui.ToneAccent),
			sdui.Button("⚡ 一键接入本机 Codex CLI（免登录）", "quick_add_codex_local", sdui.ToneAccent),
			sdui.Button("⚡ 一键接入本机 Claude Code（免登录）", "quick_add_claude_local", sdui.ToneAccent),
			sdui.Button("+ Antigravity（高级/多号配置）", "quick_add:antigravity", sdui.ToneNeutral),
			sdui.Button("+ Claude Code（高级/OAuth 配置）", "quick_add:claude_oauth", sdui.ToneNeutral),
			sdui.Button("+ OpenAI Codex（高级/多号配置）", "quick_add:codex_oauth", sdui.ToneNeutral),
			sdui.Button("+ DeepSeek 余额", "quick_add:deepseek", sdui.ToneNeutral),
			sdui.Button("+ Moonshot Kimi 余额", "quick_add:moonshot", sdui.ToneNeutral),
			sdui.Button("+ OpenRouter 额度", "quick_add:openrouter", sdui.ToneNeutral),
			sdui.Button("+ 硅基流动余额", "quick_add:siliconflow", sdui.ToneNeutral),
			sdui.Button("+ New API / One API 中转站", "quick_add:newapi", sdui.ToneNeutral),
			sdui.Button("+ 自定义 HTTP JSON 接口", "quick_add:custom_http", sdui.ToneNeutral),
			sdui.Button("+ 本地周期预算追踪", "quick_add:local_budget", sdui.ToneNeutral),
		).WithID("qm-quick-add-row").WithProp("wrap", true),
	).WithID("qm-quickstart-card")
}

func (p *QuotaMonitorPlugin) renderAccountEditorCard() sdui.UINode {
	p.mu.RLock()
	editID := p.editingID
	platID := nonEmpty(p.draftPlatform, "antigravity")
	name := p.draftName
	badge := p.draftBadge
	provMatch := p.draftProvMatch
	endpoint := p.draftEndpoint
	cliMode := p.draftCLIMode
	cliBin := p.draftCLIBin
	cliHome := p.draftCLIHome
	extraHdr := p.draftExtraHdr
	extraVal := p.draftExtraVal
	pathAvail := p.draftPathAvail
	pathTotal := p.draftPathTotal
	scale := p.draftScale
	cur := nonEmpty(p.draftCurrency, "USD")
	proxyURL := p.draftProxyURL
	lim5h := p.draftLimit5h
	lim7d := p.draftLimit7d
	guardOn := p.draftGuard
	guardPct := nonEmpty(p.draftGuardPct, "95")
	p.mu.RUnlock()

	spec := findPlatformSpec(platID)
	platOptions := make([]string, 0, len(platformCatalog))
	selectedPlatLbl := spec.LabelZh
	for _, sp := range platformCatalog {
		platOptions = append(platOptions, sp.LabelZh)
	}

	title := "添加余额 / 额度监控账号"
	if editID != "" {
		title = "编辑监控账号：" + name
	}

	fields := []sdui.UINode{
		sdui.Select("draft_platform", platOptions, selectedPlatLbl).
			WithID("qm-ed-plat").
			WithAction("select_platform").
			WithProp("label", "平台模板"),
		sdui.Text(spec.ProbeHintZh).WithProp("muted", true).WithProp("size", 11.5),
		sdui.Grid(2,
			sdui.Input("draft_name", "例如：主号 Ultra / DeepSeek 充值", name).WithID("qm-ed-name").WithProp("label", "账号显示名称"),
			sdui.Input("draft_badge", "例如：Google AI Ultra · 20x", badge).WithID("qm-ed-badge").WithProp("label", "套餐 / 倍率徽章"),
		),
		sdui.Grid(2,
			sdui.Input("draft_prov_match", "可选：绑定网关 provider_id 以统计实占/预占", provMatch).WithID("qm-ed-prov").WithProp("label", "绑定上游渠道 ID（可选）"),
			sdui.Select("draft_currency", []string{"USD", "CNY", "EUR"}, cur).WithID("qm-ed-cur").WithProp("label", "结算币种"),
		),
	}

	if platID == "antigravity" {
		fields = append(fields,
			sdui.SettingRow(
				"本机 agy CLI 免登录直查（推荐 · 0 Token 消耗）",
				"自动调用本机已登录的 agy -p \"/usage\" --output-format json，无需填写 OAuth Token，自动发现所有配额池",
				sdui.Switch("draft_cli_mode", cliMode).WithID("qm-ed-climode"),
			),
			sdui.Grid(2,
				sdui.Input("draft_cli_bin", "留空自动查找 agy / ~/.local/bin/agy", cliBin).WithID("qm-ed-clibin").WithProp("label", "agy CLI 路径（可选）"),
				sdui.Input("draft_cli_home", "可选：多账号隔离 HOME 目录", cliHome).WithID("qm-ed-clihome").WithProp("label", "多账号 HOME 目录（可选）"),
			),
		)
	} else if platID == "codex_oauth" {
		fields = append(fields,
			sdui.SettingRow(
				"本机 Codex CLI 免登录直查（推荐 · 0 Token 消耗）",
				"自动通过官方 codex app-server --listen stdio:// 读取 5h/周限配额与 Credits，无需填写 OAuth Token",
				sdui.Switch("draft_cli_mode", cliMode).WithID("qm-ed-climode"),
			),
			sdui.Grid(2,
				sdui.Input("draft_cli_bin", "留空自动查找 codex / ~/.local/bin/codex", cliBin).WithID("qm-ed-clibin").WithProp("label", "codex CLI 路径（可选）"),
				sdui.Input("draft_cli_home", "可选：多账号隔离 CODEX_HOME 目录", cliHome).WithID("qm-ed-clihome").WithProp("label", "多账号 CODEX_HOME 目录（可选）"),
			),
		)
	} else if platID == "claude_oauth" {
		fields = append(fields,
			sdui.SettingRow(
				"本机 Claude Code 免登录同步（推荐 · 0 额外请求）",
				"经官方 claude auth status 识别订阅等级，配合官方 statusLine 桥接或网关响应头自动同步 5h/周限",
				sdui.Switch("draft_cli_mode", cliMode).WithID("qm-ed-climode"),
			),
			sdui.Grid(2,
				sdui.Input("draft_cli_bin", "留空自动查找 claude / ~/.local/bin/claude", cliBin).WithID("qm-ed-clibin").WithProp("label", "claude CLI 路径（可选）"),
				sdui.Input("draft_cli_home", "可选：多账号 CLAUDE_CONFIG_DIR 目录（默认 ~/.claude）", cliHome).WithID("qm-ed-clihome").WithProp("label", "CLAUDE_CONFIG_DIR 目录（可选）"),
			),
		)
	}

	if spec.SupportsProbe || platID == "custom_http" || platID == "newapi" {
		keyPlaceholder := "API Key 或 OAuth Bearer Token（编辑留空保持原值）"
		if platID == "antigravity" || platID == "codex_oauth" || platID == "claude_oauth" {
			keyPlaceholder = "CLI 免登录模式下无需填写；仅在切换云端 HTTP 模式时提供 OAuth Token"
		}
		fields = append(fields,
			sdui.Input("draft_endpoint", "余额/额度查询 URL", endpoint).WithID("qm-ed-url").WithProp("label", "查询接口地址 (URL)"),
			sdui.SecretInput("draft_api_key", keyPlaceholder).WithID("qm-ed-key").WithProp("label", "认证密钥 / OAuth Token"),
		)
	}

	if platID == "newapi" || platID == "custom_http" {
		fields = append(fields,
			sdui.Grid(2,
				sdui.Input("draft_extra_hdr", "例如：New-Api-User 或 x-api-key", extraHdr).WithID("qm-ed-ehdr").WithProp("label", "自定义请求头名（可选）"),
				sdui.Input("draft_extra_val", "例如：1（用户 ID）", extraVal).WithID("qm-ed-eval").WithProp("label", "自定义请求头值（可选）"),
			),
		)
	}
	if platID == "custom_http" {
		fields = append(fields,
			sdui.Grid(3,
				sdui.Input("draft_path_avail", "data.available_balance", pathAvail).WithID("qm-ed-pa").WithProp("label", "可用余额 JSON 路径"),
				sdui.Input("draft_path_total", "data.total_balance（可选）", pathTotal).WithID("qm-ed-pt").WithProp("label", "总额度 JSON 路径"),
				sdui.Input("draft_scale", "1 或 0.000002", scale).WithID("qm-ed-scale").WithProp("label", "数值缩放系数"),
			),
		)
	}

	if spec.BuildWindows != nil {
		fields = append(fields,
			sdui.Grid(2,
				sdui.Input("draft_limit_5h", "例如：600（美元等价上限）", lim5h).WithID("qm-ed-l5h").WithProp("label", "短窗口限额（5h/日 · USD）"),
				sdui.Input("draft_limit_7d", "例如：2400（美元等价上限）", lim7d).WithID("qm-ed-l7d").WithProp("label", "长窗口限额（周/月 · USD）"),
			),
		)
	}

	footerBtns := make([]sdui.UINode, 0, 4)
	if editID != "" {
		footerBtns = append(footerBtns,
			sdui.Button("删除此账号", "delete_acct:"+editID, sdui.ToneDanger).WithID("qm-ed-del-"+editID),
		)
	}
	footerBtns = append(footerBtns,
		sdui.Spacer(0),
		sdui.Button("取消", "close_editor", sdui.ToneNeutral).WithID("qm-ed-cancel"),
		sdui.Button("保存并探测", "save_account", sdui.ToneAccent).WithID("qm-ed-save"),
	)

	fields = append(fields,
		sdui.Grid(2,
			sdui.Input("draft_proxy_url", "可选：http://127.0.0.1:7890", proxyURL).WithID("qm-ed-proxy").WithProp("label", "探测代理地址（可选）"),
			sdui.Input("draft_guard_pct", "95", guardPct).WithID("qm-ed-gpct").WithProp("label", "高占用保护阈值 (%)"),
		),
		sdui.SettingRow("高占用自动保护（触发切备用号）", "当窗口实占+预占达到上方阈值时返回 429，使调度器自动切换至备用上游", sdui.Switch("draft_guard", guardOn).WithID("qm-ed-guard")),
		sdui.Row(footerBtns...).WithID("qm-ed-footer"),
	)

	return sdui.MesoCard(title, fields...).WithID("qm-editor-card")
}

func (p *QuotaMonitorPlugin) renderAccountQuotaCard(
	acct MonitoredAccount,
	resByKey map[string][2]float64,
	warnPct, dangerPct float64,
	now time.Time,
) sdui.UINode {
	// Determine worst-case status tone
	cardTone := sdui.ToneSuccess
	statusLbl := "额度充足"
	var maxPct float64
	for _, w := range acct.Windows {
		r := resByKey[acct.ID+"|"+w.ID]
		actPct, _ := bucketUsagePct(w, int64(r[0]), r[1])
		if actPct > maxPct {
			maxPct = actPct
		}
	}
	if maxPct >= dangerPct {
		cardTone = sdui.ToneDanger
		statusLbl = "高危预警"
	} else if maxPct >= warnPct {
		cardTone = sdui.ToneWarning
		statusLbl = "接近上限"
	} else if acct.LastProbeError != "" && acct.Balance == nil && len(acct.Windows) == 0 {
		cardTone = sdui.ToneWarning
		statusLbl = "探测异常"
	}

	leftMeta := []sdui.UINode{
		sdui.Text("可用额度 · " + acct.Name).WithID("qm-title-" + acct.ID).WithProp("weight", "semibold").WithProp("size", 14),
		sdui.StatusPill(statusLbl, cardTone).WithID("qm-status-" + acct.ID),
	}
	if acct.PlanBadge != "" {
		leftMeta = append(leftMeta, sdui.Badge(acct.PlanBadge, sdui.ToneNeutral).WithID("qm-plan-"+acct.ID))
	}
	if acct.ManagedByProvider {
		leftMeta = append(leftMeta, sdui.Badge("联动上游渠道", sdui.ToneSuccess).WithID("qm-managed-"+acct.ID))
	} else {
		leftMeta = append(leftMeta, sdui.Badge("手动添加", sdui.ToneNeutral).WithID("qm-manual-"+acct.ID))
	}
	if isAgyCLIModeAccount(acct) {
		leftMeta = append(leftMeta, sdui.Badge("agy CLI 免登录", sdui.ToneAccent).WithID("qm-cli-"+acct.ID))
	} else if isCodexCLIModeAccount(acct) {
		leftMeta = append(leftMeta, sdui.Badge("Codex CLI 免登录", sdui.ToneAccent).WithID("qm-cli-"+acct.ID))
	} else if isClaudeCLIModeAccount(acct) {
		leftMeta = append(leftMeta, sdui.Badge("Claude CLI 免登录", sdui.ToneAccent).WithID("qm-cli-"+acct.ID))
	}
	if acct.GuardEnabled {
		leftMeta = append(leftMeta, sdui.StatusPill(fmt.Sprintf("保护 %.0f%%", nonZeroFloat(acct.GuardPct, 95)), sdui.ToneAccent).WithID("qm-guard-"+acct.ID))
	}

	actionNodes := make([]sdui.UINode, 0, 5)
	if isClaudeCLIModeAccount(acct) {
		actionNodes = append(actionNodes, sdui.Button("安装 statusLine 桥接", "install_claude_bridge:"+acct.ID, sdui.ToneNeutral).WithID("qm-claude-bridge-"+acct.ID))
	}
	if p.canProbeAccount(acct) {
		actionNodes = append(actionNodes, sdui.Button("刷新", "refresh_acct:"+acct.ID, sdui.ToneNeutral).WithID("qm-refresh-"+acct.ID))
	}
	if len(acct.Windows) > 0 {
		actionNodes = append(actionNodes, sdui.Button("重置窗口", "reset_windows:"+acct.ID, sdui.ToneNeutral).WithID("qm-reset-"+acct.ID))
	}
	actionNodes = append(actionNodes,
		sdui.Button("编辑", "edit_acct:"+acct.ID, sdui.ToneNeutral).WithID("qm-edit-"+acct.ID),
		sdui.Button("删除", "delete_acct:"+acct.ID, sdui.ToneDanger).WithID("qm-del-"+acct.ID),
	)

	cardChildren := []sdui.UINode{
		sdui.Row(
			sdui.Row(leftMeta...).WithID("qm-meta-"+acct.ID).WithProp("wrap", true),
			sdui.Row(actionNodes...).WithID("qm-actions-"+acct.ID).WithProp("wrap", true),
		).WithID("qm-hdr-"+acct.ID).WithProp("justify", "between").WithProp("wrap", true),
	}

	// 1. Direct API Balance section (if present)
	if acct.Balance != nil {
		b := acct.Balance
		sym := currencySymbol(b.Currency)
		if b.Unlimited {
			cardChildren = append(cardChildren, sdui.KeyValueRow("账户余额", fmt.Sprintf("不限额 · 累计已用 %s%.2f", sym, b.Used)))
		} else if b.Total > 0 && b.Used > 0 {
			usedPct := (b.Used / b.Total) * 100.0
			if usedPct > 100 {
				usedPct = 100
			}
			cardChildren = append(cardChildren,
				sdui.QuotaProgress(
					"余额使用率",
					fmt.Sprintf("· 剩余 %s%.2f / 总额 %s%.2f", sym, b.Available, sym, b.Total),
					fmt.Sprintf("已用 %.1f%%", usedPct),
					usedPct,
					0,
				).WithID("qm-bal-"+acct.ID).WithProp("warn_pct", warnPct).WithProp("danger_pct", dangerPct),
			)
		} else {
			cardChildren = append(cardChildren, sdui.KeyValueRow("当前可用余额", fmt.Sprintf("%s%.2f %s", sym, b.Available, nonEmpty(b.Currency, "USD"))))
		}
		if b.Granted > 0 || b.ToppedUp > 0 {
			cardChildren = append(cardChildren, sdui.KeyValueRow("余额构成", fmt.Sprintf("赠金/代金券 %s%.2f · 充值现金 %s%.2f", sym, b.Granted, sym, b.ToppedUp)))
		}
		if b.DailyUsedUSD > 0 || b.WeeklyUsedUSD > 0 || b.MonthlyUsedUSD > 0 {
			cardChildren = append(cardChildren, sdui.KeyValueRow("周期消耗", fmt.Sprintf("今日 $%.2f · 本周 $%.2f · 本月 $%.2f", b.DailyUsedUSD, b.WeeklyUsedUSD, b.MonthlyUsedUSD)))
		}
	}

	// 2. Multi-bucket rolling windows arranged 2-per-row (e.g. 5h | Weekly per model pool)
	if len(acct.Windows) > 0 {
		rows := pairWindowBuckets(acct.Windows)
		hasAnyPace := false
		for ri, row := range rows {
			tiles := make([]sdui.UINode, 0, len(row))
			for _, w := range row {
				r := resByKey[acct.ID+"|"+w.ID]
				actPct, resPct := bucketUsagePct(w, int64(r[0]), r[1])
				pacePct := windowPacePct(w, now)
				if pacePct > 0 && pacePct < 100 {
					hasAnyPace = true
				}

				remPct := clampFloat(100.0-actPct, 0, 100)
				detail := ""
				if w.UsedTokens > 0 || w.UsedUSD > 0 {
					detail = fmt.Sprintf("· %s ($%.2f)", formatCompactTokens(w.UsedTokens), w.UsedUSD)
				} else if w.RemoteUsedPct == nil && w.LimitUSD > 0 {
					detail = fmt.Sprintf("· 限额 $%.0f", w.LimitUSD)
				}
				countdown := formatResetCountdown(w.ResetAt, now)
				if w.Untouched {
					countdown = "满额待机"
				}
				paceHint := ""
				if pacePct >= 5 && actPct >= pacePct+15 {
					paceHint = " · 消耗偏快"
				}
				footerLeft := fmt.Sprintf("已用 %.1f%%%s", actPct, paceHint)
				if resPct > 0 {
					footerLeft = fmt.Sprintf("已用 %.1f%% (+%.1f%% 预占)%s", actPct, resPct, paceHint)
				}

				bar := sdui.QuotaProgress(w.LabelZh, detail, fmt.Sprintf("剩 %.1f%%", remPct), actPct, resPct).
					WithID(fmt.Sprintf("qm-win-%s-%s", acct.ID, w.ID)).
					WithProp("tile", true).
					WithProp("right_accent", true).
					WithProp("height", 6).
					WithProp("footer_left", footerLeft).
					WithProp("footer_right", countdown).
					WithProp("warn_pct", warnPct).
					WithProp("danger_pct", dangerPct)
				if pacePct > 0 && pacePct < 100 {
					bar = bar.WithProp("pace_pct", pacePct)
				}
				tiles = append(tiles, bar)
			}

			if len(tiles) == 2 {
				cardChildren = append(cardChildren,
					sdui.Grid(2, tiles...).WithID(fmt.Sprintf("qm-win-row-%s-%d", acct.ID, ri)).WithProp("gap", 10),
				)
			} else if len(tiles) == 1 {
				cardChildren = append(cardChildren, tiles[0])
			}
		}

		cardChildren = append(cardChildren,
			sdui.QuotaProgress("", "", "", 0, 0).
				WithID("qm-legend-"+acct.ID).
				WithProp("legend_only", true).
				WithProp("has_pace", hasAnyPace),
		)
	}

	// 3. Footer telemetry line (probe status / passive header timestamp / error)
	var metaParts []string
	if acct.ProviderIDMatch != "" {
		metaParts = append(metaParts, "绑定渠道: "+acct.ProviderIDMatch)
	}
	if acct.ProbeSource == "agy_cli" {
		metaParts = append(metaParts, "数据源: 官方 agy /usage")
	} else if acct.ProbeSource == "codex_cli" {
		metaParts = append(metaParts, "数据源: 官方 codex app-server")
	} else if acct.ProbeSource == "claude_statusline" {
		metaParts = append(metaParts, "数据源: 官方 Claude statusLine")
	} else if acct.ProbeSource == "claude_cli" {
		metaParts = append(metaParts, "已识别 Claude 登录态（等待 statusLine 或网关响应头同步 5h/周限）")
	}
	if !acct.LastProbedAt.IsZero() {
		if acct.LastProbeOK {
			metaParts = append(metaParts, fmt.Sprintf("上次探测: %s (%dms)", acct.LastProbedAt.Local().Format("15:04:05"), acct.LastProbeLatency))
		} else if acct.LastProbeError != "" {
			if !acct.LastSuccessAt.IsZero() {
				ageMin := max(1, int(now.Sub(acct.LastSuccessAt).Minutes()))
				metaParts = append(metaParts, fmt.Sprintf("缓存于 %d 分钟前 · 刷新失败: %s", ageMin, acct.LastProbeError))
			} else {
				metaParts = append(metaParts, "最近探测异常: "+acct.LastProbeError)
			}
		}
	}
	if !acct.LastPassiveAt.IsZero() {
		metaParts = append(metaParts, "响应头同步: "+acct.LastPassiveAt.Local().Format("15:04:05"))
	}
	if len(metaParts) > 0 {
		txt := sdui.Text(strings.Join(metaParts, " · ")).WithProp("size", 11)
		if acct.LastProbeError != "" && !acct.LastProbeOK {
			txt = txt.WithTone(sdui.ToneWarning)
		} else {
			txt = txt.WithProp("muted", true)
		}
		cardChildren = append(cardChildren, txt)
	}

	return sdui.MesoCard("", cardChildren...).WithID("qm-card-" + acct.ID)
}

// pairWindowBuckets groups rolling windows into 2-per-row rows while preserving GroupTag pools
// (e.g. [5h (Gemini), 周限 (Gemini)] on row 1 and [5h (Claude & GPT), 周限 (Claude & GPT)] on row 2).
func pairWindowBuckets(windows []WindowBucket) [][]WindowBucket {
	if len(windows) == 0 {
		return nil
	}
	type bucketGroup struct {
		tag  string
		list []WindowBucket
	}
	var groups []bucketGroup
	hasTag := false
	for _, w := range windows {
		if strings.TrimSpace(w.GroupTag) != "" {
			hasTag = true
		}
		if len(groups) > 0 && groups[len(groups)-1].tag == w.GroupTag {
			groups[len(groups)-1].list = append(groups[len(groups)-1].list, w)
		} else {
			groups = append(groups, bucketGroup{tag: w.GroupTag, list: []WindowBucket{w}})
		}
	}
	var rows [][]WindowBucket
	if !hasTag {
		for i := 0; i < len(windows); i += 2 {
			end := min(i+2, len(windows))
			rows = append(rows, windows[i:end])
		}
		return rows
	}
	for _, g := range groups {
		for i := 0; i < len(g.list); i += 2 {
			end := min(i+2, len(g.list))
			rows = append(rows, g.list[i:end])
		}
	}
	return rows
}

func (p *QuotaMonitorPlugin) renderHomeBentoSlot() *sdui.UIResponse {
	p.mu.RLock()
	accounts := append([]MonitoredAccount(nil), p.accounts...)
	warnPct := p.warnPct
	dangerPct := p.dangerPct
	now := p.now()
	resByKey := make(map[string][2]float64)
	for _, leases := range p.reservations {
		for _, ls := range leases {
			k := ls.AccountID + "|" + ls.BucketID
			cur := resByKey[k]
			cur[0] += float64(ls.ReservedTokens)
			cur[1] += ls.ReservedUSD
			resByKey[k] = cur
		}
	}
	p.mu.RUnlock()

	if len(accounts) == 0 {
		card := sdui.MesoCard("可用额度",
			sdui.Text("尚未添加监控账号，前往侧栏「账号额度」一键接入 Antigravity / Claude / Codex / DeepSeek / 中转站。").WithProp("muted", true),
		).WithID("qm-home-empty")
		return &sdui.UIResponse{Root: &card}
	}

	// Prefer the first subscription account with windows (reference card style!), else show balance summary.
	var primary *MonitoredAccount
	for i := range accounts {
		if accounts[i].Enabled && len(accounts[i].Windows) > 0 {
			primary = &accounts[i]
			break
		}
	}
	if primary == nil {
		primary = &accounts[0]
	}

	nodes := []sdui.UINode{
		sdui.Row(
			sdui.Text("可用额度").WithProp("weight", "semibold").WithProp("size", 14),
			sdui.Spacer(8),
			sdui.Text(nonEmpty(primary.PlanBadge, primary.Name)).WithProp("muted", true).WithProp("size", 12),
		),
	}

	if len(primary.Windows) > 0 {
		prevGroup := ""
		for wi, w := range primary.Windows {
			if wi > 0 && w.GroupTag != "" && prevGroup != "" && w.GroupTag != prevGroup {
				nodes = append(nodes, sdui.Divider())
			}
			prevGroup = w.GroupTag
			r := resByKey[primary.ID+"|"+w.ID]
			actPct, resPct := bucketUsagePct(w, int64(r[0]), r[1])
			pacePct := windowPacePct(w, now)
			detail := fmt.Sprintf("· %s ($%.2f)", formatCompactTokens(w.UsedTokens), w.UsedUSD)
			if w.UsedTokens == 0 && w.UsedUSD == 0 && w.RemoteUsedPct != nil {
				detail = fmt.Sprintf("· 剩余 %.1f%%", clampFloat(100.0-actPct, 0, 100))
			}
			countdown := formatResetCountdown(w.ResetAt, now)
			if w.Untouched {
				countdown = "满额待机"
			}
			rightText := fmt.Sprintf("%s · 已用 %.1f%%", countdown, actPct)
			bar := sdui.QuotaProgress(w.LabelZh, detail, rightText, actPct, resPct).
				WithID("qm-home-bar-"+w.ID).
				WithProp("warn_pct", warnPct).
				WithProp("danger_pct", dangerPct)
			if pacePct > 0 && pacePct < 100 {
				bar = bar.WithProp("pace_pct", pacePct)
			}
			if wi == len(primary.Windows)-1 {
				bar = bar.WithProp("show_legend", true)
			}
			nodes = append(nodes, bar)
		}
	} else if primary.Balance != nil {
		sym := currencySymbol(primary.Balance.Currency)
		nodes = append(nodes, sdui.KeyValueRow(primary.Name, fmt.Sprintf("%s%.2f", sym, primary.Balance.Available)))
	}

	card := sdui.MesoCard("", nodes...).WithID("qm-home-card")
	return &sdui.UIResponse{Root: &card}
}

func (p *QuotaMonitorPlugin) renderProviderRowBadgeSlot(providerID string) *sdui.UIResponse {
	p.mu.RLock()
	var matched *MonitoredAccount
	for i := range p.accounts {
		a := &p.accounts[i]
		if !a.Enabled {
			continue
		}
		if providerID != "" && strings.EqualFold(strings.TrimSpace(a.ProviderIDMatch), strings.TrimSpace(providerID)) {
			cp := *a
			matched = &cp
			break
		}
	}
	warnPct := p.warnPct
	dangerPct := p.dangerPct
	p.mu.RUnlock()

	if matched == nil {
		empty := sdui.Row().WithID("qm-prov-empty")
		return &sdui.UIResponse{Root: &empty}
	}

	var label string
	tone := sdui.ToneSuccess
	if matched.Balance != nil && !matched.Balance.Unlimited {
		sym := currencySymbol(matched.Balance.Currency)
		label = fmt.Sprintf("余额 %s%.2f", sym, matched.Balance.Available)
		if matched.Balance.Total > 0 && matched.Balance.Available/matched.Balance.Total <= 0.15 {
			tone = sdui.ToneDanger
		}
	} else if len(matched.Windows) > 0 {
		var parts []string
		for i, w := range matched.Windows {
			if i >= 2 {
				break
			}
			pct, _ := bucketUsagePct(w, 0, 0)
			if pct >= dangerPct {
				tone = sdui.ToneDanger
			} else if pct >= warnPct && tone != sdui.ToneDanger {
				tone = sdui.ToneWarning
			}
			short := "5h"
			if w.DurationHours >= 168 {
				short = "周"
			} else if w.DurationHours >= 24 {
				short = "日"
			}
			parts = append(parts, fmt.Sprintf("%s %.0f%%", short, pct))
		}
		label = strings.Join(parts, " · ")
	}
	if label == "" {
		label = "额度监控中"
		tone = sdui.ToneNeutral
	}
	pill := sdui.StatusPill(label, tone).WithID("qm-prov-pill-" + matched.ID)
	return &sdui.UIResponse{Root: &pill}
}

func (p *QuotaMonitorPlugin) renderMenuBarSlot() *sdui.UIResponse {
	p.mu.RLock()
	accounts := append([]MonitoredAccount(nil), p.accounts...)
	now := p.now()
	p.mu.RUnlock()

	if len(accounts) == 0 {
		row := sdui.KeyValueRow("余额监控", "未配置").WithID("qm-mb-empty")
		return &sdui.UIResponse{Root: &row}
	}

	rows := make([]sdui.UINode, 0, min(len(accounts), 3))
	for _, a := range accounts {
		if !a.Enabled {
			continue
		}
		val := "追踪中"
		if a.Balance != nil && !a.Balance.Unlimited {
			val = fmt.Sprintf("%s%.2f", currencySymbol(a.Balance.Currency), a.Balance.Available)
		} else if len(a.Windows) > 0 {
			w := a.Windows[0]
			pct, _ := bucketUsagePct(w, 0, 0)
			val = fmt.Sprintf("%.1f%% · %s", pct, formatResetCountdown(w.ResetAt, now))
		}
		rows = append(rows, sdui.KeyValueRow(a.Name, val))
		if len(rows) >= 3 {
			break
		}
	}
	col := sdui.Column(rows...).WithID("qm-mb-rows")
	return &sdui.UIResponse{Root: &col}
}

// --- Helpers ---

func resolvePlatformIDFromLabel(raw string) string {
	trimmed := strings.TrimSpace(raw)
	for _, sp := range platformCatalog {
		if strings.EqualFold(sp.ID, trimmed) || sp.LabelZh == trimmed || sp.LabelEn == trimmed {
			return sp.ID
		}
	}
	return "local_budget"
}

func resolveSegmentedIndex(fv map[string]any, key string, count int) int {
	if fv == nil {
		return 0
	}
	if v, ok := fv[key]; ok {
		switch x := v.(type) {
		case float64:
			idx := int(x)
			if idx >= 0 && idx < count {
				return idx
			}
		case int:
			if x >= 0 && x < count {
				return x
			}
		case string:
			if idx, err := strconv.Atoi(strings.TrimSpace(x)); err == nil && idx >= 0 && idx < count {
				return idx
			}
		}
	}
	return 0
}

func extractStringMap(v any) map[string]string {
	switch m := v.(type) {
	case map[string]string:
		return m
	case map[string]any:
		out := make(map[string]string, len(m))
		for k, val := range m {
			out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(asString(val))
		}
		return out
	default:
		return nil
	}
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		return strconv.FormatBool(x)
	default:
		return ""
	}
}

func parseAnyInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	default:
		return 0
	}
}

func nonEmpty(vals ...string) string {
	for _, s := range vals {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	return nonEmpty(vals...)
}

func nonZeroFloat(v, fallback float64) float64 {
	if v > 0 {
		return v
	}
	return fallback
}

func sortAccounts(accounts []MonitoredAccount) {
	sort.SliceStable(accounts, func(i, j int) bool {
		return accounts[i].CreatedAt.Before(accounts[j].CreatedAt)
	})
}
