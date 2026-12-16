// Package share serves the public share-link endpoint at /share/<token>.ics.
// It resolves an opaque token to a view, applies the view's privacy filter to
// the underlying calendars, and emits a single iCalendar body. Missing,
// revoked, or expired tokens return 404 so calendar clients stop polling
// quietly instead of prompting for credentials they cannot supply.
package share

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	goical "github.com/emersion/go-ical"

	"github.com/furryfoxcorp/calshare/internal/ical"
	"github.com/furryfoxcorp/calshare/internal/storage"
	"github.com/furryfoxcorp/calshare/internal/views"
)

const (
	lookback  = 90 * 24 * time.Hour
	lookahead = 400 * 24 * time.Hour
)

// Server serves share links.
type Server struct {
	db         *storage.DB
	limiter    *limiter
	now        func() time.Time
	trustProxy bool
}

// NewServer builds a share-link server.
func NewServer(db *storage.DB) *Server {
	return &Server{
		db:      db,
		limiter: newLimiter(60, 5*time.Minute),
		now:     func() time.Time { return time.Now().UTC() },
		// Default preserves prior behavior (X-Forwarded-For trusted). clientIP is
		// audit/display only and the limiter is keyed on token.ID, so this is not
		// a limiter bypass either way.
		trustProxy: true,
	}
}

// SetTrustProxyHeaders controls whether X-Forwarded-For is trusted when
// recording the client IP for audit. Optional setter so cmd/ can wire the
// existing CALDAV_TRUST_PROXY_HEADERS config without changing NewServer's
// signature; when unset the previous behavior (trust) is kept.
func (s *Server) SetTrustProxyHeaders(trust bool) {
	s.trustProxy = trust
}

// Register attaches the share route. GET and HEAD serve the calendar; any
// other method (notably the PROPFIND that calendar apps send when probing for
// CalDAV) gets a clean 405 so clients stop probing and just subscribe to the
// ICS feed instead of following a redirect into the web login.
func (s *Server) Register(mux *http.ServeMux) {
	// Two shapes: /share/<token>.ics and /share/<token>/<name>.ics. The second
	// carries a cosmetic name segment so calendar apps that name a subscription
	// after the URL filename show the view name instead of the opaque token.
	mux.HandleFunc("GET /share/{file}", s.handle)
	mux.HandleFunc("/share/{file}", s.handleMethodNotAllowed)
	mux.HandleFunc("GET /share/{token}/{file}", s.handleNamed)
	mux.HandleFunc("/share/{token}/{file}", s.handleMethodNotAllowed)
}

func (s *Server) handleMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	// OPTIONS must be answered, not refused: a plain ICS resource advertises
	// only GET/HEAD and, crucially, no DAV capabilities, so a probing client
	// stops treating the link as CalDAV. Everything else gets 405.
	w.Header().Set("Allow", "OPTIONS, GET, HEAD")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Error(w, "this is an ICS subscription link; use GET", http.StatusMethodNotAllowed)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.serve(w, r, strings.TrimSuffix(r.PathValue("file"), ".ics"))
}

// handleNamed serves /share/<token>/<name>.ics; the name segment is ignored.
func (s *Server) handleNamed(w http.ResponseWriter, r *http.Request) {
	s.serve(w, r, r.PathValue("token"))
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, secret string) {
	if secret == "" {
		http.NotFound(w, r)
		return
	}

	token, err := s.db.ShareTokenBySecret(r.Context(), secret)
	if err != nil || !token.Usable(s.now()) {
		http.NotFound(w, r)
		return
	}

	// Rate-limit BEFORE the bcrypt password check: otherwise a password-protected
	// link offers unthrottled online password guessing and, because each attempt
	// forces a bcrypt comparison, a CPU-DoS amplifier. Throttling first bounds
	// both. The limiter is keyed on token.ID (available before auth).
	if ok, retry := s.limiter.allow(token.ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}

	if token.HasPassword {
		_, pass, ok := r.BasicAuth()
		if !ok || !token.CheckSharePassword(pass) {
			w.Header().Set("WWW-Authenticate", `Basic realm="calshare share link"`)
			http.Error(w, "password required", http.StatusUnauthorized)
			return
		}
	}

	view, err := s.db.ViewByID(r.Context(), token.ViewID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	owner, err := s.db.UserByID(r.Context(), view.UserID)
	if err != nil || owner.DeactivatedAt != nil {
		http.NotFound(w, r)
		return
	}
	body, err := s.render(r, view)
	if err != nil {
		http.Error(w, "could not build calendar", http.StatusInternalServerError)
		return
	}

	etag := `"` + ical.ETag(body) + `"`

	w.Header().Set("Content-Type", "text/calendar; charset=utf-8; component=vevent")
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", safeFilename(view.Name)+".ics"))
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, max-age=900")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")

	if etagMatch(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	// Access accounting counts requests that actually served content, so a
	// conditional 304 does not move last_accessed or bump access_count.
	_ = s.db.TouchShareToken(r.Context(), token.ID, s.clientIP(r))
	w.Write(body)
}

// etagMatch reports whether an If-None-Match header matches the server's ETag.
// The header may be a comma-separated candidate list or "*"; RFC 9110 says
// If-None-Match uses weak comparison, so a W/-prefixed candidate matches when
// the opaque values are equal.
func etagMatch(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "" {
		return false
	}
	if header == "*" {
		return true
	}
	want := strings.TrimPrefix(etag, "W/")
	for _, cand := range strings.Split(header, ",") {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			continue
		}
		if strings.TrimPrefix(cand, "W/") == want {
			return true
		}
	}
	return false
}

