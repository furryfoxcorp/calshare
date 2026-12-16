package share

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/furryfoxcorp/calshare/internal/storage"
)

func event(uid, summary string) string {
	return fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:%s\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260605T090000Z\r\nDTEND:20260605T100000Z\r\nSUMMARY:%s\r\nLOCATION:Secret place\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", uid, summary)
}

type setup struct {
	srv    *Server
	db     *storage.DB
	view   *storage.View
	secret string
}

func newSetup(t *testing.T, password string) *setup {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "share.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	if _, err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	u, _ := db.UpsertUserOnLogin(ctx, "sub", "owner@example.com", "Owner")
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: u.ID, DisplayName: "Home"})
	db.PutObject(ctx, cal.ID, "e1.ics", []byte(event("e1", "Therapy")))

	view, _ := db.CreateView(ctx, &storage.View{UserID: u.ID, Name: "Zoe view", Preset: "busy", BusyLabel: "Busy"})
	db.SetViewCalendar(ctx, &storage.ViewCalendar{ViewID: view.ID, CalendarID: cal.ID})

	secret, _ := storage.NewShareTokenSecret()
	var exp *time.Time
	if _, err := db.CreateShareToken(ctx, view.ID, "Zoe", secret, password, exp); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(db)
	srv.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	return &setup{srv: srv, db: db, view: view, secret: secret}
}

func (s *setup) get(t *testing.T, path string, basic bool, pass string) *http.Response {
	t.Helper()
	return s.getWithHeaders(t, path, basic, pass, nil)
}

func (s *setup) getWithHeaders(t *testing.T, path string, basic bool, pass string, headers map[string]string) *http.Response {
	t.Helper()
	mux := http.NewServeMux()
	s.srv.Register(mux)
	req := httptest.NewRequest("GET", path, nil)
	if basic {
		req.SetBasicAuth("ignored", pass)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w.Result()
}

func TestShareServesFilteredCalendar(t *testing.T) {
	s := newSetup(t, "")
	res := s.get(t, "/share/"+s.secret+".ics", false, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	raw, _ := io.ReadAll(res.Body)
	body := string(raw)
	if !contains(body, "SUMMARY:Busy") {
		t.Errorf("busy label missing:\n%s", body)
	}
	if contains(body, "Therapy") || contains(body, "Secret place") {
		t.Errorf("private detail leaked:\n%s", body)
	}
	if res.Header.Get("ETag") == "" {
		t.Error("missing ETag")
	}
}

func TestShareUnknownTokenIs404(t *testing.T) {
	s := newSetup(t, "")
	res := s.get(t, "/share/doesnotexist.ics", false, "")
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", res.StatusCode)
	}
}

func TestShareRevokedIs404(t *testing.T) {
	s := newSetup(t, "")
	tokens, _ := s.db.TokensForView(context.Background(), s.view.ID)
	s.db.RevokeShareToken(context.Background(), tokens[0].ID)
	res := s.get(t, "/share/"+s.secret+".ics", false, "")
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", res.StatusCode)
	}
}

func TestSharePasswordGate(t *testing.T) {
	s := newSetup(t, "hunter2")
	res := s.get(t, "/share/"+s.secret+".ics", false, "")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no password: status = %d, want 401", res.StatusCode)
	}
	res = s.get(t, "/share/"+s.secret+".ics", true, "wrong")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password: status = %d, want 401", res.StatusCode)
	}
	res = s.get(t, "/share/"+s.secret+".ics", true, "hunter2")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("correct password: status = %d, want 200", res.StatusCode)
	}
}

func TestShareRateLimit(t *testing.T) {
	s := newSetup(t, "")
	var last int
	for i := 0; i < 65; i++ {
		res := s.get(t, "/share/"+s.secret+".ics", false, "")
		last = res.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after burst, got %d", last)
	}
}

func TestSharePasswordGuessingIsRateLimited(t *testing.T) {
	// Wrong-password requests must be throttled BEFORE bcrypt: after the burst
	// limit, further guesses get 429, not another 401 (and not unbounded bcrypt).
	s := newSetup(t, "hunter2")
	var last int
	for i := 0; i < 65; i++ {
		res := s.get(t, "/share/"+s.secret+".ics", true, "wrong")
		last = res.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("password guessing not throttled: last status = %d, want 429", last)
	}
}

