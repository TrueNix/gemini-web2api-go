package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Proxy struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Enabled   bool   `json:"enabled"`
	Weight    int    `json:"weight"`
	FailCount int    `json:"fail_count"`
	LastUsed  int64  `json:"last_used"`
	LastError string `json:"last_error"`
	CreatedAt int64  `json:"created_at"`
}

var (
	proxyMu     sync.RWMutex
	proxyCache  []Proxy
	proxyCursor uint64
)

// loadProxies refreshes the in-memory proxy list from the DB.
//
// On a mid-read failure it *keeps the previous pool*, never overwriting with a partial result.
// The old code had two silent failure points: Scan error → continue (quietly dropping a proxy),
// and rows.Err() not checked at all (an interrupted iteration treated as a normal read-to-end).
// Both can make proxyCache shorter or even empty, and acquireSlot uses len(proxyCache)==0 to mean
// "no proxy pool configured", so *an empty pool falls back to a direct connection* — the
// deployer's real IP is exposed straight to the upstream, with only occasional direct requests
// showing in the logs.
//
// This path runs on every request (called at the end of recordProxyResult), and under WAL mode
// rows.Next() can perfectly well return SQLITE_BUSY during a concurrent UPDATE, which is exactly
// where "occasional" comes from.
func loadProxies() {
	rows, err := getDB().Query(`SELECT id, name, url, enabled, weight, fail_count,
        COALESCE(last_used,0), COALESCE(last_error,''), created_at FROM proxies ORDER BY id`)
	if err != nil {
		logf("[proxy] read failed, keeping previous proxy pool: %v", err)
		return
	}
	defer rows.Close()
	var list []Proxy
	for rows.Next() {
		var p Proxy
		var enabled int
		if err := rows.Scan(&p.ID, &p.Name, &p.URL, &enabled, &p.Weight, &p.FailCount,
			&p.LastUsed, &p.LastError, &p.CreatedAt); err != nil {
			logf("[proxy] a row failed to scan, keeping previous proxy pool: %v", err)
			return
		}
		p.Enabled = enabled == 1
		list = append(list, p)
	}
	if err := rows.Err(); err != nil {
		logf("[proxy] iteration interrupted, keeping previous proxy pool: %v", err)
		return
	}
	proxyMu.Lock()
	proxyCache = list
	proxyMu.Unlock()
}

// After this many consecutive failures the proxy is tripped (circuit-broken), and returned to the pool once the cooldown passes.
const proxyFailThreshold = 5

// proxyUsable reports whether this proxy can be used right now.
//
// Tripping isn't permanent removal: an egress blocked by Google measured 106-121 minutes to
// auto-recover, whereas the old code only honored fail_count<5 — once over, it could never be
// selected again, so it never got a success to zero out fail_count, and could only be reset
// manually from the panel. The cooldown counts from last_used (i.e. the last attempt), and failing
// once more after being returned restarts the clock.
//
// cooldownMin<=0 disables cooldown, reverting to the old "trip = permanent removal" behavior.
func proxyUsable(p Proxy, now int64, cooldownMin int) bool {
	if !p.Enabled {
		return false
	}
	if p.FailCount < proxyFailThreshold {
		return true
	}
	if cooldownMin <= 0 {
		return false
	}
	return now-p.LastUsed >= int64(cooldownMin)*60
}

// Keys that record migration/seeding state in kv.
const (
	kvLegacyProxyDone = "legacy_static_proxy_migrated"
	kvSeededProxyID   = "seeded_proxy_id"
	kvSeededProxyURL  = "seeded_proxy_url"
)

// seedProxiesFromConfig merges the startup arg and the legacy "static proxy" into the proxy pool.
//
// Previously there were two proxy entry points: the proxy pool, and the separate static-proxy text
// box on the Settings page (used only when the pool was empty). The latter wasn't a "simple
// version" but a *crippled version* — it went through the picked.ID=0 path, sharing the same
// rate-limit slot as a direct connection, with recordProxyResult never called, so no failure
// count, no tripping, no cooldown, and no status visible in the panel. Putting it in the pool is
// strictly better everywhere.
//
// The request path now only recognizes the pool, and this function moves the old entry points'
// values in.
func seedProxiesFromConfig() {
	migrateLegacyStaticProxy()
	syncSeededProxy()
}

