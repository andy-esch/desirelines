package accountmove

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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Step is the last finished step of a move.
type Step string

// A move only goes forward through these steps.
const (
	StepRecorded  Step = "recorded"   // Nothing has moved.
	StepSwitched  Step = "switched"   // Firestore belongs to the new login.
	StepLockedOut Step = "locked_out" // The old login can't be used.
)

// Record tracks an unfinished move at uid_migrations/{new UID}, so that running the
// same move again continues it. It holds no email address or credentials.
type Record struct {
	MigrationID    string    `firestore:"migration_id" json:"migration_id"`
	OldUID         string    `firestore:"old_uid" json:"old_uid"`
	NewUID         string    `firestore:"new_uid" json:"new_uid"`
	Generation     string    `firestore:"generation" json:"generation"`
	Backup         string    `firestore:"backup" json:"backup"`
	Activities     int64     `firestore:"activities" json:"activities"`
	DeletionFences int64     `firestore:"deletion_fences" json:"deletion_fences"`
	Step           Step      `firestore:"step" json:"step"`
	StartedAt      time.Time `firestore:"started_at" json:"started_at"`
	UpdatedAt      time.Time `firestore:"updated_at" json:"updated_at"`
}

// Approval is what the owner confirms before every run.
type Approval struct {
	// Email is the new login's address. Repeating it catches a wrong UID.
	Email string
	// Backup names the PostgreSQL backup branch.
	Backup string
	// Paused confirms that deploys are paused and deliveries have been held for ten
	// minutes. Nothing here can see either.
	Paused bool
}

// BlockedError lists why a move can't go on. It may name UIDs, so keep it private.
type BlockedError struct{ Problems []string }

func (e *BlockedError) Error() string {
	return "the move is blocked: " + strings.Join(e.Problems, "; ")
}

func blocked(problems ...string) error { return &BlockedError{Problems: problems} }

// Mover changes the account that its Checker checks.
type Mover struct {
	Checker
	// Progress, if set, runs after each finished step. An error stops the move there.
	Progress func(*Record) error
}

// Move starts a move or continues an unfinished one. Every step can run again, and
// none can be undone.
func (m *Mover) Move(ctx context.Context, pair Pair, approval Approval) (*Record, error) {
	if err := pair.Validate(); err != nil {
		return nil, err
	}
	if approval.Email == "" || approval.Backup == "" || !approval.Paused {
		return nil, errors.New("a move needs the new login's email, a named backup and confirmation that deploys are paused and deliveries held")
	}
	record, err := m.load(ctx, pair, approval)
	if err != nil {
		return nil, err
	}
	if record == nil || record.Step == StepRecorded {
		if record, err = m.start(ctx, pair, approval); err != nil {
			return record, err
		}
	}
	if record.Step == StepSwitched {
		err = m.lockOut(ctx, record, approval)
	}
	return record, err
}

func (m *Mover) recordRef(newUID string) *firestore.DocumentRef {
	return m.Firestore.Collection(activityconnection.UIDMigrationsCollection).Doc(newUID)
}

// load returns nil if this move hasn't been recorded.
func (m *Mover) load(ctx context.Context, pair Pair, approval Approval) (*Record, error) {
	doc, err := m.recordRef(pair.NewUID).Get(ctx)
	if status.Code(err) == codes.NotFound {
		return nil, nil //nolint:nilnil // No record is a normal first run.
	}
	if err != nil {
		return nil, fmt.Errorf("read move record: %w", err)
	}
	var record Record
	if err = doc.DataTo(&record); err != nil {
		return nil, fmt.Errorf("decode move record: %w", err)
	}
	if record.OldUID != pair.OldUID || record.NewUID != pair.NewUID || record.Backup != approval.Backup {
		return nil, blocked("this move was recorded with another old login or backup")
	}
	switch record.Step {
	case StepRecorded, StepSwitched, StepLockedOut:
		return &record, nil
	default:
		return nil, fmt.Errorf("unknown move step %q", record.Step)
	}
}

// start checks everything, records the move and switches Firestore.
func (m *Mover) start(ctx context.Context, pair Pair, approval Approval) (*Record, error) {
	report, err := m.Check(ctx, pair)
	if err != nil {
		return nil, err
	}
	if report.NewLoginEmail != approval.Email {
		report.problem("the new login has another email address than the one confirmed")
	}
	if len(report.Problems) > 0 {
		return nil, blocked(report.Problems...)
	}
	now := time.Now().UTC().Truncate(time.Microsecond) // Firestore's precision.
	record := &Record{
		MigrationID: "owner-move-" + now.Format("20060102T150405Z"), OldUID: pair.OldUID, NewUID: pair.NewUID,
		Generation: report.Generation, Backup: approval.Backup,
		Activities: report.Rows.Activities, DeletionFences: report.Rows.DeletionFences,
		Step: StepRecorded, StartedAt: now, UpdatedAt: now,
	}
	// Nothing has moved yet, so fresh counts can replace an earlier attempt's.
	err = m.Firestore.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		if checkErr := m.recheck(tx, &report); checkErr != nil {
			return checkErr
		}
		return tx.Set(m.recordRef(pair.NewUID), record)
	})
	if err != nil {
		return nil, fmt.Errorf("record the move: %w", err)
	}
	if progressErr := m.progress(record); progressErr != nil {
		return record, progressErr
	}
	return record, m.switchFirestore(ctx, record, &report)
}