func TestLimiterPrunesIdleEntries(t *testing.T) {
	l := newLimiter(5, time.Minute)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// Touch many distinct tokens, each once.
	for id := int64(0); id < 1000; id++ {
		l.allow(id, base)
	}
	if len(l.hits) != 1000 {
		t.Fatalf("expected 1000 entries after touching 1000 tokens, got %d", len(l.hits))
	}
	// Well after the window, a single request for a new token triggers a sweep
	// that evicts every entry whose timestamps have all aged out.
	l.allow(9999, base.Add(2*time.Minute))
	if len(l.hits) != 1 {
		t.Fatalf("idle entries not pruned: %d remain, want 1 (only the active token)", len(l.hits))
	}
	if _, ok := l.hits[9999]; !ok {
		t.Error("active token entry should survive the sweep")
	}
}

func TestEmptyCalendarEscapesName(t *testing.T) {
	// A view name with a CRLF and injected property must be escaped, not emitted
	// as extra ICS lines.
	out := string(emptyCalendar("Evil\r\nX-INJECTED:pwned\nBUSY"))
	if contains(out, "\r\nX-INJECTED:pwned") {
		t.Errorf("name injected raw ICS lines:\n%q", out)
	}
	if !contains(out, "X-WR-CALNAME:") {
		t.Errorf("X-WR-CALNAME missing:\n%q", out)
	}
	// The literal newlines must survive as escaped \n, not real line breaks.
	if !contains(out, `X-WR-CALNAME:Evil\nX-INJECTED:pwned\nBUSY`) {
		t.Errorf("name not escaped as expected:\n%q", out)
	}
	// Exactly one X-WR-CALNAME line (no injected split).
	if strings.Count(out, "X-WR-CALNAME") != 1 {
		t.Errorf("expected exactly one X-WR-CALNAME occurrence:\n%q", out)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0
}

func indexOf(h, n string) int {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return i
		}
	}
	return -1
}

