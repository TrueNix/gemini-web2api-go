package app

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
)

// handleAdminCA manages the optional extra CA certificate used for upstream
// TLS (Burp Suite, mitmproxy, corporate TLS inspection).
//
//	GET    /admin/api/ca          status
//	POST   /admin/api/ca          upload PEM or DER ({"pem":...}, {"base64":...} or raw body)
//	DELETE /admin/api/ca          remove and fall back to system roots
func handleAdminCA(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, caStatus())

	case http.MethodPost:
		data, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": "read body: " + err.Error()})
			return
		}
		if len(data) == 0 {
			writeJSON(w, 400, map[string]string{"error": "empty body"})
			return
		}

		raw := data
		var payload struct {
			PEM    string `json:"pem"`
			Base64 string `json:"base64"`
		}
		if err := json.Unmarshal(data, &payload); err == nil && (payload.PEM != "" || payload.Base64 != "") {
			if payload.PEM != "" {
				raw = []byte(payload.PEM)
			} else {
				decoded, derr := base64.StdEncoding.DecodeString(payload.Base64)
				if derr != nil {
					writeJSON(w, 400, map[string]string{"error": "invalid base64: " + derr.Error()})
					return
				}
				raw = decoded
			}
		}

		status, err := setCustomCA(raw)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, status)

	case http.MethodDelete:
		if err := clearCustomCA(); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, caStatus())

	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}
