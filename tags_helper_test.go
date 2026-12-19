package main

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Tag writers for tests: v0.13.0 removed the `tag` command, and --tag still
// filters on tags written before it.

// sessionExists reports whether a session id is present in the index. Tagging a
// non-indexed id is almost always a typo, so callers reject it up front.
func (ix *Index) sessionExists(id string) (bool, error) {
	var n int
	if err := ix.db.QueryRow(`SELECT 1 FROM sessions WHERE id = ? LIMIT 1`, id).Scan(&n); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// AddTags attaches one or more tags to a session. Tags are normalised (trimmed,
// lower-cased); duplicates and blanks are skipped. Returns how many new tags
// were stored (already-present tags don't count). Errors if the session is not
// indexed.
func (ix *Index) AddTags(sessionID string, tags []string) (int, error) {
	ok, err := ix.sessionExists(sessionID)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("session %q is not indexed (run `recall index`?)", sessionID)
	}
	tx, err := ix.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO session_tags(session_id, tag, created_at) VALUES(?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	now := time.Now().UnixMilli()
	added := 0
	for _, raw := range tags {
		tag := normalizeTag(raw)
		if tag == "" {
			continue
		}
		res, err := stmt.Exec(sessionID, tag, now)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added++
		}
	}
	return added, tx.Commit()
}

// SessionTags returns the tags on one session, alphabetically.
func (ix *Index) SessionTags(sessionID string) ([]string, error) {
	rows, err := ix.db.Query(`SELECT tag FROM session_tags WHERE session_id = ? ORDER BY tag`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
