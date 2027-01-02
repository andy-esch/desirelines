//go:build integration

package firestore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/signinlink"
)

const (
	memberEmail = "member@example.com"
	countsPath  = signInEmailsCollection + "/" + signInEmailsDocument
)

func newSignInLinks(t *testing.T) (*SignInLinkStore, *InvitationStore) {
	t.Helper()
	invitations := newInvitations(t)
	put(t, invitations, map[string]any{
		"allowlist/member": map[string]any{"source": "test"},
		"users/member":     map[string]any{"state": "active", "sign_in_email": memberEmail},
	})
	return NewSignInLinkStore(invitations.client), invitations
}

func (s *SignInLinkStore) admittedNow(t *testing.T, email string) (admitted bool, err error) {
	t.Helper()
	err = s.client.RunTransaction(t.Context(), func(_ context.Context, tx *firestore.Transaction) error {
		admitted, err = s.admitted(tx, email)
		return err
	})
	return admitted, err
}

func setCounts(t *testing.T, store *InvitationStore, counts *signInEmails) {
	t.Helper()
	put(t, store, map[string]any{countsPath: counts})
}

func today() string { return time.Now().UTC().Format(time.DateOnly) }

func TestReserveNeedsAccessOrAnOpenInvitation(t *testing.T) {
	links, invitations := newSignInLinks(t)
	reserve := func(name, email string, want error) {
		t.Helper()
		if err := links.Reserve(t.Context(), email); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", name, err, want)
		}
	}
	reserve("stranger", "stranger@example.com", signinlink.ErrNoAccess)
	if invitations.data(t, countsPath) != nil {
		t.Error("a stranger used up the day's limit")
	}
	reserve("member", memberEmail, nil)

	issueInvite(t, invitations)
	setGate(t, invitations, false)
	reserve("invitations off", inviteEmail, signinlink.ErrNoAccess)
	setGate(t, invitations, true)
	reserve("invited", inviteEmail, nil)
	invitePath := invitation.InvitationsCollection + "/" + invitation.DocumentID(inviteEmail)
	open := invitations.data(t, invitePath)
	for name, change := range map[string]map[string]any{
		"expired": {"issued_at": time.Now().Add(-time.Hour), "expires_at": time.Now().Add(-time.Minute)},
		"claimed": {"status": invitation.Claimed, "claimed_uid": "someone", "claimed_at": time.Now()},
	} {
		closed := maps.Clone(open)
		maps.Copy(closed, change)
		put(t, invitations, map[string]any{invitePath: closed})
		reserve(name, inviteEmail, signinlink.ErrNoAccess)
	}
	put(t, invitations, map[string]any{invitePath: open})
	// Accounts on their way out may keep the address.
	put(t, invitations, map[string]any{
		"users/a": map[string]any{"state": "deleting", "sign_in_email": memberEmail},
		"users/b": map[string]any{"state": "deleting", "sign_in_email": memberEmail},
	})
	if active, err := links.admittedNow(t, memberEmail); err != nil || !active {
		t.Errorf("an active account behind deleting ones: %v, %v", active, err)
	}

	for name, change := range map[string]map[string]any{
		"deleting":        {"users/member": map[string]any{"state": "deleting", "sign_in_email": memberEmail}},
		"another address": {"users/member": map[string]any{"state": "active", "sign_in_email": "other@example.com"}},
		"Strava sign-in":  {"users/member": map[string]any{"state": "active", "bridge_retired_at": nil}},
	} {
		put(t, invitations, change)
		reserve(name, memberEmail, signinlink.ErrNoAccess)
	}

	put(t, invitations, map[string]any{"users/member": map[string]any{"state": "active", "sign_in_email": memberEmail}})
	if err := writeFixture(t.Context(), invitations.client, nil, []string{"allowlist/member"}); err != nil {
		t.Fatal(err)
	}
	reserve("access removed", memberEmail, signinlink.ErrNoAccess)

	if _, _, err := invitations.Revoke(t.Context(), inviteEmail); err != nil {
		t.Fatal(err)
	}
	reserve("invitation revoked", inviteEmail, signinlink.ErrNoAccess)
}

