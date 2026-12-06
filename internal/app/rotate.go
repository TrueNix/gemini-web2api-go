package app

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

// Session keep-alive. The same POST /RotateCookies takes two payloads, each refreshing a different
// family of cookies:
//
//  1. Sentinel `[000,"-0000000000000000000"]`: unconditionally reissues `__Secure-1PSIDTS` /
//     `__Secure-3PSIDTS`. These are the signed-in state's truly short-lived tickets (~30 minutes);
//     without refreshing you get treated as anonymous. The payload must be this JSPB string
//     (leading zeros are valid, strict JSON is not); json.Marshal would turn it into `[0,"…"]`,
//     which the server rejects.
//
//  2. The browser-iframe path: first GET RotateCookiesPage for the session id, then POST
//     `[658,"<id>"]`. Only refreshes SIDCC / `__Secure-1PSIDCC` / `__Secure-3PSIDCC`, with the
//     interval given by the last parameter of the page's init(...) (600 seconds in practice).
//
// Previously only path 2 was done, so an account died in about half an hour (issue #6). Newer
// Chrome also has DBSC device binding (GET /RotateBoundCookies + signed JWT), which we cannot
// reproduce; the sentinel path works for Firefox exports and for sessions on unbound devices. If a
// Chrome-exported account keeps getting 401, re-log in with Firefox and re-export.

const (
	rotatePageURL = "https://accounts.google.com/RotateCookiesPage" +
		"?og_pid=658&rot=3&origin=https%3A%2F%2Fgemini.google.com&exp_id=0"
	rotatePostURL = "https://accounts.google.com/RotateCookies"
	// og_pid is the product id, fixed at 658 for Gemini; it is both the page query above and echoed back in the page.
	rotateProductID = 658
	// Fallback value when the server does not give an interval.
	defaultRotateInterval = 10 * time.Minute
	// Refresh once as soon as possible after startup: at import time the cookie may already be near
	// expiry, and just waiting 10 minutes would let it expire outright.
	firstRotateDelay = 15 * time.Second
	// Sentinel payload. The leading zeros are intentional, see the file header.
	rotate1PSIDTSBody = `[000,"-0000000000000000000"]`
	// Hitting it too often gives a 429. Gemini-API / notebooklm-py both use a 60-second floor.
	min1PSIDTSInterval = 60 * time.Second
)

// Refreshing 1PSIDTS carries only this pair. Carrying more gives a 401 in practice.
var rotate1PSIDTSCookies = []string{"__Secure-1PSID", "__Secure-1PSIDTS"}

var (
	psidtsMu     sync.Mutex
	psidtsLastAt = map[int64]time.Time{}
)

// In the page it looks like: init('4162200486104360679', 658.0, 0.0, 0.0, 600.0)
// The first parameter is this session's identifier, the last is the seconds until the next rotation.
var rotateInitRe = regexp.MustCompile(`init\('([^']{4,64})'\s*,\s*([0-9.]+)\s*,[^)]*?([0-9.]+)\s*\)`)

// rotateAccount does one keep-alive for an account: refresh 1PSIDTS first, then SIDCC.
// Returns the next interval suggested by the server and the names of the cookies actually refreshed this round.
func rotateAccount(a CookieAccount) (time.Duration, []string, error) {
	proxyURL := ""
	if a.ProxyID > 0 {
		proxyURL = proxyURLByID(a.ProxyID)
	}

	cookie := a.Cookie
	var names []string
	var psidtsErr, sidccErr error
	interval := defaultRotateInterval

	c2, n, err := tryRotate1PSIDTS(a.ID, cookie, proxyURL)
	if err != nil {
		psidtsErr = err
		logf("[rotate] account #%d failed to refresh 1PSIDTS: %v", a.ID, err)
	} else {
		cookie = c2
		names = append(names, n...)
	}

	if left := sidccBackoffLeft(a.ID); left > 0 {
		// Send no request. Recorded as an error, returned only when 1PSIDTS also failed to refresh, so the panel button does not show "keep-alive succeeded".
		sidccErr = fmt.Errorf("SIDCC keep-alive rate-limited, retry after %s", left.Round(time.Second))
	} else {
		c3, iv, n2, err := rotateSIDCC(cookie, proxyURL)
		var rl *rotateRateLimitedError
		switch {
		case errors.As(err, &rl):
			sidccErr = err
			noteSIDCCBackoff(a.ID, rl.RetryAfter)
			logf("[rotate] account #%d SIDCC keep-alive rate-limited (RotateCookies 429), no requests for %s",
				a.ID, rl.RetryAfter)
		case err != nil:
			sidccErr = err
			logf("[rotate] account #%d SIDCC keep-alive failed: %v", a.ID, err)
		default:
			cookie = c3
			names = append(names, n2...)
			if iv > 0 {
				interval = iv
			}
		}
	}

	names = uniqueKeepOrder(names)
	if cookie != a.Cookie {
		old := a.Cookie
		updateAccountCookie(a.ID, cookie)
		invalidateXSRF(old)
	}
	if len(names) > 0 {
		logf("[rotate] account #%d refreshed %s", a.ID, strings.Join(names, ", "))
	}
	// Only a failure if both paths failed. If 1PSIDTS refreshed but the iframe page had no init, it is still a successful renewal.
	if cookie == a.Cookie && len(names) == 0 {
		if psidtsErr != nil {
			return 0, nil, psidtsErr
		}
		if sidccErr != nil {
			return 0, nil, sidccErr
		}
	}
	return interval, names, nil
}

