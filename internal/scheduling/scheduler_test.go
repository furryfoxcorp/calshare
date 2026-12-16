package scheduling

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/furryfoxcorp/calshare/internal/storage"
)

func newDB(t *testing.T) *storage.DB {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "sched.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestOnPutDeliversLocalAndQueuesExternal(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	owner, _ := db.UpsertUserOnLogin(ctx, "owner", "owner@example.com", "Owner")
	zoe, _ := db.UpsertUserOnLogin(ctx, "zoe", "zoe@example.com", "Zoe")
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})

	obj, err := db.PutObject(ctx, cal.ID, "meet.ics", []byte(inviteEvent))
	if err != nil {
		t.Fatal(err)
	}

	res, err := New(db).OnPut(ctx, obj, owner)
	if err != nil {
		t.Fatalf("OnPut: %v", err)
	}
	if res.LocalDelivered != 1 {
		t.Errorf("local delivered = %d, want 1", res.LocalDelivered)
	}
	if res.ExternalQueued != 1 {
		t.Errorf("external queued = %d, want 1", res.ExternalQueued)
	}

	// Zoe should have an Inbox REQUEST.
	inbox, _ := db.InboxForUser(ctx, zoe.ID)
	if len(inbox) != 1 || inbox[0].Method != "REQUEST" {
		t.Fatalf("zoe inbox = %+v, want one REQUEST", inbox)
	}

	// The external guest should be queued.
	due, _ := db.DueIMIP(ctx, time.Now().UTC(), 10)
	if len(due) != 1 || due[0].ToAddress != "guest@elsewhere.com" {
		t.Fatalf("imip queue = %+v, want one to guest", due)
	}

	// Attendee state recorded for both.
	states, _ := db.AttendeesForObject(ctx, obj.ID)
	if len(states) != 2 {
		t.Fatalf("attendee states = %d, want 2", len(states))
	}
}

func TestOnPutNoSchedulingNoop(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	owner, _ := db.UpsertUserOnLogin(ctx, "o", "o@example.com", "O")
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})
	plain := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:solo\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260110T150000Z\r\nSUMMARY:Solo\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	obj, _ := db.PutObject(ctx, cal.ID, "solo.ics", []byte(plain))
	res, err := New(db).OnPut(ctx, obj, owner)
	if err != nil {
		t.Fatal(err)
	}
	if res.LocalDelivered != 0 || res.ExternalQueued != 0 {
		t.Errorf("expected no scheduling for an event without attendees")
	}
}

func TestScheduleStatusWritten(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	owner, _ := db.UpsertUserOnLogin(ctx, "owner", "owner@example.com", "Owner")
	db.UpsertUserOnLogin(ctx, "zoe", "zoe@example.com", "Zoe")
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})
	obj, _ := db.PutObject(ctx, cal.ID, "meet.ics", []byte(inviteEvent))

	if _, err := New(db).OnPut(ctx, obj, owner); err != nil {
		t.Fatal(err)
	}
	reloaded, _ := db.ObjectByHref(ctx, cal.ID, "meet.ics")
	if !contains(string(reloaded.Blob), "SCHEDULE-STATUS") {
		t.Errorf("stored event not annotated with SCHEDULE-STATUS:\n%s", reloaded.Blob)
	}
}

func TestOnDeleteSendsCancel(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	owner, _ := db.UpsertUserOnLogin(ctx, "owner", "owner@example.com", "Owner")
	zoe, _ := db.UpsertUserOnLogin(ctx, "zoe", "zoe@example.com", "Zoe")
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})
	obj, _ := db.PutObject(ctx, cal.ID, "meet.ics", []byte(inviteEvent))

	if err := New(db).OnDelete(ctx, obj, owner); err != nil {
		t.Fatal(err)
	}
	inbox, _ := db.InboxForUser(ctx, zoe.ID)
	if len(inbox) != 1 || inbox[0].Method != "CANCEL" {
		t.Fatalf("zoe should have a CANCEL, got %+v", inbox)
	}
	due, _ := db.DueIMIP(ctx, timeNow(), 10)
	if len(due) != 1 || due[0].Method != "CANCEL" {
		t.Fatalf("external CANCEL should be queued, got %+v", due)
	}
}

