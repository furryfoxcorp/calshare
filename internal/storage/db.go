// Package storage owns the SQLite database: connection setup, schema
// migrations, and the repositories that read and write domain rows.
package storage

import (
	"database/sql"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite"
)

// DB wraps the SQL handle plus the repository methods defined across this
// package.
type DB struct {
	*sql.DB
}

// Open opens (creating if needed) the SQLite database at path and applies the
// pragmas the server depends on: WAL journaling, NORMAL sync, foreign keys,
// and a busy timeout. The caller owns Close.
func Open(path string) (*DB, error) {
	// Build the DSN as a URL so a path containing ?, #, or spaces is escaped
	// into the file URI instead of being parsed as query/fragment delimiters —
	// an unescaped "?" would silently truncate the path and open the wrong
	// database file.
	u := &url.URL{
		Scheme: "file",
		Path:   path,
		RawQuery: "_pragma=busy_timeout(5000)" +
			"&_pragma=journal_mode(WAL)" +
			"&_pragma=synchronous(NORMAL)" +
			"&_pragma=foreign_keys(ON)",
	}
	dsn := u.String()
	sqldb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// modernc.org/sqlite applies _pragma DSN options per connection, but a
	// pool can hand out fresh connections later, so cap the pool and verify
	// the critical pragmas on the connection we will keep warm.
	sqldb.SetMaxOpenConns(1)
	db := &DB{sqldb}
	var fk int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
		sqldb.Close()
		return nil, fmt.Errorf("check foreign_keys pragma: %w", err)
	}
	if fk != 1 {
		sqldb.Close()
		return nil, fmt.Errorf("foreign_keys pragma not enabled (got %d)", fk)
	}
	return db, nil
}

// now returns the current UTC time formatted as the project stores it.
func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

// tsLayout is a fixed-width, lexicographically-sortable RFC3339 timestamp with
// exactly nine fractional-second digits. Unlike time.RFC3339Nano (which drops
// trailing-zero fractions and so produces variable-width strings that sort
// incorrectly, e.g. "...00Z" > "...00.9Z"), fixed-width strings sort in
// chronological order, which is required for the timestamp columns that are
// range-compared directly in SQL (sessions.expires_at, oidc_flows.expires_at,
// imip_outbound_queue.next_attempt_at). time.Parse(time.RFC3339Nano, ...) still
// reads these values, so parseTime and existing variable-width rows keep
// working.
const tsLayout = "2006-01-02T15:04:05.000000000Z07:00"

// fmtTS renders t in the fixed-width, sortable layout used for range-compared
// timestamp columns.
func fmtTS(t time.Time) string {
	return t.UTC().Format(tsLayout)
}
