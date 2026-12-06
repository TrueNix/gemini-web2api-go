package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
)

// A trace id ties one inbound API call to everything it causes: its requests row
// (requests.trace_id) and every upstream HTTP request it sent (http_dumps.trace_id).
// One prompt typically fans out to several upstream calls (WebChannel handshake,
// long-poll GET, upstream POSTs), so this is how a dump joins back to its prompt.
// Like the source IP, it lives only in the request context and never goes upstream.
type traceKey struct{}

func newTraceID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func withTrace(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, traceKey{}, id)
}

func traceFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(traceKey{}).(string)
	return id
}

// withRequestTrace returns r with a fresh trace id in its context, unless one is set.
func withRequestTrace(r *http.Request) *http.Request {
	if r == nil || traceFromContext(r.Context()) != "" {
		return r
	}
	return r.WithContext(withTrace(r.Context(), newTraceID()))
}