// render resolves the view's calendars, applies the filter per calendar, and
// returns the emitted iCalendar bytes.
func (s *Server) render(r *http.Request, view *storage.View) ([]byte, error) {
	ctx := r.Context()
	window := ical.Range{Start: s.now().Add(-lookback), End: s.now().Add(lookahead)}

	out := goical.NewCalendar()
	out.Props.SetText("VERSION", "2.0")
	out.Props.SetText("PRODID", "-//furryfoxcorp//calshare//EN")
	// SetText escapes LF but not CR, and go-ical's encoder rejects any property
	// value containing a raw CR or LF. Strip CR so a view name carrying one
	// cannot fail Emit and turn every fetch of this share link into a 500.
	out.Props.SetText("X-WR-CALNAME", strings.ReplaceAll(view.Name, "\r", ""))

	vcs, err := s.db.ViewCalendars(ctx, view.ID)
	if err != nil {
		return nil, err
	}
	for _, vc := range vcs {
		cal, err := s.db.CalendarByID(ctx, vc.CalendarID)
		if err != nil {
			// Only a genuinely missing calendar may be skipped. Any other
			// failure must abort: silently dropping it would serve a valid
			// 200 with a truncated calendar that subscribers cache.
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return nil, err
		}
		objs, err := s.db.ListObjects(ctx, cal.ID)
		if err != nil {
			return nil, err
		}
		combined := goical.NewCalendar()
		for i := range objs {
			if !overlaps(&objs[i], window) {
				continue
			}
			src, err := ical.Decode(objs[i].Blob)
			if err != nil {
				continue
			}
			for _, child := range src.Children {
				if child.Name == ical.CompEvent {
					combined.Children = append(combined.Children, child)
				}
			}
		}
		spec := buildSpec(view, vc)
		filtered, err := views.Apply(combined, spec)
		if err != nil {
			return nil, err
		}
		for _, child := range filtered.Children {
			if child.Name == ical.CompEvent {
				out.Children = append(out.Children, child)
			}
		}
	}

	// A view with no calendars, or no events in the window, yields a calendar
	// with no components. go-ical refuses to encode that, so emit a valid empty
	// VCALENDAR by hand instead of failing the request.
	if !hasComponents(out) {
		return emptyCalendar(view.Name), nil
	}
	if err := ical.BundleTimezones(out); err != nil {
		return nil, err
	}
	return ical.Emit(out)
}

func hasComponents(cal *goical.Calendar) bool {
	return len(cal.Children) > 0
}

// emptyCalendar renders a valid but eventless VCALENDAR, which calendar clients
// accept as an empty subscription.
func emptyCalendar(name string) []byte {
	var b bytes.Buffer
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//furryfoxcorp//calshare//EN\r\nCALSCALE:GREGORIAN\r\n")
	if name != "" {
		// Escape the name via go-ical's TEXT escaping, exactly like the non-empty
		// path (out.Props.SetText). Raw Fprintf would let a name containing CRLF
		// inject additional ICS lines. Strip any stray CR defensively, since
		// SetText escapes LF but not CR.
		prop := goical.NewProp("X-WR-CALNAME")
		prop.SetText(name)
		value := strings.ReplaceAll(prop.Value, "\r", "")
		fmt.Fprintf(&b, "X-WR-CALNAME:%s\r\n", value)
	}
	b.WriteString("END:VCALENDAR\r\n")
	return b.Bytes()
}

func overlaps(o *storage.Object, w ical.Range) bool {
	if o.Last == nil {
		return true // unbounded recurrence always overlaps the lookahead
	}
	if o.First != nil && o.First.After(w.End) {
		return false
	}
	if o.Last.Before(w.Start) {
		return false
	}
	return true
}

// buildSpec turns a view plus a per-calendar membership into a resolved filter
// spec.
func buildSpec(view *storage.View, vc storage.ViewCalendar) views.Spec {
	preset := view.Preset
	if vc.OverridePreset != "" {
		preset = vc.OverridePreset
	}
	overrides := parseFields(view.FieldsJSON)
	for k, v := range parseFields(vc.FieldsJSON) {
		overrides[k] = v
	}
	return views.Spec{
		Preset:             views.Preset(preset),
		BusyLabel:          view.BusyLabel,
		IncludePrivate:     view.IncludePrivate,
		IncludeCancelled:   view.IncludeCancelled,
		IncludeTentative:   view.IncludeTentative,
		IncludeTransparent: view.IncludeTransparent,
		FieldOverrides:     overrides,
	}
}

func parseFields(jsonStr string) map[string]views.Rule {
	out := map[string]views.Rule{}
	if jsonStr == "" {
		return out
	}
	var raw map[string]string
	if err := json.Unmarshal([]byte(jsonStr), &raw); err != nil {
		return out
	}
	for k, v := range raw {
		out[k] = views.Rule(v)
	}
	return out
}

func safeFilename(name string) string {
	if name == "" {
		return "calendar"
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == ' ':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return strings.TrimSpace(b.String())
}

func (s *Server) clientIP(r *http.Request) string {
	if s.trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if i := strings.IndexByte(xff, ','); i >= 0 {
				return strings.TrimSpace(xff[:i])
			}
			return strings.TrimSpace(xff)
		}
	}
	return r.RemoteAddr
}
