package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID = "mytoken-cost-reports"

	ChannelFeishu   = "feishu"
	ChannelDingTalk = "dingtalk"
	ChannelWeCom    = "wecom"
	ChannelSlack    = "slack"
	ChannelDiscord  = "discord"
	ChannelWebhook  = "webhook"

	PeriodDaily   = "daily"
	PeriodWeekly  = "weekly"
	PeriodMonthly = "monthly"

	kvCollection = "cost_reports"
	kvKeyState   = "state_v1"

	maxDaysRetained    = 31
	maxHoursRetained   = 168 // 7 days rolling hourly baseline
	maxAnomaliesStored = 30
	maxReportsStored   = 15
	maxDeliveries      = 25
)

// CostReportConfig persists delivery schedules, anomaly thresholds, and channel settings.
type CostReportConfig struct {
	Enabled                 bool              `json:"enabled"`
	ChannelType             string            `json:"channel_type"`
	WebhookURL              string            `json:"webhook_url"`
	SigningSecret           string            `json:"signing_secret,omitempty"`
	DailyDigestEnabled      bool              `json:"daily_digest_enabled"`
	WeeklyChargebackEnabled bool              `json:"weekly_chargeback_enabled"`
	AnomalyAlertEnabled     bool              `json:"anomaly_alert_enabled"`
	AnomalyMultiplier       float64           `json:"anomaly_multiplier"` // e.g. 3.0x vs 7d hourly avg
	AnomalyMinMicros        int64             `json:"anomaly_min_micros"` // e.g. 500_000 ($0.50)
	KeyBurstThreshold       int               `json:"key_burst_threshold"` // reqs per hour per key
	ErrorRateThresholdPct   float64           `json:"error_rate_threshold_pct"` // e.g. 25%
	CooldownSeconds         int               `json:"cooldown_seconds"`
	CostCenterAliases       map[string]string `json:"cost_center_aliases,omitempty"` // group_id -> department label
}

// EntityCounters tracks rolled-up traffic & cost for one entity (model, key, group, or provider).
type EntityCounters struct {
	Key              string `json:"key"`
	Requests         int64  `json:"requests"`
	Errors           int64  `json:"errors"`
	InputTokens      int64  `json:"input_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	ReasoningTokens  int64  `json:"reasoning_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CostMicros       int64  `json:"cost_micros"`
	EstSavingsMicros int64  `json:"est_savings_micros"`
	LongContextReqs  int64  `json:"long_context_reqs"` // total context > 200K
	TTFTSumMs        int64  `json:"ttft_sum_ms"`
	TTFTCount        int64  `json:"ttft_count"`
}

// DayBucket stores one UTC calendar day's rolled-up metrics across dimensions.
type DayBucket struct {
	DayKey           string                     `json:"day_key"` // YYYY-MM-DD
	Requests         int64                      `json:"requests"`
	Errors           int64                      `json:"errors"`
	InputTokens      int64                      `json:"input_tokens"`
	CacheReadTokens  int64                      `json:"cache_read_tokens"`
	CacheWriteTokens int64                      `json:"cache_write_tokens"`
	ReasoningTokens  int64                      `json:"reasoning_tokens"`
	OutputTokens     int64                      `json:"output_tokens"`
	CostMicros       int64                      `json:"cost_micros"`
	EstSavingsMicros int64                      `json:"est_savings_micros"`
	LongContextReqs  int64                      `json:"long_context_reqs"`
	ByModel          map[string]*EntityCounters `json:"by_model,omitempty"`
	ByKey            map[string]*EntityCounters `json:"by_key,omitempty"`
	ByGroup          map[string]*EntityCounters `json:"by_group,omitempty"`
	ByProvider       map[string]*EntityCounters `json:"by_provider,omitempty"`
}

// HourBucket stores one UTC hour's metrics for 7-day rolling baseline anomaly detection.
type HourBucket struct {
	HourKey    string           `json:"hour_key"` // YYYY-MM-DDTHH
	Requests   int64            `json:"requests"`
	Errors     int64            `json:"errors"`
	CostMicros int64            `json:"cost_micros"`
	KeyReqs    map[string]int64 `json:"key_reqs,omitempty"`
	KeyCost    map[string]int64 `json:"key_cost,omitempty"`
}

