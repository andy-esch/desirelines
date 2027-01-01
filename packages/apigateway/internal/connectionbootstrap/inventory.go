package connectionbootstrap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"

	"cloud.google.com/go/firestore"
	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
	"github.com/jackc/pgx/v5"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func inventoryError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("identity inventory %s: %w", operation, err)
}
func (i *Inventory) issue(uid, reason string, blocking bool) {
	i.Issues = append(i.Issues, Issue{UID: uid, Reason: reason, Blocking: blocking})
}

// Scan reads server-managed identities/admissions, document paths and persisted
// ownership. Token payloads are never read. Profiles can report a mismatch only.
func Scan(ctx context.Context, auth *firebaseauth.Client, db *firestore.Client, postgresURL, project, database string) (Inventory, error) {
	out := Inventory{Project: project, Database: database, Candidates: []string{}, Issues: []Issue{}}
	target, targetErr := PostgresTarget(postgresURL)
	if targetErr != nil {
		return out, targetErr
	}
	out.PostgresTarget = target
	users, userErr := readUsers(ctx, auth)
	if userErr != nil {
		return out, userErr
	}
	allowed, admissionErr := readAdmissions(ctx, db)
	if admissionErr != nil {
		return out, admissionErr
	}
	if movedErr := out.readMoved(ctx, db); movedErr != nil {
		return out, movedErr
	}
	out.checkAuth(users, allowed)
	out.checkMovedLogins(users, allowed)
	if accountErr := out.checkMovedAccount(ctx, db, users); accountErr != nil {
		return out, accountErr
	}
	if documentErr := out.checkUserDocuments(ctx, db, users, allowed); documentErr != nil {
		return out, documentErr
	}
	if persistedErr := out.checkPersistedOwners(ctx, postgresURL, users, allowed); persistedErr != nil {
		return out, persistedErr
	}
	if registryErr := out.checkRegistry(ctx, db, users, allowed); registryErr != nil {
		return out, registryErr
	}
	slices.Sort(out.Candidates)
	slices.SortFunc(out.Moved, func(a, b MovedOwner) int { return cmp.Compare(a.UID, b.UID) })
	slices.SortFunc(out.Issues, func(a, b Issue) int { return cmp.Or(cmp.Compare(a.UID, b.UID), cmp.Compare(a.Reason, b.Reason)) })
	return out, nil
}

func readUsers(ctx context.Context, auth *firebaseauth.Client) (map[string]*firebaseauth.ExportedUserRecord, error) {
	users := map[string]*firebaseauth.ExportedUserRecord{}
	iter := auth.Users(ctx, "")
	for {
		user, nextErr := iter.Next()
		if errors.Is(nextErr, iterator.Done) {
			return users, nil
		}
		if nextErr != nil {
			return nil, inventoryError("list Auth users", nextErr)
		}
		users[user.UID] = user
	}
}
func readAdmissions(ctx context.Context, db *firestore.Client) (map[string]bool, error) {
	allowed := map[string]bool{}
	refs := db.Collection(stravatoken.AllowlistCollection).DocumentRefs(ctx)
	for {
		ref, nextErr := refs.Next()
		if errors.Is(nextErr, iterator.Done) {
			return allowed, nil
		}
		if nextErr != nil {
			return nil, inventoryError("list admissions", nextErr)
		}
		if _, getErr := ref.Get(ctx); getErr != nil {
			return nil, inventoryError("read admission", getErr)
		}
		allowed[ref.ID] = true
	}
}
func (i *Inventory) checkAuth(users map[string]*firebaseauth.ExportedUserRecord, allowed map[string]bool) {
	for uid, user := range users {
		if _, moved := i.moved[uid]; moved {
			continue
		}
		_, keyErr := activityconnection.LookupKey(uid)
		if keyErr != nil || !allowed[uid] || user.Disabled || len(user.ProviderUserInfo) != 0 || user.UserMetadata == nil || user.UserMetadata.LastLogInTimestamp == 0 {
			i.issue(uid, "not an active legacy-custom-auth UID with matching admission; review provenance", allowed[uid])
			continue
		}
		i.Candidates = append(i.Candidates, uid)
	}
	for uid := range allowed {
		if _, moved := i.moved[uid]; !moved && users[uid] == nil {
			i.issue(uid, "allowlist-only entry has no existing Firebase user", false)
		}
	}
}
func (i *Inventory) checkUserDocuments(ctx context.Context, db *firestore.Client, users map[string]*firebaseauth.ExportedUserRecord, allowed map[string]bool) error {
	// DocumentRefs includes missing parents whose subcollections contain user data.
	refs := db.Collection(stravatoken.UsersCollection).DocumentRefs(ctx)
	seen := map[string]bool{}
	for {
		ref, nextErr := refs.Next()
		if errors.Is(nextErr, iterator.Done) {
			for _, uid := range slices.Concat(i.Candidates, slices.Collect(maps.Keys(i.moved))) {
				if !seen[uid] {
					i.recordMissingDocuments(uid, nil)
				}
			}
			return nil
		}
		if nextErr != nil {
			return inventoryError("list user paths", nextErr)
		}
		if users[ref.ID] == nil || !allowed[ref.ID] {
			i.issue(ref.ID, "orphan Firestore user paths", true)
		}
		seen[ref.ID] = true
		_, moved := i.moved[ref.ID]
		if profileErr := i.checkLegacyDocuments(ctx, ref, moved || slices.Contains(i.Candidates, ref.ID)); profileErr != nil {
			return profileErr
		}
		if connectionErr := i.checkUserConnection(ctx, db, ref); connectionErr != nil {
			return connectionErr
		}
	}
}
func (i *Inventory) checkUserConnection(ctx context.Context, db *firestore.Client, user *firestore.DocumentRef) error {
	_, getErr := user.Collection(activityconnection.ConnectionsCollection).Doc(activityconnection.Provider).Get(ctx)
	if status.Code(getErr) == codes.NotFound {
		return nil
	}
	if getErr != nil {
		return inventoryError("read connection for "+user.ID, getErr)
	}
	resolved, resolveErr := (activityconnection.Store{Client: db}).Resolve(ctx, i.subjectFor(user.ID))
	if resolveErr != nil || resolved.UID != user.ID {
		i.issue(user.ID, "orphan/conflicting registry connection", true)
	}
	return nil
}

