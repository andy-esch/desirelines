// Package invitation defines invite-only admission for email sign-in: what an
// invitation is, and the rules for turning one into app access.
//
// Invitations are server-only Firestore records. The owner command issues and
// revokes them; the admission endpoint claims them. A Firebase login on its own
// never grants access.
package invitation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/mail"
	"strings"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
)

// Firestore location of the feature gates, beside the legacy admission control.
const (
	InvitationsCollection = "invitations"
	GateDocument          = "independent_accounts"
)

// Invitation states. Expiry is derived from ExpiresAt, not stored.
const (
	Pending = "pending"
	Claimed = "claimed"
	Revoked = "revoked"
)

// Admission denials. Any other error means the check itself was unavailable.
var (
	ErrNotInvited = errors.New("not invited")
	ErrExpired    = errors.New("invitation expired")
	ErrRevoked    = errors.New("invitation revoked")
	// ErrConflict needs owner review: accounts are never merged by email.
	ErrConflict = errors.New("identity conflicts with an existing account or login")
)

// Command refusals.
var (
	ErrDisabled       = errors.New("invitations are disabled in this environment")
	ErrAlreadyClaimed = errors.New("invitation already claimed")
	ErrNotFound       = errors.New("invitation not found")
)

// maxEmailLength is the longest address SMTP can deliver to (RFC 5321).
const maxEmailLength = 254

// Record is one invitation, stored at invitations/{DocumentID(Email)}.
type Record struct {
	Email      string     `firestore:"email" json:"email"`
	Status     string     `firestore:"status" json:"status"`
	IssuedAt   time.Time  `firestore:"issued_at" json:"issued_at"`
	ExpiresAt  time.Time  `firestore:"expires_at" json:"expires_at"`
	IssuedBy   string     `firestore:"issued_by" json:"issued_by"`
	ClaimedUID string     `firestore:"claimed_uid" json:"claimed_uid,omitempty"`
	ClaimedAt  *time.Time `firestore:"claimed_at" json:"claimed_at,omitempty"`
	RevokedAt  *time.Time `firestore:"revoked_at" json:"revoked_at,omitempty"`
}

// Validate rejects records the command and endpoint could not have written.
func (r *Record) Validate() error {
	email, err := NormalizeEmail(r.Email)
	if err != nil || email != r.Email {
		return errors.New("invalid invitation email")
	}
	if r.Status != Pending && r.Status != Claimed && r.Status != Revoked {
		return errors.New("invalid invitation status")
	}
	if r.IssuedAt.IsZero() || !r.ExpiresAt.After(r.IssuedAt) {
		return errors.New("invalid invitation times")
	}
	if (r.Status == Claimed) != (r.ClaimedUID != "") {
		return errors.New("invalid invitation claim")
	}
	return nil
}

// Open reports whether the invitation can still be claimed.
func (r *Record) Open(now time.Time) bool {
	return r.Status == Pending && now.Before(r.ExpiresAt)
}

// NormalizeEmail trims and lowercases a bare address. It applies no
// provider-specific folding, so dots and plus tags stay significant.
func NormalizeEmail(raw string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(raw))
	parsed, err := mail.ParseAddress(email)
	if err != nil || parsed.Address != email || len(email) > maxEmailLength {
		return "", errors.New("a single plain email address is required")
	}
	return email, nil
}

// DocumentID keys an invitation by a digest, keeping addresses out of paths and
// the logs that record them.
func DocumentID(normalizedEmail string) string {
	sum := sha256.Sum256([]byte(normalizedEmail))
	return hex.EncodeToString(sum[:])
}

// Claimant is a verified email session asking for access.
type Claimant struct {
	Session auth.Session
	// LoginCreatedAt is when Firebase created the login. One older than the
	// invitation may not belong to the invitee.
	LoginCreatedAt time.Time
	// LinkOnly reports that the current login is enabled, still holds this
	// verified address, and has only ever used email links. Whoever set a password
	// may not be the person who verified the address, and removing the password
	// doesn't end their session.
	LinkOnly bool
}

// Claimable decides whether a pending invitation can admit a new account.
func (r *Record) Claimable(c *Claimant, enabled bool, now time.Time) error {
	if r.Status == Claimed {
		if r.ClaimedUID == c.Session.UID {
			// Access was removed after the claim. An old claim never restores it.
			return ErrNotInvited
		}
		return ErrConflict
	}
	if !enabled {
		return ErrNotInvited
	}
	if r.Status == Revoked {
		return ErrRevoked
	}
	if !r.Open(now) {
		return ErrExpired
	}
	// Firebase reports creation in milliseconds; compare at that precision.
	if !c.LinkOnly || c.LoginCreatedAt.Before(r.IssuedAt.Truncate(time.Millisecond)) {
		return ErrConflict
	}
	return nil
}
