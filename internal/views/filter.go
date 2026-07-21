package views

import (
	"strings"

	goical "github.com/emersion/go-ical"

	"github.com/furryfoxcorp/calshare/internal/ical"
)

// Apply produces a new calendar containing only the VEVENTs from src that pass
// the view's include flags, with each event's fields rewritten per the
// resolved rules. VTODOs are dropped, VALARMs are stripped unless kept, and
// VTIMEZONEs are regenerated for the surviving events.
func Apply(src *goical.Calendar, s Spec) (*goical.Calendar, error) {
	rules := s.effectiveRules()
	out := goical.NewCalendar()
	out.Props.SetText("VERSION", "2.0")
	out.Props.SetText("PRODID", "-//furryfoxcorp//calshare//EN")

	// Group VEVENTs by UID so a recurring master and its RECURRENCE-ID
	// overrides are filtered together.
	order := []string{}
	groups := map[string][]*goical.Component{}
	for _, child := range src.Children {
		if child.Name != ical.CompEvent {
			continue // drop VTODO and any source VTIMEZONE; we regenerate zones
		}
		uid := propValue(child, "UID")
		if _, seen := groups[uid]; !seen {
			order = append(order, uid)
		}
		groups[uid] = append(groups[uid], child)
	}

	for _, uid := range order {
		out.Children = append(out.Children, filterSeries(groups[uid], rules, s)...)
	}

	if err := ical.BundleTimezones(out); err != nil {
		return nil, err
	}
	return out, nil
}

// filterSeries applies the view to one UID's components (a master plus any
// RECURRENCE-ID overrides), implementing the recurrence-under-filters rules:
// failed override instances become EXDATEs on the master, and surviving
// overrides of an excluded master are promoted to standalone events.
func filterSeries(comps []*goical.Component, rules map[string]Rule, s Spec) []*goical.Component {
	var master *goical.Component
	var overrides []*goical.Component
	for _, c := range comps {
		if c.Props.Get("RECURRENCE-ID") == nil && master == nil {
			master = c
		} else if c.Props.Get("RECURRENCE-ID") != nil {
			overrides = append(overrides, c)
		}
	}

	// No recurring master: filter each surviving component independently.
	if master == nil || master.Props.Get("RRULE") == nil {
		var out []*goical.Component
		for _, c := range comps {
			if !dropByFlags(c, s) {
				out = append(out, filterEvent(c, rulesFor(c, rules), s.busyLabel()))
			}
		}
		return out
	}

	if !dropByFlags(master, s) {
		// Master is included. Keep it; reconcile overrides.
		kept := filterEvent(master, rulesFor(master, rules), s.busyLabel())
		var out []*goical.Component
		for _, ov := range overrides {
			if dropByFlags(ov, s) {
				addExdate(kept, ov) // hide this instance
			} else {
				out = append(out, filterEvent(ov, rulesFor(ov, rules), s.busyLabel()))
			}
		}
		return append([]*goical.Component{kept}, out...)
	}

	// Master is excluded. Promote any surviving override to a standalone event.
	var out []*goical.Component
	for _, ov := range overrides {
		if dropByFlags(ov, s) {
			continue
		}
		promoted := filterEvent(ov, rulesFor(ov, rules), s.busyLabel())
		rid := propValue(ov, "RECURRENCE-ID")
		delete(promoted.Props, "RECURRENCE-ID")
		delete(promoted.Props, "RRULE")
		uid := propValue(ov, "UID")
		promoted.Props["UID"] = []goical.Prop{{Name: "UID", Value: uid + "-" + sanitizeID(rid)}}
		out = append(out, promoted)
	}
	return out
}

// addExdate appends an EXDATE to the master that excludes the occurrence named
// by the override's RECURRENCE-ID. An RRULE-expanding client matches EXDATE to
// occurrences by absolute instant, so the EXDATE must denote the SAME instant
// as the RECURRENCE-ID: we copy the RECURRENCE-ID's own value together with its
// own value-type parameters (TZID or VALUE=DATE). Stamping the master's TZID
// onto a UTC ("...Z") RECURRENCE-ID would emit a malformed value that names the
// wrong instant, leaving the excluded (often private) instance still visible.
func addExdate(master, override *goical.Component) {
	rid := override.Props.Get("RECURRENCE-ID")
	if rid == nil {
		return
	}
	ex := goical.Prop{Name: "EXDATE", Value: rid.Value}
	// Preserve only the value-type params that define the instant. RANGE and
	// other RECURRENCE-ID-specific params are not valid on EXDATE.
	if rid.Params != nil {
		for _, k := range []string{"TZID", "VALUE"} {
			if v := rid.Params.Get(k); v != "" {
				if ex.Params == nil {
					ex.Params = goical.Params{}
				}
				ex.Params[k] = []string{v}
			}
		}
	}
	master.Props["EXDATE"] = append(master.Props["EXDATE"], ex)
}

