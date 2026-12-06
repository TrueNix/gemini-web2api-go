package app

import (
	"strings"
	"testing"
)

// The server refreshes SIDCC / __Secure-1PSIDCC / __Secure-3PSIDCC on almost every response, and
// the client must take them and send them back. Always sending old values gets flagged as an
// expired session -- in practice the account dies within an hour or two.
func TestMergeSetCookie(t *testing.T) {
	base := "SID=a; SAPISID=b; SIDCC=old1; __Secure-1PSIDCC=old2; __Secure-1PSID=c"

	got := mergeSetCookie(base, []string{
		"SIDCC=new1; expires=Sat, 07 Aug 2027 00:00:00 GMT; path=/; secure",
		"__Secure-1PSIDCC=new2; path=/; secure; httponly",
	})
	for _, want := range []string{"SIDCC=new1", "__Secure-1PSIDCC=new2"} {
		if !strings.Contains(got, want) {
			t.Errorf("did not refresh %q: %s", want, got)
		}
	}
	// Items not sent down must be kept as-is -- losing one chips a piece off the login state
	for _, want := range []string{"SID=a", "SAPISID=b", "__Secure-1PSID=c"} {
		if !strings.Contains(got, want) {
			t.Errorf("lost %q: %s", want, got)
		}
	}
	if strings.Contains(got, "old1") || strings.Contains(got, "old2") {
		t.Errorf("old values were not replaced: %s", got)
	}
}

// New keys in the response must be appended, not dropped.
func TestMergeSetCookieAddsNew(t *testing.T) {
	got := mergeSetCookie("SID=a", []string{"__Secure-3PSIDCC=fresh; path=/"})
	if !strings.Contains(got, "SID=a") || !strings.Contains(got, "__Secure-3PSIDCC=fresh") {
		t.Errorf("new key was not appended: %s", got)
	}
}

// A deletion directive (empty value + 1970 expiry) must not be written in as a new value, otherwise it would wipe a perfectly good cookie.
func TestMergeSetCookieIgnoresDeletion(t *testing.T) {
	got := mergeSetCookie("SID=a; SIDCC=keepme",
		[]string{"SIDCC=; expires=Thu, 01 Jan 1970 00:00:00 GMT; path=/"})
	if !strings.Contains(got, "SIDCC=keepme") {
		t.Errorf("deletion directive cleared the value: %s", got)
	}
}

// Return as-is when there is no Set-Cookie -- otherwise every request would reorder the cookie
// string, making content-comparison spots (poolHasCookie / --cookie-file dedup) wrongly think it changed.
func TestMergeSetCookieNoop(t *testing.T) {
	base := "SID=a; SAPISID=b"
	if got := mergeSetCookie(base, nil); got != base {
		t.Errorf("empty input but the string changed: %q", got)
	}
	if got := mergeSetCookie(base, []string{"garbage-without-equals"}); got != base {
		t.Errorf("unparseable Set-Cookie but the string changed: %q", got)
	}
}

// A '=' in the value (base64 padding) must not be mangled by splitting.
func TestMergeSetCookieKeepsEquals(t *testing.T) {
	got := mergeSetCookie("SID=a", []string{"SIDCC=AB==; path=/"})
	if !strings.Contains(got, "SIDCC=AB==") {
		t.Errorf("the equals sign in the value was mangled: %s", got)
	}
}