func TestShareEmptyViewServesValidCalendar(t *testing.T) {
	// A view with no calendars must serve a valid empty calendar, not 500.
	db, err := storage.Open(filepath.Join(t.TempDir(), "empty.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	db.Migrate(ctx)
	u, _ := db.UpsertUserOnLogin(ctx, "s", "owner@example.com", "Owner")
	view, _ := db.CreateView(ctx, &storage.View{UserID: u.ID, Name: "Empty", Preset: "titles"})
	secret, _ := storage.NewShareTokenSecret()
	db.CreateShareToken(ctx, view.ID, "x", secret, "", nil)

	srv := NewServer(db)
	mux := http.NewServeMux()
	srv.Register(mux)
	req := httptest.NewRequest("GET", "/share/"+secret+".ics", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	res := w.Result()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	out, _ := io.ReadAll(res.Body)
	if !contains(string(out), "BEGIN:VCALENDAR") || !contains(string(out), "END:VCALENDAR") {
		t.Errorf("not a valid empty calendar:\n%s", out)
	}
}

func TestSharePropfindIsMethodNotAllowed(t *testing.T) {
	s := newSetup(t, "")
	mux := http.NewServeMux()
	s.srv.Register(mux)
	req := httptest.NewRequest("PROPFIND", "/share/"+s.secret+".ics", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	res := w.Result()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("PROPFIND status = %d, want 405 (not a redirect)", res.StatusCode)
	}
	if res.Header.Get("Allow") == "" {
		t.Error("missing Allow header")
	}
}

func TestShareNamedURLResolves(t *testing.T) {
	s := newSetup(t, "")
	// /share/<token>/<name>.ics must resolve the same as /share/<token>.ics.
	res := s.get(t, "/share/"+s.secret+"/Zoe-View.ics", false, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("named share URL status = %d, want 200", res.StatusCode)
	}
	// PROPFIND on the named form also gets 405, not a redirect.
	mux := http.NewServeMux()
	s.srv.Register(mux)
	req := httptest.NewRequest("PROPFIND", "/share/"+s.secret+"/Zoe-View.ics", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Result().StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("named PROPFIND status = %d, want 405", w.Result().StatusCode)
	}
}

func TestShareDeactivatedOwnerIs404(t *testing.T) {
	s := newSetup(t, "")
	if err := s.db.DeactivateUser(context.Background(), s.view.UserID, nil); err != nil {
		t.Fatal(err)
	}
	res := s.get(t, "/share/"+s.secret+".ics", false, "")
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("deactivated owner share status = %d, want 404", res.StatusCode)
	}
}

func TestShareViewNameWithCRServesFeed(t *testing.T) {
	// A view name carrying a raw CR must not break the feed. go-ical escapes LF
	// in TEXT values but not CR, and its encoder rejects values containing either,
	// so unsanitized CR made Emit fail and every fetch 500.
	db, err := storage.Open(filepath.Join(t.TempDir(), "cr.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	if _, err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	u, _ := db.UpsertUserOnLogin(ctx, "s", "owner@example.com", "Owner")
	cal, _ := db.CreateCalendar(ctx, &storage.Calendar{UserID: u.ID, DisplayName: "Home"})
	db.PutObject(ctx, cal.ID, "e1.ics", []byte(event("e1", "Therapy")))
	view, _ := db.CreateView(ctx, &storage.View{UserID: u.ID, Name: "Team\rCalendar", Preset: "titles"})
	db.SetViewCalendar(ctx, &storage.ViewCalendar{ViewID: view.ID, CalendarID: cal.ID})
	secret, _ := storage.NewShareTokenSecret()
	db.CreateShareToken(ctx, view.ID, "Zoe", secret, "", nil)

	srv := NewServer(db)
	srv.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	mux := http.NewServeMux()
	srv.Register(mux)
	req := httptest.NewRequest("GET", "/share/"+secret+".ics", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	res := w.Result()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (CR in view name must not 500 the feed)", res.StatusCode)
	}
	out, _ := io.ReadAll(res.Body)
	if !contains(string(out), "BEGIN:VEVENT") {
		t.Errorf("event missing from feed:\n%s", out)
	}
	if !contains(string(out), "TeamCalendar") || contains(string(out), "Team\rCalendar") {
		t.Errorf("expected CR stripped from X-WR-CALNAME:\n%q", string(out))
	}
}

func TestShareConditionalGet(t *testing.T) {
	s := newSetup(t, "")
	first := s.get(t, "/share/"+s.secret+".ics", false, "")
	etag := first.Header.Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag on first fetch")
	}
	path := "/share/" + s.secret + ".ics"

	cases := []struct {
		name   string
		header string
		want   int
	}{
		{"exact strong match", etag, http.StatusNotModified},
		{"weak form of same tag", "W/" + etag, http.StatusNotModified},
		{"candidate list containing match", `"stale", ` + etag, http.StatusNotModified},
		{"star", "*", http.StatusNotModified},
		{"non-matching tag", `"deadbeef"`, http.StatusOK},
		{"empty header", "", http.StatusOK},
	}
	for _, tc := range cases {
		h := map[string]string{}
		if tc.header != "" {
			h["If-None-Match"] = tc.header
		}
		res := s.getWithHeaders(t, path, false, "", h)
		if res.StatusCode != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, res.StatusCode, tc.want)
		}
	}
}

func TestEtagMatchUnit(t *testing.T) {
	cases := []struct {
		header, etag string
		want         bool
	}{
		{"", `"a"`, false},
		{"*", `"a"`, true},
		{`"a"`, `"a"`, true},
		{`W/"a"`, `"a"`, true},
		{`"a"`, `W/"a"`, true},
		{`"b", "a"`, `"a"`, true},
		{`"b"`, `"a"`, false},
		{"garbage", `"a"`, false},
	}
	for _, tc := range cases {
		if got := etagMatch(tc.header, tc.etag); got != tc.want {
			t.Errorf("etagMatch(%q, %q) = %v, want %v", tc.header, tc.etag, got, tc.want)
		}
	}
}

func TestShareAccessCountSkips304(t *testing.T) {
	// Only responses that serve content count as accesses; a conditional 304
	// must not move last_accessed or bump access_count.
	s := newSetup(t, "")
	path := "/share/" + s.secret + ".ics"
	first := s.get(t, path, false, "")
	etag := first.Header.Get("ETag")

	s.getWithHeaders(t, path, false, "", map[string]string{"If-None-Match": etag})

	tokens, err := s.db.TokensForView(context.Background(), s.view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 1 {
		t.Fatalf("expected 1 token, got %d", len(tokens))
	}
	if tokens[0].AccessCount != 1 {
		t.Errorf("access_count = %d after one 200 and one 304, want 1", tokens[0].AccessCount)
	}
	if tokens[0].LastAccessedAt == nil {
		t.Error("last_accessed_at should be set by the 200")
	}
}
