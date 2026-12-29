package main

import (
	"bytes"
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// ActionMask replaces detected secrets/PII with deterministic placeholders and restores them in responses.
	ActionMask = "mask"
	// ActionWarn allows requests unmodified while recording privacy-safe audit warnings.
	ActionWarn = "warn"
	// ActionBlock rejects requests containing secrets/PII with HTTP 400.
	ActionBlock = "block"

	// DefaultVaultCapacity bounds the in-memory placeholder -> rawValue LRU cache.
	DefaultVaultCapacity = 16384

	// maxPlaceholderLen caps buffered partial "{{..." suffixes during streaming.
	maxPlaceholderLen = 40

	// maxStreamSessions caps concurrent request stream buffers to avoid unbounded memory
	// if an upstream stream terminates abnormally without EventResponseEnd.
	maxStreamSessions = 4096
)

// MaskPolicy governs secret/PII detection and enforcement behavior.
type MaskPolicy struct {
	Enabled     bool     `json:"enabled"`
	Action      string   `json:"action"` // "mask" | "warn" | "block"
	MaskSecrets bool     `json:"mask_secrets"`
	MaskPII     bool     `json:"mask_pii"`
	CustomWords []string `json:"custom_words"`
	Allowlist   []string `json:"allowlist"`
}

// RedactedItem holds strictly non-sensitive metadata about one detected item for KV audit.
// Raw values MUST NEVER be stored here.
type RedactedItem struct {
	Kind          string `json:"kind"`
	Length        int    `json:"length"`
	PreviewPrefix string `json:"preview_prefix"`
	Placeholder   string `json:"placeholder"`
}

// DefaultPolicy returns the safe default privacy masking configuration.
func DefaultPolicy() MaskPolicy {
	return MaskPolicy{
		Enabled:     true,
		Action:      ActionMask,
		MaskSecrets: true,
		MaskPII:     true,
		CustomWords: []string{},
		Allowlist:   []string{},
	}
}

// Compiled pure-Go stdlib regular expressions for secret & PII detection.
var (
	rePlaceholder = regexp.MustCompile(`\{\{[A-Z][A-Z0-9_]{1,23}_[0-9a-f]{8}\}\}`)

	// Secrets
	rePEMPrivateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.+?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reDBURL         = regexp.MustCompile(`(?:postgres|postgresql|mysql|mongodb(?:\+srv)?|redis|rediss|amqp|amqps)://[^:\s/"']+:[^@\s"']+@[^\s"'<>]+`)
	reJWT           = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`)
	reAnthropicKey  = regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{16,}`)
	reOpenAIKey     = regexp.MustCompile(`sk-[A-Za-z0-9_-]{16,}`)
	reMyTokenKey    = regexp.MustCompile(`mt_sk_[A-Za-z0-9_-]{12,}`)
	reStripeKey     = regexp.MustCompile(`(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}`)
	reGitHubToken   = regexp.MustCompile(`(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`)
	reAWSKey        = regexp.MustCompile(`(?:AKIA|ASIA)[0-9A-Z]{16}`)
	reBearerToken   = regexp.MustCompile(`(?i)\bBearer[ \t]+([A-Za-z0-9._~+/=-]{20,})`)

	// PII
	reChinaID    = regexp.MustCompile(`[1-9]\d{5}(?:18|19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[0-9Xx]`)
	reCreditCard = regexp.MustCompile(`\d(?:[ -]?\d){12,18}`)
	reEmail      = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	reChinaPhone = regexp.MustCompile(`1[3-9]\d{9}`)
)

var validChinaProvinceCodes = map[string]bool{
	"11": true, "12": true, "13": true, "14": true, "15": true,
	"21": true, "22": true, "23": true,
	"31": true, "32": true, "33": true, "34": true, "35": true, "36": true, "37": true,
	"41": true, "42": true, "43": true, "44": true, "45": true, "46": true,
	"50": true, "51": true, "52": true, "53": true, "54": true,
	"61": true, "62": true, "63": true, "64": true, "65": true,
	"71": true, "81": true, "82": true,
}

var chinaIDWeights = [17]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}

const chinaIDCheckTable = "10X98765432"

type span struct {
	start int
	end   int
}

type candidateMatch struct {
	start    int
	end      int
	kind     string
	priority int
	raw      string
}

type vaultEntry struct {
	rawKey      string // kind + "\x00" + raw
	placeholder string
	rawValue    string
}

