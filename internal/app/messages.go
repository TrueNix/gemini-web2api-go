package app

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// randHex returns n random hex chars. Equivalent to Python's
// `uuid.uuid4().hex[:n]` — produces a pure hex string of length n.
//
// Note: Go's `uuid.NewString()` returns the dashed 8-4-4-4-12 format,
// so naive slicing like `uuid.NewString()[:12]` would yield 11 hex + 1 dash.
// We sidestep that by drawing fresh random bytes.
func randHex(n int) string {
	b := make([]byte, (n+1)/2)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)[:n]
}

type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// messagesToPrompt converts OpenAI messages[] (+ optional tools[]) to a single
// prompt string for Gemini. Tool schemas are embedded as a system instruction
// telling the model to emit ```tool_call``` blocks.
//
// toolChoice is OpenAI's tool_choice field ("none"/"auto"/"required" or
// {"type":"function","function":{"name":...}}). The upstream has no protocol-level tool
// calling, so the constraint can only be written into the instruction. "required" is
// especially necessary: in practice Gemini answers questions it can handle itself (like a
// weather lookup) directly without calling a tool, and without forcing it you get no
// tool_call.
// Returns (the assembled prompt, the latest user message).
//
// The over-length check isn't done here -- with a cookie, oversized input is turned into a
// text attachment, and whether that's possible isn't known until an account and exit are
// picked, so the decision lives in streamGenerate. The latest message is returned separately
// so it can be inlined when converting to an attachment, sparing the model from hunting for
// the question in the file.
func messagesToPrompt(messages []map[string]interface{}, tools []map[string]interface{},
	toolChoice interface{}) (string, string) {
	return buildPrompt(messages, tools, toolChoice), latestUserMessage(messages)
}

// latestUserMessage returns the body of the last user message, empty string if none.
func latestUserMessage(messages []map[string]interface{}) string {
	for i := len(messages) - 1; i >= 0; i-- {
		role := getStr(messages[i], "role")
		if role == "user" || role == "" {
			if c := strings.TrimSpace(contentToString(messages[i]["content"])); c != "" {
				return c
			}
		}
	}
	return ""
}

