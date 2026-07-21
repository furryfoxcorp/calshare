package storage

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestObjectByUIDForOrganizer(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	// Two users each store a copy of the same UID; the organizer is "org".
	org, _ := db.UpsertUserOnLogin(ctx, "org", "org@example.com", "Org")
	att, _ := db.UpsertUserOnLogin(ctx, "att", "att@example.com", "Att")
	attCal, _ := db.CreateCalendar(ctx, &Calendar{UserID: att.ID, DisplayName: "Att"})
	orgCal, _ := db.CreateCalendar(ctx, &Calendar{UserID: org.ID, DisplayName: "Org"})

	blob := []byte(fmt.Sprintf(ev, "shared-uid"))
	// Attendee's copy is stored first, so it has the lower id.
	if _, err := db.PutObject(ctx, attCal.ID, "a.ics", blob); err != nil {
		t.Fatal(err)
	}
	orgObj, err := db.PutObject(ctx, orgCal.ID, "o.ics", blob)
	if err != nil {
		t.Fatal(err)
	}

	// ObjectByUIDAny returns the lowest id (the attendee's copy) — the bug.
	if any, _ := db.ObjectByUIDAny(ctx, "shared-uid"); any.ID == orgObj.ID {
		t.Fatal("test precondition: expected the attendee copy to have the lower id")
	}
	// The organizer-scoped lookup returns the organizer's copy.
	got, err := db.ObjectByUIDForOrganizer(ctx, "shared-uid", "ORG@example.com")
	if err != nil {
		t.Fatalf("ObjectByUIDForOrganizer: %v", err)
	}
	if got.ID != orgObj.ID {
		t.Errorf("matched object id %d, want organizer's copy %d", got.ID, orgObj.ID)
	}
	// A non-local organizer yields no match.
	if _, err := db.ObjectByUIDForOrganizer(ctx, "shared-uid", "stranger@elsewhere.test"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound for a non-local organizer", err)
	}
}

func TestPutObjectInsertAndDenormalize(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u := testUser(t, db)
	cal, _ := db.CreateCalendar(ctx, &Calendar{UserID: u.ID, DisplayName: "Home"})

	blob := []byte(fmt.Sprintf(ev, "obj-1"))
	obj, err := db.PutObject(ctx, cal.ID, "obj-1.ics", blob)
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if obj.UID != "obj-1" {
		t.Errorf("UID = %q", obj.UID)
	}
	if obj.First == nil {
		t.Error("first_occurrence not denormalized")
	}
	if obj.ETag == "" {
		t.Error("etag not set")
	}

	// Calendar sync_seq should have advanced from 0 to 1.
	got, _ := db.CalendarByID(ctx, cal.ID)
	if got.SyncSeq != 1 {
		t.Errorf("sync_seq = %d, want 1", got.SyncSeq)
	}

	changes, _ := db.ChangesSince(ctx, cal.ID, 0)
	if len(changes) != 1 || changes[0].Op != "added" {
		t.Errorf("changes = %+v, want one added", changes)
	}
}

func TestPutObjectUpdateWritesModified(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u := testUser(t, db)
	cal, _ := db.CreateCalendar(ctx, &Calendar{UserID: u.ID, DisplayName: "Home"})

	db.PutObject(ctx, cal.ID, "o.ics", []byte(fmt.Sprintf(ev, "o")))
	updated := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:o\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T110000Z\r\nSUMMARY:Changed\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := db.PutObject(ctx, cal.ID, "o.ics", []byte(updated)); err != nil {
		t.Fatalf("update PutObject: %v", err)
	}
	changes, _ := db.ChangesSince(ctx, cal.ID, 0)
	if len(changes) != 2 {
		t.Fatalf("got %d changes, want 2", len(changes))
	}
	if changes[1].Op != "modified" {
		t.Errorf("second op = %q, want modified", changes[1].Op)
	}
}

func TestPutObjectUIDConflict(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u := testUser(t, db)
	cal, _ := db.CreateCalendar(ctx, &Calendar{UserID: u.ID, DisplayName: "Home"})

	db.PutObject(ctx, cal.ID, "first.ics", []byte(fmt.Sprintf(ev, "dup")))
	_, err := db.PutObject(ctx, cal.ID, "second.ics", []byte(fmt.Sprintf(ev, "dup")))
	if !errors.Is(err, ErrUIDConflict) {
		t.Fatalf("err = %v, want ErrUIDConflict", err)
	}
}

func TestPutObjectComponentSwapRejected(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u := testUser(t, db)
	cal, _ := db.CreateCalendar(ctx, &Calendar{UserID: u.ID, DisplayName: "Home"})

	db.PutObject(ctx, cal.ID, "x.ics", []byte(fmt.Sprintf(ev, "x")))
	todo := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VTODO\r\nUID:x\r\nDTSTAMP:20260101T000000Z\r\nDUE:20260105T090000Z\r\nSUMMARY:Now a task\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
	_, err := db.PutObject(ctx, cal.ID, "x.ics", []byte(todo))
	if !errors.Is(err, ErrComponentSwap) {
		t.Fatalf("err = %v, want ErrComponentSwap", err)
	}
}

