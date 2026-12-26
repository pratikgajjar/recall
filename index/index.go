// Package index is recall's search index as a library: sessions of messages in
// one SQLite file, searched by words with BM25. A program that has its own
// messages can index and search them without recall's command or its readers.
//
// The index is a cache. The messages stay their owner's: delete the file and
// ingest them again. Open brings an older file up to date and refuses one a newer
// recall wrote (ErrNewerSchema). Writers take turns; readers may read
// meanwhile. What a search returns has its credentials masked (package mask).
package index

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/pratikgajjar/recall/mask"
)

type Index struct {
	db *sql.DB
	// rowSession is the SQL that names a matched row's session: from
	// msg_ranges, or from the row itself where the index has no
	// idx_msg_ranges_lo yet (the next write open adds it).
	rowSession string
	done       func() // lets go of a reader's private copy; nil for a writer
}

// opened is the index on db, its schema checked.
func opened(db *sql.DB) *Index {
	ix := &Index{db: db, rowSession: "f.session_pk"}
	var n int
	if db.QueryRow(`SELECT 1 FROM sqlite_master WHERE name = 'idx_msg_ranges_lo'`).Scan(&n) == nil {
		ix.rowSession = rowSessionSQL
	}
	return ix
}

const (
	sqliteMmapBytes   = 256 << 20 // memory-map the index so FTS reads hit page cache
	sqliteCacheKiB    = 64 << 10  // page cache; negative cache_size means KiB
	sqliteBusyTimeout = 10_000    // ms; safety net — WAL means it should never fire
)

// indexDSN builds the modernc.org/sqlite connection string. Readers and the
// writer share the tuning pragmas but differ where it matters: the writer keeps
// WAL and grabs its lock up front (_txlock=immediate); readers are query_only so
// a search can never take a write lock — under WAL it never blocks the writer.
func indexDSN(path string, readOnly bool) string {
	return path + "?" + dsnParams(readOnly)
}

func dsnParams(readOnly bool) string {
	pragmas := []string{
		"synchronous(NORMAL)",
		"temp_store(MEMORY)",
		fmt.Sprintf("cache_size(-%d)", sqliteCacheKiB),
		fmt.Sprintf("mmap_size(%d)", sqliteMmapBytes),
		fmt.Sprintf("busy_timeout(%d)", sqliteBusyTimeout),
	}
	var params []string
	if readOnly {
		pragmas = append(pragmas, "query_only(1)")
	} else {
		params = append(params, "_txlock=immediate")
		// auto_vacuum must precede journal_mode: switching to WAL writes the
		// file header, after which auto_vacuum changes only through a VACUUM.
		// On an existing index this is a no-op until Compact converts it.
		pragmas = append([]string{"auto_vacuum(INCREMENTAL)"}, pragmas...)
		pragmas = append(pragmas, "journal_mode(WAL)")
	}
	for _, p := range pragmas {
		params = append(params, "_pragma="+p)
	}
	return strings.Join(params, "&")
}

func Open(path string) (*Index, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", indexDSN(path, false))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := bootstrap(db); err != nil {
		db.Close()
		// A schema refusal is already a complete sentence aimed at a person;
		// wrapping it in "bootstrap:" only buries the instruction.
		if errors.Is(err, ErrNewerSchema) {
			return nil, err
		}
		return nil, fmt.Errorf("bootstrap: %w", err)
	}
	return opened(db), nil
}

// openReader opens an index to read, and returns what to do after it closes.
// Under WAL even a reader makes files beside the index, so where it may not (a
// sandbox, a read-only disk) SQLite can't open one that no writer has open.
// That one is read from a private copy: opening it as immutable would give
// wrong rows once a writer starts, and a lock to stop writers would let one
// paused search stop all indexing.
func openReader(path string) (*sql.DB, func(), error) {
	for began := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		db, err := sql.Open("sqlite", indexDSN(path, true))
		if err != nil {
			return nil, nil, err
		}
		var refused *sqlite.Error
		if _, err = readVersion(db); !errors.As(err, &refused) || refused.Code()&0xff != sqlite3.SQLITE_CANTOPEN && refused.Code()&0xff != sqlite3.SQLITE_READONLY {
			return db, func() {}, nil
		}
		db.Close()
		if _, gone := os.Stat(path); gone != nil {
			return nil, nil, err
		}
		db, done, copyErr := openCopy(path)
		if copyErr == nil {
			return db, done, nil
		}
		// A writer at work soon makes the files a reader needs. One that died
		// does not.
		wait := time.Duration(0)
		switch {
		case errors.Is(copyErr, errChanged):
			wait = sqliteBusyTimeout * time.Millisecond
		case errors.Is(copyErr, errUnfinished):
			wait = time.Second
		}
		if time.Since(began) >= wait {
			return nil, nil, fmt.Errorf("%w; reading a copy: %w", err, copyErr)
		}
	}
}

// readVersion is the index's schema version, or "" for one older than versions.
func readVersion(db *sql.DB) (string, error) {
	var v string
	err := db.QueryRow(`SELECT v FROM meta WHERE k='schema_version'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) || err != nil && strings.Contains(err.Error(), "no such table") {
		err = nil
	}
	return v, err
}

func OpenRead(path string) (*Index, error) {
	db, done, err := openReader(path)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			db.Close()
			done()
		}
	}()
	// A read handle is query_only, so it can't run migrateSchema (which DROPs/
	// ALTERs). Guard instead: a stale on-disk schema would make queries return
	// wrong data (e.g. snippet column indices shift), so refuse rather than lie.
	// Write opens migrate on open, so this only trips after a binary
	// upgrade before the first reindex.
	v, err := readVersion(db)
	if err != nil {
		return nil, err
	}
	if v != schemaVersion {
		if newerSchema(v) {
			return nil, fmt.Errorf("%w (v%s); this build understands v%s — upgrade recall."+
				" Rebuilding here would downgrade an index other tools may be sharing",
				ErrNewerSchema, v, schemaVersion)
		}
		have := v
		if have == "" {
			have = "legacy"
		}
		return nil, fmt.Errorf("index schema is outdated (%s, want v%s) — run `recall index` to rebuild", have, schemaVersion)
	}
	ok = true
	ix := opened(db)
	ix.done = done
	return ix, nil
}

// schemaVersion bumps when the on-disk schema changes in a way bootstrap can't
// reach via CREATE IF NOT EXISTS. Each bump triggers a one-shot migration in
// migrateSchema() (drop legacy FTS, drop dead columns, clear checkpoints).
const schemaVersion = "7"

// tailWeightSQL is tailWeight rendered for the bm25() call.
var tailWeightSQL = strconv.FormatFloat(tailWeight, 'f', -1, 64)

func bootstrap(db *sql.DB) error {
	// auto_vacuum=INCREMENTAL is set in the DSN (see indexDSN). It lets
	// Compact return freed pages to the disk without a full VACUUM.
	hadSchema, err := tableExists(db, "sessions")
	if err != nil {
		return err
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS sessions (
			id          TEXT PRIMARY KEY,
			source      TEXT NOT NULL,
			source_id   TEXT NOT NULL,
			project     TEXT,
			title       TEXT,
			started_at  INTEGER,
			ended_at    INTEGER,
			msg_count   INTEGER,
			model       TEXT,
			tokens_in   INTEGER,
			tokens_out  INTEGER,
			cache_read  INTEGER,
			cache_write INTEGER,
			cost_usd    REAL,
			estimated   INTEGER
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_project_started
			ON sessions(project, started_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_started
			ON sessions(started_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_source
			ON sessions(source, started_at DESC)`,
		`CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT)`,
		// session_tags holds user/agent-authored labels. It is durable state:
		// ingest and migrateSchema NEVER touch it, so tags survive every reindex
		// (keyed on the stable session id, source:source_id).
		`CREATE TABLE IF NOT EXISTS session_tags (
			session_id TEXT NOT NULL,
			tag        TEXT NOT NULL,
			created_at INTEGER,
			PRIMARY KEY (session_id, tag)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_session_tags_tag ON session_tags(tag)`,
		// messages_fts.session_pk is UNINDEXED, so deleting a session's rows by
		// that column scans the whole FTS table. A session's messages are inserted
		// consecutively, so their FTS rowids form a contiguous run: record the run
		// and the delete becomes a seek on the FTS primary key instead.
		`CREATE TABLE IF NOT EXISTS msg_ranges (
			session_pk TEXT NOT NULL,
			lo         INTEGER NOT NULL,
			hi         INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_msg_ranges_pk ON msg_ranges(session_pk)`,
		`CREATE INDEX IF NOT EXISTS idx_msg_ranges_lo ON msg_ranges(lo, hi, session_pk)`, // a row's session, unread
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("%s: %w", firstLine(s), err)
		}
	}
	if err := migrateSchema(db); err != nil {
		if errors.Is(err, ErrNewerSchema) {
			return err
		}
		return fmt.Errorf("migrate schema: %w", err)
	}
	for _, s := range ftsStmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("%s: %w", firstLine(s), err)
		}
	}
	if !hadSchema {
		// A new index has no stale rows and no other writer yet. An existing
		// index without these keys has an unknown history, so it is checked
		// once (see ReconcileForeignWrites and NeedsCompaction).
		for _, k := range []string{metaStaleRows, metaSeenMaxRowid, metaChurnBase} {
			if _, err := db.Exec(`INSERT OR IGNORE INTO meta(k,v) VALUES(?, '0')`, k); err != nil {
				return err
			}
		}
	}
	return nil
}

var ftsStmts = []string{
	// `tail` holds everything past the first ExcerptMax characters of a
	// message, in windows, as extra rows. It is weighted down at query time
	// (see tailWeight) so that deep text is findable without competing with
	// the opening of a message, which is where the topic is usually stated.
	// Indexing it at equal weight was measured three ways and cost 7-12% of
	// MRR every time.
	//
	// `day` holds one token, the UTC day the message was said ("d20261205"),
	// so a time window becomes part of the MATCH (see withDays) and FTS5
	// narrows by it natively instead of reading every match to compare `at`.
	// It is the last column, so snippet() prefers text and tail on a tie.
	`CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
		session_pk UNINDEXED,
		idx        UNINDEXED,
		role       UNINDEXED,
		at         UNINDEXED,
		text,
		tail,
		day,
		tokenize = 'porter unicode61 remove_diacritics 1'
	)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS sessions_fts USING fts5(
		session_pk UNINDEXED,
		title,
		project,
		tokenize = 'porter unicode61 remove_diacritics 1'
	)`,
}

