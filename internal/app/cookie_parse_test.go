package app

import "testing"

// The panel's fill-in template must enter the pool the same way a raw cookie string does.
// The criterion is "what you fill in is what gets assembled" — if normalization is wrong, the pool stores a whole
// chunk of JSON, and SAPISID extraction and subsequent requests all go wrong.
func TestNormalizeCookieForms(t *testing.T) {
	want := "SID=a; HSID=b; SSID=c; APISID=d; SAPISID=e; __Secure-1PSID=f; __Secure-1PSIDTS=g"

	cases := []struct{ name, in, want string }{
		{"raw string passes through as is", want, want},
		{
			"filled-in JSON template",
			`{"SID":"a","HSID":"b","SSID":"c","APISID":"d","SAPISID":"e",
			  "__Secure-1PSID":"f","__Secure-1PSIDTS":"g"}`,
			want,
		},
		{
			// JSON key order shouldn't affect the result, otherwise the same cookie would be treated as two
			// different accounts because of a different paste order, and dedup would break
			"template fields in scrambled order",
			`{"SAPISID":"e","__Secure-1PSIDTS":"g","HSID":"b","SID":"a",
			  "__Secure-1PSID":"f","APISID":"d","SSID":"c"}`,
			want,
		},
		{
			"blank entries are skipped automatically",
			`{"SID":"a","HSID":"","SSID":"  ","SAPISID":"e"}`,
			"SID=a; SAPISID=e",
		},
		{
			// extras the user copies in from DevTools mustn't be dropped; append them after the template fields, sorted by name
			"fields outside the template are kept",
			`{"SID":"a","SAPISID":"e","NID":"z","AEC":"y"}`,
			"SID=a; SAPISID=e; AEC=y; NID=z",
		},
		{"JSON form of an old single cookie", `{"cookie":"SID=a; SAPISID=e","sapisid":"e"}`, "SID=a; SAPISID=e"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := normalizeCookie(c.in, "test")
			if !ok {
				t.Fatal("parse failed")
			}
			if got != c.want {
				t.Errorf("got %q\nwant %q", got, c.want)
			}
		})
	}
}

// 浏览器扩展（Cookie-Editor / EditThisCookie）和 Playwright 导出的 JSON 要能直接入池。
// 判据：只留浏览器真会发给 gemini.google.com 的项，同名时更具体的 domain 胜出，顺序照导出。
func TestNormalizeCookieExportArrays(t *testing.T) {
	arr := `[
	  {"domain":".google.com","name":"SID","value":"a","path":"/","secure":false},
	  {"domain":".google.com","name":"SAPISID","value":"e","httpOnly":false},
	  {"domain":"accounts.google.com","name":"OSID","value":"wrong"},
	  {"domain":"gemini.google.com","hostOnly":true,"name":"OSID","value":"right"},
	  {"domain":".youtube.com","name":"VISITOR_INFO1_LIVE","value":"yt"},
	  {"domain":".google.com","name":"__Secure-1PSID","value":"f"},
	  {"domain":".google.com","name":"EMPTY","value":""},
	  {"name":"NID","value":"z"}
	]`
	want := "SID=a; SAPISID=e; OSID=right; __Secure-1PSID=f; NID=z"

	cases := []struct{ name, in string }{
		{"扩展导出的数组", arr},
		{"Playwright storageState", `{"cookies":` + arr + `,"origins":[]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := normalizeCookie(c.in, "test")
			if !ok {
				t.Fatal("解析失败")
			}
			if got != want {
				t.Errorf("得到 %q\n期望 %q", got, want)
			}
		})
	}

	// .google.com 的 OSID 在前、gemini.google.com 的在后：后者更具体，仍应胜出，但位置不变
	got, ok := normalizeCookie(`[{"domain":".google.com","name":"OSID","value":"a"},
		{"domain":".google.com","name":"SID","value":"s"},
		{"domain":"gemini.google.com","name":"OSID","value":"b"}]`, "test")
	if !ok || got != "OSID=b; SID=s" {
		t.Errorf("同名覆盖不对：%q", got)
	}

	for _, bad := range []string{`[]`, `[{"domain":".youtube.com","name":"X","value":"y"}]`, `[1,2]`} {
		if _, ok := normalizeCookie(bad, "test"); ok {
			t.Errorf("%s 不该解析成功", bad)
		}
	}
}

// 空模板必须被拦下来。字段名 "SAPISID" 在空模板里也是存在的，
// 所以判据只能是"有没有非空值"，不能是"字符串里出没出现过 SAPISID"。
func TestAccountAddRejectsBlankTemplate(t *testing.T) {
	resetSeedState(t)
	blank := `{"SID":"","HSID":"","SSID":"","APISID":"","SAPISID":"","__Secure-1PSID":"","__Secure-1PSIDTS":""}`
	if _, err := accountAdd("空模板", blank, ""); err == nil {
		t.Fatal("a blank template got put into the pool")
	}
	if n := len(accountList()); n != 0 {
		t.Errorf("pool has %d extra entries", n)
	}
}

// A filled-in template must actually enter the pool, and what's stored is the assembled raw string, not JSON.
func TestAccountAddAcceptsTemplate(t *testing.T) {
	resetSeedState(t)
	filled := `{"SID":"a","HSID":"b","SSID":"c","APISID":"d","SAPISID":"e","__Secure-1PSID":"f","__Secure-1PSIDTS":""}`
	if _, err := accountAdd("模板", filled, ""); err != nil {
		t.Fatal(err)
	}
	list := accountList()
	if len(list) != 1 {
		t.Fatalf("should have 1 entry, actually %d", len(list))
	}
	want := "SID=a; HSID=b; SSID=c; APISID=d; SAPISID=e; __Secure-1PSID=f"
	if list[0].Cookie != want {
		t.Errorf("stored %q\nwant %q", list[0].Cookie, want)
	}
	if extractSAPISID(list[0].Cookie) != "e" {
		t.Error("can't extract SAPISID after entering the pool")
	}
}

// A string copied out of DevTools doesn't necessarily have spaces. Splitting on "; " would treat the whole thing as
// one key, so SAPISID gets no value, no Authorization header is sent, the request is treated as anonymous upstream,
// and the user sees "success" — another silent downgrade.
func TestCookiePairsWithoutSpaces(t *testing.T) {
	for _, in := range []string{
		"SID=a; SAPISID=b; HSID=c",
		"SID=a;SAPISID=b;HSID=c",
		"  SID=a ;  SAPISID=b ;HSID=c  ",
		"SID=a;\nSAPISID=b;\nHSID=c",
	} {
		if got := extractSAPISID(in); got != "b" {
			t.Errorf("extractSAPISID(%q) = %q, want \"b\"", in, got)
		}
		if n := len(cookieNames(in)); n != 3 {
			t.Errorf("cookieNames(%q) counted %d entries, want 3", in, n)
		}
	}
	// a value containing '=' (base64 padding) may only be split at the first equals sign
	if got := extractSAPISID("SAPISID=ab==; SID=x"); got != "ab==" {
		t.Errorf("the equals sign in the value got split wrong: %q", got)
	}
}

// A string without spaces used to pass accountAdd's substring check but was stored broken.
func TestAccountAddAcceptsNoSpaceCookie(t *testing.T) {
	resetSeedState(t)
	if _, err := accountAdd("无空格", "SID=a;SAPISID=b;__Secure-1PSID=c", ""); err != nil {
		t.Fatalf("a string without spaces should be able to enter the pool: %v", err)
	}
	if extractSAPISID(accountList()[0].Cookie) != "b" {
		t.Error("can't extract SAPISID after entering the pool")
	}
}
