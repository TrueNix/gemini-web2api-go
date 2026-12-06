package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CookieAccount is one row in the cookie pool: a Google logged-in account.
type CookieAccount struct {
	ID         int64  `json:"id"`
	Label      string `json:"label"`
	Cookie     string `json:"cookie"` // full string; the API layer masks it as needed before returning
	Status     string `json:"status"`
	Note       string `json:"note"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt int64  `json:"last_used_at"`
	LastOkAt   int64  `json:"last_ok_at"`
	LastError  string `json:"last_error"`
	FailCount  int64  `json:"fail_count"`
	ProxyID    int64  `json:"proxy_id"` // bound exit, 0 = not bound yet
	// AuthUser is the account index when several accounts are logged in one browser:
	// a single cookie string holds several accounts, and the request path must carry
	// /u/N to land on the Nth account; 0 = the default account (bare path).
	AuthUser int `json:"authuser"`
}

// splitCookiePairs splits "k=v; k=v" into key-value pairs.
//
// Split on ";" and TrimSpace each piece, not on "; ": strings copied from DevTools
// don't always include the space, and splitting on "; " would treat "SID=a;SAPISID=b"
// as a single key -- then extractSAPISID gets no value, no Authorization header is
// sent, the upstream treats the request as anonymous, and the user never notices.
//
// Values may contain "=" (base64 padding), so split only at the first equals sign.
func splitCookiePairs(cookie string) [][2]string {
	var out [][2]string
	for _, p := range strings.Split(cookie, ";") {
		p = strings.TrimSpace(p)
		if i := strings.Index(p, "="); i > 0 {
			out = append(out, [2]string{p[:i], p[i+1:]})
		}
	}
	return out
}

// cookieValue reads the value of the named cookie from a full cookie string, empty if absent.
func cookieValue(cookie, name string) string {
	for _, kv := range splitCookiePairs(cookie) {
		if kv[0] == name {
			return kv[1]
		}
	}
	return ""
}

// extractSAPISID reads the SAPISID value from a full cookie string, empty if absent.
func extractSAPISID(cookie string) string {
	return cookieValue(cookie, "SAPISID")
}

// cookieSubset keeps only the named items, in the original order. When refreshing
// 1PSIDTS you must not send the whole string: in practice, carrying extra Chrome DBSC
// or other-host cookies makes RotateCookies return 401.
func cookieSubset(cookie string, names []string) string {
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	var parts []string
	seen := map[string]bool{}
	for _, kv := range splitCookiePairs(cookie) {
		if !want[kv[0]] || kv[1] == "" || seen[kv[0]] {
			continue
		}
		seen[kv[0]] = true
		parts = append(parts, kv[0]+"="+kv[1])
	}
	return strings.Join(parts, "; ")
}

// cookieNames returns all cookie names present in the string (order preserved), for the UI.
func cookieNames(cookie string) []string {
	var names []string
	for _, kv := range splitCookiePairs(cookie) {
		names = append(names, kv[0])
	}
	return names
}

func hasCookieName(cookie, name string) bool {
	for _, n := range cookieNames(cookie) {
		if n == name {
			return true
		}
	}
	return false
}

// warnMissingOSID only logs, it does not block. Judgement (measured 2026-11-21): dropping OSID
// makes /app 302 to ServiceLogin?osid=1; with it the request returns 200. Only verified on one
// account, so this is not a hard block, to avoid rejecting an account that still works.
func warnMissingOSID(label, cookie string) {
	if hasCookieName(cookie, "OSID") {
		return
	}
	logf("[cookie] %s has no OSID; gemini.google.com will redirect to the login page. Re-export the cookie on a gemini.google.com page", label)
}

// accountAdd inserts one row into the pool. The cookie must yield a non-empty SAPISID.
// This is the manual add path from the panel/API, where the user sees the error on the
// spot, so rejecting is the right call.
//
// The test is **whether a value can be read**, not "whether the string contains SAPISID":
// the latter would let an unfilled per-field template (keys present, all values empty)
// into the pool, stored as a whole JSON blob, doomed to fail every time its turn comes.
func accountAdd(label, cookie, note string) (int64, error) {
	c, ok := normalizeCookie(cookie, "manually added cookie")
	if !ok {
		return 0, fmt.Errorf("cookie parse failed: neither a \"k=v; k=v\" string nor recognizable JSON")
	}
	if extractSAPISID(c) == "" {
		return 0, fmt.Errorf("cookie has no SAPISID, likely not copied in full (need the full cookie from gemini.google.com, at least SID / HSID / SSID / APISID / SAPISID / __Secure-1PSID)")
	}
	warnMissingOSID(label, c)
	return accountInsert(label, c, note)
}

// accountAdopt is only for importing existing config at startup: **no SAPISID check**.
//
// The principle is "an upgrade must not change the usability of a user's existing config".
// A cookie missing SAPISID was sent as-is in the Cookie header in the old version (it just
// couldn't compute the SAPISIDHASH auth header), and whether it works is up to the upstream --
// it shouldn't be blocked by a validation we newly added during an upgrade, silently falling
// back to anonymous. Only warn; the health status is shown faithfully in the panel.
func accountAdopt(label, cookie, note string) (int64, error) {
	cookie, ok := normalizeCookie(cookie, label)
	if !ok {
		return 0, fmt.Errorf("cookie parse failed")
	}
	if extractSAPISID(cookie) == "" {
		logf("[cookie] %s has no SAPISID, can't compute the SAPISIDHASH auth header, may be treated as anonymous; "+
			"imported as-is, please verify in the admin panel", label)
	}
	warnMissingOSID(label, cookie)
	return accountInsert(label, cookie, note)
}

func accountInsert(label, cookie, note string) (int64, error) {
	cookie = strings.TrimSpace(cookie)
	if cookie == "" {
		return 0, fmt.Errorf("cookie must not be empty")
	}
	return insertID(
		`INSERT INTO accounts(label, cookie, status, note, created_at) VALUES (?,?,?,?,?)`,
		strings.TrimSpace(label), cookie, "enabled", strings.TrimSpace(note), time.Now().Unix())
}

// accountList returns all accounts in the pool, ordered by id ascending.
func accountList() []CookieAccount {
	rows, err := getDB().Query(
		`SELECT id, label, cookie, status, note, created_at, last_used_at, last_ok_at, last_error, fail_count, proxy_id, authuser
		 FROM accounts ORDER BY id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []CookieAccount
	for rows.Next() {
		var a CookieAccount
		if err := rows.Scan(&a.ID, &a.Label, &a.Cookie, &a.Status, &a.Note,
			&a.CreatedAt, &a.LastUsedAt, &a.LastOkAt, &a.LastError, &a.FailCount, &a.ProxyID, &a.AuthUser); err != nil {
			continue
		}
		out = append(out, a)
	}
	return out
}

