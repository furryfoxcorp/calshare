package caldav

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"

	goical "github.com/emersion/go-ical"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/caldav"

	"github.com/furryfoxcorp/calshare/internal/ical"
	"github.com/furryfoxcorp/calshare/internal/scheduling"
	"github.com/furryfoxcorp/calshare/internal/storage"
)

// maxResourceSize is advertised to clients and enforced on PUT.
const maxResourceSize = 10 << 20 // 10 MiB

// Backend implements caldav.Backend over the project's storage.
type Backend struct {
	db     *storage.DB
	prefix string
	sched  *scheduling.Scheduler // may be nil when scheduling is disabled
}

// NewBackend builds a CalDAV backend. prefix is the URL prefix the handler is
// mounted at, for example "/dav". sched may be nil to disable auto-schedule.
func NewBackend(db *storage.DB, prefix string, sched *scheduling.Scheduler) *Backend {
	return &Backend{db: db, prefix: prefix, sched: sched}
}

func authedUser(ctx context.Context) (*storage.User, error) {
	u, ok := UserFromContext(ctx)
	if !ok {
		return nil, webdav.NewHTTPError(http.StatusUnauthorized, errors.New("not authenticated"))
	}
	return u, nil
}

// CurrentUserPrincipal returns the authenticated user's principal path.
func (b *Backend) CurrentUserPrincipal(ctx context.Context) (string, error) {
	u, err := authedUser(ctx)
	if err != nil {
		return "", err
	}
	return b.principalPath(u.Email), nil
}

// CalendarHomeSetPath returns the authenticated user's calendar home set.
func (b *Backend) CalendarHomeSetPath(ctx context.Context) (string, error) {
	u, err := authedUser(ctx)
	if err != nil {
		return "", err
	}
	return b.homeSetPath(u.Email), nil
}

func componentSet(c *storage.Calendar) []string {
	if c.SupportsVTODO {
		return []string{ical.CompEvent, ical.CompTodo}
	}
	return []string{ical.CompEvent}
}

func (b *Backend) toCalDAV(email string, c *storage.Calendar) caldav.Calendar {
	return caldav.Calendar{
		Path:                  b.calendarPath(email, c.Slug),
		Name:                  c.DisplayName,
		Description:           c.Description,
		MaxResourceSize:       maxResourceSize,
		SupportedComponentSet: componentSet(c),
	}
}

// resolveCalendar finds the calendar named by a parsed path and confirms the
// authenticated user may read it (as owner or via an ACL grant), returning the
// viewer's access level. Write enforcement is done separately by requireWrite.
func (b *Backend) resolveCalendar(ctx context.Context, p parsed) (*storage.User, *storage.Calendar, string, error) {
	_, cal, level, err := b.access(ctx, p)
	if err != nil {
		return nil, nil, "", err
	}
	owner, err := b.db.UserByEmail(ctx, p.email)
	if err != nil {
		return nil, nil, "", webdav.NewHTTPError(http.StatusNotFound, err)
	}
	return owner, cal, level, nil
}

