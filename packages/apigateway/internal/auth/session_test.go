package auth

import (
	"errors"
	"testing"

	firebase "firebase.google.com/go/v4/auth"
)

func TestSessionAdmission(t *testing.T) {
	const uid = "app-user"
	const email = "owner@example.test"
	active := map[string]any{"state": "active"}
	moved := map[string]any{"state": "active", "sign_in_email": email, "bridge_retired_at": true}
	custom := Session{UID: uid, Provider: "custom"}
	verified := Session{UID: uid, Provider: "password", Email: email, EmailVerified: true}
	for _, tc := range []struct {
		name    string
		session Session
		account map[string]any
		legacy  bool
		want    bool
		wantErr error
	}{
		{"legacy parent absent", custom, nil, true, true, nil},
		{"missing parent and connection", custom, nil, false, false, nil},
		{"no bridge", custom, active, false, false, nil},
		{"seeded bridge", custom, map[string]any{"state": "active", "bridge_retired_at": nil}, false, true, nil},
		{"retired bridge", custom, moved, true, false, ErrSignInRetired},
		{"deleting", custom, map[string]any{"state": "deleting"}, true, false, nil},
		{"malformed state", custom, map[string]any{"state": true}, true, false, nil},
		{"verified address", verified, moved, false, true, nil},
		{"email on legacy", verified, nil, true, false, nil},
		{"unverified email", Session{UID: uid, Provider: "password", Email: email}, moved, false, false, nil},
		{"changed address", Session{UID: uid, Provider: "password", Email: "new@example.test", EmailVerified: true}, moved, false, false, nil},
		{"empty email", Session{UID: uid, Provider: "password", EmailVerified: true}, active, false, false, nil},
		{"other provider", Session{UID: uid, Provider: "google.com", Email: email, EmailVerified: true}, moved, false, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.session.Check(tc.account, tc.legacy)
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Errorf("allowed = %v, err = %v, want %v, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestSessionFromTokenRejectsMalformedClaims(t *testing.T) {
	token := &firebase.Token{UID: "app-user", Firebase: firebase.FirebaseInfo{SignInProvider: "password"},
		Claims: map[string]any{"email": "owner@example.test", "email_verified": "true"}}
	if SessionFromToken(token).EmailVerified {
		t.Fatal("string verification claim accepted")
	}
}
