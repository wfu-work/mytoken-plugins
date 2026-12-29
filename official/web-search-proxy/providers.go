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
	"strconv"
	"strings"
	"time"
)

const (
	ProviderTavily  = "tavily"
	ProviderBrave   = "brave"
	ProviderExa     = "exa"
	ProviderSearXNG = "searxng"

	defaultTavilyBaseURL = "https://api.tavily.com"
	defaultBraveBaseURL  = "https://api.search.brave.com"
	defaultExaBaseURL    = "https://api.exa.ai"

	cooldown429Default = 60 * time.Second
	cooldown401Default = 15 * time.Minute
	cooldown5xxDefault = 15 * time.Second
	maxSearchRespBytes = 4 << 20
	maxAllowedResults  = 20
)

var allProviderOrder = []string{ProviderTavily, ProviderBrave, ProviderExa, ProviderSearXNG}

// APIKeyEntry represents one API key in a provider's round-robin rotation pool.
type APIKeyEntry struct {
	ID            string    `json:"id"`
	Label         string    `json:"label"`
	Key           string    `json:"key"`
	Enabled       bool      `json:"enabled"`
	SuccessCount  int64     `json:"success_count"`
	ErrorCount    int64     `json:"error_count"`
	CooldownUntil time.Time `json:"cooldown_until,omitempty"`
	LastUsedAt    time.Time `json:"last_used_at,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
}

// ProviderConfig holds provider activation, priority, optional custom base URL, and key pool.
type ProviderConfig struct {
	Name         string        `json:"name"`
	Enabled      bool          `json:"enabled"`
	Priority     int           `json:"priority"`
	BaseURL      string        `json:"base_url,omitempty"`
	Keys         []APIKeyEntry `json:"keys,omitempty"`
	NextKeyIdx   int           `json:"next_key_idx,omitempty"`
	SuccessCount int64         `json:"success_count"`
	ErrorCount   int64         `json:"error_count"`
	LastError    string        `json:"last_error,omitempty"`
}

// SearchItem is the unified normalized search result returned across all providers.
type SearchItem struct {
	Title         string  `json:"title"`
	URL           string  `json:"url"`
	Snippet       string  `json:"snippet"`
	PublishedDate string  `json:"published_date,omitempty"`
	Score         float64 `json:"score,omitempty"`
	Engine        string  `json:"engine,omitempty"`
}

// SearchResponse summarizes an executed web search including failover attribution and latency.
type SearchResponse struct {
	Query     string       `json:"query"`
	Provider  string       `json:"provider"`
	KeyLabel  string       `json:"key_label,omitempty"`
	Results   []SearchItem `json:"results"`
	LatencyMs int64        `json:"latency_ms"`
}

type providerHTTPError struct {
	StatusCode int
	RetryAfter time.Duration
	Message    string
}

func (e *providerHTTPError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
}

func defaultProviderConfigs(searxngURL string) []ProviderConfig {
	return []ProviderConfig{
		{Name: ProviderTavily, Enabled: true, Priority: 1, BaseURL: defaultTavilyBaseURL, Keys: []APIKeyEntry{}},
		{Name: ProviderBrave, Enabled: true, Priority: 2, BaseURL: defaultBraveBaseURL, Keys: []APIKeyEntry{}},
		{Name: ProviderExa, Enabled: true, Priority: 3, BaseURL: defaultExaBaseURL, Keys: []APIKeyEntry{}},
		{Name: ProviderSearXNG, Enabled: strings.TrimSpace(searxngURL) != "", Priority: 4, BaseURL: strings.TrimSpace(searxngURL), Keys: []APIKeyEntry{}},
	}
}

func normalizeProviderName(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case ProviderTavily:
		return ProviderTavily
	case ProviderBrave:
		return ProviderBrave
	case ProviderExa:
		return ProviderExa
	case ProviderSearXNG:
		return ProviderSearXNG
	default:
		return ""
	}
}

func providerRequiresKey(name string) bool {
	return name != ProviderSearXNG
}

func providerEffectiveBaseURL(p ProviderConfig) string {
	u := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	if u != "" {
		return u
	}
	switch p.Name {
	case ProviderTavily:
		return defaultTavilyBaseURL
	case ProviderBrave:
		return defaultBraveBaseURL
	case ProviderExa:
		return defaultExaBaseURL
	default:
		return ""
	}
}

func cooldownForError(err error) time.Duration {
	var httpErr *providerHTTPError
	if errors.As(err, &httpErr) {
		switch {
		case httpErr.StatusCode == http.StatusTooManyRequests:
			if httpErr.RetryAfter > 0 {
				return httpErr.RetryAfter
			}
			return cooldown429Default
		case httpErr.StatusCode == http.StatusUnauthorized || httpErr.StatusCode == http.StatusForbidden:
			return cooldown401Default
		case httpErr.StatusCode >= 500:
			return cooldown5xxDefault
		}
	}
	return cooldown5xxDefault
}

func executeProviderSearch(
	ctx context.Context,
	client *http.Client,
	provider ProviderConfig,
	apiKey string,
	query string,
	maxResults int,
) ([]SearchItem, error) {
	if client == nil {
		client = http.DefaultClient
	}
	if maxResults <= 0 {
		maxResults = 5
	}
	if maxResults > maxAllowedResults {
		maxResults = maxAllowedResults
	}
	baseURL := providerEffectiveBaseURL(provider)
	if baseURL == "" {
		return nil, fmt.Errorf("%s: base URL is not configured", provider.Name)
	}

	switch provider.Name {
	case ProviderTavily:
		return searchTavily(ctx, client, baseURL, apiKey, query, maxResults)
	case ProviderBrave:
		return searchBrave(ctx, client, baseURL, apiKey, query, maxResults)
	case ProviderExa:
		return searchExa(ctx, client, baseURL, apiKey, query, maxResults)
	case ProviderSearXNG:
		return searchSearXNG(ctx, client, baseURL, apiKey, query, maxResults)
	default:
		return nil, fmt.Errorf("unsupported search provider %q", provider.Name)
	}
}

func searchTavily(ctx context.Context, client *http.Client, baseURL, apiKey, query string, maxResults int) ([]SearchItem, error) {
	bodyBytes, err := json.Marshal(map[string]any{
		"api_key":      apiKey,
		"query":        query,
		"max_results":  maxResults,
		"search_depth": "basic",
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/search", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	raw, err := doSearchRequest(client, req)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Results []struct {
			Title         string  `json:"title"`
			URL           string  `json:"url"`
			Content       string  `json:"content"`
			Score         float64 `json:"score"`
			PublishedDate string  `json:"published_date"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("tavily decode response: %w", err)
	}
	items := make([]SearchItem, 0, len(resp.Results))
	for _, r := range resp.Results {
		if len(items) >= maxResults {
			break
		}
		items = append(items, SearchItem{
			Title:         strings.TrimSpace(r.Title),
			URL:           strings.TrimSpace(r.URL),
			Snippet:       strings.TrimSpace(r.Content),
			PublishedDate: strings.TrimSpace(r.PublishedDate),
			Score:         r.Score,
			Engine:        ProviderTavily,
		})
	}
	return items, nil
}

