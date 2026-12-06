package app

import (
	"testing"
)

func TestHTTPDumpPersistenceRoundTrip(t *testing.T) {
	withDebugGlobals(t, true, false, 0, nil)
	httpDumpPersist.Store(true)
	t.Cleanup(func() { httpDumpPersist.Store(false) })
	_, _ = getDB().Exec(`DELETE FROM http_dumps`)
	debugHTTPRing.Clear()

	c := CapturedRequest{
		ID: 41, TS: 1700000000000, Time: "12:00:00", Transport: "direct",
		Method: "POST", URL: "https://gemini.google.com/x", Host: "gemini.google.com",
		BodyTotal: 12, BodyShown: 12, SourceIP: "127.0.0.1", EgressIP: "203.0.113.5",
		Text: "POST /x HTTP/1.1\r\nCookie: a=b\r\n\r\nhello",
	}
	saveHTTPDump(c)

	debugHTTPRing.Clear()
	debugHTTPSeq.Store(0)
	if err := loadHTTPDumps(); err != nil {
		t.Fatal(err)
	}
	got, ok := debugHTTPRing.Get(41)
	if !ok {
		t.Fatal("persisted dump not loaded")
	}
	if got.Text != c.Text || got.EgressIP != c.EgressIP || got.Host != c.Host {
		t.Fatalf("loaded = %+v", got)
	}
	if debugHTTPSeq.Load() != 41 {
		t.Fatalf("seq = %d", debugHTTPSeq.Load())
	}

	clearPersistedHTTPDumps()
	if err := loadHTTPDumps(); err != nil {
		t.Fatal(err)
	}
	if debugHTTPRing.Len() != 0 {
		t.Fatalf("ring still has %d entries after clear", debugHTTPRing.Len())
	}
}