// tryRotate1PSIDTS reissues 1PSIDTS with the sentinel payload. Skips (not counted as a failure) if
// there is no __Secure-1PSID or less than 60 seconds since the last attempt.
func tryRotate1PSIDTS(id int64, cookie, proxyURL string) (string, []string, error) {
	if cookieValue(cookie, "__Secure-1PSID") == "" {
		return cookie, nil, nil
	}
	if ok, _ := allow1PSIDTSRotate(id); !ok {
		logf("[rotate] account #%d skipping 1PSIDTS refresh (less than %s since last, avoiding 429)", id, min1PSIDTSInterval)
		return cookie, nil, nil
	}
	c2, names, err := rotate1PSIDTS(cookie, proxyURL)
	note1PSIDTSAttempt(id, err)
	if err != nil {
		return cookie, nil, err
	}
	return c2, names, nil
}

func allow1PSIDTSRotate(id int64) (bool, time.Duration) {
	psidtsMu.Lock()
	defer psidtsMu.Unlock()
	last := psidtsLastAt[id]
	if last.IsZero() {
		return true, 0
	}
	elapsed := time.Since(last)
	if elapsed >= min1PSIDTSInterval {
		return true, 0
	}
	return false, min1PSIDTSInterval - elapsed
}

func note1PSIDTSAttempt(id int64, err error) {
	// Record the time on success, 401/403 and 429 to avoid hitting it again right away. Network errors are not recorded, allowing an immediate retry.
	if err != nil {
		msg := err.Error()
		if !strings.Contains(msg, "HTTP 401") &&
			!strings.Contains(msg, "HTTP 403") &&
			!strings.Contains(msg, "HTTP 429") {
			return
		}
	}
	psidtsMu.Lock()
	psidtsLastAt[id] = time.Now()
	psidtsMu.Unlock()
}

// rotate1PSIDTS POSTs the sentinel payload and merges the response's Set-Cookie back into the full cookie string.
func rotate1PSIDTS(cookie, proxyURL string) (string, []string, error) {
	subset := cookieSubset(cookie, rotate1PSIDTSCookies)
	headers := map[string]string{
		"Accept":         "*/*",
		"Content-Type":   "application/json",
		"Origin":         "https://accounts.google.com",
		"Cookie":         subset,
		"Cache-Control":  "no-cache",
		"Pragma":         "no-cache",
		"Sec-Fetch-Dest": "empty",
		"Sec-Fetch-Mode": "cors",
		"Sec-Fetch-Site": "same-origin",
	}
	status, setCookie, respBody, err := rotatePost(rotatePostURL, headers, []byte(rotate1PSIDTSBody), proxyURL)
	if err != nil {
		return cookie, nil, err
	}
	if status == 401 || status == 403 {
		return cookie, nil, fmt.Errorf("RotateCookies 1PSIDTS returned HTTP %d (Chrome-exported cookies may be subject to device-binding limits, suggest re-exporting with Firefox): %s",
			status, truncate(string(respBody), 120))
	}
	if status != 200 {
		return cookie, nil, fmt.Errorf("RotateCookies 1PSIDTS returned HTTP %d: %s", status, truncate(string(respBody), 120))
	}
	merged := mergeSetCookie(cookie, setCookie)
	return merged, setCookieNames(setCookie), nil
}

