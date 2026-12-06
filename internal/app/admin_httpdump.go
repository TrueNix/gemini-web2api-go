package app

import (
	"net/http"
	"strconv"
	"strings"
)

// handleAdminHTTPDump exposes the in-memory upstream request dumps to the panel.
//
//	GET /admin/api/httpdump?limit=100              list (no full text, lightweight)
//	GET /admin/api/httpdump?id=42                  one detail record (with text, for view/copy)
//	GET /admin/api/httpdump?format=text&limit=50   plain-text concatenation (copy all)
//	GET /admin/api/httpdump?format=csv&limit=200   CSV download (caller + egress IP)
//	GET /admin/api/httpdump?format=html&limit=200  self-contained HTML report
//	GET /admin/api/httpdump?format=raw&limit=200   raw text with per-request metadata
//	DELETE /admin/api/httpdump                     clear the in-memory buffer
//
// Credentials are redacted at capture time by default; --debug-http-secrets keeps them clear.
func handleAdminHTTPDump(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if idStr := r.URL.Query().Get("id"); idStr != "" {
			id, err := strconv.ParseUint(idStr, 10, 64)
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": "bad id"})
				return
			}
			item, ok := debugHTTPRing.Get(id)
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "request not found (buffer may have rolled over)"})
				return
			}
			writeJSON(w, 200, item)
			return
		}

		limit := atoiDefault(r.URL.Query().Get("limit"), 100)
		if limit < 1 {
			limit = 1
		}
		if limit > debugHTTPRingCapacity {
			limit = debugHTTPRingCapacity
		}

		switch r.URL.Query().Get("format") {
		case "csv", "html", "raw":
			writeHTTPDumpExport(w, r.URL.Query().Get("format"), debugHTTPRing.List(limit, true))
			return
		}

		if r.URL.Query().Get("format") == "text" {
			items := debugHTTPRing.List(limit, true)
			var b strings.Builder
			for _, it := range items {
				b.WriteString(it.Text)
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte(b.String()))
			return
		}

		writeJSON(w, 200, map[string]interface{}{
			"items":     debugHTTPRing.List(limit, false),
			"total":     debugHTTPRing.Len(),
			"capacity":  debugHTTPRingCapacity,
			"capture":   rtCfg().DebugHTTP,
			"persisted": httpDumpPersist.Load(),
		})

	case http.MethodDelete:
		debugHTTPRing.Clear()
		clearPersistedHTTPDumps()
		writeJSON(w, 200, map[string]interface{}{"ok": true})

	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}