// migrateSchema brings legacy on-disk schemas up to the current version.
//
// History:
//   - →v2: drop dead columns (messages_fts.ts, sessions.meta). FTS tables
//     can't be ALTERed, so drop+recreate and clear adapter checkpoints; the
//     next index run rebuilds FTS rows from source transcripts.
//   - →v3: add session_tags (created by bootstrap, non-destructive). The bump
//     just re-stamps the version; no migration step needed here.
//   - →v4: add the usage columns (model, tokens, cost). ALTER-ADD is
//     non-destructive, but existing rows have no usage data, so checkpoints
//     are cleared to force one full rescan that backfills them.
//   - →v5: add msg_ranges (created by bootstrap). Pre-v5 sessions have no range
//     recorded; the delete falls back to the old scan for those and records a
//     range on the way through, so the index heals itself as sessions are
//     touched. No migration step and no forced rescan.
//   - →v7: messages_fts gains `at`, the message's own time, so --since and
//     --before filter on when something was said rather than when its
//     session began, and `day`, its UTC day as a token, so the window is
//     part of the MATCH. The shape check below drops and rebuilds the table.
//
// ErrNewerSchema marks the one situation where rebuilding is the wrong answer.
var ErrNewerSchema = errors.New("index was written by a newer recall")

// newerSchema reports whether an index was written by a build that knows more
// than this one. Treating that as "outdated" and rebuilding is how a shared
// index gets downgraded: the newer tool then finds an old index, rebuilds it
// forward, and the two take turns destroying each other's work — minutes a
// cycle. A version that does not parse is from before versions were numbers,
// which is genuinely older.
func newerSchema(have string) bool {
	h, err := strconv.Atoi(strings.TrimSpace(have))
	if err != nil {
		return false
	}
	w, err := strconv.Atoi(schemaVersion)
	if err != nil {
		return false
	}
	return h > w
}

// tableExists reports whether a table is present, so a shape check can tell
// "wrong shape" from "not created yet".
func tableExists(db *sql.DB, name string) (bool, error) {
	var n int
	err := db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type IN ('table','view') AND name = ?`,
		name).Scan(&n)
	return n > 0, err
}

func migrateSchema(db *sql.DB) error {
	var version string
	_ = db.QueryRow(`SELECT v FROM meta WHERE k='schema_version'`).Scan(&version)
	if version == schemaVersion {
		return nil
	}
	// Never migrate downwards. Writing an older shape into a newer index loses
	// whatever the newer build recorded, silently.
	if newerSchema(version) {
		return fmt.Errorf("%w (v%s); this build understands v%s — upgrade recall"+
			" rather than rebuilding", ErrNewerSchema, version, schemaVersion)
	}

	dirty := false
	legacy, err := tableHasColumn(db, "messages_fts", "ts")
	if err != nil {
		return err
	}
	if legacy {
		if _, err := db.Exec(`DROP TABLE messages_fts`); err != nil {
			return err
		}
		dirty = true
	}
	legacy, err = tableHasColumn(db, "sessions", "meta")
	if err != nil {
		return err
	}
	if legacy {
		if _, err := db.Exec(`ALTER TABLE sessions DROP COLUMN meta`); err != nil {
			return fmt.Errorf("drop sessions.meta: %w", err)
		}
	}

	// v4 usage columns. bootstrap's CREATE IF NOT EXISTS can't reach an
	// existing table, so add them one by one and re-scan to fill them.
	for _, col := range []struct{ name, decl string }{
		{"model", "TEXT"},
		{"tokens_in", "INTEGER"},
		{"tokens_out", "INTEGER"},
		{"cache_read", "INTEGER"},
		{"cache_write", "INTEGER"},
		{"cost_usd", "REAL"},
		{"estimated", "INTEGER"},
	} {
		has, err := tableHasColumn(db, "sessions", col.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE sessions ADD COLUMN ` + col.name + ` ` + col.decl); err != nil {
			return fmt.Errorf("add sessions.%s: %w", col.name, err)
		}
		dirty = true
	}
	// Whatever the version numbers say, the FTS table has to have every column
	// this build writes. Enumerating version transitions one by one missed the
	// v5->v6 `tail` column: the marker was set to 6, the table stayed at 5, and
	// because the marker then matched, nothing ever noticed. Every later ingest
	// failed with "table messages_fts has no column named tail" while the index
	// still looked current — silent and permanent. Check the shape instead of
	// trusting the number.
	// On a fresh database the table does not exist yet; bootstrap creates it
	// immediately after this runs, already at the current shape.
	exists, err := tableExists(db, "messages_fts")
	if err != nil {
		return err
	}
	for _, col := range []string{"text", "tail", "at", "day"} {
		if !exists {
			break
		}
		has, err := tableHasColumn(db, "messages_fts", col)
		if err != nil {
			return err
		}
		if !has {
			if _, err := db.Exec(`DROP TABLE messages_fts`); err != nil {
				return fmt.Errorf("rebuild messages_fts (missing %s): %w", col, err)
			}
			// msg_ranges points at rowids that no longer exist.
			if _, err := db.Exec(`DELETE FROM msg_ranges`); err != nil {
				return err
			}
			dirty = true
			break
		}
	}

	if dirty {
		// FTS was wiped — force a full reindex by clearing per-adapter checkpoints.
		// Without this the checkpoints say the work is done and the rebuilt table
		// stays empty.
		if _, err := db.Exec(`DELETE FROM meta WHERE k LIKE 'ckpt:%'`); err != nil {
			return err
		}
	}
	if _, err := db.Exec(
		`INSERT INTO meta(k,v) VALUES('schema_version',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
		schemaVersion); err != nil {
		return err
	}
	return nil
}

// tableHasColumn returns true if the named column exists on the table. Works
// for ordinary tables and FTS5 virtual tables (which expose schema via
// pragma_table_info).
func tableHasColumn(db *sql.DB, table, column string) (bool, error) {
	var n int
	err := db.QueryRow(
		`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`,
		table, column).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func firstLine(s string) string {
	if i := strings.Index(s, "\n"); i > 0 {
		return s[:i]
	}
	return s
}

// ftsDropper removes a session's message rows from messages_fts.
//
// messages_fts.session_pk is UNINDEXED, so "DELETE ... WHERE session_pk = ?"
// cannot seek — it scans the whole FTS table. Each session's rows go in as
// contiguous rowid runs recorded in msg_ranges, so the delete seeks on the FTS
// primary key instead. A session indexed before v5 has no range; it falls back
// to the scan once and gets a range recorded on reinsert.
//
// Ingest and ForgetSession share this so neither can leave a msg_ranges row
// behind: a stale range outlives its session, and once FTS reuses those rowids
// for another session, the next re-ingest of the first deletes the second's rows.
type ftsDropper struct {
	selRanges, delRange, delRangeRows, delFTS *sql.Stmt
	// deleted counts the FTS rows removed. FTS5 does not remove a deleted
	// row's postings; it writes a delete marker and keeps both until a merge
	// reaches them. The count is the stale data that Compact recovers.
	deleted int64
}

// addStale records n deleted FTS rows in the stale-row counter. It is an
// UPDATE, so an index whose counter is missing (history unknown) keeps it
// missing until Compact sets it.
func addStale(ctx context.Context, tx *sql.Tx, n int64) error {
	if n == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE meta SET v = CAST(v AS INTEGER) + ? WHERE k = ?`, n, metaStaleRows)
	return err
}

func prepareFTSDropper(ctx context.Context, tx *sql.Tx) (*ftsDropper, error) {
	d := &ftsDropper{}
	for _, p := range []struct {
		dst **sql.Stmt
		q   string
	}{
		{&d.selRanges, `SELECT lo, hi FROM msg_ranges WHERE session_pk = ?`},
		{&d.delRange, `DELETE FROM messages_fts WHERE rowid BETWEEN ? AND ?`},
		{&d.delRangeRows, `DELETE FROM msg_ranges WHERE session_pk = ?`},
		{&d.delFTS, `DELETE FROM messages_fts WHERE session_pk = ?`},
	} {
		st, err := tx.PrepareContext(ctx, p.q)
		if err != nil {
			d.Close()
			return nil, err
		}
		*p.dst = st
	}
	return d, nil
}

func (d *ftsDropper) Close() {
	for _, st := range []*sql.Stmt{d.selRanges, d.delRange, d.delRangeRows, d.delFTS} {
		if st != nil {
			st.Close()
		}
	}
}

