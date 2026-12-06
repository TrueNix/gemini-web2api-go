package app

import (
	"os"
	"path/filepath"
	"testing"
)

// This group tests *what happens when an already-running DB is upgraded*. Every check centers on one thing:
// the user's existing proxies / cookies must never vanish during an upgrade or be silently duplicated into several copies.

func resetSeedState(t *testing.T) {
	t.Helper()
	clean := func() {
		for _, a := range accountList() {
			_ = accountDelete(a.ID)
		}
		for _, p := range listProxies() {
			_ = proxyDelete(p.ID)
		}
		for _, k := range []string{
			"google_cookie", runtimeConfigKey,
			kvLegacyCookieDone, kvSeededCookieID, kvSeededCookieVal,
			kvLegacyProxyDone, kvSeededProxyID, kvSeededProxyURL,
		} {
			_ = kvSet(k, "")
		}
		cfg.CookieFile = ""
		cfg.Proxy = ""
	}
	clean()
	t.Cleanup(clean)
}

// ── One-time migration of legacy values ─────────────────────────────────

func TestMigrateLegacyCookie(t *testing.T) {
	resetSeedState(t)
	const raw = "SAPISID=legacy; SID=y"
	mustKV(t, "google_cookie", raw)

	seedCookiesFromConfig()

	list := accountList()
	if len(list) != 1 || list[0].Cookie != raw {
		t.Fatalf("not moved into the pool: %+v", list)
	}
	// Keep the original value: on rollback to the old version that single cookie still works, behavior unchanged
	if kvGet("google_cookie") != raw {
		t.Errorf("should not touch the original value in kv")
	}

	// After the user deletes it from the pool, a restart should not revive it
	_ = accountDelete(list[0].ID)
	seedCookiesFromConfig()
	if n := len(accountList()); n != 0 {
		t.Errorf("stuffed back in after deletion, pool still has %d entries", n)
	}
}

// Cookies missing SAPISID must still be accepted: the old version sent them as-is in the Cookie header, and upstream decides whether they work.
// An upgrade must not silently drop a user's account back to anonymous just because we added new validation.
func TestMigrateLegacyCookieWithoutSAPISID(t *testing.T) {
	resetSeedState(t)
	const raw = "SID=only; HSID=x; __Secure-1PSID=z"
	mustKV(t, "google_cookie", raw)

	seedCookiesFromConfig()

	list := accountList()
	if len(list) != 1 || list[0].Cookie != raw {
		t.Fatalf("blocked for missing SAPISID, user becomes anonymous after upgrade: %+v", list)
	}
	if !hasCookie() {
		t.Error("pool has an account but hasCookie is false")
	}
	// But manually adding the same value from the panel must still be blocked -- there the user sees the error on the spot
	if _, err := accountAdd("手工", raw, ""); err == nil {
		t.Error("manual panel add should not let a cookie missing SAPISID through")
	}
}

// A failed migration must *not* be marked done, otherwise the user's cookie can never enter the pool.
func TestMigrateLegacyCookieBadValueKeepsRetrying(t *testing.T) {
	resetSeedState(t)
	// JSON form but no extractable cookie field: normalizeCookie fails
	mustKV(t, "google_cookie", `{"sapisid":"x"}`)

	seedCookiesFromConfig()

	if n := len(accountList()); n != 0 {
		t.Fatalf("should not enter the pool, actually %d entries", n)
	}
	if kvGet(kvLegacyCookieDone) == "1" {
		t.Error("marked migration done despite failing to enter the pool; the user's cookie now never gets another chance")
	}
	if kvGet("google_cookie") == "" {
		t.Error("cleared the original value after failing to enter the pool, which simply loses the data")
	}
}

// scheme is case-insensitive: url.Parse lowercases the scheme, so HTTP:// works on the
// unvalidated static proxy path in 4.0.0, and must not be blocked on upgrade.
func TestProxySchemeCaseInsensitive(t *testing.T) {
	resetSeedState(t)
	mustKV(t, runtimeConfigKey, `{"proxy":"HTTP://1.2.3.4:8080"}`)

	seedProxiesFromConfig()

	list := listProxies()
	if len(list) != 1 || list[0].URL != "HTTP://1.2.3.4:8080" {
		t.Fatalf("uppercase scheme was blocked, proxy stops working after upgrade: %+v", list)
	}
}

