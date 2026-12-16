package storage

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"time"
)

// ErrNotFound is returned by repository lookups when no row matches.
var ErrNotFound = errors.New("not found")

// ErrEmailTaken is returned when an email address is already held by a
// different OIDC subject, so callers can render a clean message instead of
// surfacing a raw driver constraint error as a 500.
var ErrEmailTaken = errors.New("storage: email already in use by another account")

// User mirrors a row in the users table.
type User struct {
	ID            int64
	OIDCSub       string
	Email         string
	DisplayName   string
	IsAdmin       bool
	DisplayTZ     string
	CreatedAt     time.Time
	LastLoginAt   *time.Time
	DeactivatedAt *time.Time
	PurgeAfter    *time.Time
}

// parseTime parses a stored RFC3339 timestamp. It stays fail-closed (a
// malformed value yields the zero time rather than an error, since the callers
// scan into value types), but logs the corruption so it is observable instead
// of silently discarded. An empty string is treated as an absent value and not
// logged. Changing the signature to return an error would ripple through every
// scan helper in the package, so logging is the low-risk choice.
func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil && s != "" {
		log.Printf("storage: malformed timestamp %q in database: %v", s, err)
	}
	return t
}

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var u User
	var created string
	var last, deact, purge sql.NullString
	err := row.Scan(&u.ID, &u.OIDCSub, &u.Email, &u.DisplayName, &u.IsAdmin, &u.DisplayTZ, &created, &last, &deact, &purge)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.CreatedAt = parseTime(created)
	if last.Valid {
		t := parseTime(last.String)
		u.LastLoginAt = &t
	}
	if deact.Valid {
		t := parseTime(deact.String)
		u.DeactivatedAt = &t
	}
	if purge.Valid {
		t := parseTime(purge.String)
		u.PurgeAfter = &t
	}
	return &u, nil
}

const userCols = "id, oidc_sub, email, display_name, is_admin, display_tz, created_at, last_login_at, deactivated_at, purge_after"

// UpsertUserOnLogin inserts a new user keyed by OIDC sub, or updates the
// email, display name, and last_login_at of an existing one. It returns the
// resulting user.
func (db *DB) UpsertUserOnLogin(ctx context.Context, sub, email, name string) (*User, error) {
	now := nowUTC()
	_, err := db.ExecContext(ctx, `
		INSERT INTO users (oidc_sub, email, display_name, created_at, last_login_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(oidc_sub) DO UPDATE SET
			email = excluded.email,
			display_name = excluded.display_name,
			last_login_at = excluded.last_login_at`,
		sub, email, name, now, now)
	if err != nil {
		// The users_email_lower unique index rejects a login whose email is
		// already held by a different subject. Surface a typed error so callers
		// can render a clean message instead of a raw driver 500.
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			if other, e := db.UserByEmail(ctx, email); e == nil && other.OIDCSub != sub {
				return nil, ErrEmailTaken
			}
		}
		return nil, err
	}
	return db.UserBySub(ctx, sub)
}

// UserBySub looks up a user by OIDC subject.
func (db *DB) UserBySub(ctx context.Context, sub string) (*User, error) {
	row := db.QueryRowContext(ctx, "SELECT "+userCols+" FROM users WHERE oidc_sub = ?", sub)
	return scanUser(row)
}

// UserByID looks up a user by primary key.
func (db *DB) UserByID(ctx context.Context, id int64) (*User, error) {
	row := db.QueryRowContext(ctx, "SELECT "+userCols+" FROM users WHERE id = ?", id)
	return scanUser(row)
}

// UserByEmail looks up a user by email, case-insensitive.
func (db *DB) UserByEmail(ctx context.Context, email string) (*User, error) {
	row := db.QueryRowContext(ctx, "SELECT "+userCols+" FROM users WHERE LOWER(email) = LOWER(?)", email)
	return scanUser(row)
}