// AnomalyEvent records a detected spend spike, runaway key burst, or high error burn.
type AnomalyEvent struct {
	ID           string    `json:"id"`
	Timestamp    time.Time `json:"timestamp"`
	Kind         string    `json:"kind"`     // "spend_spike" | "key_burst" | "error_burn"
	Severity     string    `json:"severity"` // "warning" | "critical"
	Title        string    `json:"title"`
	Detail       string    `json:"detail"`
	TargetKey    string    `json:"target_key,omitempty"`
	BaselineText string    `json:"baseline_text,omitempty"`
	ActualText   string    `json:"actual_text,omitempty"`
	Acknowledged bool      `json:"acknowledged"`
}

// ReportArchiveItem stores a generated executive report snapshot (Markdown + CSV).
type ReportArchiveItem struct {
	ID          string    `json:"id"`
	Period      string    `json:"period"` // "daily" | "weekly" | "monthly"
	GeneratedAt time.Time `json:"generated_at"`
	Title       string    `json:"title"`
	TotalCost   int64     `json:"total_cost_micros"`
	EstSavings  int64     `json:"est_savings_micros"`
	Requests    int64     `json:"requests"`
	Markdown    string    `json:"markdown"`
	CSV         string    `json:"csv"`
	Delivered   bool      `json:"delivered"`
	DeliveryMsg string    `json:"delivery_msg,omitempty"`
}

// DeliveryLogEntry records an outbound webhook delivery attempt.
type DeliveryLogEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Channel   string    `json:"channel"`
	Kind      string    `json:"kind"` // "daily" | "weekly" | "anomaly" | "test"
	Title     string    `json:"title"`
	Status    string    `json:"status"` // "sent" | "failed" | "skipped"
	Detail    string    `json:"detail"`
}

type persistedState struct {
	Settled    sidecar.RecentSettlements `json:"settled,omitempty"`
	Config     CostReportConfig          `json:"config"`
	Days       map[string]*DayBucket     `json:"days"`
	Hours      map[string]*HourBucket    `json:"hours"`
	Anomalies  []AnomalyEvent            `json:"anomalies"`
	Reports    []ReportArchiveItem       `json:"reports"`
	Deliveries []DeliveryLogEntry        `json:"deliveries"`
}

// CostReportsPlugin implements GatewayHook, CronHandler, HTTPHandler, and UIHandler
// for automated scheduled cost digests, anomaly watchdogs, team chargebacks, and savings advice.
type CostReportsPlugin struct {
	httpClient *http.Client
	nowFn      func() time.Time

	persistMu      sync.Mutex
	mu             sync.RWMutex
	cfg            CostReportConfig
	settled        sidecar.RecentSettlements
	loaded         bool
	days           map[string]*DayBucket
	hours          map[string]*HourBucket
	anomalies      []AnomalyEvent
	reports        []ReportArchiveItem
	deliveries     []DeliveryLogEntry
	lastAlertByKey map[string]time.Time
	dirtyEvents    int

	// Transient SDUI navigation state
	activeTab      int    // 0=Overview&Advice, 1=Chargeback, 2=Anomalies, 3=Schedules&History
	selectedPeriod string // "daily" | "weekly" | "monthly"
	exportFormat   string // "markdown" | "csv"
	selectedRepID  string
}

// NewCostReportsPlugin constructs a CostReportsPlugin with sensible production defaults.
func NewCostReportsPlugin() *CostReportsPlugin {
	return &CostReportsPlugin{
		httpClient:     &http.Client{Timeout: 10 * time.Second},
		nowFn:          func() time.Time { return time.Now().UTC() },
		cfg:            defaultCostReportConfig(),
		days:           make(map[string]*DayBucket),
		hours:          make(map[string]*HourBucket),
		lastAlertByKey: make(map[string]time.Time),
		selectedPeriod: PeriodWeekly,
		exportFormat:   "markdown",
	}
}