func searchBrave(ctx context.Context, client *http.Client, baseURL, apiKey, query string, maxResults int) ([]SearchItem, error) {
	u, err := url.Parse(baseURL + "/res/v1/web/search")
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("q", query)
	q.Set("count", strconv.Itoa(maxResults))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("X-Subscription-Token", apiKey)
	}

	raw, err := doSearchRequest(client, req)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
				PageAge     string `json:"page_age"`
				Age         string `json:"age"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("brave decode response: %w", err)
	}
	items := make([]SearchItem, 0, len(resp.Web.Results))
	for _, r := range resp.Web.Results {
		if len(items) >= maxResults {
			break
		}
		pub := strings.TrimSpace(r.PageAge)
		if pub == "" {
			pub = strings.TrimSpace(r.Age)
		}
		items = append(items, SearchItem{
			Title:         strings.TrimSpace(r.Title),
			URL:           strings.TrimSpace(r.URL),
			Snippet:       strings.TrimSpace(r.Description),
			PublishedDate: pub,
			Engine:        ProviderBrave,
		})
	}
	return items, nil
}

func searchExa(ctx context.Context, client *http.Client, baseURL, apiKey, query string, maxResults int) ([]SearchItem, error) {
	bodyBytes, err := json.Marshal(map[string]any{
		"query":      query,
		"numResults": maxResults,
		"contents": map[string]any{
			"text": map[string]any{
				"maxCharacters": 500,
			},
		},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/search", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	}

	raw, err := doSearchRequest(client, req)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Results []struct {
			Title         string   `json:"title"`
			URL           string   `json:"url"`
			Text          string   `json:"text"`
			Summary       string   `json:"summary"`
			Highlights    []string `json:"highlights"`
			PublishedDate string   `json:"publishedDate"`
			Score         float64  `json:"score"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("exa decode response: %w", err)
	}
	items := make([]SearchItem, 0, len(resp.Results))
	for _, r := range resp.Results {
		if len(items) >= maxResults {
			break
		}
		snippet := strings.TrimSpace(r.Summary)
		if snippet == "" {
			snippet = strings.TrimSpace(r.Text)
		}
		if snippet == "" && len(r.Highlights) > 0 {
			snippet = strings.TrimSpace(strings.Join(r.Highlights, " ... "))
		}
		items = append(items, SearchItem{
			Title:         strings.TrimSpace(r.Title),
			URL:           strings.TrimSpace(r.URL),
			Snippet:       snippet,
			PublishedDate: strings.TrimSpace(r.PublishedDate),
			Score:         r.Score,
			Engine:        ProviderExa,
		})
	}
	return items, nil
}

