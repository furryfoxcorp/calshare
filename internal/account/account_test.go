package account

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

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

// recordingDrainer is a fake Drainer that records whether it was called and,
// at the moment it runs, whether the purge target still exists in the
// database. This proves Purge drains the outbound queue before deleting the
// user row, not after (the row's absence would mean the queue rows already
// cascade-deleted, so any CANCELs still queued would be lost).
type recordingDrainer struct {
	db                    *storage.DB
	targetID              int64
	called                bool
	targetGoneAtDrainTime bool
}

func (d *recordingDrainer) Drain(ctx context.Context) (int, error) {
	d.called = true
	if _, err := d.db.UserByID(ctx, d.targetID); errors.Is(err, storage.ErrNotFound) {
		d.targetGoneAtDrainTime = true
	}
	return 0, nil
}

func TestPurgeDrainsBeforeDeletingUser(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	svc := New(db, nil, nil)
	admin, _ := db.UpsertUserOnLogin(ctx, "admin", "admin@example.com", "Admin")
	db.SetAdmin(ctx, "admin@example.com", true)
	admin, _ = db.UserByID(ctx, admin.ID)
	target, _ := db.UpsertUserOnLogin(ctx, "t", "target@example.com", "Target")

	drainer := &recordingDrainer{db: db, targetID: target.ID}
	svc.SetDrainer(drainer)

	if err := svc.Purge(ctx, target, admin); err != nil {
		t.Fatal(err)
	}
	if !drainer.called {
		t.Fatal("Purge did not call the drainer")
	}
	if drainer.targetGoneAtDrainTime {
		t.Fatal("Purge deleted the user before draining the outbound queue")
	}
	if _, err := db.UserByID(ctx, target.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("target should be purged after drain, got %v", err)
	}
}

// batchDrainer reports a non-empty batch for the first few Drain calls, then
// zero, standing in for a sender that flushes a bounded batch per call. It
// proves Purge keeps draining until the queue is empty rather than flushing a
// single batch and leaving the overflow to be cascade-deleted.
type batchDrainer struct {
	remaining int
	calls     int
}

func (d *batchDrainer) Drain(ctx context.Context) (int, error) {
	d.calls++
	if d.remaining > 0 {
		d.remaining--
		return 1, nil
	}
	return 0, nil
}

func TestPurgeDrainsUntilEmpty(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	svc := New(db, nil, nil)
	admin, _ := db.UpsertUserOnLogin(ctx, "admin", "admin@example.com", "Admin")
	db.SetAdmin(ctx, "admin@example.com", true)
	admin, _ = db.UserByID(ctx, admin.ID)
	target, _ := db.UpsertUserOnLogin(ctx, "t", "target@example.com", "Target")

	drainer := &batchDrainer{remaining: 3}
	svc.SetDrainer(drainer)

	if err := svc.Purge(ctx, target, admin); err != nil {
		t.Fatal(err)
	}
	// 3 non-empty batches, then one empty batch that stops the loop.
	if drainer.calls != 4 {
		t.Fatalf("Drain called %d times, want 4 (drain until empty)", drainer.calls)
	}
}

func TestPurgeSafeWithNilDrainer(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	svc := New(db, nil, nil)
	admin, _ := db.UpsertUserOnLogin(ctx, "admin", "admin@example.com", "Admin")
	db.SetAdmin(ctx, "admin@example.com", true)
	admin, _ = db.UserByID(ctx, admin.ID)
	target, _ := db.UpsertUserOnLogin(ctx, "t", "target@example.com", "Target")

	if err := svc.Purge(ctx, target, admin); err != nil {
		t.Fatalf("purge with nil drainer should still succeed: %v", err)
	}
	if _, err := db.UserByID(ctx, target.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("target should be purged, got %v", err)
	}
}

func TestSweepPurgesOnlyDueUsers(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	svc := New(db, nil, nil)
	past := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	due, _ := db.UpsertUserOnLogin(ctx, "d", "due@example.com", "Due")
	db.DeactivateUser(ctx, due.ID, &past)
	keep, _ := db.UpsertUserOnLogin(ctx, "k", "keep@example.com", "Keep")

	n, err := svc.SweepDuePurges(ctx, time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("swept %d, want 1", n)
	}
	if _, err := db.UserByID(ctx, due.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatal("due user should be purged")
	}
	if _, err := db.UserByID(ctx, keep.ID); err != nil {
		t.Fatal("non-due user should remain")
	}
}
