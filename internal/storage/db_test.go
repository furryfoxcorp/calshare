package storage

import (
	"context"
	"os"
	"testing"
)

func TestOpenPathWithSpecialChars(t *testing.T) {
	// A DB path containing URL-significant characters must open the file at
	// that exact path, not have the path truncated at "?" or parsed as a
	// fragment at "#".
	dir := t.TempDir()
	path := dir + "/odd?name#1.sqlite"
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	u, err := db.UpsertUserOnLogin(ctx, "s1", "alice@example.com", "Alice")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database file not created at %q: %v", path, err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	got, err := db2.UserByEmail(ctx, "alice@example.com")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got.ID != u.ID {
		t.Errorf("reopened user id = %d, want %d", got.ID, u.ID)
	}
}
