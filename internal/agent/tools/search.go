package tools

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
)

type SearchResult struct {
	Title    string
	Link     string
	Snippet  string
	Position int
}

var bingBlockedMarkers = []string{
	"captcha",
	"verify you are human",
	"unusual traffic",
	"bing.com/challenge",
	"安全验证",
	"人机验证",
}

func looksLikeBingBlockedHTML(body string) bool {
	lower := strings.ToLower(body)
	return slices.ContainsFunc(bingBlockedMarkers, func(marker string) bool {
		return strings.Contains(lower, marker)
	})
}

var (
	bingSearchBaseURL = "https://cn.bing.com/search"
	bingHomeURL       = "https://cn.bing.com/"
	bingRSSBaseURL    = "https://www.bing.com/search"
)

var errBingBlocked = errors.New("Bing returned a bot-verification page instead of results; try again later or rephrase the query")

const (
	searchCooldown = 15 * time.Minute

	searchCacheTTL = 10 * time.Minute
	searchCacheMax = 128

	searchMinGap    = 800 * time.Millisecond
	searchGapJitter = 1200 * time.Millisecond

	searchWindowLimit    = 10
	searchWindowDuration = time.Minute

	maxSearchBodySize = 5 << 20
)

type browserProfile struct {
	userAgent      string
	acceptLanguage string
	secCHUA        string
	secCHPlatform  string
}

var browserProfiles = []browserProfile{
	{
		userAgent:      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		acceptLanguage: "zh-CN,zh;q=0.9,en;q=0.8",
		secCHUA:        `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`,
		secCHPlatform:  `"Windows"`,
	},
	{
		userAgent:      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36",
		acceptLanguage: "zh-CN,zh;q=0.9,en-US;q=0.8,en;q=0.7",
		secCHUA:        `"Google Chrome";v="130", "Chromium";v="130", "Not_A Brand";v="24"`,
		secCHPlatform:  `"Windows"`,
	},
	{
		userAgent:      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		acceptLanguage: "zh-CN,zh;q=0.9,en;q=0.8",
		secCHUA:        `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`,
		secCHPlatform:  `"macOS"`,
	},
}

type searchCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	max     int
	entries map[string]searchCacheEntry
	order   []string
}

type searchCacheEntry struct {
	results   []SearchResult
	expiresAt time.Time
}

func newSearchCache(ttl time.Duration, maxEntries int) *searchCache {
	return &searchCache{
		ttl:     ttl,
		max:     maxEntries,
		entries: make(map[string]searchCacheEntry),
	}
}

func (c *searchCache) get(key string) ([]SearchResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(entry.expiresAt) {
		delete(c.entries, key)
		return nil, false
	}
	return entry.results, true
}

func (c *searchCache) put(key string, results []SearchResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists {
		c.order = append(c.order, key)
	}
	c.entries[key] = searchCacheEntry{
		results:   slices.Clone(results),
		expiresAt: time.Now().Add(c.ttl),
	}
	for len(c.entries) > c.max && len(c.order) > 0 {
		delete(c.entries, c.order[0])
		c.order = c.order[1:]
	}
}

type searchPacer struct {
	mu             sync.Mutex
	last           time.Time
	window         []time.Time
	minGap         time.Duration
	jitter         time.Duration
	limit          int
	windowDuration time.Duration
}

