package accountmove

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/connectionbootstrap"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
	"github.com/jackc/pgx/v5"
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
	StepRowsMoved Step = "rows_moved" // PostgreSQL belongs to the new login.
	StepVerified  Step = "verified"   // Nothing is left under the old UID but its disabled login.
	StepFinished  Step = "finished"   // The old login and the record are gone. Never saved.
)

// Record tracks an unfinished move at uid_migrations/{new UID}, so that running the
// same move again continues it. It holds no email address or credentials.
type Record struct {
	MigrationID    string    `firestore:"migration_id" json:"migration_id"`
	OldUID         string    `firestore:"old_uid" json:"old_uid"`
	NewUID         string    `firestore:"new_uid" json:"new_uid"`
	Generation     string    `firestore:"generation" json:"generation"`
	Backup         string    `firestore:"backup" json:"backup"`
	PostgresTarget string    `firestore:"postgres_target" json:"postgres_target"`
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
	// PostgresTarget is the live database's address, as move-check prints it. The backup
	// holds the same rows, so nothing else would catch its address.
	PostgresTarget string
	// Paused confirms that deploys are paused and deliveries have been held for ten
	// minutes. Nothing here can see either.
	Paused bool
}

// BlockedError lists why a move can't go on. It may name UIDs, so keep it private.
type BlockedError struct{ Problems []string }

func (e *BlockedError) Error() string {
	return "the move is blocked: " + strings.Join(e.Problems, "; ")
}

var errOldLoginGone = blocked("the old login is gone; settle the deletion that removed it")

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
	if err := m.validate(pair, approval); err != nil {
		return nil, err
	}
	record, err := m.load(ctx, pair, approval)
	if err != nil {
		return nil, err
	}
	if record == nil {
		if record, err = m.findFinished(ctx, pair, approval); record != nil || err != nil {
			return record, err
		}
	}
	if record == nil || record.Step == StepRecorded {
		if record, err = m.start(ctx, pair, approval); err != nil {
			return record, err
		}
	}
	// The old login may already be gone once every check has passed, and a deletion may
	// have removed the new account since. Neither should keep the old login alive.
	if record.Step != StepVerified {
		if stepErr := m.advance(ctx, record, approval); stepErr != nil {
			return record, stepErr
		}
	}
	return record, m.cleanUp(ctx, record)
}

// advance takes a switched account through every step that the checks can still stop.
func (m *Mover) advance(ctx context.Context, record *Record, approval Approval) error {
	// Someone can change either login between runs, so check even a finished step.
	if err := m.checkSwitched(ctx, record, approval); err != nil {
		return err
	}
	if record.Step == StepSwitched {
		if err := m.lockOut(ctx, record); err != nil {
			return err
		}
	} else if err := m.checkOldLogin(ctx, record.OldUID, true); err != nil {
		return err
	}
	if record.Step == StepLockedOut {
		if err := m.movePostgres(ctx, record); err != nil {
			return err
		}
	}
	problems, err := m.Operations.Running(ctx, record.OldUID)
	if err != nil {
		return fmt.Errorf("check operations: %w", err)
	}
	if len(problems) > 0 {
		return blocked(problems...)
	}
	if verifyErr := m.verify(ctx, record, connectionbootstrap.OldLoginRemains); verifyErr != nil {
		return verifyErr
	}
	return m.finish(ctx, record, StepVerified)
}

// validate reads and changes nothing.
func (m *Mover) validate(pair Pair, approval Approval) error {
	if err := pair.Validate(); err != nil {
		return err
	}
	if err := m.validateException(); err != nil {
		return err
	}
	if approval.Email == "" || !backupName.MatchString(approval.Backup) || !approval.Paused {
		return errors.New("a move needs the new login's email, a named backup and confirmation that deploys are paused and deliveries held")
	}
	target, err := connectionbootstrap.PostgresTarget(m.PostgresURL)
	if err != nil {
		return fmt.Errorf("read PostgreSQL address: %w", err)
	}
	if target != approval.PostgresTarget {
		return blocked("the PostgreSQL address isn't the one confirmed")
	}
	return nil
}

var backupName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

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
	if record.OldUID != pair.OldUID || record.NewUID != pair.NewUID || record.Backup != approval.Backup || record.PostgresTarget != approval.PostgresTarget {
		return nil, blocked("this move was recorded with another old login, backup or database")
	}
	switch record.Step {
	case StepRecorded, StepSwitched, StepLockedOut, StepRowsMoved, StepVerified:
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
		MigrationID: "owner-move-" + now.Format("20060102-") + rand.Text(), OldUID: pair.OldUID, NewUID: pair.NewUID,
		Generation: report.Generation, Backup: approval.Backup, PostgresTarget: approval.PostgresTarget,
		Activities: report.Rows.Activities, DeletionFences: report.Rows.DeletionFences,
		Step: StepRecorded, StartedAt: now, UpdatedAt: now,
	}
	// Nothing has moved yet, so fresh counts can replace an earlier attempt's.
	err = m.Firestore.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		if _, checkErr := m.recheck(tx, &report); checkErr != nil {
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
	// The checks above take a while. Firebase can't join the transaction, so look at
	// both logins again right before it.
	logins := Report{Pair: pair}
	if loginErr := m.checkNewLogin(ctx, &logins); loginErr != nil {
		return record, loginErr
	}
	if logins.NewLoginEmail != approval.Email {
		logins.problem("the new login's email address changed")
	}
	if len(logins.Problems) > 0 {
		return record, blocked(logins.Problems...)
	}
	if loginErr := m.checkOldLogin(ctx, pair.OldUID, false); loginErr != nil {
		return record, loginErr
	}
	// The switch can't be undone, so don't start it with counts that no longer match.
	latest := Report{Pair: pair, Generation: record.Generation}
	if rowsErr := m.checkPostgres(ctx, &latest); rowsErr != nil {
		return record, rowsErr
	}
	if latest.Rows != report.Rows {
		latest.problem("PostgreSQL's rows changed during the checks")
	}
	if len(latest.Problems) > 0 {
		return record, blocked(latest.Problems...)
	}
	return record, m.switchFirestore(ctx, record, &report)
}

