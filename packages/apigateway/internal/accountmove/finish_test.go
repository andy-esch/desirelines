package accountmove

import (
	"strings"
	"testing"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/connectionbootstrap"
)

func TestReviewInventory(t *testing.T) {
	const oldLogin = connectionbootstrap.OldLoginRemains
	record := &Record{OldUID: "123", NewUID: "new", MigrationID: "move-1"}
	moved := []connectionbootstrap.MovedOwner{{UID: "other", Subject: "9", MigrationID: "move-0"}, {UID: "new", Subject: "123", MigrationID: "move-1"}}
	for name, tc := range map[string]struct {
		moved   []connectionbootstrap.MovedOwner
		issue   connectionbootstrap.Issue
		allowed string
		problem string
	}{
		"clean":                 {moved, connectionbootstrap.Issue{}, "", ""},
		"old login expected":    {moved, connectionbootstrap.Issue{UID: "123", Reason: oldLogin, Blocking: true}, oldLogin, ""},
		"old login unexpected":  {moved, connectionbootstrap.Issue{UID: "123", Reason: oldLogin, Blocking: true}, "", "123: " + oldLogin},
		"another old login":     {moved, connectionbootstrap.Issue{UID: "9", Reason: oldLogin, Blocking: true}, oldLogin, "9: " + oldLogin},
		"something else left":   {moved, connectionbootstrap.Issue{UID: "123", Reason: "rows", Blocking: true}, oldLogin, "123: rows"},
		"harmless stranger":     {moved, connectionbootstrap.Issue{UID: "stranger", Reason: "unadmitted"}, oldLogin, ""},
		"not listed":            {moved[:1], connectionbootstrap.Issue{}, oldLogin, "doesn't list this account"},
		"moved by another run":  {[]connectionbootstrap.MovedOwner{{UID: "new", Subject: "123", MigrationID: "move-2"}}, connectionbootstrap.Issue{}, oldLogin, "doesn't list this account"},
		"moved from another ID": {[]connectionbootstrap.MovedOwner{{UID: "new", Subject: "9", MigrationID: "move-1"}}, connectionbootstrap.Issue{}, oldLogin, "doesn't list this account"},
	} {
		t.Run(name, func(t *testing.T) {
			err := (&Mover{}).reviewInventory(&connectionbootstrap.Inventory{Moved: tc.moved, Issues: []connectionbootstrap.Issue{tc.issue}}, record, tc.allowed)
			if (tc.problem == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.problem) {
				t.Fatalf("error = %v, want %q", err, tc.problem)
			}
		})
	}
}

// Only a late disconnect, or the dev exception, explains a missing document.
func TestReviewInventoryNeedsTheProfile(t *testing.T) {
	record := &Record{OldUID: "123", NewUID: "new", MigrationID: "move-1"}
	for name, tc := range map[string]struct {
		missing   []string
		exception bool
		ok        bool
	}{
		"both there":              {nil, false, true},
		"disconnected":            {[]string{"strava_tokens"}, false, true},
		"no profile":              {[]string{"profile"}, false, false},
		"neither":                 {[]string{"profile", "strava_tokens"}, false, false},
		"neither in dev":          {[]string{"profile", "strava_tokens"}, true, true},
		"only tokens in dev":      {[]string{"profile"}, true, false},
		"disconnected in dev too": {[]string{"strava_tokens"}, true, true},
	} {
		inventory := connectionbootstrap.Inventory{
			Moved:                  []connectionbootstrap.MovedOwner{{UID: "new", Subject: "123", MigrationID: "move-1"}},
			MissingLegacyDocuments: map[string][]string{"new": tc.missing, "someone-else": {"profile"}},
		}
		err := (&Mover{Checker: Checker{AllowMissingGrant: tc.exception}}).reviewInventory(&inventory, record, "")
		if (err == nil) != tc.ok || err != nil && !strings.Contains(err.Error(), "no Strava profile") {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}
