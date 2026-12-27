//go:build integration

package firestore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"github.com/andy-esch/desirelines/packages/shared/firestoretest"
)

const (
	inviteEmail = "new@example.com"
	inviteTTL   = 24 * time.Hour
	gatePath    = "identity_migration/independent_accounts"
)

func newInvitations(t *testing.T) *InvitationStore {
	t.Helper()
	t.Setenv("FIRESTORE_DATABASE", fmt.Sprintf("invitations-%d", time.Now().UnixNano()))
	store := NewInvitationStore(firestoretest.NewClient(t))
	setGate(t, store, true)
	return store
}

func put(t *testing.T, store *InvitationStore, docs map[string]any) {
	t.Helper()
	if err := writeFixture(t.Context(), store.client, docs, nil); err != nil {
		t.Fatal(err)
	}
}

func setGate(t *testing.T, store *InvitationStore, on bool) {
	t.Helper()
	put(t, store, map[string]any{gatePath: map[string]any{"invitations": on, "enrollment": false, "connections": false}})
}

func noLogin(context.Context, string) error { return nil }

func issueInvite(t *testing.T, store *InvitationStore) *invitation.Record {
	t.Helper()
	record, created, err := store.Issue(t.Context(), inviteEmail, "owner", inviteTTL, noLogin)
	if err != nil || !created {
		t.Fatalf("issue = %v, %v", created, err)
	}
	return record
}

func claimantFor(uid string) *invitation.Claimant {
	// Mixed case shows that lookup is normalized and the exact address is stored.
	session := auth.Session{UID: uid, Provider: "password", Email: "New@Example.com", EmailVerified: true}
	return &invitation.Claimant{Session: session, LoginCreatedAt: time.Now().Add(time.Second), EmailOnly: true}
}

func (s *InvitationStore) data(t *testing.T, path string) map[string]any {
	t.Helper()
	docs, err := s.client.GetAll(t.Context(), []*firestore.DocumentRef{s.client.Doc(path)})
	if err != nil {
		t.Fatal(err)
	}
	return docs[0].Data()
}

func (s *InvitationStore) assertNoAccess(t *testing.T, uid string) {
	t.Helper()
	if s.data(t, "allowlist/"+uid) != nil {
		t.Errorf("%s was admitted", uid)
	}
}

func invitePath() string { return "invitations/" + invitation.DocumentID(inviteEmail) }

func TestInvitationClaimGrantsAccess(t *testing.T) {
	store := newInvitations(t)
	record := issueInvite(t, store)
	if got := record.ExpiresAt.Sub(record.IssuedAt); got != inviteTTL {
		t.Errorf("lifetime = %v", got)
	}
	claimant := claimantFor("new-uid")
	access := NewAuthStore(store.client)
	if allowed, err := access.IsAllowed(t.Context(), claimant.Session); err != nil || allowed {
		t.Fatalf("access before claim = %v, %v", allowed, err)
	}

	var group sync.WaitGroup
	results := make([]error, 6)
	for i := range results {
		group.Go(func() { results[i] = store.Admit(t.Context(), claimant) })
	}
	group.Wait()
	if err := errors.Join(results...); err != nil {
		t.Fatalf("concurrent claims: %v", err)
	}

	if allowed, err := access.IsAllowed(t.Context(), claimant.Session); err != nil || !allowed {
		t.Errorf("access after claim = %v, %v", allowed, err)
	}
	custom := auth.Session{UID: "new-uid", Provider: "custom"}
	if allowed, err := access.IsAllowed(t.Context(), custom); err != nil || allowed {
		t.Errorf("Strava sign-in on an invited account = %v, %v", allowed, err)
	}
	invite := store.data(t, invitePath())
	if invite["status"] != "claimed" || invite["claimed_uid"] != "new-uid" || invite["claimed_at"] == nil {
		t.Errorf("invitation = %v", invite)
	}
	if got := store.data(t, "users/new-uid")["sign_in_email"]; got != "New@Example.com" {
		t.Errorf("sign_in_email = %v", got)
	}

	// An admitted account keeps signing in after new invitations are turned off.
	setGate(t, store, false)
	if err := store.Admit(t.Context(), claimant); err != nil {
		t.Errorf("admitted sign-in with the gate off: %v", err)
	}
	if err := store.Admit(t.Context(), claimantFor("second-uid")); !errors.Is(err, invitation.ErrConflict) {
		t.Errorf("second login = %v", err)
	}
	store.assertNoAccess(t, "second-uid")
}

