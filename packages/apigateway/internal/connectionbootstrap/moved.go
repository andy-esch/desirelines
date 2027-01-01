package connectionbootstrap

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
	"google.golang.org/api/iterator"
)

// OldLoginRemains is the one issue that a move expects before it deletes the old login.
const OldLoginRemains = "login left from before the move"

// MovedOwner is an account that no longer uses its Strava athlete ID as its UID.
type MovedOwner struct {
	UID         string `json:"uid"`
	Subject     string `json:"subject"`
	MigrationID string `json:"migration_id"`
	// Activities is for the operator to compare with the count before the move.
	Activities int64 `json:"activities"`
}

// readMoved finds moved accounts from the server-owned registry alone. A broken
// pair is left out, and checkRegistry reports it.
func (i *Inventory) readMoved(ctx context.Context, db *firestore.Client) error {
	i.moved = map[string]*activityconnection.ResolvedConnection{}
	iter := db.Collection(activityconnection.LookupsCollection).
		Where("provenance", "==", activityconnection.OwnerMove).Documents(ctx)
	defer iter.Stop()
	for {
		doc, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return inventoryError("list moved accounts", err)
		}
		subject := strings.TrimPrefix(doc.Ref.ID, activityconnection.Provider+":")
		resolved, err := (activityconnection.Store{Client: db}).ResolveConnection(ctx, subject)
		if err == nil {
			i.moved[resolved.UID] = &resolved
		}
	}
}

// subjectFor returns the athlete ID that must own a UID's data. Only the registry
// can say that it differs from the UID.
func (i *Inventory) subjectFor(uid string) string {
	if moved, ok := i.moved[uid]; ok {
		return moved.Subject
	}
	return uid
}

func (i *Inventory) checkMovedLogins(users map[string]*firebaseauth.ExportedUserRecord, allowed map[string]bool) {
	for uid, moved := range i.moved {
		if !allowed[uid] || !emailOnlyLogin(users[uid]) {
			i.issue(uid, "moved account needs admission and an enabled login with only a verified email", true)
		}
		if users[moved.Subject] != nil {
			i.issue(moved.Subject, OldLoginRemains, true)
		}
		if allowed[moved.Subject] {
			i.issue(moved.Subject, "admission left from before the move", true)
		}
	}
}

func emailOnlyLogin(user *firebaseauth.ExportedUserRecord) bool {
	if user == nil || user.UserRecord == nil || user.UserInfo == nil || user.Disabled || !user.EmailVerified || user.Email == "" {
		return false
	}
	for _, provider := range user.ProviderUserInfo {
		if provider.ProviderID != "password" { // Firebase's ID for email links too.
			return false
		}
	}
	return true
}

// checkMovedAccount requires email sign-in to have replaced Strava sign-in.
func (i *Inventory) checkMovedAccount(ctx context.Context, db *firestore.Client, users map[string]*firebaseauth.ExportedUserRecord) error {
	for uid := range i.moved {
		docs, err := db.GetAll(ctx, []*firestore.DocumentRef{db.Collection(stravatoken.UsersCollection).Doc(uid)})
		if err != nil {
			return inventoryError("read moved account", err)
		}
		account := docs[0].Data()
		_, retired := account["bridge_retired_at"].(time.Time)
		if account["state"] != "active" || !retired || users[uid] == nil || account["sign_in_email"] != users[uid].Email {
			i.issue(uid, "moved account must be active, with Strava sign-in retired and its login's email", true)
		}
	}
	return nil
}

// validateMoved also adds the moved UIDs to claimed.
func (m *Manifest) validateMoved(claimed map[string]bool) error {
	subjects := map[string]bool{}
	for uid, subject := range m.Moved {
		if err := activityconnection.ValidateUID(uid); err != nil {
			return fmt.Errorf("validate moved UID: %w", err)
		}
		if _, err := activityconnection.LookupKey(subject); err != nil {
			return fmt.Errorf("validate moved subject: %w", err)
		}
		if uid == subject || claimed[uid] || claimed[subject] || subjects[subject] || m.Excluded[uid] != "" || m.Excluded[subject] != "" {
			return errors.New("moved account repeats or conflicts with another manifest entry")
		}
		subjects[subject] = true
	}
	for uid := range m.Moved {
		claimed[uid] = true
	}
	return nil
}

// reviewMoved requires the manifest to name exactly the moved accounts found.
func reviewMoved(inventory *Inventory, m *Manifest) error {
	for _, owner := range inventory.Moved {
		if m.Moved[owner.UID] != owner.Subject {
			return fmt.Errorf("unreviewed moved account %s", owner.UID)
		}
		if err := reviewMissingDocuments(inventory, m, owner.UID); err != nil {
			return err
		}
	}
	if len(m.Moved) != len(inventory.Moved) {
		return errors.New("manifest names a moved account that the inventory did not find")
	}
	return nil
}