// accountByID fetches one row by id, nil if not found.
//
// Rotation writes the new cookie back to the DB, and subsequent requests must use
// **the DB copy** -- the CookieAccount in hand is a snapshot from before rotation, and
// reusing it throws away the value just refreshed.
func accountByID(id int64) *CookieAccount {
	var a CookieAccount
	err := getDB().QueryRow(
		`SELECT id, label, cookie, status, note, created_at, last_used_at, last_ok_at, last_error, fail_count, proxy_id, authuser
		 FROM accounts WHERE id=?`, id).
		Scan(&a.ID, &a.Label, &a.Cookie, &a.Status, &a.Note,
			&a.CreatedAt, &a.LastUsedAt, &a.LastOkAt, &a.LastError, &a.FailCount, &a.ProxyID, &a.AuthUser)
	if err != nil {
		return nil
	}
	return &a
}

// accountDelete deletes one row.
func accountDelete(id int64) error {
	_, err := getDB().Exec(`DELETE FROM accounts WHERE id=?`, id)
	return err
}

// accountSetStatus changes the status (enabled / disabled).
func accountSetStatus(id int64, status string) error {
	if status != "enabled" && status != "disabled" {
		return fmt.Errorf("invalid status %q", status)
	}
	_, err := getDB().Exec(`UPDATE accounts SET status=? WHERE id=?`, status, id)
	return err
}

// accountUpdateMeta changes label / note (leaves the cookie itself untouched).
func accountUpdateMeta(id int64, label, note string) error {
	_, err := getDB().Exec(`UPDATE accounts SET label=?, note=? WHERE id=?`,
		strings.TrimSpace(label), strings.TrimSpace(note), id)
	return err
}

// maxAuthUser is the upper bound of the account index. Google allows at most 10 accounts
// logged in one browser at once, indices 0..9.
const maxAuthUser = 9

// accountSetAuthUser changes the account index (the N in /u/N).
func accountSetAuthUser(id int64, n int) error {
	if n < 0 || n > maxAuthUser {
		return fmt.Errorf("authuser must be between 0..%d, got %d", maxAuthUser, n)
	}
	_, err := getDB().Exec(`UPDATE accounts SET authuser=? WHERE id=?`, n, id)
	return err
}

// accountCount returns (total, enabled count).
func accountCount() (int, int) {
	var total, enabled int
	_ = getDB().QueryRow(`SELECT COUNT(*), SUM(CASE WHEN status='enabled' THEN 1 ELSE 0 END) FROM accounts`).
		Scan(&total, &enabled)
	return total, enabled
}

