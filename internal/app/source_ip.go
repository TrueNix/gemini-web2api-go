package app

import (
	"context"
	"net"
	"net/http"
	"strings"
)

// debugSourceIPHeader is an internal marker: the request builders put the
// originating client IP in this header, and the debug transports read it and
// delete it before the request is sent. It never reaches Google.
const debugSourceIPHeader = "X-Gw2a-Source-IP"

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

// clientIP returns the address that made the API request. X-Forwarded-For /
// X-Real-IP are used when present so the dump remains useful behind nginx or
// Cloudflare. These values are client-controlled and are only displayed in the
// dump; they are not used for authentication or rate limiting.
func clientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first := xff
		if i := strings.IndexByte(first, ','); i >= 0 {
			first = first[:i]
		}
		if ip := net.ParseIP(strings.TrimSpace(first)); ip != nil {
			return ip.String()
		}
	}
	if xr := strings.TrimSpace(r.Header.Get("X-Real-IP")); xr != "" {
		if ip := net.ParseIP(xr); ip != nil {
			return ip.String()
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}
