package app

import (
	"fmt"
	"os"
)

// backfillSignals recomputes the two derived request signals that are pure functions
// of columns we already persist, for older rows recorded before the signal code existed:
//
//   - downgrade — classifyDowngrade(model, upstream_model); both inputs are stored columns.
//   - refused   — looksRefused(response_body); the stored (data-URL-stripped) final text.
//
// upstream_model_id is deliberately NOT backfilled: it is extracted from the raw response
// frame (res.Raw), which is never persisted, so it is unrecoverable for historical rows and
// can only be captured forward by the live recorder.
//
// It is idempotent: downgrade is only (re)computed where the column is still NULL, and refused
// is only ever flipped 0->1. Re-running it produces the same result and never un-sets a value.
// A dry run reports the counts without writing.
func backfillSignals(dryRun bool) error {
	dbc := getDB()

	// Candidate rows: those that could gain a downgrade verdict (have a reported upstream_model
	// but no downgrade recorded yet) or a refusal flag (have a stored response body, not yet flagged).
	rows, err := dbc.Query(`SELECT id, model,
	        COALESCE(upstream_model, ''), COALESCE(downgrade, ''),
	        COALESCE(response_body, ''), refused
	    FROM requests
	    WHERE (downgrade IS NULL AND upstream_model IS NOT NULL AND upstream_model != '')
	       OR (refused = 0 AND response_body IS NOT NULL AND response_body != '')`)
	if err != nil {
		return fmt.Errorf("select candidates: %w", err)
	}

	type update struct {
		id           int64
		setDowngrade string // "" = leave column alone
		setRefused   bool   // true = set refused=1
	}
	var updates []update
	var scanned, dgByClass = 0, map[string]int{}
	var refusedFound int

	for rows.Next() {
		var id int64
		var model, upstreamModel, curDowngrade, respBody string
		var curRefused int
		if err := rows.Scan(&id, &model, &upstreamModel, &curDowngrade, &respBody, &curRefused); err != nil {
			rows.Close()
			return fmt.Errorf("scan: %w", err)
		}
		scanned++

		u := update{id: id}
		changed := false

		// downgrade: only compute where it was never recorded (NULL -> "" via COALESCE) and we
		// actually have a reported name to compare against. A non-empty verdict is written back;
		// classifyDowngrade returning "" (can't judge) leaves the column NULL, same as the recorder.
		if curDowngrade == "" && upstreamModel != "" {
			if v := classifyDowngrade(model, upstreamModel); v != "" {
				u.setDowngrade = v
				dgByClass[v]++
				changed = true
			}
		}

		// refused: only ever 0 -> 1, from the stored response text.
		if curRefused == 0 && respBody != "" && looksRefused(respBody) {
			u.setRefused = true
			refusedFound++
			changed = true
		}

		if changed {
			updates = append(updates, u)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate: %w", err)
	}
	rows.Close()

	fmt.Fprintf(os.Stderr, "[backfill] scanned %d candidate rows: %d downgrade verdicts (ok=%d rename=%d downgrade=%d), %d refusals\n",
		scanned, dgByClass["ok"]+dgByClass["rename"]+dgByClass["downgrade"],
		dgByClass["ok"], dgByClass["rename"], dgByClass["downgrade"], refusedFound)

	if dryRun {
		fmt.Fprintf(os.Stderr, "[backfill] dry run: %d rows would be updated, nothing written\n", len(updates))
		return nil
	}
	if len(updates) == 0 {
		fmt.Fprintln(os.Stderr, "[backfill] nothing to update")
		return nil
	}

	tx, err := dbc.Begin()
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	for _, u := range updates {
		switch {
		case u.setDowngrade != "" && u.setRefused:
			_, err = tx.Exec(`UPDATE requests SET downgrade = ?, refused = 1 WHERE id = ?`, u.setDowngrade, u.id)
		case u.setDowngrade != "":
			_, err = tx.Exec(`UPDATE requests SET downgrade = ? WHERE id = ?`, u.setDowngrade, u.id)
		case u.setRefused:
			_, err = tx.Exec(`UPDATE requests SET refused = 1 WHERE id = ?`, u.id)
		}
		if err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("update id=%d: %w", u.id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	fmt.Fprintf(os.Stderr, "[backfill] updated %d rows\n", len(updates))
	return nil
}