// Keys in kv that record migration/seeding state.
const (
	kvLegacyCookieDone = "legacy_single_cookie_migrated"
	kvSeededCookieID   = "seeded_cookie_id"
	kvSeededCookieVal  = "seeded_cookie_value"
)

// seedCookiesFromConfig merges the startup flag and the legacy single cookie into the pool.
//
// Cookies used to have two entry points too: the cookie pool, and the single-cookie input
// on the Settings page used only when the pool is empty (value stored in kv's google_cookie,
// or from --cookie-file). Same flaw as the static proxy -- the single-cookie path returns
// account ID 0, and markAccountResult returns immediately on id<=0, so **no health status
// is written at all**: fail_count stays 0, last_ok_at stays empty, and there is no rotation.
//
//   - kv's google_cookie: one-time migration, marked "done" with a separate flag, original value untouched
//   - cfg.CookieFile (--cookie-file): declarative follow, replaces the same record when the content changes
func seedCookiesFromConfig() {
	migrateLegacyCookie()
	syncSeededCookieFile()
}

// migrateLegacyCookie moves the legacy single cookie in kv into the pool, once.
// Three safety rules: go through accountAdopt with no SAPISID check (the old path didn't
// validate, and an upgrade shouldn't change usability); mark done only after a successful
// insert; don't touch the original value in kv (so a rollback to the old version still works).
func migrateLegacyCookie() {
	if kvGet(kvLegacyCookieDone) == "1" {
		return
	}
	raw := strings.TrimSpace(kvGet("google_cookie"))
	if raw == "" {
		_ = kvSet(kvLegacyCookieDone, "1")
		return
	}
	cookie, ok := normalizeCookie(raw, "Settings-page single cookie")
	if !ok {
		return
	}
	if !poolHasCookie(cookie) {
		if _, err := accountAdopt("legacy single cookie", cookie, "migrated from Settings page"); err != nil {
			logf("[cookie] failed to migrate the Settings-page single cookie into the pool, keeping original value, will retry next startup: %v", err)
			return
		}
		logf("[cookie] Settings-page single cookie migrated into the cookie pool")
	}
	_ = kvSet(kvLegacyCookieDone, "1")
}

// syncSeededCookieFile keeps one pool record in sync with --cookie-file.
//
// Same approach as --proxy: when the file content changes, withdraw the old record and
// create a new one rather than adding another. Dedup by content doesn't stop this --
// a deployment that rotates cookie.txt periodically would pile up dead cookies in the pool
// one after another, still enabled, still in rotation, so one in every N requests is doomed
// to fail. When the content is unchanged, don't touch the pool at all; add/edit/disable
// in the panel takes precedence.
func syncSeededCookieFile() {
	var cur string
	if cfg.CookieFile != "" {
		data, err := os.ReadFile(cfg.CookieFile)
		if err != nil {
			// If unreadable, treat it as never configured: better to keep the status quo
			// than to withdraw a cookie the user is actively using just because a container
			// forgot to mount a volume.
			logf("[cookie] can't read --cookie-file %s, pool left unchanged: %v", cfg.CookieFile, err)
			return
		}
		cur = strings.TrimSpace(string(data))
	}
	if cur != "" {
		if c, ok := normalizeCookie(cur, "--cookie-file"); ok {
			cur = c
		} else {
			return
		}
	}

	prev := kvGet(kvSeededCookieVal)
	if cur == prev {
		return
	}
	dropSeededCookie(prev)
	if cur == "" {
		_ = kvSet(kvSeededCookieVal, "")
		_ = kvSet(kvSeededCookieID, "")
		logf("[cookie] --cookie-file removed, its pool record withdrawn as well")
		return
	}
	if poolHasCookie(cur) {
		_ = kvSet(kvSeededCookieVal, cur)
		_ = kvSet(kvSeededCookieID, "")
		return
	}
	id, err := accountAdopt("cookie-file", cur, "from --cookie-file")
	if err != nil {
		logf("[cookie] --cookie-file failed to enter the pool: %v", err)
		return
	}
	_ = kvSet(kvSeededCookieVal, cur)
	_ = kvSet(kvSeededCookieID, strconv.FormatInt(id, 10))
	logf("[cookie] --cookie-file cookie added to the cookie pool")
}

// dropSeededCookie withdraws the record created last time by --cookie-file.
// Delete only while the content is still the one we wrote -- if the user edited it in the
// panel, that means they took over.
func dropSeededCookie(prevCookie string) {
	idStr := kvGet(kvSeededCookieID)
	if idStr == "" || prevCookie == "" {
		return
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		return
	}
	for _, a := range accountList() {
		if a.ID == id {
			if a.Cookie == prevCookie {
				if err := accountDelete(id); err != nil {
					logf("[cookie] failed to withdraw the old --cookie-file record: %v", err)
				}
			}
			return
		}
	}
}

