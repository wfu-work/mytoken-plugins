package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"mytoken.dev/sdk/plugin-go/sdui"
	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	PluginID = "mytoken-semantic-cache"

	kvCollection = "semantic_cache"
	kvKeyConfig  = "config"
)

// CacheConfig controls L1 exact & L2 semantic caching behavior and safety guardrails.
type CacheConfig struct {
	Enabled             bool    `json:"enabled"`
	SemanticEnabled     bool    `json:"semantic_enabled"`
	SimilarityThreshold float64 `json:"similarity_threshold"`
	TTLSeconds          int     `json:"ttl_seconds"`
	MaxEntries          int     `json:"max_entries"`
	MaxTemperature      float64 `json:"max_temperature"`
	SkipToolRequests    bool    `json:"skip_tool_requests"`
	EmbeddingURL        string  `json:"embedding_url,omitempty"`
	EmbeddingModel      string  `json:"embedding_model,omitempty"`
	EmbeddingAPIKey     string  `json:"embedding_api_key,omitempty"`
}

// CacheEntry stores one cached canonical completion and its semantic signature.
type CacheEntry struct {
	Key            string             `json:"key"`
	Model          string             `json:"model"`
	PromptPreview  string             `json:"prompt_preview"`
	CanonicalText  string             `json:"canonical_text"`
	SparseVec      map[string]float64 `json:"-"`
	DenseVec       []float64          `json:"-"`
	ResponseText   string             `json:"response_text"`
	ReasoningText  string             `json:"reasoning_text,omitempty"`
	Usage          sidecar.IRUsage    `json:"usage"`
	UnitCostMicros int64              `json:"unit_cost_micros"`
	HitCount       int64              `json:"hit_count"`
	CreatedAt      time.Time          `json:"created_at"`
	LastHitAt      time.Time          `json:"last_hit_at"`
	ExpiresAt      time.Time          `json:"expires_at"`
}

type pendingCapture struct {
	Key           string
	Model         string
	PromptPreview string
	CanonicalText string
	SparseVec     map[string]float64
	DenseVec      []float64
	TextBuf       strings.Builder
	ReasonBuf     strings.Builder
	Usage         sidecar.IRUsage
	CreatedAt     time.Time
}

// SemanticCachePlugin implements two-tier LLM response caching with zero-upstream short-circuiting.
type SemanticCachePlugin struct {
	embedClient *http.Client
	nowFn       func() time.Time

	mu              sync.RWMutex
	cfg             CacheConfig
	loaded          bool
	entries         map[string]*CacheEntry
	pending         map[string]*pendingCapture
	totalLookups    int64
	exactHits       int64
	semanticHits    int64
	savedCostMicros int64
}

// NewSemanticCachePlugin constructs a SemanticCachePlugin with safe defaults.
func NewSemanticCachePlugin() *SemanticCachePlugin {
	return &SemanticCachePlugin{
		embedClient: &http.Client{Timeout: 3 * time.Second},
		nowFn:       time.Now,
		cfg:         defaultCacheConfig(),
		entries:     make(map[string]*CacheEntry),
		pending:     make(map[string]*pendingCapture),
	}
}

func defaultCacheConfig() CacheConfig {
	return CacheConfig{
		Enabled:             true,
		SemanticEnabled:     true,
		SimilarityThreshold: 0.90,
		TTLSeconds:          3600,
		MaxEntries:          500,
		MaxTemperature:      0.3,
		SkipToolRequests:    true,
		EmbeddingModel:      "nomic-embed-text",
	}
}

// Handler wires SemanticCachePlugin into sidecar.Server.
func (p *SemanticCachePlugin) Handler() sidecar.Handler {
	return sidecar.Handler{
		Hook:           p,
		UI:             p,
		OnGatewayEvent: p.EvaluateEvent,
		OnInit:         p.onInit,
		OnHealth:       func(_ context.Context) error { return nil },
	}
}

