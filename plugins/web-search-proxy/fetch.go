package main

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxFetchOutputBytes = 32 * 1024 // 32 KB readable text cap
	maxRawFetchBytes    = 2 << 20   // 2 MiB raw download cap
	maxFetchRedirects   = 5
	defaultFetchTimeout = 20 * time.Second
)

var (
	ErrSSRFBlocked    = errors.New("web_fetch: target blocked by SSRF guard")
	ErrInvalidFetchURL = errors.New("web_fetch: invalid target URL")
)

var blockedCIDRs = mustParsePrefixes(
	"0.0.0.0/8",          // RFC 1122 unspecified
	"10.0.0.0/8",         // RFC 1918 private
	"100.64.0.0/10",      // RFC 6598 CGNAT
	"127.0.0.0/8",        // Loopback
	"169.254.0.0/16",     // Link-local & AWS/GCP/Azure IMDS (169.254.169.254)
	"172.16.0.0/12",      // RFC 1918 private
	"192.0.0.0/24",       // IETF protocol assignments
	"192.0.2.0/24",       // TEST-NET-1
	"192.168.0.0/16",     // RFC 1918 private
	"198.18.0.0/15",      // Benchmarking
	"198.51.100.0/24",    // TEST-NET-2
	"203.0.113.0/24",     // TEST-NET-3
	"224.0.0.0/4",        // Multicast
	"240.0.0.0/4",        // Reserved & broadcast
	"::/128",             // IPv6 unspecified
	"::1/128",            // IPv6 loopback
	"fc00::/7",           // IPv6 ULA private
	"fe80::/10",          // IPv6 link-local
	"ff00::/8",           // IPv6 multicast
	"2001:db8::/32",      // IPv6 documentation
	"fd00:ec2::254/128",  // AWS IPv6 IMDS
)

func mustParsePrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

// FetchResult holds the extracted readable content from web_fetch.
type FetchResult struct {
	URL         string `json:"url"`
	FinalURL    string `json:"final_url"`
	Title       string `json:"title,omitempty"`
	ContentType string `json:"content_type"`
	StatusCode  int    `json:"status_code"`
	Text        string `json:"text"`
	Bytes       int    `json:"bytes"`
	Truncated   bool   `json:"truncated"`
}

// WebFetcher performs SSRF-protected HTTP fetches and HTML-to-readable-text extraction.
type WebFetcher struct {
	resolver           *net.Resolver
	dialer             *net.Dialer
	timeout            time.Duration
	allowPrivateForTest bool // strictly false in production; only set in unit tests exercising httptest HTML extraction
}

// NewWebFetcher creates a WebFetcher with strict SSRF IP/scheme/redirect enforcement.
func NewWebFetcher() *WebFetcher {
	return &WebFetcher{
		resolver: net.DefaultResolver,
		dialer:   &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second},
		timeout:  defaultFetchTimeout,
	}
}

// ValidateFetchURL validates scheme, hostname, and literal IP restrictions before any network call.
func ValidateFetchURL(rawURL string) (*url.URL, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, fmt.Errorf("%w: URL is empty", ErrInvalidFetchURL)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidFetchURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: scheme %q is not allowed (only http/https)", ErrSSRFBlocked, u.Scheme)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return nil, fmt.Errorf("%w: missing hostname", ErrInvalidFetchURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: embedded URL credentials are not allowed", ErrSSRFBlocked)
	}
	if isBlockedHostname(host) {
		return nil, fmt.Errorf("%w: host %q is forbidden", ErrSSRFBlocked, host)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if IsBlockedAddr(addr) {
			return nil, fmt.Errorf("%w: IP %s is in a blocked private/local range", ErrSSRFBlocked, addr)
		}
	}
	return u, nil
}

func isBlockedHostname(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" || h == "localhost" || h == "metadata.google.internal" || h == "metadata" {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".home.arpa"} {
		if strings.HasSuffix(h, suffix) {
			return true
		}
	}
	return false
}

// IsBlockedAddr returns true for loopback, private RFC1918/ULA, link-local, metadata, multicast, or reserved IPs.
func IsBlockedAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	unmapped := addr.Unmap()
	if !unmapped.IsGlobalUnicast() || unmapped.IsPrivate() || unmapped.IsLoopback() ||
		unmapped.IsLinkLocalUnicast() || unmapped.IsLinkLocalMulticast() ||
		unmapped.IsMulticast() || unmapped.IsUnspecified() {
		return true
	}
	for _, pfx := range blockedCIDRs {
		if pfx.Contains(unmapped) {
			return true
		}
	}
	return false
}

