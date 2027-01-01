// Package accountmove moves one account from its Strava athlete ID to a random UID.
// The move only goes forward, and can be run again after stopping anywhere.
package accountmove

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/connectionbootstrap"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
)

// The web app stores an account's settings here.
const (
	configCollection = "config"
	configDocument   = "v1"
)

// The Strava token must outlast the move, so that no service refreshes it part-way.
const minTokenLife = time.Hour

// Pair names the two logins. The operator supplies both: a matching email never
// authorizes a move.
type Pair struct {
	OldUID string `json:"old_uid"` // Also the Strava athlete ID.
	NewUID string `json:"new_uid"`
}

// Validate requires an athlete ID and a UID that can't be mistaken for one.
func (p Pair) Validate() error {
	if _, err := activityconnection.LookupKey(p.OldUID); err != nil {
		return errors.New("old UID must be a Strava athlete ID")
	}
	if err := activityconnection.ValidateUID(p.NewUID); err != nil {
		return fmt.Errorf("new UID: %w", err)
	}
	if _, err := activityconnection.LookupKey(p.NewUID); err == nil {
		return errors.New("new UID must not be a number")
	}
	return nil
}

// Report is everything the operator reviews before a move. It names both logins,
// so keep it private.
type Report struct {
	Pair
	Project        string `json:"project"`
	Database       string `json:"database"`
	PostgresTarget string `json:"postgres_target"`
	NewLoginEmail  string `json:"new_login_email,omitempty"`
	Generation     string `json:"generation,omitempty"`
	Rows           Rows   `json:"rows"`
	Ready          bool   `json:"ready"`
	// Problems must be empty before a move.
	Problems []string `json:"problems"`
	// ConfirmByHand lists what this command can't see.
	ConfirmByHand []string `json:"confirm_by_hand"`

	connection activityconnection.Record
}

func (r *Report) problem(format string, args ...any) {
	r.Problems = append(r.Problems, fmt.Sprintf(format, args...))
}

// Operations reports deliveries, jobs and deploys that could write during a move.
type Operations interface {
	// Problems must be empty before the account switches.
	Problems(ctx context.Context, oldUID string) ([]string, error)
	// Running leaves out queue sizes. After the switch, held messages can wait.
	Running(ctx context.Context, oldUID string) ([]string, error)
}

// reader reads Firestore directly or inside a transaction, so that a move can repeat
// these checks in the transaction that switches the account.
type reader struct {
	getAll  func([]*firestore.DocumentRef) ([]*firestore.DocumentSnapshot, error)
	query   func(firestore.Query) ([]*firestore.DocumentSnapshot, error)
	resolve func(subject string) (activityconnection.ResolvedConnection, error)
}

// Checker reads every store the move touches. It writes nothing.
type Checker struct {
	Auth        *firebaseauth.Client
	Logins      invitation.LoginReader
	Firestore   *firestore.Client
	PostgresURL string
	Operations  Operations
	Project     string
	Database    string
	// AllowMissingGrant accepts an account with neither a Strava profile nor tokens.
	// Only a dev project may use it.
	AllowMissingGrant bool
}

func (c *Checker) direct(ctx context.Context) reader {
	return reader{
		getAll: func(refs []*firestore.DocumentRef) ([]*firestore.DocumentSnapshot, error) {
			return c.Firestore.GetAll(ctx, refs)
		},
		query: func(q firestore.Query) ([]*firestore.DocumentSnapshot, error) { return q.Documents(ctx).GetAll() },
		resolve: func(subject string) (activityconnection.ResolvedConnection, error) {
			return activityconnection.Store{Client: c.Firestore}.ResolveConnection(ctx, subject)
		},
	}
}