// SearchUsers finds users whose email or display name contains q
// (case-insensitive). An empty query returns all users.
func (db *DB) SearchUsers(ctx context.Context, q string) ([]User, error) {
	// Escape LIKE metacharacters so a query of "%" or "_" matches literally
	// instead of acting as a wildcard (which would enumerate the directory).
	like := "%" + escapeLike(strings.ToLower(q)) + "%"
	rows, err := db.QueryContext(ctx,
		"SELECT "+userCols+" FROM users WHERE LOWER(email) LIKE ? ESCAPE '\\' OR LOWER(display_name) LIKE ? ESCAPE '\\' ORDER BY display_name",
		like, like)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// escapeLike escapes the LIKE metacharacters (\, %, _) so user input matches
// literally under an ESCAPE '\' clause.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// AllUsers returns every user, for the admin page.
func (db *DB) AllUsers(ctx context.Context) ([]User, error) {
	return db.SearchUsers(ctx, "")
}

// SetAdmin sets or clears the admin flag on the user matched by email.
func (db *DB) SetAdmin(ctx context.Context, email string, admin bool) error {
	res, err := db.ExecContext(ctx, "UPDATE users SET is_admin = ? WHERE LOWER(email) = LOWER(?)", admin, email)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetDisplayTZ updates a user's display timezone.
func (db *DB) SetDisplayTZ(ctx context.Context, userID int64, tz string) error {
	_, err := db.ExecContext(ctx, "UPDATE users SET display_tz = ? WHERE id = ?", tz, userID)
	return err
}

// DeactivateUser marks a user deactivated and, when purgeAfter is non-nil, arms
// the auto-purge timer. It also deletes the user's sessions so any live web
// session ends immediately. App passwords and data are retained so a restore is
// possible; the auth layer blocks access while deactivated.
func (db *DB) DeactivateUser(ctx context.Context, userID int64, purgeAfter *time.Time) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var pa any
	if purgeAfter != nil {
		pa = fmtTS(*purgeAfter)
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE users SET deactivated_at = ?, purge_after = ? WHERE id = ?",
		nowUTC(), pa, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ?", userID); err != nil {
		return err
	}
	return tx.Commit()
}

// RestoreUser clears the deactivation and purge timer.
func (db *DB) RestoreUser(ctx context.Context, userID int64) error {
	_, err := db.ExecContext(ctx,
		"UPDATE users SET deactivated_at = NULL, purge_after = NULL WHERE id = ?", userID)
	return err
}

// PurgeUser hard-deletes a user. Owned data cascades and scheduling/audit
// references are set null by the schema. The caller is responsible for any
// pre-delete work (for example sending CANCELs); this method is a pure delete.
func (db *DB) PurgeUser(ctx context.Context, userID int64) error {
	res, err := db.ExecContext(ctx, "DELETE FROM users WHERE id = ?", userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UsersDueForPurge returns deactivated users whose purge timer is at or before
// now, for the sweep to hard-delete.
func (db *DB) UsersDueForPurge(ctx context.Context, now time.Time) ([]User, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT "+userCols+" FROM users WHERE purge_after IS NOT NULL AND purge_after <= ? ORDER BY id",
		fmtTS(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// AdminCount returns how many active (non-deactivated) admin accounts exist.
// A deactivated admin does not count: they cannot use the account, so they do
// not satisfy the last-admin guardrail.
func (db *DB) AdminCount(ctx context.Context) (int, error) {
	var n int
	err := db.QueryRowContext(ctx, "SELECT count(*) FROM users WHERE is_admin = 1 AND deactivated_at IS NULL").Scan(&n)
	return n, err
}

// IsLastAdmin reports whether userID is an admin and the only ACTIVE one. A
// deactivated admin is never "the last admin" for this check: they are not
// counted in AdminCount, so they cannot be the one active admin it refers to.
func (db *DB) IsLastAdmin(ctx context.Context, userID int64) (bool, error) {
	u, err := db.UserByID(ctx, userID)
	if err != nil {
		return false, err
	}
	if !u.IsAdmin || u.DeactivatedAt != nil {
		return false, nil
	}
	n, err := db.AdminCount(ctx)
	if err != nil {
		return false, err
	}
	return n <= 1, nil
}