// rotateSIDCC takes the browser-iframe path: GET the rotate page for the session id, then POST [658, id].
func rotateSIDCC(cookie, proxyURL string) (string, time.Duration, []string, error) {
	id, interval, pageSet, err := fetchRotateParams(cookie, proxyURL)
	if err != nil {
		return cookie, 0, nil, err
	}
	cookie = mergeSetCookie(cookie, pageSet)

	body := fmt.Sprintf(`[%d,"%s"]`, rotateProductID, id)
	headers := rotatePostHeaders()
	headers["Cookie"] = cookie
	status, setCookie, respBody, err := rotatePost(rotatePostURL, headers, []byte(body), proxyURL)
	if err != nil {
		return cookie, 0, nil, err
	}
	if status == 429 {
		return cookie, 0, nil, &rotateRateLimitedError{RetryAfter: rotateRetryAfter(respBody)}
	}
	if status != 200 {
		return cookie, 0, nil, fmt.Errorf("RotateCookies returned HTTP %d: %s", status, truncate(string(respBody), 120))
	}
	cookie = mergeSetCookie(cookie, setCookie)
	names := setCookieNames(append(append([]string{}, pageSet...), setCookie...))
	return cookie, interval, names, nil
}

// rotateRateLimitedError is RotateCookies returning 429. In practice the response body is
// `)]}'\n\n[["identity.hfcr",600],["di",12]]`, with 600 taken as the seconds to wait (the same value as the page's rotation interval).
type rotateRateLimitedError struct{ RetryAfter time.Duration }

func (e *rotateRateLimitedError) Error() string {
	return fmt.Sprintf("RotateCookies returned HTTP 429 (retry after %s)", e.RetryAfter)
}

var rotateRetryAfterRe = regexp.MustCompile(`"identity\.hfcr"\s*,\s*([0-9]+)`)

// rotateRetryAfter reads the wait seconds from the 429 response body, falling back to the default rotation interval if absent or out of range.
func rotateRetryAfter(body []byte) time.Duration {
	if m := rotateRetryAfterRe.FindSubmatch(body); m != nil {
		if sec, err := strconv.Atoi(string(m[1])); err == nil && sec >= 60 && sec <= 3600 {
			return time.Duration(sec) * time.Second
		}
	}
	return defaultRotateInterval
}

var (
	sidccMu       sync.Mutex
	sidccResumeAt = map[int64]time.Time{}
)

func noteSIDCCBackoff(id int64, d time.Duration) {
	sidccMu.Lock()
	sidccResumeAt[id] = time.Now().Add(d)
	sidccMu.Unlock()
}

// sidccBackoffLeft returns how long is left to wait, or 0 if not in backoff.
func sidccBackoffLeft(id int64) time.Duration {
	sidccMu.Lock()
	defer sidccMu.Unlock()
	if left := time.Until(sidccResumeAt[id]); left > 0 {
		return left
	}
	return 0
}