func TestOneOfTwoLoginsWinsAnInvitation(t *testing.T) {
	store := newInvitations(t)
	issueInvite(t, store)
	var group sync.WaitGroup
	uids := []string{"first", "second"}
	results := make([]error, len(uids))
	for i, uid := range uids {
		group.Go(func() { results[i] = store.Admit(t.Context(), claimantFor(uid)) })
	}
	group.Wait()
	winner := store.data(t, invitePath())["claimed_uid"]
	for i, uid := range uids {
		if uid == winner {
			if results[i] != nil {
				t.Errorf("winner = %v", results[i])
			}
			continue
		}
		if !errors.Is(results[i], invitation.ErrConflict) {
			t.Errorf("loser = %v", results[i])
		}
		store.assertNoAccess(t, uid)
	}
}

func TestRemovedAccessIsNeverRestored(t *testing.T) {
	for name, deletes := range map[string][]string{
		"admission removed":             {"allowlist/uid"},
		"admission and account removed": {"allowlist/uid", "users/uid"},
	} {
		t.Run(name, func(t *testing.T) {
			store := newInvitations(t)
			issueInvite(t, store)
			if err := store.Admit(t.Context(), claimantFor("uid")); err != nil {
				t.Fatal(err)
			}
			if err := writeFixture(t.Context(), store.client, nil, deletes); err != nil {
				t.Fatal(err)
			}
			if err := store.Admit(t.Context(), claimantFor("uid")); !errors.Is(err, invitation.ErrNotInvited) {
				t.Errorf("retry = %v", err)
			}
			store.assertNoAccess(t, "uid")
		})
	}
}

func TestAdmissionDenials(t *testing.T) {
	past := time.Now().Add(-48 * time.Hour)
	expired := invitation.Record{Email: inviteEmail, Status: invitation.Pending, IssuedAt: past, ExpiresAt: past.Add(time.Hour)}
	mismatched := expired
	mismatched.Email = "other@example.com"
	for name, tc := range map[string]struct {
		docs   map[string]any
		change func(*invitation.Claimant)
		want   error // nil means the check itself must fail
	}{
		"gate off":             {docs: map[string]any{gatePath: map[string]any{"invitations": false, "enrollment": true, "connections": true}}, want: invitation.ErrNotInvited},
		"gate missing fields":  {docs: map[string]any{gatePath: map[string]any{"invitations": true}}, want: invitation.ErrNotInvited},
		"gate wrong type":      {docs: map[string]any{gatePath: map[string]any{"invitations": "true", "enrollment": false, "connections": false}}, want: invitation.ErrNotInvited},
		"expired":              {docs: map[string]any{invitePath(): expired}, want: invitation.ErrExpired},
		"corrupt record":       {docs: map[string]any{invitePath(): map[string]any{"status": "pending"}}},
		"record for another":   {docs: map[string]any{invitePath(): mismatched}},
		"account without pass": {docs: map[string]any{"users/uid": map[string]any{"state": "active"}}, want: invitation.ErrNotInvited},
		"leftover connection":  {docs: map[string]any{"users/uid/connections/strava": map[string]any{"uid": "uid"}}, want: invitation.ErrNotInvited},
		"account deleting": {docs: map[string]any{
			"allowlist/uid": map[string]any{}, "users/uid": map[string]any{"state": "deleting", "sign_in_email": "New@Example.com"},
		}, want: invitation.ErrNotInvited},
		"legacy account": {docs: map[string]any{
			"allowlist/uid": map[string]any{}, "users/uid": map[string]any{"state": "active", "bridge_retired_at": nil},
		}, want: invitation.ErrConflict},
		"different account email": {docs: map[string]any{
			"allowlist/uid": map[string]any{}, "users/uid": map[string]any{"state": "active", "sign_in_email": "old@example.com"},
		}, want: invitation.ErrConflict},
		"old login":         {change: func(c *invitation.Claimant) { c.LoginCreatedAt = past }, want: invitation.ErrConflict},
		"extra provider":    {change: func(c *invitation.Claimant) { c.EmailOnly = false }, want: invitation.ErrConflict},
		"uninvited address": {change: func(c *invitation.Claimant) { c.Session.Email = "stranger@example.com" }, want: invitation.ErrNotInvited},
		"unusable UID":      {change: func(c *invitation.Claimant) { c.Session.UID = "a/b" }, want: invitation.ErrNotInvited},
	} {
		t.Run(name, func(t *testing.T) {
			store := newInvitations(t)
			issueInvite(t, store)
			if tc.docs != nil {
				put(t, store, tc.docs)
			}
			before := store.data(t, invitePath())
			claimant := claimantFor("uid")
			if tc.change != nil {
				tc.change(claimant)
			}
			err := store.Admit(t.Context(), claimant)
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("Admit = %v, want %v", err, tc.want)
			}
			if tc.want == nil && (err == nil || errors.Is(err, invitation.ErrNotInvited)) {
				t.Errorf("Admit = %v, want a failed check", err)
			}
			if after := store.data(t, invitePath()); after["status"] != before["status"] || after["claimed_uid"] != before["claimed_uid"] {
				t.Errorf("invitation changed from %v to %v", before, after)
			}
		})
	}
}