func sanitizeID(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			out = append(out, r)
		default:
			out = append(out, '-')
		}
	}
	return string(out)
}

func propValue(c *goical.Component, name string) string {
	if p := c.Props.Get(name); p != nil {
		return p.Value
	}
	return ""
}

// enumValue returns an enumerated property value normalized to upper case, so
// comparisons against RFC tokens are case-insensitive (lenient clients emit
// mixed case).
func enumValue(c *goical.Component, name string) string {
	return strings.ToUpper(strings.TrimSpace(propValue(c, name)))
}

// confidential reports whether an event is CLASS:CONFIDENTIAL, which (per RFC
// 5545 3.8.1.3) may expose its time but never its details.
func confidential(c *goical.Component) bool {
	return enumValue(c, "CLASS") == "CONFIDENTIAL"
}

// dropByFlags reports whether an event should be excluded by the view's
// include flags.
func dropByFlags(c *goical.Component, s Spec) bool {
	switch enumValue(c, "CLASS") {
	case "PRIVATE", "CONFIDENTIAL":
		if !s.IncludePrivate {
			return true
		}
	}
	switch enumValue(c, "STATUS") {
	case "CANCELLED":
		if !s.IncludeCancelled {
			return true
		}
	case "TENTATIVE":
		if !s.IncludeTentative {
			return true
		}
	}
	if enumValue(c, "TRANSP") == "TRANSPARENT" && !s.IncludeTransparent {
		return true
	}
	return false
}

// rulesFor returns the field rules to apply to one component: a CONFIDENTIAL
// event is always reduced to time-only (the busy preset), overriding a fuller
// preset, so its details never leak even when the view includes private events.
func rulesFor(c *goical.Component, base map[string]Rule) map[string]Rule {
	if confidential(c) {
		return PresetRules(PresetBusy)
	}
	return base
}

// structuralProps are the timing and identity properties that define the
// event and are always preserved regardless of preset. Everything not in this
// set and not explicitly kept by a field rule is stripped, so unknown and X-*
// properties (for example Outlook's X-ALT-DESC, which carries the full
// description) can never leak through a privacy view.
var structuralProps = map[string]bool{
	"UID": true, "DTSTART": true, "DTEND": true, "DURATION": true,
	"RRULE": true, "RDATE": true, "EXDATE": true, "RECURRENCE-ID": true,
}

// filterEvent returns a copy of the event with field rules applied. The policy
// is default-strip: a property is emitted only if it is structural or a field
// rule keeps (or replaces) it.
func filterEvent(src *goical.Component, rules map[string]Rule, busyLabel string) *goical.Component {
	dst := goical.NewComponent(ical.CompEvent)

	for name, props := range src.Props {
		rule, managed := rules[name]
		switch {
		case managed && rule == Keep:
			dst.Props[name] = copyProps(props)
		case managed && rule == Replace:
			if name == "SUMMARY" {
				dst.Props.SetText("SUMMARY", busyLabel)
			} else {
				dst.Props[name] = copyProps(props)
			}
		case managed && rule == Strip:
			// omit
		case structuralProps[name]:
			dst.Props[name] = copyProps(props)
		default:
			// Unknown or X-* property: strip by default to avoid leaks.
		}
	}

	// If the preset replaces SUMMARY but the source had none, still label it.
	if rules["SUMMARY"] == Replace && dst.Props.Get("SUMMARY") == nil {
		dst.Props.SetText("SUMMARY", busyLabel)
	}

	// Copy child components, honoring the VALARM rule. A kept VALARM has its
	// own descriptive sub-properties stripped so they cannot leak details.
	for _, sub := range src.Children {
		if sub.Name == "VALARM" {
			if rules["VALARM"] == Strip {
				continue
			}
			dst.Children = append(dst.Children, sanitizeAlarm(sub))
			continue
		}
		dst.Children = append(dst.Children, sub)
	}
	return dst
}

// sanitizeAlarm returns a copy of a VALARM with descriptive fields removed,
// keeping only the mechanics (ACTION, TRIGGER, DURATION, REPEAT).
func sanitizeAlarm(src *goical.Component) *goical.Component {
	keep := map[string]bool{"ACTION": true, "TRIGGER": true, "DURATION": true, "REPEAT": true}
	dst := goical.NewComponent("VALARM")
	for name, props := range src.Props {
		if keep[name] {
			dst.Props[name] = copyProps(props)
		}
	}
	return dst
}

func copyProps(in []goical.Prop) []goical.Prop {
	out := make([]goical.Prop, len(in))
	for i, p := range in {
		cp := goical.Prop{Name: p.Name, Value: p.Value}
		if p.Params != nil {
			cp.Params = make(goical.Params, len(p.Params))
			for k, v := range p.Params {
				vv := make([]string, len(v))
				copy(vv, v)
				cp.Params[k] = vv
			}
		}
		out[i] = cp
	}
	return out
}
