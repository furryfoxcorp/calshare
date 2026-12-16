package web

import (
	"errors"
	"net/http"
	"strings"

	"github.com/furryfoxcorp/calshare/internal/account"
	"github.com/furryfoxcorp/calshare/internal/oidc"
	"github.com/furryfoxcorp/calshare/internal/storage"
)

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	user, _ := oidc.UserFromContext(r.Context())
	items, _ := s.db.InboxForUser(r.Context(), user.ID)
	s.render(w, "inbox", page{
		User:   user,
		Active: "inbox",
		Data:   struct{ Items []storage.InboxObject }{items},
	})
}

// handleInboxRespond accepts, declines, or dismisses an Inbox item. For a
// REQUEST, accept/decline records the response and delivers a REPLY to the
// organizer; dismiss just removes it.
func (s *Server) handleInboxRespond(w http.ResponseWriter, r *http.Request) {
	user, _ := oidc.UserFromContext(r.Context())
	href := r.FormValue("href")
	action := r.FormValue("action")
	uid := r.FormValue("uid")
	if href == "" {
		http.Error(w, "missing item", http.StatusBadRequest)
		return
	}

	switch action {
	case "accept", "decline", "tentative":
		if s.sched != nil && uid != "" {
			partstat := map[string]string{"accept": "ACCEPTED", "decline": "DECLINED", "tentative": "TENTATIVE"}[action]
			if err := s.sched.RespondLocal(r.Context(), user, uid, partstat); err != nil {
				// The response was not recorded. Keep the inbox item so the
				// user can retry instead of silently losing their answer.
				http.Error(w, "could not record your response", http.StatusInternalServerError)
				return
			}
		}
	}
	_ = s.db.DeleteInboxObject(r.Context(), user.ID, href)
	http.Redirect(w, r, "/inbox", http.StatusSeeOther)
}

func (s *Server) handleProfile(w http.ResponseWriter, r *http.Request) {
	user, _ := oidc.UserFromContext(r.Context())
	s.render(w, "profile", page{
		User:   user,
		Active: "profile",
		Data:   struct{ Zones []string }{commonZones},
	})
}

func (s *Server) handleUpdateProfile(w http.ResponseWriter, r *http.Request) {
	user, _ := oidc.UserFromContext(r.Context())
	tz := strings.TrimSpace(r.FormValue("display_tz"))
	if tz != "" {
		_ = s.db.SetDisplayTZ(r.Context(), user.ID, tz)
	}
	http.Redirect(w, r, "/profile", http.StatusSeeOther)
}

// handleDeleteAccount lets a signed-in user deactivate their own account. It
// arms the 30 day purge timer (selfService=true) and drops the user's
// sessions, same as an admin deactivation but self-initiated. The last admin
// cannot delete themselves; they must hand off admin first.
func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	user, ok := oidc.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if err := s.accounts().Deactivate(r.Context(), user, true); err != nil {
		if errors.Is(err, account.ErrLastAdmin) {
			http.Error(w, "the last admin cannot delete their own account; hand off admin first", http.StatusConflict)
			return
		}
		http.Error(w, "error", http.StatusInternalServerError)
		return
	}
	s.audited(r, "account.self_delete", "user", user.ID, nil)
	s.sessions.ClearSession(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// commonZones is a short list offered on the profile page.
var commonZones = []string{
	"UTC",
	"America/New_York", "America/Chicago", "America/Denver", "America/Los_Angeles",
	"Europe/London", "Europe/Paris", "Europe/Berlin", "Europe/Madrid",
	"Asia/Tokyo", "Asia/Shanghai", "Asia/Kolkata", "Australia/Sydney",
}
