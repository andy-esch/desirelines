package invitation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/middleware"
)

type fakeAdmitter struct {
	err   error
	calls []Claimant
}

func (f *fakeAdmitter) Admit(_ context.Context, c *Claimant) error {
	f.calls = append(f.calls, *c)
	return f.err
}

type fakeLogins struct {
	login *Login
	err   error
}

func (f *fakeLogins) Login(context.Context, string) (*Login, error) {
	return f.login, f.err
}

const testEmail = "New@example.com"

func emailSession() auth.Session {
	return auth.Session{UID: "uid", Provider: "password", Email: testEmail, EmailVerified: true}
}

func emailLogin() *Login {
	return &Login{
		Email: testEmail, EmailVerified: true, UsedEmailLink: true, Providers: []string{"password"},
		CreatedAt: time.UnixMilli(1_800_000_000_123),
	}
}

func serve(t *testing.T, admitter *fakeAdmitter, logins *fakeLogins, session *auth.Session) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var logs bytes.Buffer
	handler, err := NewHandler(admitter, logins, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/identity/admission", strings.NewReader(`{"email":"victim@example.com"}`))
	if session != nil {
		r = r.WithContext(middleware.WithSession(r.Context(), *session))
	}
	w := httptest.NewRecorder()
	handler.HandleAdmission(w, r)
	return w, logs.String()
}

func TestAdmissionResponses(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{nil, http.StatusOK, ""},
		{ErrNotInvited, http.StatusForbidden, "NOT_INVITED"},
		{fmt.Errorf("admit session: %w", ErrExpired), http.StatusForbidden, "INVITATION_EXPIRED"},
		{ErrRevoked, http.StatusForbidden, "INVITATION_REVOKED"},
		{ErrConflict, http.StatusConflict, "ADMISSION_CONFLICT"},
		{errors.New("firestore down"), http.StatusServiceUnavailable, "AUTHORIZATION_UNAVAILABLE"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			session, admitter := emailSession(), &fakeAdmitter{err: tc.err}
			w, logs := serve(t, admitter, &fakeLogins{login: emailLogin()}, &session)
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != tc.status || (tc.code != "" && body["code"] != tc.code) || (tc.code == "" && body["status"] != "admitted") {
				t.Errorf("got %d %v", w.Code, body)
			}
			if len(admitter.calls) != 1 || admitter.calls[0].Session != session || !admitter.calls[0].LinkOnly ||
				admitter.calls[0].LoginCreatedAt.UnixMilli() != 1_800_000_000_123 {
				t.Errorf("claimant = %+v", admitter.calls)
			}
			if strings.Contains(strings.ToLower(logs), "@example.com") {
				t.Errorf("address logged: %s", logs)
			}
		})
	}
}

func TestAdmissionRequiresVerifiedEmailSession(t *testing.T) {
	custom, unverified, missing := emailSession(), emailSession(), emailSession()
	custom.Provider, unverified.EmailVerified, missing.Email = "custom", false, ""
	for name, tc := range map[string]struct {
		session *auth.Session
		status  int
	}{
		"no session": {nil, http.StatusUnauthorized},
		"custom":     {&custom, http.StatusForbidden},
		"unverified": {&unverified, http.StatusForbidden},
		"no email":   {&missing, http.StatusForbidden},
	} {
		admitter := &fakeAdmitter{}
		w, _ := serve(t, admitter, &fakeLogins{login: emailLogin()}, tc.session)
		if w.Code != tc.status || len(admitter.calls) != 0 {
			t.Errorf("%s: status %d, %d admission calls", name, w.Code, len(admitter.calls))
		}
	}
}

func TestAdmissionStopsWhenLoginCannotBeRead(t *testing.T) {
	session, admitter := emailSession(), &fakeAdmitter{}
	w, _ := serve(t, admitter, &fakeLogins{err: errors.New("unavailable")}, &session)
	if w.Code != http.StatusServiceUnavailable || len(admitter.calls) != 0 {
		t.Errorf("status %d, %d admission calls", w.Code, len(admitter.calls))
	}
}

func TestOnlyACurrentLinkOnlyLoginCanClaim(t *testing.T) {
	for name, change := range map[string]func(*Login){
		"disabled":        func(l *Login) { l.Disabled = true },
		"unverified":      func(l *Login) { l.EmailVerified = false },
		"changed address": func(l *Login) { l.Email = "other@example.com" },
		"extra provider":  func(l *Login) { l.Providers = append(l.Providers, "google.com") },
		"ever a password": func(l *Login) { l.EverHadPassword = true },
		"never a link":    func(l *Login) { l.UsedEmailLink = false },
	} {
		login := emailLogin()
		change(login)
		if newClaimant(emailSession(), login).LinkOnly {
			t.Errorf("%s: accepted", name)
		}
	}
	if newClaimant(emailSession(), nil).LinkOnly {
		t.Error("missing login accepted")
	}
}

func TestNewHandlerRequiresDependencies(t *testing.T) {
	if _, err := NewHandler(nil, &fakeLogins{}, slog.Default()); err == nil {
		t.Error("accepted no admitter")
	}
	if _, err := NewHandler(&fakeAdmitter{}, nil, slog.Default()); err == nil {
		t.Error("accepted no login reader")
	}
}
