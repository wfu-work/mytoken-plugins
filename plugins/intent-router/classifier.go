package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

const (
	IntentCodingComplex = "coding_complex"
	IntentReasoning     = "reasoning"
	IntentQuickQA       = "quick_qa"
	IntentTranslation   = "translation"
	IntentSummarization = "summarization"
	IntentFallback      = "fallback"

	MethodLLM   = "llm"
	MethodRules = "rules"

	DefaultTriggerModel    = "auto/intent"
	DefaultClassifierModel = "gpt-4o-mini"
	DefaultTimeoutMs       = 2500

	maxClassifierPromptRunes = 1500
	maxClassifierRespBytes   = 64 * 1024
)

var canonicalIntents = []string{
	IntentCodingComplex,
	IntentReasoning,
	IntentQuickQA,
	IntentTranslation,
	IntentSummarization,
	IntentFallback,
}

var classifiableIntents = []string{
	IntentCodingComplex,
	IntentReasoning,
	IntentQuickQA,
	IntentTranslation,
	IntentSummarization,
}

// ClassifyInput holds normalized features extracted from a canonical IRRequest.
type ClassifyInput struct {
	Prompt       string
	HasTools     bool
	MessageCount int
	TotalChars   int
}

// ClassificationResult records the intent label, classification method, latency, and explanation.
type ClassificationResult struct {
	Intent          string
	Method          string // "llm" | "rules"
	LatencyMs       int64
	Reason          string
	FallbackFromLLM bool
}

// ClassifierConfig holds LLM classifier endpoint configuration.
type ClassifierConfig struct {
	URL       string
	Model     string
	APIKey    string
	TimeoutMs int
}

// ExtractClassifyInput extracts the latest user turn and structural features from req.
func ExtractClassifyInput(req *sidecar.IRRequest) ClassifyInput {
	if req == nil {
		return ClassifyInput{}
	}
	in := ClassifyInput{
		MessageCount: len(req.Messages),
		HasTools:     hasNonEmptyJSONArray(req.Tools),
	}

	var latestUser string
	var fallbackLast string
	for _, msg := range req.Messages {
		msgText := joinMessageText(msg.Parts)
		in.TotalChars += utf8.RuneCountInString(msgText)
		if strings.TrimSpace(msgText) != "" {
			fallbackLast = msgText
			if strings.EqualFold(strings.TrimSpace(msg.Role), "user") {
				latestUser = msgText
			}
		}
	}
	if latestUser != "" {
		in.Prompt = strings.TrimSpace(latestUser)
	} else {
		in.Prompt = strings.TrimSpace(fallbackLast)
	}
	return in
}

func joinMessageText(parts []sidecar.IRPart) string {
	var segs []string
	for _, pt := range parts {
		if t := strings.TrimSpace(pt.Text); t != "" {
			segs = append(segs, t)
		}
	}
	return strings.Join(segs, "\n")
}

func hasNonEmptyJSONArray(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("[]")) {
		return false
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(trimmed, &arr); err == nil {
		return len(arr) > 0
	}
	return true
}

// Classify runs the LLM classifier when cfg.URL is configured, safely falling back
// to deterministic rule classification on timeout, network error, or invalid response.
func Classify(ctx context.Context, client *http.Client, cfg ClassifierConfig, in ClassifyInput) ClassificationResult {
	start := time.Now()
	if strings.TrimSpace(cfg.URL) != "" {
		label, err := classifyViaLLM(ctx, client, cfg, in)
		if err == nil && label != "" {
			return ClassificationResult{
				Intent:    label,
				Method:    MethodLLM,
				LatencyMs: time.Since(start).Milliseconds(),
				Reason:    fmt.Sprintf("llm(%s)", firstNonEmpty(strings.TrimSpace(cfg.Model), DefaultClassifierModel)),
			}
		}
		ruleRes := ClassifyByRules(in)
		ruleRes.LatencyMs = time.Since(start).Milliseconds()
		ruleRes.FallbackFromLLM = true
		if errors.Is(err, context.DeadlineExceeded) {
			ruleRes.Reason = "llm_timeout_fallback: " + ruleRes.Reason
		} else if err != nil {
			ruleRes.Reason = "llm_error_fallback: " + ruleRes.Reason
		}
		return ruleRes
	}
	return ClassifyByRules(in)
}

