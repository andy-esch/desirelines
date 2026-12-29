//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	firebase "firebase.google.com/go/v4"
	firebaseauth "firebase.google.com/go/v4/auth"
	firebaseadapter "github.com/andy-esch/desirelines/packages/apigateway/adapters/firebase"
	firestoreadapter "github.com/andy-esch/desirelines/packages/apigateway/adapters/firestore"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"github.com/andy-esch/desirelines/packages/apigateway/middleware"
	"github.com/andy-esch/desirelines/packages/shared/firestoretest"
)

const testProject = "demo-test-project"

// environment is the owner command and the admission endpoint sharing one
// Firestore database and the Auth emulator, with real Firebase tokens between.
type environment struct {
	database string
	logins   *firebaseauth.Client
	endpoint http.Handler
}

func newEnvironment(t *testing.T) *environment {
	t.Helper()
	t.Setenv("GCP_PROJECT_ID", testProject)
	database := fmt.Sprintf("invite-%d", time.Now().UnixNano())
	t.Setenv("FIRESTORE_DATABASE", database)
	db := firestoretest.NewClient(t)
	host := os.Getenv("FIREBASE_AUTH_EMULATOR_HOST")
	if !strings.HasPrefix(host, "127.0.0.1:") && !strings.HasPrefix(host, "localhost:") {
		t.Fatal("local Auth emulator required")
	}
	gate := map[string]any{"invitations": true, "enrollment": false, "connections": false}
	if _, err := db.Doc("identity_migration/independent_accounts").Set(t.Context(), gate); err != nil {
		t.Fatal(err)
	}
	app, err := firebase.NewApp(t.Context(), &firebase.Config{ProjectID: testProject})
	if err != nil {
		t.Fatal(err)
	}
	logins, err := app.Auth(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	identity, err := middleware.NewIdentityMiddleware(logins, logger, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := firebaseadapter.NewLoginReader(t.Context(), testProject, host)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := invitation.NewHandler(firestoreadapter.NewInvitationStore(db), reader, logger)
	if err != nil {
		t.Fatal(err)
	}
	return &environment{database, logins, identity.Middleware(http.HandlerFunc(handler.HandleAdmission))}
}

func (e *environment) command(t *testing.T, mode, email string) (map[string]any, error) {
	t.Helper()
	args := []string{mode, "--project=" + testProject, "--database=" + e.database}
	if mode != modeList {
		args = append(args, "--confirm-project="+testProject, "--email="+email)
	}
	if mode == modeIssue {
		args = append(args, "--app-url=https://app.example.com", "--issued-by=owner")
	}
	var out bytes.Buffer
	if err := run(t.Context(), args, &out); err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("output %q: %v", out.String(), err)
	}
	return result, nil
}

func (e *environment) admit(t *testing.T, token string) (status int, code string) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/identity/admission", http.NoBody)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	e.endpoint.ServeHTTP(w, r)
	var body struct{ Code string }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return w.Code, body.Code
}

// authEmulator calls the public API the browser SDK uses.
func authEmulator(t *testing.T, method, path string, body, result any) {
	t.Helper()
	var encoded []byte
	if method == http.MethodPost {
		var err error
		if encoded, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	r, err := http.NewRequestWithContext(t.Context(), method, "http://"+os.Getenv("FIREBASE_AUTH_EMULATOR_HOST")+path, bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
	}
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("%s: %d %s %v", path, response.StatusCode, data, err)
	}
	if err = json.Unmarshal(data, result); err != nil {
		t.Fatal(err)
	}
}

type login struct{ IDToken, LocalID string }

const accounts = "/identitytoolkit.googleapis.com/v1/accounts:"

