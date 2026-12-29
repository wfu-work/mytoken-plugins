package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	ThinkModeOff         = "off"
	ThinkModeStrip       = "strip"
	ThinkModeToReasoning = "to_reasoning"

	ParamOpSet     = "set"
	ParamOpDelete  = "delete"
	ParamOpDefault = "default"

	WordActionBlock = "block"
	WordActionMask  = "mask"

	SystemPosPrefix = "prefix"
	SystemPosSuffix = "suffix"

	DefaultWordReplacement = "[REDACTED]"

	openThinkTag  = "<think>"
	closeThinkTag = "</think>"

	maxTrackedStreams = 512
)

// ParamOverrideRule defines a conditional request parameter mutation rule.
type ParamOverrideRule struct {
	ID           string `json:"id"`
	Enabled      bool   `json:"enabled"`
	ModelPattern string `json:"model_pattern"` // exact or "*" glob
	Op           string `json:"op"`            // "set" | "delete" | "default"
	Field        string `json:"field"`         // "sampling.<key>" or "extra.<key>"
	Value        any    `json:"value,omitempty"`
}

// SystemPromptRule defines a per-model system prompt prefix/suffix injection rule.
type SystemPromptRule struct {
	ID           string `json:"id"`
	Enabled      bool   `json:"enabled"`
	ModelPattern string `json:"model_pattern"`
	Position     string `json:"position"` // "prefix" | "suffix"
	Text         string `json:"text"`
}

// WordGuardRule defines a keyword block or mask rule for requests and streams.
type WordGuardRule struct {
	ID          string `json:"id"`
	Enabled     bool   `json:"enabled"`
	Word        string `json:"word"`
	Action      string `json:"action"` // "block" | "mask"
	Replacement string `json:"replacement,omitempty"`
}

// RulesPolicy stores the active request/stream rewrite configuration.
type RulesPolicy struct {
	Enabled            bool                `json:"enabled"`
	ThinkMode          string              `json:"think_mode"`
	SystemPromptPrefix string              `json:"system_prompt_prefix"`
	SystemPromptSuffix string              `json:"system_prompt_suffix"`
	SystemPromptRules  []SystemPromptRule  `json:"system_prompt_rules"`
	WordGuardRules     []WordGuardRule     `json:"word_guard_rules"`
}

// MatchModelPattern matches a model name against an exact pattern or '*' / '?' glob (case-insensitive).
func MatchModelPattern(pattern, model string) bool {
	p := strings.ToLower(strings.TrimSpace(pattern))
	if p == "" || p == "*" {
		return true
	}
	m := strings.ToLower(strings.TrimSpace(model))
	return globMatch(p, m)
}