func classifyViaLLM(ctx context.Context, client *http.Client, cfg ClassifierConfig, in ClassifyInput) (string, error) {
	endpoint, err := normalizeClassifierEndpoint(cfg.URL)
	if err != nil {
		return "", err
	}

	timeoutMs := cfg.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = DefaultTimeoutMs
	}
	if timeoutMs > 30000 {
		timeoutMs = 30000
	}

	callCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultClassifierModel
	}
	prompt := truncateRunes(in.Prompt, maxClassifierPromptRunes)
	if in.HasTools {
		prompt = "[Request includes tool definitions]\n" + prompt
	}

	reqPayload := map[string]any{
		"model":       model,
		"temperature": 0,
		"max_tokens":  24,
		"stream":      false,
		"messages": []map[string]string{
			{
				"role":    "system",
				"content": "You are an intent router classifier. Classify the user message into exactly one label from: coding_complex, reasoning, quick_qa, translation, summarization. Output ONLY the label with no punctuation or explanation.",
			},
			{
				"role":    "user",
				"content": prompt,
			},
		},
	}
	bodyBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return "", err
	}

	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-MyToken-Intent-Classifier", "1")
	if key := strings.TrimSpace(cfg.APIKey); key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}

	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxClassifierRespBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("classifier HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			Text string `json:"text"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("classifier returned empty choices")
	}
	rawLabel := firstNonEmpty(parsed.Choices[0].Message.Content, parsed.Choices[0].Text)
	label := parseIntentLabel(rawLabel)
	if label == "" {
		return "", fmt.Errorf("unrecognized intent label %q", strings.TrimSpace(rawLabel))
	}
	return label, nil
}

func normalizeClassifierEndpoint(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", errors.New("classifier_url is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid classifier_url %q", rawURL)
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	switch {
	case cleanPath == "":
		u.Path = "/v1/chat/completions"
	case strings.HasSuffix(cleanPath, "/v1"):
		u.Path = cleanPath + "/chat/completions"
	default:
		u.Path = cleanPath
	}
	return u.String(), nil
}

func parseIntentLabel(raw string) string {
	clean := strings.ToLower(strings.TrimSpace(raw))
	clean = strings.Trim(clean, "`\"'.,:;!?\n\r\t ")
	for _, label := range classifiableIntents {
		if clean == label {
			return label
		}
	}
	// Check if one canonical label is embedded cleanly in a short response.
	for _, label := range classifiableIntents {
		if strings.Contains(clean, label) {
			return label
		}
	}
	return ""
}

