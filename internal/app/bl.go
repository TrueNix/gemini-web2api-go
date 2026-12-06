package app

import (
	"regexp"
	"sync"
	"time"
)

// bl is the upstream frontend's build version, of the form boq_gemini-web-uiserver_20261007.01_p0,
// and must be carried on every StreamGenerate request. It's buried in the "cfb2h" field of the /app page HTML.
// (In 2026-10 the upstream renamed the service from assistant-bard-web-server to gemini-web-uiserver;
// both old and new values still work in testing, and the validation regex has been loosened to not pin the
// service name, see blValueRe.)
//
// Pinning one value works — an old value months behind still worked in testing. But "still works" isn't "works
// forever", and once this value is deprecated upstream the symptom is widespread failure of all requests, which is
// hard to immediately trace back to an expired version number. Since xsrf.go already fetches the /app page, grabbing
// it along the way costs almost nothing.
var (
	blMu       sync.RWMutex
	blFetched  string    // latest value fetched, empty means not fetched yet
	blFetchAt  time.Time // time of the last fetch attempt (recorded on both success and failure, to avoid frantic retries on failure)
	blFetching bool      // a fetch is in flight
)

// bl changes at a granularity of days, so checking every few hours is enough.
const blTTL = 6 * time.Hour

var cfb2hRe = regexp.MustCompile(`"cfb2h":"([^"]{10,120})"`)

// blValueRe locks down the shape: boq_<service name>_<8-digit date>.<2 digits>_p<number>.
// The cfb2h on the page is in theory exactly this format, but it's external input, and feeding it straight into a URL
// lets the upstream page decide what requests we send. If the shape doesn't match, treat it as not fetched and keep
// using the value pinned in the config — better to lag than to send garbage.
//
// The service-name segment isn't pinned (it used to pin assistant-bard-web-server): in 2026-10 the upstream renamed
// the service to gemini-web-uiserver, and pinning the service name would make auto-follow reject the new value as
// "wrong shape", thus forever falling back to that old value in the config. Only the overall shape is validated —
// the boq_ prefix plus the date.version_p suffix — and the service name is free to change, which is enough to block
// garbage that was fetched wrong while surviving a rename.
var blValueRe = regexp.MustCompile(`^boq_[a-z0-9-]+_\d{8}\.\d{2}_p\d+$`)

// currentBL returns the bl to use for this request.
//
// Non-blocking: when expired it just kicks off one background fetch and still returns the current value this time. bl
// is a slowly changing version number, and using an old value means at most lagging a few versions (over two months
// behind still worked in testing), not worth adding a page-fetch delay to every request. When auto is off it always
// uses the value from the config.
func currentBL(proxyURL string) string {
	pinned := rtCfg().GeminiBL
	if !rtCfg().GeminiBLAuto {
		return pinned
	}

	blMu.RLock()
	val, fetchedAt, inflight := blFetched, blFetchAt, blFetching
	blMu.RUnlock()

	if !inflight && time.Since(fetchedAt) > blTTL {
		blMu.Lock()
		// double check: under concurrent requests let only one goroutine go fetch.
		if !blFetching && time.Since(blFetchAt) > blTTL {
			blFetching = true
			go refreshBL(proxyURL)
		}
		blMu.Unlock()
	}

	if val != "" {
		return val
	}
	return pinned
}

// refreshBL fetches /app once and extracts cfb2h. Fetching anonymously is fine; this value is unrelated to login state.
func refreshBL(proxyURL string) {
	defer func() {
		blMu.Lock()
		blFetching = false
		blFetchAt = time.Now() // recorded on both success and failure; on failure also wait out the full TTL before retrying
		blMu.Unlock()
	}()

	body, err := fetchAppPage("", 0, proxyURL)
	if err != nil {
		logf("[bl] failed to fetch /app, keeping current value: %v", err)
		return
	}
	m := cfb2hRe.FindSubmatch(body)
	if m == nil {
		logf("[bl] no cfb2h in page, keeping current value")
		return
	}
	got := string(m[1])
	if !blValueRe.MatchString(got) {
		logf("[bl] fetched value has wrong shape, ignoring: %q", truncate(got, 60))
		return
	}

	blMu.Lock()
	changed := blFetched != got
	blFetched = got
	blMu.Unlock()
	if changed {
		logf("[bl] updated to %s (config pins %s)", got, rtCfg().GeminiBL)
	}
}
