package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const Version = "4.42.0"

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	body, _ := json.Marshal(data)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(status)
	w.Write(body)
}

func handleModels(w http.ResponseWriter, r *http.Request) {
	var data []map[string]interface{}
	for name, c := range availableModels() {
		data = append(data, map[string]interface{}{
			"id":          name,
			"object":      "model",
			"created":     1700000000,
			"owned_by":    "google",
			"description": c.Desc,
		})
	}
	writeJSON(w, 200, map[string]interface{}{"object": "list", "data": data})
}

func handleRoot(w http.ResponseWriter, r *http.Request) {
	var modelNames []string
	for n := range availableModels() {
		modelNames = append(modelNames, n)
	}
	writeJSON(w, 200, map[string]interface{}{
		"status":  "ok",
		"version": Version,
		"models":  modelNames,
	})
}

func handleOptions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "*")
	w.WriteHeader(204)
}

// buildUsage counts tokens with tiktoken, consistent with how the requests table records them.
// When responsesAPI=true, use /v1/responses's field names (input_tokens/output_tokens).
func buildUsage(prompt, text string, responsesAPI bool) map[string]int {
	return buildUsageWithReasoning(prompt, text, "", responsesAPI)
}

// buildUsageWithReasoning lists the reasoning chain's token count separately in usage.
//
// The reasoning chain is **not counted** in completion_tokens: it's the model's own
// reasoning process, not shown by clients by default, and counting it would make the user
// pay for output they can't see (downstream newapi bills by completion_tokens). It's listed
// separately in completion_tokens_details.reasoning_tokens, consistent with OpenAI's
// approach, so anyone who wants to bill for it can add it themselves.
func buildUsageWithReasoning(prompt, text, reasoning string, responsesAPI bool) map[string]int {
	// Media artifacts are base64 data URLs, millions of characters. Don't count them into
	// output tokens: that's binary content, and billing by token would make the user pay for
	// bytes they can't see, since downstream newapi charges by output token.
	in, out := countTokens(prompt), countTokens(stripDataURLs(text))
	if responsesAPI {
		return map[string]int{
			"input_tokens":  in,
			"output_tokens": out,
			"total_tokens":  in + out,
		}
	}
	u := map[string]int{
		"prompt_tokens":     in,
		"completion_tokens": out,
		"total_tokens":      in + out,
	}
	if reasoning != "" {
		u["reasoning_tokens"] = countTokens(reasoning)
	}
	return u
}

// rejectUnsupported checks for fields the client sent that we can't honor.
//
// Only reject those where "silently ignoring would give the client a wrong result": n>1
// returns too few candidates, and dropping image input makes the model reply off the point.
// Sampling-type parameters (temperature/top_p/max_tokens/...) have no corresponding knob in
// the upstream at all, so accept and ignore them; erroring would instead block normal clients.
func rejectUnsupported(req map[string]interface{}, messages []map[string]interface{}) error {
	if n, ok := req["n"].(float64); ok && n > 1 {
		return fmt.Errorf("n=%d not supported: upstream returns a single candidate", int(n))
	}
	for _, m := range messages {
		parts, ok := m["content"].([]interface{})
		if !ok {
			continue
		}
		for _, c := range parts {
			cm, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			switch getStr(cm, "type") {
			case "image_url", "input_image":
				// With a cookie we can accept it: the image is uploaded as an attachment and
				// then referenced. Anonymous can't -- the upload succeeds, but referencing it
				// is rejected by the server, so accepting it would only hand the client an
				// inexplicable failure.
				if !hasCookie() {
					return fmt.Errorf("image input needs a Google account cookie: anonymous " +
						"uploads succeed but referencing them in a conversation is rejected " +
						"upstream. Add a cookie in the admin panel (Cookie pool)")
				}
			case "video_url", "input_video":
				// Video is like image: only a logged-in session can reference it, and
				// referencing it while anonymous gets a 1100.
				if !hasCookie() {
					return fmt.Errorf("video input needs a Google account cookie: anonymous " +
						"uploads succeed but referencing them in a conversation is rejected " +
						"upstream. Add a cookie in the admin panel (Cookie pool)")
				}
			case "input_audio", "file", "input_file":
				if !hasCookie() {
					return fmt.Errorf("file/audio input needs a Google account cookie. Add a cookie in the admin panel (Cookie pool)")
				}
			}
		}
	}
	return nil
}