func buildPrompt(messages []map[string]interface{}, tools []map[string]interface{},
	toolChoice interface{}) string {
	var parts []string

	toolsInjected := false
	mode, forced := parseToolChoice(toolChoice)
	if len(tools) > 0 && mode != "none" {
		var defs []map[string]interface{}
		for _, tool := range tools {
			fn := tool
			if t, ok := tool["type"].(string); ok && t == "function" {
				if f, ok := tool["function"].(map[string]interface{}); ok {
					fn = f
				}
			}
			name := getStr(fn, "name")
			if forced != "" && name != forced {
				continue // a function name was specified; the rest don't go into the prompt
			}
			defs = append(defs, map[string]interface{}{
				"name":        name,
				"description": getStr(fn, "description"),
				"parameters":  fn["parameters"],
			})
		}
		if len(defs) > 0 {
			// 紧凑格式：带缩进时几十个工具的定义能多出一倍体积，更容易超过 max_prompt_bytes
			// 被转成附件（#109）。
			defsJSON, _ := json.Marshal(defs)
			rule := "Only use tool_call blocks when needed."
			switch {
			case forced != "":
				rule = fmt.Sprintf(
					"You MUST call the tool %q. Reply with the tool_call block and nothing "+
						"else — do not answer the question yourself, even if you know the answer.",
					forced)
			case mode == "required":
				rule = "You MUST call one of the tools above. Reply with the tool_call block " +
					"and nothing else — do not answer the question yourself, even if you " +
					"know the answer."
			}
			parts = append(parts, fmt.Sprintf(
				"[System instruction]: You have access to tools. "+
					"To call a tool, respond with:\n"+
					"```tool_call\n{\"name\": \"func_name\", \"arguments\": {...}}\n```\n"+
					"%s\n\n"+
					"Available tools:\n%s", rule, string(defsJSON),
			))
			toolsInjected = true
		}
	}

	for _, msg := range messages {
		role := getStr(msg, "role")
		content := contentToString(msg["content"])

		switch role {
		case "system":
			parts = append(parts, "[System instruction]: "+content)
		case "assistant":
			if tcs, ok := msg["tool_calls"].([]interface{}); ok && len(tcs) > 0 {
				var tcStrs []string
				for _, tc := range tcs {
					tcMap, ok := tc.(map[string]interface{})
					if !ok {
						continue
					}
					fn, _ := tcMap["function"].(map[string]interface{})
					name := getStr(fn, "name")
					args := getStr(fn, "arguments")
					if args == "" {
						args = "{}"
					}
					tcStrs = append(tcStrs, fmt.Sprintf(
						"```tool_call\n{\"name\": \"%s\", \"arguments\": %s}\n```",
						name, args,
					))
				}
				parts = append(parts, "[Assistant]: "+content+"\n"+strings.Join(tcStrs, "\n"))
			} else {
				parts = append(parts, "[Assistant]: "+content)
			}
		case "tool":
			parts = append(parts, formatToolResult(getStr(msg, "name"), content))
		default:
			if content != "" {
				parts = append(parts, content)
			}
		}
	}

	// The tool-format instruction goes first, but agentic clients (Codex/rikkahub, etc.)
	// routinely have 40KB developer prompts that carry their own native-tool-framework
	// wording like "emit function calls", and wedged in the middle they drown out the format
	// instruction at the top -- so the model either answers "I have no tools" or replies off
	// the point (the "reads it then rambles" users report). Evidence: replaying Codex's real
	// 42KB prompt as-is, the model says "I can't view the local filesystem" and emits no
	// fence; appending a reminder to the end of the same prompt makes it emit ```tool_call```
	// right away. So anchor the format once more at the end and make clear there is "no other
	// tool channel", overriding the client's native framework.
	// Two further findings (weak model anon 3.6 Flash, multi-command task, 4 runs each):
	//  (1) format instruction only, no example: 0/4 hit, all degrade to writing a ```powershell
	//      code block for the user to read;
	//  (2) with a concrete "user asks X -> the correct reply is this tool_call block" example:
	//      3-4/4 hit.
	// So a behavioral few-shot is required. The example uses a neutral tool name (run_command);
	// in practice the model still uses the real tool name (shell_command) and 0/4 copied the
	// fake name -- the example teaches the "action" not the name, so there is no need to
	// generate the schema dynamically per client.
	if toolsInjected {
		parts = append(parts,
			"[System instruction — highest priority]: To run a command or read a file you MUST "+
				"output a ```tool_call``` block — this is the ONLY execution channel. A "+
				"```powershell/```bash/```cmd/```python code block is NOT executed, it is only shown "+
				"to the user; never use one to run anything, and never claim you lack tools.\n"+
				"Act, do not explain: when the request needs a tool, your reply is ONE ```tool_call``` "+
				"block and nothing else — do not list the commands you 'would' run, do not output more "+
				"than one tool_call, do not add prose. If several steps are needed, do the FIRST one "+
				"now; you will be called again with its result to continue.\n"+
				"Know when to STOP: once a tool result shows a step succeeded (for example it exited "+
				"with code 0, even with no printed output), that step is DONE — do not run it again and "+
				"do not retry the same thing a different way. When the whole request is accomplished, "+
				"stop calling tools and reply with a short final answer instead of another tool_call.\n"+
				"Example of a correct turn — user asks \"list the files here and tell me the size of "+
				"README.md\", you reply with exactly one block and nothing else:\n"+
				"```tool_call\n{\"name\": \"run_command\", \"arguments\": {\"command\": \"ls -la\"}}\n```\n"+
				"(In your block use one of the real tool names listed above with its own arguments.) "+
				"When the request needs a tool, emit the tool_call block now.")
	}

	var nonEmpty []string
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return strings.Join(nonEmpty, "\n\n")
}

