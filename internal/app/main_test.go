package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestMain points the DB at a temporary directory before running the tests.
//
// hasCookie() now only looks at the cookie pool, which means querying the DB; without taking over cfg.DBPath,
// getDB() would open the real ./data/gemini.db and the tests would read and write production data.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gw2a-test-")
	if err != nil {
		panic(err)
	}
	cfg.DBPath = filepath.Join(dir, "test.db")
	// markDowngraded 会异步查用量，测试里不能真去打 Google。
	quotaResetFn = func(int64) (time.Time, bool) { return time.Time{}, false }
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// withPoolCookie inserts a test account into the cookie pool and deletes it automatically when done.
// Replaces the old cookieRuntime.Store -- that single-cookie path has been removed.
func withPoolCookie(t *testing.T) {
	t.Helper()
	id, err := accountAdd("test", "SAPISID=dummy; SID=x", "")
	if err != nil {
		t.Fatalf("failed to insert test cookie: %v", err)
	}
	t.Cleanup(func() { _ = accountDelete(id) })
}
