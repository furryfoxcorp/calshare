package storage

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestUpsertUserOnLogin(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	u, err := db.UpsertUserOnLogin(ctx, "sub-1", "Owner@Example.com", "Owner")
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if u.ID == 0 || u.Email != "Owner@Example.com" || u.DisplayName != "Owner" {
		t.Fatalf("unexpected user %+v", u)
	}
	if u.LastLoginAt == nil {
		t.Fatal("last login not set")
	}

	again, err := db.UpsertUserOnLogin(ctx, "sub-1", "owner@example.com", "Owner Renamed")
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if again.ID != u.ID {
		t.Fatalf("upsert created a new user (%d != %d)", again.ID, u.ID)
	}
	if again.DisplayName != "Owner Renamed" {
		t.Fatalf("display name not updated: %q", again.DisplayName)
	}
}

func TestUpsertUserOnLoginDuplicateEmailDifferentSub(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	if _, err := db.UpsertUserOnLogin(ctx, "sub-a", "shared@example.com", "First"); err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	// A different subject logging in with an email already held by sub-a must
	// yield the typed sentinel, not a raw driver constraint error.
	_, err := db.UpsertUserOnLogin(ctx, "sub-b", "Shared@Example.com", "Second")
	if !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("err = %v, want ErrEmailTaken", err)
	}
	// The original owner is untouched.
	owner, err := db.UserByEmail(ctx, "shared@example.com")
	if err != nil {
		t.Fatalf("UserByEmail: %v", err)
	}
	if owner.OIDCSub != "sub-a" {
		t.Fatalf("email owner changed: %+v", owner)
	}
}

func TestUserByEmailCaseInsensitive(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	_, err := db.UpsertUserOnLogin(ctx, "sub-2", "Zoe@Example.com", "Zoe")
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.UserByEmail(ctx, "zoe@example.com")
	if err != nil {
		t.Fatalf("UserByEmail: %v", err)
	}
	if got.OIDCSub != "sub-2" {
		t.Fatalf("wrong user: %+v", got)
	}
}

func TestUserByEmailNotFound(t *testing.T) {
	db := newTestDB(t)
	_, err := db.UserByEmail(context.Background(), "nobody@example.com")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestSetAdmin(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	db.UpsertUserOnLogin(ctx, "sub-3", "admin@example.com", "Admin")
	if err := db.SetAdmin(ctx, "admin@example.com", true); err != nil {
		t.Fatalf("SetAdmin: %v", err)
	}
	u, _ := db.UserByEmail(ctx, "admin@example.com")
	if !u.IsAdmin {
		t.Fatal("user not admin after SetAdmin")
	}
}

func TestAppPasswordMatchAndRevoke(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u, _ := db.UpsertUserOnLogin(ctx, "sub-4", "dev@example.com", "Dev")

	id, err := db.CreateAppPassword(ctx, u.ID, "iPhone", "secret-pass-1")
	if err != nil {
		t.Fatalf("CreateAppPassword: %v", err)
	}

	matchedUser, matchedPw, err := db.MatchAppPassword(ctx, "dev@example.com", "secret-pass-1")
	if err != nil {
		t.Fatalf("MatchAppPassword: %v", err)
	}
	if matchedUser.ID != u.ID || matchedPw.ID != id {
		t.Fatalf("wrong match: user %d pw %d", matchedUser.ID, matchedPw.ID)
	}

	if _, _, err := db.MatchAppPassword(ctx, "dev@example.com", "wrong"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong password should not match, got %v", err)
	}

	if err := db.RevokeAppPassword(ctx, id); err != nil {
		t.Fatalf("RevokeAppPassword: %v", err)
	}
	if _, _, err := db.MatchAppPassword(ctx, "dev@example.com", "secret-pass-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked password should not match, got %v", err)
	}
}