func globMatch(pattern, s string) bool {
	pr := []rune(pattern)
	sr := []rune(s)
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0

	for si < len(sr) {
		if pi < len(pr) && (pr[pi] == '?' || pr[pi] == sr[si]) {
			pi++
			si++
		} else if pi < len(pr) && pr[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pr) && pr[pi] == '*' {
		pi++
	}
	return pi == len(pr)
}

// cloneIRRequest creates a safe deep copy of a sidecar.IRRequest before mutation.
func cloneIRRequest(req *sidecar.IRRequest) *sidecar.IRRequest {
	if req == nil {
		return nil
	}
	cp := *req
	if len(req.System) > 0 {
		cp.System = make([]sidecar.IRPart, len(req.System))
		for i, pt := range req.System {
			cp.System[i] = cloneIRPart(pt)
		}
	}
	if len(req.Messages) > 0 {
		cp.Messages = make([]sidecar.IRMessage, len(req.Messages))
		for i, msg := range req.Messages {
			m := msg
			if len(msg.Parts) > 0 {
				m.Parts = make([]sidecar.IRPart, len(msg.Parts))
				for j, pt := range msg.Parts {
					m.Parts[j] = cloneIRPart(pt)
				}
			}
			cp.Messages[i] = m
		}
	}
	if len(req.Tools) > 0 {
		cp.Tools = append(json.RawMessage(nil), req.Tools...)
	}
	if len(req.Reasoning) > 0 {
		cp.Reasoning = append(json.RawMessage(nil), req.Reasoning...)
	}
	if len(req.Sampling) > 0 {
		cp.Sampling = append(json.RawMessage(nil), req.Sampling...)
	}
	if len(req.Extra) > 0 {
		cp.Extra = append(json.RawMessage(nil), req.Extra...)
	}
	return &cp
}

func cloneIRPart(pt sidecar.IRPart) sidecar.IRPart {
	cp := pt
	if len(pt.ToolCall) > 0 {
		cp.ToolCall = append(json.RawMessage(nil), pt.ToolCall...)
	}
	if len(pt.ToolRes) > 0 {
		cp.ToolRes = append(json.RawMessage(nil), pt.ToolRes...)
	}
	if len(pt.Media) > 0 {
		cp.Media = append(json.RawMessage(nil), pt.Media...)
	}
	if len(pt.Opaque) > 0 {
		cp.Opaque = append(json.RawMessage(nil), pt.Opaque...)
	}
	return cp
}

// extraEnvelope mirrors myToken canonical ir.Extra JSON encoding.
type extraEnvelope struct {
	Origin  string                     `json:"origin,omitempty"`
	Members map[string]json.RawMessage `json:"members,omitempty"`
}

func parseExtraMembers(raw json.RawMessage, reqOrigin string) (origin string, members map[string]json.RawMessage) {
	origin = reqOrigin
	members = make(map[string]json.RawMessage)
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return origin, members
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return origin, members
	}
	if len(top) == 0 {
		return origin, members
	}

	hasWrapperKeys := false
	if origRaw, ok := top["origin"]; ok {
		var origStr string
		if json.Unmarshal(origRaw, &origStr) == nil && origStr != "" {
			origin = origStr
		}
		hasWrapperKeys = true
	}
	if memRaw, ok := top["members"]; ok {
		var memMap map[string]json.RawMessage
		if json.Unmarshal(memRaw, &memMap) == nil {
			for k, v := range memMap {
				members[k] = append(json.RawMessage(nil), v...)
			}
			hasWrapperKeys = true
		}
	}
	// Preserve any flat top-level keys if incoming JSON wasn't wrapped.
	for k, v := range top {
		if hasWrapperKeys && (k == "origin" || k == "members") {
			continue
		}
		if _, exists := members[k]; !exists {
			members[k] = append(json.RawMessage(nil), v...)
		}
	}
	return origin, members
}