func defaultCostReportConfig() CostReportConfig {
	return CostReportConfig{
		Enabled:                 true,
		ChannelType:             ChannelFeishu,
		DailyDigestEnabled:      true,
		WeeklyChargebackEnabled: true,
		AnomalyAlertEnabled:     true,
		AnomalyMultiplier:       3.0,
		AnomalyMinMicros:        500_000, // $0.50 floor
		KeyBurstThreshold:       200,
		ErrorRateThresholdPct:   25.0,
		CooldownSeconds:         1800, // 30m dedup cooldown
		CostCenterAliases:       map[string]string{},
	}
}

// Handler wires CostReportsPlugin into sidecar.Server.
func (p *CostReportsPlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Hook:     p,
		Cron:     p,
		HTTP:     p,
		UI:       p,
		OnInit:   p.onInit,
		OnHealth: func(_ context.Context) error { return nil },
	}
}

func (p *CostReportsPlugin) onInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	c := defaultCostReportConfig()
	applyManifestConfig(&c, cfg)
	p.cfg = c
	p.mu.Unlock()
	if host != nil {
		p.hydrateFromKV(ctx, host)
		// Re-apply explicit manifest config overrides only when KV had empty webhook.
		if cfg != nil {
			p.mu.Lock()
			if p.cfg.WebhookURL == "" {
				if u := strings.TrimSpace(asString(cfg["webhook_url"])); u != "" {
					p.cfg.WebhookURL = u
				}
			}
			p.mu.Unlock()
		}
	}
	return nil
}

func applyManifestConfig(c *CostReportConfig, cfg map[string]any) {
	if cfg == nil {
		return
	}
	if s := strings.TrimSpace(asString(cfg["channel_type"])); s != "" {
		c.ChannelType = normalizeChannel(s)
	}
	if s := strings.TrimSpace(asString(cfg["webhook_url"])); s != "" {
		c.WebhookURL = s
	}
	if b, ok := asBool(cfg["daily_digest_enabled"]); ok {
		c.DailyDigestEnabled = b
	}
	if b, ok := asBool(cfg["weekly_chargeback_enabled"]); ok {
		c.WeeklyChargebackEnabled = b
	}
	if f, ok := asFloat(cfg["anomaly_multiplier"]); ok && f >= 1.2 {
		c.AnomalyMultiplier = f
	}
	if f, ok := asFloat(cfg["anomaly_min_usd"]); ok && f >= 0 {
		c.AnomalyMinMicros = int64(math.Round(f * 1_000_000))
	}
	if n, ok := asInt(cfg["key_burst_threshold"]); ok && n >= 10 {
		c.KeyBurstThreshold = n
	}
}

func (p *CostReportsPlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	p.mu.RLock()
	loaded := p.loaded
	p.mu.RUnlock()
	if !loaded && host != nil {
		p.hydrateFromKV(ctx, host)
	}
}

func (p *CostReportsPlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	raw, _, found, err := host.KVGet(ctx, kvCollection, kvKeyState)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loaded {
		return
	}
	p.loaded = true
	if err != nil || !found || len(raw) == 0 {
		return
	}
	var st persistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return
	}
	p.settled = st.Settled
	if st.Config.ChannelType != "" {
		p.cfg = st.Config
		if p.cfg.CostCenterAliases == nil {
			p.cfg.CostCenterAliases = map[string]string{}
		}
		if p.cfg.AnomalyMultiplier < 1.2 {
			p.cfg.AnomalyMultiplier = 3.0
		}
		if p.cfg.KeyBurstThreshold < 10 {
			p.cfg.KeyBurstThreshold = 200
		}
		if p.cfg.CooldownSeconds <= 0 {
			p.cfg.CooldownSeconds = 1800
		}
	}
	if st.Days != nil {
		p.days = st.Days
	}
	if st.Hours != nil {
		p.hours = st.Hours
	}
	p.anomalies = st.Anomalies
	p.reports = st.Reports
	p.deliveries = st.Deliveries
}

