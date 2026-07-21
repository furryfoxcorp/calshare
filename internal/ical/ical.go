// Package ical wraps github.com/emersion/go-ical with the parsing, emitting,
// recurrence expansion, and filtering this server needs. It holds no HTTP or
// storage concerns.
package ical

import (
	"strconv"
	"strings"
	"time"

	goical "github.com/emersion/go-ical"
)

// resolveTZID resolves a TZID parameter to a *time.Location. It prefers the
// IANA database; when that fails (Outlook or other non-IANA zone names) it
// falls back to an in-file VTIMEZONE component with a matching TZID, deriving
// the offset in effect around approxVal. It returns nil when the zone is truly
// unknown, so callers fall back to their default location.
func resolveTZID(cal *goical.Calendar, tzid, approxVal string) *time.Location {
	if tzid == "" {
		return nil
	}
	if l, err := time.LoadLocation(tzid); err == nil {
		return l
	}
	if cal == nil {
		return nil
	}
	vtz := findVTIMEZONE(cal, tzid)
	if vtz == nil {
		return nil
	}
	approx := approxNaiveTime(approxVal)
	if off, ok := offsetFromVTIMEZONE(vtz, approx); ok {
		return time.FixedZone(tzid, off)
	}
	return nil
}

// findVTIMEZONE returns the calendar's VTIMEZONE child whose TZID matches, or nil.
func findVTIMEZONE(cal *goical.Calendar, tzid string) *goical.Component {
	for _, c := range cal.Children {
		if c.Name == "VTIMEZONE" {
			if id := c.Props.Get("TZID"); id != nil && id.Value == tzid {
				return c
			}
		}
	}
	return nil
}

// approxNaiveTime parses a date or date-time value as a naive instant (in UTC)
// for the purpose of comparing against VTIMEZONE wall-clock onset dates. A zero
// time is returned when the value cannot be parsed.
func approxNaiveTime(val string) time.Time {
	val = strings.TrimSuffix(val, "Z")
	if t, err := time.ParseInLocation("20060102T150405", val, time.UTC); err == nil {
		return t
	}
	if len(val) >= 8 {
		if t, err := time.ParseInLocation("20060102", val[:8], time.UTC); err == nil {
			return t
		}
	}
	return time.Time{}
}

// offsetFromVTIMEZONE evaluates an in-file VTIMEZONE and returns the seconds
// east of UTC (TZOFFSETTO) of the subcomponent whose most recent onset is at or
// before approx. When no onset precedes approx (or approx is zero) it falls
// back to the first subcomponent's offset.
func offsetFromVTIMEZONE(vtz *goical.Component, approx time.Time) (int, bool) {
	var (
		best      *goical.Component
		bestOnset time.Time
		found     bool
		firstSub  *goical.Component
	)
	for _, sub := range vtz.Children {
		if sub.Name != "STANDARD" && sub.Name != "DAYLIGHT" {
			continue
		}
		if firstSub == nil {
			firstSub = sub
		}
		onset, ok := latestOnset(sub, approx)
		if !ok {
			continue
		}
		if !found || onset.After(bestOnset) {
			found = true
			bestOnset = onset
			best = sub
		}
	}
	if best == nil {
		best = firstSub
	}
	if best == nil {
		return 0, false
	}
	return parseOffset(textProp(best, "TZOFFSETTO"))
}

