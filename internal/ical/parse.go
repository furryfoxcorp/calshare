package ical

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	goical "github.com/emersion/go-ical"
)

// Parse errors.
var (
	ErrNoComponent  = errors.New("ical: no VEVENT or VTODO component")
	ErrMixedTypes   = errors.New("ical: mixed component types in one resource")
	ErrMultipleUIDs = errors.New("ical: multiple UIDs in one resource")
)

// Decode decodes an iCalendar blob, converting any panic raised inside go-ical's
// decoder (some malformed content lines, e.g. a property with parameters but no
// colon, or an illegal character after a quoted param value, panic rather than
// error) into a returned error so a bad PUT body, a malicious email attachment,
// or a bad remote feed line cannot crash the process.
func Decode(blob []byte) (cal *goical.Calendar, err error) {
	defer func() {
		if r := recover(); r != nil {
			cal = nil
			err = fmt.Errorf("ical: decode: malformed input: %v", r)
		}
	}()
	return goical.NewDecoder(bytes.NewReader(blob)).Decode()
}

// Parse decodes an iCalendar blob into an Object and computes its denormalized
// fields. It enforces one resource = one component type = one UID, allowing
// RECURRENCE-ID overrides that share the master UID.
func Parse(blob []byte) (*Object, error) {
	cal, err := Decode(blob)
	if err != nil {
		return nil, fmt.Errorf("ical: decode: %w", err)
	}

	comps := timedComponents(cal)
	if len(comps) == 0 {
		return nil, ErrNoComponent
	}

	obj := &Object{Cal: cal}
	obj.ComponentType = comps[0].Name

	var master *goical.Component
	for _, c := range comps {
		if c.Name != obj.ComponentType {
			return nil, ErrMixedTypes
		}
		uid := textProp(c, "UID")
		if uid == "" {
			return nil, fmt.Errorf("ical: component missing UID")
		}
		if obj.UID == "" {
			obj.UID = uid
		} else if uid != obj.UID {
			return nil, ErrMultipleUIDs
		}
		if c.Props.Get("RRULE") != nil {
			obj.HasRRULE = true
		}
		if c.Props.Get("ATTENDEE") != nil || c.Props.Get("ORGANIZER") != nil {
			obj.HasScheduling = true
		}
		if c.Props.Get("RECURRENCE-ID") == nil && master == nil {
			master = c
		}
	}
	if master == nil {
		master = comps[0]
	}

	first, last := computeBounds(cal, comps, master)
	obj.First = first
	obj.Last = last
	return obj, nil
}

func textProp(c *goical.Component, name string) string {
	p := c.Props.Get(name)
	if p == nil {
		return ""
	}
	return p.Value
}

// startOf returns the start instant of a component (DTSTART, or DUE for a
// VTODO that has no DTSTART).
func startOf(cal *goical.Calendar, c *goical.Component) (time.Time, bool) {
	if t, ok, _ := propDateTime(cal, c, "DTSTART", time.UTC); ok {
		return t, true
	}
	if c.Name == CompTodo {
		if t, ok, _ := propDateTime(cal, c, "DUE", time.UTC); ok {
			return t, true
		}
	}
	return time.Time{}, false
}

// durationOf returns the component's span (end minus start). It honors DTEND,
// then DURATION (RFC 5545 3.6.1; DTEND and DURATION are mutually exclusive),
// then DUE for a VTODO. When none are present the span defaults to one day for
// a DATE-valued (all-day) DTSTART and to zero for a DATE-TIME DTSTART.
func durationOf(cal *goical.Calendar, c *goical.Component, start time.Time) time.Duration {
	if t, ok, _ := propDateTime(cal, c, "DTEND", time.UTC); ok {
		return t.Sub(start)
	}
	if d, ok := durationProp(c, "DURATION"); ok {
		return d
	}
	if c.Name == CompTodo {
		if t, ok, _ := propDateTime(cal, c, "DUE", time.UTC); ok {
			return t.Sub(start)
		}
	}
	// No explicit end: an all-day (DATE-valued) event defaults to one day; a
	// timed event ends at its start (zero span).
	if p := c.Props.Get("DTSTART"); p != nil && isDateValue(p) {
		return 24 * time.Hour
	}
	return 0
}

// isDateValue reports whether a property carries a DATE (not DATE-TIME) value.
func isDateValue(p *goical.Prop) bool {
	if strings.EqualFold(p.Params.Get("VALUE"), "DATE") {
		return true
	}
	return !strings.Contains(p.Value, "T")
}

// durationProp parses an RFC 5545 DURATION property value (e.g. PT2H, P1D,
// P1W, -PT30M). Years and months are not part of the iCalendar duration
// grammar and are rejected.
func durationProp(c *goical.Component, name string) (time.Duration, bool) {
	p := c.Props.Get(name)
	if p == nil {
		return 0, false
	}
	return parseICalDuration(p.Value)
}