func (p *SemanticCachePlugin) onInit(ctx context.Context, host *sidecar.HostClient, cfg map[string]any) error {
	p.mu.Lock()
	cc := defaultCacheConfig()
	if cfg != nil {
		if v, ok := cfg["enabled"].(bool); ok {
			cc.Enabled = v
		}
		if n, ok := asInt(cfg["ttl_seconds"]); ok && n >= 10 {
			cc.TTLSeconds = n
		}
		if f, ok := asFloat(cfg["similarity_threshold"]); ok && f >= 0.5 && f <= 1.0 {
			cc.SimilarityThreshold = f
		}
	}
	p.cfg = cc
	p.mu.Unlock()
	if host != nil {
		p.hydrateFromKV(ctx, host)
	}
	return nil
}

// Evaluate intercepts on_ir_request (for cache lookup & short-circuit) and post_settle (to persist completions).
func (p *SemanticCachePlugin) Evaluate(ctx context.Context, stage sidecar.HookStage, req *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch stage {
	case sidecar.HookOnRequest:
		return p.onRequest(ctx, req, meta)
	case sidecar.HookPostSettle:
		return p.onPostSettle(meta)
	default:
		return &sidecar.HookDecision{Allow: true}, nil
	}
}

func (p *SemanticCachePlugin) onRequest(ctx context.Context, req *sidecar.IRRequest, meta map[string]any) (*sidecar.HookDecision, error) {
	cfg := p.snapshotConfig()
	if !cfg.Enabled || req == nil || len(req.Messages) == 0 {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	if !isCacheableRequest(req, cfg) {
		return &sidecar.HookDecision{Allow: true, Meta: map[string]any{"cache_tier": "跳过"}}, nil
	}

	model := strings.TrimSpace(req.Model)
	if m := asString(meta["mapped_model"]); m != "" {
		model = m
	}
	canonicalText, preview := buildCanonicalPrompt(req)
	if canonicalText == "" {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	key := hashCacheKey(model, canonicalText)
	sparseVec := buildNGramVector(canonicalText)
	var denseVec []float64
	if cfg.SemanticEnabled && strings.TrimSpace(cfg.EmbeddingURL) != "" {
		if vec, err := p.fetchEmbedding(ctx, cfg, canonicalText); err == nil && len(vec) > 0 {
			denseVec = vec
		}
	}

	now := p.nowFn()
	p.mu.Lock()
	p.totalLookups++
	p.evictExpiredLocked(now)

	// 1. L1 Exact Hash Match
	if entry, ok := p.entries[key]; ok && now.Before(entry.ExpiresAt) {
		entry.HitCount++
		entry.LastHitAt = now
		p.exactHits++
		p.savedCostMicros += entry.UnitCostMicros
		events := buildShortCircuitEvents(req.Model, entry)
		p.mu.Unlock()
		return &sidecar.HookDecision{
			Allow:              true,
			ShortCircuitEvents: events,
			Meta: map[string]any{
				"cache_hit":  true,
				"cache_tier": "L1 精确",
				"cache_key":  key[:12],
			},
		}, nil
	}

	// 2. L2 Semantic Cosine Similarity Match (scoped to same model)
	if cfg.SemanticEnabled {
		var bestEntry *CacheEntry
		bestScore := 0.0
		thr := cfg.SimilarityThreshold
		if thr <= 0 || thr > 1 {
			thr = 0.90
		}
		for _, cand := range p.entries {
			if cand.Model != model || !now.Before(cand.ExpiresAt) {
				continue
			}
			var score float64
			if len(denseVec) > 0 && len(cand.DenseVec) == len(denseVec) {
				score = cosineDense(denseVec, cand.DenseVec)
			} else {
				score = cosineSparse(sparseVec, cand.SparseVec)
			}
			if score >= thr && score > bestScore {
				bestScore = score
				bestEntry = cand
			}
		}
		if bestEntry != nil {
			bestEntry.HitCount++
			bestEntry.LastHitAt = now
			p.semanticHits++
			p.savedCostMicros += bestEntry.UnitCostMicros
			events := buildShortCircuitEvents(req.Model, bestEntry)
			p.mu.Unlock()
			return &sidecar.HookDecision{
				Allow:              true,
				ShortCircuitEvents: events,
				Meta: map[string]any{
					"cache_hit":        true,
					"cache_tier":       fmt.Sprintf("L2 %.0f%%", bestScore*100),
					"cache_similarity": bestScore,
				},
			}, nil
		}
	}

	// Cache Miss -> register pending capture for streaming/non-streaming response accumulation.
	reqID := asString(meta["request_id"])
	if reqID != "" {
		p.pruneStalePendingLocked(now)
		p.pending[reqID] = &pendingCapture{
			Key:           key,
			Model:         model,
			PromptPreview: preview,
			CanonicalText: canonicalText,
			SparseVec:     sparseVec,
			DenseVec:      denseVec,
			CreatedAt:     now,
		}
	}
	p.mu.Unlock()

	return &sidecar.HookDecision{
		Allow: true,
		Meta:  map[string]any{"cache_tier": "未命中"},
	}, nil
}

// EvaluateEvent passively collects streaming assistant text/reasoning chunks for pending cache misses.
func (p *SemanticCachePlugin) EvaluateEvent(_ context.Context, ev *sidecar.IREvent, meta map[string]any) (*sidecar.HookDecision, error) {
	if ev == nil || meta == nil {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	reqID := asString(meta["request_id"])
	if reqID == "" {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	p.mu.Lock()
	capRec, ok := p.pending[reqID]
	if ok {
		switch ev.Kind {
		case sidecar.EventPartDelta:
			if ev.PartKind == sidecar.PartText {
				capRec.TextBuf.WriteString(ev.DeltaText)
			} else if ev.PartKind == sidecar.PartReasoning {
				capRec.ReasonBuf.WriteString(ev.DeltaText)
			}
		case sidecar.EventUsage:
			if ev.Usage != nil {
				capRec.Usage = *ev.Usage
			}
		}
	}
	p.mu.Unlock()
	return &sidecar.HookDecision{Allow: true}, nil
}

func (p *SemanticCachePlugin) onPostSettle(meta map[string]any) (*sidecar.HookDecision, error) {
	if meta == nil {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	reqID := asString(meta["request_id"])
	if reqID == "" {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	now := p.nowFn()
	p.mu.Lock()
	defer p.mu.Unlock()
	capRec, ok := p.pending[reqID]
	if !ok {
		return &sidecar.HookDecision{Allow: true}, nil
	}
	delete(p.pending, reqID)

	statusCode, _ := asInt(meta["status_code"])
	respText := capRec.TextBuf.String()
	if statusCode != http.StatusOK || strings.TrimSpace(respText) == "" {
		return &sidecar.HookDecision{Allow: true}, nil
	}

	ttl := p.cfg.TTLSeconds
	if ttl < 10 {
		ttl = 3600
	}
	usage := capRec.Usage
	if usage.Input == 0 {
		usage.Input = int64FromMeta(meta, "input_tokens")
	}
	if usage.Output == 0 {
		usage.Output = int64FromMeta(meta, "output_tokens")
	}

	p.entries[capRec.Key] = &CacheEntry{
		Key:            capRec.Key,
		Model:          capRec.Model,
		PromptPreview:  capRec.PromptPreview,
		CanonicalText:  capRec.CanonicalText,
		SparseVec:      capRec.SparseVec,
		DenseVec:       capRec.DenseVec,
		ResponseText:   respText,
		ReasoningText:  capRec.ReasonBuf.String(),
		Usage:          usage,
		UnitCostMicros: int64FromMeta(meta, "cost_micros"),
		CreatedAt:      now,
		LastHitAt:      now,
		ExpiresAt:      now.Add(time.Duration(ttl) * time.Second),
	}
	p.enforceMaxEntriesLocked()
	return &sidecar.HookDecision{Allow: true}, nil
}

func buildShortCircuitEvents(model string, entry *CacheEntry) []sidecar.IREvent {
	events := []sidecar.IREvent{
		{
			Kind:       sidecar.EventResponseStart,
			ResponseID: "cache-" + entry.Key[:12],
			Model:      model,
		},
	}
	partIdx := 0
	if entry.ReasoningText != "" {
		events = append(events,
			sidecar.IREvent{
				Kind:     sidecar.EventPartStart,
				Index:    partIdx,
				PartKind: sidecar.PartReasoning,
			},
			sidecar.IREvent{
				Kind:      sidecar.EventPartDelta,
				Index:     partIdx,
				PartKind:  sidecar.PartReasoning,
				DeltaText: entry.ReasoningText,
				Semantic:  true,
			},
			sidecar.IREvent{
				Kind:     sidecar.EventPartEnd,
				Index:    partIdx,
				PartKind: sidecar.PartReasoning,
				Part:     &sidecar.IRPart{Kind: sidecar.PartReasoning, Reasoning: entry.ReasoningText},
			},
		)
		partIdx++
	}
	events = append(events,
		sidecar.IREvent{
			Kind:     sidecar.EventPartStart,
			Index:    partIdx,
			PartKind: sidecar.PartText,
		},
		sidecar.IREvent{
			Kind:      sidecar.EventPartDelta,
			Index:     partIdx,
			PartKind:  sidecar.PartText,
			DeltaText: entry.ResponseText,
			Semantic:  true,
		},
		sidecar.IREvent{
			Kind:     sidecar.EventPartEnd,
			Index:    partIdx,
			PartKind: sidecar.PartText,
			Part:     &sidecar.IRPart{Kind: sidecar.PartText, Text: entry.ResponseText},
		},
	)
	if entry.Usage.Input > 0 || entry.Usage.Output > 0 {
		u := entry.Usage
		events = append(events, sidecar.IREvent{
			Kind:  sidecar.EventUsage,
			Usage: &u,
		})
	}
	events = append(events, sidecar.IREvent{
		Kind:     sidecar.EventResponseEnd,
		Finish:   sidecar.FinishStop,
		Terminal: true,
	})
	return events
}

func isCacheableRequest(req *sidecar.IRRequest, cfg CacheConfig) bool {
	if cfg.SkipToolRequests {
		if len(req.Tools) > 2 && !bytes.Equal(bytes.TrimSpace(req.Tools), []byte("null")) && !bytes.Equal(bytes.TrimSpace(req.Tools), []byte("[]")) {
			return false
		}
		for _, m := range req.Messages {
			if strings.EqualFold(m.Role, "tool") {
				return false
			}
			for _, pt := range m.Parts {
				if pt.Kind == sidecar.PartToolCall || pt.Kind == sidecar.PartToolResult {
					return false
				}
			}
		}
	}
	if len(req.Sampling) > 0 && !bytes.Equal(bytes.TrimSpace(req.Sampling), []byte("null")) {
		var s struct {
			Temperature *float64 `json:"temperature,omitempty"`
		}
		if json.Unmarshal(req.Sampling, &s) == nil && s.Temperature != nil && *s.Temperature > cfg.MaxTemperature {
			return false
		}
	}
	return true
}

func buildCanonicalPrompt(req *sidecar.IRRequest) (canonical string, preview string) {
	var sb strings.Builder
	for _, pt := range req.System {
		if s := normalizeWhitespace(pt.Text); s != "" {
			sb.WriteString("sys:")
			sb.WriteString(s)
			sb.WriteByte('\n')
		}
	}
	var lastUser string
	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		var msgBuf strings.Builder
		for _, pt := range m.Parts {
			if pt.Kind == sidecar.PartText {
				msgBuf.WriteString(pt.Text)
			}
		}
		clean := normalizeWhitespace(msgBuf.String())
		if clean == "" {
			continue
		}
		sb.WriteString(role)
		sb.WriteByte(':')
		sb.WriteString(clean)
		sb.WriteByte('\n')
		if role == "user" {
			lastUser = clean
		}
	}
	if lastUser == "" {
		lastUser = sb.String()
	}
	return strings.TrimSpace(sb.String()), truncateRunes(lastUser, 64)
}

func normalizeWhitespace(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func hashCacheKey(model, canonical string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(model)) + "\x00" + canonical))
	return hex.EncodeToString(sum[:])
}

// buildNGramVector builds a normalized character-trigram + word-token TF vector supporting CJK and Latin scripts.
func buildNGramVector(text string) map[string]float64 {
	vec := make(map[string]float64)
	lower := strings.ToLower(text)
	// Word tokens (great for English/code)
	for _, tok := range strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len(tok) > 0 {
			vec["w:"+tok] += 1.5
		}
	}
	// Character bigrams/trigrams (great for CJK Chinese/Japanese/Korean paraphrases)
	runes := []rune(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			return -1
		}
		return r
	}, lower))
	for i := 0; i+1 < len(runes); i++ {
		vec["b:"+string(runes[i:i+2])]++
	}
	return vec
}