// The cookies listed by the panel's per-field entry mode, which is also the fixed order
// when assembling the string. The order must be deterministic: if the same cookie produces
// two different strings because of differing key order, dedup-by-content breaks.
var cookieTemplateOrder = []string{
	"SID", "HSID", "SSID", "APISID", "SAPISID", "__Secure-1PSID", "__Secure-1PSIDTS",
	"OSID",
}

// normalizeCookie normalizes various input shapes into the bare "k=v; k=v" string the pool wants.
//
// 吃这几种：
//   - 裸串，原样返回
//   - 旧单 cookie 路径的 {"cookie":"k=v; k=v","sapisid":"..."}
//   - 名字→值的对象 {"SID":"a","SAPISID":"b",...}
//   - 浏览器扩展导出的数组 [{"name":"SID","value":"a","domain":".google.com"},...]
//     以及 Playwright storageState {"cookies":[...]}，按 domain 过滤到 gemini.google.com
//
// Without normalizing, the pool would store a whole JSON blob, and SAPISID extraction and
// later requests would all be wrong.
func normalizeCookie(raw, who string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "[") {
		var arr []cookieJSONEntry
		if err := json.Unmarshal([]byte(raw), &arr); err != nil {
			logf("[cookie] %s 是 JSON 数组但解析失败，跳过: %v", who, err)
			return "", false
		}
		return joinCookieEntries(arr, who)
	}
	if !strings.HasPrefix(raw, "{") {
		return raw, true
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		logf("[cookie] %s is JSON but failed to parse, skipping: %v", who, err)
		return "", false
	}
	// Playwright / Puppeteer 的 storageState：{"cookies":[{name,value,domain}...], "origins":[...]}
	if _, ok := m["cookies"].([]interface{}); ok {
		var st struct {
			Cookies []cookieJSONEntry `json:"cookies"`
		}
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			logf("[cookie] %s 的 cookies 数组解析失败，跳过: %v", who, err)
			return "", false
		}
		return joinCookieEntries(st.Cookies, who)
	}
	if c, ok := m["cookie"].(string); ok && strings.TrimSpace(c) != "" {
		return strings.TrimSpace(c), true
	}

	str := func(k string) string {
		s, _ := m[k].(string)
		return strings.TrimSpace(s)
	}
	var parts []string
	inTemplate := map[string]bool{}
	for _, k := range cookieTemplateOrder {
		inTemplate[k] = true
		if v := str(k); v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	// Extra items the user copied from DevTools must not be dropped; append them after the
	// template fields, sorted by name.
	var extra []string
	for k := range m {
		if !inTemplate[k] && k != "sapisid" && str(k) != "" {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		parts = append(parts, k+"="+str(k))
	}
	if len(parts) == 0 {
		logf("[cookie] %s is JSON but has no non-empty values, skipping", who)
		return "", false
	}
	return strings.Join(parts, "; "), true
}

// cookieJSONEntry 是浏览器扩展（Cookie-Editor / EditThisCookie / Get cookies.txt 的 JSON 版）
// 和 Playwright storageState 导出的单条 cookie。只用得到这三个字段。
type cookieJSONEntry struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Domain string `json:"domain"`
}

// cookieTargetHost 是这些 cookie 最终要发往的主机，用来按 domain 过滤导出文件。
const cookieTargetHost = "gemini.google.com"

// cookieDomainMatches 按 RFC 6265 的 domain-match 规则判断这条 cookie 浏览器会不会发给
// gemini.google.com。导出"全部 cookie"时会混进 youtube.com、accounts.google.com 之类的，
// 那些不该进串里——尤其 accounts.google.com 也有一个 OSID，混进来会顶掉真正的那个。
// domain 为空（有些导出不带）就当匹配。
func cookieDomainMatches(domain string) bool {
	d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(domain), "."))
	if d == "" {
		return true
	}
	return d == cookieTargetHost || strings.HasSuffix(cookieTargetHost, "."+d)
}

