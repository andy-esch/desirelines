package connectionbootstrap

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
)

func TestReviewRejectsUntrustedAndDriftedOwners(t *testing.T) {
	inventory := Inventory{Project: "demo-test-project", Database: "test", PostgresTarget: "localhost:5432/test", Candidates: []string{"111"}, Issues: []Issue{{"222", "allowlist-only", false}}}
	manifest := Manifest{Project: "demo-test-project", Database: "test", PostgresTarget: "localhost:5432/test", OperationID: "test-1", ReviewedLegacyUIDs: true, UIDs: []string{"111"}, Excluded: map[string]string{"222": "not previously enrolled; admission remains frozen"}}
	if err := Review(&inventory, &manifest); err != nil {
		t.Fatal(err)
	}
	tests := map[string]func(*Inventory, *Manifest){
		"no attestation":         func(_ *Inventory, m *Manifest) { m.ReviewedLegacyUIDs = false },
		"wrong Postgres":         func(_ *Inventory, m *Manifest) { m.PostgresTarget = "other:5432/test" },
		"wrong project":          func(_ *Inventory, m *Manifest) { m.Project = "other" },
		"new candidate":          func(i *Inventory, _ *Manifest) { i.Candidates = append(i.Candidates, "333") },
		"profile tampering":      func(i *Inventory, _ *Manifest) { i.Issues = append(i.Issues, Issue{"111", "profile claims 222", true}) },
		"unresolved orphan":      func(i *Inventory, _ *Manifest) { i.Issues = append(i.Issues, Issue{"444", "orphan", true}) },
		"claim excluded subject": func(_ *Inventory, m *Manifest) { m.UIDs = append(m.UIDs, "222") },
		"unsafe operation":       func(_ *Inventory, m *Manifest) { m.OperationID = "../x" },
		"ambiguous subject":      func(_ *Inventory, m *Manifest) { m.UIDs = []string{"0111"} },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			i, m := inventory, manifest
			mutate(&i, &m)
			if err := Review(&i, &m); err == nil {
				t.Fatal("unsafe inventory accepted")
			}
		})
	}
}

func TestManifestDispositionsMustMatchInventory(t *testing.T) {
	inventory := Inventory{Project: "demo-test-project", Database: "test", PostgresTarget: "localhost:5432/test", Candidates: []string{"111"}}
	valid := func() Manifest {
		return Manifest{Project: inventory.Project, Database: inventory.Database, PostgresTarget: inventory.PostgresTarget, OperationID: "operation", ReviewedLegacyUIDs: true, UIDs: []string{"111"}}
	}
	for name, mutate := range map[string]func(*Manifest){
		"duplicate UID":             func(m *Manifest) { m.UIDs = append(m.UIDs, "111") },
		"empty exclusion":           func(m *Manifest) { m.Excluded = map[string]string{"222": ""} },
		"empty exclusion key":       func(m *Manifest) { m.Excluded = map[string]string{"": "reason"} },
		"stale exclusion":           func(m *Manifest) { m.Excluded = map[string]string{"222": "old snapshot"} },
		"unsupported claimed owner": func(m *Manifest) { m.UIDs = append(m.UIDs, "222") },
		"missing Postgres target":   func(m *Manifest) { m.PostgresTarget = "" },
		"skip eligible owner":       func(m *Manifest) { m.UIDs = nil; m.Excluded = map[string]string{"111": "skip"} },
	} {
		t.Run(name, func(t *testing.T) {
			manifest := valid()
			mutate(&manifest)
			if reviewErr := Review(&inventory, &manifest); reviewErr == nil {
				t.Fatal("unreviewed or inconsistent ownership accepted")
			}
		})
	}
	r := Record("111", "operation")
	if validationErr := r.Validate(); validationErr != nil {
		t.Fatal(validationErr)
	}
}