func encodeExtraMembers(origin string, members map[string]json.RawMessage) (json.RawMessage, error) {
	if len(members) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(extraEnvelope{
		Origin:  origin,
		Members: members,
	})
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

// GetExtraMember extracts a field from a canonical IRRequest.Extra payload (wrapped or flat).
func GetExtraMember(raw json.RawMessage, key string) (json.RawMessage, bool) {
	_, members := parseExtraMembers(raw, "")
	v, ok := members[key]
	return v, ok
}

// ApplyParamOverrides applies enabled param_override rules matching req.Model.
// Returns whether req was modified and the IDs of applied rules.
func ApplyParamOverrides(req *sidecar.IRRequest, rules []ParamOverrideRule) (bool, []string) {
	if req == nil || len(rules) == 0 {
		return false, nil
	}

	var samplingMap map[string]any
	samplingLoaded := false
	samplingDirty := false

	loadSampling := func() map[string]any {
		if samplingLoaded {
			return samplingMap
		}
		samplingLoaded = true
		samplingMap = make(map[string]any)
		trimmed := bytes.TrimSpace(req.Sampling)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			_ = json.Unmarshal(trimmed, &samplingMap)
		}
		return samplingMap
	}

	var extraOrigin string
	var extraMembers map[string]json.RawMessage
	extraLoaded := false
	extraDirty := false

	loadExtra := func() map[string]json.RawMessage {
		if extraLoaded {
			return extraMembers
		}
		extraLoaded = true
		extraOrigin, extraMembers = parseExtraMembers(req.Extra, req.Origin)
		return extraMembers
	}

	var appliedIDs []string
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		if !MatchModelPattern(r.ModelPattern, req.Model) {
			continue
		}
		op := normalizeParamOp(r.Op)
		if op == "" {
			continue
		}
		field := strings.TrimSpace(r.Field)
		switch {
		case strings.HasPrefix(field, "sampling."):
			key := strings.TrimSpace(strings.TrimPrefix(field, "sampling."))
			if key == "" {
				continue
			}
			sm := loadSampling()
			switch op {
			case ParamOpSet:
				sm[key] = coerceParamValue(field, r.Value)
				samplingDirty = true
				appliedIDs = append(appliedIDs, r.ID)
			case ParamOpDelete:
				if _, exists := sm[key]; exists {
					delete(sm, key)
					samplingDirty = true
					appliedIDs = append(appliedIDs, r.ID)
				}
			case ParamOpDefault:
				if existing, exists := sm[key]; !exists || existing == nil {
					sm[key] = coerceParamValue(field, r.Value)
					samplingDirty = true
					appliedIDs = append(appliedIDs, r.ID)
				}
			}

		case strings.HasPrefix(field, "extra."):
			key := strings.TrimSpace(strings.TrimPrefix(field, "extra."))
			if key == "" {
				continue
			}
			em := loadExtra()
			switch op {
			case ParamOpSet:
				b, err := json.Marshal(coerceParamValue(field, r.Value))
				if err == nil {
					em[key] = json.RawMessage(b)
					extraDirty = true
					appliedIDs = append(appliedIDs, r.ID)
				}
			case ParamOpDelete:
				if _, exists := em[key]; exists {
					delete(em, key)
					extraDirty = true
					appliedIDs = append(appliedIDs, r.ID)
				}
			case ParamOpDefault:
				if existing, exists := em[key]; !exists || len(bytes.TrimSpace(existing)) == 0 || bytes.Equal(bytes.TrimSpace(existing), []byte("null")) {
					b, err := json.Marshal(coerceParamValue(field, r.Value))
					if err == nil {
						em[key] = json.RawMessage(b)
						extraDirty = true
						appliedIDs = append(appliedIDs, r.ID)
					}
				}
			}
		}
	}

	if samplingDirty {
		if len(samplingMap) == 0 {
			req.Sampling = nil
		} else if b, err := json.Marshal(samplingMap); err == nil {
			req.Sampling = json.RawMessage(b)
		}
	}
	if extraDirty {
		if encoded, err := encodeExtraMembers(extraOrigin, extraMembers); err == nil {
			req.Extra = encoded
		}
	}

	return samplingDirty || extraDirty, appliedIDs
}

func coerceParamValue(field string, val any) any {
	s, isStr := val.(string)
	if !isStr {
		return val
	}
	trimmed := strings.TrimSpace(s)
	switch field {
	case "sampling.temperature", "sampling.top_p":
		if f, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return f
		}
	case "sampling.max_tokens", "sampling.top_k":
		if n, err := strconv.Atoi(trimmed); err == nil {
			return n
		}
	default:
		// Parse JSON literals (numbers, booleans, arrays, objects) for extra.* or stop_sequences.
		var parsed any
		if trimmed != "" && json.Unmarshal([]byte(trimmed), &parsed) == nil {
			return parsed
		}
	}
	return val
}