// joinCookieEntries 把导出的 cookie 数组拼成 "k=v; k=v"。保留导出里的原始顺序（接近浏览器
// 实际发送的顺序）；同名的按 domain 更具体的那条为准——host-only 的 gemini.google.com
// 优先于 .google.com。
func joinCookieEntries(arr []cookieJSONEntry, who string) (string, bool) {
	type kept struct {
		value  string
		domLen int
	}
	var order []string
	byName := map[string]kept{}
	for _, e := range arr {
		name := strings.TrimSpace(e.Name)
		val := strings.TrimSpace(e.Value)
		if name == "" || val == "" || !cookieDomainMatches(e.Domain) {
			continue
		}
		dl := len(strings.TrimPrefix(strings.TrimSpace(e.Domain), "."))
		if prev, ok := byName[name]; ok {
			if dl > prev.domLen {
				byName[name] = kept{val, dl}
			}
			continue
		}
		order = append(order, name)
		byName[name] = kept{val, dl}
	}
	if len(order) == 0 {
		logf("[cookie] %s 是 cookie 数组但没有发往 %s 的有效项，跳过", who, cookieTargetHost)
		return "", false
	}
	parts := make([]string, 0, len(order))
	for _, n := range order {
		parts = append(parts, n+"="+byName[n].value)
	}
	return strings.Join(parts, "; "), true
}

func poolHasCookie(cookie string) bool {
	for _, a := range accountList() {
		if a.Cookie == cookie {
			return true
		}
	}
	return false
}

// pickMu makes "SELECT the least-recently-used account + UPDATE to mark it just used" atomic.
// Without the lock, two concurrent requests would SELECT the same "least recently used"
// account and each UPDATE it, so both use it at the same instant and rotation is useless
// (a known defect noted in CLAUDE.md). One in-process lock is enough -- the rate limiter,
// rotation scheduler, and proxy pool are all in-process state, this proxy is inherently
// single-instance, and there is no cross-process concurrent picking; so there is no need
// for a cross-dialect transaction/row lock (sqlite has no FOR UPDATE, mysql has no RETURNING,
// that path is all dialect branches). Picking is just one very fast SELECT+UPDATE, and the
// contention from serializing it is negligible.
var pickMu sync.Mutex

// pickCookieAccount picks an enabled account from the pool, oldest last_used_at first,
// and immediately records last_used_at as now (so someone else is next). Empty pool
// returns (nil,false).
func pickCookieAccount() (*CookieAccount, bool) {
	return pickCookieAccountExcept(nil)
}

// pickCookieAccountExcept is the same, but skips accounts already tried this time.
//
// Why it exists: one dead cookie shouldn't fail the whole request. With 2 accounts in the
// pool and 1 broken, rotation makes roughly half the requests hit the broken one -- which
// looks like "the success rate is inexplicably low", and every failure looks like an
// upstream problem.
func pickCookieAccountExcept(skip map[int64]bool) (*CookieAccount, bool) {
	pickMu.Lock()
	defer pickMu.Unlock()
	// Healthy accounts come first; equally healthy ones rotate by least-recently-used.
	//
	// Without this ordering, a broken account would get its turn on equal footing with a
	// good one, and when a broken one is picked it has no bound exit, so the exit is chosen
	// with "no preference"; by the time we switch to a good account, the exit is already
	// fixed -- so the good account's exit stickiness gets skewed by the broken one. In
	// practice, with 1 good and 2 broken, the exit splits evenly across the two proxies.
	rows, err := getDB().Query(
		`SELECT id, label, cookie, status, note, created_at, last_used_at, last_ok_at, last_error, fail_count, proxy_id, authuser
		 FROM accounts WHERE status='enabled' ORDER BY fail_count ASC, last_used_at ASC, id ASC`)
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	for rows.Next() {
		var a CookieAccount
		if err := rows.Scan(&a.ID, &a.Label, &a.Cookie, &a.Status, &a.Note,
			&a.CreatedAt, &a.LastUsedAt, &a.LastOkAt, &a.LastError, &a.FailCount, &a.ProxyID, &a.AuthUser); err != nil {
			continue
		}
		if skip[a.ID] {
			continue
		}
		_, _ = getDB().Exec(`UPDATE accounts SET last_used_at=? WHERE id=?`, time.Now().Unix(), a.ID)
		return &a, true
	}
	return nil, false
}

// markCookieByStatus writes cookie health back based on the upstream response.
//
// Only an explicit auth failure (401/403) counts as the cookie's fault. Network errors,
// proxy failures, and 302 -> sorry (IP blocked by Google) are all excluded -- in practice
// the residential-proxy exit degradation rate is as high as 75%, and counting those into
// fail_count would turn it into proxy noise, wrongly marking a good cookie as "the most failed".
//
// statusCode 0 means no response was received at all (network-layer failure).
func markCookieByStatus(id int64, statusCode int, errStr string) {
	switch {
	case statusCode == 200:
		markAccountResult(id, true, "")
	case statusCode == 401 || statusCode == 403:
		markAccountResult(id, false, errStr)
	default:
		// Otherwise it's not the cookie's fault; leave its health untouched.
	}
}

