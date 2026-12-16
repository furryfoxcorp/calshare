package caldav

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/furryfoxcorp/calshare/internal/storage"
)

const testEmail = "owner@example.com"
const testPass = "device-pass-123456"

type fixture struct {
	srv  *Server
	db   *storage.DB
	user *storage.User
	cal  *storage.Calendar
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dav.sqlite")
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	u, err := db.UpsertUserOnLogin(ctx, "sub", testEmail, "Owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateAppPassword(ctx, u.ID, "Mac", testPass); err != nil {
		t.Fatal(err)
	}
	cal, err := db.CreateCalendar(ctx, &storage.Calendar{UserID: u.ID, DisplayName: "Home", SupportsVTODO: true})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{srv: NewServer(db, "/dav", false, nil), db: db, user: u, cal: cal}
}

func (f *fixture) do(t *testing.T, method, path, body string, headers map[string]string) *http.Response {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	req.SetBasicAuth(testEmail, testPass)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	return w.Result()
}

func body(t *testing.T, res *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return string(b)
}

func eventICS(uid string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//c//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T100000Z\r\nSUMMARY:Standup\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

// classifiedICS builds an event with a CLASS and secret detail fields, used to
// verify privacy redaction. class may be "" (public), "PRIVATE", or
// "CONFIDENTIAL".
func classifiedICS(uid, class string) string {
	classLine := ""
	if class != "" {
		classLine = "CLASS:" + class + "\r\n"
	}
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//c//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T100000Z\r\n" +
		classLine +
		"SUMMARY:SUMMARY-" + uid + "\r\nDESCRIPTION:DESC-" + uid + "\r\nLOCATION:LOC-" + uid + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

func TestUnauthenticated(t *testing.T) {
	f := newFixture(t)
	req := httptest.NewRequest("PROPFIND", "/dav/", nil)
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	res := w.Result()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", res.StatusCode)
	}
	if !strings.HasPrefix(res.Header.Get("WWW-Authenticate"), "Basic") {
		t.Error("missing Basic challenge")
	}
}

func TestPropFindRootPrincipal(t *testing.T) {
	f := newFixture(t)
	pf := `<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:current-user-principal/></d:prop></d:propfind>`
	res := f.do(t, "PROPFIND", "/dav/", pf, map[string]string{"Depth": "0", "Content-Type": "application/xml"})
	got := body(t, res)
	if !strings.Contains(got, "/dav/"+testEmail+"/") {
		t.Errorf("principal path not in response:\n%s", got)
	}
}

func TestPropFindHomeSetListsCalendars(t *testing.T) {
	f := newFixture(t)
	pf := `<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:displayname/><d:resourcetype/></d:prop></d:propfind>`
	res := f.do(t, "PROPFIND", "/dav/"+testEmail+"/calendars/", pf, map[string]string{"Depth": "1", "Content-Type": "application/xml"})
	got := body(t, res)
	if !strings.Contains(got, f.cal.Slug) {
		t.Errorf("calendar slug %q not listed:\n%s", f.cal.Slug, got)
	}
	if !strings.Contains(got, "Home") {
		t.Error("calendar display name not listed")
	}
}

func TestPutGetDeleteRoundtrip(t *testing.T) {
	f := newFixture(t)
	objPath := "/dav/" + testEmail + "/calendars/" + f.cal.Slug + "/ev1.ics"

	put := f.do(t, "PUT", objPath, eventICS("ev1"), map[string]string{"Content-Type": "text/calendar"})
	if put.StatusCode != http.StatusCreated && put.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT status = %d, body=%s", put.StatusCode, body(t, put))
	}

	get := f.do(t, "GET", objPath, "", nil)
	if get.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d", get.StatusCode)
	}
	gotBody := body(t, get)
	if !strings.Contains(gotBody, "UID:ev1") {
		t.Errorf("GET body missing event:\n%s", gotBody)
	}
	if get.Header.Get("ETag") == "" {
		t.Error("GET missing ETag")
	}

	del := f.do(t, "DELETE", objPath, "", nil)
	if del.StatusCode != http.StatusNoContent && del.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status = %d", del.StatusCode)
	}
	get2 := f.do(t, "GET", objPath, "", nil)
	if get2.StatusCode != http.StatusNotFound {
		t.Errorf("GET after delete = %d, want 404", get2.StatusCode)
	}
}