// ApplySystemPrompts prepends/appends global and per-model system prompts onto req.System.
func ApplySystemPrompts(req *sidecar.IRRequest, pol RulesPolicy) (bool, []string) {
	if req == nil {
		return false, nil
	}

	var prefixes []sidecar.IRPart
	var suffixes []sidecar.IRPart
	var appliedIDs []string

	if p := strings.TrimSpace(pol.SystemPromptPrefix); p != "" {
		prefixes = append(prefixes, sidecar.IRPart{Kind: sidecar.PartText, Text: p})
		appliedIDs = append(appliedIDs, "global:prefix")
	}
	for _, r := range pol.SystemPromptRules {
		if !r.Enabled || strings.TrimSpace(r.Text) == "" {
			continue
		}
		if !MatchModelPattern(r.ModelPattern, req.Model) {
			continue
		}
		pos := normalizeSystemPos(r.Position)
		if pos == SystemPosSuffix {
			suffixes = append(suffixes, sidecar.IRPart{Kind: sidecar.PartText, Text: r.Text})
		} else {
			prefixes = append(prefixes, sidecar.IRPart{Kind: sidecar.PartText, Text: r.Text})
		}
		appliedIDs = append(appliedIDs, r.ID)
	}
	if s := strings.TrimSpace(pol.SystemPromptSuffix); s != "" {
		suffixes = append(suffixes, sidecar.IRPart{Kind: sidecar.PartText, Text: s})
		appliedIDs = append(appliedIDs, "global:suffix")
	}

	if len(prefixes) == 0 && len(suffixes) == 0 {
		return false, nil
	}

	next := make([]sidecar.IRPart, 0, len(prefixes)+len(req.System)+len(suffixes))
	next = append(next, prefixes...)
	next = append(next, req.System...)
	next = append(next, suffixes...)
	req.System = next
	return true, appliedIDs
}

// WordGuardOutcome summarizes request or event word_guard evaluation.
type WordGuardOutcome struct {
	Blocked      bool
	BlockedWord  string
	BlockedRule  string
	Masked       bool
	MaskedWords  []string
	MaskedRuleID []string
}

// ApplyWordGuardToText evaluates word_guard rules on a single text string.
// Block rules take precedence over mask rules.
func ApplyWordGuardToText(text string, rules []WordGuardRule) (string, WordGuardOutcome) {
	var out WordGuardOutcome
	if text == "" || len(rules) == 0 {
		return text, out
	}

	lower := strings.ToLower(text)
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		w := strings.TrimSpace(r.Word)
		if w == "" || normalizeWordAction(r.Action) != WordActionBlock {
			continue
		}
		if strings.Contains(lower, strings.ToLower(w)) {
			out.Blocked = true
			out.BlockedWord = w
			out.BlockedRule = r.ID
			return text, out
		}
	}

	cur := text
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		w := strings.TrimSpace(r.Word)
		if w == "" || normalizeWordAction(r.Action) != WordActionMask {
			continue
		}
		repl := r.Replacement
		if repl == "" {
			repl = DefaultWordReplacement
		}
		replaced, changed := replaceCaseInsensitive(cur, w, repl)
		if changed {
			cur = replaced
			out.Masked = true
			out.MaskedWords = append(out.MaskedWords, w)
			out.MaskedRuleID = append(out.MaskedRuleID, r.ID)
		}
	}
	return cur, out
}

// ApplyWordGuardToRequest evaluates word_guard rules across req.System and req.Messages.
func ApplyWordGuardToRequest(req *sidecar.IRRequest, rules []WordGuardRule) WordGuardOutcome {
	var total WordGuardOutcome
	if req == nil || len(rules) == 0 {
		return total
	}

	seenMask := make(map[string]bool)
	recordMasks := func(res WordGuardOutcome) {
		if !res.Masked {
			return
		}
		total.Masked = true
		for i, w := range res.MaskedWords {
			key := w
			if i < len(res.MaskedRuleID) && res.MaskedRuleID[i] != "" {
				key = res.MaskedRuleID[i]
			}
			if !seenMask[key] {
				seenMask[key] = true
				total.MaskedWords = append(total.MaskedWords, w)
				if i < len(res.MaskedRuleID) {
					total.MaskedRuleID = append(total.MaskedRuleID, res.MaskedRuleID[i])
				}
			}
		}
	}

	// Pass 1: check all block rules first across the full request.
	checkPartsBlock := func(parts []sidecar.IRPart) (bool, WordGuardOutcome) {
		for _, pt := range parts {
			for _, candidate := range []string{pt.Text, pt.Reasoning, pt.Refusal} {
				if candidate == "" {
					continue
				}
				_, res := ApplyWordGuardToText(candidate, onlyAction(rules, WordActionBlock))
				if res.Blocked {
					return true, res
				}
			}
		}
		return false, WordGuardOutcome{}
	}
	if blocked, res := checkPartsBlock(req.System); blocked {
		return res
	}
	for _, msg := range req.Messages {
		if blocked, res := checkPartsBlock(msg.Parts); blocked {
			return res
		}
	}

	// Pass 2: apply mask rules in place on cloned request parts.
	maskRules := onlyAction(rules, WordActionMask)
	if len(maskRules) == 0 {
		return total
	}
	maskParts := func(parts []sidecar.IRPart) {
		for i := range parts {
			if parts[i].Text != "" {
				next, res := ApplyWordGuardToText(parts[i].Text, maskRules)
				if res.Masked {
					parts[i].Text = next
					recordMasks(res)
				}
			}
			if parts[i].Reasoning != "" {
				next, res := ApplyWordGuardToText(parts[i].Reasoning, maskRules)
				if res.Masked {
					parts[i].Reasoning = next
					recordMasks(res)
				}
			}
			if parts[i].Refusal != "" {
				next, res := ApplyWordGuardToText(parts[i].Refusal, maskRules)
				if res.Masked {
					parts[i].Refusal = next
					recordMasks(res)
				}
			}
		}
	}
	maskParts(req.System)
	for i := range req.Messages {
		maskParts(req.Messages[i].Parts)
	}
	return total
}