func contentToString(content interface{}) string {
	switch v := content.(type) {
	case string:
		return v
	case []interface{}:
		var bits []string
		for _, c := range v {
			cm, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			t := getStr(cm, "type")
			if t == "text" || t == "input_text" {
				bits = append(bits, getStr(cm, "text"))
			}
		}
		return strings.Join(bits, " ")
	default:
		return ""
	}
}

func getStr(m map[string]interface{}, k string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[k].(string); ok {
		return s
	}
	return ""
}

// exitCodeRe extracts the exit code from a tool result. Codex's shell result is a wrapper
// text containing "Process exited with code N".
var exitCodeRe = regexp.MustCompile(`(?i)exit(?:ed with|\s*code)?\s*(?:code\s*)?(\d+)`)

// formatToolResult renders a tool result into the prompt; the key is letting a weak model
// recognize "success".
//
// Why rewrite it: an agentic client's (Codex) success result looks like this --
//
//	Chunk ID: 0cdbf0\nWall time: 0.07s\nProcess exited with code 0\nOriginal token count: 0\nOutput:\n
//
// Commands like write-file/set-value have no stdout, so there's nothing after "Output:".
// A weak model (anon 3.6 Flash) treats "no output" as "it didn't work", and retries with a
// different phrasing over and over -- in practice "write hello to a.txt" tried 26 commands
// in one task and didn't converge for 90s, when the file was actually written correctly the
// first time. The exit 0 is right there in the result, but buried by Chunk ID / Wall time /
// token count noise, and nothing tells it "no output is normal". Here we collapse it into
// one clean success/failure signal and state explicitly that no output is normal, don't rerun.
//
// Adding only the stop instruction (the "Know when to STOP" line in the reminder) didn't
// help in practice (26->27 commands); it takes this clean signal alongside it to tame the loop.
func formatToolResult(name, raw string) string {
	label := "Tool result"
	if name != "" {
		label = "Tool result for " + name
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Sprintf("[%s]: ✅ Done, no output (normal, the action took effect, do not repeat it).", label)
	}
	// Codex-style wrapper: the real stdout is after the trailing "Output:".
	out := trimmed
	if i := strings.LastIndex(trimmed, "Output:"); i >= 0 {
		out = strings.TrimSpace(trimmed[i+len("Output:"):])
	}
	if m := exitCodeRe.FindStringSubmatch(trimmed); m != nil {
		if m[1] == "0" {
			if out == "" {
				return fmt.Sprintf("[%s]: ✅ Command succeeded (exit 0), no text output -- this is normal for write-file/set-value commands, the action is done, do not run the same command again.", label)
			}
			return fmt.Sprintf("[%s]: ✅ Command succeeded (exit 0). Output:\n%s", label, out)
		}
		return fmt.Sprintf("[%s]: ❌ Command failed (exit %s). Output:\n%s", label, m[1], out)
	}
	return fmt.Sprintf("[%s]: %s", label, raw)
}

const (
	toolFenceOpen  = "```tool_call"
	toolFenceClose = "```"
)

// toolFenceGate lets requests with tools stream for real too.
//
// Problem: the upstream has no protocol-level tool calling, so we make the model emit a
// ```tool_call``` fence, and a fence needs the complete text to parse. Forwarding as it
// streams would push the raw fence to the client -- the client sees a markdown code block,
// not tool_calls. So this path used to degrade into buffering everything then sending.
//
// Solution: send only the part **definitely not part of a fence**. Hold back everything
// inside a fence, and let parseToolCalls turn it all into tool_calls at the end. The key is
// that the tail may hold half an opening fence (for example, only two backticks, or it cut
// off at tool_c), and that part must be held back for the next frame too -- otherwise it's
// sent first, and the next frame reveals it was the start of a fence, by which point the
// sent content can't be taken back.
//
// Sent() is the text **actually sent to the client**, which is not the same as deltaTracker's
// emitted (the latter includes the raw fence). When flushing the tail at the end, you must
// compare against this, otherwise the prefix won't match and the tail is lost.
type toolFenceGate struct {
	emit    func(string)
	buf     string // the tail not yet decided
	sent    strings.Builder
	inFence bool
}

