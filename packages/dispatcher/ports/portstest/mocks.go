// Package portstest provides mock implementations of port interfaces for testing.
//
// All mocks are thread-safe by default. Mutable state (call recordings, tracked
// IDs) is protected by sync.Mutex. Configuration fields (error returns, canned
// responses) are set during test setup before concurrent access and don't need
// locking. Assertions should always happen on the main test goroutine after
// synchronization (e.g., wg.Wait()), never inside spawned goroutines.
package portstest

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/andy-esch/desirelines/packages/dispatcher/ports"
	"github.com/andy-esch/desirelines/packages/dispatcher/types/generated"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
)

// MockPublisher is a mock implementation of the Publisher interface for testing.
// Safe for concurrent use.
type MockPublisher struct {
	mu sync.Mutex
	// PublishErr is the error to return from Publish. Set during test setup.
	PublishErr error
	// FailFirstN makes the first N Publish calls fail with a transient error
	// before succeeding, for modeling a publish that recovers on retry. Failed
	// calls are not recorded in Published. Independent of PublishErr (which fails
	// every call); if both are set, PublishErr wins once FailFirstN is exhausted.
	FailFirstN int
	calls      int
	// Published tracks all successfully published events.
	Published []*generated.EnrichedEvent
	// ActivityOwners records the binding used on each successful activity publish.
	ActivityOwners []ports.CredentialOwner
	// DeauthOwners records the bound owner of each successful deauth handoff.
	DeauthOwners []ports.CredentialOwner
}

// Publish implements the mock publisher.
func (m *MockPublisher) Publish(_ context.Context, enriched *generated.EnrichedEvent, owner ports.CredentialOwner, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.publishLocked(enriched); err != nil {
		return err
	}
	m.ActivityOwners = append(m.ActivityOwners, owner)
	return nil
}

// PublishDeauth records ownership separately from the unchanged provider body.
func (m *MockPublisher) PublishDeauth(_ context.Context, enriched *generated.EnrichedEvent, owner ports.CredentialOwner, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.publishLocked(enriched); err != nil {
		return err
	}
	m.DeauthOwners = append(m.DeauthOwners, owner)
	return nil
}

func (m *MockPublisher) publishLocked(enriched *generated.EnrichedEvent) error {
	m.calls++
	if m.calls <= m.FailFirstN {
		return fmt.Errorf("mock publish failure %d/%d", m.calls, m.FailFirstN)
	}
	if m.PublishErr != nil {
		return m.PublishErr
	}
	m.Published = append(m.Published, enriched)
	return nil
}

// Close implements the Publisher interface for MockPublisher.
func (m *MockPublisher) Close(_ context.Context) error {
	return nil
}

// PublishedCount returns the number of published events.
func (m *MockPublisher) PublishedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.Published)
}

// PublishedRawActivities returns the raw_activity JSON from each published event,
// parsed as a map for easy assertion. Returns nil entries for events without raw_activity.
func (m *MockPublisher) PublishedRawActivities() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]map[string]any, 0, len(m.Published))
	for _, e := range m.Published {
		if e.RawActivity == nil {
			result = append(result, nil)
			continue
		}
		var parsed map[string]any
		if err := json.Unmarshal(e.RawActivity, &parsed); err != nil {
			result = append(result, map[string]any{"_parse_error": err.Error()})
			continue
		}
		result = append(result, parsed)
	}
	return result
}

// MockActivityRowPublisher is a mock implementation of the ActivityRowPublisher interface for
// testing. Safe for concurrent use.
type MockActivityRowPublisher struct {
	mu sync.Mutex
	// PublishErr is the error to return from PublishActivityRow. Set during test setup.
	PublishErr error
	// Published tracks the body of every successfully published message.
	Published [][]byte
	Owners    []ports.CredentialOwner
}

// PublishActivityRow records the row and captured connection.
func (m *MockActivityRowPublisher) PublishActivityRow(_ context.Context, data []byte, owner ports.CredentialOwner, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.PublishErr == nil {
		m.Published = append(m.Published, data)
		m.Owners = append(m.Owners, owner)
	}
	return m.PublishErr
}

// Close implements the ActivityRowPublisher interface for MockActivityRowPublisher.
func (m *MockActivityRowPublisher) Close(_ context.Context) error {
	return nil
}

