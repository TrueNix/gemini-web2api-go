package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// keyCookieWants are the key items to check for judging whether a cookie was
// "copied in full".
//
// Packet capture shows the browser sends 30 cookies to gemini.google.com each
// time, of which 16 are login-state items sent on every request. We only pick the
// few that best reflect "copied in full or not" for display; this does not mean
// the others are unimportant -- we forward the whole string as-is, and one missing
// is one less sent.
var keyCookieWants = []string{"SID", "HSID", "SSID", "APISID", "SAPISID",
	"__Secure-1PSID", "__Secure-1PSIDTS", "__Secure-1PAPISID", "__Secure-1PSIDCC", "OSID"}

// cookieAcctView is a redacted view of an account: **does not contain the full
// cookie value**, only returns a status summary. There is no need to send
// credentials back from the server to the browser again (same principle as the
// old handleAdminCookie).
func cookieAcctView(a CookieAccount) map[string]interface{} {
	names := cookieNames(a.Cookie)
	nameSet := map[string]bool{}
	for _, n := range names {
		nameSet[n] = true
	}
	var key []string
	for _, w := range keyCookieWants {
		if nameSet[w] {
			key = append(key, w)
		}
	}
	tail := ""
	if s := extractSAPISID(a.Cookie); len(s) >= 4 {
		tail = s[len(s)-4:]
	}
	// health is a derived health status used for red-flagging in the panel (#18).
	// The criterion is fail_count: markAccountResult clears it to zero on success
	// and only +1 on failure, and only 401/403 counts as a failure (see
	// markCookieByStatus), so fail_count>0 means "auth is currently failing" =
	// the cookie has most likely expired; flag it red to prompt re-import.
	//   dead     auth currently failing (red) -- whether enabled or auto-disabled, as long as fail_count>0
	//   disabled manually disabled by the user with no failure record (gray)
	//   unknown  never successfully used/checked yet (pending check)
	//   ok       in use, no failures (green)
	health := "ok"
	switch {
	case a.FailCount > 0:
		health = "dead"
	case a.Status != "enabled":
		health = "disabled"
	case a.LastOkAt == 0:
		health = "unknown"
	}
	return map[string]interface{}{
		"id":           a.ID,
		"label":        a.Label,
		"status":       a.Status,
		"health":       health,
		"note":         a.Note,
		"created_at":   a.CreatedAt,
		"last_used_at": a.LastUsedAt,
		"last_ok_at":   a.LastOkAt,
		"last_error":   a.LastError,
		"fail_count":   a.FailCount,
		"cookie_count": len(names),
		"key_cookies":  key,
		"sapisid_tail": tail,
		"has_1psidts":  nameSet["__Secure-1PSIDTS"],
		"has_osid":     nameSet["OSID"],
		"proxy_id":     a.ProxyID,
		"proxy_name":   proxyNameByID(a.ProxyID),
		"authuser":     a.AuthUser,
	}
}