// signInWithLink follows the newest emailed link for an address.
func signInWithLink(t *testing.T, email string) login {
	t.Helper()
	authEmulator(t, http.MethodPost, accounts+"sendOobCode?key=fake", map[string]any{
		"requestType": "EMAIL_SIGNIN", "email": email, "continueUrl": "https://app.example.com/auth/email", "canHandleCodeInApp": true,
	}, &struct{}{})
	var sent struct {
		OOBCodes []struct{ Email, OOBCode string }
	}
	authEmulator(t, http.MethodGet, "/emulator/v1/projects/"+testProject+"/oobCodes", nil, &sent)
	code := ""
	for _, message := range sent.OOBCodes {
		if message.Email == email {
			code = message.OOBCode
		}
	}
	var result login
	authEmulator(t, http.MethodPost, accounts+"signInWithEmailLink?key=fake", map[string]any{"email": email, "oobCode": code}, &result)
	return result
}

func (e *environment) address(t *testing.T, name string) string {
	t.Helper()
	email := fmt.Sprintf("%s-%d@example.com", name, time.Now().UnixNano())
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		if user, err := e.logins.GetUserByEmail(ctx, email); err == nil {
			if deleteErr := e.logins.DeleteUser(ctx, user.UID); deleteErr != nil {
				t.Errorf("delete test login: %v", deleteErr)
			}
		}
	})
	return email
}

func TestInviteeSignsInAndIsAdmitted(t *testing.T) {
	e := newEnvironment(t)
	email := e.address(t, "invitee")
	issued, err := e.command(t, modeIssue, email)
	if err != nil || issued["outcome"] != "issued" || issued["sign_in_url"] != "https://app.example.com/auth/email" {
		t.Fatalf("issue = %v, %v", issued, err)
	}
	invitee := signInWithLink(t, email)
	// The login now exists, but repeating an open invitation is still harmless.
	if again, repeatErr := e.command(t, modeIssue, email); repeatErr != nil || again["outcome"] != "already_open" {
		t.Errorf("repeat issue = %v, %v", again, repeatErr)
	}
	for range 2 {
		if status, code := e.admit(t, invitee.IDToken); status != http.StatusOK {
			t.Fatalf("admission = %d %s", status, code)
		}
	}
	listed, err := e.command(t, modeList, "")
	if err != nil || listed["outcome"] != "claimed" || listed["claimed_uid"] != invitee.LocalID {
		t.Errorf("list = %v, %v", listed, err)
	}
	if _, err = e.command(t, modeRevoke, email); err == nil || !strings.Contains(err.Error(), invitee.LocalID) {
		t.Errorf("revoke after claim = %v", err)
	}
}

func TestUninvitedAndRevokedAreDenied(t *testing.T) {
	e := newEnvironment(t)
	if status, code := e.admit(t, signInWithLink(t, e.address(t, "stranger")).IDToken); status != http.StatusForbidden || code != "NOT_INVITED" {
		t.Errorf("uninvited = %d %s", status, code)
	}
	email := e.address(t, "revoked")
	for _, mode := range []string{modeIssue, modeRevoke} {
		if _, err := e.command(t, mode, email); err != nil {
			t.Fatal(err)
		}
	}
	if status, code := e.admit(t, signInWithLink(t, email).IDToken); status != http.StatusForbidden || code != "INVITATION_REVOKED" {
		t.Errorf("revoked = %d %s", status, code)
	}
}

func TestExistingLoginNeedsReview(t *testing.T) {
	e := newEnvironment(t)
	email := e.address(t, "existing")
	existing := signInWithLink(t, email)
	if _, err := e.command(t, modeIssue, email); err == nil || !strings.Contains(err.Error(), existing.LocalID) {
		t.Errorf("issue = %v", err)
	}
}

// Someone else can register an invited address with a password. Until the address
// is verified, that session must not claim the invitation.
func TestUnverifiedPasswordCannotClaim(t *testing.T) {
	e := newEnvironment(t)
	email := e.address(t, "squatted")
	if _, err := e.command(t, modeIssue, email); err != nil {
		t.Fatal(err)
	}
	var squatter login
	authEmulator(t, http.MethodPost, accounts+"signUp?key=fake", map[string]any{"email": email, "password": t.Name(), "returnSecureToken": true}, &squatter)
	if status, code := e.admit(t, squatter.IDToken); status != http.StatusForbidden || code != "EMAIL_SIGN_IN_REQUIRED" {
		t.Errorf("unverified password = %d %s", status, code)
	}
}