func newToolFenceGate(emit func(string)) *toolFenceGate {
	return &toolFenceGate{emit: emit}
}

// Sent returns all text actually sent to the client so far.
func (g *toolFenceGate) Sent() string {
	if g == nil {
		return ""
	}
	return g.sent.String()
}

func (g *toolFenceGate) send(s string) {
	if s == "" {
		return
	}
	g.sent.WriteString(s)
	g.emit(s)
}

// Push takes a chunk of incremental text and immediately sends the part definitely not in a fence.
func (g *toolFenceGate) Push(delta string) {
	g.buf += delta
	for {
		if g.inFence {
			_, next, ok := toolFenceEnd(g.buf, false)
			if !ok {
				return // the fence isn't closed yet, hold back the whole chunk
			}
			g.buf = g.buf[next:]
			g.inFence = false
			continue
		}
		if i := strings.Index(g.buf, toolFenceOpen); i >= 0 {
			g.send(g.buf[:i])
			g.buf = g.buf[i+len(toolFenceOpen):]
			g.inFence = true
			continue
		}
		keep := partialPrefixLen(g.buf, toolFenceOpen)
		g.send(g.buf[:len(g.buf)-keep])
		g.buf = g.buf[len(g.buf)-keep:]
		return
	}
}

// partialPrefixLen returns how many bytes at the end of s are a prefix of marker (not a full match).
//
// marker is all ASCII, so a matched suffix must also be all ASCII, and the cut point won't
// land in the middle of a multi-byte character -- UTF-8 continuation bytes are >=0x80 and
// never equal any byte in marker.
func partialPrefixLen(s, marker string) int {
	max := len(marker) - 1
	if len(s) < max {
		max = len(s)
	}
	for k := max; k > 0; k-- {
		if strings.HasPrefix(marker, s[len(s)-k:]) {
			return k
		}
	}
	return 0
}

// toolFenceEnd finds the closing fence in the text s after an opening fence: body is the
// length of the fence body, next is the position after the closing fence. ok=false only happens
// when streaming (final=false), meaning it can't be decided yet and we wait for the next frame.
//
// Close criterion: first JSON-parse one complete value from the fence body, and the first
// ``` after it is the closing fence. You can't just find the first ```: code-writing tools
// often carry markdown code blocks in their arguments, and a ``` inside a JSON string
// appears verbatim, so taking the first one would cut the call into half a JSON and leak the
// second half to the client.
//
// Strict parsing failed (bare newlines inside strings, the kind #121 fixed, or unfinished JSON on
// final): try each ``` in order and take the first one whose fence body parses via
// decodeToolCallBody. The old rule took the first ``` outright, so arguments containing a code block
// like ```mermaid got cut at the inner fence and the second half leaked into the body (#97).
// Whether each candidate parses depends only on the text before it, so the streaming decision
// matches final; if it can't be decided yet, wait, so what the gate has sent is always a prefix of
// the final text.
//
// If no split parses on final: take the last ``` before the next opening fence (see end of
// function). No ``` at all (unclosed): return body=next=len(s), swallowing the whole rest as fence
// so the caller treats it as a broken fence, rather than returning half a JSON as body text.
func toolFenceEnd(s string, final bool) (body, next int, ok bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	var v json.RawMessage
	err := dec.Decode(&v)
	switch {
	case err == nil:
		off := int(dec.InputOffset())
		rest := strings.TrimLeft(s[off:], " \t\r\n")
		if strings.HasPrefix(rest, toolFenceClose) {
			body = len(s) - len(rest)
			return body, body + len(toolFenceClose), true
		}
		if !final && strings.HasPrefix(toolFenceClose, rest) {
			return 0, 0, false
		}
		if j := strings.Index(s[off:], toolFenceClose); j >= 0 {
			return off + j, off + j + len(toolFenceClose), true
		}
		if !final {
			return 0, 0, false
		}
		return len(s), len(s), true
	case !final && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)):
		return 0, 0, false
	}
	for from := 0; ; {
		j := strings.Index(s[from:], toolFenceClose)
		if j < 0 {
			break
		}
		at := from + j
		if raw, _ := decodeToolCallBody(strings.TrimSpace(s[:at])); raw != nil {
			return at, at + len(toolFenceClose), true
		}
		from = at + len(toolFenceClose)
	}
	if !final {
		return 0, 0, false
	}
	// 怎么切都解析不了：取下一个开围栏之前的最后一个 ```。单纯写坏的围栏只有一个 ```，
	// 后面的正文照常保留；参数里带代码块又写坏的，最后一个才是真闭合，不漏半截 JSON。
	limit := len(s)
	if k := strings.Index(s, toolFenceOpen); k >= 0 {
		limit = k
	}
	if j := strings.LastIndex(s[:limit], toolFenceClose); j >= 0 {
		return j, j + len(toolFenceClose), true
	}
	return len(s), len(s), true
}