func onlyAction(rules []WordGuardRule, action string) []WordGuardRule {
	var out []WordGuardRule
	for _, r := range rules {
		if r.Enabled && normalizeWordAction(r.Action) == action {
			out = append(out, r)
		}
	}
	return out
}

func replaceCaseInsensitive(text, needle, replacement string) (string, bool) {
	if needle == "" || text == "" {
		return text, false
	}
	lowerText := strings.ToLower(text)
	lowerNeedle := strings.ToLower(needle)
	// Fast path when byte lengths of lowercase and original match (ASCII & most UTF-8).
	if len(lowerText) == len(text) {
		idx := strings.Index(lowerText, lowerNeedle)
		if idx < 0 {
			return text, false
		}
		var b strings.Builder
		b.Grow(len(text))
		pos := 0
		for {
			rel := strings.Index(lowerText[pos:], lowerNeedle)
			if rel < 0 {
				b.WriteString(text[pos:])
				break
			}
			b.WriteString(text[pos : pos+rel])
			b.WriteString(replacement)
			pos += rel + len(lowerNeedle)
		}
		return b.String(), true
	}

	// Rune-safe fallback for characters whose lowercase byte length differs.
	srcRunes := []rune(text)
	lowRunes := []rune(lowerText)
	needleRunes := []rune(lowerNeedle)
	if len(srcRunes) != len(lowRunes) || len(needleRunes) == 0 {
		if strings.Contains(lowerText, lowerNeedle) {
			return strings.ReplaceAll(lowerText, lowerNeedle, replacement), true
		}
		return text, false
	}
	var b strings.Builder
	changed := false
	for i := 0; i < len(srcRunes); {
		if i+len(needleRunes) <= len(srcRunes) && runesEqual(lowRunes[i:i+len(needleRunes)], needleRunes) {
			b.WriteString(replacement)
			i += len(needleRunes)
			changed = true
		} else {
			b.WriteRune(srcRunes[i])
			i++
		}
	}
	if !changed {
		return text, false
	}
	return b.String(), true
}

func runesEqual(a, b []rune) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// --- Streaming <think>...</think> State Machine ---

type thinkSegment struct {
	kind sidecar.IRPartKind
	text string
}

type thinkStreamState struct {
	inThink  bool
	pending  string
	queued   []thinkSegment
	lastSeen time.Time
}

// ThinkStreamTracker maintains per-stream <think>...</think> parsing states
// across arbitrarily chunked SSE deltas.
type ThinkStreamTracker struct {
	mu      sync.Mutex
	streams map[string]*thinkStreamState
}

// NewThinkStreamTracker constructs a concurrency-safe ThinkStreamTracker.
func NewThinkStreamTracker() *ThinkStreamTracker {
	return &ThinkStreamTracker{
		streams: make(map[string]*thinkStreamState),
	}
}

