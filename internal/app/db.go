package app

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

var (
	db     *sql.DB
	dbw    *dbx
	dbOnce sync.Once
)

const schema = `
CREATE TABLE IF NOT EXISTS proxies (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    name         TEXT NOT NULL,
    url          TEXT NOT NULL,
    enabled      INTEGER NOT NULL DEFAULT 1,
    weight       INTEGER NOT NULL DEFAULT 1,
    fail_count   INTEGER NOT NULL DEFAULT 0,
    last_used    INTEGER,
    last_error   TEXT,
    created_at   INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS requests (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    ts              INTEGER NOT NULL,
    model           TEXT NOT NULL,
    upstream_model  TEXT,
    proxy_id        INTEGER,
    proxy_name      TEXT,
    account_id      INTEGER,
    account_label   TEXT,
    status          INTEGER NOT NULL,
    error           TEXT,
    ttfb_ms         INTEGER,
    total_ms        INTEGER NOT NULL,
    prompt_chars    INTEGER NOT NULL,
    response_chars  INTEGER NOT NULL,
    prompt_tokens   INTEGER NOT NULL,
    output_tokens   INTEGER NOT NULL,
    endpoint        TEXT,
    stream          INTEGER NOT NULL DEFAULT 0,
    prompt_body     TEXT,
    response_body   TEXT,
    reasoning_body  TEXT,
    client_ip       TEXT,
    client_port     INTEGER,
    client_ua       TEXT,
    client_headers  TEXT,
    upstream_model_id TEXT,
    downgrade       TEXT,
    refused         INTEGER NOT NULL DEFAULT 0,
    trace_id        TEXT
);
CREATE INDEX IF NOT EXISTS idx_requests_ts ON requests(ts);
CREATE INDEX IF NOT EXISTS idx_requests_proxy ON requests(proxy_id);
CREATE INDEX IF NOT EXISTS idx_requests_model ON requests(model);

-- Persisted HTTP Dump ring (latest debugHTTPRingCapacity captures). Text can
-- contain cookies/prompts: this is the same sensitivity as the requests table.
CREATE TABLE IF NOT EXISTS http_dumps (
    id            INTEGER PRIMARY KEY,
    ts            INTEGER NOT NULL,
    captured_at   TEXT,
    transport     TEXT,
    method        TEXT,
    url           TEXT,
    host          TEXT,
    body_total    INTEGER,
    body_shown    INTEGER,
    redacted      INTEGER,
    source_ip     TEXT,
    egress_ip     TEXT,
    body_text     TEXT
);
CREATE INDEX IF NOT EXISTS idx_http_dumps_ts ON http_dumps(ts);

-- Hourly aggregate (kept forever; detail rows expire after retention_days)
CREATE TABLE IF NOT EXISTS stats_hourly (
    bucket          INTEGER NOT NULL,    -- unix ts of hour start
    model           TEXT NOT NULL,
    proxy_id        INTEGER NOT NULL,    -- 0 = no proxy
    requests        INTEGER NOT NULL DEFAULT 0,
    successes       INTEGER NOT NULL DEFAULT 0,
    failures        INTEGER NOT NULL DEFAULT 0,
    total_ms        INTEGER NOT NULL DEFAULT 0,
    p50_ms          INTEGER NOT NULL DEFAULT 0,
    p95_ms          INTEGER NOT NULL DEFAULT 0,
    prompt_tokens   INTEGER NOT NULL DEFAULT 0,
    output_tokens   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (bucket, model, proxy_id)
);
CREATE INDEX IF NOT EXISTS idx_hourly_bucket ON stats_hourly(bucket);

-- Daily aggregate (kept forever)
CREATE TABLE IF NOT EXISTS stats_daily (
    bucket          INTEGER NOT NULL,
    model           TEXT NOT NULL,
    proxy_id        INTEGER NOT NULL,
    requests        INTEGER NOT NULL DEFAULT 0,
    successes       INTEGER NOT NULL DEFAULT 0,
    failures        INTEGER NOT NULL DEFAULT 0,
    total_ms        INTEGER NOT NULL DEFAULT 0,
    p50_ms          INTEGER NOT NULL DEFAULT 0,
    p95_ms          INTEGER NOT NULL DEFAULT 0,
    prompt_tokens   INTEGER NOT NULL DEFAULT 0,
    output_tokens   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (bucket, model, proxy_id)
);
CREATE INDEX IF NOT EXISTS idx_daily_bucket ON stats_daily(bucket);

CREATE TABLE IF NOT EXISTS sessions (
    token        TEXT PRIMARY KEY,
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS kv (
    k TEXT PRIMARY KEY,
    v TEXT
);

-- Cookie pool: one row per Google signed-in account (full gemini.google.com cookie string).
-- Requests pick the least-recently-used enabled account, providing natural rotation and spreading per-IP load.
CREATE TABLE IF NOT EXISTS accounts (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    label         TEXT NOT NULL DEFAULT '',      -- operator-assigned name (usually email)
    cookie        TEXT NOT NULL,                 -- full cookie string "k=v; k=v"
    status        TEXT NOT NULL DEFAULT 'enabled', -- enabled | disabled
    note          TEXT NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL,
    last_used_at  INTEGER NOT NULL DEFAULT 0,     -- last time this account was selected for a request
    last_ok_at    INTEGER NOT NULL DEFAULT 0,     -- last time a request using this account succeeded
    last_error    TEXT NOT NULL DEFAULT '',
    fail_count    INTEGER NOT NULL DEFAULT 0,     -- consecutive failures; reset to 0 on success
    proxy_id      INTEGER NOT NULL DEFAULT 0,     -- pinned exit proxy; 0 = not yet assigned
    authuser      INTEGER NOT NULL DEFAULT 0      -- browser multi-account index (/u/N); 0 = default account
);
CREATE INDEX IF NOT EXISTS idx_accounts_pick ON accounts(status, last_used_at);

-- Full history of upstream HTTP requests captured by the HTTP dump (debug_http), one
-- row per call to Google, for research / the GW-New-Log sheet export. Unlike
-- http_dumps (the panel's 200-entry cache, cleared by "Clear buffer") it is never
-- trimmed except by retention_days. trace_id joins them to requests.trace_id (one prompt -> several calls).
-- headers are always stored (credentials redacted); body / body_decoded (the decoded
-- prompt payload) / text (the full raw dump) are only stored when log_content is on,
-- and source_ip (the caller) only when log_client is on. Detail rows expire with retention_days, like requests.
CREATE TABLE IF NOT EXISTS http_dump_log (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    ts_ms       INTEGER NOT NULL,
    trace_id    TEXT,
    transport   TEXT NOT NULL,
    method      TEXT NOT NULL,
    url         TEXT NOT NULL,
    host        TEXT,
    source_ip   TEXT,
    egress_ip   TEXT,
    body_total  INTEGER NOT NULL DEFAULT 0,
    body_shown  INTEGER NOT NULL DEFAULT 0,
    redacted    INTEGER NOT NULL DEFAULT 0,
    headers     TEXT,
    body        TEXT,
    body_decoded TEXT,
    text        TEXT
);
CREATE INDEX IF NOT EXISTS idx_http_dump_log_ts ON http_dump_log(ts_ms);
CREATE INDEX IF NOT EXISTS idx_http_dump_log_trace ON http_dump_log(trace_id);
`