func cosineSparse(a, b map[string]float64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	var dot, normA, normB float64
	for k, va := range a {
		normA += va * va
		if vb, ok := b[k]; ok {
			dot += va * vb
		}
	}
	for _, vb := range b {
		normB += vb * vb
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

func cosineDense(a, b []float64) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		dot += a[i] * b[i]
		normA += a[i] * a[i]
		normB += b[i] * b[i]
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

func (p *SemanticCachePlugin) fetchEmbedding(ctx context.Context, cfg CacheConfig, text string) ([]float64, error) {
	url := strings.TrimRight(strings.TrimSpace(cfg.EmbeddingURL), "/")
	if !strings.HasSuffix(url, "/embeddings") {
		if strings.HasSuffix(url, "/v1") {
			url += "/embeddings"
		} else {
			url += "/v1/embeddings"
		}
	}
	model := strings.TrimSpace(cfg.EmbeddingModel)
	if model == "" {
		model = "nomic-embed-text"
	}
	body, _ := json.Marshal(map[string]any{"model": model, "input": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := strings.TrimSpace(cfg.EmbeddingAPIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := p.embedClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("embedding HTTP %d", resp.StatusCode)
	}
	var out struct {
		Data []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, err
	}
	if len(out.Data) == 0 {
		return nil, fmt.Errorf("empty embedding response")
	}
	return out.Data[0].Embedding, nil
}

func (p *SemanticCachePlugin) evictExpiredLocked(now time.Time) {
	for k, e := range p.entries {
		if !now.Before(e.ExpiresAt) {
			delete(p.entries, k)
		}
	}
}

func (p *SemanticCachePlugin) pruneStalePendingLocked(now time.Time) {
	cutoff := now.Add(-10 * time.Minute)
	for k, capRec := range p.pending {
		if capRec.CreatedAt.Before(cutoff) {
			delete(p.pending, k)
		}
	}
}

func (p *SemanticCachePlugin) enforceMaxEntriesLocked() {
	limit := p.cfg.MaxEntries
	if limit <= 0 {
		limit = 500
	}
	for len(p.entries) > limit {
		var oldestKey string
		var oldestTime time.Time
		for k, e := range p.entries {
			if oldestKey == "" || e.LastHitAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = e.LastHitAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(p.entries, oldestKey)
	}
}

// RenderView renders the Response Cache control plane and usage summary savings card.
func (p *SemanticCachePlugin) RenderView(ctx context.Context, req sidecar.ViewRequest) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	if req.SlotID == sdui.SlotUsageSummaryCards {
		p.mu.RLock()
		hits := p.exactHits + p.semanticHits
		lookups := p.totalLookups
		saved := p.savedCostMicros
		p.mu.RUnlock()
		hitRate := 0.0
		if lookups > 0 {
			hitRate = float64(hits) * 100.0 / float64(lookups)
		}
		card := sdui.KpiMetric(
			"响应缓存降本",
			fmt.Sprintf("$%.4f", float64(saved)/1e6),
			fmt.Sprintf("命中 %d / %d (%.1f%%)", hits, lookups, hitRate),
			sdui.ToneSuccess,
		).WithID("cache-usage-kpi")
		return sdui.Response(&card), nil
	}

	root := p.buildPageView()
	return sdui.Response(&root), nil
}

// HandleEvent persists cache settings and supports clearing the live cache.
func (p *SemanticCachePlugin) HandleEvent(ctx context.Context, ev sdui.UIEvent) (*sdui.UIResponse, error) {
	host := sidecar.HostFromContext(ctx)
	p.ensureLoaded(ctx, host)

	switch strings.TrimSpace(ev.ActionID) {
	case "save_cache_config":
		cfg := p.snapshotConfig()
		if v, ok := ev.FormValues["enabled"].(bool); ok {
			cfg.Enabled = v
		}
		if v, ok := ev.FormValues["semantic_enabled"].(bool); ok {
			cfg.SemanticEnabled = v
		}
		if f, ok := asFloat(ev.FormValues["similarity_threshold"]); ok && f >= 0.5 && f <= 1.0 {
			cfg.SimilarityThreshold = f
		}
		if n, ok := asInt(ev.FormValues["ttl_seconds"]); ok && n >= 10 {
			cfg.TTLSeconds = n
		}
		if n, ok := asInt(ev.FormValues["max_entries"]); ok && n >= 10 {
			cfg.MaxEntries = n
		}
		if f, ok := asFloat(ev.FormValues["max_temperature"]); ok && f >= 0 && f <= 2.0 {
			cfg.MaxTemperature = f
		}
		if v, ok := ev.FormValues["skip_tool_requests"].(bool); ok {
			cfg.SkipToolRequests = v
		}
		if s, ok := ev.FormValues["embedding_url"].(string); ok {
			cfg.EmbeddingURL = strings.TrimSpace(s)
		}
		if s, ok := ev.FormValues["embedding_model"].(string); ok && strings.TrimSpace(s) != "" {
			cfg.EmbeddingModel = strings.TrimSpace(s)
		}
		if s, ok := ev.FormValues["embedding_api_key"].(string); ok {
			cfg.EmbeddingAPIKey = strings.TrimSpace(s)
		}
		p.mu.Lock()
		p.cfg = cfg
		p.enforceMaxEntriesLocked()
		p.mu.Unlock()
		if err := p.persistConfig(ctx, host, cfg); err != nil {
			return nil, err
		}
		root := p.buildPageView()
		return sdui.Response(&root).WithToast("响应缓存策略已保存并生效", sdui.ToneSuccess), nil

	case "clear_cache":
		p.mu.Lock()
		cleared := len(p.entries)
		p.entries = make(map[string]*CacheEntry)
		p.mu.Unlock()
		root := p.buildPageView()
		return sdui.Response(&root).WithToast(fmt.Sprintf("已清空 %d 条缓存条目", cleared), sdui.ToneNeutral), nil

	default:
		root := p.buildPageView()
		return sdui.Response(&root), nil
	}
}

func (p *SemanticCachePlugin) buildPageView() sdui.UINode {
	cfg := p.snapshotConfig()
	now := p.nowFn()
	p.mu.Lock()
	p.evictExpiredLocked(now)
	lookups := p.totalLookups
	exact := p.exactHits
	sem := p.semanticHits
	saved := p.savedCostMicros
	list := make([]*CacheEntry, 0, len(p.entries))
	for _, e := range p.entries {
		cp := *e
		list = append(list, &cp)
	}
	p.mu.Unlock()

	sort.Slice(list, func(i, j int) bool { return list[i].LastHitAt.After(list[j].LastHitAt) })
	hits := exact + sem
	hitRate := 0.0
	if lookups > 0 {
		hitRate = float64(hits) * 100.0 / float64(lookups)
	}

	kpiRow := sdui.Grid(4,
		sdui.KpiMetric("缓存命中率", fmt.Sprintf("%.1f%%", hitRate), fmt.Sprintf("总查询 %d 次", lookups), sdui.ToneAccent),
		sdui.KpiMetric("L1 精确 / L2 语义", fmt.Sprintf("%d / %d", exact, sem), "零上游短路响应次数", sdui.ToneSuccess),
		sdui.KpiMetric("当前缓存条目", fmt.Sprintf("%d / %d", len(list), cfg.MaxEntries), fmt.Sprintf("TTL %ds", cfg.TTLSeconds), sdui.ToneNeutral),
		sdui.KpiMetric("累计节省费用", fmt.Sprintf("$%.4f", float64(saved)/1e6), "按历史单次成本估算", sdui.ToneWarning),
	).WithID("cache-kpi-grid")

	cfgCard := sdui.MesoCard("缓存策略与安全边界",
		sdui.SettingRow("启用响应级缓存", "命中时直接短路返回（0ms、零上游调用、记账 $0）",
			sdui.Switch("enabled", cfg.Enabled).WithID("cache-enabled-sw"),
		),
		sdui.Divider(),
		sdui.SettingRow("启用 L2 语义相似度匹配", "对轻微改写/同义 Prompt 执行余弦相似度匹配",
			sdui.Switch("semantic_enabled", cfg.SemanticEnabled).WithID("cache-sem-sw"),
		),
		sdui.Divider(),
		sdui.SettingRow("L2 相似度阈值 (0.50 – 1.00)", "推荐 0.88–0.94，越高越保守",
			sdui.Input("similarity_threshold", "0.90", fmt.Sprintf("%.2f", cfg.SimilarityThreshold)).WithProp("width", 100).WithID("cache-sim-thr"),
		),
		sdui.Divider(),
		sdui.SettingRow("有效期 TTL（秒）与最大条目数", "超出容量自动按 LRU 淘汰最久未命中条目",
			sdui.Row(
				sdui.Input("ttl_seconds", "3600", strconv.Itoa(cfg.TTLSeconds)).WithProp("width", 96).WithID("cache-ttl"),
				sdui.Input("max_entries", "500", strconv.Itoa(cfg.MaxEntries)).WithProp("width", 96).WithID("cache-max"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("安全跳过条件", "跳过带工具调用的 Agent 轮次，并忽略高于该 Temperature 的高随机请求",
			sdui.Row(
				sdui.Switch("skip_tool_requests", cfg.SkipToolRequests).WithID("cache-skip-tools-sw"),
				sdui.Input("max_temperature", "0.3", fmt.Sprintf("%.1f", cfg.MaxTemperature)).WithProp("width", 72).WithID("cache-max-temp"),
			).WithProp("gap", 8),
		),
		sdui.Divider(),
		sdui.SettingRow("外部 Embedding 端点（可选）", "留空使用内置零依赖中英文 N-Gram 向量；可填本地 Ollama (http://127.0.0.1:11434)",
			sdui.Row(
				sdui.Input("embedding_url", "可选：http://127.0.0.1:11434", cfg.EmbeddingURL).WithProp("width", 210).WithID("cache-embed-url"),
				sdui.Input("embedding_model", "nomic-embed-text", cfg.EmbeddingModel).WithProp("width", 140).WithID("cache-embed-model"),
			).WithProp("gap", 6),
		),
		sdui.Divider(),
		sdui.Row(
			sdui.Button("清空全部缓存", "clear_cache", sdui.ToneDanger).WithID("cache-clear-btn"),
			sdui.Spacer(0),
			sdui.Button("保存缓存策略", "save_cache_config", sdui.ToneAccent).WithID("cache-save-btn"),
		),
	).WithID("cache-config-card")

	cols := []sdui.TableColumnSpec{
		{ID: "model", TitleZh: "模型", TitleEn: "Model", Width: 140, Renderer: "text"},
		{ID: "prompt", TitleZh: "Prompt 摘要", TitleEn: "Prompt", Renderer: "text"},
		{ID: "hits", TitleZh: "命中", TitleEn: "Hits", Width: 64, Renderer: "text"},
		{ID: "ttl", TitleZh: "剩余 TTL", TitleEn: "TTL Left", Width: 90, Renderer: "text"},
	}
	rows := make([]map[string]any, 0, len(list))
	for i, e := range list {
		if i >= 40 {
			break
		}
		rem := int(time.Until(e.ExpiresAt).Seconds())
		if rem < 0 {
			rem = 0
		}
		rows = append(rows, map[string]any{
			"model":  e.Model,
			"prompt": e.PromptPreview,
			"hits":   fmt.Sprintf("%d", e.HitCount),
			"ttl":    fmt.Sprintf("%ds", rem),
		})
	}
	var tableNode sdui.UINode
	if len(rows) > 0 {
		tableNode = sdui.DataTable(cols, rows).WithID("cache-entries-table")
	} else {
		tableNode = sdui.Text("缓存池当前为空，发起常规对话请求后将自动沉淀可复用响应。").WithProp("muted", true).WithID("cache-entries-empty")
	}
	entriesCard := sdui.MesoCard("活跃缓存条目", tableNode).WithID("cache-entries-card")

	return sdui.Column(kpiRow, cfgCard, entriesCard).WithID("semantic-cache-root").WithProp("gap", 12)
}

func (p *SemanticCachePlugin) GetPatches(_ context.Context) ([]sdui.UIPatch, error) { return nil, nil }

func (p *SemanticCachePlugin) ensureLoaded(ctx context.Context, host *sidecar.HostClient) {
	if host == nil {
		return
	}
	p.mu.RLock()
	already := p.loaded
	p.mu.RUnlock()
	if !already {
		p.hydrateFromKV(ctx, host)
	}
}

func (p *SemanticCachePlugin) hydrateFromKV(ctx context.Context, host *sidecar.HostClient) {
	if raw, _, found, err := host.KVGet(ctx, kvCollection, kvKeyConfig); err == nil && found && len(raw) > 0 {
		var cc CacheConfig
		if json.Unmarshal(raw, &cc) == nil {
			p.mu.Lock()
			p.cfg = cc
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.loaded = true
	p.mu.Unlock()
}

func (p *SemanticCachePlugin) persistConfig(ctx context.Context, host *sidecar.HostClient, cfg CacheConfig) error {
	if host == nil {
		return nil
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = host.KVPut(ctx, kvCollection, kvKeyConfig, b, nil, 0)
	return err
}

func (p *SemanticCachePlugin) snapshotConfig() CacheConfig {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asInt(v any) (int, bool) {
	switch tv := v.(type) {
	case int:
		return tv, true
	case int64:
		return int(tv), true
	case float64:
		return int(tv), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(tv))
		return n, err == nil
	}
	return 0, false
}

func asFloat(v any) (float64, bool) {
	switch tv := v.(type) {
	case float64:
		return tv, true
	case int:
		return float64(tv), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(tv), 64)
		return f, err == nil
	}
	return 0, false
}

func int64FromMeta(m map[string]any, key string) int64 {
	if m == nil {
		return 0
	}
	switch tv := m[key].(type) {
	case int64:
		return tv
	case int:
		return int64(tv)
	case float64:
		return int64(tv)
	}
	return 0
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
