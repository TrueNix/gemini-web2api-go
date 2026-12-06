package app

import (
	"crypto/sha1"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

var (
	clientCache   = map[string]tls_client.HttpClient{}
	clientCacheMu sync.RWMutex
)

// resolveProfile maps a config string to a tls-client ClientProfile.
// Defaults to Chrome_146 (matches Python v2's curl_cffi chrome146).
func resolveProfile(name string) profiles.ClientProfile {
	switch strings.ToLower(name) {
	case "chrome_120":
		return profiles.Chrome_120
	case "chrome_124":
		return profiles.Chrome_124
	case "chrome_131":
		return profiles.Chrome_131
	case "chrome_133":
		return profiles.Chrome_133
	case "chrome_144":
		return profiles.Chrome_144
	case "chrome_146", "chrome146":
		return profiles.Chrome_146
	case "firefox_120":
		return profiles.Firefox_120
	case "firefox_123":
		return profiles.Firefox_123
	case "firefox", "firefox_147", "firefox147", "firefox_157", "zen":
		return profiles.Firefox_147
	case "safari_16_0":
		return profiles.Safari_16_0
	case "safari_ios_17_0":
		return profiles.Safari_IOS_17_0
	default:
		return profiles.Chrome_146
	}
}

// getTLSClient returns a tls-client for direct connections only; its fingerprint follows
// effectiveImpersonate() (default Chrome 146, Firefox_147 when the firefox toggle is on).
// For proxied connections we use stdlib (see getStdlibClient) — tls-client's SOCKS5
// implementation is fragile compared to net/http.
func getTLSClient() tls_client.HttpClient {
	imp := effectiveImpersonate()
	// The cache key includes the timeout: the timeout is fixed when the client is built, so after
	// the panel changes request_timeout_sec a new client is needed for it to take effect (keying by imp alone would require a process restart).
	timeout := rtCfg().RequestTimeout
	pool, caV := caSnapshot()
	key := fmt.Sprintf("%s|%d|%d", imp, timeout, caV)
	clientCacheMu.RLock()
	if c, ok := clientCache[key]; ok {
		clientCacheMu.RUnlock()
		return c
	}
	clientCacheMu.RUnlock()

	clientCacheMu.Lock()
	defer clientCacheMu.Unlock()
	if c, ok := clientCache[key]; ok {
		return c
	}
	opts := []tls_client.HttpClientOption{
		tls_client.WithTimeoutSeconds(timeout),
		tls_client.WithClientProfile(resolveProfile(imp)),
		tls_client.WithNotFollowRedirects(),
	}
	// Custom CA trust (RootCAs) plus direct-path TLS secret capture (--tls-keylog): emit
	// master secrets so Wireshark can decrypt this leg while keeping the real Chrome_146
	// fingerprint (unlike a MITM proxy). The pool fields of TransportOptions are left
	// zero -> stdlib defaults; only RootCAs/KeyLogWriter are set (see keylog.go,
	// roundtripper reads just RootCAs+KeyLogWriter).
	if pool != nil || tlsKeyLog != nil {
		to := &tls_client.TransportOptions{RootCAs: pool}
		if tlsKeyLog != nil {
			to.KeyLogWriter = tlsKeyLog
		}
		opts = append(opts, tls_client.WithTransportOptions(to))
	}
	client, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), opts...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[client] tls-client init failed: %v\n", err)
		os.Exit(1)
	}
	// Cache the wrapped client: cache hits return the cached value, so storing the raw
	// client would bypass debugTLSClient after the first request (seen in a live run).
	wrapped := &debugTLSClient{HttpClient: client}
	clientCache[key] = wrapped
	return wrapped
}

// ─── Stdlib HTTP client for proxied requests ─────────────────────────────────
//
// For proxied requests use stdlib instead of tls-client, because:
// 1. stdlib's http.ProxyURL natively supports socks5:// / socks5h:// / http:// / https://,
//    and is known to work through the proxies we have on hand.
// 2. tls-client's built-in SOCKS implementation EOFs with some proxy ends (measured).
//
// The cost must be stated plainly: over a proxy Google sees **our own TLS fingerprint**, i.e. Go's
// standard library, not Chrome 146's. HTTP CONNECT only builds a tunnel; the TLS is handshaked
// end-to-end between us and the target. JA3 echo in practice: stdlib direct and via proxy are the
// same JA3 (03117a8e…), while switching to tls-client under the same proxy becomes a different one
// (2d25c563…) — both criteria show the proxy does not touch TLS.
//
// But this is not a reason to switch back to tls-client: in a side-by-side control, tls-client
// Chrome_146 got blocked at 111 requests, Go stdlib at 103, a difference of 8; whereas swapping the
// exit under the same config has a variance up to 36% (151 vs 111). The fingerprint difference is
// real but has no observable effect on the ban threshold.
//
// For non-proxied requests getTLSClient is still used (keeping the utls/chrome146 real-fingerprint advantage).

var (
	stdlibClientCache sync.Map // proxyURL|timeout seconds -> *http.Client
)

