package app

import (
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// ClientInfo is what the proxy can observe about the caller of an API request.
type ClientInfo struct {
	IP        string
	Port      int // peer port; 0 when IP came from a forwarding header
	UserAgent string
	Headers   string // JSON object of allowlisted request headers
	TraceID   string // request trace id (set even when log_client is off)
}

// Credentials (Authorization, x-api-key, x-goog-api-key, Cookie) are never on this list.
var clientHeaderAllowlist = map[string]bool{
	"user-agent":          true,
	"accept":              true,
	"accept-language":     true,
	"accept-encoding":     true,
	"content-type":        true,
	"origin":              true,
	"referer":             true,
	"via":                 true,
	"x-forwarded-for":     true,
	"x-real-ip":           true,
	"cf-connecting-ip":    true,
	"cf-ipcountry":        true,
	"openai-organization": true,
	"openai-project":      true,
	"openai-beta":         true,
	"x-goog-api-client":   true,
}

// x-stainless-* is the OpenAI SDK self-description (lang, version, os, arch, runtime).
var clientHeaderPrefixes = []string{"x-stainless-", "sec-ch-ua", "sec-fetch-"}

const maxClientHeaderValue = 512

func clientHeaderAllowed(name string) bool {
	if clientHeaderAllowlist[name] {
		return true
	}
	for _, p := range clientHeaderPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func captureClient(r *http.Request) *ClientInfo {
	if r == nil {
		return nil
	}
	if !rtCfg().LogClient {
		if t := traceFromContext(r.Context()); t != "" {
			return &ClientInfo{TraceID: t} // no caller data, only the join key
		}
		return nil
	}
	peer, port := splitPeer(r.RemoteAddr)
	ip, forwarded := resolveClientIP(r, peer, cfg.TrustProxy)
	ci := &ClientInfo{IP: ip, UserAgent: clipValue(r.UserAgent()), TraceID: traceFromContext(r.Context())}
	if !forwarded {
		ci.Port = port
	}
	h := map[string]string{}
	for name, vals := range r.Header {
		k := strings.ToLower(name)
		if clientHeaderAllowed(k) {
			h[k] = clipValue(strings.Join(vals, ", "))
		}
	}
	if len(h) > 0 {
		if b, err := json.Marshal(h); err == nil {
			ci.Headers = string(b)
		}
	}
	return ci
}

// resolveClientIP honours forwarding headers only in the configured trust mode.
// "xff" additionally requires the direct peer to be loopback or private, so a caller
// reaching the port directly cannot spoof X-Real-IP / X-Forwarded-For.
func resolveClientIP(r *http.Request, peer, mode string) (string, bool) {
	switch mode {
	case "cf":
		if v := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); net.ParseIP(v) != nil {
			return v, true
		}
	case "xff":
		p := net.ParseIP(peer)
		if p == nil || !(p.IsLoopback() || p.IsPrivate()) {
			break
		}
		if v := strings.TrimSpace(r.Header.Get("X-Real-IP")); net.ParseIP(v) != nil {
			return v, true
		}
		// Rightmost entry is the one appended by the trusted proxy; leftmost is caller-controlled.
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if v := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(v) != nil {
				return v, true
			}
		}
	}
	return peer, false
}

func splitPeer(remoteAddr string) (string, int) {
	host, portStr, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr, 0
	}
	port, _ := strconv.Atoi(portStr)
	return host, port
}

func clipValue(s string) string {
	if len(s) > maxClientHeaderValue {
		return s[:maxClientHeaderValue]
	}
	return s
}