func (i *Inventory) checkLegacyDocuments(ctx context.Context, user *firestore.DocumentRef, eligible bool) error {
	// An empty projection returns names only; never fetch credential payloads.
	docs, listErr := user.Collection(stravatoken.PrivateCollection).Select().Documents(ctx).GetAll()
	if listErr != nil {
		return inventoryError("list legacy private paths", listErr)
	}
	present := map[string]bool{}
	for _, doc := range docs {
		present[doc.Ref.ID] = true
	}
	if eligible {
		i.recordMissingDocuments(user.ID, present)
	}
	if !present[stravatoken.ProfileDocument] {
		return nil
	}
	profile, getErr := user.Collection(stravatoken.PrivateCollection).Doc(stravatoken.ProfileDocument).Get(ctx)
	if getErr != nil {
		return inventoryError("read profile metadata", getErr)
	}
	value, isInteger := profile.Data()["strava_athlete_id"].(int64)
	if !isInteger || strconv.FormatInt(value, 10) != i.subjectFor(user.ID) {
		i.issue(user.ID, "untrusted profile subject mismatch; not ownership evidence", true)
	}
	return nil
}

func (i *Inventory) recordMissingDocuments(uid string, present map[string]bool) {
	for _, name := range []string{stravatoken.ProfileDocument, stravatoken.TokensDocument} {
		if !present[name] {
			if i.MissingLegacyDocuments == nil {
				i.MissingLegacyDocuments = map[string][]string{}
			}
			i.MissingLegacyDocuments[uid] = append(i.MissingLegacyDocuments[uid], name)
		}
	}
}
func (i *Inventory) checkPersistedOwners(ctx context.Context, postgresURL string, users map[string]*firebaseauth.ExportedUserRecord, allowed map[string]bool) error {
	conn, connectErr := pgx.Connect(ctx, postgresURL)
	if connectErr != nil {
		return inventoryError("open Postgres", connectErr)
	}
	defer func() {
		if closeErr := conn.Close(ctx); closeErr != nil {
			slog.Warn("close inventory database", "error", closeErr)
		}
	}()
	tx, beginErr := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if beginErr != nil {
		return inventoryError("read-only transaction", beginErr)
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			slog.Warn("close read-only inventory", "error", rollbackErr)
		}
	}()
	if visibilityErr := CheckOwnerVisibility(ctx, tx); visibilityErr != nil {
		return visibilityErr
	}
	if generationErr := i.readGenerations(ctx, tx); generationErr != nil {
		return generationErr
	}
	if countErr := i.countMovedActivities(ctx, tx); countErr != nil {
		return countErr
	}
	return i.checkOwnerRows(ctx, tx, users, allowed)
}

func (i *Inventory) checkOwnerRows(ctx context.Context, tx pgx.Tx, users map[string]*firebaseauth.ExportedUserRecord, allowed map[string]bool) error {
	rows, queryErr := tx.Query(ctx, `SELECT a.user_id, COALESCE(e.source,''), COALESCE(e.external_owner_id,'') FROM desirelines.activities a LEFT JOIN desirelines.activity_external_ids e ON e.activity_id=a.id
 UNION SELECT user_id, source, external_owner_id FROM desirelines.activity_deletion_fences
 UNION SELECT user_id, source, external_owner_id FROM desirelines.activity_connection_generations`)
	if queryErr != nil {
		return inventoryError("read persisted owners", queryErr)
	}
	defer rows.Close()
	for rows.Next() {
		var uid, source, owner string
		if scanErr := rows.Scan(&uid, &source, &owner); scanErr != nil {
			return inventoryError("decode persisted owner", scanErr)
		}
		if !allowed[uid] || users[uid] == nil || source != activityconnection.Provider || owner != i.subjectFor(uid) {
			i.issue(uid, "persisted owner/source conflicts with registry/admission", true)
		}
	}
	return inventoryError("iterate persisted owners", rows.Err())
}