// markAccountResult writes the result back after a request: on success, zero fail_count
// and record last_ok_at; on failure, increment fail_count and record last_error.
//
// Note that last_ok_at means "a request involving this cookie succeeded", which **is not
// the same as "the cookie is still valid"**: once a cookie expires, Gemini doesn't error,
// it just treats you as anonymous, and plain-text requests still return 200. To truly test
// validity, the easiest check is to request gemini-4-hydrogen: with a valid cookie the
// server reports "4 Hydrogen", and when invalid it silently downgrades to 3.5 Flash-Lite.
// (In xsrf.go, if the page has no SNlM0e when fetching the token, the cookie is also judged
// invalid on the spot.)
func markAccountResult(id int64, ok bool, errStr string) {
	if id <= 0 {
		return
	}
	if ok {
		_, _ = getDB().Exec(
			`UPDATE accounts SET last_ok_at=?, fail_count=0, last_error='' WHERE id=?`,
			time.Now().Unix(), id)
		return
	}
	_, _ = getDB().Exec(
		`UPDATE accounts SET fail_count=fail_count+1, last_error=? WHERE id=?`,
		truncate(errStr, 200), id)
	autoDisableIfDead(id)
}

// maxCookieAuthFailures is how many consecutive auth failures auto-disable an account.
//
// Only 401/403 increment fail_count (see markCookieByStatus); network errors and Google
// blocks don't count, so 3 in a row basically means the cookie is really gone. Use 3 not 1:
// occasional XSRF page flakiness also takes this path, and disabling on a single one would
// wrongly penalize a good account.
const maxCookieAuthFailures = 3

// autoDisableIfDead disables an account that has failed consecutively to the limit.
//
// Why auto-disable: picking is `ORDER BY fail_count ASC` -- broken accounts sort last, but
// **when only broken accounts remain in the pool one is still picked**, so every request
// has to try it before reaching the error. And fail_count is only cleared on success, so a
// dead account never recovers on its own, which means every request pays one XSRF round trip
// for it.
//
// Disable rather than delete: the cookie is user-imported data, and the judgment can be
// wrong (for example, an exit blocked repeatedly can also look like an auth failure), so
// keep it and let the user see it in the panel and decide.
func autoDisableIfDead(id int64) {
	var fails int64
	var status string
	err := getDB().QueryRow(`SELECT fail_count, status FROM accounts WHERE id=?`, id).
		Scan(&fails, &status)
	if err != nil || status != "enabled" || fails < maxCookieAuthFailures {
		return
	}
	if _, err := getDB().Exec(
		`UPDATE accounts SET status='disabled' WHERE id=? AND status='enabled'`, id); err == nil {
		logf("[cookie] account #%d failed auth %d times in a row, auto-disabled", id, fails)
	}
}

// CookieCheck is the result of one cookie validity check.
type CookieCheck struct {
	OK        bool   `json:"ok"`
	Detail    string `json:"detail"`
	ProxyName string `json:"proxy_name"`
	TookMs    int64  `json:"took_ms"`
}

// checkAccountCookie determines whether a cookie still has a logged-in session.
//
// The test is whether the /app page contains SNlM0e: when a cookie is invalid Gemini
// doesn't error, it just treats you as anonymous, and plain-text requests still return 200
// -- so "request succeeded" can't be used as the validity test. No SNlM0e on this page
// means the server didn't recognize the logged-in session.
//
// Only fetches the page; sends no conversation and consumes no generation quota.
func checkAccountCookie(a CookieAccount) CookieCheck {
	t0 := time.Now()
	picked, ok, err := acquireSlot(a.ProxyID)
	if !ok {
		return CookieCheck{Detail: "cannot get an exit: " + err.Error()}
	}
	defer releaseSlot(picked.ID)
	proxyURL := picked.URL
	name := picked.Name
	if name == "" {
		name = "direct"
	}

	// Invalidate the cache first, otherwise we might get a stale conclusion from a few
	// minutes ago and the check would be meaningless.
	invalidateXSRF(a.Cookie)
	_, err = getXSRF(a.Cookie, a.AuthUser, proxyURL)
	took := time.Since(t0).Milliseconds()
	if err != nil {
		// A dropped network or a block isn't the cookie's fault; leave health untouched
		// (and don't count it as success).
		if xsrfErrBlamesCookie(err) {
			markAccountResult(a.ID, false, err.Error())
		}
		return CookieCheck{Detail: explainCookieFailure(err), ProxyName: name, TookMs: took}
	}
	markAccountResult(a.ID, true, "")
	detail := "logged-in session valid"
	if extractSAPISID(a.Cookie) == "" {
		detail += ", but missing SAPISID (cannot compute the auth header, some endpoints treated as anonymous)"
	}
	return CookieCheck{OK: true, Detail: detail, ProxyName: name, TookMs: took}
}