func callGemini(prompt, latest string, mc ModelConfig, tools []map[string]interface{},
	images []pendingUpload, onDelta, onReasoning func(string)) (string, []ToolCall, *StreamResult, error) {
	res, err := streamGenerateWithFiles(prompt, latest, mc, images, onDelta, onReasoning)
	if err != nil {
		// res non-nil: on failure it carries only attribution (which account / which exit), for recordRequest
		return "", nil, res, err
	}
	text := extractResponseText(res.Raw)
	// Canvas: the HTML document is inlined in the response (unlike image/music, which need
	// downloading), extracted from the immersive structure. Standard text extraction only
	// gets the preamble ("I will generate…"); the document is at inner[4][0][30]…, taken
	// separately with extractCanvasDoc.
	if mc.Tool == toolCanvas {
		doc := extractCanvasDoc(res.Raw)
		if doc == "" {
			return "", nil, res, fmt.Errorf("canvas generation failed: no HTML document in response (raw %d bytes)", len(res.Raw))
		}
		if text != "" && !strings.Contains(doc, text) {
			return text + "\n\n" + doc, nil, res, nil // preamble + document
		}
		return doc, nil, res, nil
	}
	if mc.Tool == toolImage || mc.Tool == toolMusic || mc.Tool == toolVideo {
		text, err := mediaReply(mc, text, res)
		if err != nil {
			return "", nil, res, err
		}
		return text, nil, res, nil
	}
	// 文本模型被上游切去生图 / 音乐（#105）：产物照样附在正文后面。
	if len(res.Artifacts) > 0 {
		var toolCalls []ToolCall
		if len(tools) > 0 {
			text, toolCalls = parseToolCalls(text)
		}
		return appendArtifactMarkdown(text, res.Artifacts), toolCalls, res, nil
	}
	if text == "" {
		// When the upstream rejects, it returns only an end frame and no content frame (in
		// practice raw is just 216 bytes when rejected). This case must error: it used to be
		// treated as an empty reply returning 200 + content:null, and the client couldn't
		// tell the request had actually failed.
		// Note you can't use BardErrorInfo to detect the error -- the end frame of a normal
		// response carries this code too.
		return "", nil, res, fmt.Errorf("upstream returned no content frame (raw %d bytes)", len(res.Raw))
	}
	var toolCalls []ToolCall
	var dropped string
	if len(tools) > 0 {
		text, toolCalls, dropped = parseToolCallsDiag(text)
	}
	// When the reply has only an unparseable ```tool_call``` fence (broken JSON / no tool
	// name), parseToolCalls strips the fence and the body is empty with no calls. Error like
	// callGeminiConv does; don't return 200 + content:null with no tool_calls -- the client
	// couldn't tell the request had actually failed. raw is the byte count of the whole
	// upstream stream (each frame carries the cumulative text); see dropped for the fence's
	// own length and how it was broken.
	if text == "" && len(toolCalls) == 0 {
		return "", nil, res, fmt.Errorf("upstream reply had only an unparseable tool_call block (%s; raw %d bytes)", dropped, len(res.Raw))
	}
	return text, toolCalls, res, nil
}

// mediaReply assembles the reply for media models (image/music/video generation).
// Media models (image/music): a 200 was generated but the artifact bytes weren't retrieved, so
// error directly rather than return a half-finished result with text but no image -- what the
// client wants is exactly that image/that music.
//
// When an image request's upstream never started generating (refusal, clarifying question), the
// reply is just text: return it as-is, not as a retrieval failure (#107).
func mediaReply(mc ModelConfig, text string, res *StreamResult) (string, error) {
	if len(res.Artifacts) == 0 {
		if mc.Tool == toolImage && text != "" && !imageGenStarted(res.Raw) {
			return text, nil
		}
		cause := res.MediaErr
		if cause == nil {
			cause = errors.New("media artifact retrieval failed")
		}
		return "", fmt.Errorf("media generation succeeded but artifact retrieval failed: %w", cause)
	}
	// The artifact is appended to the body as a base64 data URL (there may be no body, just image/music/video).
	text = appendArtifactMarkdown(text, res.Artifacts)
	return text, nil
}

