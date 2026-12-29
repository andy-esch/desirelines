//go:build integration

package firestore

import (
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/accountdeletion"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/shared/firestoretest"
)

func TestMarkDeleting(t *testing.T) {
	session := auth.Session{UID: "app-user", Provider: "password", Email: "a@example.com", EmailVerified: true}
	otherEmail, unverified, custom := session, session, session
	otherEmail.Email = "b@example.com"
	unverified.EmailVerified = false
	custom.Provider = "custom"
	account := func(state any) map[string]any {
		return map[string]any{"state": state, "sign_in_email": session.Email}
	}
	present := map[string]any{"present": true}

	for name, tc := range map[string]struct {
		session auth.Session
		docs    map[string]any
		want    error
	}{
		"active":            {session, nil, nil},
		"already marked":    {session, map[string]any{"users/app-user": account("deleting")}, nil},
		"another email":     {otherEmail, nil, accountdeletion.ErrConflict},
		"unverified email":  {unverified, nil, accountdeletion.ErrConflict},
		"Strava sign-in":    {custom, nil, accountdeletion.ErrConflict},
		"unknown state":     {session, map[string]any{"users/app-user": account("frozen")}, accountdeletion.ErrConflict},
		"connection":        {session, map[string]any{"users/app-user/connections/strava": present}, accountdeletion.ErrConnected},
		"other connection":  {session, map[string]any{"users/app-user/connections/other": present}, accountdeletion.ErrConnected},
		"provider lookup":   {session, map[string]any{"provider_accounts/strava:1": map[string]any{"uid": "app-user"}}, accountdeletion.ErrConnected},
		"cleanup receipt":   {session, map[string]any{"deauthorization_cleanup_pending/app-user": present}, accountdeletion.ErrConnected},
		"stored tokens":     {session, map[string]any{"users/app-user/private/strava_tokens": present}, accountdeletion.ErrConnected},
		"stored profile":    {session, map[string]any{"users/app-user/private/profile": present}, accountdeletion.ErrConnected},
		"someone else's":    {session, map[string]any{"provider_accounts/strava:2": map[string]any{"uid": "other"}}, nil},
		"login, no account": {auth.Session{UID: "nobody", Provider: "password", Email: "a@example.com", EmailVerified: true}, nil, accountdeletion.ErrNotFound},
		"unsafe UID":        {auth.Session{UID: "a/b", Provider: "password", Email: "a@example.com", EmailVerified: true}, nil, accountdeletion.ErrConflict},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("FIRESTORE_DATABASE", fmt.Sprintf("deletion-%d", time.Now().UnixNano()))
			client := firestoretest.NewClient(t)
			docs := map[string]any{"allowlist/app-user": present, "allowlist/other": present, "users/app-user": account("active")}
			maps.Copy(docs, tc.docs)
			if err := writeFixture(t.Context(), client, docs, nil); err != nil {
				t.Fatal(err)
			}
			before, err := client.Doc("users/app-user").Get(t.Context())
			if err != nil {
				t.Fatal(err)
			}

			if got := NewAccountDeletionStore(client).MarkDeleting(t.Context(), tc.session); !errors.Is(got, tc.want) {
				t.Fatalf("MarkDeleting = %v, want %v", got, tc.want)
			}

			after, err := client.Doc("users/app-user").Get(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			marked := name == "active" || name == "someone else's"
			if after.UpdateTime.Equal(before.UpdateTime) == marked {
				t.Errorf("account written = %v, want %v", !marked, marked)
			}
			if tc.want == nil && (after.Data()["state"] != "deleting" || after.Data()["sign_in_email"] != session.Email) {
				t.Errorf("account = %v", after.Data())
			}
			admitted, err := client.GetAll(t.Context(), []*firestore.DocumentRef{client.Doc("allowlist/app-user"), client.Doc("allowlist/other")})
			if err != nil {
				t.Fatal(err)
			}
			if admitted[0].Exists() == marked || !admitted[1].Exists() {
				t.Errorf("admitted = %v, other = %v", admitted[0].Exists(), admitted[1].Exists())
			}
		})
	}
}
