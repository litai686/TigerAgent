package tools

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLooksLikeBingBlockedHTML(t *testing.T) {
	blocked := []string{
		`<html><body>We have detected unusual traffic from your network.</body></html>`,
		`<html><body>Please complete the CAPTCHA to continue</body></html>`,
		`<html><body>Verify you are human</body></html>`,
		`<html><script>location.href="https://www.bing.com/challenge"</script></html>`,
		`<html><body>请完成安全验证</body></html>`,
		`<html><body>正在进行人机验证</body></html>`,
	}
	for _, body := range blocked {
		require.True(t, looksLikeBingBlockedHTML(body), "body %q should look blocked", body)
	}

	clean := []string{
		`<html><body><ol id="b_results"><li class="b_algo">result</li></ol></body></html>`,
		`<html><body>No results found for your query.</body></html>`,
		``,
	}
	for _, body := range clean {
		require.False(t, looksLikeBingBlockedHTML(body), "body %q should not look blocked", body)
	}
}

func bingResultsPage() string {
	return `<html><body><ol id="b_results">
<li class="b_algo">
  <h2><a href="https://example.com/first"><div class="tptt">First &amp; Result</div></a></h2>
  <p>The first snippet about captcha libraries.</p>
</li>
<li class="b_algo">
  <h2><a href="https://example.com/second"><div class="tptt">Second Result</div></a></h2>
  <p>The second snippet.</p>
</li>
</ol></body></html>`
}

func bingChallengePage() string {
	return `<html><body><h1>Please verify you are human</h1><p>CAPTCHA required</p></body></html>`
}

func bingRSSFeedXML() string {
	return `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0"><channel><title>Bing: test</title>
<item><title>Alpha</title><link>https://example.com/a</link><description>Alpha snippet</description></item>
<item><title>Beta</title><link>https://example.com/b</link><description>Beta snippet</description></item>
</channel></rss>`
}

func writeHTML(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(body))
}

// stubBing points all search endpoints at a local server and returns a
// searcher with pacing disabled so tests stay fast. Tests using it must not
// run in parallel: the endpoint variables are package-level.
func stubBing(t *testing.T, html, rss http.HandlerFunc) *bingSearcher {
	t.Helper()

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeHTML(w, "<html><body>home</body></html>")
	})
	if html != nil {
		mux.HandleFunc("/search", html)
	}
	if rss != nil {
		mux.HandleFunc("/rss", rss)
	}

	oldSearch, oldHome, oldRSS := bingSearchBaseURL, bingHomeURL, bingRSSBaseURL
	bingSearchBaseURL = server.URL + "/search"
	bingHomeURL = server.URL + "/"
	bingRSSBaseURL = server.URL + "/rss"
	t.Cleanup(func() {
		bingSearchBaseURL, bingHomeURL, bingRSSBaseURL = oldSearch, oldHome, oldRSS
	})

	searcher := newBingSearcher(server.Client())
	searcher.pacer = &searchPacer{minGap: time.Millisecond}
	return searcher
}

func TestBingSearcherParsesHTMLResults(t *testing.T) {
	searcher := stubBing(t, func(w http.ResponseWriter, r *http.Request) {
		writeHTML(w, bingResultsPage())
	}, func(w http.ResponseWriter, r *http.Request) {
		t.Error("RSS fallback must not run when the HTML path succeeds")
	})

	results, err := searcher.search(context.Background(), "anything", 10)
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.Equal(t, "First & Result", results[0].Title)
	require.Equal(t, "https://example.com/first", results[0].Link)
	require.Equal(t, "The first snippet about captcha libraries.", results[0].Snippet)
	require.Equal(t, 1, results[0].Position)
}

func TestBingSearcherEmptyCleanPage(t *testing.T) {
	searcher := stubBing(t, func(w http.ResponseWriter, r *http.Request) {
		writeHTML(w, "<html><body>No results found for your query.</body></html>")
	}, func(w http.ResponseWriter, r *http.Request) {
		t.Error("RSS fallback must not run for a clean empty result page")
	})

	results, err := searcher.search(context.Background(), "nothing-matches", 10)
	require.NoError(t, err)
	require.Empty(t, results)
	require.False(t, searcher.inCooldown(), "a clean empty page must not start a cooldown")
}