// Check returns every problem it finds. An error means that a check couldn't run.
// The answer can go stale at once, because the dispatcher keeps running. A move must
// check again inside its own transactions.
func (c *Checker) Check(ctx context.Context, pair Pair) (Report, error) {
	report := Report{Pair: pair, Project: c.Project, Database: c.Database, Problems: []string{}, ConfirmByHand: []string{
		"The owner has confirmed this exact pair of UIDs.",
		"Deploys are paused. A deploy would also resume held deliveries.",
		"Deliveries have been held for at least ten minutes. Queue sizes arrive late.",
		"A PostgreSQL backup branch exists, and Firestore's recovery window covers the move.",
	}}
	if err := c.ValidatePair(pair); err != nil {
		return report, err
	}
	for _, check := range []func(context.Context, *Report) error{
		c.checkInventory, c.checkNewLogin, c.checkCollections,
		func(ctx context.Context, report *Report) error { return c.checkRecords(c.direct(ctx), report) },
		c.checkPostgres,
	} {
		if err := check(ctx, &report); err != nil {
			return report, err
		}
	}
	problems, err := c.Operations.Problems(ctx, pair.OldUID)
	if err != nil {
		return report, fmt.Errorf("check operations: %w", err)
	}
	report.Problems = append(report.Problems, problems...)
	report.Ready = len(report.Problems) == 0
	return report, nil
}

// ValidatePair checks the pair and the dev exception. It needs no clients.
func (c *Checker) ValidatePair(pair Pair) error {
	if err := pair.Validate(); err != nil {
		return err
	}
	if !c.AllowMissingGrant {
		return nil
	}
	if environment, err := environmentOf(c.Project); err != nil || environment != "dev" {
		return errors.New("a missing Strava grant is accepted only in a dev project")
	}
	return nil
}

// checkInventory reuses the registry's own review, so that a move starts from an
// environment where every owner agrees.
func (c *Checker) checkInventory(ctx context.Context, report *Report) error {
	inventory, err := connectionbootstrap.Scan(ctx, c.Auth, c.Firestore, c.PostgresURL, c.Project, c.Database)
	if err != nil {
		return fmt.Errorf("scan accounts: %w", err)
	}
	report.PostgresTarget = inventory.PostgresTarget
	for _, issue := range inventory.Issues {
		if issue.Blocking {
			report.problem("registry inventory: %s: %s", issue.UID, issue.Reason)
		}
	}
	if !slices.Contains(inventory.Candidates, report.OldUID) {
		report.problem("the old login is not an active, admitted Strava login")
	}
	if missing := inventory.MissingLegacyDocuments[report.OldUID]; len(missing) > 0 && (!c.AllowMissingGrant || len(missing) != 2) {
		report.problem("the old account has no %s", strings.Join(missing, " or "))
	}
	return nil
}

func (c *Checker) checkNewLogin(ctx context.Context, report *Report) error {
	login, err := c.Logins.Login(ctx, report.NewUID)
	if err != nil {
		return fmt.Errorf("read new login: %w", err)
	}
	report.NewLoginEmail = login.Email
	if login.Email == "" || !login.EmailVerified || login.Disabled || !login.UsedEmailLink {
		report.problem("the new login must be enabled and have signed in with an emailed link")
	}
	// A password set by someone else could still open the account after the move.
	if login.EverHadPassword {
		report.problem("the new login has had a password")
	}
	// Firebase lists an email link as "password".
	if !slices.Equal(login.Providers, []string{"password"}) {
		report.problem("the new login must use only email, not %q", login.Providers)
	}
	return nil
}

// checkRecords covers every Firestore record that can change during a move.
func (c *Checker) checkRecords(read reader, report *Report) error {
	for _, check := range []func(reader, *Report) error{
		c.checkAccounts, c.checkDocuments, c.checkMigrations, c.checkInvitation, c.checkConnection, c.checkToken,
	} {
		if err := check(read, report); err != nil {
			return err
		}
	}
	return nil
}

