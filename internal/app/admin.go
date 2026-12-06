package app

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	sessionCookieName = "gemini_admin_session"
	sessionTTL        = 7 * 24 * time.Hour
)

func newSessionToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// authOK accepts either:
//  1. Cookie gemini_admin_session matching a valid sessions row
//  2. Authorization: Bearer <admin_token>
//  3. ?token=<admin_token> query param (for embedded HTML <a href> use)
func authOK(r *http.Request) bool {
	if cfg.AdminToken == "" {
		return true // unauthenticated mode (only safe behind 127.0.0.1)
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && validSession(c.Value) {
		return true
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		if subtle.ConstantTimeCompare([]byte(h[7:]), []byte(cfg.AdminToken)) == 1 {
			return true
		}
	}
	if t := r.URL.Query().Get("token"); t != "" {
		if subtle.ConstantTimeCompare([]byte(t), []byte(cfg.AdminToken)) == 1 {
			return true
		}
	}
	return false
}

func requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !authOK(r) {
			writeJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad body"})
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	if cfg.AdminToken != "" && subtle.ConstantTimeCompare([]byte(req.Token), []byte(cfg.AdminToken)) != 1 {
		writeJSON(w, 401, map[string]string{"error": "invalid token"})
		return
	}
	tok := newSessionToken()
	createSession(tok, sessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    tok,
		Path:     "/",
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		_, _ = getDB().Exec(`DELETE FROM sessions WHERE token=?`, c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// /admin/api/stats — KPI summary for last N hours (default 24).
func handleAdminStats(w http.ResponseWriter, r *http.Request) {
	hours := atoiDefault(r.URL.Query().Get("hours"), 24)
	since := time.Now().Unix() - int64(hours)*3600

	stats := map[string]interface{}{}

	var total, success, fail int64
	var sumMs, sumPT, sumOT int64
	_ = getDB().QueryRow(`SELECT COUNT(*),
        SUM(CASE WHEN status=200 THEN 1 ELSE 0 END),
        SUM(CASE WHEN status<>200 THEN 1 ELSE 0 END),
        COALESCE(SUM(total_ms),0),
        COALESCE(SUM(prompt_tokens),0),
        COALESCE(SUM(output_tokens),0)
        FROM requests WHERE ts >= ?`, since).Scan(&total, &success, &fail, &sumMs, &sumPT, &sumOT)

	stats["window_hours"] = hours
	stats["total_requests"] = total
	stats["success"] = success
	stats["failures"] = fail
	if total > 0 {
		stats["success_rate"] = float64(success) / float64(total)
		stats["avg_ms"] = sumMs / total
	} else {
		stats["success_rate"] = 0.0
		stats["avg_ms"] = 0
	}
	stats["prompt_tokens"] = sumPT
	stats["output_tokens"] = sumOT
	stats["error_breakdown"] = errorBreakdown(since)

	// per-model breakdown
	rows, _ := getDB().Query(`SELECT model, COUNT(*),
        SUM(CASE WHEN status=200 THEN 1 ELSE 0 END),
        COALESCE(AVG(total_ms),0),
        COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(output_tokens),0)
        FROM requests WHERE ts >= ? GROUP BY model ORDER BY 2 DESC`, since)
	var byModel []map[string]interface{}
	if rows != nil {
		for rows.Next() {
			var m string
			var c, ok int
			var avgMs float64
			var pt, ot int64
			if err := rows.Scan(&m, &c, &ok, &avgMs, &pt, &ot); err == nil {
				byModel = append(byModel, map[string]interface{}{
					"model":         m,
					"requests":      c,
					"success":       ok,
					"avg_ms":        int(avgMs),
					"prompt_tokens": pt,
					"output_tokens": ot,
				})
			}
		}
		rows.Close()
	}
	stats["by_model"] = byModel

	// per-proxy breakdown
	prows, _ := getDB().Query(`SELECT COALESCE(proxy_name,'(direct)') as p, COUNT(*),
        SUM(CASE WHEN status=200 THEN 1 ELSE 0 END),
        COALESCE(AVG(total_ms),0)
        FROM requests WHERE ts >= ? GROUP BY p ORDER BY 2 DESC`, since)
	var byProxy []map[string]interface{}
	if prows != nil {
		for prows.Next() {
			var p string
			var c, ok int
			var avgMs float64
			if err := prows.Scan(&p, &c, &ok, &avgMs); err == nil {
				byProxy = append(byProxy, map[string]interface{}{
					"proxy":    p,
					"requests": c,
					"success":  ok,
					"avg_ms":   int(avgMs),
				})
			}
		}
		prows.Close()
	}
	stats["by_proxy"] = byProxy

	writeJSON(w, 200, stats)
}

// /admin/api/timeseries?range=24h|7d|30d
func handleAdminTimeseries(w http.ResponseWriter, r *http.Request) {
	rng := r.URL.Query().Get("range")
	if rng == "" {
		rng = "24h"
	}
	var bucketSec int64
	var since int64
	now := time.Now().Unix()
	switch rng {
	case "24h":
		bucketSec = 3600
		since = now - 86400
	case "7d":
		bucketSec = 3600
		since = now - 7*86400
	case "30d":
		bucketSec = 86400
		since = now - 30*86400
	default:
		bucketSec = 3600
		since = now - 86400
	}

	var rows interface {
		Close() error
		Next() bool
		Scan(...interface{}) error
	}
	if bucketSec == 86400 {
		// pull from stats_daily
		r2, err := getDB().Query(`SELECT bucket, SUM(requests), SUM(successes), AVG(p50_ms), AVG(p95_ms),
            SUM(prompt_tokens), SUM(output_tokens)
            FROM stats_daily WHERE bucket >= ? GROUP BY bucket ORDER BY bucket`, since)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		rows = r2
	} else if rng == "7d" {
		// stats_hourly
		r2, err := getDB().Query(`SELECT bucket, SUM(requests), SUM(successes), AVG(p50_ms), AVG(p95_ms),
            SUM(prompt_tokens), SUM(output_tokens)
            FROM stats_hourly WHERE bucket >= ? GROUP BY bucket ORDER BY bucket`, since)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		rows = r2
	} else {
		// 24h: live aggregate from raw requests for fresh-out-of-the-oven curve
		r2, err := getDB().Query(`SELECT (ts - ts % 3600) as b,
            COUNT(*),
            SUM(CASE WHEN status=200 THEN 1 ELSE 0 END),
            0, 0,
            COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(output_tokens),0)
            FROM requests WHERE ts >= ? GROUP BY b ORDER BY b`, since)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		rows = r2
	}
	defer rows.Close()

	var series []map[string]interface{}
	for rows.Next() {
		var bucket int64
		var requests, successes int
		var p50, p95 float64
		var pt, ot int64
		if err := rows.Scan(&bucket, &requests, &successes, &p50, &p95, &pt, &ot); err == nil {
			series = append(series, map[string]interface{}{
				"bucket":        bucket,
				"requests":      requests,
				"successes":     successes,
				"p50_ms":        int(p50),
				"p95_ms":        int(p95),
				"prompt_tokens": pt,
				"output_tokens": ot,
			})
		}
	}
	writeJSON(w, 200, map[string]interface{}{"range": rng, "bucket_sec": bucketSec, "series": series})
}

// /admin/api/requests?limit=50&offset=0&model=...&status=...
func handleAdminRequests(w http.ResponseWriter, r *http.Request) {
	limit := atoiDefault(r.URL.Query().Get("limit"), 50)
	if limit > 500 {
		limit = 500
	}
	offset := atoiDefault(r.URL.Query().Get("offset"), 0)
	model := r.URL.Query().Get("model")
	status := r.URL.Query().Get("status")
	clientIP := r.URL.Query().Get("client_ip")

	q := `SELECT id, ts, model, COALESCE(upstream_model,''), COALESCE(proxy_id,0), COALESCE(proxy_name,''),
        COALESCE(account_id,0), COALESCE(account_label,''),
        status, COALESCE(error,''), COALESCE(ttfb_ms,0), total_ms,
        prompt_chars, response_chars, prompt_tokens, output_tokens,
        COALESCE(endpoint,''), stream,
        COALESCE(prompt_body,''), COALESCE(response_body,''), COALESCE(reasoning_body,''),
        COALESCE(client_ip,''), COALESCE(client_port,0), COALESCE(client_ua,''), COALESCE(client_headers,'')
        FROM requests WHERE 1=1`
	args := []interface{}{}
	if model != "" {
		q += " AND model=?"
		args = append(args, model)
	}
	if clientIP != "" {
		q += " AND client_ip=?"
		args = append(args, clientIP)
	}
	if status == "ok" {
		q += " AND status=200"
	} else if status == "fail" {
		q += " AND status<>200"
	}
	q += " ORDER BY id DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := getDB().Query(q, args...)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()

	var list []map[string]interface{}
	for rows.Next() {
		var id, ts, proxyID, acctID, ttfb, totalMs int64
		var model, upstreamModel, proxyName, acctLabel, errStr, endpoint string
		var promptBody, responseBody, reasoningBody string
		var clientIPv, clientUA, clientHeaders string
		var status, promptC, respC, promptT, outT, stream, clientPort int
		if err := rows.Scan(&id, &ts, &model, &upstreamModel, &proxyID, &proxyName,
			&acctID, &acctLabel,
			&status, &errStr, &ttfb, &totalMs,
			&promptC, &respC, &promptT, &outT,
			&endpoint, &stream,
			&promptBody, &responseBody, &reasoningBody,
			&clientIPv, &clientPort, &clientUA, &clientHeaders); err != nil {
			continue
		}
		row := map[string]interface{}{
			"id":             id,
			"ts":             ts,
			"model":          model,
			"upstream_model": upstreamModel,
			"proxy_id":       proxyID,
			"proxy_name":     proxyName,
			"account_id":     acctID,
			"account_label":  acctLabel,
			"status":         status,
			"error":          errStr,
			"ttfb_ms":        ttfb,
			"total_ms":       totalMs,
			"prompt_chars":   promptC,
			"response_chars": respC,
			"prompt_tokens":  promptT,
			"output_tokens":  outT,
			"endpoint":       endpoint,
			"stream":         stream == 1,
		}
		if promptBody != "" {
			row["prompt_body"] = promptBody
		}
		if responseBody != "" {
			row["response_body"] = responseBody
		}
		if reasoningBody != "" {
			row["reasoning_body"] = reasoningBody
		}
		if clientIPv != "" {
			row["client_ip"] = clientIPv
		}
		if clientPort != 0 {
			row["client_port"] = clientPort
		}
		if clientUA != "" {
			row["client_ua"] = clientUA
		}
		if clientHeaders != "" && json.Valid([]byte(clientHeaders)) {
			row["client_headers"] = json.RawMessage(clientHeaders)
		}
		list = append(list, row)
	}

	var total int
	cq := "SELECT COUNT(*) FROM requests WHERE 1=1"
	cargs := []interface{}{}
	if model != "" {
		cq += " AND model=?"
		cargs = append(cargs, model)
	}
	if clientIP != "" {
		cq += " AND client_ip=?"
		cargs = append(cargs, clientIP)
	}
	if status == "ok" {
		cq += " AND status=200"
	} else if status == "fail" {
		cq += " AND status<>200"
	}
	_ = getDB().QueryRow(cq, cargs...).Scan(&total)

	writeJSON(w, 200, map[string]interface{}{
		"items":  list,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

// /admin/api/proxies — GET list / POST create / PUT update / DELETE
func handleAdminProxies(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		writeJSON(w, 200, map[string]interface{}{"items": listProxies()})
	case "POST":
		var p struct {
			Name   string `json:"name"`
			URL    string `json:"url"`
			Weight int    `json:"weight"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &p); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad json"})
			return
		}
		id, err := proxyCreate(p.Name, p.URL, p.Weight)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"id": id})
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

// /admin/api/proxies/{id}/{action} — PATCH update / DELETE delete / POST reset / POST toggle
func handleAdminProxyItem(w http.ResponseWriter, r *http.Request) {
	// /admin/api/proxies/123/(toggle|reset|update|delete)
	rest := strings.TrimPrefix(r.URL.Path, "/admin/api/proxies/")
	parts := strings.Split(rest, "/")
	if len(parts) < 1 {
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
	case "DELETE":
		if err := proxyDelete(id); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	case "POST":
		switch action {
		case "reset":
			if err := proxyResetFailures(id); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, 200, map[string]bool{"ok": true})
		case "toggle":
			// flip enabled
			cur := false
			for _, p := range listProxies() {
				if p.ID == id {
					cur = p.Enabled
					break
				}
			}
			newVal := !cur
			if err := proxyUpdate(id, "", "", &newVal, nil); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, 200, map[string]bool{"enabled": newVal})
		default:
			writeJSON(w, 400, map[string]string{"error": "unknown action"})
		}
	case "PATCH":
		var p struct {
			Name    string `json:"name"`
			URL     string `json:"url"`
			Weight  *int   `json:"weight"`
			Enabled *bool  `json:"enabled"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &p); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad json"})
			return
		}
		if err := proxyUpdate(id, p.Name, p.URL, p.Enabled, p.Weight); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

// /admin/api/usage — returns the current rate-limit usage for each IP slot.
func handleAdminUsage(w http.ResponseWriter, r *http.Request) {
	usage := allSlotUsage()
	// Add proxy names for UI display
	proxyNames := map[int64]string{}
	for _, p := range listProxies() {
		proxyNames[p.ID] = p.Name
	}
	out := make([]map[string]interface{}, 0, len(usage))
	for _, u := range usage {
		name := "direct"
		if u.ProxyID > 0 {
			if n, ok := proxyNames[u.ProxyID]; ok {
				name = n
			} else {
				name = "(deleted)"
			}
		}
		out = append(out, map[string]interface{}{
			"proxy_id":         u.ProxyID,
			"name":             name,
			"inflight":         u.Inflight,
			"rpm":              u.RPM,
			"rph":              u.RPH,
			"limit_concurrent": u.LimitConc,
			"limit_rpm":        u.LimitRPM,
			"limit_rph":        u.LimitRPH,
		})
	}
	writeJSON(w, 200, map[string]interface{}{"items": out})
}

func atoiDefault(s string, d int) int {
	if s == "" {
		return d
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return d
	}
	return n
}

// /admin/api/apikey — GET shows current key + lock status; POST rotate;
//
//	PATCH sets a custom key.
func handleAdminAPIKey(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		writeJSON(w, 200, map[string]interface{}{
			"key":    getAPIKey(),
			"locked": apiKeyLocked,
		})
	case "POST":
		// rotate
		k, err := rotateAPIKey()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"key": k, "locked": apiKeyLocked})
	case "PATCH":
		var p struct {
			Key string `json:"key"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &p); err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad json"})
			return
		}
		if err := setAPIKey(p.Key); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

// /admin/api/test — end-to-end connectivity diagnostic.
//
// Walks the full protocol path (chrome146 fingerprint + real StreamGenerate) but:
//   - does not consume a rate-limit slot (admin diagnostics are not business traffic)
//   - does not write to the requests table (does not pollute business stats)
//   - returns a detailed reason code + latency + upstream response snippet
//
// Optional param ?proxy_id=N tests a specific proxy (id=0 tests direct / empty =
// auto-pick one by the scheduling rules).
func handleAdminTest(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	proxyIDStr := q.Get("proxy_id")
	prompt := q.Get("prompt")
	if prompt == "" {
		prompt = "Reply with one short word."
	}

	var proxyURL, proxyName string
	var proxyID int64
	useDirect := false
	if proxyIDStr == "" {
		// Auto mode: mimic acquireSlot, preferring the first enabled proxy in the pool
		for _, p := range listProxies() {
			if p.Enabled && p.FailCount < 5 {
				proxyURL = p.URL
				proxyName = p.Name
				proxyID = p.ID
				break
			}
		}
		if proxyURL == "" {
			useDirect = true
			proxyName = "direct"
		}
	} else {
		var err error
		proxyID, err = strconv.ParseInt(proxyIDStr, 10, 64)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": "bad proxy_id"})
			return
		}
		if proxyID == 0 {
			useDirect = true
			proxyName = "direct"
		} else {
			found := false
			for _, p := range listProxies() {
				if p.ID == proxyID {
					proxyURL = p.URL
					proxyName = p.Name
					found = true
					break
				}
			}
			if !found {
				writeJSON(w, 404, map[string]string{"error": "proxy not found"})
				return
			}
		}
	}
	if useDirect {
		proxyURL = ""
	}

	t0 := time.Now()
	res := probeGemini(prompt, proxyURL)
	res.TotalMs = time.Since(t0).Milliseconds()
	res.ProxyID = proxyID
	res.ProxyName = proxyName
	res.UseDirect = useDirect

	writeJSON(w, 200, res)
}

// handleAdminConfig reads and writes the runtime config. GET returns the current
// values + the allowed range for each; PUT validates, applies immediately, and
// persists to kv.
func handleAdminConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]interface{}{
			"config":  rtCfg(),
			"models":  modelNamesSorted(),
			"catalog": modelCatalog(),
			// Deploy-time config, read-only display; changing these requires editing docker-compose.yml and restarting
			"deploy": map[string]interface{}{
				"host":        cfg.Host,
				"port":        cfg.Port,
				"db_path":     cfg.DBPath,
				"cookie_file": cfg.CookieFile,
				"admin_auth":  cfg.AdminToken != "",
				// The panel's deploy-config table shows whether the Key is locked by a startup flag
				"api_key_locked": apiKeyLocked,
			},
		})
	case http.MethodPut:
		var next RuntimeConfig
		if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid JSON: " + err.Error()})
			return
		}
		if err := saveRuntimeConfig(next); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{"ok": true, "config": rtCfg()})
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

// CatalogModel is one entry of the panel's full model dropdown. Unlike "models"
// (only what is usable right now), the catalog lists every non-retired model,
// grouped and ordered newest-generation-last, so login-only models (4 Hydrogen /
// Neon / Carbon, thinking variants, media) are visible even with an anonymous
// pool; Available says whether a request for it would be accepted right now
// (resolveModel rejects the others with an explicit "needs a cookie" error).
type CatalogModel struct {
	ID         string `json:"id"`
	Group      string `json:"group"`
	Upstream   string `json:"upstream,omitempty"`
	Desc       string `json:"desc,omitempty"`
	NeedsLogin bool   `json:"needs_login"`
	Available  bool   `json:"available"`
}

// Dropdown group order: current generation first, then variants, then the rest.
var catalogGroups = []string{"Gemini 3.6+", "Gemini 4", "Thinking", "Media & tools", "Older & aliases"}

var catalogVersionRe = regexp.MustCompile(`^gemini-(\d+(?:\.\d+)?)`)

// catalogRank orders the Gemini 4 family by capability (Hydrogen < Neon < Carbon),
// with Argon (the old name for Carbon) right after Carbon.
func catalogRank(id string) int {
	for i, k := range []string{"hydrogen", "neon", "carbon", "argon"} {
		if strings.Contains(id, k) {
			return i
		}
	}
	return 0
}

func catalogVersion(id string) float64 {
	m := catalogVersionRe.FindStringSubmatch(id)
	if m == nil {
		return 0
	}
	v, _ := strconv.ParseFloat(m[1], 64)
	return v
}

func catalogGroup(id string, mc ModelConfig) string {
	ver := catalogVersion(id)
	switch {
	case mc.Tool > 0:
		return "Media & tools"
	case strings.HasPrefix(mc.Desc, "alias of") || ver < 3.6:
		return "Older & aliases"
	case mc.Thinking || mc.ThinkWire > 0:
		return "Thinking"
	case ver >= 4:
		return "Gemini 4"
	default:
		return "Gemini 3.6+"
	}
}

func modelCatalog() []CatalogModel {
	avail := availableModels()
	var out []CatalogModel
	for id, mc := range Models {
		if mc.Retired != "" {
			continue
		}
		_, ok := avail[id]
		out = append(out, CatalogModel{ID: id, Group: catalogGroup(id, mc), Upstream: mc.Upstream,
			Desc: mc.Desc, NeedsLogin: modelNeedsLogin(mc), Available: ok})
	}
	gi := func(g string) int {
		for i, x := range catalogGroups {
			if x == g {
				return i
			}
		}
		return len(catalogGroups)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if gi(a.Group) != gi(b.Group) {
			return gi(a.Group) < gi(b.Group)
		}
		if va, vb := catalogVersion(a.ID), catalogVersion(b.ID); va != vb {
			return va < vb
		}
		if ra, rb := catalogRank(a.ID), catalogRank(b.ID); ra != rb {
			return ra < rb
		}
		return a.ID < b.ID
	})
	return out
}

func modelNamesSorted() []string {
	var names []string
	for n := range availableModels() {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// classifyError buckets requests.error into a few actionable categories.
//
// Classification matters because "what you do about it differs": a transient
// upstream rejection can only be retried, a proxy-layer failure calls for
// switching proxies or tripping a breaker, a full slot means adding proxies, and
// only a protocol error needs a code look. All mixed into one raw error column,
// you cannot tell during triage whether you were rate-limited or actually broke.
func classifyError(errStr string) string {
	switch {
	case errStr == "":
		return ""
	case strings.Contains(errStr, "unparseable tool_call"):
		// 上游有内容，但模型写的工具调用 JSON 修过也解析不了。放在前面：括号里的 JSON
		// 错误文本是任意的，别让它撞上后面的关键词。
		return "bad_tool_output"
	case strings.Contains(errStr, "no content frame"), strings.Contains(errStr, "failure reply"):
		// Upstream returned 200 but not a single content frame. Observed to be a
		// transient rejection that recovers on its own after a few minutes,
		// unrelated to rate/concurrency/cumulative count; just retry.
		return "upstream_rejected"
	case strings.Contains(errStr, "slot full") || strings.Contains(errStr, "limit reached"):
		return "rate_limited_local"
	case strings.Contains(errStr, "proxy_unavailable"):
		return "network"
	case strings.Contains(errStr, "upstream HTTP 302"), strings.Contains(errStr, "sorry"):
		return "blocked_sorry"
	case strings.Contains(errStr, "upstream HTTP 429"):
		return "upstream_429"
	case strings.Contains(errStr, "upstream HTTP"):
		return "upstream_http_error"
	case strings.Contains(errStr, "unknown model"), strings.Contains(errStr, "not supported"):
		return "bad_request"
	default:
		// Cannot reach the proxy / DNS / TLS handshake failure and the like
		return "network"
	}
}

// errorBreakdown counts the occurrences of each error category within the window.
func errorBreakdown(since int64) []map[string]interface{} {
	rows, err := getDB().Query(
		`SELECT COALESCE(error,''), COUNT(*) FROM requests
         WHERE ts >= ? AND status <> 200 GROUP BY error`, since)
	if err != nil || rows == nil {
		return nil
	}
	defer rows.Close()
	agg := map[string]int{}
	sample := map[string]string{}
	for rows.Next() {
		var e string
		var c int
		if rows.Scan(&e, &c) != nil {
			continue
		}
		k := classifyError(e)
		if k == "" {
			continue
		}
		agg[k] += c
		if _, ok := sample[k]; !ok {
			sample[k] = truncate(e, 120)
		}
	}
	var out []map[string]interface{}
	for k, c := range agg {
		out = append(out, map[string]interface{}{
			"kind": k, "count": c, "sample": sample[k],
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i]["count"].(int) > out[j]["count"].(int)
	})
	return out
}

// handleAdminLogs — GET /admin/api/logs (or DELETE /admin/api/logs)
// Query parameters:
//   tail: number of log entries (default 100, max 1000)
//   since_id: return entries with ID > since_id
//   source: filter by subsystem (e.g. rotate, cookie, bl, db)
//   level: filter by level (INFO, WARN, ERROR)
//   q: search keyword
//   format: "text" (returns plain text logs) or "json" (default, structured JSON)
func handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method == "DELETE" {
		globalLogBuffer.Clear()
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if r.Method != "GET" {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}

	tail := 100
	if v := r.URL.Query().Get("tail"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			tail = n
		}
	}
	var sinceID int64
	if v := r.URL.Query().Get("since_id"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			sinceID = n
		}
	}

	filter := LogFilter{
		Tail:    tail,
		SinceID: sinceID,
		Source:  r.URL.Query().Get("source"),
		Level:   r.URL.Query().Get("level"),
		Query:   r.URL.Query().Get("q"),
	}

	entries := globalLogBuffer.Query(filter)

	if r.URL.Query().Get("format") == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(200)
		for _, e := range entries {
			fmt.Fprintln(w, e.Raw)
		}
		return
	}

	writeJSON(w, 200, map[string]interface{}{
		"total": len(entries),
		"items": entries,
	})
}