// A value missing the scheme is indeed rejected by proxyCreate; this ensures rejection does not lose the original value or mark done.
//
// Unlike the cookie case (which relaxed validation): `1.2.3.4:8080` *never worked in the first place* on 4.0.0
// -- url.Parse errors on it directly (first path segment in URL cannot contain colon),
// t.Proxy stays nil, and the request goes direct. So rejecting it is not a functional regression and needs no relaxing.
func TestMigrateLegacyProxyRejectedKeepsRetrying(t *testing.T) {
	resetSeedState(t)
	mustKV(t, runtimeConfigKey, `{"proxy":"1.2.3.4:8080","per_ip_rph":80}`)

	seedProxiesFromConfig()

	if n := len(listProxies()); n != 0 {
		t.Fatalf("a value missing the scheme should not enter the pool, actually %d entries", n)
	}
	if kvGet(kvLegacyProxyDone) == "1" {
		t.Error("marked migration done despite failing to enter the pool")
	}
	// Not a single character of the original runtime_config may change: it holds other fields too
	if got := kvGet(runtimeConfigKey); got != `{"proxy":"1.2.3.4:8080","per_ip_rph":80}` {
		t.Errorf("runtime_config was rewritten: %s", got)
	}
}

func TestMigrateLegacyProxyOK(t *testing.T) {
	resetSeedState(t)
	mustKV(t, runtimeConfigKey, `{"proxy":"http://u:p@1.2.3.4:8080","per_ip_rph":80}`)

	seedProxiesFromConfig()

	list := listProxies()
	if len(list) != 1 || list[0].URL != "http://u:p@1.2.3.4:8080" {
		t.Fatalf("not moved into the pool: %+v", list)
	}
	// Migration does not rewrite runtime_config -- each time we leave existing data alone we cut the risk of corrupting another field
	if got := kvGet(runtimeConfigKey); got != `{"proxy":"http://u:p@1.2.3.4:8080","per_ip_rph":80}` {
		t.Errorf("runtime_config was rewritten: %s", got)
	}
	// Idempotent: a second startup should not add another entry
	seedProxiesFromConfig()
	if n := len(listProxies()); n != 1 {
		t.Errorf("second startup added another entry, pool has %d", n)
	}
}

// ── Declarative following of startup arguments ──────────────────────────

// Changing --proxy in compose should *replace* that entry, not add another.
// Accumulating would leave the old egress in the pool, still enabled and still taking traffic, becoming a zombie egress.
func TestSeededProxyReplacedOnChange(t *testing.T) {
	resetSeedState(t)
	cfg.Proxy = "http://old:1080"
	seedProxiesFromConfig()
	if list := listProxies(); len(list) != 1 || list[0].URL != "http://old:1080" {
		t.Fatalf("initial seeding wrong: %+v", list)
	}

	cfg.Proxy = "http://new:1080" // user changed compose and restarted
	seedProxiesFromConfig()

	list := listProxies()
	if len(list) != 1 {
		t.Fatalf("should be replaced down to 1 entry, actually %d entries: %+v", len(list), list)
	}
	if list[0].URL != "http://new:1080" {
		t.Errorf("changed to %s, expected http://new:1080", list[0].URL)
	}

	// Argument removed entirely → the entry we created is also taken down
	cfg.Proxy = ""
	seedProxiesFromConfig()
	if n := len(listProxies()); n != 0 {
		t.Errorf("should be taken down after removing --proxy, pool still has %d entries", n)
	}
}

// When the argument is unchanged, don't touch the pool at all: the user disabling/deleting this record in the panel has the final say.
func TestSeededProxyRespectsPanelEdits(t *testing.T) {
	resetSeedState(t)
	cfg.Proxy = "http://seed:1080"
	seedProxiesFromConfig()
	id := listProxies()[0].ID

	no := false
	if err := proxyUpdate(id, "", "", &no, nil); err != nil { // user disables it in the panel
		t.Fatal(err)
	}
	seedProxiesFromConfig() // restart

	list := listProxies()
	if len(list) != 1 {
		t.Fatalf("should not touch the pool, actually %d entries", len(list))
	}
	if list[0].Enabled {
		t.Error("a record the user disabled was re-enabled")
	}
}

