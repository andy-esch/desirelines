package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	appauth "github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"google.golang.org/api/option"
)

type revocationVerifier func(context.Context, string) (*auth.Token, error)

func (f revocationVerifier) VerifyIDTokenAndCheckRevoked(ctx context.Context, token string) (*auth.Token, error) {
	return f(ctx, token)
}

func TestIdentityMiddleware(t *testing.T) {
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "")
	app, err := firebase.NewApp(t.Context(), &firebase.Config{ProjectID: "demo"}, option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	client, err := app.Auth(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	signedInAt := func(seconds int64) revocationVerifier {
		return func(context.Context, string) (*auth.Token, error) {
			return &auth.Token{
				UID: "uid", AuthTime: seconds, Firebase: auth.FirebaseInfo{SignInProvider: "password"},
				Claims: map[string]any{"email": "a@example.com", "email_verified": true},
			}, nil
		}
	}
	verified := signedInAt(1_800_000_000)
	for name, tc := range map[string]struct {
		header   string
		verifier RevocationVerifier
		status   int
	}{
		"verified":        {"Bearer good", verified, http.StatusOK},
		"no sign-in time": {"Bearer good", signedInAt(0), http.StatusOK},
		"no header":       {"", verified, http.StatusUnauthorized},
		"malformed token": {"Bearer not-a-jwt", client, http.StatusUnauthorized},
		"no UID": {"Bearer odd", revocationVerifier(func(context.Context, string) (*auth.Token, error) {
			return &auth.Token{}, nil
		}), http.StatusUnauthorized},
		"Firebase unreachable": {"Bearer good", revocationVerifier(func(context.Context, string) (*auth.Token, error) {
			return nil, errors.New("connection refused")
		}), http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			m, newErr := NewIdentityMiddleware(tc.verifier, slog.New(slog.DiscardHandler), nil, nil)
			if newErr != nil {
				t.Fatal(newErr)
			}
			reached := false
			handler := m.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				reached = true
				session, ok := GetSession(r.Context())
				want := appauth.Session{UID: "uid", Provider: "password", Email: "a@example.com", EmailVerified: true}
				if !ok || session != want {
					t.Errorf("session = %+v, %v", session, ok)
				}
				signedIn := time.Unix(1_800_000_000, 0)
				if name == "no sign-in time" {
					signedIn = time.Time{}
				}
				if !GetSignInTime(r.Context()).Equal(signedIn) {
					t.Errorf("sign-in time = %v, want %v", GetSignInTime(r.Context()), signedIn)
				}
				if GetUserID(r.Context()) != "" {
					t.Error("an unadmitted caller was given a user ID")
				}
			}))
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", http.NoBody)
			if tc.header != "" {
				r.Header.Set("Authorization", tc.header)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.status || reached != (tc.status == http.StatusOK) {
				t.Errorf("status %d, reached %v; want %d", w.Code, reached, tc.status)
			}
		})
	}
	if _, err = NewIdentityMiddleware(nil, slog.Default(), nil, nil); err == nil {
		t.Error("accepted no verifier")
	}
}