func TestIssueAndRevoke(t *testing.T) {
	store := newInvitations(t)
	ctx := t.Context()
	first := issueInvite(t, store)

	failCheck := func(context.Context, string) error { return errors.New("login exists") }
	again, created, err := store.Issue(ctx, inviteEmail, "owner", inviteTTL, failCheck)
	if err != nil || created || !again.ExpiresAt.Equal(first.ExpiresAt) {
		t.Errorf("repeat issue = %+v, %v, %v", again, created, err)
	}

	setGate(t, store, false) // Revoking must work with the gate off.
	if _, changed, revokeErr := store.Revoke(ctx, inviteEmail); revokeErr != nil || !changed {
		t.Errorf("revoke = %v, %v", changed, revokeErr)
	}
	if _, changed, revokeErr := store.Revoke(ctx, inviteEmail); revokeErr != nil || changed {
		t.Errorf("repeat revoke = %v, %v", changed, revokeErr)
	}
	if _, _, revokeErr := store.Revoke(ctx, "missing@example.com"); !errors.Is(revokeErr, invitation.ErrNotFound) {
		t.Errorf("revoke missing = %v", revokeErr)
	}
	if _, _, issueErr := store.Issue(ctx, inviteEmail, "owner", inviteTTL, noLogin); !errors.Is(issueErr, invitation.ErrDisabled) {
		t.Errorf("issue with the gate off = %v", issueErr)
	}

	setGate(t, store, true)
	if admitErr := store.Admit(ctx, claimantFor("uid")); !errors.Is(admitErr, invitation.ErrRevoked) {
		t.Errorf("admit after revoke = %v", admitErr)
	}
	if _, _, issueErr := store.Issue(ctx, inviteEmail, "owner", inviteTTL, failCheck); issueErr == nil {
		t.Error("reissued despite an existing login")
	}
	if got := store.data(t, invitePath())["status"]; got != "revoked" {
		t.Errorf("status after refused reissue = %v", got)
	}
	if renewed := issueInvite(t, store); renewed.RevokedAt != nil || renewed.Status != invitation.Pending {
		t.Errorf("reissue = %+v", renewed)
	}
	if admitErr := store.Admit(ctx, claimantFor("uid")); admitErr != nil {
		t.Fatal(admitErr)
	}
	record, _, issueErr := store.Issue(ctx, inviteEmail, "owner", inviteTTL, noLogin)
	if !errors.Is(issueErr, invitation.ErrAlreadyClaimed) || record.ClaimedUID != "uid" {
		t.Errorf("issue after claim = %+v, %v", record, issueErr)
	}
	if _, _, revokeErr := store.Revoke(ctx, inviteEmail); !errors.Is(revokeErr, invitation.ErrAlreadyClaimed) {
		t.Errorf("revoke after claim = %v", revokeErr)
	}
	if records, listErr := store.List(ctx); listErr != nil || len(records) != 1 || records[0].Status != invitation.Claimed {
		t.Errorf("list = %+v, %v", records, listErr)
	}
}
