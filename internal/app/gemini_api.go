package app

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// Endpoints shaped like Google's native Gemini API (/v1beta/models/...), for clients that
// only speak the Google format: Google's genai SDK, the Google provider of gateways like Bifrost.
//
// Format translation only: the request is translated into OpenAI messages / tools, runs through
// the same callGemini chain as /v1/chat/completions, and the result is translated back into
// candidates / usageMetadata. Function calling also uses the same ```tool_call``` fence (upstream
// has no protocol-level tool calling, see buildPrompt); here we only convert
// functionDeclarations / functionCall / functionResponse to and from it.
//
// Sampling params in generationConfig (temperature / topP / maxOutputTokens …) have no
// corresponding knob upstream, so they are accepted and ignored, same as on the OpenAI side.

// geminiAPIRequest is the part of the generateContent request body that we actually use.
type geminiAPIRequest struct {
	Contents          []geminiContent `json:"contents"`
	SystemInstruction json.RawMessage `json:"systemInstruction"`
	Tools             []struct {
		FunctionDeclarations []struct {
			Name                 string      `json:"name"`
			Description          string      `json:"description"`
			Parameters           interface{} `json:"parameters"`
			ParametersJSONSchema interface{} `json:"parametersJsonSchema"`
		} `json:"functionDeclarations"`
	} `json:"tools"`
	ToolConfig struct {
		FunctionCallingConfig struct {
			Mode                 string   `json:"mode"`
			AllowedFunctionNames []string `json:"allowedFunctionNames"`
		} `json:"functionCallingConfig"`
	} `json:"toolConfig"`
	GenerationConfig struct {
		CandidateCount int `json:"candidateCount"`
		ThinkingConfig struct {
			IncludeThoughts bool `json:"includeThoughts"`
		} `json:"thinkingConfig"`
	} `json:"generationConfig"`
}