func TestIfNoneMatchConflict(t *testing.T) {
	f := newFixture(t)
	objPath := "/dav/" + testEmail + "/calendars/" + f.cal.Slug + "/ev2.ics"
	f.do(t, "PUT", objPath, eventICS("ev2"), map[string]string{"Content-Type": "text/calendar"})

	res := f.do(t, "PUT", objPath, eventICS("ev2"), map[string]string{
		"Content-Type":  "text/calendar",
		"If-None-Match": "*",
	})
	if res.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("status = %d, want 412", res.StatusCode)
	}
}

func TestIfMatchPut(t *testing.T) {
	f := newFixture(t)
	objPath := "/dav/" + testEmail + "/calendars/" + f.cal.Slug + "/ifm.ics"

	put := f.do(t, "PUT", objPath, eventICS("ifm"), map[string]string{"Content-Type": "text/calendar"})
	if put.StatusCode != http.StatusCreated && put.StatusCode != http.StatusNoContent {
		t.Fatalf("initial PUT = %d", put.StatusCode)
	}
	get := f.do(t, "GET", objPath, "", nil)
	etag := get.Header.Get("ETag")
	body(t, get)
	if etag == "" {
		t.Fatal("no ETag to condition on")
	}

	// Stale ETag must be rejected with 412 (atomic compare-and-swap).
	stale := f.do(t, "PUT", objPath, eventICS("ifm"), map[string]string{
		"Content-Type": "text/calendar",
		"If-Match":     `"stale-etag"`,
	})
	if stale.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match PUT = %d, want 412", stale.StatusCode)
	}

	// Current ETag succeeds.
	ok := f.do(t, "PUT", objPath, eventICS("ifm"), map[string]string{
		"Content-Type": "text/calendar",
		"If-Match":     etag,
	})
	if ok.StatusCode != http.StatusCreated && ok.StatusCode != http.StatusNoContent {
		t.Fatalf("matching If-Match PUT = %d, want 201/204, body=%s", ok.StatusCode, body(t, ok))
	}
}

func TestCalendarQueryReport(t *testing.T) {
	f := newFixture(t)
	objPath := "/dav/" + testEmail + "/calendars/" + f.cal.Slug + "/ev3.ics"
	f.do(t, "PUT", objPath, eventICS("ev3"), map[string]string{"Content-Type": "text/calendar"})

	report := `<?xml version="1.0"?>
<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:prop><d:getetag/><c:calendar-data/></d:prop>
  <c:filter><c:comp-filter name="VCALENDAR"><c:comp-filter name="VEVENT"/></c:comp-filter></c:filter>
</c:calendar-query>`
	res := f.do(t, "REPORT", "/dav/"+testEmail+"/calendars/"+f.cal.Slug+"/", report, map[string]string{"Depth": "1", "Content-Type": "application/xml"})
	got := body(t, res)
	if !strings.Contains(got, "ev3.ics") {
		t.Errorf("REPORT did not return the event:\n%s", got)
	}
}

func TestOptionsAdvertisesCalendarAccess(t *testing.T) {
	f := newFixture(t)
	res := f.do(t, "OPTIONS", "/dav/"+testEmail+"/calendars/"+f.cal.Slug+"/", "", nil)
	dav := res.Header.Get("DAV")
	if !strings.Contains(dav, "calendar-access") {
		t.Errorf("OPTIONS DAV header = %q, want calendar-access", dav)
	}
}

