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

// SearchResult represents a single search result from Bing.
type SearchResult struct {
	Title    string
	Link     string
	Snippet  string
	Position int
}

// bingBlockedMarkers are substrings of Bing's bot-check/rate-limit pages.
var bingBlockedMarkers = []string{
	"captcha",
	"verify you are human",
	"unusual traffic",
	"bing.com/challenge",
	"安全验证",
	"人机验证",
}

// looksLikeBingBlockedHTML reports whether body looks like a bot-check page
// rather than a real result page.
func looksLikeBingBlockedHTML(body string) bool {
	lower := strings.ToLower(body)
	return slices.ContainsFunc(bingBlockedMarkers, func(marker string) bool {
		return strings.Contains(lower, marker)
	})
}

// Search endpoints are variables so tests can point the searcher at a local
// server. The HTML endpoint is what the tool scrapes normally. The RSS
// fallback deliberately targets www.bing.com: cn.bing.com's RSS endpoint
// ignores the query parameter and returns unrelated entries.
var (
	bingSearchBaseURL = "https://cn.bing.com/search"
	bingHomeURL       = "https://cn.bing.com/"
	bingRSSBaseURL    = "https://www.bing.com/search"
)

// errBingBlocked reports that Bing served a bot-check page instead of
// results. Treating this as a distinct failure keeps the caller from
// misreading a rate-limited request as "no matches".
var errBingBlocked = errors.New("Bing returned a bot-verification page instead of results; try again later or rephrase the query")

const (
	// searchCooldown is how long the HTML endpoint is skipped after a bot
	// check or rate-limit response. Repeatedly retrying after a challenge
	// deepens the IP-level block, so back off instead.
	searchCooldown = 15 * time.Minute

	// searchCacheTTL bounds how long a query's results are reused. Caching
	// cuts the number of requests — the main trigger for rate limiting.
	searchCacheTTL = 10 * time.Minute
	searchCacheMax = 128

	// searchMinGap/searchGapJitter space out requests to look like human
	// browsing rather than a burst.
	searchMinGap    = 800 * time.Millisecond
	searchGapJitter = 1200 * time.Millisecond

	// searchWindowLimit bounds requests per searchWindowDuration.
	searchWindowLimit    = 10
	searchWindowDuration = time.Minute

	// maxSearchBodySize caps how much of a response is read into memory.
	maxSearchBodySize = 5 << 20
)

// browserProfile is a consistent set of browser identity headers. The same
// profile is reused for every request of a session: a user agent that
// changes between requests is a strong bot signal.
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

// searchCache stores recent results per query so repeated searches (and
// agent retries) do not hammer the endpoint.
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

// searchPacer serializes search requests and enforces a minimum gap plus a
// sliding-window cap, so bursts from parallel sub-agents cannot trip Bing's
// rate limiter.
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

// bingSearcher holds the session state for web searches: a cookie-jar
// backed client, a fixed browser identity, request pacing, a cooldown
// window after bot checks, and a short-lived result cache.
type bingSearcher struct {
	client  *http.Client
	profile browserProfile
	pacer   *searchPacer
	cache   *searchCache

	mu            sync.Mutex
	warmedUp      bool
	cooldownUntil time.Time
}

// newBingSearcher builds an isolated searcher. A nil client means the shared
// transport with default settings.
func newBingSearcher(client *http.Client) *bingSearcher {
	base := client
	if base == nil {
		base = &http.Client{
			Timeout:   30 * time.Second,
			Transport: SharedHTTPTransport(),
		}
	}
	// Session cookies (MUID, SRCHHPGUSR, ...) are issued on the home page.
	// Carrying them on search requests makes the traffic look like one
	// browsing session instead of a stream of anonymous hits.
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

// defaultBingSearcher is the process-wide session used by the web_search
// tool: cookies, cooldown, and cache survive tool rebuilds between runs.
var defaultBingSearcher = sync.OnceValue(func() *bingSearcher {
	return newBingSearcher(nil)
})

// search returns results for query, preferring the HTML endpoint and falling
// back to Bing's RSS endpoint when the HTML path is blocked or fails. While
// the HTML endpoint is cooling down after a bot check, only the RSS path is
// attempted.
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

	// Warm-up is best effort: a failure just means no session cookies yet.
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

// ensureWarm fetches the search home page once per session so the cookie jar
// has session cookies before the first real query. The request is paced like
// any other so the session starts with a human-like home → search sequence.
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

// startCooldown skips the HTML endpoint for a while after a bot check. An
// explicit Retry-After hint extends the window when it is longer.
func (s *bingSearcher) startCooldown(retryAfter time.Duration) {
	cooldown := searchCooldown
	if retryAfter > cooldown {
		cooldown = retryAfter
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cooldownUntil = time.Now().Add(cooldown)
}

// applyHeaders sets a consistent browser identity. Accept-Encoding is left
// unset on purpose: Go's transport then negotiates gzip itself and
// transparently decompresses the response, which keeps the wire format close
// to a browser without pulling in a Brotli decoder.
func (s *bingSearcher) applyHeaders(req *http.Request, home bool) {
	p := s.profile
	req.Header.Set("User-Agent", p.userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8")
	req.Header.Set("Accept-Language", p.acceptLanguage)
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	// Sec-Fetch-Site must agree with Referer: a home-page request is a
	// direct navigation ("none", no referrer), while going from the home
	// page to the results page is same-origin navigation ("same-origin",
	// referrer set). A mismatch would be a detectable fingerprint.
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
	// A bot-check page parses to zero results; surface it as a distinct
	// error so the model knows to retry later instead of rephrasing.
	if len(results) == 0 && looksLikeBingBlockedHTML(string(body)) {
		s.startCooldown(0)
		return nil, errBingBlocked
	}
	return results, nil
}

// isBlockedStatus reports whether an HTTP status indicates a bot check or
// rate limit.
func isBlockedStatus(status int) bool {
	switch status {
	case http.StatusAccepted, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	}
	return false
}

// retryAfterSeconds parses a Retry-After header carrying either a delay in
// seconds or an HTTP date.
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

// bingRSSFeed is the subset of Bing's RSS output the searcher needs.
// XMLName pins the expected root element so an HTML bot-check page (which
// can be well-formed XML) fails to unmarshal instead of yielding an empty
// feed.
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

// searchRSS queries Bing's RSS output, which returns structured results and
// is served from a different endpoint than the HTML page caught by bot
// checks. Note the feed is licensed by Microsoft for personal,
// non-commercial RSS aggregation use.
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

			// Title + link: first <a> (class "tilk" in Bing's
			// markup). Bing nests the title text in a <div
			// class="tptt"> and the destination URL in a <cite>,
			// so we read the tptt text rather than all text under
			// the anchor (which would concatenate the URL).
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

			// Snippet: first <p> within the result item.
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

// firstTextByClass returns the concatenated text of the first descendant
// element node carrying the given class, or "" if none is found.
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
	// Bing may wrap result links in a /ck/a redirect carrying the real
	// destination in the base64url-encoded "u=a1..." query parameter.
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

// attrValue returns the value of the named attribute on a node, or "".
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
