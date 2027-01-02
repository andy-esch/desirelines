package firestore

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/signinlink"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
)

// One document holds the current day's counts. The first email of the next day replaces
// it. If none comes, the TTL policy in sign_in_email.tf deletes it by expires_at.
const (
	signInEmailsCollection = "sign_in_emails"
	signInEmailsDocument   = "today"
)

type signInEmails struct {
	Day   string `firestore:"day"`
	Total int    `firestore:"total"`
	// Addresses is keyed by invitation.DocumentID, which hashes the address.
	Addresses map[string]addressEmails `firestore:"addresses"`
	ExpiresAt time.Time                `firestore:"expires_at"`
}

type addressEmails struct {
	Count      int       `firestore:"count"`
	LastSentAt time.Time `firestore:"last_sent_at"`
}

// SignInLinkStore decides who may be emailed a sign-in link. Like InvitationStore, it
// decides in one transaction, so the limits hold across gateway instances.
type SignInLinkStore struct {
	client      *firestore.Client
	invitations *InvitationStore
}

var _ signinlink.Store = (*SignInLinkStore)(nil)

// NewSignInLinkStore creates a Firestore-backed store.
func NewSignInLinkStore(client *firestore.Client) *SignInLinkStore {
	return &SignInLinkStore{client: client, invitations: NewInvitationStore(client)}
}

func (s *SignInLinkStore) countsRef() *firestore.DocumentRef {
	return s.client.Collection(signInEmailsCollection).Doc(signInEmailsDocument)
}

// Reserve counts one email to an address that has access or an open invitation.
func (s *SignInLinkStore) Reserve(ctx context.Context, email string) error {
	refs := []*firestore.DocumentRef{s.countsRef(), s.invitations.gateRef(), s.invitations.invitationRef(email)}
	err := s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		docs, err := tx.GetAll(refs)
		if err != nil {
			return fmt.Errorf("read sign-in email records: %w", err)
		}
		now := docs[0].ReadTime
		invited, err := openInvitation(docs[1], docs[2], now)
		if err != nil {
			return err
		}
		if !invited {
			admitted, admittedErr := s.admitted(tx, email)
			if admittedErr != nil {
				return admittedErr
			}
			if !admitted {
				return signinlink.ErrNoAccess
			}
		}
		counts, err := decodeCounts(docs[0], now)
		if err != nil {
			return err
		}
		if limitErr := counts.add(invitation.DocumentID(email), now); limitErr != nil {
			return limitErr
		}
		return tx.Set(refs[0], counts)
	})
	if err != nil {
		return fmt.Errorf("reserve sign-in email: %w", err)
	}
	return nil
}

// Release undoes Reserve. It does nothing once the day has changed.
func (s *SignInLinkStore) Release(ctx context.Context, email string) error {
	err := s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		docs, err := tx.GetAll([]*firestore.DocumentRef{s.countsRef()})
		if err != nil {
			return fmt.Errorf("read sign-in email counts: %w", err)
		}
		counts, err := decodeCounts(docs[0], docs[0].ReadTime)
		if err != nil {
			return err
		}
		key := invitation.DocumentID(email)
		sent := counts.Addresses[key]
		if sent.Count == 0 {
			return nil
		}
		counts.Total = max(counts.Total-1, 0)
		if sent.Count == 1 {
			delete(counts.Addresses, key)
		} else {
			counts.Addresses[key] = addressEmails{Count: sent.Count - 1}
		}
		return tx.Set(docs[0].Ref, counts)
	})
	if err != nil {
		return fmt.Errorf("release sign-in email: %w", err)
	}
	return nil
}

func openInvitation(gate, doc *firestore.DocumentSnapshot, now time.Time) (bool, error) {
	if !invitationsEnabled(gate) {
		return false, nil
	}
	record, err := decodeInvitation(doc)
	return record != nil && record.Open(now), err
}

// admitted applies the same rule as the API: the email session this link creates must
// be allowed in. Firebase lowercases addresses, so a normalized one matches the account's.
func (s *SignInLinkStore) admitted(tx *firestore.Transaction, email string) (bool, error) {
	accounts, err := tx.Documents(s.client.Collection(stravatoken.UsersCollection).
		Where("sign_in_email", "==", email).Where("state", "==", accountActive)).GetAll()
	if err != nil {
		return false, fmt.Errorf("find account: %w", err)
	}
	for _, account := range accounts {
		session := auth.Session{UID: account.Ref.ID, Provider: "password", Email: email, EmailVerified: true}
		admissions, admissionErr := tx.GetAll([]*firestore.DocumentRef{
			s.client.Collection(stravatoken.AllowlistCollection).Doc(account.Ref.ID),
		})
		if admissionErr != nil {
			return false, fmt.Errorf("read admission: %w", admissionErr)
		}
		allowed, checkErr := sessionAllowed(session, []*firestore.DocumentSnapshot{admissions[0], account}, false)
		if checkErr != nil || allowed {
			return allowed, checkErr
		}
	}
	return false, nil
}

// decodeCounts starts again when the stored counts are from another day, and keeps only
// the cooldowns that are still running. Unreadable counts block emails until then.
func decodeCounts(doc *firestore.DocumentSnapshot, now time.Time) (*signInEmails, error) {
	midnight := now.UTC().Truncate(24 * time.Hour)
	today := signInEmails{
		Day: midnight.Format(time.DateOnly), Addresses: map[string]addressEmails{}, ExpiresAt: midnight.AddDate(0, 0, 1),
	}
	if !doc.Exists() {
		return &today, nil
	}
	var stored signInEmails
	err := doc.DataTo(&stored)
	if doc.Data()["day"] == today.Day {
		if err != nil {
			return nil, fmt.Errorf("decode sign-in email counts: %w", err)
		}
		if stored.Addresses != nil {
			today.Addresses = stored.Addresses
		}
		today.Total = stored.Total
		return &today, nil
	}
	if err != nil {
		return &today, nil //nolint:nilerr // Another day's counts don't matter.
	}
	for key, sent := range stored.Addresses {
		if now.Sub(sent.LastSentAt) < signinlink.Cooldown {
			today.Addresses[key] = addressEmails{LastSentAt: sent.LastSentAt}
		}
	}
	return &today, nil
}

func (c *signInEmails) add(key string, now time.Time) error {
	sent := c.Addresses[key]
	switch {
	case now.Sub(sent.LastSentAt) < signinlink.Cooldown:
		return signinlink.ErrRecentlySent
	case sent.Count >= signinlink.MaxPerAddress:
		return signinlink.ErrAddressLimit
	case c.Total >= signinlink.MaxPerDay:
		return signinlink.ErrDailyLimit
	}
	c.Total++
	c.Addresses[key] = addressEmails{Count: sent.Count + 1, LastSentAt: now}
	return nil
}