// recordRequest writes one row to the requests table.
// When log_content is enabled, the full prompt, response, and reasoning chain are also persisted.
func recordRequest(endpoint, model, prompt, response string, res *StreamResult, status int, errStr string, stream bool, ci *ClientInfo) {
	// Strip media artifacts (base64 data URLs) from the response before computing token counts.
	// Media payloads can be millions of characters; counting them would badly skew the stats
	// and slow down the tiktoken call on the request goroutine.
	response = stripDataURLs(response)
	r := &RequestRow{
		TS:            time.Now().Unix(),
		Model:         model,
		Status:        status,
		Error:         errStr,
		PromptChars:   len(prompt),
		ResponseChars: len(response),
		PromptTokens:  countTokens(prompt),
		OutputTokens:  countTokens(response),
		Endpoint:      endpoint,
	}
	if rtCfg().LogContent {
		r.PromptBody = prompt
		r.ResponseBody = response
		if res != nil && res.Reasoning != "" {
			r.ReasoningBody = res.Reasoning
		}
	}
	if ci != nil {
		r.TraceID = ci.TraceID
		r.ClientIP = ci.IP
		r.ClientPort = ci.Port
		r.ClientUA = ci.UserAgent
		r.ClientHeaders = ci.Headers
	}
	if stream {
		r.Stream = 1
	}
	if looksRefused(response) {
		r.Refused = 1
	}
	if res != nil {
		r.UpstreamModel = res.UpstreamModel
		r.UpstreamModelID = extractUpstreamModelID(res.Raw)
		r.Downgrade = classifyDowngrade(model, res.UpstreamModel)
		r.TotalMs = res.TotalMs
		r.TTFBMs = &res.TTFBMs
		if res.ProxyID > 0 {
			r.ProxyID = &res.ProxyID
		}
		r.ProxyName = res.ProxyName
		if res.AccountID > 0 {
			r.AccountID = &res.AccountID
		}
		r.AccountLabel = res.AccountLabel
	}
	go insertRequest(r)
}

func handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	body, status, err := readAPIBody(w, r)
	if err != nil {
		writeJSON(w, status, map[string]interface{}{"error": map[string]string{"message": err.Error()}})
		return
	}
	var req map[string]interface{}
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, 400, map[string]interface{}{"error": map[string]string{"message": "invalid JSON"}})
		return
	}

	modelInput := getStr(req, "model")
	if modelInput == "" {
		modelInput = rtCfg().DefaultModel
	}
	modelName, modelCfg, err := resolveModel(modelInput)
	if err != nil {
		writeJSON(w, 400, map[string]interface{}{"error": map[string]string{"message": err.Error()}})
		return
	}
	modelCfg.SourceIP = clientIP(r)
	modelCfg.TraceID = traceFromContext(r.Context())

	messagesRaw, _ := req["messages"].([]interface{})
	var messages []map[string]interface{}
	for _, m := range messagesRaw {
		if mm, ok := m.(map[string]interface{}); ok {
			messages = append(messages, mm)
		}
	}

	toolsRaw, _ := req["tools"].([]interface{})
	var tools []map[string]interface{}
	for _, t := range toolsRaw {
		if tm, ok := t.(map[string]interface{}); ok {
			tools = append(tools, tm)
		}
	}

	if err := rejectUnsupported(req, messages); err != nil {
		writeJSON(w, 400, map[string]interface{}{"error": map[string]string{
			"message": err.Error(), "type": "invalid_request_error"}})
		return
	}

	// Decode the images and carry them for now; the actual upload waits until an account and
	// exit are picked (see streamGenerate).
	images, err := collectImages(messages, "")
	if err != nil {
		writeJSON(w, 400, map[string]interface{}{"error": map[string]string{
			"message": err.Error(), "type": "invalid_request_error"}})
		return
	}

	prompt, latest := messagesToPrompt(messages, tools, req["tool_choice"])
	if strings.TrimSpace(prompt) == "" && len(images) == 0 {
		writeJSON(w, 400, map[string]interface{}{"error": map[string]string{"message": "empty prompt"}})
		return
	}

	stream, _ := req["stream"].(bool)
	includeUsage := false
	if so, ok := req["stream_options"].(map[string]interface{}); ok {
		includeUsage, _ = so["include_usage"].(bool)
	}

	cid := "chatcmpl-" + randHex(12)
	created := time.Now().Unix()

	// With tools, the body passes through a fence gate: a ```tool_call``` block needs the
	// complete text to parse, and forwarding directly would push the raw fence to the client,
	// so only the part definitely not in a fence is let through. The reasoning chain is
	// unrelated to fences and streams directly in both cases.
	var sse *sseWriter
	var gate *toolFenceGate
	var onDelta, onReasoning func(string)
	var ka *streamKeepalive
	if stream {
		sse = newSSEWriter(w, cid, created, modelName)
		onReasoning = sse.SendReasoning
		if len(tools) == 0 {
			onDelta = sse.SendContent
		} else {
			gate = newToolFenceGate(sse.SendContent)
			onDelta = gate.Push
		}
		ka = startKeepalive(sse.Ping)
		onDelta, onReasoning = ka.guard(onDelta), ka.guard(onReasoning)
	}

	var text string
	var toolCalls []ToolCall
	var res *StreamResult
	if rtCfg().MultiTurn && len(images) == 0 && modelCfg.Tool == 0 {
		// Multi-turn: recognize a continuation by the history prefix, and on a hit send only
		// the new message, leaving the history on the server. Requests with tools take this path too.
		text, toolCalls, res, err = callGeminiConv(messages, modelCfg, tools, req["tool_choice"], onDelta, onReasoning, conversationOptions{requestScope: conversationRequestScope(r, getStr(req, "prompt_cache_key"), getStr(req, "user"))})
	} else {
		text, toolCalls, res, err = callGemini(prompt, latest, modelCfg, tools, images, onDelta, onReasoning)
	}
	ka.Stop() // afterward the cleanup returns to a single goroutine for writing; Started() must also be checked only after keepalive has stopped
	if err != nil {
		mde, downgraded := err.(*ModelDowngradedError)
		status := 502
		if downgraded {
			status = 429
		}
		recordRequest("chat.completions", modelName, prompt, "", res, status, err.Error(), stream, captureClient(r))
		if sse != nil && sse.Started() {
			sse.Fail(err) // the stream is already open, the HTTP status code can't be changed
			return
		}
		if downgraded {
			writeModelDowngraded(w, mde)
			return
		}
		if ptl, ok := err.(*PromptTooLongError); ok {
			// Report 400 explicitly rather than send it and let the upstream truncate the
			// user's question -- that way the client gets an off-the-point 200 and can't tell
			// the request never really got through.
			writeJSON(w, 400, map[string]interface{}{"error": map[string]string{
				"message": ptl.Error(), "type": "invalid_request_error",
				"code": "context_length_exceeded"}})
			return
		}
		if rle, ok := err.(*RateLimitError); ok {
			writeJSON(w, 429, map[string]interface{}{"error": map[string]string{
				"message": rle.Error(),
				"type":    "rate_limit_exceeded",
				"code":    "ip_slot_full",
			}})
			return
		}
		writeJSON(w, 502, map[string]interface{}{"error": map[string]string{"message": "upstream error: " + err.Error()}})
		return
	}

	msg := map[string]interface{}{"role": "assistant"}
	if text != "" {
		msg["content"] = text
	} else {
		msg["content"] = nil
	}
	// The reasoning chain goes in reasoning_content -- the de facto standard DeepSeek-R1
	// popularized, which newapi and mainstream clients recognize and render as a collapsible
	// "thinking process". Only 3.1 Pro has it; the rest are empty.
	if res != nil && res.Reasoning != "" {
		msg["reasoning_content"] = res.Reasoning
	}
	finish := "stop"
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
		finish = "tool_calls"
	}

	recordRequest("chat.completions", modelName, prompt, text, res, 200, "", stream, captureClient(r))
	if stream {
		var usage map[string]int
		if includeUsage {
			usage = usageOf(prompt, text, res)
		}
		// Real streaming doesn't resend what's already sent, only flushes the tail; with
		// tools there's no real streaming, so send the full amount here. The reasoning chain
		// is the same, and must be flushed before the body -- to keep the "think first, then
		// answer" order.
		if res != nil && res.Reasoning != "" {
			if rest := remainingOf(res.Reasoning, res.EmittedReasoning); rest != "" {
				sse.SendReasoning(rest)
			}
		}
		// Flushing the tail must compare against **what was actually sent to the client**.
		// When the gate was used, res.Emitted contains the raw fence, so comparing the prefix
		// with it won't match and the whole tail is dropped.
		if rest := remainingOf(text, sentText(res, gate)); rest != "" {
			sse.SendContent(rest)
		}
		if len(toolCalls) > 0 {
			sse.SendToolCalls(toolCalls)
		}
		sse.Finish(finish, usage)
		return
	}

	writeJSON(w, 200, map[string]interface{}{
		"id":      cid,
		"object":  "chat.completion",
		"created": created,
		"model":   modelName,
		"choices": []map[string]interface{}{{
			"index":         0,
			"message":       msg,
			"finish_reason": finish,
		}},
		"usage": usageOf(prompt, text, res),
	})
}

