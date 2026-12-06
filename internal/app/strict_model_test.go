package app

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func setStrictModel(t *testing.T, on bool) {
	old := rtCfg()
	t.Cleanup(func() { rtMu.Lock(); rtVal = old; rtMu.Unlock() })
	rtMu.Lock()
	rtVal.StrictModel = on
	rtMu.Unlock()
}

// Structure taken from a 2026-10-24 measurement: the display name and the first chunk of body text are on the same line (an account without Argon access requesting Argon).
const downgradedLine = `[["wrb.fr",null,"[null,[\"c_1\",\"r_1\"],null,null,[[\"rc_1\",[\"1+1等于2。\"]]],null,\"cf41b0e0dd7d53e5\",null,null,\"3.5 Flash-Lite\",true]"]]`

func TestStrictLineCheck(t *testing.T) {
	argon := Models["gemini-4-argon"]

	setStrictModel(t, false)
	if strictLineCheck(argon, func() int64 { return 7 }) != nil {
		t.Fatal("should return nil when the switch is off, must add no overhead to the read path")
	}

	setStrictModel(t, true)
	if strictLineCheck(Models["gemini-image"], func() int64 { return 7 }) != nil {
		t.Fatal("the media model has no Upstream registered, shouldn't be checked")
	}
	check := strictLineCheck(argon, func() int64 { return 7 })
	err := check(downgradedLine)
	var mde *ModelDowngradedError
	if !errors.As(err, &mde) || mde.Reported != "3.5 Flash-Lite" || mde.AccountID != 7 {
		t.Fatalf("the downgraded line should report ModelDowngradedError(3.5 Flash-Lite, #7), got %v", err)
	}
	if err := strictLineCheck(Models["gemini-3.5-flash-lite"], func() int64 { return 7 })(downgradedLine); err != nil {
		t.Fatalf("Flash-Lite is exactly what was requested, shouldn't report a downgrade: %v", err)
	}
}

func addTestAccount(t *testing.T, label string) int64 {
	t.Helper()
	id, err := accountAdd(label, "SAPISID="+label+"; SID=x", "")
	if err != nil {
		t.Fatalf("failed to insert test account: %v", err)
	}
	t.Cleanup(func() { _ = accountDelete(id) })
	return id
}

func resetDowngrades(t *testing.T) {
	t.Cleanup(func() { downgradeMu.Lock(); downgradeUntil = map[downgradeKey]time.Time{}; downgradeMu.Unlock() })
}

func TestPickAccountForModelSkipsCooling(t *testing.T) {
	setStrictModel(t, true)
	rtMu.Lock()
	rtVal.StrictModelCooldownMin = 300
	rtMu.Unlock()
	resetDowngrades(t)
	a1 := addTestAccount(t, "acct1")
	a2 := addTestAccount(t, "acct2")
	argon, flash := Models["gemini-4-argon"], Models["gemini-3.6-flash"]

	markDowngraded(a1, argon)
	for i := 0; i < 4; i++ { // rotation switches accounts, so pick a few times to confirm a1 never shows up
		a, _, err := pickAccountForModel(argon, nil)
		if err != nil || a == nil || a.ID != a2 {
			t.Fatalf("a1 is cooling down on Argon, should only pick a2, got %v %v", a, err)
		}
	}
	if _, skip, _ := pickAccountForModel(flash, nil); skip[a1] {
		t.Fatal("cooldown only applies to the downgraded tier, a1 should still be usable on 3.6 Flash")
	}

	markDowngraded(a2, argon)
	_, _, err := pickAccountForModel(argon, nil)
	var mde *ModelDowngradedError
	if !errors.As(err, &mde) || mde.Reported != "" || mde.RetryAfter < 299*time.Minute {
		t.Fatalf("a fully cooling pool should report a downgrade error with a thaw time (~300 minutes), got %v", err)
	}
}