func TestSharedCalendarReadVsWrite(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// A second user with their own app password.
	grantee, _ := f.db.UpsertUserOnLogin(ctx, "g", "zoe@example.com", "Zoe")
	const granteePass = "zoe-device-000000"
	f.db.CreateAppPassword(ctx, grantee.ID, "Zoe Mac", granteePass)

	ownerObj := "/dav/" + testEmail + "/calendars/" + f.cal.Slug + "/shared.ics"
	f.do(t, "PUT", ownerObj, eventICS("shared"), map[string]string{"Content-Type": "text/calendar"})

	asGrantee := func(method, path, body string) *http.Response {
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, r)
		req.SetBasicAuth("zoe@example.com", granteePass)
		req.Header.Set("Content-Type", "text/calendar")
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		return w.Result()
	}

	// No grant yet: forbidden.
	if res := asGrantee("GET", ownerObj, ""); res.StatusCode != http.StatusForbidden {
		t.Fatalf("ungranted GET = %d, want 403", res.StatusCode)
	}

	// Read grant: GET works, PUT is rejected.
	f.db.GrantCalendarAccess(ctx, f.cal.ID, grantee.ID, storage.AccessRead)
	if res := asGrantee("GET", ownerObj, ""); res.StatusCode != http.StatusOK {
		t.Fatalf("read GET = %d, want 200", res.StatusCode)
	}
	wObj := "/dav/" + testEmail + "/calendars/" + f.cal.Slug + "/byzoe.ics"
	if res := asGrantee("PUT", wObj, eventICS("byzoe")); res.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only PUT = %d, want 403", res.StatusCode)
	}

	// Read-write grant: PUT works.
	f.db.GrantCalendarAccess(ctx, f.cal.ID, grantee.ID, storage.AccessReadWrite)
	if res := asGrantee("PUT", wObj, eventICS("byzoe")); res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusNoContent {
		t.Fatalf("read-write PUT = %d, want 201/204", res.StatusCode)
	}
}

func TestReadOnlyShareRedactsByClass(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	grantee, _ := f.db.UpsertUserOnLogin(ctx, "g", "zoe@example.com", "Zoe")
	const granteePass = "zoe-device-000000"
	f.db.CreateAppPassword(ctx, grantee.ID, "Zoe Mac", granteePass)

	base := "/dav/" + testEmail + "/calendars/" + f.cal.Slug + "/"
	f.do(t, "PUT", base+"pub.ics", classifiedICS("pub", ""), map[string]string{"Content-Type": "text/calendar"})
	f.do(t, "PUT", base+"priv.ics", classifiedICS("priv", "PRIVATE"), map[string]string{"Content-Type": "text/calendar"})
	f.do(t, "PUT", base+"conf.ics", classifiedICS("conf", "CONFIDENTIAL"), map[string]string{"Content-Type": "text/calendar"})

	f.db.GrantCalendarAccess(ctx, f.cal.ID, grantee.ID, storage.AccessRead)

	asGrantee := func(method, path string) *http.Response {
		req := httptest.NewRequest(method, path, nil)
		req.SetBasicAuth("zoe@example.com", granteePass)
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		return w.Result()
	}

	// PRIVATE: hidden entirely (404).
	if res := asGrantee("GET", base+"priv.ics"); res.StatusCode != http.StatusNotFound {
		t.Errorf("read-only GET of PRIVATE event = %d, want 404", res.StatusCode)
	}

	// CONFIDENTIAL: visible but reduced to a busy block, no detail leaks.
	res := asGrantee("GET", base+"conf.ics")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("read-only GET of CONFIDENTIAL event = %d, want 200", res.StatusCode)
	}
	got := body(t, res)
	for _, secret := range []string{"SUMMARY-conf", "DESC-conf", "LOC-conf"} {
		if strings.Contains(got, secret) {
			t.Errorf("CONFIDENTIAL redaction leaked %q:\n%s", secret, got)
		}
	}
	if !strings.Contains(got, "20260105T090000Z") {
		t.Errorf("CONFIDENTIAL busy block lost its time:\n%s", got)
	}
	if !strings.Contains(got, "Busy") {
		t.Errorf("CONFIDENTIAL busy block missing generic SUMMARY:\n%s", got)
	}

	// PUBLIC: full detail passes through to a read-only sharee.
	res = asGrantee("GET", base+"pub.ics")
	if pub := body(t, res); !strings.Contains(pub, "SUMMARY-pub") {
		t.Errorf("public event detail was redacted for a read-only sharee:\n%s", pub)
	}

	// A calendar-query REPORT must not enumerate the PRIVATE event and must not
	// leak CONFIDENTIAL detail.
	report := `<?xml version="1.0"?>
<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:prop><d:getetag/><c:calendar-data/></d:prop>
  <c:filter><c:comp-filter name="VCALENDAR"><c:comp-filter name="VEVENT"/></c:comp-filter></c:filter>
</c:calendar-query>`
	qreq := httptest.NewRequest("REPORT", base, strings.NewReader(report))
	qreq.SetBasicAuth("zoe@example.com", granteePass)
	qreq.Header.Set("Depth", "1")
	qreq.Header.Set("Content-Type", "application/xml")
	qw := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(qw, qreq)
	list := body(t, qw.Result())
	if strings.Contains(list, "priv.ics") {
		t.Errorf("calendar-query exposed a PRIVATE event to a read-only sharee:\n%s", list)
	}
	// Detail from the private and confidential events must not appear; the
	// public event's own detail legitimately does.
	for _, secret := range []string{"SUMMARY-priv", "DESC-priv", "LOC-priv", "SUMMARY-conf", "DESC-conf", "LOC-conf"} {
		if strings.Contains(list, secret) {
			t.Errorf("calendar-query leaked %q to a read-only sharee:\n%s", secret, list)
		}
	}

	// The owner still sees everything unredacted.
	if res := f.do(t, "GET", base+"priv.ics", "", nil); res.StatusCode != http.StatusOK {
		t.Errorf("owner GET of own PRIVATE event = %d, want 200", res.StatusCode)
	}
	if owner := body(t, f.do(t, "GET", base+"conf.ics", "", nil)); !strings.Contains(owner, "SUMMARY-conf") {
		t.Errorf("owner's own CONFIDENTIAL event was redacted:\n%s", owner)
	}
}

