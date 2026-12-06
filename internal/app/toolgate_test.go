package app

import (
	"encoding/json"
	"strings"
	"testing"
)

// feed pushes the whole text into the gate using the given chunking, and returns what is actually sent to the client.
// The chunking must be free to vary: where upstream frame boundaries fall is entirely out of our control, and the gate's result must not depend on it.
func feed(t *testing.T, chunks []string) string {
	t.Helper()
	var got strings.Builder
	g := newToolFenceGate(func(s string) { got.WriteString(s) })
	for _, c := range chunks {
		g.Push(c)
	}
	if got.String() != g.Sent() {
		t.Fatalf("Sent() doesn't match what was actually sent: %q vs %q", g.Sent(), got.String())
	}
	return got.String()
}

// Byte-by-byte feeding is the harshest chunking: every character is a new frame, so a half fence is bound to land on a frame boundary.
func chars(s string) []string {
	var out []string
	for _, r := range s {
		out = append(out, string(r))
	}
	return out
}

func TestToolFenceGate(t *testing.T) {
	cases := []struct {
		name string
		full string
		want string
	}{
		{"pass through unchanged when there is no fence", "你好，今天天气不错。", "你好，今天天气不错。"},
		{
			"send the text before and after the fence, hold back the fence itself",
			"让我查一下。\n```tool_call\n{\"name\": \"get_weather\", \"arguments\": {}}\n```\n查完了。",
			"让我查一下。\n\n查完了。",
		},
		{
			"send nothing at all when the whole thing is a fence",
			"```tool_call\n{\"name\": \"f\", \"arguments\": {}}\n```",
			"",
		},
		{
			"two fences back to back",
			"a\n```tool_call\n{\"name\":\"f\"}\n```\nb\n```tool_call\n{\"name\":\"g\"}\n```\nc",
			"a\n\nb\n\nc",
		},
		{
			// A plain code block is not a tool_call and must not be held back
			"send a plain code block as usual",
			"看这段：\n```python\nprint(1)\n```\n就这样。",
			"看这段：\n```python\nprint(1)\n```\n就这样。",
		},
		{
			// The argument string contains ```: the closing fence is the one after the JSON ends, not the first one
			"code block inside the arguments",
			"写文件。\n```tool_call\n" + fencedArgsCall + "\n```\n写好了。",
			"写文件。\n\n写好了。",
		},
		{
			// JSON 写坏了：流式判定不了闭合位置，围栏之后全部扣住，收尾由 remainingOf 补
			// （见 TestToolFenceGateBrokenFenceTail）
			"围栏里 JSON 写坏了",
			"a\n```tool_call\n{\"name\": f}\n```\nb",
			"a\n",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// All three chunkings must produce the same result
			if got := feed(t, []string{c.full}); got != c.want {
				t.Errorf("whole-text feed: got %q, expected %q", got, c.want)
			}
			if got := feed(t, chars(c.full)); got != c.want {
				t.Errorf("char-by-char feed: got %q, expected %q", got, c.want)
			}
			mid := len(c.full) / 2
			for mid < len(c.full) && !isRuneStart(c.full[mid]) {
				mid++
			}
			if got := feed(t, []string{c.full[:mid], c.full[mid:]}); got != c.want {
				t.Errorf("split-in-half feed: got %q, expected %q", got, c.want)
			}
		})
	}
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// The content the gate sends + parseToolCalls' final text must reassemble into the same body --
// this is the criterion for streaming and non-streaming results agreeing.
func TestToolFenceGateMatchesParse(t *testing.T) {
	full := "让我查一下。\n```tool_call\n{\"name\": \"get_weather\", \"arguments\": {\"city\": \"London\"}}\n```\n查完了。"

	streamed := feed(t, chars(full))
	final, calls := parseToolCalls(full)

	if len(calls) != 1 || calls[0].Function.Name != "get_weather" {
		t.Fatalf("tool call was not parsed: %+v", calls)
	}
	// The streamed output may have more leading/trailing whitespace than the final text (parseToolCalls TrimSpaces at the end).
	if strings.TrimSpace(streamed) != final {
		t.Errorf("streamed %q, final text %q", strings.TrimSpace(streamed), final)
	}
}

// fencedArgsCall is a write-file call whose content has two markdown code blocks (this is exactly what the model emits in practice:
// ``` appears literally inside the JSON string, with newlines and quotes properly escaped).
const fencedArgsCall = `{"name": "write_file", "arguments": {"path": "README.md", "content": "# Foo\n\n` +
	"```" + `bash\npip install foo\n` + "```" + `\n\n` + "```" + `python\nprint(\"hi\")\n` + "```" + `\n"}}`