// usageOf is a convenience wrapper over buildUsageWithReasoning; res may be nil.
func usageOf(prompt, text string, res *StreamResult) map[string]int {
	r := ""
	if res != nil {
		r = res.Reasoning
	}
	return buildUsageWithReasoning(prompt, text, r, false)
}

// remainingText returns the part of the final text not yet sent via onDelta.
// Under real streaming this is usually just a little at the end or empty; without real
// streaming, Emitted is empty and the full text is returned.
func remainingText(text string, res *StreamResult) string {
	if res == nil {
		return text
	}
	return remainingOf(text, res.Emitted)
}

// sentText returns the body actually sent to the client this time.
// Without the fence gate it's what deltaTracker emitted; with the gate the gate is
// authoritative -- the gate held back the fence, so it's not the same text as res.Emitted.
func sentText(res *StreamResult, gate *toolFenceGate) string {
	if gate != nil {
		return gate.Sent()
	}
	if res == nil {
		return ""
	}
	return res.Emitted
}

// remainingOf returns the tail of full not yet sent. Returns the full text when emitted is empty.
func remainingOf(full, emitted string) string {
	if emitted == "" {
		return full
	}
	if strings.HasPrefix(full, emitted) {
		return full[len(emitted):]
	}
	// The prefix doesn't match (the upstream rewrote it midway); what was sent can't be taken
	// back, so don't flush more, to avoid duplication.
	logf("[stream] end-of-stream flush abandoned: sent content is not a prefix of the final body (sent %d bytes, final %d bytes, common prefix %d bytes)",
		len(emitted), len(full), commonPrefixLen(full, emitted))
	return ""
}

