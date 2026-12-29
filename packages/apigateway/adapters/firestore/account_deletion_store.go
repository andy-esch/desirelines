package firestore

import (
	"context"
	"fmt"

	"cloud.google.com/go/firestore"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/accountdeletion"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
)

const pendingDeauthCollection = "deauthorization_cleanup_pending"

// AccountDeletionStore marks accounts for the deletion service, which deletes
// nothing unless it finds the mark.
type AccountDeletionStore struct {
	client *firestore.Client
}

var _ accountdeletion.Store = (*AccountDeletionStore)(nil)

// NewAccountDeletionStore creates a Firestore-backed account deletion store.
func NewAccountDeletionStore(client *firestore.Client) *AccountDeletionStore {
	return &AccountDeletionStore{client: client}
}

// MarkDeleting removes admission and sets the deleting state in one transaction.
func (s *AccountDeletionStore) MarkDeleting(ctx context.Context, session auth.Session) error {
	if !session.ValidUID() {
		return accountdeletion.ErrConflict
	}
	user := s.client.Collection(stravatoken.UsersCollection).Doc(session.UID)
	err := s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		account, err := tx.GetAll([]*firestore.DocumentRef{user})
		if err != nil {
			return fmt.Errorf("read account: %w", err)
		}
		if !account[0].Exists() {
			return accountdeletion.ErrNotFound
		}
		data := account[0].Data()
		if session.Provider != "password" || !session.EmailVerified || session.Email == "" ||
			data["sign_in_email"] != session.Email {
			return accountdeletion.ErrConflict
		}
		connected, err := s.connected(tx, user)
		if err != nil {
			return err
		}
		if connected {
			return accountdeletion.ErrConnected
		}
		switch data["state"] {
		case accountDeleting:
			return nil
		case accountActive:
		default:
			return accountdeletion.ErrConflict
		}
		if deleteErr := tx.Delete(s.client.Collection(stravatoken.AllowlistCollection).Doc(session.UID)); deleteErr != nil {
			return fmt.Errorf("remove admission: %w", deleteErr)
		}
		return tx.Update(user, []firestore.Update{
			{Path: "state", Value: accountDeleting},
			{Path: "deletion_requested_at", Value: firestore.ServerTimestamp},
		})
	})
	if err != nil {
		return fmt.Errorf("mark account for deletion: %w", err)
	}
	return nil
}

// connected applies the deletion service's rule, so that an account it would
// refuse keeps its access. Only provider sign-in writes the private collection.
// Keep this in step with _is_deleting in the service's account_deletion.py.
func (s *AccountDeletionStore) connected(tx *firestore.Transaction, user *firestore.DocumentRef) (bool, error) {
	for _, query := range []firestore.Queryer{
		user.Collection(activityconnection.ConnectionsCollection).Limit(1),
		user.Collection(stravatoken.PrivateCollection).Limit(1),
		s.client.Collection(activityconnection.LookupsCollection).Where("uid", "==", user.ID).Limit(1),
	} {
		found, err := tx.Documents(query).GetAll()
		if err != nil {
			return false, fmt.Errorf("read provider connections: %w", err)
		}
		if len(found) > 0 {
			return true, nil
		}
	}
	receipt, err := tx.GetAll([]*firestore.DocumentRef{s.client.Collection(pendingDeauthCollection).Doc(user.ID)})
	if err != nil {
		return false, fmt.Errorf("read cleanup receipt: %w", err)
	}
	return receipt[0].Exists(), nil
}