func TestBingSearcherBlockedFallsBackToRSS(t *testing.T) {
	searcher := stubBing(t, func(w http.ResponseWriter, r *http.Request) {
		writeHTML(w, bingChallengePage())
	}, func(w http.ResponseWriter, r *http.Request) {
		writeHTML(w, bingRSSFeedXML())
	})

	results, err := searcher.search(context.Background(), "anything", 10)
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.Equal(t, "Alpha", results[0].Title)
	require.Equal(t, "https://example.com/a", results[0].Link)
	require.Equal(t, "Alpha snippet", results[0].Snippet)
	require.Equal(t, 1, results[0].Position)
	require.Equal(t, 2, results[1].Position)
	require.True(t, searcher.inCooldown(), "a challenge page must start the cooldown")
}

func TestBingSearcherFallsBackOnServerError(t *testing.T) {
	searcher := stubBing(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}, func(w http.ResponseWriter, r *http.Request) {
		writeHTML(w, bingRSSFeedXML())
	})

	results, err := searcher.search(context.Background(), "anything", 10)
	require.NoError(t, err)
	require.Len(t, results, 2)
}

func TestBingSearcherBothEndpointsBlocked(t *testing.T) {
	searcher := stubBing(t, func(w http.ResponseWriter, r *http.Request) {
		writeHTML(w, bingChallengePage())
	}, func(w http.ResponseWriter, r *http.Request) {
		writeHTML(w, bingChallengePage())
	})

	results, err := searcher.search(context.Background(), "anything", 10)
	require.ErrorIs(t, err, errBingBlocked)
	require.Empty(t, results)
}

func TestBingSearcherCooldownSkipsHTML(t *testing.T) {
	var htmlHits, rssHits atomic.Int32
	searcher := stubBing(t, func(w http.ResponseWriter, r *http.Request) {
		htmlHits.Add(1)
		writeHTML(w, bingChallengePage())
	}, func(w http.ResponseWriter, r *http.Request) {
		if rssHits.Add(1) == 1 {
			// The first RSS attempt is blocked too, pushing both
			// endpoints into the failure path.
			writeHTML(w, bingChallengePage())
			return
		}
		writeHTML(w, bingRSSFeedXML())
	})

	_, err := searcher.search(context.Background(), "first-query", 10)
	require.ErrorIs(t, err, errBingBlocked)
	require.EqualValues(t, 1, htmlHits.Load())

	// While cooling down, the HTML endpoint must be skipped entirely and the
	// RSS fallback serves the results.
	results, err := searcher.search(context.Background(), "second-query", 10)
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.EqualValues(t, 1, htmlHits.Load(), "HTML must be skipped during cooldown")
	require.EqualValues(t, 2, rssHits.Load())
}

func TestBingSearcherRateLimitedStartsCooldown(t *testing.T) {
	searcher := stubBing(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	}, func(w http.ResponseWriter, r *http.Request) {
		writeHTML(w, bingRSSFeedXML())
	})

	results, err := searcher.search(context.Background(), "anything", 10)
	require.NoError(t, err, "RSS fallback should still serve results")
	require.Len(t, results, 2)
	require.True(t, searcher.inCooldown(), "429 must start the cooldown")
}

func TestBingSearcherCachesResults(t *testing.T) {
	var htmlHits atomic.Int32
	searcher := stubBing(t, func(w http.ResponseWriter, r *http.Request) {
		htmlHits.Add(1)
		writeHTML(w, bingResultsPage())
	}, nil)

	first, err := searcher.search(context.Background(), "cache me", 10)
	require.NoError(t, err)
	second, err := searcher.search(context.Background(), "cache me", 10)
	require.NoError(t, err)
	require.Equal(t, first, second)
	require.EqualValues(t, 1, htmlHits.Load(), "a cached query must not hit the endpoint twice")
}