func (p *searchPacer) wait(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	if p.limit > 0 {
		cutoff := now.Add(-p.windowDuration)
		kept := p.window[:0]
		for _, t := range p.window {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		p.window = kept
		if len(p.window) >= p.limit {
			if err := sleepCtx(ctx, time.Until(p.window[0].Add(p.windowDuration))); err != nil {
				return err
			}
			p.window = p.window[1:]
			now = time.Now()
		}
	}

	gap := p.minGap
	if p.jitter > 0 {
		gap += rand.N(p.jitter)
	}
	if wait := p.last.Add(gap).Sub(now); wait > 0 {
		if err := sleepCtx(ctx, wait); err != nil {
			return err
		}
	}
	p.last = time.Now()
	p.window = append(p.window, p.last)
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type bingSearcher struct {
	client  *http.Client
	profile browserProfile
	pacer   *searchPacer
	cache   *searchCache

	mu            sync.Mutex
	warmedUp      bool
	cooldownUntil time.Time
}

func newBingSearcher(client *http.Client) *bingSearcher {
	base := client
	if base == nil {
		base = &http.Client{
			Timeout:   30 * time.Second,
			Transport: SharedHTTPTransport(),
		}
	}
	jar, _ := cookiejar.New(nil)
	sessionClient := *base
	sessionClient.Jar = jar

	return &bingSearcher{
		client:  &sessionClient,
		profile: browserProfiles[rand.IntN(len(browserProfiles))],
		pacer: &searchPacer{
			minGap:         searchMinGap,
			jitter:         searchGapJitter,
			limit:          searchWindowLimit,
			windowDuration: searchWindowDuration,
		},
		cache: newSearchCache(searchCacheTTL, searchCacheMax),
	}
}

var defaultBingSearcher = sync.OnceValue(func() *bingSearcher {
	return newBingSearcher(nil)
})

func (s *bingSearcher) search(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	if maxResults <= 0 {
		maxResults = 10
	}
	if maxResults > 20 {
		maxResults = 20
	}
	key := strings.ToLower(strings.TrimSpace(query)) + "|" + strconv.Itoa(maxResults)
	if results, ok := s.cache.get(key); ok {
		return results, nil
	}

	s.ensureWarm(ctx)

	var htmlErr error
	if s.inCooldown() {
		htmlErr = errBingBlocked
	} else if results, err := s.searchHTML(ctx, query, maxResults); err == nil {
		s.cache.put(key, results)
		return results, nil
	} else {
		htmlErr = err
	}

	results, rssErr := s.searchRSS(ctx, query, maxResults)
	if rssErr == nil {
		s.cache.put(key, results)
		return results, nil
	}
	return nil, fmt.Errorf("%w; RSS fallback failed: %v", htmlErr, rssErr)
}

func (s *bingSearcher) ensureWarm(ctx context.Context) {
	s.mu.Lock()
	if s.warmedUp {
		s.mu.Unlock()
		return
	}
	s.warmedUp = true
	s.mu.Unlock()

	if bingHomeURL == "" {
		return
	}
	if err := s.pacer.wait(ctx); err != nil {
		return
	}
	warmCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(warmCtx, http.MethodGet, bingHomeURL, nil)
	if err != nil {
		return
	}
	s.applyHeaders(req, true)
	resp, err := s.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
}

func (s *bingSearcher) inCooldown() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Now().Before(s.cooldownUntil)
}

func (s *bingSearcher) startCooldown(retryAfter time.Duration) {
	cooldown := searchCooldown
	if retryAfter > cooldown {
		cooldown = retryAfter
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cooldownUntil = time.Now().Add(cooldown)
}

func (s *bingSearcher) applyHeaders(req *http.Request, home bool) {
	p := s.profile
	req.Header.Set("User-Agent", p.userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8")
	req.Header.Set("Accept-Language", p.acceptLanguage)
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	site := "same-origin"
	if home {
		site = "none"
	}
	req.Header.Set("Sec-Fetch-Site", site)
	req.Header.Set("Sec-Fetch-User", "?1")
	req.Header.Set("Sec-CH-UA", p.secCHUA)
	req.Header.Set("Sec-CH-UA-Mobile", "?0")
	req.Header.Set("Sec-CH-UA-Platform", p.secCHPlatform)
	if !home && bingHomeURL != "" {
		req.Header.Set("Referer", bingHomeURL)
	}
}

func (s *bingSearcher) searchHTML(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	if err := s.pacer.wait(ctx); err != nil {
		return nil, err
	}

	searchURL := bingSearchBaseURL + "?q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	s.applyHeaders(req, false)

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to execute search: %w", err)
	}
	defer resp.Body.Close()

	if isBlockedStatus(resp.StatusCode) {
		s.startCooldown(retryAfterSeconds(resp))
		return nil, errBingBlocked
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("search failed with status code: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSearchBodySize))
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}
	results, err := parseBingSearchResults(string(body), maxResults)
	if err != nil {
		return nil, err
	}
	if len(results) == 0 && looksLikeBingBlockedHTML(string(body)) {
		s.startCooldown(0)
		return nil, errBingBlocked
	}
	return results, nil
}

func isBlockedStatus(status int) bool {
	switch status {
	case http.StatusAccepted, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	}
	return false
}

func retryAfterSeconds(resp *http.Response) time.Duration {
	value := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := time.Until(when); d > 0 {
			return d
		}
	}
	return 0
}

type bingRSSFeed struct {
	XMLName xml.Name `xml:"rss"`
	Channel struct {
		Items []struct {
			Title       string `xml:"title"`
			Link        string `xml:"link"`
			Description string `xml:"description"`
		} `xml:"item"`
	} `xml:"channel"`
}

func (s *bingSearcher) searchRSS(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	if bingRSSBaseURL == "" {
		return nil, errors.New("RSS endpoint not configured")
	}
	if err := s.pacer.wait(ctx); err != nil {
		return nil, err
	}

	searchURL := bingRSSBaseURL + "?q=" + url.QueryEscape(query) + "&format=rss"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create RSS request: %w", err)
	}
	s.applyHeaders(req, false)

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to execute RSS search: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("RSS search failed with status code: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSearchBodySize))
	if err != nil {
		return nil, fmt.Errorf("failed to read RSS response: %w", err)
	}
	var feed bingRSSFeed
	if err := xml.Unmarshal(body, &feed); err != nil {
		return nil, fmt.Errorf("failed to parse RSS response: %w", err)
	}

	items := feed.Channel.Items
	if len(items) > maxResults {
		items = items[:maxResults]
	}
	results := make([]SearchResult, 0, len(items))
	for i, item := range items {
		results = append(results, SearchResult{
			Title:    strings.TrimSpace(item.Title),
			Link:     strings.TrimSpace(item.Link),
			Snippet:  strings.TrimSpace(item.Description),
			Position: i + 1,
		})
	}
	return results, nil
}

func parseBingSearchResults(htmlContent string, maxResults int) ([]SearchResult, error) {
	doc, err := html.Parse(strings.NewReader(htmlContent))
	if err != nil {
		return nil, fmt.Errorf("failed to parse HTML: %w", err)
	}

	var results []SearchResult

	var findResults func(*html.Node)
	findResults = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "li" && hasClass(n, "b_algo") {
			res := &SearchResult{}

			var findLink func(*html.Node)
			findLink = func(nn *html.Node) {
				if res.Link != "" {
					return
				}
				if nn.Type == html.ElementNode && nn.Data == "a" {
					href := attrValue(nn, "href")
					if href != "" && !strings.HasPrefix(href, "#") {
						res.Link = cleanBingURL(href)
						if t := firstTextByClass(nn, "tptt"); t != "" {
							res.Title = t
						} else {
							res.Title = getTextContent(nn)
						}
					}
				}
				for c := nn.FirstChild; c != nil && res.Link == ""; c = c.NextSibling {
					findLink(c)
				}
			}

			var findSnippet func(*html.Node)
			findSnippet = func(nn *html.Node) {
				if res.Snippet != "" {
					return
				}
				if nn.Type == html.ElementNode && nn.Data == "p" {
					res.Snippet = getTextContent(nn)
				}
				for c := nn.FirstChild; c != nil && res.Snippet == ""; c = c.NextSibling {
					findSnippet(c)
				}
			}

			findLink(n)
			findSnippet(n)
			if res.Link != "" {
				res.Position = len(results) + 1
				results = append(results, *res)
			}
			if len(results) >= maxResults {
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if len(results) >= maxResults {
				return
			}
			findResults(c)
		}
	}

	findResults(doc)

	return results, nil
}

func hasClass(n *html.Node, class string) bool {
	for _, attr := range n.Attr {
		if attr.Key == "class" {
			if slices.Contains(strings.Fields(attr.Val), class) {
				return true
			}
		}
	}
	return false
}

func firstTextByClass(n *html.Node, class string) string {
	var found string
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if found != "" {
			return
		}
		if node.Type == html.ElementNode && hasClass(node, class) {
			found = getTextContent(node)
			return
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return found
}

func getTextContent(n *html.Node) string {
	var text strings.Builder
	var traverse func(*html.Node)
	traverse = func(node *html.Node) {
		if node.Type == html.TextNode {
			text.WriteString(node.Data)
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			traverse(c)
		}
	}
	traverse(n)
	return strings.TrimSpace(text.String())
}

func cleanBingURL(rawURL string) string {
	if strings.HasPrefix(rawURL, "/ck/") ||
		strings.Contains(rawURL, "bing.com/ck/") {
		if u, err := url.Parse(rawURL); err == nil {
			if enc := u.Query().Get("u"); strings.HasPrefix(enc, "a1") {
				if decoded, err := base64.RawURLEncoding.DecodeString(enc[2:]); err == nil {
					return string(decoded)
				}
			}
		}
	}
	return rawURL
}

func attrValue(n *html.Node, key string) string {
	for _, attr := range n.Attr {
		if attr.Key == key {
			return attr.Val
		}
	}
	return ""
}

func formatSearchResults(results []SearchResult) string {
	if len(results) == 0 {
		return "No results found. Try rephrasing your search."
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Found %d search results:\n\n", len(results))
	for _, result := range results {
		fmt.Fprintf(&sb, "%d. %s\n", result.Position, result.Title)
		fmt.Fprintf(&sb, "   URL: %s\n", result.Link)
		fmt.Fprintf(&sb, "   Summary: %s\n\n", result.Snippet)
	}
	return sb.String()
}