// getStdlibClient returns an http.Client routed through proxyURL.
// proxyURL must not be empty (caller checks).
func getStdlibClient(proxyURL string) *http.Client {
	// Same as getTLSClient: the timeout goes into the key, so a new client is used after the panel changes the timeout.
	timeout := rtCfg().RequestTimeout
	pool, _ := caSnapshot()
	key := stdlibCacheKey(proxyURL, timeout)
	if cached, ok := stdlibClientCache.Load(key); ok {
		return cached.(*http.Client)
	}
	t := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  false,
		// Do not insist on HTTP/2 over a proxy; some proxies do not support it.
		ForceAttemptHTTP2: false,
	}
	if u, err := url.Parse(proxyURL); err == nil {
		t.Proxy = http.ProxyURL(u)
	}
	// A custom CA (pool) and/or proxied-path TLS secret capture (--tls-keylog) require an
	// explicit TLS config. The CONNECT tunnel is end-to-end TLS between us and Google, so
	// the keylog records Go's stdlib ClientHello — the Go-JA3-under-a-Chrome-UA mismatch
	// that is the proxied leg's detection tell.
	//
	// ForceAttemptHTTP2 is required, not optional: net/http turns HTTP/2 OFF for any
	// Transport with a non-nil TLSClientConfig unless ForceAttemptHTTP2 is set
	// (Transport.protocols, issue 14275). That drops "h2" and the whole ALPN
	// extension from the ClientHello, so the keylog would change the very JA3/JA4 it
	// exists to measure. Without a TLS config, TLSClientConfig is nil and HTTP/2 is on
	// by default; forcing it here restores exactly that ClientHello (locked by
	// TestTLSKeyLogKeepsClientHello). Seen in a live capture before this fix: proxied
	// connections offered no ALPN at all.
	if pool != nil || tlsKeyLog != nil {
		t.TLSClientConfig = &tls.Config{RootCAs: pool}
		if tlsKeyLog != nil {
			t.TLSClientConfig.KeyLogWriter = tlsKeyLog
		}
		t.ForceAttemptHTTP2 = true
	}
	c := &http.Client{
		Timeout:   time.Duration(timeout) * time.Second,
		Transport: &debugTransport{base: t, proxyURL: proxyURL},
		// Same as tls-client: do not auto-follow redirects (a 302 is a diagnostic signal)
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	stdlibClientCache.Store(key, c)
	return c
}

// stdlibCacheKey includes the custom-CA version so loading/removing a CA
// forces a fresh transport. Exposed as a helper so tests inject their fake
// transport under the same key the client will look up.
func stdlibCacheKey(proxyURL string, timeout int) string {
	_, caV := caSnapshot()
	return fmt.Sprintf("%s|%d|%d", proxyURL, timeout, caV)
}

// resetClientCaches drops cached HTTP clients after the trust store changes,
// so the next request is built with the new CA pool. The CA version is also
// part of both cache keys, so even a racing request cannot reuse an old client.
func resetClientCaches() {
	clientCacheMu.Lock()
	for _, c := range clientCache {
		c.CloseIdleConnections()
	}
	clientCache = map[string]tls_client.HttpClient{}
	clientCacheMu.Unlock()

	stdlibClientCache.Range(func(k, v interface{}) bool {
		if c, ok := v.(*http.Client); ok {
			c.CloseIdleConnections()
		}
		stdlibClientCache.Delete(k)
		return true
	})
}

// loadCookie reads the cookie file (Netscape one-line format or JSON).
// loadCookie returns (cookie string, SAPISID). Only side-channel probing uses it — the real
// request path picks the account itself in streamGenerate, because it also has to switch accounts one by one and bind exits.
//
// The cookie has only one source, the cookie pool: pick an enabled account (least-recently-used
// first, auto-rotating to spread the single-IP cap). Empty pool = anonymous. The old "fall back to
// a single cookie when the pool is empty" path has been removed; its value was merged into the
// pool at startup by seedCookiesFromConfig.
//
// The third return value is the ID of that pool record, used after the request to call markCookieByStatus and write back health.
func loadCookie() (cookie, sapisid string) {
	if a, ok := pickCookieAccount(); ok {
		return a.Cookie, extractSAPISID(a.Cookie)
	}
	return "", ""
}

func makeSAPISIDHash(sapisid string) string {
	ts := time.Now().Unix()
	h := sha1.Sum([]byte(fmt.Sprintf("%d %s https://gemini.google.com", ts, sapisid)))
	return fmt.Sprintf("SAPISIDHASH %d_%s", ts, hex.EncodeToString(h[:]))
}

// ChromeUA is the real Chrome 146 UA and also a template: currentBrowserUA replaces 146 with chromeMajor().
const ChromeUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"

// FirefoxUA is the UA template used with the Firefox/Zen fingerprint. The version aligns with the
// underlying TLS profile (tls-client's Firefox_147), not reporting the higher 157 — a UA major version that mismatches the TLS handshake fingerprint would be more suspicious.
const FirefoxUA = "Mozilla/5.0 (X11; Linux x86_64; rv:147.0) Gecko/20100101 Firefox/147.0"