func TestSearchCacheExpiryAndEviction(t *testing.T) {
	cache := newSearchCache(time.Hour, 2)
	cache.put("a", []SearchResult{{Position: 1}})
	got, ok := cache.get("a")
	require.True(t, ok)
	require.Len(t, got, 1)

	// Expired entries are misses.
	expired := newSearchCache(-time.Second, 2)
	expired.put("b", []SearchResult{{Position: 2}})
	_, ok = expired.get("b")
	require.False(t, ok)

	// Oldest entries are evicted once the cap is exceeded.
	cache.put("b", []SearchResult{{Position: 2}})
	cache.put("c", []SearchResult{{Position: 3}})
	_, ok = cache.get("a")
	require.False(t, ok, "oldest entry should be evicted")
	_, ok = cache.get("c")
	require.True(t, ok)
}

func TestSearchPacerRespectsContext(t *testing.T) {
	pacer := &searchPacer{minGap: time.Hour, last: time.Now()}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, pacer.wait(ctx), context.DeadlineExceeded)
}

func TestIsBlockedStatus(t *testing.T) {
	require.True(t, isBlockedStatus(http.StatusAccepted))
	require.True(t, isBlockedStatus(http.StatusForbidden))
	require.True(t, isBlockedStatus(http.StatusTooManyRequests))
	require.False(t, isBlockedStatus(http.StatusOK))
	require.False(t, isBlockedStatus(http.StatusInternalServerError))
}

func TestRetryAfterSeconds(t *testing.T) {
	require.Equal(t, 3*time.Second, retryAfterSeconds(&http.Response{Header: http.Header{"Retry-After": []string{"3"}}}))
	require.Zero(t, retryAfterSeconds(&http.Response{Header: http.Header{"Retry-After": []string{"soon"}}}))

	// HTTP-date form: parsed relative to now.
	future := time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)
	got := retryAfterSeconds(&http.Response{Header: http.Header{"Retry-After": []string{future}}})
	require.Greater(t, got, time.Minute)
	require.LessOrEqual(t, got, 2*time.Minute)

	require.Zero(t, retryAfterSeconds(&http.Response{Header: http.Header{}}))
}

// TestBingSearcherApplyHeaders pins the browser identity to one profile and
// keeps Sec-Fetch-Site consistent with the Referer header.
func TestBingSearcherApplyHeaders(t *testing.T) {
	searcher := newBingSearcher(nil)
	searcher.profile = browserProfiles[0]

	searchReq, err := http.NewRequest(http.MethodGet, "https://cn.bing.com/search?q=x", nil)
	require.NoError(t, err)
	searcher.applyHeaders(searchReq, false)
	require.Equal(t, browserProfiles[0].userAgent, searchReq.Header.Get("User-Agent"))
	require.Equal(t, browserProfiles[0].acceptLanguage, searchReq.Header.Get("Accept-Language"))
	require.Equal(t, browserProfiles[0].secCHUA, searchReq.Header.Get("Sec-CH-UA"))
	require.Equal(t, browserProfiles[0].secCHPlatform, searchReq.Header.Get("Sec-CH-UA-Platform"))
	require.Equal(t, "same-origin", searchReq.Header.Get("Sec-Fetch-Site"))
	require.Equal(t, bingHomeURL, searchReq.Header.Get("Referer"))
	// Compression is negotiated by the transport, not pinned to identity.
	require.Empty(t, searchReq.Header.Get("Accept-Encoding"))

	homeReq, err := http.NewRequest(http.MethodGet, bingHomeURL, nil)
	require.NoError(t, err)
	searcher.applyHeaders(homeReq, true)
	require.Equal(t, "none", homeReq.Header.Get("Sec-Fetch-Site"))
	require.Empty(t, homeReq.Header.Get("Referer"))
}

// TestBingSearcherLive exercises the real Bing endpoints. It is opt-in
// because it depends on the network and on Bing's mood:
//
//	ADM_LIVE_SEARCH=1 go test ./internal/agent/tools/ -run TestBingSearcherLive -v
func TestBingSearcherLive(t *testing.T) {
	if os.Getenv("ADM_LIVE_SEARCH") != "1" {
		t.Skip("set ADM_LIVE_SEARCH=1 to run the live search test")
	}

	searcher := newBingSearcher(nil)
	results, err := searcher.search(context.Background(), "golang generics", 5)
	if errors.Is(err, errBingBlocked) {
		t.Skipf("Bing is rate-limiting this environment: %v", err)
	}
	require.NoError(t, err)
	require.NotEmpty(t, results)
	require.NotEmpty(t, results[0].Link)
}
