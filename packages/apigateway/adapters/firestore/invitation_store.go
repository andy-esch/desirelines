package firestore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
	"google.golang.org/api/iterator"
)

// Values of users/{uid}.state. Only an active account has access.
const (
	accountActive   = "active"
	accountDeleting = "deleting"
)

// InvitationStore issues, revokes and claims invitations. Every decision is made
// inside one Firestore transaction and timed by Firestore's clock, so operator
// machines and gateway instances cannot disagree about expiry.
type InvitationStore struct {
	client *firestore.Client
}

var _ invitation.Admitter = (*InvitationStore)(nil)

// NewInvitationStore creates a Firestore-backed invitation store.
func NewInvitationStore(client *firestore.Client) *InvitationStore {
	return &InvitationStore{client: client}
}

func (s *InvitationStore) invitationRef(email string) *firestore.DocumentRef {
	return s.client.Collection(invitation.InvitationsCollection).Doc(invitation.DocumentID(email))
}

func (s *InvitationStore) gateRef() *firestore.DocumentRef {
	return s.client.Collection(activityconnection.MigrationCollection).Doc(invitation.GateDocument)
}

// invitationsEnabled treats an absent or malformed gate document as all off.
func invitationsEnabled(gate *firestore.DocumentSnapshot) bool {
	data := gate.Data()
	for _, field := range []string{"invitations", "enrollment", "connections"} {
		if _, isBool := data[field].(bool); !isBool {
			return false
		}
	}
	return data["invitations"] == true
}

// decodeInvitation returns nil when no invitation exists.
func decodeInvitation(doc *firestore.DocumentSnapshot) (*invitation.Record, error) {
	if !doc.Exists() {
		return nil, nil //nolint:nilnil // Absence is an expected answer, not a failure.
	}
	var record invitation.Record
	if err := doc.DataTo(&record); err != nil {
		return nil, fmt.Errorf("decode invitation: %w", err)
	}
	if err := record.Validate(); err != nil {
		return nil, fmt.Errorf("stored invitation: %w", err)
	}
	if doc.Ref.ID != invitation.DocumentID(record.Email) {
		return nil, errors.New("stored invitation: email does not match its key")
	}
	return &record, nil
}

// Admit confirms an admitted session or claims a pending invitation. Concurrent
// attempts by one login commit once and all succeed.
func (s *InvitationStore) Admit(ctx context.Context, claimant *invitation.Claimant) error {
	session := claimant.Session
	email, emailErr := invitation.NormalizeEmail(session.Email)
	if emailErr != nil || !session.ValidUID() {
		return invitation.ErrNotInvited
	}
	user := s.client.Collection(stravatoken.UsersCollection).Doc(session.UID)
	refs := []*firestore.DocumentRef{
		s.client.Collection(stravatoken.AllowlistCollection).Doc(session.UID),
		user,
		user.Collection(activityconnection.ConnectionsCollection).Doc(activityconnection.Provider),
		s.gateRef(),
		s.invitationRef(email),
	}
	err := s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		docs, err := tx.GetAll(refs)
		if err != nil {
			return fmt.Errorf("read admission records: %w", err)
		}
		admission, account, connection, gate, invited := docs[0], docs[1], docs[2], docs[3], docs[4]
		if admission.Exists() {
			return checkAdmitted(session, docs[:2])
		}
		// Leftover records mean this UID had access before or is being deleted.
		if account.Exists() || connection.Exists() {
			return invitation.ErrNotInvited
		}
		record, err := decodeInvitation(invited)
		if err != nil {
			return err
		}
		if record == nil {
			return invitation.ErrNotInvited
		}
		now := invited.ReadTime
		if claimErr := record.Claimable(claimant, invitationsEnabled(gate), now); claimErr != nil {
			return claimErr //nolint:wrapcheck // Stable sentinels for the handler.
		}
		record.Status, record.ClaimedUID, record.ClaimedAt = invitation.Claimed, session.UID, &now
		return errors.Join(
			tx.Set(refs[4], record),
			tx.Create(refs[0], map[string]any{"added_at": now, "source": "invitation"}),
			// No bridge_retired_at: only a legacy account can use Strava sign-in.
			// Keep the token's exact address, which session checks compare against.
			tx.Create(refs[1], map[string]any{
				"state": accountActive, "sign_in_email": session.Email, "email_enrolled_at": now,
			}),
		)
	})
	if err != nil {
		return fmt.Errorf("admit session: %w", err)
	}
	return nil
}