func getDB() *dbx {
	dbOnce.Do(func() {
		var driver, connStr, sqliteDir string
		if dsnEnv := strings.TrimSpace(os.Getenv("SQL_DSN")); dsnEnv != "" {
			curDialect, driver, connStr = detectDSN(dsnEnv)
		} else {
			curDialect = dialectSQLite
			driver = "sqlite"
			path := cfg.DBPath
			if path == "" {
				path = "./data/gemini.db"
			}
			sqliteDir = filepath.Dir(path)
			if err := os.MkdirAll(sqliteDir, 0o755); err != nil {
				fmt.Fprintf(os.Stderr, "[db] failed to create directory %s: %v\n%s", sqliteDir, err, dbPermHint(sqliteDir))
				os.Exit(1)
			}
			connStr = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)", path)
		}
		conn, err := sql.Open(driver, connStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[db] open failed: %v\n", err)
			os.Exit(1)
		}
		conn.SetMaxOpenConns(8)
		conn.SetMaxIdleConns(4)
		conn.SetConnMaxLifetime(0)
		// An earlier build of this fork created its research history as "http_dumps" (column
		// ts_ms). Upstream now uses that name for the panel cache, so move ours to
		// http_dump_log before the schema runs (lossless rename; no-op otherwise).
		if curDialect == dialectSQLite {
			var n int
			_ = conn.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('http_dumps') WHERE name='ts_ms'`).Scan(&n)
			if n > 0 {
				_, _ = conn.Exec(`DROP INDEX IF EXISTS idx_http_dumps_ts`)
				_, _ = conn.Exec(`DROP INDEX IF EXISTS idx_http_dumps_trace`)
				if _, err := conn.Exec(`ALTER TABLE http_dumps RENAME TO http_dump_log`); err == nil {
					logf("[db] migrated research http_dumps -> http_dump_log")
				}
			}
		}
		// mysql/pg drivers do not accept multi-statement Exec; run each statement individually per dialect.
		for _, stmt := range schemaStatements(curDialect) {
			if _, err := conn.Exec(stmt); err != nil {
				// MySQL CREATE INDEX has no IF NOT EXISTS; ignore duplicate-index errors on restart.
				if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(stmt)), "CREATE INDEX") {
					continue
				}
				// Most common SQLite error SQLITE_CANTOPEN(14): directory accessible but not writable.
				hint := ""
				if curDialect == dialectSQLite {
					hint = dbPermHint(sqliteDir)
				}
				fmt.Fprintf(os.Stderr, "[db] schema init failed: %v\n  stmt: %s\n%s", err, stmt, hint)
				os.Exit(1)
			}
		}
		// Column migrations for existing SQLite DBs. New DBs and MySQL/PG don't need these (errors are ignored).
		if curDialect == dialectSQLite {
			_, _ = conn.Exec(`ALTER TABLE requests ADD COLUMN upstream_model TEXT`)
			_, _ = conn.Exec(`ALTER TABLE requests ADD COLUMN account_id INTEGER`)
			_, _ = conn.Exec(`ALTER TABLE requests ADD COLUMN account_label TEXT`)
			_, _ = conn.Exec(`ALTER TABLE accounts ADD COLUMN proxy_id INTEGER NOT NULL DEFAULT 0`)
			_, _ = conn.Exec(`ALTER TABLE requests DROP COLUMN prompt_preview`)
			_, _ = conn.Exec(`ALTER TABLE requests DROP COLUMN response_preview`)
		}
		// Logging columns are added on all three backends: insertRequest names them, so a
		// missing column would fail every insert. Errors are ignored (column already exists).
		for _, col := range []string{
			"prompt_body TEXT", "response_body TEXT", "reasoning_body TEXT",
			"client_ip TEXT", "client_port INTEGER", "client_ua TEXT", "client_headers TEXT",
			"upstream_model_id TEXT", "downgrade TEXT", "refused INTEGER NOT NULL DEFAULT 0",
			"trace_id TEXT",
		} {
			_, _ = conn.Exec(`ALTER TABLE requests ADD COLUMN ` + col)
		}
		_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_requests_client_ip ON requests(client_ip)`)
		_, _ = conn.Exec(`CREATE INDEX IF NOT EXISTS idx_requests_trace ON requests(trace_id)`)
		// authuser column must be added for all three DB backends: a missing column causes the
		// full account SELECT to fail and empties the cookie pool. Errors are ignored (column already exists).
		_, _ = conn.Exec(`ALTER TABLE accounts ADD COLUMN authuser INTEGER NOT NULL DEFAULT 0`)
		db = conn
		dbw = &dbx{conn}
		logf("[db] opened dialect=%d driver=%s", curDialect, driver)
	})
	return dbw
}

