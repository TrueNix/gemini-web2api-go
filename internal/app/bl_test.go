package app

import "testing"

// cfb2h is extracted from the upstream page HTML, external input that goes straight into the URL.
// The shape check guards against "the page structure changed and the regex grabbed something else"
// -- if it grabbed the wrong thing, we should keep using the value pinned in the config rather than
// build a request with a garbage string.
func TestBLValueShape(t *testing.T) {
	good := []string{
		"boq_gemini-web-uiserver_20261007.01_p0",       // current value after the 2026-10 upstream rename
		"boq_assistant-bard-web-server_20260805.16_p0", // old value before the rename, still accepted
		"boq_assistant-bard-web-server_20260525.09_p0",
		"boq_assistant-bard-web-server_20260802.16_p12",
		"boq_some-future-service_20270101.01_p0", // accepted even if the service name changes again; only the overall shape matters
	}
	for _, s := range good {
		if !blValueRe.MatchString(s) {
			t.Errorf("should pass but was rejected: %q", s)
		}
	}

	bad := []string{
		"",
		"boq_assistant-bard-web-server", // missing version segment
		"boq_assistant-bard-web-server_2026080.16_p0",    // 7-digit date
		"boq_assistant-bard-web-server_20260805.163_p0",  // 3-digit minor version
		"boq_assistant-bard-web-server_20260805.16_p",    // no digit after p
		"boq_assistant-bard-web-server_20260805.16_p0&x", // trailing URL parameter
		"gemini-web-uiserver_20261007.01_p0",             // missing boq_ prefix
		"../../etc/passwd",
	}
	for _, s := range bad {
		if blValueRe.MatchString(s) {
			t.Errorf("should be rejected but passed: %q", s)
		}
	}
}

// cfb2hRe must precisely extract the value from the big blob of inline JSON on a real page.
func TestCfb2hExtract(t *testing.T) {
	page := `...,"cfb2h":"boq_assistant-bard-web-server_20260805.16_p0","fJfDgd":"x",...`
	m := cfb2hRe.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("did not match cfb2h")
	}
	if want := "boq_assistant-bard-web-server_20260805.16_p0"; m[1] != want {
		t.Errorf("got %q, expected %q", m[1], want)
	}
}