// recheck repeats the Firestore checks in the transaction that depends on them. It
// must run before the transaction's first write.
func (m *Mover) recheck(tx *firestore.Transaction, checked *Report) error {
	current := Report{Pair: checked.Pair, NewLoginEmail: checked.NewLoginEmail}
	if err := m.checkRecords(m.within(tx), &current); err != nil {
		return err
	}
	if current.Generation != checked.Generation {
		current.problem("the Strava connection changed during the move")
	}
	if len(current.Problems) > 0 {
		return blocked(current.Problems...)
	}
	return nil
}

func (m *Mover) within(tx *firestore.Transaction) reader {
	return reader{
		getAll: tx.GetAll,
		query:  func(q firestore.Query) ([]*firestore.DocumentSnapshot, error) { return tx.Documents(q).GetAll() },
		resolve: func(subject string) (activityconnection.ResolvedConnection, error) {
			return activityconnection.Store{Client: m.Firestore}.ResolveConnectionInTransaction(tx, subject)
		},
	}
}

// switchFirestore moves every document in one transaction, so the account always
// belongs to exactly one login.
func (m *Mover) switchFirestore(ctx context.Context, record *Record, report *Report) error {
	switched := *record
	switched.Step, switched.UpdatedAt = StepSwitched, time.Now().UTC().Truncate(time.Microsecond)
	err := m.Firestore.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		if err := m.recheck(tx, report); err != nil {
			return err
		}
		current, err := tx.Get(m.recordRef(record.NewUID))
		if err != nil {
			return fmt.Errorf("read move record: %w", err)
		}
		if current.Data()["migration_id"] != record.MigrationID {
			return blocked("another run replaced this move's record")
		}
		connection, err := m.within(tx).resolve(record.OldUID)
		if err != nil {
			return err
		}
		moves, err := m.readDocuments(tx, record, report.NewLoginEmail, switched.UpdatedAt)
		if err != nil {
			return err
		}

		moved := connection.Record
		moved.UID, moved.Provenance, moved.BootstrapID = record.NewUID, activityconnection.OwnerMove, record.MigrationID
		if err = moved.Validate(); err != nil {
			return fmt.Errorf("moved connection: %w", err)
		}
		lookup := m.Firestore.Collection(activityconnection.LookupsCollection).Doc(activityconnection.Provider + ":" + record.OldUID)
		// Overwrite the lookup and never recreate it: its creation time is the
		// connection's generation, which PostgreSQL and queued events compare.
		writes := []error{tx.Set(lookup, &moved), tx.Set(m.recordRef(record.NewUID), &switched)}
		moves = append(moves, movedDocument{from: m.connectionRef(record.OldUID), to: m.connectionRef(record.NewUID), data: &moved})
		for _, move := range moves {
			if move.data != nil {
				// Create fails if the new account already has this document.
				writes = append(writes, tx.Create(move.to, move.data))
			}
			writes = append(writes, tx.Delete(move.from))
		}
		return errors.Join(writes...)
	})
	if err != nil {
		return fmt.Errorf("switch Firestore: %w", err)
	}
	*record = switched
	return m.progress(record)
}

type movedDocument struct {
	from, to *firestore.DocumentRef
	data     any // Nil if the old account doesn't have it.
}

func (m *Mover) connectionRef(uid string) *firestore.DocumentRef {
	return m.Firestore.Collection(stravatoken.UsersCollection).Doc(uid).
		Collection(activityconnection.ConnectionsCollection).Doc(activityconnection.Provider)
}