func TestRespondLocalDeliversReply(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	owner, _ := db.UpsertUserOnLogin(ctx, "owner", "owner@example.com", "Owner")
	zoe, _ := db.UpsertUserOnLogin(ctx, "zoe", "zoe@example.com", "Zoe")
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})
	obj, _ := db.PutObject(ctx, cal.ID, "meet.ics", []byte(inviteEvent))
	New(db).OnPut(ctx, obj, owner)

	if err := New(db).RespondLocal(ctx, zoe, "meet-1", "ACCEPTED"); err != nil {
		t.Fatalf("RespondLocal: %v", err)
	}
	states, _ := db.AttendeesForObject(ctx, obj.ID)
	found := false
	for _, st := range states {
		if st.Email == "zoe@example.com" && st.Partstat == "ACCEPTED" {
			found = true
		}
	}
	if !found {
		t.Errorf("zoe partstat not updated: %+v", states)
	}
	inbox, _ := db.InboxForUser(ctx, owner.ID)
	hasReply := false
	for _, o := range inbox {
		if o.Method == "REPLY" {
			hasReply = true
		}
	}
	if !hasReply {
		t.Error("organizer should receive a REPLY")
	}
}

// TestOnPutPreservesAcceptedPartstat proves a re-PUT (organizer edit or
// "resend invite") does not reset an attendee's already-recorded PARTSTAT.
func TestOnPutPreservesAcceptedPartstat(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	owner, _ := db.UpsertUserOnLogin(ctx, "owner", "owner@example.com", "Owner")
	db.UpsertUserOnLogin(ctx, "zoe", "zoe@example.com", "Zoe")
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})
	obj, _ := db.PutObject(ctx, cal.ID, "meet.ics", []byte(inviteEvent))

	if _, err := New(db).OnPut(ctx, obj, owner); err != nil {
		t.Fatal(err)
	}
	// Zoe accepts.
	if err := db.UpdateAttendeePartstat(ctx, obj.ID, "zoe@example.com", "ACCEPTED", "2.0"); err != nil {
		t.Fatal(err)
	}
	// Organizer re-PUTs the same event.
	reloaded, _ := db.ObjectByHref(ctx, cal.ID, "meet.ics")
	if _, err := New(db).OnPut(ctx, reloaded, owner); err != nil {
		t.Fatal(err)
	}

	states, _ := db.AttendeesForObject(ctx, obj.ID)
	zoe := ""
	for _, s := range states {
		if s.Email == "zoe@example.com" {
			zoe = s.Partstat
		}
	}
	if zoe != "ACCEPTED" {
		t.Fatalf("zoe partstat = %q after re-PUT, want ACCEPTED (must not reset)", zoe)
	}
}

func contains(h, n string) bool {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return true
		}
	}
	return false
}

func timeNow() time.Time { return time.Now().UTC() }

func TestRespondLocalRejectsNonAttendee(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	owner, _ := db.UpsertUserOnLogin(ctx, "owner", "owner@example.com", "Owner")
	mallory, _ := db.UpsertUserOnLogin(ctx, "m", "mallory@example.com", "Mallory")
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})
	obj, _ := db.PutObject(ctx, cal.ID, "meet.ics", []byte(inviteEvent))
	New(db).OnPut(ctx, obj, owner)

	// Mallory is not an attendee but knows the UID.
	if err := New(db).RespondLocal(ctx, mallory, "meet-1", "ACCEPTED"); err == nil {
		t.Fatal("RespondLocal by a non-attendee should fail")
	}

	inbox, _ := db.InboxForUser(ctx, owner.ID)
	for _, o := range inbox {
		if o.Method == "REPLY" {
			t.Error("a non-attendee must not be able to inject a REPLY into the organizer's Inbox")
		}
	}
}