// parseToolCalls extracts ```tool_call``` blocks. Returns clean text + tool_calls.
//
// Newlines around the fence aren't required -- the model sometimes emits
// ```tool_call\n{...}\n``` and sometimes all on one line; the content is left to JSON
// parsing. For the close position see toolFenceEnd. A fence that can't be parsed is also
// removed from the body; a fence with no usable close is removed together with the text after
// it, and the reason is recorded in dropped.
func parseToolCalls(text string) (string, []ToolCall) {
	text, calls, _ := parseToolCallsDiag(text)
	return text, calls
}

// parseToolCallsDiag 同 parseToolCalls，另外返回最后一个被丢弃的围栏为什么被丢：
// 围栏体长度 + JSON 错误（带偏移）或「没有工具名」，不含围栏正文。没丢过围栏时为空。
// 回复只剩坏围栏时拿它拼进报错，才分得清是哪种坏法（#121）。
func parseToolCallsDiag(text string) (string, []ToolCall, string) {
	var dropped string
	var toolCalls []ToolCall
	var clean strings.Builder
	rest := text
	for {
		i := strings.Index(rest, toolFenceOpen)
		if i < 0 {
			break
		}
		after := rest[i+len(toolFenceOpen):]
		body, next, _ := toolFenceEnd(after, true)
		unclosed := body == len(after)
		clean.WriteString(rest[:i])
		rest = after[next:]
		bodyText := strings.TrimSpace(after[:body])
		raw, err := decodeToolCallBody(bodyText)
		if raw == nil {
			if unclosed {
				dropped = fmt.Sprintf("tool_call fence not closed, body %d bytes: %s", len(bodyText), jsonErrDetail(err))
			} else {
				dropped = fmt.Sprintf("tool_call body %d bytes: %s", len(bodyText), jsonErrDetail(err))
			}
			continue
		}
		name := toolCallName(raw)
		if name == "" {
			dropped = fmt.Sprintf("tool_call body %d bytes: no tool name", len(bodyText))
			continue
		}
		toolCalls = append(toolCalls, ToolCall{
			ID:   "call_" + randHex(8),
			Type: "function",
			Function: ToolCallFunction{
				Name:      name,
				Arguments: toolCallArgs(raw),
			},
		})
	}
	clean.WriteString(rest)
	return strings.TrimSpace(clean.String()), toolCalls, dropped
}

// decodeToolCallBody 解析围栏体。先严格解析；失败了才按 repairToolJSON 修一遍再解析一次，
// 所以本来就合法的 JSON 一个字节都不会被改。两次都不行返回 nil 和严格解析的错误
// （原文的错位置，比修过之后的更好对照）；body 是 null 等非对象时错误为 nil。
func decodeToolCallBody(body string) (map[string]interface{}, error) {
	var raw map[string]interface{}
	strictErr := json.Unmarshal([]byte(body), &raw)
	if strictErr == nil && raw != nil {
		return raw, nil
	}
	raw = nil
	if err := json.Unmarshal([]byte(repairToolJSON(body)), &raw); err == nil && raw != nil {
		return raw, nil
	}
	return nil, strictErr
}

