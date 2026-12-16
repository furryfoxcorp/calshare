package caldav

import (
	"path"
	"strings"
)

// homeSetName is the single path segment under a principal that holds the
// user's calendar collections.
const homeSetName = "calendars"

// seg returns one path segment RAW (unescaped). go-webdav stores the returned
// Path in a url.URL and escapes it exactly once when it marshals the href, so
// pre-escaping here would double-encode (for example "my event.ics" would go on
// the wire as "my%2520event.ics"). Callers hand seg the decoded value and let
// go-webdav do the single round of percent-encoding.
func seg(s string) string { return s }

// principalPath returns the user principal URL, for example
// "/dav/owner@example.com/".
func (b *Backend) principalPath(email string) string {
	return b.prefix + "/" + seg(email) + "/"
}

// homeSetPath returns the calendar home set URL, for example
// "/dav/owner@example.com/calendars/".
func (b *Backend) homeSetPath(email string) string {
	return b.prefix + "/" + seg(email) + "/" + homeSetName + "/"
}

// calendarPath returns a calendar collection URL (no trailing slash, matching
// go-webdav's convention), for example
// "/dav/owner@example.com/calendars/<slug>".
func (b *Backend) calendarPath(email, slug string) string {
	return b.prefix + "/" + seg(email) + "/" + homeSetName + "/" + seg(slug)
}

// objectPath returns a calendar object URL, for example
// "/dav/owner@example.com/calendars/<slug>/<name>".
func (b *Backend) objectPath(email, slug, name string) string {
	return b.calendarPath(email, slug) + "/" + seg(name)
}

// parsed holds the components extracted from a request path.
type parsed struct {
	email  string
	slug   string
	object string // the trailing object name, for example "uid.ics"
}

// parsePath splits a request path into its principal email, calendar slug, and
// object name. Absent components are empty strings. A path that does not fit
// the served shapes — principal (<email>), calendar collection
// (<email>/calendars/<slug>), or object (<email>/calendars/<slug>/<name>) —
// parses to an empty result so downstream lookups 404 instead of silently
// resolving a different resource.
func (b *Backend) parsePath(p string) parsed {
	p = path.Clean(p)
	p = strings.TrimPrefix(p, b.prefix)
	p = strings.Trim(p, "/")
	if p == "" {
		return parsed{}
	}
	parts := strings.Split(p, "/")
	if len(parts) == 1 {
		return parsed{email: parts[0]}
	}
	if len(parts) > 4 || parts[1] != homeSetName {
		return parsed{}
	}
	var out parsed
	out.email = parts[0]
	if len(parts) >= 3 {
		out.slug = parts[2]
	}
	if len(parts) >= 4 {
		out.object = parts[3]
	}
	return out
}
