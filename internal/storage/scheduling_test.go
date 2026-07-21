package storage

import (
	"context"
	"testing"
	"time"
)

func TestInboxObjectOriginUserIDRoundTrips(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	owner, _ := db.UpsertUserOnLogin(ctx, "sub-owner", "owner-inbox@example.com", "Owner")
	origin, _ := db.UpsertUserOnLogin(ctx, "sub-origin", "origin@example.com", "Origin")

	if err := db.CreateInboxObject(ctx, &InboxObject{
		UserID:       owner.ID,
		Href:         "inv.ics",
		ETag:         "etag-1",
		Blob:         []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"),
		Method:       "REQUEST",
		UID:          "uid-inbox",
		OriginUserID: &origin.ID,
		OriginEmail:  "origin@example.com",
	}); err != nil {
		t.Fatalf("CreateInboxObject: %v", err)
	}

	list, err := db.InboxForUser(ctx, owner.ID)
	if err != nil {
		t.Fatalf("InboxForUser: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("got %d inbox objects, want 1", len(list))
	}
	got := list[0]
	if got.OriginUserID == nil {
		t.Fatal("OriginUserID is nil, want it to round-trip")
	}
	if *got.OriginUserID != origin.ID {
		t.Fatalf("OriginUserID = %d, want %d", *got.OriginUserID, origin.ID)
	}
	if got.OriginEmail != "origin@example.com" {
		t.Fatalf("OriginEmail = %q", got.OriginEmail)
	}
}

func TestUpdateAttendeePartstatFromReplyStaleness(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	owner, _ := db.UpsertUserOnLogin(ctx, "sub-owner2", "owner2@example.com", "Owner")
	cal, _ := db.CreateCalendar(ctx, &Calendar{UserID: owner.ID, DisplayName: "Home"})
	obj, _ := db.PutObject(ctx, cal.ID, "meet.ics",
		[]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:u\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
	if err := db.UpsertAttendeeState(ctx, &AttendeeState{
		ObjectID: obj.ID, Email: "a@example.com", Partstat: "NEEDS-ACTION",
	}); err != nil {
		t.Fatal(err)
	}

	// Unknown attendee -> ErrNotFound.
	if _, err := db.UpdateAttendeePartstatFromReply(ctx, obj.ID, "ghost@example.com", "ACCEPTED", "2.0", 0, "20260101T000000Z"); err == nil {
		t.Fatal("expected ErrNotFound for unknown attendee")
	}

	// First reply (SEQ 1) applies.
	if ok, err := db.UpdateAttendeePartstatFromReply(ctx, obj.ID, "a@example.com", "DECLINED", "2.0", 1, "20260102T000000Z"); err != nil || !ok {
		t.Fatalf("first reply: ok=%v err=%v, want applied", ok, err)
	}
	// Lower SEQ is ignored even with a later DTSTAMP.
	if ok, err := db.UpdateAttendeePartstatFromReply(ctx, obj.ID, "a@example.com", "ACCEPTED", "2.0", 0, "20260103T000000Z"); err != nil || ok {
		t.Fatalf("stale SEQ: ok=%v err=%v, want ignored", ok, err)
	}
	// Equal SEQ with equal DTSTAMP is ignored.
	if ok, _ := db.UpdateAttendeePartstatFromReply(ctx, obj.ID, "a@example.com", "ACCEPTED", "2.0", 1, "20260102T000000Z"); ok {
		t.Fatal("equal SEQ+DTSTAMP should be ignored")
	}
	// Equal SEQ with newer DTSTAMP supersedes.
	if ok, err := db.UpdateAttendeePartstatFromReply(ctx, obj.ID, "a@example.com", "ACCEPTED", "2.0", 1, "20260104T000000Z"); err != nil || !ok {
		t.Fatalf("newer DTSTAMP: ok=%v err=%v, want applied", ok, err)
	}
	states, _ := db.AttendeesForObject(ctx, obj.ID)
	if states[0].Partstat != "ACCEPTED" {
		t.Fatalf("final partstat = %q, want ACCEPTED", states[0].Partstat)
	}
}

// TestDueIMIPSubSecondOrdering proves the timestamp comparison is
// chronologically correct even across a whole-second/fractional-second
// boundary, which the previous variable-width RFC3339Nano storage got wrong
// (a value like "...05.9Z" sorted before "...05Z").
func TestDueIMIPSubSecondOrdering(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u, _ := db.UpsertUserOnLogin(ctx, "sub-imip", "imip@example.com", "IMIP")

	// A whole-second "now" (no fractional digits under the old format).
	now := time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)

	enqueue := func(msgID string) int64 {
		id, err := db.EnqueueIMIP(ctx, &IMIPMessage{
			FromUserID: u.ID,
			ToAddress:  "to@example.com",
			Method:     "REQUEST",
			MessageID:  msgID,
			UID:        "uid-" + msgID,
			Body:       []byte("body"),
		})
		if err != nil {
			t.Fatalf("EnqueueIMIP %s: %v", msgID, err)
		}
		return id
	}

	// Due: next attempt 100ms before now (00:04.900).
	dueID := enqueue("due")
	if err := db.MarkIMIPRetry(ctx, dueID, now.Add(-100*time.Millisecond), "retry"); err != nil {
		t.Fatalf("mark due retry: %v", err)
	}
	// Not due: next attempt 900ms after now (00:05.900) - same whole second as
	// now, only the fraction differs. This is exactly the case the old lexical
	// comparison mis-ordered.
	notDueID := enqueue("notdue")
	if err := db.MarkIMIPRetry(ctx, notDueID, now.Add(900*time.Millisecond), "retry"); err != nil {
		t.Fatalf("mark not-due retry: %v", err)
	}

	got, err := db.DueIMIP(ctx, now, 10)
	if err != nil {
		t.Fatalf("DueIMIP: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("DueIMIP returned %d messages, want 1 (only the past-due one)", len(got))
	}
	if got[0].ID != dueID {
		t.Fatalf("DueIMIP returned id %d, want the past-due id %d", got[0].ID, dueID)
	}
}

// TestClaimDueIMIPLease proves a claimed message is reserved (not re-returned)
// until its lease expires, so a crash or a second drain cannot double-send it.
func TestClaimDueIMIPLease(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	u, _ := db.UpsertUserOnLogin(ctx, "sub-claim", "claim@example.com", "Claim")

	if _, err := db.EnqueueIMIP(ctx, &IMIPMessage{
		FromUserID: u.ID, ToAddress: "to@example.com", Method: "REQUEST",
		MessageID: "m1", UID: "uid-m1", Body: []byte("body"),
	}); err != nil {
		t.Fatalf("EnqueueIMIP: %v", err)
	}

	// EnqueueIMIP stamps next_attempt_at with the wall clock, so drain from a
	// point just after enqueue.
	now := time.Now().UTC().Add(time.Minute)

	// First claim reserves the message.
	first, err := db.ClaimDueIMIP(ctx, now, 10)
	if err != nil {
		t.Fatalf("ClaimDueIMIP: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("first claim returned %d, want 1", len(first))
	}

	// A second drain a moment later must NOT get it again (lease still held) —
	// this is what prevents the double-send DueIMIP allowed.
	again, err := db.ClaimDueIMIP(ctx, now.Add(30*time.Second), 10)
	if err != nil {
		t.Fatalf("ClaimDueIMIP (again): %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second claim returned %d, want 0 (lease held)", len(again))
	}

	// After the lease expires, a crashed send is reclaimed for retry.
	reclaimed, err := db.ClaimDueIMIP(ctx, now.Add(imipLease+time.Second), 10)
	if err != nil {
		t.Fatalf("ClaimDueIMIP (reclaim): %v", err)
	}
	if len(reclaimed) != 1 {
		t.Fatalf("post-lease claim returned %d, want 1 (reclaimed)", len(reclaimed))
	}

	// Once marked sent, it is never claimed again.
	if err := db.MarkIMIPSent(ctx, reclaimed[0].ID); err != nil {
		t.Fatalf("MarkIMIPSent: %v", err)
	}
	done, err := db.ClaimDueIMIP(ctx, now.Add(2*imipLease), 10)
	if err != nil {
		t.Fatalf("ClaimDueIMIP (after sent): %v", err)
	}
	if len(done) != 0 {
		t.Fatalf("claim after sent returned %d, want 0", len(done))
	}
}
