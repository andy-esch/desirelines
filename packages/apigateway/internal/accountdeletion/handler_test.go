package accountdeletion

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/middleware"
)

// backend records the order of calls to both dependencies.
type backend struct {
	calls               []string
	markErr, publishErr error
	hangUp              func() // Runs once the account is marked.
}

func (b *backend) MarkDeleting(ctx context.Context, s auth.Session) error {
	b.calls = append(b.calls, "mark "+s.UID)
	if b.hangUp != nil {
		b.hangUp()
	}
	return cmp.Or(b.markErr, ctx.Err()) //nolint:wrapcheck // The handler matches its sentinels.
}

func (b *backend) PublishAccountDeletion(ctx context.Context, uid string) error {
	b.calls = append(b.calls, "publish "+uid)
	if _, bounded := ctx.Deadline(); !bounded {
		return errors.New("publish has no deadline")
	}
	return cmp.Or(b.publishErr, ctx.Err()) //nolint:wrapcheck // Test double.
}

func TestHandleDeletion(t *testing.T) {
	const confirmed = `{"confirm_uid":"uid"}`
	now := time.Unix(1_800_000_000, 0)
	email := auth.Session{UID: "uid", Provider: "password", Email: "a@example.com", EmailVerified: true}
	unverified, strava, noEmail := email, email, email
	noEmail.Email = ""
	unverified.EmailVerified = false
	strava.Provider = "custom"
	both := []string{"mark uid", "publish uid"}

	for name, tc := range map[string]struct {
		session  *auth.Session
		signedIn time.Time
		body     string
		backend  backend
		status   int
		code     string
		calls    []string
	}{
		"deletes the signed-in account": {&email, now.Add(-RecentSignIn), confirmed, backend{}, http.StatusAccepted, "", both},
		"no session":                    {nil, now, confirmed, backend{}, http.StatusUnauthorized, "UNAUTHORIZED", nil},
		"Strava sign-in":                {&strava, now, confirmed, backend{}, http.StatusForbidden, "EMAIL_SIGN_IN_REQUIRED", nil},
		"unverified email":              {&unverified, now, confirmed, backend{}, http.StatusForbidden, "EMAIL_SIGN_IN_REQUIRED", nil},
		"empty email":                   {&noEmail, now, confirmed, backend{}, http.StatusForbidden, "EMAIL_SIGN_IN_REQUIRED", nil},
		"slightly fast clock":           {&email, now.Add(maxClockSkew), confirmed, backend{}, http.StatusAccepted, "", both},
		"future sign-in":                {&email, now.Add(maxClockSkew + time.Second), confirmed, backend{}, http.StatusForbidden, "RECENT_SIGN_IN_REQUIRED", nil},
		"old sign-in":                   {&email, now.Add(-RecentSignIn - time.Second), confirmed, backend{}, http.StatusForbidden, "RECENT_SIGN_IN_REQUIRED", nil},
		"unknown sign-in time":          {&email, time.Time{}, confirmed, backend{}, http.StatusForbidden, "RECENT_SIGN_IN_REQUIRED", nil},
		"no body":                       {&email, now, "", backend{}, http.StatusBadRequest, "CONFIRMATION_REQUIRED", nil},
		"another account":               {&email, now, `{"confirm_uid":"victim"}`, backend{}, http.StatusBadRequest, "CONFIRMATION_REQUIRED", nil},
		"huge body":                     {&email, now, `{"x":"` + strings.Repeat("a", maxBodyBytes) + `","confirm_uid":"uid"}`, backend{}, http.StatusBadRequest, "CONFIRMATION_REQUIRED", nil},
		"no account":                    {&email, now, confirmed, backend{markErr: ErrNotFound}, http.StatusNotFound, "ACCOUNT_NOT_FOUND", both[:1]},
		"connected":                     {&email, now, confirmed, backend{markErr: ErrConnected}, http.StatusConflict, "PROVIDER_CONNECTED", both[:1]},
		"conflict":                      {&email, now, confirmed, backend{markErr: ErrConflict}, http.StatusConflict, "ACCOUNT_CONFLICT", both[:1]},
		"store down":                    {&email, now, confirmed, backend{markErr: errors.New("down")}, http.StatusServiceUnavailable, "DELETION_UNAVAILABLE", both[:1]},
		"publish failed":                {&email, now, confirmed, backend{publishErr: errors.New("down")}, http.StatusServiceUnavailable, "DELETION_UNAVAILABLE", both},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.backend.markErr != nil {
				tc.backend.markErr = fmt.Errorf("wrapped: %w", tc.backend.markErr)
			}
			var logs bytes.Buffer
			handler, err := NewHandler(&tc.backend, &tc.backend, slog.New(slog.NewJSONHandler(&logs, nil)))
			if err != nil {
				t.Fatal(err)
			}
			handler.now = func() time.Time { return now }
			ctx := middleware.WithSignInTime(t.Context(), tc.signedIn)
			if tc.session != nil {
				ctx = middleware.WithSession(ctx, *tc.session)
			}
			w := httptest.NewRecorder()
			handler.HandleDeletion(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/identity/deletion", strings.NewReader(tc.body)))

			var got struct{ Status, Code string }
			if parseErr := json.Unmarshal(w.Body.Bytes(), &got); parseErr != nil {
				t.Fatal(parseErr)
			}
			if w.Code != tc.status || got.Code != tc.code || !slices.Equal(tc.backend.calls, tc.calls) {
				t.Errorf("got %d %q after %v, want %d %q after %v", w.Code, got.Code, tc.backend.calls, tc.status, tc.code, tc.calls)
			}
			// Terraform alerts on this field.
			alerted := strings.Contains(logs.String(), `"account_deletion":"incomplete"`)
			if want := tc.status == http.StatusServiceUnavailable; alerted != want {
				t.Errorf("alert field logged = %v, want %v", alerted, want)
			}
			if tc.status == http.StatusAccepted && got.Status != "deleting" {
				t.Errorf("status = %q", got.Status)
			}
		})
	}
}

func TestClosingThePageDoesNotStrandTheAccount(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	b := &backend{hangUp: cancel}
	handler, err := NewHandler(b, b, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx = middleware.WithSignInTime(ctx, time.Now())
	ctx = middleware.WithSession(ctx, auth.Session{UID: "uid", Provider: "password", Email: "a@example.com", EmailVerified: true})
	w := httptest.NewRecorder()
	handler.HandleDeletion(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/identity/deletion", strings.NewReader(`{"confirm_uid":"uid"}`)))
	if w.Code != http.StatusAccepted {
		t.Errorf("status = %d after %v", w.Code, b.calls)
	}
}

func TestNewHandlerRequiresDependencies(t *testing.T) {
	if _, err := NewHandler(&backend{}, nil, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("a handler without a publisher would end access and never delete the data")
	}
}
