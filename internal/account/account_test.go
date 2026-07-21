package account

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/furryfoxcorp/calshare/internal/storage"
)

func testDB(t *testing.T) *storage.DB {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "a.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestDeactivateSelfServiceArmsTimer(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	svc := New(db, nil, nil)
	u, _ := db.UpsertUserOnLogin(ctx, "s", "u@example.com", "U")

	if err := svc.Deactivate(ctx, u, true); err != nil {
		t.Fatal(err)
	}
	got, _ := db.UserByID(ctx, u.ID)
	if got.PurgeAfter == nil {
		t.Fatal("self-service deactivate should arm the purge timer")
	}
}

func TestDeactivateAdminLeavesTimerUnset(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	svc := New(db, nil, nil)
	u, _ := db.UpsertUserOnLogin(ctx, "s", "u@example.com", "U")

	if err := svc.Deactivate(ctx, u, false); err != nil {
		t.Fatal(err)
	}
	got, _ := db.UserByID(ctx, u.ID)
	if got.PurgeAfter != nil {
		t.Fatal("admin deactivate should not arm the timer")
	}
}

func TestGuardrails(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	svc := New(db, nil, nil)
	admin, _ := db.UpsertUserOnLogin(ctx, "s", "admin@example.com", "Admin")
	db.SetAdmin(ctx, "admin@example.com", true)
	admin, _ = db.UserByID(ctx, admin.ID)

	// Last admin cannot be deactivated or purged.
	if err := svc.Deactivate(ctx, admin, false); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("deactivate last admin err = %v, want ErrLastAdmin", err)
	}
	if err := svc.Purge(ctx, admin, admin); err == nil {
		t.Fatal("purge last admin should be refused")
	}

	// Add a second admin; now self-purge is the blocking guard.
	other, _ := db.UpsertUserOnLogin(ctx, "s2", "other@example.com", "Other")
	db.SetAdmin(ctx, "other@example.com", true)
	admin, _ = db.UserByID(ctx, admin.ID)
	if err := svc.Purge(ctx, admin, admin); !errors.Is(err, ErrSelfPurge) {
		t.Fatalf("self-purge err = %v, want ErrSelfPurge", err)
	}
	// An admin purging a different user succeeds.
	if err := svc.Purge(ctx, other, admin); err != nil {
		t.Fatalf("admin purging another user: %v", err)
	}
	if _, err := db.UserByID(ctx, other.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("purged user should be gone, got %v", err)
	}
}