// Request rows ───────────────────────────────────────────────────────────────

type RequestRow struct {
	ID            int64  `json:"id"`
	TS            int64  `json:"ts"`
	Model         string `json:"model"`
	UpstreamModel string `json:"upstream_model"`
	ProxyID       *int64 `json:"proxy_id"`
	ProxyName     string `json:"proxy_name"`
	AccountID     *int64 `json:"account_id"`
	AccountLabel  string `json:"account_label"`
	Status        int    `json:"status"`
	Error         string `json:"error"`
	TTFBMs        *int64 `json:"ttfb_ms"`
	TotalMs       int64  `json:"total_ms"`
	PromptChars   int    `json:"prompt_chars"`
	ResponseChars int    `json:"response_chars"`
	PromptTokens  int    `json:"prompt_tokens"`
	OutputTokens  int    `json:"output_tokens"`
	Endpoint      string `json:"endpoint"`
	Stream        int    `json:"stream"`
	PromptBody    string `json:"prompt_body,omitempty"`
	ResponseBody  string `json:"response_body,omitempty"`
	ReasoningBody string `json:"reasoning_body,omitempty"`
	ClientIP      string `json:"client_ip,omitempty"`
	ClientPort    int    `json:"client_port,omitempty"`
	ClientUA      string `json:"client_ua,omitempty"`
	ClientHeaders string `json:"client_headers,omitempty"`
	// Derived signals computed at record time (see content_signals.go / strict_model.go).
	UpstreamModelID string `json:"upstream_model_id,omitempty"` // 16-hex model build id from the response frame
	Downgrade       string `json:"downgrade,omitempty"`         // "" unknown | "ok" | "rename" | "downgrade"
	Refused         int    `json:"refused,omitempty"`           // 1 if the response looks like a model refusal
	TraceID         string `json:"trace_id,omitempty"`          // joins this row to its http_dumps rows
}