type geminiContent struct {
	Role  string       `json:"role"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text       string `json:"text,omitempty"`
	Thought    bool   `json:"thought,omitempty"`
	InlineData *struct {
		MimeType    string `json:"mimeType"`
		Data        string `json:"data"`
		DisplayName string `json:"displayName,omitempty"`
	} `json:"inlineData,omitempty"`
	FileData *struct {
		MimeType string `json:"mimeType"`
		FileURI  string `json:"fileUri"`
	} `json:"fileData,omitempty"`
	FunctionCall *struct {
		ID   string                 `json:"id"`
		Name string                 `json:"name"`
		Args map[string]interface{} `json:"args"`
	} `json:"functionCall,omitempty"`
	FunctionResponse *struct {
		ID       string      `json:"id"`
		Name     string      `json:"name"`
		Response interface{} `json:"response"`
	} `json:"functionResponse,omitempty"`
}

// geminiAPIToMessages translates a Google request into OpenAI messages / tools / tool_choice,
// which can then be passed as-is to messagesToPrompt / collectImages / callGemini.
func geminiAPIToMessages(req *geminiAPIRequest) ([]map[string]interface{}, []map[string]interface{}, interface{}, error) {
	var messages []map[string]interface{}
	if sys := systemInstructionText(req.SystemInstruction); sys != "" {
		messages = append(messages, map[string]interface{}{"role": "system", "content": sys})
	}

	for _, c := range req.Contents {
		var texts []string
		var media []interface{}
		var calls []interface{}
		for _, p := range c.Parts {
			switch {
			case p.FunctionCall != nil:
				args, _ := json.Marshal(p.FunctionCall.Args)
				if p.FunctionCall.Args == nil {
					args = []byte("{}")
				}
				id := p.FunctionCall.ID
				if id == "" {
					id = "call_" + randHex(8)
				}
				calls = append(calls, map[string]interface{}{
					"id": id, "type": "function",
					"function": map[string]interface{}{"name": p.FunctionCall.Name, "arguments": string(args)},
				})
			case p.FunctionResponse != nil:
				// Each functionResponse is one tool message; a content may hold several (parallel calls).
				messages = append(messages, map[string]interface{}{
					"role":         "tool",
					"tool_call_id": p.FunctionResponse.ID,
					"name":         p.FunctionResponse.Name,
					"content":      functionResponseText(p.FunctionResponse.Response),
				})
			case p.InlineData != nil:
				mt, err := normalizeFileMIME(p.InlineData.MimeType)
				if err != nil {
					return nil, nil, nil, err
				}
				src := "data:" + mt + ";base64," + p.InlineData.Data
				var part map[string]interface{}
				if strings.HasPrefix(mt, "image/") || strings.HasPrefix(mt, "video/") {
					part, err = mediaPart(mt, src)
				} else {
					name := p.InlineData.DisplayName
					if name == "" {
						name = fmt.Sprintf("%d_%s", len(media)+1, inlineFileName(mt))
					}
					part = map[string]interface{}{"type": "input_file", "filename": name, "file_data": src}
				}
				if err != nil {
					return nil, nil, nil, err
				}
				media = append(media, part)
			case p.FileData != nil:
				uri := p.FileData.FileURI
				if !strings.HasPrefix(uri, "http://") && !strings.HasPrefix(uri, "https://") {
					return nil, nil, nil, fmt.Errorf("fileData.fileUri %q not supported: only http(s) links "+
						"(there is no Files API here; send the bytes as inlineData instead)", uri)
				}
				part, err := mediaPart(p.FileData.MimeType, uri)
				if err != nil {
					return nil, nil, nil, err
				}
				media = append(media, part)
			case p.Thought:
				// Thought summaries echoed back in history: no longer fed to the model, same as the OpenAI side not sending reasoning_content back.
			default:
				if p.Text != "" {
					texts = append(texts, p.Text)
				}
			}
		}
		text := strings.Join(texts, "\n")

		if c.Role == "model" {
			if text == "" && len(calls) == 0 {
				continue
			}
			m := map[string]interface{}{"role": "assistant", "content": text}
			if len(calls) > 0 {
				m["tool_calls"] = calls
			}
			messages = append(messages, m)
			continue
		}
		// user (and the legacy "function" role that carried functionResponse).
		if len(media) > 0 {
			content := media
			if text != "" {
				content = append([]interface{}{map[string]interface{}{"type": "text", "text": text}}, media...)
			}
			messages = append(messages, map[string]interface{}{"role": "user", "content": content})
		} else if text != "" {
			messages = append(messages, map[string]interface{}{"role": "user", "content": text})
		}
	}

	fc := req.ToolConfig.FunctionCallingConfig
	allowed := map[string]bool{}
	for _, n := range fc.AllowedFunctionNames {
		allowed[n] = true
	}
	var tools []map[string]interface{}
	for _, t := range req.Tools {
		for _, d := range t.FunctionDeclarations {
			if len(allowed) > 0 && !allowed[d.Name] {
				continue
			}
			params := d.Parameters
			if params == nil {
				params = d.ParametersJSONSchema
			}
			tools = append(tools, map[string]interface{}{
				"type": "function",
				"function": map[string]interface{}{
					"name": d.Name, "description": d.Description, "parameters": params,
				},
			})
		}
	}

	var toolChoice interface{} = "auto"
	switch strings.ToUpper(fc.Mode) {
	case "NONE":
		toolChoice = "none"
	case "ANY":
		toolChoice = "required"
		if len(fc.AllowedFunctionNames) == 1 {
			toolChoice = map[string]interface{}{"type": "function",
				"function": map[string]interface{}{"name": fc.AllowedFunctionNames[0]}}
		}
	}
	return messages, tools, toolChoice, nil
}

// systemInstructionText extracts the text of systemInstruction: the standard form is a Content
// ({parts:[{text}]}), but a plain string is also accepted.
func systemInstructionText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var c geminiContent
	if json.Unmarshal(raw, &c) != nil {
		return ""
	}
	var bits []string
	for _, p := range c.Parts {
		if p.Text != "" {
			bits = append(bits, p.Text)
		}
	}
	return strings.Join(bits, "\n")
}

// functionResponseText converts functionResponse.response into tool-result text.
// When there is a single string field (the most common wrapping, e.g. {"output": "..."} /
// {"result": "..."}) it takes that string itself, so formatToolResult can recognize the exit
// code inside it; otherwise it marshals to JSON as-is.
func functionResponseText(resp interface{}) string {
	if m, ok := resp.(map[string]interface{}); ok && len(m) == 1 {
		for _, v := range m {
			if s, ok := v.(string); ok {
				return s
			}
		}
	}
	if s, ok := resp.(string); ok {
		return s
	}
	b, _ := json.Marshal(resp)
	return string(b)
}

// mediaPart converts an image / video into the image_url / video_url of OpenAI content by mime.
// Remote fileData only takes the image/video download path; other types must use inlineData with bytes and a filename.
func mediaPart(mime, src string) (map[string]interface{}, error) {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": src}}, nil
	case strings.HasPrefix(mime, "video/"):
		return map[string]interface{}{"type": "video_url", "video_url": map[string]interface{}{"url": src}}, nil
	}
	return nil, fmt.Errorf("%s input not supported: remote fileData supports image/* and video/*; use inlineData for other files", mime)
}

// geminiStatus maps an HTTP status code to the status string in Google's error body.
func geminiStatus(code int) string {
	switch code {
	case 400:
		return "INVALID_ARGUMENT"
	case 401:
		return "UNAUTHENTICATED"
	case 404:
		return "NOT_FOUND"
	case 405:
		return "METHOD_NOT_ALLOWED"
	case 429:
		return "RESOURCE_EXHAUSTED"
	}
	return "UNAVAILABLE"
}

func writeGeminiError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]interface{}{"error": map[string]interface{}{
		"code": code, "message": msg, "status": geminiStatus(code)}})
}

// writeGeminiCallError uses the same dispatch as the two OpenAI paths: downgrade 429, too long 400, rate-limited 429, everything else 502.
func writeGeminiCallError(w http.ResponseWriter, err error) {
	switch e := err.(type) {
	case *ModelDowngradedError:
		if e.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(e.RetryAfter.Seconds()))))
		}
		writeGeminiError(w, 429, e.Error())
	case *PromptTooLongError:
		writeGeminiError(w, 400, e.Error())
	case *RateLimitError:
		writeGeminiError(w, 429, e.Error())
	default:
		writeGeminiError(w, 502, "upstream error: "+err.Error())
	}
}

func geminiModelInfo(name string, c ModelConfig) map[string]interface{} {
	return map[string]interface{}{
		"name":                       "models/" + name,
		"baseModelId":                name,
		"version":                    Version,
		"displayName":                name,
		"description":                c.Desc,
		"supportedGenerationMethods": []string{"generateContent", "streamGenerateContent", "countTokens"},
	}
}

// handleGeminiModels: GET /v1beta/models, the same list as /v1/models.
func handleGeminiModels(w http.ResponseWriter, r *http.Request) {
	if r.Method == "OPTIONS" {
		handleOptions(w, r)
		return
	}
	if r.Method != "GET" {
		writeGeminiError(w, 405, "method not allowed")
		return
	}
	all := availableModels()
	names := make([]string, 0, len(all))
	for n := range all {
		names = append(names, n)
	}
	sort.Strings(names)
	models := make([]interface{}, 0, len(names))
	for _, n := range names {
		models = append(models, geminiModelInfo(n, all[n]))
	}
	writeJSON(w, 200, map[string]interface{}{"models": models})
}

// handleV1GeminiAction routes /v1/models/{model}:{action} to the Gemini endpoints. Since
// google-genai 3.0.0, with a custom base_url the default api_version is v1, so requests hit
// /v1/models/…:generateContent instead of /v1beta. Only actions with a colon are accepted:
// a colon-less GET /v1/models/{id} is OpenAI's "get one model" shape, whose response body
// differs, so they are not mixed and it stays a 404.
func handleV1GeminiAction(w http.ResponseWriter, r *http.Request) {
	if !strings.Contains(strings.TrimPrefix(r.URL.Path, "/v1/models/"), ":") {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	handleGeminiModelItem(w, r)
}

// handleGeminiModelItem dispatches /v1beta/models/{model}[:action] (and /v1/models/{model}:action).
func handleGeminiModelItem(w http.ResponseWriter, r *http.Request) {
	if r.Method == "OPTIONS" {
		handleOptions(w, r)
		return
	}
	rest := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v1beta/models/"), "/v1/models/")
	model, action := rest, ""
	if i := strings.LastIndex(rest, ":"); i >= 0 {
		model, action = rest[:i], rest[i+1:]
	}
	switch {
	case action == "" && r.Method == "GET":
		name, c, err := resolveModel(model)
		if err != nil {
			writeGeminiError(w, 404, err.Error())
			return
		}
		writeJSON(w, 200, geminiModelInfo(name, c))
	case r.Method != "POST":
		writeGeminiError(w, 405, "method not allowed")
	case action == "generateContent":
		handleGenerateContent(w, r, model)
	case action == "streamGenerateContent":
		handleStreamGenerateContent(w, r, model)
	case action == "countTokens":
		handleGeminiCountTokens(w, r)
	default:
		writeGeminiError(w, 404, fmt.Sprintf("unsupported method %q", action))
	}
}

// parseGeminiRequest reads the request body and translates it into OpenAI messages. On error it has already written a 400.
func parseGeminiRequest(w http.ResponseWriter, r *http.Request) (*geminiAPIRequest, []map[string]interface{},
	[]map[string]interface{}, interface{}, bool) {
	body, status, err := readAPIBody(w, r)
	if err != nil {
		writeGeminiError(w, status, err.Error())
		return nil, nil, nil, nil, false
	}
	var req geminiAPIRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeGeminiError(w, 400, "invalid JSON: "+err.Error())
		return nil, nil, nil, nil, false
	}
	messages, tools, toolChoice, err := geminiAPIToMessages(&req)
	if err != nil {
		writeGeminiError(w, 400, err.Error())
		return nil, nil, nil, nil, false
	}
	return &req, messages, tools, toolChoice, true
}

// handleGeminiCountTokens: counts the assembled prompt with the same tiktoken measure as usage.
// Only an estimate — upstream has no token-count endpoint.
func handleGeminiCountTokens(w http.ResponseWriter, r *http.Request) {
	_, messages, tools, toolChoice, ok := parseGeminiRequest(w, r)
	if !ok {
		return
	}
	prompt, _ := messagesToPrompt(messages, tools, toolChoice)
	writeJSON(w, 200, map[string]interface{}{"totalTokens": countTokens(prompt)})
}

// geminiTurn is the result of one generation, used to build candidates.
type geminiTurn struct {
	text      string
	reasoning string
	calls     []ToolCall
	artifacts []MediaArtifact
}

// newGeminiTurn pulls out of the callGemini result what should be returned to the client.
// For media models callGemini has already spliced the artifacts into the body as data URLs
// (that is the form for OpenAI clients); here we switch back to native inlineData: the body is
// re-read from raw, and each artifact becomes its own part.
func newGeminiTurn(text string, calls []ToolCall, res *StreamResult) geminiTurn {
	t := geminiTurn{text: text, calls: calls}
	if res != nil {
		t.reasoning = res.Reasoning
		if len(res.Artifacts) > 0 {
			t.artifacts = res.Artifacts
			t.text = strings.TrimSpace(extractResponseText(res.Raw))
		}
	}
	return t
}

// callParts translates tool calls into functionCall parts.
func callParts(calls []ToolCall) []interface{} {
	var parts []interface{}
	for _, tc := range calls {
		args := map[string]interface{}{}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		parts = append(parts, map[string]interface{}{"functionCall": map[string]interface{}{
			"id": tc.ID, "name": tc.Function.Name, "args": args}})
	}
	return parts
}

func artifactParts(arts []MediaArtifact) []interface{} {
	var parts []interface{}
	for _, a := range arts {
		parts = append(parts, map[string]interface{}{"inlineData": map[string]interface{}{
			"mimeType": a.Mime, "data": base64.StdEncoding.EncodeToString(a.Data)}})
	}
	return parts
}

// geminiUsage follows Google's convention: candidatesTokenCount excludes thinking, totalTokenCount includes it.
func geminiUsage(prompt string, t geminiTurn) map[string]int {
	in, out := countTokens(prompt), countTokens(t.text)
	u := map[string]int{"promptTokenCount": in, "candidatesTokenCount": out, "totalTokenCount": in + out}
	if t.reasoning != "" {
		th := countTokens(t.reasoning)
		u["thoughtsTokenCount"] = th
		u["totalTokenCount"] += th
	}
	return u
}

func geminiCandidate(parts []interface{}, finish string) map[string]interface{} {
	c := map[string]interface{}{"content": map[string]interface{}{"role": "model", "parts": parts}, "index": 0}
	if finish != "" {
		c["finishReason"] = finish
	}
	return c
}

// prepareGemini is the first half shared by generateContent / streamGenerateContent:
// parse, pick model, collect images, assemble the prompt. On error it has already written the response.
type geminiCall struct {
	req          *geminiAPIRequest
	modelName    string
	modelCfg     ModelConfig
	messages     []map[string]interface{}
	tools        []map[string]interface{}
	toolChoice   interface{}
	images       []pendingUpload
	prompt       string
	latest       string
	requestScope string
}

func prepareGemini(w http.ResponseWriter, r *http.Request, model string) (*geminiCall, bool) {
	req, messages, tools, toolChoice, ok := parseGeminiRequest(w, r)
	if !ok {
		return nil, false
	}
	modelName, modelCfg, err := resolveModel(model)
	if err != nil {
		writeGeminiError(w, 400, err.Error())
		return nil, false
	}
	modelCfg.SourceIP = clientIP(r)
	modelCfg.TraceID = traceFromContext(r.Context())
	check := map[string]interface{}{}
	if n := req.GenerationConfig.CandidateCount; n > 1 {
		check["n"] = float64(n)
	}
	if err := rejectUnsupported(check, messages); err != nil {
		writeGeminiError(w, 400, err.Error())
		return nil, false
	}
	images, err := collectImages(messages, "")
	if err != nil {
		writeGeminiError(w, 400, err.Error())
		return nil, false
	}
	prompt, latest := messagesToPrompt(messages, tools, toolChoice)
	if strings.TrimSpace(prompt) == "" && len(images) == 0 {
		writeGeminiError(w, 400, "contents is empty")
		return nil, false
	}
	return &geminiCall{req: req, modelName: modelName, modelCfg: modelCfg, messages: messages,
		tools: tools, toolChoice: toolChoice, images: images, prompt: prompt, latest: latest,
		requestScope: conversationRequestScope(r, "", "")}, true
}

// run calls upstream; the multi-turn toggle dispatch matches /v1/chat/completions.
func (g *geminiCall) run(onDelta, onReasoning func(string)) (string, []ToolCall, *StreamResult, error) {
	if rtCfg().MultiTurn && len(g.images) == 0 && g.modelCfg.Tool == 0 {
		return callGeminiConv(g.messages, g.modelCfg, g.tools, g.toolChoice, onDelta, onReasoning,
			conversationOptions{requestScope: g.requestScope, normalizeToolIDs: true})
	}
	return callGemini(g.prompt, g.latest, g.modelCfg, g.tools, g.images, onDelta, onReasoning)
}

// runGeminiCall is the upstream-call step, replaced with a stub in tests.
var runGeminiCall = func(g *geminiCall, onDelta, onReasoning func(string)) (string, []ToolCall, *StreamResult, error) {
	return g.run(onDelta, onReasoning)
}

func handleGenerateContent(w http.ResponseWriter, r *http.Request, model string) {
	g, ok := prepareGemini(w, r, model)
	if !ok {
		return
	}
	text, calls, res, err := runGeminiCall(g, nil, nil)
	if err != nil {
		status := 502
		if _, ok := err.(*ModelDowngradedError); ok {
			status = 429
		}
		recordRequest("gemini.generateContent", g.modelName, g.prompt, "", res, status, err.Error(), false, captureClient(r))
		writeGeminiCallError(w, err)
		return
	}
	recordRequest("gemini.generateContent", g.modelName, g.prompt, text, res, 200, "", false, captureClient(r))

	t := newGeminiTurn(text, calls, res)
	var parts []interface{}
	// The thought summary is only returned when the client asked for it (thinkingConfig.includeThoughts), same as Google.
	if t.reasoning != "" && g.req.GenerationConfig.ThinkingConfig.IncludeThoughts {
		parts = append(parts, map[string]interface{}{"text": t.reasoning, "thought": true})
	}
	if t.text != "" {
		parts = append(parts, map[string]interface{}{"text": t.text})
	}
	parts = append(parts, callParts(t.calls)...)
	parts = append(parts, artifactParts(t.artifacts)...)
	if len(parts) == 0 {
		parts = append(parts, map[string]interface{}{"text": ""})
	}
	writeJSON(w, 200, map[string]interface{}{
		"candidates":    []interface{}{geminiCandidate(parts, "STOP")},
		"usageMetadata": geminiUsage(g.prompt, t),
		"modelVersion":  g.modelName,
		"responseId":    randHex(16),
	})
}

// geminiStream writes the streamGenerateContent response. Two frame formats:
//   - ?alt=sse: SSE, one line per chunk "data: <json>" (the SDK adds this param by default)
//   - without it: a single JSON array, elements written chunk by chunk (Google REST's raw form)
//
// Like sseWriter, the response headers are sent only on the first chunk: errors before the
// stream opens can still return a normal HTTP status code.
type geminiStream struct {
	w       http.ResponseWriter
	flusher http.Flusher
	sse     bool
	n       int // number of chunks written so far
	model   string
	rid     string
}

func (s *geminiStream) Started() bool { return s.n > 0 }

func (s *geminiStream) write(obj interface{}) {
	b, _ := json.Marshal(obj)
	if s.n == 0 {
		if s.sse {
			s.w.Header().Set("Content-Type", "text/event-stream")
			s.w.Header().Set("Cache-Control", "no-cache")
			s.w.Header().Set("X-Accel-Buffering", "no") // disable reverse-proxy buffering of SSE, see sse.go
		} else {
			s.w.Header().Set("Content-Type", "application/json")
		}
		s.w.Header().Set("Access-Control-Allow-Origin", "*")
		s.w.WriteHeader(200)
		if !s.sse {
			io.WriteString(s.w, "[")
		}
	}
	switch {
	case s.sse:
		fmt.Fprintf(s.w, "data: %s\r\n\r\n", b)
	case s.n > 0:
		fmt.Fprintf(s.w, ",\r\n%s", b)
	default:
		s.w.Write(b)
	}
	s.n++
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

func (s *geminiStream) chunk(parts []interface{}, finish string, usage map[string]int) {
	c := map[string]interface{}{
		"candidates":   []interface{}{geminiCandidate(parts, finish)},
		"modelVersion": s.model,
		"responseId":   s.rid,
	}
	if usage != nil {
		c["usageMetadata"] = usage
	}
	s.write(c)
}

func (s *geminiStream) text(d string) {
	s.chunk([]interface{}{map[string]interface{}{"text": d}}, "", nil)
}

// ping is keep-alive (see keepalive.go): send a chunk with empty body. It does not use an SSE
// comment line, because this path also has the JSON-array form, and Google's SDK parses data as
// line-by-line JSON, so a comment line would make it fail to parse; an empty text chunk is a valid
// Gemini response chunk and contributes nothing when the client concatenates the body.
func (s *geminiStream) ping() {
	s.text("")
}

func (s *geminiStream) thought(d string) {
	s.chunk([]interface{}{map[string]interface{}{"text": d, "thought": true}}, "", nil)
}

// fail reports an error after the stream has opened: the HTTP status code can no longer change, so send a Google-shaped error body as the final chunk.
func (s *geminiStream) fail(err error) {
	s.write(map[string]interface{}{"error": map[string]interface{}{
		"code": 502, "message": err.Error(), "status": geminiStatus(502)}})
	s.end()
}

func (s *geminiStream) end() {
	if !s.sse && s.n > 0 {
		io.WriteString(s.w, "]")
	}
}

func handleStreamGenerateContent(w http.ResponseWriter, r *http.Request, model string) {
	g, ok := prepareGemini(w, r, model)
	if !ok {
		return
	}
	f, _ := w.(http.Flusher)
	st := &geminiStream{w: w, flusher: f, sse: r.URL.Query().Get("alt") == "sse",
		model: g.modelName, rid: randHex(16)}
	includeThoughts := g.req.GenerationConfig.ThinkingConfig.IncludeThoughts

	// With tools, the body passes through the fence gate, same as both OpenAI paths: the raw fence must not be pushed to the client.
	var gate *toolFenceGate
	onDelta := st.text
	if len(g.tools) > 0 {
		gate = newToolFenceGate(st.text)
		onDelta = gate.Push
	}
	var onReasoning func(string)
	if includeThoughts {
		onReasoning = st.thought
	}
	ka := startKeepalive(st.ping)
	onDelta, onReasoning = ka.guard(onDelta), ka.guard(onReasoning)

	text, calls, res, err := runGeminiCall(g, onDelta, onReasoning)
	ka.Stop() // the wrap-up below goes back to single-goroutine writes; Started() must also be checked only after keep-alive has stopped
	if err != nil {
		status := 502
		if _, ok := err.(*ModelDowngradedError); ok {
			status = 429
		}
		recordRequest("gemini.streamGenerateContent", g.modelName, g.prompt, "", res, status, err.Error(), true, captureClient(r))
		if st.Started() {
			st.fail(err)
			return
		}
		writeGeminiCallError(w, err)
		return
	}
	recordRequest("gemini.streamGenerateContent", g.modelName, g.prompt, text, res, 200, "", true, captureClient(r))

	t := newGeminiTurn(text, calls, res)
	// Flush the tail that real streaming did not push: thinking first, body after, keeping the "think first, then answer" order.
	if includeThoughts && res != nil && t.reasoning != "" {
		if rest := remainingOf(t.reasoning, res.EmittedReasoning); rest != "" {
			st.thought(rest)
		}
	}
	var parts []interface{}
	if rest := remainingOf(t.text, sentText(res, gate)); rest != "" {
		parts = append(parts, map[string]interface{}{"text": rest})
	}
	parts = append(parts, callParts(t.calls)...)
	parts = append(parts, artifactParts(t.artifacts)...)
	if len(parts) == 0 {
		parts = append(parts, map[string]interface{}{"text": ""})
	}
	st.chunk(parts, "STOP", geminiUsage(g.prompt, t))
	st.end()
}
