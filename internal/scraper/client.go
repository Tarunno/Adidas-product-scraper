package scraper

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ErrCookieExpired means the WAF rejected the cookie set (403 after one
// retry, or a 200 JS-challenge page from a stale _abck). The runner stops
// and waits for the user to paste a fresh cookie.
var ErrCookieExpired = errors.New("cookies expired or rejected by WAF")

const (
	chromeUA     = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36"
	maxBodyBytes = 8 << 20
)

// Client is a rate-limited HTTP client that presents Chrome headers and a
// full browser cookie jar. Every request uses a fresh http.Client (new jar,
// new connection): Akamai rotates _abck/bm_sz via Set-Cookie and the
// rotated values are rejected on the following request.
type Client struct {
	cookie  string
	mu      sync.Mutex
	lastReq time.Time
	minGap  time.Duration
	jitter  time.Duration
}

// NewClient builds a client holding the pasted cookie header.
func NewClient(cookie string) *Client {
	return &Client{
		cookie: strings.TrimSpace(cookie),
		minGap: 800 * time.Millisecond,
		jitter: 400 * time.Millisecond,
	}
}

func preloadJar(jar *cookiejar.Jar, cookieStr string) {
	u, err := url.Parse("https://www.adidas.jp/")
	if err != nil {
		return
	}
	var cookies []*http.Cookie
	for _, part := range strings.Split(cookieStr, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		eq := strings.Index(part, "=")
		if eq <= 0 {
			continue
		}
		value := strings.TrimSpace(part[eq+1:])
		// Some cookies (e.g. RT) are quoted; net/http would strip the
		// quotes with a warning, so do it here instead.
		value = strings.Trim(value, `"`)
		cookies = append(cookies, &http.Cookie{
			Name:  strings.TrimSpace(part[:eq]),
			Value: value,
			Path:  "/",
		})
	}
	jar.SetCookies(u, cookies)
}

// throttle spaces requests ~0.8-1.2s apart (spec: 1-2 req/s).
func (c *Client) throttle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if !c.lastReq.IsZero() {
		gap := c.minGap + time.Duration(rand.Int63n(int64(c.jitter)))
		if wait := c.lastReq.Add(gap).Sub(now); wait > 0 {
			time.Sleep(wait)
		}
	}
	c.lastReq = time.Now()
}

// Get fetches a URL. A WAF rejection (403 or JS-challenge page) is retried
// once after a short pause; failing that, ErrCookieExpired is returned.
func (c *Client) Get(rawURL string) ([]byte, error) {
	body, err := c.get(rawURL)
	if err == nil || !errors.Is(err, ErrCookieExpired) {
		return body, err
	}
	time.Sleep(3 * time.Second)
	body, err2 := c.get(rawURL)
	if err2 != nil {
		return nil, err2
	}
	return body, nil
}

// newHTTPClient returns a fresh http.Client with a jar preloaded with the
// pasted cookie set, so Akamai-rotated _abck/bm_sz values from Set-Cookie
// never leak into the next request.
func (c *Client) newHTTPClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	preloadJar(jar, c.cookie)
	return &http.Client{Timeout: 45 * time.Second, Jar: jar}
}

func (c *Client) get(rawURL string) ([]byte, error) {
	c.throttle()

	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	setChromeHeaders(req)
	resp, err := c.newHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rawURL, err)
	}

	switch {
	case resp.StatusCode == 403:
		return nil, fmt.Errorf("%w: %s returned 403", ErrCookieExpired, rawURL)
	case resp.StatusCode != 200:
		return nil, fmt.Errorf("GET %s: unexpected status %d", rawURL, resp.StatusCode)
	case isChallengePage(body):
		return nil, fmt.Errorf("%w: %s served a %d-byte JS challenge page", ErrCookieExpired, rawURL, len(body))
	}
	return body, nil
}

// isChallengePage detects the stale-_abck case: HTTP 200 but a small
// Akamai challenge page instead of the real ~400KB page.
func isChallengePage(b []byte) bool {
	return len(b) < 30000 && bytes.Contains(b, []byte("sec-if-cpt-container"))
}

func setChromeHeaders(req *http.Request) {
	req.Header.Set("User-Agent", chromeUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Sec-Ch-Ua", `"Chromium";v="158", "Not.A/Brand";v="24", "Google Chrome";v="158"`)
	req.Header.Set("Sec-Ch-Ua-Mobile", "?0")
	req.Header.Set("Sec-Ch-Ua-Platform", `"Linux"`)
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("Sec-Fetch-User", "?1")
	req.Header.Set("Upgrade-Insecure-Requests", "1")
}