// handleAdminCookies — GET lists the pool / POST adds one.
func handleAdminCookies(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		accts := accountList()
		items := make([]map[string]interface{}, 0, len(accts))
		for _, a := range accts {
			items = append(items, cookieAcctView(a))
		}
		total, enabled := accountCount()
		writeJSON(w, 200, map[string]interface{}{
			"items": items, "total": total, "enabled": enabled,
		})
	case http.MethodPost:
		var p struct {
			Label  string `json:"label"`
			Cookie string `json:"cookie"`
			Note   string `json:"note"`
			// Account index for multi-account browser login (/u/N); omitted = 0
			AuthUser int `json:"authuser"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &p); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad json"})
			return
		}
		// Validate before inserting, to avoid inserting a half-baked row with an invalid index
		if p.AuthUser < 0 || p.AuthUser > maxAuthUser {
			writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("authuser must be between 0..%d", maxAuthUser)})
			return
		}
		id, err := accountAdd(p.Label, p.Cookie, p.Note)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if p.AuthUser != 0 {
			if err := accountSetAuthUser(id, p.AuthUser); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
		}
		logf("[cookies] added account #%d label=%q authuser=%d", id, strings.TrimSpace(p.Label), p.AuthUser)
		writeJSON(w, 200, map[string]interface{}{"id": id})
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

// handleAdminCookieItem — /admin/api/cookies/{id}[/toggle]
//
//	DELETE          delete
//	POST .../toggle flip enabled/disabled
//	PATCH           change label / note / status
func handleAdminCookieItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/admin/api/cookies/")
	parts := strings.Split(rest, "/")
	if len(parts) < 1 || parts[0] == "" {
		writeJSON(w, 404, map[string]string{"error": "missing id"})
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad id"})
		return
	}
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	switch r.Method {
	case http.MethodDelete:
		if err := accountDelete(id); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		logf("[cookies] deleted account #%d", id)
		writeJSON(w, 200, map[string]bool{"ok": true})
	case http.MethodPost:
		if action == "rotate" {
			for _, a := range accountList() {
				if a.ID == id {
					iv, names, err := rotateAccount(a)
					if err != nil {
						writeJSON(w, 200, map[string]interface{}{"ok": false, "detail": err.Error()})
						return
					}
					detail := "keep-alive succeeded"
					if len(names) > 0 {
						detail = "keep-alive succeeded, refreshed " + strings.Join(names, ", ")
					}
					writeJSON(w, 200, map[string]interface{}{
						"ok": true, "detail": detail, "refreshed": names, "next_sec": int(iv.Seconds())})
					return
				}
			}
			writeJSON(w, 404, map[string]string{"error": "account not found"})
			return
		}
		if action == "check" {
			for _, a := range accountList() {
				if a.ID == id {
					writeJSON(w, 200, checkAccountCookie(a))
					return
				}
			}
			writeJSON(w, 404, map[string]string{"error": "account not found"})
			return
		}
		if action != "toggle" {
			writeJSON(w, 400, map[string]string{"error": "unknown action"})
			return
		}
		cur := ""
		for _, a := range accountList() {
			if a.ID == id {
				cur = a.Status
				break
			}
		}
		next := "enabled"
		if cur == "enabled" {
			next = "disabled"
		}
		if err := accountSetStatus(id, next); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"status": next})
	case http.MethodPatch:
		var p struct {
			Label    *string `json:"label"`
			Note     *string `json:"note"`
			Status   *string `json:"status"`
			AuthUser *int    `json:"authuser"`
			// ProxyID 手动指定绑定的出口（#80），0 = 清掉绑定，下次用到哪个出口再自动绑。
			ProxyID *int64 `json:"proxy_id"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &p); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad json"})
			return
		}
		if p.ProxyID != nil {
			if *p.ProxyID < 0 || (*p.ProxyID > 0 && !proxyExists(*p.ProxyID)) {
				writeJSON(w, 400, map[string]string{"error": "proxy not found"})
				return
			}
			bindAccountProxy(id, *p.ProxyID)
		}
		if p.AuthUser != nil {
			if err := accountSetAuthUser(id, *p.AuthUser); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
		}
		if p.Status != nil {
			if err := accountSetStatus(id, *p.Status); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
		}
		if p.Label != nil || p.Note != nil {
			// Only change the fields that were sent: unsent ones keep the current value.
			var curLabel, curNote string
			for _, a := range accountList() {
				if a.ID == id {
					curLabel, curNote = a.Label, a.Note
					break
				}
			}
			if p.Label != nil {
				curLabel = *p.Label
			}
			if p.Note != nil {
				curNote = *p.Note
			}
			if err := accountUpdateMeta(id, curLabel, curNote); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

// handleAdminCookieSync — POST /admin/api/cookies/sync，给浏览器扩展定时推 cookie。
//
// body: {"label":"me@gmail.com","authuser":0,"cookie":<串或扩展导出的 JSON 数组>}
// cookie 字段可以是字符串，也可以直接是 JSON 数组/对象（扩展里省得再 stringify 一层）。
// 鉴权跟其它 admin 接口一样，扩展用 Authorization: Bearer <admin_token>。
func handleAdminCookieSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad body"})
		return
	}
	var p struct {
		Label    string          `json:"label"`
		AuthUser int             `json:"authuser"`
		Cookie   json.RawMessage `json:"cookie"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	cookie := strings.TrimSpace(string(p.Cookie))
	var s string
	if json.Unmarshal(p.Cookie, &s) == nil {
		cookie = s
	}
	if cookie == "" || cookie == "null" {
		writeJSON(w, 400, map[string]string{"error": "cookie 不能为空"})
		return
	}
	res, err := accountSync(p.Label, p.AuthUser, cookie)
	if err != nil {
		writeJSON(w, 400, map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	msg := map[string]string{
		"added":     "已新建账号 #%d",
		"updated":   "已更新账号 #%d",
		"unchanged": "账号 #%d 的 cookie 没有变化",
	}[res.Action]
	if res.Action != "unchanged" {
		logf("[cookies] 扩展同步：账号 #%d %s label=%q authuser=%d", res.ID, res.Action, strings.TrimSpace(p.Label), p.AuthUser)
	}
	writeJSON(w, 200, map[string]interface{}{
		"success": true, "id": res.ID, "action": res.Action,
		"message": fmt.Sprintf(msg, res.ID),
	})
}
