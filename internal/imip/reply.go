package imip

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strconv"
	"strings"

	goical "github.com/emersion/go-ical"

	"github.com/furryfoxcorp/calshare/internal/ical"
	"github.com/furryfoxcorp/calshare/internal/storage"
)

// Outcomes recorded for inbound messages.
const (
	OutcomeApplied      = "applied"
	OutcomeNoMatch      = "no_match"
	OutcomeMalformed    = "malformed"
	OutcomeDuplicate    = "duplicate"
	OutcomeUnauthorized = "unauthorized" // From does not match the ATTENDEE
	OutcomeStale        = "stale"        // superseded by an already-applied reply
)

// ApplyReply parses a raw RFC 5322 message, finds an iTIP REPLY, and updates
// the matching event's attendee state. It returns the outcome and the event
// UID (when found). It is the testable core of the IMAP receiver.
//
// Error contract: a non-nil error means a transient or internal failure — the
// message was NOT applied and the receiver must leave it unretired for a
// retry. Terminal parse outcomes (malformed, no_match, unauthorized, stale)
// always come back with a nil error, because retrying the same message cannot
// change them.
func ApplyReply(ctx context.Context, db *storage.DB, raw []byte) (outcome, uid string, err error) {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return OutcomeMalformed, "", nil
	}
	calBytes, err := findCalendarPart(msg.Header.Get("Content-Type"), msg.Body)
	if err != nil || calBytes == nil {
		return OutcomeMalformed, "", nil
	}

	cal, err := ical.Decode(calBytes)
	if err != nil {
		return OutcomeMalformed, "", nil
	}
	method := ""
	if p := cal.Props.Get("METHOD"); p != nil {
		method = strings.ToUpper(p.Value)
	}
	if method != "REPLY" {
		return OutcomeMalformed, "", nil
	}

	var event *goical.Component
	for _, c := range cal.Children {
		if c.Name == ical.CompEvent {
			event = c
			break
		}
	}
	if event == nil {
		return OutcomeMalformed, "", nil
	}
	if p := event.Props.Get("UID"); p != nil {
		uid = p.Value
	}
	if uid == "" {
		return OutcomeMalformed, "", nil
	}

	// Attendee-spoofing guard: the RFC 5322 From address must match the
	// ATTENDEE whose PARTSTAT this REPLY changes. Without this check anyone who
	// knows a UID plus an attendee address could email a forged REPLY and flip that
	// attendee's status. This binding is best-effort — the From header is itself
	// forgeable without DKIM/SPF verification, which is out of scope here — but
	// tying the envelope sender to the iTIP ATTENDEE is what RFC 6047/6638
	// receivers are expected to do and defeats the trivial spoof.
	fromAddr := mailtoAddr(msg.Header.Get("From"))
	if a, perr := mail.ParseAddress(msg.Header.Get("From")); perr == nil {
		fromAddr = mailtoAddr(a.Address)
	}
	if fromAddr == "" {
		return OutcomeUnauthorized, uid, nil
	}
	if len(event.Props["ATTENDEE"]) == 0 {
		return OutcomeMalformed, uid, nil
	}

	// The replying attendee carries the new PARTSTAT. Clients that echo every
	// attendee (Outlook does) may list a different line first, so select the
	// ATTENDEE whose address matches the verified From rather than the first
	// one — otherwise the legitimate replying attendee is rejected.
	var partstat string
	matched := false
	for _, p := range event.Props["ATTENDEE"] {
		if mailtoAddr(p.Value) != fromAddr {
			continue
		}
		matched = true
		if p.Params != nil {
			partstat = p.Params.Get("PARTSTAT")
		}
		break
	}
	if !matched {
		return OutcomeUnauthorized, uid, nil
	}
	if partstat == "" {
		return OutcomeMalformed, uid, nil
	}
	email := fromAddr

	// Staleness inputs (RFC 5546 3.2.3): a lower SEQUENCE, or an equal SEQUENCE
	// with an older-or-equal DTSTAMP, must be ignored.
	seq := 0
	if p := event.Props.Get("SEQUENCE"); p != nil {
		if n, cerr := strconv.Atoi(strings.TrimSpace(p.Value)); cerr == nil {
			seq = n
		}
	}
	dtstamp := ""
	if p := event.Props.Get("DTSTAMP"); p != nil {
		dtstamp = strings.TrimSpace(p.Value)
	}

	// Match the reply to the organizer's own copy of the event. The same UID may
	// exist in several calendars (e.g. a local attendee also stores a copy);
	// binding by the body's ORGANIZER ensures we update the organizer's object,
	// not an arbitrary lowest-id one. Fall back to a UID-only match when the
	// ORGANIZER is absent or not a local user.
	organizer := ""
	if p := event.Props.Get("ORGANIZER"); p != nil {
		organizer = mailtoAddr(p.Value)
	}
	var obj *storage.Object
	if organizer != "" {
		obj, err = db.ObjectByUIDForOrganizer(ctx, uid, organizer)
	}
	if obj == nil {
		obj, err = db.ObjectByUIDAny(ctx, uid)
	}
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return OutcomeNoMatch, uid, nil
		}
		// Transient failure: report it so the receiver leaves the message
		// unretired and the reply is retried on the next poll.
		return "", uid, err
	}
	if obj == nil {
		return OutcomeNoMatch, uid, nil
	}
	applied, err := db.UpdateAttendeePartstatFromReply(ctx, obj.ID, email, partstat, "2.0", seq, dtstamp)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			// No such attendee on the event is still a "no match" for our purposes.
			return OutcomeNoMatch, uid, nil
		}
		return "", uid, err
	}
	if !applied {
		// A newer reply for this attendee was already applied; ignore this one
		// and do not deposit it in the organizer's Inbox.
		return OutcomeStale, uid, nil
	}

	// Deposit the REPLY into the organizer's Inbox so their client sees it. The
	// href includes the attendee address so replies from different attendees for
	// the same UID do not overwrite each other (CreateInboxObject upserts on
	// (user_id, href)).
	if ownerID, oerr := db.CalendarOwner(ctx, obj.CalendarID); oerr == nil {
		_ = db.CreateInboxObject(ctx, &storage.InboxObject{
			UserID:      ownerID,
			Href:        sanitizeHref(uid) + "-" + sanitizeHref(email) + "-reply.ics",
			ETag:        ical.ETag(calBytes),
			Blob:        calBytes,
			Method:      "REPLY",
			UID:         uid,
			OriginEmail: email,
		})
	}
	return OutcomeApplied, uid, nil
}

// findCalendarPart walks a MIME body (recursing through multipart containers)
// and returns the first text/calendar part, decoded per its transfer encoding.
func findCalendarPart(contentType string, body io.Reader) ([]byte, error) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		mr := multipart.NewReader(body, params["boundary"])
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			found, err := findCalendarPart(part.Header.Get("Content-Type"), decodePart(part))
			if err == nil && found != nil {
				return found, nil
			}
		}
		return nil, nil
	}
	if mediaType == "text/calendar" {
		return io.ReadAll(body)
	}
	return nil, nil
}

// decodePart wraps a MIME part reader to decode its Content-Transfer-Encoding.
func decodePart(part *multipart.Part) io.Reader {
	switch strings.ToLower(part.Header.Get("Content-Transfer-Encoding")) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, part)
	case "quoted-printable":
		return quotedprintable.NewReader(part)
	default:
		return part
	}
}

func mailtoAddr(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 7 && strings.EqualFold(v[:7], "mailto:") {
		v = v[7:]
	}
	return strings.ToLower(strings.TrimSpace(v))
}

func sanitizeHref(uid string) string {
	var b strings.Builder
	for _, r := range uid {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "reply"
	}
	return b.String()
}