func TestFreeBusyQuery(t *testing.T) {
	f := newFixture(t)
	objPath := "/dav/" + testEmail + "/calendars/" + f.cal.Slug + "/fb.ics"
	f.do(t, "PUT", objPath, eventICS("fb"), map[string]string{"Content-Type": "text/calendar"})

	report := `<?xml version="1.0"?>
<C:free-busy-query xmlns:C="urn:ietf:params:xml:ns:caldav">
  <C:time-range start="20260101T000000Z" end="20260201T000000Z"/>
</C:free-busy-query>`
	res := f.do(t, "REPORT", "/dav/"+testEmail+"/calendars/"+f.cal.Slug+"/", report, map[string]string{"Content-Type": "application/xml"})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	got := body(t, res)
	if !strings.Contains(got, "BEGIN:VFREEBUSY") {
		t.Errorf("no VFREEBUSY:\n%s", got)
	}
	if !strings.Contains(got, "FREEBUSY;FBTYPE=BUSY:20260105T090000Z/20260105T100000Z") {
		t.Errorf("expected busy period missing:\n%s", got)
	}
}

func TestPrincipalPropertySearch(t *testing.T) {
	f := newFixture(t)
	report := `<?xml version="1.0"?>
<D:principal-property-search xmlns:D="DAV:">
  <D:property-search><D:prop><D:displayname/></D:prop><D:match>Owner</D:match></D:property-search>
  <D:prop><D:displayname/></D:prop>
</D:principal-property-search>`
	res := f.do(t, "REPORT", "/dav/", report, map[string]string{"Content-Type": "application/xml"})
	if res.StatusCode != http.StatusMultiStatus {
		t.Fatalf("status = %d, want 207", res.StatusCode)
	}
	got := body(t, res)
	if !strings.Contains(got, "/dav/"+testEmail+"/") {
		t.Errorf("principal href missing:\n%s", got)
	}
	if !strings.Contains(got, "mailto:"+testEmail) {
		t.Errorf("calendar-user-address-set missing:\n%s", got)
	}
}