func TestReserveLimits(t *testing.T) {
	links, invitations := newSignInLinks(t)
	key := invitation.DocumentID(memberEmail)
	earlier := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name   string
		counts signInEmails
		want   error
	}{
		{"just sent", signInEmails{Day: today(), Total: 1, Addresses: map[string]addressEmails{key: {1, time.Now()}}}, signinlink.ErrRecentlySent},
		{"address limit", signInEmails{Day: today(), Total: 10, Addresses: map[string]addressEmails{key: {signinlink.MaxPerAddress, earlier}}}, signinlink.ErrAddressLimit},
		{"daily limit", signInEmails{Day: today(), Total: signinlink.MaxPerDay}, signinlink.ErrDailyLimit},
		{"last one", signInEmails{Day: today(), Total: signinlink.MaxPerDay - 1, Addresses: map[string]addressEmails{key: {signinlink.MaxPerAddress - 1, earlier}}}, nil},
		{"a new day", signInEmails{Day: "2026-01-01", Total: signinlink.MaxPerDay, Addresses: map[string]addressEmails{key: {signinlink.MaxPerAddress, earlier}}}, nil},
	} {
		setCounts(t, invitations, &tc.counts)
		if err := links.Reserve(t.Context(), memberEmail); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	data := invitations.data(t, countsPath)
	if data["day"] != today() || data["total"] != int64(1) {
		t.Errorf("counts after a new day = %v", data)
	}
	// The TTL policy reads this field.
	if expires, ok := data["expires_at"].(time.Time); !ok || time.Until(expires) <= 0 || time.Until(expires) > 24*time.Hour {
		t.Errorf("expires_at = %v, want the end of today", data["expires_at"])
	}
}

func TestANewDay(t *testing.T) {
	links, invitations := newSignInLinks(t)
	key := invitation.DocumentID(memberEmail)
	yesterday := signInEmails{Day: "2026-01-01", Total: 3, Addresses: map[string]addressEmails{
		key: {3, time.Now()}, "someone-else": {1, time.Now().Add(-time.Hour)},
	}}
	setCounts(t, invitations, &yesterday)
	if err := links.Reserve(t.Context(), memberEmail); !errors.Is(err, signinlink.ErrRecentlySent) {
		t.Errorf("midnight ended the cooldown: %v", err)
	}
	// An email counted yesterday can fail today.
	if err := links.Release(t.Context(), memberEmail); err != nil {
		t.Fatal(err)
	}
	if data := invitations.data(t, countsPath); data["day"] != "2026-01-01" {
		t.Errorf("a late release changed the counts to %v", data)
	}
	broken := map[string]any{"day": "2026-01-01", "total": "three"}
	put(t, invitations, map[string]any{countsPath: broken})
	if err := links.Reserve(t.Context(), memberEmail); err != nil {
		t.Errorf("yesterday's broken counts still block emails: %v", err)
	}
	broken["day"] = today()
	put(t, invitations, map[string]any{countsPath: broken})
	if err := links.Reserve(t.Context(), memberEmail); err == nil {
		t.Error("today's unreadable counts were ignored, which would lift the limits")
	}
}

func TestReserveHoldsTheLimitUnderConcurrency(t *testing.T) {
	links, invitations := newSignInLinks(t)
	results := make([]error, 8)
	var group sync.WaitGroup
	for i := range results {
		// Separate stores stand in for separate gateway instances.
		group.Go(func() { results[i] = NewSignInLinkStore(links.client).Reserve(t.Context(), memberEmail) })
	}
	group.Wait()
	sent := 0
	for _, err := range results {
		if err == nil {
			sent++
		} else if !errors.Is(err, signinlink.ErrRecentlySent) {
			t.Errorf("unexpected: %v", err)
		}
	}
	if data := invitations.data(t, countsPath); sent != 1 || data["total"] != int64(1) {
		t.Errorf("%d emails allowed at once, counts = %v", sent, data)
	}
}

func TestReleaseAllowsARetry(t *testing.T) {
	links, invitations := newSignInLinks(t)
	for range signinlink.MaxPerAddress + 1 {
		if err := links.Reserve(t.Context(), memberEmail); err != nil {
			t.Fatal(err)
		}
		if err := links.Release(t.Context(), memberEmail); err != nil {
			t.Fatal(err)
		}
	}
	if data := invitations.data(t, countsPath); data["total"] != int64(0) || len(data["addresses"].(map[string]any)) != 0 { //nolint:errcheck // A wrong type fails the test.
		t.Errorf("counts = %v", data)
	}
	// Releasing something that was never counted must not go below zero.
	if err := links.Release(t.Context(), "other@example.com"); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(invitations.data(t, countsPath)["total"]); got != "0" {
		t.Errorf("total = %s", got)
	}
}
