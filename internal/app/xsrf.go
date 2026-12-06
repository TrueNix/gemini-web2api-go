package app

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

// When carrying a login cookie, Gemini requires batchexecute requests to include an extra form
// field at (the XSRF token); without it you get a 400 outright, with a response body like
// [["er",...,400,...,[{"48448350":["xsrf", ...]}]]]. Anonymous requests do not need it, so this
// trap stayed hidden — the moment a valid cookie is attached, every request fails at once.
//
// The token comes from "SNlM0e":"<token>:<millisecond timestamp>" in the /app page HTML, bound to
// the cookie session, so it is cached per cookie. In practice the same token is reusable; after it
// expires the server still returns the xsrf error, and the caller who gets that error must invalidate and fetch again.
var (
	xsrfMu    sync.Mutex
	xsrfCache = map[string]xsrfEntry{}
)

var errMissingXSRFToken = errors.New("no SNlM0e in page (cookie expired or not signed in)")

type xsrfEntry struct {
	token   string
	pushID  string // Push-ID header used for file upload
	pctx    string // X-Client-Pctx header used for file upload
	fetched time.Time
	// refreshing：后台提前刷新已经在跑，别再起第二个。
	refreshing bool
}

// The page token does not state a lifetime, so use a conservative value and periodically re-fetch.
//
// Once xsrfRefreshAhead has passed, requests that hit the cache still get the old token and return
// immediately, while a background re-fetch runs (#112): otherwise every 20 minutes one real request
// would have to wait synchronously on /app, adding 0.6-1.2s through a proxy.
// Triggered only by real requests, no periodic sweep -- an idle account shouldn't keep hitting /app.
const (
	xsrfTTL          = 20 * time.Minute
	xsrfRefreshAhead = 15 * time.Minute
)

// fetchAppTokensFn can be swapped out in tests.
var fetchAppTokensFn = fetchAppTokens

var snlm0eRe = regexp.MustCompile(`"SNlM0e":"([^"]{10,200})"`)

// The two page params needed for upload, fetched from the same page as the XSRF token to save one page request.
var pushIDRe = regexp.MustCompile(`"qKIAYe":"([^"]{4,400})"`)

var pctxRe = regexp.MustCompile(`"Ylro7b":"([^"]{4,400})"`)

// cookieKey uses a short digest of the cookie as the cache key, avoiding putting the whole credential into a map key.
func cookieKey(cookie string) string {
	sum := sha1.Sum([]byte(cookie))
	return hex.EncodeToString(sum[:8])
}

// xsrfKey is the cache key: cookie digest + account index. When one cookie string is signed into
// several accounts, the SNlM0e given by each account's (/u/N) page differs, and sending a request with the wrong account's token is a 400 outright.
func xsrfKey(cookie string, authuser int) string {
	return cookieKey(cookie) + "/" + strconv.Itoa(authuser)
}

// geminiBase is the gemini.google.com prefix for a given account index.
//
// With multiple accounts signed in, the browser has only one cookie, and which account is chosen
// depends on the request path: /u/N/ lands on the Nth account, a bare path lands on the default
// account (equivalent to /u/0/). In practice both StreamGenerate and batchexecute honor the path,
// and the X-Goog-AuthUser header is ignored (a bare path + header set to 1 still lands the session on the default account).
func geminiBase(authuser int) string {
	if authuser > 0 {
		return "https://gemini.google.com/u/" + strconv.Itoa(authuser)
	}
	return "https://gemini.google.com"
}

// invalidateXSRF drops a cookie's cached token, so the next fetch re-scrapes the page.
// All account indexes of the same cookie are invalidated together: once the cookie changes
// (rotation) or the token is rejected, no account's cache should be trusted anymore.
func invalidateXSRF(cookie string) {
	if cookie == "" {
		return
	}
	xsrfMu.Lock()
	for n := 0; n <= maxAuthUser; n++ {
		delete(xsrfCache, xsrfKey(cookie, n))
	}
	xsrfMu.Unlock()
}

