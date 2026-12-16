package imip

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/furryfoxcorp/calshare/internal/storage"
)

// buildReplyICal renders a METHOD:REPLY body for one attendee with an explicit
// SEQUENCE and DTSTAMP, for exercising staleness handling.
func buildReplyICal(uid, attendee, partstat string, seq int, dtstamp string) string {
	return fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//c//EN\r\nMETHOD:REPLY\r\n"+
		"BEGIN:VEVENT\r\nUID:%s\r\nSEQUENCE:%d\r\nDTSTAMP:%s\r\nORGANIZER:mailto:owner@example.com\r\n"+
		"ATTENDEE;PARTSTAT=%s:mailto:%s\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
		uid, seq, dtstamp, partstat, attendee)
}

const storedInvite = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:meet-1\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260110T150000Z\r\nDTEND:20260110T160000Z\r\nSUMMARY:Planning\r\nORGANIZER:mailto:owner@example.com\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:guest@elsewhere.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

const replyICal = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//c//EN\r\nMETHOD:REPLY\r\nBEGIN:VEVENT\r\nUID:meet-1\r\nDTSTAMP:20260102T000000Z\r\nORGANIZER:mailto:owner@example.com\r\nATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@elsewhere.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestApplyReplyUpdatesPartstat(t *testing.T) {
	db, owner := newDB(t)
	ctx := context.Background()
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})
	obj, err := db.PutObject(ctx, cal.ID, "meet.ics", []byte(storedInvite))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertAttendeeState(ctx, &storage.AttendeeState{
		ObjectID: obj.ID, Email: "guest@elsewhere.com", Partstat: "NEEDS-ACTION",
	}); err != nil {
		t.Fatal(err)
	}

	raw := Build(Envelope{
		From:      "guest@elsewhere.com",
		To:        "replies@example.com",
		Subject:   "Re: Planning",
		MessageID: "<reply-1@elsewhere.com>",
		Method:    "REPLY",
		ICal:      []byte(replyICal),
		Date:      time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC),
	})

	outcome, uid, err := ApplyReply(ctx, db, raw)
	if err != nil {
		t.Fatalf("ApplyReply: %v", err)
	}
	if outcome != OutcomeApplied {
		t.Fatalf("outcome = %q, want applied", outcome)
	}
	if uid != "meet-1" {
		t.Errorf("uid = %q", uid)
	}

	states, _ := db.AttendeesForObject(ctx, obj.ID)
	if len(states) != 1 || states[0].Partstat != "ACCEPTED" {
		t.Fatalf("partstat not updated: %+v", states)
	}

	// The organizer should have a REPLY in their Inbox.
	inbox, _ := db.InboxForUser(ctx, owner.ID)
	if len(inbox) != 1 || inbox[0].Method != "REPLY" {
		t.Errorf("organizer inbox = %+v, want one REPLY", inbox)
	}
}

func TestApplyReplyNoMatch(t *testing.T) {
	db, _ := newDB(t)
	ctx := context.Background()
	raw := Build(Envelope{
		From: "guest@elsewhere.com", To: "replies@example.com", Subject: "Re: x",
		MessageID: "<r2@e.com>", Method: "REPLY", ICal: []byte(replyICal),
		Date: time.Now().UTC(),
	})
	outcome, _, err := ApplyReply(ctx, db, raw)
	if err != nil {
		t.Fatal(err)
	}
	if outcome != OutcomeNoMatch {
		t.Errorf("outcome = %q, want no_match (no such event)", outcome)
	}
}

// TestApplyReplyRejectsSpoofedFrom proves a REPLY whose RFC 5322 From does not
// match the ATTENDEE it claims to speak for is rejected without touching state.
func TestApplyReplyRejectsSpoofedFrom(t *testing.T) {
	db, _ := newDB(t)
	ctx := context.Background()
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: 1, DisplayName: "Home"})
	obj, err := db.PutObject(ctx, cal.ID, "meet.ics", []byte(storedInvite))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertAttendeeState(ctx, &storage.AttendeeState{
		ObjectID: obj.ID, Email: "guest@elsewhere.com", Partstat: "NEEDS-ACTION",
	}); err != nil {
		t.Fatal(err)
	}

	// From is an attacker, not the ATTENDEE (guest@elsewhere.com).
	raw := Build(Envelope{
		From: "attacker@evil.com", To: "replies@example.com", Subject: "Re: Planning",
		MessageID: "<spoof-1@evil.com>", Method: "REPLY", ICal: []byte(replyICal),
		Date: time.Now().UTC(),
	})

	outcome, _, err := ApplyReply(ctx, db, raw)
	if err != nil {
		t.Fatalf("ApplyReply: %v", err)
	}
	if outcome != OutcomeUnauthorized {
		t.Fatalf("outcome = %q, want unauthorized", outcome)
	}
	states, _ := db.AttendeesForObject(ctx, obj.ID)
	if len(states) != 1 || states[0].Partstat != "NEEDS-ACTION" {
		t.Fatalf("partstat must be unchanged after spoof: %+v", states)
	}
	// A matching From, by contrast, applies.
	ok := Build(Envelope{
		From: "guest@elsewhere.com", To: "replies@example.com", Subject: "Re: Planning",
		MessageID: "<ok-1@elsewhere.com>", Method: "REPLY", ICal: []byte(replyICal),
		Date: time.Now().UTC(),
	})
	if outcome, _, err := ApplyReply(ctx, db, ok); err != nil || outcome != OutcomeApplied {
		t.Fatalf("matching From: outcome=%q err=%v, want applied", outcome, err)
	}
}