func TestAuthInventoryDoesNotInferLegacyProofFromUIDShape(t *testing.T) {
	user := func(uid string) *firebaseauth.ExportedUserRecord {
		return &firebaseauth.ExportedUserRecord{UserRecord: &firebaseauth.UserRecord{UserInfo: &firebaseauth.UserInfo{UID: uid}, UserMetadata: &firebaseauth.UserMetadata{LastLogInTimestamp: 1}}}
	}
	users := map[string]*firebaseauth.ExportedUserRecord{"111": user("111"), "222": user("222"), "333": user("333"), "444": user("444"), "opaque-user": user("opaque-user"), "555": user("555")}
	users["222"].Disabled = true
	users["333"].UserMetadata.LastLogInTimestamp = 0
	users["444"].ProviderUserInfo = []*firebaseauth.UserInfo{{ProviderID: "google.com"}}
	allowed := map[string]bool{"111": true, "222": true, "333": true, "444": true, "opaque-user": true, "777": true}
	inventory := Inventory{Candidates: []string{}, Issues: []Issue{}}
	inventory.checkAuth(users, allowed)
	if !reflect.DeepEqual(inventory.Candidates, []string{"111"}) {
		t.Fatalf("unproved candidates: %v", inventory.Candidates)
	}
	issues := map[string]bool{}
	for _, issue := range inventory.Issues {
		issues[issue.UID] = issue.Blocking
	}
	for _, uid := range []string{"222", "333", "444", "opaque-user"} {
		if !issues[uid] {
			t.Fatalf("unproved admitted UID %s was not blocked", uid)
		}
	}
	for _, uid := range []string{"555", "777"} {
		if blocking, present := issues[uid]; !present || blocking {
			t.Fatalf("non-admitted/pending UID %s lacks an explicit review disposition", uid)
		}
	}
}

func TestInventoryRejectsInvalidDatabaseConfigBeforeClientAccess(t *testing.T) {
	for _, target := range []string{"postgresql://%zz", "postgresql://localhost:1,localhost:2/registry_test", "postgresql://host-a,host-b/registry_test"} {
		if _, scanErr := Scan(context.Background(), nil, nil, target, "project", "database"); scanErr == nil {
			t.Fatalf("invalid or ambiguous database target accepted: %s", target)
		}
	}
}

func TestReviewRequiresExactMissingDocumentAcknowledgement(t *testing.T) {
	profile, tokens := stravatoken.ProfileDocument, stravatoken.TokensDocument
	for _, missing := range [][]string{{profile}, {tokens}, {profile, tokens}} {
		t.Run(strings.Join(missing, "+"), func(t *testing.T) {
			inventory := Inventory{Project: "project", Database: "database", PostgresTarget: "host:5432/db", Candidates: []string{"111"}, MissingLegacyDocuments: map[string][]string{"111": missing}}
			manifest := Manifest{Project: inventory.Project, Database: inventory.Database, PostgresTarget: inventory.PostgresTarget, OperationID: "reviewed", ReviewedLegacyUIDs: true, UIDs: []string{"111"}}
			if err := Review(&inventory, &manifest); err == nil {
				t.Fatal("missing documents accepted without acknowledgement")
			}
			manifest.MissingLegacyDocuments = map[string][]string{"111": slices.Clone(missing)}
			slices.Reverse(manifest.MissingLegacyDocuments["111"])
			if err := Review(&inventory, &manifest); err != nil {
				t.Fatalf("reviewed missing documents rejected: %v", err)
			}
			inventory.Issues = []Issue{{UID: "111", Reason: "untrusted profile subject mismatch", Blocking: true}}
			if err := Review(&inventory, &manifest); err == nil {
				t.Fatal("document acknowledgement overrode ownership conflict")
			}
			inventory.Issues = nil
			inventory.MissingLegacyDocuments = nil
			if err := Review(&inventory, &manifest); err == nil {
				t.Fatal("restored documents accepted against stale acknowledgement")
			}
		})
	}
}

func TestReviewRejectsInvalidOrDriftedDocumentAcknowledgements(t *testing.T) {
	profile, tokens := stravatoken.ProfileDocument, stravatoken.TokensDocument
	for name, acknowledged := range map[string]map[string][]string{
		"empty":                          {"111": {}},
		"unknown document":               {"111": {"access_token"}},
		"duplicate document":             {"111": {tokens, tokens}},
		"unclaimed UID":                  {"222": {tokens}},
		"ambiguous UID":                  {"0111": {tokens}},
		"unreviewed missing profile":     {"111": {tokens}},
		"unreviewed missing credentials": {"111": {profile}},
	} {
		t.Run(name, func(t *testing.T) {
			inventory := Inventory{Project: "project", Database: "database", PostgresTarget: "host:5432/db", Candidates: []string{"111"}, MissingLegacyDocuments: map[string][]string{"111": {profile, tokens}}}
			manifest := Manifest{Project: inventory.Project, Database: inventory.Database, PostgresTarget: inventory.PostgresTarget, OperationID: "reviewed", ReviewedLegacyUIDs: true, UIDs: []string{"111"}, MissingLegacyDocuments: acknowledged}
			if err := Review(&inventory, &manifest); err == nil {
				t.Fatal("invalid or incomplete acknowledgement accepted")
			}
		})
	}
}