// Reset removes state for streamKey when a stream terminates.
func (t *ThinkStreamTracker) Reset(streamKey string) {
	t.mu.Lock()
	delete(t.streams, streamKey)
	t.mu.Unlock()
}

// FlushPending flushes any buffered non-tag text at EventPartEnd (only outside <think>).
func (t *ThinkStreamTracker) FlushPending(streamKey, mode string) []thinkSegment {
	t.mu.Lock()
	defer t.mu.Unlock()

	st, ok := t.streams[streamKey]
	if !ok {
		return nil
	}
	var out []thinkSegment
	if len(st.queued) > 0 {
		out = append(out, st.queued...)
		st.queued = nil
	}
	if st.pending != "" {
		if !st.inThink {
			out = appendSegment(out, sidecar.PartText, st.pending)
		} else if mode == ThinkModeToReasoning {
			out = appendSegment(out, sidecar.PartReasoning, st.pending)
		}
		st.pending = ""
	}
	return out
}

// ProcessDelta feeds one streaming delta chunk for streamKey through the <think> state machine.
// Returns (segment, emit, transformed):
//   - emit == false means the event should be dropped (empty after stripping or waiting for partial tag).
//   - transformed == true means <think> handling actively altered or stripped content/kind.
func (t *ThinkStreamTracker) ProcessDelta(streamKey, mode, delta string) (seg thinkSegment, emit bool, transformed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	st := t.getOrCreateLocked(streamKey)
	st.lastSeen = time.Now().UTC()

	hadBuffered := st.pending != "" || st.inThink || len(st.queued) > 0
	buf := st.pending + delta
	st.pending = ""

	segments := make([]thinkSegment, 0, len(st.queued)+2)
	if len(st.queued) > 0 {
		segments = append(segments, st.queued...)
		st.queued = nil
	}

	sawThink := hadBuffered

	for len(buf) > 0 {
		if !st.inThink {
			idx := indexFoldASCII(buf, openThinkTag)
			if idx >= 0 {
				sawThink = true
				if idx > 0 {
					segments = appendSegment(segments, sidecar.PartText, buf[:idx])
				}
				buf = buf[idx+len(openThinkTag):]
				st.inThink = true
				continue
			}
			// No full "<think>" found; hold back any trailing prefix of "<think>".
			hold := longestTagPrefixSuffix(buf, openThinkTag)
			if hold > 0 {
				sawThink = true
				if len(buf) > hold {
					segments = appendSegment(segments, sidecar.PartText, buf[:len(buf)-hold])
				}
				st.pending = buf[len(buf)-hold:]
				buf = ""
			} else {
				segments = appendSegment(segments, sidecar.PartText, buf)
				buf = ""
			}
		} else {
			sawThink = true
			idx := indexFoldASCII(buf, closeThinkTag)
			if idx >= 0 {
				if idx > 0 && mode == ThinkModeToReasoning {
					segments = appendSegment(segments, sidecar.PartReasoning, buf[:idx])
				}
				buf = buf[idx+len(closeThinkTag):]
				st.inThink = false
				continue
			}
			// No full "</think>" found; hold back any trailing prefix of "</think>".
			hold := longestTagPrefixSuffix(buf, closeThinkTag)
			if hold > 0 {
				if len(buf) > hold && mode == ThinkModeToReasoning {
					segments = appendSegment(segments, sidecar.PartReasoning, buf[:len(buf)-hold])
				}
				st.pending = buf[len(buf)-hold:]
				buf = ""
			} else {
				if mode == ThinkModeToReasoning {
					segments = appendSegment(segments, sidecar.PartReasoning, buf)
				}
				buf = ""
			}
		}
	}

	if len(segments) == 0 {
		return thinkSegment{}, false, sawThink
	}
	first := segments[0]
	if len(segments) > 1 {
		st.queued = append(st.queued[:0], segments[1:]...)
	}
	changed := sawThink || first.kind != sidecar.PartText || first.text != delta
	return first, true, changed
}