// explainCookieFailure translates a low-level error into a conclusion ops can understand.
func explainCookieFailure(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no SNlM0e"):
		return "cookie expired: the page opens but there is no logged-in session, requests will be treated as anonymous"
	// sorry must come before 302: a redirect to /sorry is also a 302, but that's the exit
	// being blocked, not the cookie being invalid.
	case strings.Contains(msg, "HTTP 429"), strings.Contains(msg, "sorry"):
		return "exit is rate-limited upstream, try another proxy (not a cookie problem)"
	case strings.Contains(msg, "missing OSID"):
		return "cookie is missing OSID: gemini.google.com now requires it, re-export the cookies on a gemini.google.com page"
	case strings.Contains(msg, "HTTP 302"):
		return "cookie invalid: redirected to the login page"
	default:
		return "check failed: " + msg
	}
}

// bindAccountProxy remembers the exit this account used this time, to prefer reusing it next.
func bindAccountProxy(accountID, proxyID int64) {
	if accountID <= 0 {
		return
	}
	_, _ = getDB().Exec(`UPDATE accounts SET proxy_id=? WHERE id=?`, proxyID, accountID)
}

// accountDisplayName is the account name shown in the panel/records; uses #id when no label is set.
func accountDisplayName(a *CookieAccount) string {
	if a.Label != "" {
		return a.Label
	}
	return fmt.Sprintf("#%d", a.ID)
}

// mergeSetCookie merges the Set-Cookie headers from a response into the existing cookie string.
//
// The server refreshes SIDCC / __Secure-1PSIDCC / __Secure-3PSIDCC on nearly every response
// (in a 2-hour capture, batchexecute refreshed them 468 times), and the browser takes them
// and sends them back. A client that keeps sending the old values is judged to have an
// expired session -- in practice an account that doesn't merge expires within an hour or two.
//
// Order is preserved and new keys appended at the end: cookie order itself doesn't affect
// semantics, but keeping it stable keeps content-comparison spots like poolHasCookie from
// treating it as a new value every time.
func mergeSetCookie(cookie string, setCookie []string) string {
	if len(setCookie) == 0 {
		return cookie
	}
	updates := map[string]string{}
	for _, sc := range setCookie {
		first := strings.TrimSpace(strings.SplitN(sc, ";", 2)[0])
		i := strings.Index(first, "=")
		if i <= 0 {
			continue
		}
		name, val := first[:i], first[i+1:]
		// A deletion directive (expiry in the past + empty value) must not be written as a new value.
		if val == "" && strings.Contains(strings.ToLower(sc), "expires=thu, 01 jan 1970") {
			continue
		}
		updates[name] = val
	}
	if len(updates) == 0 {
		return cookie
	}
	var parts []string
	seen := map[string]bool{}
	for _, kv := range splitCookiePairs(cookie) {
		seen[kv[0]] = true
		if v, ok := updates[kv[0]]; ok {
			parts = append(parts, kv[0]+"="+v)
			continue
		}
		parts = append(parts, kv[0]+"="+kv[1])
	}
	for name, val := range updates {
		if !seen[name] {
			parts = append(parts, name+"="+val)
		}
	}
	return strings.Join(parts, "; ")
}

// cookieIdentity takes the few items that represent "which account this is".
//
// SAPISID is used to compute the auth header and __Secure-1PSID is the session primary key;
// neither changes on refresh (0 changes in a 2-hour capture -- only the *SIDCC and *SIDTS
// families change). So if they change, this cookie is no longer the original account.
func cookieIdentity(cookie string) string {
	var sapisid, psid string
	for _, kv := range splitCookiePairs(cookie) {
		switch kv[0] {
		case "SAPISID":
			sapisid = kv[1]
		case "__Secure-1PSID":
			psid = kv[1]
		}
	}
	return sapisid + "|" + psid
}

// updateAccountCookie writes the refreshed cookie back to the account.
//
// Compare identity before writing: when merging Set-Cookie, the upstream can in theory swap
// out the entire session (for example, the response carries another account's SID), and
// accepting it wholesale would write account A's credentials into account B's row. After
// that, the account still shows its original label in the panel but actually sends someone
// else's session, and **completely silently**. If the identity doesn't match, don't write,
// and let this refresh be wasted instead.
func updateAccountCookie(id int64, cookie string) {
	if id <= 0 || cookie == "" {
		return
	}
	var cur string
	if err := getDB().QueryRow(`SELECT cookie FROM accounts WHERE id=?`, id).Scan(&cur); err == nil {
		if got, want := cookieIdentity(cookie), cookieIdentity(cur); got != want {
			logf("[cookie] account #%d refresh result identity mismatch, discarded without writing back", id)
			return
		}
	}
	_, _ = getDB().Exec(`UPDATE accounts SET cookie=? WHERE id=?`, cookie, id)
}