func (p *CostReportsPlugin) persistState(ctx context.Context, host *sidecar.HostClient) error {
	if host == nil {
		return nil
	}
	p.persistMu.Lock()
	defer p.persistMu.Unlock()
	p.mu.RLock()
	st := persistedState{
		Settled:    p.settled,
		Config:     p.cfg,
		Days:       p.days,
		Hours:      p.hours,
		Anomalies:  p.anomalies,
		Reports:    p.reports,
		Deliveries: p.deliveries,
	}
	raw, err := json.Marshal(st)
	p.mu.RUnlock()
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvKeyState, raw, nil, 0)
	return err
}

// Evaluate passively aggregates every settled gateway request into rolling daily & hourly
// ledgers and triggers immediate anomaly checks for runaway API keys or spend spikes.
func (p *CostReportsPlugin) Evaluate(ctx context.Context, stage sidecar.HookStage, _ *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	if stage != sidecar.HookPostSettle {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	if strings.EqualFold(strFromMeta(meta, "conversion_mode"), "probe") {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	now := p.nowFn().UTC()
	if created, err := time.Parse(time.RFC3339Nano, strFromMeta(meta, "created_at")); err == nil {
		now = created.UTC()
	}
	dayKey := now.Format("2006-01-02")
	hourKey := now.Format("2006-01-02T15")

	statusCode := intFromMeta(meta, "status_code")
	costMicros := max64(0, int64FromMeta(meta, "cost_micros"))
	inTok := max64(0, int64FromMeta(meta, "input_tokens"))
	outTok := max64(0, int64FromMeta(meta, "output_tokens"))
	cacheRead := max64(0, int64FromMeta(meta, "cache_read_tokens"))
	cacheWrite := max64(0, int64FromMeta(meta, "cache_write_tokens"))
	reasoning := max64(0, int64FromMeta(meta, "reasoning_tokens"))
	ttftMs := max64(0, int64FromMeta(meta, "ttft_ms"))
	model := nonEmpty(strFromMeta(meta, "requested_model"), strFromMeta(meta, "mapped_model"), "unknown")
	keyID := nonEmpty(strFromMeta(meta, "api_key_id"), "direct")
	groupID := nonEmpty(strFromMeta(meta, "group_id"), "default")
	providerID := nonEmpty(strFromMeta(meta, "provider_id"), "unassigned")
	isErr := statusCode >= 400 || strFromMeta(meta, "error_message") != ""

	estSavings := estimateCacheSavingsMicros(model, cacheRead)
	isLongCtx := (inTok + cacheRead + cacheWrite) > 200_000

	var newlyTriggered []AnomalyEvent
	shouldPersist := false

	requestID := strFromMeta(meta, "request_id")
	p.mu.Lock()
	if p.settled.SeenOrRemember(requestID) {
		p.mu.Unlock()
		return &sidecar.HookDecision{Allow: true}, p.persistState(ctx, host)
	}
	db := p.getOrCreateDayLocked(dayKey)
	db.Requests++
	if isErr {
		db.Errors++
	}
	db.InputTokens += inTok
	db.CacheReadTokens += cacheRead
	db.CacheWriteTokens += cacheWrite
	db.ReasoningTokens += reasoning
	db.OutputTokens += outTok
	db.CostMicros += costMicros
	db.EstSavingsMicros += estSavings
	if isLongCtx {
		db.LongContextReqs++
	}

	addEnt := func(m map[string]*EntityCounters, key string) {
		e, ok := m[key]
		if !ok {
			e = &EntityCounters{Key: key}
			m[key] = e
		}
		e.Requests++
		if isErr {
			e.Errors++
		}
		e.InputTokens += inTok
		e.CacheReadTokens += cacheRead
		e.CacheWriteTokens += cacheWrite
		e.ReasoningTokens += reasoning
		e.OutputTokens += outTok
		e.CostMicros += costMicros
		e.EstSavingsMicros += estSavings
		if isLongCtx {
			e.LongContextReqs++
		}
		if ttftMs > 0 {
			e.TTFTSumMs += ttftMs
			e.TTFTCount++
		}
	}
	addEnt(db.ByModel, model)
	addEnt(db.ByKey, keyID)
	addEnt(db.ByGroup, groupID)
	addEnt(db.ByProvider, providerID)

	hb := p.getOrCreateHourLocked(hourKey)
	hb.Requests++
	if isErr {
		hb.Errors++
	}
	hb.CostMicros += costMicros
	hb.KeyReqs[keyID]++
	hb.KeyCost[keyID] += costMicros

	p.pruneWindowsLocked(now)
	newlyTriggered = p.evaluateAnomaliesLocked(now, hourKey)
	p.dirtyEvents++
	if p.dirtyEvents >= 5 || len(newlyTriggered) > 0 {
		p.dirtyEvents = 0
		shouldPersist = true
	}
	cfg := p.cfg
	p.mu.Unlock()

	if len(newlyTriggered) > 0 && cfg.Enabled && cfg.AnomalyAlertEnabled {
		for _, ev := range newlyTriggered {
			p.deliverWebhook(ctx, cfg, "anomaly", ev.Title, fmt.Sprintf("**%s**\n\n%s\n- 基线：%s\n- 当前：%s",
				ev.Title, ev.Detail, nonEmpty(ev.BaselineText, "—"), nonEmpty(ev.ActualText, "—")), ev.Severity)
		}
		shouldPersist = true
	}
	if shouldPersist || requestID != "" {
		if err := p.persistState(ctx, host); err != nil {
			return nil, err
		}
	}

	return &sidecar.HookDecision{Allow: true}, nil
}

// RunCron executes scheduled anomaly scans, daily cost digests, and weekly team chargeback statements.
func (p *CostReportsPlugin) RunCron(ctx context.Context, taskName string) error {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	now := p.nowFn().UTC()
	switch strings.TrimSpace(taskName) {
	case "anomaly_watch":
		hourKey := now.Format("2006-01-02T15")
		p.mu.Lock()
		p.pruneWindowsLocked(now)
		events := p.evaluateAnomaliesLocked(now, hourKey)
		cfg := p.cfg
		p.mu.Unlock()
		if cfg.Enabled && cfg.AnomalyAlertEnabled {
			for _, ev := range events {
				p.deliverWebhook(ctx, cfg, "anomaly", ev.Title, ev.Detail, ev.Severity)
			}
		}
		p.persistState(ctx, host)
		return nil

	case "daily_digest":
		p.mu.RLock()
		cfg := p.cfg
		p.mu.RUnlock()
		if !cfg.Enabled || !cfg.DailyDigestEnabled {
			return nil
		}
		_, _ = p.generateAndMaybeDeliverReport(ctx, host, PeriodDaily, true)
		return nil

	case "weekly_chargeback":
		p.mu.RLock()
		cfg := p.cfg
		p.mu.RUnlock()
		if !cfg.Enabled || !cfg.WeeklyChargebackEnabled {
			return nil
		}
		_, _ = p.generateAndMaybeDeliverReport(ctx, host, PeriodWeekly, true)
		return nil

	default:
		return nil
	}
}

// HandleHTTP exposes programmatic JSON summary, Markdown report, CSV chargeback export, and manual trigger endpoints.
func (p *CostReportsPlugin) HandleHTTP(ctx context.Context, req sidecar.HTTPRequest) (*sidecar.HTTPResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	cleanPath := "/" + strings.Trim(strings.TrimSpace(req.Path), "/")
	period := parseQueryPeriod(req.Query, PeriodWeekly)

	switch {
	case cleanPath == "/summary" || cleanPath == "/":
		snap := p.buildPeriodSummary(period)
		adv := p.buildRecommendations(snap)
		body, _ := json.MarshalIndent(map[string]any{
			"plugin":          PluginID,
			"period":          period,
			"summary":         snap,
			"recommendations": adv,
			"active_anomalies": p.countUnackedAnomalies(),
		}, "", "  ")
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json; charset=utf-8"},
			Body:    body,
		}, nil

	case cleanPath == "/report.md":
		snap := p.buildPeriodSummary(period)
		md := p.renderMarkdownReport(snap, p.buildRecommendations(snap))
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "text/markdown; charset=utf-8"},
			Body:    []byte(md),
		}, nil

	case cleanPath == "/chargeback.csv":
		snap := p.buildPeriodSummary(period)
		csvText := p.renderChargebackCSV(snap)
		return &sidecar.HTTPResponse{
			Status: http.StatusOK,
			Headers: map[string]string{
				"Content-Type":        "text/csv; charset=utf-8",
				"Content-Disposition": fmt.Sprintf("attachment; filename=\"mytoken-chargeback-%s.csv\"", period),
			},
			Body: []byte(csvText),
		}, nil

	case cleanPath == "/run" && strings.EqualFold(req.Method, http.MethodPost):
		item, err := p.generateAndMaybeDeliverReport(ctx, host, period, true)
		if err != nil {
			return jsonErrResp(http.StatusInternalServerError, err.Error()), nil
		}
		body, _ := json.MarshalIndent(item, "", "  ")
		return &sidecar.HTTPResponse{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json; charset=utf-8"},
			Body:    body,
		}, nil

	default:
		return jsonErrResp(http.StatusNotFound, "unknown cost-reports route (use /summary, /report.md, /chargeback.csv, or POST /run)"), nil
	}
}

