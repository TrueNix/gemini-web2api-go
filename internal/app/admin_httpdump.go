package app

import (
	"net/http"
	"strconv"
	"strings"
)

// handleAdminHTTPDump 把内存里的上游请求转储暴露给面板。
//
//	GET /admin/api/httpdump?limit=100          列表（不带完整文本，轻）
//	GET /admin/api/httpdump?id=42              单条详情（带 text，供查看 / 复制）
//	GET /admin/api/httpdump?format=text&limit=50  纯文本拼接（复制全部）
//	DELETE /admin/api/httpdump                 清空内存缓冲
//
// 凭证默认已在捕获时打码；--debug-http-secrets 才会保留明文。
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
			"items":    debugHTTPRing.List(limit, false),
			"total":    debugHTTPRing.Len(),
			"capacity": debugHTTPRingCapacity,
			"capture":  rtCfg().DebugHTTP,
		})

	case http.MethodDelete:
		debugHTTPRing.Clear()
		writeJSON(w, 200, map[string]interface{}{"ok": true})

	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}