func (m *Mover) checkOldLogin(ctx context.Context, uid string, disabled bool) error {
	user, err := m.Auth.GetUser(ctx, uid)
	if firebaseauth.IsUserNotFound(err) {
		return errOldLoginGone
	}
	if err != nil {
		return fmt.Errorf("read old login: %w", err)
	}
	switch {
	case user.Disabled && !disabled:
		return blocked("the old login is already disabled")
	case !user.Disabled && disabled:
		return blocked("the old login was enabled again")
	}
	return nil
}

// recheck repeats the Firestore checks in the transaction that depends on them. It
// must run before the transaction's first write.
func (m *Mover) recheck(tx *firestore.Transaction, checked *Report) (*Report, error) {
	current := Report{Pair: checked.Pair, NewLoginEmail: checked.NewLoginEmail}
	if err := m.checkRecords(m.within(tx), &current); err != nil {
		return nil, err
	}
	if current.Generation != checked.Generation {
		current.problem("the Strava connection changed during the move")
	}
	if len(current.Problems) > 0 {
		return nil, blocked(current.Problems...)
	}
	return &current, nil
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
		current, err := m.recheck(tx, report)
		if err != nil {
			return err
		}
		if stepErr := m.requireStep(tx, record); stepErr != nil {
			return stepErr
		}
		moves, err := m.readDocuments(tx, record, report.NewLoginEmail, switched.UpdatedAt)
		if err != nil {
			return err
		}

		moved := current.connection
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

// requireStep stops a run whose record another run has replaced or advanced.
func (m *Mover) requireStep(tx *firestore.Transaction, record *Record) error {
	saved, err := tx.Get(m.recordRef(record.NewUID))
	return sameStep(saved, err, record)
}

func sameStep(saved *firestore.DocumentSnapshot, err error, record *Record) error {
	if err != nil {
		return fmt.Errorf("read move record: %w", err)
	}
	if data := saved.Data(); data["migration_id"] != record.MigrationID || data["step"] != string(record.Step) {
		return blocked("another run changed this move's record")
	}
	return nil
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
func (m *Mover) lockOut(ctx context.Context, record *Record) error {
	if _, err := m.Auth.UpdateUser(ctx, record.OldUID, (&firebaseauth.UserToUpdate{}).Disabled(true)); err != nil {
		if firebaseauth.IsUserNotFound(err) {
			return errOldLoginGone
		}
		return fmt.Errorf("disable old login: %w", err)
	}
	if err := m.Auth.RevokeRefreshTokens(ctx, record.OldUID); err != nil {
		return fmt.Errorf("end old login's sessions: %w", err)
	}
	return m.finish(ctx, record, StepLockedOut)
}

// movePostgres needs deliveries to stay held, but their queues may fill. Messages sent
// since the switch already name the new UID.
func (m *Mover) movePostgres(ctx context.Context, record *Record) error {
	problems, err := m.Operations.Running(ctx, record.OldUID)
	if err != nil {
		return fmt.Errorf("check operations: %w", err)
	}
	if len(problems) > 0 {
		return blocked(problems...)
	}
	// PostgreSQL can't join the Firestore transaction that saves the step.
	saved, err := m.recordRef(record.NewUID).Get(ctx)
	if stepErr := sameStep(saved, err, record); stepErr != nil {
		return stepErr
	}
	err = m.inPostgres(ctx, &pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error { return moveRows(ctx, tx, record) })
	if err != nil {
		return fmt.Errorf("move PostgreSQL rows: %w", err)
	}
	return m.finish(ctx, record, StepRowsMoved)
}

// finish saves a step that is already done.
func (m *Mover) finish(ctx context.Context, record *Record, step Step) error {
	done := *record
	done.Step, done.UpdatedAt = step, time.Now().UTC().Truncate(time.Microsecond)
	err := m.Firestore.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		if err := m.requireStep(tx, record); err != nil {
			return err
		}
		return tx.Set(m.recordRef(record.NewUID), &done)
	})
	if err != nil {
		return fmt.Errorf("record step %s: %w", step, err)
	}
	*record = done
	return m.progress(record)
}

// checkSwitched confirms that the new account still stands, because a deletion can
// run between steps. It accepts missing Strava tokens: the dispatcher deletes them as
// soon as the athlete disconnects, but the rest of that deletion fails until PostgreSQL
// has moved. Stopping here would only leave the old login open.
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
	leftover, err := m.storedDocuments(read, report.OldUID)
	if err != nil {
		return err
	}
	if docs[2].Exists() || docs[3].Exists() || len(leftover) > 0 {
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