// Engine performs deterministic bidirectional masking/unmasking strictly in memory.
// The ephemeral HMAC salt and placeholder->rawValue LRU map NEVER touch disk or KV.
type Engine struct {
	salt []byte

	mu       sync.Mutex
	capacity int
	lru      *list.List
	byRawKey map[string]*list.Element
	byHolder map[string]*list.Element
}

// NewEngine constructs an Engine with a freshly generated ephemeral 256-bit HMAC salt.
func NewEngine(capacity int) *Engine {
	if capacity <= 0 {
		capacity = DefaultVaultCapacity
	}
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		// Fallback to high-resolution monotonic entropy only if OS CSPRNG fails.
		h := sha256.Sum256([]byte(fmt.Sprintf("mytoken-privacy-fallback-%d", time.Now().UnixNano())))
		copy(salt, h[:])
	}
	return newEngineWithSalt(salt, capacity)
}

func newEngineWithSalt(salt []byte, capacity int) *Engine {
	cp := make([]byte, len(salt))
	copy(cp, salt)
	return &Engine{
		salt:     cp,
		capacity: capacity,
		lru:      list.New(),
		byRawKey: make(map[string]*list.Element),
		byHolder: make(map[string]*list.Element),
	}
}

// CloneEphemeral creates an isolated Engine sharing the same salt (for deterministic preview)
// but with its own separate vault so live-tester runs never pollute production mappings.
func (e *Engine) CloneEphemeral() *Engine {
	return newEngineWithSalt(e.salt, 512)
}

// VaultSize returns the number of active placeholder mappings held in memory.
func (e *Engine) VaultSize() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lru.Len()
}

// Lookup resolves a placeholder back to its original raw value in memory.
func (e *Engine) Lookup(placeholder string) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	el, ok := e.byHolder[placeholder]
	if !ok {
		return "", false
	}
	e.lru.MoveToFront(el)
	return el.Value.(*vaultEntry).rawValue, true
}

// placeholderFor deterministically maps (kind, rawValue) -> "{{KIND_xxxxxxxx}}".
// When storeInVault is true, the mapping is recorded in the bounded in-memory LRU map.
func (e *Engine) placeholderFor(kind, rawValue string, storeInVault bool) string {
	rawKey := kind + "\x00" + rawValue

	e.mu.Lock()
	defer e.mu.Unlock()

	if el, ok := e.byRawKey[rawKey]; ok {
		e.lru.MoveToFront(el)
		return el.Value.(*vaultEntry).placeholder
	}

	// Deterministic HMAC-SHA256 derivation with collision avoidance.
	var ph string
	for attempt := 0; ; attempt++ {
		mac := hmac.New(sha256.New, e.salt)
		mac.Write([]byte(kind))
		mac.Write([]byte{0})
		if attempt > 0 {
			fmt.Fprintf(mac, "%d\x00", attempt)
		}
		mac.Write([]byte(rawValue))
		sum := mac.Sum(nil)
		cand := fmt.Sprintf("{{%s_%s}}", kind, hex.EncodeToString(sum[:4]))
		if existing, clash := e.byHolder[cand]; clash && existing.Value.(*vaultEntry).rawKey != rawKey {
			continue
		}
		ph = cand
		break
	}

	if storeInVault {
		ent := &vaultEntry{
			rawKey:      rawKey,
			placeholder: ph,
			rawValue:    rawValue,
		}
		el := e.lru.PushFront(ent)
		e.byRawKey[rawKey] = el
		e.byHolder[ph] = el
		for e.lru.Len() > e.capacity {
			back := e.lru.Back()
			if back == nil {
				break
			}
			evicted := back.Value.(*vaultEntry)
			delete(e.byRawKey, evicted.rawKey)
			delete(e.byHolder, evicted.placeholder)
			e.lru.Remove(back)
		}
	}
	return ph
}

