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

// masterClass returns the normalized CLASS of the calendar's master component
// (the first VEVENT/VTODO without a RECURRENCE-ID), or "" when unset.
func masterClass(cal *goical.Calendar) string {
	var first *goical.Component
	for _, c := range cal.Children {
		if c.Name != ical.CompEvent && c.Name != ical.CompTodo {
			continue
		}
		if first == nil {
			first = c
		}
		if c.Props.Get("RECURRENCE-ID") == nil {
			return classOf(c)
		}
	}
	if first != nil {
		return classOf(first)
	}
	return ""
}

func classOf(c *goical.Component) string {
	p := c.Props.Get("CLASS")
	if p == nil {
		return ""
	}
	return strings.ToUpper(strings.TrimSpace(p.Value))
}

// redactToBusy returns a copy of cal in which every VEVENT/VTODO is reduced to
// its structural timing/identity properties plus a generic busy SUMMARY, and
// VALARMs are dropped. VTIMEZONE subcomponents are preserved so the retained
// times still resolve. Used to serve a CLASS:CONFIDENTIAL object to a viewer
// who may see that the time is busy but not the details.
func redactToBusy(cal *goical.Calendar) *goical.Calendar {
	out := goical.NewCalendar()
	for name, props := range cal.Props {
		out.Props[name] = props
	}
	for _, child := range cal.Children {
		switch child.Name {
		case ical.CompEvent, ical.CompTodo:
			red := goical.NewComponent(child.Name)
			for pname, props := range child.Props {
				if redactStructuralProps[strings.ToUpper(pname)] {
					red.Props[pname] = props
				}
			}
			red.Props.SetText("SUMMARY", busyLabel)
			// Drop VALARM and any other subcomponents; they can carry detail.
			out.Children = append(out.Children, red)
		case "VTIMEZONE":
			out.Children = append(out.Children, child)
		default:
			out.Children = append(out.Children, child)
		}
	}
	return out
}

// redactForViewer decides whether a stored object is visible to a viewer at the
// given access level, and returns the calendar body to serve. Owners and
// read-write sharees see everything unchanged. A read-only sharee does not see
// CLASS:PRIVATE events at all (keep=false), and sees CLASS:CONFIDENTIAL events
// reduced to an opaque busy block (RFC 5545 3.8.1.3).
func redactForViewer(cal *goical.Calendar, level string) (keep bool, out *goical.Calendar) {
	if level != storage.AccessRead {
		return true, cal
	}
	switch masterClass(cal) {
	case "PRIVATE":
		return false, nil
	case "CONFIDENTIAL":
		return true, redactToBusy(cal)
	default:
		return true, cal
	}
}