// drop deletes pk's FTS rows and its recorded ranges.
func (d *ftsDropper) drop(pk string) error {
	rows, err := d.selRanges.Query(pk)
	if err != nil {
		return err
	}
	type span struct{ lo, hi int64 }
	var spans []span
	for rows.Next() {
		var sp span
		if err := rows.Scan(&sp.lo, &sp.hi); err != nil {
			rows.Close()
			return err
		}
		spans = append(spans, sp)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(spans) == 0 {
		res, err := d.delFTS.Exec(pk) // pre-v5 session: no range to seek with
		if err != nil {
			return err
		}
		d.count(res)
		return nil
	}
	for _, sp := range spans {
		res, err := d.delRange.Exec(sp.lo, sp.hi)
		if err != nil {
			return err
		}
		d.count(res)
	}
	return d.forgetRanges(pk)
}

func (d *ftsDropper) count(res sql.Result) {
	if n, err := res.RowsAffected(); err == nil {
		d.deleted += n
	}
}

// forgetRanges drops pk's msg_ranges rows without touching FTS. Used when the
// session row is absent: any range still on record is stale and its rowids may
// already belong to another session.
func (d *ftsDropper) forgetRanges(pk string) error {
	_, err := d.delRangeRows.Exec(pk)
	return err
}

func (ix *Index) IngestBatch(ctx context.Context, source string, sessions []Session, msgs []Message) error {
	return ix.IngestWithMeta(ctx, source, sessions, msgs, nil)
}

// IngestWithMeta is IngestBatch that also sets meta keys in the same
// transaction: a caller's cursor into its source (Sova keeps one per stored
// session) then never runs ahead of, or behind, the rows it describes.
func (ix *Index) IngestWithMeta(ctx context.Context, source string, sessions []Session, msgs []Message, meta map[string]string) error {
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	upsertSess, err := tx.Prepare(`INSERT INTO sessions(id, source, source_id, project, title, started_at, ended_at, msg_count,
			model, tokens_in, tokens_out, cache_read, cache_write, cost_usd, estimated)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			project=excluded.project,
			title=excluded.title,
			started_at=excluded.started_at,
			ended_at=excluded.ended_at,
			msg_count=excluded.msg_count,
			model=excluded.model,
			tokens_in=excluded.tokens_in,
			tokens_out=excluded.tokens_out,
			cache_read=excluded.cache_read,
			cache_write=excluded.cache_write,
			cost_usd=excluded.cost_usd,
			estimated=excluded.estimated`)
	if err != nil {
		return err
	}
	defer upsertSess.Close()

	// messages_fts.session_pk is UNINDEXED, so "DELETE ... WHERE session_pk = ?"
	// cannot seek — it scans the whole FTS table, once per session. Measured on a
	// cold build of 3,583 sessions that was 110s of a 155s run, against 3.3s to
	// insert all 436k messages. Nothing exists to delete on a first index, so ask
	// the sessions table (which does have a primary key) before paying for it.
	sessionExists, err := tx.Prepare(`SELECT 1 FROM sessions WHERE id = ?`)
	if err != nil {
		return err
	}
	defer sessionExists.Close()

	dropper, err := prepareFTSDropper(ctx, tx)
	if err != nil {
		return err
	}
	defer dropper.Close()
	insRange, err := tx.Prepare(`INSERT INTO msg_ranges(session_pk, lo, hi) VALUES(?,?,?)`)
	if err != nil {
		return err
	}
	defer insRange.Close()

	insFTS, err := tx.Prepare(`INSERT INTO messages_fts(session_pk, idx, role, at, text, tail, day) VALUES(?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer insFTS.Close()

	delSessFTS, err := tx.Prepare(`DELETE FROM sessions_fts WHERE session_pk = ?`)
	if err != nil {
		return err
	}
	defer delSessFTS.Close()

	insSessFTS, err := tx.Prepare(`INSERT INTO sessions_fts(session_pk, title, project) VALUES(?,?,?)`)
	if err != nil {
		return err
	}
	defer insSessFTS.Close()

	updAgg, err := tx.Prepare(`UPDATE sessions
		SET msg_count   = COALESCE(msg_count,0) + ?,
		    ended_at    = MAX(COALESCE(ended_at,0), ?),
		    model       = COALESCE(NULLIF(?,''), model),
		    tokens_in   = COALESCE(tokens_in,0)   + ?,
		    tokens_out  = COALESCE(tokens_out,0)  + ?,
		    cache_read  = COALESCE(cache_read,0)  + ?,
		    cache_write = COALESCE(cache_write,0) + ?,
		    cost_usd    = COALESCE(cost_usd,0.0)  + ?,
		    estimated   = ?
		WHERE id = ?`)
	if err != nil {
		return err
	}
	defer updAgg.Close()

	// Group by session, and keep one message per (session, idx). An adapter can
	// legitimately emit the same session id twice in a batch — cursor-agent
	// derives the id from a filename, and 7 transcripts exist both standalone and
	// under subagents/ — which otherwise inserts every message twice under the
	// same idx. Later wins: the fuller, more recent copy.
	bySession := map[string][]Message{}
	seenMsg := map[string]int{} // "sid\x00idx" -> position in bySession[sid]
	for _, m := range msgs {
		key := m.SourceID + "\x00" + strconv.Itoa(m.Idx)
		if pos, dup := seenMsg[key]; dup {
			bySession[m.SourceID][pos] = m
			continue
		}
		seenMsg[key] = len(bySession[m.SourceID])
		bySession[m.SourceID] = append(bySession[m.SourceID], m)
	}

	doneSession := map[string]bool{}
	for _, s := range sessions {
		if err := ctx.Err(); err != nil {
			return err
		}
		pk := source + ":" + s.SourceID
		// Same reason: a repeated session in one batch would delete the rows the
		// earlier pass just wrote and insert them again.
		if !s.Append {
			if doneSession[pk] {
				continue
			}
			doneSession[pk] = true
		}

		if s.Append {
			added := 0
			var aLo, aHi int64 = -1, -1
			for i, m := range bySession[s.SourceID] {
				if i&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				head, tails := splitForIndex(hide(m.Text))
				if head == "" {
					continue
				}
				rowsFor := make([][2]string, 0, 1+len(tails))
				rowsFor = append(rowsFor, [2]string{head, ""})
				for _, t := range tails {
					rowsFor = append(rowsFor, [2]string{"", t})
				}
				var res sql.Result
				var err error
				for _, r := range rowsFor {
					res, err = insFTS.Exec(pk, m.Idx, m.Role, m.TS, r[0], r[1], dayToken(m.TS)+dayMasked)
					if err != nil {
						return fmt.Errorf("append msg %s/%d: %w", pk, m.Idx, err)
					}
					if rid, e := res.LastInsertId(); e == nil {
						if aLo < 0 {
							aLo = rid
						}
						aHi = rid
					}
				}
				// Appended rows are a separate run from the session's earlier ones;
				// the range is recorded above, or a later delete would leave them
				// orphaned in FTS.
				added++
			}
			if aLo >= 0 {
				if _, err := insRange.Exec(pk, aLo, aHi); err != nil {
					return err
				}
			}
			u := withEstimate(s)
			if _, err := updAgg.Exec(added, s.EndedAt, u.Model,
				u.TokensIn, u.TokensOut, u.CacheRead, u.CacheWrite, u.CostUSD, u.Estimated,
				pk); err != nil {
				return fmt.Errorf("append agg %s: %w", pk, err)
			}
			continue
		}
		// Check before the upsert creates the row.
		var one int
		hadRows := sessionExists.QueryRow(pk).Scan(&one) == nil

		u := withEstimate(s)
		if _, err := upsertSess.Exec(pk, source, s.SourceID, s.Project, s.Title,
			s.StartedAt, s.EndedAt, s.MsgCount,
			u.Model, u.TokensIn, u.TokensOut, u.CacheRead, u.CacheWrite, u.CostUSD, u.Estimated); err != nil {
			return fmt.Errorf("upsert session %s: %w", pk, err)
		}
		if hadRows {
			if err := dropper.drop(pk); err != nil {
				return err
			}
			if _, err := delSessFTS.Exec(pk); err != nil {
				return err
			}
		} else if err := dropper.forgetRanges(pk); err != nil {
			// An index written before ForgetSession cleaned up after itself can
			// still hold ranges for a session that has since come back.
			return err
		}
		if _, err := insSessFTS.Exec(pk, s.Title, s.Project); err != nil {
			return fmt.Errorf("insert session_fts %s: %w", pk, err)
		}
		var lo, hi int64 = -1, -1
		for i, m := range bySession[s.SourceID] {
			if i&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			head, tails := splitForIndex(hide(m.Text))
			if head == "" {
				continue
			}
			rowsFor := make([][2]string, 0, 1+len(tails))
			rowsFor = append(rowsFor, [2]string{head, ""})
			for _, t := range tails {
				rowsFor = append(rowsFor, [2]string{"", t})
			}
			// A source without message times (a note, a doc) is dated by its session.
			at := m.TS
			if at == 0 {
				at = s.StartedAt
			}
			for _, r := range rowsFor {
				res, err := insFTS.Exec(pk, m.Idx, m.Role, at, r[0], r[1], dayToken(at)+dayMasked)
				if err != nil {
					return fmt.Errorf("insert msg %s/%d: %w", pk, m.Idx, err)
				}
				// Rows for one session go in consecutively, so the run is [first,last].
				if rid, err := res.LastInsertId(); err == nil {
					if lo < 0 {
						lo = rid
					}
					hi = rid
				}
			}
		}
		if lo >= 0 {
			if _, err := insRange.Exec(pk, lo, hi); err != nil {
				return err
			}
		}
	}
	if err := addStale(ctx, tx, dropper.deleted); err != nil {
		return err
	}
	for k, v := range meta {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// charsPerToken is the fallback ratio for sources that report no usage.
// Calibrated against Cursor's contextTokensUsed over 40 real sessions
// (median 2.7 chars/token) and the common BPE rule of thumb (~4 for prose,
// ~2.5 for code); agent transcripts are code-heavy, so 3 splits the
// difference. Only ever a ballpark — rows derived this way carry
// Estimated=true so callers can mark them.
//
// ponytail: one global ratio, not per-model tokenizers. Swap in tiktoken
// only if someone needs billing-grade numbers from an unreported source.
const charsPerToken = 3

// withEstimate fills in a token estimate for sources that report no usage.
// A source that reported anything real is returned untouched.
func withEstimate(s Session) Session {
	if s.TokensIn+s.TokensOut+s.CacheRead+s.CacheWrite > 0 || s.Chars <= 0 {
		return s
	}
	s.TokensIn = s.Chars / charsPerToken
	s.Estimated = true
	return s
}

// toolArgSuffix matches the clipped argument an adapter appends after a
// tool-call marker: "[tool:bash] git log --oneline" -> "[tool:bash]".
var toolArgSuffix = regexp.MustCompile(`(?m)^(\[(?:tool|tool_use):[^\]]+\]|\[call [^\]]+\]) .*$`)

// splitForIndex prepares a message for the search index. Transcripts render
// from the adapter's Fetch, so this affects search only.
//
// The tool-call argument is dropped here while staying visible in a rendered
// transcript. Indexing it is actively harmful: measured against the sessions
// agents actually went on to read, indexing command text collapsed rank@1 from
// 10 to 1 and halved MRR, because a shell command shares enough vocabulary with
// an unrelated query to win the AND pass and crowd out the right session.
// Only the argument is stripped, never the marker itself — 13% of messages are
// nothing but a marker, and removing those entirely drops them from the index.
//
// It divides a message into the opening that is indexed normally and the
// windows of everything after it.
//
// Truncating at ExcerptMax left 44% of all human and model prose unsearchable:
// only ~5% of parts are long enough to cut, but they carry nearly half the
// characters, because long messages are where the substance is. Indexing all of
// it at equal weight was tried three ways — a bigger cap, and windows 3 and 40
// deep — and cost 7% to 12.5% of MRR every time: to a two-word query the tail of
// a long message is mostly noise, and it pushes the right session down.
//
// So the opening keeps its place and the rest goes into a column the ranking
// discounts. Windows overlap so a phrase across a boundary survives whole.
func splitForIndex(s string) (head string, tail []string) {
	s = toolArgSuffix.ReplaceAllString(s, "$1")
	// Transcripts contain truncated multibyte sequences — a tool that printed
	// half a rune before dying, a log with a stray byte. Storing them means
	// every consumer has to cope: the snippet of such a row is not valid UTF-8,
	// and a JSON document containing it is not parseable at all.
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if len(s) <= ExcerptMax {
		return s, nil
	}
	cut := boundary(s, 0, ExcerptMax)
	head = strings.TrimSpace(s[:cut])
	// Repetitive text — a progress bar, a log line retried fifty times — yields
	// windows identical to each other. They add no searchable content, only
	// rows and term-frequency noise.
	seen := map[string]bool{head: true}
	emit := func(w string) {
		if w == "" || seen[w] {
			return
		}
		seen[w] = true
		tail = append(tail, w)
	}
	for start := cut - chunkOverlap; start < len(s) && len(tail) < maxChunks; {
		for start > 0 && !utf8.RuneStart(s[start]) {
			start--
		}
		end := start + ExcerptMax
		if end >= len(s) {
			emit(strings.TrimSpace(s[start:]))
			break
		}
		e := boundary(s, start, end)
		emit(strings.TrimSpace(s[start:e]))
		next := e - chunkOverlap
		if next <= start {
			next = e
		}
		start = next
	}
	return head, tail
}

// boundary returns a cut point at or before end that falls on a word break and
// never inside a rune, so tokens are not sliced in half.
func boundary(s string, start, end int) int {
	if end >= len(s) {
		return len(s)
	}
	cut := end
	if i := strings.LastIndexAny(s[start:end], " \n\t"); i > ExcerptMax-chunkSnap {
		cut = start + i
	}
	for cut > start && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return cut
}

// BulkMode wraps a batch ingest with write-tuning pragmas. `full` distinguishes
// a from-scratch rebuild from a cheap incremental refresh:
//   - full: disable FTS automerge during insert, then run a one-shot `optimize`
//     (rewrites the whole FTS index — O(index size), only acceptable once).
//   - incremental: leave automerge on so new rows merge cheaply, and NEVER
//     optimize — that was rewriting the entire ~200MB index on every run.
func (ix *Index) BulkMode(on, full bool) {
	if on {
		_, _ = ix.db.Exec(`PRAGMA synchronous=OFF`)
		_, _ = ix.db.Exec(`PRAGMA cache_size=-262144`)
		if full {
			_, _ = ix.db.Exec(`INSERT INTO messages_fts(messages_fts, rank) VALUES('automerge', 0)`)
			_, _ = ix.db.Exec(`INSERT INTO sessions_fts(sessions_fts, rank) VALUES('automerge', 0)`)
		}
		return
	}

	// automerge is stored in the FTS table, not the connection. A full run that
	// turned it off and never turned it back on left every later run with no
	// background merging, so delete markers and their rows were never removed.
	// Restore it on every exit path, including an interrupted run.
	_, _ = ix.db.Exec(`INSERT INTO messages_fts(messages_fts, rank) VALUES('automerge', ?)`, ftsAutomerge)
	_, _ = ix.db.Exec(`INSERT INTO sessions_fts(sessions_fts, rank) VALUES('automerge', ?)`, ftsAutomerge)
	_, _ = ix.db.Exec(`PRAGMA synchronous=NORMAL`)
	_, _ = ix.db.Exec(`PRAGMA cache_size=-65536`)
	_, _ = ix.db.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
}

// ftsAutomerge is the FTS5 default: merge once a level holds 4 segments.
const ftsAutomerge = 4

// metaStaleRows counts FTS rows deleted since the last Compact.
const metaStaleRows = "fts_stale_rows"

// metaSeenMaxRowid is the highest messages_fts rowid at the end of the last
// run of this build. metaChurnBase is ftsChurn at the last Compact.
const (
	metaSeenMaxRowid = "fts_seen_max_rowid"
	metaChurnBase    = "fts_churn_base"
)

// ftsMaxRowid returns the highest messages_fts rowid. FTS5 gives each new row
// a rowid above the current highest, so any insert, by any writer, raises it.
// It is a seek on the docsize primary key: about 10 µs.
func (ix *Index) ftsMaxRowid() (int64, error) {
	var n int64
	err := ix.db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM messages_fts_docsize`).Scan(&n)
	return n, err
}

