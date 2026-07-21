package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/furryfoxcorp/calshare/internal/audit"
	"github.com/furryfoxcorp/calshare/internal/oidc"
	"github.com/furryfoxcorp/calshare/internal/storage"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestWebClientIPTrustProxy(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.5:4321"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")

	if got := webClientIP(r, false); got != "10.0.0.5:4321" {
		t.Errorf("trust disabled: webClientIP = %q, want RemoteAddr 10.0.0.5:4321", got)
	}
	if got := webClientIP(r, true); got != "1.2.3.4" {
		t.Errorf("trust enabled: webClientIP = %q, want XFF 1.2.3.4", got)
	}
}

// TestAuditClientIPHonorsTrustProxy proves the trust-proxy flag is wired through
// the web Server into recorded audit events.
func TestAuditClientIPHonorsTrustProxy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		trustProxy bool
		want       string
	}{
		{"disabled ignores forged XFF", false, "10.0.0.5:4321"},
		{"enabled honors XFF", true, "1.2.3.4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := storage.Open(filepath.Join(t.TempDir(), "web.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			if _, err := db.Migrate(context.Background()); err != nil {
				t.Fatal(err)
			}
			u, err := db.UpsertUserOnLogin(context.Background(), "sub", "owner@example.com", "Owner")
			if err != nil {
				t.Fatal(err)
			}
			key := []byte("0123456789abcdef0123456789abcdef")
			sessions := oidc.NewManager(db, key, false)
			srv := NewServer(db, sessions, nil, audit.New(db, testLogger()), nil, nil, "https://calendar.example.com")
			srv.SetTrustProxy(tc.trustProxy)
			mux := http.NewServeMux()
			srv.Register(mux)

			rec := httptest.NewRecorder()
			sessions.StartSession(rec, httptest.NewRequest("GET", "/", nil), u.ID)
			cookie := rec.Result().Cookies()[0]

			v, _ := db.CreateView(context.Background(), &storage.View{UserID: u.ID, Name: "V", Preset: "busy"})
			req := httptest.NewRequest("POST", "/views/"+itoa(v.ID)+"/tokens", strings.NewReader("label=Zoe"))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.RemoteAddr = "10.0.0.5:4321"
			req.Header.Set("X-Forwarded-For", "1.2.3.4")
			req.AddCookie(cookie)
			mux.ServeHTTP(httptest.NewRecorder(), req)

			events, _ := db.ListAuditEvents(context.Background(), 10)
			if len(events) == 0 {
				t.Fatal("no audit events recorded")
			}
			if events[0].ClientIP != tc.want {
				t.Errorf("recorded ClientIP = %q, want %q", events[0].ClientIP, tc.want)
			}
		})
	}
}

func TestDevLoginPasswordComparison(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "web.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	key := []byte("0123456789abcdef0123456789abcdef")
	sessions := oidc.NewManager(db, key, false)
	srv := NewServer(db, sessions, nil, nil, nil, nil, "https://calendar.example.com")
	srv.EnableDevLogin("dev@localhost", "s3cret-password")
	mux := http.NewServeMux()
	srv.Register(mux)

	// Wrong password: no session, error page rendered.
	wrong := httptest.NewRequest("POST", "/dev-login", strings.NewReader("password=nope"))
	wrong.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	wrec := httptest.NewRecorder()
	mux.ServeHTTP(wrec, wrong)
	if len(wrec.Result().Cookies()) != 0 {
		t.Error("wrong password produced a session cookie")
	}
	if !strings.Contains(wrec.Body.String(), "Wrong development password") {
		t.Errorf("wrong password did not render the error page:\n%s", wrec.Body.String())
	}

	// Correct password: authenticates and starts a session.
	ok := httptest.NewRequest("POST", "/dev-login", strings.NewReader("password=s3cret-password"))
	ok.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	orec := httptest.NewRecorder()
	mux.ServeHTTP(orec, ok)
	if orec.Code != http.StatusSeeOther {
		t.Fatalf("correct password status = %d, want 303", orec.Code)
	}
	if len(orec.Result().Cookies()) == 0 {
		t.Error("correct password did not start a session")
	}
}

// TestDevLoginRejectsDeactivatedUser proves the dev-login path checks
// DeactivatedAt the same way the OIDC callback does, so a deactivated user
// cannot bypass the block by using the local dev password sign-in.
func TestDevLoginRejectsDeactivatedUser(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "web.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Pre-create the dev-login user, deactivated, so UpsertUserOnLogin finds
	// it already marked deactivated_at (matching a real deactivate-then-try-
	// to-log-back-in scenario).
	u, err := db.UpsertUserOnLogin(context.Background(), "dev|dev@localhost", "dev@localhost", "Dev")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DeactivateUser(context.Background(), u.ID, nil); err != nil {
		t.Fatal(err)
	}

	key := []byte("0123456789abcdef0123456789abcdef")
	sessions := oidc.NewManager(db, key, false)
	srv := NewServer(db, sessions, nil, nil, nil, nil, "https://calendar.example.com")
	srv.EnableDevLogin("dev@localhost", "s3cret-password")
	mux := http.NewServeMux()
	srv.Register(mux)

	req := httptest.NewRequest("POST", "/dev-login", strings.NewReader("password=s3cret-password"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if len(rec.Result().Cookies()) != 0 {
		t.Error("deactivated user was granted a session cookie")
	}
	if !strings.Contains(rec.Body.String(), "deactivated") {
		t.Errorf("response did not mention deactivation:\n%s", rec.Body.String())
	}
}

func TestUpdateViewRejectsBlankName(t *testing.T) {
	h := setup(t)
	v, _ := h.db.CreateView(context.Background(), &storage.View{UserID: h.user.ID, Name: "Original", Preset: "busy"})

	rec := h.req(t, "POST", "/views/"+itoa(v.ID), "name=+&preset=full")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("blank-name update status = %d, want 400", rec.Code)
	}
	updated, _ := h.db.ViewByID(context.Background(), v.ID)
	if updated.Name != "Original" {
		t.Errorf("blank name overwrote view name: got %q, want %q", updated.Name, "Original")
	}
}
