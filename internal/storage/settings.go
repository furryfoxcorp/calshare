package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
)

// keyLen is the byte length of the session and data keys.
const keyLen = 32

// SessionKey returns the persisted session signing key. If override is
// non-nil it is stored and returned. Otherwise the stored key is returned, or
// a fresh random key is generated, persisted, and returned on first run.
func (db *DB) SessionKey(ctx context.Context, override []byte) ([]byte, error) {
	return db.persistedKey(ctx, "session_key", override)
}

// DataKey behaves like SessionKey for the at-rest encryption key.
func (db *DB) DataKey(ctx context.Context, override []byte) ([]byte, error) {
	return db.persistedKey(ctx, "data_key", override)
}

func (db *DB) persistedKey(ctx context.Context, column string, override []byte) ([]byte, error) {
	// The settings row is single-row (id = 1). Make sure it exists.
	if _, err := db.ExecContext(ctx,
		"INSERT OR IGNORE INTO settings(id, created_at) VALUES (1, ?)", nowUTC()); err != nil {
		return nil, err
	}

	if override != nil {
		if _, err := db.ExecContext(ctx,
			fmt.Sprintf("UPDATE settings SET %s = ? WHERE id = 1", column), override); err != nil {
			return nil, err
		}
		return override, nil
	}

	// Generate-and-persist must be atomic: two racing callers must converge on a
	// single key, otherwise the loser keeps an unpersisted key in memory and
	// signs sessions / encrypts data with a key nothing else can reproduce. Do
	// the fill inside a transaction, writing only WHERE the column IS NULL (so a
	// concurrent committed writer wins), then re-read the committed value so
	// every caller returns the same persisted key.
	fresh := make([]byte, keyLen)
	if _, err := rand.Read(fresh); err != nil {
		return nil, err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf("UPDATE settings SET %s = ? WHERE id = 1 AND %s IS NULL", column, column), fresh); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	var stored []byte
	if err := db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT %s FROM settings WHERE id = 1", column)).Scan(&stored); err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	return stored, nil
}