// ftsChurn returns how many rowids were used and then deleted. Rowids start
// at 1 and each new row goes above the highest, so every rowid up to the
// highest was used once: the ones that are not live were deleted. (Deleting
// the highest rows lets their rowids be used again; those deletes are missed.)
// It counts all live rows: about 60 ms on 1.2 million rows, so it runs only
// when needed.
func (ix *Index) ftsChurn() (int64, error) {
	var n int64
	err := ix.db.QueryRow(`SELECT COALESCE(MAX(id), 0) - COUNT(*) FROM messages_fts_docsize`).Scan(&n)
	return n, err
}

// ReconcileForeignWrites adds deletes made by other writers to the stale-row
// debt, and reports whether there were any.
//
// Only this build counts its deletes. An older recall, or another tool, that
// writes the same index deletes rows that the counter never sees: a real
// index grew from 1.5 GB to 3.2 GB in three weeks under an older binary, with
// 10.8 million uncounted deletes, and nothing compacted it. Call this before
// the run's own writes. If the highest rowid moved since this build's last
// run, another writer was here; then the deletes since the last Compact give
// the true debt.
func (ix *Index) ReconcileForeignWrites() (bool, error) {
	cur, err := ix.ftsMaxRowid()
	if err != nil {
		return false, err
	}
	if seen := ix.GetMeta(metaSeenMaxRowid); seen != "" && seen == strconv.FormatInt(cur, 10) {
		return false, nil
	}
	churn, err := ix.ftsChurn()
	if err != nil {
		return false, err
	}
	base, _ := strconv.ParseInt(ix.GetMeta(metaChurnBase), 10, 64)
	debt := churn - base
	if counted, err := strconv.ParseInt(ix.GetMeta(metaStaleRows), 10, 64); err == nil && counted >= debt {
		return true, nil
	}
	return true, ix.SetMeta(metaStaleRows, strconv.FormatInt(debt, 10))
}

// RecordSeen stores the highest rowid at the end of a run, so the next run
// can tell whether another writer was here.
func (ix *Index) RecordSeen() error {
	cur, err := ix.ftsMaxRowid()
	if err != nil {
		return err
	}
	return ix.SetMeta(metaSeenMaxRowid, strconv.FormatInt(cur, 10))
}

// Compact when stale rows exceed 1/compactStaleDivisor of live rows. Below
// that, a merge costs more than the space it recovers.
const compactStaleDivisor = 10

// NeedsCompaction reports whether the FTS index holds enough stale data to
// merge it now, or enough free pages to give back to the disk, and why.
//
// The stale data comes from deletes. A full rebuild deletes every row and
// inserts it again, so it doubles the index until a merge runs. That merge was
// one 'optimize' at the end of the run, with its error ignored. A run that was
// interrupted, or that lost the write lock to a concurrent run, skipped it and
// nothing ran it later: a real index was 3.2 GB of FTS data where 0.36 GB was
// live. The counter keeps the debt until a Compact finishes the merge, so a
// merge that one run started, the next one continues.
func (ix *Index) NeedsCompaction() (bool, string) {
	if need, why := ix.needsMerge(); need {
		return true, why
	}
	if pages, free, err := ix.pageCounts(); err == nil && reclaimDue(pages, free) {
		return true, fmt.Sprintf("%s of %s free", humanPages(free), humanPages(pages))
	}
	return false, ""
}

func (ix *Index) needsMerge() (bool, string) {
	v := ix.GetMeta(metaStaleRows)
	if v == "" {
		return true, "first run since upgrade"
	}
	stale, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return true, "stale-row counter unreadable"
	}
	var live int64
	if err := ix.db.QueryRow(`SELECT COUNT(*) FROM messages_fts_docsize`).Scan(&live); err != nil {
		return false, ""
	}
	if stale > 0 && stale*compactStaleDivisor >= live {
		return true, fmt.Sprintf("%d stale rows, %d live", stale, live)
	}
	return false, ""
}

// Compaction runs in steps, each its own short write transaction, so a run
// that stops between two steps loses nothing and the next run goes on.
const (
	// ftsMergePages is the work of one FTS5 'merge' step, in leaf pages
	// written: about 4 MB, well under a second.
	ftsMergePages = 1000
	// reclaimStepReads bounds the page reads of one incremental_vacuum step.
	// See reclaimStep.
	reclaimStepReads = 100_000
	// vacuumFreePages is where a full VACUUM becomes cheaper than
	// incremental_vacuum: 256 MiB of 4 KiB pages. See reclaim.
	vacuumFreePages = 1 << 16
)

// CompactOpts bounds a Compact.
type CompactOpts struct {
	// Deadline stops the work between two steps; zero means no limit. The
	// next Compact continues from there.
	Deadline time.Time
	// Vacuum allows a full VACUUM: one transaction that copies every live page.
	// It is linear in the live data but holds the write lock throughout, so
	// only a run someone waits for may use it.
	Vacuum bool
}

// CompactResult says what a Compact did and what it left.
type CompactResult struct {
	Done bool   // nothing left to do
	Note string // what is left, and how to finish it, when Done is false
}

// Compact merges each FTS index into one segment, which drops deleted rows and
// their delete markers, and then returns the freed pages to the disk.
//
// Every step is its own transaction: searches continue under WAL, and the
// work stops at opts.Deadline or when ctx ends. An unfinished merge leaves the
// stale-row counter as it was, so the next run's NeedsCompaction continues it.
//
// This used to be one 'optimize' and one incremental_vacuum with no bound. On
// a 22.5 GiB index with 21 GiB free, the incremental_vacuum alone held the
// writer lock for more than 15 hours, freeing about 8 pages a second; see
// reclaim.
func (ix *Index) Compact(ctx context.Context, opts CompactOpts) (CompactResult, error) {
	merged := true
	for _, t := range []string{"messages_fts", "sessions_fts"} {
		done, err := ix.mergeFTS(ctx, t, opts.Deadline)
		if err != nil {
			return CompactResult{}, fmt.Errorf("merge %s: %w", t, err)
		}
		if !done {
			merged = false
			break
		}
	}
	if !merged {
		return CompactResult{Note: "merge stopped at the time limit; the next run continues it"}, nil
	}
	if err := ix.SetMeta(metaStaleRows, "0"); err != nil {
		return CompactResult{}, err
	}
	// A merge removes deleted rows but does not renumber the live ones.
	// Record the delete count now, so a later debt counts only new deletes.
	churn, err := ix.ftsChurn()
	if err != nil {
		return CompactResult{}, err
	}
	if err := ix.SetMeta(metaChurnBase, strconv.FormatInt(churn, 10)); err != nil {
		return CompactResult{}, err
	}
	res, err := ix.reclaim(ctx, opts)
	if err != nil {
		return CompactResult{}, fmt.Errorf("reclaim free pages: %w", err)
	}
	if res.Done {
		_, err = ix.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	return res, err
}

// mergeFTS merges every segment of one FTS5 table into one, a step at a time.
// 'merge' with a negative page count works like 'optimize' but in steps that
// each commit: segments at all levels are merged, and a merge that a step
// leaves unfinished the next step continues. A step that changes fewer than
// two rows found nothing to merge (FTS5 documents this test).
func (ix *Index) mergeFTS(ctx context.Context, table string, deadline time.Time) (bool, error) {
	q := `INSERT INTO ` + table + `(` + table + `, rank) VALUES('merge', ?)`
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			return false, nil
		}
		before, err := ix.totalChanges()
		if err != nil {
			return false, err
		}
		if _, err := ix.db.ExecContext(ctx, q, -ftsMergePages); err != nil {
			return false, err
		}
		after, err := ix.totalChanges()
		if err != nil {
			return false, err
		}
		if after-before < 2 {
			return true, nil
		}
	}
}

func (ix *Index) totalChanges() (int64, error) {
	var n int64
	err := ix.db.QueryRow(`SELECT total_changes()`).Scan(&n)
	return n, err
}