func uniqueKeepOrder(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// setCookieNames extracts and dedupes the names from Set-Cookie headers, for logging only.
func setCookieNames(headers []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, h := range headers {
		name := h
		if i := strings.Index(name, "="); i > 0 {
			name = name[:i]
		}
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// fetchRotateParams fetches RotateCookiesPage and extracts the session identifier, the server-specified interval, and the Set-Cookie this request itself returned.
func fetchRotateParams(cookie, proxyURL string) (string, time.Duration, []string, error) {
	status, setCookie, body, err := rotateGet(rotatePageURL, cookie, proxyURL)
	if err != nil {
		return "", 0, nil, err
	}
	if status != 200 {
		return "", 0, nil, fmt.Errorf("fetching rotate page returned HTTP %d", status)
	}
	m := rotateInitRe.FindSubmatch(body)
	if m == nil {
		// Got the page but no init(...), most likely the cookie expired and it redirected to the login page.
		return "", 0, nil, fmt.Errorf("rotate page has no init(...) (cookie may have expired)")
	}
	id := string(m[1])
	interval := defaultRotateInterval
	if sec, e := strconv.ParseFloat(string(m[3]), 64); e == nil && sec >= 60 && sec <= 3600 {
		interval = time.Duration(sec) * time.Second
	}
	return id, interval, setCookie, nil
}

// The two header sets below are copied item by item from a packet capture (wireHeaders, not
// headers — the latter has no cookie). The capture also has sec-ch-ua-arch / -bitness /
// -form-factors / -full-version-list / -model / -platform-version / -wow64 and x-browser-* /
// x-client-data / x-chrome-id-consistency-request, but those are the browser identity Chrome
// attaches itself, and setting them would mismatch our TLS fingerprint, so we do not.

// rotateGet fetches the rotate page. In the browser it is an iframe navigation, so the sec-fetch
// set is completely different from an ordinary XHR (dest=iframe / mode=navigate / site=same-site);
// do not apply the defaults.
func rotateGet(url, cookie, proxyURL string) (int, []string, []byte, error) {
	return rotateDo("GET", url, map[string]string{
		"Cookie":                    cookie,
		"Accept":                    "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7",
		"Referer":                   "https://gemini.google.com/",
		"Sec-Fetch-Dest":            "iframe",
		"Sec-Fetch-Mode":            "navigate",
		"Sec-Fetch-Site":            "same-site",
		"Sec-Fetch-User":            "?1",
		"Upgrade-Insecure-Requests": "1",
		"Priority":                  "u=0, i",
	}, nil, proxyURL)
}

// rotatePostHeaders is the full header set for the POST /RotateCookies request; the caller only adds Cookie.
func rotatePostHeaders() map[string]string {
	return map[string]string{
		"Accept":         "*/*",
		"Content-Type":   "application/json",
		"Origin":         "https://accounts.google.com",
		"Referer":        rotatePageURL,
		"Cache-Control":  "no-cache",
		"Pragma":         "no-cache",
		"Priority":       "u=1, i",
		"Sec-Fetch-Dest": "empty",
		"Sec-Fetch-Mode": "same-origin",
		"Sec-Fetch-Site": "same-origin",
	}
}

func rotatePost(url string, headers map[string]string, body []byte, proxyURL string) (
	int, []string, []byte, error) {
	return rotateDo("POST", url, headers, body, proxyURL)
}

// rotateDo uses the same exit as real requests: sending keep-alive from a different IP would tell upstream this session is active in two places.
//
// Both transport paths share one header set. Previously only the proxy path called
// applyChromeHeaders, while the direct path did not even send a User-Agent — so the same account
// would appear upstream as two different clients depending on whether a proxy was used.
func rotateDo(method, url string, headers map[string]string, body []byte, proxyURL string) (
	int, []string, []byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	merged := map[string]string{
		"User-Agent":      currentBrowserUA(),
		"Accept-Language": "en-US,en;q=0.9",
	}
	if !isFirefoxProfile() {
		for k, v := range chromeClientHints() {
			merged[k] = v
		}
	}
	for k, v := range headers {
		merged[k] = v
	}
	if proxyURL != "" {
		req, err := http.NewRequest(method, url, rdr)
		if err != nil {
			return 0, nil, nil, err
		}
		for k, v := range merged {
			req.Header.Set(k, v)
		}
		resp, err := getStdlibClient(proxyURL).Do(req)
		if err != nil {
			return 0, nil, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Values("Set-Cookie"), b, err
	}
	req, err := fhttp.NewRequest(method, url, rdr)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range merged {
		req.Header.Set(k, v)
	}
	resp, err := getTLSClient().Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Values("Set-Cookie"), b, err
}

// rotateAllAccounts does one keep-alive for every enabled account in the pool and returns how long to wait before the next round.
//
// 保活失败本身**不计入健康度**：保活打的是 accounts.google.com，跟对话能不能用
// 是两码事。Chrome 导出的号保活一直 401，cookie 却还能用两小时左右，直接按 401
// 计数会把它们提前停掉。
//
// 但 401/403 说明凭据可能已经没了，这时打一次 /app 确认（checkAccountCookie，
// 跟面板「检测」同一个判据）：没有 SNlM0e 才记失败，连续 3 次自动停用；页面正常
// 就清零。之前保活 401 一概不管，死号一直显示健康、继续被挑中（#106）。
func rotateAllAccounts() time.Duration {
	next := defaultRotateInterval
	for _, a := range accountList() {
		if a.Status != "enabled" {
			continue
		}
		iv, _, err := rotateAccount(a)
		if err != nil {
			logf("[rotate] 账号 #%d 保活失败: %v", a.ID, err)
			if rotateErrIsAuth(err) {
				if c := checkAccountCookie(a); !c.OK {
					logf("[rotate] 账号 #%d 保活被拒后检测登录态：%s", a.ID, c.Detail)
				}
			}
			continue
		}
		if iv > 0 {
			next = iv
		}
	}
	return next
}

// rotateErrIsAuth 判断保活失败是不是凭据被拒（401/403），而不是网络错误或限流。
func rotateErrIsAuth(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "HTTP 401") || strings.Contains(msg, "HTTP 403")
}