// checkAccounts requires an empty destination, an active old account and no unfinished
// cleanup.
func (c *Checker) checkAccounts(read reader, report *Report) error {
	allowed := c.Firestore.Collection(stravatoken.AllowlistCollection)
	users := c.Firestore.Collection(stravatoken.UsersCollection)
	pending := c.Firestore.Collection(activityconnection.PendingCleanupCollection)
	migration := c.Firestore.Collection(activityconnection.MigrationCollection)
	docs, err := read.getAll([]*firestore.DocumentRef{
		allowed.Doc(report.NewUID), users.Doc(report.NewUID), pending.Doc(report.OldUID), pending.Doc(report.NewUID),
		users.Doc(report.OldUID), migration.Doc(invitation.GateDocument), migration.Doc(activityconnection.MigrationDocument),
	})
	if err != nil {
		return fmt.Errorf("read account records: %w", err)
	}
	claims, err := read.query(c.Firestore.Collection(invitation.InvitationsCollection).
		Where("claimed_uid", "==", report.NewUID).Limit(1))
	if err != nil {
		return fmt.Errorf("find claimed invitation: %w", err)
	}
	if docs[0].Exists() || docs[1].Exists() || len(claims) > 0 {
		report.problem("the new account must be empty, without admission or a claimed invitation")
	}
	if docs[2].Exists() || docs[3].Exists() {
		report.problem("a disconnect cleanup is unfinished")
	}
	// A legacy account may have no account document, which reads as nil here.
	if admitted, checkErr := (auth.Session{Provider: "custom"}).Check(docs[4].Data(), true); checkErr != nil || !admitted {
		report.problem("the old account can't sign in with Strava: it is inactive, malformed or already moved")
	}
	if docs[5].Data()["enrollment"] != true {
		report.problem("the enrollment gate is off")
	}
	if sealed := docs[6].Data(); sealed["frozen"] != true || sealed["rollback_allowed"] != false {
		report.problem("the registry isn't frozen and sealed")
	}
	return nil
}

// checkMigrations allows one unfinished move at a time. A move that has only been
// recorded can start again.
func (c *Checker) checkMigrations(read reader, report *Report) error {
	docs, err := read.query(c.Firestore.Collection(activityconnection.UIDMigrationsCollection).Query)
	if err != nil {
		return fmt.Errorf("list unfinished moves: %w", err)
	}
	for _, doc := range docs {
		data := doc.Data()
		switch {
		case doc.Ref.ID != report.NewUID || data["old_uid"] != report.OldUID:
			report.problem("another move is unfinished")
		case data["step"] != string(StepRecorded):
			report.problem("this move already reached step %v; run it again to continue", data["step"])
		}
	}
	return nil
}

// checkInvitation finds an invitation that could admit the new login during a move.
func (c *Checker) checkInvitation(read reader, report *Report) error {
	if report.NewLoginEmail == "" {
		return nil // checkNewLogin reports this.
	}
	email, err := invitation.NormalizeEmail(report.NewLoginEmail)
	if err != nil {
		return fmt.Errorf("new login's email: %w", err)
	}
	found, err := read.getAll([]*firestore.DocumentRef{c.Firestore.Collection(invitation.InvitationsCollection).Doc(invitation.DocumentID(email))})
	if err != nil {
		return fmt.Errorf("read invitation: %w", err)
	}
	if found[0].Exists() && found[0].Data()["status"] != invitation.Revoked {
		report.problem("the new login's email has an invitation; revoke it first")
	}
	return nil
}

// A move knows these collections and documents under a user.
var (
	userCollections = []string{stravatoken.PrivateCollection, configCollection, activityconnection.ConnectionsCollection}
	userDocuments   = []string{
		stravatoken.PrivateCollection + "/" + stravatoken.ProfileDocument,
		stravatoken.PrivateCollection + "/" + stravatoken.TokensDocument,
		configCollection + "/" + configDocument,
		activityconnection.ConnectionsCollection + "/" + activityconnection.Provider,
	}
)

// checkCollections refuses a collection that a move doesn't know. A transaction can't
// list collections, and the security rules let no client create another one.
func (c *Checker) checkCollections(ctx context.Context, report *Report) error {
	for _, uid := range []string{report.OldUID, report.NewUID} {
		collections, err := c.Firestore.Collection(stravatoken.UsersCollection).Doc(uid).Collections(ctx).GetAll()
		if err != nil {
			return fmt.Errorf("list collections: %w", err)
		}
		for _, collection := range collections {
			if !slices.Contains(userCollections, collection.ID) {
				report.problem("an account has an unexpected collection, %s", collection.ID)
			}
		}
	}
	return nil
}

