package app

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Downstream content message: X is the inner array of the old response. The body must be long enough; textsInLine skips lines that are too short.
const wcTestText = "伦敦是英国的首都，一座将千年历史与现代文化融合在一起的国际大都市，泰晤士河穿城而过。"

func wcContentPayload(flag string) string {
	x := `[null,["c_1","r_2"],null,null,[["rc_3",["` + wcTestText + `"],null,null,null,null,null,null,[1],"zh"]],` +
		`null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,` +
		`"fbb127bbb056c959",null,null,"3.6 Flash",true]`
	return `[[null,["5",null,null,null,null,null,[[` + flag + `,["r_2"],null,[null,null,null,` + x + `]]]]]]`
}

func TestWCReadFrames(t *testing.T) {
	// The length is counted as a JS string, which doesn't match Go's byte count (Chinese); parsing must not rely on it.
	content := wcContentPayload("0")
	body := "11\n[[1,[\"noop\"]]]" + "999\n[[2," + content + "]]" + "40\n[[3,[[null,null,null,[]]]]]"
	var ids []int64
	var evs []wcEvent
	if err := wcReadFrames(strings.NewReader(body), func(it wcItem) bool {
		ids = append(ids, it.ID)
		evs = append(evs, wcClassify(it.Payload))
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 || ids[2] != 3 {
		t.Fatalf("ids = %v", ids)
	}
	if evs[0] != (wcEvent{}) {
		t.Errorf("noop should be nothing: %+v", evs[0])
	}
	if !evs[2].End {
		t.Errorf("[null,null,null,[]] should be the end: %+v", evs[2])
	}
	line := evs[1].Line
	if got := textsInLine(line); len(got) != 1 || got[0] != wcTestText {
		t.Errorf("could not extract body after wrapping in old format: %q", got)
	}
	if m := extractUpstreamModel(line); m != "3.6 Flash" {
		t.Errorf("could not extract model name: %q", m)
	}
}

func TestWCClassify(t *testing.T) {
	if ev := wcClassify([]byte(wcContentPayload("1"))); !ev.Done || ev.Line == "" {
		t.Errorf("flag=1 should mean generation done with body: %+v", ev)
	}
	if ev := wcClassify([]byte(wcContentPayload("0"))); ev.Done {
		t.Errorf("flag=0 should not mean generation done")
	}
	if ev := wcClassify([]byte(`[[[]]]`)); !ev.Ack {
		t.Errorf("[[]] should be an ack: %+v", ev)
	}
	if ev := wcClassify([]byte(`["close"]`)); !ev.End {
		t.Errorf("close should be the end")
	}

	cases := []struct {
		payload string
		code    int
		status  int
	}{
		{`{"__sm__":{"status":[[[16,"Request is missing required authentication credential."]]]}}`, 16, 401},
		{`{"__sm__":{"status":[[[7,"Method doesn't allow unregistered callers"]]]}}`, 7, 502},
		{`{"__sm__":{"status":[[{"error":{"code":400,"message":"Invalid JSON payload received."}}]]}}`, 400, 400},
	}
	for _, c := range cases {
		ev := wcClassify([]byte(c.payload))
		if ev.Err == nil || ev.Err.Code != c.code || ev.Err.httpStatus() != c.status {
			t.Errorf("%s → %+v", c.payload, ev.Err)
		}
	}
}

func TestWCModelHeaderBin(t *testing.T) {
	if got := wcModelHeaderBin("fbb127bbb056c959", 1, 0); got != "CAEqEGZiYjEyN2JiYjA1NmM5NTl4AQ==" {
		t.Errorf("3.6 Flash: %s", got)
	}
	if got := wcModelHeaderBin("9d8ca3786ebdfbea", 3, 2); got != "CAEqEDlkOGNhMzc4NmViZGZiZWF4A4ABAg==" {
		t.Errorf("3.1 Pro think=2: %s", got)
	}
}

// With an auth header but no cookie, the server treats it as missing credentials, so when there's no cookie the auth header must never be added.
func TestWCHTTPHeadersAuth(t *testing.T) {
	anon := wcHTTPHeaders("AIzaKEY", wcRequest{HexID: "fbb127bbb056c959", Mode: 1, SAPISID: "x"})
	if strings.Contains(anon, "Authorization") {
		t.Errorf("no cookie but an auth header was present: %q", anon)
	}
	for _, want := range []string{"X-Goog-Api-Key:AIzaKEY\r\n", "x-goog-ext-525001261-bin:", "X-WebChannel-Content-Type:application/json+protobuf\r\n"} {
		if !strings.Contains(anon, want) {
			t.Errorf("missing %q: %q", want, anon)
		}
	}
	login := wcHTTPHeaders("AIzaKEY", wcRequest{Cookie: "SAPISID=x", SAPISID: "x", AuthUser: 1})
	if !strings.Contains(login, "Authorization:SAPISIDHASH ") || !strings.Contains(login, "X-Goog-AuthUser:1\r\n") {
		t.Errorf("logged-in state missing auth header or account index: %q", login)
	}
}

func TestWCInnerWithoutPrompt(t *testing.T) {
	inner := []interface{}{[]interface{}{"hello", 0}, "x"}
	out := wcInnerWithoutPrompt(inner)
	if out[0].([]interface{})[0] != "" {
		t.Errorf("body slot was not cleared")
	}
	if inner[0].([]interface{})[0] != "hello" {
		t.Errorf("mutated the original array")
	}
}

// On connection failure the error must not include the URL query string ($httpHeaders contains SAPISIDHASH). Test both the direct and proxy paths.
func TestWCSendRedactsURL(t *testing.T) {
	u := "https://127.0.0.1:1/v1/processSession?VER=8&%24httpHeaders=Authorization%3ASAPISIDHASH+secret123"
	for _, proxy := range []string{"", "http://127.0.0.1:1"} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := wcSend(ctx, "POST", u, "count=0", "", proxy)
		cancel()
		if err == nil {
			t.Fatalf("proxy=%q: want connection error", proxy)
		}
		if strings.Contains(err.Error(), "secret123") || strings.Contains(err.Error(), "SAPISIDHASH") {
			t.Errorf("proxy=%q: error leaks query: %v", proxy, err)
		}
		if !strings.Contains(err.Error(), "/v1/processSession") {
			t.Errorf("proxy=%q: error lost the path: %v", proxy, err)
		}
	}
}
