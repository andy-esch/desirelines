package invitation

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
)

var issued = time.Date(2026, 12, 1, 12, 0, 0, 123456000, time.UTC)

func pending() Record {
	return Record{Email: "new@example.com", Status: Pending, IssuedAt: issued, ExpiresAt: issued.Add(24 * time.Hour)}
}

func TestNormalizeEmail(t *testing.T) {
	const want = "new.person+tag@example.com"
	for _, raw := range []string{" New.Person+tag@Example.COM\n", want} {
		if got, err := NormalizeEmail(raw); err != nil || got != want {
			t.Errorf("NormalizeEmail(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		"", "nobody", "Name <a@example.com>", "a@example.com, b@example.com", "a@example.com\nb",
		strings.Repeat("a", 250) + "@example.com",
	} {
		if got, err := NormalizeEmail(raw); err == nil {
			t.Errorf("NormalizeEmail(%q) = %q, want an error", raw, got)
		}
	}
}

func TestDocumentIDHidesTheAddress(t *testing.T) {
	id := DocumentID("new@example.com")
	if len(id) != 64 || strings.Contains(id, "@") || id == DocumentID("other@example.com") {
		t.Errorf("DocumentID = %q", id)
	}
}

func TestRecordValidate(t *testing.T) {
	valid := pending()
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Record){
		"unnormalized email": func(r *Record) { r.Email = "New@example.com" },
		"unknown status":     func(r *Record) { r.Status = "open" },
		"no issue time":      func(r *Record) { r.IssuedAt = time.Time{} },
		"expiry first":       func(r *Record) { r.ExpiresAt = r.IssuedAt },
		"claimed by nobody":  func(r *Record) { r.Status = Claimed },
		"claimant on open":   func(r *Record) { r.ClaimedUID = "someone" },
	} {
		record := pending()
		change(&record)
		if record.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestClaimable(t *testing.T) {
	type input struct {
		record   Record
		claimant Claimant
		enabled  bool
		now      time.Time
	}
	for name, tc := range map[string]struct {
		change func(*input)
		want   error
	}{
		"open invitation":  {func(*input) {}, nil},
		"gate off":         {func(i *input) { i.enabled = false }, ErrNotInvited},
		"revoked":          {func(i *input) { i.record.Status = Revoked }, ErrRevoked},
		"expires now":      {func(i *input) { i.now = i.record.ExpiresAt }, ErrExpired},
		"just before then": {func(i *input) { i.now = i.record.ExpiresAt.Add(-time.Nanosecond) }, nil},
		"claimed by another login": {func(i *input) {
			i.record.Status, i.record.ClaimedUID = Claimed, "other"
		}, ErrConflict},
		"old claim cannot restore access": {func(i *input) {
			i.record.Status, i.record.ClaimedUID = Claimed, "me"
		}, ErrNotInvited},
		"login older than the invitation": {func(i *input) {
			i.claimant.LoginCreatedAt = issued.Add(-time.Millisecond)
		}, ErrConflict},
		"login created in the same millisecond": {func(i *input) {
			i.claimant.LoginCreatedAt = issued.Truncate(time.Millisecond)
		}, nil},
		"unknown login age": {func(i *input) { i.claimant.LoginCreatedAt = time.Time{} }, ErrConflict},
		"another provider":  {func(i *input) { i.claimant.EmailOnly = false }, ErrConflict},
	} {
		t.Run(name, func(t *testing.T) {
			in := input{record: pending(), enabled: true, now: issued.Add(time.Hour), claimant: Claimant{
				Session: auth.Session{UID: "me"}, LoginCreatedAt: issued.Add(time.Minute), EmailOnly: true,
			}}
			tc.change(&in)
			if err := in.record.Claimable(&in.claimant, in.enabled, in.now); !errors.Is(err, tc.want) {
				t.Errorf("Claimable = %v, want %v", err, tc.want)
			}
		})
	}
}