// When the user has already added the same egress in the panel, seeding should not create a duplicate.
func TestSeededProxySkipsExistingURL(t *testing.T) {
	resetSeedState(t)
	if _, err := proxyCreate("手工加的", "http://same:1080", 1); err != nil {
		t.Fatal(err)
	}
	cfg.Proxy = "http://same:1080"
	seedProxiesFromConfig()
	if n := len(listProxies()); n != 1 {
		t.Errorf("the same URL was created %d times", n)
	}
}

// --cookie-file rotation: replace the same entry, don't let it pile up.
// Piled-up dead cookies stay enabled and keep participating in rotation, meaning one in every N requests is doomed to fail.
func TestSeededCookieFileRotates(t *testing.T) {
	resetSeedState(t)
	path := filepath.Join(t.TempDir(), "cookie.txt")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg.CookieFile = path

	write("  SAPISID=first; SID=z\n")
	seedCookiesFromConfig()
	seedCookiesFromConfig() // second startup with unchanged content
	list := accountList()
	if len(list) != 1 {
		t.Fatalf("unchanged content should not insert again, actually %d entries", len(list))
	}
	if list[0].Cookie != "SAPISID=first; SID=z" {
		t.Errorf("leading/trailing whitespace not trimmed: %q", list[0].Cookie)
	}

	write("SAPISID=rotated; SID=z")
	seedCookiesFromConfig()
	list = accountList()
	if len(list) != 1 {
		t.Fatalf("after rotation there should still be 1 entry, actually %d entries: %+v", len(list), list)
	}
	if list[0].Cookie != "SAPISID=rotated; SID=z" {
		t.Errorf("not swapped to the new one: %q", list[0].Cookie)
	}
}

// When the file can't be read (e.g. the container didn't mount a volume), keep the status quo; don't take down a cookie in use.
func TestSeededCookieFileMissingKeepsPool(t *testing.T) {
	resetSeedState(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "cookie.txt")
	if err := os.WriteFile(path, []byte("SAPISID=live; SID=z"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.CookieFile = path
	seedCookiesFromConfig()
	if len(accountList()) != 1 {
		t.Fatal("precondition not met")
	}

	_ = os.Remove(path) // volume not mounted
	seedCookiesFromConfig()

	if n := len(accountList()); n != 1 {
		t.Errorf("took down the cookie just because the file couldn't be read, pool has %d entries left", n)
	}
}

// The legacy single-cookie path accepts JSON form; it must be normalized to a bare cookie string before entering the pool,
// otherwise the pool stores a whole JSON blob and both SAPISID extraction and later requests go wrong.
func TestMigrateLegacyCookieJSONForm(t *testing.T) {
	resetSeedState(t)
	mustKV(t, "google_cookie", `{"cookie":"SAPISID=fromjson; SID=w","sapisid":"fromjson"}`)

	seedCookiesFromConfig()

	list := accountList()
	if len(list) != 1 {
		t.Fatalf("should have 1 entry, actually %d entries", len(list))
	}
	if list[0].Cookie != "SAPISID=fromjson; SID=w" {
		t.Errorf("JSON not normalized: %q", list[0].Cookie)
	}
	if got := extractSAPISID(list[0].Cookie); got != "fromjson" {
		t.Errorf("can't extract SAPISID after entering the pool: %q", got)
	}
}

// Fresh deployment: no legacy config at all, should not conjure up accounts or proxies.
func TestSeedNoop(t *testing.T) {
	resetSeedState(t)
	seedCookiesFromConfig()
	seedProxiesFromConfig()
	if n := len(accountList()); n != 0 {
		t.Errorf("should not create accounts, actually %d entries", n)
	}
	if n := len(listProxies()); n != 0 {
		t.Errorf("should not create proxies, actually %d entries", n)
	}
	if hasCookie() {
		t.Error("hasCookie should be false when the pool is empty")
	}
}

func mustKV(t *testing.T, k, v string) {
	t.Helper()
	if err := kvSet(k, v); err != nil {
		t.Fatal(err)
	}
}