// PublishedCount returns the number of published messages.
func (m *MockActivityRowPublisher) PublishedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.Published)
}

// PublishedBodies returns every published message body parsed as a map, for
// easy assertion. A body that fails to parse yields a single "_parse_error" key.
func (m *MockActivityRowPublisher) PublishedBodies() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]map[string]any, 0, len(m.Published))
	for _, body := range m.Published {
		var parsed map[string]any
		if err := json.Unmarshal(body, &parsed); err != nil {
			result = append(result, map[string]any{"_parse_error": err.Error()})
			continue
		}
		result = append(result, parsed)
	}
	return result
}

// MockSecretProvider is a mock implementation of SecretProvider for testing.
// Already safe for concurrent use (returns fixed values, no mutation).
type MockSecretProvider struct {
	VerifyToken    string
	SubscriptionID int32
	Err            error
}

// GetSecrets implements the SecretProvider interface.
func (m *MockSecretProvider) GetSecrets() (string, int32, error) {
	return m.VerifyToken, m.SubscriptionID, m.Err
}

// MockStravaClient is a mock implementation of StravaClient for testing.
// Safe for concurrent use.
type MockStravaClient struct {
	mu sync.Mutex
	// FetchResult is the raw JSON bytes to return. Set during test setup.
	FetchResult []byte
	// FetchErr is the error to return. Set during test setup.
	FetchErr error
	// FetchDelay simulates a slow Strava. The fetch waits this long before
	// returning, but yields early if the caller's context expires first — so a
	// delay longer than the caller's deadline exercises the timeout path.
	FetchDelay time.Duration
	// FetchedIDs tracks which activity IDs were fetched.
	FetchedIDs []int64
	// FetchedOwners tracks captured UID/subject pairs.
	FetchedOwners []ports.CredentialOwner
	// FetchDeadlines records the deadline on each call's context, so a test can
	// assert the caller bounded the fetch rather than handing over its own
	// budget. Zero time means the context carried no deadline.
	FetchDeadlines []time.Time
	// VerifyStatus is returned by VerifyGrant when VerifyErr is nil.
	VerifyStatus ports.GrantStatus
	// VerifyErr is returned by VerifyGrant (overrides VerifyStatus).
	// Set to ports.ErrTokenNotFound to model an athlete with no stored tokens.
	VerifyErr error
	// VerifyDelay simulates a slow verification and respects context expiry.
	VerifyDelay time.Duration
	// VerifiedOwners records the UID/subject pairs VerifyGrant was called with.
	VerifiedOwners []ports.CredentialOwner
	// VerifyDeadlines records the deadline on each verification context.
	VerifyDeadlines []time.Time
	// VerifyFunc, when set, computes the result dynamically (overriding
	// VerifyStatus/VerifyErr). Use it to model a grant whose status tracks live
	// state — e.g. reading a token store so a deleted token reports as
	// GrantUnknown/ErrTokenNotFound, the way the real client does.
	VerifyFunc func(context.Context, ports.CredentialOwner) (ports.GrantStatus, error)
}

// VerifyGrant implements the StravaClient interface.
func (m *MockStravaClient) VerifyGrant(ctx context.Context, owner ports.CredentialOwner) (ports.GrantStatus, error) {
	m.mu.Lock()
	m.VerifiedOwners = append(m.VerifiedOwners, owner)
	deadline, _ := ctx.Deadline()
	m.VerifyDeadlines = append(m.VerifyDeadlines, deadline)
	delay, status, err, verifyFunc := m.VerifyDelay, m.VerifyStatus, m.VerifyErr, m.VerifyFunc
	m.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ports.GrantUnknown, fmt.Errorf("mock grant verification: %w", ctx.Err())
		}
	}
	if verifyFunc != nil {
		return verifyFunc(ctx, owner)
	}
	return status, err
}

// VerifyCalledCount returns the number of VerifyGrant calls made.
func (m *MockStravaClient) VerifyCalledCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.VerifiedOwners)
}

// LastVerifyDeadline returns the deadline seen by the most recent verification.
func (m *MockStravaClient) LastVerifyDeadline() (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.VerifyDeadlines) == 0 {
		return time.Time{}, false
	}
	deadline := m.VerifyDeadlines[len(m.VerifyDeadlines)-1]
	return deadline, !deadline.IsZero()
}

