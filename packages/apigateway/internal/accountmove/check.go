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
	"github.com/andy-esch/desirelines/packages/apigateway/internal/connectionbootstrap"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The Strava token must outlast the move, so that no service refreshes it part-way.
const minTokenLife = time.Hour

const pendingDeauthCollection = "deauthorization_cleanup_pending"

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
	Problems(ctx context.Context) ([]string, error)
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
	// AllowMissingGrant accepts an account without Strava documents. Only a dev
	// project may use it.
	AllowMissingGrant bool
}

// Check returns every problem it finds. An error means that a check couldn't run.
func (c *Checker) Check(ctx context.Context, pair Pair) (Report, error) {
	report := Report{Pair: pair, Project: c.Project, Database: c.Database, Problems: []string{}, ConfirmByHand: []string{
		"The owner has confirmed this exact pair of UIDs.",
		"Deploys are paused. A deploy would also resume held deliveries.",
		"A PostgreSQL backup branch exists, and Firestore's recovery window covers the move.",
	}}
	if err := pair.Validate(); err != nil {
		return report, err
	}
	if c.AllowMissingGrant && !strings.HasSuffix(c.Project, "-dev") {
		return report, errors.New("a missing Strava grant is accepted only in a dev project")
	}
	for _, check := range []func(context.Context, *Report) error{
		c.checkInventory, c.checkNewLogin, c.checkFirestore, c.checkConnection, c.checkToken, c.checkPostgres,
	} {
		if err := check(ctx, &report); err != nil {
			return report, err
		}
	}
	problems, err := c.Operations.Problems(ctx)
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
	if missing := inventory.MissingLegacyDocuments[report.OldUID]; len(missing) > 0 && !c.AllowMissingGrant {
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
	for _, provider := range login.Providers {
		if provider != "password" { // Firebase's ID for email links too.
			report.problem("the new login also uses %s", provider)
		}
	}
	return nil
}

// checkFirestore requires an empty destination and no unfinished cleanup.
func (c *Checker) checkFirestore(ctx context.Context, report *Report) error {
	allowed := c.Firestore.Collection(stravatoken.AllowlistCollection)
	users := c.Firestore.Collection(stravatoken.UsersCollection)
	pending := c.Firestore.Collection(pendingDeauthCollection)
	docs, err := c.Firestore.GetAll(ctx, []*firestore.DocumentRef{
		allowed.Doc(report.NewUID), users.Doc(report.NewUID), pending.Doc(report.OldUID), pending.Doc(report.NewUID),
		users.Doc(report.OldUID), c.Firestore.Collection(activityconnection.MigrationCollection).Doc(invitation.GateDocument),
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
	if docs[0].Exists() || docs[1].Exists() || len(collections) > 0 || len(claims) > 0 {
		report.problem("the new account must be empty, without admission or a claimed invitation")
	}
	if docs[2].Exists() || docs[3].Exists() {
		report.problem("a disconnect cleanup is unfinished")
	}
	// A legacy account may have no account document yet.
	if old := docs[4].Data(); docs[4].Exists() && (old["bridge_retired_at"] != nil || (old["state"] != nil && old["state"] != "active")) {
		report.problem("the old account is not active, or its Strava sign-in is already retired")
	}
	if docs[5].Data()["enrollment"] != true {
		report.problem("the enrollment gate is off")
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
	if status.Code(err) == codes.NotFound || (err == nil && len(docs) == 0) {
		return nil // checkInventory reports a missing document.
	}
	if err != nil {
		return fmt.Errorf("read token expiry: %w", err)
	}
	expires, ok := docs[0].Data()["expires_at"].(int64)
	if !ok || time.Until(time.Unix(expires, 0)) < minTokenLife {
		report.problem("the Strava token expires within an hour, so a service could refresh it during the move")
	}
	return nil
}