// The ``` inside the arguments must not truncate the call: the full arguments must be parsed, no half JSON must leak into the body,
// and the streamed output must match the final text.
func TestToolCallWithFencedArgs(t *testing.T) {
	full := "写文件。\n```tool_call\n" + fencedArgsCall + "\n```\n写好了。"
	final, calls := parseToolCalls(full)
	if len(calls) != 1 || calls[0].Function.Name != "write_file" {
		t.Fatalf("tool call was not parsed: %+v, body %q", calls, final)
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments are not valid JSON: %v", err)
	}
	if want := "# Foo\n\n```bash\npip install foo\n```\n\n```python\nprint(\"hi\")\n```\n"; args["content"] != want {
		t.Errorf("content got %q, expected %q", args["content"], want)
	}
	if final != "写文件。\n\n写好了。" {
		t.Errorf("final body %q", final)
	}
	if streamed := feed(t, chars(full)); strings.TrimSpace(streamed) != final {
		t.Errorf("streamed %q, final text %q", streamed, final)
	}
}

// 未闭合的围栏：闸门扣住不发，最终文本里也去掉，丢弃原因写明没闭合。
// 只剩这个围栏时正文为空，callGemini 按坏围栏报错，不把半截 JSON 当正文返回。
func TestToolFenceGateUnclosed(t *testing.T) {
	full := "开始了。\n```tool_call\n{\"name\": \"f\""
	streamed := feed(t, chars(full))
	if streamed != "开始了。\n" {
		t.Fatalf("held-back portion is wrong: %q", streamed)
	}
	final, calls, why := parseToolCallsDiag(full)
	if len(calls) != 0 || final != "开始了。" {
		t.Fatalf("未闭合围栏: 正文 %q，调用 %+v", final, calls)
	}
	if !strings.Contains(why, "not closed") {
		t.Errorf("丢弃原因 %q", why)
	}
	if rest := remainingOf(final, streamed); strings.Contains(rest, "tool_call") || strings.Contains(rest, "name") {
		t.Errorf("收尾补发漏出了围栏: %q", rest)
	}
	if text, calls, why := parseToolCallsDiag("```tool_call\n{\"name\": \"f\", \"arguments\": {\"x\": "); text != "" || len(calls) != 0 || why == "" {
		t.Errorf("只有未闭合围栏: text=%q calls=%d why=%q", text, len(calls), why)
	}
}

// 写坏的围栏只有一个 ```：它就是闭合，后面的正文照常保留，流式收尾补发的能接上。
func TestToolFenceGateBrokenFenceTail(t *testing.T) {
	full := "a\n```tool_call\n{\"name\": f}\n```\nb"
	streamed := feed(t, chars(full))
	final, calls := parseToolCalls(full)
	if len(calls) != 0 || final != "a\n\nb" {
		t.Fatalf("正文 %q，调用 %+v", final, calls)
	}
	if got := streamed + remainingOf(final, streamed); got != final {
		t.Errorf("流式发出 + 收尾补发 = %q，最终文本 %q", got, final)
	}
}

// #97：参数字符串里带裸换行（严格解析不过、要靠修复），同时嵌了 ```mermaid 代码块。
// 旧判据在第一个 ``` 处截断，后半截 "mermaid\ngraph TD…" 当正文漏出去、调用丢了。
func TestToolCallFencedArgsNeedsRepair(t *testing.T) {
	call := "{\"name\": \"write_file\", \"arguments\": {\"path\": \"a.md\", \"content\": \"# 图\n```mermaid\ngraph TD\n  A-->B\n```\n结束\"}}"
	full := "写文件。\n```tool_call\n" + call + "\n```\n写好了。"
	final, calls := parseToolCalls(full)
	if len(calls) != 1 || calls[0].Function.Name != "write_file" {
		t.Fatalf("工具调用没解析出来: %+v，正文 %q", calls, final)
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("参数不是合法 JSON: %v", err)
	}
	if want := "# 图\n```mermaid\ngraph TD\n  A-->B\n```\n结束"; args["content"] != want {
		t.Errorf("content 得到 %q，期望 %q", args["content"], want)
	}
	if final != "写文件。\n\n写好了。" {
		t.Errorf("最终正文 %q", final)
	}
	for _, chunks := range [][]string{{full}, chars(full)} {
		streamed := feed(t, chunks)
		if strings.Contains(streamed, "mermaid") {
			t.Errorf("流式漏出了参数: %q", streamed)
		}
		if got := strings.TrimSpace(streamed + remainingOf(final, streamed)); got != final {
			t.Errorf("流式 + 收尾 = %q，最终文本 %q", got, final)
		}
	}
}