// TestApplyReplyIgnoresStaleReply proves RFC 5546 3.2.3 staleness: a lower
// SEQUENCE is ignored, and for equal SEQUENCE a newer DTSTAMP supersedes.
func TestApplyReplyIgnoresStaleReply(t *testing.T) {
	db, _ := newDB(t)
	ctx := context.Background()
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: 1, DisplayName: "Home"})
	obj, err := db.PutObject(ctx, cal.ID, "meet.ics", []byte(storedInvite))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertAttendeeState(ctx, &storage.AttendeeState{
		ObjectID: obj.ID, Email: "guest@elsewhere.com", Partstat: "NEEDS-ACTION",
	}); err != nil {
		t.Fatal(err)
	}

	apply := func(msgID, ical string) string {
		raw := Build(Envelope{
			From: "guest@elsewhere.com", To: "replies@example.com", Subject: "Re: Planning",
			MessageID: msgID, Method: "REPLY", ICal: []byte(ical), Date: time.Now().UTC(),
		})
		outcome, _, err := ApplyReply(ctx, db, raw)
		if err != nil {
			t.Fatalf("ApplyReply %s: %v", msgID, err)
		}
		return outcome
	}
	partstat := func() string {
		states, _ := db.AttendeesForObject(ctx, obj.ID)
		return states[0].Partstat
	}

	// DECLINED at SEQUENCE 1 is applied.
	if o := apply("<r-seq1@e.com>", buildReplyICal("meet-1", "guest@elsewhere.com", "DECLINED", 1, "20260102T000000Z")); o != OutcomeApplied {
		t.Fatalf("SEQ1 DECLINED outcome = %q, want applied", o)
	}
	if got := partstat(); got != "DECLINED" {
		t.Fatalf("partstat = %q, want DECLINED", got)
	}

	// A delayed ACCEPTED at the older SEQUENCE 0 (even with a later DTSTAMP) is
	// stale and must be ignored.
	if o := apply("<r-seq0@e.com>", buildReplyICal("meet-1", "guest@elsewhere.com", "ACCEPTED", 0, "20260103T000000Z")); o != OutcomeStale {
		t.Fatalf("SEQ0 ACCEPTED outcome = %q, want stale", o)
	}
	if got := partstat(); got != "DECLINED" {
		t.Fatalf("stale reply changed partstat to %q, want DECLINED", got)
	}

	// ACCEPTED at the same SEQUENCE 1 with a newer DTSTAMP supersedes.
	if o := apply("<r-seq1b@e.com>", buildReplyICal("meet-1", "guest@elsewhere.com", "ACCEPTED", 1, "20260104T000000Z")); o != OutcomeApplied {
		t.Fatalf("SEQ1 newer ACCEPTED outcome = %q, want applied", o)
	}
	if got := partstat(); got != "ACCEPTED" {
		t.Fatalf("partstat = %q, want ACCEPTED", got)
	}
}

// TestApplyReplyDistinctInboxPerAttendee proves two attendees replying for one
// UID produce two distinct organizer-inbox objects rather than overwriting.
func TestApplyReplyDistinctInboxPerAttendee(t *testing.T) {
	db, owner := newDB(t)
	ctx := context.Background()
	invite := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:meet-1\r\n" +
		"DTSTAMP:20260101T000000Z\r\nDTSTART:20260110T150000Z\r\nDTEND:20260110T160000Z\r\nSUMMARY:Planning\r\n" +
		"ORGANIZER:mailto:owner@example.com\r\n" +
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:guest@elsewhere.com\r\n" +
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:other@elsewhere.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})
	obj, err := db.PutObject(ctx, cal.ID, "meet.ics", []byte(invite))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []string{"guest@elsewhere.com", "other@elsewhere.com"} {
		if err := db.UpsertAttendeeState(ctx, &storage.AttendeeState{
			ObjectID: obj.ID, Email: e, Partstat: "NEEDS-ACTION",
		}); err != nil {
			t.Fatal(err)
		}
	}

	for i, e := range []string{"guest@elsewhere.com", "other@elsewhere.com"} {
		raw := Build(Envelope{
			From: e, To: "replies@example.com", Subject: "Re: Planning",
			MessageID: fmt.Sprintf("<r-%d@e.com>", i), Method: "REPLY",
			ICal: []byte(buildReplyICal("meet-1", e, "ACCEPTED", 0, "20260102T000000Z")),
			Date: time.Now().UTC(),
		})
		if o, _, err := ApplyReply(ctx, db, raw); err != nil || o != OutcomeApplied {
			t.Fatalf("reply from %s: outcome=%q err=%v", e, o, err)
		}
	}

	inbox, _ := db.InboxForUser(ctx, owner.ID)
	if len(inbox) != 2 {
		t.Fatalf("organizer inbox has %d objects, want 2 (one per attendee): %+v", len(inbox), inbox)
	}
}