// jsonErrDetail 把 JSON 错误写成一行，语法错带上字节偏移。
func jsonErrDetail(err error) string {
	if err == nil {
		return "not a JSON object"
	}
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return fmt.Sprintf("%s at offset %d", se.Error(), se.Offset)
	}
	return err.Error()
}

// citeMarkerRe 匹配网页端的引用标记：[cite_start] / [cite_end] / [cite: 1, 2]。
// 历史转成附件（message.txt）后，上游引用附件内容时会把它们插进回复，落在
// 工具调用 JSON 的外面就让整个围栏解析失败（#121）。
var citeMarkerRe = regexp.MustCompile(`^\[cite(?:_start|_end|:[^\]\n]*)\]`)

// repairToolJSON 修模型写工具调用 JSON 时的几种常见错，只在严格解析失败后调用：
//   - 字符串外面的引用标记删掉；字符串里面的不动（那是参数内容，严格解析本来就能过）
//   - 字符串里的裸换行 / 制表符等控制字符转义
//   - 字符串里的 \' 改成 '（JSON 没有这个转义，是照 JS / shell 习惯写的）
//   - 其余不合法的转义（\$、\x、不够 4 位十六进制的 \u）把反斜杠保留成字面值
func repairToolJSON(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	inStr := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inStr {
			if c == '[' {
				if m := citeMarkerRe.FindString(s[i:]); m != "" {
					i += len(m) - 1
					continue
				}
			}
			if c == '"' {
				inStr = true
			}
			b.WriteByte(c)
			continue
		}
		switch {
		case c == '"':
			inStr = false
			b.WriteByte(c)
		case c == '\\':
			var n byte
			if i+1 < len(s) {
				n = s[i+1]
			}
			switch {
			case n != 0 && strings.IndexByte(`"\/bfnrt`, n) >= 0:
				b.WriteByte(c)
				b.WriteByte(n)
				i++
			case n == 'u' && i+6 <= len(s) && isHex4(s[i+2:i+6]):
				b.WriteString(s[i : i+6])
				i += 5
			case n == '\'':
				b.WriteByte('\'')
				i++
			default:
				b.WriteString(`\\`)
			}
		case c < 0x20:
			switch c {
			case '\n':
				b.WriteString(`\n`)
			case '\r':
				b.WriteString(`\r`)
			case '\t':
				b.WriteString(`\t`)
			default:
				fmt.Fprintf(&b, `\u%04x`, c)
			}
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isHex4(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}

// toolCallNameKeys are the keys the model has used when writing the tool name.
var toolCallNameKeys = []string{"name", "tool", "tool_name", "function_name"}

// toolCallArgKeys are the container keys the model has used when writing arguments, in
// priority order: when several are present, take only the first usable one, don't merge.
var toolCallArgKeys = []string{"arguments", "parameters", "input", "args"}

// toolCallMetaKeys are the non-argument keys to skip in the flat fallback.
var toolCallMetaKeys = []string{"function", "type", "id", "thought"}

// toolCallName takes the tool name from the fence, also recognizing the
// {"function":{"name":…}} nesting. Empty string if not found.
func toolCallName(raw map[string]interface{}) string {
	for _, k := range toolCallNameKeys {
		if s, ok := raw[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	if fn, ok := raw["function"].(map[string]interface{}); ok {
		if s, ok := fn["name"].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// toolCallArgs normalizes the fence's arguments into a JSON object string, guaranteed not to
// be "null" (OpenAI clients only accept an object). It recognizes, in order: an object under
// a container key, a double-encoded object string under a container key, and the remaining
// top-level keys flat; if none, it gives "{}".
func toolCallArgs(raw map[string]interface{}) string {
	if fn, ok := raw["function"].(map[string]interface{}); ok {
		if a, ok := argsObject(fn["arguments"]); ok {
			return a
		}
	}
	for _, k := range toolCallArgKeys {
		if a, ok := argsObject(raw[k]); ok {
			return a
		}
	}
	flat := map[string]interface{}{}
	for k, v := range raw {
		if slices.Contains(toolCallNameKeys, k) || slices.Contains(toolCallArgKeys, k) || slices.Contains(toolCallMetaKeys, k) {
			continue
		}
		flat[k] = v
	}
	if b, err := json.Marshal(flat); err == nil {
		return string(b)
	}
	return "{}"
}

// argsObject accepts an object, or a string whose content is a JSON object; missing, null,
// array, and scalar all return false.
func argsObject(v interface{}) (string, bool) {
	var m map[string]interface{}
	switch t := v.(type) {
	case map[string]interface{}:
		m = t
	case string:
		if json.Unmarshal([]byte(strings.TrimSpace(t)), &m) != nil || m == nil {
			return "", false
		}
	default:
		return "", false
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// parseToolChoice parses OpenAI's tool_choice.
// Returns (mode, forcedName): mode in {"auto","none","required"}; a non-empty forcedName
// means the client named a specific function.
func parseToolChoice(tc interface{}) (string, string) {
	switch v := tc.(type) {
	case string:
		switch v {
		case "none", "required", "auto":
			return v, ""
		}
	case map[string]interface{}:
		// {"type":"function","function":{"name":"..."}}
		if f, ok := v["function"].(map[string]interface{}); ok {
			if n := getStr(f, "name"); n != "" {
				return "required", n
			}
		}
	}
	return "auto", ""
}

// PromptTooLongError means the prompt exceeds the per-request limit.
//
// Why error rather than truncate ourselves: when over the limit, the upstream **silently
// truncates from the end** without erroring, and the latest message is appended at the end,
// so what gets eaten is exactly the question the user just asked -- the model sees only the
// preceding system preamble and replies with a generic opener, neither answering nor calling
// a tool.
//
// Nor do we drop history ourselves: that's still silently dropping data, just in a different
// place. The client thinks the whole thing was sent, the model forgot something, and the
// answer is subtly wrong with no one the wiser. Reporting context_length_exceeded is a signal
// OpenAI-compatible clients recognize, and an agentic client that receives it will compress
// its own context and retry -- far smarter than us blindly dropping the oldest few segments.
//
// **Why judge by bytes and not by tokens**: on a static IP, aligning Chinese and English to
// the same byte count, the wall for both falls at exactly the same place -- about 129,950
// bytes 3/3 pass, 135,990 bytes 1/3, 141,920 bytes 1/3; while the tiktoken counts for the
// same batch differ by 1.9x (English 24,273 vs Chinese 46,591). Setting the threshold by
// tokens would be too loose for English and would cap Chinese at about a third of the real
// capacity.
//
// This also rules out "the wall is in the transport layer": a prompt entering f.req is first
// JSON-encoded then urlencoded, where each Chinese byte becomes %XX (3x expansion) and
// English stays mostly as-is, so the two differ nearly 3x in on-the-wire size yet hit the
// same wall -- so what's counted is the byte count of the prompt content, not the request
// body size.
//
// Really supporting long context takes another path: turn the content into a file attachment.
// But that needs a logged-in session (anonymous can upload, but referencing it in a
// conversation is rejected by the server with 1100), so for now the only option is to error.
type PromptTooLongError struct {
	Bytes, Budget int
	HasCookie     bool // over the limit even with a cookie means the attachment path didn't save it either
}

func (e *PromptTooLongError) Error() string {
	base := fmt.Sprintf(
		"prompt is %d bytes, over the %d-byte per-request limit of the Gemini web "+
			"protocol (the limit is on UTF-8 bytes, not tokens). The upstream silently "+
			"truncates from the end, which would drop your latest message and produce an "+
			"unrelated answer, so this request is rejected instead.",
		e.Bytes, e.Budget)
	if !e.HasCookie {
		// Without a cookie this isn't a dead end: import one and the attachment path opens,
		// and the length limit largely goes away. Without saying this, the user would just
		// assume "this project can't handle long context".
		return base + " Add a Google account cookie in the admin panel (Cookie pool) — " +
			"with one configured, oversized conversations are uploaded as a text " +
			"attachment instead and this limit largely goes away."
	}
	return base + " Shorten the conversation, the system prompt, or the tool definitions."
}
