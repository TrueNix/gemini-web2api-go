package app

import (
	"context"
	"net/http"
)

// The source IP is carried in the request context, not in an HTTP header:
// it exists only for the capture layer and cannot appear on the wire.
type sourceIPKey struct{}

func withSourceIP(ctx context.Context, ip string) context.Context {
	if ip == "" {
		return ctx
	}
	return context.WithValue(ctx, sourceIPKey{}, ip)
}

func sourceIPFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	ip, _ := ctx.Value(sourceIPKey{}).(string)
	return ip
}

// clientIP returns the address that made the API request, using the same
// trusted-proxy policy as the request log (see resolveClientIP in clientinfo.go):
// TCP peer by default; X-Forwarded-For / X-Real-IP only when trust_proxy=xff and
// the direct peer is loopback/private; CF-Connecting-IP when trust_proxy=cf.
func clientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	peer, _ := splitPeer(r.RemoteAddr)
	ip, _ := resolveClientIP(r, peer, cfg.TrustProxy)
	return ip
}
