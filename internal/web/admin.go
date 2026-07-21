package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/furryfoxcorp/calshare/internal/account"
	"github.com/furryfoxcorp/calshare/internal/ical"
	"github.com/furryfoxcorp/calshare/internal/oidc"
	"github.com/furryfoxcorp/calshare/internal/storage"
)

// formInt64 parses a form value as a base-10 int64, returning 0 if the value
// is absent or malformed.
func formInt64(r *http.Request, name string) int64 {
	v, err := strconv.ParseInt(r.FormValue(name), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	user, _ := oidc.UserFromContext(r.Context())
	if !user.IsAdmin {
		http.Error(w, "admins only", http.StatusForbidden)
		return
	}
	users, _ := s.db.AllUsers(r.Context())
	events, _ := s.db.ListAuditEvents(r.Context(), 100)
	queue, _ := s.db.RecentIMIP(r.Context(), 50)
	s.render(w, "admin", page{
		User:   user,
		Active: "admin",
		Data: struct {
			Users  []storage.User
			Audit  []storage.AuditEvent
			Queue  []storage.IMIPMessage
			IMAPOn bool
		}{users, events, queue, false},
	})
}

func (s *Server) handleEventDetail(w http.ResponseWriter, r *http.Request) {
	user, _ := oidc.UserFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	obj, err := s.db.ObjectByID(r.Context(), id)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	cal, err := s.db.CalendarByID(r.Context(), obj.CalendarID)
	if err != nil || cal.UserID != user.ID {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	attendees, _ := s.db.AttendeesForObject(r.Context(), obj.ID)
	summary := ""
	if parsed, perr := ical.Parse(obj.Blob); perr == nil {
		for _, c := range parsed.Cal.Children {
			if c.Name == ical.CompEvent {
				if p := c.Props.Get("SUMMARY"); p != nil {
					summary = p.Value
				}
				break
			}
		}
	}
	s.render(w, "event_detail", page{
		User:   user,
		Active: "calendars",
		Data: struct {
			Object    *storage.Object
			Summary   string
			Attendees []storage.AttendeeState
		}{obj, summary, attendees},
	})
}

// handleResendInvite re-queues an iMIP invitation for an external attendee.
func (s *Server) handleResendInvite(w http.ResponseWriter, r *http.Request) {
	user, _ := oidc.UserFromContext(r.Context())
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	obj, err := s.db.ObjectByID(r.Context(), id)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	cal, err := s.db.CalendarByID(r.Context(), obj.CalendarID)
	if err != nil || cal.UserID != user.ID {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if s.sched != nil {
		_, _ = s.sched.OnPut(r.Context(), obj, user)
	}
	http.Redirect(w, r, "/events/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

// handleDeactivateUser reversibly blocks a user's access. It is admin-only and
// leaves the purge timer unset (the admin, not the sweep, decides when the
// account is gone for good).
func (s *Server) handleDeactivateUser(w http.ResponseWriter, r *http.Request) {
	actor, ok := oidc.UserFromContext(r.Context())
	if !ok || !actor.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	target, err := s.db.UserByID(r.Context(), formInt64(r, "user_id"))
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err := s.accounts().Deactivate(r.Context(), target, false); err != nil {
		if errors.Is(err, account.ErrLastAdmin) {
			http.Error(w, "cannot deactivate the last admin", http.StatusConflict)
			return
		}
		http.Error(w, "error", http.StatusInternalServerError)
		return
	}
	s.audited(r, "user.deactivate", "user", target.ID, nil)
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// handleRestoreUser reverses a deactivation.
func (s *Server) handleRestoreUser(w http.ResponseWriter, r *http.Request) {
	actor, ok := oidc.UserFromContext(r.Context())
	if !ok || !actor.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	target, err := s.db.UserByID(r.Context(), formInt64(r, "user_id"))
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err := s.accounts().Restore(r.Context(), target); err != nil {
		http.Error(w, "error", http.StatusInternalServerError)
		return
	}
	s.audited(r, "user.restore", "user", target.ID, nil)
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// handlePurgeUser irreversibly deletes a user. It requires the admin to type
// the target's email as confirmation so a purge cannot happen from a stray
// click.
func (s *Server) handlePurgeUser(w http.ResponseWriter, r *http.Request) {
	actor, ok := oidc.UserFromContext(r.Context())
	if !ok || !actor.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	target, err := s.db.UserByID(r.Context(), formInt64(r, "user_id"))
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if !strings.EqualFold(strings.TrimSpace(r.FormValue("confirm_email")), target.Email) {
		http.Error(w, "confirmation email does not match", http.StatusBadRequest)
		return
	}
	if err := s.accounts().Purge(r.Context(), target, actor); err != nil {
		switch {
		case errors.Is(err, account.ErrLastAdmin):
			http.Error(w, "cannot purge the last admin", http.StatusConflict)
		case errors.Is(err, account.ErrSelfPurge):
			http.Error(w, "an admin cannot purge their own account", http.StatusConflict)
		default:
			http.Error(w, "error", http.StatusInternalServerError)
		}
		return
	}
	s.audited(r, "user.purge", "user", target.ID, map[string]any{"email": target.Email})
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}
