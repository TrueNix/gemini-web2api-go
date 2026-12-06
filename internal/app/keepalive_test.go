package app

import (
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func setKeepaliveSec(t *testing.T, sec int) {
	t.Helper()
	rtMu.Lock()
	old := rtVal
	rtVal.StreamKeepaliveSec = sec
	rtMu.Unlock()
	t.Cleanup(func() { rtMu.Lock(); rtVal = old; rtMu.Unlock() })
}

// Ping only after a full interval of idleness; don't ping while the body is streaming; don't ping after Stop.
func TestStreamKeepalive(t *testing.T) {
	var pings atomic.Int32
	k := startKeepaliveEvery(200*time.Millisecond, func() { pings.Add(1) })
	time.Sleep(100 * time.Millisecond)
	if pings.Load() != 0 {
		t.Fatal("pinged before a full interval of idleness")
	}
	time.Sleep(250 * time.Millisecond)
	if pings.Load() == 0 {
		t.Fatal("did not ping after a full interval of idleness")
	}
	send := k.guard(func(string) {})
	before := pings.Load()
	for i := 0; i < 10; i++ { // write body every 50ms for 500ms
		send("x")
		time.Sleep(50 * time.Millisecond)
	}
	if pings.Load() != before {
		t.Fatalf("pinged %d times while the body was streaming", pings.Load()-before)
	}
	k.Stop()
	k.Stop() // safe to call repeatedly
	after := pings.Load()
	time.Sleep(300 * time.Millisecond)
	if pings.Load() != after {
		t.Fatal("still pinging after Stop")
	}

	var nilK *streamKeepalive // startKeepalive returns nil when set to 0
	if nilK.guard(nil) != nil {
		t.Fatal("nil callback should be returned as-is")
	}
	nilK.Stop()
}

func TestStartKeepaliveOffByDefault(t *testing.T) {
	setKeepaliveSec(t, 0)
	if k := startKeepalive(func() {}); k != nil {
		k.Stop()
		t.Fatal("should not start keepalive when stream_keepalive_sec=0")
	}
}

// /v1beta streaming: when the upstream is slow, send empty body chunks first to keep alive, the body
// proceeds as normal, and the reassembly is identical to no keepalive; if it fails after keepalive has
// opened the stream, the error goes through the last chunk in the stream, not an HTTP 502.
func TestStreamGenerateContentKeepalive(t *testing.T) {
	setKeepaliveSec(t, 1)
	saved := runGeminiCall
	t.Cleanup(func() { runGeminiCall = saved })
	var fail error
	runGeminiCall = func(g *geminiCall, onDelta, onReasoning func(string)) (string, []ToolCall, *StreamResult, error) {
		time.Sleep(2200 * time.Millisecond)
		if fail != nil {
			return "", nil, &StreamResult{}, fail
		}
		onDelta("Hello ")
		onDelta("world")
		return "Hello world", nil, &StreamResult{Emitted: "Hello world"}, nil
	}
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`

	w := httptest.NewRecorder()
	handleGeminiModelItem(w, httptest.NewRequest("POST",
		"/v1beta/models/gemini-3.6-flash:streamGenerateContent?alt=sse", strings.NewReader(body)))
	if w.Code != 200 {
		t.Fatalf("code %d %s", w.Code, w.Body)
	}
	chunks := sseChunks(t, w.Body.String())
	var text strings.Builder
	empty := 0
	for _, c := range chunks {
		for _, p := range chunkParts(c) {
			s := p.(map[string]interface{})["text"].(string)
			if s == "" {
				empty++
			}
			text.WriteString(s)
		}
	}
	if empty < 2 { // at least one ping within 2.2s, plus the empty text of the closing chunk
		t.Fatalf("did not see a keepalive chunk: %s", w.Body)
	}
	if text.String() != "Hello world" {
		t.Fatalf("reassembled body is wrong: %q", text.String())
	}

	fail = errors.New("upstream timeout")
	w = httptest.NewRecorder()
	handleGeminiModelItem(w, httptest.NewRequest("POST",
		"/v1beta/models/gemini-3.6-flash:streamGenerateContent?alt=sse", strings.NewReader(body)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"error"`) {
		t.Fatalf("failure after opening the stream should go through an in-stream error: %d %s", w.Code, w.Body)
	}
}

// chat's Ping: open the stream first (role chunk), then send an SSE comment line.
func TestSSEWriterPing(t *testing.T) {
	w := httptest.NewRecorder()
	s := newSSEWriter(w, "id", 0, "m")
	s.Ping()
	s.Ping()
	b := w.Body.String()
	if !s.Started() || w.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatal("Ping should open the stream first")
	}
	if strings.Count(b, `"role":"assistant"`) != 1 || strings.Count(b, ": ping\n\n") != 2 {
		t.Fatalf("got %q", b)
	}
}