func TestPrincipalPropfindHasSchedulingProps(t *testing.T) {
	f := newFixture(t)
	pf := `<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><c:calendar-home-set/><c:schedule-inbox-URL/><c:calendar-user-address-set/></d:prop></d:propfind>`
	res := f.do(t, "PROPFIND", "/dav/"+testEmail+"/", pf, map[string]string{"Depth": "0", "Content-Type": "application/xml"})
	if res.StatusCode != http.StatusMultiStatus {
		t.Fatalf("status = %d, want 207", res.StatusCode)
	}
	got := body(t, res)
	for _, want := range []string{
		"calendar-home-set",
		"/dav/" + testEmail + "/calendars/",
		"mailto:" + testEmail,
		"INDIVIDUAL",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("principal propfind missing %q:\n%s", want, got)
		}
	}
	// Scheduling over CalDAV is not implemented, and the inbox/outbox
	// collections 404, so the principal must NOT advertise them.
	for _, dead := range []string{"schedule-inbox-URL", "schedule-outbox-URL"} {
		if strings.Contains(got, dead) {
			t.Errorf("principal propfind still advertises unimplemented %q:\n%s", dead, got)
		}
	}
}

// TestFreeBusyOverlapAndAllDay covers RFC 4791 §7.10: an event that starts
// before the window but overlaps it must be reported busy (clamped), and a
// single-day all-day event (VALUE=DATE DTSTART, no DTEND) counts as a full day.
func TestFreeBusyOverlapAndAllDay(t *testing.T) {
	f := newFixture(t)

	// Event straddling the window boundary: 2025-12-31T23:00Z–2026-01-01T01:00Z.
	overlap := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//c//EN\r\nBEGIN:VEVENT\r\nUID:overlap\r\n" +
		"DTSTAMP:20251231T000000Z\r\nDTSTART:20251231T230000Z\r\nDTEND:20260101T010000Z\r\nSUMMARY:NYE\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	f.do(t, "PUT", "/dav/"+testEmail+"/calendars/"+f.cal.Slug+"/overlap.ics", overlap, map[string]string{"Content-Type": "text/calendar"})

	// All-day single-day event: VALUE=DATE DTSTART, no DTEND, on 2026-01-15.
	allday := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//c//EN\r\nBEGIN:VEVENT\r\nUID:allday\r\n" +
		"DTSTAMP:20260101T000000Z\r\nDTSTART;VALUE=DATE:20260115\r\nSUMMARY:Holiday\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	f.do(t, "PUT", "/dav/"+testEmail+"/calendars/"+f.cal.Slug+"/allday.ics", allday, map[string]string{"Content-Type": "text/calendar"})

	report := `<?xml version="1.0"?>
<C:free-busy-query xmlns:C="urn:ietf:params:xml:ns:caldav">
  <C:time-range start="20260101T000000Z" end="20260201T000000Z"/>
</C:free-busy-query>`
	res := f.do(t, "REPORT", "/dav/"+testEmail+"/calendars/"+f.cal.Slug+"/", report, map[string]string{"Content-Type": "application/xml"})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	got := body(t, res)
	// Overlapping event is clamped to the window start (00:00Z), not dropped.
	if !strings.Contains(got, "FREEBUSY;FBTYPE=BUSY:20260101T000000Z/20260101T010000Z") {
		t.Errorf("overlapping busy period missing/unclamped:\n%s", got)
	}
	// All-day event spans a full 24h day.
	if !strings.Contains(got, "FREEBUSY;FBTYPE=BUSY:20260115T000000Z/20260116T000000Z") {
		t.Errorf("all-day busy period missing:\n%s", got)
	}
}

