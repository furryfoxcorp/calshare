package ical

import (
	"strings"
	"testing"
	"time"
)

// Item 1: fixed-offset zones must sample the offset at a current instant, not
// the Unix epoch, so historical offsets are not emitted.
func TestVTIMEZONEFixedOffsetIsCurrent(t *testing.T) {
	cases := map[string]string{
		"Asia/Singapore":     "+0800",
		"Pacific/Kiritimati": "+1400",
	}
	for name, want := range cases {
		vtz, err := vtimezoneFor(name)
		if err != nil {
			t.Fatalf("vtimezoneFor(%s): %v", name, err)
		}
		got := ""
		for _, sub := range vtz.Children {
			if sub.Name == "STANDARD" {
				got = textProp(sub, "TZOFFSETTO")
			}
		}
		if got != want {
			t.Errorf("%s TZOFFSETTO = %q, want %q", name, got, want)
		}
	}
}

// Item 2: a zone that abolished DST must not emit an active (unbounded)
// DAYLIGHT rule that would misresolve future events.
func TestVTIMEZONEAbolishedDSTHasNoDaylight(t *testing.T) {
	vtz, err := vtimezoneFor("America/Mexico_City")
	if err != nil {
		t.Fatalf("vtimezoneFor: %v", err)
	}
	for _, sub := range vtz.Children {
		if sub.Name == "DAYLIGHT" {
			t.Errorf("America/Mexico_City emitted a DAYLIGHT subcomponent; DST was abolished")
		}
	}
	// And the standard offset in effect for summer 2026 is -06:00.
	for _, sub := range vtz.Children {
		if sub.Name == "STANDARD" {
			if got := textProp(sub, "TZOFFSETTO"); got != "-0600" {
				t.Errorf("Mexico_City STANDARD TZOFFSETTO = %q, want -0600", got)
			}
		}
	}
}