func (t *ThinkStreamTracker) getOrCreateLocked(streamKey string) *thinkStreamState {
	if st, ok := t.streams[streamKey]; ok {
		return st
	}
	if len(t.streams) >= maxTrackedStreams {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range t.streams {
			if oldestKey == "" || v.lastSeen.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastSeen
			}
		}
		if oldestKey != "" {
			delete(t.streams, oldestKey)
		}
	}
	st := &thinkStreamState{lastSeen: time.Now().UTC()}
	t.streams[streamKey] = st
	return st
}

func appendSegment(list []thinkSegment, kind sidecar.IRPartKind, text string) []thinkSegment {
	if text == "" {
		return list
	}
	if n := len(list); n > 0 && list[n-1].kind == kind {
		list[n-1].text += text
		return list
	}
	return append(list, thinkSegment{kind: kind, text: text})
}

// StripThinkTagsStatic strips complete <think>...</think> blocks from a complete text string.
func StripThinkTagsStatic(text string) string {
	if text == "" {
		return ""
	}
	var b strings.Builder
	cur := text
	for len(cur) > 0 {
		openIdx := indexFoldASCII(cur, openThinkTag)
		if openIdx < 0 {
			b.WriteString(cur)
			break
		}
		b.WriteString(cur[:openIdx])
		rest := cur[openIdx+len(openThinkTag):]
		closeIdx := indexFoldASCII(rest, closeThinkTag)
		if closeIdx < 0 {
			break
		}
		cur = rest[closeIdx+len(closeThinkTag):]
	}
	return b.String()
}

// indexFoldASCII finds the first ASCII case-insensitive occurrence of tag in s.
// tag MUST be lowercase ASCII.
func indexFoldASCII(s, tag string) int {
	tlen := len(tag)
	if tlen == 0 || len(s) < tlen {
		return -1
	}
	limit := len(s) - tlen
	for i := 0; i <= limit; i++ {
		if equalFoldASCII(s[i:i+tlen], tag) {
			return i
		}
	}
	return -1
}

// longestTagPrefixSuffix returns the length of the longest non-empty suffix of s
// that matches a proper prefix of lowercase ASCII tag (case-insensitively).
func longestTagPrefixSuffix(s, tag string) int {
	maxLen := len(tag) - 1
	if len(s) < maxLen {
		maxLen = len(s)
	}
	for l := maxLen; l >= 1; l-- {
		if equalFoldASCII(s[len(s)-l:], tag[:l]) {
			return l
		}
	}
	return 0
}

func equalFoldASCII(a, lowerTag string) bool {
	if len(a) != len(lowerTag) {
		return false
	}
	for i := 0; i < len(a); i++ {
		c := a[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerTag[i] {
			return false
		}
	}
	return true
}

func normalizeThinkMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ThinkModeOff, "关闭", "关闭 (off)":
		return ThinkModeOff
	case ThinkModeStrip, "剥离", "剥离 (strip)":
		return ThinkModeStrip
	case ThinkModeToReasoning, "转为推理", "转为推理 (to_reasoning)":
		return ThinkModeToReasoning
	default:
		return ""
	}
}

func normalizeParamOp(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ParamOpSet, "覆写", "设置":
		return ParamOpSet
	case ParamOpDelete, "删除":
		return ParamOpDelete
	case ParamOpDefault, "默认值", "缺省":
		return ParamOpDefault
	default:
		return ""
	}
}

func normalizeWordAction(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case WordActionBlock, "拦截":
		return WordActionBlock
	case WordActionMask, "替换", "脱敏":
		return WordActionMask
	default:
		return ""
	}
}

func normalizeSystemPos(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case SystemPosSuffix, "后缀", "append":
		return SystemPosSuffix
	default:
		return SystemPosPrefix
	}
}

func formatParamValue(v any) string {
	if v == nil {
		return "—"
	}
	switch tv := v.(type) {
	case string:
		return tv
	default:
		b, err := json.Marshal(tv)
		if err != nil {
			return fmt.Sprint(tv)
		}
		return string(b)
	}
}