// xsrfErrBlamesCookie decides whether a failure to fetch XSRF (fetching /app) is the cookie's fault.
//
// Only these count: the page opened but has no SNlM0e (treated as anonymous), 401/403, and
// a 3xx redirect to accounts.google.com (the login page). Network-layer errors (EOF,
// timeout, proxy unreachable), redirects to /sorry, 429, and 5xx are all exit or upstream
// problems; counting them into fail_count would auto-disable a good account after 3 in a
// row during a network drop or proxy flap.
func xsrfErrBlamesCookie(err error) bool {
	if err == nil {
		return false
	}
	if strings.Contains(err.Error(), "no SNlM0e") {
		return true
	}
	var se *appPageStatusError
	if !errors.As(err, &se) {
		return false
	}
	switch {
	case se.Status == 401 || se.Status == 403:
		return true
	case se.Status >= 300 && se.Status < 400:
		return strings.HasPrefix(se.Location, "accounts.google.com")
	}
	return false
}

// accountSyncResult 是 accountSync 的结果：动作是 added / updated / unchanged。
type accountSyncResult struct {
	ID     int64  `json:"id"`
	Action string `json:"action"`
}

// accountSync 是浏览器扩展定时推 cookie 用的「有就更新、没有就新建」。
//
// 找哪一行，按顺序：
//  1. 同一会话（cookieIdentity：SAPISID + __Secure-1PSID）且同一账号序号 —— 正常的定时刷新
//  2. 同标签（不分大小写、非空）且同一账号序号 —— 用户重新登录过，会话换了但还是这个号
//  3. 都没有就新建
//
// 账号序号必须一起比：同一串 cookie 可以按不同 /u/N 导入成几个号（见面板说明），
// 只比会话会把 /u/1 的刷新写进 /u/0 那行。
//
// 写入时清掉失败计数。被**自动停用**的号（fail_count 到了阈值）一并重新启用——
// 它停用的原因就是 cookie 失效，现在换了新的；用户手动停用的（fail_count 没到阈值）不动。
func accountSync(label string, authuser int, cookie string) (accountSyncResult, error) {
	if authuser < 0 || authuser > maxAuthUser {
		return accountSyncResult{}, fmt.Errorf("账号序号要在 0..%d 之间", maxAuthUser)
	}
	c, ok := normalizeCookie(cookie, "扩展推送的 cookie")
	if !ok {
		return accountSyncResult{}, fmt.Errorf("cookie 解析失败：既不是 \"k=v; k=v\" 串，也不是可识别的 JSON")
	}
	if extractSAPISID(c) == "" {
		return accountSyncResult{}, fmt.Errorf("cookie 里没有 SAPISID，浏览器可能没登录 Google")
	}
	label = strings.TrimSpace(label)
	warnMissingOSID(label, c)

	accts := accountList()
	var hit *CookieAccount
	ident := cookieIdentity(c)
	for i := range accts {
		if accts[i].AuthUser == authuser && cookieIdentity(accts[i].Cookie) == ident {
			hit = &accts[i]
			break
		}
	}
	if hit == nil && label != "" {
		for i := range accts {
			if accts[i].AuthUser == authuser && strings.EqualFold(strings.TrimSpace(accts[i].Label), label) {
				hit = &accts[i]
				break
			}
		}
	}

	if hit == nil {
		id, err := accountInsert(label, c, "由浏览器扩展同步")
		if err != nil {
			return accountSyncResult{}, err
		}
		if authuser != 0 {
			if err := accountSetAuthUser(id, authuser); err != nil {
				return accountSyncResult{}, err
			}
		}
		return accountSyncResult{ID: id, Action: "added"}, nil
	}

	if hit.Cookie == c && hit.FailCount == 0 {
		return accountSyncResult{ID: hit.ID, Action: "unchanged"}, nil
	}
	reenable := hit.Status == "disabled" && hit.FailCount >= maxCookieAuthFailures
	status := hit.Status
	if reenable {
		status = "enabled"
	}
	if _, err := getDB().Exec(
		`UPDATE accounts SET cookie=?, fail_count=0, last_error='', status=? WHERE id=?`,
		c, status, hit.ID); err != nil {
		return accountSyncResult{}, err
	}
	if reenable {
		logf("[cookie] 账号 #%d 收到新 cookie，已从自动停用中恢复", hit.ID)
	}
	return accountSyncResult{ID: hit.ID, Action: "updated"}, nil
}