// TestObjectPathHrefRoundTrips checks that hrefs for principals/objects with a
// space, apostrophe, and non-ASCII character are emitted with exactly one round
// of percent-encoding (no doubled %25) and decode back to the original values.
func TestObjectPathHrefRoundTrips(t *testing.T) {
	b := NewBackend(nil, "/dav", nil)
	const email = "o'brien@café.com"
	const slug = "home"
	const name = "my event.ics"

	raw := b.objectPath(email, slug, name)
	// Emit the href the way go-webdav does: store the path in a url.URL and
	// stringify it (a single round of escaping).
	href := (&url.URL{Path: raw}).String()

	if strings.Contains(href, "%25") {
		t.Errorf("href is double-encoded (contains %%25): %s", href)
	}

	// The net/http server decodes %XX before parsePath sees r.URL.Path.
	u, err := url.Parse(href)
	if err != nil {
		t.Fatalf("emitted href does not parse: %v", err)
	}
	p := b.parsePath(u.Path)
	if p.email != email {
		t.Errorf("email round-trip: got %q, want %q", p.email, email)
	}
	if p.slug != slug {
		t.Errorf("slug round-trip: got %q, want %q", p.slug, slug)
	}
	if p.object != name {
		t.Errorf("object round-trip: got %q, want %q", p.object, name)
	}
}

// TestReportBodyTooLargeReturns413 checks that an over-limit REPORT body yields
// an explicit 413 rather than being silently truncated to invalid XML, and that
// an under-limit large body is passed through and processed.
func TestReportBodyTooLargeReturns413(t *testing.T) {
	f := newFixture(t)
	calPath := "/dav/" + testEmail + "/calendars/" + f.cal.Slug + "/"

	// Build a valid calendar-query padded with a comment so it exceeds the cap.
	head := `<?xml version="1.0"?>
<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:prop><d:getetag/></d:prop>
  <c:filter><c:comp-filter name="VCALENDAR"><c:comp-filter name="VEVENT"/></c:comp-filter></c:filter>
`
	over := head + "<!-- " + strings.Repeat("x", maxReportBodySize+1024) + " -->\n</c:calendar-query>"
	res := f.do(t, "REPORT", calPath, over, map[string]string{"Depth": "1", "Content-Type": "application/xml"})
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-limit REPORT = %d, want 413", res.StatusCode)
	}

	// A large-but-under-limit body must be processed normally (207), not rejected.
	f.do(t, "PUT", calPath+"big.ics", eventICS("big"), map[string]string{"Content-Type": "text/calendar"})
	under := head + "<!-- " + strings.Repeat("y", 512*1024) + " -->\n</c:calendar-query>"
	if len(under) >= maxReportBodySize {
		t.Fatalf("under-limit fixture is not actually under the limit")
	}
	res2 := f.do(t, "REPORT", calPath, under, map[string]string{"Depth": "1", "Content-Type": "application/xml"})
	if res2.StatusCode != http.StatusMultiStatus {
		t.Fatalf("under-limit REPORT = %d, want 207", res2.StatusCode)
	}
	if got := body(t, res2); !strings.Contains(got, "big.ics") {
		t.Errorf("under-limit REPORT did not process the body:\n%s", got)
	}
}

func TestPrincipalSearchEmptyReturnsNoUsers(t *testing.T) {
	f := newFixture(t)
	// A search with no <match> term must not enumerate the directory.
	report := `<?xml version="1.0"?><D:principal-property-search xmlns:D="DAV:"><D:property-search><D:prop><D:displayname/></D:prop><D:match></D:match></D:property-search><D:prop><D:displayname/></D:prop></D:principal-property-search>`
	res := f.do(t, "REPORT", "/dav/", report, map[string]string{"Content-Type": "application/xml"})
	got := body(t, res)
	if strings.Contains(got, "/dav/"+testEmail+"/") {
		t.Errorf("empty principal-search should not return users:\n%s", got)
	}
}

func TestMkcolForeignPrincipalForbidden(t *testing.T) {
	f := newFixture(t)
	// go-webdav creates calendars via MKCOL with a calendar resourcetype.
	body := `<?xml version="1.0"?><D:mkcol xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:set><D:prop><D:resourcetype><D:collection/><C:calendar/></D:resourcetype><D:displayname>X</D:displayname></D:prop></D:set></D:mkcol>`
	res := f.do(t, "MKCOL", "/dav/someoneelse@example.com/calendars/newcal", body, map[string]string{"Content-Type": "application/xml"})
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("MKCOL under another principal = %d, want 403", res.StatusCode)
	}
}