// cooldown=0: no cooldown is recorded, but switching accounts within the same request still works via exclude.
func TestCooldownZeroStillExcludesWithinRequest(t *testing.T) {
	setStrictModel(t, true)
	rtMu.Lock()
	rtVal.StrictModelCooldownMin = 0
	rtMu.Unlock()
	resetDowngrades(t)
	a1 := addTestAccount(t, "acct1")
	a2 := addTestAccount(t, "acct2")
	argon := Models["gemini-4-argon"]

	exclude := map[int64]bool{}
	err := &ModelDowngradedError{Requested: "4 Argon", Reported: "3.5 Flash-Lite", AccountID: a1}
	if !retryOnAnotherAccount(&StreamResult{}, err, argon, exclude) {
		t.Fatal("a downgrade that emitted no content should retry on another account")
	}
	if cooling, _ := coolingAccounts(argon); len(cooling) != 0 {
		t.Fatalf("cooldown=0 should record no cooldown: %v", cooling)
	}
	if a, _, _ := pickAccountForModel(argon, exclude); a == nil || a.ID != a2 {
		t.Fatalf("a1 was already downgraded in this request, should switch to a2, got %v", a)
	}
}

func TestRetryOnAnotherAccountGuards(t *testing.T) {
	setStrictModel(t, true)
	resetDowngrades(t)
	argon := Models["gemini-4-argon"]
	if retryOnAnotherAccount(&StreamResult{}, &ModelDowngradedError{Reported: "x"}, argon, map[int64]bool{}) {
		t.Error("an anonymous downgrade has no account to switch to")
	}
	if retryOnAnotherAccount(&StreamResult{Emitted: "部分"}, &ModelDowngradedError{Reported: "x", AccountID: 9}, argon, map[int64]bool{}) {
		t.Error("one that already emitted content can't retry, the client would receive it twice")
	}
	if retryOnAnotherAccount(&StreamResult{}, errors.New("网络错误"), argon, map[int64]bool{}) {
		t.Error("a non-downgrade error isn't this function's concern")
	}
}

// A callback error must stop reading immediately: later lines must not be called back, otherwise body text would leak to the client before the error.
func TestReadBodyStopsOnCallbackError(t *testing.T) {
	stop := errors.New("stop")
	var seen []string
	_, _, err := readBody(strings.NewReader("a\nb\nc\n"), func(line string) error {
		seen = append(seen, line)
		if line == "b" {
			return stop
		}
		return nil
	}, time.Now())
	if err != stop {
		t.Fatalf("should return the callback's error as is, got %v", err)
	}
	if strings.Join(seen, ",") != "a,b" {
		t.Fatalf("still calling back after the error: %v", seen)
	}
}

