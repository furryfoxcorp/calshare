package caldav

import (
	"strings"

	goical "github.com/emersion/go-ical"

	"github.com/furryfoxcorp/calshare/internal/ical"
	"github.com/furryfoxcorp/calshare/internal/storage"
)

// busyLabel is the SUMMARY substituted into a CONFIDENTIAL event when it is
// reduced to an opaque busy block for a read-only sharee.
const busyLabel = "Busy"

// redactStructuralProps are the timing and identity properties kept when a
// CONFIDENTIAL component is reduced to a busy block. Everything else (SUMMARY,
// DESCRIPTION, LOCATION, ATTENDEE, ORGANIZER, X-*, ...) is stripped so no
// detail leaks. Mirrors the privacy view's structural set.
var redactStructuralProps = map[string]bool{
	"UID": true, "DTSTART": true, "DTEND": true, "DUE": true, "DURATION": true,
	"RRULE": true, "RDATE": true, "EXDATE": true, "RECURRENCE-ID": true,
	"DTSTAMP": true, "SEQUENCE": true, "TRANSP": true, "STATUS": true, "CLASS": true,
}

// masterComponent returns the calendar's master component: the first
// VEVENT/VTODO without a RECURRENCE-ID, or the first VEVENT/VTODO when every
// component is an override, or nil when the calendar holds none.
func masterComponent(cal *goical.Calendar) *goical.Component {
	var first *goical.Component
	for _, c := range cal.Children {
		if c.Name != ical.CompEvent && c.Name != ical.CompTodo {
			continue
		}
		if first == nil {
			first = c
		}
		if c.Props.Get("RECURRENCE-ID") == nil {
			return c
		}
	}
	return first
}

func classOf(c *goical.Component) string {
	if c == nil {
		return ""
	}
	p := c.Props.Get("CLASS")
	if p == nil {
		return ""
	}
	return strings.ToUpper(strings.TrimSpace(p.Value))
}

// effectiveClass returns a component's own CLASS when set, else the master's.
// Recurrence instances may override the master's privacy (views/filter.go
// honors per-instance CLASS the same way), so a read-only sharee must not see
// details an instance marks private just because the master is public.
func effectiveClass(comp, master *goical.Component) string {
	if c := classOf(comp); c != "" {
		return c
	}
	return classOf(master)
}

// redactComponent returns a copy of a VEVENT/VTODO reduced to its structural
// timing/identity properties plus a generic busy SUMMARY. VALARM subcomponents
// are dropped; they can carry detail.
func redactComponent(comp *goical.Component) *goical.Component {
	red := goical.NewComponent(comp.Name)
	for pname, props := range comp.Props {
		if redactStructuralProps[strings.ToUpper(pname)] {
			red.Props[pname] = props
		}
	}
	red.Props.SetText("SUMMARY", busyLabel)
	return red
}

// redactForViewer decides whether a stored object is visible to a viewer at the
// given access level, and returns the calendar body to serve. Owners and
// read-write sharees see everything unchanged. A read-only sharee has the
// effective CLASS (own, else the master's) applied per component: PRIVATE
// components are dropped entirely and CONFIDENTIAL components are reduced to
// opaque busy blocks (RFC 5545 3.8.1.3). The object is kept when at least one
// component survives; a calendar whose every component is private yields
// keep=false.
func redactForViewer(cal *goical.Calendar, level string) (keep bool, out *goical.Calendar) {
	if level != storage.AccessRead {
		return true, cal
	}
	master := masterComponent(cal)
	out = goical.NewCalendar()
	for name, props := range cal.Props {
		out.Props[name] = props
	}
	survived := false
	for _, child := range cal.Children {
		switch child.Name {
		case ical.CompEvent, ical.CompTodo:
			switch effectiveClass(child, master) {
			case "PRIVATE":
				continue
			case "CONFIDENTIAL":
				out.Children = append(out.Children, redactComponent(child))
			default:
				out.Children = append(out.Children, child)
			}
			survived = true
		default:
			// VTIMEZONE and other containers carry no event detail.
			out.Children = append(out.Children, child)
		}
	}
	if !survived {
		return false, nil
	}
	return true, out
}