// readDocuments reads the old account's latest documents, except its connection, and
// prepares the new account's.
func (m *Mover) readDocuments(tx *firestore.Transaction, record *Record, email string, now time.Time) ([]movedDocument, error) {
	paths := func(uid string) []*firestore.DocumentRef {
		user := m.Firestore.Collection(stravatoken.UsersCollection).Doc(uid)
		private := user.Collection(stravatoken.PrivateCollection)
		return []*firestore.DocumentRef{
			user,
			user.Collection(configCollection).Doc(configDocument),
			m.Firestore.Collection(stravatoken.AllowlistCollection).Doc(uid),
			private.Doc(stravatoken.ProfileDocument),
			private.Doc(stravatoken.TokensDocument),
		}
	}
	from, to := paths(record.OldUID), paths(record.NewUID)
	docs, err := tx.GetAll(from)
	if err != nil {
		return nil, fmt.Errorf("read old account: %w", err)
	}
	moves := make([]movedDocument, len(docs))
	for i, doc := range docs {
		moves[i] = movedDocument{from: from[i], to: to[i]}
		if doc.Exists() {
			moves[i].data = doc.Data()
		}
	}
	account := docs[0].Data() // A legacy account may not have one.
	if account == nil {
		account = map[string]any{}
	}
	// Retiring the bridge ends Strava sign-in. Sessions compare the exact address.
	account["state"], account["sign_in_email"], account["bridge_retired_at"] = "active", email, now
	moves[0].data = account
	if settings := docs[1].Data(); settings != nil {
		settings["userId"] = record.NewUID // The security rules refuse edits otherwise.
		moves[1].data = settings
	}
	if !docs[2].Exists() {
		return nil, blocked("the old account isn't admitted")
	}
	return moves, nil
}

// lockOut disables the old login and ends its sessions. It never recreates a login:
// if either has gone, a deletion ran, and someone has to settle that first.
func (m *Mover) lockOut(ctx context.Context, record *Record, approval Approval) error {
	if err := m.checkSwitched(ctx, record, approval); err != nil {
		return err
	}
	if _, err := m.Auth.UpdateUser(ctx, record.OldUID, (&firebaseauth.UserToUpdate{}).Disabled(true)); err != nil {
		if firebaseauth.IsUserNotFound(err) {
			return blocked("the old login is gone; settle the deletion that removed it")
		}
		return fmt.Errorf("disable old login: %w", err)
	}
	if err := m.Auth.RevokeRefreshTokens(ctx, record.OldUID); err != nil {
		return fmt.Errorf("end old login's sessions: %w", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	// Update fails if the record has gone.
	if _, err := m.recordRef(record.NewUID).Update(ctx, []firestore.Update{
		{Path: "step", Value: StepLockedOut}, {Path: "updated_at", Value: now},
	}); err != nil {
		return fmt.Errorf("record the lock-out: %w", err)
	}
	record.Step, record.UpdatedAt = StepLockedOut, now
	return m.progress(record)
}

// checkSwitched confirms that the new account is still whole, because a disconnect or
// deletion can arrive between runs.
func (m *Mover) checkSwitched(ctx context.Context, record *Record, approval Approval) error {
	report := Report{Pair: Pair{OldUID: record.OldUID, NewUID: record.NewUID}}
	if err := m.checkNewLogin(ctx, &report); err != nil {
		return err
	}
	if report.NewLoginEmail != approval.Email {
		report.problem("the new login has another email address than the one confirmed")
	}
	if err := m.checkMovedConnection(m.direct(ctx), record, &report); err != nil {
		return err
	}
	if err := m.checkMovedAccount(m.direct(ctx), approval.Email, &report); err != nil {
		return err
	}
	if len(report.Problems) > 0 {
		return blocked(report.Problems...)
	}
	return nil
}

func (m *Mover) checkMovedConnection(read reader, record *Record, report *Report) error {
	connection, err := read.resolve(record.OldUID)
	switch {
	case errors.Is(err, activityconnection.ErrNotFound) || errors.Is(err, activityconnection.ErrConflict):
		report.problem("the moved account has no matching active Strava connection")
	case err != nil:
		return fmt.Errorf("read connection: %w", err)
	case connection.UID != record.NewUID || connection.BootstrapID != record.MigrationID || connection.Generation != record.Generation:
		report.problem("the Strava connection isn't the one that this move switched")
	}
	return nil
}

func (m *Mover) checkMovedAccount(read reader, email string, report *Report) error {
	users := m.Firestore.Collection(stravatoken.UsersCollection)
	allowed := m.Firestore.Collection(stravatoken.AllowlistCollection)
	pending := m.Firestore.Collection(activityconnection.PendingCleanupCollection)
	docs, err := read.getAll([]*firestore.DocumentRef{
		users.Doc(report.NewUID), allowed.Doc(report.NewUID), users.Doc(report.OldUID), allowed.Doc(report.OldUID),
		pending.Doc(report.NewUID), pending.Doc(report.OldUID),
	})
	if err != nil {
		return fmt.Errorf("read account records: %w", err)
	}
	account := docs[0].Data()
	if _, retired := account["bridge_retired_at"].(time.Time); account["state"] != "active" || account["sign_in_email"] != email || !retired || !docs[1].Exists() {
		report.problem("the new account isn't active, admitted and ready for email sign-in")
	}
	if docs[2].Exists() || docs[3].Exists() {
		report.problem("the old account came back after the switch")
	}
	if docs[4].Exists() || docs[5].Exists() {
		report.problem("a disconnect cleanup is unfinished")
	}
	return nil
}

func (m *Mover) progress(record *Record) error {
	if m.Progress == nil {
		return nil
	}
	return m.Progress(record)
}