// readGenerations loads the connection that PostgreSQL accepts writes for, so that
// checkRegistry can compare it with Firestore's.
func (i *Inventory) readGenerations(ctx context.Context, tx pgx.Tx) error {
	rows, queryErr := tx.Query(ctx, `SELECT external_owner_id, generation FROM desirelines.activity_connection_generations WHERE source=$1`, activityconnection.Provider)
	if queryErr != nil {
		return inventoryError("read connection generations", queryErr)
	}
	defer rows.Close()
	i.generations = map[string]string{}
	for rows.Next() {
		var subject, generation string
		if scanErr := rows.Scan(&subject, &generation); scanErr != nil {
			return inventoryError("decode connection generation", scanErr)
		}
		i.generations[subject] = generation
	}
	return inventoryError("iterate connection generations", rows.Err())
}

func (i *Inventory) countMovedActivities(ctx context.Context, tx pgx.Tx) error {
	for uid, moved := range i.moved {
		owner := MovedOwner{UID: uid, Subject: moved.Subject, MigrationID: moved.BootstrapID}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM desirelines.activities WHERE user_id=$1`, uid).Scan(&owner.Activities); err != nil {
			return inventoryError("count moved activities", err)
		}
		i.Moved = append(i.Moved, owner)
	}
	return nil
}

// CheckOwnerVisibility fails if row-level security could hide rows from this login.
func CheckOwnerVisibility(ctx context.Context, tx pgx.Tx) error {
	var visible bool
	queryErr := tx.QueryRow(ctx, `SELECT bool_and(NOT c.relrowsecurity OR r.rolsuper OR r.rolbypassrls OR (NOT c.relforcerowsecurity AND pg_has_role(c.relowner, 'USAGE'))) FROM pg_class c CROSS JOIN pg_roles r WHERE c.oid IN ('desirelines.activities'::regclass, 'desirelines.activity_external_ids'::regclass, 'desirelines.activity_deletion_fences'::regclass, 'desirelines.activity_connection_generations'::regclass) AND r.rolname=current_user`).Scan(&visible)
	if queryErr != nil {
		return inventoryError("check ownership visibility", queryErr)
	}
	if !visible {
		return errors.New("ownership inventory needs an operator role that sees all activity owners; RLS-filtered snapshots are unsafe")
	}
	return nil
}
func (i *Inventory) checkRegistry(ctx context.Context, db *firestore.Client, users map[string]*firebaseauth.ExportedUserRecord, allowed map[string]bool) error {
	iter := db.Collection(activityconnection.LookupsCollection).Documents(ctx)
	defer iter.Stop()
	for {
		doc, nextErr := iter.Next()
		if errors.Is(nextErr, iterator.Done) {
			return nil
		}
		if nextErr != nil {
			return inventoryError("list registry", nextErr)
		}
		subject := strings.TrimPrefix(doc.Ref.ID, activityconnection.Provider+":")
		key, keyErr := activityconnection.LookupKey(subject)
		resolved, resolveErr := (activityconnection.Store{Client: db}).ResolveConnection(ctx, subject)
		if resolveErr != nil || keyErr != nil || key != doc.Ref.ID || i.subjectFor(resolved.UID) != subject || !allowed[resolved.UID] || users[resolved.UID] == nil {
			i.issue(doc.Ref.ID, "orphan/conflicting registry lookup", true)
			continue
		}
		// The row is seeded after bootstrap, so a legacy account may not have one yet.
		// A moved account needs one: without it PostgreSQL can refuse its activities.
		stored, bound := i.generations[subject]
		if (bound || resolved.Provenance == activityconnection.OwnerMove) && stored != resolved.Generation {
			i.issue(resolved.UID, "PostgreSQL connection generation is missing or differs from the registry", true)
		}
	}
}

// PostgresTarget names the one database in an address, without its login.
func PostgresTarget(postgresURL string) (string, error) {
	config, err := pgx.ParseConfig(postgresURL)
	if err != nil {
		return "", inventoryError("parse Postgres target", err)
	}
	for _, fallback := range config.Fallbacks {
		if fallback.Host != config.Host || fallback.Port != config.Port {
			return "", errors.New("inventory requires one Postgres host/port; multi-host failover is not supported")
		}
	}
	// These can send the connection elsewhere, such as to another Neon branch.
	for _, name := range []string{"options", "hostaddr"} {
		if config.RuntimeParams[name] != "" {
			return "", fmt.Errorf("the Postgres address must not set %s", name)
		}
	}
	return fmt.Sprintf("%s:%d/%s", strings.ToLower(config.Host), config.Port, config.Database), nil
}
