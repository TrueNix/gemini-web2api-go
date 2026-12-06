package app

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// sseWriter writes chat.completion.chunk out in the order the OpenAI spec requires:
// first delta{role} → several delta{content} → delta{} + finish_reason → optional usage → [DONE].
//
// The header is sent lazily: WriteHeader(200) only on the first chunk actually written. That way,
// if the upstream fails before the first character, we can still fall back to a normal 502 JSON
// rather than leaving the client half a stream.
type sseWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
	id      string
	created int64
	model   string
	started bool
}

func newSSEWriter(w http.ResponseWriter, id string, created int64, model string) *sseWriter {
	f, _ := w.(http.Flusher)
	return &sseWriter{w: w, flusher: f, id: id, created: created, model: model}
}

func (s *sseWriter) Started() bool { return s.started }

// start sends the SSE response headers and the first delta{"role":"assistant"} chunk. Idempotent.
func (s *sseWriter) start() {
	if s.started {
		return
	}
	s.started = true
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-cache")
	s.w.Header().Set("Connection", "keep-alive")
	// Turn off reverse-proxy (nginx etc.) buffering of the whole SSE stream: without this header, a
	// direct client sees streaming, but once it goes through a reverse proxy it gets batched into
	// one lump delivered at once (which is how a setup like Dify's turns non-streaming).
	s.w.Header().Set("X-Accel-Buffering", "no")
	s.w.Header().Set("Access-Control-Allow-Origin", "*")
	s.w.WriteHeader(200)
	s.chunk(map[string]interface{}{"role": "assistant"}, nil, nil)
}

func (s *sseWriter) chunk(delta map[string]interface{}, finish interface{}, usage map[string]int) {
	c := map[string]interface{}{
		"id":      s.id,
		"object":  "chat.completion.chunk",
		"created": s.created,
		"model":   s.model,
		"choices": []map[string]interface{}{{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
		}},
	}
	if usage != nil {
		c["usage"] = usage
	}
	b, _ := json.Marshal(c)
	fmt.Fprintf(s.w, "data: %s\n\n", b)
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

// SendContent sends one body-text increment, for direct use by streamGenerate's onDelta callback.
// SendReasoning pushes a reasoning-chain increment. The upstream pushes the whole reasoning chain
// before it starts pushing the body, so the client sees the "thinking process" first and then the
// answer, matching the web experience.
func (s *sseWriter) SendReasoning(delta string) {
	if delta == "" {
		return
	}
	s.start()
	s.chunk(map[string]interface{}{"reasoning_content": delta}, nil, nil)
}

func (s *sseWriter) SendContent(delta string) {
	if delta == "" {
		return
	}
	s.start()
	s.chunk(map[string]interface{}{"content": delta}, nil, nil)
}

func (s *sseWriter) SendToolCalls(tcs []ToolCall) {
	s.start()
	// In a streaming delta each tool_call must carry an index, which the client uses to reassemble
	// the fragmented tool_calls (required by the OpenAI streaming spec). The ToolCall struct itself
	// has no index, so add it here in order.
	out := make([]map[string]interface{}, len(tcs))
	for i, tc := range tcs {
		out[i] = map[string]interface{}{
			"index": i,
			"id":    tc.ID,
			"type":  tc.Type,
			"function": map[string]interface{}{
				"name":      tc.Function.Name,
				"arguments": tc.Function.Arguments,
			},
		}
	}
	s.chunk(map[string]interface{}{"tool_calls": out}, nil, nil)
}

// Finish wraps up: empty delta + finish_reason, an optional usage chunk, and finally [DONE].
func (s *sseWriter) Finish(reason string, usage map[string]int) {
	s.start()
	s.chunk(map[string]interface{}{}, reason, nil)
	if usage != nil {
		// OpenAI's usage chunk: choices is an empty array
		c := map[string]interface{}{
			"id": s.id, "object": "chat.completion.chunk",
			"created": s.created, "model": s.model,
			"choices": []map[string]interface{}{},
			"usage":   usage,
		}
		b, _ := json.Marshal(c)
		fmt.Fprintf(s.w, "data: %s\n\n", b)
	}
	fmt.Fprintf(s.w, "data: [DONE]\n\n")
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

// Fail is used when an error occurs after the stream has already started: send a chunk with an
// error and then wrap up. By this point the HTTP status code is already 200 and can't be changed.
func (s *sseWriter) Fail(err error) {
	s.start()
	c := map[string]interface{}{
		"id": s.id, "object": "chat.completion.chunk",
		"created": s.created, "model": s.model,
		"choices": []map[string]interface{}{},
		"error":   map[string]string{"message": err.Error(), "type": "upstream_error"},
	}
	b, _ := json.Marshal(c)
	fmt.Fprintf(s.w, "data: %s\n\n", b)
	fmt.Fprintf(s.w, "data: [DONE]\n\n")
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

// Ping sends one SSE comment line (": ping") as a keepalive, see keepalive.go. Per the SSE spec,
// clients ignore any line starting with a colon; if the stream hasn't started yet, start it first
// (send the response headers and role chunk).
func (s *sseWriter) Ping() {
	s.start()
	fmt.Fprint(s.w, ": ping\n\n")
	if s.flusher != nil {
		s.flusher.Flush()
	}
}