func TestMatchAppPasswordMissPathsUnchangedResult(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	// Unknown email: still ErrNotFound (now with a dummy bcrypt compare for
	// timing parity, but the observable result is unchanged).
	if _, _, err := db.MatchAppPassword(ctx, "ghost@example.com", "whatever"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown email: err = %v, want ErrNotFound", err)
	}

	// Known user with no app passwords: also ErrNotFound.
	if _, err := db.UpsertUserOnLogin(ctx, "sub-nopw", "nopw@example.com", "NoPW"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.MatchAppPassword(ctx, "nopw@example.com", "whatever"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no passwords: err = %v, want ErrNotFound", err)
	}

	// Correct credential still authenticates.
	u, _ := db.UpsertUserOnLogin(ctx, "sub-haspw", "haspw@example.com", "HasPW")
	id, _ := db.CreateAppPassword(ctx, u.ID, "Laptop", "correct-horse")
	gotUser, gotPw, err := db.MatchAppPassword(ctx, "haspw@example.com", "correct-horse")
	if err != nil {
		t.Fatalf("valid match: %v", err)
	}
	if gotUser.ID != u.ID || gotPw.ID != id {
		t.Fatalf("wrong match: user %d pw %d", gotUser.ID, gotPw.ID)
	}
}

func TestAppPasswordsForUser(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u, _ := db.UpsertUserOnLogin(ctx, "sub-5", "list@example.com", "List")
	db.CreateAppPassword(ctx, u.ID, "Mac", "pw-a")
	db.CreateAppPassword(ctx, u.ID, "Phone", "pw-b")
	list, err := db.AppPasswordsForUser(ctx, u.ID)
	if err != nil {
		t.Fatalf("AppPasswordsForUser: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("got %d passwords, want 2", len(list))
	}
}

func TestDeactivateRestoreUser(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u, _ := db.UpsertUserOnLogin(ctx, "s", "u@example.com", "U")
	// Give the user a session so deactivate can drop it.
	sess, _ := db.CreateSession(ctx, u.ID, time.Hour, "agent", "1.2.3.4")

	purge := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	if err := db.DeactivateUser(ctx, u.ID, &purge); err != nil {
		t.Fatal(err)
	}
	got, _ := db.UserByID(ctx, u.ID)
	if got.DeactivatedAt == nil || got.PurgeAfter == nil {
		t.Fatalf("expected deactivated_at and purge_after set, got %v/%v", got.DeactivatedAt, got.PurgeAfter)
	}
	if _, err := db.SessionByID(ctx, sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deactivate should drop sessions, got %v", err)
	}

	if err := db.RestoreUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = db.UserByID(ctx, u.ID)
	if got.DeactivatedAt != nil || got.PurgeAfter != nil {
		t.Fatalf("restore should clear both columns, got %v/%v", got.DeactivatedAt, got.PurgeAfter)
	}
}

func TestPurgeUserRemovesRowAndOwnedData(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u, _ := db.UpsertUserOnLogin(ctx, "s", "owner@example.com", "Owner")
	cal, _ := db.CreateCalendar(ctx, &Calendar{UserID: u.ID, DisplayName: "Home"})
	db.PutObject(ctx, cal.ID, "e.ics", []byte(fmt.Sprintf(ev, "e")))

	if err := db.PurgeUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UserByID(ctx, u.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("user should be gone, got %v", err)
	}
	// Calendar cascades away with the owner.
	var cals int
	db.QueryRowContext(ctx, "SELECT count(*) FROM calendars WHERE id = ?", cal.ID).Scan(&cals)
	if cals != 0 {
		t.Fatalf("owned calendar should cascade, got %d", cals)
	}
}

func TestUsersDueForPurgeAndAdminGuards(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	past := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	future := time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC)
	a, _ := db.UpsertUserOnLogin(ctx, "a", "a@example.com", "A")
	b, _ := db.UpsertUserOnLogin(ctx, "b", "b@example.com", "B")
	db.DeactivateUser(ctx, a.ID, &past)
	db.DeactivateUser(ctx, b.ID, &future)

	due, err := db.UsersDueForPurge(ctx, time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].ID != a.ID {
		t.Fatalf("only the past-timer user is due, got %+v", due)
	}

	// a is deactivated; making a an admin must not count toward AdminCount,
	// since a deactivated admin cannot actually administer anything.
	if err := db.SetAdmin(ctx, "a@example.com", true); err != nil {
		t.Fatal(err)
	}
	if n, err := db.AdminCount(ctx); err != nil || n != 0 {
		t.Fatalf("admin count with only a deactivated admin = %d, err %v, want 0", n, err)
	}

	// c is an active admin. AdminCount must count c but not the deactivated
	// admin a, and IsLastAdmin(c) must be true even though a is also flagged
	// admin, because a is deactivated and does not count.
	c, _ := db.UpsertUserOnLogin(ctx, "c", "c@example.com", "C")
	if err := db.SetAdmin(ctx, "c@example.com", true); err != nil {
		t.Fatal(err)
	}
	if n, err := db.AdminCount(ctx); err != nil || n != 1 {
		t.Fatalf("admin count = %d, err %v, want 1 (only the active admin)", n, err)
	}
	if last, err := db.IsLastAdmin(ctx, c.ID); err != nil || !last {
		t.Fatalf("IsLastAdmin(active admin) = %v, err %v, want true", last, err)
	}
	if last, err := db.IsLastAdmin(ctx, a.ID); err != nil || last {
		t.Fatalf("IsLastAdmin(deactivated admin) = %v, err %v, want false", last, err)
	}
	if last, err := db.IsLastAdmin(ctx, b.ID); err != nil || last {
		t.Fatalf("IsLastAdmin(non-admin) = %v, err %v, want false", last, err)
	}

	if _, err := db.IsLastAdmin(ctx, 99999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("IsLastAdmin on a nonexistent user should surface ErrNotFound, got %v", err)
	}
}

func TestSearchUsersEscapesLikeWildcards(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	db.UpsertUserOnLogin(ctx, "s1", "alice@example.com", "Alice")
	db.UpsertUserOnLogin(ctx, "s2", "bobsmith@example.com", "Bob Smith")

	// "%" must match literally, not act as a wildcard returning every user.
	got, err := db.SearchUsers(ctx, "%")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("query %% returned %d users, want 0 (wildcard not escaped)", len(got))
	}

	// "_" must not match any single character.
	got, err = db.SearchUsers(ctx, "_")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("query _ returned %d users, want 0", len(got))
	}

	// A literal substring still matches.
	got, err = db.SearchUsers(ctx, "smith")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Email != "bobsmith@example.com" {
		t.Errorf("literal search broke: %+v", got)
	}

	// An empty query still returns everyone.
	got, err = db.SearchUsers(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Errorf("empty query returned %d users, want 2", len(got))
	}
}
