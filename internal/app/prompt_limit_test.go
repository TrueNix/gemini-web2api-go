package app

import (
	"strings"
	"testing"
)

// Criterion: when the prompt exceeds the single-request limit, **report an explicit error**, never quietly alter the content.
//
// Over the limit, the upstream silently truncates from the **tail** without an error, and since the latest message is
// appended at the end, what gets eaten is exactly the user's most recent question — the model only sees the earlier
// system preamble and replies with a generic opening that neither answers nor calls tools. In testing, users on two
// different clients both got caught by this, both mistaking it for "the model got dumber".
//
// Dropping history ourselves is just as bad: that's still silently dropping data, only in a different place. The client
// thinks the whole thing was sent while the model has forgotten things. Reporting context_length_exceeded is a signal
// OpenAI-compatible clients recognize, and agentic clients that receive it will compress the context themselves and retry.

func withBudget(t *testing.T, n int) { // n = byte budget
	t.Helper()
	old := rtCfg()
	next := old
	next.MaxPromptBytes = n
	rtMu.Lock()
	rtVal = next
	rtMu.Unlock()
	t.Cleanup(func() {
		rtMu.Lock()
		rtVal = old
		rtMu.Unlock()
	})
}

func longConversation(turns int) []map[string]interface{} {
	msgs := []map[string]interface{}{
		{"role": "system", "content": "你是一个 helpful assistant。"},
	}
	for i := 0; i < turns; i++ {
		msgs = append(msgs,
			map[string]interface{}{"role": "user", "content": strings.Repeat("历史填充内容。", 20)},
			map[string]interface{}{"role": "assistant", "content": "Noted."})
	}
	return append(msgs, map[string]interface{}{"role": "user", "content": "读取一下 task.md"})
}

func TestPromptOverLimitErrors(t *testing.T) {
	withBudget(t, 20000) // bytes

	prompt, _ := messagesToPrompt(longConversation(200), nil, nil)
	if len(prompt) <= 20000 {
		t.Fatalf("the test case itself didn't exceed the budget (%d bytes)", len(prompt))
	}
	// the error message must spell out why it was rejected, otherwise the user just thinks we're broken
	noCookie := error(&PromptTooLongError{Bytes: len(prompt), Budget: 20000})
	for _, want := range []string{"truncates", "latest message", "not tokens"} {
		if !strings.Contains(noCookie.Error(), want) {
			t.Errorf("error message is missing %q: %v", want, noCookie)
		}
	}
	// without a cookie this isn't a dead end; tell the user that importing one enables the attachment path
	for _, want := range []string{"Cookie pool", "attachment"} {
		if !strings.Contains(noCookie.Error(), want) {
			t.Errorf("without a cookie it should suggest importing a cookie, missing %q: %v", want, noCookie)
		}
	}
	// a cookie present but still over = the attachment path didn't save it either, so don't tell them to import a cookie again
	withCookie := error(&PromptTooLongError{Bytes: len(prompt), Budget: 20000, HasCookie: true})
	if strings.Contains(withCookie.Error(), "Cookie pool") {
		t.Error("already has a cookie yet still suggests importing a cookie")
	}
	if !strings.Contains(withCookie.Error(), "Shorten") {
		t.Error("with a cookie it should suggest shortening the content")
	}
}

// When under the limit not a single character may change — including no injection like "part of the history was omitted".
func TestPromptUnderLimitUntouched(t *testing.T) {
	withBudget(t, 10000000)
	msgs := longConversation(3)

	got, _ := messagesToPrompt(msgs, nil, nil)
	if want := buildPrompt(msgs, nil, nil); got != want {
		t.Error("the prompt was altered even though it wasn't over the limit")
	}
	if !strings.Contains(got, "读取一下 task.md") {
		t.Error("the latest question isn't in the prompt")
	}
}

// 0 = turn off the check, revert to the old behavior (send as is, let the upstream truncate from the tail).
func TestPromptLimitDisabled(t *testing.T) {
	withBudget(t, 0)
	msgs := longConversation(200)

	got, _ := messagesToPrompt(msgs, nil, nil)
	if len(got) < 20000 {
		t.Error("there should be no trimming after the check is turned off")
	}
}

// The limit applies to the **entire prompt**, tool definitions included — an agentic client's tool schema
// is often larger than the conversation itself, and not counting it is no defense at all.
func TestPromptLimitCountsToolDefs(t *testing.T) {
	withBudget(t, 5000)
	tools := []map[string]interface{}{{"type": "function", "function": map[string]interface{}{
		"name": "read_file", "description": strings.Repeat("一个很长的工具描述。", 300),
		"parameters": map[string]interface{}{"type": "object"}}}}
	msgs := []map[string]interface{}{{"role": "user", "content": "你好"}}

	if p, _ := messagesToPrompt(msgs, tools, nil); len(p) <= 5000 {
		t.Errorf("tool definitions should push the prompt past 5000 bytes, actually %d", len(p))
	}
}
