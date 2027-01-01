// Package accountmove moves one account from its Strava athlete ID to a random UID.
// So far it only checks whether an account is ready to move, and changes nothing.
package accountmove

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/connectionbootstrap"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
}

func (r *Report) problem(format string, args ...any) {
	r.Problems = append(r.Problems, fmt.Sprintf(format, args...))
}

// Operations reports deliveries, jobs and deploys that could write during a move.
type Operations interface {
	Problems(ctx context.Context, oldUID string) ([]string, error)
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
	if err := pair.Validate(); err != nil {
		return report, err
	}
	if c.AllowMissingGrant {
		if environment, err := environmentOf(c.Project); err != nil || environment != "dev" {
			return report, errors.New("a missing Strava grant is accepted only in a dev project")
		}
	}
	for _, check := range []func(context.Context, *Report) error{
		c.checkInventory, c.checkNewLogin, c.checkInvitation, c.checkFirestore, c.checkOldDocuments, c.checkConnection, c.checkToken, c.checkPostgres,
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

// checkFirestore requires an empty destination, an old account that the move can carry
// over whole, and no unfinished cleanup.
func (c *Checker) checkFirestore(ctx context.Context, report *Report) error {
	allowed := c.Firestore.Collection(stravatoken.AllowlistCollection)
	users := c.Firestore.Collection(stravatoken.UsersCollection)
	pending := c.Firestore.Collection(activityconnection.PendingCleanupCollection)
	migration := c.Firestore.Collection(activityconnection.MigrationCollection)
	docs, err := c.Firestore.GetAll(ctx, []*firestore.DocumentRef{
		allowed.Doc(report.NewUID), users.Doc(report.NewUID), pending.Doc(report.OldUID), pending.Doc(report.NewUID),
		users.Doc(report.OldUID), migration.Doc(invitation.GateDocument), migration.Doc(activityconnection.MigrationDocument),
	})
	if err != nil {
		return fmt.Errorf("read account records: %w", err)
	}
	collections, err := users.Doc(report.NewUID).Collections(ctx).GetAll()
	if err != nil {
		return fmt.Errorf("list new account's collections: %w", err)
	}
	claims, err := c.Firestore.Collection(invitation.InvitationsCollection).
		Where("claimed_uid", "==", report.NewUID).Limit(1).Documents(ctx).GetAll()
	if err != nil {
		return fmt.Errorf("find claimed invitation: %w", err)
	}
	occupied := docs[0].Exists() || docs[1].Exists() || len(collections) > 0 || len(claims) > 0
	if occupied {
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

// checkInvitation finds an invitation that could admit the new login during a move.
func (c *Checker) checkInvitation(ctx context.Context, report *Report) error {
	if report.NewLoginEmail == "" {
		return nil // checkNewLogin reports this.
	}
	email, err := invitation.NormalizeEmail(report.NewLoginEmail)
	if err != nil {
		return fmt.Errorf("new login's email: %w", err)
	}
	found, err := c.Firestore.Collection(invitation.InvitationsCollection).Doc(invitation.DocumentID(email)).Get(ctx)
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read invitation: %w", err)
	}
	if found.Data()["status"] != invitation.Revoked {
		report.problem("the new login's email has an invitation; revoke it first")
	}
	return nil
}

// checkOldDocuments refuses a document that a move wouldn't know to carry over.
func (c *Checker) checkOldDocuments(ctx context.Context, report *Report) error {
	known := []string{
		stravatoken.PrivateCollection + "/" + stravatoken.ProfileDocument,
		stravatoken.PrivateCollection + "/" + stravatoken.TokensDocument,
		activityconnection.ConnectionsCollection + "/" + activityconnection.Provider,
		"config/v1",
	}
	collections, err := c.Firestore.Collection(stravatoken.UsersCollection).Doc(report.OldUID).Collections(ctx).GetAll()
	if err != nil {
		return fmt.Errorf("list old account's collections: %w", err)
	}
	for _, collection := range collections {
		refs, listErr := collection.DocumentRefs(ctx).GetAll()
		if listErr != nil {
			return fmt.Errorf("list old account's %s: %w", collection.ID, listErr)
		}
		for _, ref := range refs {
			if name := collection.ID + "/" + ref.ID; !slices.Contains(known, name) {
				report.problem("the old account has an unexpected document, %s", name)
			}
		}
	}
	return nil
}

func (c *Checker) checkConnection(ctx context.Context, report *Report) error {
	resolved, err := (activityconnection.Store{Client: c.Firestore}).ResolveConnection(ctx, report.OldUID)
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
	report.Generation = resolved.Generation
	return nil
}

// checkToken reads only the expiry, never the credentials.
func (c *Checker) checkToken(ctx context.Context, report *Report) error {
	ref := c.Firestore.Collection(stravatoken.UsersCollection).Doc(report.OldUID).
		Collection(stravatoken.PrivateCollection)
	docs, err := ref.Where(firestore.DocumentID, "==", ref.Doc(stravatoken.TokensDocument)).
		Select("expires_at").Documents(ctx).GetAll()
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