func (ix *Index) pageCounts() (pages, free int64, err error) {
	if err = ix.db.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		return
	}
	err = ix.db.QueryRow(`PRAGMA freelist_count`).Scan(&free)
	return
}

// reclaimDue reports whether enough of the file is free to give it back.
// SQLite reuses free pages for later writes, so a small free list stays.
func reclaimDue(pages, free int64) bool { return free > 0 && free*4 >= pages }

// reclaimStep sizes one incremental_vacuum step. Each page it moves off the
// end of the file is looked up in the free list, and that lookup walks the
// free-list trunk pages, one per 1,016 free pages, in order. A step therefore
// costs about pages × free/1016 page reads: quadratic in the free list. With
// 5.5 million free pages that is 5,400 reads per page, and the step must be
// small to end on time.
func reclaimStep(free int64) int64 {
	trunks := free/1016 + 1
	n := reclaimStepReads / trunks
	return max(16, min(n, 4096))
}

// reclaim gives free pages back to the file system.
//
// incremental_vacuum costs grow with the square of the free list (see
// reclaimStep), while VACUUM copies the live pages once. Past vacuumFreePages
// a run that may VACUUM does that. A background run instead goes on in small
// steps until its deadline and says how to finish in one go.
func (ix *Index) reclaim(ctx context.Context, opts CompactOpts) (CompactResult, error) {
	var mode int64
	if err := ix.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		return CompactResult{}, err
	}
	pages, free, err := ix.pageCounts()
	if err != nil {
		return CompactResult{}, err
	}
	if !reclaimDue(pages, free) {
		return CompactResult{Done: true}, nil
	}
	// An index created before auto_vacuum was set changes mode only through a
	// VACUUM; later compactions are incremental.
	if mode != 2 || free > vacuumFreePages {
		if opts.Vacuum {
			return CompactResult{Done: true}, ix.vacuum(ctx)
		}
		if mode != 2 {
			return CompactResult{Note: fmt.Sprintf("%s of %s is free; run `recall index --compact` to give it back (one VACUUM of the live data)",
				humanPages(free), humanPages(pages))}, nil
		}
	}
	for free > 0 {
		if err := ctx.Err(); err != nil {
			return CompactResult{}, err
		}
		if !opts.Deadline.IsZero() && time.Now().After(opts.Deadline) {
			return CompactResult{Note: fmt.Sprintf("%s of %s still free; the next run goes on, or `recall index --compact` finishes it in one VACUUM",
				humanPages(free), humanPages(pages))}, nil
		}
		if _, err := ix.db.ExecContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, reclaimStep(free))); err != nil {
			return CompactResult{}, err
		}
		if pages, free, err = ix.pageCounts(); err != nil {
			return CompactResult{}, err
		}
	}
	return CompactResult{Done: true}, nil
}

// vacuum rebuilds the file from its live pages in auto_vacuum=INCREMENTAL
// mode. VACUUM builds a complete copy, so put it in a file, not in memory.
func (ix *Index) vacuum(ctx context.Context) error {
	for _, q := range []string{
		`PRAGMA auto_vacuum=INCREMENTAL`,
		`PRAGMA temp_store=FILE`,
		`VACUUM`,
		`PRAGMA temp_store=MEMORY`,
	} {
		if _, err := ix.db.ExecContext(ctx, q); err != nil {
			_, _ = ix.db.Exec(`PRAGMA temp_store=MEMORY`)
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	return nil
}

// humanPages renders a page count as bytes, for 4 KiB pages.
func humanPages(n int64) string {
	b := float64(n) * 4096
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GiB", b/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.0f MiB", b/(1<<20))
	default:
		return fmt.Sprintf("%.0f KiB", b/(1<<10))
	}
}

func (ix *Index) SetMeta(k, v string) error {
	_, err := ix.db.Exec(`INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

// MetaPrefix is every meta key that starts with prefix, the prefix cut off.
func (ix *Index) MetaPrefix(prefix string) (map[string]string, error) {
	rows, err := ix.db.Query(`SELECT k, v FROM meta WHERE k >= ? AND k < ?`, prefix, prefix+"\uffff")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[strings.TrimPrefix(k, prefix)] = v
	}
	return out, rows.Err()
}

// DeleteMeta removes meta keys.
func (ix *Index) DeleteMeta(keys ...string) error {
	for _, k := range keys {
		if _, err := ix.db.Exec(`DELETE FROM meta WHERE k = ?`, k); err != nil {
			return err
		}
	}
	return nil
}

func (ix *Index) GetMeta(k string) string {
	var v string
	if err := ix.db.QueryRow(`SELECT v FROM meta WHERE k = ?`, k).Scan(&v); err != nil {
		return ""
	}
	return v
}

func (ix *Index) Counts() (map[string]int, error) {
	rows, err := ix.db.Query(`SELECT source, COUNT(*) FROM sessions GROUP BY source`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var src string
		var n int
		if err := rows.Scan(&src, &n); err != nil {
			return nil, err
		}
		out[src] = n
	}
	return out, rows.Err()
}

type Hit struct {
	SessionID string  `json:"session_id"`
	Source    string  `json:"source"`
	SourceID  string  `json:"source_id"`
	Project   string  `json:"project"`
	Title     string  `json:"title"`
	StartedAt int64   `json:"started_at_ms"`
	MsgIdx    int     `json:"msg_idx"`
	Role      string  `json:"role"`
	Snippet   string  `json:"snippet"`
	Rank      float64 `json:"rank"`
	// At is when the matched message was written (the session's start for a
	// title hit, or a source that records no message times).
	At int64 `json:"at_ms,omitempty"`

	row int64 // in messages_fts
	// The row the snippet was cut from, for hideHit: a message's opening or
	// a title, or a later window of a message, and its day.
	head, tail, day string
}

// hideHit masks what a hit shows. Only hits that are returned pay for it.
func hideHit(h *Hit) {
	if inner, ok := strings.CutPrefix(h.Snippet, "["); ok && h.MsgIdx < 0 { // a title's
		h.Snippet = "[" + mask.Snippet(strings.TrimSuffix(inner, "]"), h.head, Masked, false) + "]"
	} else {
		cut := h.head == "" && !strings.HasSuffix(h.day, dayMasked)
		h.Snippet = mask.Snippet(h.Snippet, h.head+h.tail, Masked, cut)
	}
	h.Title = hide(h.Title)
	h.head, h.tail, h.day = "", "", ""
}

func (h Hit) StartedTime() time.Time { return time.UnixMilli(h.StartedAt) }

// When is the hit's time for paging and "newest": the message's own, else
// its session's start.
func (h Hit) When() int64 {
	if h.At != 0 {
		return h.At
	}
	return h.StartedAt
}

func (ix *Index) Search(query string, opts SearchOpts) ([]Hit, error) {
	return ix.SearchContext(context.Background(), query, opts)
}

// SearchContext is Search until ctx ends: SQLite then stops reading.
func (ix *Index) SearchContext(ctx context.Context, query string, opts SearchOpts) ([]Hit, error) {
	if opts.Before > 0 && opts.After >= opts.Before {
		return nil, nil // nothing is said in such a window
	}
	if strings.TrimSpace(query) == "" {
		return ix.recent(opts)
	}
	terms := ftsTerms(query)
	// AND first: cheap and precise. Only when nothing matches all terms does
	// the any-of-these OR pass run (keyword dumps, partial recall), and then
	// only over the words that carry meaning (see orTerms).
	if opts.Within <= 0 {
		opts.Within = 10 * time.Second
	}
	now := time.Now()
	till := limits{rank: now.Add(opts.Within * 7 / 8), fill: now.Add(opts.Within)}
	hits, err := ix.searchMatch(ctx, strings.Join(terms, " "), opts, till)
	if err == nil && len(hits) == 0 && len(terms) > 1 {
		if any := orTerms(terms); len(any) > 0 {
			// A sentence's words are in a million messages between them.
			if soon := time.Now().Add(opts.Within / 4); soon.Before(till.rank) {
				till.rank = soon
			}
			hits, err = ix.searchMatch(ctx, strings.Join(any, " OR "), opts, till)
		}
	}
	for i := range hits {
		hideHit(&hits[i])
	}
	return hits, err
}

// limits are when a search stops ranking matches and when it stops filling the
// page, so that one from a cold disk, where a word in 280,000 messages takes
// 10 s, answers with the matches indexed last and says so (SearchOpts.Unranked).
type limits struct{ rank, fill time.Time }

// minRanked are ranked together though the time to rank is over.
var minRanked = 1_000 // a test lowers it

// orStopwords never decide what a message is about, and they match most of
// the index: ORing them in ranks nearly every row.
var orStopwords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`the and for with that this from have has had was were are not but
		you your our all any can will would should could what when where which who whom why how into
		onto about than then them they their there here been being its also just only some such more
		most other out over under very does did doing done get got let lets one two now new please
		able after before again each few off once same she her him his own too yes via per`) {
		orStopwords[w] = true
	}
}

// orTerms keeps the terms worth ORing: each needs one word of three or more
// characters that is not a stopword. "to", "AM", "PT" and "7:00" go.
func orTerms(terms []string) []string {
	var out []string
	for _, t := range terms {
		keep := false
		for _, w := range strings.FieldsFunc(strings.ToLower(t), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsNumber(r)
		}) {
			if utf8.RuneCountInString(w) >= 3 && !orStopwords[w] {
				keep = true
				break
			}
		}
		if keep {
			out = append(out, t)
		}
	}
	return out
}

// rowSessionSQL names a matched row's session from msg_ranges, without reading
// the row. A row no range covers (indexed before v5) is read for it.
const rowSessionSQL = `COALESCE((SELECT CASE WHEN r.hi >= f.rowid THEN r.session_pk END
	FROM msg_ranges r WHERE r.lo <= f.rowid ORDER BY r.lo DESC LIMIT 1), f.session_pk)`

// searchMatch ranks matches by row id, and reads only the rows it shows.
//
// A match on a common word has 100,000 rows. Reading each, to filter it or to
// order it by more than bm25, is a random disk read a row: one search inside a
// session took 40 s on a cold cache. So a match's session comes from
// msg_ranges, and a row is read once its place on the page is known.
func (ix *Index) searchMatch(ctx context.Context, ftsQuery string, opts SearchOpts, till limits) ([]Hit, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 30
	}
	var of []string // which sessions, as conditions on s
	var ofArgs []any
	if opts.SessionID != "" {
		of, ofArgs = append(of, "s.id = ?"), append(ofArgs, opts.SessionID)
	}
	if opts.Source != "" {
		of, ofArgs = append(of, sourceClause("s.source")), append(ofArgs, opts.Source, opts.Source)
	}
	if opts.Project != "" {
		of, ofArgs = append(of, "(s.project = ? OR s.project LIKE ? || '/%')"), append(ofArgs, opts.Project, opts.Project)
	}
	if clause, tagArgs := tagFilterClause("s.id", opts.Tags); clause != "" {
		of, ofArgs = append(of, clause), append(ofArgs, tagArgs...)
	}
	// Leave out the caller before ranking stops: dropping its rows after it
	// underfilled the page, and emptied it when the caller held them all.
	if opts.ExcludeSession != "" {
		of, ofArgs = append(of, "s.id != ?"), append(ofArgs, opts.ExcludeSession)
	}
	// One view of the index: a session written again between two of the reads
	// has other rows, and was missed.
	tx, err := ix.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var titles []Hit
	if opts.SessionID == "" { // inside one session its title points at no message
		if titles, err = titleHits(ctx, tx, ftsQuery, opts, of, ofArgs, limit); err != nil {
			return nil, err
		}
	}
	// The days of a time window are in the match. Its first and last hold rows
	// outside it, and only a row knows its time: one is read when its session
	// is not in the window whole.
	inside, insideArgs := slices.Clone(of), slices.Clone(ofArgs)
	at := strings.Replace(msgTimeSQL, "f.at", "(SELECT at FROM messages_fts WHERE rowid = j.value)", 1)
	if opts.After > 0 {
		inside, insideArgs = append(inside, "(s.started_at >= ? OR "+at+" >= ?)"), append(insideArgs, opts.After, opts.After)
	}
	if opts.Before > 0 {
		inside, insideArgs = append(inside, "(s.ended_at BETWEEN 1 AND ? OR "+at+" < ?)"), append(insideArgs, opts.Before-1, opts.Before)
	}

	// One hit per session is right when ranking sessions against each other.
	// Inside a single session it is wrong: the caller has already chosen the
	// session and is asking *where* in it, so there it is one per message.
	var page []Hit
	seen := map[string]bool{}
	show := func(h Hit) {
		key := h.SessionID
		if opts.SessionID != "" {
			key = strconv.Itoa(h.MsgIdx)
		}
		if len(page) < limit && !seen[key] {
			seen[key], page = true, append(page, h)
		}
	}
	// place shows matches, best first, and the titles that come before them.
	place := func(matches []Hit) error {
		read := map[int64]Hit{}
		for i, m := range matches {
			for ; len(titles) > 0 && titles[0].place() < m.place(); titles = titles[1:] {
				show(titles[0])
			}
			if len(page) == limit {
				break
			}
			if opts.SessionID == "" && seen[m.SessionID] {
				continue
			}
			if _, ok := read[m.row]; !ok {
				// With it, the next ones that may show, as many as the page needs.
				batch, sessions := map[int64]Hit{}, map[string]bool{}
				for _, x := range matches[i:] {
					if opts.SessionID != "" || !seen[x.SessionID] && !sessions[x.SessionID] {
						batch[x.row], sessions[x.SessionID] = x, true
					}
					if len(batch) == limit-len(page) {
						break
					}
				}
				if err := readHits(ctx, tx, ftsQuery, opts, batch); err != nil {
					return err
				}
				maps.Copy(read, batch)
			}
			if h := read[m.row]; h.SessionID != "" {
				show(h)
			}
		}
		return nil
	}
	late := func() bool { return len(page) > 0 && time.Now().After(till.fill) }
	some, n := false, 0 // whether some match was not ranked beside the rest, and how many were
	// Every match, newest first, with its rank: no row is read for it. In some
	// sessions only, those of the others are left out before they are ranked,
	// which reads each one's length. That names a session for each, so with no
	// more than the caller left out it is for named below.
	from, only := "messages_fts f", []string{"messages_fts MATCH ?"}
	args := []any{withDays(ftsQuery, opts)}
	if opts.SessionID != "" || opts.Source != "" || opts.Project != "" || len(opts.Tags) > 0 {
		from += " CROSS JOIN sessions s ON s.id = " + ix.rowSession
		only, args = append(only, of...), append(args, ofArgs...)
	}
	matches, err := tx.QueryContext(ctx, `
SELECT f.rowid, bm25(messages_fts, 0.0, 0.0, 0.0, 0.0, 1.0, `+tailWeightSQL+`, 0.0)
  FROM `+from+` WHERE `+strings.Join(only, " AND ")+` ORDER BY f.rowid DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer matches.Close()
	// Past the time, a round is over at its first match, and each after it twice
	// as long: with none on the page, naming one match a round never ends.
	least := 1
	for all := false; !all && len(page) < limit && !late(); least = max(2*least, minRanked) {
		var ranked []candidate
		if ranked, all, err = candidates(matches, till, least); err != nil {
			return nil, err
		}
		n += len(ranked)
		// Naming the session of each match takes longer than ranking them all,
		// so the best are named first, and twice as many each time.
		var held []Hit
		for named := 500; len(page) < limit && len(ranked)+len(held) > 0 && !late(); named *= 2 {
			hits, done, err := ix.named(ctx, tx, ranked[:min(named, len(ranked))], inside, insideArgs, till.fill)
			if err != nil {
				return nil, err
			}
			ranked = ranked[done:]
			held = append(held, hits...)
			slices.SortStableFunc(held, func(a, b Hit) int { return cmp.Compare(a.place(), b.place()) }) // equals: the newest row first
			sure := len(held)
			if len(ranked) > 0 && time.Now().Before(till.fill) { // one not named yet may come before the rest
				next := Hit{Rank: ranked[0].rank, StartedAt: time.Now().UnixMilli()}.place()
				sure, _ = slices.BinarySearchFunc(held, next, func(h Hit, next float64) int { return cmp.Compare(h.place(), next) })
			}
			if err := place(held[:sure]); err != nil {
				return nil, err
			}
			held = held[sure:]
		}
		some = some || !all
	}
	if opts.Unranked != nil && (some || late()) {
		opts.Unranked(n)
	}
	for _, h := range titles {
		show(h)
	}
	return page, nil
}

// place orders hits, best first: by rank, and of near equals the newest session.
func (h Hit) place() float64 { return h.Rank - float64(h.StartedAt)/1.0e13 }

type candidate struct {
	row  int64 // in messages_fts
	rank float64
}

// candidates reads the next matches, best first: all that are left, or those it
// got to when the time was over, at least least.
func candidates(rows *sql.Rows, till limits, least int) (out []candidate, all bool, err error) {
	for {
		if all = !rows.Next(); all {
			break
		}
		var c candidate
		if err := rows.Scan(&c.row, &c.rank); err != nil {
			return nil, false, err
		}
		out = append(out, c)
		if now := time.Now(); now.After(till.rank) && len(out) >= least && (len(out) >= minRanked || now.After(till.fill)) {
			break
		}
	}
	slices.SortFunc(out, func(a, b candidate) int { return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(b.row, a.row)) })
	return out, all, rows.Err()
}

