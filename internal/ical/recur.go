// Package ical wraps github.com/emersion/go-ical with the parsing, emitting,
// recurrence expansion, and filtering this server needs. It holds no HTTP or
// storage concerns.
package ical

import (
	"time"

	"github.com/teambition/rrule-go"
)

// Range is a half-open time window [Start, End).
type Range struct {
	Start, End time.Time
}

// Contains reports whether t falls in [Start, End).
func (r Range) Contains(t time.Time) bool {
	return !t.Before(r.Start) && t.Before(r.End)
}

// ExpandRRULE returns the start instants of a recurring series within window.
// dtstart is the series start (carrying its own location), rruleProp is the
// RRULE value without the "RRULE:" prefix (for example
// "FREQ=WEEKLY;COUNT=5"), and exdates lists instants to exclude. The result
// is sorted ascending.
//
// It is a convenience wrapper over ExpandSeries with no RDATE instants.
func ExpandRRULE(dtstart time.Time, rruleProp string, exdates []time.Time, window Range) ([]time.Time, error) {
	return ExpandSeries(dtstart, rruleProp, exdates, nil, window)
}

// buildSet assembles an rrule.Set from an optional RRULE, explicit RDATE
// instants, and EXDATE exclusions. When rruleProp is empty the series has no
// recurrence rule, so dtstart itself is added as an RDATE (the single master
// instance) alongside any explicit RDATEs.
func buildSet(dtstart time.Time, rruleProp string, exdates, rdates []time.Time) (*rrule.Set, error) {
	set := &rrule.Set{}
	set.DTStart(dtstart)
	if rruleProp != "" {
		// Parse in the series' own location so a floating UNTIL (one without a
		// trailing Z, which real clients emit for zoned events) resolves in that
		// zone rather than UTC, which would clip the last occurrences.
		opt, err := rrule.StrToROptionInLocation(rruleProp, dtstart.Location())
		if err != nil {
			return nil, err
		}
		opt.Dtstart = dtstart
		r, err := rrule.NewRRule(*opt)
		if err != nil {
			return nil, err
		}
		set.RRule(r)
	} else {
		// Without an RRULE the master DTSTART is itself an occurrence.
		set.RDate(dtstart)
	}
	for _, rd := range rdates {
		set.RDate(rd)
	}
	for _, ex := range exdates {
		set.ExDate(ex)
	}
	return set, nil
}

// ExpandSeries expands a recurrence set that may combine an RRULE (rruleProp,
// which may be empty), explicit RDATE instants, and EXDATE exclusions, and
// returns the start instants within window, sorted ascending. When rruleProp
// is empty the master dtstart is included as an occurrence along with any
// RDATEs.
func ExpandSeries(dtstart time.Time, rruleProp string, exdates, rdates []time.Time, window Range) ([]time.Time, error) {
	set, err := buildSet(dtstart, rruleProp, exdates, rdates)
	if err != nil {
		return nil, err
	}

	// Between is inclusive on both ends; our Range is half-open, so filter the
	// upper bound out below.
	occ := set.Between(window.Start, window.End, true)
	out := make([]time.Time, 0, len(occ))
	for _, t := range occ {
		if window.Contains(t) {
			out = append(out, t)
		}
	}
	return out, nil
}

// maxSeriesInstances caps how many occurrences are walked when locating the
// last instant of a bounded series. It bounds CPU and memory for pathological
// high-frequency rules (e.g. FREQ=SECONDLY;COUNT=50000000 or
// FREQ=HOURLY;UNTIL=99991231T000000Z), which would otherwise enumerate millions
// of instants on every Parse. A realistic bounded series is far smaller; one
// larger than the cap has its computed Last clipped to the cap'th instance,
// which is acceptable for such abusive input.
const maxSeriesInstances = 100000

// lastOccurrence returns the final instant of a series, honoring RRULE, RDATE,
// and EXDATE, by walking the recurrence iterator (ascending) up to
// maxSeriesInstances steps. It is intended for bounded series (COUNT/UNTIL);
// the cap guarantees termination and bounds work even for a bounded-but-huge
// rule. The bool is false when the series yields no occurrence.
func lastOccurrence(dtstart time.Time, rruleProp string, exdates, rdates []time.Time) (time.Time, bool, error) {
	set, err := buildSet(dtstart, rruleProp, exdates, rdates)
	if err != nil {
		return time.Time{}, false, err
	}
	next := set.Iterator()
	var last time.Time
	found := false
	for i := 0; i < maxSeriesInstances; i++ {
		t, ok := next()
		if !ok {
			break
		}
		last = t
		found = true
	}
	return last, found, nil
}

// firstOccurrence returns the earliest occurrence of the series at or after
// dtstart, honoring EXDATE exclusions and RDATE additions. The bool is false
// when the series has no resolvable occurrence.
func firstOccurrence(dtstart time.Time, rruleProp string, exdates, rdates []time.Time) (time.Time, bool) {
	set, err := buildSet(dtstart, rruleProp, exdates, rdates)
	if err != nil {
		return time.Time{}, false
	}
	t := set.After(dtstart.Add(-time.Second), true)
	if t.IsZero() {
		return time.Time{}, false
	}
	return t, true
}