// MaskText detects secrets/PII in text according to pol, returning masked text and
// strictly redacted item summaries. If mutate is false (e.g. warn/block inspection),
// the returned text equals input and mappings are not inserted into the unmask vault.
func (e *Engine) MaskText(text string, pol MaskPolicy, mutate bool) (string, []RedactedItem) {
	if text == "" || !pol.Enabled {
		return text, nil
	}
	matches := detectMatches(text, pol)
	if len(matches) == 0 {
		return text, nil
	}

	items := make([]RedactedItem, 0, len(matches))
	if !mutate {
		for _, m := range matches {
			ph := e.placeholderFor(m.kind, m.raw, false)
			items = append(items, RedactedItem{
				Kind:          m.kind,
				Length:        utf8.RuneCountInString(m.raw),
				PreviewPrefix: redactedPreview(m.raw),
				Placeholder:   ph,
			})
		}
		return text, items
	}

	var b strings.Builder
	b.Grow(len(text))
	cursor := 0
	for _, m := range matches {
		b.WriteString(text[cursor:m.start])
		ph := e.placeholderFor(m.kind, m.raw, true)
		b.WriteString(ph)
		cursor = m.end
		items = append(items, RedactedItem{
			Kind:          m.kind,
			Length:        utf8.RuneCountInString(m.raw),
			PreviewPrefix: redactedPreview(m.raw),
			Placeholder:   ph,
		})
	}
	b.WriteString(text[cursor:])
	return b.String(), items
}

// UnmaskText restores all known placeholders in plain text.
func (e *Engine) UnmaskText(text string) (string, bool) {
	if text == "" || !strings.Contains(text, "{{") {
		return text, false
	}
	out := e.unmaskComplete(text, false)
	return out, out != text
}

// UnmaskJSONString restores all known placeholders inside a JSON string/arguments payload,
// properly JSON-string-escaping each restored secret (newlines, quotes, backslashes, control chars).
func (e *Engine) UnmaskJSONString(text string) (string, bool) {
	if text == "" || !strings.Contains(text, "{{") {
		return text, false
	}
	out := e.unmaskComplete(text, true)
	return out, out != text
}

func (e *Engine) unmaskComplete(text string, jsonEscape bool) string {
	if text == "" || !strings.Contains(text, "{{") {
		return text
	}
	return rePlaceholder.ReplaceAllStringFunc(text, func(ph string) string {
		raw, ok := e.Lookup(ph)
		if !ok {
			return ph
		}
		if jsonEscape {
			return jsonEscapeStringInner(raw)
		}
		return raw
	})
}

// MaskRawJSON walks a JSON payload (such as IRPart.ToolCall or IRPart.ToolRes), masking
// sensitive values inside string leaves while skipping protocol/structural identifier keys.
// If a string value itself is valid JSON (like ToolCall.arguments), it is decoded, masked
// recursively (so escaped PEM private keys with \n match cleanly!), and re-encoded.
func (e *Engine) MaskRawJSON(raw json.RawMessage, pol MaskPolicy, mutate bool, isToolCall bool) (json.RawMessage, []RedactedItem) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !pol.Enabled {
		return raw, nil
	}
	var root any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		// Not valid JSON; inspect/mask as raw string fallback.
		masked, items := e.MaskText(string(raw), pol, mutate)
		if !mutate || len(items) == 0 {
			return raw, items
		}
		return json.RawMessage(masked), items
	}

	var allItems []RedactedItem
	changed := false

	var walk func(val any, key string, depth int) any
	walk = func(val any, key string, depth int) any {
		if depth > 32 {
			return val
		}
		switch v := val.(type) {
		case map[string]any:
			for k, child := range v {
				if shouldSkipJSONKey(k, isToolCall) {
					continue
				}
				v[k] = walk(child, k, depth+1)
			}
			return v
		case []any:
			for i, child := range v {
				v[i] = walk(child, "", depth+1)
			}
			return v
		case string:
			if v == "" {
				return v
			}
			// ToolCall.arguments is commonly a JSON-encoded string whose inner values
			// may contain JSON-escaped newlines (e.g., PEM private keys).
			if key == "arguments" && looksLikeJSONContainer(v) {
				var inner any
				if err := json.Unmarshal([]byte(v), &inner); err == nil {
					prevCount := len(allItems)
					inner = walk(inner, "", depth+1)
					if len(allItems) > prevCount {
						if mutate {
							if encoded, err := marshalNoEscapeHTML(inner); err == nil {
								changed = true
								return string(encoded)
							}
						}
						return v
					}
					return v
				}
			}
			masked, items := e.MaskText(v, pol, mutate)
			if len(items) > 0 {
				allItems = append(allItems, items...)
				if mutate && masked != v {
					changed = true
					return masked
				}
			}
			return v
		default:
			return val
		}
	}

	root = walk(root, "", 0)
	if !mutate || !changed {
		return raw, allItems
	}
	encoded, err := marshalNoEscapeHTML(root)
	if err != nil {
		return raw, allItems
	}
	return json.RawMessage(encoded), allItems
}