// nullIfEmpty stores "" and 0 as SQL NULL so optional logging columns stay NULL when off.
func nullIfEmpty[T comparable](v T) interface{} {
	var zero T
	if v == zero {
		return nil
	}
	return v
}

func insertRequest(r *RequestRow) {
	_, err := getDB().Exec(`INSERT INTO requests
        (ts, model, upstream_model, proxy_id, proxy_name, account_id, account_label,
         status, error, ttfb_ms, total_ms,
         prompt_chars, response_chars, prompt_tokens, output_tokens,
         endpoint, stream, prompt_body, response_body, reasoning_body,
         client_ip, client_port, client_ua, client_headers,
         upstream_model_id, downgrade, refused, trace_id)
        VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.TS, r.Model, r.UpstreamModel, r.ProxyID, r.ProxyName, r.AccountID, r.AccountLabel,
		r.Status, r.Error, r.TTFBMs, r.TotalMs,
		r.PromptChars, r.ResponseChars, r.PromptTokens, r.OutputTokens,
		r.Endpoint, r.Stream,
		nullIfEmpty(r.PromptBody), nullIfEmpty(r.ResponseBody), nullIfEmpty(r.ReasoningBody),
		nullIfEmpty(r.ClientIP), nullIfEmpty(r.ClientPort), nullIfEmpty(r.ClientUA), nullIfEmpty(r.ClientHeaders),
		nullIfEmpty(r.UpstreamModelID), nullIfEmpty(r.Downgrade), r.Refused, nullIfEmpty(r.TraceID))
	if err != nil {
		logf("[db] insert request failed: %v", err)
	}
}

// formTokenRe matches the per-session XSRF token Gemini sends as the `at` form field
// (SNlM0e). Like cookie values it is a live credential, so it is masked before a dump
// is persisted (and therefore before it can reach the sheet export).
var formTokenRe = regexp.MustCompile(`(^|[&\s])at=[^&\s]*`)

func redactFormTokens(s string) string {
	return formTokenRe.ReplaceAllString(s, "${1}at=<redacted>")
}

// redactDumpHeaders re-masks credential headers in a raw dump. Captures taken with
// --debug-http-secrets carry real cookie/authorization values; the research history
// (and so the sheet) must never hold them.
func redactDumpHeaders(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		name, val, ok := strings.Cut(l, ": ")
		if !ok || !sensitiveHeaders[strings.ToLower(strings.TrimSpace(name))] {
			continue
		}
		lines[i] = name + ": " + redactHeader(strings.TrimSpace(name), strings.TrimRight(val, "\r"), false)
	}
	return strings.Join(lines, "\n")
}

// insertHTTPDumpLog appends one captured upstream request to the research history. The dump text (which
// carries a body preview, i.e. prompt content) is only stored when log_content is on.
func insertHTTPDumpLog(c CapturedRequest) {
	c.Text = redactDumpHeaders(c.Text)     // always masked here, even with --debug-http-secrets
	headers, body := splitDumpText(c.Text) // same split as the GUI CSV export
	text, decoded := "", ""
	if rtCfg().LogContent {
		body = redactFormTokens(body)
		text, decoded = redactFormTokens(c.Text), decodeDumpBody(body)
	} else {
		body = ""
	}
	sourceIP := c.SourceIP // the caller's address: same log_client gate as requests.client_ip
	if !rtCfg().LogClient {
		sourceIP = ""
	}
	redacted := 0
	if c.Redacted {
		redacted = 1
	}
	_, err := getDB().Exec(`INSERT INTO http_dump_log
        (ts_ms, trace_id, transport, method, url, host, source_ip, egress_ip,
         body_total, body_shown, redacted, headers, body, body_decoded, text)
        VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.TS, nullIfEmpty(c.TraceID), c.Transport, c.Method, c.URL, nullIfEmpty(c.Host),
		nullIfEmpty(sourceIP), nullIfEmpty(c.EgressIP),
		c.BodyTotal, c.BodyShown, redacted,
		nullIfEmpty(headers), nullIfEmpty(body), nullIfEmpty(decoded), nullIfEmpty(text))
	if err != nil {
		logf("[db] insert http dump log failed: %v", err)
	}
}