func (p *CostReportsPlugin) getOrCreateDayLocked(dayKey string) *DayBucket {
	db, ok := p.days[dayKey]
	if !ok {
		db = &DayBucket{
			DayKey:     dayKey,
			ByModel:    make(map[string]*EntityCounters),
			ByKey:      make(map[string]*EntityCounters),
			ByGroup:    make(map[string]*EntityCounters),
			ByProvider: make(map[string]*EntityCounters),
		}
		p.days[dayKey] = db
	}
	if db.ByModel == nil {
		db.ByModel = make(map[string]*EntityCounters)
	}
	if db.ByKey == nil {
		db.ByKey = make(map[string]*EntityCounters)
	}
	if db.ByGroup == nil {
		db.ByGroup = make(map[string]*EntityCounters)
	}
	if db.ByProvider == nil {
		db.ByProvider = make(map[string]*EntityCounters)
	}
	return db
}

func (p *CostReportsPlugin) getOrCreateHourLocked(hourKey string) *HourBucket {
	hb, ok := p.hours[hourKey]
	if !ok {
		hb = &HourBucket{
			HourKey: hourKey,
			KeyReqs: make(map[string]int64),
			KeyCost: make(map[string]int64),
		}
		p.hours[hourKey] = hb
	}
	if hb.KeyReqs == nil {
		hb.KeyReqs = make(map[string]int64)
	}
	if hb.KeyCost == nil {
		hb.KeyCost = make(map[string]int64)
	}
	return hb
}