// 参数里带代码块、而且怎么修都解析不了：取最后一个 ``` 当闭合，不漏半截参数。
func TestToolCallFencedArgsUnparseable(t *testing.T) {
	full := "前文\n```tool_call\n{\"name\": \"w\", \"content\": \"```mermaid\ngraph\n```\" oops}\n```\n后文"
	final, calls, why := parseToolCallsDiag(full)
	if len(calls) != 0 || final != "前文\n\n后文" || why == "" {
		t.Errorf("正文 %q，调用 %d，原因 %q", final, len(calls), why)
	}
}

func TestPartialPrefixLen(t *testing.T) {
	m := toolFenceOpen // "```tool_call"
	for _, c := range []struct {
		s    string
		want int
	}{
		{"abc", 0},
		{"abc`", 1},
		{"abc``", 2},
		{"abc```", 3},
		{"abc```tool_c", 9},
		{"", 0},
		{"中文`", 1}, // the cut point must land on ASCII, not split a multi-byte character
		{"中文", 0},
	} {
		if got := partialPrefixLen(c.s, m); got != c.want {
			t.Errorf("partialPrefixLen(%q) = %d, expected %d", c.s, got, c.want)
		}
	}
}

// When the fence's arguments are missing, null, under a different key name, flattened, or double-encoded, the arguments must be shaped into a JSON object,
// never "null" (OpenAI clients reject it); a fence with no tool name is discarded, not sent as half a call (#69).
func TestParseToolCallsArgsShapes(t *testing.T) {
	cases := []struct {
		fence    string
		wantName string // empty = expect discard
		wantArgs string
	}{
		{`{"name":"pwsh","arguments":{"command":"Get-Date"}}`, "pwsh", `{"command":"Get-Date"}`},
		{`{"name":"pwsh"}`, "pwsh", `{}`},
		{`{"name":"pwsh","arguments":null}`, "pwsh", `{}`},
		{`{"name":"pwsh","parameters":{"command":"ls"}}`, "pwsh", `{"command":"ls"}`},
		{`{"name":"pwsh","command":"pwd"}`, "pwsh", `{"command":"pwd"}`},
		{`{"name":"pwsh","arguments":"{\"command\":\"echo hi\"}"}`, "pwsh", `{"command":"echo hi"}`},
		{`{"tool":"read_file","input":{"path":"/a"}}`, "read_file", `{"path":"/a"}`},
		{`{"type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}`, "f", `{"a":1}`},
		{`{"name":"pwsh","arguments":{"command":"ls"},"input":{"x":1}}`, "pwsh", `{"command":"ls"}`},
		{`{"arguments":{"command":"x"}}`, "", ""},
		{`null`, "", ""},
	}
	for _, c := range cases {
		text, calls := parseToolCalls("前文\n```tool_call\n" + c.fence + "\n```")
		if text != "前文" {
			t.Errorf("%s: body = %q", c.fence, text)
		}
		if c.wantName == "" {
			if len(calls) != 0 {
				t.Errorf("%s: should be discarded, got %+v", c.fence, calls)
			}
			continue
		}
		if len(calls) != 1 {
			t.Fatalf("%s: got %d calls", c.fence, len(calls))
		}
		f := calls[0].Function
		if f.Name != c.wantName || f.Arguments != c.wantArgs {
			t.Errorf("%s: got name=%q args=%s, expected name=%q args=%s", c.fence, f.Name, f.Arguments, c.wantName, c.wantArgs)
		}
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(f.Arguments), &m); err != nil || m == nil {
			t.Errorf("%s: args is not a JSON object: %s", c.fence, f.Arguments)
		}
	}
}

// When the reply is only a single unparseable fence, parseToolCalls returns empty body and no calls.
// Both callGemini and callGeminiConv must treat this result as a failure, not return 200 + content:null.
func TestParseToolCallsOnlyBadFenceIsEmpty(t *testing.T) {
	for _, body := range []string{`{"arguments":{"command":"x"}}`, `{"name":`} {
		text, calls := parseToolCalls("```tool_call\n" + body + "\n```")
		if text != "" || len(calls) != 0 {
			t.Errorf("body %q: got text=%q calls=%d, want empty", body, text, len(calls))
		}
	}
}