func (f *WebFetcher) safeDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid dial address %q", ErrSSRFBlocked, address)
	}
	if !f.allowPrivateForTest && isBlockedHostname(host) {
		return nil, fmt.Errorf("%w: host %q is forbidden", ErrSSRFBlocked, host)
	}

	var addrs []netip.Addr
	if literal, parseErr := netip.ParseAddr(host); parseErr == nil {
		addrs = []netip.Addr{literal}
	} else {
		resolver := f.resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		resolved, lookupErr := resolver.LookupNetIP(ctx, "ip", host)
		if lookupErr != nil || len(resolved) == 0 {
			return nil, fmt.Errorf("web_fetch: DNS lookup %q failed: %w", host, lookupErr)
		}
		addrs = resolved
	}

	var allowed []netip.Addr
	for _, a := range addrs {
		if !f.allowPrivateForTest && IsBlockedAddr(a) {
			return nil, fmt.Errorf("%w: resolved IP %s is in a blocked private/local range", ErrSSRFBlocked, a)
		}
		allowed = append(allowed, a)
	}

	dialer := f.dialer
	if dialer == nil {
		dialer = &net.Dialer{Timeout: 10 * time.Second}
	}
	var lastErr error
	for _, ip := range allowed {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

// Fetch retrieves rawURL with SSRF IP/redirect protection and returns readable text bounded to <= 32 KB.
func (f *WebFetcher) Fetch(ctx context.Context, rawURL string, maxBytes int) (*FetchResult, error) {
	if maxBytes <= 0 || maxBytes > MaxFetchOutputBytes {
		maxBytes = MaxFetchOutputBytes
	}

	var parsedURL *url.URL
	var err error
	if f.allowPrivateForTest {
		parsedURL, err = url.Parse(strings.TrimSpace(rawURL))
		if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Hostname() == "" {
			return nil, fmt.Errorf("%w: %v", ErrInvalidFetchURL, err)
		}
	} else {
		parsedURL, err = ValidateFetchURL(rawURL)
		if err != nil {
			return nil, err
		}
	}

	transport := &http.Transport{
		DialContext:           f.safeDialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		DisableKeepAlives:     true,
	}
	defer transport.CloseIdleConnections()

	timeout := f.timeout
	if timeout <= 0 {
		timeout = defaultFetchTimeout
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxFetchRedirects {
				return fmt.Errorf("web_fetch: too many redirects (max %d)", maxFetchRedirects)
			}
			if !f.allowPrivateForTest {
				if _, vErr := ValidateFetchURL(req.URL.String()); vErr != nil {
					return vErr
				}
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidFetchURL, err)
	}
	req.Header.Set("User-Agent", "myToken-WebFetch/1.0 (+https://mytoken.dev)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain,text/markdown,application/json;q=0.9,*/*;q=0.5")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRawFetchBytes+1))
	if err != nil {
		return nil, fmt.Errorf("web_fetch: read body: %w", err)
	}
	rawTruncated := len(body) > maxRawFetchBytes
	if rawTruncated {
		body = body[:maxRawFetchBytes]
	}

	ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
	ctLower := strings.ToLower(ct)

	var title, text string
	if strings.Contains(ctLower, "text/html") || strings.Contains(ctLower, "application/xhtml") || looksLikeHTML(body) {
		title, text = ExtractReadableHTML(string(body))
	} else {
		text = normalizePlainText(string(body))
	}

	bounded, outTruncated := truncateUTF8Bytes(text, maxBytes)
	finalURL := parsedURL.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	return &FetchResult{
		URL:         parsedURL.String(),
		FinalURL:    finalURL,
		Title:       title,
		ContentType: ct,
		StatusCode:  resp.StatusCode,
		Text:        bounded,
		Bytes:       len(bounded),
		Truncated:   rawTruncated || outTruncated,
	}, nil
}

func looksLikeHTML(b []byte) bool {
	sample := strings.ToLower(strings.TrimSpace(string(b[:min(len(b), 512)])))
	return strings.HasPrefix(sample, "<!doctype html") ||
		strings.HasPrefix(sample, "<html") ||
		strings.Contains(sample, "<head") ||
		strings.Contains(sample, "<body")
}