func TestRespondLocalUsesOrganizerCopy(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	owner, _ := db.UpsertUserOnLogin(ctx, "owner", "owner@example.com", "Owner")
	zoe, _ := db.UpsertUserOnLogin(ctx, "zoe", "zoe@example.com", "Zoe")

	// Zoe's own copy of the invitation lands FIRST, so it has the lower id —
	// the one a naive UID-any lookup would return.
	zoeCal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: zoe.ID, DisplayName: "Zoe"})
	zoeObj, _ := db.PutObject(ctx, zoeCal.ID, "meet.ics", []byte(inviteEvent))
	ownerCal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})
	ownerObj, _ := db.PutObject(ctx, ownerCal.ID, "meet.ics", []byte(inviteEvent))
	New(db).OnPut(ctx, ownerObj, owner)

	if zoeObj.ID >= ownerObj.ID {
		t.Fatalf("setup: zoe copy id %d should be lower than owner copy id %d", zoeObj.ID, ownerObj.ID)
	}

	if err := New(db).RespondLocal(ctx, zoe, "meet-1", "ACCEPTED"); err != nil {
		t.Fatalf("RespondLocal: %v", err)
	}

	// The partstat must be recorded on the ORGANIZER's object.
	states, _ := db.AttendeesForObject(ctx, ownerObj.ID)
	found := false
	for _, st := range states {
		if st.Email == "zoe@example.com" && st.Partstat == "ACCEPTED" {
			found = true
		}
	}
	if !found {
		t.Errorf("zoe partstat not updated on organizer's copy: %+v", states)
	}

	// The REPLY must land in the organizer's Inbox, not the attendee's own copy.
	ownerInbox, _ := db.InboxForUser(ctx, owner.ID)
	hasReply := false
	for _, o := range ownerInbox {
		if o.Method == "REPLY" {
			hasReply = true
		}
	}
	if !hasReply {
		t.Error("organizer should receive the REPLY")
	}
	zoeInbox, _ := db.InboxForUser(ctx, zoe.ID)
	for _, o := range zoeInbox {
		if o.Method == "REPLY" {
			t.Error("REPLY must not be delivered to the owner of the attendee's own copy")
		}
	}
}

func TestOnPutCancelledEventSendsCancel(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	owner, _ := db.UpsertUserOnLogin(ctx, "owner", "owner@example.com", "Owner")
	zoe, _ := db.UpsertUserOnLogin(ctx, "zoe", "zoe@example.com", "Zoe")
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})

	// A PUT carrying STATUS:CANCELLED is how a CalDAV client cancels an
	// organized event; attendees must get a CANCEL, not a fresh invitation.
	cancelled := strings.Replace(inviteEvent, "SUMMARY:Planning", "SUMMARY:Planning\r\nSTATUS:CANCELLED", 1)
	obj, _ := db.PutObject(ctx, cal.ID, "meet.ics", []byte(cancelled))
	res, err := New(db).OnPut(ctx, obj, owner)
	if err != nil {
		t.Fatalf("OnPut: %v", err)
	}
	if res.LocalDelivered != 0 || res.ExternalQueued != 0 {
		t.Errorf("cancelled event should not deliver invitations: %+v", res)
	}

	inbox, _ := db.InboxForUser(ctx, zoe.ID)
	hasCancel := false
	for _, o := range inbox {
		if o.Method == "CANCEL" {
			hasCancel = true
		}
		if o.Method == "REQUEST" {
			t.Error("a CANCELLED event must send a CANCEL, not a fresh REQUEST")
		}
	}
	if !hasCancel {
		t.Error("attendee should receive a CANCEL")
	}
	due, _ := db.DueIMIP(ctx, time.Now().UTC(), 10)
	for _, m := range due {
		if m.Method == "REQUEST" {
			t.Error("a CANCELLED event must not queue a REQUEST")
		}
	}
}

func TestOnPutRSVPParam(t *testing.T) {
	db := newDB(t)
	ctx := context.Background()
	owner, _ := db.UpsertUserOnLogin(ctx, "owner", "owner@example.com", "Owner")
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})

	ics := strings.Replace(inviteEvent,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:zoe@example.com",
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=FALSE:mailto:zoe@example.com", 1)
	obj, _ := db.PutObject(ctx, cal.ID, "meet.ics", []byte(ics))
	if _, err := New(db).OnPut(ctx, obj, owner); err != nil {
		t.Fatalf("OnPut: %v", err)
	}
	states, _ := db.AttendeesForObject(ctx, obj.ID)
	seen := 0
	for _, st := range states {
		seen++
		switch st.Email {
		case "zoe@example.com":
			if st.RSVP {
				t.Error("RSVP=FALSE attendee should record RSVP=false")
			}
		case "guest@elsewhere.com":
			if !st.RSVP {
				t.Error("RSVP defaults to true when the param is absent")
			}
		}
	}
	if seen != 2 {
		t.Errorf("expected 2 attendee states, got %d", seen)
	}
}
