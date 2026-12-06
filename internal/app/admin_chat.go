package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// handleAdminChat is a small server-side bridge for the admin "Chat" page. The
// panel is already authenticated with the admin token, but /v1/* needs the API
// key. Instead of exposing that key to the browser, the admin handler calls the
// local /v1/chat/completions endpoint with the key held by the process and
// streams the response back.
//
// POST /admin/api/chat
//
//	{"model":"gemini-3.5-flash-lite","messages":[{"role":"user","content":"hi"}],"stream":true}
func handleAdminChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "read body: " + err.Error()})
		return
	}

	var req struct {
		Model    string                   `json:"model"`
		Messages []map[string]interface{} `json:"messages"`
		Stream   bool                     `json:"stream"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	if len(req.Messages) == 0 {
		writeJSON(w, 400, map[string]string{"error": "messages is empty"})
		return
	}

	payload, err := json.Marshal(map[string]interface{}{
		"model":    req.Model,
		"messages": req.Messages,
		"stream":   req.Stream,
	})
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}

	target := fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", cfg.Port)
	upstream, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	upstream.Header.Set("Content-Type", "application/json")
	if key := getAPIKey(); key != "" {
		upstream.Header.Set("Authorization", "Bearer "+key)
	}
	// The local /v1 call would otherwise see 127.0.0.1 as its client. Forward the
	// admin browser's address so HTTP Dump shows the real source.
	if ip := clientIP(r); ip != "" {
		upstream.Header.Set("X-Forwarded-For", ip)
	}

	resp, err := http.DefaultClient.Do(upstream)
	if err != nil {
		writeJSON(w, 502, map[string]string{"error": "local chat backend: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if req.Stream {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
	}
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 4096)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			if rerr != io.EOF && !strings.Contains(rerr.Error(), "context canceled") {
				// The response is already committed; just stop.
				return
			}
			return
		}
	}
}