// UnmaskToolCallJSON restores placeholders inside an IRPart.ToolCall JSON payload.
// When ToolCall contains a JSON-encoded "arguments" string, placeholders inside it are
// restored with JSON-string escaping so the inner JSON remains strictly valid.
func (e *Engine) UnmaskToolCallJSON(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !bytes.Contains(trimmed, []byte("{{")) {
		return raw, false
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		// Raw fallback
		out, changed := e.UnmaskJSONString(string(raw))
		if !changed {
			return raw, false
		}
		return json.RawMessage(out), true
	}
	changed := false
	if argsVal, ok := obj["arguments"]; ok {
		switch av := argsVal.(type) {
		case string:
			if unmasked, ok := e.UnmaskJSONString(av); ok {
				obj["arguments"] = unmasked
				changed = true
			}
		default:
			if next, ok := e.unmaskJSONValue(av, 0); ok {
				obj["arguments"] = next
				changed = true
			}
		}
	}
	if !changed {
		return raw, false
	}
	encoded, err := marshalNoEscapeHTML(obj)
	if err != nil {
		return raw, false
	}
	return json.RawMessage(encoded), true
}

func (e *Engine) unmaskJSONValue(val any, depth int) (any, bool) {
	if depth > 32 {
		return val, false
	}
	switch v := val.(type) {
	case map[string]any:
		anyChanged := false
		for k, child := range v {
			if next, ok := e.unmaskJSONValue(child, depth+1); ok {
				v[k] = next
				anyChanged = true
			}
		}
		return v, anyChanged
	case []any:
		anyChanged := false
		for i, child := range v {
			if next, ok := e.unmaskJSONValue(child, depth+1); ok {
				v[i] = next
				anyChanged = true
			}
		}
		return v, anyChanged
	case string:
		out, ok := e.UnmaskText(v)
		return out, ok
	default:
		return val, false
	}
}

func shouldSkipJSONKey(key string, isToolCall bool) bool {
	switch key {
	case "call_id", "kind", "namespace", "scheme", "provider_id", "mime_type", "data_b64", "tool", "tool_ref_name":
		return true
	case "name":
		// Preserve function/tool name in ToolCall objects, but allow masking a JSON field
		// literally named "name" inside user arguments or tool results.
		return isToolCall
	default:
		return false
	}
}

func looksLikeJSONContainer(s string) bool {
	t := strings.TrimSpace(s)
	return (strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}")) ||
		(strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]"))
}

func marshalNoEscapeHTML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// jsonEscapeStringInner returns the JSON-string-escaped representation of s
// without the enclosing double quotes (and without escaping <, >, &).
func jsonEscapeStringInner(s string) string {
	b, err := marshalNoEscapeHTML(s)
	if err != nil || len(b) < 2 {
		return s
	}
	return string(b[1 : len(b)-1])
}

// redactedPreview returns a privacy-safe preview that never exposes the raw value.
// For values longer than 6 runes, returns first 3 runes + "***".
// For very short values (<= 6 runes), limits exposure so the secret itself never appears.
func redactedPreview(raw string) string {
	runes := []rune(raw)
	switch {
	case len(runes) <= 3:
		return "***"
	case len(runes) <= 6:
		return string(runes[:1]) + "***"
	default:
		return string(runes[:3]) + "***"
	}
}