// ExtractReadableHTML cleanly strips <script>/<style>/<noscript>/<svg>/comments and HTML tags
// into readable normalized plain text using only Go stdlib.
func ExtractReadableHTML(src string) (title string, text string) {
	var (
		out      strings.Builder
		titleBuf strings.Builder
		inTitle  bool
		skipTag  string // non-empty while skipping script/style/noscript/svg/template
	)
	out.Grow(min(len(src), MaxFetchOutputBytes+256))

	n := len(src)
	i := 0
	for i < n {
		if skipTag != "" {
			closeIdx := findRawClosingTag(src, i, skipTag)
			if closeIdx < 0 {
				break
			}
			i = closeIdx
			skipTag = ""
			continue
		}

		if src[i] != '<' {
			nextLT := strings.IndexByte(src[i:], '<')
			var chunk string
			if nextLT < 0 {
				chunk = src[i:]
				i = n
			} else {
				chunk = src[i : i+nextLT]
				i += nextLT
			}
			if inTitle {
				titleBuf.WriteString(chunk)
			} else {
				out.WriteString(chunk)
			}
			continue
		}

		// HTML comment <!-- ... -->
		if strings.HasPrefix(src[i:], "<!--") {
			end := strings.Index(src[i+4:], "-->")
			if end < 0 {
				break
			}
			i = i + 4 + end + 3
			continue
		}

		// Locate end of tag respecting quoted attribute values.
		endIdx := findTagEnd(src, i)
		if endIdx < 0 {
			break
		}
		tagContent := strings.TrimSpace(src[i+1 : endIdx])
		i = endIdx + 1

		if tagContent == "" {
			continue
		}

		isClosing := strings.HasPrefix(tagContent, "/")
		nameSrc := tagContent
		if isClosing {
			nameSrc = strings.TrimSpace(tagContent[1:])
		}
		tagName := extractTagName(nameSrc)
		if tagName == "" {
			continue
		}

		switch tagName {
		case "script", "style", "noscript", "svg", "template":
			if !isClosing && !strings.HasSuffix(tagContent, "/") {
				skipTag = tagName
			}
			continue
		case "title":
			if !isClosing {
				inTitle = true
			} else {
				inTitle = false
			}
			continue
		}

		if isBlockTag(tagName) {
			out.WriteByte('\n')
		} else {
			out.WriteByte(' ')
		}
	}

	title = collapseSpaces(html.UnescapeString(titleBuf.String()))
	text = normalizePlainText(html.UnescapeString(out.String()))
	return title, text
}

// findRawClosingTag scans raw text elements (<script>, <style>, etc.) for </tagName...>
// without being confused by quotes or < operators inside JavaScript/CSS.
func findRawClosingTag(src string, start int, tagName string) int {
	n := len(src)
	tLen := len(tagName)
	for j := start; j+2+tLen <= n; j++ {
		if src[j] != '<' || src[j+1] != '/' {
			continue
		}
		if !strings.EqualFold(src[j+2:j+2+tLen], tagName) {
			continue
		}
		k := j + 2 + tLen
		for k < n && (src[k] == ' ' || src[k] == '\t' || src[k] == '\n' || src[k] == '\r') {
			k++
		}
		if k < n && src[k] == '>' {
			return k + 1
		}
	}
	return -1
}

func findTagEnd(src string, start int) int {
	var quote byte
	for j := start + 1; j < len(src); j++ {
		c := src[j]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '>' {
			return j
		}
	}
	return -1
}

func extractTagName(s string) string {
	end := 0
	for end < len(s) {
		c := s[end]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			end++
			continue
		}
		break
	}
	return strings.ToLower(s[:end])
}

func isBlockTag(tag string) bool {
	switch tag {
	case "p", "div", "br", "hr", "li", "ul", "ol", "tr", "td", "th", "table",
		"h1", "h2", "h3", "h4", "h5", "h6", "section", "article", "header",
		"footer", "main", "nav", "aside", "blockquote", "pre", "dt", "dd":
		return true
	default:
		return false
	}
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func normalizePlainText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	var out []string
	blankRun := 0
	for _, line := range lines {
		clean := collapseSpaces(line)
		if clean == "" {
			if len(out) > 0 && blankRun == 0 {
				out = append(out, "")
				blankRun++
			}
			continue
		}
		blankRun = 0
		out = append(out, clean)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

func truncateUTF8Bytes(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}