// handleResponses implements OpenAI's /v1/responses (Codex CLI format).
func handleResponses(w http.ResponseWriter, r *http.Request) {
	body, status, err := readAPIBody(w, r)
	if err != nil {
		writeJSON(w, status, map[string]interface{}{"error": map[string]string{"message": err.Error()}})
		return
	}
	var req map[string]interface{}
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, 400, map[string]interface{}{"error": map[string]string{"message": "invalid JSON"}})
		return
	}

	modelInput := getStr(req, "model")
	if modelInput == "" {
		modelInput = rtCfg().DefaultModel
	}
	modelName, modelCfg, err := resolveModel(modelInput)
	if err != nil {
		writeJSON(w, 400, map[string]interface{}{"error": map[string]string{"message": err.Error()}})
		return
	}
	modelCfg.SourceIP = clientIP(r)
	modelCfg.TraceID = traceFromContext(r.Context())

	messages := responsesToMessages(req)

	toolsRaw, _ := req["tools"].([]interface{})
	var tools []map[string]interface{}
	for _, t := range toolsRaw {
		tm, ok := t.(map[string]interface{})
		if !ok {
			continue
		}
		// Normalize Responses API tool shape to Chat Completions shape.
		if getStr(tm, "type") == "function" && tm["function"] == nil {
			tools = append(tools, map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name":        getStr(tm, "name"),
					"description": getStr(tm, "description"),
					"parameters":  tm["parameters"],
				},
			})
		} else {
			tools = append(tools, tm)
		}
	}

	if err := rejectUnsupported(req, messages); err != nil {
		writeJSON(w, 400, map[string]interface{}{"error": map[string]string{
			"message": err.Error(), "type": "invalid_request_error"}})
		return
	}

	images, err := collectImages(messages, "")
	if err != nil {
		writeJSON(w, 400, map[string]interface{}{"error": map[string]string{
			"message": err.Error(), "type": "invalid_request_error"}})
		return
	}

	prompt, latest := messagesToPrompt(messages, tools, req["tool_choice"])
	if strings.TrimSpace(prompt) == "" && len(images) == 0 {
		writeJSON(w, 400, map[string]interface{}{"error": map[string]string{"message": "empty input"}})
		return
	}

	stream, _ := req["stream"].(bool)
	rid := "resp_" + randHex(16)
	mid := "msg_" + randHex(12)

	// The Responses streaming protocol requires declaring an item with
	// response.output_item.added first, before output_text.delta can be sent for it; omitting
	// it makes strict clients like Codex report "OutputTextDelta without active item".
	// msgIndex/nextIdx assign a sequence number to each output item, and ensureMsg lazily
	// declares the message item (sent only on the first delta, so a pure tool-call turn
	// doesn't send an empty message).
	msgIndex := -1
	nextIdx := 0
	var ensureMsg func()

	// Streaming must send the headers and response.created first, before deltas can be pushed
	// as they're received. The cost is that once the stream is open the HTTP status code
	// can't be changed, and an upstream failure can only be signaled with a response.failed
	// event -- the same tradeoff as the /v1/chat/completions path.
	var writeEvent func(string, interface{})
	var emitDelta func(string)
	var gate *toolFenceGate
	var onDelta func(string)
	var ka *streamKeepalive
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no") // turn off the reverse proxy's SSE buffering, see sse.go
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.WriteHeader(200)
		flusher, _ := w.(http.Flusher)
		writeEvent = func(eventType string, payload interface{}) {
			pj, _ := json.Marshal(payload)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventType, pj)
			if flusher != nil {
				flusher.Flush()
			}
		}
		writeEvent("response.created", map[string]interface{}{
			"type": "response.created",
			"response": map[string]interface{}{
				"id":     rid,
				"object": "response",
				"status": "in_progress",
				"model":  modelName,
				"output": []interface{}{},
			},
		})
		ensureMsg = func() {
			if msgIndex >= 0 {
				return
			}
			msgIndex = nextIdx
			nextIdx++
			writeEvent("response.output_item.added", map[string]interface{}{
				"type":         "response.output_item.added",
				"output_index": msgIndex,
				"item": map[string]interface{}{
					"id": mid, "type": "message", "role": "assistant",
					"status": "in_progress", "content": []interface{}{},
				},
			})
			writeEvent("response.content_part.added", map[string]interface{}{
				"type": "response.content_part.added", "item_id": mid,
				"output_index": msgIndex, "content_index": 0,
				"part": map[string]interface{}{"type": "output_text", "text": "", "annotations": []interface{}{}},
			})
		}
		emitDelta = func(d string) {
			ensureMsg()
			writeEvent("response.output_text.delta", map[string]interface{}{
				"type":          "response.output_text.delta",
				"item_id":       mid,
				"output_index":  msgIndex,
				"content_index": 0,
				"delta":         d,
			})
		}
		// The same fence gate as the chat path: with tools, only let through the part definitely not in a fence.
		if len(tools) == 0 {
			onDelta = emitDelta
		} else {
			gate = newToolFenceGate(emitDelta)
			onDelta = gate.Push
		}
		// On this path the response headers are sent at the start, so keepalive has no status-code-locking cost.
		ka = startKeepalive(func() {
			fmt.Fprint(w, ": ping\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		})
		onDelta = ka.guard(onDelta)
	}

	// Pass nil for onReasoning: the Responses API has its own reasoning event shape, which
	// isn't interchangeable with chat's reasoning_content, so this path doesn't expose the
	// reasoning chain for now.
	var text string
	var toolCalls []ToolCall
	var res *StreamResult
	if rtCfg().MultiTurn && len(images) == 0 && modelCfg.Tool == 0 {
		text, toolCalls, res, err = callGeminiConv(messages, modelCfg, tools, req["tool_choice"], onDelta, nil, conversationOptions{requestScope: conversationRequestScope(r, getStr(req, "prompt_cache_key"), getStr(req, "user"))})
	} else {
		text, toolCalls, res, err = callGemini(prompt, latest, modelCfg, tools, images, onDelta, nil)
	}
	ka.Stop()
	if err != nil {
		mde, downgraded := err.(*ModelDowngradedError)
		status := 502
		if downgraded {
			status = 429
		}
		recordRequest("responses", modelName, prompt, "", res, status, err.Error(), stream, captureClient(r))
		if stream {
			errObj := map[string]string{"message": err.Error()}
			if downgraded {
				errObj["code"] = "model_downgraded"
			}
			writeEvent("response.failed", map[string]interface{}{
				"type": "response.failed",
				"response": map[string]interface{}{
					"id":     rid,
					"object": "response",
					"status": "failed",
					"model":  modelName,
					"error":  errObj,
				},
			})
			return
		}
		if downgraded {
			writeModelDowngraded(w, mde)
			return
		}
		if ptl, ok := err.(*PromptTooLongError); ok {
			// Report 400 explicitly rather than send it and let the upstream truncate the
			// user's question -- that way the client gets an off-the-point 200 and can't tell
			// the request never really got through.
			writeJSON(w, 400, map[string]interface{}{"error": map[string]string{
				"message": ptl.Error(), "type": "invalid_request_error",
				"code": "context_length_exceeded"}})
			return
		}
		if rle, ok := err.(*RateLimitError); ok {
			writeJSON(w, 429, map[string]interface{}{"error": map[string]string{
				"message": rle.Error(),
				"type":    "rate_limit_exceeded",
				"code":    "ip_slot_full",
			}})
			return
		}
		writeJSON(w, 502, map[string]interface{}{"error": map[string]string{"message": "upstream error: " + err.Error()}})
		return
	}

	var output []map[string]interface{}
	for _, tc := range toolCalls {
		output = append(output, map[string]interface{}{
			"type":      "function_call",
			"id":        tc.ID,
			"call_id":   tc.ID,
			"name":      tc.Function.Name,
			"arguments": tc.Function.Arguments,
			"status":    "completed",
		})
	}
	if text != "" || len(toolCalls) == 0 {
		output = append(output, map[string]interface{}{
			"type":   "message",
			"id":     mid,
			"role":   "assistant",
			"status": "completed",
			"content": []map[string]interface{}{{
				"type":        "output_text",
				"text":        text,
				"annotations": []interface{}{},
			}},
		})
	}

	recordRequest("responses", modelName, prompt, text, res, 200, "", stream, captureClient(r))
	if stream {
		// Flush the tail the gate held back or the prefix diff skipped, then send the terminal events.
		if rest := remainingOf(text, sentText(res, gate)); rest != "" {
			emitDelta(rest)
		}
		for _, item := range output {
			switch item["type"] {
			case "function_call":
				// The tool-call item also has to be wrapped added -> done, or Codex won't recognize it.
				idx := nextIdx
				nextIdx++
				writeEvent("response.output_item.added", map[string]interface{}{
					"type": "response.output_item.added", "output_index": idx, "item": item,
				})
				writeEvent("response.function_call_arguments.done", map[string]interface{}{
					"type":      "response.function_call_arguments.done",
					"item_id":   item["id"],
					"call_id":   item["call_id"],
					"name":      item["name"],
					"arguments": item["arguments"],
				})
				writeEvent("response.output_item.done", map[string]interface{}{
					"type": "response.output_item.done", "output_index": idx, "item": item,
				})
			case "message":
				ensureMsg() // when there was no delta but there is a body, declare the message item here
				if cps, ok := item["content"].([]map[string]interface{}); ok {
					for ci, cp := range cps {
						writeEvent("response.output_text.done", map[string]interface{}{
							"type":          "response.output_text.done",
							"item_id":       item["id"],
							"output_index":  msgIndex,
							"content_index": ci,
							"text":          cp["text"],
						})
						writeEvent("response.content_part.done", map[string]interface{}{
							"type": "response.content_part.done", "item_id": item["id"],
							"output_index": msgIndex, "content_index": ci,
							"part": map[string]interface{}{"type": "output_text", "text": cp["text"], "annotations": []interface{}{}},
						})
					}
				}
				writeEvent("response.output_item.done", map[string]interface{}{
					"type": "response.output_item.done", "output_index": msgIndex, "item": item,
				})
			}
		}
		respObj := map[string]interface{}{
			"id":     rid,
			"object": "response",
			"status": "completed",
			"model":  modelName,
			"output": output,
			"usage":  buildUsage(prompt, text, true),
		}
		writeEvent("response.completed", map[string]interface{}{
			"type":     "response.completed",
			"response": respObj,
		})
		return
	}

	writeJSON(w, 200, map[string]interface{}{
		"id":         rid,
		"object":     "response",
		"created_at": time.Now().Unix(),
		"status":     "completed",
		"model":      modelName,
		"output":     output,
		"usage":      buildUsage(prompt, text, true),
	})
}