// access resolves the calendar and the authenticated user's access level,
// returning 404 when the calendar is missing and 403 when the user has no
// access at all.
func (b *Backend) access(ctx context.Context, p parsed) (*storage.User, *storage.Calendar, string, error) {
	authed, err := authedUser(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	owner, err := b.db.UserByEmail(ctx, p.email)
	if err != nil {
		return nil, nil, "", webdav.NewHTTPError(http.StatusNotFound, err)
	}
	cal, err := b.db.CalendarBySlug(ctx, owner.ID, p.slug)
	if err != nil {
		return nil, nil, "", webdav.NewHTTPError(http.StatusNotFound, err)
	}
	level, err := b.db.AccessLevel(ctx, cal.ID, authed.ID)
	if err != nil {
		return nil, nil, "", err
	}
	if level == storage.AccessNone {
		return nil, nil, "", webdav.NewHTTPError(http.StatusForbidden, errors.New("no access to this calendar"))
	}
	return authed, cal, level, nil
}

// requireWrite resolves a calendar and rejects the request unless the user can
// write to it.
func (b *Backend) requireWrite(ctx context.Context, p parsed) (*storage.User, *storage.Calendar, error) {
	authed, cal, level, err := b.access(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	if level != storage.AccessOwner && level != storage.AccessReadWrite {
		return nil, nil, webdav.NewHTTPError(http.StatusForbidden, errors.New("read-only access"))
	}
	return authed, cal, nil
}

// CreateCalendar handles MKCALENDAR.
func (b *Backend) CreateCalendar(ctx context.Context, cal *caldav.Calendar) error {
	u, err := authedUser(ctx)
	if err != nil {
		return err
	}
	p := b.parsePath(cal.Path)
	// A user may only create calendars under their own principal.
	if !strings.EqualFold(p.email, u.Email) {
		return webdav.NewHTTPError(http.StatusForbidden, errors.New("cannot create a calendar under another principal"))
	}
	supportsVTODO := false
	for _, comp := range cal.SupportedComponentSet {
		if comp == ical.CompTodo {
			supportsVTODO = true
		}
	}
	_, err = b.db.CreateCalendar(ctx, &storage.Calendar{
		UserID:        u.ID,
		Slug:          p.slug,
		SourceType:    "native",
		DisplayName:   cal.Name,
		Description:   cal.Description,
		SupportsVTODO: supportsVTODO,
	})
	if err != nil {
		if errors.Is(err, storage.ErrCalendarExists) {
			// RFC 4918 §9.3.1: the collection already exists.
			return webdav.NewHTTPError(http.StatusMethodNotAllowed, errors.New("calendar already exists"))
		}
		return err
	}
	return nil
}

// ListCalendars returns the authenticated user's calendars.
func (b *Backend) ListCalendars(ctx context.Context) ([]caldav.Calendar, error) {
	u, err := authedUser(ctx)
	if err != nil {
		return nil, err
	}
	cals, err := b.db.CalendarsForUser(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	out := make([]caldav.Calendar, 0, len(cals))
	for i := range cals {
		out = append(out, b.toCalDAV(u.Email, &cals[i]))
	}
	return out, nil
}

// GetCalendar returns one calendar by path.
func (b *Backend) GetCalendar(ctx context.Context, path string) (*caldav.Calendar, error) {
	p := b.parsePath(path)
	owner, cal, _, err := b.resolveCalendar(ctx, p)
	if err != nil {
		return nil, err
	}
	c := b.toCalDAV(owner.Email, cal)
	return &c, nil
}

func decodeCalendar(blob []byte) (*goical.Calendar, error) {
	return ical.Decode(blob)
}

// toObject builds a CalendarObject for a viewer at the given access level,
// applying CLASS-based redaction: it returns keep=false when the object must be
// hidden from the viewer (CLASS:PRIVATE for a read-only sharee), and a redacted
// body for CLASS:CONFIDENTIAL.
func (b *Backend) toObject(email, slug, level string, o *storage.Object) (co caldav.CalendarObject, keep bool, err error) {
	cal, err := decodeCalendar(o.Blob)
	if err != nil {
		return caldav.CalendarObject{}, false, err
	}
	keep, served := redactForViewer(cal, level)
	if !keep {
		return caldav.CalendarObject{}, false, nil
	}
	etag := o.ETag
	// go-webdav serves the body by re-encoding the decoded calendar with
	// go-ical's Encoder, which does NOT fold content lines, while the stored
	// blob was folded by ical.Emit. Declaring the stored size would overstate
	// Content-Length for any object with lines longer than 75 octets and
	// truncate the response, so measure the body that will actually be sent.
	var buf bytes.Buffer
	if eerr := goical.NewEncoder(&buf).Encode(served); eerr != nil {
		return caldav.CalendarObject{}, false, eerr
	}
	length := int64(buf.Len())
	if served != cal {
		// Redacted body: vary the ETag so a sync client never confuses the
		// busy block with the full object it might later be entitled to.
		etag = ical.ETag(buf.Bytes())
	}
	return caldav.CalendarObject{
		Path:          b.objectPath(email, slug, o.Href),
		ModTime:       o.ModifiedAt,
		ContentLength: length,
		ETag:          etag,
		Data:          served,
	}, true, nil
}

// GetCalendarObject returns one stored object by path.
func (b *Backend) GetCalendarObject(ctx context.Context, path string, req *caldav.CalendarCompRequest) (*caldav.CalendarObject, error) {
	p := b.parsePath(path)
	owner, cal, level, err := b.resolveCalendar(ctx, p)
	if err != nil {
		return nil, err
	}
	obj, err := b.db.ObjectByHref(ctx, cal.ID, p.object)
	if err != nil {
		return nil, webdav.NewHTTPError(http.StatusNotFound, err)
	}
	co, keep, err := b.toObject(owner.Email, cal.Slug, level, obj)
	if err != nil {
		return nil, err
	}
	if !keep {
		// The object exists but the viewer may not see it (CLASS:PRIVATE);
		// report it as absent rather than revealing its existence.
		return nil, webdav.NewHTTPError(http.StatusNotFound, errors.New("not found"))
	}
	return &co, nil
}

// ListCalendarObjects returns every object in a calendar.
func (b *Backend) ListCalendarObjects(ctx context.Context, path string, req *caldav.CalendarCompRequest) ([]caldav.CalendarObject, error) {
	p := b.parsePath(path)
	owner, cal, level, err := b.resolveCalendar(ctx, p)
	if err != nil {
		return nil, err
	}
	objs, err := b.db.ListObjects(ctx, cal.ID)
	if err != nil {
		return nil, err
	}
	out := make([]caldav.CalendarObject, 0, len(objs))
	for i := range objs {
		co, keep, err := b.toObject(owner.Email, cal.Slug, level, &objs[i])
		if err != nil {
			return nil, err
		}
		if !keep {
			continue // hidden from this viewer (CLASS:PRIVATE)
		}
		out = append(out, co)
	}
	return out, nil
}

// QueryCalendarObjects filters a calendar's objects against a calendar-query
// REPORT.
func (b *Backend) QueryCalendarObjects(ctx context.Context, path string, query *caldav.CalendarQuery) ([]caldav.CalendarObject, error) {
	all, err := b.ListCalendarObjects(ctx, path, &query.CompRequest)
	if err != nil {
		return nil, err
	}
	var out []caldav.CalendarObject
	for i := range all {
		ok, err := caldav.Match(query.CompFilter, &all[i])
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, all[i])
		}
	}
	return out, nil
}

// PutCalendarObject stores an object, honoring If-Match and If-None-Match.
func (b *Backend) PutCalendarObject(ctx context.Context, path string, cal *goical.Calendar, opts *caldav.PutCalendarObjectOptions) (*caldav.CalendarObject, error) {
	p := b.parsePath(path)
	_, calRow, err := b.requireWrite(ctx, p)
	if err != nil {
		return nil, err
	}
	// The response path must carry the owner's canonical email: the request
	// path is matched case-insensitively, so echoing the request's spelling
	// would hand sync clients a second URL for the same resource.
	owner, err := b.db.UserByID(ctx, calRow.UserID)
	if err != nil {
		return nil, err
	}

	blob, err := ical.Emit(cal)
	if err != nil {
		return nil, webdav.NewHTTPError(http.StatusBadRequest, err)
	}

	_, getErr := b.db.ObjectByHref(ctx, calRow.ID, p.object)
	// A lookup error other than "not found" is a real failure, not an absence.
	if getErr != nil && !errors.Is(getErr, storage.ErrNotFound) {
		return nil, getErr
	}
	exists := getErr == nil

	// ifMatchETag, when set, gates the write on a specific stored ETag. We hand
	// it to PutObjectIfMatch so the compare-and-swap happens inside the write
	// transaction; comparing existing.ETag here and then calling PutObject would
	// leave a window for a concurrent writer to clobber (lost update).
	var ifMatchETag string
	haveIfMatchETag := false
	switch {
	case opts != nil && opts.IfNoneMatch.IsSet():
		if exists {
			return nil, webdav.NewHTTPError(http.StatusPreconditionFailed, errors.New("resource exists"))
		}
	case opts != nil && opts.IfMatch.IsSet():
		if !exists {
			return nil, webdav.NewHTTPError(http.StatusPreconditionFailed, errors.New("resource does not exist"))
		}
		// "If-Match: *" requires only that the resource exists (checked above).
		// A specific ETag is verified atomically by PutObjectIfMatch below.
		if !opts.IfMatch.IsWildcard() {
			etag, err := opts.IfMatch.ETag()
			if err != nil {
				return nil, webdav.NewHTTPError(http.StatusBadRequest, err)
			}
			ifMatchETag = etag
			haveIfMatchETag = true
		}
	}

	var obj *storage.Object
	if haveIfMatchETag {
		obj, err = b.db.PutObjectIfMatch(ctx, calRow.ID, p.object, blob, ifMatchETag)
	} else {
		obj, err = b.db.PutObject(ctx, calRow.ID, p.object, blob)
	}
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrPreconditionFailed):
			return nil, webdav.NewHTTPError(http.StatusPreconditionFailed, err)
		case errors.Is(err, storage.ErrUIDConflict), errors.Is(err, storage.ErrUIDChanged):
			return nil, webdav.NewHTTPError(http.StatusConflict, err)
		case errors.Is(err, storage.ErrComponentSwap):
			return nil, webdav.NewHTTPError(http.StatusConflict, err)
		default:
			return nil, webdav.NewHTTPError(http.StatusBadRequest, err)
		}
	}

	// Auto-schedule: deliver invitations for events that carry attendees.
	// Failures here must not fail the PUT itself.
	if b.sched != nil && obj.HasScheduling {
		if authed, aerr := authedUser(ctx); aerr == nil {
			if res, oerr := b.sched.OnPut(ctx, obj, authed); oerr == nil && res != nil && res.Updated != nil {
				// Scheduling re-stored the object with SCHEDULE-STATUS
				// annotations; respond with the post-annotation ETag or the
				// client's next If-Match would fail.
				obj = res.Updated
			}
		}
	}

	return &caldav.CalendarObject{
		Path:          b.objectPath(owner.Email, calRow.Slug, obj.Href),
		ModTime:       obj.ModifiedAt,
		ContentLength: obj.SizeBytes,
		ETag:          obj.ETag,
	}, nil
}

// DeleteCalendarObject removes one object.
func (b *Backend) DeleteCalendarObject(ctx context.Context, path string) error {
	p := b.parsePath(path)
	_, cal, err := b.requireWrite(ctx, p)
	if err != nil {
		return err
	}
	// Send CANCEL to attendees before removing a scheduled event.
	if b.sched != nil {
		if obj, oerr := b.db.ObjectByHref(ctx, cal.ID, p.object); oerr == nil && obj.HasScheduling {
			if authed, aerr := authedUser(ctx); aerr == nil {
				_ = b.sched.OnDelete(ctx, obj, authed)
			}
		}
	}
	if err := b.db.DeleteObject(ctx, cal.ID, p.object); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return webdav.NewHTTPError(http.StatusNotFound, err)
		}
		return err
	}
	return nil
}