// Sessions ───────────────────────────────────────────────────────────────────

func createSession(token string, ttl time.Duration) {
	now := time.Now().Unix()
	_, err := getDB().Exec(upsert("sessions", []string{"token", "created_at", "expires_at"}, []string{"token"}),
		token, now, now+int64(ttl.Seconds()))
	if err != nil {
		logf("[db] session insert failed: %v", err)
	}
}

func validSession(token string) bool {
	if token == "" {
		return false
	}
	var exp int64
	err := getDB().QueryRow(`SELECT expires_at FROM sessions WHERE token=?`, token).Scan(&exp)
	if err != nil {
		return false
	}
	return time.Now().Unix() < exp
}

// KV helpers ─────────────────────────────────────────────────────────────────

func kvGet(k string) string {
	var v string
	if err := getDB().QueryRow(`SELECT v FROM kv WHERE k=?`, k).Scan(&v); err != nil {
		return ""
	}
	return v
}

func kvSet(k, v string) error {
	_, err := getDB().Exec(upsert("kv", []string{"k", "v"}, []string{"k"}), k, v)
	return err
}

// dbPermHint returns an actionable hint when the database file cannot be opened.
//
// The container image is distroless + USER nonroot (uid 65532). A bind-mount replaces
// the /data ownership with the host directory's owner. When the host directory doesn't
// exist, Docker creates it owned by root, so uid 65532 can't write — this is the root
// cause of `unable to open database file (14)`. Chowning to 65532 fixes it immediately.
func dbPermHint(dir string) string {
	uid := os.Getuid() // returns -1 on Windows, where this issue doesn't apply
	return fmt.Sprintf(""+
		"      Current process uid=%d cannot write to %s.\n"+
		"      Most common cause in Docker: bind-mount host directory is owned by root\n"+
		"      while the image runs as nonroot (65532). Two fixes:\n"+
		"        1) Use a named volume (recommended): volumes: gw2a-data:/data\n"+
		"        2) Keep the bind-mount and fix ownership: sudo chown -R 65532:65532 ./data\n",
		uid, dir)
}