func checkAdmitted(session auth.Session, docs []*firestore.DocumentSnapshot) error {
	allowed, err := sessionAllowed(session, docs, false)
	if err != nil {
		return err
	}
	if allowed {
		return nil
	}
	if docs[1].Exists() && docs[1].Data()["state"] != accountActive {
		return invitation.ErrNotInvited
	}
	return invitation.ErrConflict
}

// LoginCheck returns an error if the address already has a login, or if that
// cannot be determined.
type LoginCheck func(ctx context.Context, email string) error

// Issue creates or renews an invitation. An open one is returned unchanged with
// false. checkLogin runs outside the transactions, and only before a write, so
// repeating the command stays harmless after the invitee signs in.
func (s *InvitationStore) Issue(ctx context.Context, email, issuedBy string, ttl time.Duration, checkLogin LoginCheck) (*invitation.Record, bool, error) {
	record, needed, err := s.issue(ctx, email, issuedBy, ttl, false)
	if err != nil || !needed {
		return record, false, err
	}
	if loginErr := checkLogin(ctx, email); loginErr != nil {
		return nil, false, loginErr
	}
	return s.issue(ctx, email, issuedBy, ttl, true)
}

// issue reports whether an invitation is needed and, if write is set, stores it.
func (s *InvitationStore) issue(ctx context.Context, email, issuedBy string, ttl time.Duration, write bool) (*invitation.Record, bool, error) {
	var result *invitation.Record
	var needed bool
	refs := []*firestore.DocumentRef{s.gateRef(), s.invitationRef(email)}
	err := s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		result, needed = nil, false
		docs, err := tx.GetAll(refs)
		if err != nil {
			return fmt.Errorf("read invitation: %w", err)
		}
		if !invitationsEnabled(docs[0]) {
			return invitation.ErrDisabled
		}
		if result, err = decodeInvitation(docs[1]); err != nil {
			return err
		}
		now := docs[1].ReadTime
		if result != nil {
			if result.Status == invitation.Claimed {
				return invitation.ErrAlreadyClaimed
			}
			if result.Open(now) {
				return nil
			}
		}
		needed = true
		if !write {
			return nil
		}
		result = &invitation.Record{Email: email, Status: invitation.Pending, IssuedAt: now, ExpiresAt: now.Add(ttl), IssuedBy: issuedBy}
		return tx.Set(refs[1], result)
	})
	if err != nil {
		return result, false, fmt.Errorf("issue invitation: %w", err)
	}
	return result, needed, nil
}

// Revoke closes an unclaimed invitation, whether or not the gate is on. It
// reports false when the invitation was already revoked. Removing someone who
// has claimed theirs is a separate account action.
func (s *InvitationStore) Revoke(ctx context.Context, email string) (*invitation.Record, bool, error) {
	var result *invitation.Record
	var changed bool
	ref := s.invitationRef(email)
	err := s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		result, changed = nil, false
		docs, err := tx.GetAll([]*firestore.DocumentRef{ref})
		if err != nil {
			return fmt.Errorf("read invitation: %w", err)
		}
		if result, err = decodeInvitation(docs[0]); err != nil {
			return err
		}
		switch {
		case result == nil:
			return invitation.ErrNotFound
		case result.Status == invitation.Claimed:
			return invitation.ErrAlreadyClaimed
		case result.Status == invitation.Revoked:
			return nil
		}
		now := docs[0].ReadTime
		result.Status, result.RevokedAt, changed = invitation.Revoked, &now, true
		return tx.Set(ref, result)
	})
	if err != nil {
		return result, false, fmt.Errorf("revoke invitation: %w", err)
	}
	return result, changed, nil
}

// List returns every invitation, oldest first.
func (s *InvitationStore) List(ctx context.Context) ([]invitation.Record, error) {
	docs := s.client.Collection(invitation.InvitationsCollection).OrderBy("issued_at", firestore.Asc).Documents(ctx)
	defer docs.Stop()
	records := []invitation.Record{}
	for {
		doc, err := docs.Next()
		if errors.Is(err, iterator.Done) {
			return records, nil
		}
		if err != nil {
			return nil, fmt.Errorf("list invitations: %w", err)
		}
		record, err := decodeInvitation(doc)
		if err != nil {
			return nil, fmt.Errorf("invitation %s: %w", doc.Ref.ID, err)
		}
		records = append(records, *record)
	}
}
