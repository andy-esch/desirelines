package accountmove

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"cloud.google.com/go/firestore"
	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/connectionbootstrap"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
)

// verify checks every store again with the registry's own inventory, which finds
// anything left under the old UID. It allows one issue with that UID, if any.
func (m *Mover) verify(ctx context.Context, record *Record, allowed string) error {
	if err := m.checkMovedRows(ctx, record); err != nil {
		return err
	}
	inventory, err := connectionbootstrap.Scan(ctx, m.Auth, m.Firestore, m.PostgresURL, m.Project, m.Database)
	if err != nil {
		return fmt.Errorf("scan accounts: %w", err)
	}
	return m.reviewInventory(&inventory, record, allowed)
}

func (m *Mover) reviewInventory(inventory *connectionbootstrap.Inventory, record *Record, allowed string) error {
	report := Report{}
	// A late disconnect deletes only the tokens. Nothing in a move deletes the profile.
	missing := inventory.MissingLegacyDocuments[record.NewUID]
	if slices.Contains(missing, stravatoken.ProfileDocument) && (!m.AllowMissingGrant || len(missing) != 2) {
		report.problem("the new account has no Strava profile")
	}
	for _, issue := range inventory.Issues {
		if issue.Blocking && (issue.UID != record.OldUID || issue.Reason != allowed) {
			report.problem("registry inventory: %s: %s", issue.UID, issue.Reason)
		}
	}
	found := false
	for _, moved := range inventory.Moved {
		found = found || moved.UID == record.NewUID && moved.Subject == record.OldUID && moved.MigrationID == record.MigrationID
	}
	if !found {
		report.problem("the registry doesn't list this account as moved")
	}
	if len(report.Problems) > 0 {
		return blocked(report.Problems...)
	}
	return nil
}

// cleanUp deletes what is left of the move. Nothing under the old UID can be reached by
// now, so it deletes only a login that the move disabled.
func (m *Mover) cleanUp(ctx context.Context, record *Record, approval Approval) error {
	// Firebase can't join the transaction that deletes the record, so look at it first.
	saved, err := m.recordRef(record.NewUID).Get(ctx)
	if stepErr := sameStep(saved, err, record); stepErr != nil {
		return stepErr
	}
	// A deletion may have removed the new login since the last check. That is fine.
	login, err := m.Auth.GetUser(ctx, record.NewUID)
	if err != nil && !firebaseauth.IsUserNotFound(err) {
		return fmt.Errorf("read new login: %w", err)
	}
	if err == nil && login.Email != approval.Email {
		return blocked(otherEmail)
	}
	err = m.checkOldLogin(ctx, record.OldUID, true)
	if err != nil && !errors.Is(err, errOldLoginGone) {
		return err
	}
	if err == nil {
		if err = m.Auth.DeleteUser(ctx, record.OldUID); err != nil && !firebaseauth.IsUserNotFound(err) {
			return fmt.Errorf("delete old login: %w", err)
		}
	}
	err = m.Firestore.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		if stepErr := m.requireStep(tx, record); stepErr != nil {
			return stepErr
		}
		return tx.Delete(m.recordRef(record.NewUID))
	})
	if err != nil {
		return fmt.Errorf("delete move record: %w", err)
	}
	record.Step = StepFinished
	return m.progress(record)
}

// findFinished recognizes a move whose last reply was lost, because its record is gone.
// It returns nil if the account hasn't moved to this login.
func (m *Mover) findFinished(ctx context.Context, pair Pair, approval Approval) (*Record, error) {
	connection, err := m.direct(ctx).resolve(pair.OldUID)
	if errors.Is(err, activityconnection.ErrNotFound) || errors.Is(err, activityconnection.ErrConflict) {
		return nil, nil //nolint:nilnil // The checks before a move report these.
	}
	if err != nil {
		return nil, fmt.Errorf("read connection: %w", err)
	}
	if connection.UID != pair.NewUID || connection.Provenance != activityconnection.OwnerMove {
		return nil, nil //nolint:nilnil // This pair hasn't moved.
	}
	record := &Record{
		MigrationID: connection.BootstrapID, OldUID: pair.OldUID, NewUID: pair.NewUID,
		Generation: connection.Generation, Step: StepFinished,
	}
	if err = m.checkSwitched(ctx, record, approval); err != nil {
		return nil, fmt.Errorf("the account has moved, but its move record is gone: %w", err)
	}
	if err = m.verify(ctx, record, ""); err != nil {
		return nil, fmt.Errorf("the account has moved, but its move record is gone: %w", err)
	}
	return record, nil
}