func (p *CostReportsPlugin) pruneWindowsLocked(now time.Time) {
	dayCutoff := now.AddDate(0, 0, -maxDaysRetained).Format("2006-01-02")
	for k := range p.days {
		if k < dayCutoff {
			delete(p.days, k)
		}
	}
	hourCutoff := now.Add(-time.Duration(maxHoursRetained) * time.Hour).Format("2006-01-02T15")
	for k := range p.hours {
		if k < hourCutoff {
			delete(p.hours, k)
		}
	}
}

func (p *CostReportsPlugin) canFireAlertLocked(dedupKey string, now time.Time) bool {
	cd := p.cfg.CooldownSeconds
	if cd <= 0 {
		cd = 1800
	}
	if last, ok := p.lastAlertByKey[dedupKey]; ok && now.Sub(last) < time.Duration(cd)*time.Second {
		return false
	}
	p.lastAlertByKey[dedupKey] = now
	return true
}

func (p *CostReportsPlugin) countUnackedAnomalies() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	n := 0
	for _, a := range p.anomalies {
		if !a.Acknowledged {
			n++
		}
	}
	return n
}

// estimateCacheSavingsMicros estimates prompt-cache savings using conservative mainstream
// model price differentials (standard input - cache_read) when full pricing catalogs are
// outside the sidecar sandbox.
func estimateCacheSavingsMicros(model string, cacheReadTokens int64) int64 {
	if cacheReadTokens <= 0 {
		return 0
	}
	m := strings.ToLower(strings.TrimSpace(model))
	var diffPer1MMicros int64 = 2_250_000 // default $2.25/1M saved (e.g. $2.50 - $0.25)
	switch {
	case strings.Contains(m, "opus"):
		diffPer1MMicros = 13_500_000 // $15 - $1.50
	case strings.Contains(m, "sonnet"):
		diffPer1MMicros = 2_700_000 // $3.00 - $0.30
	case strings.Contains(m, "haiku"):
		diffPer1MMicros = 900_000 // $1.00 - $0.10
	case strings.Contains(m, "gpt-5") || strings.Contains(m, "o3") || strings.Contains(m, "o1"):
		diffPer1MMicros = 2_250_000
	case strings.Contains(m, "gpt-4o-mini") || strings.Contains(m, "flash") || strings.Contains(m, "mini"):
		diffPer1MMicros = 135_000
	case strings.Contains(m, "deepseek"):
		diffPer1MMicros = 240_000
	case strings.Contains(m, "gemini") && strings.Contains(m, "pro"):
		diffPer1MMicros = 1_100_000
	}
	return int64(math.Round(float64(cacheReadTokens) * float64(diffPer1MMicros) / 1_000_000.0))
}