// Item 3: DURATION must be honored when DTEND is absent.
func TestDurationHonored(t *testing.T) {
	body := "BEGIN:VEVENT\r\nUID:dur\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDURATION:PT2H\r\nSUMMARY:Dur\r\nEND:VEVENT\r\n"
	obj, err := Parse(wrap(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	wantEnd := time.Date(2026, 1, 5, 11, 0, 0, 0, time.UTC)
	if obj.Last == nil || !obj.Last.Equal(wantEnd) {
		t.Errorf("Last = %v, want %v", obj.Last, wantEnd)
	}
	if obj.Duration() != 2*time.Hour {
		t.Errorf("Duration = %v, want 2h", obj.Duration())
	}
}

// Item 4: an all-day (VALUE=DATE) event with no end defaults to one day.
func TestAllDayDefaultsToOneDay(t *testing.T) {
	body := "BEGIN:VEVENT\r\nUID:allday\r\nDTSTAMP:20260101T000000Z\r\nDTSTART;VALUE=DATE:20260105\r\nSUMMARY:Holiday\r\nEND:VEVENT\r\n"
	obj, err := Parse(wrap(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	wantFirst := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	wantLast := time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC)
	if obj.First == nil || !obj.First.Equal(wantFirst) {
		t.Errorf("First = %v, want %v", obj.First, wantFirst)
	}
	if obj.Last == nil || !obj.Last.Equal(wantLast) {
		t.Errorf("Last = %v, want %v (one-day span)", obj.Last, wantLast)
	}
}

// Item 5: RDATE must surface an extra instance and extend Last.
func TestRDATEExtendsAndOccurs(t *testing.T) {
	body := "BEGIN:VEVENT\r\nUID:rd\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T100000Z\r\nRDATE:20260110T090000Z\r\nSUMMARY:WithRDATE\r\nEND:VEVENT\r\n"
	obj, err := Parse(wrap(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	wantLast := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	if obj.Last == nil || !obj.Last.Equal(wantLast) {
		t.Errorf("Last = %v, want %v", obj.Last, wantLast)
	}
	w := Range{Start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)}
	occ, err := obj.Occurrences(w)
	if err != nil {
		t.Fatalf("Occurrences: %v", err)
	}
	if len(occ) != 2 {
		t.Fatalf("got %d occurrences, want 2 (DTSTART + RDATE)", len(occ))
	}
	if !occ[1].Equal(time.Date(2026, 1, 10, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("RDATE occurrence = %v, want 2026-01-10T09:00Z", occ[1])
	}
}

// Item 6: a malformed content line must yield an error, not a panic.
func TestParseMalformedLineReturnsError(t *testing.T) {
	blob := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:x\r\nDTSTART;TZID=Foo\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	_, err := Parse(blob)
	if err == nil {
		t.Fatal("expected an error for a malformed content line, got nil")
	}
	// Canonicalize is a sibling decode entrypoint and must also be guarded.
	if _, _, cerr := Canonicalize(blob); cerr == nil {
		t.Fatal("expected Canonicalize to return an error for malformed input")
	}
}

// Item 7: a non-IANA TZID must resolve from an in-file VTIMEZONE.
func TestCustomTZIDResolvesFromInFileVTIMEZONE(t *testing.T) {
	vtimezone := "BEGIN:VTIMEZONE\r\nTZID:Custom/Foo\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:-0500\r\nTZOFFSETTO:-0500\r\nTZNAME:CUST\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n"
	event := "BEGIN:VEVENT\r\nUID:custz\r\nDTSTAMP:20260101T000000Z\r\nDTSTART;TZID=Custom/Foo:20260105T090000\r\nDTEND;TZID=Custom/Foo:20260105T100000\r\nSUMMARY:Custom\r\nEND:VEVENT\r\n"
	obj, err := Parse(wrap(vtimezone + event))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := time.Date(2026, 1, 5, 14, 0, 0, 0, time.UTC) // 09:00 -05:00
	if obj.First == nil || !obj.First.Equal(want) {
		t.Errorf("First = %v, want %v", obj.First, want)
	}
}

// Item 8: a RECURRENCE-ID override must extend Last and be reported by
// Occurrences in place of the original instant.
func TestRecurrenceOverrideAppliedToRRULE(t *testing.T) {
	master := "BEGIN:VEVENT\r\nUID:ov\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T100000Z\r\nRRULE:FREQ=WEEKLY;COUNT=3\r\nSUMMARY:Series\r\nEND:VEVENT\r\n"
	over := "BEGIN:VEVENT\r\nUID:ov\r\nDTSTAMP:20260101T000000Z\r\nRECURRENCE-ID:20260112T090000Z\r\nDTSTART:20260201T090000Z\r\nDTEND:20260201T100000Z\r\nSUMMARY:Moved\r\nEND:VEVENT\r\n"
	obj, err := Parse(wrap(master + over))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	wantLast := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	if obj.Last == nil || !obj.Last.Equal(wantLast) {
		t.Errorf("Last = %v, want %v (override moved instance later)", obj.Last, wantLast)
	}
	w := Range{Start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)}
	occ, err := obj.Occurrences(w)
	if err != nil {
		t.Fatalf("Occurrences: %v", err)
	}
	moved := time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC)
	orig := time.Date(2026, 1, 12, 9, 0, 0, 0, time.UTC)
	var sawMoved, sawOrig bool
	for _, o := range occ {
		if o.Equal(moved) {
			sawMoved = true
		}
		if o.Equal(orig) {
			sawOrig = true
		}
	}
	if !sawMoved {
		t.Error("Occurrences did not report the moved instance")
	}
	if sawOrig {
		t.Error("Occurrences still reports the original (overridden) instance")
	}
}

// Item 9: overlap-correct occurrences catch an event that starts before the
// window but runs into it.
func TestOccurrencesOverlapping(t *testing.T) {
	body := "BEGIN:VEVENT\r\nUID:ovl\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T120000Z\r\nSUMMARY:Long\r\nEND:VEVENT\r\n"
	obj, err := Parse(wrap(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	w := Range{Start: time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC), End: time.Date(2026, 1, 5, 11, 0, 0, 0, time.UTC)}
	// Occurrences keys on start and drops it.
	if occ, _ := obj.Occurrences(w); len(occ) != 0 {
		t.Errorf("Occurrences returned %d, want 0 (start outside window)", len(occ))
	}
	occ, err := obj.OccurrencesOverlapping(w)
	if err != nil {
		t.Fatalf("OccurrencesOverlapping: %v", err)
	}
	if len(occ) != 1 {
		t.Fatalf("OccurrencesOverlapping returned %d, want 1", len(occ))
	}
	if !occ[0].Equal(time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("overlap occurrence = %v, want 09:00Z", occ[0])
	}
}

// Item 10: First must reflect the earliest non-excluded occurrence.
func TestFirstSkipsExcludedFirst(t *testing.T) {
	body := "BEGIN:VEVENT\r\nUID:exf\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T100000Z\r\nRRULE:FREQ=WEEKLY;COUNT=3\r\nEXDATE:20260105T090000Z\r\nSUMMARY:SkipFirst\r\nEND:VEVENT\r\n"
	obj, err := Parse(wrap(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := time.Date(2026, 1, 12, 9, 0, 0, 0, time.UTC)
	if obj.First == nil || !obj.First.Equal(want) {
		t.Errorf("First = %v, want %v (first instance was EXDATEd)", obj.First, want)
	}
}

// Item 11: a bounded series longer than 100 years must compute its true Last.
func TestBoundedSeriesOver100Years(t *testing.T) {
	body := "BEGIN:VEVENT\r\nUID:long\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T100000Z\r\nRRULE:FREQ=YEARLY;COUNT=150\r\nSUMMARY:Annual\r\nEND:VEVENT\r\n"
	obj, err := Parse(wrap(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if obj.Last == nil {
		t.Fatal("bounded series must have a Last")
	}
	// 2026 + 149 = 2175.
	want := time.Date(2175, 1, 5, 10, 0, 0, 0, time.UTC)
	if !obj.Last.Equal(want) {
		t.Errorf("Last = %v, want %v (must not be clipped at 100 years)", obj.Last, want)
	}
}

// Regression: a bounded but pathologically high-frequency series must not
// enumerate to exhaustion when computing Last. Before the cap, a bounded
// FREQ=MINUTELY/SECONDLY (or DAILY;UNTIL=9999) rule walked millions of instants
// on every Parse. With the cap it returns promptly and still yields a Last.
func TestBoundedHighFrequencySeriesDoesNotHang(t *testing.T) {
	// FREQ=SECONDLY;COUNT=50000000 terminates on its own but is enormous; the
	// iterator cap must bound the work. Parse must finish quickly.
	body := "BEGIN:VEVENT\r\nUID:huge\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T090100Z\r\nRRULE:FREQ=SECONDLY;COUNT=50000000\r\nSUMMARY:Flood\r\nEND:VEVENT\r\n"
	done := make(chan struct{})
	var obj *Object
	var err error
	go func() {
		obj, err = Parse(wrap(body))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Parse did not complete within 10s; series enumeration is unbounded")
	}
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if obj.Last == nil {
		t.Fatal("bounded series must have a Last")
	}
}

// Regression: an override that moves an instance onto another instance's slot
// must not double-count that instant in Occurrences.
func TestOccurrencesNoDoubleCountOnMovedOverride(t *testing.T) {
	// Weekly Mon 09:00 for 3 weeks (Jan 5, 12, 19). An override for the Jan 5
	// instance moves it to Jan 12 09:00 — the same slot as the natural Jan 12
	// occurrence. Jan 12 must appear once, not twice.
	body := "BEGIN:VEVENT\r\nUID:dc\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T100000Z\r\nRRULE:FREQ=WEEKLY;COUNT=3\r\nSUMMARY:Weekly\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:dc\r\nDTSTAMP:20260101T000000Z\r\nRECURRENCE-ID:20260105T090000Z\r\nDTSTART:20260112T090000Z\r\nDTEND:20260112T100000Z\r\nSUMMARY:Moved\r\nEND:VEVENT\r\n"
	obj, err := Parse(wrap(body))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	w := Range{Start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)}
	occ, err := obj.Occurrences(w)
	if err != nil {
		t.Fatalf("Occurrences: %v", err)
	}
	jan12 := time.Date(2026, 1, 12, 9, 0, 0, 0, time.UTC)
	count := 0
	for _, o := range occ {
		if o.UTC().Equal(jan12) {
			count++
		}
	}
	if count != 1 {
		t.Errorf("Jan 12 appears %d times, want 1 (occurrences: %v)", count, occ)
	}
	// Series is Jan 12 (moved), Jan 12 (natural, deduped), Jan 19 → 2 distinct.
	if len(occ) != 2 {
		t.Errorf("got %d occurrences, want 2 distinct instants: %v", len(occ), occ)
	}
}

// Guard against accidental doc-comment regressions for item 12.
func TestCanonicalizeDocDoesNotClaimFolding(t *testing.T) {
	// This is a behavioral sanity check: Canonicalize must not fold, so a long
	// line stays on one physical line.
	long := strings.Repeat("A", 400)
	body := "BEGIN:VEVENT\r\nUID:c\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDESCRIPTION:" + long + "\r\nEND:VEVENT\r\n"
	out, _, err := Canonicalize(wrap(body))
	if err != nil {
		t.Fatalf("Canonicalize: %v", err)
	}
	folded := false
	for _, line := range strings.Split(string(out), "\r\n") {
		if strings.HasPrefix(line, " ") {
			folded = true
		}
	}
	if folded {
		t.Error("Canonicalize folded lines; doc comment says it does not")
	}
}