func parseICalDuration(s string) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	neg := false
	switch s[0] {
	case '+':
		s = s[1:]
	case '-':
		neg = true
		s = s[1:]
	}
	if len(s) == 0 || s[0] != 'P' {
		return 0, false
	}
	s = s[1:]
	var d time.Duration
	inTime := false
	num := ""
	sawUnit := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == 'T' {
			inTime = true
			continue
		}
		if ch >= '0' && ch <= '9' {
			num += string(ch)
			continue
		}
		if num == "" {
			return 0, false
		}
		n, err := strconv.Atoi(num)
		if err != nil {
			return 0, false
		}
		num = ""
		sawUnit = true
		switch ch {
		case 'W':
			d += time.Duration(n) * 7 * 24 * time.Hour
		case 'D':
			d += time.Duration(n) * 24 * time.Hour
		case 'H':
			if !inTime {
				return 0, false
			}
			d += time.Duration(n) * time.Hour
		case 'M':
			if !inTime {
				return 0, false // months are not valid in an iCal duration
			}
			d += time.Duration(n) * time.Minute
		case 'S':
			if !inTime {
				return 0, false
			}
			d += time.Duration(n) * time.Second
		default:
			return 0, false
		}
	}
	if num != "" || !sawUnit {
		return 0, false
	}
	if neg {
		d = -d
	}
	return d, true
}

// override is a RECURRENCE-ID replacement: rid identifies the original
// instant being replaced, moved is the override's new start, and dur its span.
type override struct {
	rid   time.Time
	moved time.Time
	dur   time.Duration
}

// overridesOf collects the RECURRENCE-ID overrides among comps (all instants
// in UTC).
func overridesOf(cal *goical.Calendar, comps []*goical.Component, defaultLoc *time.Location) []override {
	var out []override
	for _, c := range comps {
		p := c.Props.Get("RECURRENCE-ID")
		if p == nil {
			continue
		}
		rid, ok, _ := propDateTime(cal, c, "RECURRENCE-ID", defaultLoc)
		if !ok {
			continue
		}
		s, ok := startOf(cal, c)
		if !ok {
			continue
		}
		out = append(out, override{rid: rid.UTC(), moved: s.UTC(), dur: durationOf(cal, c, s)})
	}
	return out
}

// computeBounds derives first and last occurrence (UTC) across the master and
// any overrides. last is nil for an unbounded recurring series.
func computeBounds(cal *goical.Calendar, comps []*goical.Component, master *goical.Component) (*time.Time, *time.Time) {
	masterStart, ok := startOf(cal, master)
	if !ok {
		return nil, nil
	}
	dur := durationOf(cal, master, masterStart)
	loc := masterStart.Location()
	ex := exdates(cal, master, loc)
	rd := rdates(cal, master, loc)
	rrule := textProp(master, "RRULE")
	overrides := overridesOf(cal, comps, loc)

	// First: the earliest non-excluded occurrence, honoring EXDATE (which may
	// drop the master instance) and lowered by any override moved earlier.
	firstUTC := masterStart.UTC()
	if fo, ok := firstOccurrence(masterStart, rrule, ex, rd); ok {
		firstUTC = fo.UTC()
	}
	for _, o := range overrides {
		if o.moved.Before(firstUTC) {
			firstUTC = o.moved
		}
	}
	first := &firstUTC

	if rrule != "" && !isBounded(rrule) {
		// Unbounded series: no last, even if an override moves an instance.
		return first, nil
	}

	var lastUTC time.Time
	if rrule != "" {
		lo, ok, err := lastOccurrence(masterStart, rrule, ex, rd)
		if err != nil || !ok {
			lastUTC = masterStart.Add(dur).UTC()
		} else {
			lastUTC = lo.Add(dur).UTC()
		}
	} else {
		// Non-recurring: the master instance, extended by any RDATE instant.
		lastUTC = masterStart.Add(dur).UTC()
		for _, r := range rd {
			if end := r.Add(dur).UTC(); end.After(lastUTC) {
				lastUTC = end
			}
		}
	}

	// A RECURRENCE-ID override that moves an instance later extends the series.
	for _, o := range overrides {
		if end := o.moved.Add(o.dur); end.After(lastUTC) {
			lastUTC = end
		}
	}
	return first, &lastUTC
}

// isBounded reports whether an RRULE value terminates (has COUNT or UNTIL).
func isBounded(rrule string) bool {
	up := strings.ToUpper(rrule)
	return strings.Contains(up, "COUNT=") || strings.Contains(up, "UNTIL=")
}

// master returns the master (non-RECURRENCE-ID) component, or the first.
func (o *Object) master() *goical.Component {
	comps := timedComponents(o.Cal)
	for _, c := range comps {
		if c.Props.Get("RECURRENCE-ID") == nil {
			return c
		}
	}
	if len(comps) > 0 {
		return comps[0]
	}
	return nil
}

// Duration returns the master component's span (end minus start), or zero.
func (o *Object) Duration() time.Duration {
	m := o.master()
	if m == nil {
		return 0
	}
	s, ok := startOf(o.Cal, m)
	if !ok {
		return 0
	}
	return durationOf(o.Cal, m, s)
}

// Transparent reports whether the event does not block time (TRANSP:TRANSPARENT).
func (o *Object) Transparent() bool {
	m := o.master()
	return m != nil && textProp(m, "TRANSP") == "TRANSPARENT"
}