// FetchActivity implements the StravaClient interface.
func (m *MockStravaClient) FetchActivity(ctx context.Context, owner ports.CredentialOwner, activityID int64) ([]byte, error) {
	m.mu.Lock()
	m.FetchedOwners = append(m.FetchedOwners, owner)
	m.FetchedIDs = append(m.FetchedIDs, activityID)
	deadline, _ := ctx.Deadline()
	m.FetchDeadlines = append(m.FetchDeadlines, deadline)
	delay, result, err := m.FetchDelay, m.FetchResult, m.FetchErr
	m.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, fmt.Errorf("mock strava fetch: %w", ctx.Err())
		}
	}
	return result, err
}

// LastFetchDeadline returns the deadline seen by the most recent fetch, and
// whether one was set.
func (m *MockStravaClient) LastFetchDeadline() (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.FetchDeadlines) == 0 {
		return time.Time{}, false
	}
	d := m.FetchDeadlines[len(m.FetchDeadlines)-1]
	return d, !d.IsZero()
}

// FetchedCount returns the number of fetch calls made.
func (m *MockStravaClient) FetchedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.FetchedIDs)
}

// MockTokenStore is a mock implementation of TokenStore for testing.
// Safe for concurrent use.
type MockTokenStore struct {
	mu sync.Mutex
	// Tokens maps captured connection identities to their token data. Set during test setup.
	Tokens map[ports.CredentialOwner]*stravatoken.Data
	// GetErr is returned by GetTokens (overrides Tokens lookup). Set during test setup.
	GetErr error
	// WriteErr is returned by WriteTokensIfUnmodified. Set during test setup.
	WriteErr error
	// WrittenTokens records a copy of the tokens passed to each
	// WriteTokensIfUnmodified call, keyed by connection identity.
	WrittenTokens map[ports.CredentialOwner]*stravatoken.Data
	// Versioned makes WriteTokensIfUnmodified enforce optimistic concurrency
	// like the real store: a missing entry returns ErrTokenNotFound, and an
	// expected version that differs from Tokens[owner].LastRefreshed
	// returns ErrTokenConflict. A successful write updates only the refreshed
	// fields (access token, refresh token, expiry) and stamps a new version,
	// which it returns. Versions strictly increase and never repeat a stored
	// one, so a writer holding an old version always conflicts. Off by
	// default: writes are only recorded, and the returned version is zero.
	Versioned bool
	// lastVersion is the most recent version a Versioned write stamped.
	lastVersion time.Time
	// DeleteErr is returned by DeleteTokens. Set during test setup.
	DeleteErr error
	// DeleteRemoves makes a successful DeleteTokens actually drop the entry from
	// Tokens, so a later GetTokens reports ErrTokenNotFound. Off by default
	// (delete only records the call); turn it on to model the real store's state
	// transition, e.g. for deauth replay/retry regressions.
	DeleteRemoves bool
	// DeletedOwners tracks the connection identities used for token deletion.
	DeletedOwners []ports.CredentialOwner
}

// GetTokens implements the TokenStore interface.
func (m *MockTokenStore) GetTokens(_ context.Context, owner ports.CredentialOwner) (*stravatoken.Data, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.GetErr != nil {
		return nil, m.GetErr
	}
	tokens, ok := m.Tokens[owner]
	if !ok {
		return nil, ports.ErrTokenNotFound
	}
	return tokens, nil
}

// WriteTokensIfUnmodified implements the TokenStore interface. It checks the
// expected version only when Versioned is set.
func (m *MockTokenStore) WriteTokensIfUnmodified(_ context.Context, owner ports.CredentialOwner, tokens *stravatoken.Data, expectedLastRefreshed time.Time) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.WriteErr != nil {
		return time.Time{}, m.WriteErr
	}
	var persisted time.Time
	if m.Versioned {
		current, ok := m.Tokens[owner]
		if !ok {
			return time.Time{}, ports.ErrTokenNotFound
		}
		if !current.LastRefreshed.Equal(expectedLastRefreshed) {
			return time.Time{}, ports.ErrTokenConflict
		}
		next := m.lastVersion
		if next.IsZero() {
			next = time.Unix(0, 0).UTC()
		}
		if current.LastRefreshed.After(next) {
			next = current.LastRefreshed
		}
		persisted = next.Add(time.Second)
		m.lastVersion = persisted
		stored := *current
		stored.AccessToken = tokens.AccessToken
		stored.RefreshToken = tokens.RefreshToken
		stored.ExpiresAt = tokens.ExpiresAt
		stored.LastRefreshed = persisted
		m.Tokens[owner] = &stored
	}
	if m.WrittenTokens == nil {
		m.WrittenTokens = make(map[ports.CredentialOwner]*stravatoken.Data)
	}
	written := *tokens
	m.WrittenTokens[owner] = &written
	return persisted, nil
}