// getXSRF fetches the XSRF token for this cookie (the authuser-th account); returns directly on a fresh cache hit.
// Returns an empty string when the cookie is empty (anonymous) — anonymous requests do not need this field.
func getXSRF(cookie string, authuser int, proxyURL string) (string, error) {
	if cookie == "" {
		return "", nil
	}
	key := xsrfKey(cookie, authuser)

	xsrfMu.Lock()
	if e, ok := xsrfCache[key]; ok && time.Since(e.fetched) < xsrfTTL {
		if time.Since(e.fetched) >= xsrfRefreshAhead && !e.refreshing {
			e.refreshing = true
			xsrfCache[key] = e
			go refreshXSRF(key, cookie, authuser, proxyURL)
		}
		xsrfMu.Unlock()
		return e.token, nil
	}
	xsrfMu.Unlock()

	e, err := fetchAppTokensFn(cookie, authuser, proxyURL)
	if err != nil {
		return "", err
	}
	xsrfMu.Lock()
	xsrfCache[key] = e
	xsrfMu.Unlock()
	return e.token, nil
}

// refreshXSRF is getXSRF's early background refresh. On failure it only clears the refreshing flag:
// the old token is still used within its TTL, and after expiry the next request re-fetches
// synchronously and reports the error as before.
func refreshXSRF(key, cookie string, authuser int, proxyURL string) {
	fresh, err := fetchAppTokensFn(cookie, authuser, proxyURL)
	xsrfMu.Lock()
	defer xsrfMu.Unlock()
	if err != nil {
		if cur, ok := xsrfCache[key]; ok {
			cur.refreshing = false
			xsrfCache[key] = cur
		}
		logf("[xsrf] background early refresh failed, old token stays in use until expiry: %v", err)
		return
	}
	xsrfCache[key] = fresh
}

// getUploadTokens fetches the Push-ID / X-Client-Pctx needed for upload; it does not require SNlM0e
// in the page. When the cache has a complete entry (with XSRF) it is used directly, saving a page fetch.
func getUploadTokens(cookie string, authuser int, proxyURL string) (pushID, pctx string, err error) {
	key := xsrfKey(cookie, authuser)

	xsrfMu.Lock()
	if e, ok := xsrfCache[key]; ok && e.pushID != "" && time.Since(e.fetched) < xsrfTTL {
		xsrfMu.Unlock()
		return e.pushID, e.pctx, nil
	}
	xsrfMu.Unlock()

	e, err := fetchPageTokens(cookie, authuser, proxyURL)
	if err != nil {
		return "", "", err
	}
	if e.pushID == "" {
		return "", "", fmt.Errorf("no Push-ID in page (cannot upload files)")
	}
	// 没有 SNlM0e 的条目不进缓存，否则 getXSRF 会拿到空 token 当成功。
	if e.token != "" {
		xsrfMu.Lock()
		xsrfCache[key] = e
		xsrfMu.Unlock()
	}
	return e.pushID, e.pctx, nil
}

// appPageHeaders are the headers for a "open the web page" request like GET /app: opening a page
// from the address bar is document / navigate, not an in-page XHR (empty / cors). Used both for
// token scraping and anonymous session fetch, layered over writeBrowserHeaders' XHR defaults.
func appPageHeaders() map[string]string {
	return map[string]string{
		"Accept":                    "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8",
		"Accept-Language":           "en-US,en;q=0.9",
		"Upgrade-Insecure-Requests": "1",
		"Sec-Fetch-Dest":            "document",
		"Sec-Fetch-Mode":            "navigate",
		"Sec-Fetch-Site":            "none",
	}
}

// fetchAppPage fetches the HTML of gemini.google.com/app.
// Uses the same exit as the main request: stdlib when a proxy is configured, tls-client when not,
// to avoid the token scraped from the page and the subsequent requests coming from two different IPs.
// Passing an empty cookie string fetches anonymously (the page still returns, just without the signed-in fields).
// authuser>0 fetches /u/N/app, so the page's token is the Nth account's.
func fetchAppPage(cookie string, authuser int, proxyURL string) ([]byte, error) {
	pageURL := geminiBase(authuser) + "/app"
	headers := appPageHeaders()
	if cookie != "" {
		headers["Cookie"] = cookie
	}

	var body []byte
	if proxyURL != "" {
		req, err := http.NewRequest("GET", pageURL, nil)
		if err != nil {
			return nil, err
		}
		applyChromeHeaders(req)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := getStdlibClient(proxyURL).Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, appPageError(resp.StatusCode, resp.Header.Get("Location"), cookie)
		}
		body, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
	} else {
		req, err := fhttp.NewRequest("GET", pageURL, nil)
		if err != nil {
			return nil, err
		}
		applyBrowserFHeaders(req)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := getTLSClient().Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, appPageError(resp.StatusCode, resp.Header.Get("Location"), cookie)
		}
		body, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
	}
	return body, nil
}