func jsonErrResp(status int, msg string) *sidecar.HTTPResponse {
	b, _ := json.Marshal(map[string]any{"ok": false, "error": msg})
	return &sidecar.HTTPResponse{
		Status:  status,
		Headers: map[string]string{"Content-Type": "application/json; charset=utf-8"},
		Body:    b,
	}
}

func parseQueryPeriod(rawQuery, fallback string) string {
	for _, part := range strings.Split(rawQuery, "&") {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) == 2 && strings.EqualFold(kv[0], "period") {
			switch strings.ToLower(strings.TrimSpace(kv[1])) {
			case PeriodDaily, PeriodWeekly, PeriodMonthly:
				return strings.ToLower(strings.TrimSpace(kv[1]))
			}
		}
	}
	return fallback
}

func normalizeChannel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ChannelFeishu, "lark":
		return ChannelFeishu
	case ChannelDingTalk, "ding":
		return ChannelDingTalk
	case ChannelWeCom, "wechat":
		return ChannelWeCom
	case ChannelSlack:
		return ChannelSlack
	case ChannelDiscord:
		return ChannelDiscord
	case ChannelWebhook, "custom", "http":
		return ChannelWebhook
	default:
		return ChannelFeishu
	}
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func nonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func strFromMeta(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	return asString(meta[key])
}

func intFromMeta(meta map[string]any, key string) int {
	if meta == nil {
		return 0
	}
	v, _ := asInt(meta[key])
	return v
}

func int64FromMeta(meta map[string]any, key string) int64 {
	if meta == nil {
		return 0
	}
	switch x := meta[key].(type) {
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

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return ""
	}
}

func asBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(x))
		return b, err == nil
	default:
		return false, false
	}
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		return int(n), err == nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	default:
		return 0, false
	}
}

func asFloat(v any) (float64, bool) {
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
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func sortedCounters(m map[string]*EntityCounters) []EntityCounters {
	out := make([]EntityCounters, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CostMicros != out[j].CostMicros {
			return out[i].CostMicros > out[j].CostMicros
		}
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func formatUSD(micros int64) string {
	usd := float64(micros) / 1_000_000.0
	if math.Abs(usd) < 0.01 && micros != 0 {
		return fmt.Sprintf("$%.4f", usd)
	}
	return fmt.Sprintf("$%.2f", usd)
}

func formatTokens(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2fB", float64(n)/1e9)
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1e3)
	default:
		return fmt.Sprintf("%d", n)
	}
}