// isFirefoxProfile decides whether this call should use the Firefox fingerprint. Two sources, either suffices:
//  1. the firefox_fingerprint experimental toggle is on (explicit opt-in on the settings page, see config.go);
//  2. the impersonate string itself is set to firefox*/zen (the legacy usage, kept for backward compatibility).
//
// The TLS profile (getTLSClient→effectiveImpersonate) and the application-layer headers
// (applyBrowserHeaders) honor the same criterion, so the two layers never mismatch into "Firefox UA + Chrome handshake".
func isFirefoxProfile() bool {
	if rtCfg().FirefoxFingerprint {
		return true
	}
	p := strings.ToLower(rtCfg().Impersonate)
	return strings.HasPrefix(p, "firefox") || p == "zen"
}

// effectiveImpersonate is the fingerprint name actually passed to resolveProfile. With the Firefox
// experimental toggle on it forces firefox_147 (aligned with FirefoxUA's major version), otherwise it uses the user-configured impersonate (default chrome_146).
func effectiveImpersonate() string {
	if rtCfg().FirefoxFingerprint {
		return "firefox_147"
	}
	return rtCfg().Impersonate
}

// chromeMajor 是 TLS 指纹实际用的 Chrome 大版本，直接读 tls-client profile 的名字（"Chrome-133"）。
// 跟 resolveProfile 是同一个来源：impersonate 填了表里没有的名字（如 chrome_157）会落到 146，
// 这里也跟着报 146，UA / Sec-CH-UA 不会报一个握手里没有的版本。非 Chrome profile 返回 "146"。
func chromeMajor() string {
	s := resolveProfile(effectiveImpersonate()).GetClientHelloStr()
	if v, ok := strings.CutPrefix(s, "Chrome-"); ok && v != "" {
		return v
	}
	return "146"
}

func currentBrowserUA() string {
	if isFirefoxProfile() {
		return FirefoxUA
	}
	return strings.Replace(ChromeUA, "Chrome/146.", "Chrome/"+chromeMajor()+".", 1)
}

// applyChromeHeaders fills in the application-layer headers for a stdlib request (automatically adapting to Chrome or Firefox per the impersonate config).
func applyChromeHeaders(req *http.Request) {
	applyBrowserHeaders(req)
}

// chromeClientHints 是 Chrome 指纹下要带的三个 Sec-CH-UA 头；Firefox 不发这组。版本跟 chromeMajor。
// GREASE 那一项（"Not?A_Brand";v="24"）真 Chrome 每个版本不一样，这里没按版本细分。
func chromeClientHints() map[string]string {
	v := chromeMajor()
	return map[string]string{
		"Sec-CH-UA":          `"Chromium";v="` + v + `", "Google Chrome";v="` + v + `", "Not?A_Brand";v="24"`,
		"Sec-CH-UA-Mobile":   "?0",
		"Sec-CH-UA-Platform": `"Windows"`,
	}
}

// fetchSite 按目标主机算 Sec-Fetch-Site：所有请求都假定由 gemini.google.com 页面发起。
// 浏览器的规则是同源 same-origin、同一可注册域（google.com）same-site、其余 cross-site。
// 以前一律写 same-origin，发往 accounts / clients6（同站）和 lh3.googleusercontent.com、
// content-push.googleapis.com、用户给的外部图片（跨站）的请求都跟真浏览器对不上。
func fetchSite(host string) string {
	host = strings.ToLower(host)
	switch {
	case host == "gemini.google.com":
		return "same-origin"
	case host == "google.com" || strings.HasSuffix(host, ".google.com"):
		return "same-site"
	default:
		return "cross-site"
	}
}

// writeBrowserHeaders 是浏览器应用层 header 的唯一来源，stdlib 和 fhttp 两种请求都经它写入，
// 两条传输路径不会再各写一份、改一处漏一处。host 是请求的目标主机，用来算 Sec-Fetch-Site。
func writeBrowserHeaders(host string, set func(k, v string), del func(k string)) {
	set("User-Agent", currentBrowserUA())
	if isFirefoxProfile() {
		for k := range chromeClientHints() {
			del(k)
		}
	} else {
		for k, v := range chromeClientHints() {
			set(k, v)
		}
	}
	set("Sec-Fetch-Dest", "empty")
	set("Sec-Fetch-Mode", "cors")
	set("Sec-Fetch-Site", fetchSite(host))
}

// applyBrowserHeaders fills in the application-layer headers matching the impersonate config for a stdlib request.
func applyBrowserHeaders(req *http.Request) {
	writeBrowserHeaders(req.URL.Hostname(), req.Header.Set, req.Header.Del)
}

// applyBrowserFHeaders 给 fhttp (tls-client 直连) 请求填上对应 impersonate 配置的应用层 header。
func applyBrowserFHeaders(req *fhttp.Request) {
	writeBrowserHeaders(req.URL.Hostname(), req.Header.Set, req.Header.Del)
}