// fetchAppTokens fetches /app for the three tokens; a cookie but no SNlM0e = the cookie expired and was treated as anonymous, so error.
func fetchAppTokens(cookie string, authuser int, proxyURL string) (xsrfEntry, error) {
	e, err := fetchPageTokens(cookie, authuser, proxyURL)
	if err != nil {
		return xsrfEntry{}, err
	}
	if e.token == "" && cookie != "" {
		return xsrfEntry{}, errMissingXSRFToken
	}
	return e, nil
}

// fetchPageTokens 抓 /app 取 token，缺 SNlM0e 不报错（只取上传参数时用）。
func fetchPageTokens(cookie string, authuser int, proxyURL string) (xsrfEntry, error) {
	body, err := fetchAppPage(cookie, authuser, proxyURL)
	if err != nil {
		return xsrfEntry{}, err
	}
	e := xsrfEntry{fetched: time.Now()}
	if m := snlm0eRe.FindSubmatch(body); m != nil {
		e.token = string(m[1])
	}
	if p := pushIDRe.FindSubmatch(body); p != nil {
		e.pushID = string(p[1])
	}
	if p := pctxRe.FindSubmatch(body); p != nil {
		e.pctx = string(p[1])
	}
	return e, nil
}

// isXSRFError decides whether an upstream 400 is an XSRF token problem.
// Response body looks like: [["er",null,...,400,...,[{"48448350":["xsrf","<new token>",...]}]]]
func isXSRFError(raw string) bool {
	return strings.Contains(raw, `"xsrf"`)
}

// appPageStatusError is the error when fetching /app returns a non-200, carrying the redirect target.
//
// Neither client follows redirects, so a 302 by itself explains nothing: a jump to
// accounts.google.com means the signed-in state is gone, a jump to www.google.com/sorry/ means the
// exit was blocked by Google, unrelated to the cookie. Only host+path is kept: /sorry's query has
// a long continue/q parameter, useless in logs and the panel. The text still starts with
// "fetch /app: HTTP <code>", so places that check the substring "HTTP 302" are unaffected.
type appPageStatusError struct {
	Status      int
	Location    string // host+path, empty when there is no Location header
	MissingOSID bool   // redirected to the login page and the cookie had no OSID (see appPageError)
}

func newAppPageStatusError(status int, location string) *appPageStatusError {
	e := &appPageStatusError{Status: status}
	if location != "" {
		if u, err := url.Parse(location); err == nil {
			e.Location = u.Host + u.Path
		} else {
			e.Location = location
		}
	}
	return e
}

// appPageError wraps newAppPageStatusError and adds the MissingOSID judgement (which needs the
// cookie). Since ~2026-11-20 gemini.google.com requires the OSID cookie: without it /app 302s to
// accounts.google.com/ServiceLogin and every account fails at once, regardless of exit IP.
func appPageError(status int, location, cookie string) *appPageStatusError {
	e := newAppPageStatusError(status, location)
	e.MissingOSID = cookie != "" && strings.HasPrefix(e.Location, "accounts.google.com") &&
		!hasCookieName(cookie, "OSID")
	return e
}

func (e *appPageStatusError) Error() string {
	if e.MissingOSID {
		return fmt.Sprintf("fetch /app: HTTP %d -> %s (cookie missing OSID)", e.Status, e.Location)
	}
	if e.Location != "" {
		return fmt.Sprintf("fetch /app: HTTP %d -> %s", e.Status, e.Location)
	}
	return fmt.Sprintf("fetch /app: HTTP %d", e.Status)
}
