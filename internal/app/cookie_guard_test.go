package app

import (
	"errors"
	"fmt"
	"io"
	"testing"
)

// Consecutive auth failures must auto-disable, otherwise a dead account stays in the picking queue
// and every request has to pay one XSRF round-trip for it before the error even surfaces.
func TestAutoDisableAfterAuthFailures(t *testing.T) {
	id, err := accountAdd("dead", "SAPISID=aaa; __Secure-1PSID=bbb", "")
	if err != nil {
		t.Fatalf("failed to insert account: %v", err)
	}
	t.Cleanup(func() { _ = accountDelete(id) })

	for i := 1; i < maxCookieAuthFailures; i++ {
		markCookieByStatus(id, 401, "no SNlM0e")
		if a := accountByID(id); a == nil || a.Status != "enabled" {
			t.Fatalf("disabled at failure #%d, too early", i)
		}
	}
	markCookieByStatus(id, 401, "no SNlM0e")
	if a := accountByID(id); a == nil || a.Status != "disabled" {
		t.Errorf("should auto-disable after %d consecutive auth failures, got %+v", maxCookieAuthFailures, a)
	}
}

// Non-auth failures shouldn't increment fail_count, let alone cause a disable —
// residential exits degrade a lot, and counting 302s / network errors would mislabel a good cookie as "most failing".
func TestNonAuthFailureDoesNotDisable(t *testing.T) {
	id, err := accountAdd("noisy", "SAPISID=ccc; __Secure-1PSID=ddd", "")
	if err != nil {
		t.Fatalf("failed to insert account: %v", err)
	}
	t.Cleanup(func() { _ = accountDelete(id) })

	for i := 0; i < maxCookieAuthFailures+2; i++ {
		markCookieByStatus(id, 302, "sorry page")
		markCookieByStatus(id, 0, "network error")
	}
	a := accountByID(id)
	if a == nil || a.Status != "enabled" || a.FailCount != 0 {
		t.Errorf("non-auth failures shouldn't affect health, got %+v", a)
	}
}

// A success must reset to zero, otherwise occasional failures accumulate up to the disable threshold.
func TestSuccessResetsFailCount(t *testing.T) {
	id, err := accountAdd("flappy", "SAPISID=eee; __Secure-1PSID=fff", "")
	if err != nil {
		t.Fatalf("failed to insert account: %v", err)
	}
	t.Cleanup(func() { _ = accountDelete(id) })

	markCookieByStatus(id, 401, "x")
	markCookieByStatus(id, 200, "")
	markCookieByStatus(id, 401, "x")
	markCookieByStatus(id, 401, "x")
	if a := accountByID(id); a == nil || a.Status != "enabled" {
		t.Errorf("a success in between should reset the count, shouldn't disable, got %+v", a)
	}
}

// A refreshed result is only written back if its identity matches the one in the database.
// Without this check, if the upstream swaps the whole session in the response, account A's credentials would be
// silently written into account B's row — the panel still shows the original label while what actually goes out is
// someone else's session.
func TestUpdateAccountCookieIdentityGuard(t *testing.T) {
	orig := "SAPISID=keep; __Secure-1PSID=same; SIDCC=old"
	id, err := accountAdd("guarded", orig, "")
	if err != nil {
		t.Fatalf("failed to insert account: %v", err)
	}
	t.Cleanup(func() { _ = accountDelete(id) })

	// refresh SIDCC only: identity unchanged, should be written in
	refreshed := "SAPISID=keep; __Secure-1PSID=same; SIDCC=new"
	updateAccountCookie(id, refreshed)
	if a := accountByID(id); a == nil || a.Cookie != refreshed {
		t.Errorf("a same-identity refresh should be written back, got %+v", a)
	}

	// SAPISID changed: it's no longer the same account, must be discarded
	updateAccountCookie(id, "SAPISID=other; __Secure-1PSID=same; SIDCC=x")
	if a := accountByID(id); a == nil || a.Cookie != refreshed {
		t.Errorf("a changed SAPISID should be discarded and not written, got cookie=%q", a.Cookie)
	}

	// __Secure-1PSID changed: same reasoning
	updateAccountCookie(id, "SAPISID=keep; __Secure-1PSID=other; SIDCC=x")
	if a := accountByID(id); a == nil || a.Cookie != refreshed {
		t.Errorf("a changed __Secure-1PSID should be discarded and not written, got cookie=%q", a.Cookie)
	}
}