// Class returns the normalized (upper-case) CLASS of the master component, or
// "" when unset. Per RFC 5545 the default is PUBLIC. Comparison is
// case-insensitive because the enumerated values are, and lenient clients emit
// mixed case.
func (o *Object) Class() string {
	m := o.master()
	if m == nil {
		return ""
	}
	return strings.ToUpper(strings.TrimSpace(textProp(m, "CLASS")))
}

// Private reports whether the event is marked private or confidential (either
// value restricts who may see the details).
func (o *Object) Private() bool {
	switch o.Class() {
	case "PRIVATE", "CONFIDENTIAL":
		return true
	}
	return false
}

// PrivateAnywhere reports whether the master or ANY instance component carries
// CLASS:PRIVATE. Recurrence instances may override the master's privacy, and
// an occurrence cannot be mapped back to its source component, so callers
// that expose per-time data (free/busy) hide the whole object rather than
// risk leaking a private instance's time.
func (o *Object) PrivateAnywhere() bool {
	if o.Class() == "PRIVATE" {
		return true
	}
	for _, c := range timedComponents(o.Cal) {
		if strings.ToUpper(strings.TrimSpace(textProp(c, "CLASS"))) == "PRIVATE" {
			return true
		}
	}
	return false
}

// Cancelled reports whether the event status is CANCELLED.
func (o *Object) Cancelled() bool {
	m := o.master()
	return m != nil && textProp(m, "STATUS") == "CANCELLED"
}

// Occurrences returns the start instants of the object within window,
// expanding any RRULE and RDATE on the master component and applying
// RECURRENCE-ID overrides (a moved instance is reported at its new time, the
// original instant is suppressed). Single instances return their start when it
// falls in the window.
//
// Occurrences keys on the occurrence START: an occurrence whose start is
// outside window is not returned even if its duration overlaps window. Callers
// that need overlap-correct results (free/busy, availability) should use
// OccurrencesOverlapping.
func (o *Object) Occurrences(window Range) ([]time.Time, error) {
	comps := timedComponents(o.Cal)
	master := o.master()
	if master == nil {
		return nil, nil
	}
	start, ok := startOf(o.Cal, master)
	if !ok {
		return nil, nil
	}
	loc := start.Location()
	rrule := textProp(master, "RRULE")
	ex := exdates(o.Cal, master, loc)
	rd := rdates(o.Cal, master, loc)

	occ, err := ExpandSeries(start, rrule, ex, rd, window)
	if err != nil {
		return nil, err
	}

	overrides := overridesOf(o.Cal, comps, loc)
	if len(overrides) == 0 {
		return occ, nil
	}

	// Suppress each overridden original instant, then add the moved instant
	// when it falls in the window.
	dropped := make(map[int64]bool, len(overrides))
	for _, ov := range overrides {
		dropped[ov.rid.Unix()] = true
	}
	out := make([]time.Time, 0, len(occ)+len(overrides))
	for _, t := range occ {
		if dropped[t.UTC().Unix()] {
			continue
		}
		out = append(out, t)
	}
	for _, ov := range overrides {
		if window.Contains(ov.moved) {
			out = append(out, ov.moved)
		}
	}
	sortTimes(out)
	// A moved override can land on an instant that also survives as a natural
	// occurrence (or two overrides can move onto the same slot); dedupe so an
	// instant is reported once.
	return dedupeTimes(out), nil
}

// OccurrencesOverlapping returns the start instants of every occurrence whose
// half-open span [start, start+Duration) overlaps window. Unlike Occurrences,
// which keys on the start alone, this catches an occurrence that begins before
// window but runs into it, which free/busy and availability computations need.
// The returned times are the occurrence starts (not clamped to window).
func (o *Object) OccurrencesOverlapping(window Range) ([]time.Time, error) {
	dur := o.Duration()
	// Widen the query start backward by the span so occurrences that begin
	// before window but overlap it are expanded, then filter by true overlap.
	wide := Range{Start: window.Start.Add(-dur), End: window.End}
	if dur < 0 {
		wide.Start = window.Start
	}
	occ, err := o.Occurrences(wide)
	if err != nil {
		return nil, err
	}
	out := make([]time.Time, 0, len(occ))
	for _, st := range occ {
		if dur == 0 {
			if window.Contains(st) {
				out = append(out, st)
			}
			continue
		}
		end := st.Add(dur)
		if st.Before(window.End) && end.After(window.Start) {
			out = append(out, st)
		}
	}
	return out, nil
}

func sortTimes(ts []time.Time) {
	for i := 1; i < len(ts); i++ {
		for j := i; j > 0 && ts[j].Before(ts[j-1]); j-- {
			ts[j], ts[j-1] = ts[j-1], ts[j]
		}
	}
}

// dedupeTimes removes consecutive equal instants from an already-sorted slice.
func dedupeTimes(sorted []time.Time) []time.Time {
	if len(sorted) < 2 {
		return sorted
	}
	out := sorted[:1]
	for _, t := range sorted[1:] {
		if !t.Equal(out[len(out)-1]) {
			out = append(out, t)
		}
	}
	return out
}
