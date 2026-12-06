package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestAdminChatBridgesLocalAPI(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"pong"}}]}`)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	oldPort := cfg.Port
	cfg.Port = port
	t.Cleanup(func() { cfg.Port = oldPort })

	req := httptest.NewRequest(http.MethodPost, "/admin/api/chat",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"ping"}]}`))
	rr := httptest.NewRecorder()
	handleAdminChat(rr, req)

	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "pong") {
		t.Fatalf("body = %s", rr.Body.String())
	}
	if !strings.Contains(gotBody, `"model":"m"`) || !strings.Contains(gotBody, `"content":"ping"`) {
		t.Fatalf("upstream body = %s", gotBody)
	}
}

func TestAdminChatStreams(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"po\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ng\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	oldPort := cfg.Port
	cfg.Port = port
	t.Cleanup(func() { cfg.Port = oldPort })

	req := httptest.NewRequest(http.MethodPost, "/admin/api/chat",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"ping"}],"stream":true}`))
	rr := httptest.NewRecorder()
	handleAdminChat(rr, req)

	if rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "event-stream") {
		t.Fatalf("content-type = %q", ct)
	}
	if !strings.Contains(rr.Body.String(), "po") || !strings.Contains(rr.Body.String(), "[DONE]") {
		t.Fatalf("body = %s", rr.Body.String())
	}
}

func TestAdminChatRejectsEmptyMessages(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/admin/api/chat",
		strings.NewReader(`{"model":"m","messages":[]}`))
	rr := httptest.NewRecorder()
	handleAdminChat(rr, req)
	if rr.Code != 400 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
}