func searchSearXNG(ctx context.Context, client *http.Client, baseURL, apiKey, query string, maxResults int) ([]SearchItem, error) {
	u, err := url.Parse(baseURL + "/search")
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("format", "json")
	q.Set("q", query)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	raw, err := doSearchRequest(client, req)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Results []struct {
			Title         string  `json:"title"`
			URL           string  `json:"url"`
			Content       string  `json:"content"`
			PublishedDate string  `json:"publishedDate"`
			Engine        string  `json:"engine"`
			Score         float64 `json:"score"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("searxng decode response: %w", err)
	}
	items := make([]SearchItem, 0, len(resp.Results))
	for _, r := range resp.Results {
		if len(items) >= maxResults {
			break
		}
		eng := strings.TrimSpace(r.Engine)
		if eng == "" {
			eng = ProviderSearXNG
		}
		items = append(items, SearchItem{
			Title:         strings.TrimSpace(r.Title),
			URL:           strings.TrimSpace(r.URL),
			Snippet:       strings.TrimSpace(r.Content),
			PublishedDate: strings.TrimSpace(r.PublishedDate),
			Score:         r.Score,
			Engine:        eng,
		})
	}
	return items, nil
}

func doSearchRequest(client *http.Client, req *http.Request) ([]byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSearchRespBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if len(raw) > maxSearchRespBytes {
		return nil, fmt.Errorf("response exceeds %d bytes", maxSearchRespBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 200 {
			msg = msg[:200] + "..."
		}
		return nil, &providerHTTPError{
			StatusCode: resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			Message:    msg,
		}
	}
	return raw, nil
}

func parseRetryAfter(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if ts, err := http.ParseTime(val); err == nil {
		if d := time.Until(ts); d > 0 {
			return d
		}
	}
	return 0
}

func maskAPIKey(key string) string {
	k := strings.TrimSpace(key)
	if len(k) <= 8 {
		return "••••"
	}
	return k[:4] + "••••" + k[len(k)-4:]
}
