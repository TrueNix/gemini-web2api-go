package app

import (
	"testing"
	"time"
)

// Account index → request path prefix: 0 is the bare path (default account), N>0 is /u/N.
func TestGeminiBase(t *testing.T) {
	cases := map[int]string{
		0: "https://gemini.google.com",
		1: "https://gemini.google.com/u/1",
		9: "https://gemini.google.com/u/9",
	}
	for n, want := range cases {
		if got := geminiBase(n); got != want {
			t.Errorf("geminiBase(%d) = %q, want %q", n, got, want)
		}
	}
}

// Different accounts of the same cookie string must cache XSRF separately (the token is bound to
// the account; sending with the wrong account gets a 400); on invalidation, all accounts of the
// same cookie string are cleared together.
func TestXSRFCachePerAuthUser(t *testing.T) {
	const c = "SAPISID=x; __Secure-1PSID=y"
	if xsrfKey(c, 0) == xsrfKey(c, 1) {
		t.Fatal("cache keys for different indexes must not be the same")
	}
	xsrfMu.Lock()
	xsrfCache[xsrfKey(c, 0)] = xsrfEntry{token: "t0", fetched: time.Now()}
	xsrfCache[xsrfKey(c, 1)] = xsrfEntry{token: "t1", fetched: time.Now()}
	xsrfMu.Unlock()

	if tok, _ := getXSRF(c, 0, ""); tok != "t0" {
		t.Errorf("account 0 got %q", tok)
	}
	if tok, _ := getXSRF(c, 1, ""); tok != "t1" {
		t.Errorf("account 1 got %q", tok)
	}

	invalidateXSRF(c)
	xsrfMu.Lock()
	_, ok0 := xsrfCache[xsrfKey(c, 0)]
	_, ok1 := xsrfCache[xsrfKey(c, 1)]
	xsrfMu.Unlock()
	if ok0 || ok1 {
		t.Errorf("all should be cleared after invalidation, still have 0:%v 1:%v", ok0, ok1)
	}
}

// Index 0 leaves the request headers untouched; N>0 aligns Referer and X-Goog-AuthUser to account N.
func TestSetAuthUserHeaders(t *testing.T) {
	h := buildGeminiHeaders("", "", "")
	setAuthUserHeaders(h, 0)
	if h["Referer"] != "https://gemini.google.com/app" || h["X-Goog-AuthUser"] != "0" {
		t.Errorf("index 0 should not change headers: %v / %v", h["Referer"], h["X-Goog-AuthUser"])
	}
	setAuthUserHeaders(h, 2)
	if h["Referer"] != "https://gemini.google.com/u/2/app" || h["X-Goog-AuthUser"] != "2" {
		t.Errorf("index 2: %v / %v", h["Referer"], h["X-Goog-AuthUser"])
	}
}

// Upload start address: the default account carries no parameter, account N carries ?authuser=N.
func TestUploadStartURL(t *testing.T) {
	if got := uploadStartURL(0); got != uploadHost {
		t.Errorf("index 0: %q", got)
	}
	if got := uploadStartURL(3); got != uploadHost+"?authuser=3" {
		t.Errorf("index 3: %q", got)
	}
}

// Artifact download link: the default account is left as-is; account N appends authuser=N, leaving existing parameters byte-for-byte untouched.
func TestWithAuthUserQuery(t *testing.T) {
	const img = "https://lh3.googleusercontent.com/gg-dl/AHiVAbc=s0"
	if got := withAuthUserQuery(img, 0); got != img {
		t.Errorf("index 0 should not change: %q", got)
	}
	if got := withAuthUserQuery(img, 1); got != img+"?authuser=1" {
		t.Errorf("no query: %q", got)
	}
	const dl = "https://contribution.usercontent.google.com/download?c=Q2l+ab%3D%3D&filename=a.mp3&opi=103135050"
	if got := withAuthUserQuery(dl, 2); got != dl+"&authuser=2" {
		t.Errorf("existing query: %q", got)
	}
}