// detectMatches runs all enabled detectors, filters existing placeholders & allowlist entries,
// and resolves overlapping matches deterministically by priority -> length -> offset.
func detectMatches(text string, pol MaskPolicy) []candidateMatch {
	protected := findPlaceholderSpans(text)
	var cands []candidateMatch

	if pol.MaskSecrets {
		addRegexMatches(&cands, text, rePEMPrivateKey, "PRIVATE_KEY", 100, false, false, nil)
		addDBURLMatches(&cands, text)
		addRegexMatches(&cands, text, reJWT, "JWT", 90, true, true, nil)
		addRegexMatches(&cands, text, reAnthropicKey, "API_KEY", 86, true, false, nil)
		addRegexMatches(&cands, text, reOpenAIKey, "API_KEY", 85, true, false, nil)
		addRegexMatches(&cands, text, reMyTokenKey, "API_KEY", 85, true, false, nil)
		addRegexMatches(&cands, text, reStripeKey, "API_KEY", 85, true, false, nil)
		addRegexMatches(&cands, text, reGitHubToken, "GITHUB_TOKEN", 85, true, false, nil)
		addRegexMatches(&cands, text, reAWSKey, "AWS_KEY", 85, true, true, nil)
		addBearerMatches(&cands, text)
	}

	if len(pol.CustomWords) > 0 {
		addCustomWordMatches(&cands, text, pol.CustomWords)
	}

	if pol.MaskPII {
		addRegexMatches(&cands, text, reChinaID, "CN_ID", 70, true, true, isValidChinaResidentID)
		addCreditCardMatches(&cands, text)
		addEmailMatches(&cands, text)
		addPhoneMatches(&cands, text)
	}

	if len(cands) == 0 {
		return nil
	}

	// Filter protected placeholders and allowlisted values.
	filtered := cands[:0]
	for _, c := range cands {
		if overlapsAny(c.start, c.end, protected) {
			continue
		}
		if isAllowlisted(c.raw, c.kind, pol.Allowlist) {
			continue
		}
		filtered = append(filtered, c)
	}
	if len(filtered) == 0 {
		return nil
	}

	// Sort by priority desc, span length desc, start asc.
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].priority != filtered[j].priority {
			return filtered[i].priority > filtered[j].priority
		}
		li := filtered[i].end - filtered[i].start
		lj := filtered[j].end - filtered[j].start
		if li != lj {
			return li > lj
		}
		return filtered[i].start < filtered[j].start
	})

	// Greedily pick non-overlapping spans.
	var accepted []candidateMatch
	var occupied []span
	for _, c := range filtered {
		if overlapsAny(c.start, c.end, occupied) {
			continue
		}
		accepted = append(accepted, c)
		occupied = append(occupied, span{start: c.start, end: c.end})
	}

	// Sort accepted spans in source order for linear replacement.
	sort.Slice(accepted, func(i, j int) bool {
		return accepted[i].start < accepted[j].start
	})
	return accepted
}

func findPlaceholderSpans(text string) []span {
	if !strings.Contains(text, "{{") {
		return nil
	}
	locs := rePlaceholder.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return nil
	}
	out := make([]span, 0, len(locs))
	for _, loc := range locs {
		out = append(out, span{start: loc[0], end: loc[1]})
	}
	return out
}

func overlapsAny(start, end int, spans []span) bool {
	for _, sp := range spans {
		if start < sp.end && end > sp.start {
			return true
		}
	}
	return false
}

func addRegexMatches(
	dst *[]candidateMatch,
	text string,
	re *regexp.Regexp,
	kind string,
	priority int,
	checkLeftBoundary bool,
	checkRightBoundary bool,
	validate func(string) bool,
) {
	locs := re.FindAllStringIndex(text, -1)
	for _, loc := range locs {
		s, e := loc[0], loc[1]
		if checkLeftBoundary && s > 0 && isASCIIAlphaNum(text[s-1]) {
			continue
		}
		if checkRightBoundary && e < len(text) && isASCIIAlphaNum(text[e]) {
			continue
		}
		raw := text[s:e]
		if validate != nil && !validate(raw) {
			continue
		}
		*dst = append(*dst, candidateMatch{
			start:    s,
			end:      e,
			kind:     kind,
			priority: priority,
			raw:      raw,
		})
	}
}

func addDBURLMatches(dst *[]candidateMatch, text string) {
	locs := reDBURL.FindAllStringIndex(text, -1)
	for _, loc := range locs {
		s, e := loc[0], loc[1]
		// Trim trailing sentence punctuation (e.g. "postgres://u:p@h/db.")
		for e > s {
			ch := text[e-1]
			if ch == '.' || ch == ',' || ch == ';' || ch == ')' || ch == ']' {
				e--
				continue
			}
			break
		}
		if e <= s {
			continue
		}
		*dst = append(*dst, candidateMatch{
			start:    s,
			end:      e,
			kind:     "DB_URL",
			priority: 95,
			raw:      text[s:e],
		})
	}
}

func addBearerMatches(dst *[]candidateMatch, text string) {
	sub := reBearerToken.FindAllStringSubmatchIndex(text, -1)
	for _, m := range sub {
		if len(m) < 4 || m[2] < 0 || m[3] < 0 {
			continue
		}
		s, e := m[2], m[3]
		*dst = append(*dst, candidateMatch{
			start:    s,
			end:      e,
			kind:     "BEARER_TOKEN",
			priority: 80,
			raw:      text[s:e],
		})
	}
}