// migrateLegacyStaticProxy moves the legacy static proxy in kv into the pool, once.
//
// Two safety rules, both premised on "the user's DB is already running":
//
//  1. *Mark done only on a successful insert*, otherwise leave it as-is to retry next time. The old
//     validateRuntimeConfig did zero validation on this field, so the user may well have stored a
//     scheme-less value like `1.2.3.4:8080`, which proxyCreate rejects — if we cleared the value
//     before inserting, the proxy would vanish on upgrade, all traffic would switch to direct and
//     then get blocked by the upstream.
//  2. Use a *separate migration marker* rather than rewriting the runtime_config JSON. Touching
//     existing data one fewer time is one less chance of corrupting another field; as a bonus, on a
//     rollback to the old version the static proxy is still there and behavior is unchanged.
func migrateLegacyStaticProxy() {
	if kvGet(kvLegacyProxyDone) == "1" {
		return
	}
	v := strings.TrimSpace(legacyStaticProxy())
	if v == "" {
		_ = kvSet(kvLegacyProxyDone, "1") // there was none to begin with; mark it so we don't parse on every startup
		return
	}
	if !poolHasProxyURL(v) {
		if _, err := proxyCreate("legacy static proxy", v, 1); err != nil {
			logf("[proxy] failed to migrate the Settings-page static proxy into the pool, keeping original value, will retry next startup: %v", err)
			return
		}
		logf("[proxy] Settings-page static proxy migrated into the proxy pool")
	}
	_ = kvSet(kvLegacyProxyDone, "1")
}

// legacyStaticProxy read-only fetches the legacy runtime_config.proxy from kv.
// RuntimeConfig no longer has this field, so we can only look at the raw JSON directly.
func legacyStaticProxy() string {
	raw := kvGet(runtimeConfigKey)
	if raw == "" {
		return ""
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return ""
	}
	v, _ := m["proxy"].(string)
	return v
}