// ClassifyByRules performs fast, deterministic, zero-network intent classification.
func ClassifyByRules(in ClassifyInput) ClassificationResult {
	start := time.Now()
	prompt := strings.TrimSpace(in.Prompt)
	lower := strings.ToLower(prompt)
	runeLen := utf8.RuneCountInString(prompt)

	scores := map[string]float64{
		IntentCodingComplex: 0,
		IntentReasoning:     0,
		IntentQuickQA:       0,
		IntentTranslation:   0,
		IntentSummarization: 0,
	}
	reasons := map[string][]string{}

	addScore := func(intent string, delta float64, signal string) {
		scores[intent] += delta
		if signal != "" && len(reasons[intent]) < 3 {
			reasons[intent] = append(reasons[intent], signal)
		}
	}

	// 1. Translation cues (high precision).
	translationCues := []string{
		"translate", "translation", "localize", "in english", "to english",
		"in chinese", "to chinese", "in japanese", "to japanese", "to french", "to spanish",
		"翻译", "译成", "译为", "翻成", "中译英", "英译中", "转成英文", "转成中文", "日文翻译",
	}
	transHits := 0
	for _, cue := range translationCues {
		if strings.Contains(lower, cue) {
			transHits++
			if transHits <= 2 {
				addScore(IntentTranslation, 4.5, cue)
			}
		}
	}

	// 2. Summarization cues (high precision).
	summaryCues := []string{
		"summarize", "summary", "tl;dr", "tldr", "key takeaways", "bullet points",
		"condense", "recap", "executive summary", "digest",
		"总结", "摘要", "概括", "提炼要点", "归纳", "精简一下", "核心要点",
	}
	sumHits := 0
	for _, cue := range summaryCues {
		if strings.Contains(lower, cue) {
			sumHits++
			if sumHits <= 2 {
				addScore(IntentSummarization, 4.2, cue)
			}
		}
	}
	if sumHits > 0 && runeLen >= 200 {
		addScore(IntentSummarization, 1.5, "long_source_text")
	}

	// 3. Complex coding signals: fenced code blocks, stack traces, tool schemas, engineering keywords.
	if strings.Contains(prompt, "```") {
		addScore(IntentCodingComplex, 4.0, "code_block")
	}
	if in.HasTools {
		addScore(IntentCodingComplex, 2.5, "tool_schemas")
	}

	stackTraceCues := []string{
		"panic:", "traceback", "stack trace", "nil pointer", "segmentation fault",
		"syntaxerror", "typeerror", "referenceerror", "goroutine ", "exception in thread",
		"error[e", "undefined:", "compilation failed", "编译报错", "堆栈",
	}
	for _, cue := range stackTraceCues {
		if strings.Contains(lower, cue) {
			addScore(IntentCodingComplex, 3.8, "stack_trace")
			break
		}
	}

	codingCues := []string{
		"refactor", "implement", "debug", "unit test", "benchmark", "race condition",
		"deadlock", "dockerfile", "kubernetes", "sql query", "regex", "typescript",
		"golang", "rust", "python", "func ", "class ", "async ", "await ",
		"microservice", "api endpoint", "pull request", "diff",
		"重构", "实现一个", "排查", "修复 bug", "修bug", "单元测试", "写代码", "代码实现", "并发", "死锁", "接口代码",
	}
	codeHits := 0
	for _, cue := range codingCues {
		if strings.Contains(lower, cue) {
			codeHits++
			if codeHits <= 3 {
				addScore(IntentCodingComplex, 2.2, cue)
			}
		}
	}
	if runeLen >= 500 && hasCodeSyntaxTokens(prompt) {
		addScore(IntentCodingComplex, 2.0, "long_code_prompt")
	}

	// 4. Reasoning / math / proofs / deep architecture analysis signals.
	reasoningCues := []string{
		"prove", "proof", "theorem", "derive", "equation", "integral", "probability",
		"time complexity", "big-o", "step by step", "first principles", "trade-off",
		"tradeoff", "system design", "architecture", "game theory", "formal verification",
		"induction", "counterexample", "evaluate pros and cons",
		"证明", "推导", "数学", "概率", "时间复杂度", "架构设计", "深度分析", "逻辑推理", "权衡", "博弈", "系统设计",
	}
	reasonHits := 0
	for _, cue := range reasoningCues {
		if strings.Contains(lower, cue) {
			reasonHits++
			if reasonHits <= 3 {
				addScore(IntentReasoning, 3.0, cue)
			}
		}
	}
	mathTokens := []string{`\frac`, `\sum`, `\int`, "∀", "∃", "∑", "∫", "⇒"}
	for _, tok := range mathTokens {
		if strings.Contains(prompt, tok) {
			addScore(IntentReasoning, 2.5, "math_notation")
			break
		}
	}
	if runeLen >= 400 && scores[IntentCodingComplex] == 0 && scores[IntentTranslation] == 0 && scores[IntentSummarization] == 0 {
		addScore(IntentReasoning, 1.5, "long_analytical_prompt")
	}

	// 5. Quick QA baseline for concise factual / conversational queries.
	if runeLen <= 180 && !strings.Contains(prompt, "```") && !in.HasTools {
		addScore(IntentQuickQA, 2.0, "short_prompt")
		if runeLen <= 80 {
			addScore(IntentQuickQA, 1.0, "concise_query")
		}
	}
	qaPrefixes := []string{
		"what is", "who is", "when is", "when was", "where is", "how many", "capital of",
		"hi", "hello", "hey", "define ", "什么是", "谁是", "多少", "你好", "请问", "介绍一下",
	}
	for _, pref := range qaPrefixes {
		if strings.HasPrefix(lower, pref) {
			addScore(IntentQuickQA, 1.2, "qa_prefix")
			break
		}
	}

	bestIntent := IntentQuickQA
	bestScore := -1.0
	for _, intent := range classifiableIntents {
		sc := scores[intent]
		if sc > bestScore {
			bestScore = sc
			bestIntent = intent
		}
	}

	reason := "default_quick_qa"
	if bestScore > 0 && len(reasons[bestIntent]) > 0 {
		reason = fmt.Sprintf("rules(%.1f: %s)", bestScore, strings.Join(reasons[bestIntent], ", "))
	}

	return ClassificationResult{
		Intent:    bestIntent,
		Method:    MethodRules,
		LatencyMs: time.Since(start).Milliseconds(),
		Reason:    reason,
	}
}

func hasCodeSyntaxTokens(s string) bool {
	tokens := []string{"{", "}", ":=", "=>", "->", "();", "func ", "def ", "return "}
	hits := 0
	for _, t := range tokens {
		if strings.Contains(s, t) {
			hits++
		}
	}
	return hits >= 3
}

// MatchModelPattern matches a model name against an exact pattern or '*' / '?' glob (case-insensitive).
func MatchModelPattern(pattern, model string) bool {
	p := strings.ToLower(strings.TrimSpace(pattern))
	if p == "" {
		return false
	}
	if p == "*" {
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

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