func addCustomWordMatches(dst *[]candidateMatch, text string, words []string) {
	for _, rawWord := range words {
		w := strings.TrimSpace(rawWord)
		if w == "" {
			continue
		}
		offset := 0
		for offset < len(text) {
			idx := strings.Index(text[offset:], w)
			if idx < 0 {
				break
			}
			s := offset + idx
			e := s + len(w)
			*dst = append(*dst, candidateMatch{
				start:    s,
				end:      e,
				kind:     "CUSTOM",
				priority: 75,
				raw:      w,
			})
			offset = e
		}
	}
}

func addEmailMatches(dst *[]candidateMatch, text string) {
	locs := reEmail.FindAllStringIndex(text, -1)
	for _, loc := range locs {
		s, e := loc[0], loc[1]
		if s > 0 && isEmailLocalChar(text[s-1]) {
			continue
		}
		if e < len(text) && isASCIIAlphaNum(text[e]) {
			continue
		}
		raw := text[s:e]
		if !isValidRealEmail(raw) {
			continue
		}
		*dst = append(*dst, candidateMatch{
			start:    s,
			end:      e,
			kind:     "EMAIL",
			priority: 60,
			raw:      raw,
		})
	}
}

func isValidRealEmail(email string) bool {
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at >= len(email)-1 {
		return false
	}
	domain := strings.ToLower(email[at+1:])
	if strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return false
	}
	switch domain {
	case "example.com", "example.org", "example.net", "example", "localhost", "invalid", "test":
		return false
	}
	for _, suffix := range []string{".example.com", ".example.org", ".example.net", ".example", ".test", ".invalid", ".localhost"} {
		if strings.HasSuffix(domain, suffix) {
			return false
		}
	}
	return true
}

func addCreditCardMatches(dst *[]candidateMatch, text string) {
	locs := reCreditCard.FindAllStringIndex(text, -1)
	for _, loc := range locs {
		s, e := loc[0], loc[1]
		if s > 0 && (isASCIIAlphaNum(text[s-1]) || text[s-1] == '.') {
			continue
		}
		if e < len(text) && (isASCIIAlphaNum(text[e]) || text[e] == '.') {
			continue
		}
		raw := text[s:e]
		// Reject mixed space + dash separators (avoids matching timestamps like "2026-01-01 12345678").
		if strings.ContainsRune(raw, ' ') && strings.ContainsRune(raw, '-') {
			continue
		}
		digits := extractASCIIDigits(raw)
		if !isValidLuhn(digits) {
			continue
		}
		*dst = append(*dst, candidateMatch{
			start:    s,
			end:      e,
			kind:     "CREDIT_CARD",
			priority: 65,
			raw:      raw,
		})
	}
}

func addPhoneMatches(dst *[]candidateMatch, text string) {
	locs := reChinaPhone.FindAllStringIndex(text, -1)
	for _, loc := range locs {
		s, e := loc[0], loc[1]
		if s > 0 && (isASCIIWordChar(text[s-1]) || text[s-1] == '.') {
			continue
		}
		if e < len(text) && (isASCIIWordChar(text[e]) || text[e] == '.') {
			continue
		}
		*dst = append(*dst, candidateMatch{
			start:    s,
			end:      e,
			kind:     "PHONE",
			priority: 55,
			raw:      text[s:e],
		})
	}
}

func isAllowlisted(raw, kind string, allowlist []string) bool {
	for _, item := range allowlist {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if raw == trimmed {
			return true
		}
		if kind == "EMAIL" && strings.EqualFold(raw, trimmed) {
			return true
		}
	}
	return false
}

