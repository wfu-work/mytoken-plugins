package main

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode"
)

const (
	defaultMaxFullTools    = 5
	defaultMaxCompactTools = 15
)

// FullToolMatch is a top-ranked match returned with its complete inputSchema.
type FullToolMatch struct {
	Name         string          `json:"name"`
	Server       string          `json:"server"`
	OriginalName string          `json:"original_name"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema,omitempty"`
	Score        int             `json:"score"`
}

// CompactToolSummary is a lightweight summary for additional matches (results #6..#20) without full schema.
type CompactToolSummary struct {
	Name        string `json:"name"`
	Server      string `json:"server"`
	Description string `json:"description,omitempty"`
	Score       int    `json:"score"`
}

// SearchToolsResult is returned by find_tools to minimize context token usage while keeping discoverability high.
type SearchToolsResult struct {
	Query            string               `json:"query"`
	TotalTools       int                  `json:"total_tools"`
	TotalMatches     int                  `json:"total_matches"`
	Tools            []FullToolMatch      `json:"tools"`
	CompactSummaries []CompactToolSummary `json:"compact_summaries,omitempty"`
}

type token struct {
	text    string
	unigram bool // single CJK character fallback token
}

// Tokenize splits mixed English & CJK text across script boundaries, snake/kebab/camelCase,
// and emits CJK full spans + overlapping bigrams + unigram fallbacks.
func Tokenize(input string) []token {
	if strings.TrimSpace(input) == "" {
		return nil
	}

	runes := []rune(input)
	seen := make(map[string]bool)
	var out []token
	add := func(s string, unigram bool) {
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, token{text: s, unigram: unigram})
	}

	i := 0
	for i < len(runes) {
		r := runes[i]
		switch {
		case isASCIIWordRune(r):
			start := i
			for i < len(runes) && isASCIIWordRune(runes[i]) {
				i++
			}
			word := string(runes[start:i])
			lower := strings.ToLower(word)
			add(lower, false)
			for _, sub := range splitCamelCase(word) {
				if sub != lower {
					add(sub, false)
				}
			}

		case isCJKRune(r):
			start := i
			for i < len(runes) && isCJKRune(runes[i]) {
				i++
			}
			span := runes[start:i]
			if len(span) >= 2 {
				add(string(span), false)
				for j := 0; j+1 < len(span); j++ {
					add(string(span[j:j+2]), false)
				}
			}
			for _, cr := range span {
				add(string(cr), true)
			}

		case unicode.IsLetter(r) || unicode.IsDigit(r):
			start := i
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i])) && !isASCIIWordRune(runes[i]) && !isCJKRune(runes[i]) {
				i++
			}
			add(strings.ToLower(string(runes[start:i])), false)

		default:
			i++
		}
	}
	return out
}

func isASCIIWordRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func isCJKRune(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

func splitCamelCase(word string) []string {
	rs := []rune(word)
	if len(rs) < 2 {
		return nil
	}
	var parts []string
	start := 0
	for i := 1; i < len(rs); i++ {
		prev := rs[i-1]
		curr := rs[i]
		var next rune
		if i+1 < len(rs) {
			next = rs[i+1]
		}
		lowerToUpper := unicode.IsLower(prev) && unicode.IsUpper(curr)
		acronymEnd := unicode.IsUpper(prev) && unicode.IsUpper(curr) && next != 0 && unicode.IsLower(next)
		letterDigit := (unicode.IsLetter(prev) && unicode.IsDigit(curr)) || (unicode.IsDigit(prev) && unicode.IsLetter(curr))
		if lowerToUpper || acronymEnd || letterDigit {
			if i > start {
				parts = append(parts, strings.ToLower(string(rs[start:i])))
			}
			start = i
		}
	}
	if start > 0 && start < len(rs) {
		parts = append(parts, strings.ToLower(string(rs[start:])))
	}
	return parts
}

// SearchTools ranks tools by relevance (strictly ranking name matches above description matches)
// and returns up to maxFull complete tool schemas + up to maxCompact compact summaries.
func SearchTools(tools []AggregatedTool, query string, serverFilter string, maxFull int, maxCompact int) SearchToolsResult {
	if maxFull <= 0 {
		maxFull = defaultMaxFullTools
	}
	if maxCompact <= 0 {
		maxCompact = defaultMaxCompactTools
	}
	serverFilterNorm := strings.ToLower(strings.TrimSpace(serverFilter))

	filtered := make([]AggregatedTool, 0, len(tools))
	for _, t := range tools {
		if serverFilterNorm != "" &&
			!strings.EqualFold(t.ServerName, serverFilterNorm) &&
			!strings.EqualFold(t.ServerID, serverFilterNorm) &&
			!strings.Contains(strings.ToLower(t.ServerName), serverFilterNorm) {
			continue
		}
		filtered = append(filtered, t)
	}

	normQuery := strings.ToLower(strings.TrimSpace(query))
	type scoredTool struct {
		tool  AggregatedTool
		score int
	}

	var matches []scoredTool
	if normQuery == "" {
		matches = make([]scoredTool, len(filtered))
		for i, t := range filtered {
			matches[i] = scoredTool{tool: t, score: 1}
		}
		sort.Slice(matches, func(i, j int) bool {
			return matches[i].tool.QualifiedName < matches[j].tool.QualifiedName
		})
	} else {
		qTokens := Tokenize(query)
		// Separate primary tokens (words & CJK bigrams/spans) from fallback single-CJK unigrams.
		var primaryTokens, fallbackTokens []token
		for _, tok := range qTokens {
			if tok.unigram {
				fallbackTokens = append(fallbackTokens, tok)
			} else {
				primaryTokens = append(primaryTokens, tok)
			}
		}
		if len(primaryTokens) == 0 {
			primaryTokens = fallbackTokens
			fallbackTokens = nil
		}

		for _, t := range filtered {
			sc := scoreTool(t, normQuery, primaryTokens, fallbackTokens)
			if sc > 0 {
				matches = append(matches, scoredTool{tool: t, score: sc})
			}
		}
		sort.Slice(matches, func(i, j int) bool {
			if matches[i].score != matches[j].score {
				return matches[i].score > matches[j].score
			}
			return matches[i].tool.QualifiedName < matches[j].tool.QualifiedName
		})
	}

	res := SearchToolsResult{
		Query:        query,
		TotalTools:   len(filtered),
		TotalMatches: len(matches),
		Tools:        []FullToolMatch{},
	}

	fullCount := min(maxFull, len(matches))
	for i := 0; i < fullCount; i++ {
		m := matches[i]
		res.Tools = append(res.Tools, FullToolMatch{
			Name:         m.tool.QualifiedName,
			Server:       m.tool.ServerName,
			OriginalName: m.tool.OriginalName,
			Description:  m.tool.Description,
			InputSchema:  m.tool.InputSchema,
			Score:        m.score,
		})
	}

	if len(matches) > fullCount {
		compactEnd := min(fullCount+maxCompact, len(matches))
		res.CompactSummaries = make([]CompactToolSummary, 0, compactEnd-fullCount)
		for i := fullCount; i < compactEnd; i++ {
			m := matches[i]
			res.CompactSummaries = append(res.CompactSummaries, CompactToolSummary{
				Name:        m.tool.QualifiedName,
				Server:      m.tool.ServerName,
				Description: truncateRunes(m.tool.Description, 140),
				Score:       m.score,
			})
		}
	}

	return res
}

func scoreTool(t AggregatedTool, normQuery string, primaryTokens, fallbackTokens []token) int {
	qNameLower := strings.ToLower(t.QualifiedName)
	origLower := strings.ToLower(t.OriginalName)
	srvLower := strings.ToLower(t.ServerName)
	descLower := strings.ToLower(t.Description)

	nameTokens := tokenSet(Tokenize(t.OriginalName + " " + t.QualifiedName))
	srvTokens := tokenSet(Tokenize(t.ServerName))
	descTokens := tokenSet(Tokenize(t.Description))

	score := 0

	// Exact name matches receive highest priority.
	if origLower == normQuery || qNameLower == normQuery {
		score += 1000
	} else if strings.Contains(origLower, normQuery) || strings.Contains(qNameLower, normQuery) {
		score += 360
	}
	if strings.Contains(srvLower, normQuery) {
		score += 140
	}
	if strings.Contains(descLower, normQuery) {
		score += 90
	}

	matchedPrimaryName := 0
	matchedPrimaryAny := 0
	for _, qt := range primaryTokens {
		hitName := false
		hitDesc := false
		if nameTokens[qt.text] {
			score += 120
			hitName = true
		} else if len([]rune(qt.text)) >= 2 && (strings.Contains(origLower, qt.text) || strings.Contains(qNameLower, qt.text)) {
			score += 80
			hitName = true
		} else if srvTokens[qt.text] {
			score += 55
			hitName = true
		}

		if descTokens[qt.text] {
			score += 30
			hitDesc = true
		} else if len([]rune(qt.text)) >= 2 && strings.Contains(descLower, qt.text) {
			score += 18
			hitDesc = true
		}

		if hitName {
			matchedPrimaryName++
		}
		if hitName || hitDesc {
			matchedPrimaryAny++
		}
	}

	// Fallback CJK unigrams give gentle recall even when exact bigrams differ (e.g., "搜文件" vs "搜索文档").
	for _, ft := range fallbackTokens {
		if nameTokens[ft.text] {
			score += 24
		} else if descTokens[ft.text] {
			score += 8
		}
	}

	if len(primaryTokens) > 0 && matchedPrimaryAny > 0 {
		score += (matchedPrimaryAny * 80) / len(primaryTokens)
		if matchedPrimaryName > 0 {
			score += (matchedPrimaryName * 100) / len(primaryTokens)
		}
	}

	return score
}

func tokenSet(toks []token) map[string]bool {
	m := make(map[string]bool, len(toks))
	for _, t := range toks {
		m[t.text] = true
	}
	return m
}

func truncateRunes(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	rs := []rune(s)
	if len(rs) <= maxLen {
		return s
	}
	return string(rs[:maxLen]) + "..."
}
