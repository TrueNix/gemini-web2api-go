package app

import (
	"net/http"
	"strings"
	"testing"

	fhttp "github.com/bogdanfinn/fhttp"
)

func TestBrowserHeadersProfileSwitch(t *testing.T) {
	old := rtCfg()
	defer func() {
		rtMu.Lock()
		rtVal = old
		rtMu.Unlock()
	}()

	// 1. Test Chrome impersonation
	rtMu.Lock()
	rtVal.Impersonate = "chrome_146"
	rtMu.Unlock()

	req, _ := http.NewRequest("GET", "https://gemini.google.com/app", nil)
	applyChromeHeaders(req)

	if req.Header.Get("User-Agent") != ChromeUA {
		t.Errorf("expected ChromeUA for chrome_146, got %s", req.Header.Get("User-Agent"))
	}
	if req.Header.Get("Sec-CH-UA") == "" {
		t.Errorf("expected Sec-CH-UA to be set for chrome_146")
	}

	reqF, _ := fhttp.NewRequest("GET", "https://gemini.google.com/app", nil)
	applyBrowserFHeaders(reqF)
	if reqF.Header.Get("User-Agent") != ChromeUA {
		t.Errorf("expected ChromeUA on fhttp for chrome_146, got %s", reqF.Header.Get("User-Agent"))
	}

	// 2. Test Firefox impersonation
	rtMu.Lock()
	rtVal.Impersonate = "firefox_147"
	rtMu.Unlock()

	reqFf, _ := http.NewRequest("GET", "https://gemini.google.com/app", nil)
	// Even if dummy Sec-CH-UA was previously set, it should be wiped
	reqFf.Header.Set("Sec-CH-UA", "dummy")
	reqFf.Header.Set("Sec-CH-UA-Mobile", "?0")
	reqFf.Header.Set("Sec-CH-UA-Platform", "Windows")
	applyChromeHeaders(reqFf)

	if reqFf.Header.Get("User-Agent") != FirefoxUA {
		t.Errorf("expected FirefoxUA for firefox_147, got %s", reqFf.Header.Get("User-Agent"))
	}
	if reqFf.Header.Get("Sec-CH-UA") != "" {
		t.Errorf("expected Sec-CH-UA to be empty for firefox, got %s", reqFf.Header.Get("Sec-CH-UA"))
	}
	if reqFf.Header.Get("Sec-CH-UA-Mobile") != "" {
		t.Errorf("expected Sec-CH-UA-Mobile to be empty for firefox")
	}
	if reqFf.Header.Get("Sec-CH-UA-Platform") != "" {
		t.Errorf("expected Sec-CH-UA-Platform to be empty for firefox")
	}

	// 3. Test Zen profile mapping
	rtMu.Lock()
	rtVal.Impersonate = "zen"
	rtMu.Unlock()
	if !isFirefoxProfile() {
		t.Errorf("expected isFirefoxProfile() to be true for 'zen'")
	}
	if currentBrowserUA() != FirefoxUA {
		t.Errorf("expected FirefoxUA for 'zen'")
	}
}

// TestFirefoxFingerprintToggle locks the invariant of the experimental toggle: the toggle is a
// second source independent of the impersonate string; when on it forces Firefox (both the TLS
// profile and header layers together), when off it reverts to impersonate.
func TestFirefoxFingerprintToggle(t *testing.T) {
	old := rtCfg()
	defer func() {
		rtMu.Lock()
		rtVal = old
		rtMu.Unlock()
	}()

	// toggle off + impersonate=chrome_146: Chrome throughout.
	rtMu.Lock()
	rtVal.Impersonate = "chrome_146"
	rtVal.FirefoxFingerprint = false
	rtMu.Unlock()
	if isFirefoxProfile() {
		t.Error("toggle off + chrome_146 should not be judged as Firefox")
	}
	if got := effectiveImpersonate(); got != "chrome_146" {
		t.Errorf("effectiveImpersonate should be chrome_146 when toggle is off, got %s", got)
	}

	// toggle on: even if impersonate is still chrome_146, force Firefox (both TLS profile + header layers).
	rtMu.Lock()
	rtVal.FirefoxFingerprint = true
	rtMu.Unlock()
	if !isFirefoxProfile() {
		t.Error("should be judged as Firefox when toggle is on, even if impersonate=chrome_146")
	}
	if got := effectiveImpersonate(); got != "firefox_147" {
		t.Errorf("effectiveImpersonate should be firefox_147 when toggle is on, got %s", got)
	}
	if currentBrowserUA() != FirefoxUA {
		t.Error("currentBrowserUA should be FirefoxUA when toggle is on")
	}
	req, _ := http.NewRequest("GET", "https://gemini.google.com/app", nil)
	req.Header.Set("Sec-CH-UA", "dummy")
	applyChromeHeaders(req)
	if req.Header.Get("User-Agent") != FirefoxUA {
		t.Errorf("should send FirefoxUA when toggle is on, got %s", req.Header.Get("User-Agent"))
	}
	if req.Header.Get("Sec-CH-UA") != "" {
		t.Error("should drop Sec-CH-UA when toggle is on")
	}
}

// Sec-Fetch-Site 按目标主机算，发起方固定是 gemini.google.com 页面。
func TestFetchSite(t *testing.T) {
	cases := map[string]string{
		"gemini.google.com":                "same-origin",
		"GEMINI.google.com":                "same-origin",
		"accounts.google.com":              "same-site",
		"geminiweb-pa.clients6.google.com": "same-site",
		"google.com":                       "same-site",
		"lh3.googleusercontent.com":        "cross-site",
		"content-push.googleapis.com":      "cross-site",
		"example.com":                      "cross-site",
		"evilgoogle.com":                   "cross-site",
	}
	for host, want := range cases {
		if got := fetchSite(host); got != want {
			t.Errorf("fetchSite(%q) = %q, want %q", host, got, want)
		}
	}
	req, _ := fhttp.NewRequest("GET", "https://lh3.googleusercontent.com/gg-dl/x", nil)
	applyBrowserFHeaders(req)
	if got := req.Header.Get("Sec-Fetch-Site"); got != "cross-site" {
		t.Errorf("下载链应是 cross-site，得到 %q", got)
	}
}

// UA / Sec-CH-UA 报的版本要跟 TLS 指纹实际用的 Chrome 版本一致。
func TestChromeVersionFollowsProfile(t *testing.T) {
	old := rtCfg()
	defer func() { rtMu.Lock(); rtVal = old; rtMu.Unlock() }()
	cases := map[string]string{"chrome_133": "133", "chrome_146": "146", "chrome_157": "146", "": "146"}
	for imp, want := range cases {
		rtMu.Lock()
		rtVal.Impersonate = imp
		rtVal.FirefoxFingerprint = false
		rtMu.Unlock()
		req, _ := http.NewRequest("GET", "https://gemini.google.com/app", nil)
		applyBrowserHeaders(req)
		if ua := req.Header.Get("User-Agent"); !strings.Contains(ua, "Chrome/"+want+".0.0.0") {
			t.Errorf("%q: UA %q 应报 Chrome/%s", imp, ua, want)
		}
		if ch := req.Header.Get("Sec-CH-UA"); !strings.Contains(ch, `"Google Chrome";v="`+want+`"`) {
			t.Errorf("%q: Sec-CH-UA %q 应报 %s", imp, ch, want)
		}
	}
}