// isValidLuhn validates a 13–19 digit card number using the ISO/IEC 7812 Luhn checksum.
func isValidLuhn(digits string) bool {
	n := len(digits)
	if n < 13 || n > 19 {
		return false
	}
	allZero := true
	sum := 0
	double := false
	for i := n - 1; i >= 0; i-- {
		c := digits[i]
		if c < '0' || c > '9' {
			return false
		}
		d := int(c - '0')
		if d != 0 {
			allZero = false
		}
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return !allZero && sum%10 == 0
}

// isValidChinaResidentID validates an 18-digit China Resident ID against
// province code, calendar birth date, and GB 11643-1999 mod-11 checksum.
func isValidChinaResidentID(id string) bool {
	if len(id) != 18 {
		return false
	}
	if !validChinaProvinceCodes[id[0:2]] {
		return false
	}
	if _, err := time.Parse("20060102", id[6:14]); err != nil {
		return false
	}
	sum := 0
	for i := 0; i < 17; i++ {
		c := id[i]
		if c < '0' || c > '9' {
			return false
		}
		sum += int(c-'0') * chinaIDWeights[i]
	}
	expected := chinaIDCheckTable[sum%11]
	last := id[17]
	if last == 'x' {
		last = 'X'
	}
	return last == expected
}

func extractASCIIDigits(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isASCIIWordChar(b byte) bool {
	return isASCIIAlphaNum(b) || b == '_'
}

func isEmailLocalChar(b byte) bool {
	return isASCIIAlphaNum(b) || b == '.' || b == '_' || b == '%' || b == '+' || b == '-'
}

// --- Streaming-Safe Unmasker ---

// channelUnmasker buffers potential partial "{{..." placeholder prefixes across arbitrary
// SSE chunk boundaries for a single stream channel (either plain text or JSON arguments).
type channelUnmasker struct {
	engine  *Engine
	pending string
	emitted strings.Builder
}

func newChannelUnmasker(engine *Engine) *channelUnmasker {
	return &channelUnmasker{engine: engine}
}

// Emitted returns the concatenation of everything emitted so far on this channel.
func (u *channelUnmasker) Emitted() string {
	return u.emitted.String()
}

// HasPending reports whether trailing bytes are currently buffered awaiting completion.
func (u *channelUnmasker) HasPending() bool {
	return u.pending != ""
}

// Feed consumes one streaming chunk, returning the safe unmasked output ready for immediate
// emission while holding back any trailing partial "{{..." prefix (up to maxPlaceholderLen).
func (u *channelUnmasker) Feed(chunk string, jsonEscape bool) string {
	if u.pending == "" && !strings.ContainsRune(chunk, '{') {
		u.emitted.WriteString(chunk)
		return chunk
	}

	data := u.pending + chunk
	u.pending = ""

	var out strings.Builder
	out.Grow(len(data))

	pos := 0
	for pos < len(data) {
		rel := strings.Index(data[pos:], "{{")
		if rel < 0 {
			// Guard against a split "{{" where the chunk ends with a single '{'.
			if data[len(data)-1] == '{' {
				out.WriteString(data[pos : len(data)-1])
				u.pending = "{"
			} else {
				out.WriteString(data[pos:])
			}
			break
		}

		start := pos + rel
		out.WriteString(data[pos:start])
		rest := data[start:]

		nextOpen := strings.Index(rest[2:], "{{")
		closeRel := strings.Index(rest[2:], "}}")

		if closeRel >= 0 && (nextOpen < 0 || closeRel < nextOpen) {
			end := 2 + closeRel + 2 // inclusive of "}}"
			cand := rest[:end]
			if len(cand) <= maxPlaceholderLen && rePlaceholder.MatchString(cand) {
				if raw, ok := u.engine.Lookup(cand); ok {
					if jsonEscape {
						out.WriteString(jsonEscapeStringInner(raw))
					} else {
						out.WriteString(raw)
					}
					pos = start + end
					continue
				}
			}
			out.WriteString(cand)
			pos = start + end
			continue
		}

		if nextOpen >= 0 {
			// Another "{{" precedes any "}}": flush the unclosed prefix up to the inner "{{".
			out.WriteString(rest[:2+nextOpen])
			pos = start + 2 + nextOpen
			continue
		}

		// No "}}" and no subsequent "{{". Hold back short single-line prefixes up to maxPlaceholderLen.
		if len(rest) <= maxPlaceholderLen && !strings.ContainsAny(rest, "\r\n") {
			u.pending = rest
			break
		}

		// Too long or spans a newline: emit everything except a possible trailing '{'.
		if rest[len(rest)-1] == '{' {
			out.WriteString(rest[:len(rest)-1])
			u.pending = "{"
		} else {
			out.WriteString(rest)
		}
		break
	}

	res := out.String()
	u.emitted.WriteString(res)
	return res
}

// Flush releases any buffered partial prefix verbatim (or unmasked if complete) at part/stream end.
func (u *channelUnmasker) Flush(jsonEscape bool) string {
	if u.pending == "" {
		return ""
	}
	rem := u.pending
	u.pending = ""
	res := u.engine.unmaskComplete(rem, jsonEscape)
	u.emitted.WriteString(res)
	return res
}

type partStreamState struct {
	text *channelUnmasker
	args *channelUnmasker
}

type requestStreamState struct {
	reqID string
	parts map[int]*partStreamState
}

// StreamUnmasker manages per-request, per-part-index streaming unmask buffers safely across goroutines.
type StreamUnmasker struct {
	engine *Engine

	mu       sync.Mutex
	order    *list.List
	sessions map[string]*list.Element
}

// NewStreamUnmasker constructs a bounded concurrent StreamUnmasker backed by engine.
func NewStreamUnmasker(engine *Engine) *StreamUnmasker {
	return &StreamUnmasker{
		engine:   engine,
		order:    list.New(),
		sessions: make(map[string]*list.Element),
	}
}

func (s *StreamUnmasker) getOrCreatePartLocked(reqID string, index int) *partStreamState {
	el, ok := s.sessions[reqID]
	var sess *requestStreamState
	if !ok {
		sess = &requestStreamState{
			reqID: reqID,
			parts: make(map[int]*partStreamState),
		}
		el = s.order.PushFront(sess)
		s.sessions[reqID] = el
		for s.order.Len() > maxStreamSessions {
			back := s.order.Back()
			if back == nil {
				break
			}
			evicted := back.Value.(*requestStreamState)
			delete(s.sessions, evicted.reqID)
			s.order.Remove(back)
		}
	} else {
		s.order.MoveToFront(el)
		sess = el.Value.(*requestStreamState)
	}
	ps, ok := sess.parts[index]
	if !ok {
		ps = &partStreamState{
			text: newChannelUnmasker(s.engine),
			args: newChannelUnmasker(s.engine),
		}
		sess.parts[index] = ps
	}
	return ps
}

// FeedText feeds a streaming DeltaText chunk for (reqID, index).
func (s *StreamUnmasker) FeedText(reqID string, index int, chunk string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.getOrCreatePartLocked(reqID, index)
	return ps.text.Feed(chunk, false)
}

// FeedArgs feeds a streaming DeltaArgs JSON chunk for (reqID, index), escaping restored values for JSON strings.
func (s *StreamUnmasker) FeedArgs(reqID string, index int, chunk string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.getOrCreatePartLocked(reqID, index)
	return ps.args.Feed(chunk, true)
}

// FlushPart flushes and removes the stream buffer for (reqID, index), returning the
// pre-flush emitted snapshots and any newly flushed text/args suffixes.
func (s *StreamUnmasker) FlushPart(reqID string, index int) (emittedText, flushedText, emittedArgs, flushedArgs string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.sessions[reqID]
	if !ok {
		return "", "", "", ""
	}
	sess := el.Value.(*requestStreamState)
	ps, ok := sess.parts[index]
	if !ok {
		return "", "", "", ""
	}
	emittedText = ps.text.Emitted()
	flushedText = ps.text.Flush(false)
	emittedArgs = ps.args.Emitted()
	flushedArgs = ps.args.Flush(true)
	delete(sess.parts, index)
	return emittedText, flushedText, emittedArgs, flushedArgs
}

// FinishRequest flushes any lingering buffered parts for reqID and removes the session.
func (s *StreamUnmasker) FinishRequest(reqID string) (flushedText, flushedArgs string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.sessions[reqID]
	if !ok {
		return "", ""
	}
	sess := el.Value.(*requestStreamState)
	if len(sess.parts) > 0 {
		indices := make([]int, 0, len(sess.parts))
		for idx := range sess.parts {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		var tb, ab strings.Builder
		for _, idx := range indices {
			ps := sess.parts[idx]
			if rem := ps.text.Flush(false); rem != "" {
				tb.WriteString(rem)
			}
			if rem := ps.args.Flush(true); rem != "" {
				ab.WriteString(rem)
			}
		}
		flushedText = tb.String()
		flushedArgs = ab.String()
	}
	delete(s.sessions, reqID)
	s.order.Remove(el)
	return flushedText, flushedArgs
}

// ActiveSessions returns the number of currently tracked request stream sessions (useful for testing cleanup).
func (s *StreamUnmasker) ActiveSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}