func TestDeactivatedUserRejectedOnCalDAV(t *testing.T) {
	f := newFixture(t)
	if err := f.db.DeactivateUser(context.Background(), f.user.ID, nil); err != nil {
		t.Fatal(err)
	}
	res := f.do(t, "PROPFIND", "/dav/"+testEmail+"/", "", map[string]string{"Depth": "0"})
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("deactivated user CalDAV status = %d, want 401", res.StatusCode)
	}
}

func TestReadOnlyShareRedactsPerInstanceClass(t *testing.T) {
	// A recurrence instance may override the master's CLASS. A read-only
	// sharee must not see a PRIVATE instance's details just because the
	// master is public (RFC 5545 3.8.1.3, applied per component).
	f := newFixture(t)
	ctx := context.Background()
	grantee, _ := f.db.UpsertUserOnLogin(ctx, "g", "zoe@example.com", "Zoe")
	const granteePass = "zoe-device-000000"
	f.db.CreateAppPassword(ctx, grantee.ID, "Zoe Mac", granteePass)

	base := "/dav/" + testEmail + "/calendars/" + f.cal.Slug + "/"
	mixed := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//c//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:mixed\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T100000Z\r\n" +
		"RRULE:FREQ=DAILY;COUNT=2\r\nSUMMARY:PUBLIC-master\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:mixed\r\nRECURRENCE-ID:20260106T090000Z\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260106T090000Z\r\nDTEND:20260106T100000Z\r\n" +
		"CLASS:PRIVATE\r\nSUMMARY:SECRET-instance\r\nDESCRIPTION:SECRET-desc\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	f.do(t, "PUT", base+"mixed.ics", mixed, map[string]string{"Content-Type": "text/calendar"})
	f.db.GrantCalendarAccess(ctx, f.cal.ID, grantee.ID, storage.AccessRead)

	req := httptest.NewRequest("GET", base+"mixed.ics", nil)
	req.SetBasicAuth("zoe@example.com", granteePass)
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	res := w.Result()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200 (public master survives)", res.StatusCode)
	}
	got := body(t, res)
	if !strings.Contains(got, "PUBLIC-master") {
		t.Errorf("public master detail missing:\n%s", got)
	}
	for _, secret := range []string{"SECRET-instance", "SECRET-desc"} {
		if strings.Contains(got, secret) {
			t.Errorf("PRIVATE instance detail leaked to a read-only sharee:\n%s", got)
		}
	}

	// The owner still sees everything.
	if owner := body(t, f.do(t, "GET", base+"mixed.ics", "", nil)); !strings.Contains(owner, "SECRET-instance") {
		t.Errorf("owner lost the private instance:\n%s", owner)
	}
}

func TestGetContentLengthMatchesBody(t *testing.T) {
	// go-webdav serves the body by re-encoding the decoded calendar with
	// go-ical's Encoder, which does not fold lines, while the stored blob is
	// folded. Content-Length must describe the bytes actually sent, or every
	// object with lines over 75 octets truncates.
	f := newFixture(t)
	long := strings.Repeat("x", 200)
	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//c//EN\r\nBEGIN:VEVENT\r\nUID:long\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nDTEND:20260105T100000Z\r\nSUMMARY:" + long + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	objPath := "/dav/" + testEmail + "/calendars/" + f.cal.Slug + "/long.ics"
	f.do(t, "PUT", objPath, ics, map[string]string{"Content-Type": "text/calendar"})

	res := f.do(t, "GET", objPath, "", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d", res.StatusCode)
	}
	got := body(t, res)
	declared := res.Header.Get("Content-Length")
	if declared == "" {
		t.Fatal("GET missing Content-Length")
	}
	var n int
	if _, err := fmt.Sscanf(declared, "%d", &n); err != nil {
		t.Fatalf("bad Content-Length %q", declared)
	}
	if n != len(got) {
		t.Errorf("Content-Length = %d but body is %d bytes (folded vs unfolded mismatch)", n, len(got))
	}
	if !strings.Contains(got, long) {
		t.Errorf("long summary lost from body")
	}
}