// byID turns rowSession's SQL into that of a row id, whose row is read only
// when no range covers it.
var byID = strings.NewReplacer("f.rowid", "j.value", "f.session_pk", "(SELECT f.session_pk FROM messages_fts f WHERE f.rowid = j.value)")

// named are the matches that pass of, with their session, in order. done is
// how many it looked at: fewer than all when till comes first.
func (ix *Index) named(ctx context.Context, tx *sql.Tx, matches []candidate, of []string, args []any, till time.Time) (hits []Hit, done int, err error) {
	ids := make([]int64, len(matches))
	for i, m := range matches {
		ids[i] = m.row
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, 0, err
	}
	rows, err := tx.QueryContext(ctx, `
SELECT j.key, s.id, COALESCE(s.started_at,0)
  FROM json_each(?) j CROSS JOIN sessions s ON s.id = `+byID.Replace(ix.rowSession)+`
 WHERE `+strings.Join(append([]string{"1"}, of...), " AND ")+` ORDER BY j.key`, slices.Concat([]any{string(raw)}, args)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var h Hit
		if err := rows.Scan(&i, &h.SessionID, &h.StartedAt); err != nil {
			return nil, 0, err
		}
		h.row, h.Rank = matches[i].row, matches[i].rank
		hits = append(hits, h)
		if len(hits) >= 100 && time.Now().After(till) {
			return hits, i + 1, nil
		}
	}
	return hits, len(matches), rows.Err()
}

// readHits reads the rows of batch, by row id. One outside the time window,
// or gone since, is left without a session.
func readHits(ctx context.Context, tx *sql.Tx, ftsQuery string, opts SearchOpts, batch map[int64]Hit) error {
	ids, err := json.Marshal(slices.Collect(maps.Keys(batch)))
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `
SELECT f.rowid, s.id, s.source, s.source_id, COALESCE(s.project,''), COALESCE(s.title,''),
       f.idx, f.role, snippet(messages_fts, -1, '«', '»', '…', 12), `+msgTimeSQL+`, f.text, f.tail, f.day
  FROM json_each(?) j CROSS JOIN messages_fts f ON f.rowid = j.value CROSS JOIN sessions s ON s.id = f.session_pk
 WHERE messages_fts MATCH ?`, string(ids), ftsQuery)
	if err != nil {
		return err
	}
	defer rows.Close()
	read := map[int64]bool{}
	for rows.Next() {
		var row int64
		var h Hit
		if err := rows.Scan(&row, &h.SessionID, &h.Source, &h.SourceID, &h.Project, &h.Title,
			&h.MsgIdx, &h.Role, &h.Snippet, &h.At, &h.head, &h.tail, &h.day); err != nil {
			return err
		}
		// Time bounds apply to when a message was said, not when its session
		// began: a pane lives for days, and --since 2d used to hide most of today.
		if opts.After > 0 && h.At < opts.After || opts.Before > 0 && h.At >= opts.Before {
			continue
		}
		h.row, h.Rank, h.StartedAt = row, batch[row].Rank, batch[row].StartedAt
		batch[row], read[row] = h, true
	}
	for row := range batch {
		if !read[row] {
			batch[row] = Hit{}
		}
	}
	return rows.Err()
}

// Warm reads the lengths of all messages, which ranking needs of every match.
// They are 67 MB in as many small reads as the index grew by: from a cold disk
// 9 of the 11 s of a search for a common word. A server that calls this every
// few minutes keeps them in the page cache.
func (ix *Index) Warm(ctx context.Context) error {
	var n sql.NullInt64
	return ix.db.QueryRowContext(ctx, "SELECT SUM(LENGTH(sz)) FROM messages_fts_docsize").Scan(&n)
}