// storedDocuments names a user's documents without reading their contents.
func (c *Checker) storedDocuments(read reader, uid string) ([]string, error) {
	names := []string{}
	for _, collection := range userCollections {
		docs, err := read.query(c.Firestore.Collection(stravatoken.UsersCollection).Doc(uid).Collection(collection).Select())
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", collection, err)
		}
		for _, doc := range docs {
			names = append(names, collection+"/"+doc.Ref.ID)
		}
	}
	return names, nil
}

// checkDocuments requires that the old account holds only what a move carries over,
// and that the new one holds nothing.
func (c *Checker) checkDocuments(read reader, report *Report) error {
	occupied, err := c.storedDocuments(read, report.NewUID)
	if err != nil {
		return err
	}
	if len(occupied) > 0 {
		report.problem("the new account must be empty, but it has documents")
	}
	stored, err := c.storedDocuments(read, report.OldUID)
	if err != nil {
		return err
	}
	for _, name := range stored {
		if !slices.Contains(userDocuments, name) {
			report.problem("the old account has an unexpected document, %s", name)
		}
	}
	hasProfile, hasTokens := slices.Contains(stored, userDocuments[0]), slices.Contains(stored, userDocuments[1])
	if !hasProfile {
		if !c.AllowMissingGrant || hasTokens {
			report.problem("the old account has no Strava profile")
		}
		return nil
	}
	if !hasTokens && c.AllowMissingGrant { // checkToken covers every other account.
		report.problem("the old account has a Strava profile but no tokens")
	}
	profile, err := read.getAll([]*firestore.DocumentRef{c.Firestore.Doc(stravatoken.UsersCollection + "/" + report.OldUID + "/" + userDocuments[0])})
	if err != nil {
		return fmt.Errorf("read Strava profile: %w", err)
	}
	if athlete, ok := profile[0].Data()["strava_athlete_id"].(int64); !ok || strconv.FormatInt(athlete, 10) != report.OldUID {
		report.problem("the Strava profile belongs to another athlete")
	}
	return nil
}

func (c *Checker) checkConnection(read reader, report *Report) error {
	resolved, err := read.resolve(report.OldUID)
	if errors.Is(err, activityconnection.ErrNotFound) || errors.Is(err, activityconnection.ErrConflict) {
		report.problem("the old account has no matching active Strava connection")
		return nil
	}
	if err != nil {
		return fmt.Errorf("read connection: %w", err)
	}
	if resolved.Provenance == activityconnection.OwnerMove {
		report.problem("this account has already moved")
		return nil
	}
	if resolved.UID != report.OldUID || resolved.Provenance != activityconnection.LegacyUID {
		report.problem("the Strava connection does not belong to the old account")
		return nil
	}
	report.Generation, report.connection = resolved.Generation, resolved.Record
	return nil
}

// checkToken reads only the expiry, never the credentials.
func (c *Checker) checkToken(read reader, report *Report) error {
	ref := c.Firestore.Collection(stravatoken.UsersCollection).Doc(report.OldUID).
		Collection(stravatoken.PrivateCollection)
	docs, err := read.query(ref.Where(firestore.DocumentID, "==", ref.Doc(stravatoken.TokensDocument)).Select("expires_at"))
	if err != nil {
		return fmt.Errorf("read token expiry: %w", err)
	}
	if len(docs) == 0 {
		// The dispatcher deletes the token as soon as the athlete disconnects, even while
		// deliveries are held. checkInventory may have run before that.
		if !c.AllowMissingGrant {
			report.problem("the old account has no Strava token; it may have just disconnected")
		}
		return nil
	}
	expires, ok := docs[0].Data()["expires_at"].(int64)
	if !ok || time.Until(time.Unix(expires, 0)) < minTokenLife {
		report.problem("the Strava token expires within an hour, so a service could refresh it during the move")
	}
	return nil
}
