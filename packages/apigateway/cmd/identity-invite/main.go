// identity-invite is the owner's tool for inviting people by email. It never
// sends email or creates logins: the invitee asks for a sign-in link themselves.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/user"
	"time"

	"cloud.google.com/go/firestore"
	firebase "firebase.google.com/go/v4"
	firebaseauth "firebase.google.com/go/v4/auth"
	firestoreadapter "github.com/andy-esch/desirelines/packages/apigateway/adapters/firestore"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
)

const (
	modeIssue  = "issue"
	modeRevoke = "revoke"
	modeList   = "list"

	defaultTTLDays = 7
	maxTTLDays     = 30
)

type options struct {
	mode, project, database, confirm, email, issuedBy, signInURL string
	ttl                                                          time.Duration
}

// receipt is one JSON line per invitation.
type receipt struct {
	Mode      string `json:"mode"`
	Project   string `json:"project"`
	Outcome   string `json:"outcome"`
	SignInURL string `json:"sign_in_url,omitempty"`
	*invitation.Record
}

func parseOptions(args []string) (options, error) {
	usage := errors.New("usage: identity-invite issue|revoke|list --project P --database D [flags]")
	if len(args) == 0 {
		return options{}, usage
	}
	result := options{mode: args[0]}
	if result.mode != modeIssue && result.mode != modeRevoke && result.mode != modeList {
		return result, usage
	}
	var appURL string
	var ttlDays int
	flags := flag.NewFlagSet("identity-invite "+result.mode, flag.ContinueOnError)
	flags.StringVar(&result.project, "project", "", "explicit Firebase/GCP project")
	flags.StringVar(&result.database, "database", "", "explicit Firestore database")
	if result.mode != modeList {
		flags.StringVar(&result.confirm, "confirm-project", "", "must match --project")
		flags.StringVar(&result.email, "email", "", "the invitee's address")
	}
	if result.mode == modeIssue {
		flags.IntVar(&ttlDays, "ttl-days", defaultTTLDays, "days until the invitation expires")
		flags.StringVar(&appURL, "app-url", "", "this environment's web app, e.g. https://app.example.com")
		flags.StringVar(&result.issuedBy, "issued-by", localUser(), "name recorded as the issuer")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return result, fmt.Errorf("parse flags: %w", err)
	}
	if flags.NArg() != 0 || result.project == "" || result.database == "" {
		return result, errors.New("explicit --project and --database required; no other positional arguments")
	}
	if result.mode == modeList {
		return result, nil
	}
	if err := result.checkChange(); err != nil || result.mode == modeRevoke {
		return result, err
	}
	err := result.checkIssue(ttlDays, appURL)
	return result, err
}

// checkChange covers both commands that change who can get in.
func (o *options) checkChange() error {
	if o.confirm != o.project {
		return errors.New("this changes access: --confirm-project must match --project")
	}
	email, err := invitation.NormalizeEmail(o.email)
	if err != nil {
		return fmt.Errorf("--email: %w", err)
	}
	o.email = email
	return nil
}

func (o *options) checkIssue(ttlDays int, appURL string) error {
	if ttlDays < 1 || ttlDays > maxTTLDays {
		return fmt.Errorf("--ttl-days must be 1 to %d", maxTTLDays)
	}
	if o.issuedBy == "" {
		return errors.New("--issued-by required")
	}
	link, err := signInURL(appURL)
	if err != nil {
		return err
	}
	o.ttl, o.signInURL = time.Duration(ttlDays)*24*time.Hour, link
	return nil
}

func signInURL(appURL string) (string, error) {
	parsed, err := url.Parse(appURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", errors.New("--app-url must be an https origin")
	}
	return "https://" + parsed.Host + "/auth/email", nil
}

func localUser() string {
	current, err := user.Current()
	if err != nil {
		return ""
	}
	return current.Username
}

// checkEmulators refuses a mix of real and emulated services. With only the Auth
// emulator set, the existing-login check would pass against an empty emulator
// while the invitation went to the real database.
func checkEmulators() error {
	if (os.Getenv("FIRESTORE_EMULATOR_HOST") == "") != (os.Getenv("FIREBASE_AUTH_EMULATOR_HOST") == "") {
		return errors.New("set both FIRESTORE_EMULATOR_HOST and FIREBASE_AUTH_EMULATOR_HOST, or neither")
	}
	return nil
}

func run(ctx context.Context, args []string, out io.Writer) error {
	config, err := parseOptions(args)
	if err != nil {
		return err
	}
	if emulatorErr := checkEmulators(); emulatorErr != nil {
		return emulatorErr
	}
	db, err := firestore.NewClientWithDatabase(ctx, config.project, config.database)
	if err != nil {
		return fmt.Errorf("open Firestore: %w", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			slog.Warn("close Firestore", "error", closeErr)
		}
	}()
	store := firestoreadapter.NewInvitationStore(db)
	switch config.mode {
	case modeIssue:
		return issue(ctx, &config, store, out)
	case modeRevoke:
		record, changed, revokeErr := store.Revoke(ctx, config.email)
		if revokeErr != nil {
			return refusal(record, revokeErr)
		}
		return write(out, &config, outcome(changed, "revoked", "already_revoked"), record)
	default:
		records, listErr := store.List(ctx)
		if listErr != nil {
			return fmt.Errorf("list: %w", listErr)
		}
		for i := range records {
			state := records[i].Status
			if state == invitation.Pending && !records[i].Open(time.Now()) {
				state = "expired"
			}
			if writeErr := write(out, &config, state, &records[i]); writeErr != nil {
				return writeErr
			}
		}
		return nil
	}
}

func issue(ctx context.Context, config *options, store *firestoreadapter.InvitationStore, out io.Writer) error {
	app, err := firebase.NewApp(ctx, &firebase.Config{ProjectID: config.project})
	if err != nil {
		return fmt.Errorf("open Firebase: %w", err)
	}
	logins, err := app.Auth(ctx)
	if err != nil {
		return fmt.Errorf("open Firebase Auth: %w", err)
	}
	record, created, err := store.Issue(ctx, config.email, config.issuedBy, config.ttl, func(ctx context.Context, email string) error {
		return requireNoLogin(ctx, logins, email)
	})
	if err != nil {
		return refusal(record, err)
	}
	return write(out, config, outcome(created, "issued", "already_open"), record)
}

// requireNoLogin stops for owner review if the address already has a login, or
// if Firebase cannot say. An older login may belong to someone else.
func requireNoLogin(ctx context.Context, logins *firebaseauth.Client, email string) error {
	existing, err := logins.GetUserByEmail(ctx, email)
	if err == nil {
		return fmt.Errorf("this address already has login %s; review it before inviting", existing.UID)
	}
	if firebaseauth.IsUserNotFound(err) {
		return nil
	}
	return fmt.Errorf("could not check for an existing login: %w", err)
}

func refusal(record *invitation.Record, err error) error {
	if errors.Is(err, invitation.ErrAlreadyClaimed) && record != nil {
		return fmt.Errorf("%w by UID %s; removing an admitted user is a separate action", invitation.ErrAlreadyClaimed, record.ClaimedUID)
	}
	return err
}

func outcome(changed bool, yes, no string) string {
	if changed {
		return yes
	}
	return no
}

func write(out io.Writer, config *options, result string, record *invitation.Record) error {
	if err := json.NewEncoder(out).Encode(receipt{Mode: config.mode, Project: config.project, Outcome: result, SignInURL: config.signInURL, Record: record}); err != nil {
		return fmt.Errorf("write receipt: %w", err)
	}
	return nil
}

func mainCode() int {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func main() { os.Exit(mainCode()) }
