package auth

import (
	firebase "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
)

// Session is the complete authorization input. Keep it comparable so a cached
// decision cannot be reused by another provider or email on the same UID.
type Session struct {
	UID           string
	Provider      string
	Email         string
	EmailVerified bool
}

// SessionFromToken reads the identity fields of a verified Firebase ID token.
func SessionFromToken(t *firebase.Token) Session {
	email, hasEmail := t.Claims["email"].(string)
	verified, hasVerification := t.Claims["email_verified"].(bool)
	return Session{
		UID:           t.UID,
		Provider:      t.Firebase.SignInProvider,
		Email:         email,
		EmailVerified: hasEmail && hasVerification && verified,
	}
}

// ValidUID reports whether this UID can safely address a Firestore document.
func (s Session) ValidUID() bool {
	return activityconnection.ValidateUID(s.UID) == nil
}

// Check mirrors isAdmittedOwner in firestore.rules after the allowlist check.
// An active legacy connection can stand in for a missing parent during rollout.
// A retired bridge returns ErrSignInRetired so the caller can direct users to email.
func (s Session) Check(account map[string]any, legacy bool) (bool, error) {
	if account == nil {
		return s.Provider == "custom" && legacy, nil
	}
	if account["state"] != "active" {
		return false, nil
	}
	switch s.Provider {
	case "custom":
		// Only an explicitly seeded bridge can authorize a custom session.
		retiredAt, hasBridge := account["bridge_retired_at"]
		if retiredAt != nil {
			return false, ErrSignInRetired
		}
		return hasBridge && account["sign_in_email"] == nil, nil
	case "password":
		return s.EmailVerified && s.Email != "" && account["sign_in_email"] == s.Email, nil
	default:
		return false, nil
	}
}
