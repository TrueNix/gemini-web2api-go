package app

import (
	"database/sql"
	"sync/atomic"
)

// httpDumpPersist is enabled only after initHTTPDumpPersistence has successfully
// loaded the table, so tests and early startup never touch the DB from the capture path.
var httpDumpPersist atomic.Bool

func initHTTPDumpPersistence() {
	if err := loadHTTPDumps(); err != nil {
		logf("[debug-http] persistence disabled: %v", err)
		return
	}
	httpDumpPersist.Store(true)
}

// loadHTTPDumps restores the newest ring entries and advances the ID sequence so
// new captures do not collide with persisted ones.
func loadHTTPDumps() error {
	rows, err := getDB().Query(`SELECT id, ts, captured_at, transport, method, url, host,
		body_total, body_shown, redacted, source_ip, egress_ip, body_text
		FROM http_dumps ORDER BY id DESC LIMIT ?`, debugHTTPRingCapacity)
	if err != nil {
		return err
	}
	defer rows.Close()

	var newestFirst []CapturedRequest
	for rows.Next() {
		var c CapturedRequest
		var redacted int
		if err := rows.Scan(&c.ID, &c.TS, &c.Time, &c.Transport, &c.Method, &c.URL,
			&c.Host, &c.BodyTotal, &c.BodyShown, &redacted, &c.SourceIP, &c.EgressIP, &c.Text); err != nil {
			return err
		}
		c.Redacted = redacted != 0
		newestFirst = append(newestFirst, c)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	debugHTTPRing.Clear()
	var maxID uint64
	for i := len(newestFirst) - 1; i >= 0; i-- {
		c := newestFirst[i]
		debugHTTPRing.Add(c)
		if c.ID > maxID {
			maxID = c.ID
		}
	}
	debugHTTPSeq.Store(maxID)
	return nil
}

func persistHTTPDump(c CapturedRequest) {
	if !httpDumpPersist.Load() {
		return
	}
	go saveHTTPDump(c)
}

func saveHTTPDump(c CapturedRequest) {
	redacted := 0
	if c.Redacted {
		redacted = 1
	}
	_, err := getDB().Exec(`INSERT INTO http_dumps
		(id, ts, captured_at, transport, method, url, host, body_total, body_shown,
		 redacted, source_ip, egress_ip, body_text)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.ID, c.TS, c.Time, c.Transport, c.Method, c.URL, c.Host,
		c.BodyTotal, c.BodyShown, redacted, c.SourceIP, c.EgressIP, c.Text)
	if err != nil {
		logf("[debug-http] persist failed: %v", err)
		return
	}
	trimHTTPDumps()
}

// trimHTTPDumps keeps only the newest debugHTTPRingCapacity rows.
func trimHTTPDumps() {
	var cutoff int64
	err := getDB().QueryRow(`SELECT id FROM http_dumps ORDER BY id DESC LIMIT 1 OFFSET ?`,
		debugHTTPRingCapacity-1).Scan(&cutoff)
	if err == sql.ErrNoRows {
		return
	}
	if err != nil {
		return
	}
	_, _ = getDB().Exec(`DELETE FROM http_dumps WHERE id < ?`, cutoff)
}

func clearPersistedHTTPDumps() {
	if !httpDumpPersist.Load() {
		return
	}
	if _, err := getDB().Exec(`DELETE FROM http_dumps`); err != nil {
		logf("[debug-http] clear persisted failed: %v", err)
	}
}