func TestModelDowngraded(t *testing.T) {
	cases := []struct {
		model, reported string
		want            bool
	}{
		{"gemini-3.1-pro", "3.1 Pro", false},
		{"gemini-3.1-pro-thinking", "3.1 Pro High", false},
		{"gemini-3.6-flash-thinking", "3.6 Flash 扩展", false},
		{"gemini-4-argon-thinking", "4 Argon High", false},
		// 2026-11-16 measured: mode 8 reports 4 Carbon (upstream rename); the old and new names recognize each other
		{"gemini-4-argon", "4 Carbon", false},
		{"gemini-4-carbon", "4 Carbon", false},
		{"gemini-4-carbon", "4 Argon", false},
		{"gemini-4-argon-thinking", "4 Carbon High", false},
		{"gemini-4-carbon", "3.5 Flash-Lite", true},
		{"gemini-4-carbon", "4 Hydrogen", true},
		// 2026-11-19 实测：mode 3 回报 4 Neon（接替 3.1 Pro），新旧两个名字互认
		{"gemini-3.1-pro", "4 Neon", false},
		{"gemini-3.1-pro-thinking", "4 Neon High", false},
		{"gemini-4-neon", "4 Neon", false},
		{"gemini-4-neon-thinking", "4 Neon High", false},
		{"gemini-4-neon", "3.5 Flash-Lite", true},
		{"gemini-4-neon", "4 Hydrogen", true},
		{"gemini-3.7-flash", "3.8 Flash", false},
		{"gemini-4-hydrogen", "4 Hydrogen", false},
		{"gemini-4-hydrogen-thinking", "4 Hydrogen High", false},
		{"gemini-4-hydrogen-thinking", "4 Hydrogen Thinking High", false},
		// The old Flash names must accept the upstream rename without disabling strict_model.
		{"gemini-3.8-flash", "4 Hydrogen", false},
		{"gemini-3.7-flash", "4 Hydrogen", false},
		{"gemini-3.8-flash-thinking", "4 Hydrogen High", false},
		{"gemini-3.7-flash-thinking", "4 Hydrogen High", false},
		{"gemini-3.8-flash-thinking", "3.8 Flash High", false},
		// 2026-11-17 measured: a logged-in account (including a free one) sending mode 1 reports 4 Hydrogen; 3.6 Flash is no longer on the list
		{"gemini-3.6-flash", "4 Hydrogen", false},
		{"gemini-3.6-flash-thinking", "4 Hydrogen High", false},
		{"gemini-3.6-flash", "3.5 Flash-Lite", true},
		// An explicit Hydrogen request must still reject older models and other tiers.
		{"gemini-4-hydrogen", "3.8 Flash", true},
		{"gemini-4-hydrogen", "3.5 Flash-Lite", true},
		{"gemini-4-hydrogen-thinking", "4 Argon High", true},
		{"gemini-4-hydrogen", "4 Hydrogenium", true},
		// 2026-10-24 measured: an account without Argon access requesting Argon self-reports 3.5 Flash-Lite
		{"gemini-4-argon", "3.5 Flash-Lite", true},
		// same day measured: a free account requesting 3.8 self-reports 3.6 Flash
		{"gemini-3.8-flash", "3.6 Flash", true},
		{"gemini-3.1-pro", "3.5 Flash-Lite", true},
		// the prefix must break on a word boundary: Flash must not recognize Flash-Lite as itself
		{"gemini-3.5-flash-lite", "3.5 Flash", true},
		// don't judge what can't be seen
		{"gemini-3.1-pro", "", false},
		{"gemini-image", "Nano Banana 2", false},
	}
	for _, c := range cases {
		mc, ok := Models[c.model]
		if !ok {
			t.Fatalf("Models has no %s", c.model)
		}
		if got := modelDowngraded(mc, c.reported); got != c.want {
			t.Errorf("%s self-reported %q: downgraded=%v want %v", c.model, c.reported, got, c.want)
		}
	}
}

// Except for media tools, every model must register an Upstream, otherwise strict_model silently fails for it.
func TestEveryChatModelHasUpstream(t *testing.T) {
	for name, mc := range Models {
		if mc.Tool == 0 && mc.Upstream == "" {
			t.Errorf("%s has no Upstream", name)
		}
	}
}

// 文本模型被上游切去生图 / 音乐时回报的是媒体后端名，不算降级，不能换号重发（#105）。
func TestModelDowngradedIgnoresMediaBackend(t *testing.T) {
	h := Models["gemini-4-hydrogen"]
	if h.Upstream == "" {
		t.Skip("gemini-4-hydrogen 没登记 Upstream")
	}
	for _, name := range []string{"Nano Banana 2", "Nano Banana 2.1", "Lyria 3"} {
		if modelDowngraded(h, name) {
			t.Errorf("%q 是媒体后端，不该判降级", name)
		}
	}
	if !modelDowngraded(h, "3.5 Flash-Lite") {
		t.Error("Flash-Lite 仍应判降级")
	}
	setStrictModel(t, true)
	line := strings.Replace(downgradedLine, "3.5 Flash-Lite", "Nano Banana 2.1", 1)
	if err := strictLineCheck(h, func() int64 { return 7 })(line); err != nil {
		t.Fatalf("回报 Nano Banana 不该中断：%v", err)
	}
}

func TestReportedMediaTool(t *testing.T) {
	cases := map[string]int{
		"Nano Banana 2": toolImage, "Nano Banana 2.1": toolImage, "nano-banana": toolImage,
		"Lyria 3": toolMusic, "4 Hydrogen": 0, "3.5 Flash-Lite": 0, "": 0, "Nano Bananas": 0,
	}
	for name, want := range cases {
		if got := reportedMediaTool(name); got != want {
			t.Errorf("%q: got %d want %d", name, got, want)
		}
	}
}