// expandProxyEnv expands ${VAR} / $VAR references in a proxy URL template from
// the process environment. This lets credentials live in env vars (e.g.
// PROXY_USER / PROXY_PASS) while config.json holds only a secret-free template
// like "http://customer-${PROXY_USER}:${PROXY_PASS}@proxy.example.com:7777" — safe
// to commit, since the password never touches the file.
//
// A referenced variable that is unset is an error, not an empty expansion:
// "customer-:@host" would be a silently broken proxy that routes nothing (and,
// depending on fallback_direct, could leak the real IP). We'd rather fail loudly
// and leave the pool untouched. A template with no "$" is returned unchanged, so
// literal credentials in config.json keep working exactly as before.
func expandProxyEnv(raw string) (string, error) {
	if !strings.Contains(raw, "$") {
		return raw, nil
	}
	var missing []string
	out := os.Expand(raw, func(key string) string {
		if v, ok := os.LookupEnv(key); ok {
			return v
		}
		missing = append(missing, key)
		return "${" + key + "}" // leave intact so a partial expansion can't look valid
	})
	if len(missing) > 0 {
		return raw, fmt.Errorf("proxy template references unset environment variables: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

// syncSeededProxy keeps one pool record in sync with --proxy / config.json.
//
// The startup arg is *declarative*: when the value changes, update the same record rather than
// adding another. Deduping by URL doesn't guard against this — if the user swaps the proxy in
// compose, the old record stays in the pool, still enabled, still taking traffic, becoming a zombie
// egress nobody knows is still in use.
//
// When the value is unchanged, *don't touch the pool at all*: the user's add/edit/delete/disable of
// this record in the panel is authoritative.
func syncSeededProxy() {
	url := strings.TrimSpace(cfg.Proxy)
	// Expand env-var references like ${PROXY_USER} into real credentials before inserting. On
	// expansion failure (variable not set), leave the pool untouched: better this startup has no
	// proxy and requests fail explicitly than stuff in an unreachable egress.
	if url != "" {
		expanded, err := expandProxyEnv(url)
		if err != nil {
			logf("[proxy] %v - startup proxy not applied, set the env vars and restart", err)
			return
		}
		url = strings.TrimSpace(expanded)
	}
	prev := kvGet(kvSeededProxyURL)
	if url == prev {
		return
	}
	dropSeededProxy(prev)
	if url == "" {
		_ = kvSet(kvSeededProxyURL, "")
		_ = kvSet(kvSeededProxyID, "")
		logf("[proxy] --proxy removed from startup args, its pool record withdrawn as well")
		return
	}
	if poolHasProxyURL(url) {
		// The user already added the same egress in the panel; don't create a duplicate, just record it
		_ = kvSet(kvSeededProxyURL, url)
		_ = kvSet(kvSeededProxyID, "")
		return
	}
	id, err := proxyCreate("startup arg", url, 1)
	if err != nil {
		logf("[proxy] --proxy failed to enter the pool: %v", err)
		return // don't record the URL; next startup will try again
	}
	_ = kvSet(kvSeededProxyURL, url)
	_ = kvSet(kvSeededProxyID, strconv.FormatInt(id, 10))
	logf("[proxy] --proxy / config.json proxy added to the proxy pool")
}

// dropSeededProxy withdraws the record created last time by the startup arg.
// Only delete it when the record *still has the URL we created it with* — if the user changed it to
// a different egress in the panel, they've taken over the record and it shouldn't be deleted as
// collateral of a startup-arg change.
func dropSeededProxy(prevURL string) {
	idStr := kvGet(kvSeededProxyID)
	if idStr == "" || prevURL == "" {
		return
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		return
	}
	proxyMu.RLock()
	var found *Proxy
	for i := range proxyCache {
		if proxyCache[i].ID == id {
			p := proxyCache[i]
			found = &p
			break
		}
	}
	proxyMu.RUnlock()
	if found == nil || found.URL != prevURL {
		return
	}
	if err := proxyDelete(id); err != nil {
		logf("[proxy] failed to withdraw the old startup-arg proxy: %v", err)
	}
}

// poolHasProxyURL reports whether this URL is in the pool.
func poolHasProxyURL(url string) bool {
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	for _, p := range proxyCache {
		if p.URL == url {
			return true
		}
	}
	return false
}

// pickProxyWithCapacity finds a proxy that is usable (enabled + not tripped or past cooldown) and
// not at its rate limit. Returns (proxy, ok). Returns ok=false when all proxies are unusable or
// full.
//
// Difference from the old pickProxy: it asks trySlotAcquire whether the slot has capacity; a slot
// the caller obtains must be matched with slotRelease(proxy.ID).
func pickProxyWithCapacity() (Proxy, bool) {
	p, ok, _ := pickProxyPreferring(0)
	return p, ok
}

// pickProxyPreferring prefers the preferID egress, round-robining others only when it's unusable or
// has no capacity.
//
// Why stick: if the cookie pool and proxy pool each rotate independently, the same Google account
// bounces among dozens of egress IPs — which to Google is exactly the signature of account
// sharing. When it can't stick, prefer switching egress over queueing and waiting; availability
// first.
// When no route can be selected, reason is either a true slot limit
// (concurrent/rpm/rph/mixed), or "unavailable" when all proxy circuits
// are disabled or cooling down. Do not conflate those cases.
func pickProxyPreferring(preferID int64) (Proxy, bool, string) {
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	if len(proxyCache) == 0 {
		return Proxy{}, false, "unavailable"
	}
	now := time.Now().Unix()
	cooldown := rtCfg().ProxyCooldownMin
	var pool []Proxy
	for _, p := range proxyCache {
		if proxyUsable(p, now, cooldown) {
			pool = append(pool, p)
		}
	}
	if len(pool) == 0 {
		return Proxy{}, false, "unavailable"
	}
	blockedReason := ""
	addReason := func(reason string) {
		if blockedReason == "" {
			blockedReason = reason
		} else if blockedReason != reason {
			blockedReason = "mixed"
		}
	}
	if preferID > 0 {
		for _, p := range pool {
			if p.ID == preferID {
				if ok, reason := trySlotAcquire(p.ID); ok {
					return p, true, ""
				} else {
					addReason(reason)
				}
				break // the bound one is full, fall through to normal round-robin
			}
		}
	}
	// Starting from the round-robin cursor, find the first slot that isn't full
	start := atomic.AddUint64(&proxyCursor, 1) - 1
	for i := 0; i < len(pool); i++ {
		p := pool[(int(start)+i)%len(pool)]
		if ok, reason := trySlotAcquire(p.ID); ok {
			return p, true, ""
		} else {
			addReason(reason)
		}
	}
	return Proxy{}, false, blockedReason
}

// recordProxyResult writes back one request's result and updates that same in-memory record in step.
//
// It only changes that one in-memory record rather than re-reading the whole table: this function
// is called on every request, and a re-read is a full-table SELECT, while it has just issued an
// UPDATE itself — under high concurrency it's exactly this read/write pair that collides into
// SQLITE_BUSY on WAL, the trigger condition for the proxy pool being read empty and requests
// falling back to direct.
//
// The cost is that the in-memory FailCount++ and the DB's fail_count+1 are counted separately, and
// another process writing the DB directly would make the two drift. A single process holds this DB,
// and a restart reloads from the DB anyway, so it's acceptable.
func recordProxyResult(id int64, success bool, errStr string) {
	if id == 0 {
		return
	}
	now := time.Now().Unix()
	if success {
		_, _ = getDB().Exec(`UPDATE proxies SET fail_count=0, last_used=?, last_error='' WHERE id=?`, now, id)
	} else {
		_, _ = getDB().Exec(`UPDATE proxies SET fail_count=fail_count+1, last_used=?, last_error=? WHERE id=?`,
			now, errStr, id)
	}
	proxyMu.Lock()
	for i := range proxyCache {
		if proxyCache[i].ID != id {
			continue
		}
		proxyCache[i].LastUsed = now
		if success {
			proxyCache[i].FailCount = 0
			proxyCache[i].LastError = ""
		} else {
			proxyCache[i].FailCount++
			proxyCache[i].LastError = errStr
		}
		break
	}
	proxyMu.Unlock()
}

// CRUD ───────────────────────────────────────────────────────────────────────

func proxyCreate(name, url string, weight int) (int64, error) {
	if name == "" || url == "" {
		return 0, errors.New("name and url required")
	}
	if err := validateProxyURL(url); err != nil {
		return 0, err
	}
	if weight <= 0 {
		weight = 1
	}
	id, err := insertID(`INSERT INTO proxies(name, url, enabled, weight, created_at)
        VALUES (?,?,?,?,?)`, name, url, 1, weight, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	loadProxies()
	return id, nil
}

// validateProxyURL validates the proxy URL's scheme.
// Supports http / https / socks5 / socks5h.
//
// The scheme is compared case-insensitively: a URL scheme is case-insensitive to begin with, and
// url.Parse lowercases it, so HTTP:// worked fine on the 4.0.0 unvalidated static-proxy path. If
// validation were case-sensitive, an upgrade would reject such a value — the user changed nothing,
// yet the proxy stopped working.
func validateProxyURL(s string) error {
	low := strings.ToLower(s)
	for _, p := range []string{"http://", "https://", "socks5://", "socks5h://"} {
		if strings.HasPrefix(low, p) {
			return nil
		}
	}
	return errors.New("proxy URL must start with http:// / https:// / socks5:// / socks5h://")
}

func proxyUpdate(id int64, name, url string, enabled *bool, weight *int) error {
	q := `UPDATE proxies SET `
	args := []interface{}{}
	parts := []string{}
	if name != "" {
		parts = append(parts, "name=?")
		args = append(args, name)
	}
	if url != "" {
		parts = append(parts, "url=?")
		args = append(args, url)
	}
	if enabled != nil {
		v := 0
		if *enabled {
			v = 1
		}
		parts = append(parts, "enabled=?")
		args = append(args, v)
	}
	if weight != nil {
		parts = append(parts, "weight=?")
		args = append(args, *weight)
	}
	if len(parts) == 0 {
		return nil
	}
	q += joinComma(parts) + " WHERE id=?"
	args = append(args, id)
	_, err := getDB().Exec(q, args...)
	if err == nil {
		loadProxies()
	}
	return err
}

func proxyDelete(id int64) error {
	_, err := getDB().Exec(`DELETE FROM proxies WHERE id=?`, id)
	if err == nil {
		loadProxies()
	}
	return err
}

func proxyResetFailures(id int64) error {
	_, err := getDB().Exec(`UPDATE proxies SET fail_count=0, last_error='' WHERE id=?`, id)
	if err == nil {
		loadProxies()
	}
	return err
}

func listProxies() []Proxy {
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	out := make([]Proxy, len(proxyCache))
	copy(out, proxyCache)
	return out
}

func joinComma(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ", "
		}
		out += p
	}
	return out
}

// proxyNameByID finds a proxy name by id, returning an empty string if not found (0 = not yet bound / direct).
func proxyNameByID(id int64) string {
	if id <= 0 {
		return ""
	}
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	for _, p := range proxyCache {
		if p.ID == id {
			return p.Name
		}
	}
	return ""
}

// proxyUsableByID 这个出口现在还能不能用（存在 + enabled + 没熔断或已过冷却）。
// 判断账号绑定的出口是不是还有效，无效才该重新绑。
// pickBoundProxy 只试账号绑定的那个出口（strict_proxy_binding 用）。
// bound=false 表示这个绑定已经不算数了（代理被删除或被手动禁用），调用方应照常轮询并重绑；
// bound=true 时 ok 说明拿没拿到它的 slot，reason 是没拿到的原因（熔断冷却记成 "cooling"）。
func pickBoundProxy(id int64) (p Proxy, ok bool, reason string, bound bool) {
	if id <= 0 {
		return Proxy{}, false, "", false
	}
	proxyMu.RLock()
	var found *Proxy
	for i := range proxyCache {
		if proxyCache[i].ID == id {
			c := proxyCache[i]
			found = &c
			break
		}
	}
	proxyMu.RUnlock()
	if found == nil || !found.Enabled {
		return Proxy{}, false, "", false
	}
	if !proxyUsable(*found, time.Now().Unix(), rtCfg().ProxyCooldownMin) {
		return *found, false, "cooling", true
	}
	if ok, reason := trySlotAcquire(found.ID); !ok {
		return *found, false, reason, true
	}
	return *found, true, "", true
}

func proxyExists(id int64) bool {
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	for _, p := range proxyCache {
		if p.ID == id {
			return true
		}
	}
	return false
}

// strictBoundElsewhere：严格绑定开着时，这个号绑在另一个仍然有效的出口上，就不能借用当前出口。
func strictBoundElsewhere(a *CookieAccount, proxyID int64) bool {
	if a == nil || !rtCfg().StrictProxyBinding || a.ProxyID <= 0 || a.ProxyID == proxyID {
		return false
	}
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	for _, p := range proxyCache {
		if p.ID == a.ProxyID {
			return p.Enabled
		}
	}
	return false
}

func proxyUsableByID(id int64) bool {
	if id <= 0 {
		return false
	}
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	now := time.Now().Unix()
	cooldown := rtCfg().ProxyCooldownMin
	for _, p := range proxyCache {
		if p.ID == id {
			return proxyUsable(p, now, cooldown)
		}
	}
	return false
}

// proxyURLByID gets a proxy URL by id, returning an empty string if not found (direct).
func proxyURLByID(id int64) string {
	if id <= 0 {
		return ""
	}
	proxyMu.RLock()
	defer proxyMu.RUnlock()
	for _, p := range proxyCache {
		if p.ID == id {
			return p.URL
		}
	}
	return ""
}