// An XSRF fetch failure only counts when it's the cookie's own problem. Previously any error was recorded as a 401,
// so when the network was down and GET /app hit EOF three times in a row, a good account got auto-disabled.
func TestXSRFErrBlamesCookie(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"no SNlM0e", fmt.Errorf("no SNlM0e in page (cookie expired or not signed in)"), true},
		{"401", newAppPageStatusError(401, ""), true},
		{"403", newAppPageStatusError(403, ""), true},
		{"302 to login", newAppPageStatusError(302, "https://accounts.google.com/ServiceLogin?continue=x"), true},
		{"302 to sorry", newAppPageStatusError(302, "https://www.google.com/sorry/index?continue=x&q=y"), false},
		{"302 no Location", newAppPageStatusError(302, ""), false},
		{"429", newAppPageStatusError(429, ""), false},
		{"502", newAppPageStatusError(502, ""), false},
		{"EOF", fmt.Errorf(`Get "https://gemini.google.com/app": %w`, io.EOF), false},
		{"wrapped sorry", fmt.Errorf("wrap: %w", newAppPageStatusError(302, "https://www.google.com/sorry/")), false},
		{"wrapped login", fmt.Errorf("wrap: %w", newAppPageStatusError(302, "https://accounts.google.com/v3/signin")), true},
		{"nil", nil, false},
		{"other", errors.New("proxy connect failed"), false},
	}
	for _, c := range cases {
		if got := xsrfErrBlamesCookie(c.err); got != c.want {
			t.Errorf("%s: got %v want %v (err=%v)", c.name, got, c.want, c.err)
		}
	}
}

// The error text must keep the "fetch /app: HTTP <code>" prefix; elsewhere the substrings "HTTP 302"/"HTTP 429" are matched.
func TestAppPageStatusErrorText(t *testing.T) {
	if s := newAppPageStatusError(302, "https://www.google.com/sorry/index?continue=x").Error(); s != "fetch /app: HTTP 302 -> www.google.com/sorry/index" {
		t.Errorf("got %q", s)
	}
	if s := newAppPageStatusError(429, "").Error(); s != "fetch /app: HTTP 429" {
		t.Errorf("got %q", s)
	}
}

// A redirect to /sorry is also a 302, so the message must not say "redirected to the login page".
func TestExplainCookieFailureSorry(t *testing.T) {
	got := explainCookieFailure(newAppPageStatusError(302, "https://www.google.com/sorry/index"))
	if got != "exit is rate-limited upstream, try another proxy (not a cookie problem)" {
		t.Errorf("sorry 302: got %q", got)
	}
	got = explainCookieFailure(newAppPageStatusError(302, "https://accounts.google.com/ServiceLogin"))
	if got != "cookie invalid: redirected to the login page" {
		t.Errorf("login 302: got %q", got)
	}
}

// A 302 to the login page with no OSID in the cookie must name the missing OSID; a cookie with
// OSID, or a redirect to /sorry, must not false-positive.
func TestAppPageErrorMissingOSID(t *testing.T) {
	login := "https://accounts.google.com/ServiceLogin?passive=1209600&osid=1"
	e := appPageError(302, login, "SID=a; SAPISID=b")
	if !e.MissingOSID || !xsrfErrBlamesCookie(e) {
		t.Fatalf("missing OSID on login: MissingOSID=%v blames=%v", e.MissingOSID, xsrfErrBlamesCookie(e))
	}
	if got := explainCookieFailure(e); got != "cookie is missing OSID: gemini.google.com now requires it, re-export the cookies on a gemini.google.com page" {
		t.Errorf("explain: got %q", got)
	}
	if e := appPageError(302, login, "SID=a; OSID=c; SAPISID=b"); e.MissingOSID {
		t.Error("a cookie with OSID should not be flagged missing OSID")
	}
	if e := appPageError(302, login, "SID=a; __Secure-OSID=c"); !e.MissingOSID {
		t.Error("__Secure-OSID must not count as OSID")
	}
	if e := appPageError(302, "https://www.google.com/sorry/index", "SID=a"); e.MissingOSID {
		t.Error("a /sorry redirect is an exit problem, not missing OSID")
	}
	if e := appPageError(302, login, ""); e.MissingOSID {
		t.Error("anonymous (no cookie) must not be flagged missing OSID")
	}
}

// The account index must be storable and readable, and out-of-range values must be rejected.
func TestAccountAuthUser(t *testing.T) {
	id, err := accountAdd("multi", "SAPISID=ggg; __Secure-1PSID=hhh", "")
	if err != nil {
		t.Fatalf("failed to insert account: %v", err)
	}
	t.Cleanup(func() { _ = accountDelete(id) })

	if a := accountByID(id); a == nil || a.AuthUser != 0 {
		t.Fatalf("default index should be 0, got %+v", a)
	}
	if err := accountSetAuthUser(id, 1); err != nil {
		t.Fatal(err)
	}
	if a := accountByID(id); a == nil || a.AuthUser != 1 {
		t.Errorf("index should be 1, got %+v", a)
	}
	for _, bad := range []int{-1, maxAuthUser + 1} {
		if err := accountSetAuthUser(id, bad); err == nil {
			t.Errorf("index %d should be rejected", bad)
		}
	}
	if a := accountByID(id); a == nil || a.AuthUser != 1 {
		t.Errorf("should stay 1 after rejection, got %+v", a)
	}
}