// titleHits are the sessions whose title or project matches, best first. One
// counts when it was active inside the time window.
func titleHits(ctx context.Context, tx *sql.Tx, ftsQuery string, opts SearchOpts, of []string, args []any, limit int) (hits []Hit, err error) {
	args = append([]any{ftsQuery}, args...)
	of = append([]string{"sessions_fts MATCH ?"}, of...)
	if opts.After > 0 {
		of, args = append(of, "MAX(COALESCE(s.ended_at,0), COALESCE(s.started_at,0)) >= ?"), append(args, opts.After)
	}
	if opts.Before > 0 {
		of, args = append(of, "s.started_at < ?"), append(args, opts.Before)
	}
	rows, err := tx.QueryContext(ctx, `
SELECT s.id, s.source, s.source_id, COALESCE(s.project,''), COALESCE(s.title,''), COALESCE(s.started_at,0),
       '['||snippet(sessions_fts, 1, '«', '»', '…', 12)||']', bm25(sessions_fts) * 1.4 AS rank,   -- title hits get a small boost
       sessions_fts.title
  FROM sessions_fts JOIN sessions s ON s.id = sessions_fts.session_pk
 WHERE `+strings.Join(of, " AND ")+`
 ORDER BY bm25(sessions_fts) * 1.4 - COALESCE(s.started_at,0) / 1.0e13 LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		h := Hit{MsgIdx: -1, Role: "title"}
		if err := rows.Scan(&h.SessionID, &h.Source, &h.SourceID, &h.Project, &h.Title, &h.StartedAt, &h.Snippet, &h.Rank, &h.head); err != nil {
			return nil, err
		}
		h.At = h.StartedAt
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// dayMasked ends the `day` of a row whose text was masked before it was
// cut into windows: no window of it starts inside a credential. FTS5 makes no
// token of it.
const dayMasked = "."

// dayToken is the `day` column's token for a time: its UTC day.
func dayToken(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return "d" + time.UnixMilli(ms).UTC().Format("20060102")
}

// maxFilterDays caps how many days a time window may name in the MATCH. A
// wider one names the days outside it, as prefixes.
const maxFilterDays = 62

// withDays narrows an FTS query to the days of a time window, so FTS5 skips
// the rest before a row is read or ranked. A row with no time has no day: a
// window that names what is outside keeps it, for its session's start to
// decide. The exact bounds still apply on `at`.
func withDays(ftsQuery string, opts SearchOpts) string {
	if opts.After <= 0 && opts.Before <= 0 {
		return ftsQuery
	}
	end := opts.Before
	if end <= 0 {
		end = time.Now().Add(24 * time.Hour).UnixMilli()
	}
	var days []string
	if opts.After > 0 {
		last := time.UnixMilli(end).UTC()
		for d := time.UnixMilli(opts.After).UTC().Truncate(24 * time.Hour); !d.After(last) && len(days) <= maxFilterDays; d = d.Add(24 * time.Hour) {
			days = append(days, `"`+dayToken(d.UnixMilli())+`"`)
		}
		// None when the window starts after tomorrow: the prefixes then leave
		// out every day up to it.
		if len(days) > 0 && len(days) <= maxFilterDays {
			return "(" + ftsQuery + ") AND day : (" + strings.Join(days, " OR ") + ")"
		}
	}
	days = nil
	if opts.After > 0 {
		days = append(days, daysBeyond(opts.After, '0', -1)...)
	}
	if opts.Before > 0 && opts.Before < year10000 {
		days = append(days, daysBeyond(opts.Before, '9', 1)...)
	}
	if len(days) == 0 {
		return ftsQuery
	}
	return "(" + ftsQuery + ") NOT day : (" + strings.Join(days, " OR ") + ")"
}

// year10000 is when dayToken gets a digit more, and d10000101 sorts before
// d20261222. No day is left out as after a later bound.
const year10000 = 253402300800000

// daysBeyond is prefixes that match every day before ms's (to '0', step -1)
// or after it (to '9', step 1): 20260315 is after 2027*, 202604* and 2026032*.
func daysBeyond(ms int64, to byte, step int) (prefixes []string) {
	day := dayToken(ms)
	for i := 1; i < len(day); i++ {
		for c := day[i]; c != to; {
			c = byte(int(c) + step)
			prefixes = append(prefixes, `"`+day[:i]+string(c)+`"*`)
		}
	}
	return prefixes
}

// msgTimeSQL is a matched row's own time, falling back to its session's start
// for a source that records none.
const msgTimeSQL = "COALESCE(NULLIF(f.at,0), s.started_at, 0)"

func (ix *Index) recent(opts SearchOpts) ([]Hit, error) {
	where := []string{"1=1"}
	var args []any
	if opts.SessionID != "" {
		where = append(where, "id = ?")
		args = append(args, opts.SessionID)
	}
	if opts.ExcludeSession != "" {
		where = append(where, "id != ?")
		args = append(args, opts.ExcludeSession)
	}
	if opts.Source != "" {
		where = append(where, sourceClause("source"))
		args = append(args, opts.Source, opts.Source)
	}
	if opts.Project != "" {
		where = append(where, "(project = ? OR project LIKE ? || '/%')")
		args = append(args, opts.Project, opts.Project)
	}
	if opts.After > 0 {
		// Active since, not started since: a pane runs for days.
		where = append(where, "MAX(COALESCE(ended_at,0), COALESCE(started_at,0)) >= ?")
		args = append(args, opts.After)
	}
	if opts.Before > 0 {
		where = append(where, "started_at < ?")
		args = append(args, opts.Before)
	}
	if clause, tagArgs := tagFilterClause("id", opts.Tags); clause != "" {
		where = append(where, clause)
		args = append(args, tagArgs...)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 30
	}
	args = append(args, limit)
	q := `SELECT id, source, source_id, COALESCE(project,''), COALESCE(title,''), COALESCE(started_at,0)
	      FROM sessions WHERE ` + strings.Join(where, " AND ") + `
	      ORDER BY started_at DESC LIMIT ?`
	rows, err := ix.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []Hit
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.SessionID, &h.Source, &h.SourceID, &h.Project, &h.Title, &h.StartedAt); err != nil {
			return nil, err
		}
		h.Title = hide(h.Title)
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// sourceClause selects a source and its family, the sources named
// <anything>-<source>: source:memory also selects work-memory, so
// `recall memory` covers every memory source. It takes the source twice.
func sourceClause(col string) string {
	return "(" + col + " = ? OR " + col + " LIKE '%-' || ?)"
}

// UnrankedNote says to a reader what SearchOpts.Unranked reports.
func UnrankedNote(ranked int) string {
	return fmt.Sprintf("the search stopped for time: it ranked %d matches, the last indexed first, and a better one may be missing. Add a rarer word, or a time window (--before)", ranked)
}

type SearchOpts struct {
	Source    string
	Project   string
	After     int64 // message time >= After (lower bound; --since is an alias)
	Before    int64 // message time <  Before (upper bound; for keyset paging)
	Limit     int
	Tags      []string // session must carry ALL of these tags (AND)
	SessionID string   // restrict to one session (search inside a transcript)
	// ExcludeSession drops one session from the hits: find leaves out the
	// calling Pi session. Applied while scanning rows, so a pooled search
	// still digs deeper to fill the page.
	ExcludeSession string
	// Within is how long the search may take before it returns what it has.
	// Zero is 10 s.
	Within time.Duration
	// Unranked is called when that time was over before every match was
	// ranked, with how many were: a better one may be missing.
	Unranked func(ranked int)
}

// tagFilterClause builds a WHERE fragment restricting idCol to sessions that
// carry every tag in tags (AND semantics). Returns "" when no tags are set.
// idCol is the qualified id column for the surrounding query ("s.id" or "id").
func tagFilterClause(idCol string, tags []string) (string, []any) {
	norm := make([]string, 0, len(tags))
	seen := map[string]bool{}
	for _, t := range tags {
		n := normalizeTag(t)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		norm = append(norm, n)
	}
	if len(norm) == 0 {
		return "", nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(norm)), ",")
	clause := idCol + ` IN (SELECT session_id FROM session_tags WHERE tag IN (` +
		placeholders + `) GROUP BY session_id HAVING COUNT(DISTINCT tag) = ?)`
	args := make([]any, 0, len(norm)+1)
	for _, n := range norm {
		args = append(args, n)
	}
	args = append(args, len(norm))
	return clause, args
}

// ftsTerms splits a query into FTS5-safe quoted units. User-quoted spans stay
// exact phrases; bare words become individual terms.
func ftsTerms(q string) []string {
	var out []string
	clean := func(s string) string {
		return strings.Map(func(r rune) rune {
			switch r {
			// The tokenizer splits on these, so "7:00" is indexed as 7, 00:
			// a space keeps the pieces a phrase instead of gluing them into
			// "700", a token that exists nowhere.
			case '"', '*', ':', '(', ')':
				return ' '
			}
			return r
		}, s)
	}
	for i, span := range strings.Split(q, `"`) {
		if i%2 == 1 { // inside user quotes
			if p := strings.TrimSpace(clean(span)); p != "" {
				out = append(out, `"`+p+`"`)
			}
			continue
		}
		for _, f := range strings.Fields(span) {
			if f = strings.TrimSpace(clean(f)); f != "" {
				out = append(out, `"`+f+`"`)
			}
		}
	}
	if len(out) == 0 {
		out = append(out, `""`)
	}
	return out
}

type StatRow struct {
	Source   string `json:"source"`
	Project  string `json:"project,omitempty"`
	Sessions int    `json:"sessions"`
	Messages int    `json:"messages"`

	Tokens    int64   `json:"tokens"`
	CacheRead int64   `json:"cache_read"`
	CostUSD   float64 `json:"cost_usd"`
	// Estimated is true when no session in the group reported real usage.
	Estimated bool `json:"estimated,omitempty"`
}

// ModelRow is usage rolled up by model rather than by project — the "what did
// I actually spend it on" view.
type ModelRow struct {
	Model     string  `json:"model"`
	Source    string  `json:"source"`
	Sessions  int     `json:"sessions"`
	Tokens    int64   `json:"tokens"`
	CacheRead int64   `json:"cache_read"`
	CostUSD   float64 `json:"cost_usd"`
	Estimated bool    `json:"estimated,omitempty"`
}