func TestReviewNamesExactlyTheMovedAccounts(t *testing.T) {
	inventory := Inventory{Project: "project", Database: "database", PostgresTarget: "host:5432/db", Candidates: []string{"111"}, Moved: []MovedOwner{{UID: "new-uid", Subject: "222"}}}
	review := func(moved map[string]string, change func(*Manifest)) error {
		manifest := Manifest{Project: inventory.Project, Database: inventory.Database, PostgresTarget: inventory.PostgresTarget, OperationID: "reviewed", ReviewedLegacyUIDs: true, UIDs: []string{"111"}, Moved: moved}
		if change != nil {
			change(&manifest)
		}
		return Review(&inventory, &manifest)
	}
	if err := review(map[string]string{"new-uid": "222"}, nil); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		moved  map[string]string
		change func(*Manifest)
	}{
		"missing":             {},
		"wrong subject":       {moved: map[string]string{"new-uid": "333"}},
		"not found":           {moved: map[string]string{"new-uid": "222", "other-uid": "333"}},
		"UID kept":            {moved: map[string]string{"new-uid": "222", "333": "333"}},
		"invalid subject":     {moved: map[string]string{"new-uid": "0222"}},
		"invalid UID":         {moved: map[string]string{"new/uid": "222"}},
		"subject still used":  {moved: map[string]string{"new-uid": "111"}},
		"subject moved twice": {moved: map[string]string{"new-uid": "222", "other-uid": "222"}},
		"also excluded": {moved: map[string]string{"new-uid": "222"}, change: func(m *Manifest) {
			m.Excluded = map[string]string{"222": "old login"}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := review(tc.moved, tc.change); err == nil {
				t.Fatal("unreviewed or inconsistent move accepted")
			}
		})
	}
}

func TestPostgresTargetNamesOneDatabaseWithoutItsLogin(t *testing.T) {
	got, err := PostgresTarget("postgresql://someone:hunter2@DB.example.test:6543/app?sslmode=require")
	if err != nil || got != "db.example.test:6543/app" {
		t.Fatalf("target = %q, %v", got, err)
	}
	for _, url := range []string{"postgresql://someone:hunter2@a.example.test,b.example.test/app", "postgresql://someone:hunter2@a:bad/app",
		"postgresql://someone:hunter2@a/app?options=endpoint%3Db", "postgresql://someone:hunter2@a/app?hostaddr=127.0.0.1"} {
		if got, err = PostgresTarget(url); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("target = %q, %v", got, err)
		}
	}
}

func TestEmailOnlyLogin(t *testing.T) {
	login := func(change func(*firebaseauth.UserRecord)) *firebaseauth.ExportedUserRecord {
		user := &firebaseauth.UserRecord{UserInfo: &firebaseauth.UserInfo{Email: "new@example.test"}, EmailVerified: true, ProviderUserInfo: []*firebaseauth.UserInfo{{ProviderID: "password"}}}
		change(user)
		return &firebaseauth.ExportedUserRecord{UserRecord: user}
	}
	if !emailOnlyLogin(login(func(*firebaseauth.UserRecord) {})) {
		t.Error("refused an email login")
	}
	for name, user := range map[string]*firebaseauth.ExportedUserRecord{
		"missing":    nil,
		"disabled":   login(func(u *firebaseauth.UserRecord) { u.Disabled = true }),
		"unverified": login(func(u *firebaseauth.UserRecord) { u.EmailVerified = false }),
		"no email":   login(func(u *firebaseauth.UserRecord) { u.Email = "" }),
		"another provider": login(func(u *firebaseauth.UserRecord) {
			u.ProviderUserInfo = append(u.ProviderUserInfo, &firebaseauth.UserInfo{ProviderID: "google.com"})
		}),
	} {
		if emailOnlyLogin(user) {
			t.Errorf("accepted: %s", name)
		}
	}
}