// Firebase will email a verification link for a login someone else registered. If the
// invitee opens it, that person's session looks like a link's, and removing the password
// doesn't end it. On the hosted service a later sign-in link reuses this login. The
// emulator makes a separate one, so it can't show that step.
func TestVerifiedPasswordCannotClaim(t *testing.T) {
	e := newEnvironment(t)
	email := e.address(t, "verified")
	if _, err := e.command(t, modeIssue, email); err != nil {
		t.Fatal(err)
	}
	credentials := map[string]any{"email": email, "password": t.Name(), "returnSecureToken": true}
	var squatter login
	authEmulator(t, http.MethodPost, accounts+"signUp?key=fake", credentials, &squatter)
	if _, err := e.logins.UpdateUser(t.Context(), squatter.LocalID, (&firebaseauth.UserToUpdate{}).EmailVerified(true)); err != nil {
		t.Fatal(err)
	}
	authEmulator(t, http.MethodPost, accounts+"signInWithPassword?key=fake", credentials, &squatter)
	refused := func(stage string) {
		t.Helper()
		if status, code := e.admit(t, squatter.IDToken); status != http.StatusConflict || code != "ADMISSION_CONFLICT" {
			t.Errorf("%s = %d %s", stage, status, code)
		}
	}
	refused("verified password")
	authEmulator(t, http.MethodPost, accounts+"update?key=fake", map[string]any{
		"idToken": squatter.IDToken, "deleteProvider": []string{"password"},
	}, &struct{}{})
	refused("password removed")
	if listed, err := e.command(t, modeList, ""); err != nil || listed["outcome"] != "pending" {
		t.Errorf("list = %v, %v", listed, err)
	}
}

// A password set after admission must not lock the person out.
func TestPasswordAddedAfterAdmissionKeepsAccess(t *testing.T) {
	e := newEnvironment(t)
	email := e.address(t, "later")
	if _, err := e.command(t, modeIssue, email); err != nil {
		t.Fatal(err)
	}
	invitee := signInWithLink(t, email)
	if status, code := e.admit(t, invitee.IDToken); status != http.StatusOK {
		t.Fatalf("admission = %d %s", status, code)
	}
	var updated login
	authEmulator(t, http.MethodPost, accounts+"update?key=fake", map[string]any{
		"idToken": invitee.IDToken, "password": t.Name(), "returnSecureToken": true,
	}, &updated)
	if status, code := e.admit(t, updated.IDToken); status != http.StatusOK {
		t.Errorf("after setting a password = %d %s", status, code)
	}
}

// An unexpired token must stop working once its login is disabled or revoked.
func TestWithdrawnLoginIsRejected(t *testing.T) {
	for name, withdraw := range map[string]func(context.Context, *firebaseauth.Client, string) error{
		"disabled": func(ctx context.Context, logins *firebaseauth.Client, uid string) error {
			_, err := logins.UpdateUser(ctx, uid, (&firebaseauth.UserToUpdate{}).Disabled(true))
			return err
		},
		"revoked": func(ctx context.Context, logins *firebaseauth.Client, uid string) error {
			// Revocation has one-second precision and spares tokens from that second.
			time.Sleep(1100 * time.Millisecond)
			return logins.RevokeRefreshTokens(ctx, uid)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnvironment(t)
			email := e.address(t, name)
			if _, err := e.command(t, modeIssue, email); err != nil {
				t.Fatal(err)
			}
			invitee := signInWithLink(t, email)
			if err := withdraw(t.Context(), e.logins, invitee.LocalID); err != nil {
				t.Fatal(err)
			}
			if status, _ := e.admit(t, invitee.IDToken); status != http.StatusUnauthorized {
				t.Errorf("admission = %d", status)
			}
		})
	}
}