func (ix *Index) Stats(opts SearchOpts) ([]StatRow, error) {
	where := []string{"1=1"}
	var args []any
	if opts.Source != "" {
		where = append(where, sourceClause("source"))
		args = append(args, opts.Source, opts.Source)
	}
	if opts.Project != "" {
		where = append(where, "(project = ? OR project LIKE ? || '/%')")
		args = append(args, opts.Project, opts.Project)
	}
	if opts.After > 0 {
		where = append(where, "started_at >= ?")
		args = append(args, opts.After)
	}
	if opts.Before > 0 {
		where = append(where, "started_at < ?")
		args = append(args, opts.Before)
	}
	q := `SELECT source, COALESCE(project,''), COUNT(*), COALESCE(SUM(msg_count),0),
	             COALESCE(SUM(tokens_in + tokens_out + cache_read + cache_write),0),
	             COALESCE(SUM(cache_read),0),
	             COALESCE(SUM(cost_usd),0),
	             MIN(COALESCE(estimated,1))
	        FROM sessions WHERE ` + strings.Join(where, " AND ") + `
	    GROUP BY source, project ORDER BY 4 DESC, 3 DESC`
	rows, err := ix.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StatRow
	for rows.Next() {
		var r StatRow
		var est int
		if err := rows.Scan(&r.Source, &r.Project, &r.Sessions, &r.Messages,
			&r.Tokens, &r.CacheRead, &r.CostUSD, &est); err != nil {
			return nil, err
		}
		r.Estimated = est == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

// ModelStats rolls usage up by model. Sessions whose source never records a
// model still land here under "(unknown)" — dropping them hid real usage
// (every codex session, then) from a table that is supposed to account for all
// of it.
func (ix *Index) ModelStats(opts SearchOpts) ([]ModelRow, error) {
	where := []string{"1=1"}
	var args []any
	if opts.Source != "" {
		where = append(where, sourceClause("source"))
		args = append(args, opts.Source, opts.Source)
	}
	if opts.Project != "" {
		where = append(where, "(project = ? OR project LIKE ? || '/%')")
		args = append(args, opts.Project, opts.Project)
	}
	if opts.After > 0 {
		where = append(where, "started_at >= ?")
		args = append(args, opts.After)
	}
	if opts.Before > 0 {
		where = append(where, "started_at < ?")
		args = append(args, opts.Before)
	}
	q := `SELECT COALESCE(NULLIF(model,''),'(unknown)') AS m, source, COUNT(*),
	             COALESCE(SUM(tokens_in + tokens_out + cache_read + cache_write),0),
	             COALESCE(SUM(cache_read),0),
	             COALESCE(SUM(cost_usd),0),
	             MIN(COALESCE(estimated,1))
	        FROM sessions WHERE ` + strings.Join(where, " AND ") + `
	    GROUP BY m, source ORDER BY 6 DESC, 4 DESC`
	rows, err := ix.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ModelRow
	for rows.Next() {
		var r ModelRow
		var est int
		if err := rows.Scan(&r.Model, &r.Source, &r.Sessions,
			&r.Tokens, &r.CacheRead, &r.CostUSD, &est); err != nil {
			return nil, err
		}
		r.Estimated = est == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

func (ix *Index) Close() error {
	err := ix.db.Close()
	if ix.done != nil {
		ix.done()
	}
	return err
}

func (ix *Index) LookupSession(id string) (*Session, error) {
	var s Session
	row := ix.db.QueryRow(`SELECT source, source_id, COALESCE(project,''), COALESCE(title,''),
		COALESCE(started_at,0), COALESCE(ended_at,0), COALESCE(msg_count,0)
		FROM sessions WHERE id = ?`, id)
	err := row.Scan(&s.Source, &s.SourceID, &s.Project, &s.Title,
		&s.StartedAt, &s.EndedAt, &s.MsgCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ix.missingSessionError(id)
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// missingSessionError turns "sql: no rows in result set" into something a
// caller can act on. A raw driver error tells an agent nothing about whether it
// mistyped the id, the session was pruned, or the id came from another machine
// — so it retries blindly. Truncated ids are the common case in practice, and
// a unique prefix match can simply name the one that was meant.
func (ix *Index) missingSessionError(id string) error {
	// Try the whole id as a prefix first (plain truncation), then a shorter one.
	// A dropped character in the middle is just as common as a lost tail, and
	// both leave enough of the head to identify the session uniquely.
	for _, n := range []int{len(id), 24} {
		if n > len(id) {
			continue
		}
		matches := ix.idsWithPrefix(id[:n], 2)
		if len(matches) == 1 && matches[0] != id {
			return fmt.Errorf("session %s not found — did you mean %s? (ids differ after %q)",
				id, matches[0], id[:n])
		}
		if len(matches) > 1 {
			return fmt.Errorf("session %s not found — %s and at least one other id start with %q; pass the full id",
				id, matches[0], id[:n])
		}
	}
	return fmt.Errorf("session %s not found — it may have been deleted at the source, "+
		"or the id is from another machine. Find it with: recall find <query>", id)
}

// idsWithPrefix returns up to limit session ids starting with prefix.
func (ix *Index) idsWithPrefix(prefix string, limit int) []string {
	rows, err := ix.db.Query(`SELECT id FROM sessions WHERE id LIKE ? || '%' LIMIT ?`, prefix, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if rows.Scan(&m) == nil {
			out = append(out, m)
		}
	}
	return out
}

// ─── Tags ─────────────────────────────────────────────────────────────────
//
// Tags are durable state in session_tags, which ingest never rebuilds, so a
// tagged session keeps its tags across `recall index --full`. v0.13.0 removed
// the `tag` command; tags written before it still filter through --tag.

// normalizeTag canonicalises a tag: trimmed, lower-cased, inner whitespace
// collapsed to single dashes so `Deploy RCA` and `deploy-rca` are one tag.
func normalizeTag(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.Join(strings.Fields(s), "-")
}

// ForgetSession removes one session and its FTS rows. It is called only when an
// adapter has *proved* the session is gone (its source is available, but the
// session is not), so the index converges on the truth instead of accumulating
// hits that error when an agent opens them. Tags are deliberately left alone:
// they are durable user data keyed on the id, and the session may come back.
func (ix *Index) ForgetSession(id string) error {
	ctx := context.Background()
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	dropper, err := prepareFTSDropper(ctx, tx)
	if err != nil {
		return err
	}
	defer dropper.Close()
	if err := dropper.drop(id); err != nil {
		return err
	}
	if err := addStale(ctx, tx, dropper.deleted); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM sessions_fts WHERE session_pk = ?`,
		`DELETE FROM sessions WHERE id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ForgetSource removes every session of one source and its checkpoint, in one
// transaction: a reinstalled plugin then scans from the start instead of
// treating unchanged files as already indexed. Tags stay: they are user data.
func (ix *Index) ForgetSource(source string) (int, error) {
	ctx := context.Background()
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE source = ?`, source)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	dropper, err := prepareFTSDropper(ctx, tx)
	if err != nil {
		return 0, err
	}
	defer dropper.Close()
	for _, id := range ids {
		if err := dropper.drop(id); err != nil {
			return 0, err
		}
		for _, q := range []string{
			`DELETE FROM sessions_fts WHERE session_pk = ?`,
			`DELETE FROM sessions WHERE id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, id); err != nil {
				return 0, err
			}
		}
	}
	if err := addStale(ctx, tx, dropper.deleted); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE k = ?`, "ckpt:"+source); err != nil {
		return 0, err
	}
	return len(ids), tx.Commit()
}

// PruneMissing removes sessions of one source that a completed full scan never
// emitted — they exist in the index but no longer in the tool that wrote them.
// Callers must only pass the result of a *clean, full* scan of an *available*
// source; anything less and "not seen" means "not looked at", which would delete
// a working index. Tags are left in place: they are user data keyed on the id.
func (ix *Index) PruneMissing(source string, seen map[string]bool) (int, error) {
	if len(seen) == 0 {
		return 0, nil // a scan that emitted nothing proves nothing
	}
	rows, err := ix.db.Query(`SELECT source_id FROM sessions WHERE source = ?`, source)
	if err != nil {
		return 0, err
	}
	var gone []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			rows.Close()
			return 0, err
		}
		if !seen[sid] {
			gone = append(gone, sid)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, sid := range gone {
		if err := ix.ForgetSession(source + ":" + sid); err != nil {
			return 0, err
		}
	}
	return len(gone), nil
}

// SessionByTitle is the newest session of a source (or its family, see
// sourceClause) whose title is exactly title, or "".
func (ix *Index) SessionByTitle(source, title string) string {
	var id string
	_ = ix.db.QueryRow(`SELECT id FROM sessions WHERE `+sourceClause("source")+` AND title = ?
		ORDER BY started_at DESC LIMIT 1`, source, source, title).Scan(&id)
	return id
}

// DB is the index's database handle, for tests and read-only diagnostics.
func (ix *Index) DB() *sql.DB { return ix.db }

// Retain keeps only the sessions of the sources named, and returns how many
// sessions went. Deleting rows from FTS5 tokenizes each one again, which
// for most of an index costs as much as building it (12 minutes for 1.6M
// rows); so the rows kept are copied aside, the FTS tables dropped and made
// again, and the copies put back as they were. Then a vacuum returns the
// freed pages: it copies only the live data, which is now small.
func (ix *Index) Retain(ctx context.Context, keep []string) (int, error) {
	if len(keep) == 0 {
		return 0, errors.New("retain: no source to keep")
	}
	in := strings.TrimSuffix(strings.Repeat("?,", len(keep)), ",")
	args := make([]any, len(keep))
	for i, k := range keep {
		args[i] = k
	}
	var gone int
	if err := ix.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE source NOT IN (`+in+`)`, args...).Scan(&gone); err != nil {
		return 0, err
	}
	if gone == 0 {
		return 0, nil
	}
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	kept := `SELECT id FROM sessions WHERE source IN (` + in + `)`
	for _, q := range []string{
		`CREATE TEMP TABLE kept_msgs AS SELECT rowid AS rid, session_pk, idx, role, at, text, tail, day
			FROM messages_fts WHERE session_pk IN (` + kept + `)`,
		`CREATE TEMP TABLE kept_sess AS SELECT session_pk, title, project
			FROM sessions_fts WHERE session_pk IN (` + kept + `)`,
	} {
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return 0, err
		}
	}
	for _, q := range []string{`DROP TABLE messages_fts`, `DROP TABLE sessions_fts`, `DELETE FROM msg_ranges`} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return 0, err
		}
	}
	for _, q := range ftsStmts {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE source NOT IN (`+in+`)`, args...); err != nil {
		return 0, err
	}
	for _, q := range []string{
		`INSERT INTO messages_fts(session_pk, idx, role, at, text, tail, day)
			SELECT session_pk, idx, role, at, text, tail, day FROM kept_msgs ORDER BY session_pk, rid`,
		`INSERT INTO msg_ranges(session_pk, lo, hi) SELECT session_pk, MIN(rowid), MAX(rowid) FROM messages_fts GROUP BY session_pk`,
		`INSERT INTO sessions_fts(session_pk, title, project) SELECT session_pk, title, project FROM kept_sess`,
		`DROP TABLE kept_msgs`,
		`DROP TABLE kept_sess`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return 0, err
		}
	}
	// The FTS tables are new and dense: no stale rows, no churn.
	var max int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(rowid), 0) FROM messages_fts`).Scan(&max); err != nil {
		return 0, err
	}
	for k, v := range map[string]string{metaStaleRows: "0", metaChurnBase: "0", metaSeenMaxRowid: strconv.FormatInt(max, 10)} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE k LIKE 'ckpt:%' AND substr(k, 6) NOT IN (`+in+`)`, args...); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return gone, ix.vacuum(ctx)
}
