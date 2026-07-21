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