// latestOnset returns the most recent onset (wall-clock, treated as UTC) of a
// VTIMEZONE subcomponent at or before approx, expanding its RRULE if present.
func latestOnset(sub *goical.Component, approx time.Time) (time.Time, bool) {
	ds := textProp(sub, "DTSTART")
	if ds == "" {
		return time.Time{}, false
	}
	dstart, err := time.ParseInLocation("20060102T150405", strings.TrimSuffix(ds, "Z"), time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	if approx.IsZero() {
		return dstart, true
	}
	rr := textProp(sub, "RRULE")
	if rr == "" {
		if dstart.After(approx) {
			return time.Time{}, false
		}
		return dstart, true
	}
	occ, err := ExpandRRULE(dstart, rr, nil, Range{Start: dstart.Add(-time.Second), End: approx.Add(time.Second)})
	if err != nil || len(occ) == 0 {
		if dstart.After(approx) {
			return time.Time{}, false
		}
		return dstart, true
	}
	return occ[len(occ)-1], true
}

// parseOffset parses a UTC-OFFSET value (+HHMM, -HHMM or +HHMMSS) into seconds
// east of UTC.
func parseOffset(v string) (int, bool) {
	v = strings.TrimSpace(v)
	if len(v) < 5 || (v[0] != '+' && v[0] != '-') {
		return 0, false
	}
	sign := 1
	if v[0] == '-' {
		sign = -1
	}
	digits := v[1:]
	if len(digits) != 4 && len(digits) != 6 {
		return 0, false
	}
	h, err1 := strconv.Atoi(digits[0:2])
	m, err2 := strconv.Atoi(digits[2:4])
	if err1 != nil || err2 != nil {
		return 0, false
	}
	s := 0
	if len(digits) == 6 {
		var err3 error
		s, err3 = strconv.Atoi(digits[4:6])
		if err3 != nil {
			return 0, false
		}
	}
	return sign * (h*3600 + m*60 + s), true
}

// Component type names we store.
const (
	CompEvent = "VEVENT"
	CompTodo  = "VTODO"
)

// Object is a parsed iCalendar resource: one logical VEVENT or VTODO (its
// master plus any RECURRENCE-ID overrides), all sharing a UID.
type Object struct {
	Cal           *goical.Calendar
	UID           string
	ComponentType string
	HasRRULE      bool
	HasScheduling bool
	First         *time.Time // earliest occurrence start, UTC; nil if undatable
	Last          *time.Time // latest occurrence end, UTC; nil if unbounded
}

// timed components are VEVENT and VTODO children of the calendar.
func timedComponents(cal *goical.Calendar) []*goical.Component {
	var out []*goical.Component
	for _, c := range cal.Children {
		if c.Name == CompEvent || c.Name == CompTodo {
			out = append(out, c)
		}
	}
	return out
}

// propDateTime reads a date or date-time property, honoring an explicit TZID
// parameter (IANA or, failing that, an in-file VTIMEZONE), a trailing Z for
// UTC, and a VALUE=DATE form. defaultLoc is used when the value carries no zone
// information. The second return is false when the property is absent.
func propDateTime(cal *goical.Calendar, c *goical.Component, name string, defaultLoc *time.Location) (time.Time, bool, error) {
	p := c.Props.Get(name)
	if p == nil {
		return time.Time{}, false, nil
	}
	val := p.Value
	if val == "" {
		return time.Time{}, false, nil
	}

	// Date-only value, e.g. 20260105.
	if !strings.Contains(val, "T") {
		t, err := time.ParseInLocation("20060102", val, locOrUTC(defaultLoc))
		return t, err == nil, err
	}

	// UTC, e.g. 20260105T090000Z.
	if strings.HasSuffix(val, "Z") {
		t, err := time.ParseInLocation("20060102T150405Z", val, time.UTC)
		return t, err == nil, err
	}

	// Floating or TZID-qualified local time.
	loc := defaultLoc
	if tzid := p.Params.Get("TZID"); tzid != "" {
		if l := resolveTZID(cal, tzid, val); l != nil {
			loc = l
		}
	}
	t, err := time.ParseInLocation("20060102T150405", val, locOrUTC(loc))
	return t, err == nil, err
}

func locOrUTC(l *time.Location) *time.Location {
	if l == nil {
		return time.UTC
	}
	return l
}

// exdates reads EXDATE properties (possibly multiple, possibly comma-joined)
// from a component.
func exdates(cal *goical.Calendar, c *goical.Component, defaultLoc *time.Location) []time.Time {
	return dateList(cal, c, "EXDATE", defaultLoc)
}

// rdates reads RDATE properties (possibly multiple, possibly comma-joined)
// from a component. PERIOD-valued RDATEs use only the start instant.
func rdates(cal *goical.Calendar, c *goical.Component, defaultLoc *time.Location) []time.Time {
	return dateList(cal, c, "RDATE", defaultLoc)
}

func dateList(cal *goical.Calendar, c *goical.Component, name string, defaultLoc *time.Location) []time.Time {
	var out []time.Time
	for _, p := range c.Props[name] {
		loc := defaultLoc
		if tzid := p.Params.Get("TZID"); tzid != "" {
			if l := resolveTZID(cal, tzid, p.Value); l != nil {
				loc = l
			}
		}
		for _, raw := range strings.Split(p.Value, ",") {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			// An RDATE may be a PERIOD ("start/end" or "start/duration"); use
			// the start.
			if slash := strings.IndexByte(raw, '/'); slash >= 0 {
				raw = raw[:slash]
			}
			var (
				t   time.Time
				err error
			)
			switch {
			case !strings.Contains(raw, "T"):
				t, err = time.ParseInLocation("20060102", raw, locOrUTC(loc))
			case strings.HasSuffix(raw, "Z"):
				t, err = time.ParseInLocation("20060102T150405Z", raw, time.UTC)
			default:
				t, err = time.ParseInLocation("20060102T150405", raw, locOrUTC(loc))
			}
			if err == nil {
				out = append(out, t)
			}
		}
	}
	return out
}