func TestApplyReplyMaliciousAttachmentDoesNotPanic(t *testing.T) {
	// A crafted attachment can make go-ical's decoder panic. ApplyReply must
	// report malformed, not take the process down.
	db, _ := newDB(t)
	raw := Build(Envelope{
		From:      "guest@elsewhere.com",
		To:        "replies@example.com",
		Subject:   "Re: Planning",
		MessageID: "<reply-panic@example.com>",
		Method:    "REPLY",
		ICal:      []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REPLY\r\nBEGIN:VEVENT\r\nUID:meet-1\r\nATTENDEE;CN=\"x\"Y:mailto:guest@elsewhere.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"),
		Date:      time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC),
	})
	outcome, _, err := ApplyReply(context.Background(), db, raw)
	if err != nil {
		t.Fatalf("ApplyReply returned error: %v", err)
	}
	if outcome != OutcomeMalformed {
		t.Errorf("outcome = %q, want malformed", outcome)
	}
}

func TestApplyReplyPicksMatchingAttendee(t *testing.T) {
	// Outlook-style clients echo every attendee in a REPLY; the replying
	// attendee's line may not come first. The reply must be matched by the
	// verified From address, not by property position.
	db, owner := newDB(t)
	ctx := context.Background()
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: owner.ID, DisplayName: "Home"})
	twoAttendees := strings.Replace(storedInvite,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:guest@elsewhere.com",
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:guest@elsewhere.com\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:zoe@example.com", 1)
	obj, err := db.PutObject(ctx, cal.ID, "meet.ics", []byte(twoAttendees))
	if err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{"guest@elsewhere.com", "zoe@example.com"} {
		if err := db.UpsertAttendeeState(ctx, &storage.AttendeeState{
			ObjectID: obj.ID, Email: email, Partstat: "NEEDS-ACTION",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// The REPLY echoes both attendees (guest's line first) but is sent by zoe,
	// who declines.
	replyBody := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//c//EN\r\nMETHOD:REPLY\r\nBEGIN:VEVENT\r\nUID:meet-1\r\nSEQUENCE:0\r\nDTSTAMP:20260102T000000Z\r\nORGANIZER:mailto:owner@example.com\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:guest@elsewhere.com\r\nATTENDEE;PARTSTAT=DECLINED:mailto:zoe@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	raw := Build(Envelope{
		From:      "zoe@example.com",
		To:        "replies@example.com",
		Subject:   "Re: Planning",
		MessageID: "<reply-zoe@example.com>",
		Method:    "REPLY",
		ICal:      []byte(replyBody),
		Date:      time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC),
	})
	outcome, _, err := ApplyReply(ctx, db, raw)
	if err != nil {
		t.Fatalf("ApplyReply: %v", err)
	}
	if outcome != OutcomeApplied {
		t.Fatalf("outcome = %q, want applied", outcome)
	}
	states, _ := db.AttendeesForObject(ctx, obj.ID)
	for _, st := range states {
		switch st.Email {
		case "zoe@example.com":
			if st.Partstat != "DECLINED" {
				t.Errorf("zoe partstat = %q, want DECLINED", st.Partstat)
			}
		case "guest@elsewhere.com":
			if st.Partstat != "NEEDS-ACTION" {
				t.Errorf("guest partstat = %q, want untouched NEEDS-ACTION", st.Partstat)
			}
		}
	}
}

func TestTextSummaryStripsNewlines(t *testing.T) {
	// Property values arrive from the decoder in escaped form, but the text
	// part must never carry raw CR/LF from event data: headerSafe keeps the
	// summary on one line even if an unescaped value ever reaches it.
	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:x\r\nDTSTAMP:20260101T000000Z\r\nSUMMARY:Line1\\nLine2\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	got := textSummary(Envelope{From: "o@example.com", Method: "REQUEST", ICal: []byte(ics)})
	eventLine := ""
	for _, line := range strings.Split(got, "\r\n") {
		if strings.HasPrefix(line, "Event: ") {
			eventLine = line
		}
	}
	if eventLine != "Event: Line1\\nLine2" {
		t.Errorf("summary must stay on one escaped line, got %q", eventLine)
	}
	// No forged extra lines beyond the fixed template (greeting, blank, event
	// line, blank, footer — five CRLFs; no DTSTART so no "When" line).
	if n := strings.Count(got, "\r\n"); n != 5 {
		t.Errorf("unexpected line count %d — summary forged a line:\n%q", n, got)
	}
}