// DeleteTokens implements the TokenStore interface.
func (m *MockTokenStore) DeleteTokens(_ context.Context, owner ports.CredentialOwner) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.DeletedOwners = append(m.DeletedOwners, owner)
	if m.DeleteErr != nil {
		return m.DeleteErr
	}
	if m.DeleteRemoves {
		delete(m.Tokens, owner)
	}
	return nil
}

// DeletedCount returns the number of delete calls made.
func (m *MockTokenStore) DeletedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.DeletedOwners)
}

// MockAllowlist is a mock implementation of allowlist.Checker for testing.
// The zero value denies (Allowed=false); construct with
// NewAllowAllMockAllowlist() for the common allowed=true case, or set
// Allowed/Err explicitly. Safe for concurrent use.
type MockAllowlist struct {
	mu sync.Mutex
	// Allowed is the answer returned by IsAllowed when Err is nil.
	Allowed bool
	// Err is returned by IsAllowed (overrides Allowed). Set during test setup.
	Err error
	// CalledWith records the athlete IDs IsAllowed was called with.
	CalledWith []string
	// InvalidatedWith records the athlete IDs Invalidate was called with.
	InvalidatedWith []string
}

// NewAllowAllMockAllowlist returns a MockAllowlist preconfigured to allow
// every athlete. Most tests want this default; non-allowlist concerns are
// being exercised.
func NewAllowAllMockAllowlist() *MockAllowlist {
	return &MockAllowlist{Allowed: true}
}

// IsAllowed implements allowlist.Checker.
func (m *MockAllowlist) IsAllowed(_ context.Context, athleteID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.CalledWith = append(m.CalledWith, athleteID)
	if m.Err != nil {
		return false, m.Err
	}
	return m.Allowed, nil
}

// CalledCount returns the number of IsAllowed calls made.
func (m *MockAllowlist) CalledCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.CalledWith)
}

// Invalidate records the athlete ID, letting MockAllowlist satisfy
// allowlist.Invalidator so the deauth-invalidation wiring is testable.
func (m *MockAllowlist) Invalidate(athleteID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.InvalidatedWith = append(m.InvalidatedWith, athleteID)
}

// LegacyOwner is an explicit test fixture, never a runtime identity fallback.
func LegacyOwner(subject int64) ports.CredentialOwner {
	return ports.CredentialOwner{UID: strconv.FormatInt(subject, 10), Subject: subject, Generation: FixtureGeneration}
}

// FixtureGeneration is the creation timestamp used by the in-memory fixtures.
const FixtureGeneration = "2026-10-01T00:00:00Z"

// ValidateOwner accepts the ownership fixtures used by this token-store fake.
func (m *MockTokenStore) ValidateOwner(context.Context, ports.CredentialOwner) error { return nil }

// MockConnectionResolver supplies legacy-shaped fixtures unless a test overrides it.
type MockConnectionResolver struct {
	ResolveFunc func(context.Context, string) (activityconnection.ResolvedConnection, error)
}

// ResolveConnection returns a fixture or delegates to the test-supplied resolver.
func (m *MockConnectionResolver) ResolveConnection(ctx context.Context, subject string) (activityconnection.ResolvedConnection, error) {
	if m.ResolveFunc != nil {
		return m.ResolveFunc(ctx, subject)
	}
	return activityconnection.ResolvedConnection{
		Record:     activityconnection.Record{SchemaVersion: 1, UID: subject, Provider: activityconnection.Provider, Subject: subject, Scopes: []string{}, Status: activityconnection.Active, Provenance: activityconnection.LegacyUID, BootstrapID: "test-fixture"},
		Generation: FixtureGeneration,
	}, nil
}