func TestPutObjectRejectsUIDChangeAtSameHref(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u := testUser(t, db)
	cal, _ := db.CreateCalendar(ctx, &Calendar{UserID: u.ID, DisplayName: "Home"})

	if _, err := db.PutObject(ctx, cal.ID, "e.ics", []byte(fmt.Sprintf(ev, "uid-one"))); err != nil {
		t.Fatalf("initial put: %v", err)
	}
	// Overwriting the same href with a body carrying a different UID must be
	// rejected, not silently rewrite the uid column.
	_, err := db.PutObject(ctx, cal.ID, "e.ics", []byte(fmt.Sprintf(ev, "uid-two")))
	if !errors.Is(err, ErrUIDChanged) {
		t.Fatalf("err = %v, want ErrUIDChanged", err)
	}
	got, err := db.ObjectByHref(ctx, cal.ID, "e.ics")
	if err != nil {
		t.Fatalf("ObjectByHref: %v", err)
	}
	if got.UID != "uid-one" {
		t.Fatalf("UID = %q, want uid-one (unchanged)", got.UID)
	}
}

func TestPutObjectIfMatch(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u := testUser(t, db)
	cal, _ := db.CreateCalendar(ctx, &Calendar{UserID: u.ID, DisplayName: "Home"})

	orig, err := db.PutObject(ctx, cal.ID, "m.ics", []byte(fmt.Sprintf(ev, "m")))
	if err != nil {
		t.Fatalf("initial put: %v", err)
	}

	body2 := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:m\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T110000Z\r\nSUMMARY:Second\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

	// A stale expected ETag must fail the precondition and write nothing.
	if _, err := db.PutObjectIfMatch(ctx, cal.ID, "m.ics", []byte(body2), "stale-etag"); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("stale etag: err = %v, want ErrPreconditionFailed", err)
	}
	unchanged, _ := db.ObjectByHref(ctx, cal.ID, "m.ics")
	if unchanged.ETag != orig.ETag {
		t.Fatalf("object mutated despite failed precondition: %q != %q", unchanged.ETag, orig.ETag)
	}

	// The correct current ETag succeeds.
	updated, err := db.PutObjectIfMatch(ctx, cal.ID, "m.ics", []byte(body2), orig.ETag)
	if err != nil {
		t.Fatalf("matching etag: %v", err)
	}
	if updated.ETag == orig.ETag {
		t.Fatal("etag did not change after successful update")
	}

	// A second write with the now-stale original ETag (the lost-update race)
	// must be rejected.
	if _, err := db.PutObjectIfMatch(ctx, cal.ID, "m.ics", []byte(body2), orig.ETag); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("lost-update: err = %v, want ErrPreconditionFailed", err)
	}
}

func TestPutObjectUnboundedRRULENullLast(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u := testUser(t, db)
	cal, _ := db.CreateCalendar(ctx, &Calendar{UserID: u.ID, DisplayName: "Home"})

	blob := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:rr\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nRRULE:FREQ=DAILY\r\nSUMMARY:Daily\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	obj, err := db.PutObject(ctx, cal.ID, "rr.ics", []byte(blob))
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if !obj.HasRRULE {
		t.Error("has_rrule should be true")
	}
	if obj.Last != nil {
		t.Errorf("unbounded RRULE Last = %v, want nil", obj.Last)
	}
}

func TestDeleteObject(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u := testUser(t, db)
	cal, _ := db.CreateCalendar(ctx, &Calendar{UserID: u.ID, DisplayName: "Home"})

	db.PutObject(ctx, cal.ID, "d.ics", []byte(fmt.Sprintf(ev, "d")))
	if err := db.DeleteObject(ctx, cal.ID, "d.ics"); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	if _, err := db.ObjectByHref(ctx, cal.ID, "d.ics"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("object still present: %v", err)
	}
	changes, _ := db.ChangesSince(ctx, cal.ID, 0)
	if changes[len(changes)-1].Op != "deleted" {
		t.Errorf("last op = %q, want deleted", changes[len(changes)-1].Op)
	}
}

func TestChangesSinceFiltersBySeq(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u := testUser(t, db)
	cal, _ := db.CreateCalendar(ctx, &Calendar{UserID: u.ID, DisplayName: "Home"})

	db.PutObject(ctx, cal.ID, "a.ics", []byte(fmt.Sprintf(ev, "a")))
	cur, _ := db.CalendarByID(ctx, cal.ID)
	db.PutObject(ctx, cal.ID, "b.ics", []byte(fmt.Sprintf(ev, "b")))

	all, _ := db.ChangesSince(ctx, cal.ID, 0)
	if len(all) != 2 {
		t.Fatalf("ChangesSince(0) = %d, want 2", len(all))
	}
	recent, _ := db.ChangesSince(ctx, cal.ID, cur.SyncSeq)
	if len(recent) != 1 || recent[0].Href != "b.ics" {
		t.Fatalf("ChangesSince(%d) = %+v, want only b.ics", cur.SyncSeq, recent)
	}
}
